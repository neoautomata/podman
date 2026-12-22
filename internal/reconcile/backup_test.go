package reconcile

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"

	"github.com/podctl/podctl/internal/config"
	"github.com/podctl/podctl/internal/execx"
	"github.com/podctl/podctl/internal/state"
	"github.com/podctl/podctl/internal/sysuser"
)

// resticDropInSchema mirrors restic-ops conf.d DropInConfig to verify strict TOML compatibility.
type resticDropInSchema struct {
	Backup struct {
		Profile       string   `toml:"profile"`
		Targets       []string `toml:"targets"`
		ExtraExcludes []string `toml:"extra_excludes"`
	} `toml:"backup"`
	Hooks struct {
		SQLite []struct {
			Name          string `toml:"name"`
			SourceDB      string `toml:"source_db"`
			BackupDir     string `toml:"backup_dir"`
			FilePrefix    string `toml:"file_prefix"`
			FileSuffix    string `toml:"file_suffix"`
			RetentionDays *int   `toml:"retention_days"`
			SQLiteBinary  string `toml:"sqlite_binary"`
		} `toml:"sqlite"`
		Pre []struct {
			Name    string   `toml:"name"`
			Command string   `toml:"command"`
			Args    []string `toml:"args"`
			Timeout string   `toml:"timeout"`
		} `toml:"pre"`
		Post []struct {
			Name    string   `toml:"name"`
			Command string   `toml:"command"`
			Args    []string `toml:"args"`
			Timeout string   `toml:"timeout"`
		} `toml:"post"`
	} `toml:"hooks"`
}

