package reconcile

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/podctl/podctl/internal/config"
	"github.com/podctl/podctl/internal/execx"
	"github.com/podctl/podctl/internal/fsutil"
	"github.com/podctl/podctl/internal/state"
)

// RenderResticDropIn renders a restic-ops conf.d TOML drop-in for one stack
// and returns the SQLite backup directories that must exist on the host.
func RenderResticDropIn(st *config.Stack, user execx.TargetUser, backupBaseDir string) ([]byte, []string) {
	if backupBaseDir == "" {
		backupBaseDir = config.DefaultBackupBaseDir
	}
	storageRoot := podmanStorageRoot(user)
	volumesRoot := filepath.Join(storageRoot, "volumes")

	selectedVols := make(map[string]struct{}, len(st.Backup.Volumes))
	var targets []string
	var excludes []string
	var backupDirs []string

	if user.UID != 0 {
		// Exclude ephemeral rootless Podman storage so host /home backups skip images, overlays, and caches.
		containersRoot := filepath.Join(user.Home, ".local", "share", "containers")
		excludes = append(excludes,
			filepath.Join(user.Home, ".cache", "**"),
			filepath.Join(containersRoot, "cache", "**"),
			filepath.Join(storageRoot, "overlay*"),
			filepath.Join(storageRoot, "vfs*"),
			filepath.Join(storageRoot, "tmp", "**"),
			filepath.Join(storageRoot, "libpod", "**"),
			filepath.Join(storageRoot, "networks", "**"),
			filepath.Join(storageRoot, "db.sql*"),
			filepath.Join(storageRoot, "*.lock"),
		)
	}

	sortedVols := append([]string(nil), st.Backup.Volumes...)
	sort.Strings(sortedVols)
	for _, vol := range sortedVols {
		selectedVols[vol] = struct{}{}
		targets = append(targets, filepath.Join(volumesRoot, vol, "_data"))
	}

	// Exclude declared stack volumes that are intentionally omitted from backup.volumes.
	for _, declaredVol := range st.DeclaredVolumes() {
		if _, included := selectedVols[declaredVol]; !included {
			excludes = append(excludes, filepath.Join(volumesRoot, declaredVol, "**"))
		}
	}

	if st.Backup.IncludeConfig {
		targets = append(targets, filepath.Join(user.Home, "config"))
	}

	targets = append(targets, st.Backup.ExtraTargets...)

	for _, ex := range st.Backup.Excludes {
		if vol, rel, ok := strings.Cut(ex, ":"); ok && !strings.HasPrefix(ex, "/") {
			excludes = append(excludes, filepath.Join(volumesRoot, vol, "_data", rel))
		} else {
			excludes = append(excludes, ex)
		}
	}

	type renderedSQLite struct {
		name         string
		sourceDB     string
		backupDir    string
		filePrefix   string
		fileSuffix   string
		retention    *int
		sqliteBinary string
	}
	sqliteHooks := make([]renderedSQLite, 0, len(st.Backup.SQLite))
	seenBackupDir := make(map[string]struct{})
	for _, sq := range st.Backup.SQLite {
		backupDir := sq.BackupDir
		if backupDir == "" {
			backupDir = filepath.Join(backupBaseDir, st.Name)
		}
		if _, dup := seenBackupDir[backupDir]; !dup {
			seenBackupDir[backupDir] = struct{}{}
			backupDirs = append(backupDirs, backupDir)
		}
		targets = append(targets, backupDir)
		sqliteHooks = append(sqliteHooks, renderedSQLite{
			name:         sq.Name,
			sourceDB:     filepath.Join(volumesRoot, sq.Volume, "_data", sq.DBPath),
			backupDir:    backupDir,
			filePrefix:   sq.FilePrefix,
			fileSuffix:   sq.FileSuffix,
			retention:    sq.RetentionDays,
			sqliteBinary: sq.SQLiteBinary,
		})
	}

	targets = dedupeStrings(targets)
	excludes = dedupeStrings(excludes)
	sort.Strings(backupDirs)

	var buf bytes.Buffer
	buf.WriteString("# Managed by podctl for stack " + st.Name + ". Do not edit manually.\n")
	buf.WriteString("[backup]\n")
	writeTOMLStringList(&buf, "targets", targets)
	if len(excludes) > 0 {
		writeTOMLStringList(&buf, "extra_excludes", excludes)
	}

	for _, sq := range sqliteHooks {
		buf.WriteString("\n[[hooks.sqlite]]\n")
		fmt.Fprintf(&buf, "name = %s\n", strconv.Quote(sq.name))
		fmt.Fprintf(&buf, "source_db = %s\n", strconv.Quote(sq.sourceDB))
		fmt.Fprintf(&buf, "backup_dir = %s\n", strconv.Quote(sq.backupDir))
		if sq.filePrefix != "" {
			fmt.Fprintf(&buf, "file_prefix = %s\n", strconv.Quote(sq.filePrefix))
		}
		if sq.fileSuffix != "" {
			fmt.Fprintf(&buf, "file_suffix = %s\n", strconv.Quote(sq.fileSuffix))
		}
		if sq.retention != nil {
			fmt.Fprintf(&buf, "retention_days = %d\n", *sq.retention)
		}
		if sq.sqliteBinary != "" {
			fmt.Fprintf(&buf, "sqlite_binary = %s\n", strconv.Quote(sq.sqliteBinary))
		}
	}

	for _, hook := range st.Backup.Pre {
		writeTOMLBackupHook(&buf, "hooks.pre", hook)
	}
	for _, hook := range st.Backup.Post {
		writeTOMLBackupHook(&buf, "hooks.post", hook)
	}

	return buf.Bytes(), backupDirs
}

