package execx

import (
	"context"
	"errors"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

func TestBuildRunUserArgsAndSystemctlArgs(t *testing.T) {
	u := TargetUser{Name: "vw", UID: 1001, GID: 1001, Home: "/home/vw"}
	args := BuildRunUserArgs(u, "podman", "ps", "--all")
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"-u vw -- env -i -- PATH=" + defaultUserPath,
		"USER=vw LOGNAME=vw HOME=/home/vw",
		"XDG_CONFIG_HOME=/home/vw/.config",
		"XDG_DATA_HOME=/home/vw/.local/share",
		"XDG_CACHE_HOME=/home/vw/.cache",
		"XDG_STATE_HOME=/home/vw/.local/state",
		"XDG_RUNTIME_DIR=/run/user/1001",
		"DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/1001/bus podman ps --all",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("BuildRunUserArgs missing %q in %q", want, joined)
		}
	}

	userSys := SystemctlArgs(u, "daemon-reload")
	if len(userSys) != 2 || userSys[0] != "--user" || userSys[1] != "daemon-reload" {
		t.Fatalf("unexpected non-root SystemctlArgs: %v", userSys)
	}
	rootSys := SystemctlArgs(TargetUser{Name: "root", UID: 0}, "daemon-reload")
	if len(rootSys) != 1 || rootSys[0] != "daemon-reload" {
		t.Fatalf("unexpected root SystemctlArgs: %v", rootSys)
	}
}

func TestOSRunnerRun(t *testing.T) {
	r := NewOSRunner()
	if _, err := r.LookPath("sh"); err != nil {
		t.Fatalf("LookPath(sh) failed: %v", err)
	}
	res, err := r.Run(context.Background(), RunOptions{
		Stdin: strings.NewReader("hello-stdin"),
	}, "sh", "-c", "cat")
	if err != nil {
		t.Fatalf("Run cat failed: %v", err)
	}
	if res.Stdout != "hello-stdin" || res.ExitCode != 0 {
		t.Fatalf("unexpected result: %+v", res)
	}

	res, err = r.Run(context.Background(), RunOptions{}, "sh", "-c", "exit 7")
	if err == nil || res.ExitCode != 7 {
		t.Fatalf("expected exit 7 error, got res=%+v err=%v", res, err)
	}

	res, err = r.Run(context.Background(), RunOptions{}, "sh", "-c", "echo 'permission denied' >&2; exit 125")
	if err == nil || res.ExitCode != 125 {
		t.Fatalf("expected exit 125 error, got res=%+v err=%v", res, err)
	}
	if !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("expected stderr detail in error, got %q", err.Error())
	}
}

func TestBuildRunUserArgsWithEnv(t *testing.T) {
	u := TargetUser{Name: "vw", UID: 1001, GID: 1001, Home: "/home/vw"}
	args := buildRunUserArgs(u, []string{"FOO=bar", "BAZ=1"}, "podman", "--flag")
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"-u vw -- env -i -- PATH=" + defaultUserPath + " USER=vw LOGNAME=vw HOME=/home/vw",
		"DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/1001/bus FOO=bar BAZ=1 podman --flag",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected %q in %q", want, joined)
		}
	}
}

func TestBuildRunUserArgsExecutesEnv(t *testing.T) {
	r := NewOSRunner()
	if _, err := r.LookPath("env"); err != nil {
		t.Fatalf("LookPath(env) failed: %v", err)
	}
	homeDir := t.TempDir()
	u := TargetUser{Name: "vw", UID: 1001, GID: 1001, Home: homeDir}
	runArgs := buildRunUserArgs(
		u,
		[]string{"PODCTL_TEST_VAR=ok"},
		"sh",
		"-c",
		`printf "%s|%s|%s|%s|%s|%s|%s|%s|%s" "${TMPDIR-unset}" "${RESTIC_PASSWORD-unset}" "${SSH_AUTH_SOCK-unset}" "${SUDO_USER-unset}" "$USER" "$LOGNAME" "$HOME" "$XDG_RUNTIME_DIR" "$PODCTL_TEST_VAR"`,
	)
	if len(runArgs) < 4 || runArgs[3] != "env" {
		t.Fatalf("unexpected runuser args prefix: %v", runArgs)
	}
	res, err := r.Run(
		context.Background(),
		RunOptions{Env: []string{
			"TMPDIR=/tmp/stale",
			"RESTIC_PASSWORD=topsecret",
			"SSH_AUTH_SOCK=/tmp/root-agent.sock",
			"SUDO_USER=root",
		}},
		runArgs[3],
		runArgs[4:]...,
	)
	if err != nil {
		t.Fatalf("real env execution failed: %v", err)
	}
	want := "unset|unset|unset|unset|vw|vw|" + homeDir + "|/run/user/1001|ok"
	if res.Stdout != want {
		t.Fatalf("unexpected env output: got %q, want %q", res.Stdout, want)
	}
}

