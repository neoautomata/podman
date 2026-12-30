// Package config loads and validates host configuration, host variables, and stack manifests.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/BurntSushi/toml"

	"github.com/podctl/podctl/internal/fsutil"
	"github.com/podctl/podctl/internal/gomod"
)

const (
	DefaultConfigPath    = "/etc/podctl/config.toml"
	DefaultVarsPath      = "/etc/podctl/vars.toml"
	DefaultStateDir      = "/var/lib/podctl/state"
	DefaultBinPath       = "/usr/local/bin/podctl"
	DefaultResticConfDir = "/etc/restic/conf.d"
	DefaultBackupBaseDir = "/var/local/podctl-backups"
	// MaxMinAgeDays caps update.min_age_days at 100 years to prevent time.Duration overflow.
	MaxMinAgeDays = 36500

	maxConfigFileBytes = 1 << 20
)

var (
	validUsernameRe   = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
	validStackRe      = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)
	validSlotRe       = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)
	validSecretRe     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	validBuildArgRe   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	validGitHubRepoRe = regexp.MustCompile(`^[A-Za-z0-9._-]+/[A-Za-z0-9._-]+$`)
	validSubsystemRe  = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
)

// HostConfig stores host-local paths outside the public repository.
type HostConfig struct {
	RepoPath         string `toml:"repo_path"`
	StateDir         string `toml:"state_dir"`
	VarsPath         string `toml:"vars_path"`
	BinPath          string `toml:"bin_path"`
	ResticConfDir    string `toml:"restic_conf_dir"`
	ResticConfigPath string `toml:"restic_config_path"`
}

// HostVars stores non-secret host-specific template values outside the repository.
type HostVars struct {
	Global map[string]string            `toml:"global"`
	Stacks map[string]map[string]string `toml:"stacks"`
}

// SecretSpec declares a required Podman secret for a stack.
type SecretSpec struct {
	Name      string `toml:"name"`
	Prompt    string `toml:"prompt"`
	Sensitive bool   `toml:"sensitive"`
	Pattern   string `toml:"pattern"`
}

// HostVarSpec declares a required host-local variable stored in /etc/podctl/vars.toml.
type HostVarSpec struct {
	Name      string `toml:"name"`
	Prompt    string `toml:"prompt"`
	Sensitive bool   `toml:"sensitive"`
	Pattern   string `toml:"pattern"`
}

// TemplateSpec declares a file installed into the stack user's home directory.
// When Render is unset or true, podctl renders Src via Go text/template.
type TemplateSpec struct {
	Src      string `toml:"src"`
	Dest     string `toml:"dest"`
	Mode     string `toml:"mode"`
	OnChange string `toml:"on_change"`
	Render   *bool  `toml:"render"`
}

// ShouldRender reports whether podctl renders this template via Go text/template.
func (t TemplateSpec) ShouldRender() bool {
	if t.Render != nil {
		return *t.Render
	}
	return true
}

// DropSlotSpec declares a receiver directory where other stacks can drop config snippets.
type DropSlotSpec struct {
	Dir         string   `toml:"dir"`
	FileMode    string   `toml:"file_mode"`
	ValidateCmd []string `toml:"validate_cmd"`
	ReloadCmd   []string `toml:"reload_cmd"`
	Render      *bool    `toml:"render"`
}

// DropSpec declares a snippet copied or rendered from this stack into another stack's drop slot.
type DropSpec struct {
	TargetStack string `toml:"target_stack"`
	Slot        string `toml:"slot"`
	Filename    string `toml:"filename"`
	Src         string `toml:"src"`
	Render      *bool  `toml:"render"`
}

// ShouldRender reports whether podctl renders this drop via Go text/template.
// A drop-level Render value overrides the target slot default, which defaults to true.
func (d DropSpec) ShouldRender(slot DropSlotSpec) bool {
	if d.Render != nil {
		return *d.Render
	}
	if slot.Render != nil {
		return *slot.Render
	}
	return true
}

// UpdateImageSpec defines one container image tracked by the delayed updater.
type UpdateImageSpec struct {
	Repo       string `toml:"repo"`
	LocalImage string `toml:"local_image"`
	TagPattern string `toml:"tag_pattern"`
	GitHubRepo string `toml:"github_repo"`
	Service    string `toml:"service"`
}

// UpdateBuildBaseSpec defines an OCI base image version passed as a Containerfile ARG.
type UpdateBuildBaseSpec struct {
	Repo       string `toml:"repo"`
	TagPattern string `toml:"tag_pattern"`
	BuildArg   string `toml:"build_arg"`
}

// UpdateGoModuleSpec defines a Go module version passed as a Containerfile ARG.
type UpdateGoModuleSpec struct {
	Module   string `toml:"module"`
	BuildArg string `toml:"build_arg"`
}

// UpdateBuildSecretSpec mounts a stack Podman secret into podman build via --secret.
type UpdateBuildSecretSpec struct {
	ID     string `toml:"id"`
	Secret string `toml:"secret"`
}

// UpdateBuildSecretFileSpec mounts a host file from host_vars into podman build via --secret.
type UpdateBuildSecretFileSpec struct {
	ID      string `toml:"id"`
	HostVar string `toml:"host_var"`
}

// UpdateSubtreeVersionSpec computes a deterministic version string from the latest
// commit touching Paths and passes it via --build-arg.
type UpdateSubtreeVersionSpec struct {
	BuildArg string   `toml:"build_arg"`
	Paths    []string `toml:"paths"`
}

// UpdateBuildSpec defines one custom Containerfile build tracked by the updater.
type UpdateBuildSpec struct {
	Containerfile    string                      `toml:"containerfile"`
	LocalImage       string                      `toml:"local_image"`
	Service          string                      `toml:"service"`
	BaseImage        *UpdateBuildBaseSpec        `toml:"base_image"`
	GoModules        []UpdateGoModuleSpec        `toml:"go_modules"`
	SourceRepoVar    string                      `toml:"source_repo_var"`
	SourceSubdir     string                      `toml:"source_subdir"`
	SourceBranch     string                      `toml:"source_branch"`
	SourcePull       bool                        `toml:"source_pull"`
	SubtreeVersions  []UpdateSubtreeVersionSpec  `toml:"subtree_versions"`
	BuildSecrets     []UpdateBuildSecretSpec     `toml:"build_secrets"`
	BuildSecretFiles []UpdateBuildSecretFileSpec `toml:"build_secret_files"`
}

// UpdateSpec configures automatic image updates for a stack.
type UpdateSpec struct {
	Mode       string            `toml:"mode"`
	MinAgeDays int               `toml:"min_age_days"`
	Images     []UpdateImageSpec `toml:"images"`
	Builds     []UpdateBuildSpec `toml:"builds"`
}

// HasUpdateTargets reports whether the stack defines any tracked images or builds.
func (u UpdateSpec) HasUpdateTargets() bool {
	return len(u.Images) > 0 || len(u.Builds) > 0
}

