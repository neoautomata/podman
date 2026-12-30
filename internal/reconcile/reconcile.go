// Package reconcile applies, diffs, and removes Podman Quadlet stacks, templates, and cross-stack drops.
package reconcile

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/podctl/podctl/internal/config"
	"github.com/podctl/podctl/internal/execx"
	"github.com/podctl/podctl/internal/fsutil"
	"github.com/podctl/podctl/internal/state"
	"github.com/podctl/podctl/internal/sysuser"
	"github.com/podctl/podctl/internal/templatex"
)

const (
	maxManagedFileBytes  = 16 << 20
	defaultUnprivPort    = 1024
	unprivPortSysctlKey  = "net.ipv4.ip_unprivileged_port_start"
	unprivPortSysctlFile = "90-podctl-unprivileged-ports.conf"
	unprivPortProcPath   = "/proc/sys/net/ipv4/ip_unprivileged_port_start"
	globalUpdateService  = "podctl-update.service"
	globalUpdateTimer    = "podctl-update.timer"
	rollbackTimeout      = 30 * time.Second
)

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

type dropMutation struct {
	key    receiverSlotKey
	backup backupEntry
}

type dropTracker struct {
	dirtySlots      map[receiverSlotKey]struct{}
	mutations       []dropMutation
	reloadedTargets []dirtyReceiverTarget
}

func (t *dropTracker) record(key receiverSlotKey, backup backupEntry) {
	if t.dirtySlots == nil {
		t.dirtySlots = make(map[receiverSlotKey]struct{})
	}
	t.dirtySlots[key] = struct{}{}
	t.mutations = append(t.mutations, dropMutation{key: key, backup: backup})
}

func (t *dropTracker) enqueuePending(key receiverSlotKey) {
	if t.dirtySlots == nil {
		t.dirtySlots = make(map[receiverSlotKey]struct{})
	}
	t.dirtySlots[key] = struct{}{}
}

func (t *dropTracker) hasChanges() bool {
	return len(t.mutations) > 0
}

func (t *dropTracker) hasDirtySlots() bool {
	return len(t.dirtySlots) > 0
}

type dirtyReceiverTarget struct {
	key  receiverSlotKey
	slot config.DropSlotSpec
	user execx.TargetUser
}

type stackApplyResult struct {
	finalState     state.StackState
	deferStateSave bool
}

// Prompter requests missing secret or host-variable values from an operator.
type Prompter interface {
	Prompt(ctx context.Context, label string, sensitive bool) (string, error)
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
	UdevRulesDir     string
	ResticConfDir    string
	ResticConfigPath string
	BackupBaseDir    string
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
	SystemdDir  string
}

// Apply reconciles selected stacks, or only already-installed stacks when filter is empty.
func (e *Engine) Apply(ctx context.Context, allStacks map[string]*config.Stack, filter []string, opts Options) (Report, error) {
	if err := validateUpdateModeOverride(opts.UpdateModeOver); err != nil {
		return Report{}, err
	}

	effectiveFilter := filter
	if len(effectiveFilter) == 0 {
		installed, err := e.StateStore.ListAll()
		if err != nil {
			return Report{}, fmt.Errorf("list installed stacks: %w", err)
		}
		effectiveFilter = make([]string, 0, len(installed))
		for _, st := range installed {
			if _, ok := allStacks[st.Stack]; !ok {
				e.logf("[WARN] Installed stack %s is missing from the repository. Skipping.\n", st.Stack)
				continue
			}
			effectiveFilter = append(effectiveFilter, st.Stack)
		}
		if len(effectiveFilter) == 0 {
			e.logf("[INFO] No installed stacks found. Specify stack names to install them.\n")
			return Report{Changes: []FileChange{}}, nil
		}
	}

	ordered, err := config.TopologicalOrder(allStacks, effectiveFilter)
	if err != nil {
		return Report{}, err
	}

	hostVars, err := config.LoadHostVars(opts.VarsPath)
	if err != nil {
		return Report{}, err
	}

	resolvedUsers, err := e.resolveUsers(ctx, allStacks, ordered, opts)
	if err != nil {
		return Report{}, err
	}

	var report Report
	sysSystemdDir := resolveSystemdDir(opts.SystemdDir)
	if opts.SystemdDir == "" && e.SystemdDir != "" {
		sysSystemdDir = resolveSystemdDir(e.SystemdDir)
	}
	nftDir := resolveNftablesDir(opts.NftablesDir)
	udevDir := resolveUdevRulesDir(opts.UdevRulesDir)
	resticConfDir := opts.ResticConfDir
	if resticConfDir == "" {
		resticConfDir = config.DefaultResticConfDir
	}

	var tracker dropTracker
	committed := false
	defer func() {
		if !committed && tracker.hasChanges() {
			e.revertDrops(ctx, &tracker)
		}
	}()

	var pendingDropStates []state.StackState
	appliedModes := make(map[string]string, len(ordered))
	for _, st := range ordered {
		updateMode := st.Update.Mode
		if opts.UpdateModeOver != "" {
			updateMode = opts.UpdateModeOver
		}
		appliedModes[st.Name] = updateMode
		res, err := e.applyStack(ctx, allStacks, st, resolvedUsers, &hostVars, opts, sysSystemdDir, nftDir, udevDir, resticConfDir, &tracker, &report)
		if err != nil {
			return report, err
		}
		if !opts.DryRun && res.deferStateSave {
			pendingDropStates = append(pendingDropStates, res.finalState)
		}
	}

	if !opts.DryRun && tracker.hasDirtySlots() {
		if err := e.validateAndReloadReceivers(ctx, allStacks, resolvedUsers, &tracker, opts.NoStart); err != nil {
			return report, err
		}
	}

	committed = true
	if !opts.DryRun {
		for _, stState := range pendingDropStates {
			if err := e.StateStore.Save(stState); err != nil {
				return report, err
			}
		}
	}

	if err := e.reconcileGlobalUpdateTimer(ctx, allStacks, appliedModes, opts, sysSystemdDir, &report); err != nil {
		return report, err
	}

	return report, nil
}