func TestOSRunnerRunAsUser(t *testing.T) {
	r := NewOSRunner()

	// Root TargetUser executes directly without runuser.
	res, err := r.RunAsUser(context.Background(), TargetUser{Name: "root", UID: 0}, RunOptions{
		Env: []string{"PODCTL_TEST_ENV=ok"},
	}, "sh", "-c", `printf "%s" "$PODCTL_TEST_ENV"`)
	if err != nil {
		t.Fatalf("RunAsUser root failed: %v", err)
	}
	if res.Stdout != "ok" {
		t.Fatalf("expected stdout ok, got %q", res.Stdout)
	}

	// Fail closed on invalid TargetUser values.
	invalidUsers := []struct {
		name string
		user TargetUser
	}{
		{"zero value", TargetUser{}},
		{"uid 0 non-root", TargetUser{Name: "alice", UID: 0}},
		{"negative uid", TargetUser{Name: "vw", UID: -1, Home: "/home/vw"}},
		{"non-root empty name", TargetUser{Name: "", UID: 1001, Home: "/home/vw"}},
		{"non-root dash name", TargetUser{Name: "-vw", UID: 1001, Home: "/home/vw"}},
		{"non-root empty home", TargetUser{Name: "vw", UID: 1001, Home: ""}},
	}
	for _, tc := range invalidUsers {
		t.Run(tc.name, func(t *testing.T) {
			res, err := r.RunAsUser(context.Background(), tc.user, RunOptions{}, "true")
			if err == nil || res.ExitCode != -1 {
				t.Fatalf("expected fail-closed error for %+v, got res=%+v err=%v", tc.user, res, err)
			}
		})
	}

	// Reject invalid command names before invoking env or running directly.
	validUsers := []struct {
		label string
		user  TargetUser
	}{
		{"root", TargetUser{Name: "root", UID: 0}},
		{"non-root", TargetUser{Name: "vw", UID: 1001, GID: 1001, Home: "/home/vw"}},
	}
	invalidCommands := []struct {
		label string
		cmd   string
	}{
		{"empty name", ""},
		{"leading dash", "-weird"},
		{"contains equals", "FOO=bar"},
	}
	for _, u := range validUsers {
		for _, c := range invalidCommands {
			t.Run(u.label+"/"+c.label, func(t *testing.T) {
				res, err := r.RunAsUser(context.Background(), u.user, RunOptions{}, c.cmd)
				if err == nil || res.ExitCode != -1 {
					t.Fatalf("expected fail-closed error for cmd %q, got res=%+v err=%v", c.cmd, res, err)
				}
			})
		}
	}

	// Reject invalid environment entries before invoking env or running directly.
	invalidEnvCases := []struct {
		label string
		env   []string
	}{
		{"missing equals", []string{"NOEQUALS"}},
		{"empty key", []string{"=value"}},
		{"flag injection", []string{"-u"}},
		{"nul in key", []string{"BAD\x00KEY=1"}},
		{"nul in value", []string{"KEY=bad\x00val"}},
	}
	for _, u := range validUsers {
		for _, ec := range invalidEnvCases {
			t.Run(u.label+"/env/"+ec.label, func(t *testing.T) {
				res, err := r.RunAsUser(context.Background(), u.user, RunOptions{Env: ec.env}, "true")
				if err == nil || res.ExitCode != -1 {
					t.Fatalf("expected fail-closed error for env %q, got res=%+v err=%v", ec.env, res, err)
				}
			})
		}
	}
}

func TestOSRunnerRunCancelsProcessGroup(t *testing.T) {
	r := NewOSRunner()
	pidFile := filepath.Join(t.TempDir(), "grandchild.pid")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, err := r.Run(
			ctx,
			RunOptions{},
			"sh",
			"-c",
			`sleep 30 & printf "%d" "$!" > "$1"; wait`,
			"_",
			pidFile,
		)
		done <- err
	}()

	var childPID int
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(pidFile)
		if err == nil && len(raw) > 0 {
			parsed, parseErr := strconv.Atoi(strings.TrimSpace(string(raw)))
			if parseErr == nil && parsed > 0 {
				childPID = parsed
				break
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	if childPID == 0 {
		cancel()
		t.Fatal("timed out waiting for grandchild PID")
	}

	cancel()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected error after context cancellation")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for cancelled Run to return")
	}

	killDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(killDeadline) {
		err := syscall.Kill(childPID, 0)
		if errors.Is(err, syscall.ESRCH) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	// Ignore SIGKILL errors because the child may have already exited and the test fails next.
	_ = syscall.Kill(childPID, syscall.SIGKILL)
	t.Fatalf("grandchild process %d remained alive after context cancellation", childPID)
}

