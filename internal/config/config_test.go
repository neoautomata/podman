package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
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

func TestDiscoverRealGWAndVWStacksOrder(t *testing.T) {
	stacks, err := DiscoverStacks(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("DiscoverStacks(repo) failed: %v", err)
	}
	if _, ok := stacks["gw"]; !ok {
		t.Fatal("expected gw stack in repo")
	}
	if _, ok := stacks["vw"]; !ok {
		t.Fatal("expected vw stack in repo")
	}
	if len(stacks["gw"].PortRedirects) != 2 || stacks["gw"].PortRedirects[0].FromPort != 80 || stacks["gw"].PortRedirects[0].ToPort != 8080 {
		t.Fatalf("unexpected gw PortRedirects: %+v", stacks["gw"].PortRedirects)
	}
	ordered, err := TopologicalOrder(stacks, nil)
	if err != nil {
		t.Fatalf("TopologicalOrder failed: %v", err)
	}
	if len(ordered) < 2 || ordered[0].Name != "gw" || ordered[1].Name != "vw" {
		t.Fatalf("expected gw before vw, got %v", ordered)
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
