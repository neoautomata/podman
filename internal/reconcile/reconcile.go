// Package reconcile applies, diffs, and removes Podman Quadlet stacks, templates, and cross-stack drops.
package reconcile

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/podctl/podctl/internal/config"
	"github.com/podctl/podctl/internal/execx"
	"github.com/podctl/podctl/internal/fsutil"
	"github.com/podctl/podctl/internal/state"
	"github.com/podctl/podctl/internal/sysuser"
	"github.com/podctl/podctl/internal/templatex"
)

const maxManagedFileBytes = 16 << 20

var rootTargetUser = execx.TargetUser{Name: "root", UID: 0, GID: 0, Home: "/root"}

type receiverSlotKey struct {
	stack string
	slot  string
}

type backupEntry struct {
	path    string
	existed bool
	content []byte
	perm    fs.FileMode
	owner   execx.TargetUser
}

// Prompter requests missing secret or host-variable values from an operator.
type Prompter interface {
	Prompt(label string, sensitive bool) (string, error)
}

// Options configures an apply or diff operation.
type Options struct {
	DryRun           bool
	NoStart          bool
	AllowRootful     bool
	UpdateModeOver   string
	BinPath          string
	VarsPath         string
	SystemdDir       string
	SysctlDir        string
	UnprivPortProcFs string
	NftablesDir      string
}

// FileChange records one planned or applied file mutation.
type FileChange struct {
	Stack       string `json:"stack"`
	TargetStack string `json:"target_stack,omitempty"`
	Path        string `json:"path"`
	Action      string `json:"action"` // add, update, prune, unchanged
}

// Report summarizes an apply or diff run.
type Report struct {
	Changes []FileChange `json:"changes"`
}

// Engine reconciles declarative stack manifests onto the host.
type Engine struct {
	Runner      execx.Runner
	Provisioner *sysuser.Provisioner
	StateStore  *state.Store
	Prompter    Prompter
	Out         io.Writer
}