func TestRenderResticDropInForRealStacks(t *testing.T) {
	repoRoot := filepath.Join("..", "..")
	stacks, err := config.DiscoverStacks(repoRoot)
	if err != nil {
		t.Fatalf("DiscoverStacks: %v", err)
	}

	gw := stacks["gw"]
	if gw == nil || !gw.Backup.Enabled {
		t.Fatal("expected gw stack with backup.enabled = true")
	}
	gwRaw, gwDirs := RenderResticDropIn(gw, execx.TargetUser{Name: "gw", UID: 1001, GID: 1001, Home: "/home/gw"}, "")
	if len(gwDirs) != 0 {
		t.Fatalf("expected no sqlite backup dirs for gw, got %v", gwDirs)
	}
	var gwDrop resticDropInSchema
	md, err := toml.Decode(string(gwRaw), &gwDrop)
	if err != nil {
		t.Fatalf("decode gw drop-in TOML: %v\n%s", err, gwRaw)
	}
	if len(md.Undecoded()) > 0 {
		t.Fatalf("gw drop-in has unknown keys for restic-ops: %v", md.Undecoded())
	}
	gwText := string(gwRaw)
	for _, want := range []string{
		"/home/gw/.local/share/containers/storage/volumes/gw-caddy-data/_data",
		"/home/gw/.local/share/containers/storage/volumes/gw-ts-state/_data",
		"/home/gw/config",
		"/home/gw/.local/share/containers/storage/volumes/gw-caddy-config/**",
		"/home/gw/.local/share/containers/storage/overlay*",
		"/home/gw/.local/share/containers/storage/volumes/gw-caddy-data/_data/caddy/locks/**",
	} {
		if !strings.Contains(gwText, want) {
			t.Fatalf("gw drop-in missing %q:\n%s", want, gwText)
		}
	}

	vw := stacks["vw"]
	if vw == nil || !vw.Backup.Enabled {
		t.Fatal("expected vw stack with backup.enabled = true")
	}
	vwRaw, vwDirs := RenderResticDropIn(vw, execx.TargetUser{Name: "vw", UID: 1002, GID: 1002, Home: "/home/vw"}, "")
	if len(vwDirs) != 1 || vwDirs[0] != "/var/local/podctl-backups/vw" {
		t.Fatalf("unexpected vw backup dirs: %v", vwDirs)
	}
	var vwDrop resticDropInSchema
	md, err = toml.Decode(string(vwRaw), &vwDrop)
	if err != nil {
		t.Fatalf("decode vw drop-in TOML: %v\n%s", err, vwRaw)
	}
	if len(md.Undecoded()) > 0 {
		t.Fatalf("vw drop-in has unknown keys for restic-ops: %v", md.Undecoded())
	}
	if len(vwDrop.Hooks.SQLite) != 1 || vwDrop.Hooks.SQLite[0].Name != "vaultwarden" {
		t.Fatalf("unexpected vw sqlite hooks: %+v", vwDrop.Hooks.SQLite)
	}
	if vwDrop.Hooks.SQLite[0].SourceDB != "/home/vw/.local/share/containers/storage/volumes/vw-data/_data/db.sqlite3" {
		t.Fatalf("unexpected vw sqlite source_db: %q", vwDrop.Hooks.SQLite[0].SourceDB)
	}
	if !strings.Contains(string(vwRaw), "/home/vw/.local/share/containers/storage/volumes/vw-data/_data/db.sqlite3*") {
		t.Fatalf("vw drop-in missing raw db.sqlite3* exclude:\n%s", vwRaw)
	}

	pm := stacks["pm"]
	if pm == nil || !pm.Backup.Enabled {
		t.Fatal("expected pm stack with backup.enabled = true")
	}
	pmRaw, pmDirs := RenderResticDropIn(pm, execx.TargetUser{Name: "pm", UID: 1003, GID: 1003, Home: "/home/pm"}, "")
	if len(pmDirs) != 1 || pmDirs[0] != "/var/local/podctl-backups/pm" {
		t.Fatalf("unexpected pm backup dirs: %v", pmDirs)
	}
	var pmDrop resticDropInSchema
	md, err = toml.Decode(string(pmRaw), &pmDrop)
	if err != nil {
		t.Fatalf("decode pm drop-in TOML: %v\n%s", err, pmRaw)
	}
	if len(md.Undecoded()) > 0 {
		t.Fatalf("pm drop-in has unknown keys for restic-ops: %v", md.Undecoded())
	}
	if len(pmDrop.Hooks.SQLite) != 1 || pmDrop.Hooks.SQLite[0].Name != "phonemon" {
		t.Fatalf("unexpected pm sqlite hooks: %+v", pmDrop.Hooks.SQLite)
	}
	if pmDrop.Hooks.SQLite[0].SourceDB != "/home/pm/.local/share/containers/storage/volumes/pm-data/_data/phonemon.db" {
		t.Fatalf("unexpected pm sqlite source_db: %q", pmDrop.Hooks.SQLite[0].SourceDB)
	}
	if !strings.Contains(string(pmRaw), "/home/pm/.local/share/containers/storage/volumes/pm-data/_data/phonemon.db*") {
		t.Fatalf("pm drop-in missing raw phonemon.db* exclude:\n%s", pmRaw)
	}

	iot := stacks["iot"]
	if iot == nil || !iot.Backup.Enabled {
		t.Fatal("expected iot stack with backup.enabled = true")
	}
	iotRaw, iotDirs := RenderResticDropIn(iot, execx.TargetUser{Name: "iot", UID: 1004, GID: 1004, Home: "/home/iot"}, "")
	if len(iotDirs) != 0 {
		t.Fatalf("expected no sqlite backup dirs for iot, got %v", iotDirs)
	}
	var iotDrop resticDropInSchema
	md, err = toml.Decode(string(iotRaw), &iotDrop)
	if err != nil {
		t.Fatalf("decode iot drop-in TOML: %v\n%s", err, iotRaw)
	}
	if len(md.Undecoded()) > 0 {
		t.Fatalf("iot drop-in has unknown keys for restic-ops: %v", md.Undecoded())
	}
	iotText := string(iotRaw)
	for _, want := range []string{
		"/home/iot/.local/share/containers/storage/volumes/iot-mqtt-data/_data",
		"/home/iot/.local/share/containers/storage/volumes/iot-z2m-data/_data",
		"/home/iot/.local/share/containers/storage/volumes/iot-ts-state/_data",
		"/home/iot/config",
		"/home/iot/.local/share/containers/storage/volumes/iot-z2m-data/_data/log/**",
	} {
		if !strings.Contains(iotText, want) {
			t.Fatalf("iot drop-in missing %q:\n%s", want, iotText)
		}
	}

	immich := stacks["immich"]
	if immich == nil || !immich.Backup.Enabled {
		t.Fatal("expected immich stack with backup.enabled = true")
	}
	immichRaw, immichDirs := RenderResticDropIn(immich, execx.TargetUser{Name: "immich", UID: 1005, GID: 1005, Home: "/home/immich"}, "")
	if len(immichDirs) != 0 {
		t.Fatalf("expected no sqlite backup dirs for immich, got %v", immichDirs)
	}
	var immichDrop resticDropInSchema
	md, err = toml.Decode(string(immichRaw), &immichDrop)
	if err != nil {
		t.Fatalf("decode immich drop-in TOML: %v\n%s", err, immichRaw)
	}
	if len(md.Undecoded()) > 0 {
		t.Fatalf("immich drop-in has unknown keys for restic-ops: %v", md.Undecoded())
	}
	immichText := string(immichRaw)
	for _, want := range []string{
		"/home/immich/.local/share/containers/storage/volumes/immich-ts-state/_data",
		"/home/immich/.local/share/containers/storage/volumes/immich-db-data/**",
		"/home/immich/.local/share/containers/storage/volumes/immich-ml-cache/**",
	} {
		if !strings.Contains(immichText, want) {
			t.Fatalf("immich drop-in missing %q:\n%s", want, immichText)
		}
	}
}

