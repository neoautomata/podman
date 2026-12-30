package reconcile

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/podctl/podctl/internal/config"
	"github.com/podctl/podctl/internal/execx"
	"github.com/podctl/podctl/internal/state"
	"github.com/podctl/podctl/internal/sysuser"
)

type mapPrompter struct {
	values map[string]string
}

func (m mapPrompter) Prompt(_ context.Context, label string, _ bool) (string, error) {
	key := strings.SplitN(label, " ", 2)[0]
	if v, ok := m.values[key]; ok {
		return v, nil
	}
	return "", fmt.Errorf("unexpected prompt: %s", label)
}

type mockReconcileRunner struct {
	calls             []string
	homesDir          string
	users             map[string]execx.TargetUser
	secrets           map[string]map[string]string
	activeUnits       map[string]bool
	validateFail      bool
	validateFailFor   map[string]bool
	reloadFailFor     map[string]bool
	catFailUnit       string
	startFailUnit     string
	userdelFail       bool
	resticInspectFail bool
	getentErrFor      map[string]error
	missingBins       map[string]bool
}

func newMockReconcileRunner(homesDir string) *mockReconcileRunner {
	return &mockReconcileRunner{
		homesDir:        homesDir,
		users:           make(map[string]execx.TargetUser),
		secrets:         make(map[string]map[string]string),
		activeUnits:     make(map[string]bool),
		validateFailFor: make(map[string]bool),
		reloadFailFor:   make(map[string]bool),
		getentErrFor:    make(map[string]error),
		missingBins:     make(map[string]bool),
	}
}

func (m *mockReconcileRunner) LookPath(file string) (string, error) {
	if m.missingBins[file] {
		return "", errors.New("executable not found")
	}
	return "/usr/bin/" + file, nil
}

func (m *mockReconcileRunner) Run(ctx context.Context, opts execx.RunOptions, name string, args ...string) (execx.Result, error) {
	return m.execCmd(ctx, execx.TargetUser{Name: "root", UID: 0}, opts, name, args...)
}

func (m *mockReconcileRunner) RunAsUser(ctx context.Context, user execx.TargetUser, opts execx.RunOptions, name string, args ...string) (execx.Result, error) {
	return m.execCmd(ctx, user, opts, name, args...)
}

func (m *mockReconcileRunner) execCmd(ctx context.Context, user execx.TargetUser, opts execx.RunOptions, name string, args ...string) (execx.Result, error) {
	m.calls = append(m.calls, fmt.Sprintf("[%s] %s %s", user.Name, name, strings.Join(args, " ")))

	switch name {
	case "getent":
		uname := args[len(args)-1]
		if err, ok := m.getentErrFor[uname]; ok {
			return execx.Result{ExitCode: 1}, err
		}
		u, ok := m.users[uname]
		if !ok {
			return execx.Result{ExitCode: 2}, errors.New("exit 2")
		}
		return execx.Result{Stdout: fmt.Sprintf("%s:x:%d:%d::%s:/usr/sbin/nologin\n", u.Name, u.UID, u.GID, u.Home)}, nil

	case "userdel":
		if m.userdelFail {
			return execx.Result{ExitCode: 8}, errors.New("user is currently used by process")
		}
		return execx.Result{}, nil

	case "id":
		uname := args[len(args)-1]
		return execx.Result{Stdout: uname + "\n"}, nil

	case "useradd":
		uname := args[len(args)-1]
		home := filepath.Join(m.homesDir, uname)
		if err := os.MkdirAll(home, 0o755); err != nil {
			return execx.Result{ExitCode: 1}, err
		}
		uid := 1001 + len(m.users)
		m.users[uname] = execx.TargetUser{Name: uname, UID: uid, GID: uid, Home: home}
		return execx.Result{}, nil

	case "passwd", "usermod", "loginctl":
		if name == "loginctl" && len(args) > 0 && args[0] == "show-user" {
			return execx.Result{Stdout: "yes\n"}, nil
		}
		return execx.Result{}, nil

	case "bash":
		// Execute the real unprivileged file-write helper locally for test fidelity.
		osRunner := execx.NewOSRunner()
		return osRunner.Run(ctx, opts, "bash", args...)

	case "chmod", "rm":
		osRunner := execx.NewOSRunner()
		return osRunner.Run(ctx, opts, name, args...)

	case "podman":
		if len(args) >= 4 && args[0] == "secret" && args[1] == "inspect" && args[2] == "--" {
			if m.secrets[user.Name] != nil {
				if _, ok := m.secrets[user.Name][args[3]]; ok {
					return execx.Result{}, nil
				}
			}
			return execx.Result{ExitCode: 1, Stderr: "Error: no such secret\n"}, errors.New("no such secret")
		}
		if len(args) >= 4 && args[0] == "secret" && args[1] == "create" && args[2] == "--" {
			if m.secrets[user.Name] == nil {
				m.secrets[user.Name] = make(map[string]string)
			}
			valBytes, err := io.ReadAll(opts.Stdin)
			if err != nil {
				return execx.Result{ExitCode: 1}, err
			}
			m.secrets[user.Name][args[3]] = string(valBytes)
			return execx.Result{}, nil
		}
		if len(args) >= 3 && args[0] == "exec" && args[2] == "validate" {
			if m.validateFail || m.validateFailFor[user.Name+":"+args[1]] {
				return execx.Result{ExitCode: 1}, errors.New("invalid caddy config")
			}
			return execx.Result{}, nil
		}
		if len(args) >= 3 && args[0] == "exec" && args[2] == "reload" {
			if m.reloadFailFor[user.Name+":"+args[1]] {
				return execx.Result{ExitCode: 1}, errors.New("reload failed")
			}
			return execx.Result{}, nil
		}
		return execx.Result{}, nil

	case "restic-ops":
		if m.resticInspectFail {
			return execx.Result{ExitCode: 1}, errors.New("restic-ops inspect failed")
		}
		return execx.Result{}, nil

	case "systemctl":
		sub := args[0]
		if sub == "--user" {
			sub = args[1]
		}
		unit := args[len(args)-1]
		key := user.Name + ":" + unit
		switch sub {
		case "cat":
			if m.catFailUnit != "" && (m.catFailUnit == unit || m.catFailUnit == key) {
				return execx.Result{ExitCode: 1}, errors.New("unit not found")
			}
			return execx.Result{}, nil
		case "is-active":
			if m.activeUnits[key] {
				return execx.Result{}, nil
			}
			return execx.Result{ExitCode: 3}, errors.New("inactive")
		case "is-enabled":
			return execx.Result{ExitCode: 1}, errors.New("disabled")
		case "start", "restart", "reload-or-restart":
			if m.startFailUnit != "" && (m.startFailUnit == unit || m.startFailUnit == key) {
				return execx.Result{ExitCode: 1}, errors.New("start failed")
			}
			m.activeUnits[key] = true
			return execx.Result{}, nil
		case "stop":
			m.activeUnits[key] = false
			return execx.Result{}, nil
		default:
			return execx.Result{}, nil
		}
	}
	return execx.Result{}, nil
}

func buildTestRepo(t *testing.T) string {
	t.Helper()
	repo := t.TempDir()

	// Stack 1: caddy (drop receiver + template)
	caddyDir := filepath.Join(repo, "stacks", "caddy")
	mustMkdir(t, filepath.Join(caddyDir, "templates"))
	mustWrite(t, filepath.Join(caddyDir, "caddy.container"), "[Container]\nImage=docker.io/library/caddy:2\nPull=missing\n")
	mustWrite(t, filepath.Join(caddyDir, "templates", "Caddyfile.tmpl"), "import /etc/caddy/sites.d/*.caddy\n# owner={{.User}}\n")
	mustWrite(t, filepath.Join(caddyDir, "stack.toml"), `
name = "caddy"
primary_unit = "caddy.service"
units = ["caddy.container"]

[[templates]]
src = "templates/Caddyfile.tmpl"
dest = "config/Caddyfile"
mode = "0644"

[drop_slots.sites]
dir = "config/sites.d"
file_mode = "0644"
validate_cmd = ["podman", "exec", "caddy", "validate"]
reload_cmd = ["podman", "exec", "caddy", "reload"]

[update]
mode = "none"
`)

	// Stack 2: vw (drop provider + secret + host_var + delayed updater)
	vwDir := filepath.Join(repo, "stacks", "vw")
	mustMkdir(t, filepath.Join(vwDir, "drops"))
	mustWrite(t, filepath.Join(vwDir, "vw.pod"), "[Pod]\nPodName=vw\n")
	mustWrite(t, filepath.Join(vwDir, "vw-vw.container"), "[Container]\nImage=docker.io/vaultwarden/server:latest\nPull=missing\nPod=vw.pod\n")
	mustWrite(t, filepath.Join(vwDir, "drops", "10-vw.caddy.tmpl"), "{{.HostVars.public_host}} {\n  reverse_proxy vw:80\n}\n")
	mustWrite(t, filepath.Join(vwDir, "stack.toml"), `
name = "vw"
primary_unit = "vw-pod.service"
units = ["vw.pod", "vw-vw.container"]

[[secrets]]
name = "vw_admin_token"
prompt = "Admin token"
sensitive = true

[[host_vars]]
name = "public_host"
prompt = "Public hostname"
sensitive = false

[[drops]]
target_stack = "caddy"
slot = "sites"
filename = "10-vw.caddy"
src = "drops/10-vw.caddy.tmpl"

[update]
mode = "delayed"
min_age_days = 7

[[update.images]]
repo = "docker.io/vaultwarden/server"
local_image = "docker.io/vaultwarden/server:latest"
tag_pattern = '^[0-9]+\.[0-9]+\.[0-9]+$'
service = "vw-vw.service"
`)

	return repo
}

func TestApplyCrossStackDropsRollbackPruneAndRemove(t *testing.T) {
	repo := buildTestRepo(t)
	tmp := t.TempDir()
	homes := filepath.Join(tmp, "homes")
	stateDir := filepath.Join(tmp, "state")
	varsPath := filepath.Join(tmp, "vars.toml")
	systemdDir := filepath.Join(tmp, "systemd")

	runner := newMockReconcileRunner(homes)
	prov := &sysuser.Provisioner{
		Runner:     runner,
		SubUIDFile: filepath.Join(tmp, "subuid"),
		SubGIDFile: filepath.Join(tmp, "subgid"),
	}
	var out bytes.Buffer
	eng := &Engine{
		Runner:      runner,
		Provisioner: prov,
		StateStore:  state.NewStore(stateDir),
		Prompter: mapPrompter{values: map[string]string{
			"vw_admin_token": "super-secret-token",
			"public_host":    "vault.example.test",
		}},
		Out: &out,
	}

	stacks, err := config.DiscoverStacks(repo)
	if err != nil {
		t.Fatalf("DiscoverStacks: %v", err)
	}

	// 1. Dry-run diff must not create files.
	diffRep, err := eng.Apply(context.Background(), stacks, allStackNames(stacks), Options{
		DryRun:     true,
		BinPath:    "/usr/local/bin/podctl",
		VarsPath:   varsPath,
		SystemdDir: systemdDir,
	})
	if err != nil || len(diffRep.Changes) == 0 {
		t.Fatalf("DryRun failed: rep=%+v err=%v", diffRep, err)
	}
	if _, err := os.Stat(homes); err == nil {
		t.Fatal("DryRun must not create user home directories")
	}

	// 2. Real apply provisions caddy + vw, renders template + cross-stack drop, validates & reloads caddy.
	rep, err := eng.Apply(context.Background(), stacks, allStackNames(stacks), Options{
		BinPath:    "/usr/local/bin/podctl",
		VarsPath:   varsPath,
		SystemdDir: systemdDir,
	})
	if err != nil {
		t.Fatalf("Apply failed: %v", err)
	}
	if len(rep.Changes) == 0 {
		t.Fatal("expected file changes on initial apply")
	}

	// Check host-wide delayed updater units installed in opts.SystemdDir and enabled as root.
	sysTimerPath := filepath.Join(systemdDir, "podctl-update.timer")
	if _, err := os.Stat(sysTimerPath); err != nil {
		t.Fatalf("expected system timer at %s: %v", sysTimerPath, err)
	}
	if _, err := os.Stat(filepath.Join(systemdDir, "podctl-update.service")); err != nil {
		t.Fatalf("expected system service in %s: %v", systemdDir, err)
	}
	if !strings.Contains(strings.Join(runner.calls, "\n"), "[root] systemctl enable --now podctl-update.timer") {
		t.Fatalf("expected system systemctl enable for podctl-update.timer:\n%s", strings.Join(runner.calls, "\n"))
	}

	// Check caddy template and dropped vw snippet inside caddy's home.
	caddyFile := filepath.Join(homes, "caddy", "config", "Caddyfile")
	caddyBytes, err := os.ReadFile(caddyFile)
	if err != nil || !strings.Contains(string(caddyBytes), "# owner=caddy") {
		t.Fatalf("unexpected Caddyfile: %q err=%v", string(caddyBytes), err)
	}
	dropFile := filepath.Join(homes, "caddy", "config", "sites.d", "10-vw.caddy")
	dropBytes, err := os.ReadFile(dropFile)
	if err != nil || !strings.Contains(string(dropBytes), "vault.example.test") {
		t.Fatalf("unexpected drop snippet: %q err=%v", string(dropBytes), err)
	}

	// Check secret was streamed into vw's secret store.
	if runner.secrets["vw"]["vw_admin_token"] != "super-secret-token" {
		t.Fatalf("secret not created: %+v", runner.secrets)
	}

	// Check caddy validate + reload were called.
	joinedCalls := strings.Join(runner.calls, "\n")
	if !strings.Contains(joinedCalls, "[caddy] podman exec caddy validate") ||
		!strings.Contains(joinedCalls, "[caddy] podman exec caddy reload") {
		t.Fatalf("expected caddy validate and reload in calls:\n%s", joinedCalls)
	}

	// 3. Validate failure on updated drop must revert snippet to previous content and skip reload.
	mustWrite(t, filepath.Join(repo, "stacks", "vw", "drops", "10-vw.caddy.tmpl"), "BROKEN SYNTAX\n")
	runner.validateFail = true
	runner.calls = nil
	if _, err := eng.Apply(context.Background(), stacks, []string{"vw"}, Options{
		BinPath:    "/usr/local/bin/podctl",
		VarsPath:   varsPath,
		SystemdDir: systemdDir,
	}); err == nil {
		t.Fatal("expected error when caddy validate fails")
	}
	rolledBack, err := os.ReadFile(dropFile)
	if err != nil || !strings.Contains(string(rolledBack), "vault.example.test") {
		t.Fatalf("expected drop snippet rolled back to original, got %q err=%v", string(rolledBack), err)
	}
	if strings.Contains(strings.Join(runner.calls, "\n"), "podman exec caddy reload") {
		t.Fatal("must not call caddy reload after validate failure")
	}

	// 4. Switch vw to --update-mode podman: injects AutoUpdate=registry and removes podctl-update.timer.
	runner.validateFail = false
	mustWrite(t, filepath.Join(repo, "stacks", "vw", "drops", "10-vw.caddy.tmpl"), "{{.HostVars.public_host}} {\n  reverse_proxy vw:80\n}\n")
	runner.calls = nil
	if _, err := eng.Apply(context.Background(), stacks, []string{"vw"}, Options{
		UpdateModeOver: "podman",
		BinPath:        "/usr/local/bin/podctl",
		VarsPath:       varsPath,
		SystemdDir:     systemdDir,
	}); err != nil {
		t.Fatalf("Apply --update-mode podman failed: %v", err)
	}
	installedCtr, err := os.ReadFile(filepath.Join(homes, "vw", ".config", "containers", "systemd", "vw-vw.container"))
	if err != nil || !strings.Contains(string(installedCtr), "AutoUpdate=registry") {
		t.Fatalf("expected AutoUpdate=registry in vw-vw.container, got:\n%s", string(installedCtr))
	}
	podmanCalls := strings.Join(runner.calls, "\n")
	if !strings.Contains(podmanCalls, "[root] systemctl disable --now podctl-update.timer") {
		t.Fatalf("expected host-wide podctl-update.timer disabled after mode switch:\n%s", podmanCalls)
	}
	if !strings.Contains(podmanCalls, "[vw] systemctl --user enable --now podman-auto-update.timer") {
		t.Fatalf("expected podman-auto-update.timer enabled:\n%s", podmanCalls)
	}
	if _, err := os.Stat(sysTimerPath); !os.IsNotExist(err) {
		t.Fatalf("expected system timer removed after mode switch, err=%v", err)
	}

	// 5. Remove vw: deletes units and cross-stack drop, and reloads caddy.
	runner.calls = nil
	if err := eng.Remove(context.Background(), stacks, "vw", false); err != nil {
		t.Fatalf("Remove vw failed: %v", err)
	}
	if _, err := os.Stat(dropFile); !os.IsNotExist(err) {
		t.Fatalf("expected cross-stack drop %s removed, err=%v", dropFile, err)
	}
	if !strings.Contains(strings.Join(runner.calls, "\n"), "[caddy] podman exec caddy reload") {
		t.Fatal("expected caddy reload after removing vw drops")
	}
}

