package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/podctl/podctl/internal/execx"
	"github.com/podctl/podctl/internal/fleet"
	"github.com/podctl/podctl/internal/oci"
	"github.com/podctl/podctl/internal/state"
	"github.com/podctl/podctl/internal/updater"
)

type cliMockRunner struct {
	calls      []string
	homeDir    string
	goChanged  bool
	runFn      func(ctx context.Context, opts execx.RunOptions, name string, args ...string) (execx.Result, error)
	runAsUsrFn func(ctx context.Context, user execx.TargetUser, opts execx.RunOptions, name string, args ...string) (execx.Result, error)
}

func (m *cliMockRunner) LookPath(file string) (string, error) { return "/usr/bin/" + file, nil }

func (m *cliMockRunner) Run(ctx context.Context, opts execx.RunOptions, name string, args ...string) (execx.Result, error) {
	m.calls = append(m.calls, name+" "+strings.Join(args, " "))
	if m.runFn != nil {
		return m.runFn(ctx, opts, name, args...)
	}
	home := m.homeDir
	if home == "" {
		home = "/home/vw"
	}
	switch name {
	case "getent":
		if len(args) >= 2 && args[len(args)-1] == "vw" {
			return execx.Result{Stdout: fmt.Sprintf("vw:x:1001:1001::%s:/usr/sbin/nologin\n", home)}, nil
		}
		return execx.Result{ExitCode: 2}, errors.New("exit status 2")
	case "podman":
		if len(args) == 1 && args[0] == "--version" {
			return execx.Result{Stdout: "podman version 5.3.0\n"}, nil
		}
	case "systemctl":
		if len(args) >= 2 && args[0] == "is-active" {
			return execx.Result{Stdout: "active\n"}, nil
		}
		return execx.Result{}, nil
	case "loginctl":
		if len(args) >= 1 && args[0] == "show-user" {
			return execx.Result{Stdout: "yes\n"}, nil
		}
		return execx.Result{}, nil
	case "git":
		if len(args) >= 1 {
			switch args[0] {
			case "status":
				return execx.Result{Stdout: ""}, nil
			case "rev-parse":
				if m.goChanged && strings.Count(strings.Join(m.calls, "\n"), "git rev-parse") > 1 {
					return execx.Result{Stdout: "222222222222\n"}, nil
				}
				return execx.Result{Stdout: "111111111111\n"}, nil
			case "pull":
				return execx.Result{}, nil
			case "diff":
				if m.goChanged {
					return execx.Result{Stdout: "cmd/podctl/main.go\n"}, nil
				}
				return execx.Result{Stdout: "stacks/vw/stack.toml\n"}, nil
			}
		}
	case "go":
		if len(args) >= 3 && args[0] == "build" && args[1] == "-o" {
			if err := os.WriteFile(args[2], []byte("#!/bin/sh\n"), 0o755); err != nil {
				return execx.Result{}, err
			}
		}
		return execx.Result{}, nil
	}
	return execx.Result{}, nil
}

func (m *cliMockRunner) RunAsUser(ctx context.Context, user execx.TargetUser, opts execx.RunOptions, name string, args ...string) (execx.Result, error) {
	m.calls = append(m.calls, fmt.Sprintf("[%s] %s %s", user.Name, name, strings.Join(args, " ")))
	if m.runAsUsrFn != nil {
		return m.runAsUsrFn(ctx, user, opts, name, args...)
	}
	if name == "podman" && len(args) > 0 {
		switch args[0] {
		case "ps":
			return execx.Result{Stdout: `[{"Id":"abcdef1234567890","Names":["vw-vw"],"State":"running","Status":"Up 1h","Health":"healthy","Image":"docker.io/vaultwarden/server:latest"}]`}, nil
		case "secret":
			return execx.Result{}, nil
		case "volume":
			if len(args) >= 2 && args[1] == "export" && opts.Stdout != nil {
				_, err := opts.Stdout.Write([]byte("vol-tar-bytes"))
				return execx.Result{}, err
			}
			if len(args) >= 2 && args[1] == "import" && opts.Stdin != nil {
				_, err := io.ReadAll(opts.Stdin)
				return execx.Result{}, err
			}
		case "image":
			return execx.Result{ExitCode: 1}, errors.New("not found")
		}
	}
	if name == "systemctl" {
		if strings.Contains(strings.Join(args, " "), "show") {
			return execx.Result{Stdout: "active\nrunning\n"}, nil
		}
		return execx.Result{Stdout: "active\n"}, nil
	}
	if name == "bash" && len(args) >= 4 && args[0] == "-c" {
		dst := args[3]
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return execx.Result{}, err
		}
		data, err := io.ReadAll(opts.Stdin)
		if err != nil {
			return execx.Result{}, err
		}
		if err := os.WriteFile(dst, data, 0o644); err != nil {
			return execx.Result{}, err
		}
		return execx.Result{}, nil
	}
	return execx.Result{}, nil
}

type staticPrompter struct {
	val       string
	lastSens  bool
	lastLabel string
}

func (p *staticPrompter) Prompt(_ context.Context, label string, sensitive bool) (string, error) {
	p.lastLabel = label
	p.lastSens = sensitive
	return p.val, nil
}

type stubSelector struct{}

func (stubSelector) SelectEligible(_ context.Context, _ string, _ string, _ time.Duration, _ time.Time) (oci.Candidate, error) {
	return oci.Candidate{
		Tag:    "1.32.0",
		Digest: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	}, nil
}