func TestOSRunnerRunSigkillsTermIgnoringGrandchild(t *testing.T) {
	r := NewOSRunner()
	pidFile := filepath.Join(t.TempDir(), "grandchild-term-ignore.pid")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, err := r.Run(
			ctx,
			RunOptions{},
			"sh",
			"-c",
			`(trap '' TERM; exec sleep 30) & printf "%d" "$!" > "$1"; wait`,
			"_",
			pidFile,
		)
		done <- err
	}()

	var childPID int
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(pidFile)
		if err == nil && len(raw) > 0 {
			parsed, parseErr := strconv.Atoi(strings.TrimSpace(string(raw)))
			if parseErr == nil && parsed > 0 {
				childPID = parsed
				break
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	if childPID == 0 {
		cancel()
		t.Fatal("timed out waiting for grandchild PID")
	}

	cancel()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected error after context cancellation")
		}
	case <-time.After(6 * time.Second):
		// Ignore SIGKILL error during test timeout cleanup.
		_ = syscall.Kill(childPID, syscall.SIGKILL)
		t.Fatal("timed out waiting for cancelled Run to return")
	}

	killDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(killDeadline) {
		err := syscall.Kill(childPID, 0)
		if errors.Is(err, syscall.ESRCH) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Ignore SIGKILL errors because the child may have already exited and the test fails next.
	_ = syscall.Kill(childPID, syscall.SIGKILL)
	t.Fatalf("TERM-ignoring grandchild process %d remained alive after context cancellation", childPID)
}