func TestApplyAndRemoveBackupDropIn(t *testing.T) {
	repo := t.TempDir()
	stDir := filepath.Join(repo, "stacks", "app")
	if err := os.MkdirAll(stDir, 0o755); err != nil {
		t.Fatalf("mkdir stDir: %v", err)
	}
	backupOutDir := filepath.Join(t.TempDir(), "sqlite-dumps")
	writeBackupTestFile(t, filepath.Join(stDir, "app-data.volume"), "[Volume]\nVolumeName=app-data\n")
	writeBackupTestFile(t, filepath.Join(stDir, "app-cache.volume"), "[Volume]\nVolumeName=app-cache\n")
	writeBackupTestFile(t, filepath.Join(stDir, "app.container"), "[Container]\nImage=docker.io/library/busybox:latest\n")
	writeBackupTestFile(t, filepath.Join(stDir, "stack.toml"), `
name = "app"
user = "app"
primary_unit = "app.service"
units = ["app-data.volume", "app-cache.volume", "app.container"]

[update]
mode = "none"

[backup]
enabled = true
volumes = ["app-data"]
include_config = true
excludes = ["app-data:tmp/**"]

[[backup.sqlite]]
name = "app-db"
volume = "app-data"
db_path = "app.db"
backup_dir = "`+backupOutDir+`"
file_prefix = "backup-"
retention_days = 7
`)

	tmp := t.TempDir()
	homes := filepath.Join(tmp, "homes")
	stateDir := filepath.Join(tmp, "state")
	varsPath := filepath.Join(tmp, "vars.toml")
	systemdDir := filepath.Join(tmp, "systemd")
	resticDir := filepath.Join(tmp, "restic", "conf.d")
	if err := os.MkdirAll(resticDir, 0o755); err != nil {
		t.Fatalf("mkdir resticDir: %v", err)
	}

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

	// Dry-run must preview the restic drop-in without writing it or creating backupOutDir.
	diffRep, err := eng.Apply(context.Background(), stacks, allStackNames(stacks), Options{
		DryRun:        true,
		BinPath:       "/usr/local/bin/podctl",
		VarsPath:      varsPath,
		SystemdDir:    systemdDir,
		ResticConfDir: resticDir,
	})
	if err != nil {
		t.Fatalf("DryRun Apply: %v", err)
	}
	dropInPath := filepath.Join(resticDir, "podctl-app.toml")
	foundPlanned := false
	for _, ch := range diffRep.Changes {
		if ch.Path == dropInPath && ch.Action == "add" {
			foundPlanned = true
		}
	}
	if !foundPlanned {
		t.Fatalf("expected planned add for %s, got %+v", dropInPath, diffRep.Changes)
	}
	if _, err := os.Stat(dropInPath); !os.IsNotExist(err) {
		t.Fatalf("dry-run must not write %s", dropInPath)
	}

	// Real Apply writes the drop-in and creates the SQLite backup directory.
	if _, err := eng.Apply(context.Background(), stacks, allStackNames(stacks), Options{
		BinPath:       "/usr/local/bin/podctl",
		VarsPath:      varsPath,
		SystemdDir:    systemdDir,
		ResticConfDir: resticDir,
	}); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	raw, err := os.ReadFile(dropInPath)
	if err != nil {
		t.Fatalf("read %s: %v", dropInPath, err)
	}
	if !strings.Contains(string(raw), "app-cache/**") {
		t.Fatalf("expected unbacked-up volume app-cache excluded in %s:\n%s", dropInPath, raw)
	}
	info, err := os.Stat(backupOutDir)
	if err != nil || !info.IsDir() {
		t.Fatalf("expected sqlite backup dir %s created, err=%v", backupOutDir, err)
	}

	// Remove prunes the managed restic-ops drop-in.
	if err := eng.Remove(context.Background(), stacks, "app", false); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if _, err := os.Stat(dropInPath); !os.IsNotExist(err) {
		t.Fatalf("expected %s removed on stack remove, err=%v", dropInPath, err)
	}
}