func makeTestRepo(t *testing.T) string {
	t.Helper()
	repo := t.TempDir()
	stackDir := filepath.Join(repo, "stacks", "vw")
	if err := os.MkdirAll(stackDir, 0o755); err != nil {
		t.Fatal(err)
	}
	unit := "[Container]\nImage=docker.io/vaultwarden/server:latest\n"
	if err := os.WriteFile(filepath.Join(stackDir, "vw-vw.container"), []byte(unit), 0o644); err != nil {
		t.Fatal(err)
	}
	manifest := `
name = "vw"
primary_unit = "vw-vw.service"
units = ["vw-vw.container"]

[[secrets]]
name = "vw_domain"
prompt = "Domain"
sensitive = false
pattern = "^[a-z0-9.-]+$"

[update]
mode = "none"
min_age_days = 7

[[update.images]]
repo = "docker.io/vaultwarden/server"
local_image = "localhost/vaultwarden:stable"
tag_pattern = "^[0-9]+\\.[0-9]+\\.[0-9]+$"
service = "vw-vw.service"
`
	if err := os.WriteFile(filepath.Join(stackDir, "stack.toml"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	return repo
}

func TestCLIVersionHelpAndSubcommandHelp(t *testing.T) {
	var stdout, stderr bytes.Buffer
	app := &App{
		Runner:   &cliMockRunner{},
		Selector: stubSelector{},
		Stdin:    strings.NewReader(""),
		Stdout:   &stdout,
		Stderr:   &stderr,
	}

	if code := app.Run(context.Background(), []string{"version"}); code != 0 || !strings.Contains(stdout.String(), "podctl") {
		t.Fatalf("version failed: code=%d out=%q", code, stdout.String())
	}
	stdout.Reset()
	stderr.Reset()
	if code := app.Run(context.Background(), []string{"version", "extra"}); code == 0 {
		t.Fatalf("expected version with trailing arg to fail, out=%q stderr=%q", stdout.String(), stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	if code := app.Run(context.Background(), []string{"version", "--help"}); code != 0 || strings.Contains(stderr.String(), "[ERROR]") {
		t.Fatalf("version --help failed: code=%d stderr=%q", code, stderr.String())
	}

	for _, tc := range []struct {
		name       string
		configured string
		info       *debug.BuildInfo
		want       string
	}{
		{
			name:       "explicit_ldflags_wins",
			configured: "2026.12.20_1334-deadbeef",
			info: &debug.BuildInfo{Settings: []debug.BuildSetting{
				{Key: "vcs.time", Value: "2026-01-01T00:00:00Z"},
				{Key: "vcs.revision", Value: "000011112222"},
			}},
			want: "2026.12.20_1334-deadbeef",
		},
		{
			name:       "buildinfo_with_time_and_revision",
			configured: "dev",
			info: &debug.BuildInfo{Settings: []debug.BuildSetting{
				{Key: "vcs.time", Value: "2026-12-20T13:34:00Z"},
				{Key: "vcs.revision", Value: "ABCDEF1234567890"},
			}},
			want: "2026.12.20_1334-abcdef123456",
		},
		{
			name:       "buildinfo_with_time_only",
			configured: "dev",
			info: &debug.BuildInfo{Settings: []debug.BuildSetting{
				{Key: "vcs.time", Value: "2026-12-20T13:34:00Z"},
			}},
			want: "2026.12.20_1334",
		},
		{
			name:       "no_buildinfo_falls_back_to_dev",
			configured: "dev",
			info:       nil,
			want:       "dev",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader := func() (*debug.BuildInfo, bool) {
				return tc.info, tc.info != nil
			}
			if got := resolveVersion(tc.configured, reader); got != tc.want {
				t.Fatalf("resolveVersion(%q) = %q, want %q", tc.configured, got, tc.want)
			}
		})
	}

	for _, helpArg := range []string{"--help", "-h", "help"} {
		stdout.Reset()
		stderr.Reset()
		if code := app.Run(context.Background(), []string{helpArg}); code != 0 {
			t.Fatalf("%s exited %d, stderr=%q", helpArg, code, stderr.String())
		}
		if !strings.Contains(stdout.String(), "Usage: podctl") {
			t.Fatalf("%s did not print usage to stdout: %q", helpArg, stdout.String())
		}
		if strings.Contains(stderr.String(), "[ERROR]") {
			t.Fatalf("%s printed [ERROR] on stderr: %q", helpArg, stderr.String())
		}
	}

	missingCfg := filepath.Join(t.TempDir(), "missing.toml")
	subHelpCases := [][]string{
		{"apply", "--help"},
		{"diff", "-h"},
		{"remove", "--help"},
		{"sync", "--help"},
		{"self-build", "--help"},
		{"ps", "--help"},
		{"status", "-h"},
		{"start", "--help"},
		{"stop", "--help"},
		{"restart", "--help"},
		{"logs", "--help"},
		{"exec", "--help"},
		{"secret", "--help"},
		{"secret", "list", "--help"},
		{"secret", "inspect", "--help"},
		{"secret", "set", "-h"},
		{"volume", "--help"},
		{"volume", "export", "--help"},
		{"volume", "import", "-h"},
		{"update", "--help"},
		{"update", "check", "--help"},
		{"doctor", "--help"},
	}
	for _, sub := range subHelpCases {
		stdout.Reset()
		stderr.Reset()
		args := append([]string{"--config", missingCfg}, sub...)
		if code := app.Run(context.Background(), args); code != 0 {
			t.Fatalf("%v exited %d, stderr=%q", sub, code, stderr.String())
		}
		if strings.Contains(stderr.String(), "[ERROR]") {
			t.Fatalf("%v printed [ERROR]: %q", sub, stderr.String())
		}
		if !strings.Contains(stderr.String(), "Usage:") {
			t.Fatalf("%v did not print usage to stderr: %q", sub, stderr.String())
		}
	}
}

func TestCLICommandsEndToEnd(t *testing.T) {
	repo := makeTestRepo(t)
	homeDir := t.TempDir()
	stateDir := t.TempDir()
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	varsPath := filepath.Join(t.TempDir(), "vars.toml")
	binPath := filepath.Join(t.TempDir(), "podctl")
	cfgContent := fmt.Sprintf("repo_path = %q\nstate_dir = %q\nvars_path = %q\nbin_path = %q\n", repo, stateDir, varsPath, binPath)
	if err := os.WriteFile(cfgPath, []byte(cfgContent), 0o644); err != nil {
		t.Fatal(err)
	}

	runner := &cliMockRunner{homeDir: homeDir}
	prompter := &staticPrompter{val: "vault.example.test"}

	runCLI := func(args ...string) (int, string, string) {
		var stdout, stderr bytes.Buffer
		app := &App{
			Runner:   runner,
			Selector: stubSelector{},
			Prompter: prompter,
			Stdin:    strings.NewReader("stdin-data"),
			Stdout:   &stdout,
			Stderr:   &stderr,
		}
		fullArgs := append([]string{"--config", cfgPath}, args...)
		code := app.Run(context.Background(), fullArgs)
		return code, stdout.String(), stderr.String()
	}

	// diff --json with no installed stacks emits empty changes
	code, out, errOut := runCLI("--json", "diff")
	if code != 0 {
		t.Fatalf("diff --json failed: code=%d stderr=%q", code, errOut)
	}
	var report map[string]any
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatalf("diff --json emitted invalid JSON: %v\n%s", err, out)
	}
	if changes, ok := report["changes"].([]any); !ok || len(changes) != 0 {
		t.Fatalf("expected empty changes for bare diff on fresh host, got: %s", out)
	}

	// apply requires explicit stack name on first install, then bare apply reconciles installed stacks
	if code, _, errOut = runCLI("apply", "vw"); code != 0 {
		t.Fatalf("apply vw failed: code=%d stderr=%q", code, errOut)
	}
	if code, _, errOut = runCLI("apply"); code != 0 {
		t.Fatalf("bare apply failed: code=%d stderr=%q", code, errOut)
	}

	// ps --json
	code, out, errOut = runCLI("--json", "ps")
	if code != 0 {
		t.Fatalf("ps --json failed: code=%d stderr=%q", code, errOut)
	}
	var rows []map[string]any
	if err := json.Unmarshal([]byte(out), &rows); err != nil || len(rows) != 1 || rows[0]["name"] != "vw-vw" {
		t.Fatalf("unexpected ps JSON: %s err=%v", out, err)
	}

	// status (mode = "none" leaves TimerUnit empty and displays "-")
	code, out, errOut = runCLI("status")
	if code != 0 || !strings.Contains(out, "STATE") || !strings.Contains(out, "active") || !strings.Contains(out, "1/1") || !strings.Contains(out, "-") {
		t.Fatalf("status failed: code=%d out=%q stderr=%q", code, out, errOut)
	}

	// start / stop / restart
	for _, act := range []string{"start", "stop", "restart"} {
		if code, _, errOut = runCLI(act, "vw"); code != 0 {
			t.Fatalf("%s failed: code=%d stderr=%q", act, code, errOut)
		}
	}

	// logs happy path and -n 0 rejection
	if code, _, errOut = runCLI("logs", "-n", "20", "vw"); code != 0 {
		t.Fatalf("logs failed: code=%d stderr=%q", code, errOut)
	}
	if code, _, _ = runCLI("logs", "-n", "0", "vw"); code == 0 {
		t.Fatal("expected logs -n 0 to fail")
	}

	// exec (default user, -u, --user, and invalid user rejection)
	if code, _, errOut = runCLI("exec", "vw", "vw-vw", "--", "id"); code != 0 {
		t.Fatalf("exec failed: code=%d stderr=%q", code, errOut)
	}
	if code, _, errOut = runCLI("exec", "-u", "1883", "vw", "vw-vw", "--", "id"); code != 0 {
		t.Fatalf("exec -u failed: code=%d stderr=%q", code, errOut)
	}
	if code, _, errOut = runCLI("exec", "--user", "mosquitto:mosquitto", "vw", "vw-vw", "--", "id"); code != 0 {
		t.Fatalf("exec --user failed: code=%d stderr=%q", code, errOut)
	}
	if code, _, _ = runCLI("exec", "-u", "-bad", "vw", "vw-vw", "--", "id"); code == 0 {
		t.Fatal("expected exec with invalid user to fail")
	}

	// secret list (and trailing arg rejection)
	if code, out, errOut = runCLI("secret", "list", "vw"); code != 0 || !strings.Contains(out, "vw_domain") {
		t.Fatalf("secret list failed: code=%d out=%q stderr=%q", code, out, errOut)
	}
	if code, _, _ = runCLI("secret", "list", "vw", "extra"); code == 0 {
		t.Fatal("expected secret list with trailing arg to fail")
	}

	// secret inspect (with and without --showsecret, plus missing arg rejection)
	if code, _, errOut = runCLI("secret", "inspect", "vw", "vw_domain"); code != 0 {
		t.Fatalf("secret inspect failed: code=%d stderr=%q", code, errOut)
	}
	if code, _, errOut = runCLI("secret", "inspect", "--showsecret", "vw", "vw_domain"); code != 0 {
		t.Fatalf("secret inspect --showsecret failed: code=%d stderr=%q", code, errOut)
	}
	if code, _, _ = runCLI("secret", "inspect", "vw"); code == 0 {
		t.Fatal("expected secret inspect without secret name to fail")
	}

	// secret set honors Sensitive=false and Pattern validation
	prompter.val = "vault.example.test"
	if code, _, errOut = runCLI("secret", "set", "vw", "vw_domain"); code != 0 {
		t.Fatalf("secret set valid value failed: code=%d stderr=%q", code, errOut)
	}
	if prompter.lastSens {
		t.Fatal("expected secret set to honor Sensitive=false from stack.toml")
	}
	prompter.val = "INVALID SPACE!"
	if code, _, _ = runCLI("secret", "set", "vw", "vw_domain"); code == 0 {
		t.Fatal("expected secret set to reject value failing stack.toml pattern")
	}

	// volume export & import
	archivePath := filepath.Join(t.TempDir(), "vol.tar")
	if code, _, errOut = runCLI("volume", "export", "vw", "vw_data", archivePath); code != 0 {
		t.Fatalf("volume export failed: code=%d stderr=%q", code, errOut)
	}
	if code, _, errOut = runCLI("volume", "import", "vw", "vw_data", archivePath); code != 0 {
		t.Fatalf("volume import failed: code=%d stderr=%q", code, errOut)
	}

	// update check --min-age-days -5 must fail instead of silently ignoring negative values
	if code, _, errOut = runCLI("update", "check", "--min-age-days", "-5"); code == 0 {
		t.Fatal("expected update check --min-age-days -5 to fail")
	} else if !strings.Contains(errOut, "non-negative") {
		t.Fatalf("expected non-negative error for --min-age-days -5, got: %q", errOut)
	}

	// update check --json with explicit stack name targets the stack even when mode = "none"
	code, out, errOut = runCLI("--json", "update", "check", "vw")
	if code != 0 {
		t.Fatalf("update check --json failed: code=%d stderr=%q", code, errOut)
	}
	if strings.Contains(out, "[INFO]") {
		t.Fatalf("update check --json leaked [INFO] to stdout: %q", out)
	}
	var updResults []updater.Result
	if err := json.Unmarshal([]byte(out), &updResults); err != nil || len(updResults) != 1 || updResults[0].Action != "would-update" {
		t.Fatalf("unexpected update check JSON: %s err=%v", out, err)
	}

	// self-build (and trailing arg rejection)
	if code, out, errOut = runCLI("self-build", "--skip-tests"); code != 0 || !strings.Contains(errOut, binPath) {
		t.Fatalf("self-build failed: code=%d out=%q stderr=%q", code, out, errOut)
	}
	if code, _, _ = runCLI("self-build", "extra"); code == 0 {
		t.Fatal("expected self-build with trailing arg to fail")
	}

	// doctor (and trailing arg rejection)
	if code, _, _ = runCLI("doctor", "extra"); code == 0 {
		t.Fatal("expected doctor with trailing arg to fail")
	}
	// doctor may report /dev/net/tun missing in sandbox, so just verify JSON output is valid.
	_, out, _ = runCLI("--json", "doctor")
	var docChecks []map[string]any
	if err := json.Unmarshal([]byte(out), &docChecks); err != nil || len(docChecks) == 0 {
		t.Fatalf("doctor --json emitted invalid JSON: %v\n%s", err, out)
	}

	// remove
	if code, _, errOut = runCLI("remove", "vw"); code != 0 {
		t.Fatalf("remove failed: code=%d stderr=%q", code, errOut)
	}
}

func TestSyncReexecsRebuiltBinaryAndCleanJSON(t *testing.T) {
	repo := makeTestRepo(t)
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	homeDir := t.TempDir()
	stateDir := t.TempDir()
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	varsPath := filepath.Join(t.TempDir(), "vars.toml")
	binPath := filepath.Join(t.TempDir(), "podctl")
	cfgContent := fmt.Sprintf("repo_path = %q\nstate_dir = %q\nvars_path = %q\nbin_path = %q\n", repo, stateDir, varsPath, binPath)
	if err := os.WriteFile(cfgPath, []byte(cfgContent), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Run("no Go change emits clean JSON on stdout", func(t *testing.T) {
		runner := &cliMockRunner{homeDir: homeDir, goChanged: false}
		var stdout, stderr bytes.Buffer
		app := &App{
			Runner:   runner,
			Selector: stubSelector{},
			Prompter: &staticPrompter{val: "vault.example.test"},
			Stdin:    strings.NewReader(""),
			Stdout:   &stdout,
			Stderr:   &stderr,
		}
		code := app.Run(context.Background(), []string{"--config", cfgPath, "--json", "sync"})
		if code != 0 {
			t.Fatalf("sync --json failed: code=%d stderr=%q", code, stderr.String())
		}
		if strings.Contains(stdout.String(), "[INFO]") {
			t.Fatalf("sync --json leaked [INFO] to stdout: %q", stdout.String())
		}
		if !strings.Contains(stderr.String(), "[INFO] Synced") {
			t.Fatalf("expected [INFO] Synced on stderr, got %q", stderr.String())
		}
		var report map[string]any
		if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
			t.Fatalf("sync --json emitted invalid JSON: %v\n%s", err, stdout.String())
		}
	})

	t.Run("Go change rebuilds and re-execs new binary", func(t *testing.T) {
		var reexecCall string
		base := &cliMockRunner{homeDir: homeDir, goChanged: true}
		runner := &cliMockRunner{
			homeDir:   homeDir,
			goChanged: true,
			runFn: func(ctx context.Context, opts execx.RunOptions, name string, args ...string) (execx.Result, error) {
				if name == binPath {
					reexecCall = name + " " + strings.Join(args, " ")
					if _, err := opts.Stdout.Write([]byte(`{"changes":[]}`)); err != nil {
						return execx.Result{}, err
					}
					return execx.Result{}, nil
				}
				return base.Run(ctx, opts, name, args...)
			},
		}

		var stdout, stderr bytes.Buffer
		app := &App{
			Runner:   runner,
			Selector: stubSelector{},
			Stdin:    strings.NewReader(""),
			Stdout:   &stdout,
			Stderr:   &stderr,
		}
		code := app.Run(context.Background(), []string{
			"--config", cfgPath,
			"--repo", repo,
			"--state-dir", stateDir,
			"--vars", varsPath,
			"--json",
			"sync", "--skip-tests", "--rootful", "vw",
		})
		if code != 0 {
			t.Fatalf("sync with Go change failed: code=%d stderr=%q", code, stderr.String())
		}
		if reexecCall == "" {
			t.Fatal("expected rebuilt binary to be executed")
		}
		for _, want := range []string{"--config " + cfgPath, "--repo " + repo, "--state-dir " + stateDir, "--vars " + varsPath, "--json", "apply", "--rootful", "vw"} {
			if !strings.Contains(reexecCall, want) {
				t.Fatalf("expected %q in reexec args, got: %s", want, reexecCall)
			}
		}
		var report map[string]any
		if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
			t.Fatalf("re-exec sync --json invalid JSON: %v\n%s", err, stdout.String())
		}
	})

	t.Run("stale running binary rebuilds even when repo rev is unchanged", func(t *testing.T) {
		origVersion := Version
		Version = "2026.12.22_1200-000000000000"
		t.Cleanup(func() { Version = origVersion })

		var reexecCall string
		base := &cliMockRunner{homeDir: homeDir, goChanged: false}
		runner := &cliMockRunner{
			homeDir:   homeDir,
			goChanged: false,
			runFn: func(ctx context.Context, opts execx.RunOptions, name string, args ...string) (execx.Result, error) {
				if name == "git" && len(args) >= 2 && args[0] == "rev-parse" {
					return execx.Result{Stdout: "1a59a2d34e0c1111111111111111111111111111\n"}, nil
				}
				if name == "git" && len(args) >= 4 && args[0] == "diff" && args[1] == "--name-only" && args[2] == "000000000000" {
					return execx.Result{Stdout: "internal/reconcile/reconcile.go\n"}, nil
				}
				if name == binPath {
					reexecCall = name + " " + strings.Join(args, " ")
					if _, err := opts.Stdout.Write([]byte(`{"changes":[]}`)); err != nil {
						return execx.Result{}, err
					}
					return execx.Result{}, nil
				}
				return base.Run(ctx, opts, name, args...)
			},
		}

		var stdout, stderr bytes.Buffer
		app := &App{
			Runner:   runner,
			Selector: stubSelector{},
			Stdin:    strings.NewReader(""),
			Stdout:   &stdout,
			Stderr:   &stderr,
		}
		code := app.Run(context.Background(), []string{"--config", cfgPath, "--json", "sync", "--skip-tests"})
		if code != 0 {
			t.Fatalf("stale-binary sync failed: code=%d stderr=%q", code, stderr.String())
		}
		if reexecCall == "" {
			t.Fatalf("expected stale binary to rebuild and re-exec, stderr=%q", stderr.String())
		}
	})

	t.Run("bare sync only reconciles installed stacks and skips uninstalled stacks", func(t *testing.T) {
		fjDir := filepath.Join(repo, "stacks", "fj")
		if err := os.MkdirAll(fjDir, 0o755); err != nil {
			t.Fatal(err)
		}
		fjToml := `name = "fj"
user = "fj"
primary_unit = "fj.service"
units = ["fj.container"]

[[secrets]]
name = "fj_ts_authkey"
prompt = "Tailscale auth key for fj"
sensitive = true
`
		if err := os.WriteFile(filepath.Join(fjDir, "stack.toml"), []byte(fjToml), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(fjDir, "fj.container"), []byte("[Container]\nImage=example/fj:1\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		// Install only vw first so stateDir contains vw.json but not fj.json.
		runner := &cliMockRunner{homeDir: homeDir, goChanged: false}
		var stdout, stderr bytes.Buffer
		app := &App{
			Runner:   runner,
			Selector: stubSelector{},
			Prompter: &staticPrompter{val: "vault.example.test"},
			Stdin:    strings.NewReader(""),
			Stdout:   &stdout,
			Stderr:   &stderr,
		}
		if code := app.Run(context.Background(), []string{"--config", cfgPath, "apply", "vw"}); code != 0 {
			t.Fatalf("initial apply vw failed: code=%d stderr=%q", code, stderr.String())
		}

		// Fail the test if bare sync prompts for fj_ts_authkey.
		stdout.Reset()
		stderr.Reset()
		app.Prompter = nil
		if code := app.Run(context.Background(), []string{"--config", cfgPath, "--json", "sync"}); code != 0 {
			t.Fatalf("bare sync failed: code=%d stderr=%q", code, stderr.String())
		}
		if _, err := os.Stat(filepath.Join(stateDir, "fj.json")); !os.IsNotExist(err) {
			t.Fatalf("bare sync must not install uninstalled stack fj (stat err=%v)", err)
		}
	})
}

func TestTTYPrompterRejectsDevNull(t *testing.T) {
	f, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatalf("open %s: %v", os.DevNull, err)
	}
	defer func() {
		// Ignore close error on read-only /dev/null descriptor.
		_ = f.Close()
	}()

	var errBuf bytes.Buffer
	p := &TTYPrompter{In: f, Err: &errBuf}
	if _, err := p.Prompt(context.Background(), "vw_secret", true); err == nil {
		t.Fatal("expected TTYPrompter to reject /dev/null via TCGETS")
	}
}

func openTestPTY(t *testing.T) (*os.File, *os.File) {
	t.Helper()
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		t.Fatalf("open /dev/ptmx: %v", err)
	}
	var unlock int32
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, master.Fd(), syscall.TIOCSPTLCK, uintptr(unsafe.Pointer(&unlock))); errno != 0 {
		// Ignore close error on error path cleanup.
		_ = master.Close()
		t.Fatalf("TIOCSPTLCK: %v", errno)
	}
	var ptyNum uint32
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, master.Fd(), syscall.TIOCGPTN, uintptr(unsafe.Pointer(&ptyNum))); errno != 0 {
		// Ignore close error on error path cleanup.
		_ = master.Close()
		t.Fatalf("TIOCGPTN: %v", errno)
	}
	slavePath := fmt.Sprintf("/dev/pts/%d", ptyNum)
	slave, err := os.OpenFile(slavePath, os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		// Ignore close error on error path cleanup.
		_ = master.Close()
		t.Fatalf("open %s: %v", slavePath, err)
	}
	t.Cleanup(func() {
		// Ignore close error on PTY slave during test cleanup.
		_ = slave.Close()
		// Ignore close error on PTY master during test cleanup.
		_ = master.Close()
	})
	return master, slave
}