func (e *Engine) resolveUsers(
	ctx context.Context,
	allStacks map[string]*config.Stack,
	ordered []*config.Stack,
	opts Options,
) (map[string]execx.TargetUser, error) {
	resolved := make(map[string]execx.TargetUser, len(allStacks))
	for _, st := range ordered {
		if st.Rootful && !opts.AllowRootful {
			return nil, fmt.Errorf("stack %s requires --rootful to install under root", st.Name)
		}
		if opts.DryRun {
			user, found, lookupErr := e.Provisioner.Lookup(ctx, st.User)
			if lookupErr != nil {
				return nil, lookupErr
			}
			if found {
				if err := validateLookedUpUser(st, user); err != nil {
					return nil, err
				}
			} else {
				home := filepath.Join("/home", st.User)
				if st.Rootful {
					home = "/root"
				}
				user = execx.TargetUser{Name: st.User, UID: -1, GID: -1, Home: home}
			}
			resolved[st.Name] = user
			continue
		}
		user, provErr := e.Provisioner.Ensure(ctx, st.User, st.Rootful, st.SupplementaryGroups...)
		if provErr != nil {
			return nil, fmt.Errorf("provision user for stack %s: %w", st.Name, provErr)
		}
		resolved[st.Name] = user
	}

	// Resolve any drop target users not in the filter slice.
	for _, st := range ordered {
		for _, drop := range st.Drops {
			if _, ok := resolved[drop.TargetStack]; ok {
				continue
			}
			targetStack := allStacks[drop.TargetStack]
			user, found, lookupErr := e.Provisioner.Lookup(ctx, targetStack.User)
			if lookupErr != nil {
				return nil, lookupErr
			}
			if !found {
				if opts.DryRun {
					home := filepath.Join("/home", targetStack.User)
					if targetStack.Rootful {
						home = "/root"
					}
					resolved[drop.TargetStack] = execx.TargetUser{
						Name: targetStack.User,
						UID:  -1,
						GID:  -1,
						Home: home,
					}
					continue
				}
				return nil, fmt.Errorf("drop target stack %s (user %s) does not exist. Apply %s first",
					drop.TargetStack, targetStack.User, drop.TargetStack)
			}
			if err := validateLookedUpUser(targetStack, user); err != nil {
				return nil, err
			}
			resolved[drop.TargetStack] = user
		}
	}

	return resolved, nil
}

func validateLookedUpUser(st *config.Stack, user execx.TargetUser) error {
	if !st.Rootful {
		if err := sysuser.ValidateNonRootfulUser(user); err != nil {
			return fmt.Errorf("stack %s: %w", st.Name, err)
		}
		return nil
	}
	if err := fsutil.ValidateTargetHome(user.Home); err != nil {
		return fmt.Errorf("target user %s for stack %s: %w", user.Name, st.Name, err)
	}
	return nil
}

func validateUpdateModeOverride(override string) error {
	switch override {
	case "", "delayed", "podman", "none":
		return nil
	default:
		return fmt.Errorf("invalid --update-mode %q", override)
	}
}

func resolveUpdateMode(st *config.Stack, override string) (string, error) {
	if err := validateUpdateModeOverride(override); err != nil {
		return "", err
	}
	if override == "" {
		return st.Update.Mode, nil
	}
	return override, nil
}

func (e *Engine) applyStack(
	ctx context.Context,
	allStacks map[string]*config.Stack,
	st *config.Stack,
	resolvedUsers map[string]execx.TargetUser,
	hostVars *config.HostVars,
	opts Options,
	sysSystemdDir, nftDir, udevDir, resticConfDir string,
	tracker *dropTracker,
	report *Report,
) (stackApplyResult, error) {
	user := resolvedUsers[st.Name]
	updateMode, err := resolveUpdateMode(st, opts.UpdateModeOver)
	if err != nil {
		return stackApplyResult{}, err
	}

	stackHostVars, err := e.ensureHostVars(ctx, st, hostVars, opts)
	if err != nil {
		return stackApplyResult{}, err
	}

	if !opts.DryRun {
		if err := e.ensureSecrets(ctx, st, user); err != nil {
			return stackApplyResult{}, err
		}
	}

	prevState, err := e.StateStore.Load(st.Name)
	if err != nil {
		return stackApplyResult{}, err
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

	if st.MinUnprivilegedPort > 0 && !st.Rootful && !opts.DryRun {
		if err := e.ensureUnprivilegedPortStart(ctx, st.MinUnprivilegedPort, opts); err != nil {
			return stackApplyResult{}, err
		}
	}

	if !opts.DryRun {
		if err := e.ensureDropSlotDirs(ctx, st, user); err != nil {
			return stackApplyResult{}, err
		}
	}

	var managed []state.ManagedFile
	unitsChanged, err := e.applyUnits(ctx, st, user, quadletDir, updateMode, renderData, opts.DryRun, &managed, report)
	if err != nil {
		return stackApplyResult{}, err
	}
	needRestart := unitsChanged

	tmplRestart, needReload, err := e.applyTemplates(ctx, st, user, renderData, opts.DryRun, &managed, report)
	if err != nil {
		return stackApplyResult{}, err
	}
	if tmplRestart {
		needRestart = true
	}

	systemUnitsChanged := false

	nftServiceName := fmt.Sprintf("podctl-nft-%s.service", st.Name)
	nftRulePath := filepath.Join(nftDir, fmt.Sprintf("podctl-%s.nft", st.Name))
	nftSysChanged, nftChanged, err := e.applyNftUnits(ctx, st, sysSystemdDir, nftServiceName, nftRulePath, opts.DryRun, &managed, report)
	if err != nil {
		return stackApplyResult{}, err
	}
	if nftSysChanged {
		systemUnitsChanged = true
	}

	udevChanged, udevSubsystems, err := e.applyUdevRules(ctx, st, user, udevDir, renderData.HostVars, opts.DryRun, &managed, report)
	if err != nil {
		return stackApplyResult{}, err
	}
	if udevChanged {
		needRestart = true
	}

	if err := e.applyBackupDropIn(ctx, st, user, resticConfDir, opts.ResticConfigPath, opts.BackupBaseDir, opts.DryRun, &managed, report); err != nil {
		return stackApplyResult{}, err
	}

	mutStart := len(tracker.mutations)
	dropsMutated, err := e.applyDrops(ctx, allStacks, st, resolvedUsers, renderData, opts.DryRun, tracker, &managed, report)
	if err != nil {
		return stackApplyResult{}, err
	}

	if !opts.DryRun {
		disabledSys, err := e.disableObsoleteUnits(ctx, st, prevState, user, systemdDir, sysSystemdDir, updateMode, nftServiceName)
		if err != nil {
			return stackApplyResult{}, err
		}
		if disabledSys {
			systemUnitsChanged = true
		}
	}

	orphanDrops, orphanSys, orphanUnits, err := e.pruneOrphans(ctx, allStacks, st, prevState, user, managed, opts.DryRun, tracker, report)
	if err != nil {
		return stackApplyResult{}, err
	}
	if orphanSys {
		systemUnitsChanged = true
	}
	if orphanUnits {
		unitsChanged = true
		needRestart = true
	}

	if opts.DryRun {
		return stackApplyResult{}, nil
	}

	if udevChanged {
		if err := e.reloadUdevRules(ctx, udevSubsystems); err != nil {
			return stackApplyResult{}, err
		}
	}

	if err := e.reloadAndStartStack(ctx, st, prevState, user, updateMode, systemUnitsChanged, nftServiceName, nftRulePath, nftChanged, needRestart || unitsChanged, needReload, opts.NoStart); err != nil {
		return stackApplyResult{}, err
	}

	var prevPending []state.PendingDropReload
	if prevState != nil {
		prevPending = prevState.PendingDropReloads
	}

	var nextPending []state.PendingDropReload
	if opts.NoStart {
		nextPending = mergePendingDropReloads(prevPending, tracker.mutations[mutStart:])
	} else {
		for _, p := range prevPending {
			targetStack, ok := allStacks[p.TargetStack]
			if !ok {
				continue
			}
			if _, ok := targetStack.DropSlots[p.Slot]; !ok {
				continue
			}
			tracker.enqueuePending(receiverSlotKey{stack: p.TargetStack, slot: p.Slot})
		}
	}

	finalState := state.StackState{
		Stack:              st.Name,
		User:               user.Name,
		UID:                user.UID,
		GID:                user.GID,
		Home:               user.Home,
		Rootful:            st.Rootful,
		UpdateMode:         updateMode,
		StartUnits:         st.EffectiveStartUnits(),
		Files:              managed,
		PendingDropReloads: nextPending,
	}

	hasDropDelta := dropsMutated || orphanDrops
	hasPendingReloads := len(prevPending) > 0
	if hasDropDelta || (!opts.NoStart && hasPendingReloads) {
		// Save committed non-drop files with previous drop entries until receiver validation succeeds.
		interimState := buildInterimState(finalState, prevState)
		if err := e.StateStore.Save(interimState); err != nil {
			return stackApplyResult{}, err
		}
		return stackApplyResult{finalState: finalState, deferStateSave: true}, nil
	}

	if err := e.StateStore.Save(finalState); err != nil {
		return stackApplyResult{}, err
	}
	return stackApplyResult{finalState: finalState, deferStateSave: false}, nil
}

func mergePendingDropReloads(existing []state.PendingDropReload, mutations []dropMutation) []state.PendingDropReload {
	seen := make(map[receiverSlotKey]struct{}, len(existing)+len(mutations))
	for _, p := range existing {
		if p.TargetStack != "" && p.Slot != "" {
			seen[receiverSlotKey{stack: p.TargetStack, slot: p.Slot}] = struct{}{}
		}
	}
	for _, m := range mutations {
		if m.key.stack != "" && m.key.slot != "" {
			seen[m.key] = struct{}{}
		}
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]state.PendingDropReload, 0, len(seen))
	for k := range seen {
		out = append(out, state.PendingDropReload{
			TargetStack: k.stack,
			Slot:        k.slot,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].TargetStack != out[j].TargetStack {
			return out[i].TargetStack < out[j].TargetStack
		}
		return out[i].Slot < out[j].Slot
	})
	return out
}

