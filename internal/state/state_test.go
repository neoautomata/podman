package state

import (
	"testing"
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
