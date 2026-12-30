// Package sysuser provisions and hardens dedicated Linux users for rootless Podman stacks.
package sysuser

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/podctl/podctl/internal/config"
	"github.com/podctl/podctl/internal/execx"
	"github.com/podctl/podctl/internal/fsutil"
)

const (
	subIDBlockSize    = 65536
	subIDMinStart     = 100000
	maxSubIDFileBytes = 1 << 20
)

// Provisioner creates and hardens rootless service accounts.
type Provisioner struct {
	Runner     execx.Runner
	SubUIDFile string
	SubGIDFile string
}

// NewProvisioner returns a Provisioner using standard /etc/subuid and /etc/subgid paths.
func NewProvisioner(runner execx.Runner) *Provisioner {
	return &Provisioner{
		Runner:     runner,
		SubUIDFile: "/etc/subuid",
		SubGIDFile: "/etc/subgid",
	}
}

// Lookup reads an existing user account via getent passwd.
func (p *Provisioner) Lookup(ctx context.Context, username string) (execx.TargetUser, bool, error) {
	// Run returns a value Result with ExitCode populated even when err is non-nil.
	// nosemgrep: trailofbits.go.invalid-usage-of-modified-variable.invalid-usage-of-modified-variable
	res, err := p.Runner.Run(ctx, execx.RunOptions{}, "getent", "passwd", "--", username)
	if err != nil {
		if res.ExitCode == 2 {
			return execx.TargetUser{}, false, nil
		}
		return execx.TargetUser{}, false, fmt.Errorf("lookup user %s: %w", username, err)
	}
	user, err := ParsePasswdEntry(res.Stdout)
	if err != nil {
		return execx.TargetUser{}, false, fmt.Errorf("parse passwd entry for %s: %w", username, err)
	}
	return user, true, nil
}

// ValidateNonRootfulUser checks that a non-rootful user has a non-zero UID and a safe home path.
func ValidateNonRootfulUser(u execx.TargetUser) error {
	if u.UID == 0 {
		return fmt.Errorf("target user %s must not have UID 0", u.Name)
	}
	if err := fsutil.ValidateTargetHome(u.Home); err != nil {
		return err
	}
	return nil
}

// ParsePasswdEntry parses one colon-delimited passwd line into a TargetUser.
func ParsePasswdEntry(line string) (execx.TargetUser, error) {
	firstLine, _, _ := strings.Cut(strings.TrimSpace(line), "\n")
	firstLine = strings.TrimRight(firstLine, "\r")
	fields := strings.Split(firstLine, ":")
	if len(fields) < 6 {
		return execx.TargetUser{}, fmt.Errorf("malformed passwd entry: %q", line)
	}
	uid, err := strconv.Atoi(fields[2])
	if err != nil {
		return execx.TargetUser{}, fmt.Errorf("invalid UID %q: %w", fields[2], err)
	}
	gid, err := strconv.Atoi(fields[3])
	if err != nil {
		return execx.TargetUser{}, fmt.Errorf("invalid GID %q: %w", fields[3], err)
	}
	if uid < 0 || gid < 0 || fields[0] == "" || fields[5] == "" {
		return execx.TargetUser{}, fmt.Errorf("invalid passwd entry: %q", firstLine)
	}
	return execx.TargetUser{
		Name: fields[0],
		UID:  uid,
		GID:  gid,
		Home: fields[5],
	}, nil
}

