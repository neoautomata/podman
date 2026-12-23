// Package fleet implements cross-user operational commands across all managed Podman stacks.
package fleet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/podctl/podctl/internal/config"
	"github.com/podctl/podctl/internal/execx"
	"github.com/podctl/podctl/internal/fsutil"
	"github.com/podctl/podctl/internal/state"
	"github.com/podctl/podctl/internal/sysuser"
)

// ContainerRow represents one container in the cross-user podctl ps table.
type ContainerRow struct {
	Stack   string `json:"stack"`
	User    string `json:"user"`
	ID      string `json:"id"`
	Name    string `json:"name"`
	State   string `json:"state"`
	Status  string `json:"status"`
	Health  string `json:"health"`
	Image   string `json:"image"`
	PodName string `json:"pod_name,omitempty"`
}

// UnitStatus represents one systemd unit's status for a stack.
type UnitStatus struct {
	Stack              string `json:"stack"`
	User               string `json:"user"`
	Unit               string `json:"unit"`
	Active             string `json:"active"`
	SubState           string `json:"sub_state"`
	RunningContainers  int    `json:"running_containers"`
	ExpectedContainers int    `json:"expected_containers"`
	TimerUnit          string `json:"timer_unit,omitempty"`
	Timer              string `json:"timer_state,omitempty"`
}

// SecretStatus reports whether a Podman secret exists and whether stack.toml declares it.
type SecretStatus struct {
	Stack    string `json:"stack"`
	User     string `json:"user"`
	Name     string `json:"name"`
	Exists   bool   `json:"exists"`
	Declared *bool  `json:"declared,omitempty"`
}

// DoctorCheck represents one host prerequisite check.
type DoctorCheck struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
}

// Manager runs operational commands across rootless and rootful stacks.
type Manager struct {
	Runner      execx.Runner
	Provisioner *sysuser.Provisioner
	StateStore  *state.Store
}

type podmanPSItem struct {
	ID      string   `json:"Id"`
	Names   []string `json:"Names"`
	State   string   `json:"State"`
	Status  string   `json:"Status"`
	Image   string   `json:"Image"`
	PodName string   `json:"PodName"`
	Health  string   `json:"Health"`
	IsInfra bool     `json:"IsInfra"`
}

func (m *Manager) queryPodmanPS(ctx context.Context, t stackTarget) ([]podmanPSItem, error) {
	res, err := m.Runner.RunAsUser(ctx, t.user, execx.RunOptions{}, "podman", "ps", "--all", "--format", "json")
	if err != nil {
		return nil, fmt.Errorf("podman ps for stack %s (user %s): %w", t.stack.Name, t.user.Name, err)
	}
	trimmed := strings.TrimSpace(res.Stdout)
	if trimmed == "" || trimmed == "[]" || trimmed == "null" {
		return nil, nil
	}
	var items []podmanPSItem
	if err := json.Unmarshal([]byte(trimmed), &items); err != nil {
		return nil, fmt.Errorf("parse podman ps JSON for %s: %w", t.stack.Name, err)
	}
	return items, nil
}

// PS aggregates podman ps --all across all managed stack users and appends missing declared containers.
func (m *Manager) PS(ctx context.Context, allStacks map[string]*config.Stack, filter []string) ([]ContainerRow, error) {
	targets, err := m.resolveTargets(ctx, allStacks, filter)
	if err != nil {
		return nil, err
	}

	rows := make([]ContainerRow, 0)
	for _, t := range targets {
		items, err := m.queryPodmanPS(ctx, t)
		if err != nil {
			return nil, err
		}
		seen := make(map[string]bool, len(items))
		for _, item := range items {
			name := ""
			if len(item.Names) > 0 {
				name = item.Names[0]
			}
			for _, n := range item.Names {
				seen[strings.TrimPrefix(n, "/")] = true
			}
			shortID := item.ID
			if len(shortID) > 12 {
				shortID = shortID[:12]
			}
			rows = append(rows, ContainerRow{
				Stack:   t.stack.Name,
				User:    t.user.Name,
				ID:      shortID,
				Name:    name,
				State:   item.State,
				Status:  item.Status,
				Health:  item.Health,
				Image:   item.Image,
				PodName: item.PodName,
			})
		}
		for _, dc := range t.stack.DeclaredContainers() {
			if seen[dc.Name] {
				continue
			}
			rows = append(rows, ContainerRow{
				Stack:  t.stack.Name,
				User:   t.user.Name,
				Name:   dc.Name,
				State:  "missing",
				Status: "not running",
				Image:  dc.Image,
			})
		}
	}
	return rows, nil
}