func writeTOMLBackupHook(buf *bytes.Buffer, section string, hook config.BackupHookSpec) {
	fmt.Fprintf(buf, "\n[[%s]]\n", section)
	fmt.Fprintf(buf, "name = %s\n", strconv.Quote(hook.Name))
	fmt.Fprintf(buf, "command = %s\n", strconv.Quote(hook.Command))
	if len(hook.Args) > 0 {
		writeTOMLStringList(buf, "args", hook.Args)
	}
	if hook.Timeout != "" {
		fmt.Fprintf(buf, "timeout = %s\n", strconv.Quote(hook.Timeout))
	}
}

func podmanStorageRoot(user execx.TargetUser) string {
	if user.UID == 0 {
		return "/var/lib/containers/storage"
	}
	return filepath.Join(user.Home, ".local", "share", "containers", "storage")
}

func writeTOMLStringList(buf *bytes.Buffer, key string, items []string) {
	if len(items) == 0 {
		fmt.Fprintf(buf, "%s = []\n", key)
		return
	}
	fmt.Fprintf(buf, "%s = [\n", key)
	for _, item := range items {
		fmt.Fprintf(buf, "  %s,\n", strconv.Quote(item))
	}
	buf.WriteString("]\n")
}

func dedupeStrings(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

func (e *Engine) applyBackupDropIn(
	ctx context.Context,
	st *config.Stack,
	user execx.TargetUser,
	resticConfDir, resticConfigPath, backupBaseDir string,
	dryRun bool,
	managed *[]state.ManagedFile,
	report *Report,
) error {
	if !st.Backup.Enabled {
		return nil
	}
	if !e.hasResticOps(resticConfDir) {
		e.logf("[WARN] Skipping backup drop-in for %s because restic-ops is not installed and %s does not exist.\n", st.Name, resticConfDir)
		return nil
	}
	dropInName := fmt.Sprintf("podctl-%s.toml", st.Name)
	dropInPath := filepath.Join(resticConfDir, dropInName)
	content, backupDirs := RenderResticDropIn(st, user, backupBaseDir)

	var prev backupEntry
	if !dryRun {
		var err error
		prev, err = captureBackup(dropInPath, 0o644, rootTargetUser)
		if err != nil {
			return fmt.Errorf("capture backup drop-in %s: %w", dropInPath, err)
		}
		for _, dir := range backupDirs {
			if err := fsutil.ValidateNoSymlinkAncestors(dir); err != nil {
				return fmt.Errorf("validate backup directory %s: %w", dir, err)
			}
			if err := os.MkdirAll(dir, 0o700); err != nil {
				return fmt.Errorf("create backup directory %s: %w", dir, err)
			}
		}
	}

	action, err := e.applyFile(ctx, rootTargetUser, dropInPath, content, 0o644, dryRun)
	if err != nil {
		return fmt.Errorf("reconcile restic-ops drop-in %s: %w", dropInPath, err)
	}
	report.Changes = append(report.Changes, FileChange{Stack: st.Name, Path: dropInPath, Action: action})
	*managed = append(*managed, state.ManagedFile{
		Path:      dropInPath,
		OwnerUser: rootTargetUser.Name,
		OwnerUID:  rootTargetUser.UID,
		OwnerGID:  rootTargetUser.GID,
		OwnerHome: rootTargetUser.Home,
		SHA256:    fsutil.SHA256Hex(content),
	})

	changed := action == "add" || action == "update"
	if !dryRun && changed {
		if err := e.validateResticDropIn(ctx, st.Name, resticConfDir, resticConfigPath, dropInName); err != nil {
			// Revert the drop-in when restic-ops rejects it.
			if prev.existed {
				if _, rbErr := fsutil.WriteFileAtomic(dropInPath, prev.content, prev.perm); rbErr != nil {
					e.logf("[ERROR] Revert restore failed for %s: %v\n", dropInPath, rbErr)
				}
			} else if rbErr := fsutil.RemoveFileAsUser(ctx, e.Runner, rootTargetUser, dropInPath); rbErr != nil {
				e.logf("[ERROR] Revert removal failed for %s: %v\n", dropInPath, rbErr)
			}
			return fmt.Errorf("validate restic-ops drop-in %s: %w", dropInPath, err)
		}
	}
	return nil
}

func (e *Engine) hasResticOps(resticConfDir string) bool {
	if info, err := os.Stat(resticConfDir); err == nil && info.IsDir() {
		return true
	}
	_, err := e.Runner.LookPath("restic-ops")
	return err == nil
}

func (e *Engine) validateResticDropIn(ctx context.Context, stackName, resticConfDir, resticConfigPath, dropInName string) error {
	if _, err := e.Runner.LookPath("restic-ops"); err != nil {
		return nil
	}
	cfgPath := resticConfigPath
	if cfgPath == "" {
		cfgPath = filepath.Join(filepath.Dir(filepath.Clean(resticConfDir)), "config.toml")
	}
	if _, err := os.Stat(cfgPath); err != nil {
		e.logf("[WARN] Skipping restic-ops drop-in validation for %s because %s does not exist.\n", stackName, cfgPath)
		return nil
	}
	_, err := e.Runner.Run(ctx, execx.RunOptions{}, "restic-ops", "--config", cfgPath, "inspect", "--has-dropin", dropInName)
	return err
}
