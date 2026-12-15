package execx

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestBuildRunUserArgsAndSystemctlArgs(t *testing.T) {
	u := TargetUser{Name: "vw", UID: 1001, GID: 1001, Home: "/home/vw"}
	args := BuildRunUserArgs(u, "podman", "ps", "--all")
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"-u vw -- env -u TMPDIR -- HOME=/home/vw",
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
}

func TestBuildRunUserArgsWithEnv(t *testing.T) {
	u := TargetUser{Name: "vw", UID: 1001, GID: 1001, Home: "/home/vw"}
	args := buildRunUserArgs(u, []string{"FOO=bar", "BAZ=1"}, "podman", "--flag")
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"-u vw -- env -u TMPDIR -- HOME=/home/vw",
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
		`printf "%s|%s|%s|%s" "${TMPDIR-unset}" "$HOME" "$XDG_RUNTIME_DIR" "$PODCTL_TEST_VAR"`,
	)
	if len(runArgs) < 4 || runArgs[3] != "env" {
		t.Fatalf("unexpected runuser args prefix: %v", runArgs)
	}
	res, err := r.Run(
		context.Background(),
		RunOptions{Env: []string{"TMPDIR=/tmp/stale"}},
		runArgs[3],
		runArgs[4:]...,
	)
	if err != nil {
		t.Fatalf("real env execution failed: %v (stderr=%q)", err, res.Stderr)
	}
	want := "unset|" + homeDir + "|/run/user/1001|ok"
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