// Apply reconciles selected stacks (or all stacks when filter is empty).
func (e *Engine) Apply(ctx context.Context, allStacks map[string]*config.Stack, filter []string, opts Options) (Report, error) {
	ordered, err := config.TopologicalOrder(allStacks, filter)
	if err != nil {
		return Report{}, err
	}

	hostVars, err := config.LoadHostVars(opts.VarsPath)
	if err != nil {
		return Report{}, err
	}
	hostVarsDirty := false

	resolvedUsers := make(map[string]execx.TargetUser, len(allStacks))
	for _, st := range ordered {
		if st.Rootful && !opts.AllowRootful {
			return Report{}, fmt.Errorf("stack %s requires --rootful to install under root", st.Name)
		}
		if opts.DryRun {
			user, found, lookupErr := e.Provisioner.Lookup(ctx, st.User)
			if lookupErr != nil {
				return Report{}, lookupErr
			}
			if !found {
				home := filepath.Join("/home", st.User)
				if st.Rootful {
					home = "/root"
				}
				user = execx.TargetUser{Name: st.User, UID: -1, GID: -1, Home: home}
			}
			resolvedUsers[st.Name] = user
			continue
		}
		user, provErr := e.Provisioner.Ensure(ctx, st.User, st.Rootful)
		if provErr != nil {
			return Report{}, fmt.Errorf("provision user for stack %s: %w", st.Name, provErr)
		}
		resolvedUsers[st.Name] = user
	}

	// Resolve any drop target users not in the filter slice.
	for _, st := range ordered {
		for _, drop := range st.Drops {
			if _, ok := resolvedUsers[drop.TargetStack]; ok {
				continue
			}
			targetStack := allStacks[drop.TargetStack]
			user, found, lookupErr := e.Provisioner.Lookup(ctx, targetStack.User)
			if lookupErr != nil {
				return Report{}, lookupErr
			}
			if !found {
				if opts.DryRun {
					resolvedUsers[drop.TargetStack] = execx.TargetUser{
						Name: targetStack.User,
						UID:  -1,
						GID:  -1,
						Home: filepath.Join("/home", targetStack.User),
					}
					continue
				}
				return Report{}, fmt.Errorf("drop target stack %s (user %s) is not provisioned. Apply %s first",
					drop.TargetStack, targetStack.User, drop.TargetStack)
			}
			resolvedUsers[drop.TargetStack] = user
		}
	}

	var report Report
	sysSystemdDir := resolveSystemdDir(opts.SystemdDir)
	nftDir := opts.NftablesDir
	if nftDir == "" {
		nftDir = "/etc/nftables.d"
	}
	// Track receiver drop slots that changed so we validate and reload each receiver once.
	dirtyReceivers := make(map[receiverSlotKey][]backupEntry)
	var pendingStates []state.StackState

	for _, st := range ordered {
		user := resolvedUsers[st.Name]
		updateMode := st.Update.Mode
		if opts.UpdateModeOver != "" {
			switch opts.UpdateModeOver {
			case "delayed", "podman", "none":
				updateMode = opts.UpdateModeOver
			default:
				return report, fmt.Errorf("invalid --update-mode %q", opts.UpdateModeOver)
			}
		}

		// Ensure required host variables.
		stackHostVars := make(map[string]string, len(st.HostVars))
		for _, hvSpec := range st.HostVars {
			val, ok := hostVars.Get(st.Name, hvSpec.Name)
			if !ok {
				if opts.DryRun {
					val = "<missing:" + hvSpec.Name + ">"
				} else {
					prompted, promptErr := e.promptValidated(hvSpec.Name, hvSpec.Prompt, hvSpec.Sensitive, hvSpec.Pattern)
					if promptErr != nil {
						return report, promptErr
					}
					hostVars.Set(st.Name, hvSpec.Name, prompted)
					hostVarsDirty = true
					val = prompted
				}
			}
			stackHostVars[hvSpec.Name] = val
		}
		if hostVarsDirty && !opts.DryRun {
			if err := config.SaveHostVars(opts.VarsPath, hostVars); err != nil {
				return report, err
			}
			hostVarsDirty = false
		}

		// Ensure required Podman secrets.
		if !opts.DryRun {
			if err := e.ensureSecrets(ctx, st, user); err != nil {
				return report, err
			}
		}

		prevState, err := e.StateStore.Load(st.Name)
		if err != nil {
			return report, err
		}

		quadletDir, systemdDir := userUnitDirs(user)
		renderData := templatex.RenderData{
			Stack:    st.Name,
			User:     user.Name,
			UID:      user.UID,
			GID:      user.GID,
			Home:     user.Home,
			Vars:     st.Vars,
			HostVars: stackHostVars,
		}

		var managed []state.ManagedFile
		unitsChanged := false
		systemUnitsChanged := false
		needRestart := false
		needReload := false

		if st.MinUnprivilegedPort > 0 && !st.Rootful && !opts.DryRun {
			if err := e.ensureUnprivilegedPortStart(ctx, st.MinUnprivilegedPort, opts); err != nil {
				return report, err
			}
		}

		// Ensure drop-slot directories exist before starting containers that mount them.
		if !opts.DryRun {
			slotNames := make([]string, 0, len(st.DropSlots))
			for slotName := range st.DropSlots {
				slotNames = append(slotNames, slotName)
			}
			sort.Strings(slotNames)
			for _, slotName := range slotNames {
				slotDir := filepath.Join(user.Home, st.DropSlots[slotName].Dir)
				if err := fsutil.ValidateNoSymlinkAncestors(slotDir); err != nil {
					return report, fmt.Errorf("drop slot %s/%s dir: %w", st.Name, slotName, err)
				}
				if user.UID == 0 {
					if err := os.MkdirAll(slotDir, 0o755); err != nil {
						return report, fmt.Errorf("create drop slot dir %s: %w", slotDir, err)
					}
				} else if _, err := e.Runner.RunAsUser(ctx, user, execx.RunOptions{}, "mkdir", "-p", "--", slotDir); err != nil {
					return report, fmt.Errorf("create drop slot dir %s as %s: %w", slotDir, user.Name, err)
				}
			}
		}

		// 1. Quadlet units (podctl renders .tmpl units and installs them without .tmpl).
		for _, unitName := range st.Units {
			srcBytes, err := os.ReadFile(filepath.Join(st.Dir, unitName))
			if err != nil {
				return report, fmt.Errorf("read unit %s/%s: %w", st.Name, unitName, err)
			}
			content := srcBytes
			installedName := unitName
			if strings.HasSuffix(unitName, ".tmpl") {
				installedName = strings.TrimSuffix(unitName, ".tmpl")
				content, err = templatex.Render(unitName, srcBytes, renderData)
				if err != nil {
					return report, fmt.Errorf("render unit %s/%s: %w", st.Name, unitName, err)
				}
			}
			if updateMode == "podman" && strings.HasSuffix(installedName, ".container") {
				content, err = templatex.InjectPodmanAutoUpdate(content)
				if err != nil {
					return report, fmt.Errorf("inject AutoUpdate=registry into %s/%s: %w", st.Name, installedName, err)
				}
			}
			dst := filepath.Join(quadletDir, installedName)
			action, err := e.applyFile(ctx, user, dst, content, 0o644, opts.DryRun)
			if err != nil {
				return report, err
			}
			report.Changes = append(report.Changes, FileChange{Stack: st.Name, Path: dst, Action: action})
			if action == "add" || action == "update" {
				unitsChanged = true
				needRestart = true
			}
			managed = append(managed, state.ManagedFile{
				Path:      dst,
				OwnerUser: user.Name,
				OwnerUID:  user.UID,
				OwnerGID:  user.GID,
				OwnerHome: user.Home,
				SHA256:    fsutil.SHA256Hex(content),
			})
		}

		// 2. Stack templates.
		for _, tmplSpec := range st.Templates {
			srcBytes, err := os.ReadFile(filepath.Join(st.Dir, tmplSpec.Src))
			if err != nil {
				return report, fmt.Errorf("read template %s/%s: %w", st.Name, tmplSpec.Src, err)
			}
			rendered, err := templatex.Render(tmplSpec.Src, srcBytes, renderData)
			if err != nil {
				return report, fmt.Errorf("render template %s/%s: %w", st.Name, tmplSpec.Src, err)
			}
			perm, err := config.ParseFileMode(tmplSpec.Mode, 0o644)
			if err != nil {
				return report, err
			}
			dst := filepath.Join(user.Home, tmplSpec.Dest)
			action, err := e.applyFile(ctx, user, dst, rendered, perm, opts.DryRun)
			if err != nil {
				return report, err
			}
			report.Changes = append(report.Changes, FileChange{Stack: st.Name, Path: dst, Action: action})
			if action == "add" || action == "update" {
				switch tmplSpec.OnChange {
				case "none":
					// Do not restart or reload when on_change is none.
				case "reload":
					needReload = true
				default:
					needRestart = true
				}
			}
			managed = append(managed, state.ManagedFile{
				Path:      dst,
				OwnerUser: user.Name,
				OwnerUID:  user.UID,
				OwnerGID:  user.GID,
				OwnerHome: user.Home,
				SHA256:    fsutil.SHA256Hex(rendered),
			})
		}

		// 3. Delayed updater system-level systemd units (when mode == delayed and images exist).
		timerUnitName := fmt.Sprintf("podctl-update-%s.timer", st.Name)
		serviceUnitName := fmt.Sprintf("podctl-update-%s.service", st.Name)
		if updateMode == "delayed" && len(st.Update.Images) > 0 {
			binPath := opts.BinPath
			if binPath == "" {
				binPath = config.DefaultBinPath
			}
			svcContent := renderUpdateService(st.Name, binPath)
			tmrContent := renderUpdateTimer(st.Name)
			svcDst := filepath.Join(sysSystemdDir, serviceUnitName)
			tmrDst := filepath.Join(sysSystemdDir, timerUnitName)

			svcAction, err := e.applyFile(ctx, rootTargetUser, svcDst, svcContent, 0o644, opts.DryRun)
			if err != nil {
				return report, err
			}
			tmrAction, err := e.applyFile(ctx, rootTargetUser, tmrDst, tmrContent, 0o644, opts.DryRun)
			if err != nil {
				return report, err
			}
			report.Changes = append(report.Changes,
				FileChange{Stack: st.Name, Path: svcDst, Action: svcAction},
				FileChange{Stack: st.Name, Path: tmrDst, Action: tmrAction},
			)
			if svcAction == "add" || svcAction == "update" || tmrAction == "add" || tmrAction == "update" {
				systemUnitsChanged = true
			}
			managed = append(managed,
				state.ManagedFile{
					Path: svcDst, OwnerUser: rootTargetUser.Name, OwnerUID: rootTargetUser.UID, OwnerGID: rootTargetUser.GID, OwnerHome: rootTargetUser.Home,
					SHA256: fsutil.SHA256Hex(svcContent),
				},
				state.ManagedFile{
					Path: tmrDst, OwnerUser: rootTargetUser.Name, OwnerUID: rootTargetUser.UID, OwnerGID: rootTargetUser.GID, OwnerHome: rootTargetUser.Home,
					SHA256: fsutil.SHA256Hex(tmrContent),
				},
			)
		}

		// 3b. Host nftables port redirects persisted through a system oneshot unit.
		nftServiceName := fmt.Sprintf("podctl-nft-%s.service", st.Name)
		nftRulePath := filepath.Join(nftDir, fmt.Sprintf("podctl-%s.nft", st.Name))
		nftServicePath := filepath.Join(sysSystemdDir, nftServiceName)
		nftChanged := false
		if len(st.PortRedirects) > 0 {
			nftBin := "/usr/sbin/nft"
			if foundBin, lookErr := e.Runner.LookPath("nft"); lookErr == nil && foundBin != "" {
				nftBin = foundBin
			}
			nftContent := renderNftRuleset(st.Name, st.PortRedirects)
			nftSvcContent := renderNftService(st.Name, nftBin, nftRulePath)

			nftAction, err := e.applyFile(ctx, rootTargetUser, nftRulePath, nftContent, 0o644, opts.DryRun)
			if err != nil {
				return report, err
			}
			nftSvcAction, err := e.applyFile(ctx, rootTargetUser, nftServicePath, nftSvcContent, 0o644, opts.DryRun)
			if err != nil {
				return report, err
			}
			report.Changes = append(report.Changes,
				FileChange{Stack: st.Name, Path: nftRulePath, Action: nftAction},
				FileChange{Stack: st.Name, Path: nftServicePath, Action: nftSvcAction},
			)
			if nftAction == "add" || nftAction == "update" || nftSvcAction == "add" || nftSvcAction == "update" {
				systemUnitsChanged = true
				nftChanged = true
			}
			managed = append(managed,
				state.ManagedFile{
					Path: nftRulePath, OwnerUser: rootTargetUser.Name, OwnerUID: rootTargetUser.UID, OwnerGID: rootTargetUser.GID, OwnerHome: rootTargetUser.Home,
					SHA256: fsutil.SHA256Hex(nftContent),
				},
				state.ManagedFile{
					Path: nftServicePath, OwnerUser: rootTargetUser.Name, OwnerUID: rootTargetUser.UID, OwnerGID: rootTargetUser.GID, OwnerHome: rootTargetUser.Home,
					SHA256: fsutil.SHA256Hex(nftSvcContent),
				},
			)
		}

		// 4. Cross-stack drops (rendered from this stack, written as receiver UID/GID).
		for _, drop := range st.Drops {
			targetStack := allStacks[drop.TargetStack]
			targetUser := resolvedUsers[drop.TargetStack]
			slot := targetStack.DropSlots[drop.Slot]

			srcBytes, err := os.ReadFile(filepath.Join(st.Dir, drop.Src))
			if err != nil {
				return report, fmt.Errorf("read drop %s/%s: %w", st.Name, drop.Src, err)
			}
			rendered, err := templatex.Render(drop.Src, srcBytes, renderData)
			if err != nil {
				return report, fmt.Errorf("render drop %s/%s: %w", st.Name, drop.Src, err)
			}
			perm, err := config.ParseFileMode(slot.FileMode, 0o644)
			if err != nil {
				return report, err
			}
			dst := filepath.Join(targetUser.Home, slot.Dir, drop.Filename)

			var backup backupEntry
			if !opts.DryRun {
				backup, err = captureBackup(dst, perm, targetUser)
				if err != nil {
					return report, err
				}
			}

			action, err := e.applyFile(ctx, targetUser, dst, rendered, perm, opts.DryRun)
			if err != nil {
				return report, err
			}
			report.Changes = append(report.Changes, FileChange{
				Stack: st.Name, TargetStack: drop.TargetStack, Path: dst, Action: action,
			})
			if action == "add" || action == "update" {
				key := receiverSlotKey{stack: drop.TargetStack, slot: drop.Slot}
				dirtyReceivers[key] = append(dirtyReceivers[key], backup)
			}
			managed = append(managed, state.ManagedFile{
				Path:        dst,
				OwnerUser:   targetUser.Name,
				OwnerUID:    targetUser.UID,
				OwnerGID:    targetUser.GID,
				OwnerHome:   targetUser.Home,
				TargetStack: drop.TargetStack,
				Slot:        drop.Slot,
				SHA256:      fsutil.SHA256Hex(rendered),
			})
		}

		// Disable obsolete timers and nftables units before pruning their unit files in Step 5.
		if !opts.DryRun {
			disabledSysTimer, err := e.disableObsoleteTimers(ctx, st, prevState, user, systemdDir, sysSystemdDir, updateMode)
			if err != nil {
				return report, err
			}
			if disabledSysTimer {
				systemUnitsChanged = true
			}
			if len(st.PortRedirects) == 0 {
				disabledNft, err := e.disableTimerIfPresent(ctx, rootTargetUser, sysSystemdDir, nftServiceName)
				if err != nil {
					return report, err
				}
				if disabledNft {
					systemUnitsChanged = true
				}
			}
		}

		// 5. Prune orphaned files from previous state.
		orphans := state.OrphanedFiles(prevState, managed)
		for _, orphan := range orphans {
			report.Changes = append(report.Changes, FileChange{
				Stack: st.Name, TargetStack: orphan.TargetStack, Path: orphan.Path, Action: "prune",
			})
			if opts.DryRun {
				continue
			}
			owner := execx.TargetUser{
				Name: orphan.OwnerUser,
				UID:  orphan.OwnerUID,
				GID:  orphan.OwnerGID,
				Home: orphan.OwnerHome,
			}
			var backup backupEntry
			if orphan.TargetStack != "" && orphan.Slot != "" {
				fallbackPerm := fs.FileMode(0o644)
				if targetStack, ok := allStacks[orphan.TargetStack]; ok {
					if slot, ok := targetStack.DropSlots[orphan.Slot]; ok {
						if parsed, parseErr := config.ParseFileMode(slot.FileMode, 0o644); parseErr == nil {
							fallbackPerm = parsed
						}
					}
				}
				backup, err = captureBackup(orphan.Path, fallbackPerm, owner)
				if err != nil {
					return report, err
				}
			}
			if err := fsutil.RemoveFileAsUser(ctx, e.Runner, owner, orphan.Path); err != nil {
				return report, fmt.Errorf("prune orphan %s: %w", orphan.Path, err)
			}
			if orphan.TargetStack != "" && orphan.Slot != "" {
				key := receiverSlotKey{stack: orphan.TargetStack, slot: orphan.Slot}
				dirtyReceivers[key] = append(dirtyReceivers[key], backup)
			} else if orphan.OwnerUID == 0 && user.UID != 0 {
				systemUnitsChanged = true
			} else {
				unitsChanged = true
				needRestart = true
			}
		}

		if opts.DryRun {
			continue
		}

		// 6. Reload systemd, validate unit generation, configure timers, and start or restart stack.
		if _, err := e.Runner.RunAsUser(ctx, user, execx.RunOptions{}, "systemctl", execx.SystemctlArgs(user, "daemon-reload")...); err != nil {
			return report, fmt.Errorf("daemon-reload for %s: %w", st.Name, err)
		}
		if systemUnitsChanged && user.UID != 0 {
			if _, err := e.Runner.RunAsUser(ctx, rootTargetUser, execx.RunOptions{}, "systemctl", execx.SystemctlArgs(rootTargetUser, "daemon-reload")...); err != nil {
				return report, fmt.Errorf("system daemon-reload for %s: %w", st.Name, err)
			}
		}

		for _, unit := range st.EffectiveStartUnits() {
			if _, err := e.Runner.RunAsUser(ctx, user, execx.RunOptions{}, "systemctl", execx.SystemctlArgs(user, "cat", unit)...); err != nil {
				return report, fmt.Errorf("quadlet did not generate %s for stack %s: %w", unit, st.Name, err)
			}
		}

		if err := e.reconcileTimers(ctx, st, user, updateMode, opts.NoStart); err != nil {
			return report, err
		}

		if len(st.PortRedirects) > 0 {
			if err := e.enableTimer(ctx, rootTargetUser, nftServiceName, opts.NoStart); err != nil {
				return report, err
			}
			if !opts.NoStart && nftChanged {
				if _, err := e.Runner.RunAsUser(ctx, rootTargetUser, execx.RunOptions{}, "systemctl", execx.SystemctlArgs(rootTargetUser, "restart", nftServiceName)...); err != nil {
					return report, fmt.Errorf("apply nftables redirects for %s: %w", st.Name, err)
				}
			}
		} else if prevHasPath(prevState, nftRulePath) {
			// Ignore removal errors when the nftables table is already absent in the kernel.
			_, _ = e.Runner.Run(ctx, execx.RunOptions{}, "nft", "delete", "table", "inet", nftTableName(st.Name))
		}

		if !opts.NoStart {
			if err := e.reconcileServices(ctx, st, user, needRestart || unitsChanged, needReload); err != nil {
				return report, err
			}
		}

		pendingStates = append(pendingStates, state.StackState{
			Stack:      st.Name,
			User:       user.Name,
			UID:        user.UID,
			GID:        user.GID,
			Home:       user.Home,
			Rootful:    st.Rootful,
			UpdateMode: updateMode,
			StartUnits: st.EffectiveStartUnits(),
			Files:      managed,
		})
	}

	// 7. Validate and reload any receiver stacks whose drop slots changed.
	if !opts.DryRun && len(dirtyReceivers) > 0 {
		keys := make([]receiverSlotKey, 0, len(dirtyReceivers))
		for k := range dirtyReceivers {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool {
			if keys[i].stack != keys[j].stack {
				return keys[i].stack < keys[j].stack
			}
			return keys[i].slot < keys[j].slot
		})

		for _, key := range keys {
			targetStack, ok := allStacks[key.stack]
			if !ok {
				continue
			}
			slot, ok := targetStack.DropSlots[key.slot]
			if !ok {
				continue
			}
			targetUser, ok := resolvedUsers[key.stack]
			if !ok {
				lookedUp, found, lookupErr := e.Provisioner.Lookup(ctx, targetStack.User)
				if lookupErr != nil {
					return report, fmt.Errorf("lookup drop receiver user %s for %s: %w", targetStack.User, key.stack, lookupErr)
				}
				if !found {
					e.logf("[WARN] Drop receiver user %s for %s does not exist. Skipping validation.\n", targetStack.User, key.stack)
					continue
				}
				targetUser = lookedUp
				resolvedUsers[key.stack] = targetUser
			}

			if len(slot.ValidateCmd) > 0 {
				if _, valErr := e.Runner.RunAsUser(ctx, targetUser, execx.RunOptions{}, slot.ValidateCmd[0], slot.ValidateCmd[1:]...); valErr != nil {
					e.logf("[ERROR] Validation failed for %s slot %s. Rolling back drop changes.\n", key.stack, key.slot)
					for _, b := range dirtyReceivers[key] {
						if b.existed {
							if _, rbErr := fsutil.WriteFileAsUser(ctx, e.Runner, b.owner, b.path, b.content, b.perm); rbErr != nil {
								e.logf("[ERROR] Rollback restore failed for %s: %v\n", b.path, rbErr)
							}
						} else if rbErr := fsutil.RemoveFileAsUser(ctx, e.Runner, b.owner, b.path); rbErr != nil {
							e.logf("[ERROR] Rollback removal failed for %s: %v\n", b.path, rbErr)
						}
					}
					return report, fmt.Errorf("validate drop slot %s/%s: %w", key.stack, key.slot, valErr)
				}
			}
			if len(slot.ReloadCmd) > 0 && !opts.NoStart {
				if _, relErr := e.Runner.RunAsUser(ctx, targetUser, execx.RunOptions{}, slot.ReloadCmd[0], slot.ReloadCmd[1:]...); relErr != nil {
					return report, fmt.Errorf("reload %s after drop slot %s update: %w", key.stack, key.slot, relErr)
				}
			}
		}
	}

	if !opts.DryRun {
		for _, stState := range pendingStates {
			if err := e.StateStore.Save(stState); err != nil {
				return report, err
			}
		}
	}

	return report, nil
}