func TestApplySkipsBackupWhenResticOpsAbsent(t *testing.T) {
	repo := t.TempDir()
	stDir := filepath.Join(repo, "stacks", "app")
	if err := os.MkdirAll(stDir, 0o755); err != nil {
		t.Fatalf("mkdir stDir: %v", err)
	}
	backupOutDir := filepath.Join(t.TempDir(), "sqlite-dumps")
	writeBackupTestFile(t, filepath.Join(stDir, "app-data.volume"), "[Volume]\nVolumeName=app-data\n")
	writeBackupTestFile(t, filepath.Join(stDir, "app.container"), "[Container]\nImage=docker.io/library/busybox:latest\n")
	writeBackupTestFile(t, filepath.Join(stDir, "stack.toml"), `
name = "app"
user = "app"
primary_unit = "app.service"
units = ["app-data.volume", "app.container"]

[update]
mode = "none"

[backup]
enabled = true
volumes = ["app-data"]

[[backup.sqlite]]
name = "app-db"
volume = "app-data"
db_path = "app.db"
backup_dir = "`+backupOutDir+`"
file_prefix = "backup-"
`)

	tmp := t.TempDir()
	homes := filepath.Join(tmp, "homes")
	stateDir := filepath.Join(tmp, "state")
	varsPath := filepath.Join(tmp, "vars.toml")
	systemdDir := filepath.Join(tmp, "systemd")
	missingResticDir := filepath.Join(tmp, "missing-restic", "conf.d")

	runner := newMockReconcileRunner(homes)
	runner.missingBins["restic-ops"] = true
	var out bytes.Buffer
	eng := &Engine{
		Runner: runner,
		Provisioner: &sysuser.Provisioner{
			Runner:     runner,
			SubUIDFile: filepath.Join(tmp, "subuid"),
			SubGIDFile: filepath.Join(tmp, "subgid"),
		},
		StateStore: state.NewStore(stateDir),
		Out:        &out,
	}

	stacks, err := config.DiscoverStacks(repo)
	if err != nil {
		t.Fatalf("DiscoverStacks: %v", err)
	}

	if _, err := eng.Apply(context.Background(), stacks, allStackNames(stacks), Options{
		BinPath:       "/usr/local/bin/podctl",
		VarsPath:      varsPath,
		SystemdDir:    systemdDir,
		ResticConfDir: missingResticDir,
	}); err != nil {
		t.Fatalf("Apply without restic-ops failed: %v", err)
	}
	if !strings.Contains(out.String(), "Skipping backup drop-in for app") {
		t.Fatalf("expected warning about missing restic-ops, got:\n%s", out.String())
	}
	if _, err := os.Stat(missingResticDir); !os.IsNotExist(err) {
		t.Fatalf("expected %s not created when restic-ops is absent", missingResticDir)
	}
	if _, err := os.Stat(backupOutDir); !os.IsNotExist(err) {
		t.Fatalf("expected %s not created when restic-ops is absent", backupOutDir)
	}
}

func writeBackupTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(strings.TrimLeft(content, "\n")), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func setupBackupTestStack(t *testing.T, backupOutDir string) (string, map[string]*config.Stack) {
	t.Helper()
	repo := t.TempDir()
	stDir := filepath.Join(repo, "stacks", "app")
	if err := os.MkdirAll(stDir, 0o755); err != nil {
		t.Fatalf("mkdir stDir: %v", err)
	}
	writeBackupTestFile(t, filepath.Join(stDir, "app-data.volume"), "[Volume]\nVolumeName=app-data\n")
	writeBackupTestFile(t, filepath.Join(stDir, "app-cache.volume"), "[Volume]\nVolumeName=app-cache\n")
	writeBackupTestFile(t, filepath.Join(stDir, "app.container"), "[Container]\nImage=docker.io/library/busybox:latest\n")
	sqliteBlock := ""
	if backupOutDir != "" {
		sqliteBlock = `
[[backup.sqlite]]
name = "app-db"
volume = "app-data"
db_path = "app.db"
backup_dir = "` + backupOutDir + `"
file_prefix = "backup-"
`
	}
	writeBackupTestFile(t, filepath.Join(stDir, "stack.toml"), `
name = "app"
user = "app"
primary_unit = "app.service"
units = ["app-data.volume", "app-cache.volume", "app.container"]

[update]
mode = "none"

[backup]
enabled = true
volumes = ["app-data"]
`+sqliteBlock)
	stacks, err := config.DiscoverStacks(repo)
	if err != nil {
		t.Fatalf("DiscoverStacks: %v", err)
	}
	return repo, stacks
}

