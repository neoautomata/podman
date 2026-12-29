package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/podctl/podctl/internal/fsutil"
)

func TestLoadRealVWStack(t *testing.T) {
	vwDir := filepath.Join("..", "..", "stacks", "vw")
	st, err := LoadStack(vwDir)
	if err != nil {
		t.Fatalf("LoadStack(stacks/vw) failed: %v", err)
	}
	if st.Name != "vw" || st.User != "vw" || st.Rootful {
		t.Fatalf("unexpected vw stack metadata: %+v", st)
	}
	if st.Update.Mode != "delayed" || st.Update.MinAgeDays != 7 || len(st.Update.Images) != 2 {
		t.Fatalf("unexpected vw update config: %+v", st.Update)
	}
}

func TestLoadRealBRDStack(t *testing.T) {
	brdDir := filepath.Join("..", "..", "stacks", "brd")
	st, err := LoadStack(brdDir)
	if err != nil {
		t.Fatalf("LoadStack(stacks/brd) failed: %v", err)
	}
	if st.Name != "brd" || st.User != "brd" || st.Rootful || st.PrimaryUnit != "brd.service" {
		t.Fatalf("unexpected brd stack metadata: %+v", st)
	}
	if st.Update.Mode != "delayed" || st.Update.MinAgeDays != 7 || len(st.Update.Builds) != 1 || len(st.Update.Images) != 0 {
		t.Fatalf("unexpected brd update config: %+v", st.Update)
	}
	if len(st.Drops) != 3 {
		t.Fatalf("expected 3 brd drops, got %d", len(st.Drops))
	}
}

func TestLoadRealMTStack(t *testing.T) {
	mtDir := filepath.Join("..", "..", "stacks", "mt")
	st, err := LoadStack(mtDir)
	if err != nil {
		t.Fatalf("LoadStack(stacks/mt) failed: %v", err)
	}
	if st.Name != "mt" || st.User != "mt" || st.Rootful || st.PrimaryUnit != "mt.service" {
		t.Fatalf("unexpected mt stack metadata: %+v", st)
	}
	if st.Update.Mode != "delayed" || st.Update.MinAgeDays != 7 || len(st.Update.Builds) != 1 || len(st.Update.Images) != 0 {
		t.Fatalf("unexpected mt update config: %+v", st.Update)
	}
	if len(st.Drops) != 2 {
		t.Fatalf("expected 2 mt drops, got %d", len(st.Drops))
	}
	if !st.Backup.Enabled || len(st.Backup.SQLite) != 1 || st.Backup.SQLite[0].Name != "moneytracker" {
		t.Fatalf("unexpected mt backup config: %+v", st.Backup)
	}
}

func TestLoadRealFJStack(t *testing.T) {
	fjDir := filepath.Join("..", "..", "stacks", "fj")
	st, err := LoadStack(fjDir)
	if err != nil {
		t.Fatalf("LoadStack(stacks/fj) failed: %v", err)
	}
	wantUnits := []string{"fj-fj.service", "fj-ts.service"}
	if st.Name != "fj" || st.User != "fj" || st.Rootful || strings.Join(st.EffectiveStartUnits(), ",") != strings.Join(wantUnits, ",") {
		t.Fatalf("unexpected fj stack metadata: %+v", st)
	}
	if st.Update.Mode != "delayed" || st.Update.MinAgeDays != 7 || len(st.Update.Images) != 2 {
		t.Fatalf("unexpected fj update config: %+v", st.Update)
	}
	if len(st.Drops) != 4 {
		t.Fatalf("expected 4 fj drops, got %d", len(st.Drops))
	}
	if !st.Backup.Enabled || len(st.Backup.SQLite) != 1 || st.Backup.SQLite[0].Name != "forgejo" {
		t.Fatalf("unexpected fj backup config: %+v", st.Backup)
	}
}

func TestLoadRealImmichStack(t *testing.T) {
	immichDir := filepath.Join("..", "..", "stacks", "immich")
	st, err := LoadStack(immichDir)
	if err != nil {
		t.Fatalf("LoadStack(stacks/immich) failed: %v", err)
	}
	wantUnits := []string{"immich-db.service", "immich-valkey.service", "immich-ml.service", "immich-server.service", "immich-ts.service"}
	if st.Name != "immich" || st.User != "immich" || st.Rootful || strings.Join(st.EffectiveStartUnits(), ",") != strings.Join(wantUnits, ",") {
		t.Fatalf("unexpected immich stack metadata: %+v", st)
	}
	if st.Update.Mode != "delayed" || st.Update.MinAgeDays != 7 || len(st.Update.Images) != 4 {
		t.Fatalf("unexpected immich update config: %+v", st.Update)
	}
	if st.Update.Images[1].GitHubRepo != "immich-app/immich" || st.Update.Images[2].GitHubRepo != "immich-app/immich" {
		t.Fatalf("expected github_repo on immich-server and immich-ml, got %+v", st.Update.Images)
	}
	if len(st.Drops) != 2 {
		t.Fatalf("expected 2 immich drops, got %d", len(st.Drops))
	}
	if !st.Backup.Enabled || len(st.Backup.Volumes) != 1 || st.Backup.Volumes[0] != "immich-ts-state" {
		t.Fatalf("unexpected immich backup config: %+v", st.Backup)
	}
}

func TestLoadRealNotifyStack(t *testing.T) {
	notifyDir := filepath.Join("..", "..", "stacks", "notify")
	st, err := LoadStack(notifyDir)
	if err != nil {
		t.Fatalf("LoadStack(stacks/notify) failed: %v", err)
	}
	if st.Name != "notify" || st.PrimaryUnit != "notify-pod.service" {
		t.Fatalf("unexpected notify stack metadata: %+v", st)
	}
	if st.Update.Mode != "delayed" || st.Update.MinAgeDays != 7 || len(st.Update.Images) != 4 {
		t.Fatalf("unexpected notify update config: %+v", st.Update)
	}
	if len(st.Drops) != 2 {
		t.Fatalf("expected 2 notify drops, got %d", len(st.Drops))
	}
	if !st.Backup.Enabled || len(st.Backup.SQLite) != 1 || st.Backup.SQLite[0].Name != "ntfy-auth" {
		t.Fatalf("unexpected notify backup config: %+v", st.Backup)
	}
}

func TestLoadRealIsolatedStacks(t *testing.T) {
	cases := []struct {
		name      string
		wantStart []string
	}{
		{"iot", []string{"iot-mqtt.service", "iot-pod.service"}},
		{"pm", []string{"pm-pm.service", "pm-ts.service"}},
		{"vmetrics", []string{"vmetrics-logs.service", "vmetrics-pod.service"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st, err := LoadStack(filepath.Join("..", "..", "stacks", tc.name))
			if err != nil {
				t.Fatalf("LoadStack(stacks/%s) failed: %v", tc.name, err)
			}
			if strings.Join(st.EffectiveStartUnits(), ",") != strings.Join(tc.wantStart, ",") {
				t.Fatalf("stacks/%s start units = %v, want %v", tc.name, st.EffectiveStartUnits(), tc.wantStart)
			}
		})
	}
}

func TestValidateGitHubRepo(t *testing.T) {
	cases := []struct {
		repo    string
		wantErr bool
	}{
		{"immich-app/immich", false},
		{"owner.1/repo_2-test", false},
		{"", true},
		{"immich-app", true},
		{"immich-app/immich/extra", true},
		{"../immich", true},
		{"immich/..", true},
		{"./immich", true},
		{"immich/.", true},
		{"immich app/repo", true},
	}
	for _, tc := range cases {
		err := validateGitHubRepo(tc.repo)
		if (err != nil) != tc.wantErr {
			t.Errorf("validateGitHubRepo(%q) err=%v, wantErr=%v", tc.repo, err, tc.wantErr)
		}
	}
}

