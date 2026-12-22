package fleet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/podctl/podctl/internal/config"
	"github.com/podctl/podctl/internal/execx"
)

// VolumeRow represents one Podman volume in cross-user volume list output.
type VolumeRow struct {
	Stack      string `json:"stack"`
	User       string `json:"user"`
	Name       string `json:"name"`
	Driver     string `json:"driver"`
	Mountpoint string `json:"mountpoint"`
}

// VolumePruneResult reports pruned volumes for one managed stack.
type VolumePruneResult struct {
	Stack       string   `json:"stack"`
	User        string   `json:"user"`
	Removed     []string `json:"removed"`
	ErrorDetail string   `json:"error,omitempty"`
}

type podmanVolumeItem struct {
	Name       string `json:"Name"`
	Driver     string `json:"Driver"`
	Mountpoint string `json:"Mountpoint"`
}

// VolumeList aggregates podman volume ls across selected stacks.
func (m *Manager) VolumeList(ctx context.Context, allStacks map[string]*config.Stack, filter []string) ([]VolumeRow, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	targets, err := m.resolveTargets(ctx, allStacks, filter)
	if err != nil {
		return nil, err
	}

	rows := make([]VolumeRow, 0)
	for _, t := range targets {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		res, runErr := m.Runner.RunAsUser(ctx, t.user, execx.RunOptions{}, "podman", "volume", "ls", "--format", "json")
		if runErr != nil {
			return nil, fmt.Errorf("podman volume ls for stack %s (user %s): %w", t.stack.Name, t.user.Name, runErr)
		}
		trimmed := strings.TrimSpace(res.Stdout)
		if trimmed == "" || trimmed == "[]" || trimmed == "null" {
			continue
		}
		var items []podmanVolumeItem
		if err := json.Unmarshal([]byte(trimmed), &items); err != nil {
			return nil, fmt.Errorf("parse podman volume ls JSON for %s: %w", t.stack.Name, err)
		}
		for _, item := range items {
			rows = append(rows, VolumeRow{
				Stack:      t.stack.Name,
				User:       t.user.Name,
				Name:       item.Name,
				Driver:     item.Driver,
				Mountpoint: item.Mountpoint,
			})
		}
	}
	return rows, nil
}

// VolumeInspect writes Podman JSON metadata for one or more volumes to stdout.
func (m *Manager) VolumeInspect(ctx context.Context, st *config.Stack, volumes []string, stdout, stderr io.Writer) error {
	if len(volumes) == 0 {
		return errors.New("volume inspect requires at least one volume")
	}
	for _, v := range volumes {
		if err := validateVolumeName(v); err != nil {
			return err
		}
	}
	user, err := m.lookupStackUser(ctx, st)
	if err != nil {
		return err
	}
	args := append([]string{"volume", "inspect", "--"}, volumes...)
	_, err = m.Runner.RunAsUser(ctx, user, execx.RunOptions{Stdout: stdout, Stderr: stderr}, "podman", args...)
	if err != nil {
		return fmt.Errorf("inspect volumes for %s: %w", st.Name, err)
	}
	return nil
}

// VolumeCreate creates one Podman volume under the stack's user.
func (m *Manager) VolumeCreate(ctx context.Context, st *config.Stack, volumeName string, stdout, stderr io.Writer) error {
	if err := validateVolumeName(volumeName); err != nil {
		return err
	}
	user, err := m.lookupStackUser(ctx, st)
	if err != nil {
		return err
	}
	_, err = m.Runner.RunAsUser(ctx, user, execx.RunOptions{Stdout: stdout, Stderr: stderr}, "podman", "volume", "create", "--", volumeName)
	if err != nil {
		return fmt.Errorf("create volume %s for %s: %w", volumeName, st.Name, err)
	}
	return nil
}

// VolumeRemove deletes one or more Podman volumes under the stack's user.
func (m *Manager) VolumeRemove(ctx context.Context, st *config.Stack, volumes []string, force bool, stdout, stderr io.Writer) error {
	if len(volumes) == 0 {
		return errors.New("volume rm requires at least one volume")
	}
	for _, v := range volumes {
		if err := validateVolumeName(v); err != nil {
			return err
		}
	}
	user, err := m.lookupStackUser(ctx, st)
	if err != nil {
		return err
	}
	args := []string{"volume", "rm"}
	if force {
		args = append(args, "--force")
	}
	args = append(args, "--")
	args = append(args, volumes...)
	_, err = m.Runner.RunAsUser(ctx, user, execx.RunOptions{Stdout: stdout, Stderr: stderr}, "podman", args...)
	if err != nil {
		return fmt.Errorf("remove volumes for %s: %w", st.Name, err)
	}
	return nil
}

// VolumePrune runs podman volume prune across selected stacks.
func (m *Manager) VolumePrune(ctx context.Context, allStacks map[string]*config.Stack, filter []string, force bool) ([]VolumePruneResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	targets, err := m.resolveTargets(ctx, allStacks, filter)
	if err != nil {
		return nil, err
	}

	args := []string{"volume", "prune"}
	if force {
		args = append(args, "--force")
	}

	results := make([]VolumePruneResult, 0, len(targets))
	var errs []error
	for _, t := range targets {
		if err := ctx.Err(); err != nil {
			return results, err
		}
		res, runErr := m.Runner.RunAsUser(ctx, t.user, execx.RunOptions{}, "podman", args...)
		item := VolumePruneResult{
			Stack:   t.stack.Name,
			User:    t.user.Name,
			Removed: parsePrunedLines(res.Stdout),
		}
		if runErr != nil {
			wrapped := fmt.Errorf("podman volume prune for stack %s (user %s): %w", t.stack.Name, t.user.Name, runErr)
			item.ErrorDetail = runErr.Error()
			errs = append(errs, wrapped)
		}
		results = append(results, item)
	}
	if len(errs) > 0 {
		return results, errors.Join(errs...)
	}
	return results, nil
}