// Remove stops a stack, removes all tracked files and cross-stack drops, and removes its state.
func (e *Engine) Remove(ctx context.Context, allStacks map[string]*config.Stack, stackName string, purgeUser bool) error {
	prevState, err := e.StateStore.Load(stackName)
	if err != nil {
		return err
	}
	if prevState == nil {
		return fmt.Errorf("stack %s has no installed state", stackName)
	}

	user := execx.TargetUser{
		Name: prevState.User,
		UID:  prevState.UID,
		GID:  prevState.GID,
		Home: prevState.Home,
	}

	var startUnits []string
	if st, ok := allStacks[stackName]; ok {
		startUnits = st.EffectiveStartUnits()
	} else {
		startUnits = prevState.StartUnits
	}
	for _, unit := range startUnits {
		// Ignore stop errors when the service is already inactive during removal.
		_, _ = e.Runner.RunAsUser(ctx, user, execx.RunOptions{}, "systemctl", execx.SystemctlArgs(user, "stop", unit)...)
	}

	timerUnit := fmt.Sprintf("podctl-update-%s.timer", stackName)
	// Ignore disable errors when the update timer was never enabled.
	_, _ = e.Runner.RunAsUser(ctx, rootTargetUser, execx.RunOptions{}, "systemctl", execx.SystemctlArgs(rootTargetUser, "disable", "--now", timerUnit)...)

	nftService := fmt.Sprintf("podctl-nft-%s.service", stackName)
	// Ignore disable errors when the nftables redirect service was never enabled.
	_, _ = e.Runner.RunAsUser(ctx, rootTargetUser, execx.RunOptions{}, "systemctl", execx.SystemctlArgs(rootTargetUser, "disable", "--now", nftService)...)
	// Ignore removal errors when the nftables table is already absent.
	_, _ = e.Runner.Run(ctx, execx.RunOptions{}, "nft", "delete", "table", "inet", nftTableName(stackName))

	if prevState.UpdateMode == "podman" && !prevState.Rootful && user.UID != 0 {
		// Ignore disable errors when podman-auto-update.timer is already disabled.
		_, _ = e.Runner.RunAsUser(ctx, user, execx.RunOptions{}, "systemctl", execx.SystemctlArgs(user, "disable", "--now", "podman-auto-update.timer")...)
	}

	affectedReceivers := make(map[receiverSlotKey]struct{})
	removedSystemUnit := false
	for _, f := range prevState.Files {
		owner := execx.TargetUser{
			Name: f.OwnerUser,
			UID:  f.OwnerUID,
			GID:  f.OwnerGID,
			Home: f.OwnerHome,
		}
		if err := fsutil.RemoveFileAsUser(ctx, e.Runner, owner, f.Path); err != nil {
			return fmt.Errorf("remove %s: %w", f.Path, err)
		}
		if owner.UID == 0 {
			removedSystemUnit = true
		}
		if f.TargetStack != "" && f.Slot != "" {
			affectedReceivers[receiverSlotKey{stack: f.TargetStack, slot: f.Slot}] = struct{}{}
		}
	}

	// Ignore daemon-reload failure if the user manager is already stopped.
	_, _ = e.Runner.RunAsUser(ctx, user, execx.RunOptions{}, "systemctl", execx.SystemctlArgs(user, "daemon-reload")...)
	if removedSystemUnit && user.UID != 0 {
		// Ignore system daemon-reload failure during removal because unit files are already removed.
		_, _ = e.Runner.RunAsUser(ctx, rootTargetUser, execx.RunOptions{}, "systemctl", execx.SystemctlArgs(rootTargetUser, "daemon-reload")...)
	}

	receiverKeys := make([]receiverSlotKey, 0, len(affectedReceivers))
	for k := range affectedReceivers {
		receiverKeys = append(receiverKeys, k)
	}
	sort.Slice(receiverKeys, func(i, j int) bool {
		if receiverKeys[i].stack != receiverKeys[j].stack {
			return receiverKeys[i].stack < receiverKeys[j].stack
		}
		return receiverKeys[i].slot < receiverKeys[j].slot
	})

	for _, key := range receiverKeys {
		targetStack, ok := allStacks[key.stack]
		if !ok {
			continue
		}
		slot, ok := targetStack.DropSlots[key.slot]
		if !ok || len(slot.ReloadCmd) == 0 {
			continue
		}
		targetUser, found, lookupErr := e.Provisioner.Lookup(ctx, targetStack.User)
		if lookupErr != nil || !found {
			continue
		}
		if _, err := e.Runner.RunAsUser(ctx, targetUser, execx.RunOptions{}, slot.ReloadCmd[0], slot.ReloadCmd[1:]...); err != nil {
			return fmt.Errorf("reload %s after removing %s drops: %w", key.stack, stackName, err)
		}
	}

	if err := e.StateStore.Delete(stackName); err != nil {
		return err
	}

	if purgeUser && !prevState.Rootful && user.UID != 0 {
		// Ignore disable-linger errors if lingering is already disabled.
		_, _ = e.Runner.Run(ctx, execx.RunOptions{}, "loginctl", "disable-linger", "--", user.Name)
		if _, err := e.Runner.Run(ctx, execx.RunOptions{}, "userdel", "--remove", "--", user.Name); err != nil {
			return fmt.Errorf("remove user %s: %w", user.Name, err)
		}
	}

	return nil
}