func buildInterimState(finalState state.StackState, prevState *state.StackState) state.StackState {
	files := make([]state.ManagedFile, 0, len(finalState.Files))
	for _, f := range finalState.Files {
		if f.TargetStack == "" {
			files = append(files, f)
		}
	}
	var pendingReloads []state.PendingDropReload
	if prevState != nil {
		for _, f := range prevState.Files {
			if f.TargetStack != "" {
				files = append(files, f)
			}
		}
		pendingReloads = append(pendingReloads, prevState.PendingDropReloads...)
	}
	interim := finalState
	interim.Files = files
	interim.PendingDropReloads = pendingReloads
	return interim
}

func (e *Engine) ensureHostVars(
	ctx context.Context,
	st *config.Stack,
	hostVars *config.HostVars,
	opts Options,
) (map[string]string, error) {
	stackHostVars := make(map[string]string, len(st.HostVars))
	dirty := false
	for _, hvSpec := range st.HostVars {
		val, ok := hostVars.Get(st.Name, hvSpec.Name)
		if !ok {
			if opts.DryRun {
				val = "<missing:" + hvSpec.Name + ">"
			} else {
				prompted, promptErr := e.promptValidated(ctx, hvSpec.Name, hvSpec.Prompt, hvSpec.Sensitive, hvSpec.Pattern)
				if promptErr != nil {
					return nil, promptErr
				}
				hostVars.Set(st.Name, hvSpec.Name, prompted)
				dirty = true
				val = prompted
			}
		} else if err := validateHostVarValue(st.Name, hvSpec, val, opts.VarsPath); err != nil {
			return nil, err
		}
		stackHostVars[hvSpec.Name] = val
	}
	if dirty && !opts.DryRun {
		if err := config.SaveHostVars(opts.VarsPath, *hostVars); err != nil {
			return nil, err
		}
	}
	return stackHostVars, nil
}

func validateHostVarValue(stackName string, hvSpec config.HostVarSpec, val, varsPath string) error {
	source := varsPath
	if source == "" {
		source = config.DefaultVarsPath
	}
	if val == "" {
		return fmt.Errorf("host variable %s for stack %s in %s is empty", hvSpec.Name, stackName, source)
	}
	if hvSpec.Pattern != "" {
		re, err := regexp.Compile(hvSpec.Pattern)
		if err != nil {
			return fmt.Errorf("invalid validation pattern for %s: %w", hvSpec.Name, err)
		}
		if !re.MatchString(val) {
			return fmt.Errorf("host variable %s for stack %s in %s does not match pattern %q", hvSpec.Name, stackName, source, hvSpec.Pattern)
		}
	}
	return nil
}