// Status reports systemd unit states and container counts across selected stacks.
func (m *Manager) Status(ctx context.Context, allStacks map[string]*config.Stack, filter []string) ([]UnitStatus, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	targets, err := m.resolveTargets(ctx, allStacks, filter)
	if err != nil {
		return nil, err
	}

	out := make([]UnitStatus, 0)
	globalTimerChecked := false
	globalTimerState := ""
	for _, t := range targets {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		timerName := ""
		timerState := "disabled"
		if t.stack.Update.Mode != "none" {
			timerName = "podctl-update.timer"
			if t.stack.Update.Mode == "podman" {
				timerName = "podman-auto-update.timer"
			}
			if t.stack.Update.Mode != "podman" && globalTimerChecked {
				timerState = globalTimerState
			} else {
				var tRes execx.Result
				var tErr error
				if t.stack.Update.Mode == "podman" {
					tRes, tErr = m.Runner.RunAsUser(ctx, t.user, execx.RunOptions{},
						"systemctl", execx.SystemctlArgs(t.user, "is-active", timerName)...)
				} else {
					tRes, tErr = m.Runner.Run(ctx, execx.RunOptions{}, "systemctl", "is-active", timerName)
				}
				if tErr != nil {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
					// Exit code 3 means inactive and exit code 4 means unknown or not found on systemd 250+.
					if tRes.ExitCode != 3 && tRes.ExitCode != 4 {
						return nil, fmt.Errorf("check timer %s for stack %s: %w", timerName, t.stack.Name, tErr)
					}
					timerState = "inactive"
				}
				if s := execx.TrimOutput(tRes.Stdout); s != "" {
					timerState = s
				}
				if t.stack.Update.Mode != "podman" {
					globalTimerChecked = true
					globalTimerState = timerState
				}
			}
		}

		declared := t.stack.DeclaredContainers()
		declaredByUnit := make(map[string]config.DeclaredContainer, len(declared))
		for _, dc := range declared {
			declaredByUnit[dc.Unit] = dc
		}
		runningSet := make(map[string]bool)
		stackRunning := 0
		if len(declared) > 0 {
			items, psErr := m.queryPodmanPS(ctx, t)
			if psErr != nil {
				return nil, psErr
			}
			for _, item := range items {
				if item.IsInfra || !strings.EqualFold(item.State, "running") {
					continue
				}
				for _, n := range item.Names {
					runningSet[strings.TrimPrefix(n, "/")] = true
				}
			}
			for _, dc := range declared {
				if runningSet[dc.Name] {
					stackRunning++
				}
			}
		}

		for _, unit := range t.stack.EffectiveStartUnits() {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			res, showErr := m.Runner.RunAsUser(ctx, t.user, execx.RunOptions{},
				"systemctl", execx.SystemctlArgs(t.user, "show", "-p", "ActiveState", "-p", "SubState", "--value", unit)...)
			if showErr != nil {
				return nil, fmt.Errorf("inspect unit %s for stack %s: %w", unit, t.stack.Name, showErr)
			}
			lines := strings.Split(strings.TrimSpace(res.Stdout), "\n")
			active := "unknown"
			sub := "unknown"
			if len(lines) >= 1 && lines[0] != "" {
				active = lines[0]
			}
			if len(lines) >= 2 && lines[1] != "" {
				sub = lines[1]
			}
			runningCount := 0
			expectedCount := 0
			if dc, ok := declaredByUnit[unit]; ok {
				expectedCount = 1
				if runningSet[dc.Name] {
					runningCount = 1
				}
			} else if len(declared) > 0 {
				expectedCount = len(declared)
				runningCount = stackRunning
			}
			out = append(out, UnitStatus{
				Stack:              t.stack.Name,
				User:               t.user.Name,
				Unit:               unit,
				Active:             active,
				SubState:           sub,
				RunningContainers:  runningCount,
				ExpectedContainers: expectedCount,
				TimerUnit:          timerName,
				Timer:              timerState,
			})
		}
	}
	return out, nil
}