func (e *Engine) ensureSecrets(ctx context.Context, st *config.Stack, user execx.TargetUser) error {
	for _, sec := range st.Secrets {
		if _, err := e.Runner.RunAsUser(ctx, user, execx.RunOptions{}, "podman", "secret", "inspect", sec.Name); err == nil {
			continue
		}
		val, err := e.promptValidated(sec.Name, sec.Prompt, sec.Sensitive, sec.Pattern)
		if err != nil {
			return err
		}
		// Stream secret bytes over stdin so values never appear in process arguments.
		_, err = e.Runner.RunAsUser(ctx, user, execx.RunOptions{
			Stdin: strings.NewReader(val),
		}, "podman", "secret", "create", sec.Name, "-")
		if err != nil {
			return fmt.Errorf("create secret %s for %s: %w", sec.Name, st.Name, err)
		}
		e.logf("[INFO] Created secret %s for %s\n", sec.Name, st.Name)
	}
	return nil
}

func (e *Engine) promptValidated(name, label string, sensitive bool, pattern string) (string, error) {
	if e.Prompter == nil {
		return "", fmt.Errorf("missing required value for %s and no interactive prompter is configured", name)
	}
	var re *regexp.Regexp
	if pattern != "" {
		var err error
		re, err = regexp.Compile(pattern)
		if err != nil {
			return "", fmt.Errorf("invalid validation pattern for %s: %w", name, err)
		}
	}
	promptText := name
	if label != "" {
		promptText = fmt.Sprintf("%s (%s)", name, label)
	}
	for {
		val, err := e.Prompter.Prompt(promptText, sensitive)
		if err != nil {
			return "", fmt.Errorf("read value for %s: %w", name, err)
		}
		if val == "" {
			e.logf("[WARN] Value for %s cannot be empty.\n", name)
			continue
		}
		if re != nil && !re.MatchString(val) {
			e.logf("[WARN] Value for %s does not match required format.\n", name)
			continue
		}
		return val, nil
	}
}