func (e *Engine) ensureDropSlotDirs(ctx context.Context, st *config.Stack, user execx.TargetUser) error {
	slotNames := make([]string, 0, len(st.DropSlots))
	for slotName := range st.DropSlots {
		slotNames = append(slotNames, slotName)
	}
	sort.Strings(slotNames)
	for _, slotName := range slotNames {
		slotDir := filepath.Join(user.Home, st.DropSlots[slotName].Dir)
		if err := fsutil.ValidateNoSymlinkAncestors(slotDir); err != nil {
			return fmt.Errorf("drop slot %s/%s dir: %w", st.Name, slotName, err)
		}
		if user.UID == 0 {
			if err := os.MkdirAll(slotDir, 0o755); err != nil {
				return fmt.Errorf("create drop slot dir %s: %w", slotDir, err)
			}
		} else if _, err := e.Runner.RunAsUser(ctx, user, execx.RunOptions{}, "mkdir", "-p", "--", slotDir); err != nil {
			return fmt.Errorf("create drop slot dir %s as %s: %w", slotDir, user.Name, err)
		}
	}
	return nil
}

func (e *Engine) applyUnits(
	ctx context.Context,
	st *config.Stack,
	user execx.TargetUser,
	quadletDir, updateMode string,
	renderData templatex.RenderData,
	dryRun bool,
	managed *[]state.ManagedFile,
	report *Report,
) (bool, error) {
	unitsChanged := false
	for _, unitName := range st.Units {
		srcBytes, err := os.ReadFile(filepath.Join(st.Dir, unitName))
		if err != nil {
			return false, fmt.Errorf("read unit %s/%s: %w", st.Name, unitName, err)
		}
		content := srcBytes
		installedName := unitName
		if strings.HasSuffix(unitName, ".tmpl") {
			installedName = strings.TrimSuffix(unitName, ".tmpl")
			content, err = templatex.Render(unitName, srcBytes, renderData)
			if err != nil {
				return false, fmt.Errorf("render unit %s/%s: %w", st.Name, unitName, err)
			}
		}
		if updateMode == "podman" && strings.HasSuffix(installedName, ".container") {
			content, err = templatex.InjectPodmanAutoUpdate(content)
			if err != nil {
				return false, fmt.Errorf("inject AutoUpdate=registry into %s/%s: %w", st.Name, installedName, err)
			}
		}
		dst := filepath.Join(quadletDir, installedName)
		action, err := e.applyFile(ctx, user, dst, content, 0o644, dryRun)
		if err != nil {
			return false, err
		}
		report.Changes = append(report.Changes, FileChange{Stack: st.Name, Path: dst, Action: action})
		if action == "add" || action == "update" {
			unitsChanged = true
		}
		*managed = append(*managed, state.ManagedFile{
			Path:      dst,
			OwnerUser: user.Name,
			OwnerUID:  user.UID,
			OwnerGID:  user.GID,
			OwnerHome: user.Home,
			SHA256:    fsutil.SHA256Hex(content),
		})
	}
	return unitsChanged, nil
}