func TestOrphanDropPruneReceiverLookupStateStagingAndModePreserve(t *testing.T) {
	repo := buildTestRepo(t)
	tmp := t.TempDir()
	homes := filepath.Join(tmp, "homes")
	stateDir := filepath.Join(tmp, "state")
	varsPath := filepath.Join(tmp, "vars.toml")
	systemdDir := filepath.Join(tmp, "systemd")

	runner := newMockReconcileRunner(homes)
	prov := &sysuser.Provisioner{
		Runner:     runner,
		SubUIDFile: filepath.Join(tmp, "subuid"),
		SubGIDFile: filepath.Join(tmp, "subgid"),
	}
	var out bytes.Buffer
	store := state.NewStore(stateDir)
	eng := &Engine{
		Runner:      runner,
		Provisioner: prov,
		StateStore:  store,
		Prompter: mapPrompter{values: map[string]string{
			"vw_admin_token": "super-secret-token",
			"public_host":    "vault.example.test",
		}},
		Out: &out,
	}

	stacks, err := config.DiscoverStacks(repo)
	if err != nil {
		t.Fatalf("DiscoverStacks: %v", err)
	}

	// Initial apply of both caddy and vw.
	if _, err := eng.Apply(context.Background(), stacks, allStackNames(stacks), Options{
		BinPath:    "/usr/local/bin/podctl",
		VarsPath:   varsPath,
		SystemdDir: systemdDir,
	}); err != nil {
		t.Fatalf("initial Apply failed: %v", err)
	}

	// Tighten existing drop file mode to 0600 and verify rollback preserves 0600 even though slot.FileMode is 0644.
	dropFile := filepath.Join(homes, "caddy", "config", "sites.d", "10-vw.caddy")
	if err := os.Chmod(dropFile, 0o600); err != nil {
		t.Fatalf("chmod dropFile: %v", err)
	}
	mustWrite(t, filepath.Join(repo, "stacks", "vw", "drops", "10-vw.caddy.tmpl"), "INVALID\n")
	runner.validateFail = true
	if _, err := eng.Apply(context.Background(), stacks, []string{"vw"}, Options{
		BinPath:    "/usr/local/bin/podctl",
		VarsPath:   varsPath,
		SystemdDir: systemdDir,
	}); err == nil {
		t.Fatal("expected validate failure")
	}
	info, err := os.Stat(dropFile)
	if err != nil {
		t.Fatalf("stat rolled-back dropFile: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("expected rolled-back drop mode 0600, got %04o", info.Mode().Perm())
	}

	// Remove the drop from vw manifest and apply ONLY vw (receiver caddy is NOT in filter).
	stacks["vw"].Drops = nil
	runner.calls = nil
	runner.validateFail = true
	if _, err := eng.Apply(context.Background(), stacks, []string{"vw"}, Options{
		BinPath:    "/usr/local/bin/podctl",
		VarsPath:   varsPath,
		SystemdDir: systemdDir,
	}); err == nil {
		t.Fatal("expected validate failure on orphan drop prune")
	}
	// Verify validate ran as caddy (NOT root).
	calls := strings.Join(runner.calls, "\n")
	if !strings.Contains(calls, "[caddy] podman exec caddy validate") {
		t.Fatalf("expected validate to run as caddy, got:\n%s", calls)
	}
	if strings.Contains(calls, "[root] podman exec caddy") {
		t.Fatalf("validate must never run as root:\n%s", calls)
	}
	// Verify drop file was restored with 0600 AND state/vw.json still tracks the drop (not corrupted).
	restoredInfo, err := os.Stat(dropFile)
	if err != nil {
		t.Fatalf("expected orphaned drop restored on rollback: %v", err)
	}
	if restoredInfo.Mode().Perm() != 0o600 {
		t.Fatalf("expected restored orphan drop mode 0600, got %04o", restoredInfo.Mode().Perm())
	}
	vwState, err := store.Load("vw")
	if err != nil || vwState == nil {
		t.Fatalf("load vw state: %v", err)
	}
	foundDropInState := false
	for _, f := range vwState.Files {
		if f.Path == dropFile {
			foundDropInState = true
			break
		}
	}
	if !foundDropInState {
		t.Fatalf("state/vw.json lost drop entry after rollback: %+v", vwState.Files)
	}

	// Now let validation succeed and confirm reload runs as caddy and state drops the file.
	runner.validateFail = false
	runner.calls = nil
	if _, err := eng.Apply(context.Background(), stacks, []string{"vw"}, Options{
		BinPath:    "/usr/local/bin/podctl",
		VarsPath:   varsPath,
		SystemdDir: systemdDir,
	}); err != nil {
		t.Fatalf("orphan drop prune apply failed: %v", err)
	}
	okCalls := strings.Join(runner.calls, "\n")
	if !strings.Contains(okCalls, "[caddy] podman exec caddy reload") {
		t.Fatalf("expected reload as caddy, got:\n%s", okCalls)
	}
	if _, err := os.Stat(dropFile); !os.IsNotExist(err) {
		t.Fatalf("expected orphaned drop removed, err=%v", err)
	}
}

func TestTemplateOnChangeReloadAndRemoveAbsentStack(t *testing.T) {
	repo := buildTestRepo(t)
	tmp := t.TempDir()
	homes := filepath.Join(tmp, "homes")
	stateDir := filepath.Join(tmp, "state")
	varsPath := filepath.Join(tmp, "vars.toml")
	systemdDir := filepath.Join(tmp, "systemd")

	runner := newMockReconcileRunner(homes)
	prov := &sysuser.Provisioner{
		Runner:     runner,
		SubUIDFile: filepath.Join(tmp, "subuid"),
		SubGIDFile: filepath.Join(tmp, "subgid"),
	}
	var out bytes.Buffer
	eng := &Engine{
		Runner:      runner,
		Provisioner: prov,
		StateStore:  state.NewStore(stateDir),
		Prompter: mapPrompter{values: map[string]string{
			"vw_admin_token": "super-secret-token",
			"public_host":    "vault.example.test",
		}},
		Out: &out,
	}

	stacks, err := config.DiscoverStacks(repo)
	if err != nil {
		t.Fatalf("DiscoverStacks: %v", err)
	}
	// Configure caddy template with on_change = "reload".
	stacks["caddy"].Templates[0].OnChange = "reload"

	if _, err := eng.Apply(context.Background(), stacks, []string{"caddy"}, Options{
		BinPath:    "/usr/local/bin/podctl",
		VarsPath:   varsPath,
		SystemdDir: systemdDir,
	}); err != nil {
		t.Fatalf("initial caddy Apply failed: %v", err)
	}

	// Update only the reload template and re-apply caddy.
	mustWrite(t, filepath.Join(repo, "stacks", "caddy", "templates", "Caddyfile.tmpl"),
		"import /etc/caddy/sites.d/*.caddy\n# owner={{.User}} updated\n")
	runner.calls = nil
	if _, err := eng.Apply(context.Background(), stacks, []string{"caddy"}, Options{
		BinPath:    "/usr/local/bin/podctl",
		VarsPath:   varsPath,
		SystemdDir: systemdDir,
	}); err != nil {
		t.Fatalf("reload caddy Apply failed: %v", err)
	}
	reloadCalls := strings.Join(runner.calls, "\n")
	if !strings.Contains(reloadCalls, "[caddy] systemctl --user reload-or-restart caddy.service") {
		t.Fatalf("expected reload-or-restart on on_change=reload template, got:\n%s", reloadCalls)
	}
	if strings.Contains(reloadCalls, "[caddy] systemctl --user restart caddy.service") {
		t.Fatalf("must not restart when only reload template changed:\n%s", reloadCalls)
	}

	// Apply vw in podman mode, then Remove vw when allStacks does NOT contain vw.
	if _, err := eng.Apply(context.Background(), stacks, []string{"vw"}, Options{
		UpdateModeOver: "podman",
		BinPath:        "/usr/local/bin/podctl",
		VarsPath:       varsPath,
		SystemdDir:     systemdDir,
	}); err != nil {
		t.Fatalf("vw podman Apply failed: %v", err)
	}

	runner.calls = nil
	absentStacks := map[string]*config.Stack{"caddy": stacks["caddy"]}
	if err := eng.Remove(context.Background(), absentStacks, "vw", false); err != nil {
		t.Fatalf("Remove absent stack failed: %v", err)
	}
	rmCalls := strings.Join(runner.calls, "\n")
	if !strings.Contains(rmCalls, "[vw] systemctl --user stop vw-pod.service") {
		t.Fatalf("expected Remove to stop StartUnits from prevState:\n%s", rmCalls)
	}
	if !strings.Contains(rmCalls, "[root] systemctl disable --now podctl-update-vw.timer") {
		t.Fatalf("expected Remove to disable system podctl-update-vw.timer:\n%s", rmCalls)
	}
	if !strings.Contains(rmCalls, "[vw] systemctl --user disable --now podman-auto-update.timer") {
		t.Fatalf("expected Remove to disable podman-auto-update.timer:\n%s", rmCalls)
	}
}

func mustMkdir(t *testing.T, p string) {
	t.Helper()
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatal(err)
	}
}