func waitForEchoState(t *testing.T, fd uintptr, wantEnabled bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		term, err := getTermios(fd)
		if err != nil {
			t.Fatalf("getTermios: %v", err)
		}
		enabled := (term.Lflag & syscall.ECHO) != 0
		if enabled == wantEnabled {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for ECHO=%t", wantEnabled)
}

func TestTTYPrompterPTY(t *testing.T) {
	t.Run("sensitive prompt disables and restores ECHO", func(t *testing.T) {
		master, slave := openTestPTY(t)
		waitForEchoState(t, slave.Fd(), true)

		var errBuf bytes.Buffer
		p := &TTYPrompter{In: slave, Err: &errBuf}
		type promptResult struct {
			val string
			err error
		}
		resCh := make(chan promptResult, 1)
		go func() {
			v, err := p.Prompt(context.Background(), "api_token", true)
			resCh <- promptResult{val: v, err: err}
		}()

		waitForEchoState(t, slave.Fd(), false)
		if _, err := master.Write([]byte("s3cr3t-value\n")); err != nil {
			t.Fatalf("write to pty master: %v", err)
		}

		select {
		case res := <-resCh:
			if res.err != nil {
				t.Fatalf("Prompt returned error: %v", res.err)
			}
			if res.val != "s3cr3t-value" {
				t.Fatalf("got %q, want %q", res.val, "s3cr3t-value")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for Prompt to return")
		}

		waitForEchoState(t, slave.Fd(), true)
	})

	t.Run("sensitive prompt unblocks and restores ECHO on context cancel", func(t *testing.T) {
		_, slave := openTestPTY(t)
		waitForEchoState(t, slave.Fd(), true)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var errBuf bytes.Buffer
		p := &TTYPrompter{In: slave, Err: &errBuf}
		errCh := make(chan error, 1)
		go func() {
			_, err := p.Prompt(ctx, "api_token", true)
			errCh <- err
		}()

		waitForEchoState(t, slave.Fd(), false)
		cancel()

		select {
		case err := <-errCh:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("got err=%v, want context.Canceled", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for Prompt to abort on context cancel")
		}

		waitForEchoState(t, slave.Fd(), true)
	})

	t.Run("non-sensitive prompt reads line cleanly", func(t *testing.T) {
		master, slave := openTestPTY(t)
		var errBuf bytes.Buffer
		p := &TTYPrompter{In: slave, Err: &errBuf}
		type promptResult struct {
			val string
			err error
		}
		resCh := make(chan promptResult, 1)
		go func() {
			v, err := p.Prompt(context.Background(), "domain", false)
			resCh <- promptResult{val: v, err: err}
		}()

		if _, err := master.Write([]byte("vault.example.test\n")); err != nil {
			t.Fatalf("write to pty master: %v", err)
		}
		select {
		case res := <-resCh:
			if res.err != nil {
				t.Fatalf("Prompt returned error: %v", res.err)
			}
			if res.val != "vault.example.test" {
				t.Fatalf("got %q, want %q", res.val, "vault.example.test")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for non-sensitive Prompt")
		}
	})
}

func TestUpdateAllStacksSkipsUninstalledRemovedAndNonDelayed(t *testing.T) {
	repo := t.TempDir()
	writeStack := func(name, mode string) {
		t.Helper()
		dir := filepath.Join(repo, "stacks", name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		unit := "[Container]\nImage=docker.io/example/" + name + ":latest\n"
		if err := os.WriteFile(filepath.Join(dir, name+"-app.container"), []byte(unit), 0o644); err != nil {
			t.Fatal(err)
		}
		manifest := fmt.Sprintf(`
name = %q
user = %q
primary_unit = "%s-app.service"
units = ["%s-app.container"]

[update]
mode = %q
min_age_days = 7

[[update.images]]
repo = "docker.io/example/%s"
local_image = "localhost/%s:stable"
tag_pattern = "^[0-9]+\\.[0-9]+\\.[0-9]+$"
service = "%s-app.service"
`, name, name, name, name, mode, name, name, name)
		if err := os.WriteFile(filepath.Join(dir, "stack.toml"), []byte(manifest), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	writeStack("delayed-stack", "delayed")
	writeStack("uninstalled-stack", "delayed")
	writeStack("none-stack", "none")
	writeStack("podman-stack", "podman")

	stateDir := t.TempDir()
	varsPath := filepath.Join(t.TempDir(), "vars.toml")
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	cfgContent := fmt.Sprintf("repo_path = %q\nstate_dir = %q\nvars_path = %q\n", repo, stateDir, varsPath)
	if err := os.WriteFile(cfgPath, []byte(cfgContent), 0o644); err != nil {
		t.Fatal(err)
	}

	homeBase := t.TempDir()
	store := state.NewStore(stateDir)
	for i, entry := range []struct {
		name string
		mode string
	}{
		{"delayed-stack", "delayed"},
		{"none-stack", "none"},
		{"podman-stack", "podman"},
	} {
		uid := 1010 + i
		home := filepath.Join(homeBase, entry.name)
		if err := os.MkdirAll(home, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := store.Save(state.StackState{
			Stack:      entry.name,
			User:       entry.name,
			UID:        uid,
			GID:        uid,
			Home:       home,
			UpdateMode: entry.mode,
		}); err != nil {
			t.Fatal(err)
		}
	}

	tagged := make(map[string]bool)
	runner := &cliMockRunner{
		runFn: func(_ context.Context, _ execx.RunOptions, name string, args ...string) (execx.Result, error) {
			if name == "getent" && len(args) >= 2 {
				u := args[len(args)-1]
				if u == "uninstalled-stack" {
					return execx.Result{ExitCode: 2}, errors.New("exit status 2")
				}
				return execx.Result{
					Stdout: fmt.Sprintf("%s:x:1010:1010::%s:/usr/sbin/nologin\n", u, filepath.Join(homeBase, u)),
				}, nil
			}
			return execx.Result{}, nil
		},
		runAsUsrFn: func(_ context.Context, user execx.TargetUser, opts execx.RunOptions, name string, args ...string) (execx.Result, error) {
			if name == "podman" && len(args) > 0 {
				switch args[0] {
				case "tag":
					tagged[user.Name] = true
					return execx.Result{}, nil
				case "image":
					if tagged[user.Name] {
						return execx.Result{Stdout: "sha256:newid\n"}, nil
					}
					return execx.Result{ExitCode: 1}, errors.New("not found")
				}
			}
			if name == "bash" && len(args) >= 4 && args[0] == "-c" && opts.Stdin != nil {
				dst := args[3]
				if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
					return execx.Result{}, err
				}
				data, err := io.ReadAll(opts.Stdin)
				if err != nil {
					return execx.Result{}, err
				}
				if err := os.WriteFile(dst, data, 0o600); err != nil {
					return execx.Result{}, err
				}
			}
			return execx.Result{}, nil
		},
	}

	runCLI := func(args ...string) (int, string, string) {
		var stdout, stderr bytes.Buffer
		app := &App{
			Runner:   runner,
			Selector: stubSelector{},
			Stdin:    strings.NewReader(""),
			Stdout:   &stdout,
			Stderr:   &stderr,
		}
		fullArgs := append([]string{"--config", cfgPath}, args...)
		code := app.Run(context.Background(), fullArgs)
		return code, stdout.String(), stderr.String()
	}

	// All-stacks check skips uninstalled, none, and podman stacks. Only delayed-stack runs.
	code, out, errOut := runCLI("--json", "update", "check")
	if code != 0 {
		t.Fatalf("update check failed: code=%d stderr=%q", code, errOut)
	}
	var results []updater.Result
	if err := json.Unmarshal([]byte(out), &results); err != nil {
		t.Fatalf("parse update check JSON: %v\n%s", err, out)
	}
	if len(results) != 1 || results[0].Stack != "delayed-stack" {
		t.Fatalf("expected only delayed-stack, got %+v", results)
	}

	// All-stacks run also skips uninstalled, none, and podman stacks.
	code, out, errOut = runCLI("--json", "update", "run")
	if code != 0 {
		t.Fatalf("update run failed: code=%d stderr=%q", code, errOut)
	}
	results = nil
	if err := json.Unmarshal([]byte(out), &results); err != nil {
		t.Fatalf("parse update run JSON: %v\n%s", err, out)
	}
	if len(results) != 1 || results[0].Stack != "delayed-stack" {
		t.Fatalf("expected only delayed-stack on run, got %+v", results)
	}

	// Explicit named stack still targets none-stack and podman-stack directly.
	code, out, errOut = runCLI("--json", "update", "check", "none-stack", "podman-stack")
	if code != 0 {
		t.Fatalf("explicit update check failed: code=%d stderr=%q", code, errOut)
	}
	results = nil
	if err := json.Unmarshal([]byte(out), &results); err != nil {
		t.Fatalf("parse explicit update check JSON: %v\n%s", err, out)
	}
	if len(results) != 2 {
		t.Fatalf("expected 2 explicit results, got %+v", results)
	}

	// After removing delayed-stack state, all-stacks update run skips it and emits empty results.
	if err := store.Delete("delayed-stack"); err != nil {
		t.Fatal(err)
	}
	code, out, errOut = runCLI("--json", "update", "run")
	if code != 0 {
		t.Fatalf("update run after removal failed: code=%d stderr=%q", code, errOut)
	}
	results = nil
	if err := json.Unmarshal([]byte(out), &results); err != nil {
		t.Fatalf("parse update run after removal JSON: %v\n%s", err, out)
	}
	if len(results) != 0 {
		t.Fatalf("expected 0 results after delayed-stack removal, got %+v", results)
	}
}

func TestCLIImagePrune(t *testing.T) {
	repo := t.TempDir()
	for _, name := range []string{"caddy", "vw"} {
		dir := filepath.Join(repo, "stacks", name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		unit := "[Container]\nImage=docker.io/example/" + name + ":latest\n"
		if err := os.WriteFile(filepath.Join(dir, name+".container"), []byte(unit), 0o644); err != nil {
			t.Fatal(err)
		}
		manifest := fmt.Sprintf("name = %q\nuser = %q\nprimary_unit = \"%s.service\"\nunits = [\"%s.container\"]\n", name, name, name, name)
		if err := os.WriteFile(filepath.Join(dir, "stack.toml"), []byte(manifest), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	stateDir := t.TempDir()
	varsPath := filepath.Join(t.TempDir(), "vars.toml")
	if err := os.WriteFile(cfgPath, []byte(fmt.Sprintf("repo_path = %q\nstate_dir = %q\nvars_path = %q\n", repo, stateDir, varsPath)), 0o644); err != nil {
		t.Fatal(err)
	}

	newRunner := func() *cliMockRunner {
		return &cliMockRunner{
			runFn: func(_ context.Context, _ execx.RunOptions, name string, args ...string) (execx.Result, error) {
				if name == "getent" && len(args) >= 2 {
					u := args[len(args)-1]
					return execx.Result{Stdout: fmt.Sprintf("%s:x:1001:1001::/home/%s:/usr/sbin/nologin\n", u, u)}, nil
				}
				return execx.Result{}, nil
			},
			runAsUsrFn: func(_ context.Context, user execx.TargetUser, _ execx.RunOptions, name string, args ...string) (execx.Result, error) {
				if name == "podman" && len(args) >= 2 && args[0] == "image" && args[1] == "prune" {
					if user.Name == "caddy" {
						return execx.Result{Stdout: "sha256:1111\nsha256:2222\n"}, nil
					}
					return execx.Result{Stdout: "sha256:3333\n"}, nil
				}
				return execx.Result{}, nil
			},
		}
	}

	t.Run("image prune -a -f across all stacks table and JSON", func(t *testing.T) {
		r := newRunner()
		var stdout, stderr bytes.Buffer
		app := &App{Runner: r, Stdout: &stdout, Stderr: &stderr}

		if code := app.Run(context.Background(), []string{"--config", cfgPath, "image", "prune", "-a", "-f"}); code != 0 {
			t.Fatalf("image prune -a -f failed (code=%d): %s", code, stderr.String())
		}
		if !strings.Contains(stdout.String(), "STACK") || !strings.Contains(stdout.String(), "caddy") || !strings.Contains(stdout.String(), "vw") {
			t.Fatalf("unexpected table output:\n%s", stdout.String())
		}
		joined := strings.Join(r.calls, "\n")
		if !strings.Contains(joined, "[caddy] podman image prune --all --force") || !strings.Contains(joined, "[vw] podman image prune --all --force") {
			t.Fatalf("expected prune --all --force on both stacks, got:\n%s", joined)
		}

		stdout.Reset()
		stderr.Reset()
		if code := app.Run(context.Background(), []string{"--config", cfgPath, "--json", "image", "prune", "--all", "--force", "vw"}); code != 0 {
			t.Fatalf("--json image prune failed (code=%d): %s", code, stderr.String())
		}
		var got []fleet.ImagePruneResult
		if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
			t.Fatalf("parse image prune JSON: %v\n%s", err, stdout.String())
		}
		if len(got) != 1 || got[0].Stack != "vw" || len(got[0].Removed) != 1 {
			t.Fatalf("unexpected JSON results: %+v", got)
		}
	})

	t.Run("image prune without -f prompts and respects answer", func(t *testing.T) {
		r := newRunner()
		var stdout, stderr bytes.Buffer
		app := &App{
			Runner:   r,
			Prompter: &staticPrompter{val: "n"},
			Stdout:   &stdout,
			Stderr:   &stderr,
		}
		if code := app.Run(context.Background(), []string{"--config", cfgPath, "image", "prune", "-a"}); code != 0 {
			t.Fatalf("canceled prune should exit 0, got %d: %s", code, stderr.String())
		}
		if strings.Contains(strings.Join(r.calls, "\n"), "podman image prune") {
			t.Fatalf("canceled prune must not call podman: %v", r.calls)
		}

		stdout.Reset()
		stderr.Reset()
		app.Prompter = &staticPrompter{val: "y"}
		if code := app.Run(context.Background(), []string{"--config", cfgPath, "image", "prune"}); code != 0 {
			t.Fatalf("confirmed prune failed (code=%d): %s", code, stderr.String())
		}
		joined := strings.Join(r.calls, "\n")
		if !strings.Contains(joined, "[caddy] podman image prune --force") || strings.Contains(joined, "--all") {
			t.Fatalf("expected prune --force without --all, got:\n%s", joined)
		}
	})

	t.Run("validation and help errors", func(t *testing.T) {
		r := newRunner()
		var stdout, stderr bytes.Buffer
		app := &App{Runner: r, Stdout: &stdout, Stderr: &stderr}

		if code := app.Run(context.Background(), []string{"--config", cfgPath, "image", "--help"}); code != 0 {
			t.Fatalf("expected exit 0 for image --help, got %d", code)
		}
		if code := app.Run(context.Background(), []string{"--config", cfgPath, "image", "prune", "--help"}); code != 0 {
			t.Fatalf("expected exit 0 for image prune --help, got %d", code)
		}
		if code := app.Run(context.Background(), []string{"--config", cfgPath, "image"}); code == 0 {
			t.Fatal("expected error for missing image subcommand")
		}
		if code := app.Run(context.Background(), []string{"--config", cfgPath, "image", "bogus"}); code == 0 {
			t.Fatal("expected error for unknown image subcommand")
		}
		if code := app.Run(context.Background(), []string{"--config", cfgPath, "image", "prune", "-a", "-f", "unknown"}); code == 0 {
			t.Fatal("expected error for unknown stack")
		}
		if code := app.Run(context.Background(), []string{"--config", cfgPath, "image", "prune", "-a"}); code == 0 {
			t.Fatal("expected error when -f omitted and prompter is nil")
		}
	})
}

func TestNewDefaultApp(t *testing.T) {
	app := NewDefaultApp()
	if app == nil {
		t.Fatal("NewDefaultApp returned nil")
	}
	if app.Runner == nil {
		t.Fatal("expected non-nil Runner")
	}
	if app.Selector == nil {
		t.Fatal("expected non-nil Selector")
	}
	if app.ModuleSelector == nil {
		t.Fatal("expected non-nil ModuleSelector")
	}
	if app.Prompter == nil {
		t.Fatal("expected non-nil Prompter")
	}
	if app.Stdin == nil {
		t.Fatal("expected non-nil Stdin")
	}
	if app.Stdout == nil {
		t.Fatal("expected non-nil Stdout")
	}
	if app.Stderr == nil {
		t.Fatal("expected non-nil Stderr")
	}
}

func TestSecretSetNilPrompterFailsClosed(t *testing.T) {
	repo := makeTestRepo(t)
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(cfgPath, []byte(fmt.Sprintf("repo_path = %q\nstate_dir = %q\nvars_path = %q\n", repo, t.TempDir(), filepath.Join(t.TempDir(), "vars.toml"))), 0o644); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	app := &App{
		Runner: &cliMockRunner{},
		Stdout: &stdout,
		Stderr: &stderr,
	}
	code := app.Run(context.Background(), []string{"--config", cfgPath, "secret", "set", "vw", "vw_domain"})
	if code == 0 {
		t.Fatal("expected secret set with nil prompter to fail")
	}
	if !strings.Contains(stderr.String(), "secret set requires an interactive prompter") {
		t.Fatalf("unexpected stderr: %q", stderr.String())
	}
}

type majorUpgradeSelector struct {
	called bool
}

func (s *majorUpgradeSelector) SelectEligible(_ context.Context, _ string, _ string, _ time.Duration, _ time.Time) (oci.Candidate, error) {
	s.called = true
	return oci.Candidate{
		Tag:           "1.32.0",
		Digest:        "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		NewerMajorTag: "2.0.0",
	}, nil
}

func TestUpdateRejectsUnsafeNonRootfulUser(t *testing.T) {
	repo := makeTestRepo(t)
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(cfgPath, []byte(fmt.Sprintf("repo_path = %q\nstate_dir = %q\nvars_path = %q\n", repo, t.TempDir(), filepath.Join(t.TempDir(), "vars.toml"))), 0o644); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name      string
		passwdRow string
		wantErr   string
	}{
		{
			name:      "uid_zero",
			passwdRow: "vw:x:0:0::/home/vw:/usr/sbin/nologin\n",
			wantErr:   "must not have UID 0",
		},
		{
			name:      "unsafe_root_home",
			passwdRow: "vw:x:1001:1001::/:/usr/sbin/nologin\n",
			wantErr:   "home directory must not be root",
		},
	}

	for _, tc := range cases {
		for _, sub := range []string{"check", "run"} {
			t.Run(tc.name+"_"+sub, func(t *testing.T) {
				sel := &majorUpgradeSelector{}
				runner := &cliMockRunner{
					runFn: func(_ context.Context, _ execx.RunOptions, name string, args ...string) (execx.Result, error) {
						if name == "getent" && len(args) >= 2 && args[len(args)-1] == "vw" {
							return execx.Result{Stdout: tc.passwdRow}, nil
						}
						return execx.Result{}, nil
					},
				}
				var stdout, stderr bytes.Buffer
				app := &App{
					Runner:   runner,
					Selector: sel,
					Stdout:   &stdout,
					Stderr:   &stderr,
				}
				code := app.Run(context.Background(), []string{"--config", cfgPath, "update", sub, "vw"})
				if code == 0 {
					t.Fatalf("expected update %s to fail for %s", sub, tc.name)
				}
				if !strings.Contains(stderr.String(), tc.wantErr) {
					t.Fatalf("expected stderr to contain %q, got %q", tc.wantErr, stderr.String())
				}
				if sel.called {
					t.Fatalf("expected selector not to run when user validation fails")
				}
			})
		}
	}
}

func TestUpdateMajorUpgradeVisibility(t *testing.T) {
	repo := makeTestRepo(t)
	homeDir := t.TempDir()
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(cfgPath, []byte(fmt.Sprintf("repo_path = %q\nstate_dir = %q\nvars_path = %q\n", repo, t.TempDir(), filepath.Join(t.TempDir(), "vars.toml"))), 0o644); err != nil {
		t.Fatal(err)
	}

	newRunner := func() *cliMockRunner {
		tagged := false
		return &cliMockRunner{
			homeDir: homeDir,
			runAsUsrFn: func(_ context.Context, _ execx.TargetUser, opts execx.RunOptions, name string, args ...string) (execx.Result, error) {
				if name == "podman" && len(args) > 0 {
					switch args[0] {
					case "tag":
						tagged = true
						return execx.Result{}, nil
					case "image":
						if tagged {
							return execx.Result{Stdout: "sha256:newid\n"}, nil
						}
						return execx.Result{ExitCode: 1}, errors.New("not found")
					}
				}
				if name == "bash" && len(args) >= 4 && args[0] == "-c" && opts.Stdin != nil {
					dst := args[3]
					if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
						return execx.Result{}, err
					}
					data, err := io.ReadAll(opts.Stdin)
					if err != nil {
						return execx.Result{}, err
					}
					if err := os.WriteFile(dst, data, 0o600); err != nil {
						return execx.Result{}, err
					}
				}
				return execx.Result{}, nil
			},
		}
	}

	for _, sub := range []string{"check", "run"} {
		t.Run("text_"+sub, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			app := &App{
				Runner:   newRunner(),
				Selector: &majorUpgradeSelector{},
				Stdout:   &stdout,
				Stderr:   &stderr,
			}
			code := app.Run(context.Background(), []string{"--config", cfgPath, "update", sub, "vw"})
			if code != 0 {
				t.Fatalf("update %s failed: code=%d stderr=%q", sub, code, stderr.String())
			}
			out := stdout.String()
			for _, want := range []string{"NEWER_MAJOR", "vw-vw.service", "1.32.0", "2.0.0"} {
				if !strings.Contains(out, want) {
					t.Fatalf("expected %q in update %s table output:\n%s", want, sub, out)
				}
			}
		})

		t.Run("json_"+sub, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			app := &App{
				Runner:   newRunner(),
				Selector: &majorUpgradeSelector{},
				Stdout:   &stdout,
				Stderr:   &stderr,
			}
			code := app.Run(context.Background(), []string{"--config", cfgPath, "--json", "update", sub, "vw"})
			if code != 0 {
				t.Fatalf("update %s --json failed: code=%d stderr=%q", sub, code, stderr.String())
			}
			var results []updater.Result
			if err := json.Unmarshal(stdout.Bytes(), &results); err != nil {
				t.Fatalf("unmarshal update %s JSON: %v\n%s", sub, err, stdout.String())
			}
			if len(results) != 1 || results[0].NewerMajorTag != "2.0.0" {
				t.Fatalf("expected NewerMajorTag=2.0.0, got %+v", results)
			}
		})
	}
}

func TestCLIStatusAndPSMissingContainers(t *testing.T) {
	tmp := t.TempDir()
	repo := filepath.Join(tmp, "repo")
	stackDir := filepath.Join(repo, "stacks", "gw")
	if err := os.MkdirAll(stackDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stackDir, "gw.pod"), []byte("[Pod]\nPodName=gw\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stackDir, "gw-ts.container"), []byte("[Container]\nContainerName=gw-ts\nImage=ghcr.io/tailscale/tailscale:stable\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stackDir, "gw-caddy.container"), []byte("[Container]\nContainerName=gw-caddy\nImage=localhost/caddy-cloudflare:latest\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	manifest := `name = "gw"
user = "gw"
primary_unit = "gw-pod.service"
units = ["gw.pod", "gw-ts.container", "gw-caddy.container"]

[update]
mode = "none"
`
	if err := os.WriteFile(filepath.Join(stackDir, "stack.toml"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	unappliedDir := filepath.Join(repo, "stacks", "notify")
	if err := os.MkdirAll(unappliedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(unappliedDir, "notify.container"), []byte("[Container]\nImage=notify:1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(unappliedDir, "stack.toml"), []byte("name = \"notify\"\nuser = \"notify\"\nprimary_unit = \"notify.service\"\nunits = [\"notify.container\"]\n[update]\nmode = \"none\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	stateDir := filepath.Join(tmp, "state")
	if err := state.NewStore(stateDir).Save(state.StackState{Stack: "gw", User: "gw"}); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(tmp, "config.toml")
	cfgData := fmt.Sprintf("repo_path = %q\nstate_dir = %q\nvars_path = %q\n", repo, stateDir, filepath.Join(tmp, "vars.toml"))
	if err := os.WriteFile(cfgPath, []byte(cfgData), 0o644); err != nil {
		t.Fatal(err)
	}

	r := &cliMockRunner{
		runFn: func(_ context.Context, _ execx.RunOptions, name string, args ...string) (execx.Result, error) {
			if name == "getent" && len(args) >= 2 && args[len(args)-1] == "gw" {
				return execx.Result{Stdout: fmt.Sprintf("gw:x:1001:1001::%s:/usr/sbin/nologin\n", filepath.Join(tmp, "homes", "gw"))}, nil
			}
			return execx.Result{ExitCode: 2}, errors.New("exit status 2")
		},
		runAsUsrFn: func(_ context.Context, _ execx.TargetUser, _ execx.RunOptions, name string, args ...string) (execx.Result, error) {
			if name == "podman" && len(args) > 0 && args[0] == "ps" {
				return execx.Result{Stdout: `[{"Id":"111111111111aaaa","Names":["gw-ts"],"State":"running","Status":"Up 2h","Image":"ghcr.io/tailscale/tailscale:stable"}]`}, nil
			}
			if name == "systemctl" && strings.Contains(strings.Join(args, " "), "show") {
				return execx.Result{Stdout: "active\nrunning\n"}, nil
			}
			return execx.Result{}, nil
		},
	}

	var statusOut, statusErr bytes.Buffer
	app := &App{Runner: r, Stdout: &statusOut, Stderr: &statusErr}
	if code := app.Run(context.Background(), []string{"--config", cfgPath, "status"}); code != 0 {
		t.Fatalf("status failed: code=%d stderr=%q", code, statusErr.String())
	}
	for _, want := range []string{"STATE", "CONTAINERS", "gw", "1/2", "notify", "not-applied"} {
		if !strings.Contains(statusOut.String(), want) {
			t.Fatalf("expected %q in status output:\n%s", want, statusOut.String())
		}
	}
	if strings.Contains(statusOut.String(), "gw-pod.service") {
		t.Fatalf("did not expect UNIT column in status output:\n%s", statusOut.String())
	}

	var psOut, psErr bytes.Buffer
	app = &App{Runner: r, Stdout: &psOut, Stderr: &psErr}
	if code := app.Run(context.Background(), []string{"--config", cfgPath, "ps"}); code != 0 {
		t.Fatalf("ps failed: code=%d stderr=%q", code, psErr.String())
	}
	for _, want := range []string{"UNIT", "gw-ts.service", "gw-ts", "running", "gw-caddy.service", "gw-caddy", "missing", "not running", "localhost/caddy-cloudflare:latest"} {
		if !strings.Contains(psOut.String(), want) {
			t.Fatalf("expected %q in ps output:\n%s", want, psOut.String())
		}
	}
}