func (e *Engine) applyTemplates(
	ctx context.Context,
	st *config.Stack,
	user execx.TargetUser,
	renderData templatex.RenderData,
	dryRun bool,
	managed *[]state.ManagedFile,
	report *Report,
) (bool, bool, error) {
	needRestart := false
	needReload := false
	for _, tmplSpec := range st.Templates {
		srcBytes, err := os.ReadFile(filepath.Join(st.Dir, tmplSpec.Src))
		if err != nil {
			return false, false, fmt.Errorf("read template %s/%s: %w", st.Name, tmplSpec.Src, err)
		}
		rendered := srcBytes
		if tmplSpec.ShouldRender() {
			var renderErr error
			rendered, renderErr = templatex.Render(tmplSpec.Src, srcBytes, renderData)
			if renderErr != nil {
				return false, false, fmt.Errorf("render template %s/%s: %w", st.Name, tmplSpec.Src, renderErr)
			}
		}
		perm, err := config.ParseFileMode(tmplSpec.Mode, 0o644)
		if err != nil {
			return false, false, err
		}
		dst := filepath.Join(user.Home, tmplSpec.Dest)
		action, err := e.applyFile(ctx, user, dst, rendered, perm, dryRun)
		if err != nil {
			return false, false, err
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
		*managed = append(*managed, state.ManagedFile{
			Path:      dst,
			OwnerUser: user.Name,
			OwnerUID:  user.UID,
			OwnerGID:  user.GID,
			OwnerHome: user.Home,
			SHA256:    fsutil.SHA256Hex(rendered),
		})
	}
	return needRestart, needReload, nil
}

func (e *Engine) anyDelayedStackNeedsTimer(allStacks map[string]*config.Stack, appliedModes map[string]string) (bool, error) {
	for name, mode := range appliedModes {
		if mode != "delayed" {
			continue
		}
		if st, ok := allStacks[name]; ok && st.Update.HasUpdateTargets() {
			return true, nil
		}
	}
	installed, err := e.StateStore.ListAll()
	if err != nil {
		return false, err
	}
	for _, stState := range installed {
		if _, overridden := appliedModes[stState.Stack]; overridden {
			continue
		}
		if stState.UpdateMode != "delayed" {
			continue
		}
		if st, ok := allStacks[stState.Stack]; !ok || st.Update.HasUpdateTargets() {
			return true, nil
		}
	}
	return false, nil
}

func (e *Engine) reconcileGlobalUpdateTimer(
	ctx context.Context,
	allStacks map[string]*config.Stack,
	appliedModes map[string]string,
	opts Options,
	sysSystemdDir string,
	report *Report,
) error {
	needTimer, err := e.anyDelayedStackNeedsTimer(allStacks, appliedModes)
	if err != nil {
		return err
	}
	if !needTimer {
		if opts.DryRun {
			return nil
		}
		return e.removeGlobalUpdateTimer(ctx, sysSystemdDir)
	}

	binPath := opts.BinPath
	if binPath == "" {
		binPath = config.DefaultBinPath
	}
	svcContent, err := renderUpdateService(binPath)
	if err != nil {
		return err
	}
	tmrContent := renderUpdateTimer()
	svcDst := filepath.Join(sysSystemdDir, globalUpdateService)
	tmrDst := filepath.Join(sysSystemdDir, globalUpdateTimer)

	svcAction, err := e.applyFile(ctx, rootTargetUser, svcDst, svcContent, 0o644, opts.DryRun)
	if err != nil {
		return err
	}
	tmrAction, err := e.applyFile(ctx, rootTargetUser, tmrDst, tmrContent, 0o644, opts.DryRun)
	if err != nil {
		return err
	}
	report.Changes = append(report.Changes,
		FileChange{Stack: "podctl", Path: svcDst, Action: svcAction},
		FileChange{Stack: "podctl", Path: tmrDst, Action: tmrAction},
	)
	if opts.DryRun {
		return nil
	}
	if svcAction == "add" || svcAction == "update" || tmrAction == "add" || tmrAction == "update" {
		if _, err := e.Runner.RunAsUser(ctx, rootTargetUser, execx.RunOptions{}, "systemctl", "daemon-reload"); err != nil {
			return fmt.Errorf("system daemon-reload: %w", err)
		}
	}
	return e.enableTimer(ctx, rootTargetUser, globalUpdateTimer, opts.NoStart)
}

func (e *Engine) removeGlobalUpdateTimer(ctx context.Context, sysSystemdDir string) error {
	disabled, err := e.disableTimerIfPresent(ctx, rootTargetUser, sysSystemdDir, globalUpdateTimer)
	if err != nil {
		return err
	}
	removed := false
	for _, name := range []string{globalUpdateService, globalUpdateTimer} {
		dst := filepath.Join(sysSystemdDir, name)
		if _, statErr := os.Lstat(dst); statErr == nil {
			if err := fsutil.RemoveFileAsUser(ctx, e.Runner, rootTargetUser, dst); err != nil {
				return fmt.Errorf("remove %s: %w", dst, err)
			}
			removed = true
		}
	}
	if disabled || removed {
		if _, err := e.Runner.RunAsUser(ctx, rootTargetUser, execx.RunOptions{}, "systemctl", "daemon-reload"); err != nil {
			return fmt.Errorf("system daemon-reload: %w", err)
		}
	}
	return nil
}

func (e *Engine) applyNftUnits(
	ctx context.Context,
	st *config.Stack,
	sysSystemdDir, nftServiceName, nftRulePath string,
	dryRun bool,
	managed *[]state.ManagedFile,
	report *Report,
) (bool, bool, error) {
	if len(st.PortRedirects) == 0 {
		return false, false, nil
	}
	nftBin := "/usr/sbin/nft"
	if foundBin, lookErr := e.Runner.LookPath("nft"); lookErr == nil && foundBin != "" {
		nftBin = foundBin
	}
	nftContent := renderNftRuleset(st.Name, st.PortRedirects)
	nftSvcContent, err := renderNftService(st.Name, nftBin, nftRulePath)
	if err != nil {
		return false, false, err
	}
	nftServicePath := filepath.Join(sysSystemdDir, nftServiceName)

	nftAction, err := e.applyFile(ctx, rootTargetUser, nftRulePath, nftContent, 0o644, dryRun)
	if err != nil {
		return false, false, err
	}
	nftSvcAction, err := e.applyFile(ctx, rootTargetUser, nftServicePath, nftSvcContent, 0o644, dryRun)
	if err != nil {
		return false, false, err
	}
	report.Changes = append(report.Changes,
		FileChange{Stack: st.Name, Path: nftRulePath, Action: nftAction},
		FileChange{Stack: st.Name, Path: nftServicePath, Action: nftSvcAction},
	)
	*managed = append(*managed,
		state.ManagedFile{
			Path: nftRulePath, OwnerUser: rootTargetUser.Name, OwnerUID: rootTargetUser.UID, OwnerGID: rootTargetUser.GID, OwnerHome: rootTargetUser.Home,
			SHA256: fsutil.SHA256Hex(nftContent),
		},
		state.ManagedFile{
			Path: nftServicePath, OwnerUser: rootTargetUser.Name, OwnerUID: rootTargetUser.UID, OwnerGID: rootTargetUser.GID, OwnerHome: rootTargetUser.Home,
			SHA256: fsutil.SHA256Hex(nftSvcContent),
		},
	)
	changed := nftAction == "add" || nftAction == "update" || nftSvcAction == "add" || nftSvcAction == "update"
	return changed, changed, nil
}

func (e *Engine) applyDrops(
	ctx context.Context,
	allStacks map[string]*config.Stack,
	st *config.Stack,
	resolvedUsers map[string]execx.TargetUser,
	renderData templatex.RenderData,
	dryRun bool,
	tracker *dropTracker,
	managed *[]state.ManagedFile,
	report *Report,
) (bool, error) {
	mutated := false
	for _, drop := range st.Drops {
		targetStack := allStacks[drop.TargetStack]
		targetUser := resolvedUsers[drop.TargetStack]
		slot := targetStack.DropSlots[drop.Slot]

		srcBytes, err := os.ReadFile(filepath.Join(st.Dir, drop.Src))
		if err != nil {
			return mutated, fmt.Errorf("read drop %s/%s: %w", st.Name, drop.Src, err)
		}
		rendered := srcBytes
		if drop.ShouldRender(slot) {
			var renderErr error
			rendered, renderErr = templatex.Render(drop.Src, srcBytes, renderData)
			if renderErr != nil {
				return mutated, fmt.Errorf("render drop %s/%s: %w", st.Name, drop.Src, renderErr)
			}
		}
		perm, err := config.ParseFileMode(slot.FileMode, 0o644)
		if err != nil {
			return mutated, err
		}
		dst := filepath.Join(targetUser.Home, slot.Dir, drop.Filename)

		var backup backupEntry
		if !dryRun {
			backup, err = captureBackup(dst, perm, targetUser)
			if err != nil {
				return mutated, err
			}
		}

		action, err := e.applyFile(ctx, targetUser, dst, rendered, perm, dryRun)
		if err != nil {
			return mutated, err
		}
		report.Changes = append(report.Changes, FileChange{
			Stack: st.Name, TargetStack: drop.TargetStack, Path: dst, Action: action,
		})
		if action == "add" || action == "update" {
			mutated = true
			if !dryRun {
				tracker.record(receiverSlotKey{stack: drop.TargetStack, slot: drop.Slot}, backup)
			}
		}
		*managed = append(*managed, state.ManagedFile{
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
	return mutated, nil
}

func (e *Engine) disableObsoleteUnits(
	ctx context.Context,
	st *config.Stack,
	prevState *state.StackState,
	user execx.TargetUser,
	userSystemdDir, sysSystemdDir, updateMode, nftServiceName string,
) (bool, error) {
	if prevState != nil {
		currentStart := make(map[string]struct{}, len(st.EffectiveStartUnits()))
		for _, u := range st.EffectiveStartUnits() {
			currentStart[u] = struct{}{}
		}
		for _, oldUnit := range prevState.StartUnits {
			if _, stillPresent := currentStart[oldUnit]; stillPresent {
				continue
			}
			e.logf("[INFO] Stopping obsolete unit %s/%s\n", st.Name, oldUnit)
			// Ignore stop errors when the obsolete unit is already inactive or absent.
			_, _ = e.Runner.RunAsUser(ctx, user, execx.RunOptions{}, "systemctl", execx.SystemctlArgs(user, "stop", oldUnit)...)
		}
	}
	systemUnitsChanged, err := e.disableObsoleteTimers(ctx, st, prevState, user, userSystemdDir, sysSystemdDir, updateMode)
	if err != nil {
		return false, err
	}
	if len(st.PortRedirects) == 0 {
		disabledNft, err := e.disableTimerIfPresent(ctx, rootTargetUser, sysSystemdDir, nftServiceName)
		if err != nil {
			return systemUnitsChanged, err
		}
		if disabledNft {
			systemUnitsChanged = true
		}
	}
	return systemUnitsChanged, nil
}

func (e *Engine) pruneOrphans(
	ctx context.Context,
	allStacks map[string]*config.Stack,
	st *config.Stack,
	prevState *state.StackState,
	user execx.TargetUser,
	managed []state.ManagedFile,
	dryRun bool,
	tracker *dropTracker,
	report *Report,
) (bool, bool, bool, error) {
	orphans := state.OrphanedFiles(prevState, managed)
	dropsMutated := false
	systemUnitsChanged := false
	unitsChanged := false
	for _, orphan := range orphans {
		report.Changes = append(report.Changes, FileChange{
			Stack: st.Name, TargetStack: orphan.TargetStack, Path: orphan.Path, Action: "prune",
		})
		if dryRun {
			continue
		}
		owner := execx.TargetUser{
			Name: orphan.OwnerUser,
			UID:  orphan.OwnerUID,
			GID:  orphan.OwnerGID,
			Home: orphan.OwnerHome,
		}
		var backup backupEntry
		isDrop := orphan.TargetStack != "" && orphan.Slot != ""
		if isDrop {
			fallbackPerm := fs.FileMode(0o644)
			if targetStack, ok := allStacks[orphan.TargetStack]; ok {
				if slot, ok := targetStack.DropSlots[orphan.Slot]; ok {
					if parsed, parseErr := config.ParseFileMode(slot.FileMode, 0o644); parseErr == nil {
						fallbackPerm = parsed
					}
				}
			}
			var err error
			backup, err = captureBackup(orphan.Path, fallbackPerm, owner)
			if err != nil {
				return dropsMutated, systemUnitsChanged, unitsChanged, err
			}
		}
		if err := fsutil.RemoveFileAsUser(ctx, e.Runner, owner, orphan.Path); err != nil {
			return dropsMutated, systemUnitsChanged, unitsChanged, fmt.Errorf("prune orphan %s: %w", orphan.Path, err)
		}
		if isDrop {
			dropsMutated = true
			tracker.record(receiverSlotKey{stack: orphan.TargetStack, slot: orphan.Slot}, backup)
		} else if orphan.OwnerUID == 0 && user.UID != 0 {
			systemUnitsChanged = true
		} else {
			unitsChanged = true
		}
	}
	return dropsMutated, systemUnitsChanged, unitsChanged, nil
}

func (e *Engine) reloadAndStartStack(
	ctx context.Context,
	st *config.Stack,
	prevState *state.StackState,
	user execx.TargetUser,
	updateMode string,
	systemUnitsChanged bool,
	nftServiceName, nftRulePath string,
	nftChanged, restart, reload, noStart bool,
) error {
	if _, err := e.Runner.RunAsUser(ctx, user, execx.RunOptions{}, "systemctl", execx.SystemctlArgs(user, "daemon-reload")...); err != nil {
		return fmt.Errorf("daemon-reload for %s: %w", st.Name, err)
	}
	if systemUnitsChanged && user.UID != 0 {
		if _, err := e.Runner.RunAsUser(ctx, rootTargetUser, execx.RunOptions{}, "systemctl", execx.SystemctlArgs(rootTargetUser, "daemon-reload")...); err != nil {
			return fmt.Errorf("system daemon-reload for %s: %w", st.Name, err)
		}
	}

	for _, unit := range st.EffectiveStartUnits() {
		if _, err := e.Runner.RunAsUser(ctx, user, execx.RunOptions{}, "systemctl", execx.SystemctlArgs(user, "cat", unit)...); err != nil {
			return fmt.Errorf("quadlet did not generate %s for stack %s: %w", unit, st.Name, err)
		}
	}

	if err := e.reconcileTimers(ctx, st, user, updateMode, noStart); err != nil {
		return err
	}

	if len(st.PortRedirects) > 0 {
		if err := e.enableTimer(ctx, rootTargetUser, nftServiceName, noStart); err != nil {
			return err
		}
		if !noStart && nftChanged {
			if _, err := e.Runner.RunAsUser(ctx, rootTargetUser, execx.RunOptions{}, "systemctl", execx.SystemctlArgs(rootTargetUser, "restart", nftServiceName)...); err != nil {
				return fmt.Errorf("apply nftables redirects for %s: %w", st.Name, err)
			}
		}
	} else if prevHasPath(prevState, nftRulePath) {
		// Ignore removal errors when the nftables table is already absent in the kernel.
		_, _ = e.Runner.Run(ctx, execx.RunOptions{}, "nft", "delete", "table", "inet", nftTableName(st.Name))
	}

	if !noStart {
		if err := e.reconcileServices(ctx, st, user, restart, reload); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) validateAndReloadReceivers(
	ctx context.Context,
	allStacks map[string]*config.Stack,
	resolvedUsers map[string]execx.TargetUser,
	tracker *dropTracker,
	noStart bool,
) error {
	keys := make([]receiverSlotKey, 0, len(tracker.dirtySlots))
	for k := range tracker.dirtySlots {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].stack != keys[j].stack {
			return keys[i].stack < keys[j].stack
		}
		return keys[i].slot < keys[j].slot
	})

	targets := make([]dirtyReceiverTarget, 0, len(keys))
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
				return fmt.Errorf("lookup drop receiver user %s for %s: %w", targetStack.User, key.stack, lookupErr)
			}
			if !found {
				e.logf("[WARN] Drop receiver user %s for %s does not exist. Skipping validation.\n", targetStack.User, key.stack)
				continue
			}
			if err := validateLookedUpUser(targetStack, lookedUp); err != nil {
				return err
			}
			targetUser = lookedUp
			resolvedUsers[key.stack] = targetUser
		}
		targets = append(targets, dirtyReceiverTarget{key: key, slot: slot, user: targetUser})
	}

	if noStart {
		for _, t := range targets {
			if len(t.slot.ValidateCmd) > 0 || len(t.slot.ReloadCmd) > 0 {
				e.logf("[WARN] Skipping drop validation and reload for %s slot %s because --no-start is set.\n", t.key.stack, t.key.slot)
			}
		}
		return nil
	}

	// Validate all dirty receiver slots before reloading any receiver.
	for _, t := range targets {
		if len(t.slot.ValidateCmd) == 0 {
			continue
		}
		if _, valErr := e.Runner.RunAsUser(ctx, t.user, execx.RunOptions{}, t.slot.ValidateCmd[0], t.slot.ValidateCmd[1:]...); valErr != nil {
			e.logf("[ERROR] Validation failed for %s slot %s. Reverting drop changes.\n", t.key.stack, t.key.slot)
			return fmt.Errorf("validate drop slot %s/%s: %w", t.key.stack, t.key.slot, valErr)
		}
	}

	for _, t := range targets {
		if len(t.slot.ReloadCmd) == 0 {
			continue
		}
		if _, relErr := e.Runner.RunAsUser(ctx, t.user, execx.RunOptions{}, t.slot.ReloadCmd[0], t.slot.ReloadCmd[1:]...); relErr != nil {
			e.logf("[ERROR] Reload failed for %s slot %s. Reverting drop changes.\n", t.key.stack, t.key.slot)
			return fmt.Errorf("reload %s after drop slot %s update: %w", t.key.stack, t.key.slot, relErr)
		}
		tracker.reloadedTargets = append(tracker.reloadedTargets, t)
	}
	return nil
}