func (e *Engine) applyFile(ctx context.Context, user execx.TargetUser, dst string, content []byte, perm fs.FileMode, dryRun bool) (string, error) {
	existing, _, exists, err := fsutil.ReadFileNoFollowLimited(dst, maxManagedFileBytes)
	if err != nil {
		return "", fmt.Errorf("read existing file %s: %w", dst, err)
	}
	if exists {
		if bytes.Equal(existing, content) {
			if !dryRun {
				if _, wErr := fsutil.WriteFileAsUser(ctx, e.Runner, user, dst, content, perm); wErr != nil {
					return "", wErr
				}
			}
			return "unchanged", nil
		}
		if !dryRun {
			if _, wErr := fsutil.WriteFileAsUser(ctx, e.Runner, user, dst, content, perm); wErr != nil {
				return "", wErr
			}
		}
		return "update", nil
	}
	if !dryRun {
		if _, wErr := fsutil.WriteFileAsUser(ctx, e.Runner, user, dst, content, perm); wErr != nil {
			return "", wErr
		}
	}
	return "add", nil
}

func (e *Engine) disableObsoleteTimers(
	ctx context.Context,
	st *config.Stack,
	prevState *state.StackState,
	user execx.TargetUser,
	userSystemdDir, sysSystemdDir, updateMode string,
) (bool, error) {
	systemTimerDisabled := false
	timerUnit := fmt.Sprintf("podctl-update-%s.timer", st.Name)
	needDelayedTimer := updateMode == "delayed" && len(st.Update.Images) > 0
	if !needDelayedTimer {
		disabled, err := e.disableTimerIfPresent(ctx, rootTargetUser, sysSystemdDir, timerUnit)
		if err != nil {
			return false, err
		}
		if disabled {
			systemTimerDisabled = true
		}
	}
	if prevState != nil && prevState.UpdateMode == "podman" && updateMode != "podman" && !st.Rootful && user.UID != 0 {
		if _, err := e.disableTimerIfPresent(ctx, user, userSystemdDir, "podman-auto-update.timer"); err != nil {
			return systemTimerDisabled, err
		}
	}
	return systemTimerDisabled, nil
}