func TestValidateResticDropInSuccessWithTrailingSlash(t *testing.T) {
	_, stacks := setupBackupTestStack(t, "")
	tmp := t.TempDir()
	resticBase := filepath.Join(tmp, "restic")
	resticDir := filepath.Join(resticBase, "conf.d")
	if err := os.MkdirAll(resticDir, 0o755); err != nil {
		t.Fatalf("mkdir resticDir: %v", err)
	}
	cfgPath := filepath.Join(resticBase, "config.toml")
	writeBackupTestFile(t, cfgPath, "# restic-ops config\n")

	runner := newMockReconcileRunner(filepath.Join(tmp, "homes"))
	eng := &Engine{
		Runner: runner,
		Provisioner: &sysuser.Provisioner{
			Runner:     runner,
			SubUIDFile: filepath.Join(tmp, "subuid"),
			SubGIDFile: filepath.Join(tmp, "subgid"),
		},
		StateStore: state.NewStore(filepath.Join(tmp, "state")),
		Out:        &bytes.Buffer{},
	}

	if _, err := eng.Apply(context.Background(), stacks, allStackNames(stacks), Options{
		BinPath:       "/usr/local/bin/podctl",
		VarsPath:      filepath.Join(tmp, "vars.toml"),
		SystemdDir:    filepath.Join(tmp, "systemd"),
		ResticConfDir: resticDir + string(os.PathSeparator),
	}); err != nil {
		t.Fatalf("Apply with trailing slash failed: %v", err)
	}

	wantCall := "[root] restic-ops --config " + cfgPath + " inspect --has-dropin podctl-app.toml"
	found := false
	for _, c := range runner.calls {
		if c == wantCall {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected %q in calls, got:\n%s", wantCall, strings.Join(runner.calls, "\n"))
	}
}

func TestValidateResticDropInFailureReverts(t *testing.T) {
	t.Run("newly added drop-in removed", func(t *testing.T) {
		_, stacks := setupBackupTestStack(t, "")
		tmp := t.TempDir()
		resticBase := filepath.Join(tmp, "restic")
		resticDir := filepath.Join(resticBase, "conf.d")
		if err := os.MkdirAll(resticDir, 0o755); err != nil {
			t.Fatalf("mkdir resticDir: %v", err)
		}
		writeBackupTestFile(t, filepath.Join(resticBase, "config.toml"), "# restic-ops config\n")

		runner := newMockReconcileRunner(filepath.Join(tmp, "homes"))
		runner.resticInspectFail = true
		eng := &Engine{
			Runner: runner,
			Provisioner: &sysuser.Provisioner{
				Runner:     runner,
				SubUIDFile: filepath.Join(tmp, "subuid"),
				SubGIDFile: filepath.Join(tmp, "subgid"),
			},
			StateStore: state.NewStore(filepath.Join(tmp, "state")),
			Out:        &bytes.Buffer{},
		}

		_, err := eng.Apply(context.Background(), stacks, allStackNames(stacks), Options{
			BinPath:       "/usr/local/bin/podctl",
			VarsPath:      filepath.Join(tmp, "vars.toml"),
			SystemdDir:    filepath.Join(tmp, "systemd"),
			ResticConfDir: resticDir,
		})
		if err == nil || !strings.Contains(err.Error(), "validate restic-ops drop-in") {
			t.Fatalf("expected validate restic-ops drop-in error, got %v", err)
		}
		dropInPath := filepath.Join(resticDir, "podctl-app.toml")
		if _, statErr := os.Stat(dropInPath); !os.IsNotExist(statErr) {
			t.Fatalf("expected newly added drop-in %s removed on failure, err=%v", dropInPath, statErr)
		}
	})

	t.Run("updated drop-in restores previous content and mode", func(t *testing.T) {
		_, stacks := setupBackupTestStack(t, "")
		tmp := t.TempDir()
		resticBase := filepath.Join(tmp, "restic")
		resticDir := filepath.Join(resticBase, "conf.d")
		if err := os.MkdirAll(resticDir, 0o755); err != nil {
			t.Fatalf("mkdir resticDir: %v", err)
		}
		writeBackupTestFile(t, filepath.Join(resticBase, "config.toml"), "# restic-ops config\n")

		dropInPath := filepath.Join(resticDir, "podctl-app.toml")
		prevContent := "# previous drop-in\n[backup]\ntargets = []\n"
		if err := os.WriteFile(dropInPath, []byte(prevContent), 0o600); err != nil {
			t.Fatalf("write previous drop-in: %v", err)
		}
		if err := os.Chmod(dropInPath, 0o600); err != nil {
			t.Fatalf("chmod previous drop-in: %v", err)
		}

		runner := newMockReconcileRunner(filepath.Join(tmp, "homes"))
		runner.resticInspectFail = true
		eng := &Engine{
			Runner: runner,
			Provisioner: &sysuser.Provisioner{
				Runner:     runner,
				SubUIDFile: filepath.Join(tmp, "subuid"),
				SubGIDFile: filepath.Join(tmp, "subgid"),
			},
			StateStore: state.NewStore(filepath.Join(tmp, "state")),
			Out:        &bytes.Buffer{},
		}

		_, err := eng.Apply(context.Background(), stacks, allStackNames(stacks), Options{
			BinPath:       "/usr/local/bin/podctl",
			VarsPath:      filepath.Join(tmp, "vars.toml"),
			SystemdDir:    filepath.Join(tmp, "systemd"),
			ResticConfDir: resticDir,
		})
		if err == nil || !strings.Contains(err.Error(), "validate restic-ops drop-in") {
			t.Fatalf("expected validate restic-ops drop-in error, got %v", err)
		}

		gotBytes, readErr := os.ReadFile(dropInPath)
		if readErr != nil {
			t.Fatalf("read reverted drop-in: %v", readErr)
		}
		if string(gotBytes) != prevContent {
			t.Fatalf("reverted content = %q, want %q", string(gotBytes), prevContent)
		}
		info, statErr := os.Stat(dropInPath)
		if statErr != nil {
			t.Fatalf("stat reverted drop-in: %v", statErr)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("reverted mode = %04o, want 0600", info.Mode().Perm())
		}
	})
}

func TestDisableBackupPrunesManagedDropIn(t *testing.T) {
	_, stacks := setupBackupTestStack(t, "")
	tmp := t.TempDir()
	resticDir := filepath.Join(tmp, "restic", "conf.d")
	if err := os.MkdirAll(resticDir, 0o755); err != nil {
		t.Fatalf("mkdir resticDir: %v", err)
	}

	runner := newMockReconcileRunner(filepath.Join(tmp, "homes"))
	eng := &Engine{
		Runner: runner,
		Provisioner: &sysuser.Provisioner{
			Runner:     runner,
			SubUIDFile: filepath.Join(tmp, "subuid"),
			SubGIDFile: filepath.Join(tmp, "subgid"),
		},
		StateStore: state.NewStore(filepath.Join(tmp, "state")),
		Out:        &bytes.Buffer{},
	}
	opts := Options{
		BinPath:       "/usr/local/bin/podctl",
		VarsPath:      filepath.Join(tmp, "vars.toml"),
		SystemdDir:    filepath.Join(tmp, "systemd"),
		ResticConfDir: resticDir,
	}

	if _, err := eng.Apply(context.Background(), stacks, allStackNames(stacks), opts); err != nil {
		t.Fatalf("initial Apply: %v", err)
	}
	dropInPath := filepath.Join(resticDir, "podctl-app.toml")
	if _, err := os.Stat(dropInPath); err != nil {
		t.Fatalf("expected %s created on initial Apply: %v", dropInPath, err)
	}

	stacks["app"].Backup = config.BackupSpec{}
	if _, err := eng.Apply(context.Background(), stacks, nil, opts); err != nil {
		t.Fatalf("Apply with backup disabled: %v", err)
	}
	if _, err := os.Stat(dropInPath); !os.IsNotExist(err) {
		t.Fatalf("expected %s pruned when backup.enabled becomes false, err=%v", dropInPath, err)
	}
}

func TestRenderResticDropInRootful(t *testing.T) {
	dir := t.TempDir()
	writeBackupTestFile(t, filepath.Join(dir, "app-data.volume"), "[Volume]\nVolumeName=app-data\n")
	writeBackupTestFile(t, filepath.Join(dir, "app-cache.volume"), "[Volume]\nVolumeName=app-cache\n")
	st := &config.Stack{
		Name:    "app",
		User:    "root",
		Rootful: true,
		Dir:     dir,
		Units:   []string{"app-data.volume", "app-cache.volume"},
		Backup: config.BackupSpec{
			Enabled: true,
			Volumes: []string{"app-data"},
			SQLite: []config.BackupSQLiteSpec{{
				Name:       "app-db",
				Volume:     "app-data",
				DBPath:     "app.db",
				FilePrefix: "backup-",
			}},
			Pre: []config.BackupHookSpec{{
				Name:    "pre-flush",
				Command: "/usr/bin/sync",
				Args:    []string{"-f", "/var/lib/app"},
				Timeout: "15s",
			}},
			Post: []config.BackupHookSpec{{
				Name:    "post-mark",
				Command: "/usr/bin/true",
				Timeout: "5s",
			}},
		},
	}

	raw, backupDirs := RenderResticDropIn(st, execx.TargetUser{Name: "root", UID: 0, GID: 0, Home: "/root"}, "")
	if len(backupDirs) != 1 || backupDirs[0] != "/var/local/podctl-backups/app" {
		t.Fatalf("unexpected backupDirs: %v", backupDirs)
	}
	var parsed resticDropInSchema
	md, err := toml.Decode(string(raw), &parsed)
	if err != nil {
		t.Fatalf("decode rootful drop-in: %v\n%s", err, raw)
	}
	if len(md.Undecoded()) > 0 {
		t.Fatalf("rootful drop-in has unknown keys: %v", md.Undecoded())
	}
	if len(parsed.Hooks.Pre) != 1 || parsed.Hooks.Pre[0].Timeout != "15s" || len(parsed.Hooks.Pre[0].Args) != 2 || parsed.Hooks.Pre[0].Args[0] != "-f" {
		t.Fatalf("unexpected pre hooks: %+v", parsed.Hooks.Pre)
	}
	if len(parsed.Hooks.Post) != 1 || parsed.Hooks.Post[0].Timeout != "5s" {
		t.Fatalf("unexpected post hooks: %+v", parsed.Hooks.Post)
	}
	text := string(raw)
	for _, want := range []string{
		"/var/lib/containers/storage/volumes/app-data/_data",
		"/var/lib/containers/storage/volumes/app-cache/**",
		"/var/lib/containers/storage/volumes/app-data/_data/app.db",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("rootful drop-in missing %q:\n%s", want, text)
		}
	}
	for _, forbid := range []string{
		".local/share/containers",
		"overlay*",
	} {
		if strings.Contains(text, forbid) {
			t.Fatalf("rootful drop-in must not contain %q:\n%s", forbid, text)
		}
	}
}