func TestDiscoverRealGWAndVWStacksOrder(t *testing.T) {
	stacks, err := DiscoverStacks(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("DiscoverStacks(repo) failed: %v", err)
	}
	if _, ok := stacks["gw"]; !ok {
		t.Fatal("expected gw stack in repo")
	}
	if _, ok := stacks["brd"]; !ok {
		t.Fatal("expected brd stack in repo")
	}
	if _, ok := stacks["fj"]; !ok {
		t.Fatal("expected fj stack in repo")
	}
	if _, ok := stacks["immich"]; !ok {
		t.Fatal("expected immich stack in repo")
	}
	if _, ok := stacks["mt"]; !ok {
		t.Fatal("expected mt stack in repo")
	}
	if _, ok := stacks["vw"]; !ok {
		t.Fatal("expected vw stack in repo")
	}
	if len(stacks["gw"].PortRedirects) != 2 || stacks["gw"].PortRedirects[0].FromPort != 80 || stacks["gw"].PortRedirects[0].ToPort != 8080 {
		t.Fatalf("unexpected gw PortRedirects: %+v", stacks["gw"].PortRedirects)
	}
	iot, ok := stacks["iot"]
	if !ok {
		t.Fatal("expected iot stack in repo")
	}
	if len(iot.UdevDevices) != 1 || iot.UdevDevices[0].Subsystem != "tty" || iot.UdevDevices[0].DeviceVar != "zigbee_device" || iot.UdevDevices[0].Mode != "0660" {
		t.Fatalf("expected iot udev_devices for zigbee_device, got %+v", iot.UdevDevices)
	}
	ordered, err := TopologicalOrder(stacks, nil)
	if err != nil {
		t.Fatalf("TopologicalOrder failed: %v", err)
	}
	if len(ordered) != len(stacks) {
		t.Fatalf("ordered length = %d, want %d", len(ordered), len(stacks))
	}
	pos := make(map[string]int, len(ordered))
	for i, st := range ordered {
		if _, dup := pos[st.Name]; dup {
			t.Fatalf("duplicate stack %q in ordered output", st.Name)
		}
		pos[st.Name] = i
	}
	for name := range stacks {
		if _, ok := pos[name]; !ok {
			t.Fatalf("missing stack %q in ordered output", name)
		}
	}
	gwDropCount := 0
	for _, st := range ordered {
		for _, drop := range st.Drops {
			if pos[drop.TargetStack] >= pos[st.Name] {
				t.Fatalf("drop target %q (pos %d) must precede %q (pos %d)", drop.TargetStack, pos[drop.TargetStack], st.Name, pos[st.Name])
			}
			if drop.TargetStack == "gw" {
				gwDropCount++
			}
		}
	}
	if gwDropCount == 0 {
		t.Fatal("expected at least one stack with a drop targeting gw")
	}
}

func TestHostVarsSaveAndLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vars.toml")
	hv, err := LoadHostVars(path)
	if err != nil {
		t.Fatalf("LoadHostVars missing file: %v", err)
	}
	hv.Global["base_domain"] = "example.test"
	hv.Set("vw", "domain", "vault.example.test")

	if err := SaveHostVars(path, hv); err != nil {
		t.Fatalf("SaveHostVars: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 mode on vars.toml, got %v err=%v", info.Mode().Perm(), err)
	}

	loaded, err := LoadHostVars(path)
	if err != nil {
		t.Fatalf("LoadHostVars reload: %v", err)
	}
	val, ok := loaded.Get("vw", "domain")
	if !ok || val != "vault.example.test" {
		t.Fatalf("Get stack var: val=%q ok=%v", val, ok)
	}
	val, ok = loaded.Get("vw", "base_domain")
	if !ok || val != "example.test" {
		t.Fatalf("Get global fallback: val=%q ok=%v", val, ok)
	}
}

func TestMixedNetworkValidation(t *testing.T) {
	// Valid mixed-network stack (one internal-only container + one dual-homed container).
	validDir := t.TempDir()
	writeFile(t, filepath.Join(validDir, "net.network"), "[Network]\nSubnet=10.89.100.0/24\nInternal=true\n")
	writeFile(t, filepath.Join(validDir, "ts.container"), "[Container]\nImage=ts:1\nNetwork=podman\nNetwork=net.network:ip=10.89.100.2\n")
	writeFile(t, filepath.Join(validDir, "app.container"), "[Container]\nImage=app:1\nNetwork=net.network\nIP=10.89.100.10\n")
	writeFile(t, filepath.Join(validDir, "stack.toml"), `
name = "mix"
start_units = ["ts.service", "app.service"]
units = ["net.network", "ts.container", "app.container"]
`)
	if _, err := LoadStack(validDir); err != nil {
		t.Fatalf("valid mixed-network stack failed: %v", err)
	}

	// Duplicate static IP must fail.
	dupDir := t.TempDir()
	writeFile(t, filepath.Join(dupDir, "net.network"), "[Network]\nInternal=true\n")
	writeFile(t, filepath.Join(dupDir, "ts.container"), "[Container]\nImage=ts:1\nNetwork=podman\nNetwork=net.network:ip=10.89.100.10\n")
	writeFile(t, filepath.Join(dupDir, "app.container"), "[Container]\nImage=app:1\nNetwork=net.network\nIP=10.89.100.10\n")
	writeFile(t, filepath.Join(dupDir, "stack.toml"), `
name = "dup"
start_units = ["ts.service", "app.service"]
units = ["net.network", "ts.container", "app.container"]
`)
	if _, err := LoadStack(dupDir); err == nil || !strings.Contains(err.Error(), "duplicate static IP") {
		t.Fatalf("expected duplicate static IP error, got %v", err)
	}

	// Top-level IP= with multiple Network= entries must fail.
	multiIPDir := t.TempDir()
	writeFile(t, filepath.Join(multiIPDir, "net.network"), "[Network]\nInternal=true\n")
	writeFile(t, filepath.Join(multiIPDir, "ts.container"), "[Container]\nImage=ts:1\nNetwork=podman\nNetwork=net.network\nIP=10.89.100.2\n")
	writeFile(t, filepath.Join(multiIPDir, "stack.toml"), `
name = "multiip"
primary_unit = "ts.service"
units = ["net.network", "ts.container"]
`)
	if _, err := LoadStack(multiIPDir); err == nil || !strings.Contains(err.Error(), "cannot use top-level IP=") {
		t.Fatalf("expected top-level IP error, got %v", err)
	}

	// Pod unit referencing an internal network with a duplicate static IP against a standalone container must fail.
	podDupDir := t.TempDir()
	writeFile(t, filepath.Join(podDupDir, "net.network"), "[Network]\nSubnet=10.89.105.0/24\nInternal=true\n")
	writeFile(t, filepath.Join(podDupDir, "app.pod"), "[Pod]\nPodName=app\nNetwork=podman\nNetwork=net.network:ip=10.89.105.10\n")
	writeFile(t, filepath.Join(podDupDir, "logs.container"), "[Container]\nImage=logs:1\nNetwork=net.network\nIP=10.89.105.10\n")
	writeFile(t, filepath.Join(podDupDir, "stack.toml"), `
name = "poddup"
start_units = ["logs.service", "app-pod.service"]
units = ["net.network", "app.pod", "logs.container"]
`)
	if _, err := LoadStack(podDupDir); err == nil || !strings.Contains(err.Error(), "duplicate static IP") {
		t.Fatalf("expected pod/container duplicate static IP error, got %v", err)
	}
}