// PortRedirectSpec declares a host nftables port redirect for rootless containers.
type PortRedirectSpec struct {
	Protocol string `toml:"protocol"`
	FromPort int    `toml:"from_port"`
	ToPort   int    `toml:"to_port"`
}

// UdevDeviceSpec declares a host udev rule granting a rootless stack user access to a device.
type UdevDeviceSpec struct {
	Subsystem string `toml:"subsystem"`
	DeviceVar string `toml:"device_var"`
	Mode      string `toml:"mode"`
}

// BackupSQLiteSpec declares an online SQLite backup hook inside a restic-ops drop-in.
type BackupSQLiteSpec struct {
	Name          string `toml:"name"`
	Volume        string `toml:"volume"`
	DBPath        string `toml:"db_path"`
	BackupDir     string `toml:"backup_dir"`
	FilePrefix    string `toml:"file_prefix"`
	FileSuffix    string `toml:"file_suffix"`
	RetentionDays *int   `toml:"retention_days"`
	SQLiteBinary  string `toml:"sqlite_binary"`
}

// BackupHookSpec declares a custom pre-backup or post-backup command hook.
type BackupHookSpec struct {
	Name    string   `toml:"name"`
	Command string   `toml:"command"`
	Args    []string `toml:"args"`
	Timeout string   `toml:"timeout"`
}

// BackupSpec configures file-based restic-ops conf.d backup integration for a stack.
type BackupSpec struct {
	Enabled       bool               `toml:"enabled"`
	Volumes       []string           `toml:"volumes"`
	IncludeConfig bool               `toml:"include_config"`
	ExtraTargets  []string           `toml:"extra_targets"`
	Excludes      []string           `toml:"excludes"`
	SQLite        []BackupSQLiteSpec `toml:"sqlite"`
	Pre           []BackupHookSpec   `toml:"pre"`
	Post          []BackupHookSpec   `toml:"post"`
}

// Stack represents a validated stack.toml manifest and its source directory.
type Stack struct {
	Name                string                  `toml:"name"`
	Description         string                  `toml:"description"`
	User                string                  `toml:"user"`
	Rootful             bool                    `toml:"rootful"`
	SupplementaryGroups []string                `toml:"supplementary_groups"`
	UdevDevices         []UdevDeviceSpec        `toml:"udev_devices"`
	MinUnprivilegedPort int                     `toml:"min_unprivileged_port"`
	PortRedirects       []PortRedirectSpec      `toml:"port_redirects"`
	PrimaryUnit         string                  `toml:"primary_unit"`
	StartUnits          []string                `toml:"start_units"`
	Units               []string                `toml:"units"`
	Vars                map[string]string       `toml:"vars"`
	Secrets             []SecretSpec            `toml:"secrets"`
	HostVars            []HostVarSpec           `toml:"host_vars"`
	Templates           []TemplateSpec          `toml:"templates"`
	DropSlots           map[string]DropSlotSpec `toml:"drop_slots"`
	Drops               []DropSpec              `toml:"drops"`
	Update              UpdateSpec              `toml:"update"`
	Backup              BackupSpec              `toml:"backup"`

	Dir string `toml:"-"`
}

// ValidateUsername validates that a Linux username is valid and not root.
func ValidateUsername(username string) error {
	if username == "" || username == "root" {
		return fmt.Errorf("username must be a non-root Linux account: %q", username)
	}
	if !validUsernameRe.MatchString(username) {
		return fmt.Errorf("invalid Linux username: %q", username)
	}
	return nil
}

// ValidateGroupName validates that a Linux group name is valid and not root.
func ValidateGroupName(group string) error {
	if group == "" || group == "root" {
		return fmt.Errorf("group name must be a non-root Linux group: %q", group)
	}
	if !validUsernameRe.MatchString(group) {
		return fmt.Errorf("invalid Linux group name: %q", group)
	}
	return nil
}

// ValidateSecretName validates a Podman secret name.
func ValidateSecretName(name string) error {
	if name == "" {
		return errors.New("secret name cannot be empty")
	}
	if !validSecretRe.MatchString(name) {
		return fmt.Errorf("invalid secret name: %q", name)
	}
	return nil
}

func validateGitHubRepo(repo string) error {
	if !validGitHubRepoRe.MatchString(repo) {
		return fmt.Errorf("must use owner/repo format: %q", repo)
	}
	owner, name, _ := strings.Cut(repo, "/")
	if owner == "." || owner == ".." || name == "." || name == ".." {
		return fmt.Errorf("invalid path segment in %q", repo)
	}
	return nil
}

func validateHostConfig(cfg HostConfig) error {
	fields := []struct {
		name  string
		value string
	}{
		{"repo_path", cfg.RepoPath},
		{"state_dir", cfg.StateDir},
		{"vars_path", cfg.VarsPath},
		{"bin_path", cfg.BinPath},
		{"restic_conf_dir", cfg.ResticConfDir},
		{"restic_config_path", cfg.ResticConfigPath},
	}
	for _, f := range fields {
		if f.value == "" {
			continue
		}
		if err := validateAbsoluteCleanPath(f.value); err != nil {
			return fmt.Errorf("host config %s: %w", f.name, err)
		}
	}
	return nil
}

// LoadHostConfig loads /etc/podctl/config.toml and applies defaults for omitted fields.
func LoadHostConfig(path string) (HostConfig, error) {
	cfg := HostConfig{
		StateDir:      DefaultStateDir,
		VarsPath:      DefaultVarsPath,
		BinPath:       DefaultBinPath,
		ResticConfDir: DefaultResticConfDir,
	}
	data, err := fsutil.ReadRegularFileLimited(path, maxConfigFileBytes)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return cfg, nil
		}
		return cfg, fmt.Errorf("read host config %s: %w", path, err)
	}
	meta, err := toml.Decode(string(data), &cfg)
	if err != nil {
		return cfg, fmt.Errorf("parse host config %s: %w", path, err)
	}
	if len(meta.Undecoded()) > 0 {
		return cfg, fmt.Errorf("unknown keys in %s: %v", path, meta.Undecoded())
	}
	if cfg.StateDir == "" {
		cfg.StateDir = DefaultStateDir
	}
	if cfg.VarsPath == "" {
		cfg.VarsPath = DefaultVarsPath
	}
	if cfg.BinPath == "" {
		cfg.BinPath = DefaultBinPath
	}
	if cfg.ResticConfDir == "" {
		cfg.ResticConfDir = DefaultResticConfDir
	}
	if err := validateHostConfig(cfg); err != nil {
		return cfg, err
	}
	cfg.ResticConfDir = filepath.Clean(cfg.ResticConfDir)
	if cfg.ResticConfigPath != "" {
		cfg.ResticConfigPath = filepath.Clean(cfg.ResticConfigPath)
	}
	return cfg, nil
}