func (e *Engine) reconcileTimers(ctx context.Context, st *config.Stack, user execx.TargetUser, updateMode string, noStart bool) error {
	timerUnit := fmt.Sprintf("podctl-update-%s.timer", st.Name)
	switch updateMode {
	case "delayed":
		if len(st.Update.Images) == 0 {
			return nil
		}
		return e.enableTimer(ctx, rootTargetUser, timerUnit, noStart)
	case "podman":
		return e.enableTimer(ctx, user, "podman-auto-update.timer", noStart)
	case "none":
		return nil
	default:
		return fmt.Errorf("unknown update mode %q", updateMode)
	}
}

func (e *Engine) enableTimer(ctx context.Context, user execx.TargetUser, timerUnit string, noStart bool) error {
	args := []string{"enable", "--now", timerUnit}
	if noStart {
		args = []string{"enable", timerUnit}
	}
	if _, err := e.Runner.RunAsUser(ctx, user, execx.RunOptions{}, "systemctl", execx.SystemctlArgs(user, args...)...); err != nil {
		return fmt.Errorf("enable timer %s: %w", timerUnit, err)
	}
	return nil
}

func (e *Engine) disableTimerIfPresent(ctx context.Context, user execx.TargetUser, systemdDir, timerUnit string) (bool, error) {
	present := false
	if _, err := os.Lstat(filepath.Join(systemdDir, timerUnit)); err == nil {
		present = true
	} else if _, err := e.Runner.RunAsUser(ctx, user, execx.RunOptions{}, "systemctl", execx.SystemctlArgs(user, "is-enabled", "--quiet", timerUnit)...); err == nil {
		present = true
	} else if _, err := e.Runner.RunAsUser(ctx, user, execx.RunOptions{}, "systemctl", execx.SystemctlArgs(user, "is-active", "--quiet", timerUnit)...); err == nil {
		present = true
	}
	if !present {
		return false, nil
	}
	if _, err := e.Runner.RunAsUser(ctx, user, execx.RunOptions{}, "systemctl", execx.SystemctlArgs(user, "disable", "--now", timerUnit)...); err != nil {
		return false, fmt.Errorf("disable timer %s: %w", timerUnit, err)
	}
	return true, nil
}