// Control runs start, stop, or restart on a stack's units.
func (m *Manager) Control(ctx context.Context, st *config.Stack, action string) error {
	switch action {
	case "start", "stop", "restart":
	default:
		return fmt.Errorf("unsupported control action: %s", action)
	}
	user, err := m.lookupStackUser(ctx, st)
	if err != nil {
		return err
	}
	for _, unit := range st.EffectiveStartUnits() {
		if _, err := m.Runner.RunAsUser(ctx, user, execx.RunOptions{}, "systemctl", execx.SystemctlArgs(user, action, unit)...); err != nil {
			return fmt.Errorf("%s %s/%s: %w", action, st.Name, unit, err)
		}
	}
	return nil
}

// Logs streams journalctl logs for a stack or one of its containers.
func (m *Manager) Logs(ctx context.Context, st *config.Stack, container string, follow bool, lines int, since string, stdout, stderr io.Writer) error {
	if container != "" {
		if err := validateContainerName(container); err != nil {
			return err
		}
	}
	user, err := m.lookupStackUser(ctx, st)
	if err != nil {
		return err
	}
	args := []string{"--no-pager"}
	if user.UID != 0 {
		args = append(args, "--user")
	}
	if container != "" {
		unit := container
		if !strings.HasSuffix(unit, ".service") {
			unit += ".service"
		}
		args = append(args, "-u", unit)
	} else {
		for _, u := range st.Units {
			unitName := strings.TrimSuffix(u, ".tmpl")
			if strings.HasSuffix(unitName, ".container") {
				svc := strings.TrimSuffix(unitName, ".container") + ".service"
				args = append(args, "-u", svc)
			}
		}
	}
	if follow {
		args = append(args, "-f")
	}
	if lines > 0 {
		args = append(args, "-n", strconv.Itoa(lines))
	}
	if since != "" {
		args = append(args, "--since", since)
	}
	_, err = m.Runner.RunAsUser(ctx, user, execx.RunOptions{Stdout: stdout, Stderr: stderr}, "journalctl", args...)
	return err
}

// ExecOptions configures optional settings for running a command in a container.
type ExecOptions struct {
	User string
}

// Exec runs a command inside a container under the stack's user.
func (m *Manager) Exec(ctx context.Context, st *config.Stack, container string, cmdArgs []string, opts ExecOptions, stdin io.Reader, stdout, stderr io.Writer) error {
	if err := validateContainerName(container); err != nil {
		return err
	}
	if err := validateExecUser(opts.User); err != nil {
		return err
	}
	if len(cmdArgs) == 0 {
		return fmt.Errorf("exec requires a command to run inside %s", container)
	}
	user, err := m.lookupStackUser(ctx, st)
	if err != nil {
		return err
	}
	args := []string{"exec"}
	if stdin != nil {
		args = append(args, "-i")
	}
	if opts.User != "" {
		args = append(args, "--user", opts.User)
	}
	args = append(args, "--", container)
	args = append(args, cmdArgs...)
	_, err = m.Runner.RunAsUser(ctx, user, execx.RunOptions{
		Stdin:  stdin,
		Stdout: stdout,
		Stderr: stderr,
	}, "podman", args...)
	return err
}