// LoadHostVars loads host-specific variables from path. Missing files return empty maps.
func LoadHostVars(path string) (HostVars, error) {
	hv := HostVars{
		Global: make(map[string]string),
		Stacks: make(map[string]map[string]string),
	}
	data, _, exists, err := fsutil.ReadFileNoFollowLimited(path, maxConfigFileBytes)
	if err != nil {
		return hv, fmt.Errorf("read host vars %s: %w", path, err)
	}
	if !exists {
		return hv, nil
	}
	meta, err := toml.Decode(string(data), &hv)
	if err != nil {
		return hv, fmt.Errorf("parse host vars %s: %w", path, err)
	}
	if len(meta.Undecoded()) > 0 {
		return hv, fmt.Errorf("unknown keys in %s: %v", path, meta.Undecoded())
	}
	if hv.Global == nil {
		hv.Global = make(map[string]string)
	}
	if hv.Stacks == nil {
		hv.Stacks = make(map[string]map[string]string)
	}
	return hv, nil
}

// SaveHostVars writes host-specific variables atomically with 0600 permissions.
func SaveHostVars(path string, hv HostVars) error {
	var buf bytes.Buffer
	enc := toml.NewEncoder(&buf)
	if err := enc.Encode(hv); err != nil {
		return fmt.Errorf("encode host vars: %w", err)
	}
	_, err := fsutil.WriteFileAtomic(path, buf.Bytes(), 0o600)
	if err != nil {
		return fmt.Errorf("save host vars %s: %w", path, err)
	}
	return nil
}

// Get returns a stack-scoped variable or the global variable.
func (hv HostVars) Get(stackName, key string) (string, bool) {
	if m, ok := hv.Stacks[stackName]; ok {
		if val, exists := m[key]; exists {
			return val, true
		}
	}
	val, ok := hv.Global[key]
	return val, ok
}

// Set stores a stack-scoped host variable.
func (hv *HostVars) Set(stackName, key, val string) {
	if hv.Stacks == nil {
		hv.Stacks = make(map[string]map[string]string)
	}
	if hv.Stacks[stackName] == nil {
		hv.Stacks[stackName] = make(map[string]string)
	}
	hv.Stacks[stackName][key] = val
}

// LoadStack reads and validates one stack.toml manifest.
func LoadStack(stackDir string) (*Stack, error) {
	manifestPath := filepath.Join(stackDir, "stack.toml")
	data, err := fsutil.ReadRegularFileLimited(manifestPath, maxConfigFileBytes)
	if err != nil {
		return nil, fmt.Errorf("read stack manifest %s: %w", manifestPath, err)
	}
	var st Stack
	meta, err := toml.Decode(string(data), &st)
	if err != nil {
		return nil, fmt.Errorf("parse stack manifest %s: %w", manifestPath, err)
	}
	if len(meta.Undecoded()) > 0 {
		return nil, fmt.Errorf("unknown keys in %s: %v", manifestPath, meta.Undecoded())
	}
	st.Dir = stackDir
	if st.Name == "" {
		st.Name = filepath.Base(stackDir)
	}
	if st.User == "" {
		if st.Rootful {
			st.User = "root"
		} else {
			st.User = st.Name
		}
	}
	if st.Update.Mode == "" {
		st.Update.Mode = "delayed"
	}
	if !meta.IsDefined("update", "min_age_days") && st.Update.Mode == "delayed" {
		st.Update.MinAgeDays = 7
	}
	for i := range st.PortRedirects {
		if st.PortRedirects[i].Protocol == "" {
			st.PortRedirects[i].Protocol = "tcp"
		}
	}
	for i := range st.UdevDevices {
		if st.UdevDevices[i].Mode == "" {
			st.UdevDevices[i].Mode = "0660"
		}
	}
	if err := st.Validate(); err != nil {
		return nil, fmt.Errorf("validate stack %s: %w", st.Name, err)
	}
	return &st, nil
}

// EffectiveStartUnits returns the systemd units that control this stack's lifecycle.
func (s *Stack) EffectiveStartUnits() []string {
	if len(s.StartUnits) > 0 {
		return append([]string(nil), s.StartUnits...)
	}
	if s.PrimaryUnit != "" {
		return []string{s.PrimaryUnit}
	}
	return nil
}

// ParseFileMode parses an octal permission string such as "0644".
func ParseFileMode(modeStr string, fallback fs.FileMode) (fs.FileMode, error) {
	if modeStr == "" {
		return fallback, nil
	}
	v, err := strconv.ParseUint(modeStr, 8, 32)
	if err != nil {
		return 0, fmt.Errorf("invalid octal file mode %q: %w", modeStr, err)
	}
	if v > 0o777 {
		return 0, fmt.Errorf("file mode %q exceeds 0777", modeStr)
	}
	return fs.FileMode(v), nil
}

func validateUnitName(unit string) error {
	if unit == "" || strings.HasPrefix(unit, "-") || strings.Contains(unit, "/") || strings.Contains(unit, "..") || hasControlChars(unit) || strings.ContainsFunc(unit, unicode.IsSpace) {
		return fmt.Errorf("invalid systemd unit name: %q", unit)
	}
	return nil
}

func validateRelativePath(p string) error {
	if p == "" || filepath.IsAbs(p) {
		return fmt.Errorf("path must be relative: %q", p)
	}
	clean := filepath.Clean(p)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return fmt.Errorf("path must stay inside its base directory: %q", p)
	}
	return nil
}

func validateSubtreePath(p string) error {
	if err := validateRelativePath(p); err != nil {
		return err
	}
	if strings.HasPrefix(p, "-") {
		return fmt.Errorf("path cannot start with '-': %q", p)
	}
	if strings.HasPrefix(p, ":") {
		return fmt.Errorf("path cannot start with ':': %q", p)
	}
	if hasControlChars(p) {
		return fmt.Errorf("path contains control characters: %q", p)
	}
	if strings.ContainsAny(p, "~|&()") {
		return fmt.Errorf("path contains reserved fileset characters: %q", p)
	}
	for _, seg := range strings.Split(filepath.ToSlash(p), "/") {
		if seg == ".." {
			return fmt.Errorf("path cannot contain '..': %q", p)
		}
	}
	return nil
}