// Ensure idempotently creates, hardens, adds supplementary groups for, allocates subids for,
// lingers, and starts user@<uid>.service for a dedicated rootless account.
func (p *Provisioner) Ensure(ctx context.Context, username string, rootful bool, supplementaryGroups ...string) (execx.TargetUser, error) {
	if rootful {
		return execx.TargetUser{
			Name: "root",
			UID:  0,
			GID:  0,
			Home: "/root",
		}, nil
	}

	if err := config.ValidateUsername(username); err != nil {
		return execx.TargetUser{}, err
	}

	user, exists, err := p.Lookup(ctx, username)
	if err != nil {
		return execx.TargetUser{}, err
	}

	created := false
	if !exists {
		shell := findNologinShell()
		_, err := p.Runner.Run(ctx, execx.RunOptions{},
			"useradd",
			"--create-home",
			"--shell", shell,
			"--comment", fmt.Sprintf("podctl rootless service user (%s)", username),
			"--", username,
		)
		if err != nil {
			return execx.TargetUser{}, fmt.Errorf("create user %s: %w", username, err)
		}
		created = true
		user, exists, err = p.Lookup(ctx, username)
		if err != nil {
			return execx.TargetUser{}, err
		}
		if !exists {
			return execx.TargetUser{}, fmt.Errorf("user %s not found after creation", username)
		}
	}

	if err := ValidateNonRootfulUser(user); err != nil {
		return execx.TargetUser{}, err
	}

	if created {
		if _, err := p.Runner.Run(ctx, execx.RunOptions{}, "passwd", "-l", "--", username); err != nil {
			return execx.TargetUser{}, fmt.Errorf("lock password for %s: %w", username, err)
		}
		if err := os.Chmod(user.Home, 0o700); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return execx.TargetUser{}, fmt.Errorf("restrict home directory %s: %w", user.Home, err)
		}
	} else {
		info, err := os.Stat(user.Home)
		if errors.Is(err, fs.ErrNotExist) {
			_, err = p.Runner.Run(ctx, execx.RunOptions{},
				"install", "-d",
				"-o", strconv.Itoa(user.UID),
				"-g", strconv.Itoa(user.GID),
				"-m", "0700",
				"--", user.Home,
			)
			if err != nil {
				return execx.TargetUser{}, fmt.Errorf("create missing home directory %s: %w", user.Home, err)
			}
		} else if err != nil {
			return execx.TargetUser{}, fmt.Errorf("inspect home directory %s: %w", user.Home, err)
		} else if info.Mode().Perm() != 0o700 {
			if err := os.Chmod(user.Home, 0o700); err != nil {
				return execx.TargetUser{}, fmt.Errorf("restrict home directory %s: %w", user.Home, err)
			}
		}
	}

	groupsAdded, err := p.ensureSupplementaryGroups(ctx, user.Name, supplementaryGroups)
	if err != nil {
		return execx.TargetUser{}, err
	}
	if err := p.ensureSubIDs(ctx, user); err != nil {
		return execx.TargetUser{}, err
	}
	if err := p.ensureLinger(ctx, user.Name); err != nil {
		return execx.TargetUser{}, err
	}
	systemdAction := "start"
	if groupsAdded && !created {
		// Restart the user manager so new supplementary groups take effect immediately.
		systemdAction = "restart"
	}
	if _, err := p.Runner.Run(ctx, execx.RunOptions{}, "systemctl", systemdAction, fmt.Sprintf("user@%d.service", user.UID)); err != nil {
		return execx.TargetUser{}, fmt.Errorf("%s user systemd manager for %s: %w", systemdAction, user.Name, err)
	}

	return user, nil
}

func (p *Provisioner) ensureSupplementaryGroups(ctx context.Context, username string, groups []string) (bool, error) {
	if len(groups) == 0 {
		return false, nil
	}
	for _, g := range groups {
		if err := config.ValidateGroupName(g); err != nil {
			return false, err
		}
	}

	res, err := p.Runner.Run(ctx, execx.RunOptions{}, "id", "-Gn", "--", username)
	if err != nil {
		return false, fmt.Errorf("read supplementary groups for %s: %w", username, err)
	}
	current := make(map[string]struct{})
	for _, field := range strings.Fields(res.Stdout) {
		current[field] = struct{}{}
	}

	var missing []string
	seen := make(map[string]struct{}, len(groups))
	for _, g := range groups {
		if _, dup := seen[g]; dup {
			continue
		}
		seen[g] = struct{}{}
		if _, ok := current[g]; !ok {
			missing = append(missing, g)
		}
	}
	if len(missing) == 0 {
		return false, nil
	}

	if _, err := p.Runner.Run(ctx, execx.RunOptions{}, "usermod", "-aG", strings.Join(missing, ","), "--", username); err != nil {
		return false, fmt.Errorf("add supplementary groups %s for %s: %w", strings.Join(missing, ","), username, err)
	}
	return true, nil
}

