// Package state tracks installed files and cross-stack drops for each managed stack.
package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"

	"github.com/podctl/podctl/internal/fsutil"
)

const maxStateFileBytes = 1 << 20 // 1 MiB state manifest safety cap.

var validStackRe = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)

// PendingDropReload records a cross-stack drop target that awaits a reload.
type PendingDropReload struct {
	TargetStack string `json:"target_stack"`
	Slot        string `json:"slot"`
}

// ManagedFile records a file installed by podctl for drift detection and pruning.
type ManagedFile struct {
	Path        string `json:"path"`
	OwnerUser   string `json:"owner_user"`
	OwnerUID    int    `json:"owner_uid"`
	OwnerGID    int    `json:"owner_gid"`
	OwnerHome   string `json:"owner_home"`
	TargetStack string `json:"target_stack,omitempty"`
	Slot        string `json:"slot,omitempty"`
	SHA256      string `json:"sha256"`
}

// StackState stores the persisted reconciliation state for one stack.
type StackState struct {
	Stack              string              `json:"stack"`
	User               string              `json:"user"`
	UID                int                 `json:"uid"`
	GID                int                 `json:"gid"`
	Home               string              `json:"home"`
	Rootful            bool                `json:"rootful"`
	UpdateMode         string              `json:"update_mode"`
	StartUnits         []string            `json:"start_units,omitempty"`
	Files              []ManagedFile       `json:"files"`
	PendingDropReloads []PendingDropReload `json:"pending_drop_reloads,omitempty"`
}

// Store persists StackState records in a directory.
type Store struct {
	Dir string
}

// NewStore creates a state store rooted at dir.
func NewStore(dir string) *Store {
	return &Store{Dir: dir}
}

func (s *Store) stackPath(stackName string) (string, error) {
	if !validStackRe.MatchString(stackName) {
		return "", fmt.Errorf("invalid stack name: %q", stackName)
	}
	return filepath.Join(s.Dir, stackName+".json"), nil
}

// Load reads a stack's state manifest. It returns nil and no error if none exists.
func (s *Store) Load(stackName string) (*StackState, error) {
	path, err := s.stackPath(stackName)
	if err != nil {
		return nil, err
	}
	data, _, exists, err := fsutil.ReadFileNoFollowLimited(path, maxStateFileBytes)
	if err != nil {
		return nil, fmt.Errorf("read state for %s: %w", stackName, err)
	}
	if !exists {
		return nil, nil
	}
	var st *StackState
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, fmt.Errorf("parse state for %s: %w", stackName, err)
	}
	if st == nil {
		return nil, fmt.Errorf("state for %s must be a JSON object", stackName)
	}
	if st.Stack != stackName {
		return nil, fmt.Errorf("state for %s has mismatched stack name %q", stackName, st.Stack)
	}
	return st, nil
}

// Save writes a stack's state manifest atomically with 0600 permissions.
func (s *Store) Save(st StackState) error {
	path, err := s.stackPath(st.Stack)
	if err != nil {
		return err
	}
	st.Files = slices.Clone(st.Files)
	sort.Slice(st.Files, func(i, j int) bool {
		return st.Files[i].Path < st.Files[j].Path
	})
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return fmt.Errorf("encode state for %s: %w", st.Stack, err)
	}
	data = append(data, '\n')
	_, err = fsutil.WriteFileAtomic(path, data, 0o600)
	if err != nil {
		return fmt.Errorf("save state for %s: %w", st.Stack, err)
	}
	return nil
}

// Delete deletes a stack's state manifest.
func (s *Store) Delete(stackName string) error {
	path, err := s.stackPath(stackName)
	if err != nil {
		return err
	}
	if err := fsutil.ValidateNoSymlinkAncestors(filepath.Dir(path)); err != nil {
		return fmt.Errorf("validate state directory for %s: %w", stackName, err)
	}
	err = os.Remove(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("delete state for %s: %w", stackName, err)
	}
	return nil
}

// ListAll returns all persisted stack states sorted by stack name.
func (s *Store) ListAll() ([]StackState, error) {
	entries, err := os.ReadDir(s.Dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("list state directory %s: %w", s.Dir, err)
	}
	var states []StackState
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		name := entry.Name()[:len(entry.Name())-len(".json")]
		st, loadErr := s.Load(name)
		if loadErr != nil {
			return nil, loadErr
		}
		if st != nil {
			states = append(states, *st)
		}
	}
	sort.Slice(states, func(i, j int) bool {
		return states[i].Stack < states[j].Stack
	})
	return states, nil
}

// OrphanedFiles returns files present in previous that are absent from current.
func OrphanedFiles(previous *StackState, current []ManagedFile) []ManagedFile {
	if previous == nil {
		return nil
	}
	keep := make(map[string]struct{}, len(current))
	for _, f := range current {
		keep[f.Path] = struct{}{}
	}
	var orphans []ManagedFile
	for _, old := range previous.Files {
		if _, ok := keep[old.Path]; !ok {
			orphans = append(orphans, old)
		}
	}
	return orphans
}