// Validate validates stack manifest invariants, source files, and network static IPs.
func (s *Stack) Validate() error {
	if !validStackRe.MatchString(s.Name) {
		return fmt.Errorf("invalid stack name: %q", s.Name)
	}
	if s.Rootful {
		if s.User != "root" {
			return fmt.Errorf("rootful stack must use user root, got %q", s.User)
		}
		if len(s.SupplementaryGroups) > 0 {
			return errors.New("rootful stack cannot declare supplementary_groups")
		}
	} else {
		if err := ValidateUsername(s.User); err != nil {
			return err
		}
		seenGroups := make(map[string]struct{}, len(s.SupplementaryGroups))
		for _, g := range s.SupplementaryGroups {
			if err := ValidateGroupName(g); err != nil {
				return fmt.Errorf("supplementary_groups: %w", err)
			}
			if _, dup := seenGroups[g]; dup {
				return fmt.Errorf("duplicate supplementary_groups entry: %q", g)
			}
			seenGroups[g] = struct{}{}
		}
	}
	if s.MinUnprivilegedPort < 0 || s.MinUnprivilegedPort > 65535 {
		return fmt.Errorf("min_unprivileged_port must be between 0 and 65535, got %d", s.MinUnprivilegedPort)
	}
	seenRedirects := make(map[string]struct{}, len(s.PortRedirects))
	for _, r := range s.PortRedirects {
		proto := r.Protocol
		if proto == "" {
			proto = "tcp"
		}
		if proto != "tcp" && proto != "udp" {
			return fmt.Errorf("port_redirects protocol must be tcp or udp, got %q", proto)
		}
		if r.FromPort < 1 || r.FromPort > 65535 {
			return fmt.Errorf("port_redirects from_port must be between 1 and 65535, got %d", r.FromPort)
		}
		if r.ToPort < 1 || r.ToPort > 65535 {
			return fmt.Errorf("port_redirects to_port must be between 1 and 65535, got %d", r.ToPort)
		}
		if r.FromPort == r.ToPort {
			return fmt.Errorf("port_redirects from_port and to_port must differ: %d", r.FromPort)
		}
		key := fmt.Sprintf("%s:%d", proto, r.FromPort)
		if _, dup := seenRedirects[key]; dup {
			return fmt.Errorf("duplicate port_redirects entry for %s", key)
		}
		seenRedirects[key] = struct{}{}
	}
	if len(s.Units) == 0 {
		return errors.New("stack must declare at least one Quadlet unit in units")
	}
	startUnits := s.EffectiveStartUnits()
	if len(startUnits) == 0 {
		return errors.New("stack must set primary_unit or start_units")
	}
	for _, u := range startUnits {
		if err := validateUnitName(u); err != nil {
			return fmt.Errorf("start unit %q: %w", u, err)
		}
	}

	for _, u := range s.Units {
		if err := validateRelativePath(u); err != nil {
			return fmt.Errorf("unit %q: %w", u, err)
		}
		if err := validateUnitName(u); err != nil {
			return fmt.Errorf("unit %q: %w", u, err)
		}
		if _, err := os.Stat(filepath.Join(s.Dir, u)); err != nil {
			return fmt.Errorf("missing unit file %s: %w", u, err)
		}
	}

	for _, sec := range s.Secrets {
		if err := ValidateSecretName(sec.Name); err != nil {
			return err
		}
		if sec.Pattern != "" {
			if _, err := regexp.Compile(sec.Pattern); err != nil {
				return fmt.Errorf("secret %s invalid pattern: %w", sec.Name, err)
			}
		}
	}

	for _, hv := range s.HostVars {
		if hv.Name == "" {
			return errors.New("host_var name cannot be empty")
		}
		if hv.Pattern != "" {
			if _, err := regexp.Compile(hv.Pattern); err != nil {
				return fmt.Errorf("host_var %s invalid pattern: %w", hv.Name, err)
			}
		}
	}

	for _, tmpl := range s.Templates {
		if err := validateRelativePath(tmpl.Src); err != nil {
			return fmt.Errorf("template src %q: %w", tmpl.Src, err)
		}
		if err := validateRelativePath(tmpl.Dest); err != nil {
			return fmt.Errorf("template dest %q: %w", tmpl.Dest, err)
		}
		if _, err := os.Stat(filepath.Join(s.Dir, tmpl.Src)); err != nil {
			return fmt.Errorf("missing template file %s: %w", tmpl.Src, err)
		}
		if _, err := ParseFileMode(tmpl.Mode, 0o644); err != nil {
			return fmt.Errorf("template %s: %w", tmpl.Src, err)
		}
		switch tmpl.OnChange {
		case "", "restart", "reload", "none":
		default:
			return fmt.Errorf("template %s invalid on_change %q", tmpl.Src, tmpl.OnChange)
		}
	}

	for slotName, slot := range s.DropSlots {
		if !validSlotRe.MatchString(slotName) {
			return fmt.Errorf("invalid drop slot name: %q", slotName)
		}
		if err := validateRelativePath(slot.Dir); err != nil {
			return fmt.Errorf("drop slot %s dir: %w", slotName, err)
		}
		if _, err := ParseFileMode(slot.FileMode, 0o644); err != nil {
			return fmt.Errorf("drop slot %s file_mode: %w", slotName, err)
		}
	}

	for _, drop := range s.Drops {
		if !validStackRe.MatchString(drop.TargetStack) {
			return fmt.Errorf("drop target_stack invalid: %q", drop.TargetStack)
		}
		if drop.TargetStack == s.Name {
			return fmt.Errorf("drop cannot target its own stack %q", s.Name)
		}
		if !validSlotRe.MatchString(drop.Slot) {
			return fmt.Errorf("drop slot invalid: %q", drop.Slot)
		}
		if err := validateRelativePath(drop.Filename); err != nil {
			return fmt.Errorf("drop filename %q: %w", drop.Filename, err)
		}
		if err := validateRelativePath(drop.Src); err != nil {
			return fmt.Errorf("drop src %q: %w", drop.Src, err)
		}
		if _, err := os.Stat(filepath.Join(s.Dir, drop.Src)); err != nil {
			return fmt.Errorf("missing drop file %s: %w", drop.Src, err)
		}
	}

	switch s.Update.Mode {
	case "delayed", "podman", "none":
	default:
		return fmt.Errorf("invalid update.mode %q (expected delayed, podman, or none)", s.Update.Mode)
	}
	if s.Update.MinAgeDays < 0 {
		return fmt.Errorf("update.min_age_days must be non-negative, got %d", s.Update.MinAgeDays)
	}
	if s.Update.MinAgeDays > MaxMinAgeDays {
		return fmt.Errorf("update.min_age_days exceeds maximum %d, got %d", MaxMinAgeDays, s.Update.MinAgeDays)
	}
	for _, img := range s.Update.Images {
		if img.Repo == "" || img.LocalImage == "" || img.TagPattern == "" || img.Service == "" {
			return errors.New("update.images entries require repo, local_image, tag_pattern, and service")
		}
		if err := validateImageRef(img.Repo); err != nil {
			return fmt.Errorf("update.images repo: %w", err)
		}
		if err := validateImageRef(img.LocalImage); err != nil {
			return fmt.Errorf("update.images %s local_image: %w", img.Repo, err)
		}
		if err := validateUnitName(img.Service); err != nil {
			return fmt.Errorf("update.images %s service: %w", img.Repo, err)
		}
		if _, err := regexp.Compile(img.TagPattern); err != nil {
			return fmt.Errorf("update.images %s invalid tag_pattern: %w", img.Repo, err)
		}
		if img.GitHubRepo != "" {
			if err := validateGitHubRepo(img.GitHubRepo); err != nil {
				return fmt.Errorf("update.images %s github_repo: %w", img.Repo, err)
			}
		}
	}
	if err := s.validateUpdateBuilds(); err != nil {
		return err
	}
	if err := s.validateUdevDevices(); err != nil {
		return err
	}
	if err := s.validateBackup(); err != nil {
		return err
	}

	return s.validateMixedNetworks()
}