func mustWrite(t *testing.T, p, content string) {
	t.Helper()
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestApplyRealGWAndVWStacks(t *testing.T) {
	repoRoot := filepath.Join("..", "..")
	stacks, err := config.DiscoverStacks(repoRoot)
	if err != nil {
		t.Fatalf("DiscoverStacks failed: %v", err)
	}

	tmp := t.TempDir()
	homes := filepath.Join(tmp, "homes")
	stateDir := filepath.Join(tmp, "state")
	varsPath := filepath.Join(tmp, "vars.toml")
	sysDir := filepath.Join(tmp, "systemd")
	nftDir := filepath.Join(tmp, "nftables.d")

	runner := newMockReconcileRunner(homes)
	prov := &sysuser.Provisioner{
		Runner:     runner,
		SubUIDFile: filepath.Join(tmp, "subuid"),
		SubGIDFile: filepath.Join(tmp, "subgid"),
	}
	var out bytes.Buffer
	eng := &Engine{
		Runner:      runner,
		Provisioner: prov,
		StateStore:  state.NewStore(stateDir),
		Prompter: mapPrompter{values: map[string]string{
			"gw_ts_authkey":            "tskey-gw",
			"gw_cloudflare_api_token":  "cf-token",
			"gw_google_client_id":      "google-id",
			"gw_google_client_secret":  "google-secret",
			"gw_jwt_shared_key":        "jwt-key",
			"admin_email":              "admin@example.test",
			"base_domain":              "example.test",
			"site_domain":              "home.example.test",
			"tailnet_domain":           "tail0000.ts.net",
			"gw_tailscale_ip":          "100.64.0.10",
			"parent_emails_regex":      "^parent@example\\.test$",
			"kid_emails_regex":         "^kid@example\\.test$",
			"trusted_proxies":          "100.64.0.0/10 192.168.1.0/24",
			"local_ip_cidrs":           "192.168.1.0/24 10.0.0.0/8",
			"remote_ip_cidrs":          "100.64.0.0/10",
			"vw_ts_authkey":            "tskey-vw",
			"vw_admin_token":           "vw-admin",
			"vw_domain":                "https://vw.home.example.test",
			"pm_ts_authkey":            "tskey-pm",
			"pm_android_keystore_pass": "ks-pass",
			"pm_android_key_alias":     "phonemon",
			"pm_android_key_pass":      "key-pass",
			"phone_mon_repo":           "/opt/src/phone_mon",
			"android_keystore_path":    "/etc/phonemon/release.keystore",
			"brd_ts_authkey":           "tskey-brd",
			"brd_repo":                 "/opt/src/brd",
			"mt_ts_authkey":            "tskey-mt",
			"moneytracker_repo":        "/opt/src/moneytracker",
			"iot_ts_authkey":           "tskey-iot",
			"iot_z2m_mqtt_password":    "mqtt-secret",
			"zigbee_device":            "/dev/serial/by-id/usb-test-zigbee",
			"vmetrics_ts_authkey":      "tskey-vmetrics",
			"notify_ts_authkey":        "tskey-notify",
			"fj_ts_authkey":            "tskey-fj",
			"immich_ts_authkey":        "tskey-immich",
			"immich_db_password":       "immichdbpass123",
			"data_dir":                 "/mnt/immich-data",
		}},
		Out: &out,
	}

	resticDir := filepath.Join(tmp, "restic", "conf.d")
	if err := os.MkdirAll(resticDir, 0o755); err != nil {
		t.Fatalf("mkdir resticDir: %v", err)
	}
	udevDir := filepath.Join(tmp, "udev", "rules.d")
	backupBase := filepath.Join(tmp, "podctl-backups")
	if _, err := eng.Apply(context.Background(), stacks, allStackNames(stacks), Options{
		BinPath:       "/usr/local/bin/podctl",
		VarsPath:      varsPath,
		SystemdDir:    sysDir,
		NftablesDir:   nftDir,
		UdevRulesDir:  udevDir,
		ResticConfDir: resticDir,
		BackupBaseDir: backupBase,
	}); err != nil {
		t.Fatalf("Apply real gw+vw failed: %v", err)
	}
	for _, dropIn := range []string{"podctl-brd.toml", "podctl-fj.toml", "podctl-gw.toml", "podctl-immich.toml", "podctl-iot.toml", "podctl-mt.toml", "podctl-notify.toml", "podctl-pm.toml", "podctl-vmetrics.toml", "podctl-vw.toml"} {
		if _, err := os.Stat(filepath.Join(resticDir, dropIn)); err != nil {
			t.Fatalf("expected restic-ops drop-in %s created: %v", dropIn, err)
		}
	}

	// Verify nftables ruleset includes both prerouting and local output redirects.
	nftBytes, err := os.ReadFile(filepath.Join(nftDir, "podctl-gw.nft"))
	if err != nil {
		t.Fatalf("read nftables ruleset: %v", err)
	}
	nftText := string(nftBytes)
	for _, want := range []string{
		"table inet podctl_gw",
		"tcp dport 80 redirect to :8080",
		"tcp dport 443 redirect to :8443",
		"fib daddr type local tcp dport 80 redirect to :8080",
		"fib daddr type local tcp dport 443 redirect to :8443",
	} {
		if !strings.Contains(nftText, want) {
			t.Fatalf("expected %q in nftables ruleset:\n%s", want, nftText)
		}
	}

	nftSvcBytes, err := os.ReadFile(filepath.Join(sysDir, "podctl-nft-gw.service"))
	if err != nil || !strings.Contains(string(nftSvcBytes), "podctl-gw.nft") {
		t.Fatalf("unexpected podctl-nft-gw.service:\n%s\nerr=%v", string(nftSvcBytes), err)
	}

	joinedCalls := strings.Join(runner.calls, "\n")
	if !strings.Contains(joinedCalls, "[root] systemctl enable --now podctl-nft-gw.service") {
		t.Fatalf("expected podctl-nft-gw.service enabled in:\n%s", joinedCalls)
	}
	udevBytes, err := os.ReadFile(filepath.Join(udevDir, "90-podctl-iot.rules"))
	if err != nil {
		t.Fatalf("read 90-podctl-iot.rules: %v", err)
	}
	if !strings.Contains(string(udevBytes), `SYMLINK=="serial/by-id/usb-test-zigbee", OWNER="iot", MODE="0660"`) {
		t.Fatalf("unexpected 90-podctl-iot.rules:\n%s", string(udevBytes))
	}
	if !strings.Contains(joinedCalls, "[root] udevadm control --reload-rules") {
		t.Fatalf("expected udevadm reload in:\n%s", joinedCalls)
	}

	// Verify installed Containerfiles and rendered Quadlet .container units (without .tmpl suffix).
	caddyCF, err := os.ReadFile(filepath.Join(homes, "gw", ".config", "containers", "systemd", "caddy-custom.containerfile"))
	if err != nil || !strings.Contains(string(caddyCF), "ARG CADDY_VERSION=") {
		t.Fatalf("unexpected caddy-custom.containerfile:\n%s\nerr=%v", string(caddyCF), err)
	}
	caddyCtr, err := os.ReadFile(filepath.Join(homes, "gw", ".config", "containers", "systemd", "gw-caddy.container"))
	if err != nil || !strings.Contains(string(caddyCtr), `Environment="LOCAL_IP_CIDRS=192.168.1.0/24 10.0.0.0/8"`) || strings.Contains(string(caddyCtr), "caddy-custom-build.service") {
		t.Fatalf("unexpected gw-caddy.container:\n%s\nerr=%v", string(caddyCtr), err)
	}
	dnsCtr, err := os.ReadFile(filepath.Join(homes, "gw", ".config", "containers", "systemd", "gw-dns.container"))
	if err != nil || !strings.Contains(string(dnsCtr), "Pull=never") || strings.Contains(string(dnsCtr), "gw-dns-build.service") {
		t.Fatalf("unexpected gw-dns.container:\n%s\nerr=%v", string(dnsCtr), err)
	}

	// Verify Corefile rendered domain escape and preserved CoreDNS {{ .Name }} template syntax.
	corefile, err := os.ReadFile(filepath.Join(homes, "gw", "config", "Corefile"))
	if err != nil {
		t.Fatalf("read Corefile: %v", err)
	}
	coreText := string(corefile)
	if !strings.Contains(coreText, `match "^.+\.home\.example\.test\.$"`) || !strings.Contains(coreText, `answer "{{ .Name }} 60 IN A 100.64.0.10"`) || !strings.Contains(coreText, "tail0000.ts.net {") {
		t.Fatalf("unexpected Corefile:\n%s", coreText)
	}
	caddyResolv, err := os.ReadFile(filepath.Join(homes, "gw", "config", "caddy-resolv.conf"))
	if err != nil || !strings.Contains(string(caddyResolv), "nameserver 127.0.0.1") {
		t.Fatalf("unexpected caddy-resolv.conf:\n%s\nerr=%v", string(caddyResolv), err)
	}

	// Verify fj rendered container and dropped HTTP, L4, portal link, and gw.pod.d snippets.
	fjCtr, err := os.ReadFile(filepath.Join(homes, "fj", ".config", "containers", "systemd", "fj-fj.container"))
	if err != nil || !strings.Contains(string(fjCtr), `Environment="FORGEJO__server__ROOT_URL=https://fj.home.example.test/"`) {
		t.Fatalf("unexpected fj-fj.container:\n%s\nerr=%v", string(fjCtr), err)
	}
	fjDrop, err := os.ReadFile(filepath.Join(homes, "gw", "config", "services", "fj.caddy"))
	if err != nil || !strings.Contains(string(fjDrop), "@fj host fj.{$SITE_DOMAIN}") {
		t.Fatalf("unexpected fj.caddy drop:\n%s\nerr=%v", string(fjDrop), err)
	}
	fjL4Drop, err := os.ReadFile(filepath.Join(homes, "gw", "config", "l4-services", "fj.caddy"))
	if err != nil || !strings.Contains(string(fjL4Drop), "proxy fj.{$TAILNET_DOMAIN}:3522") {
		t.Fatalf("unexpected fj l4-services drop:\n%s\nerr=%v", string(fjL4Drop), err)
	}
	fjPodDrop, err := os.ReadFile(filepath.Join(homes, "gw", ".config", "containers", "systemd", "gw.pod.d", "fj.conf"))
	if err != nil || !strings.Contains(string(fjPodDrop), "PublishPort=3522:3522") {
		t.Fatalf("unexpected fj gw.pod.d drop:\n%s\nerr=%v", string(fjPodDrop), err)
	}

	// Verify immich rendered container and dropped service and portal-link snippets.
	immichCtr, err := os.ReadFile(filepath.Join(homes, "immich", ".config", "containers", "systemd", "immich-server.container"))
	if err != nil || !strings.Contains(string(immichCtr), "Volume=/mnt/immich-data:/data") {
		t.Fatalf("unexpected immich-server.container:\n%s\nerr=%v", string(immichCtr), err)
	}
	immichDrop, err := os.ReadFile(filepath.Join(homes, "gw", "config", "services", "immich.caddy"))
	if err != nil || !strings.Contains(string(immichDrop), `^CN=immich\.home\.example\.test(,|$)`) {
		t.Fatalf("unexpected immich.caddy drop:\n%s\nerr=%v", string(immichDrop), err)
	}
	immichLinksDrop, err := os.ReadFile(filepath.Join(homes, "gw", "config", "portal-links", "immich.caddy"))
	if err != nil || !strings.Contains(string(immichLinksDrop), `ui link "Immich"`) {
		t.Fatalf("unexpected immich portal-links drop:\n%s\nerr=%v", string(immichLinksDrop), err)
	}

	// Verify vw dropped into gw/config/services/vw.caddy and gw/config/portal-links/vw.caddy.
	vwDrop, err := os.ReadFile(filepath.Join(homes, "gw", "config", "services", "vw.caddy"))
	if err != nil || !strings.Contains(string(vwDrop), "@vw host vw.{$SITE_DOMAIN}") {
		t.Fatalf("unexpected vw.caddy drop:\n%s\nerr=%v", string(vwDrop), err)
	}
	vwLinksDrop, err := os.ReadFile(filepath.Join(homes, "gw", "config", "portal-links", "vw.caddy"))
	if err != nil || !strings.Contains(string(vwLinksDrop), `ui link "VaultWarden"`) {
		t.Fatalf("unexpected vw portal-links drop:\n%s\nerr=%v", string(vwLinksDrop), err)
	}
	vmDBUnit, err := os.ReadFile(filepath.Join(homes, "vmetrics", ".config", "containers", "systemd", "vmetrics-db.container"))
	if err != nil || !strings.Contains(string(vmDBUnit), "Volume="+filepath.Join(homes, "vmetrics", "config", "scrape-config.yaml")+":/scrape.yaml:ro,Z") {
		t.Fatalf("unexpected vmetrics-db.container:\n%s\nerr=%v", string(vmDBUnit), err)
	}
	vmDrop, err := os.ReadFile(filepath.Join(homes, "gw", "config", "services", "vmetrics.caddy"))
	if err != nil || !strings.Contains(string(vmDrop), "@grafana host grafana.{$SITE_DOMAIN}") {
		t.Fatalf("unexpected vmetrics.caddy drop:\n%s\nerr=%v", string(vmDrop), err)
	}
	vmLinksDrop, err := os.ReadFile(filepath.Join(homes, "gw", "config", "portal-links", "vmetrics.caddy"))
	if err != nil || !strings.Contains(string(vmLinksDrop), `ui link "Grafana"`) {
		t.Fatalf("unexpected vmetrics portal-links drop:\n%s\nerr=%v", string(vmLinksDrop), err)
	}
	if !strings.Contains(joinedCalls, "[gw] podman exec gw-caddy caddy validate --config /etc/caddy/Caddyfile") ||
		!strings.Contains(joinedCalls, "[gw] podman exec gw-caddy caddy reload --config /etc/caddy/Caddyfile") {
		t.Fatalf("expected gw-caddy validate and reload in:\n%s", joinedCalls)
	}
}

func buildMultiReceiverRepo(t *testing.T) string {
	t.Helper()
	repo := t.TempDir()

	for _, name := range []string{"proxy-a", "proxy-b"} {
		dir := filepath.Join(repo, "stacks", name)
		mustMkdir(t, dir)
		mustWrite(t, filepath.Join(dir, name+".container"), "[Container]\nImage=docker.io/library/caddy:2\nPull=missing\n")
		mustWrite(t, filepath.Join(dir, "stack.toml"), fmt.Sprintf(`
name = %q
primary_unit = "%s.service"
units = ["%s.container"]

[drop_slots.sites]
dir = "config/sites.d"
file_mode = "0644"
validate_cmd = ["podman", "exec", %q, "validate"]
reload_cmd = ["podman", "exec", %q, "reload"]

[update]
mode = "none"
`, name, name, name, name, name))
	}

	appDir := filepath.Join(repo, "stacks", "app")
	mustMkdir(t, filepath.Join(appDir, "drops"))
	mustWrite(t, filepath.Join(appDir, "app.container"), "[Container]\nImage=docker.io/library/alpine:3\nPull=missing\n")
	mustWrite(t, filepath.Join(appDir, "drops", "a.caddy"), "a.example.test { respond \"ok\" }\n")
	mustWrite(t, filepath.Join(appDir, "drops", "b.caddy"), "b.example.test { respond \"ok\" }\n")
	mustWrite(t, filepath.Join(appDir, "stack.toml"), `
name = "app"
primary_unit = "app.service"
units = ["app.container"]

[[drops]]
target_stack = "proxy-a"
slot = "sites"
filename = "10-app.caddy"
src = "drops/a.caddy"

[[drops]]
target_stack = "proxy-b"
slot = "sites"
filename = "10-app.caddy"
src = "drops/b.caddy"

[update]
mode = "none"
`)
	return repo
}

func TestMultiSlotValidationFailureRevertsAllReceivers(t *testing.T) {
	repo := buildMultiReceiverRepo(t)
	tmp := t.TempDir()
	homes := filepath.Join(tmp, "homes")
	stateDir := filepath.Join(tmp, "state")
	varsPath := filepath.Join(tmp, "vars.toml")
	systemdDir := filepath.Join(tmp, "systemd")

	runner := newMockReconcileRunner(homes)
	runner.validateFailFor["proxy-b:proxy-b"] = true
	store := state.NewStore(stateDir)
	var out bytes.Buffer
	eng := &Engine{
		Runner: runner,
		Provisioner: &sysuser.Provisioner{
			Runner:     runner,
			SubUIDFile: filepath.Join(tmp, "subuid"),
			SubGIDFile: filepath.Join(tmp, "subgid"),
		},
		StateStore: store,
		Out:        &out,
	}

	stacks, err := config.DiscoverStacks(repo)
	if err != nil {
		t.Fatalf("DiscoverStacks: %v", err)
	}

	_, err = eng.Apply(context.Background(), stacks, allStackNames(stacks), Options{
		BinPath:    "/usr/local/bin/podctl",
		VarsPath:   varsPath,
		SystemdDir: systemdDir,
	})
	if err == nil {
		t.Fatal("expected validation failure for proxy-b")
	}

	// Neither proxy-a nor proxy-b may be reloaded when any slot fails validation.
	joinedCalls := strings.Join(runner.calls, "\n")
	if strings.Contains(joinedCalls, "podman exec proxy-a reload") || strings.Contains(joinedCalls, "podman exec proxy-b reload") {
		t.Fatalf("must not reload any receiver when validation fails:\n%s", joinedCalls)
	}
	// Rollback must run in reverse order of mutation (proxy-b before proxy-a).
	rmB := strings.Index(joinedCalls, "[proxy-b] rm -f --")
	rmA := strings.Index(joinedCalls, "[proxy-a] rm -f --")
	if rmB < 0 || rmA < 0 || rmB > rmA {
		t.Fatalf("expected reverse-order drop rollback (proxy-b before proxy-a) in:\n%s", joinedCalls)
	}

	// Both drops must be reverted (removed because they did not exist before).
	for _, name := range []string{"proxy-a", "proxy-b"} {
		dropPath := filepath.Join(homes, name, "config", "sites.d", "10-app.caddy")
		if _, statErr := os.Stat(dropPath); !os.IsNotExist(statErr) {
			t.Fatalf("expected drop %s reverted, stat err=%v", dropPath, statErr)
		}
		stState, loadErr := store.Load(name)
		if loadErr != nil || stState == nil {
			t.Fatalf("expected committed state for %s preserved, err=%v", name, loadErr)
		}
	}

	// App state must have its committed unit file and must NOT record reverted drops.
	appState, err := store.Load("app")
	if err != nil || appState == nil {
		t.Fatalf("expected interim state for app preserved, err=%v", err)
	}
	for _, f := range appState.Files {
		if f.TargetStack != "" {
			t.Fatalf("reverted drop must not be recorded in app state: %+v", f)
		}
	}

	// Error log must use ASD-STE100 wording.
	if !strings.Contains(out.String(), "Reverting drop changes.") {
		t.Fatalf("expected 'Reverting drop changes.' in output, got:\n%s", out.String())
	}
}

func TestReloadFailureRevertsAllDrops(t *testing.T) {
	repo := buildMultiReceiverRepo(t)
	tmp := t.TempDir()
	homes := filepath.Join(tmp, "homes")
	stateDir := filepath.Join(tmp, "state")
	varsPath := filepath.Join(tmp, "vars.toml")
	systemdDir := filepath.Join(tmp, "systemd")

	runner := newMockReconcileRunner(homes)
	runner.reloadFailFor["proxy-b:proxy-b"] = true
	store := state.NewStore(stateDir)
	eng := &Engine{
		Runner: runner,
		Provisioner: &sysuser.Provisioner{
			Runner:     runner,
			SubUIDFile: filepath.Join(tmp, "subuid"),
			SubGIDFile: filepath.Join(tmp, "subgid"),
		},
		StateStore: store,
		Out:        &bytes.Buffer{},
	}

	stacks, err := config.DiscoverStacks(repo)
	if err != nil {
		t.Fatalf("DiscoverStacks: %v", err)
	}

	if _, err := eng.Apply(context.Background(), stacks, allStackNames(stacks), Options{
		BinPath:    "/usr/local/bin/podctl",
		VarsPath:   varsPath,
		SystemdDir: systemdDir,
	}); err == nil {
		t.Fatal("expected reload failure for proxy-b")
	}

	for _, name := range []string{"proxy-a", "proxy-b"} {
		dropPath := filepath.Join(homes, name, "config", "sites.d", "10-app.caddy")
		if _, statErr := os.Stat(dropPath); !os.IsNotExist(statErr) {
			t.Fatalf("expected drop %s reverted after reload failure, stat err=%v", dropPath, statErr)
		}
	}
}

func TestApplyNoStartSkipsDropValidationAndReload(t *testing.T) {
	repo := buildTestRepo(t)
	tmp := t.TempDir()
	homes := filepath.Join(tmp, "homes")
	stateDir := filepath.Join(tmp, "state")
	varsPath := filepath.Join(tmp, "vars.toml")
	systemdDir := filepath.Join(tmp, "systemd")

	runner := newMockReconcileRunner(homes)
	// Simulate the receiver container not existing yet when --no-start is used.
	runner.validateFail = true
	store := state.NewStore(stateDir)
	var out bytes.Buffer
	eng := &Engine{
		Runner: runner,
		Provisioner: &sysuser.Provisioner{
			Runner:     runner,
			SubUIDFile: filepath.Join(tmp, "subuid"),
			SubGIDFile: filepath.Join(tmp, "subgid"),
		},
		StateStore: store,
		Prompter: mapPrompter{values: map[string]string{
			"vw_admin_token": "super-secret-token",
			"public_host":    "vault.example.test",
		}},
		Out: &out,
	}

	stacks, err := config.DiscoverStacks(repo)
	if err != nil {
		t.Fatalf("DiscoverStacks: %v", err)
	}

	if _, err := eng.Apply(context.Background(), stacks, allStackNames(stacks), Options{
		BinPath:    "/usr/local/bin/podctl",
		VarsPath:   varsPath,
		SystemdDir: systemdDir,
		NoStart:    true,
	}); err != nil {
		t.Fatalf("Apply with NoStart failed: %v", err)
	}

	dropFile := filepath.Join(homes, "caddy", "config", "sites.d", "10-vw.caddy")
	if _, statErr := os.Stat(dropFile); statErr != nil {
		t.Fatalf("expected staged drop %s to exist after --no-start, err=%v", dropFile, statErr)
	}
	vwState, err := store.Load("vw")
	if err != nil || vwState == nil {
		t.Fatalf("expected vw state persisted after --no-start, err=%v", err)
	}
	for _, call := range runner.calls {
		if strings.Contains(call, "validate") || strings.Contains(call, "reload") && !strings.Contains(call, "daemon-reload") {
			t.Fatalf("did not expect validate or reload call during --no-start, saw: %s", call)
		}
	}
	if !strings.Contains(out.String(), "Skipping drop validation and reload") {
		t.Fatalf("expected warning in output, got: %s", out.String())
	}
}

func TestMidApplyFailureRevertsDropsAndPreservesEarlierState(t *testing.T) {
	for _, tc := range []struct {
		name      string
		failCat   bool
		failStart bool
	}{
		{name: "systemctl_cat_failure", failCat: true},
		{name: "reconcile_services_failure", failStart: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := buildTestRepo(t)
			tmp := t.TempDir()
			homes := filepath.Join(tmp, "homes")
			stateDir := filepath.Join(tmp, "state")
			varsPath := filepath.Join(tmp, "vars.toml")
			systemdDir := filepath.Join(tmp, "systemd")

			runner := newMockReconcileRunner(homes)
			if tc.failCat {
				runner.catFailUnit = "vw:vw-pod.service"
			}
			if tc.failStart {
				runner.startFailUnit = "vw:vw-pod.service"
			}
			store := state.NewStore(stateDir)
			eng := &Engine{
				Runner: runner,
				Provisioner: &sysuser.Provisioner{
					Runner:     runner,
					SubUIDFile: filepath.Join(tmp, "subuid"),
					SubGIDFile: filepath.Join(tmp, "subgid"),
				},
				StateStore: store,
				Prompter: mapPrompter{values: map[string]string{
					"vw_admin_token": "super-secret-token",
					"public_host":    "vault.example.test",
				}},
				Out: &bytes.Buffer{},
			}

			stacks, err := config.DiscoverStacks(repo)
			if err != nil {
				t.Fatalf("DiscoverStacks: %v", err)
			}

			if _, err := eng.Apply(context.Background(), stacks, allStackNames(stacks), Options{
				BinPath:    "/usr/local/bin/podctl",
				VarsPath:   varsPath,
				SystemdDir: systemdDir,
			}); err == nil {
				t.Fatal("expected mid-apply failure")
			}

			// Drop written for vw must be reverted.
			dropFile := filepath.Join(homes, "caddy", "config", "sites.d", "10-vw.caddy")
			if _, statErr := os.Stat(dropFile); !os.IsNotExist(statErr) {
				t.Fatalf("expected drop %s reverted on mid-apply failure, stat err=%v", dropFile, statErr)
			}

			// Earlier stack (caddy) state must be preserved.
			caddyState, err := store.Load("caddy")
			if err != nil || caddyState == nil {
				t.Fatalf("expected caddy state preserved when vw fails, err=%v", err)
			}
		})
	}
}