func (e *Engine) reconcileServices(ctx context.Context, st *config.Stack, user execx.TargetUser, restart, reload bool) error {
	for _, unit := range st.EffectiveStartUnits() {
		_, activeErr := e.Runner.RunAsUser(ctx, user, execx.RunOptions{}, "systemctl", execx.SystemctlArgs(user, "is-active", "--quiet", unit)...)
		if activeErr == nil {
			if restart {
				e.logf("[INFO] Restarting %s/%s\n", st.Name, unit)
				if _, err := e.Runner.RunAsUser(ctx, user, execx.RunOptions{}, "systemctl", execx.SystemctlArgs(user, "restart", unit)...); err != nil {
					return fmt.Errorf("restart %s/%s: %w", st.Name, unit, err)
				}
			} else if reload {
				e.logf("[INFO] Reloading %s/%s\n", st.Name, unit)
				if _, err := e.Runner.RunAsUser(ctx, user, execx.RunOptions{}, "systemctl", execx.SystemctlArgs(user, "reload-or-restart", unit)...); err != nil {
					return fmt.Errorf("reload %s/%s: %w", st.Name, unit, err)
				}
			}
		} else {
			e.logf("[INFO] Starting %s/%s\n", st.Name, unit)
			if _, err := e.Runner.RunAsUser(ctx, user, execx.RunOptions{}, "systemctl", execx.SystemctlArgs(user, "start", unit)...); err != nil {
				return fmt.Errorf("start %s/%s: %w", st.Name, unit, err)
			}
		}
	}
	return nil
}