func TestTopologicalOrderDropsAndCycles(t *testing.T) {
	stacks := map[string]*Stack{
		"caddy": {
			Name: "caddy",
			DropSlots: map[string]DropSlotSpec{
				"sites": {Dir: "config/sites.d"},
			},
		},
		"vw": {
			Name: "vw",
			Drops: []DropSpec{
				{TargetStack: "caddy", Slot: "sites", Filename: "10-vw.caddy", Src: "drops/vw.tmpl"},
			},
		},
	}

	ordered, err := TopologicalOrder(stacks, nil)
	if err != nil {
		t.Fatalf("TopologicalOrder failed: %v", err)
	}
	if len(ordered) != 2 || ordered[0].Name != "caddy" || ordered[1].Name != "vw" {
		t.Fatalf("expected [caddy, vw], got [%s, %s]", ordered[0].Name, ordered[1].Name)
	}

	// Add cyclic drop from caddy -> vw.
	stacks["vw"].DropSlots = map[string]DropSlotSpec{"hooks": {Dir: "hooks.d"}}
	stacks["caddy"].Drops = []DropSpec{{TargetStack: "vw", Slot: "hooks", Filename: "a", Src: "b"}}
	if _, err := TopologicalOrder(stacks, nil); err == nil || !strings.Contains(err.Error(), "cyclic") {
		t.Fatalf("expected cycle error, got %v", err)
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestLoadHostConfig(t *testing.T) {
	tmp := t.TempDir()
	missing := filepath.Join(tmp, "missing.toml")
	cfg, err := LoadHostConfig(missing)
	if err != nil {
		t.Fatalf("LoadHostConfig missing failed: %v", err)
	}
	if cfg.StateDir != DefaultStateDir || cfg.VarsPath != DefaultVarsPath || cfg.BinPath != DefaultBinPath {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}

	valid := filepath.Join(tmp, "config.toml")
	writeFile(t, valid, "repo_path = \"/srv/repo\"\nstate_dir = \"/srv/state\"\n")
	cfg, err = LoadHostConfig(valid)
	if err != nil {
		t.Fatalf("LoadHostConfig valid failed: %v", err)
	}
	if cfg.RepoPath != "/srv/repo" || cfg.StateDir != "/srv/state" || cfg.VarsPath != DefaultVarsPath {
		t.Fatalf("unexpected loaded config: %+v", cfg)
	}

	bad := filepath.Join(tmp, "bad.toml")
	writeFile(t, bad, "unknown_key = true\n")
	if _, err := LoadHostConfig(bad); err == nil {
		t.Fatal("expected error for unknown key in config.toml")
	}
}

func TestParseFileMode(t *testing.T) {
	mode, err := ParseFileMode("", 0o644)
	if err != nil || mode != 0o644 {
		t.Fatalf("empty mode fallback: mode=%o err=%v", mode, err)
	}
	mode, err = ParseFileMode("0640", 0o644)
	if err != nil || mode != 0o640 {
		t.Fatalf("valid mode: mode=%o err=%v", mode, err)
	}
	for _, bad := range []string{"4755", "2755", "1777", "1000", "notoctal"} {
		if _, err := ParseFileMode(bad, 0o644); err == nil {
			t.Fatalf("expected error for mode %q", bad)
		}
	}
}

func TestDiscoverStacksAndExplicitZeroMinAge(t *testing.T) {
	repo := t.TempDir()
	stackDir := filepath.Join(repo, "stacks", "app")
	if err := os.MkdirAll(stackDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(stackDir, "app.container"), "[Container]\nImage=example/app:1\n")
	writeFile(t, filepath.Join(stackDir, "stack.toml"), `
name = "app"
primary_unit = "app.service"
units = ["app.container"]

[update]
mode = "delayed"
min_age_days = 0
`)

	stacks, err := DiscoverStacks(repo)
	if err != nil {
		t.Fatalf("DiscoverStacks failed: %v", err)
	}
	st, ok := stacks["app"]
	if !ok {
		t.Fatalf("expected app stack in %v", stacks)
	}
	if st.Update.MinAgeDays != 0 {
		t.Fatalf("expected explicit min_age_days=0 preserved, got %d", st.Update.MinAgeDays)
	}
}

func TestMixedNetworkIPv6CommaOptionsAndSections(t *testing.T) {
	// Valid comma options with IPv6 and ignored semicolon comment or [Unit] section.
	validDir := t.TempDir()
	writeFile(t, filepath.Join(validDir, "net.network"), "[Network]\nInternal=true\n")
	writeFile(t, filepath.Join(validDir, "a.container"), strings.Join([]string{
		"[Unit]",
		"Network=nonexistent.network:ip=10.0.0.1",
		"[Container]",
		"; Network=nonexistent.network:ip=10.0.0.1",
		"Image=app:1",
		"Network=net.network:ip=10.89.100.2,ip6=fd00::2,alias=a",
	}, "\n")+"\n")
	writeFile(t, filepath.Join(validDir, "b.container"), strings.Join([]string{
		"[Container]",
		"Image=app:2",
		"Network=net.network:ip=10.89.100.3,ip6=fd00::3",
	}, "\n")+"\n")
	writeFile(t, filepath.Join(validDir, "stack.toml"), `
name = "ipv6ok"
start_units = ["a.service", "b.service"]
units = ["net.network", "a.container", "b.container"]
`)
	if _, err := LoadStack(validDir); err != nil {
		t.Fatalf("valid IPv6 mixed-network stack failed: %v", err)
	}

	// Duplicate IPv6 address must fail.
	dupDir := t.TempDir()
	writeFile(t, filepath.Join(dupDir, "net.network"), "[Network]\nInternal=true\n")
	writeFile(t, filepath.Join(dupDir, "a.container"), "[Container]\nImage=app:1\nNetwork=net.network:ip=10.89.100.2,ip6=fd00::2\n")
	writeFile(t, filepath.Join(dupDir, "b.container"), "[Container]\nImage=app:2\nNetwork=net.network:ip=10.89.100.3,ip6=fd00::2\n")
	writeFile(t, filepath.Join(dupDir, "stack.toml"), `
name = "ipv6dup"
start_units = ["a.service", "b.service"]
units = ["net.network", "a.container", "b.container"]
`)
	if _, err := LoadStack(dupDir); err == nil || !strings.Contains(err.Error(), "duplicate static IP fd00::2") {
		t.Fatalf("expected duplicate IPv6 error, got %v", err)
	}
}

func TestValidateUnitNamesAndUpdateService(t *testing.T) {
	for _, badUnit := range []string{"-flag.service", "bad/unit.service", "bad unit.service", "../app.service"} {
		dir := t.TempDir()
		writeFile(t, filepath.Join(dir, "app.container"), "[Container]\nImage=app:1\n")
		writeFile(t, filepath.Join(dir, "stack.toml"), `
name = "badunit"
start_units = ["`+badUnit+`"]
units = ["app.container"]
`)
		if _, err := LoadStack(dir); err == nil {
			t.Fatalf("expected error for invalid start_unit %q", badUnit)
		}
	}

	for _, badSvc := range []string{"-svc.service", "dir/svc.service", "svc..name", "bad svc.service"} {
		dir := t.TempDir()
		writeFile(t, filepath.Join(dir, "app.container"), "[Container]\nImage=app:1\n")
		writeFile(t, filepath.Join(dir, "stack.toml"), `
name = "badsvc"
primary_unit = "app.service"
units = ["app.container"]

[[update.images]]
repo = "docker.io/library/alpine"
local_image = "localhost/alpine:latest"
tag_pattern = "^[0-9]+\\.[0-9]+$"
service = "`+badSvc+`"
`)
		if _, err := LoadStack(dir); err == nil {
			t.Fatalf("expected error for invalid update.images service %q", badSvc)
		}
	}
}

func TestValidateSecretName(t *testing.T) {
	cases := []struct {
		name    string
		input   string
		wantErr bool
	}{
		{name: "alphanumeric with underscore", input: "db_password", wantErr: false},
		{name: "dots and dashes", input: "api.key-1", wantErr: false},
		{name: "single char", input: "A", wantErr: false},
		{name: "leading digit", input: "0secret", wantErr: false},
		{name: "empty", input: "", wantErr: true},
		{name: "leading dash", input: "-flag", wantErr: true},
		{name: "leading dot", input: ".hidden", wantErr: true},
		{name: "leading underscore", input: "_internal", wantErr: true},
		{name: "whitespace", input: "my secret", wantErr: true},
		{name: "slash", input: "dir/secret", wantErr: true},
		{name: "newline", input: "sec\nret", wantErr: true},
		{name: "dollar sign", input: "sec$ret", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateSecretName(tc.input)
			if (err != nil) != tc.wantErr {
				t.Fatalf("ValidateSecretName(%q) error = %v, wantErr = %v", tc.input, err, tc.wantErr)
			}
		})
	}

	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "app.container"), "[Container]\nImage=app:1\n")
	writeFile(t, filepath.Join(dir, "stack.toml"), `
name = "badsec"
primary_unit = "app.service"
units = ["app.container"]

[[secrets]]
name = "-bad-secret"
prompt = "Bad secret"
`)
	if _, err := LoadStack(dir); err == nil || !strings.Contains(err.Error(), "invalid secret name") {
		t.Fatalf("expected invalid secret name error from LoadStack, got %v", err)
	}
}

func TestMinAgeDaysUpperBound(t *testing.T) {
	cases := []struct {
		name       string
		minAgeDays string
		wantErr    bool
		errSubstr  string
	}{
		{name: "at maximum", minAgeDays: "36500", wantErr: false},
		{name: "above maximum", minAgeDays: "36501", wantErr: true, errSubstr: "exceeds maximum"},
		{name: "negative", minAgeDays: "-1", wantErr: true, errSubstr: "non-negative"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeFile(t, filepath.Join(dir, "app.container"), "[Container]\nImage=app:1\n")
			writeFile(t, filepath.Join(dir, "stack.toml"), `
name = "age"
primary_unit = "app.service"
units = ["app.container"]

[update]
mode = "delayed"
min_age_days = `+tc.minAgeDays+`
`)
			_, err := LoadStack(dir)
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), tc.errSubstr) {
					t.Fatalf("LoadStack min_age_days=%s: got err=%v, want substring %q", tc.minAgeDays, err, tc.errSubstr)
				}
			} else if err != nil {
				t.Fatalf("LoadStack min_age_days=%s: unexpected err=%v", tc.minAgeDays, err)
			}
		})
	}
}

func TestLoadHostConfigRejectsInvalidPaths(t *testing.T) {
	fields := []string{"repo_path", "state_dir", "vars_path", "bin_path", "restic_conf_dir", "restic_config_path"}
	cases := []struct {
		name    string
		value   string
		wantErr string
	}{
		{name: "newline", value: `/srv/bad\npath`, wantErr: "control character"},
		{name: "carriage return", value: `/srv/bad\rpath`, wantErr: "control character"},
		{name: "nul", value: `/srv/bad\u0000path`, wantErr: "control character"},
		{name: "relative path", value: `relative/path`, wantErr: "path must be absolute"},
		{name: "parent traversal", value: `/srv/bad/../path`, wantErr: "parent traversal"},
	}
	for _, field := range fields {
		for _, tc := range cases {
			t.Run(field+"_"+tc.name, func(t *testing.T) {
				cfgPath := filepath.Join(t.TempDir(), "config.toml")
				writeFile(t, cfgPath, field+` = "`+tc.value+`"`+"\n")
				_, err := LoadHostConfig(cfgPath)
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("LoadHostConfig(%s with %s): got err=%v, want substring %q", field, tc.name, err, tc.wantErr)
				}
			})
		}
	}
}