// SecretList reports which required Podman secrets exist for a stack.
func (m *Manager) SecretList(ctx context.Context, st *config.Stack) ([]SecretStatus, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	user, err := m.lookupStackUser(ctx, st)
	if err != nil {
		return nil, err
	}
	out := make([]SecretStatus, 0, len(st.Secrets))
	for _, sec := range st.Secrets {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := config.ValidateSecretName(sec.Name); err != nil {
			return nil, err
		}
		res, inspectErr := m.Runner.RunAsUser(ctx, user, execx.RunOptions{}, "podman", "secret", "inspect", "--", sec.Name)
		exists := inspectErr == nil
		if inspectErr != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if !isSecretNotFound(res) {
				return nil, fmt.Errorf("inspect secret %s for stack %s: %w", sec.Name, st.Name, inspectErr)
			}
		}
		out = append(out, SecretStatus{
			Stack:  st.Name,
			User:   user.Name,
			Name:   sec.Name,
			Exists: exists,
		})
	}
	return out, nil
}

// SecretInspect writes Podman metadata for one stack secret to stdout.
// When showSecret is true, Podman includes the secret value in the JSON output.
func (m *Manager) SecretInspect(ctx context.Context, st *config.Stack, secretName string, showSecret bool, stdout, stderr io.Writer) error {
	if err := config.ValidateSecretName(secretName); err != nil {
		return err
	}
	user, err := m.lookupStackUser(ctx, st)
	if err != nil {
		return err
	}
	args := []string{"secret", "inspect"}
	if showSecret {
		args = append(args, "--showsecret")
	}
	args = append(args, "--", secretName)
	_, err = m.Runner.RunAsUser(ctx, user, execx.RunOptions{
		Stdout: stdout,
		Stderr: stderr,
	}, "podman", args...)
	if err != nil {
		return fmt.Errorf("inspect secret %s for %s: %w", secretName, st.Name, err)
	}
	return nil
}

// SecretSet creates or replaces a Podman secret by streaming value over stdin.
func (m *Manager) SecretSet(ctx context.Context, st *config.Stack, secretName, value string) error {
	if err := config.ValidateSecretName(secretName); err != nil {
		return err
	}
	user, err := m.lookupStackUser(ctx, st)
	if err != nil {
		return err
	}
	_, err = m.Runner.RunAsUser(ctx, user, execx.RunOptions{
		Stdin: strings.NewReader(value),
	}, "podman", "secret", "create", "--replace", "--", secretName, "-")
	if err != nil {
		return fmt.Errorf("set secret %s for %s: %w", secretName, st.Name, err)
	}
	return nil
}

type podmanSecretLSItem struct {
	Spec struct {
		Name string `json:"Name"`
	} `json:"Spec"`
	Name string `json:"Name"`
}

// SecretListAll reports all declared secrets plus any undeclared secrets in the user's Podman store.
func (m *Manager) SecretListAll(ctx context.Context, st *config.Stack) ([]SecretStatus, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	user, err := m.lookupStackUser(ctx, st)
	if err != nil {
		return nil, err
	}
	res, runErr := m.Runner.RunAsUser(ctx, user, execx.RunOptions{}, "podman", "secret", "ls", "--format", "json")
	if runErr != nil {
		return nil, fmt.Errorf("podman secret ls for stack %s (user %s): %w", st.Name, user.Name, runErr)
	}
	existing := make(map[string]bool)
	trimmed := strings.TrimSpace(res.Stdout)
	if trimmed != "" && trimmed != "[]" && trimmed != "null" {
		var items []podmanSecretLSItem
		if err := json.Unmarshal([]byte(trimmed), &items); err != nil {
			return nil, fmt.Errorf("parse podman secret ls JSON for %s: %w", st.Name, err)
		}
		for _, item := range items {
			name := firstNonEmpty(item.Spec.Name, item.Name)
			if name != "" {
				existing[name] = true
			}
		}
	}

	declaredSet := make(map[string]bool, len(st.Secrets))
	out := make([]SecretStatus, 0, len(st.Secrets)+len(existing))
	for _, sec := range st.Secrets {
		declaredSet[sec.Name] = true
		decl := true
		out = append(out, SecretStatus{
			Stack:    st.Name,
			User:     user.Name,
			Name:     sec.Name,
			Exists:   existing[sec.Name],
			Declared: &decl,
		})
	}
	var undeclared []string
	for name := range existing {
		if !declaredSet[name] {
			undeclared = append(undeclared, name)
		}
	}
	sort.Strings(undeclared)
	for _, name := range undeclared {
		decl := false
		out = append(out, SecretStatus{
			Stack:    st.Name,
			User:     user.Name,
			Name:     name,
			Exists:   true,
			Declared: &decl,
		})
	}
	return out, nil
}