// VolumeExport exports a Podman volume under the stack's user to outputPath.
func (m *Manager) VolumeExport(ctx context.Context, st *config.Stack, volumeName, outputPath string) error {
	if err := validateVolumeName(volumeName); err != nil {
		return err
	}
	user, err := m.lookupStackUser(ctx, st)
	if err != nil {
		return err
	}
	if err := m.writeAtomicFromUserCmd(ctx, user, outputPath, "podman", "volume", "export", "--", volumeName); err != nil {
		return fmt.Errorf("export volume %s for %s: %w", volumeName, st.Name, err)
	}
	return nil
}

// VolumeImport imports a tar archive from inputPath into a Podman volume under the stack's user.
func (m *Manager) VolumeImport(ctx context.Context, st *config.Stack, volumeName, inputPath string) error {
	if err := validateVolumeName(volumeName); err != nil {
		return err
	}
	f, _, err := openSafeRegularFile(inputPath)
	if err != nil {
		return err
	}
	defer func() {
		// Ignore close error on read-only input file.
		_ = f.Close()
	}()

	user, err := m.lookupStackUser(ctx, st)
	if err != nil {
		return err
	}
	if _, err := m.Runner.RunAsUser(ctx, user, execx.RunOptions{Stdin: f}, "podman", "volume", "import", "--", volumeName, "-"); err != nil {
		return fmt.Errorf("import volume %s for %s: %w", volumeName, st.Name, err)
	}
	return nil
}

// writeAtomicFromUserCmd streams stdout from an unprivileged command into a root-owned temporary file.
// It then renames the file into place so the target user does not need permissions on the caller's directory.
func (m *Manager) writeAtomicFromUserCmd(ctx context.Context, user execx.TargetUser, outputPath, bin string, args ...string) error {
	absPath, err := resolveSafeFilePath(outputPath)
	if err != nil {
		return err
	}
	if info, statErr := os.Lstat(absPath); statErr == nil {
		if !info.Mode().IsRegular() {
			return fmt.Errorf("export target must be a regular file: %s", absPath)
		}
	} else if !errors.Is(statErr, fs.ErrNotExist) {
		return fmt.Errorf("inspect export target %s: %w", absPath, statErr)
	}

	outDir := filepath.Dir(absPath)
	tmpFile, err := os.CreateTemp(outDir, "."+filepath.Base(absPath)+".tmp.*")
	if err != nil {
		return fmt.Errorf("create export temp file in %s: %w", outDir, err)
	}
	tmpPath := tmpFile.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			// Ignore temp removal errors during failure cleanup because the function returns the primary error.
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmpFile.Chmod(0o600); err != nil {
		// Ignore close error on chmod failure because the chmod error is primary.
		_ = tmpFile.Close()
		return fmt.Errorf("chmod export temp file %s: %w", tmpPath, err)
	}
	if _, err := m.Runner.RunAsUser(ctx, user, execx.RunOptions{Stdout: tmpFile}, bin, args...); err != nil {
		// Ignore close error on command failure because the command error is primary.
		_ = tmpFile.Close()
		return err
	}
	if err := tmpFile.Chmod(0o600); err != nil {
		// Ignore close error on chmod failure because the chmod error is primary.
		_ = tmpFile.Close()
		return fmt.Errorf("chmod export temp file %s: %w", tmpPath, err)
	}
	if err := tmpFile.Sync(); err != nil {
		// Ignore close error on sync failure because the sync error is primary.
		_ = tmpFile.Close()
		return fmt.Errorf("sync export temp file %s: %w", tmpPath, err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("close export temp file %s: %w", tmpPath, err)
	}
	if err := os.Rename(tmpPath, absPath); err != nil {
		return fmt.Errorf("rename export file to %s: %w", absPath, err)
	}
	cleanupTmp = false

	dirFile, err := os.Open(outDir)
	if err != nil {
		return fmt.Errorf("open export directory %s: %w", outDir, err)
	}
	if err := dirFile.Sync(); err != nil && !errors.Is(err, syscall.EINVAL) {
		// Ignore close error on directory sync failure because the sync error is primary.
		_ = dirFile.Close()
		return fmt.Errorf("sync export directory %s: %w", outDir, err)
	}
	if err := dirFile.Close(); err != nil {
		return fmt.Errorf("close export directory %s: %w", outDir, err)
	}
	return nil
}

// openSafeRegularFile resolves inputPath, rejects symlinks and non-regular files, and returns an open file.
func openSafeRegularFile(inputPath string) (*os.File, string, error) {
	absPath, err := resolveSafeFilePath(inputPath)
	if err != nil {
		return nil, "", err
	}
	f, err := os.OpenFile(absPath, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, "", fmt.Errorf("import file must not be a symlink: %s", absPath)
		}
		return nil, "", fmt.Errorf("open import file %s: %w", absPath, err)
	}
	info, err := f.Stat()
	if err != nil {
		// Ignore close error because stat error is primary.
		_ = f.Close()
		return nil, "", fmt.Errorf("inspect import file %s: %w", absPath, err)
	}
	if !info.Mode().IsRegular() {
		// Ignore close error because file-type error is primary.
		_ = f.Close()
		return nil, "", fmt.Errorf("import file must be a regular file: %s", absPath)
	}
	if err := syscall.SetNonblock(int(f.Fd()), false); err != nil {
		// Ignore close error because setnonblock error is primary.
		_ = f.Close()
		return nil, "", fmt.Errorf("clear non-blocking mode on %s: %w", absPath, err)
	}
	return f, absPath, nil
}