func (s *Stack) validateUdevDevices() error {
	if len(s.UdevDevices) == 0 {
		return nil
	}
	if s.Rootful {
		return errors.New("rootful stack cannot declare udev_devices")
	}
	hostVarNames := make(map[string]struct{}, len(s.HostVars))
	for _, hv := range s.HostVars {
		hostVarNames[hv.Name] = struct{}{}
	}
	seenVars := make(map[string]struct{}, len(s.UdevDevices))
	for _, d := range s.UdevDevices {
		if !validSubsystemRe.MatchString(d.Subsystem) {
			return fmt.Errorf("udev_devices invalid subsystem %q", d.Subsystem)
		}
		if d.DeviceVar == "" {
			return errors.New("udev_devices entry requires device_var")
		}
		if _, ok := hostVarNames[d.DeviceVar]; !ok {
			return fmt.Errorf("udev_devices device_var %q is not declared in host_vars", d.DeviceVar)
		}
		if _, dup := seenVars[d.DeviceVar]; dup {
			return fmt.Errorf("duplicate udev_devices entry for device_var %q", d.DeviceVar)
		}
		seenVars[d.DeviceVar] = struct{}{}
		if _, err := ParseFileMode(d.Mode, 0o660); err != nil {
			return fmt.Errorf("udev_devices %s mode: %w", d.DeviceVar, err)
		}
	}
	return nil
}

func (s *Stack) validateUpdateBuilds() error {
	hostVarNames := make(map[string]struct{}, len(s.HostVars))
	for _, hv := range s.HostVars {
		hostVarNames[hv.Name] = struct{}{}
	}
	secretNames := make(map[string]struct{}, len(s.Secrets))
	for _, sec := range s.Secrets {
		secretNames[sec.Name] = struct{}{}
	}
	for _, b := range s.Update.Builds {
		if b.Containerfile == "" || b.LocalImage == "" || b.Service == "" {
			return errors.New("update.builds entries require containerfile, local_image, and service")
		}
		if err := validateImageRef(b.LocalImage); err != nil {
			return fmt.Errorf("update.builds local_image: %w", err)
		}
		if err := validateUnitName(b.Containerfile); err != nil {
			return fmt.Errorf("update.builds %s containerfile: %w", b.LocalImage, err)
		}
		if err := validateUnitName(b.Service); err != nil {
			return fmt.Errorf("update.builds %s service: %w", b.LocalImage, err)
		}
		if b.BaseImage == nil && len(b.GoModules) == 0 && b.SourceRepoVar == "" {
			return fmt.Errorf("update.builds %s requires base_image, go_modules, or source_repo_var", b.LocalImage)
		}
		if b.SourceRepoVar != "" {
			if _, ok := hostVarNames[b.SourceRepoVar]; !ok {
				return fmt.Errorf("update.builds %s source_repo_var %q is not declared in host_vars", b.LocalImage, b.SourceRepoVar)
			}
		} else if b.SourceSubdir != "" || b.SourceBranch != "" || b.SourcePull || len(b.SubtreeVersions) > 0 {
			return fmt.Errorf("update.builds %s source_subdir, source_branch, source_pull, and subtree_versions require source_repo_var", b.LocalImage)
		}
		if b.SourceSubdir != "" {
			if err := validateRelativePath(b.SourceSubdir); err != nil {
				return fmt.Errorf("update.builds %s source_subdir %q: %w", b.LocalImage, b.SourceSubdir, err)
			}
		}
		if b.SourceBranch != "" {
			if strings.HasPrefix(b.SourceBranch, "-") || hasControlChars(b.SourceBranch) {
				return fmt.Errorf("update.builds %s invalid source_branch %q", b.LocalImage, b.SourceBranch)
			}
		}
		seenSecretIDs := make(map[string]struct{}, len(b.BuildSecrets)+len(b.BuildSecretFiles))
		for _, bs := range b.BuildSecrets {
			if err := ValidateSecretName(bs.ID); err != nil {
				return fmt.Errorf("update.builds %s build_secrets id %q: %w", b.LocalImage, bs.ID, err)
			}
			if _, dup := seenSecretIDs[bs.ID]; dup {
				return fmt.Errorf("update.builds %s duplicate build secret id %q", b.LocalImage, bs.ID)
			}
			seenSecretIDs[bs.ID] = struct{}{}
			if _, ok := secretNames[bs.Secret]; !ok {
				return fmt.Errorf("update.builds %s build_secrets secret %q is not declared in secrets", b.LocalImage, bs.Secret)
			}
		}
		for _, bsf := range b.BuildSecretFiles {
			if err := ValidateSecretName(bsf.ID); err != nil {
				return fmt.Errorf("update.builds %s build_secret_files id %q: %w", b.LocalImage, bsf.ID, err)
			}
			if _, dup := seenSecretIDs[bsf.ID]; dup {
				return fmt.Errorf("update.builds %s duplicate build secret id %q", b.LocalImage, bsf.ID)
			}
			seenSecretIDs[bsf.ID] = struct{}{}
			if _, ok := hostVarNames[bsf.HostVar]; !ok {
				return fmt.Errorf("update.builds %s build_secret_files host_var %q is not declared in host_vars", b.LocalImage, bsf.HostVar)
			}
		}
		seenArgs := make(map[string]struct{})
		if b.SourceRepoVar != "" {
			seenArgs["SOURCE_COMMIT"] = struct{}{}
			seenArgs["BUILD_VERSION"] = struct{}{}
		}
		if b.BaseImage != nil {
			if b.BaseImage.Repo == "" || b.BaseImage.TagPattern == "" || b.BaseImage.BuildArg == "" {
				return fmt.Errorf("update.builds %s base_image requires repo, tag_pattern, and build_arg", b.LocalImage)
			}
			if err := validateImageRef(b.BaseImage.Repo); err != nil {
				return fmt.Errorf("update.builds %s base_image repo: %w", b.LocalImage, err)
			}
			if !validBuildArgRe.MatchString(b.BaseImage.BuildArg) {
				return fmt.Errorf("update.builds %s invalid build_arg %q", b.LocalImage, b.BaseImage.BuildArg)
			}
			if _, err := regexp.Compile(b.BaseImage.TagPattern); err != nil {
				return fmt.Errorf("update.builds %s invalid base_image tag_pattern: %w", b.LocalImage, err)
			}
			if _, dup := seenArgs[b.BaseImage.BuildArg]; dup {
				return fmt.Errorf("update.builds %s duplicate build_arg %q", b.LocalImage, b.BaseImage.BuildArg)
			}
			seenArgs[b.BaseImage.BuildArg] = struct{}{}
		}
		for _, sv := range b.SubtreeVersions {
			if !validBuildArgRe.MatchString(sv.BuildArg) {
				return fmt.Errorf("update.builds %s invalid subtree_versions build_arg %q", b.LocalImage, sv.BuildArg)
			}
			if _, dup := seenArgs[sv.BuildArg]; dup {
				return fmt.Errorf("update.builds %s duplicate build_arg %q", b.LocalImage, sv.BuildArg)
			}
			if len(sv.Paths) == 0 {
				return fmt.Errorf("update.builds %s subtree_versions %s requires at least one path", b.LocalImage, sv.BuildArg)
			}
			for _, p := range sv.Paths {
				if err := validateSubtreePath(p); err != nil {
					return fmt.Errorf("update.builds %s subtree_versions %s path %q: %w", b.LocalImage, sv.BuildArg, p, err)
				}
			}
			seenArgs[sv.BuildArg] = struct{}{}
		}
		for _, m := range b.GoModules {
			if m.Module == "" || m.BuildArg == "" {
				return fmt.Errorf("update.builds %s go_modules entries require module and build_arg", b.LocalImage)
			}
			if err := gomod.ValidateModulePath(m.Module); err != nil {
				return fmt.Errorf("update.builds %s invalid go module %q: %w", b.LocalImage, m.Module, err)
			}
			if !validBuildArgRe.MatchString(m.BuildArg) {
				return fmt.Errorf("update.builds %s invalid build_arg %q", b.LocalImage, m.BuildArg)
			}
			if _, dup := seenArgs[m.BuildArg]; dup {
				return fmt.Errorf("update.builds %s duplicate build_arg %q", b.LocalImage, m.BuildArg)
			}
			seenArgs[m.BuildArg] = struct{}{}
		}
	}
	return nil
}