func TestRemovePurgeUserStopsUserManagerAndPreservesStateOnFailure(t *testing.T) {
	repo := buildTestRepo(t)
	tmp := t.TempDir()
	homes := filepath.Join(tmp, "homes")
	stateDir := filepath.Join(tmp, "state")
	varsPath := filepath.Join(tmp, "vars.toml")
	systemdDir := filepath.Join(tmp, "systemd")

	runner := newMockReconcileRunner(homes)
	store := state.NewStore(stateDir)
	eng := &Engine{
		Runner: runner,
		Provisioner: &sysuser.Provisioner{
			Runner:     runner,
			SubUIDFile: filepath.Join(tmp, "subuid"),
			SubGIDFile: filepath.Join(tmp, "subgid"),
		},
		StateStore: store,
		Out:        &bytes.Buffer{},
	}

	stacks, err := config.DiscoverStacks(repo)
	if err != nil {
		t.Fatalf("DiscoverStacks: %v", err)
	}

	if _, err := eng.Apply(context.Background(), stacks, []string{"caddy"}, Options{
		BinPath:    "/usr/local/bin/podctl",
		VarsPath:   varsPath,
		SystemdDir: systemdDir,
	}); err != nil {
		t.Fatalf("Apply caddy failed: %v", err)
	}

	caddyUID := runner.users["caddy"].UID

	// First remove with userdel failing must stop user@<uid>.service, disable-linger, and keep state.
	runner.userdelFail = true
	runner.calls = nil
	if err := eng.Remove(context.Background(), stacks, "caddy", true); err == nil {
		t.Fatal("expected error when userdel fails")
	}

	stopIdx, lingerIdx, delIdx := -1, -1, -1
	wantStop := fmt.Sprintf("[root] systemctl stop user@%d.service", caddyUID)
	wantLinger := "[root] loginctl disable-linger -- caddy"
	wantDel := "[root] userdel --remove -- caddy"
	for i, call := range runner.calls {
		switch call {
		case wantStop:
			stopIdx = i
		case wantLinger:
			lingerIdx = i
		case wantDel:
			delIdx = i
		}
	}
	if stopIdx < 0 || lingerIdx < 0 || delIdx < 0 || stopIdx >= lingerIdx || lingerIdx >= delIdx {
		t.Fatalf("expected stop (%d) < disable-linger (%d) < userdel (%d) in:\n%s",
			stopIdx, lingerIdx, delIdx, strings.Join(runner.calls, "\n"))
	}

	// State must still exist so operator can retry remove --purge-user.
	stState, err := store.Load("caddy")
	if err != nil || stState == nil {
		t.Fatalf("expected state preserved after userdel failure, err=%v", err)
	}

	// Retry remove with userdel succeeding must delete state.
	runner.userdelFail = false
	if err := eng.Remove(context.Background(), stacks, "caddy", true); err != nil {
		t.Fatalf("retry Remove --purge-user failed: %v", err)
	}
	stState, err = store.Load("caddy")
	if err != nil || stState != nil {
		t.Fatalf("expected state deleted after successful userdel, state=%+v err=%v", stState, err)
	}
}