func (e *Engine) revertDrops(ctx context.Context, tracker *dropTracker) {
	rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rollbackTimeout)
	defer cancel()
	for i := len(tracker.mutations) - 1; i >= 0; i-- {
		b := tracker.mutations[i].backup
		if b.existed {
			if _, rbErr := fsutil.WriteFileAsUser(rbCtx, e.Runner, b.owner, b.path, b.content, b.perm); rbErr != nil {
				e.logf("[ERROR] Revert restore failed for %s: %v\n", b.path, rbErr)
			}
		} else if rbErr := fsutil.RemoveFileAsUser(rbCtx, e.Runner, b.owner, b.path); rbErr != nil {
			e.logf("[ERROR] Revert removal failed for %s: %v\n", b.path, rbErr)
		}
	}
	for _, t := range tracker.reloadedTargets {
		if len(t.slot.ReloadCmd) == 0 {
			continue
		}
		if _, relErr := e.Runner.RunAsUser(rbCtx, t.user, execx.RunOptions{}, t.slot.ReloadCmd[0], t.slot.ReloadCmd[1:]...); relErr != nil {
			e.logf("[ERROR] Revert reload failed for %s slot %s: %v\n", t.key.stack, t.key.slot, relErr)
		}
	}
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
	removedUdevRule := false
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
			if strings.HasSuffix(f.Path, ".rules") {
				removedUdevRule = true
			} else {
				removedSystemUnit = true
			}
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
	if removedUdevRule {
		// Ignore udevadm failure during removal because the udev rule file is already removed.
		_, _ = e.Runner.Run(ctx, execx.RunOptions{}, "udevadm", "control", "--reload-rules")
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

	var reloadErrs []error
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
		if lookupErr != nil {
			return fmt.Errorf("lookup drop receiver user %s for %s: %w", targetStack.User, key.stack, lookupErr)
		}
		if !found {
			continue
		}
		if err := validateLookedUpUser(targetStack, targetUser); err != nil {
			return err
		}
		if _, err := e.Runner.RunAsUser(ctx, targetUser, execx.RunOptions{}, slot.ReloadCmd[0], slot.ReloadCmd[1:]...); err != nil {
			reloadErrs = append(reloadErrs, fmt.Errorf("reload %s after removing %s drops: %w", key.stack, stackName, err))
		}
	}
	if len(reloadErrs) > 0 {
		reloadErr := errors.Join(reloadErrs...)
		if delErr := e.StateStore.Delete(stackName); delErr != nil {
			return fmt.Errorf("removed stack %s files, but state delete and receiver reload failed: %w", stackName, errors.Join(reloadErr, delErr))
		}
		return fmt.Errorf("removed stack %s state, but drop receiver reload failed: %w", stackName, reloadErr)
	}

	if purgeUser && !prevState.Rootful && user.UID != 0 {
		// Ignore stop errors if the user systemd manager is already inactive.
		_, _ = e.Runner.Run(ctx, execx.RunOptions{}, "systemctl", "stop", fmt.Sprintf("user@%d.service", user.UID))
		// Ignore disable-linger errors if lingering is already disabled.
		_, _ = e.Runner.Run(ctx, execx.RunOptions{}, "loginctl", "disable-linger", "--", user.Name)
		if _, err := e.Runner.Run(ctx, execx.RunOptions{}, "userdel", "--remove", "--", user.Name); err != nil {
			return fmt.Errorf("remove user %s: %w", user.Name, err)
		}
	}

	if err := e.StateStore.Delete(stackName); err != nil {
		return err
	}

	needTimer, err := e.anyDelayedStackNeedsTimer(allStacks, nil)
	if err != nil {
		return err
	}
	if !needTimer {
		if err := e.removeGlobalUpdateTimer(ctx, resolveSystemdDir(e.SystemdDir)); err != nil {
			return err
		}
	}

	return nil
}