type containerNetworkEntry struct {
	name string
	ips  []string
}

type containerNetworkSpec struct {
	networks    []containerNetworkEntry
	topLevelIPs []string
}

func parseNetworkOptions(raw string) []string {
	var ips []string
	for _, opt := range strings.Split(raw, ",") {
		if v, ok := strings.CutPrefix(opt, "ip="); ok && v != "" {
			ips = append(ips, v)
		} else if v, ok := strings.CutPrefix(opt, "ip6="); ok && v != "" {
			ips = append(ips, v)
		}
	}
	return ips
}

func parseContainerNetworks(content string) containerNetworkSpec {
	var spec containerNetworkSpec
	inNetworkSection := false
	for _, rawLine := range strings.Split(content, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			inNetworkSection = line == "[Container]" || line == "[Pod]"
			continue
		}
		if !inNetworkSection {
			continue
		}
		if netVal, ok := strings.CutPrefix(line, "Network="); ok {
			parts := strings.SplitN(netVal, ":", 2)
			entry := containerNetworkEntry{name: parts[0]}
			if len(parts) == 2 {
				entry.ips = parseNetworkOptions(parts[1])
			}
			spec.networks = append(spec.networks, entry)
			continue
		}
		if v, ok := strings.CutPrefix(line, "IP="); ok && v != "" {
			spec.topLevelIPs = append(spec.topLevelIPs, v)
		} else if v, ok := strings.CutPrefix(line, "IP6="); ok && v != "" {
			spec.topLevelIPs = append(spec.topLevelIPs, v)
		}
	}
	return spec
}

func recordStaticIP(seenIPs map[string]string, netName, ip, unit string) error {
	canonicalIP := ip
	if addr, err := netip.ParseAddr(ip); err == nil {
		canonicalIP = addr.String()
	}
	key := netName + "|" + canonicalIP
	if prev, dup := seenIPs[key]; dup {
		return fmt.Errorf("duplicate static IP %s on network %s in %s and %s", canonicalIP, netName, prev, unit)
	}
	seenIPs[key] = unit
	return nil
}

func validateContainerNetworks(unit string, spec containerNetworkSpec, unitSet map[string]struct{}, seenIPs map[string]string) error {
	for _, net := range spec.networks {
		if strings.HasSuffix(net.name, ".network") {
			if _, ok := unitSet[net.name]; !ok {
				return fmt.Errorf("container %s references undeclared network unit %s", unit, net.name)
			}
		}
		for _, ip := range net.ips {
			if err := recordStaticIP(seenIPs, net.name, ip, unit); err != nil {
				return err
			}
		}
	}
	if len(spec.topLevelIPs) == 0 {
		return nil
	}
	if len(spec.networks) > 1 {
		return fmt.Errorf("container %s cannot use top-level IP= with multiple Network= entries. Use Network=<net>:ip=<addr>", unit)
	}
	netKey := "default"
	if len(spec.networks) == 1 {
		netKey = spec.networks[0].name
	}
	for _, ip := range spec.topLevelIPs {
		if err := recordStaticIP(seenIPs, netKey, ip, unit); err != nil {
			return err
		}
	}
	return nil
}

// validateMixedNetworks validates container and pod unit Network= and IP=
// declarations for duplicate static IPs and missing .network units.
func (s *Stack) validateMixedNetworks() error {
	unitSet := make(map[string]struct{}, len(s.Units))
	for _, u := range s.Units {
		unitSet[strings.TrimSuffix(u, ".tmpl")] = struct{}{}
	}

	seenIPs := make(map[string]string)
	for _, u := range s.Units {
		trimmed := strings.TrimSuffix(u, ".tmpl")
		if !strings.HasSuffix(trimmed, ".container") && !strings.HasSuffix(trimmed, ".pod") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(s.Dir, u))
		if err != nil {
			return fmt.Errorf("read unit %s: %w", u, err)
		}
		spec := parseContainerNetworks(string(data))
		if err := validateContainerNetworks(u, spec, unitSet, seenIPs); err != nil {
			return err
		}
	}
	return nil
}

// DiscoverStacks loads all stacks under <repoPath>/stacks/*.
func DiscoverStacks(repoPath string) (map[string]*Stack, error) {
	stacksDir := filepath.Join(repoPath, "stacks")
	entries, err := os.ReadDir(stacksDir)
	if err != nil {
		return nil, fmt.Errorf("read stacks directory %s: %w", stacksDir, err)
	}
	result := make(map[string]*Stack)
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		manifest := filepath.Join(stacksDir, entry.Name(), "stack.toml")
		if _, err := os.Stat(manifest); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("inspect %s: %w", manifest, err)
		}
		st, err := LoadStack(filepath.Join(stacksDir, entry.Name()))
		if err != nil {
			return nil, err
		}
		if _, exists := result[st.Name]; exists {
			return nil, fmt.Errorf("duplicate stack name: %s", st.Name)
		}
		result[st.Name] = st
	}
	return result, nil
}