func TestOSRunnerRunAsUserDefaultsDirToHome(t *testing.T) {
	binDir := t.TempDir()
	fakeRunUser := filepath.Join(binDir, "runuser")
	script := "#!/bin/sh\npwd\n"
	if err := os.WriteFile(fakeRunUser, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake runuser: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	callerDir := t.TempDir()
	if err := os.Chmod(callerDir, 0o700); err != nil {
		t.Fatalf("chmod callerDir: %v", err)
	}
	t.Chdir(callerDir)

	homeDir := t.TempDir()
	explicitDir := t.TempDir()
	u := TargetUser{Name: "gw", UID: 1002, GID: 1002, Home: homeDir}
	r := NewOSRunner()

	res, err := r.RunAsUser(context.Background(), u, RunOptions{}, "podman", "info")
	if err != nil {
		t.Fatalf("RunAsUser default dir failed: %v", err)
	}
	if TrimOutput(res.Stdout) != homeDir {
		t.Fatalf("expected cwd %q, got %q", homeDir, TrimOutput(res.Stdout))
	}

	res, err = r.RunAsUser(context.Background(), u, RunOptions{Dir: explicitDir}, "podman", "info")
	if err != nil {
		t.Fatalf("RunAsUser explicit dir failed: %v", err)
	}
	if TrimOutput(res.Stdout) != explicitDir {
		t.Fatalf("expected explicit cwd %q, got %q", explicitDir, TrimOutput(res.Stdout))
	}

	rootRes, err := r.RunAsUser(context.Background(), TargetUser{Name: "root", UID: 0}, RunOptions{}, "pwd")
	if err != nil {
		t.Fatalf("RunAsUser root default dir failed: %v", err)
	}
	if TrimOutput(rootRes.Stdout) != callerDir {
		t.Fatalf("expected root cwd %q, got %q", callerDir, TrimOutput(rootRes.Stdout))
	}
}

func TestOSRunnerRunAsUserFromRootOnlyDir(t *testing.T) {
	if os.Geteuid() != 0 {
		// Skip when running unprivileged because real runuser requires root.
		t.Skip("requires root to test real runuser privilege drop from a root-only cwd")
	}
	r := NewOSRunner()
	if _, err := r.LookPath("runuser"); err != nil {
		// Skip when the host environment omits runuser from PATH.
		t.Skip("runuser not found on PATH")
	}

	acct, err := user.Lookup("nobody")
	if err != nil {
		// Skip when the host environment lacks a nobody user account.
		t.Skipf("lookup nobody user: %v", err)
	}
	uid, err := strconv.Atoi(acct.Uid)
	if err != nil || uid <= 0 {
		t.Fatalf("unexpected nobody UID %q: %v", acct.Uid, err)
	}
	gid, err := strconv.Atoi(acct.Gid)
	if err != nil || gid <= 0 {
		t.Fatalf("unexpected nobody GID %q: %v", acct.Gid, err)
	}

	// Create baseDir directly under /tmp so the unprivileged user can traverse into userHome
	// (t.TempDir() creates a 0700 parent directory owned by root).
	baseDir, err := os.MkdirTemp("", "podctl-execx-test-*")
	if err != nil {
		t.Fatalf("mkdir temp baseDir: %v", err)
	}
	t.Cleanup(func() {
		// Ignore cleanup errors after the test completes.
		_ = os.RemoveAll(baseDir)
	})
	if err := os.Chmod(baseDir, 0o755); err != nil {
		t.Fatalf("chmod baseDir: %v", err)
	}
	rootOnlyDir := filepath.Join(baseDir, "root-only")
	if err := os.Mkdir(rootOnlyDir, 0o700); err != nil {
		t.Fatalf("mkdir rootOnlyDir: %v", err)
	}
	userHome := filepath.Join(baseDir, "user-home")
	if err := os.Mkdir(userHome, 0o700); err != nil {
		t.Fatalf("mkdir userHome: %v", err)
	}
	if err := os.Chown(userHome, uid, gid); err != nil {
		t.Fatalf("chown userHome: %v", err)
	}

	// Simulate running podctl as root from a 0700 directory such as /root/workspace.
	t.Chdir(rootOnlyDir)
	target := TargetUser{Name: acct.Username, UID: uid, GID: gid, Home: userHome}

	// Confirm the failure condition: forcing the root-only cwd fails with stderr surfaced.
	failRes, err := r.RunAsUser(context.Background(), target, RunOptions{Dir: rootOnlyDir}, "sh", "-c", "cd . && pwd")
	if err == nil {
		t.Fatal("expected error when target user runs in root-only directory")
	}
	failStderr := TrimOutput(failRes.Stderr)
	if failStderr == "" || !strings.Contains(err.Error(), failStderr) {
		t.Fatalf("expected non-empty stderr surfaced in error, got stderr=%q err=%v", failStderr, err)
	}

	// Default behavior switches into userHome and succeeds cleanly.
	res, err := r.RunAsUser(context.Background(), target, RunOptions{}, "sh", "-c", "cd . && pwd")
	if err != nil {
		t.Fatalf("RunAsUser from root-only cwd failed: %v", err)
	}
	if TrimOutput(res.Stdout) != userHome {
		t.Fatalf("expected target cwd %q, got %q", userHome, TrimOutput(res.Stdout))
	}
}

func TestIsTTYAndInteractiveProcessGroup(t *testing.T) {
	if isTTY(nil) {
		t.Fatal("expected isTTY(nil) to be false")
	}
	if isTTY(strings.NewReader("x")) {
		t.Fatal("expected isTTY(strings.Reader) to be false")
	}
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	t.Cleanup(func() {
		// Ignore close errors in test cleanup because the pipe assertions already finished.
		_ = pr.Close()
		// Ignore close errors in test cleanup because the pipe assertions already finished.
		_ = pw.Close()
	})
	if isTTY(pr) || isTTY(pw) {
		t.Fatal("expected isTTY(pipe) to be false")
	}

	ptmx, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		// Skip when PTY allocation is unavailable in the sandbox.
		t.Skipf("skipping PTY test: open /dev/ptmx: %v", err)
	}
	t.Cleanup(func() {
		// Ignore close error in test cleanup because the PTY test already finished.
		_ = ptmx.Close()
	})
	var unlock int32
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, ptmx.Fd(), syscall.TIOCSPTLCK, uintptr(unsafe.Pointer(&unlock))); errno != 0 {
		// Skip when the sandbox blocks PTY unlock ioctl.
		t.Skipf("skipping PTY test: TIOCSPTLCK: %v", errno)
	}
	var ptsNum uint32
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, ptmx.Fd(), syscall.TIOCGPTN, uintptr(unsafe.Pointer(&ptsNum))); errno != 0 {
		// Skip when the sandbox blocks PTY index lookup ioctl.
		t.Skipf("skipping PTY test: TIOCGPTN: %v", errno)
	}
	pts, err := os.OpenFile("/dev/pts/"+strconv.FormatUint(uint64(ptsNum), 10), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		// Skip when the sandbox blocks /dev/pts device access.
		t.Skipf("skipping PTY test: open pts: %v", err)
	}
	t.Cleanup(func() {
		// Ignore close error in test cleanup because the PTY test already finished.
		_ = pts.Close()
	})
	if !isTTY(pts) {
		t.Fatal("expected isTTY(pts) to be true")
	}

	// Verify a TTY-attached command stays in the caller's process group (no Setpgid).
	r := NewOSRunner()
	callerPgrp := syscall.Getpgrp()
	res, err := r.Run(context.Background(), RunOptions{Stdin: pts}, "sh", "-c", `ps -o pgid= -p $$`)
	if err != nil {
		t.Fatalf("Run with TTY stdin failed: %v", err)
	}
	childPgrp, err := strconv.Atoi(TrimOutput(res.Stdout))
	if err != nil {
		t.Fatalf("parse child pgid %q: %v", res.Stdout, err)
	}
	if childPgrp != callerPgrp {
		t.Fatalf("expected TTY-attached child to keep caller pgid %d, got %d", callerPgrp, childPgrp)
	}
}