func TestRenderNftRulesetUsesFibDaddrTypeLocal(t *testing.T) {
	out := string(renderNftRuleset("gw", []config.PortRedirectSpec{
		{Protocol: "tcp", FromPort: 80, ToPort: 8080},
		{Protocol: "udp", FromPort: 443, ToPort: 8443},
	}))

	preIdx := strings.Index(out, "chain prerouting {")
	outIdx := strings.Index(out, "chain output {")
	if preIdx < 0 || outIdx < 0 || outIdx <= preIdx {
		t.Fatalf("missing prerouting/output chains:\n%s", out)
	}
	prerouting := out[preIdx:outIdx]
	output := out[outIdx:]

	for _, want := range []string{
		"fib daddr type local tcp dport 80 redirect to :8080",
		"fib daddr type local udp dport 443 redirect to :8443",
	} {
		if !strings.Contains(prerouting, want) {
			t.Fatalf("expected %q in prerouting chain:\n%s", want, prerouting)
		}
		if !strings.Contains(output, want) {
			t.Fatalf("expected %q in output chain:\n%s", want, output)
		}
	}
}

func TestLookupValidationRejectsUIDZeroAndInvalidHome(t *testing.T) {
	for _, tc := range []struct {
		name     string
		user     execx.TargetUser
		wantSubs string
	}{
		{
			name:     "uid_zero_rootless",
			user:     execx.TargetUser{Name: "caddy", UID: 0, GID: 0, Home: "/home/caddy"},
			wantSubs: "must not have UID 0",
		},
		{
			name:     "invalid_home_root",
			user:     execx.TargetUser{Name: "caddy", UID: 1001, GID: 1001, Home: "/"},
			wantSubs: "must not be root",
		},
		{
			name:     "invalid_home_relative",
			user:     execx.TargetUser{Name: "caddy", UID: 1001, GID: 1001, Home: "relative/home"},
			wantSubs: "must be an absolute path",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := buildTestRepo(t)
			tmp := t.TempDir()
			homes := filepath.Join(tmp, "homes")
			stateDir := filepath.Join(tmp, "state")
			varsPath := filepath.Join(tmp, "vars.toml")
			systemdDir := filepath.Join(tmp, "systemd")

			runner := newMockReconcileRunner(homes)
			runner.users["caddy"] = tc.user
			eng := &Engine{
				Runner: runner,
				Provisioner: &sysuser.Provisioner{
					Runner:     runner,
					SubUIDFile: filepath.Join(tmp, "subuid"),
					SubGIDFile: filepath.Join(tmp, "subgid"),
				},
				StateStore: state.NewStore(stateDir),
				Prompter: mapPrompter{values: map[string]string{
					"vw_admin_token": "super-secret-token",
					"public_host":    "vault.example.test",
				}},
				Out: &bytes.Buffer{},
			}

			stacks, err := config.DiscoverStacks(repo)
			if err != nil {
				t.Fatalf("DiscoverStacks: %v", err)
			}

			_, err = eng.Apply(context.Background(), stacks, []string{"vw"}, Options{
				BinPath:    "/usr/local/bin/podctl",
				VarsPath:   varsPath,
				SystemdDir: systemdDir,
			})
			if err == nil || !strings.Contains(err.Error(), tc.wantSubs) {
				t.Fatalf("expected error containing %q, got %v", tc.wantSubs, err)
			}
		})
	}
}

func TestRemoveReturnsReceiverLookupError(t *testing.T) {
	repo := buildTestRepo(t)
	tmp := t.TempDir()
	homes := filepath.Join(tmp, "homes")
	stateDir := filepath.Join(tmp, "state")
	varsPath := filepath.Join(tmp, "vars.toml")
	systemdDir := filepath.Join(tmp, "systemd")

	runner := newMockReconcileRunner(homes)
	eng := &Engine{
		Runner: runner,
		Provisioner: &sysuser.Provisioner{
			Runner:     runner,
			SubUIDFile: filepath.Join(tmp, "subuid"),
			SubGIDFile: filepath.Join(tmp, "subgid"),
		},
		StateStore: state.NewStore(stateDir),
		Prompter: mapPrompter{values: map[string]string{
			"vw_admin_token": "super-secret-token",
			"public_host":    "vault.example.test",
		}},
		Out: &bytes.Buffer{},
	}

	stacks, err := config.DiscoverStacks(repo)
	if err != nil {
		t.Fatalf("DiscoverStacks: %v", err)
	}

	if _, err := eng.Apply(context.Background(), stacks, allStackNames(stacks), Options{
		BinPath:    "/usr/local/bin/podctl",
		VarsPath:   varsPath,
		SystemdDir: systemdDir,
	}); err != nil {
		t.Fatalf("Apply failed: %v", err)
	}

	runner.getentErrFor["caddy"] = errors.New("nss backend error")
	err = eng.Remove(context.Background(), stacks, "vw", false)
	if err == nil || !strings.Contains(err.Error(), "nss backend error") {
		t.Fatalf("expected Remove to return receiver lookup error, got %v", err)
	}
}

func TestEnsureUnprivilegedPortStart(t *testing.T) {
	t.Run("live_low_without_conf_persists_and_applies", func(t *testing.T) {
		tmp := t.TempDir()
		procPath := filepath.Join(tmp, "ip_unprivileged_port_start")
		sysctlDir := filepath.Join(tmp, "sysctl.d")
		mustWrite(t, procPath, "80\n")

		runner := newMockReconcileRunner(tmp)
		eng := &Engine{Runner: runner}
		err := eng.ensureUnprivilegedPortStart(context.Background(), 80, Options{
			SysctlDir:        sysctlDir,
			UnprivPortProcFs: procPath,
		})
		if err != nil {
			t.Fatalf("ensureUnprivilegedPortStart: %v", err)
		}
		confPath := filepath.Join(sysctlDir, unprivPortSysctlFile)
		got, err := os.ReadFile(confPath)
		if err != nil {
			t.Fatalf("expected sysctl conf created: %v", err)
		}
		if string(got) != "net.ipv4.ip_unprivileged_port_start = 80\n" {
			t.Fatalf("unexpected conf content: %q", string(got))
		}
		if !strings.Contains(strings.Join(runner.calls, "\n"), "[root] sysctl --system") {
			t.Fatalf("expected sysctl --system call, got: %v", runner.calls)
		}
	})

	t.Run("live_low_with_conf_returns_early", func(t *testing.T) {
		tmp := t.TempDir()
		procPath := filepath.Join(tmp, "ip_unprivileged_port_start")
		sysctlDir := filepath.Join(tmp, "sysctl.d")
		mustMkdir(t, sysctlDir)
		mustWrite(t, procPath, "80\n")
		mustWrite(t, filepath.Join(sysctlDir, unprivPortSysctlFile), "net.ipv4.ip_unprivileged_port_start = 80\n")

		runner := newMockReconcileRunner(tmp)
		eng := &Engine{Runner: runner}
		err := eng.ensureUnprivilegedPortStart(context.Background(), 80, Options{
			SysctlDir:        sysctlDir,
			UnprivPortProcFs: procPath,
		})
		if err != nil {
			t.Fatalf("ensureUnprivilegedPortStart: %v", err)
		}
		if len(runner.calls) != 0 {
			t.Fatalf("expected no sysctl calls when live and persisted values satisfy port, got: %v", runner.calls)
		}
	})

	t.Run("live_high_writes_conf_and_applies", func(t *testing.T) {
		tmp := t.TempDir()
		procPath := filepath.Join(tmp, "ip_unprivileged_port_start")
		sysctlDir := filepath.Join(tmp, "sysctl.d")
		mustWrite(t, procPath, "1024\n")

		runner := newMockReconcileRunner(tmp)
		eng := &Engine{Runner: runner}
		err := eng.ensureUnprivilegedPortStart(context.Background(), 80, Options{
			SysctlDir:        sysctlDir,
			UnprivPortProcFs: procPath,
		})
		if err != nil {
			t.Fatalf("ensureUnprivilegedPortStart: %v", err)
		}
		confPath := filepath.Join(sysctlDir, unprivPortSysctlFile)
		got, err := os.ReadFile(confPath)
		if err != nil {
			t.Fatalf("expected sysctl conf created: %v", err)
		}
		if string(got) != "net.ipv4.ip_unprivileged_port_start = 80\n" {
			t.Fatalf("unexpected conf content: %q", string(got))
		}
		if !strings.Contains(strings.Join(runner.calls, "\n"), "[root] sysctl --system") {
			t.Fatalf("expected sysctl --system call, got: %v", runner.calls)
		}
	})

	t.Run("live_high_preserves_lower_persisted_conf", func(t *testing.T) {
		tmp := t.TempDir()
		procPath := filepath.Join(tmp, "ip_unprivileged_port_start")
		sysctlDir := filepath.Join(tmp, "sysctl.d")
		mustMkdir(t, sysctlDir)
		mustWrite(t, procPath, "1024\n")
		confPath := filepath.Join(sysctlDir, unprivPortSysctlFile)
		mustWrite(t, confPath, "# keep lower port\nnet.ipv4.ip_unprivileged_port_start = 80\n")

		runner := newMockReconcileRunner(tmp)
		eng := &Engine{Runner: runner}
		err := eng.ensureUnprivilegedPortStart(context.Background(), 443, Options{
			SysctlDir:        sysctlDir,
			UnprivPortProcFs: procPath,
		})
		if err != nil {
			t.Fatalf("ensureUnprivilegedPortStart: %v", err)
		}
		got, err := os.ReadFile(confPath)
		if err != nil {
			t.Fatalf("read conf: %v", err)
		}
		if !strings.Contains(string(got), "= 80") {
			t.Fatalf("expected lower persisted port 80 preserved, got: %q", string(got))
		}
		if !strings.Contains(strings.Join(runner.calls, "\n"), "[root] sysctl --system") {
			t.Fatalf("expected sysctl --system call, got: %v", runner.calls)
		}
	})
}

func TestSystemdExecStartEscaping(t *testing.T) {
	rawPath := `/opt/pod\ctl"bin%i$HOME/podctl`
	wantEscaped := `/opt/pod\\ctl\"bin%%i$$HOME/podctl`

	upd, err := renderUpdateService(rawPath)
	if err != nil {
		t.Fatalf("renderUpdateService: %v", err)
	}
	if !strings.Contains(string(upd), fmt.Sprintf(`ExecStart="%s" update run`, wantEscaped)) {
		t.Fatalf("unexpected update service:\n%s", string(upd))
	}

	nft, err := renderNftService("gw", rawPath, `/etc/nftables.d/a"b%c$d\e.nft`)
	if err != nil {
		t.Fatalf("renderNftService: %v", err)
	}
	wantRule := `/etc/nftables.d/a\"b%%c$$d\\e.nft`
	if !strings.Contains(string(nft), fmt.Sprintf(`ExecStart="%s" -f "%s"`, wantEscaped, wantRule)) {
		t.Fatalf("unexpected nft service:\n%s", string(nft))
	}

	for _, bad := range []string{"/bin/podctl\nExecStart=/bin/sh", "/bin/podctl\rfoo"} {
		if _, err := renderUpdateService(bad); err == nil {
			t.Fatalf("expected newline rejection for %q in renderUpdateService", bad)
		}
		if _, err := renderNftService("gw", bad, "/etc/nftables.d/gw.nft"); err == nil {
			t.Fatalf("expected newline rejection for %q in renderNftService nftBin", bad)
		}
		if _, err := renderNftService("gw", "/usr/sbin/nft", bad); err == nil {
			t.Fatalf("expected newline rejection for %q in renderNftService rulePath", bad)
		}
	}
}

