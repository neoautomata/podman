// Package execx runs host and target-user commands with clean environments.
package execx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

const (
	defaultUserPath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	sigkillDelay    = 2500 * time.Millisecond
)

// TargetUser identifies a Linux account for unprivileged command execution.
type TargetUser struct {
	Name string
	UID  int
	GID  int
	Home string
}

// RunOptions configures command execution.
type RunOptions struct {
	Dir    string
	Env    []string
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
}

// Result holds captured command output and exit status.
type Result struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

// Runner executes host and per-user commands.
type Runner interface {
	LookPath(file string) (string, error)
	Run(ctx context.Context, opts RunOptions, name string, args ...string) (Result, error)
	RunAsUser(ctx context.Context, user TargetUser, opts RunOptions, name string, args ...string) (Result, error)
}

// OSRunner executes real OS subprocesses.
type OSRunner struct{}

// NewOSRunner returns a real subprocess runner.
func NewOSRunner() *OSRunner {
	return &OSRunner{}
}

// LookPath checks whether an executable exists on PATH.
func (r *OSRunner) LookPath(file string) (string, error) {
	return exec.LookPath(file)
}

// Run executes a command directly under the current user.
func (r *OSRunner) Run(ctx context.Context, opts RunOptions, name string, args ...string) (Result, error) {
	// OSRunner.Run is the argv-only subprocess boundary and does not invoke a shell.
	// nosemgrep: go.lang.security.audit.dangerous-exec-command.dangerous-exec-command
	cmd := exec.CommandContext(ctx, name, args...)
	// Keep TTY-attached commands in the foreground process group.
	// This prevents SIGTTIN and SIGTTOU stops on the controlling terminal.
	interactive := isTTY(opts.Stdin) || isTTY(opts.Stdout) || isTTY(opts.Stderr)
	var waitDone chan struct{}
	var killWG sync.WaitGroup
	if !interactive {
		waitDone = make(chan struct{})
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.WaitDelay = 3 * time.Second
		cmd.Cancel = func() error {
			if cmd.Process == nil {
				return nil
			}
			pid := cmd.Process.Pid
			err := syscall.Kill(-pid, syscall.SIGTERM)
			if errors.Is(err, syscall.ESRCH) {
				return os.ErrProcessDone
			}
			killWG.Add(1)
			go func() {
				defer killWG.Done()
				timer := time.NewTimer(sigkillDelay)
				defer timer.Stop()
				select {
				case <-waitDone:
				case <-timer.C:
					// Ignore ESRCH when the process group exited before the kill timer fired.
					_ = syscall.Kill(-pid, syscall.SIGKILL)
				}
			}()
			return err
		}
	}
	cmd.Dir = opts.Dir
	if len(opts.Env) > 0 {
		cmd.Env = append(os.Environ(), opts.Env...)
	}
	cmd.Stdin = opts.Stdin

	var stdoutBuf, stderrBuf bytes.Buffer
	if opts.Stdout != nil {
		cmd.Stdout = opts.Stdout
	} else {
		cmd.Stdout = &stdoutBuf
	}
	if opts.Stderr != nil {
		cmd.Stderr = opts.Stderr
	} else {
		cmd.Stderr = &stderrBuf
	}

	err := cmd.Run()
	if waitDone != nil {
		close(waitDone)
		killWG.Wait()
	}
	res := Result{
		Stdout: stdoutBuf.String(),
		Stderr: stderrBuf.String(),
	}
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			res.ExitCode = exitErr.ExitCode()
		} else {
			res.ExitCode = -1
		}
		if detail := TrimOutput(res.Stderr); detail != "" {
			return res, fmt.Errorf("run %s: %w: %s", name, err, detail)
		}
		return res, fmt.Errorf("run %s: %w", name, err)
	}
	return res, nil
}

