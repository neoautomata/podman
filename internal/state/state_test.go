package state

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/podctl/podctl/internal/fsutil"
)

func TestStoreRoundTripAndOrphans(t *testing.T) {
	store := NewStore(t.TempDir())

	loaded, err := store.Load("vw")
	if err != nil || loaded != nil {
		t.Fatalf("missing state: loaded=%v err=%v", loaded, err)
	}

	st := StackState{
		Stack:      "vw",
		User:       "vw",
		UID:        1001,
		GID:        1001,
		Home:       "/home/vw",
		UpdateMode: "delayed",
		StartUnits: []string{"vw-pod.service"},
		Files: []ManagedFile{
			{Path: "/home/vw/.config/containers/systemd/vw.pod", OwnerUser: "vw", OwnerUID: 1001, SHA256: "aaa"},
			{Path: "/home/caddy/config/sites.d/10-vw.caddy", OwnerUser: "caddy", OwnerUID: 1002, TargetStack: "caddy", Slot: "sites", SHA256: "bbb"},
		},
	}
	if err := store.Save(st); err != nil {
		t.Fatalf("Save failed: %v", err)
	}

	loaded, err = store.Load("vw")
	if err != nil || loaded == nil || len(loaded.Files) != 2 || len(loaded.StartUnits) != 1 || loaded.StartUnits[0] != "vw-pod.service" {
		t.Fatalf("Load failed: loaded=%+v err=%v", loaded, err)
	}

	all, err := store.ListAll()
	if err != nil || len(all) != 1 || all[0].Stack != "vw" {
		t.Fatalf("ListAll failed: all=%+v err=%v", all, err)
	}

	orphans := OrphanedFiles(loaded, []ManagedFile{st.Files[0]})
	if len(orphans) != 1 || orphans[0].Path != st.Files[1].Path {
		t.Fatalf("unexpected orphans: %+v", orphans)
	}

	if err := store.Delete("vw"); err != nil {
		t.Fatalf("Delete failed: %v", err)
	}
	loaded, err = store.Load("vw")
	if err != nil || loaded != nil {
		t.Fatalf("expected nil after delete, got %+v err=%v", loaded, err)
	}
}

func TestStoreRejectsInvalidStackNames(t *testing.T) {
	store := NewStore(t.TempDir())
	for _, bad := range []string{"", "../../../../tmp/evil", "../vw", "vw/sub", "UPPER", "1digit", "-dash"} {
		if _, err := store.Load(bad); err == nil {
			t.Fatalf("Load(%q) succeeded, expected error", bad)
		}
		if err := store.Save(StackState{Stack: bad}); err == nil {
			t.Fatalf("Save(%q) succeeded, expected error", bad)
		}
		if err := store.Delete(bad); err == nil {
			t.Fatalf("Delete(%q) succeeded, expected error", bad)
		}
	}
}

func TestStoreSaveDoesNotMutateCallerFiles(t *testing.T) {
	store := NewStore(t.TempDir())
	files := []ManagedFile{
		{Path: "/z/last", SHA256: "333"},
		{Path: "/a/first", SHA256: "111"},
		{Path: "/m/middle", SHA256: "222"},
	}
	st := StackState{
		Stack: "app",
		User:  "app",
		Files: files,
	}
	if err := store.Save(st); err != nil {
		t.Fatalf("Save failed: %v", err)
	}
	if files[0].Path != "/z/last" || files[1].Path != "/a/first" || files[2].Path != "/m/middle" {
		t.Fatalf("Save mutated caller slice order: %+v", files)
	}

	loaded, err := store.Load("app")
	if err != nil || loaded == nil {
		t.Fatalf("Load failed: loaded=%+v err=%v", loaded, err)
	}
	if len(loaded.Files) != 3 || loaded.Files[0].Path != "/a/first" || loaded.Files[1].Path != "/m/middle" || loaded.Files[2].Path != "/z/last" {
		t.Fatalf("loaded files not sorted: %+v", loaded.Files)
	}
}

func TestStoreLoadRejectsSymlinkAndOversizedState(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(dir)

	realTarget := filepath.Join(dir, "real.json")
	if err := os.WriteFile(realTarget, []byte(`{"stack":"vw"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realTarget, filepath.Join(dir, "vw.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Load("vw"); err == nil {
		t.Fatal("expected Load to reject symlink state file")
	}

	oversized := bytes.Repeat([]byte("a"), maxStateFileBytes+1)
	if err := os.WriteFile(filepath.Join(dir, "big.json"), oversized, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Load("big"); err == nil || !errors.Is(err, fsutil.ErrFileTooLarge) {
		t.Fatalf("expected ErrFileTooLarge for oversized state file, got %v", err)
	}
}

func TestStorePendingDropReloadsPersistence(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(dir)

	emptyState := StackState{
		Stack: "empty",
		User:  "empty",
	}
	if err := store.Save(emptyState); err != nil {
		t.Fatalf("Save empty state failed: %v", err)
	}
	rawEmpty, err := os.ReadFile(filepath.Join(dir, "empty.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawEmpty), "pending_drop_reloads") {
		t.Fatalf("expected omitempty for empty PendingDropReloads, got %s", string(rawEmpty))
	}

	withPending := StackState{
		Stack: "vw",
		User:  "vw",
		PendingDropReloads: []PendingDropReload{
			{TargetStack: "gw", Slot: "sites"},
			{TargetStack: "gw", Slot: "links"},
		},
	}
	if err := store.Save(withPending); err != nil {
		t.Fatalf("Save pending state failed: %v", err)
	}
	loaded, err := store.Load("vw")
	if err != nil || loaded == nil {
		t.Fatalf("Load pending state failed: loaded=%+v err=%v", loaded, err)
	}
	if len(loaded.PendingDropReloads) != 2 ||
		loaded.PendingDropReloads[0] != (PendingDropReload{TargetStack: "gw", Slot: "sites"}) ||
		loaded.PendingDropReloads[1] != (PendingDropReload{TargetStack: "gw", Slot: "links"}) {
		t.Fatalf("unexpected PendingDropReloads: %+v", loaded.PendingDropReloads)
	}
}

func TestStoreLoadRejectsInvalidManifestJSON(t *testing.T) {
	cases := []struct {
		name    string
		payload string
		wantErr string
	}{
		{
			name:    "top-level null",
			payload: "null\n",
			wantErr: "JSON object",
		},
		{
			name:    "empty object missing stack",
			payload: "{}\n",
			wantErr: "mismatched stack name",
		},
		{
			name:    "mismatched stack name",
			payload: `{"stack":"other","user":"other"}`,
			wantErr: "mismatched stack name",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			store := NewStore(dir)
			if err := os.WriteFile(filepath.Join(dir, "vw.json"), []byte(tc.payload), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := store.Load("vw"); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Load(vw) with %q error = %v, want substring %q", tc.payload, err, tc.wantErr)
			}
		})
	}
}

func TestStoreDeleteRejectsSymlinkAncestors(t *testing.T) {
	tmp := t.TempDir()
	realDir := filepath.Join(tmp, "real")
	if err := os.MkdirAll(realDir, 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(realDir, "vw.json")
	if err := os.WriteFile(target, []byte(`{"stack":"vw"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(tmp, "link")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatal(err)
	}

	store := NewStore(linkDir)
	if err := store.Delete("vw"); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected symlink ancestor error, got %v", err)
	}
	if _, err := os.Stat(target); err != nil {
		t.Fatalf("expected target file preserved after rejected delete, stat err=%v", err)
	}
}