func TestGlobalUpdateTimerLifecycleAcrossMultipleStacks(t *testing.T) {
	tmp := t.TempDir()
	repo := filepath.Join(tmp, "repo")
	homes := filepath.Join(tmp, "homes")
	stateDir := filepath.Join(tmp, "state")
	systemdDir := filepath.Join(tmp, "systemd")
	varsPath := filepath.Join(tmp, "vars.toml")
	mustMkdir(t, systemdDir)

	for _, name := range []string{"alpha", "beta"} {
		mustMkdir(t, filepath.Join(repo, "stacks", name))
		mustWrite(t, filepath.Join(repo, "stacks", name, "stack.toml"), fmt.Sprintf(`
name = %q
user = %q
primary_unit = "%s.service"
units = ["%s.container"]

[update]
mode = "delayed"
min_age_days = 7

[[update.images]]
repo = "docker.io/library/busybox"
local_image = "docker.io/library/busybox:latest"
tag_pattern = '^[0-9]+\.[0-9]+\.[0-9]+$'
service = "%s.service"
`, name, name, name, name, name))
		mustWrite(t, filepath.Join(repo, "stacks", name, name+".container"), "[Container]\nImage=docker.io/library/busybox:latest\n")
	}

	stacks, err := config.DiscoverStacks(repo)
	if err != nil {
		t.Fatalf("DiscoverStacks: %v", err)
	}
	runner := newMockReconcileRunner(homes)
	prov := &sysuser.Provisioner{
		Runner:     runner,
		SubUIDFile: filepath.Join(tmp, "subuid"),
		SubGIDFile: filepath.Join(tmp, "subgid"),
	}
	var out bytes.Buffer
	eng := &Engine{
		Runner:      runner,
		Provisioner: prov,
		StateStore:  state.NewStore(stateDir),
		Prompter:    mapPrompter{},
		Out:         &out,
		SystemdDir:  systemdDir,
	}

	if _, err := eng.Apply(context.Background(), stacks, allStackNames(stacks), Options{
		BinPath:    "/usr/local/bin/podctl",
		VarsPath:   varsPath,
		SystemdDir: systemdDir,
	}); err != nil {
		t.Fatalf("Apply failed: %v", err)
	}
	timerPath := filepath.Join(systemdDir, "podctl-update.timer")
	svcPath := filepath.Join(systemdDir, "podctl-update.service")
	if _, err := os.Stat(timerPath); err != nil {
		t.Fatalf("expected global timer at %s: %v", timerPath, err)
	}
	if _, err := os.Stat(svcPath); err != nil {
		t.Fatalf("expected global service at %s: %v", svcPath, err)
	}

	// Removing alpha must keep podctl-update.timer because beta still uses delayed mode.
	runner.calls = nil
	if err := eng.Remove(context.Background(), stacks, "alpha", false); err != nil {
		t.Fatalf("Remove alpha failed: %v", err)
	}
	if _, err := os.Stat(timerPath); err != nil {
		t.Fatalf("expected global timer to remain while beta is installed: %v", err)
	}
	if strings.Contains(strings.Join(runner.calls, "\n"), "disable --now podctl-update.timer") {
		t.Fatalf("must not disable global timer while beta still uses delayed updates:\n%s", strings.Join(runner.calls, "\n"))
	}

	// Removing beta (the last delayed stack) must disable and remove podctl-update.{service,timer}.
	runner.calls = nil
	if err := eng.Remove(context.Background(), stacks, "beta", false); err != nil {
		t.Fatalf("Remove beta failed: %v", err)
	}
	if !strings.Contains(strings.Join(runner.calls, "\n"), "[root] systemctl disable --now podctl-update.timer") {
		t.Fatalf("expected global timer disabled when last delayed stack is removed:\n%s", strings.Join(runner.calls, "\n"))
	}
	if _, err := os.Stat(timerPath); !os.IsNotExist(err) {
		t.Fatalf("expected global timer removed, err=%v", err)
	}
	if _, err := os.Stat(svcPath); !os.IsNotExist(err) {
		t.Fatalf("expected global service removed, err=%v", err)
	}
}

type ctxCheckingRunner struct {
	base            execx.Runner
	sawRollbackCall bool
	rollbackHasDead bool
}

func (r *ctxCheckingRunner) LookPath(file string) (string, error) { return r.base.LookPath(file) }

func (r *ctxCheckingRunner) Run(ctx context.Context, opts execx.RunOptions, name string, args ...string) (execx.Result, error) {
	if err := ctx.Err(); err != nil {
		return execx.Result{ExitCode: -1}, err
	}
	return r.base.Run(ctx, opts, name, args...)
}

func (r *ctxCheckingRunner) RunAsUser(ctx context.Context, user execx.TargetUser, opts execx.RunOptions, name string, args ...string) (execx.Result, error) {
	if err := ctx.Err(); err != nil {
		return execx.Result{ExitCode: -1}, err
	}
	if name == "bash" || name == "rm" {
		r.sawRollbackCall = true
		if _, ok := ctx.Deadline(); ok {
			r.rollbackHasDead = true
		}
	}
	return r.base.RunAsUser(ctx, user, opts, name, args...)
}