// TopologicalOrder returns stacks ordered so drop receivers apply before drop providers.
func TopologicalOrder(stacks map[string]*Stack, filter []string) ([]*Stack, error) {
	selected := make(map[string]*Stack)
	if len(filter) == 0 {
		for k, v := range stacks {
			selected[k] = v
		}
	} else {
		for _, name := range filter {
			st, ok := stacks[name]
			if !ok {
				return nil, fmt.Errorf("unknown stack: %s", name)
			}
			selected[name] = st
		}
	}

	// Validate every drop target exists in the full repository map.
	for _, st := range selected {
		for _, drop := range st.Drops {
			target, ok := stacks[drop.TargetStack]
			if !ok {
				return nil, fmt.Errorf("stack %s drops into unknown target stack %s", st.Name, drop.TargetStack)
			}
			if _, ok := target.DropSlots[drop.Slot]; !ok {
				return nil, fmt.Errorf("stack %s drops into unknown slot %s on stack %s", st.Name, drop.Slot, drop.TargetStack)
			}
		}
	}

	// Detect drop filename collisions across all stacks in the repository.
	type dropKey struct {
		targetStack string
		slot        string
		filename    string
	}
	seenDrops := make(map[dropKey]string)
	allNames := make([]string, 0, len(stacks))
	for name := range stacks {
		allNames = append(allNames, name)
	}
	sort.Strings(allNames)
	for _, name := range allNames {
		st := stacks[name]
		for _, drop := range st.Drops {
			key := dropKey{
				targetStack: drop.TargetStack,
				slot:        drop.Slot,
				filename:    filepath.Clean(drop.Filename),
			}
			if prev, dup := seenDrops[key]; dup {
				return nil, fmt.Errorf("drop filename collision for %s/%s/%s between stacks %s and %s",
					key.targetStack, key.slot, key.filename, prev, st.Name)
			}
			seenDrops[key] = st.Name
		}
	}

	if err := validateCrossStackBackups(stacks, allNames); err != nil {
		return nil, err
	}

	const (
		unvisited = 0
		visiting  = 1
		visited   = 2
	)
	marks := make(map[string]int, len(selected))
	var order []*Stack

	names := make([]string, 0, len(selected))
	for name := range selected {
		names = append(names, name)
	}
	sort.Strings(names)

	var visit func(name string) error
	visit = func(name string) error {
		switch marks[name] {
		case visiting:
			return fmt.Errorf("cyclic drop dependency involving stack %s", name)
		case visited:
			return nil
		}
		marks[name] = visiting
		st := selected[name]
		deps := make([]string, 0, len(st.Drops))
		for _, d := range st.Drops {
			if _, inSelected := selected[d.TargetStack]; inSelected {
				deps = append(deps, d.TargetStack)
			}
		}
		sort.Strings(deps)
		for _, dep := range deps {
			if err := visit(dep); err != nil {
				return err
			}
		}
		marks[name] = visited
		order = append(order, st)
		return nil
	}

	for _, name := range names {
		if err := visit(name); err != nil {
			return nil, err
		}
	}
	return order, nil
}

// DeclaredContainer describes one container declared by a stack's .container unit.
type DeclaredContainer struct {
	Name  string
	Unit  string
	Image string
}