func TestApplyBackupRejectsSymlinkBackupDir(t *testing.T) {
	tmp := t.TempDir()
	realDir := filepath.Join(tmp, "real-dumps")
	if err := os.MkdirAll(realDir, 0o700); err != nil {
		t.Fatalf("mkdir realDir: %v", err)
	}
	symlinkDir := filepath.Join(tmp, "symlink-dumps")
	if err := os.Symlink(realDir, symlinkDir); err != nil {
		t.Fatalf("symlink backup_dir: %v", err)
	}

	_, stacks := setupBackupTestStack(t, symlinkDir)
	resticDir := filepath.Join(tmp, "restic", "conf.d")
	if err := os.MkdirAll(resticDir, 0o755); err != nil {
		t.Fatalf("mkdir resticDir: %v", err)
	}

	runner := newMockReconcileRunner(filepath.Join(tmp, "homes"))
	eng := &Engine{
		Runner: runner,
		Provisioner: &sysuser.Provisioner{
			Runner:     runner,
			SubUIDFile: filepath.Join(tmp, "subuid"),
			SubGIDFile: filepath.Join(tmp, "subgid"),
		},
		StateStore: state.NewStore(filepath.Join(tmp, "state")),
		Out:        &bytes.Buffer{},
	}

	_, err := eng.Apply(context.Background(), stacks, allStackNames(stacks), Options{
		BinPath:       "/usr/local/bin/podctl",
		VarsPath:      filepath.Join(tmp, "vars.toml"),
		SystemdDir:    filepath.Join(tmp, "systemd"),
		ResticConfDir: resticDir,
	})
	if err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected symlink validation error for backup_dir, got %v", err)
	}
	dropInPath := filepath.Join(resticDir, "podctl-app.toml")
	if _, statErr := os.Stat(dropInPath); !os.IsNotExist(statErr) {
		t.Fatalf("drop-in %s must not be written when backup_dir is a symlink", dropInPath)
	}
}

