package reconcile

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/podctl/podctl/internal/config"
	"github.com/podctl/podctl/internal/execx"
	"github.com/podctl/podctl/internal/fsutil"
	"github.com/podctl/podctl/internal/state"
)

const defaultUdevRulesDir = "/etc/udev/rules.d"

var validUdevDevicePathRe = regexp.MustCompile(`^/dev/[A-Za-z0-9._/-]+$`)

func resolveUdevRulesDir(override string) string {
	if override != "" {
		return override
	}
	return defaultUdevRulesDir
}

func udevRuleFilename(stackName string) string {
	return fmt.Sprintf("90-podctl-%s.rules", stackName)
}

func renderUdevRules(
	stackName, owner string,
	devices []config.UdevDeviceSpec,
	hostVars map[string]string,
) ([]byte, []string, error) {
	if err := config.ValidateUsername(owner); err != nil {
		return nil, nil, err
	}

	var buf bytes.Buffer
	fmt.Fprintf(&buf, "# Managed by podctl for stack %s. Do not edit manually.\n", stackName)

	subsystemSet := make(map[string]struct{}, len(devices))
	for _, d := range devices {
		rawPath, ok := hostVars[d.DeviceVar]
		if !ok || rawPath == "" {
			return nil, nil, fmt.Errorf("udev_devices host_var %q is empty", d.DeviceVar)
		}
		if !validUdevDevicePathRe.MatchString(rawPath) {
			return nil, nil, fmt.Errorf("udev_devices %s has invalid device path %q", d.DeviceVar, rawPath)
		}
		cleanPath := filepath.Clean(rawPath)
		if !strings.HasPrefix(cleanPath, "/dev/") || cleanPath == "/dev" {
			return nil, nil, fmt.Errorf("udev_devices %s path must stay under /dev/: %q", d.DeviceVar, rawPath)
		}
		rel := strings.TrimPrefix(cleanPath, "/dev/")
		if rel == "" || strings.HasPrefix(rel, "..") {
			return nil, nil, fmt.Errorf("udev_devices %s path must stay under /dev/: %q", d.DeviceVar, rawPath)
		}

		modeVal, err := config.ParseFileMode(d.Mode, 0o660)
		if err != nil {
			return nil, nil, fmt.Errorf("udev_devices %s mode: %w", d.DeviceVar, err)
		}
		modeStr := fmt.Sprintf("%04o", modeVal)

		matchKey := "KERNEL"
		if strings.Contains(rel, "/") {
			matchKey = "SYMLINK"
		}
		fmt.Fprintf(&buf, "ACTION!=\"remove\", SUBSYSTEM==\"%s\", %s==\"%s\", OWNER=\"%s\", MODE=\"%s\"\n",
			d.Subsystem, matchKey, rel, owner, modeStr)
		subsystemSet[d.Subsystem] = struct{}{}
	}

	subsystems := make([]string, 0, len(subsystemSet))
	for s := range subsystemSet {
		subsystems = append(subsystems, s)
	}
	sort.Strings(subsystems)
	return buf.Bytes(), subsystems, nil
}

func (e *Engine) applyUdevRules(
	ctx context.Context,
	st *config.Stack,
	user execx.TargetUser,
	udevDir string,
	hostVars map[string]string,
	dryRun bool,
	managed *[]state.ManagedFile,
	report *Report,
) (bool, []string, error) {
	if len(st.UdevDevices) == 0 {
		return false, nil, nil
	}

	content, subsystems, err := renderUdevRules(st.Name, user.Name, st.UdevDevices, hostVars)
	if err != nil {
		return false, nil, err
	}
	rulePath := filepath.Join(udevDir, udevRuleFilename(st.Name))
	action, err := e.applyFile(ctx, rootTargetUser, rulePath, content, 0o644, dryRun)
	if err != nil {
		return false, nil, err
	}
	report.Changes = append(report.Changes, FileChange{
		Stack:  st.Name,
		Path:   rulePath,
		Action: action,
	})
	*managed = append(*managed, state.ManagedFile{
		Path:      rulePath,
		OwnerUser: rootTargetUser.Name,
		OwnerUID:  rootTargetUser.UID,
		OwnerGID:  rootTargetUser.GID,
		OwnerHome: rootTargetUser.Home,
		SHA256:    fsutil.SHA256Hex(content),
	})
	return action != "unchanged", subsystems, nil
}

func (e *Engine) reloadUdevRules(ctx context.Context, subsystems []string) error {
	if _, err := e.Runner.Run(ctx, execx.RunOptions{}, "udevadm", "control", "--reload-rules"); err != nil {
		return fmt.Errorf("reload udev rules: %w", err)
	}
	for _, sub := range subsystems {
		if _, err := e.Runner.Run(ctx, execx.RunOptions{}, "udevadm", "trigger", "--subsystem-match="+sub); err != nil {
			return fmt.Errorf("trigger udev subsystem %s: %w", sub, err)
		}
	}
	if len(subsystems) > 0 {
		if _, err := e.Runner.Run(ctx, execx.RunOptions{}, "udevadm", "settle"); err != nil {
			return fmt.Errorf("settle udev rules: %w", err)
		}
	}
	return nil
}