// RunAsUser executes a command as the target user with isolated XDG and runtime paths.
func (r *OSRunner) RunAsUser(ctx context.Context, user TargetUser, opts RunOptions, name string, args ...string) (Result, error) {
	if user.UID < 0 {
		return Result{ExitCode: -1}, fmt.Errorf("invalid target UID %d for user %q", user.UID, user.Name)
	}
	if name == "" {
		return Result{ExitCode: -1}, fmt.Errorf("command name is empty")
	}
	if strings.HasPrefix(name, "-") || strings.Contains(name, "=") {
		return Result{ExitCode: -1}, fmt.Errorf("invalid command name %q", name)
	}
	if err := validateEnvEntries(opts.Env); err != nil {
		return Result{ExitCode: -1}, err
	}
	if user.UID == 0 {
		if user.Name != "root" {
			return Result{ExitCode: -1}, fmt.Errorf("refusing UID 0 execution for non-root user %q", user.Name)
		}
		return r.Run(ctx, opts, name, args...)
	}
	if user.Name == "" {
		return Result{ExitCode: -1}, fmt.Errorf("target user name is empty for UID %d", user.UID)
	}
	if strings.HasPrefix(user.Name, "-") {
		return Result{ExitCode: -1}, fmt.Errorf("invalid target user name %q", user.Name)
	}
	if user.Home == "" {
		return Result{ExitCode: -1}, fmt.Errorf("target home directory is empty for user %q", user.Name)
	}
	runArgs := buildRunUserArgs(user, opts.Env, name, args...)
	runOpts := opts
	runOpts.Env = nil
	// Run inside user.Home by default so commands do not fail when the caller cwd is root-only.
	if runOpts.Dir == "" {
		runOpts.Dir = user.Home
	}
	return r.Run(ctx, runOpts, "runuser", runArgs...)
}

func validateEnvEntries(env []string) error {
	for _, entry := range env {
		if strings.ContainsRune(entry, '\x00') {
			return fmt.Errorf("environment entry contains NUL byte")
		}
		key, _, ok := strings.Cut(entry, "=")
		if !ok || key == "" {
			return fmt.Errorf("invalid environment entry %q", entry)
		}
	}
	return nil
}

// BuildRunUserArgs builds the argv slice for runuser with isolated user environment variables.
func BuildRunUserArgs(user TargetUser, name string, args ...string) []string {
	return buildRunUserArgs(user, nil, name, args...)
}

func buildRunUserArgs(user TargetUser, env []string, name string, args ...string) []string {
	runtimeDir := filepath.Join("/run/user", strconv.Itoa(user.UID))
	out := []string{
		"-u", user.Name,
		"--",
		"env",
		"-i",
		// End env options before PATH= because GNU env stops option parsing at NAME=VALUE.
		"--",
		"PATH=" + defaultUserPath,
		"USER=" + user.Name,
		"LOGNAME=" + user.Name,
		"HOME=" + user.Home,
		"XDG_CONFIG_HOME=" + filepath.Join(user.Home, ".config"),
		"XDG_DATA_HOME=" + filepath.Join(user.Home, ".local", "share"),
		"XDG_CACHE_HOME=" + filepath.Join(user.Home, ".cache"),
		"XDG_STATE_HOME=" + filepath.Join(user.Home, ".local", "state"),
		"XDG_RUNTIME_DIR=" + runtimeDir,
		"DBUS_SESSION_BUS_ADDRESS=unix:path=" + filepath.Join(runtimeDir, "bus"),
	}
	out = append(out, env...)
	out = append(out, name)
	return append(out, args...)
}

// SystemctlArgs prefixes systemctl arguments with --user for non-root users.
func SystemctlArgs(user TargetUser, args ...string) []string {
	if user.UID == 0 {
		return append([]string(nil), args...)
	}
	return append([]string{"--user"}, args...)
}

// TrimOutput removes surrounding whitespace from captured output.
func TrimOutput(s string) string {
	return strings.TrimSpace(s)
}

func isTTY(stream any) bool {
	f, ok := stream.(*os.File)
	if !ok || f == nil {
		return false
	}
	var termios syscall.Termios
	_, _, errno := syscall.Syscall(
		syscall.SYS_IOCTL,
		f.Fd(),
		uintptr(syscall.TCGETS),
		uintptr(unsafe.Pointer(&termios)),
	)
	return errno == 0
}