func TestTopologicalOrderDropFilenameCollision(t *testing.T) {
	cases := []struct {
		name      string
		fileA     string
		fileB     string
		slotB     string
		wantErr   bool
		errSubstr string
	}{
		{
			name:      "exact collision",
			fileA:     "10-app.caddy",
			fileB:     "10-app.caddy",
			slotB:     "sites",
			wantErr:   true,
			errSubstr: "drop filename collision",
		},
		{
			name:      "cleaned path collision",
			fileA:     "10-app.caddy",
			fileB:     "./sub/../10-app.caddy",
			slotB:     "sites",
			wantErr:   true,
			errSubstr: "drop filename collision",
		},
		{
			name:    "different filenames",
			fileA:   "10-a.caddy",
			fileB:   "20-b.caddy",
			slotB:   "sites",
			wantErr: false,
		},
		{
			name:    "different slots",
			fileA:   "10-app.caddy",
			fileB:   "10-app.caddy",
			slotB:   "links",
			wantErr: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stacks := map[string]*Stack{
				"gw": {
					Name: "gw",
					DropSlots: map[string]DropSlotSpec{
						"sites": {Dir: "config/sites.d"},
						"links": {Dir: "config/links.d"},
					},
				},
				"appa": {
					Name: "appa",
					Drops: []DropSpec{
						{TargetStack: "gw", Slot: "sites", Filename: tc.fileA, Src: "a.caddy"},
					},
				},
				"appb": {
					Name: "appb",
					Drops: []DropSpec{
						{TargetStack: "gw", Slot: tc.slotB, Filename: tc.fileB, Src: "b.caddy"},
					},
				},
			}
			_, err := TopologicalOrder(stacks, nil)
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), tc.errSubstr) {
					t.Fatalf("TopologicalOrder: got err=%v, want substring %q", err, tc.errSubstr)
				}
			} else if err != nil {
				t.Fatalf("TopologicalOrder: unexpected err=%v", err)
			}
		})
	}
}

func TestParseContainerNetworks(t *testing.T) {
	cases := []struct {
		name         string
		content      string
		wantNetworks []containerNetworkEntry
		wantTopIPs   []string
	}{
		{
			name: "ignores non-container sections and comments",
			content: strings.Join([]string{
				"[Unit]",
				"Network=ignored.network:ip=10.0.0.1",
				"IP=10.0.0.2",
				"[Container]",
				"# Network=comment.network:ip=10.0.0.3",
				"; Network=semi.network:ip=10.0.0.4",
				"Network=podman",
				"Network=net.network:ip=10.89.100.2,ip6=fd00::2,alias=app",
				"[Install]",
				"Network=after.network:ip=10.0.0.5",
			}, "\n"),
			wantNetworks: []containerNetworkEntry{
				{name: "podman"},
				{name: "net.network", ips: []string{"10.89.100.2", "fd00::2"}},
			},
		},
		{
			name: "top-level IP and IP6 with empty values ignored",
			content: strings.Join([]string{
				"[Container]",
				"Network=net.network",
				"IP=10.89.100.10",
				"IP=",
				"IP6=fd00::10",
				"IP6=",
			}, "\n"),
			wantNetworks: []containerNetworkEntry{
				{name: "net.network"},
			},
			wantTopIPs: []string{"10.89.100.10", "fd00::10"},
		},
		{
			name: "network options with empty ip ignored",
			content: strings.Join([]string{
				"[Container]",
				"Network=net.network:ip=,ip6=,alias=web",
			}, "\n"),
			wantNetworks: []containerNetworkEntry{
				{name: "net.network"},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := parseContainerNetworks(tc.content)
			if len(got.networks) != len(tc.wantNetworks) {
				t.Fatalf("networks count = %d, want %d: %+v", len(got.networks), len(tc.wantNetworks), got.networks)
			}
			for i, wantNet := range tc.wantNetworks {
				gotNet := got.networks[i]
				if gotNet.name != wantNet.name || strings.Join(gotNet.ips, ",") != strings.Join(wantNet.ips, ",") {
					t.Fatalf("network[%d] = %+v, want %+v", i, gotNet, wantNet)
				}
			}
			if strings.Join(got.topLevelIPs, ",") != strings.Join(tc.wantTopIPs, ",") {
				t.Fatalf("topLevelIPs = %v, want %v", got.topLevelIPs, tc.wantTopIPs)
			}
		})
	}
}