// DeclaredContainers returns the sorted containers declared by this stack's .container units.
func (s *Stack) DeclaredContainers() []DeclaredContainer {
	seen := make(map[string]struct{})
	var out []DeclaredContainer
	for _, u := range s.Units {
		trimmed := strings.TrimSuffix(u, ".tmpl")
		if !strings.HasSuffix(trimmed, ".container") {
			continue
		}
		stem := strings.TrimSuffix(trimmed, ".container")
		name := stem
		image := ""
		if s.Dir != "" {
			path := filepath.Join(s.Dir, u)
			if parsed := readQuadletKey(path, "ContainerName"); parsed != "" {
				name = parsed
			}
			image = readQuadletKey(path, "Image")
		}
		if _, dup := seen[name]; !dup {
			seen[name] = struct{}{}
			out = append(out, DeclaredContainer{
				Name:  name,
				Unit:  stem + ".service",
				Image: image,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Name < out[j].Name
	})
	return out
}

// DeclaredVolumes returns the sorted Podman volume names declared by this stack's .volume units.
func (s *Stack) DeclaredVolumes() []string {
	seen := make(map[string]struct{})
	var out []string
	for _, u := range s.Units {
		trimmed := strings.TrimSuffix(u, ".tmpl")
		if !strings.HasSuffix(trimmed, ".volume") {
			continue
		}
		name := "systemd-" + strings.TrimSuffix(trimmed, ".volume")
		if s.Dir != "" {
			if parsed := readQuadletKey(filepath.Join(s.Dir, u), "VolumeName"); parsed != "" {
				name = parsed
			}
		}
		if _, dup := seen[name]; !dup {
			seen[name] = struct{}{}
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

func readQuadletKey(path, key string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	prefix := key + "="
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if val, ok := strings.CutPrefix(line, prefix); ok {
			val = strings.TrimSpace(val)
			if val != "" && !strings.Contains(val, "{{") {
				return val
			}
		}
	}
	return ""
}

func (s *Stack) validateBackup() error {
	b := s.Backup
	hasFields := len(b.Volumes) > 0 || b.IncludeConfig || len(b.ExtraTargets) > 0 ||
		len(b.Excludes) > 0 || len(b.SQLite) > 0 || len(b.Pre) > 0 || len(b.Post) > 0
	if !b.Enabled {
		if hasFields {
			return errors.New("backup fields require backup.enabled = true")
		}
		return nil
	}

	declared := make(map[string]struct{})
	for _, v := range s.DeclaredVolumes() {
		declared[v] = struct{}{}
	}
	selectedVols := make(map[string]struct{}, len(b.Volumes))
	for _, vol := range b.Volumes {
		if !validSecretRe.MatchString(vol) {
			return fmt.Errorf("backup.volumes contains invalid volume name %q", vol)
		}
		if _, ok := declared[vol]; !ok {
			return fmt.Errorf("backup.volumes references undeclared volume %q", vol)
		}
		if _, dup := selectedVols[vol]; dup {
			return fmt.Errorf("backup.volumes contains duplicate volume %q", vol)
		}
		selectedVols[vol] = struct{}{}
	}

	for _, target := range b.ExtraTargets {
		if err := validateAbsoluteCleanPath(target); err != nil {
			return fmt.Errorf("backup.extra_targets %q: %w", target, err)
		}
	}

	for _, ex := range b.Excludes {
		if strings.TrimSpace(ex) == "" || hasControlChars(ex) {
			return fmt.Errorf("backup.excludes contains invalid pattern %q", ex)
		}
		if vol, rel, ok := strings.Cut(ex, ":"); ok && !strings.HasPrefix(ex, "/") {
			if _, ok := selectedVols[vol]; !ok {
				return fmt.Errorf("backup.excludes %q references volume %q not in backup.volumes", ex, vol)
			}
			if err := validateRelativePath(rel); err != nil {
				return fmt.Errorf("backup.excludes %q: %w", ex, err)
			}
		}
	}

	seenSQLite := make(map[string]struct{}, len(b.SQLite))
	for _, sq := range b.SQLite {
		if !validSecretRe.MatchString(sq.Name) {
			return fmt.Errorf("backup.sqlite invalid hook name %q", sq.Name)
		}
		if _, dup := seenSQLite[sq.Name]; dup {
			return fmt.Errorf("backup.sqlite duplicate hook name %q", sq.Name)
		}
		seenSQLite[sq.Name] = struct{}{}
		if _, ok := declared[sq.Volume]; !ok {
			return fmt.Errorf("backup.sqlite %q references undeclared volume %q", sq.Name, sq.Volume)
		}
		if err := validateRelativePath(sq.DBPath); err != nil {
			return fmt.Errorf("backup.sqlite %q db_path %q: %w", sq.Name, sq.DBPath, err)
		}
		if sq.BackupDir != "" {
			if err := validateAbsoluteCleanPath(sq.BackupDir); err != nil {
				return fmt.Errorf("backup.sqlite %q backup_dir %q: %w", sq.Name, sq.BackupDir, err)
			}
		}
		if sq.RetentionDays != nil && *sq.RetentionDays < 0 {
			return fmt.Errorf("backup.sqlite %q retention_days must be non-negative", sq.Name)
		}
		if strings.TrimSpace(sq.FilePrefix) == "" {
			return fmt.Errorf("backup.sqlite %q requires a non-empty file_prefix", sq.Name)
		}
		if hasControlChars(sq.DBPath) || hasControlChars(sq.FilePrefix) || hasControlChars(sq.FileSuffix) || hasControlChars(sq.SQLiteBinary) {
			return fmt.Errorf("backup.sqlite %q contains control characters", sq.Name)
		}
		if strings.Contains(sq.FilePrefix, "/") || strings.Contains(sq.FilePrefix, "..") {
			return fmt.Errorf("backup.sqlite %q file_prefix must not contain slashes or parent traversal", sq.Name)
		}
		if strings.Contains(sq.FileSuffix, "/") || strings.Contains(sq.FileSuffix, "..") {
			return fmt.Errorf("backup.sqlite %q file_suffix must not contain slashes or parent traversal", sq.Name)
		}
		if strings.ContainsAny(sq.FilePrefix, ":*?") {
			return fmt.Errorf("backup.sqlite %q file_prefix must not contain ':', '*', or '?'", sq.Name)
		}
		if strings.ContainsAny(sq.FileSuffix, ":*?") {
			return fmt.Errorf("backup.sqlite %q file_suffix must not contain ':', '*', or '?'", sq.Name)
		}
	}

	if err := validateBackupHooks("backup.pre", b.Pre); err != nil {
		return err
	}
	if err := validateBackupHooks("backup.post", b.Post); err != nil {
		return err
	}

	if len(b.Volumes) == 0 && !b.IncludeConfig && len(b.ExtraTargets) == 0 && len(b.SQLite) == 0 {
		return errors.New("backup.enabled = true requires at least one volume, include_config, extra_targets, or sqlite entry")
	}
	return nil
}

func validateBackupHooks(field string, hooks []BackupHookSpec) error {
	seen := make(map[string]struct{}, len(hooks))
	for _, h := range hooks {
		if !validSecretRe.MatchString(h.Name) {
			return fmt.Errorf("%s invalid hook name %q", field, h.Name)
		}
		if _, dup := seen[h.Name]; dup {
			return fmt.Errorf("%s duplicate hook name %q", field, h.Name)
		}
		seen[h.Name] = struct{}{}
		if strings.TrimSpace(h.Command) == "" || hasControlChars(h.Command) {
			return fmt.Errorf("%s hook %q requires a valid command", field, h.Name)
		}
		for _, arg := range h.Args {
			if hasControlChars(arg) {
				return fmt.Errorf("%s hook %q args contain control characters", field, h.Name)
			}
		}
		if h.Timeout != "" {
			if hasControlChars(h.Timeout) {
				return fmt.Errorf("%s hook %q timeout contains control characters", field, h.Name)
			}
			d, err := time.ParseDuration(h.Timeout)
			if err != nil || d <= 0 {
				return fmt.Errorf("%s hook %q timeout must be a positive duration", field, h.Name)
			}
		}
	}
	return nil
}

func validateCrossStackBackups(stacks map[string]*Stack, sortedNames []string) error {
	type sqliteOutputKey struct {
		backupDir  string
		filePrefix string
		fileSuffix string
	}
	seenSQLiteNames := make(map[string]string)
	seenSQLiteOutputs := make(map[sqliteOutputKey]string)
	seenPreNames := make(map[string]string)
	seenPostNames := make(map[string]string)

	for _, name := range sortedNames {
		st := stacks[name]
		if !st.Backup.Enabled {
			continue
		}
		for _, sq := range st.Backup.SQLite {
			if prev, dup := seenSQLiteNames[sq.Name]; dup {
				return fmt.Errorf("backup.sqlite hook name collision for %q between stacks %s and %s", sq.Name, prev, st.Name)
			}
			seenSQLiteNames[sq.Name] = st.Name

			backupDir := sq.BackupDir
			if backupDir == "" {
				backupDir = filepath.Join(DefaultBackupBaseDir, st.Name)
			} else {
				backupDir = filepath.Clean(backupDir)
			}
			outKey := sqliteOutputKey{
				backupDir:  backupDir,
				filePrefix: sq.FilePrefix,
				fileSuffix: sq.FileSuffix,
			}
			owner := st.Name + "/" + sq.Name
			if prev, dup := seenSQLiteOutputs[outKey]; dup {
				return fmt.Errorf("backup.sqlite output pattern collision for (%s, %q, %q) between %s and %s",
					outKey.backupDir, outKey.filePrefix, outKey.fileSuffix, prev, owner)
			}
			seenSQLiteOutputs[outKey] = owner
		}
		for _, h := range st.Backup.Pre {
			if prev, dup := seenPreNames[h.Name]; dup {
				return fmt.Errorf("backup.pre hook name collision for %q between stacks %s and %s", h.Name, prev, st.Name)
			}
			seenPreNames[h.Name] = st.Name
		}
		for _, h := range st.Backup.Post {
			if prev, dup := seenPostNames[h.Name]; dup {
				return fmt.Errorf("backup.post hook name collision for %q between stacks %s and %s", h.Name, prev, st.Name)
			}
			seenPostNames[h.Name] = st.Name
		}
	}
	return nil
}

func hasControlChars(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

func validateImageRef(ref string) error {
	if ref == "" {
		return errors.New("image reference cannot be empty")
	}
	if strings.HasPrefix(ref, "-") {
		return fmt.Errorf("image reference must not start with '-': %q", ref)
	}
	if hasControlChars(ref) || strings.ContainsFunc(ref, unicode.IsSpace) {
		return fmt.Errorf("image reference must not contain whitespace or control characters: %q", ref)
	}
	return nil
}

func validateAbsoluteCleanPath(p string) error {
	if p == "" || !filepath.IsAbs(p) {
		return errors.New("path must be absolute")
	}
	if hasControlChars(p) {
		return errors.New("path contains control characters")
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return errors.New("path must not contain parent traversal")
		}
	}
	return nil
}