// SecretRemove deletes one or more secrets from the stack user's Podman store.
func (m *Manager) SecretRemove(ctx context.Context, st *config.Stack, names []string) error {
	if len(names) == 0 {
		return errors.New("secret rm requires at least one secret name")
	}
	for _, n := range names {
		if err := config.ValidateSecretName(n); err != nil {
			return err
		}
	}
	user, err := m.lookupStackUser(ctx, st)
	if err != nil {
		return err
	}
	args := append([]string{"secret", "rm", "--"}, names...)
	if _, err := m.Runner.RunAsUser(ctx, user, execx.RunOptions{}, "podman", args...); err != nil {
		return fmt.Errorf("remove secrets for %s: %w", st.Name, err)
	}
	return nil
}

// Doctor checks host prerequisites for podctl.
func (m *Manager) Doctor(ctx context.Context) []DoctorCheck {
	checks := make([]DoctorCheck, 0)

	for _, bin := range []string{"podman", "systemctl", "loginctl", "runuser", "useradd", "usermod", "passwd", "getent"} {
		path, err := m.Runner.LookPath(bin)
		if err != nil {
			checks = append(checks, DoctorCheck{Name: "cmd:" + bin, OK: false, Detail: "not found on PATH"})
		} else {
			checks = append(checks, DoctorCheck{Name: "cmd:" + bin, OK: true, Detail: path})
		}
	}

	res, err := m.Runner.Run(ctx, execx.RunOptions{}, "podman", "--version")
	if err != nil {
		checks = append(checks, DoctorCheck{Name: "podman-version", OK: false, Detail: err.Error()})
	} else {
		ver := execx.TrimOutput(res.Stdout)
		ok := parsePodmanMajor(ver) >= 5
		checks = append(checks, DoctorCheck{Name: "podman-version", OK: ok, Detail: ver})
	}

	if info, statErr := os.Stat("/dev/net/tun"); statErr == nil && info.Mode()&os.ModeCharDevice != 0 {
		checks = append(checks, DoctorCheck{Name: "/dev/net/tun", OK: true, Detail: "character device present"})
	} else {
		checks = append(checks, DoctorCheck{Name: "/dev/net/tun", OK: false, Detail: "device missing"})
	}

	return checks
}

type stackTarget struct {
	stack *config.Stack
	user  execx.TargetUser
}

func (m *Manager) resolveTargets(ctx context.Context, allStacks map[string]*config.Stack, filter []string) ([]stackTarget, error) {
	names := filter
	if len(names) == 0 {
		names = make([]string, 0, len(allStacks))
		for name := range allStacks {
			names = append(names, name)
		}
		sort.Strings(names)
	}
	var targets []stackTarget
	for _, name := range names {
		st, ok := allStacks[name]
		if !ok {
			return nil, fmt.Errorf("unknown stack: %s", name)
		}
		var user execx.TargetUser
		var found bool
		if st.Rootful {
			user = execx.TargetUser{Name: "root", UID: 0, GID: 0, Home: "/root"}
			found = true
		} else {
			var err error
			user, found, err = m.Provisioner.Lookup(ctx, st.User)
			if err != nil {
				return nil, err
			}
		}
		if !found {
			if len(filter) == 0 {
				continue
			}
			return nil, fmt.Errorf("user %s for stack %s does not exist. Run podctl apply %s first", st.User, st.Name, st.Name)
		}
		if !st.Rootful {
			if err := sysuser.ValidateNonRootfulUser(user); err != nil {
				return nil, fmt.Errorf("invalid user for stack %s: %w", st.Name, err)
			}
		}
		targets = append(targets, stackTarget{stack: st, user: user})
	}
	return targets, nil
}