func resolveSystemdDir(override string) string {
	if override != "" {
		return override
	}
	return "/etc/systemd/system"
}

func userUnitDirs(user execx.TargetUser) (quadletDir string, systemdDir string) {
	if user.UID == 0 {
		return "/etc/containers/systemd", "/etc/systemd/system"
	}
	return filepath.Join(user.Home, ".config", "containers", "systemd"),
		filepath.Join(user.Home, ".config", "systemd", "user")
}

func renderUpdateService(stackName, binPath string) []byte {
	return []byte(fmt.Sprintf(`[Unit]
Description=Delayed image update for stack %s

[Service]
Type=oneshot
ExecStart="%s" update run %s
TimeoutStartSec=15min
`, stackName, binPath, stackName))
}

func renderUpdateTimer(stackName string) []byte {
	return []byte(fmt.Sprintf(`[Unit]
Description=Daily delayed image update timer for stack %s

[Timer]
OnCalendar=daily
RandomizedDelaySec=1h
Persistent=true

[Install]
WantedBy=timers.target
`, stackName))
}

func nftTableName(stackName string) string {
	return "podctl_" + strings.ReplaceAll(stackName, "-", "_")
}

func renderNftRuleset(stackName string, redirects []config.PortRedirectSpec) []byte {
	table := nftTableName(stackName)
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "table inet %s\n", table)
	fmt.Fprintf(&buf, "delete table inet %s\n\n", table)
	fmt.Fprintf(&buf, "table inet %s {\n", table)
	buf.WriteString("    chain prerouting {\n")
	buf.WriteString("        type nat hook prerouting priority dstnat; policy accept;\n")
	for _, r := range redirects {
		fmt.Fprintf(&buf, "        %s dport %d redirect to :%d\n", r.Protocol, r.FromPort, r.ToPort)
	}
	buf.WriteString("    }\n\n")
	buf.WriteString("    chain output {\n")
	buf.WriteString("        type nat hook output priority dstnat; policy accept;\n")
	for _, r := range redirects {
		fmt.Fprintf(&buf, "        fib daddr type local %s dport %d redirect to :%d\n", r.Protocol, r.FromPort, r.ToPort)
	}
	buf.WriteString("    }\n")
	buf.WriteString("}\n")
	return buf.Bytes()
}

func renderNftService(stackName, nftBin, rulePath string) []byte {
	table := nftTableName(stackName)
	return []byte(fmt.Sprintf(`[Unit]
Description=nftables port redirects for stack %s
After=nftables.service
Before=network-online.target

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart="%s" -f "%s"
ExecStop="%s" delete table inet %s

[Install]
WantedBy=multi-user.target
`, stackName, nftBin, rulePath, nftBin, table))
}

func prevHasPath(prev *state.StackState, path string) bool {
	if prev == nil {
		return false
	}
	for _, f := range prev.Files {
		if f.Path == path {
			return true
		}
	}
	return false
}

func captureBackup(dst string, fallbackPerm fs.FileMode, owner execx.TargetUser) (backupEntry, error) {
	data, mode, exists, err := fsutil.ReadFileNoFollowLimited(dst, maxManagedFileBytes)
	if err != nil {
		return backupEntry{}, fmt.Errorf("backup %s: %w", dst, err)
	}
	if !exists {
		return backupEntry{
			path:    dst,
			existed: false,
			perm:    fallbackPerm,
			owner:   owner,
		}, nil
	}
	perm := mode.Perm()
	if perm == 0 {
		perm = fallbackPerm
	}
	return backupEntry{
		path:    dst,
		existed: true,
		content: data,
		perm:    perm,
		owner:   owner,
	}, nil
}

func (e *Engine) ensureUnprivilegedPortStart(ctx context.Context, port int, opts Options) error {
	sysctlDir := opts.SysctlDir
	if sysctlDir == "" {
		sysctlDir = "/etc/sysctl.d"
	}
	procPath := opts.UnprivPortProcFs
	if procPath == "" {
		procPath = "/proc/sys/net/ipv4/ip_unprivileged_port_start"
	}

	current := 1024
	if data, err := os.ReadFile(procPath); err == nil {
		if parsed, convErr := strconv.Atoi(strings.TrimSpace(string(data))); convErr == nil {
			current = parsed
		}
	}

	if current <= port {
		return nil
	}

	confPath := filepath.Join(sysctlDir, "90-podctl-unprivileged-ports.conf")
	confContent := fmt.Sprintf("net.ipv4.ip_unprivileged_port_start = %d\n", port)
	if _, err := fsutil.WriteFileAtomic(confPath, []byte(confContent), 0o644); err != nil {
		return fmt.Errorf("write sysctl config %s: %w", confPath, err)
	}
	if _, err := e.Runner.Run(ctx, execx.RunOptions{}, "sysctl", "-w", fmt.Sprintf("net.ipv4.ip_unprivileged_port_start=%d", port)); err != nil {
		return fmt.Errorf("apply net.ipv4.ip_unprivileged_port_start=%d: %w", port, err)
	}
	return nil
}

func (e *Engine) logf(format string, args ...any) {
	if e.Out != nil {
		// Ignore log write errors because progress output is best-effort.
		_, _ = fmt.Fprintf(e.Out, format, args...)
	}
}