func TestRevertDropsSucceedsWhenParentContextCancelled(t *testing.T) {
	tmp := t.TempDir()
	homeDir := filepath.Join(tmp, "gw")
	sitesDir := filepath.Join(homeDir, "sites")
	if err := os.MkdirAll(sitesDir, 0o755); err != nil {
		t.Fatal(err)
	}

	existingPath := filepath.Join(sitesDir, "existing.caddy")
	if err := os.WriteFile(existingPath, []byte("broken-new-content\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	addedPath := filepath.Join(sitesDir, "added.caddy")
	if err := os.WriteFile(addedPath, []byte("new-drop-content\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	owner := execx.TargetUser{Name: "gw", UID: 1002, GID: 1002, Home: homeDir}
	var tracker dropTracker
	tracker.record(receiverSlotKey{stack: "gw", slot: "sites"}, backupEntry{
		path:    existingPath,
		existed: true,
		content: []byte("original-content\n"),
		perm:    0o644,
		owner:   owner,
	})
	tracker.record(receiverSlotKey{stack: "gw", slot: "sites"}, backupEntry{
		path:    addedPath,
		existed: false,
		perm:    0o644,
		owner:   owner,
	})

	base := newMockReconcileRunner(tmp)
	runner := &ctxCheckingRunner{base: base}
	var out bytes.Buffer
	eng := &Engine{
		Runner: runner,
		Out:    &out,
	}

	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	eng.revertDrops(cancelledCtx, &tracker)

	if !runner.sawRollbackCall || !runner.rollbackHasDead {
		t.Fatalf("expected rollback calls with bounded deadline, saw=%v deadline=%v", runner.sawRollbackCall, runner.rollbackHasDead)
	}
	got, err := os.ReadFile(existingPath)
	if err != nil {
		t.Fatalf("read restored drop: %v", err)
	}
	if string(got) != "original-content\n" {
		t.Fatalf("expected original-content, got %q", string(got))
	}
	if _, err := os.Stat(addedPath); !os.IsNotExist(err) {
		t.Fatalf("expected added drop removed on revert, err=%v", err)
	}
}

type secretInspectRunner struct {
	res      execx.Result
	err      error
	created  map[string]string
	runCount int
}

func (r *secretInspectRunner) LookPath(file string) (string, error) { return "/usr/bin/" + file, nil }

func (r *secretInspectRunner) Run(_ context.Context, _ execx.RunOptions, _ string, _ ...string) (execx.Result, error) {
	return execx.Result{}, nil
}

func (r *secretInspectRunner) RunAsUser(_ context.Context, _ execx.TargetUser, opts execx.RunOptions, name string, args ...string) (execx.Result, error) {
	r.runCount++
	if name == "podman" && len(args) >= 4 && args[0] == "secret" && args[1] == "inspect" {
		return r.res, r.err
	}
	if name == "podman" && len(args) >= 4 && args[0] == "secret" && args[1] == "create" {
		if r.created == nil {
			r.created = make(map[string]string)
		}
		data, err := io.ReadAll(opts.Stdin)
		if err != nil {
			return execx.Result{ExitCode: 1}, err
		}
		r.created[args[3]] = string(data)
		return execx.Result{}, nil
	}
	return execx.Result{}, nil
}

type countingPrompter struct {
	calls int
	val   string
}

func (p *countingPrompter) Prompt(_ context.Context, _ string, _ bool) (string, error) {
	p.calls++
	return p.val, nil
}

func TestEnsureSecretsReturnsOperationalError(t *testing.T) {
	st := &config.Stack{
		Name: "vw",
		Secrets: []config.SecretSpec{{
			Name:      "vw_token",
			Prompt:    "Token",
			Sensitive: true,
		}},
	}
	user := execx.TargetUser{Name: "vw", UID: 1001, GID: 1001, Home: "/home/vw"}

	t.Run("operational error returns without prompting", func(t *testing.T) {
		runner := &secretInspectRunner{
			res: execx.Result{ExitCode: 125, Stderr: "Error: database locked\n"},
			err: errors.New("exit status 125"),
		}
		prompter := &countingPrompter{val: "secret-val"}
		eng := &Engine{Runner: runner, Prompter: prompter, Out: io.Discard}

		err := eng.ensureSecrets(context.Background(), st, user)
		if err == nil || !strings.Contains(err.Error(), "inspect secret vw_token") {
			t.Fatalf("expected inspect secret error, got %v", err)
		}
		if prompter.calls != 0 {
			t.Fatalf("expected 0 prompter calls on operational error, got %d", prompter.calls)
		}
	})

	t.Run("cancelled context returns immediately", func(t *testing.T) {
		runner := &secretInspectRunner{
			res: execx.Result{ExitCode: 1, Stderr: "Error: no such secret\n"},
			err: errors.New("exit status 1"),
		}
		prompter := &countingPrompter{val: "secret-val"}
		eng := &Engine{Runner: runner, Prompter: prompter, Out: io.Discard}

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		err := eng.ensureSecrets(ctx, st, user)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if runner.runCount != 0 || prompter.calls != 0 {
			t.Fatalf("expected no runner or prompter calls on cancelled ctx, runs=%d prompts=%d", runner.runCount, prompter.calls)
		}
	})

	t.Run("missing secret prompts and creates secret", func(t *testing.T) {
		runner := &secretInspectRunner{
			res: execx.Result{ExitCode: 125, Stderr: "Error: no such secret: vw_token\n"},
			err: errors.New("exit status 125"),
		}
		prompter := &countingPrompter{val: "secret-val"}
		eng := &Engine{Runner: runner, Prompter: prompter, Out: io.Discard}

		if err := eng.ensureSecrets(context.Background(), st, user); err != nil {
			t.Fatalf("ensureSecrets failed: %v", err)
		}
		if prompter.calls != 1 || runner.created["vw_token"] != "secret-val" {
			t.Fatalf("expected 1 prompt and created secret, prompts=%d created=%v", prompter.calls, runner.created)
		}
	})
}

func allStackNames(stacks map[string]*config.Stack) []string {
	names := make([]string, 0, len(stacks))
	for name := range stacks {
		names = append(names, name)
	}
	return names
}

func TestApplyEmptyFilterOnlyUpdatesInstalledStacks(t *testing.T) {
	tmp := t.TempDir()
	repo := buildTestRepo(t)
	homes := filepath.Join(tmp, "homes")
	stateDir := filepath.Join(tmp, "state")
	varsPath := filepath.Join(tmp, "vars.toml")
	systemdDir := filepath.Join(tmp, "systemd")

	runner := newMockReconcileRunner(homes)
	prov := &sysuser.Provisioner{
		Runner:     runner,
		SubUIDFile: filepath.Join(tmp, "subuid"),
		SubGIDFile: filepath.Join(tmp, "subgid"),
	}
	var out bytes.Buffer
	eng := &Engine{
		Runner:      runner,
		Provisioner: prov,
		StateStore:  state.NewStore(stateDir),
		Prompter: mapPrompter{values: map[string]string{
			"vw_admin_token": "super-secret-token",
			"public_host":    "vault.example.test",
		}},
		Out: &out,
	}

	stacks, err := config.DiscoverStacks(repo)
	if err != nil {
		t.Fatalf("DiscoverStacks: %v", err)
	}
	opts := Options{
		BinPath:    "/usr/local/bin/podctl",
		VarsPath:   varsPath,
		SystemdDir: systemdDir,
	}

	// 1. Fresh host: bare Apply must not instantiate any stack.
	rep, err := eng.Apply(context.Background(), stacks, nil, opts)
	if err != nil {
		t.Fatalf("bare Apply on fresh host failed: %v", err)
	}
	if len(rep.Changes) != 0 {
		t.Fatalf("expected 0 changes on fresh host, got %+v", rep.Changes)
	}
	if _, err := os.Stat(homes); err == nil {
		t.Fatal("bare Apply on fresh host must not create user home directories")
	}

	// 2. Explicitly install only caddy. Bare Apply must reconcile caddy and never install vw.
	if _, err := eng.Apply(context.Background(), stacks, []string{"caddy"}, opts); err != nil {
		t.Fatalf("explicit Apply caddy failed: %v", err)
	}
	mustWrite(t, filepath.Join(repo, "stacks", "caddy", "templates", "Caddyfile.tmpl"), "import /etc/caddy/sites.d/*.caddy\n# updated\n")

	rep, err = eng.Apply(context.Background(), stacks, nil, opts)
	if err != nil {
		t.Fatalf("bare Apply after caddy install failed: %v", err)
	}
	for _, ch := range rep.Changes {
		if ch.Stack == "vw" {
			t.Fatalf("bare Apply must not touch uninstalled stack vw: %+v", rep.Changes)
		}
	}
	if st, err := eng.StateStore.Load("vw"); err != nil || st != nil {
		t.Fatalf("expected vw to remain uninstalled, state=%+v err=%v", st, err)
	}

	// 3. Installed state missing from repo logs warning and still updates remaining installed stacks.
	if err := eng.StateStore.Save(state.StackState{Stack: "deleted", User: "deleted"}); err != nil {
		t.Fatalf("save deleted stack state: %v", err)
	}
	out.Reset()
	if _, err := eng.Apply(context.Background(), stacks, nil, opts); err != nil {
		t.Fatalf("bare Apply with stale installed stack failed: %v", err)
	}
	if !strings.Contains(out.String(), "Installed stack deleted is missing from the repository") {
		t.Fatalf("expected warning for missing repo stack, got:\n%s", out.String())
	}

	// 4. Explicitly install vw. Bare Apply now reconciles both caddy and vw.
	if _, err := eng.Apply(context.Background(), stacks, []string{"vw"}, opts); err != nil {
		t.Fatalf("explicit Apply vw failed: %v", err)
	}
	rep, err = eng.Apply(context.Background(), stacks, nil, opts)
	if err != nil {
		t.Fatalf("bare Apply after vw install failed: %v", err)
	}
	seen := map[string]bool{}
	for _, ch := range rep.Changes {
		seen[ch.Stack] = true
	}
	if !seen["caddy"] || !seen["vw"] {
		t.Fatalf("expected bare Apply to include both caddy and vw, saw %+v", seen)
	}
}

func TestApplyNoStartPersistsPendingDropReloadsAndFollowUpReloads(t *testing.T) {
	tmp := t.TempDir()
	repo := buildTestRepo(t)
	homes := filepath.Join(tmp, "homes")
	stateDir := filepath.Join(tmp, "state")
	varsPath := filepath.Join(tmp, "vars.toml")
	systemdDir := filepath.Join(tmp, "systemd")

	runner := newMockReconcileRunner(homes)
	prov := &sysuser.Provisioner{
		Runner:     runner,
		SubUIDFile: filepath.Join(tmp, "subuid"),
		SubGIDFile: filepath.Join(tmp, "subgid"),
	}
	var out bytes.Buffer
	eng := &Engine{
		Runner:      runner,
		Provisioner: prov,
		StateStore:  state.NewStore(stateDir),
		Prompter: mapPrompter{values: map[string]string{
			"vw_admin_token": "super-secret-token",
			"public_host":    "vault.example.test",
		}},
		Out: &out,
	}

	stacks, err := config.DiscoverStacks(repo)
	if err != nil {
		t.Fatalf("DiscoverStacks: %v", err)
	}
	opts := Options{
		BinPath:    "/usr/local/bin/podctl",
		VarsPath:   varsPath,
		SystemdDir: systemdDir,
	}

	// Install caddy first so the drop receiver exists.
	if _, err := eng.Apply(context.Background(), stacks, []string{"caddy"}, opts); err != nil {
		t.Fatalf("Apply caddy failed: %v", err)
	}

	// 1. Apply vw with NoStart: true. Receiver reload must be skipped and recorded in state.
	runner.calls = nil
	noStartOpts := opts
	noStartOpts.NoStart = true
	if _, err := eng.Apply(context.Background(), stacks, []string{"vw"}, noStartOpts); err != nil {
		t.Fatalf("Apply vw --no-start failed: %v", err)
	}
	for _, call := range runner.calls {
		if strings.Contains(call, "podman exec caddy validate") || strings.Contains(call, "podman exec caddy reload") {
			t.Fatalf("expected no receiver validate/reload with --no-start, saw call: %s", call)
		}
	}
	vwState, err := eng.StateStore.Load("vw")
	if err != nil {
		t.Fatalf("Load vw state: %v", err)
	}
	if len(vwState.PendingDropReloads) != 1 || vwState.PendingDropReloads[0] != (state.PendingDropReload{TargetStack: "caddy", Slot: "sites"}) {
		t.Fatalf("expected pending reload for caddy/sites, got %+v", vwState.PendingDropReloads)
	}

	// 2. Follow-up Apply with NoStart: false and reload failure must preserve PendingDropReloads.
	runner.calls = nil
	runner.reloadFailFor["caddy:caddy"] = true
	if _, err := eng.Apply(context.Background(), stacks, []string{"vw"}, opts); err == nil {
		t.Fatal("expected Apply vw to fail when deferred receiver reload fails")
	}
	vwState, err = eng.StateStore.Load("vw")
	if err != nil {
		t.Fatalf("Load vw state after failed reload: %v", err)
	}
	if len(vwState.PendingDropReloads) != 1 || vwState.PendingDropReloads[0] != (state.PendingDropReload{TargetStack: "caddy", Slot: "sites"}) {
		t.Fatalf("expected pending reload preserved after failed reload, got %+v", vwState.PendingDropReloads)
	}

	// 3. Follow-up Apply with NoStart: false and unchanged drop files validates, reloads, and clears PendingDropReloads.
	runner.reloadFailFor["caddy:caddy"] = false
	runner.calls = nil
	rep, err := eng.Apply(context.Background(), stacks, []string{"vw"}, opts)
	if err != nil {
		t.Fatalf("follow-up Apply vw failed: %v", err)
	}
	for _, ch := range rep.Changes {
		if ch.TargetStack == "caddy" && ch.Action != "unchanged" {
			t.Fatalf("expected unchanged drop file on follow-up apply, got %+v", ch)
		}
	}
	sawValidate := false
	sawReload := false
	for _, call := range runner.calls {
		if strings.Contains(call, "podman exec caddy validate") {
			sawValidate = true
		}
		if strings.Contains(call, "podman exec caddy reload") {
			sawReload = true
		}
	}
	if !sawValidate || !sawReload {
		t.Fatalf("expected deferred validate and reload on follow-up apply, sawValidate=%v sawReload=%v calls=%v", sawValidate, sawReload, runner.calls)
	}
	vwState, err = eng.StateStore.Load("vw")
	if err != nil {
		t.Fatalf("Load vw state after follow-up apply: %v", err)
	}
	if len(vwState.PendingDropReloads) != 0 {
		t.Fatalf("expected PendingDropReloads cleared after reload, got %+v", vwState.PendingDropReloads)
	}
}

func TestApplyDropRollbackReloadsAlreadyReloadedSlot(t *testing.T) {
	tmp := t.TempDir()
	repo := t.TempDir()
	homes := filepath.Join(tmp, "homes")
	stateDir := filepath.Join(tmp, "state")
	varsPath := filepath.Join(tmp, "vars.toml")
	systemdDir := filepath.Join(tmp, "systemd")

	// Receiver stack with two drop slots sorted as a_slot then b_slot.
	gwDir := filepath.Join(repo, "stacks", "gw")
	mustMkdir(t, gwDir)
	mustWrite(t, filepath.Join(gwDir, "gw.container"), "[Container]\nImage=docker.io/library/caddy:2\nPull=missing\n")
	mustWrite(t, filepath.Join(gwDir, "stack.toml"), `
name = "gw"
primary_unit = "gw.service"
units = ["gw.container"]

[drop_slots.a_slot]
dir = "config/a.d"
file_mode = "0644"
validate_cmd = ["podman", "exec", "gw-a", "validate"]
reload_cmd = ["podman", "exec", "gw-a", "reload"]

[drop_slots.b_slot]
dir = "config/b.d"
file_mode = "0644"
validate_cmd = ["podman", "exec", "gw-b", "validate"]
reload_cmd = ["podman", "exec", "gw-b", "reload"]

[update]
mode = "none"
`)

	// Provider stack dropping into both slots.
	appDir := filepath.Join(repo, "stacks", "app")
	mustMkdir(t, filepath.Join(appDir, "drops"))
	mustWrite(t, filepath.Join(appDir, "app.container"), "[Container]\nImage=docker.io/library/nginx:latest\nPull=missing\n")
	mustWrite(t, filepath.Join(appDir, "drops", "a.conf"), "a-config\n")
	mustWrite(t, filepath.Join(appDir, "drops", "b.conf"), "b-config\n")
	mustWrite(t, filepath.Join(appDir, "stack.toml"), `
name = "app"
primary_unit = "app.service"
units = ["app.container"]

[[drops]]
target_stack = "gw"
slot = "a_slot"
src = "drops/a.conf"
filename = "app-a.conf"

[[drops]]
target_stack = "gw"
slot = "b_slot"
src = "drops/b.conf"
filename = "app-b.conf"

[update]
mode = "none"
`)

	runner := newMockReconcileRunner(homes)
	prov := &sysuser.Provisioner{
		Runner:     runner,
		SubUIDFile: filepath.Join(tmp, "subuid"),
		SubGIDFile: filepath.Join(tmp, "subgid"),
	}
	var out bytes.Buffer
	eng := &Engine{
		Runner:      runner,
		Provisioner: prov,
		StateStore:  state.NewStore(stateDir),
		Out:         &out,
	}

	stacks, err := config.DiscoverStacks(repo)
	if err != nil {
		t.Fatalf("DiscoverStacks: %v", err)
	}
	opts := Options{
		BinPath:    "/usr/local/bin/podctl",
		VarsPath:   varsPath,
		SystemdDir: systemdDir,
	}

	if _, err := eng.Apply(context.Background(), stacks, []string{"gw"}, opts); err != nil {
		t.Fatalf("Apply gw failed: %v", err)
	}

	runner.reloadFailFor["gw:gw-b"] = true
	runner.calls = nil
	_, err = eng.Apply(context.Background(), stacks, []string{"app"}, opts)
	if err == nil || !strings.Contains(err.Error(), "b_slot") {
		t.Fatalf("expected reload error for b_slot, got: %v", err)
	}

	// Both drop files must be removed by rollback.
	for _, rel := range []string{filepath.Join("config", "a.d", "app-a.conf"), filepath.Join("config", "b.d", "app-b.conf")} {
		p := filepath.Join(homes, "gw", rel)
		if _, statErr := os.Stat(p); !os.IsNotExist(statErr) {
			t.Fatalf("expected rolled-back drop %s to be absent, statErr=%v", p, statErr)
		}
	}

	// a_slot reload must run once during apply and a second time during rollback.
	reloadACount := 0
	for _, call := range runner.calls {
		if strings.Contains(call, "podman exec gw-a reload") {
			reloadACount++
		}
	}
	if reloadACount != 2 {
		t.Fatalf("expected gw-a reload twice (forward + rollback), got %d, calls=%v", reloadACount, runner.calls)
	}
}

func TestApplyInvalidUpdateModeFailsBeforeProvisioning(t *testing.T) {
	tmp := t.TempDir()
	repo := buildTestRepo(t)
	homes := filepath.Join(tmp, "homes")
	stateDir := filepath.Join(tmp, "state")
	varsPath := filepath.Join(tmp, "vars.toml")
	systemdDir := filepath.Join(tmp, "systemd")

	runner := newMockReconcileRunner(homes)
	prov := &sysuser.Provisioner{
		Runner:     runner,
		SubUIDFile: filepath.Join(tmp, "subuid"),
		SubGIDFile: filepath.Join(tmp, "subgid"),
	}
	eng := &Engine{
		Runner:      runner,
		Provisioner: prov,
		StateStore:  state.NewStore(stateDir),
	}

	stacks, err := config.DiscoverStacks(repo)
	if err != nil {
		t.Fatalf("DiscoverStacks: %v", err)
	}
	opts := Options{
		BinPath:        "/usr/local/bin/podctl",
		VarsPath:       varsPath,
		SystemdDir:     systemdDir,
		UpdateModeOver: "bogus",
	}

	_, err = eng.Apply(context.Background(), stacks, []string{"caddy"}, opts)
	if err == nil || !strings.Contains(err.Error(), "invalid --update-mode") {
		t.Fatalf("expected invalid --update-mode error, got: %v", err)
	}
	for _, call := range runner.calls {
		if strings.Contains(call, "useradd") {
			t.Fatalf("useradd must not run when --update-mode is invalid, saw: %s", call)
		}
	}
	if len(runner.calls) != 0 {
		t.Fatalf("expected zero runner calls on invalid --update-mode, got %v", runner.calls)
	}
}

func TestApplyStopsObsoleteStartUnitsBeforePruningPod(t *testing.T) {
	tmp := t.TempDir()
	repo := filepath.Join(tmp, "repo")
	homes := filepath.Join(tmp, "homes")
	stateDir := filepath.Join(tmp, "state")
	varsPath := filepath.Join(tmp, "vars.toml")
	systemdDir := filepath.Join(tmp, "systemd")

	appDir := filepath.Join(repo, "stacks", "app")
	mustMkdir(t, appDir)
	mustWrite(t, filepath.Join(appDir, "app.pod"), "[Pod]\nPodName=app\n")
	mustWrite(t, filepath.Join(appDir, "app-ts.container"), "[Container]\nImage=ts:1\nPod=app.pod\n")
	mustWrite(t, filepath.Join(appDir, "app-app.container"), "[Container]\nImage=app:1\nPod=app.pod\n")
	mustWrite(t, filepath.Join(appDir, "stack.toml"), `
name = "app"
primary_unit = "app-pod.service"
units = ["app.pod", "app-ts.container", "app-app.container"]

[update]
mode = "none"
`)

	runner := newMockReconcileRunner(homes)
	prov := &sysuser.Provisioner{
		Runner:     runner,
		SubUIDFile: filepath.Join(tmp, "subuid"),
		SubGIDFile: filepath.Join(tmp, "subgid"),
	}
	eng := &Engine{
		Runner:      runner,
		Provisioner: prov,
		StateStore:  state.NewStore(stateDir),
	}
	opts := Options{
		BinPath:    "/usr/local/bin/podctl",
		VarsPath:   varsPath,
		SystemdDir: systemdDir,
	}

	stacks, err := config.DiscoverStacks(repo)
	if err != nil {
		t.Fatalf("DiscoverStacks initial: %v", err)
	}
	if _, err := eng.Apply(context.Background(), stacks, []string{"app"}, opts); err != nil {
		t.Fatalf("initial Apply failed: %v", err)
	}

	// Migrate stack from shared pod to mixed-network standalone services.
	if err := os.Remove(filepath.Join(appDir, "app.pod")); err != nil {
		t.Fatalf("remove app.pod: %v", err)
	}
	mustWrite(t, filepath.Join(appDir, "app-internal.network"), "[Network]\nSubnet=10.89.110.0/24\nInternal=true\n")
	mustWrite(t, filepath.Join(appDir, "app-ts.container"), "[Container]\nImage=ts:1\nNetwork=podman\nNetwork=app-internal.network:ip=10.89.110.2\n")
	mustWrite(t, filepath.Join(appDir, "app-app.container"), "[Container]\nImage=app:1\nNetwork=app-internal.network\nIP=10.89.110.10\n")
	mustWrite(t, filepath.Join(appDir, "stack.toml"), `
name = "app"
start_units = ["app-app.service", "app-ts.service"]
units = ["app-internal.network", "app-ts.container", "app-app.container"]

[update]
mode = "none"
`)

	runner.calls = nil
	stacks2, err := config.DiscoverStacks(repo)
	if err != nil {
		t.Fatalf("DiscoverStacks migrated: %v", err)
	}
	if _, err := eng.Apply(context.Background(), stacks2, []string{"app"}, opts); err != nil {
		t.Fatalf("migrated Apply failed: %v", err)
	}

	stopIdx := -1
	reloadIdx := -1
	for i, call := range runner.calls {
		if stopIdx == -1 && strings.Contains(call, "[app] systemctl --user stop app-pod.service") {
			stopIdx = i
		}
		if reloadIdx == -1 && strings.Contains(call, "[app] systemctl --user daemon-reload") {
			reloadIdx = i
		}
	}
	if stopIdx == -1 {
		t.Fatalf("expected obsolete app-pod.service to be stopped, calls=%v", runner.calls)
	}
	if reloadIdx == -1 || stopIdx >= reloadIdx {
		t.Fatalf("expected stop app-pod.service (%d) before daemon-reload (%d), calls=%v", stopIdx, reloadIdx, runner.calls)
	}
	podFile := filepath.Join(homes, "app", ".config", "containers", "systemd", "app.pod")
	if _, statErr := os.Stat(podFile); !os.IsNotExist(statErr) {
		t.Fatalf("expected orphaned app.pod to be removed, statErr=%v", statErr)
	}
}

func TestApplyTemplatesAndDropsRespectRenderFlag(t *testing.T) {
	tmp := t.TempDir()
	repo := filepath.Join(tmp, "repo")
	homes := filepath.Join(tmp, "homes")
	stateDir := filepath.Join(tmp, "state")
	varsPath := filepath.Join(tmp, "vars.toml")
	systemdDir := filepath.Join(tmp, "systemd")

	recvDir := filepath.Join(repo, "stacks", "recv")
	mustMkdir(t, filepath.Join(recvDir, "templates"))
	mustWrite(t, filepath.Join(recvDir, "recv.container"), "[Container]\nImage=recv:1\n")
	rawRule := "summary: \"Value is {{ $value }} on {{ $labels.instance }}\"\n"
	mustWrite(t, filepath.Join(recvDir, "templates", "raw.yml"), rawRule)
	mustWrite(t, filepath.Join(recvDir, "templates", "rendered.yml"), "stack: {{.Stack}}\n")
	mustWrite(t, filepath.Join(recvDir, "stack.toml"), `
name = "recv"
primary_unit = "recv.service"
units = ["recv.container"]

[[templates]]
src = "templates/raw.yml"
dest = "config/raw.yml"
mode = "0644"
on_change = "none"
render = false

[[templates]]
src = "templates/rendered.yml"
dest = "config/rendered.yml"
mode = "0644"
on_change = "none"

[drop_slots.alerts]
dir = "config/alerts"
file_mode = "0644"
render = false

[update]
mode = "none"
`)

	provDir := filepath.Join(repo, "stacks", "prov")
	mustMkdir(t, filepath.Join(provDir, "drops"))
	mustWrite(t, filepath.Join(provDir, "prov.container"), "[Container]\nImage=prov:1\n")
	mustWrite(t, filepath.Join(provDir, "drops", "raw.yml"), rawRule)
	mustWrite(t, filepath.Join(provDir, "drops", "override.yml.tmpl"), "owner: {{.Stack}}\n")
	mustWrite(t, filepath.Join(provDir, "stack.toml"), `
name = "prov"
primary_unit = "prov.service"
units = ["prov.container"]

[[drops]]
target_stack = "recv"
slot = "alerts"
filename = "raw.yml"
src = "drops/raw.yml"

[[drops]]
target_stack = "recv"
slot = "alerts"
filename = "override.yml"
src = "drops/override.yml.tmpl"
render = true

[update]
mode = "none"
`)

	runner := newMockReconcileRunner(homes)
	prov := &sysuser.Provisioner{
		Runner:     runner,
		SubUIDFile: filepath.Join(tmp, "subuid"),
		SubGIDFile: filepath.Join(tmp, "subgid"),
	}
	eng := &Engine{
		Runner:      runner,
		Provisioner: prov,
		StateStore:  state.NewStore(stateDir),
	}
	opts := Options{
		BinPath:    "/usr/local/bin/podctl",
		VarsPath:   varsPath,
		SystemdDir: systemdDir,
	}

	stacks, err := config.DiscoverStacks(repo)
	if err != nil {
		t.Fatalf("DiscoverStacks failed: %v", err)
	}
	if _, err := eng.Apply(context.Background(), stacks, []string{"recv", "prov"}, opts); err != nil {
		t.Fatalf("Apply failed: %v", err)
	}

	gotRawTmpl, err := os.ReadFile(filepath.Join(homes, "recv", "config", "raw.yml"))
	if err != nil {
		t.Fatalf("read raw.yml: %v", err)
	}
	if string(gotRawTmpl) != rawRule {
		t.Fatalf("raw.yml = %q, want %q", string(gotRawTmpl), rawRule)
	}

	gotRenderedTmpl, err := os.ReadFile(filepath.Join(homes, "recv", "config", "rendered.yml"))
	if err != nil {
		t.Fatalf("read rendered.yml: %v", err)
	}
	if string(gotRenderedTmpl) != "stack: recv\n" {
		t.Fatalf("rendered.yml = %q, want %q", string(gotRenderedTmpl), "stack: recv\n")
	}

	gotRawDrop, err := os.ReadFile(filepath.Join(homes, "recv", "config", "alerts", "raw.yml"))
	if err != nil {
		t.Fatalf("read alerts/raw.yml: %v", err)
	}
	if string(gotRawDrop) != rawRule {
		t.Fatalf("alerts/raw.yml = %q, want %q", string(gotRawDrop), rawRule)
	}

	gotOverrideDrop, err := os.ReadFile(filepath.Join(homes, "recv", "config", "alerts", "override.yml"))
	if err != nil {
		t.Fatalf("read alerts/override.yml: %v", err)
	}
	if string(gotOverrideDrop) != "owner: prov\n" {
		t.Fatalf("alerts/override.yml = %q, want %q", string(gotOverrideDrop), "owner: prov\n")
	}
}

func TestEnsureHostVarsValidatesExistingValues(t *testing.T) {
	varsPath := filepath.Join(t.TempDir(), "vars.toml")
	st := &config.Stack{
		Name: "vw",
		HostVars: []config.HostVarSpec{
			{
				Name:      "public_host",
				Prompt:    "Public host",
				Sensitive: true,
				Pattern:   `^[a-z0-9.-]+$`,
			},
		},
	}
	eng := &Engine{}

	t.Run("empty_existing_value_fails", func(t *testing.T) {
		hv := &config.HostVars{
			Global: map[string]string{},
			Stacks: map[string]map[string]string{
				"vw": {"public_host": ""},
			},
		}
		for _, dryRun := range []bool{false, true} {
			_, err := eng.ensureHostVars(context.Background(), st, hv, Options{
				VarsPath: varsPath,
				DryRun:   dryRun,
			})
			if err == nil {
				t.Fatalf("expected error for empty host var (dryRun=%v)", dryRun)
			}
			for _, want := range []string{"public_host", "vw", varsPath} {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("error %q missing %q", err.Error(), want)
				}
			}
		}
	})

	t.Run("pattern_mismatch_fails_without_leaking_value", func(t *testing.T) {
		secretVal := "BAD HOST VALUE!"
		hv := &config.HostVars{
			Global: map[string]string{},
			Stacks: map[string]map[string]string{
				"vw": {"public_host": secretVal},
			},
		}
		_, err := eng.ensureHostVars(context.Background(), st, hv, Options{VarsPath: varsPath})
		if err == nil {
			t.Fatal("expected error for pattern-violating host var")
		}
		for _, want := range []string{"public_host", "vw", varsPath} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("error %q missing %q", err.Error(), want)
			}
		}
		if strings.Contains(err.Error(), secretVal) {
			t.Fatalf("error %q leaked sensitive value", err.Error())
		}
	})

	t.Run("dry_run_missing_uses_placeholder", func(t *testing.T) {
		hv := &config.HostVars{
			Global: map[string]string{},
			Stacks: map[string]map[string]string{},
		}
		got, err := eng.ensureHostVars(context.Background(), st, hv, Options{
			VarsPath: varsPath,
			DryRun:   true,
		})
		if err != nil {
			t.Fatalf("unexpected error in dry-run with missing var: %v", err)
		}
		if got["public_host"] != "<missing:public_host>" {
			t.Fatalf("got %q, want placeholder", got["public_host"])
		}
	})

	t.Run("valid_existing_value_passes", func(t *testing.T) {
		hv := &config.HostVars{
			Global: map[string]string{},
			Stacks: map[string]map[string]string{
				"vw": {"public_host": "vault.example.test"},
			},
		}
		got, err := eng.ensureHostVars(context.Background(), st, hv, Options{VarsPath: varsPath})
		if err != nil {
			t.Fatalf("unexpected error for valid host var: %v", err)
		}
		if got["public_host"] != "vault.example.test" {
			t.Fatalf("got %q, want vault.example.test", got["public_host"])
		}
	})
}

func TestRemoveDeletesStateWhenReceiverReloadFails(t *testing.T) {
	repo := buildTestRepo(t)
	tmp := t.TempDir()
	homes := filepath.Join(tmp, "homes")
	stateDir := filepath.Join(tmp, "state")
	varsPath := filepath.Join(tmp, "vars.toml")
	systemdDir := filepath.Join(tmp, "systemd")

	runner := newMockReconcileRunner(homes)
	store := state.NewStore(stateDir)
	eng := &Engine{
		Runner: runner,
		Provisioner: &sysuser.Provisioner{
			Runner:     runner,
			SubUIDFile: filepath.Join(tmp, "subuid"),
			SubGIDFile: filepath.Join(tmp, "subgid"),
		},
		StateStore: store,
		Prompter: mapPrompter{values: map[string]string{
			"vw_admin_token": "super-secret-token",
			"public_host":    "vault.example.test",
		}},
		Out: &bytes.Buffer{},
	}

	stacks, err := config.DiscoverStacks(repo)
	if err != nil {
		t.Fatalf("DiscoverStacks: %v", err)
	}
	if _, err := eng.Apply(context.Background(), stacks, allStackNames(stacks), Options{
		BinPath:    "/usr/local/bin/podctl",
		VarsPath:   varsPath,
		SystemdDir: systemdDir,
	}); err != nil {
		t.Fatalf("Apply failed: %v", err)
	}

	runner.reloadFailFor["caddy:caddy"] = true
	err = eng.Remove(context.Background(), stacks, "vw", false)
	if err == nil {
		t.Fatal("expected Remove to return receiver reload error")
	}
	if !strings.Contains(err.Error(), "removed stack vw state") || !strings.Contains(err.Error(), "reload") {
		t.Fatalf("unexpected Remove error: %v", err)
	}

	loaded, loadErr := store.Load("vw")
	if loadErr != nil {
		t.Fatalf("StateStore.Load after Remove: %v", loadErr)
	}
	if loaded != nil {
		t.Fatalf("expected state/vw.json to be deleted, but state still exists: %+v", loaded)
	}
	if _, statErr := os.Stat(filepath.Join(stateDir, "vw.json")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected state/vw.json to be absent, got stat error: %v", statErr)
	}
}

func TestApplyFileModeDriftAndSkipUnchanged(t *testing.T) {
	tmp := t.TempDir()
	runner := newMockReconcileRunner(tmp)
	eng := &Engine{Runner: runner}
	user := execx.TargetUser{Name: "app", UID: 1001, GID: 1001, Home: tmp}
	dst := filepath.Join(tmp, "config.txt")
	content := []byte("hello\n")

	if err := os.WriteFile(dst, content, 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if err := os.Chmod(dst, 0o644); err != nil {
		t.Fatalf("Chmod: %v", err)
	}

	action, err := eng.applyFile(context.Background(), user, dst, content, 0o644, false)
	if err != nil {
		t.Fatalf("applyFile unchanged: %v", err)
	}
	if action != "unchanged" {
		t.Fatalf("action = %q, want unchanged", action)
	}
	if len(runner.calls) != 0 {
		t.Fatalf("expected zero runner calls for unchanged file, got %v", runner.calls)
	}

	action, err = eng.applyFile(context.Background(), user, dst, content, 0o600, false)
	if err != nil {
		t.Fatalf("applyFile mode drift: %v", err)
	}
	if action != "update" {
		t.Fatalf("action = %q, want update", action)
	}
	if len(runner.calls) == 0 {
		t.Fatal("expected WriteFileAsUser call for mode drift")
	}
	info, err := os.Stat(dst)
	if err != nil {
		t.Fatalf("Stat after mode update: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("file mode = %04o, want 0600", info.Mode().Perm())
	}

	callsBefore := len(runner.calls)
	action, err = eng.applyFile(context.Background(), user, dst, content, 0o644, true)
	if err != nil {
		t.Fatalf("applyFile dry-run mode drift: %v", err)
	}
	if action != "update" {
		t.Fatalf("dry-run action = %q, want update", action)
	}
	if len(runner.calls) != callsBefore {
		t.Fatalf("expected no runner calls during dry-run, got %v", runner.calls[callsBefore:])
	}
	info, err = os.Stat(dst)
	if err != nil {
		t.Fatalf("Stat after dry-run: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("dry-run modified file mode to %04o", info.Mode().Perm())
	}
}
