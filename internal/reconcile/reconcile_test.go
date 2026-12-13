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

func (m mapPrompter) Prompt(label string, _ bool) (string, error) {
	key := strings.SplitN(label, " ", 2)[0]
	if v, ok := m.values[key]; ok {
		return v, nil
	}
	return "", fmt.Errorf("unexpected prompt: %s", label)
}

type mockReconcileRunner struct {
	calls        []string
	homesDir     string
	users        map[string]execx.TargetUser
	secrets      map[string]map[string]string
	activeUnits  map[string]bool
	validateFail bool
}

func newMockReconcileRunner(homesDir string) *mockReconcileRunner {
	return &mockReconcileRunner{
		homesDir:    homesDir,
		users:       make(map[string]execx.TargetUser),
		secrets:     make(map[string]map[string]string),
		activeUnits: make(map[string]bool),
	}
}

func (m *mockReconcileRunner) LookPath(file string) (string, error) { return "/usr/bin/" + file, nil }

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
		u, ok := m.users[args[len(args)-1]]
		if !ok {
			return execx.Result{ExitCode: 2}, errors.New("exit 2")
		}
		return execx.Result{Stdout: fmt.Sprintf("%s:x:%d:%d::%s:/usr/sbin/nologin\n", u.Name, u.UID, u.GID, u.Home)}, nil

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
		if len(args) >= 3 && args[0] == "secret" && args[1] == "inspect" {
			if m.secrets[user.Name] != nil {
				if _, ok := m.secrets[user.Name][args[2]]; ok {
					return execx.Result{}, nil
				}
			}
			return execx.Result{ExitCode: 1}, errors.New("missing secret")
		}
		if len(args) >= 3 && args[0] == "secret" && args[1] == "create" {
			if m.secrets[user.Name] == nil {
				m.secrets[user.Name] = make(map[string]string)
			}
			valBytes, err := io.ReadAll(opts.Stdin)
			if err != nil {
				return execx.Result{ExitCode: 1}, err
			}
			m.secrets[user.Name][args[2]] = string(valBytes)
			return execx.Result{}, nil
		}
		if len(args) >= 3 && args[0] == "exec" && args[2] == "validate" {
			if m.validateFail {
				return execx.Result{ExitCode: 1}, errors.New("invalid caddy config")
			}
			return execx.Result{}, nil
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
		case "is-active":
			if m.activeUnits[key] {
				return execx.Result{}, nil
			}
			return execx.Result{ExitCode: 3}, errors.New("inactive")
		case "is-enabled":
			return execx.Result{ExitCode: 1}, errors.New("disabled")
		case "start", "restart", "reload-or-restart":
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
	diffRep, err := eng.Apply(context.Background(), stacks, nil, Options{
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
	rep, err := eng.Apply(context.Background(), stacks, nil, Options{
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

	// Check system-level delayed updater units installed in opts.SystemdDir and enabled as root.
	sysTimerPath := filepath.Join(systemdDir, "podctl-update-vw.timer")
	if _, err := os.Stat(sysTimerPath); err != nil {
		t.Fatalf("expected system timer at %s: %v", sysTimerPath, err)
	}
	if _, err := os.Stat(filepath.Join(systemdDir, "podctl-update-vw.service")); err != nil {
		t.Fatalf("expected system service in %s: %v", systemdDir, err)
	}
	if !strings.Contains(strings.Join(runner.calls, "\n"), "[root] systemctl enable --now podctl-update-vw.timer") {
		t.Fatalf("expected system systemctl enable for podctl-update-vw.timer:\n%s", strings.Join(runner.calls, "\n"))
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

	// 3. Validate failure on updated drop must roll back snippet to previous content and skip reload.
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

	// 4. Switch vw to --update-mode podman: injects AutoUpdate=registry and disables podctl-update-vw.timer.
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
	if !strings.Contains(podmanCalls, "[root] systemctl disable --now podctl-update-vw.timer") {
		t.Fatalf("expected system podctl-update-vw.timer disabled before prune:\n%s", podmanCalls)
	}
	if !strings.Contains(podmanCalls, "[vw] systemctl --user enable --now podman-auto-update.timer") {
		t.Fatalf("expected podman-auto-update.timer enabled:\n%s", podmanCalls)
	}
	if _, err := os.Stat(sysTimerPath); !os.IsNotExist(err) {
		t.Fatalf("expected system timer pruned after mode switch, err=%v", err)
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
	if _, err := eng.Apply(context.Background(), stacks, nil, Options{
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
			"gw_ts_authkey":           "tskey-gw",
			"gw_cloudflare_api_token": "cf-token",
			"gw_google_client_id":     "google-id",
			"gw_google_client_secret": "google-secret",
			"gw_jwt_shared_key":       "jwt-key",
			"admin_email":             "admin@example.test",
			"base_domain":             "example.test",
			"site_domain":             "home.example.test",
			"tailnet_domain":          "tail0000.ts.net",
			"gw_tailscale_ip":         "100.64.0.10",
			"parent_emails_regex":     "^parent@example\\.test$",
			"kid_emails_regex":        "^kid@example\\.test$",
			"trusted_proxies":         "100.64.0.0/10 192.168.1.0/24",
			"local_ip_cidrs":          "192.168.1.0/24 10.0.0.0/8",
			"remote_ip_cidrs":         "100.64.0.0/10",
			"vw_ts_authkey":           "tskey-vw",
			"vw_admin_token":          "vw-admin",
			"vw_domain":               "https://vw.home.example.test",
		}},
		Out: &out,
	}

	if _, err := eng.Apply(context.Background(), stacks, nil, Options{
		BinPath:     "/usr/local/bin/podctl",
		VarsPath:    varsPath,
		SystemdDir:  sysDir,
		NftablesDir: nftDir,
	}); err != nil {
		t.Fatalf("Apply real gw+vw failed: %v", err)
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

	// Verify rendered Quadlet .build and .container units (without .tmpl suffix).
	buildUnit, err := os.ReadFile(filepath.Join(homes, "gw", ".config", "containers", "systemd", "caddy-custom.build"))
	if err != nil || !strings.Contains(string(buildUnit), "File="+filepath.Join(homes, "gw", ".config", "containers", "systemd", "caddy-custom.containerfile")) {
		t.Fatalf("unexpected caddy-custom.build:\n%s\nerr=%v", string(buildUnit), err)
	}
	caddyCtr, err := os.ReadFile(filepath.Join(homes, "gw", ".config", "containers", "systemd", "gw-caddy.container"))
	if err != nil || !strings.Contains(string(caddyCtr), `Environment="LOCAL_IP_CIDRS=192.168.1.0/24 10.0.0.0/8"`) {
		t.Fatalf("unexpected gw-caddy.container:\n%s\nerr=%v", string(caddyCtr), err)
	}

	// Verify Corefile rendered domain escape and preserved CoreDNS {{ .Name }} template syntax.
	corefile, err := os.ReadFile(filepath.Join(homes, "gw", "config", "Corefile"))
	if err != nil {
		t.Fatalf("read Corefile: %v", err)
	}
	coreText := string(corefile)
	if !strings.Contains(coreText, `match "^.+\.home\.example\.test\.$"`) || !strings.Contains(coreText, `answer "{{ .Name }} 60 IN A 100.64.0.10"`) {
		t.Fatalf("unexpected Corefile:\n%s", coreText)
	}

	// Verify vw dropped into gw/config/services/vw/vw.caddy and gw/config/portal-links/vw/links.caddy.
	vwDrop, err := os.ReadFile(filepath.Join(homes, "gw", "config", "services", "vw", "vw.caddy"))
	if err != nil || !strings.Contains(string(vwDrop), "vw.{$SITE_DOMAIN}") {
		t.Fatalf("unexpected vw.caddy drop:\n%s\nerr=%v", string(vwDrop), err)
	}
	vwLinksDrop, err := os.ReadFile(filepath.Join(homes, "gw", "config", "portal-links", "vw", "links.caddy"))
	if err != nil || !strings.Contains(string(vwLinksDrop), `ui link "VaultWarden"`) {
		t.Fatalf("unexpected vw links.caddy drop:\n%s\nerr=%v", string(vwLinksDrop), err)
	}
	if !strings.Contains(joinedCalls, "[gw] podman exec gw-caddy caddy validate --config /etc/caddy/Caddyfile") ||
		!strings.Contains(joinedCalls, "[gw] podman exec gw-caddy caddy reload --config /etc/caddy/Caddyfile") {
		t.Fatalf("expected gw-caddy validate and reload in:\n%s", joinedCalls)
	}
}