func TestValidateUpdateBuilds(t *testing.T) {
	baseStack := func(t *testing.T, builds []UpdateBuildSpec) *Stack {
		t.Helper()
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "app.container"), []byte("[Container]\nImage=localhost/app:latest\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return &Stack{
			Name:        "gw",
			User:        "gw",
			PrimaryUnit: "gw.service",
			Units:       []string{"app.container"},
			Dir:         dir,
			HostVars:    []HostVarSpec{{Name: "phone_mon_repo", Prompt: "Repo path"}},
			Update: UpdateSpec{
				Mode:       "delayed",
				MinAgeDays: 7,
				Builds:     builds,
			},
		}
	}

	cases := []struct {
		name    string
		builds  []UpdateBuildSpec
		wantErr string
	}{
		{
			name: "valid base image and go modules",
			builds: []UpdateBuildSpec{{
				Containerfile: "caddy-custom.containerfile",
				LocalImage:    "localhost/caddy-cloudflare:latest",
				Service:       "gw-caddy.service",
				BaseImage: &UpdateBuildBaseSpec{
					Repo:       "docker.io/caddy",
					TagPattern: `^[0-9]+\.[0-9]+\.[0-9]+$`,
					BuildArg:   "CADDY_VERSION",
				},
				GoModules: []UpdateGoModuleSpec{{
					Module:   "github.com/caddy-dns/cloudflare",
					BuildArg: "CF_DNS_VERSION",
				}},
			}},
		},
		{
			name: "missing base_image and go_modules",
			builds: []UpdateBuildSpec{{
				Containerfile: "caddy-custom.containerfile",
				LocalImage:    "localhost/caddy-cloudflare:latest",
				Service:       "gw-caddy.service",
			}},
			wantErr: "requires base_image, go_modules, or source_repo_var",
		},
		{
			name: "valid local source build",
			builds: []UpdateBuildSpec{{
				Containerfile: "pm-server.containerfile",
				LocalImage:    "localhost/phonemon-server:latest",
				Service:       "pm-pm.service",
				SourceRepoVar: "phone_mon_repo",
				SourceSubdir:  "server",
				SourceBranch:  "main",
				SourcePull:    true,
			}},
		},
		{
			name: "undeclared source_repo_var",
			builds: []UpdateBuildSpec{{
				Containerfile: "pm-server.containerfile",
				LocalImage:    "localhost/phonemon-server:latest",
				Service:       "pm-pm.service",
				SourceRepoVar: "missing_repo_var",
			}},
			wantErr: "not declared in host_vars",
		},
		{
			name: "source_subdir without source_repo_var",
			builds: []UpdateBuildSpec{{
				Containerfile: "pm-server.containerfile",
				LocalImage:    "localhost/phonemon-server:latest",
				Service:       "pm-pm.service",
				GoModules:     []UpdateGoModuleSpec{{Module: "github.com/a/b", BuildArg: "MOD_V"}},
				SourceSubdir:  "server",
			}},
			wantErr: "require source_repo_var",
		},
		{
			name: "path traversal in containerfile",
			builds: []UpdateBuildSpec{{
				Containerfile: "../evil.containerfile",
				LocalImage:    "localhost/caddy-cloudflare:latest",
				Service:       "gw-caddy.service",
				GoModules:     []UpdateGoModuleSpec{{Module: "github.com/a/b", BuildArg: "MOD_V"}},
			}},
			wantErr: "containerfile",
		},
		{
			name: "duplicate build_arg",
			builds: []UpdateBuildSpec{{
				Containerfile: "caddy-custom.containerfile",
				LocalImage:    "localhost/caddy-cloudflare:latest",
				Service:       "gw-caddy.service",
				BaseImage: &UpdateBuildBaseSpec{
					Repo:       "docker.io/caddy",
					TagPattern: `^[0-9]+\.[0-9]+\.[0-9]+$`,
					BuildArg:   "DUP_ARG",
				},
				GoModules: []UpdateGoModuleSpec{{
					Module:   "github.com/caddy-dns/cloudflare",
					BuildArg: "DUP_ARG",
				}},
			}},
			wantErr: "duplicate build_arg",
		},
		{
			name: "invalid go module path",
			builds: []UpdateBuildSpec{{
				Containerfile: "caddy-custom.containerfile",
				LocalImage:    "localhost/caddy-cloudflare:latest",
				Service:       "gw-caddy.service",
				GoModules:     []UpdateGoModuleSpec{{Module: "not-a-module", BuildArg: "MOD_V"}},
			}},
			wantErr: "invalid go module",
		},
		{
			name: "go module path with double slash",
			builds: []UpdateBuildSpec{{
				Containerfile: "caddy-custom.containerfile",
				LocalImage:    "localhost/caddy-cloudflare:latest",
				Service:       "gw-caddy.service",
				GoModules:     []UpdateGoModuleSpec{{Module: "github.com/a//b", BuildArg: "MOD_V"}},
			}},
			wantErr: "invalid go module",
		},
		{
			name: "valid subtree_versions",
			builds: []UpdateBuildSpec{{
				Containerfile: "pm-server.containerfile",
				LocalImage:    "localhost/phonemon-server:latest",
				Service:       "pm-pm.service",
				SourceRepoVar: "phone_mon_repo",
				SubtreeVersions: []UpdateSubtreeVersionSpec{
					{BuildArg: "SERVER_VERSION", Paths: []string{"server"}},
					{BuildArg: "LINUX_VERSION", Paths: []string{"desktop/cmd/phonemonctl", "install-linux.sh"}},
				},
			}},
		},
		{
			name: "subtree_versions without source_repo_var",
			builds: []UpdateBuildSpec{{
				Containerfile: "pm-server.containerfile",
				LocalImage:    "localhost/phonemon-server:latest",
				Service:       "pm-pm.service",
				GoModules:     []UpdateGoModuleSpec{{Module: "github.com/a/b", BuildArg: "MOD_V"}},
				SubtreeVersions: []UpdateSubtreeVersionSpec{
					{BuildArg: "SERVER_VERSION", Paths: []string{"server"}},
				},
			}},
			wantErr: "require source_repo_var",
		},
		{
			name: "subtree_versions invalid build_arg",
			builds: []UpdateBuildSpec{{
				Containerfile: "pm-server.containerfile",
				LocalImage:    "localhost/phonemon-server:latest",
				Service:       "pm-pm.service",
				SourceRepoVar: "phone_mon_repo",
				SubtreeVersions: []UpdateSubtreeVersionSpec{
					{BuildArg: "1BAD_ARG", Paths: []string{"server"}},
				},
			}},
			wantErr: "invalid subtree_versions build_arg",
		},
		{
			name: "subtree_versions duplicate build_arg",
			builds: []UpdateBuildSpec{{
				Containerfile: "pm-server.containerfile",
				LocalImage:    "localhost/phonemon-server:latest",
				Service:       "pm-pm.service",
				SourceRepoVar: "phone_mon_repo",
				SubtreeVersions: []UpdateSubtreeVersionSpec{
					{BuildArg: "SERVER_VERSION", Paths: []string{"server"}},
					{BuildArg: "SERVER_VERSION", Paths: []string{"android"}},
				},
			}},
			wantErr: "duplicate build_arg",
		},
		{
			name: "subtree_versions reserved SOURCE_COMMIT",
			builds: []UpdateBuildSpec{{
				Containerfile: "pm-server.containerfile",
				LocalImage:    "localhost/phonemon-server:latest",
				Service:       "pm-pm.service",
				SourceRepoVar: "phone_mon_repo",
				SubtreeVersions: []UpdateSubtreeVersionSpec{
					{BuildArg: "SOURCE_COMMIT", Paths: []string{"server"}},
				},
			}},
			wantErr: "duplicate build_arg",
		},
		{
			name: "subtree_versions reserved BUILD_VERSION",
			builds: []UpdateBuildSpec{{
				Containerfile: "pm-server.containerfile",
				LocalImage:    "localhost/phonemon-server:latest",
				Service:       "pm-pm.service",
				SourceRepoVar: "phone_mon_repo",
				SubtreeVersions: []UpdateSubtreeVersionSpec{
					{BuildArg: "BUILD_VERSION", Paths: []string{"server"}},
				},
			}},
			wantErr: "duplicate build_arg",
		},
		{
			name: "subtree_versions empty paths",
			builds: []UpdateBuildSpec{{
				Containerfile: "pm-server.containerfile",
				LocalImage:    "localhost/phonemon-server:latest",
				Service:       "pm-pm.service",
				SourceRepoVar: "phone_mon_repo",
				SubtreeVersions: []UpdateSubtreeVersionSpec{
					{BuildArg: "SERVER_VERSION", Paths: nil},
				},
			}},
			wantErr: "requires at least one path",
		},
		{
			name: "subtree_versions path leading colon",
			builds: []UpdateBuildSpec{{
				Containerfile: "pm-server.containerfile",
				LocalImage:    "localhost/phonemon-server:latest",
				Service:       "pm-pm.service",
				SourceRepoVar: "phone_mon_repo",
				SubtreeVersions: []UpdateSubtreeVersionSpec{
					{BuildArg: "SERVER_VERSION", Paths: []string{":!server"}},
				},
			}},
			wantErr: "cannot start with ':'",
		},
		{
			name: "subtree_versions path parent traversal",
			builds: []UpdateBuildSpec{{
				Containerfile: "pm-server.containerfile",
				LocalImage:    "localhost/phonemon-server:latest",
				Service:       "pm-pm.service",
				SourceRepoVar: "phone_mon_repo",
				SubtreeVersions: []UpdateSubtreeVersionSpec{
					{BuildArg: "SERVER_VERSION", Paths: []string{"../x"}},
				},
			}},
			wantErr: "stay inside its base directory",
		},
		{
			name: "subtree_versions path inner parent traversal",
			builds: []UpdateBuildSpec{{
				Containerfile: "pm-server.containerfile",
				LocalImage:    "localhost/phonemon-server:latest",
				Service:       "pm-pm.service",
				SourceRepoVar: "phone_mon_repo",
				SubtreeVersions: []UpdateSubtreeVersionSpec{
					{BuildArg: "SERVER_VERSION", Paths: []string{"server/../x"}},
				},
			}},
			wantErr: "cannot contain '..'",
		},
		{
			name: "subtree_versions path leading dash",
			builds: []UpdateBuildSpec{{
				Containerfile: "pm-server.containerfile",
				LocalImage:    "localhost/phonemon-server:latest",
				Service:       "pm-pm.service",
				SourceRepoVar: "phone_mon_repo",
				SubtreeVersions: []UpdateSubtreeVersionSpec{
					{BuildArg: "SERVER_VERSION", Paths: []string{"-server"}},
				},
			}},
			wantErr: "cannot start with '-'",
		},
		{
			name: "subtree_versions path control character",
			builds: []UpdateBuildSpec{{
				Containerfile: "pm-server.containerfile",
				LocalImage:    "localhost/phonemon-server:latest",
				Service:       "pm-pm.service",
				SourceRepoVar: "phone_mon_repo",
				SubtreeVersions: []UpdateSubtreeVersionSpec{
					{BuildArg: "SERVER_VERSION", Paths: []string{"server\n"}},
				},
			}},
			wantErr: "control characters",
		},
		{
			name: "subtree_versions path fileset metacharacters",
			builds: []UpdateBuildSpec{{
				Containerfile: "pm-server.containerfile",
				LocalImage:    "localhost/phonemon-server:latest",
				Service:       "pm-pm.service",
				SourceRepoVar: "phone_mon_repo",
				SubtreeVersions: []UpdateSubtreeVersionSpec{
					{BuildArg: "SERVER_VERSION", Paths: []string{"a|b"}},
				},
			}},
			wantErr: "reserved fileset characters",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := baseStack(t, tc.builds)
			err := st.Validate()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("expected nil error, got %v", err)
				}
				if !st.Update.HasUpdateTargets() {
					t.Fatal("expected HasUpdateTargets() == true")
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestValidateBackup(t *testing.T) {
	neg := -1
	baseStack := func(t *testing.T, backup BackupSpec) *Stack {
		t.Helper()
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "app-data.volume"), []byte("[Volume]\nVolumeName=app-data\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "app.container"), []byte("[Container]\nImage=localhost/app:latest\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return &Stack{
			Name:        "app",
			User:        "app",
			PrimaryUnit: "app.service",
			Units:       []string{"app-data.volume", "app.container"},
			Dir:         dir,
			Update:      UpdateSpec{Mode: "none"},
			Backup:      backup,
		}
	}

	cases := []struct {
		name    string
		backup  BackupSpec
		wantErr string
	}{
		{
			name:   "disabled empty",
			backup: BackupSpec{},
		},
		{
			name: "valid volumes excludes and sqlite",
			backup: BackupSpec{
				Enabled:       true,
				Volumes:       []string{"app-data"},
				IncludeConfig: true,
				Excludes:      []string{"app-data:tmp/**", "app-data:db.sqlite3*"},
				SQLite: []BackupSQLiteSpec{{
					Name:       "appdb",
					Volume:     "app-data",
					DBPath:     "db.sqlite3",
					BackupDir:  "/var/local/podctl-backups/app",
					FilePrefix: "backup-",
					FileSuffix: ".sqlite3",
				}},
				Pre: []BackupHookSpec{{
					Name:    "pre1",
					Command: "/usr/bin/true",
					Args:    []string{"--flag", "val"},
					Timeout: "30s",
				}},
			},
		},
		{
			name:    "fields when disabled",
			backup:  BackupSpec{Enabled: false, Volumes: []string{"app-data"}},
			wantErr: "backup.enabled = true",
		},
		{
			name:    "enabled with no targets",
			backup:  BackupSpec{Enabled: true},
			wantErr: "at least one",
		},
		{
			name:    "undeclared volume",
			backup:  BackupSpec{Enabled: true, Volumes: []string{"missing-vol"}},
			wantErr: "undeclared volume",
		},
		{
			name:    "duplicate volume",
			backup:  BackupSpec{Enabled: true, Volumes: []string{"app-data", "app-data"}},
			wantErr: "duplicate volume",
		},
		{
			name:    "exclude references unselected volume",
			backup:  BackupSpec{Enabled: true, Volumes: []string{"app-data"}, Excludes: []string{"other:tmp/**"}},
			wantErr: "not in backup.volumes",
		},
		{
			name:    "exclude parent traversal",
			backup:  BackupSpec{Enabled: true, Volumes: []string{"app-data"}, Excludes: []string{"app-data:../secret"}},
			wantErr: "backup.excludes",
		},
		{
			name: "sqlite negative retention",
			backup: BackupSpec{
				Enabled: true,
				Volumes: []string{"app-data"},
				SQLite: []BackupSQLiteSpec{{
					Name:          "appdb",
					Volume:        "app-data",
					DBPath:        "db.sqlite3",
					RetentionDays: &neg,
				}},
			},
			wantErr: "non-negative",
		},
		{
			name: "sqlite relative backup_dir",
			backup: BackupSpec{
				Enabled: true,
				Volumes: []string{"app-data"},
				SQLite: []BackupSQLiteSpec{{
					Name:      "appdb",
					Volume:    "app-data",
					DBPath:    "db.sqlite3",
					BackupDir: "relative/dir",
				}},
			},
			wantErr: "must be absolute",
		},
		{
			name: "empty pre hook command",
			backup: BackupSpec{
				Enabled: true,
				Volumes: []string{"app-data"},
				Pre:     []BackupHookSpec{{Name: "pre1", Command: "   "}},
			},
			wantErr: "requires a valid command",
		},
		{
			name: "sqlite-only backup with declared volume",
			backup: BackupSpec{
				Enabled: true,
				SQLite: []BackupSQLiteSpec{{
					Name:       "appdb",
					Volume:     "app-data",
					DBPath:     "db.sqlite3",
					FilePrefix: "backup-",
				}},
			},
		},
		{
			name: "sqlite missing file_prefix",
			backup: BackupSpec{
				Enabled: true,
				SQLite: []BackupSQLiteSpec{{
					Name:   "appdb",
					Volume: "app-data",
					DBPath: "db.sqlite3",
				}},
			},
			wantErr: "requires a non-empty file_prefix",
		},
		{
			name: "sqlite file_prefix with colon",
			backup: BackupSpec{
				Enabled: true,
				SQLite: []BackupSQLiteSpec{{
					Name:       "appdb",
					Volume:     "app-data",
					DBPath:     "db.sqlite3",
					FilePrefix: "backup:",
				}},
			},
			wantErr: "file_prefix must not contain ':', '*', or '?'",
		},
		{
			name: "sqlite file_prefix with glob star",
			backup: BackupSpec{
				Enabled: true,
				SQLite: []BackupSQLiteSpec{{
					Name:       "appdb",
					Volume:     "app-data",
					DBPath:     "db.sqlite3",
					FilePrefix: "backup-*",
				}},
			},
			wantErr: "file_prefix must not contain ':', '*', or '?'",
		},
		{
			name: "sqlite file_suffix with question mark",
			backup: BackupSpec{
				Enabled: true,
				SQLite: []BackupSQLiteSpec{{
					Name:       "appdb",
					Volume:     "app-data",
					DBPath:     "db.sqlite3",
					FilePrefix: "backup-",
					FileSuffix: ".db?",
				}},
			},
			wantErr: "file_suffix must not contain ':', '*', or '?'",
		},
		{
			name: "sqlite undeclared volume",
			backup: BackupSpec{
				Enabled: true,
				SQLite: []BackupSQLiteSpec{{
					Name:   "appdb",
					Volume: "missing-vol",
					DBPath: "db.sqlite3",
				}},
			},
			wantErr: "undeclared volume",
		},
		{
			name: "exclude with control char",
			backup: BackupSpec{
				Enabled:  true,
				Volumes:  []string{"app-data"},
				Excludes: []string{"app-data:tmp/\x1b[31m"},
			},
			wantErr: "invalid pattern",
		},
		{
			name: "extra_targets with control char",
			backup: BackupSpec{
				Enabled:      true,
				ExtraTargets: []string{"/var/lib/app\x07"},
			},
			wantErr: "control characters",
		},
		{
			name: "sqlite db_path with control char",
			backup: BackupSpec{
				Enabled: true,
				SQLite: []BackupSQLiteSpec{{
					Name:       "appdb",
					Volume:     "app-data",
					DBPath:     "db\x7f.sqlite3",
					FilePrefix: "backup-",
				}},
			},
			wantErr: "control characters",
		},
		{
			name: "sqlite file_prefix with slash",
			backup: BackupSpec{
				Enabled: true,
				SQLite: []BackupSQLiteSpec{{
					Name:       "appdb",
					Volume:     "app-data",
					DBPath:     "db.sqlite3",
					FilePrefix: "sub/backup-",
				}},
			},
			wantErr: "file_prefix must not contain slashes or parent traversal",
		},
		{
			name: "sqlite file_prefix with parent traversal",
			backup: BackupSpec{
				Enabled: true,
				SQLite: []BackupSQLiteSpec{{
					Name:       "appdb",
					Volume:     "app-data",
					DBPath:     "db.sqlite3",
					FilePrefix: "..backup-",
				}},
			},
			wantErr: "file_prefix must not contain slashes or parent traversal",
		},
		{
			name: "sqlite file_suffix with slash",
			backup: BackupSpec{
				Enabled: true,
				SQLite: []BackupSQLiteSpec{{
					Name:       "appdb",
					Volume:     "app-data",
					DBPath:     "db.sqlite3",
					FilePrefix: "backup-",
					FileSuffix: "/.sqlite3",
				}},
			},
			wantErr: "file_suffix must not contain slashes or parent traversal",
		},
		{
			name: "sqlite file_suffix with parent traversal",
			backup: BackupSpec{
				Enabled: true,
				SQLite: []BackupSQLiteSpec{{
					Name:       "appdb",
					Volume:     "app-data",
					DBPath:     "db.sqlite3",
					FilePrefix: "backup-",
					FileSuffix: "..sqlite3",
				}},
			},
			wantErr: "file_suffix must not contain slashes or parent traversal",
		},
		{
			name: "sqlite binary with control char",
			backup: BackupSpec{
				Enabled: true,
				SQLite: []BackupSQLiteSpec{{
					Name:         "appdb",
					Volume:       "app-data",
					DBPath:       "db.sqlite3",
					FilePrefix:   "backup-",
					SQLiteBinary: "/usr/bin/sqlite3\x1b",
				}},
			},
			wantErr: "control characters",
		},
		{
			name: "post hook command with control char",
			backup: BackupSpec{
				Enabled: true,
				Volumes: []string{"app-data"},
				Post:    []BackupHookSpec{{Name: "post1", Command: "echo ok\x07"}},
			},
			wantErr: "requires a valid command",
		},
		{
			name: "pre hook args with control char",
			backup: BackupSpec{
				Enabled: true,
				Volumes: []string{"app-data"},
				Pre: []BackupHookSpec{{
					Name:    "pre1",
					Command: "/usr/bin/echo",
					Args:    []string{"ok", "bad\x00arg"},
				}},
			},
			wantErr: "args contain control characters",
		},
		{
			name: "pre hook invalid timeout",
			backup: BackupSpec{
				Enabled: true,
				Volumes: []string{"app-data"},
				Pre: []BackupHookSpec{{
					Name:    "pre1",
					Command: "/usr/bin/true",
					Timeout: "not-a-duration",
				}},
			},
			wantErr: "timeout must be a positive duration",
		},
		{
			name: "post hook zero timeout",
			backup: BackupSpec{
				Enabled: true,
				Volumes: []string{"app-data"},
				Post: []BackupHookSpec{{
					Name:    "post1",
					Command: "/usr/bin/true",
					Timeout: "0s",
				}},
			},
			wantErr: "timeout must be a positive duration",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := baseStack(t, tc.backup)
			err := st.Validate()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("expected nil error, got %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestDeclaredVolumesDefaultPrefix(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "explicit.volume"), []byte("[Volume]\nVolumeName=custom-vol\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "implicit.volume"), []byte("[Volume]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	st := &Stack{
		Dir:   dir,
		Units: []string{"explicit.volume", "implicit.volume", "app.container"},
	}
	got := st.DeclaredVolumes()
	want := []string{"custom-vol", "systemd-implicit"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("DeclaredVolumes() = %v, want %v", got, want)
	}
}

func TestDeclaredContainers(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "explicit.container"), []byte("[Container]\nContainerName=custom-app\nImage=docker.io/library/nginx:1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "implicit.container.tmpl"), []byte("[Container]\nImage={{.Vars.img}}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	st := &Stack{
		Dir:   dir,
		Units: []string{"app.pod", "data.volume", "explicit.container", "implicit.container.tmpl"},
	}
	got := st.DeclaredContainers()
	want := []DeclaredContainer{
		{Name: "custom-app", Unit: "explicit.service", Image: "docker.io/library/nginx:1"},
		{Name: "implicit", Unit: "implicit.service", Image: ""},
	}
	if len(got) != len(want) {
		t.Fatalf("DeclaredContainers() = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("DeclaredContainers()[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}

	// Empty Dir falls back to unit stem names without reading disk.
	noDir := &Stack{Units: []string{"b.container", "a.container.tmpl"}}
	gotNoDir := noDir.DeclaredContainers()
	if len(gotNoDir) != 2 || gotNoDir[0].Name != "a" || gotNoDir[1].Name != "b" {
		t.Fatalf("DeclaredContainers() without Dir = %+v", gotNoDir)
	}
}

func TestLoadHostConfigCleansResticConfDir(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(cfgPath, []byte("restic_conf_dir = \"/etc/restic/conf.d/\"\nrestic_config_path = \"/etc/restic//custom.toml\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadHostConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadHostConfig: %v", err)
	}
	if cfg.ResticConfDir != "/etc/restic/conf.d" {
		t.Fatalf("ResticConfDir = %q, want /etc/restic/conf.d", cfg.ResticConfDir)
	}
	if cfg.ResticConfigPath != "/etc/restic/custom.toml" {
		t.Fatalf("ResticConfigPath = %q, want /etc/restic/custom.toml", cfg.ResticConfigPath)
	}
}

func TestLoadHostConfigRejectsInvalidResticConfigPath(t *testing.T) {
	cases := []struct {
		name    string
		rawTOML string
		wantErr string
	}{
		{"relative path", `restic_config_path = "etc/restic/config.toml"`, "path must be absolute"},
		{"parent traversal", `restic_config_path = "/etc/restic/../config.toml"`, "parent traversal"},
		{"control char", `restic_config_path = "/etc/restic/config\u0007.toml"`, "control characters"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cfgPath := filepath.Join(dir, "config.toml")
			if err := os.WriteFile(cfgPath, []byte(tc.rawTOML+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			_, err := LoadHostConfig(cfgPath)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("LoadHostConfig error = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

func TestTopologicalOrderCrossStackBackupCollisions(t *testing.T) {
	cases := []struct {
		name    string
		stacks  map[string]*Stack
		wantErr string
	}{
		{
			name: "duplicate sqlite hook name",
			stacks: map[string]*Stack{
				"a": {
					Name: "a",
					Backup: BackupSpec{
						Enabled: true,
						SQLite:  []BackupSQLiteSpec{{Name: "db", FilePrefix: "a-"}},
					},
				},
				"b": {
					Name: "b",
					Backup: BackupSpec{
						Enabled: true,
						SQLite:  []BackupSQLiteSpec{{Name: "db", FilePrefix: "b-"}},
					},
				},
			},
			wantErr: "backup.sqlite hook name collision",
		},
		{
			name: "duplicate pre hook name",
			stacks: map[string]*Stack{
				"a": {
					Name: "a",
					Backup: BackupSpec{
						Enabled: true,
						Pre:     []BackupHookSpec{{Name: "flush", Command: "/bin/true"}},
					},
				},
				"b": {
					Name: "b",
					Backup: BackupSpec{
						Enabled: true,
						Pre:     []BackupHookSpec{{Name: "flush", Command: "/bin/true"}},
					},
				},
			},
			wantErr: "backup.pre hook name collision",
		},
		{
			name: "duplicate post hook name",
			stacks: map[string]*Stack{
				"a": {
					Name: "a",
					Backup: BackupSpec{
						Enabled: true,
						Post:    []BackupHookSpec{{Name: "notify", Command: "/bin/true"}},
					},
				},
				"b": {
					Name: "b",
					Backup: BackupSpec{
						Enabled: true,
						Post:    []BackupHookSpec{{Name: "notify", Command: "/bin/true"}},
					},
				},
			},
			wantErr: "backup.post hook name collision",
		},
		{
			name: "overlapping sqlite backup_dir prefix suffix across stacks",
			stacks: map[string]*Stack{
				"a": {
					Name: "a",
					Backup: BackupSpec{
						Enabled: true,
						SQLite: []BackupSQLiteSpec{{
							Name:       "db-a",
							BackupDir:  "/var/local/podctl-backups/shared/",
							FilePrefix: "backup-",
							FileSuffix: ".sqlite3",
						}},
					},
				},
				"b": {
					Name: "b",
					Backup: BackupSpec{
						Enabled: true,
						SQLite: []BackupSQLiteSpec{{
							Name:       "db-b",
							BackupDir:  "/var/local/podctl-backups/shared",
							FilePrefix: "backup-",
							FileSuffix: ".sqlite3",
						}},
					},
				},
			},
			wantErr: "backup.sqlite output pattern collision",
		},
		{
			name: "default backup_dir separates stacks with same prefix and suffix",
			stacks: map[string]*Stack{
				"a": {
					Name: "a",
					Backup: BackupSpec{
						Enabled: true,
						SQLite: []BackupSQLiteSpec{{
							Name:       "db-a",
							FilePrefix: "backup-",
							FileSuffix: ".sqlite3",
						}},
					},
				},
				"b": {
					Name: "b",
					Backup: BackupSpec{
						Enabled: true,
						SQLite: []BackupSQLiteSpec{{
							Name:       "db-b",
							FilePrefix: "backup-",
							FileSuffix: ".sqlite3",
						}},
					},
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := TopologicalOrder(tc.stacks, nil)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("TopologicalOrder unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("TopologicalOrder error = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

func TestSupplementaryGroupsValidation(t *testing.T) {
	cases := []struct {
		name    string
		toml    string
		wantErr string
	}{
		{
			name: "valid single group",
			toml: `
name = "iot"
primary_unit = "app.service"
units = ["app.container"]
supplementary_groups = ["dialout"]
`,
		},
		{
			name: "valid multiple groups",
			toml: `
name = "iot"
primary_unit = "app.service"
units = ["app.container"]
supplementary_groups = ["dialout", "video"]
`,
		},
		{
			name: "duplicate group rejected",
			toml: `
name = "iot"
primary_unit = "app.service"
units = ["app.container"]
supplementary_groups = ["dialout", "dialout"]
`,
			wantErr: "duplicate supplementary_groups entry",
		},
		{
			name: "root group rejected",
			toml: `
name = "iot"
primary_unit = "app.service"
units = ["app.container"]
supplementary_groups = ["root"]
`,
			wantErr: "non-root Linux group",
		},
		{
			name: "invalid group name rejected",
			toml: `
name = "iot"
primary_unit = "app.service"
units = ["app.container"]
supplementary_groups = ["-bad"]
`,
			wantErr: "invalid Linux group name",
		},
		{
			name: "rootful stack rejects supplementary_groups",
			toml: `
name = "iot"
rootful = true
primary_unit = "app.service"
units = ["app.container"]
supplementary_groups = ["dialout"]
`,
			wantErr: "rootful stack cannot declare supplementary_groups",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeFile(t, filepath.Join(dir, "app.container"), "[Container]\nImage=app:1\n")
			writeFile(t, filepath.Join(dir, "stack.toml"), tc.toml)
			_, err := LoadStack(dir)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("LoadStack unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("LoadStack error = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

func TestValidateUpdateImageRefs(t *testing.T) {
	baseStack := func(t *testing.T) *Stack {
		t.Helper()
		dir := t.TempDir()
		writeFile(t, filepath.Join(dir, "app.container"), "[Container]\nImage=localhost/app:latest\n")
		return &Stack{
			Name:        "app",
			User:        "app",
			PrimaryUnit: "app.service",
			Units:       []string{"app.container"},
			Dir:         dir,
			Update:      UpdateSpec{Mode: "delayed", MinAgeDays: 7},
		}
	}

	badRefs := []struct {
		name string
		ref  string
	}{
		{name: "leading dash", ref: "-flag"},
		{name: "double leading dash", ref: "--tls-verify=false"},
		{name: "space", ref: "docker.io/library/alpine latest"},
		{name: "tab", ref: "docker.io/library/alpine\tlatest"},
		{name: "newline", ref: "docker.io/library/alpine\nlatest"},
		{name: "nul", ref: "docker.io/library/alpine\x00"},
		{name: "escape", ref: "docker.io/library/alpine\x1b"},
	}

	for _, tc := range badRefs {
		t.Run("image_repo_"+tc.name, func(t *testing.T) {
			st := baseStack(t)
			st.Update.Images = []UpdateImageSpec{{
				Repo:       tc.ref,
				LocalImage: "localhost/alpine:latest",
				TagPattern: `^[0-9]+\.[0-9]+$`,
				Service:    "app.service",
			}}
			if err := st.Validate(); err == nil {
				t.Fatalf("expected error for image repo %q", tc.ref)
			}
		})

		t.Run("image_local_image_"+tc.name, func(t *testing.T) {
			st := baseStack(t)
			st.Update.Images = []UpdateImageSpec{{
				Repo:       "docker.io/library/alpine",
				LocalImage: tc.ref,
				TagPattern: `^[0-9]+\.[0-9]+$`,
				Service:    "app.service",
			}}
			if err := st.Validate(); err == nil {
				t.Fatalf("expected error for image local_image %q", tc.ref)
			}
		})

		t.Run("build_local_image_"+tc.name, func(t *testing.T) {
			st := baseStack(t)
			st.Update.Builds = []UpdateBuildSpec{{
				Containerfile: "app.containerfile",
				LocalImage:    tc.ref,
				Service:       "app.service",
				GoModules:     []UpdateGoModuleSpec{{Module: "github.com/a/b", BuildArg: "MOD_V"}},
			}}
			if err := st.Validate(); err == nil {
				t.Fatalf("expected error for build local_image %q", tc.ref)
			}
		})

		t.Run("build_base_image_repo_"+tc.name, func(t *testing.T) {
			st := baseStack(t)
			st.Update.Builds = []UpdateBuildSpec{{
				Containerfile: "app.containerfile",
				LocalImage:    "localhost/app:latest",
				Service:       "app.service",
				BaseImage: &UpdateBuildBaseSpec{
					Repo:       tc.ref,
					TagPattern: `^[0-9]+\.[0-9]+$`,
					BuildArg:   "BASE_V",
				},
			}}
			if err := st.Validate(); err == nil {
				t.Fatalf("expected error for build base_image repo %q", tc.ref)
			}
		})
	}
}

func TestConfigLoadersRejectFIFOAndOversizedFiles(t *testing.T) {
	tmp := t.TempDir()
	oversized := strings.Repeat("#", maxConfigFileBytes+1)

	t.Run("LoadHostConfig FIFO", func(t *testing.T) {
		fifo := filepath.Join(tmp, "cfg.fifo")
		if err := syscall.Mkfifo(fifo, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadHostConfig(fifo); err == nil {
			t.Fatal("expected LoadHostConfig to reject FIFO")
		}
	})

	t.Run("LoadHostConfig oversized", func(t *testing.T) {
		big := filepath.Join(tmp, "big-cfg.toml")
		writeFile(t, big, oversized)
		if _, err := LoadHostConfig(big); !errors.Is(err, fsutil.ErrFileTooLarge) {
			t.Fatalf("expected ErrFileTooLarge, got %v", err)
		}
	})

	t.Run("LoadHostVars FIFO", func(t *testing.T) {
		fifo := filepath.Join(tmp, "vars.fifo")
		if err := syscall.Mkfifo(fifo, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadHostVars(fifo); err == nil {
			t.Fatal("expected LoadHostVars to reject FIFO")
		}
	})

	t.Run("LoadHostVars oversized", func(t *testing.T) {
		big := filepath.Join(tmp, "big-vars.toml")
		writeFile(t, big, oversized)
		if _, err := LoadHostVars(big); !errors.Is(err, fsutil.ErrFileTooLarge) {
			t.Fatalf("expected ErrFileTooLarge, got %v", err)
		}
	})

	t.Run("LoadStack FIFO", func(t *testing.T) {
		stackDir := filepath.Join(tmp, "fifo-stack")
		if err := os.MkdirAll(stackDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := syscall.Mkfifo(filepath.Join(stackDir, "stack.toml"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadStack(stackDir); err == nil {
			t.Fatal("expected LoadStack to reject FIFO")
		}
	})

	t.Run("LoadStack oversized", func(t *testing.T) {
		stackDir := filepath.Join(tmp, "big-stack")
		if err := os.MkdirAll(stackDir, 0o755); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(stackDir, "stack.toml"), oversized)
		if _, err := LoadStack(stackDir); !errors.Is(err, fsutil.ErrFileTooLarge) {
			t.Fatalf("expected ErrFileTooLarge, got %v", err)
		}
	})
}

func TestUdevDevicesValidation(t *testing.T) {
	cases := []struct {
		name    string
		toml    string
		wantErr string
	}{
		{
			name: "valid default mode",
			toml: `
name = "iot"
primary_unit = "app.service"
units = ["app.container"]

[[host_vars]]
name = "zigbee_device"
prompt = "Device"

[[udev_devices]]
subsystem = "tty"
device_var = "zigbee_device"
`,
		},
		{
			name: "valid explicit mode",
			toml: `
name = "iot"
primary_unit = "app.service"
units = ["app.container"]

[[host_vars]]
name = "zigbee_device"
prompt = "Device"

[[udev_devices]]
subsystem = "tty"
device_var = "zigbee_device"
mode = "0600"
`,
		},
		{
			name: "undeclared device_var rejected",
			toml: `
name = "iot"
primary_unit = "app.service"
units = ["app.container"]

[[udev_devices]]
subsystem = "tty"
device_var = "missing_var"
`,
			wantErr: "is not declared in host_vars",
		},
		{
			name: "duplicate device_var rejected",
			toml: `
name = "iot"
primary_unit = "app.service"
units = ["app.container"]

[[host_vars]]
name = "zigbee_device"
prompt = "Device"

[[udev_devices]]
subsystem = "tty"
device_var = "zigbee_device"

[[udev_devices]]
subsystem = "tty"
device_var = "zigbee_device"
`,
			wantErr: "duplicate udev_devices entry",
		},
		{
			name: "invalid subsystem rejected",
			toml: `
name = "iot"
primary_unit = "app.service"
units = ["app.container"]

[[host_vars]]
name = "zigbee_device"
prompt = "Device"

[[udev_devices]]
subsystem = "tty\",RUN+=\"/bin/sh"
device_var = "zigbee_device"
`,
			wantErr: "invalid subsystem",
		},
		{
			name: "invalid mode rejected",
			toml: `
name = "iot"
primary_unit = "app.service"
units = ["app.container"]

[[host_vars]]
name = "zigbee_device"
prompt = "Device"

[[udev_devices]]
subsystem = "tty"
device_var = "zigbee_device"
mode = "9999"
`,
			wantErr: "invalid octal file mode",
		},
		{
			name: "rootful stack rejects udev_devices",
			toml: `
name = "iot"
rootful = true
primary_unit = "app.service"
units = ["app.container"]

[[host_vars]]
name = "zigbee_device"
prompt = "Device"

[[udev_devices]]
subsystem = "tty"
device_var = "zigbee_device"
`,
			wantErr: "rootful stack cannot declare udev_devices",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeFile(t, filepath.Join(dir, "app.container"), "[Container]\nImage=app:1\n")
			writeFile(t, filepath.Join(dir, "stack.toml"), tc.toml)
			st, err := LoadStack(dir)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("LoadStack unexpected error: %v", err)
				}
				if len(st.UdevDevices) == 1 && st.UdevDevices[0].Mode == "" {
					t.Fatalf("expected default mode populated on UdevDevices")
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("LoadStack error = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

func TestShouldRenderDefaultsAndOverrides(t *testing.T) {
	boolPtr := func(v bool) *bool { return &v }

	tmplCases := []struct {
		name string
		spec TemplateSpec
		want bool
	}{
		{"default_true", TemplateSpec{}, true},
		{"explicit_true", TemplateSpec{Render: boolPtr(true)}, true},
		{"explicit_false", TemplateSpec{Render: boolPtr(false)}, false},
	}
	for _, tc := range tmplCases {
		t.Run("template_"+tc.name, func(t *testing.T) {
			if got := tc.spec.ShouldRender(); got != tc.want {
				t.Fatalf("TemplateSpec.ShouldRender() = %v, want %v", got, tc.want)
			}
		})
	}

	dropCases := []struct {
		name string
		drop DropSpec
		slot DropSlotSpec
		want bool
	}{
		{"both_unset", DropSpec{}, DropSlotSpec{}, true},
		{"slot_false_drop_unset", DropSpec{}, DropSlotSpec{Render: boolPtr(false)}, false},
		{"slot_false_drop_true", DropSpec{Render: boolPtr(true)}, DropSlotSpec{Render: boolPtr(false)}, true},
		{"slot_true_drop_false", DropSpec{Render: boolPtr(false)}, DropSlotSpec{Render: boolPtr(true)}, false},
		{"slot_unset_drop_false", DropSpec{Render: boolPtr(false)}, DropSlotSpec{}, false},
	}
	for _, tc := range dropCases {
		t.Run("drop_"+tc.name, func(t *testing.T) {
			if got := tc.drop.ShouldRender(tc.slot); got != tc.want {
				t.Fatalf("DropSpec.ShouldRender() = %v, want %v", got, tc.want)
			}
		})
	}
}