func (m *Manager) lookupStackUser(ctx context.Context, st *config.Stack) (execx.TargetUser, error) {
	if st.Rootful {
		return execx.TargetUser{Name: "root", UID: 0, GID: 0, Home: "/root"}, nil
	}
	user, found, err := m.Provisioner.Lookup(ctx, st.User)
	if err != nil {
		return execx.TargetUser{}, err
	}
	if !found {
		return execx.TargetUser{}, fmt.Errorf("user %s for stack %s does not exist. Run podctl apply %s first", st.User, st.Name, st.Name)
	}
	if err := sysuser.ValidateNonRootfulUser(user); err != nil {
		return execx.TargetUser{}, fmt.Errorf("invalid user for stack %s: %w", st.Name, err)
	}
	return user, nil
}

func validateContainerName(container string) error {
	if container == "" || strings.HasPrefix(container, "-") || strings.Contains(container, "/") || strings.ContainsAny(container, " \t\r\n\x00") {
		return fmt.Errorf("invalid container name: %q", container)
	}
	return nil
}

func validateExecUser(execUser string) error {
	if execUser == "" {
		return nil
	}
	if strings.HasPrefix(execUser, "-") || strings.Contains(execUser, "/") || strings.ContainsAny(execUser, " \t\r\n\x00") {
		return fmt.Errorf("invalid container user: %q", execUser)
	}
	parts := strings.Split(execUser, ":")
	if len(parts) > 2 {
		return fmt.Errorf("invalid container user: %q", execUser)
	}
	for _, p := range parts {
		if p == "" {
			return fmt.Errorf("invalid container user: %q", execUser)
		}
	}
	return nil
}

func validateVolumeName(volumeName string) error {
	if volumeName == "" || strings.HasPrefix(volumeName, "-") || strings.Contains(volumeName, "/") || strings.ContainsAny(volumeName, " \t\r\n\x00") {
		return fmt.Errorf("invalid volume name: %q", volumeName)
	}
	return nil
}

func resolveSafeFilePath(p string) (string, error) {
	if p == "" {
		return "", errors.New("file path cannot be empty")
	}
	if strings.HasSuffix(p, "/") {
		return "", fmt.Errorf("file path must not end with slash: %q", p)
	}
	for _, part := range strings.Split(p, "/") {
		if part == ".." {
			return "", fmt.Errorf("path must not contain parent traversal: %q", p)
		}
	}
	absPath, err := filepath.Abs(p)
	if err != nil {
		return "", fmt.Errorf("resolve path %s: %w", p, err)
	}
	if err := fsutil.ValidateNoSymlinkAncestors(filepath.Dir(absPath)); err != nil {
		return "", err
	}
	return absPath, nil
}

func isSecretNotFound(res execx.Result) bool {
	if res.ExitCode != 1 && res.ExitCode != 125 {
		return false
	}
	msg := strings.ToLower(res.Stderr + " " + res.Stdout)
	return strings.Contains(msg, "no such secret") || strings.Contains(msg, "not found")
}

func parsePodmanMajor(versionOutput string) int {
	for _, field := range strings.Fields(versionOutput) {
		parts := strings.Split(field, ".")
		if len(parts) >= 2 {
			if major, err := strconv.Atoi(parts[0]); err == nil {
				return major
			}
		}
	}
	return 0
}