func (p *Provisioner) ensureSubIDs(ctx context.Context, user execx.TargetUser) error {
	if err := p.ensureSubIDFile(ctx, p.SubUIDFile, "--add-subuids", user); err != nil {
		return err
	}
	return p.ensureSubIDFile(ctx, p.SubGIDFile, "--add-subgids", user)
}

func (p *Provisioner) ensureSubIDFile(ctx context.Context, filePath, flag string, user execx.TargetUser) error {
	present, nextStart, err := InspectSubIDFile(filePath, user.Name, user.UID)
	if err != nil {
		return err
	}
	if present {
		return nil
	}
	if nextStart < 0 || nextStart > math.MaxUint32-(subIDBlockSize-1) {
		return fmt.Errorf("subid start %d exceeds uint32 maximum for %s", nextStart, user.Name)
	}
	end := nextStart + subIDBlockSize - 1
	rangeArg := fmt.Sprintf("%d-%d", nextStart, end)
	if _, err := p.Runner.Run(ctx, execx.RunOptions{}, "usermod", flag, rangeArg, "--", user.Name); err != nil {
		return fmt.Errorf("allocate %s %s for %s: %w", flag, rangeArg, user.Name, err)
	}
	return nil
}

// InspectSubIDFile reports whether username or uid already has a range and computes
// the next non-overlapping starting ID.
func InspectSubIDFile(filePath, username string, uid int) (bool, int64, error) {
	data, err := fsutil.ReadRegularFileLimited(filePath, maxSubIDFileBytes)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, subIDMinStart, nil
		}
		return false, 0, fmt.Errorf("read %s: %w", filePath, err)
	}
	uidStr := strconv.Itoa(uid)
	var maxEnd int64 = subIDMinStart
	found := false
	for _, rawLine := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.Split(line, ":")
		if len(parts) < 3 {
			continue
		}
		start, err1 := strconv.ParseInt(parts[1], 10, 64)
		count, err2 := strconv.ParseInt(parts[2], 10, 64)
		if (errors.Is(err1, strconv.ErrRange) && !strings.HasPrefix(parts[1], "-")) ||
			(errors.Is(err2, strconv.ErrRange) && !strings.HasPrefix(parts[2], "-")) {
			return false, 0, fmt.Errorf("subid range overflows int64 in %s", filePath)
		}
		if err1 == nil && err2 == nil && start >= 0 && count > 0 {
			if start > math.MaxInt64-count {
				return false, 0, fmt.Errorf("subid range overflows int64 in %s", filePath)
			}
			if (parts[0] == username || parts[0] == uidStr) && count >= subIDBlockSize {
				found = true
			}
			end := start + count
			if end > maxEnd {
				maxEnd = end
			}
		}
	}
	return found, maxEnd, nil
}

func (p *Provisioner) ensureLinger(ctx context.Context, username string) error {
	res, err := p.Runner.Run(ctx, execx.RunOptions{}, "loginctl", "show-user", "-p", "Linger", "--value", "--", username)
	if err == nil && execx.TrimOutput(res.Stdout) == "yes" {
		return nil
	}
	if _, err := p.Runner.Run(ctx, execx.RunOptions{}, "loginctl", "enable-linger", "--", username); err != nil {
		return fmt.Errorf("enable lingering for %s: %w", username, err)
	}
	return nil
}

func findNologinShell() string {
	for _, candidate := range []string{"/usr/sbin/nologin", "/sbin/nologin"} {
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return filepath.Clean(candidate)
		}
	}
	return "/bin/false"
}