func (e *Engine) ensureSecrets(ctx context.Context, st *config.Stack, user execx.TargetUser) error {
	for _, sec := range st.Secrets {
		if err := ctx.Err(); err != nil {
			return err
		}
		res, inspectErr := e.Runner.RunAsUser(ctx, user, execx.RunOptions{}, "podman", "secret", "inspect", "--", sec.Name)
		if inspectErr == nil {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if !isSecretNotFound(res) {
			return fmt.Errorf("inspect secret %s for %s: %w", sec.Name, st.Name, inspectErr)
		}
		val, err := e.promptValidated(ctx, sec.Name, sec.Prompt, sec.Sensitive, sec.Pattern)
		if err != nil {
			return err
		}
		// Stream secret bytes over stdin so values never appear in process arguments.
		_, err = e.Runner.RunAsUser(ctx, user, execx.RunOptions{
			Stdin: strings.NewReader(val),
		}, "podman", "secret", "create", "--", sec.Name, "-")
		if err != nil {
			return fmt.Errorf("create secret %s for %s: %w", sec.Name, st.Name, err)
		}
		e.logf("[INFO] Created secret %s for %s\n", sec.Name, st.Name)
	}
	return nil
}

func isSecretNotFound(res execx.Result) bool {
	if res.ExitCode != 1 && res.ExitCode != 125 {
		return false
	}
	msg := strings.ToLower(res.Stderr + " " + res.Stdout)
	return strings.Contains(msg, "no such secret") || strings.Contains(msg, "not found")
}

func (e *Engine) promptValidated(ctx context.Context, name, label string, sensitive bool, pattern string) (string, error) {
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
		val, err := e.Prompter.Prompt(ctx, promptText, sensitive)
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
	existing, existingMode, exists, err := fsutil.ReadFileNoFollowLimited(dst, maxManagedFileBytes)
	if err != nil {
		return "", fmt.Errorf("read existing file %s: %w", dst, err)
	}
	if exists {
		if bytes.Equal(existing, content) && existingMode == perm.Perm() {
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
	// Disable any legacy per-stack delayed timer left over from earlier installs.
	legacyTimer := fmt.Sprintf("podctl-update-%s.timer", st.Name)
	disabled, err := e.disableTimerIfPresent(ctx, rootTargetUser, sysSystemdDir, legacyTimer)
	if err != nil {
		return false, err
	}
	if disabled {
		systemTimerDisabled = true
	}
	if prevState != nil && prevState.UpdateMode == "podman" && updateMode != "podman" && !st.Rootful && user.UID != 0 {
		if _, err := e.disableTimerIfPresent(ctx, user, userSystemdDir, "podman-auto-update.timer"); err != nil {
			return systemTimerDisabled, err
		}
	}
	return systemTimerDisabled, nil
}

func (e *Engine) reconcileTimers(ctx context.Context, st *config.Stack, user execx.TargetUser, updateMode string, noStart bool) error {
	switch updateMode {
	case "delayed":
		// The host-wide podctl-update.timer runs after all stacks reconcile.
		return nil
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

func resolveNftablesDir(override string) string {
	if override != "" {
		return override
	}
	return "/etc/nftables.d"
}

func userUnitDirs(user execx.TargetUser) (quadletDir string, systemdDir string) {
	if user.UID == 0 {
		return "/etc/containers/systemd", "/etc/systemd/system"
	}
	return filepath.Join(user.Home, ".config", "containers", "systemd"),
		filepath.Join(user.Home, ".config", "systemd", "user")
}

func escapeSystemdExecArg(s string) (string, error) {
	if strings.ContainsAny(s, "\r\n") {
		return "", fmt.Errorf("systemd ExecStart argument must not contain newlines: %q", s)
	}
	replacer := strings.NewReplacer(
		`\`, `\\`,
		`"`, `\"`,
		`%`, `%%`,
		`$`, `$$`,
	)
	return replacer.Replace(s), nil
}

func renderUpdateService(binPath string) ([]byte, error) {
	escapedBin, err := escapeSystemdExecArg(binPath)
	if err != nil {
		return nil, err
	}
	return []byte(fmt.Sprintf(`[Unit]
Description=Delayed image updates for all podctl stacks

[Service]
Type=oneshot
ExecStart="%s" update run
TimeoutStartSec=30min
`, escapedBin)), nil
}

func renderUpdateTimer() []byte {
	return []byte(`[Unit]
Description=Daily delayed image update timer for all podctl stacks

[Timer]
OnCalendar=daily
RandomizedDelaySec=1h
Persistent=true

[Install]
WantedBy=timers.target
`)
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
		fmt.Fprintf(&buf, "        fib daddr type local %s dport %d redirect to :%d\n", r.Protocol, r.FromPort, r.ToPort)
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

func renderNftService(stackName, nftBin, rulePath string) ([]byte, error) {
	escapedBin, err := escapeSystemdExecArg(nftBin)
	if err != nil {
		return nil, err
	}
	escapedRule, err := escapeSystemdExecArg(rulePath)
	if err != nil {
		return nil, err
	}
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
`, stackName, escapedBin, escapedRule, escapedBin, table)), nil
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

func parseSysctlUnprivilegedPortStart(data []byte) (int, bool) {
	for _, rawLine := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		if strings.TrimSpace(key) != unprivPortSysctlKey {
			continue
		}
		parsed, err := strconv.Atoi(strings.TrimSpace(val))
		if err != nil {
			continue
		}
		return parsed, true
	}
	return 0, false
}

func (e *Engine) ensureUnprivilegedPortStart(ctx context.Context, port int, opts Options) error {
	sysctlDir := opts.SysctlDir
	if sysctlDir == "" {
		sysctlDir = "/etc/sysctl.d"
	}
	procPath := opts.UnprivPortProcFs
	if procPath == "" {
		procPath = unprivPortProcPath
	}

	// Default to 1024 when procfs is unreadable or malformed so podctl applies the requested port threshold.
	current := defaultUnprivPort
	if data, err := os.ReadFile(procPath); err == nil {
		if parsed, convErr := strconv.Atoi(strings.TrimSpace(string(data))); convErr == nil {
			current = parsed
		}
	}

	confPath := filepath.Join(sysctlDir, unprivPortSysctlFile)
	// Default to 1024 when the sysctl config is missing, unreadable, or malformed so podctl persists the setting.
	persisted := defaultUnprivPort
	if data, err := os.ReadFile(confPath); err == nil {
		if parsed, ok := parseSysctlUnprivilegedPortStart(data); ok {
			persisted = parsed
		}
	}

	if current <= port && persisted <= port {
		return nil
	}

	if persisted > port {
		confContent := fmt.Sprintf("%s = %d\n", unprivPortSysctlKey, port)
		if _, err := fsutil.WriteFileAtomic(confPath, []byte(confContent), 0o644); err != nil {
			return fmt.Errorf("write sysctl config %s: %w", confPath, err)
		}
	}
	if _, err := e.Runner.Run(ctx, execx.RunOptions{}, "sysctl", "--system"); err != nil {
		return fmt.Errorf("apply sysctl configuration for %s=%d: %w", unprivPortSysctlKey, port, err)
	}
	return nil
}

func (e *Engine) logf(format string, args ...any) {
	if e.Out != nil {
		// Ignore log write errors because progress output is best-effort.
		_, _ = fmt.Fprintf(e.Out, format, args...)
	}
}