func TestValidateResticDropInUsesCustomConfigPath(t *testing.T) {
	_, stacks := setupBackupTestStack(t, "")
	tmp := t.TempDir()
	resticDir := filepath.Join(tmp, "restic", "conf.d")
	if err := os.MkdirAll(resticDir, 0o755); err != nil {
		t.Fatalf("mkdir resticDir: %v", err)
	}
	customCfg := filepath.Join(tmp, "custom-restic.toml")
	writeBackupTestFile(t, customCfg, "# custom restic-ops config\n")

	runner := newMockReconcileRunner(filepath.Join(tmp, "homes"))
	eng := &Engine{
		Runner: runner,
		Provisioner: &sysuser.Provisioner{
			Runner:     runner,
			SubUIDFile: filepath.Join(tmp, "subuid"),
			SubGIDFile: filepath.Join(tmp, "subgid"),
		},
		StateStore: state.NewStore(filepath.Join(tmp, "state")),
		Out:        &bytes.Buffer{},
	}

	if _, err := eng.Apply(context.Background(), stacks, allStackNames(stacks), Options{
		BinPath:          "/usr/local/bin/podctl",
		VarsPath:         filepath.Join(tmp, "vars.toml"),
		SystemdDir:       filepath.Join(tmp, "systemd"),
		ResticConfDir:    resticDir,
		ResticConfigPath: customCfg,
	}); err != nil {
		t.Fatalf("Apply with custom ResticConfigPath failed: %v", err)
	}

	wantCall := "[root] restic-ops --config " + customCfg + " inspect --has-dropin podctl-app.toml"
	found := false
	for _, c := range runner.calls {
		if c == wantCall {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected %q in calls, got:\n%s", wantCall, strings.Join(runner.calls, "\n"))
	}
}

func TestValidateResticDropInWarnsWhenConfigMissing(t *testing.T) {
	_, stacks := setupBackupTestStack(t, "")
	tmp := t.TempDir()
	resticDir := filepath.Join(tmp, "restic", "conf.d")
	if err := os.MkdirAll(resticDir, 0o755); err != nil {
		t.Fatalf("mkdir resticDir: %v", err)
	}

	var out bytes.Buffer
	runner := newMockReconcileRunner(filepath.Join(tmp, "homes"))
	eng := &Engine{
		Runner: runner,
		Provisioner: &sysuser.Provisioner{
			Runner:     runner,
			SubUIDFile: filepath.Join(tmp, "subuid"),
			SubGIDFile: filepath.Join(tmp, "subgid"),
		},
		StateStore: state.NewStore(filepath.Join(tmp, "state")),
		Out:        &out,
	}

	if _, err := eng.Apply(context.Background(), stacks, allStackNames(stacks), Options{
		BinPath:       "/usr/local/bin/podctl",
		VarsPath:      filepath.Join(tmp, "vars.toml"),
		SystemdDir:    filepath.Join(tmp, "systemd"),
		ResticConfDir: resticDir,
	}); err != nil {
		t.Fatalf("Apply with missing restic config failed: %v", err)
	}

	if !strings.Contains(out.String(), "[WARN] Skipping restic-ops drop-in validation for app") {
		t.Fatalf("expected [WARN] when restic config.toml is missing, got:\n%s", out.String())
	}
}
