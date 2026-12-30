// Package updater performs delayed SemVer container image updates with rollback.
package updater

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/podctl/podctl/internal/config"
	"github.com/podctl/podctl/internal/execx"
	"github.com/podctl/podctl/internal/fsutil"
	"github.com/podctl/podctl/internal/gomod"
	"github.com/podctl/podctl/internal/oci"
	"github.com/podctl/podctl/internal/vcs"
)

const (
	maxStateFileBytes = 64 * 1024
	rollbackTimeout   = 30 * time.Second
	// DefaultPullTimeout bounds each podman pull so one stalled registry cannot block all stacks.
	DefaultPullTimeout = 5 * time.Minute
	// DefaultBuildTimeout bounds each podman build for custom Containerfile updates.
	DefaultBuildTimeout = 15 * time.Minute
	// DefaultCheckInterval skips repeat upstream checks during update run within one hour.
	DefaultCheckInterval = time.Hour
)

// Options controls an update run.
type Options struct {
	MinAgeDays    *int
	DryRun        bool
	Force         bool
	CheckInterval time.Duration
	StateDir      string
	PullTimeout   time.Duration
	BuildTimeout  time.Duration
	HostVars      map[string]string
}

// Result summarizes one image update check or execution.
type Result struct {
	Stack         string `json:"stack"`
	Service       string `json:"service"`
	Repo          string `json:"repo"`
	TargetTag     string `json:"target_tag"`
	Digest        string `json:"digest"`
	Action        string `json:"action"`
	NewerMajorTag string `json:"newer_major_tag,omitempty"`
	ErrorDetail   string `json:"error,omitempty"`
}

// Updater coordinates OCI registry and Go module checks with rootless Podman and systemd restarts.
type Updater struct {
	Runner         execx.Runner
	Selector       oci.Selector
	ModuleSelector gomod.Selector
	Now            func() time.Time
	Out            io.Writer

	cacheMu    sync.Mutex
	imageCache map[imageCacheKey]oci.Candidate
}

type imageCacheKey struct {
	repo       string
	githubRepo string
	tagPattern string
	minAge     time.Duration
}

func (u *Updater) selectImage(ctx context.Context, repo, githubRepo, tagPattern string, minAge time.Duration, now time.Time) (oci.Candidate, error) {
	key := imageCacheKey{
		repo:       repo,
		githubRepo: githubRepo,
		tagPattern: tagPattern,
		minAge:     minAge,
	}
	u.cacheMu.Lock()
	if cand, ok := u.imageCache[key]; ok {
		u.cacheMu.Unlock()
		return cand, nil
	}
	u.cacheMu.Unlock()

	var (
		cand oci.Candidate
		err  error
	)
	if githubRepo != "" {
		if rs, ok := u.Selector.(oci.ReleaseSelector); ok {
			cand, err = rs.SelectEligibleWithGitHubReleases(ctx, repo, githubRepo, tagPattern, minAge, now)
		} else {
			cand, err = u.Selector.SelectEligible(ctx, repo, tagPattern, minAge, now)
		}
	} else {
		cand, err = u.Selector.SelectEligible(ctx, repo, tagPattern, minAge, now)
	}
	if err != nil {
		return oci.Candidate{}, err
	}

	u.cacheMu.Lock()
	if u.imageCache == nil {
		u.imageCache = make(map[imageCacheKey]oci.Candidate)
	}
	u.imageCache[key] = cand
	u.cacheMu.Unlock()
	return cand, nil
}

// New returns an Updater with default clock and Go module proxy client.
func New(runner execx.Runner, selector oci.Selector, out io.Writer) *Updater {
	return &Updater{
		Runner:         runner,
		Selector:       selector,
		ModuleSelector: gomod.NewClient(),
		Now:            time.Now,
		Out:            out,
	}
}

// UpdateStack checks and updates all configured images for one stack.
func (u *Updater) UpdateStack(ctx context.Context, st *config.Stack, user execx.TargetUser, opts Options) ([]Result, error) {
	minAgeDays := st.Update.MinAgeDays
	if opts.MinAgeDays != nil {
		minAgeDays = *opts.MinAgeDays
	}
	if minAgeDays < 0 {
		return nil, fmt.Errorf("min age days must be non-negative: %d", minAgeDays)
	}
	if minAgeDays > config.MaxMinAgeDays {
		return nil, fmt.Errorf("min age days exceeds maximum %d: %d", config.MaxMinAgeDays, minAgeDays)
	}
	pullTimeout := opts.PullTimeout
	if pullTimeout < 0 {
		return nil, fmt.Errorf("pull timeout must be non-negative: %s", pullTimeout)
	}
	if pullTimeout == 0 {
		pullTimeout = DefaultPullTimeout
	}
	buildTimeout := opts.BuildTimeout
	if buildTimeout < 0 {
		return nil, fmt.Errorf("build timeout must be non-negative: %s", buildTimeout)
	}
	if buildTimeout == 0 {
		buildTimeout = DefaultBuildTimeout
	}
	checkInterval := opts.CheckInterval
	if checkInterval < 0 {
		return nil, fmt.Errorf("check interval must be non-negative: %s", checkInterval)
	}
	if checkInterval == 0 {
		checkInterval = DefaultCheckInterval
	}
	minAge := time.Duration(minAgeDays) * 24 * time.Hour
	nowFn := u.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn().UTC()

	stateDir := opts.StateDir
	if stateDir == "" {
		if user.UID == 0 {
			stateDir = "/var/lib/podctl/update-state"
		} else {
			stateDir = filepath.Join(user.Home, ".local", "state", "podctl-update")
		}
	}

	var results []Result
	var errs []error
	updated := false
	allTrackedActive := true
	activeServices := make(map[string]bool)
	for _, img := range st.Update.Images {
		res, restarted, err := u.updateOneImage(ctx, st.Name, user, img, minAge, pullTimeout, checkInterval, now, stateDir, opts.DryRun, opts.Force)
		results = append(results, res)
		if err != nil {
			errs = append(errs, err)
		} else if res.Action == "updated" {
			updated = true
			if restarted {
				activeServices[img.Service] = true
			} else {
				allTrackedActive = false
			}
		}
	}
	for _, build := range st.Update.Builds {
		res, restarted, err := u.updateOneBuild(ctx, st, user, build, minAge, buildTimeout, checkInterval, now, stateDir, opts.HostVars, opts.DryRun, opts.Force)
		results = append(results, res)
		if err != nil {
			errs = append(errs, err)
		} else if res.Action == "updated" {
			updated = true
			if restarted {
				activeServices[build.Service] = true
			} else {
				allTrackedActive = false
			}
		}
	}
	if len(errs) > 0 {
		return results, errors.Join(errs...)
	}
	if updated && !opts.DryRun {
		if allTrackedActive {
			tracked := make([]string, 0, len(st.Update.Images)+len(st.Update.Builds))
			for _, img := range st.Update.Images {
				tracked = append(tracked, img.Service)
			}
			for _, build := range st.Update.Builds {
				tracked = append(tracked, build.Service)
			}
			for _, svc := range tracked {
				if activeServices[svc] {
					continue
				}
				active, activeErr := u.isServiceActive(ctx, user, svc)
				if activeErr != nil {
					return results, activeErr
				}
				if !active {
					allTrackedActive = false
					break
				}
				activeServices[svc] = true
			}
		}
		pruneArgs := []string{"image", "prune", "--force"}
		if allTrackedActive {
			u.logf("[INFO] Pruning unused images for %s\n", st.Name)
			// Use --all only when every tracked service is active so stopped services keep tagged images.
			pruneArgs = []string{"image", "prune", "--all", "--force"}
		} else {
			u.logf("[INFO] Pruning dangling images for %s because a tracked service is inactive\n", st.Name)
		}
		if _, pruneErr := u.Runner.RunAsUser(ctx, user, execx.RunOptions{}, "podman", pruneArgs...); pruneErr != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return results, ctxErr
			}
			u.logf("[WARN] Image prune failed for %s: %v\n", st.Name, pruneErr)
		}
	}
	return results, nil
}

func (u *Updater) isServiceActive(ctx context.Context, user execx.TargetUser, service string) (bool, error) {
	activeArgs := execx.SystemctlArgs(user, "is-active", "--quiet", service)
	if _, err := u.Runner.RunAsUser(ctx, user, execx.RunOptions{}, "systemctl", activeArgs...); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return false, ctxErr
		}
		return false, nil
	}
	return true, nil
}

func (u *Updater) updateOneImage(
	ctx context.Context,
	stackName string,
	user execx.TargetUser,
	img config.UpdateImageSpec,
	minAge time.Duration,
	pullTimeout time.Duration,
	checkInterval time.Duration,
	now time.Time,
	stateDir string,
	dryRun bool,
	force bool,
) (Result, bool, error) {
	res := Result{
		Stack:   stackName,
		Service: img.Service,
		Repo:    img.Repo,
	}

	if img.Service == "" || strings.ContainsAny(img.Service, "/\\") || strings.Contains(img.Service, "..") {
		err := fmt.Errorf("invalid service name: %q", img.Service)
		res.Action = "error"
		res.ErrorDetail = err.Error()
		return res, false, err
	}

	checkFile := filepath.Join(stateDir, img.Service+".checked")
	if !dryRun && !force && checkInterval > 0 {
		if skip, elapsed := u.shouldSkipRecentCheck(checkFile, checkInterval, now); skip && u.localImageExists(ctx, user, img.LocalImage) {
			res.Action = "skipped-recent"
			u.logf("[INFO] Skipping %s/%s (checked %s ago; pass --force to check now)\n", stackName, img.Service, elapsed.Truncate(time.Second))
			return res, false, nil
		}
	}

	cand, err := u.selectImage(ctx, img.Repo, img.GitHubRepo, img.TagPattern, minAge, now)
	if err != nil {
		res.Action = "error"
		res.ErrorDetail = err.Error()
		return res, false, err
	}
	res.TargetTag = cand.Tag
	res.Digest = cand.Digest
	res.NewerMajorTag = cand.NewerMajorTag
	u.warnNewerMajor(stackName, img.Service, img.Repo, cand.NewerMajorTag)

	stateFile := filepath.Join(stateDir, img.Service+".state")
	if u.isAlreadyCurrent(ctx, user, img.LocalImage, cand.Tag, cand.Digest, stateFile) {
		res.Action = "up-to-date"
		if !dryRun {
			u.recordLastCheck(ctx, user, checkFile, now)
		}
		u.logf("[INFO] %s/%s already uses %s:%s\n", stackName, img.Service, img.Repo, cand.Tag)
		return res, false, nil
	}

	if dryRun {
		res.Action = "would-update"
		u.logf("[INFO] Dry run: would update %s/%s to %s:%s (%s)\n", stackName, img.Service, img.Repo, cand.Tag, cand.Digest)
		return res, false, nil
	}

	prevID := ""
	if inspectRes, inspectErr := u.Runner.RunAsUser(ctx, user, execx.RunOptions{},
		"podman", "image", "inspect", "--format", "{{.Id}}", img.LocalImage); inspectErr == nil {
		prevID = execx.TrimOutput(inspectRes.Stdout)
	}

	digestRef := fmt.Sprintf("%s@%s", img.Repo, cand.Digest)
	u.logf("[INFO] Pulling %s:%s (%s) for %s/%s\n", img.Repo, cand.Tag, cand.Digest, stackName, img.Service)
	pullCtx, cancelPull := context.WithTimeout(ctx, pullTimeout)
	_, pullErr := u.Runner.RunAsUser(pullCtx, user, execx.RunOptions{}, "podman", "pull", "--quiet", digestRef)
	cancelPull()
	if pullErr != nil {
		res.Action = "error"
		res.ErrorDetail = pullErr.Error()
		return res, false, fmt.Errorf("pull %s: %w", digestRef, pullErr)
	}

	if _, err := u.Runner.RunAsUser(ctx, user, execx.RunOptions{}, "podman", "tag", digestRef, img.LocalImage); err != nil {
		res.Action = "error"
		res.ErrorDetail = err.Error()
		return res, false, fmt.Errorf("tag %s as %s: %w", digestRef, img.LocalImage, err)
	}

	newIDRes, err := u.Runner.RunAsUser(ctx, user, execx.RunOptions{},
		"podman", "image", "inspect", "--format", "{{.Id}}", img.LocalImage)
	if err != nil {
		rbRes, rbErr := u.rollbackImageTag(ctx, user, img.LocalImage, prevID, res, fmt.Errorf("inspect updated image %s: %w", img.LocalImage, err))
		return rbRes, false, rbErr
	}
	newID := execx.TrimOutput(newIDRes.Stdout)

	restarted, rbRes, rbErr := u.restartServiceOrRollback(ctx, stackName, user, img.Service, img.LocalImage, prevID, res)
	if rbErr != nil {
		return rbRes, false, rbErr
	}

	stateLine := fmt.Sprintf("%s %s %s\n", cand.Tag, cand.Digest, newID)
	if _, err := fsutil.WriteFileAsUser(ctx, u.Runner, user, stateFile, []byte(stateLine), 0o600); err != nil {
		res.Action = "error"
		res.ErrorDetail = err.Error()
		return res, false, fmt.Errorf("write update state %s: %w", stateFile, err)
	}

	res.Action = "updated"
	u.recordLastCheck(ctx, user, checkFile, now)
	u.logf("[INFO] Updated %s/%s to %s:%s\n", stackName, img.Service, img.Repo, cand.Tag)
	return res, restarted, nil
}

func (u *Updater) updateOneBuild(
	ctx context.Context,
	st *config.Stack,
	user execx.TargetUser,
	build config.UpdateBuildSpec,
	minAge time.Duration,
	buildTimeout time.Duration,
	checkInterval time.Duration,
	now time.Time,
	stateDir string,
	hostVars map[string]string,
	dryRun bool,
	force bool,
) (Result, bool, error) {
	stackName := st.Name
	res := Result{
		Stack:   stackName,
		Service: build.Service,
		Repo:    build.LocalImage,
	}

	if build.Service == "" || strings.ContainsAny(build.Service, "/\\") || strings.Contains(build.Service, "..") {
		err := fmt.Errorf("invalid service name: %q", build.Service)
		res.Action = "error"
		res.ErrorDetail = err.Error()
		return res, false, err
	}
	if build.Containerfile == "" || strings.ContainsAny(build.Containerfile, "/\\") || strings.Contains(build.Containerfile, "..") {
		err := fmt.Errorf("invalid containerfile name: %q", build.Containerfile)
		res.Action = "error"
		res.ErrorDetail = err.Error()
		return res, false, err
	}

	checkFile := filepath.Join(stateDir, build.Service+".checked")
	if !dryRun && !force && checkInterval > 0 {
		if skip, elapsed := u.shouldSkipRecentCheck(checkFile, checkInterval, now); skip && u.localImageExists(ctx, user, build.LocalImage) {
			res.Action = "skipped-recent"
			u.logf("[INFO] Skipping %s/%s (checked %s ago; pass --force to check now)\n", stackName, build.Service, elapsed.Truncate(time.Second))
			return res, false, nil
		}
	}

	var buildArgs []string
	var versionParts []string
	var digestParts []string

	if build.BaseImage != nil {
		cand, err := u.selectImage(ctx, build.BaseImage.Repo, "", build.BaseImage.TagPattern, minAge, now)
		if err != nil {
			res.Action = "error"
			res.ErrorDetail = err.Error()
			return res, false, err
		}
		res.NewerMajorTag = cand.NewerMajorTag
		u.warnNewerMajor(stackName, build.Service, build.BaseImage.Repo, cand.NewerMajorTag)
		buildArgs = append(buildArgs, "--build-arg", fmt.Sprintf("%s=%s", build.BaseImage.BuildArg, cand.Tag))
		versionParts = append(versionParts, fmt.Sprintf("%s=%s", build.BaseImage.BuildArg, cand.Tag))
		digestParts = append(digestParts, fmt.Sprintf("base:%s@%s", cand.Tag, cand.Digest))
	}

	modSelector := u.ModuleSelector
	if modSelector == nil {
		modSelector = gomod.NewClient()
	}
	for _, mod := range build.GoModules {
		cand, err := modSelector.SelectEligible(ctx, mod.Module, minAge, now)
		if err != nil {
			res.Action = "error"
			res.ErrorDetail = err.Error()
			return res, false, err
		}
		buildArgs = append(buildArgs, "--build-arg", fmt.Sprintf("%s=%s", mod.BuildArg, cand.Version))
		versionParts = append(versionParts, fmt.Sprintf("%s=%s", mod.BuildArg, cand.Version))
		digestParts = append(digestParts, fmt.Sprintf("%s@%s", mod.Module, cand.Version))
	}

	var sourceContextDir string
	var containerfileBytes []byte
	if build.SourceRepoVar != "" {
		repoPath := strings.TrimSpace(hostVars[build.SourceRepoVar])
		if repoPath == "" {
			err := fmt.Errorf("missing host var %q for source build %s", build.SourceRepoVar, build.LocalImage)
			res.Action = "error"
			res.ErrorDetail = err.Error()
			return res, false, err
		}
		ctxDir, rev, err := resolveSourceRepoContext(ctx, u.Runner, repoPath, build.SourceSubdir, build.SourceBranch, build.SourcePull, dryRun)
		if err != nil {
			res.Action = "error"
			res.ErrorDetail = err.Error()
			return res, false, err
		}
		cfSrc, err := filepath.Abs(filepath.Join(st.Dir, build.Containerfile))
		if err != nil {
			res.Action = "error"
			res.ErrorDetail = err.Error()
			return res, false, fmt.Errorf("resolve containerfile path %s: %w", build.Containerfile, err)
		}
		cfData, _, cfExists, cfErr := fsutil.ReadFileNoFollowLimited(cfSrc, maxContainerfileSize)
		if cfErr != nil {
			res.Action = "error"
			res.ErrorDetail = cfErr.Error()
			return res, false, fmt.Errorf("read containerfile %s: %w", cfSrc, cfErr)
		}
		if !cfExists {
			err := fmt.Errorf("containerfile not found: %s", cfSrc)
			res.Action = "error"
			res.ErrorDetail = err.Error()
			return res, false, err
		}
		sourceContextDir = ctxDir
		containerfileBytes = cfData
		short7 := shortCommitN(rev, 7)
		buildVer := now.UTC().Format("2006.01.02_1504")
		if short7 != "" {
			buildVer += "-" + short7
			buildArgs = append(buildArgs, "--build-arg", "SOURCE_COMMIT="+short7)
		}
		buildArgs = append(buildArgs, "--build-arg", "BUILD_VERSION="+buildVer)
		cleanRepo := filepath.Clean(repoPath)
		for _, sv := range build.SubtreeVersions {
			subVer, subErr := vcs.SubtreeVersion(ctx, u.Runner, cleanRepo, sv.Paths)
			if subErr != nil {
				res.Action = "error"
				res.ErrorDetail = subErr.Error()
				return res, false, fmt.Errorf("resolve subtree version %s: %w", sv.BuildArg, subErr)
			}
			buildArgs = append(buildArgs, "--build-arg", fmt.Sprintf("%s=%s", sv.BuildArg, subVer))
			digestParts = append(digestParts, fmt.Sprintf("sub:%s=%s", sv.BuildArg, subVer))
		}
		versionParts = append(versionParts, "src="+shortCommit(rev))
		digestParts = append(digestParts, fmt.Sprintf("src:%s+cf:%s", rev, fsutil.SHA256Hex(cfData)[:12]))
	}

	targetSummary := strings.Join(versionParts, ",")
	fingerprint := strings.Join(digestParts, ",")
	res.TargetTag = targetSummary
	res.Digest = fingerprint

	stateFile := filepath.Join(stateDir, build.Service+".state")
	if u.isBuildAlreadyCurrent(ctx, user, build.LocalImage, fingerprint, stateFile) {
		res.Action = "up-to-date"
		if !dryRun {
			u.recordLastCheck(ctx, user, checkFile, now)
		}
		u.logf("[INFO] %s/%s already uses %s\n", stackName, build.Service, targetSummary)
		return res, false, nil
	}

	if dryRun {
		res.Action = "would-update"
		u.logf("[INFO] Dry run: would rebuild %s/%s with %s\n", stackName, build.Service, targetSummary)
		return res, false, nil
	}

	prevID := ""
	if inspectRes, inspectErr := u.Runner.RunAsUser(ctx, user, execx.RunOptions{},
		"podman", "image", "inspect", "--format", "{{.Id}}", build.LocalImage); inspectErr == nil {
		prevID = execx.TrimOutput(inspectRes.Stdout)
	}

	var podmanArgs []string
	var runOpts execx.RunOptions
	var pipeErrCh chan error

	pullPolicy := "--pull=missing"
	if build.BaseImage == nil {
		pullPolicy = "--pull=newer"
	}

	secretArgs, cleanupSecrets, err := u.stageBuildSecrets(ctx, user, stateDir, build, hostVars)
	if err != nil {
		res.Action = "error"
		res.ErrorDetail = err.Error()
		return res, false, fmt.Errorf("stage build secrets for %s: %w", build.LocalImage, err)
	}
	defer cleanupSecrets()

	if sourceContextDir != "" {
		podmanArgs = []string{
			"build",
			pullPolicy,
			"--file", tarContainerfileName,
			"--tag", build.LocalImage,
		}
		podmanArgs = append(podmanArgs, buildArgs...)
		podmanArgs = append(podmanArgs, secretArgs...)
		podmanArgs = append(podmanArgs, "-")
	} else {
		quadletDir := "/etc/containers/systemd"
		if user.UID != 0 {
			quadletDir = filepath.Join(user.Home, ".config", "containers", "systemd")
		}
		containerfilePath := filepath.Join(quadletDir, build.Containerfile)
		podmanArgs = []string{
			"build",
			pullPolicy,
			"--file", containerfilePath,
			"--tag", build.LocalImage,
		}
		podmanArgs = append(podmanArgs, buildArgs...)
		podmanArgs = append(podmanArgs, secretArgs...)
		podmanArgs = append(podmanArgs, quadletDir)
	}

	u.logf("[INFO] Building %s (%s) for %s/%s\n", build.LocalImage, targetSummary, stackName, build.Service)
	buildCtx, cancelBuild := context.WithTimeout(ctx, buildTimeout)
	var pipeReader *io.PipeReader
	if sourceContextDir != "" {
		pr, pw := io.Pipe()
		pipeReader = pr
		runOpts.Stdin = pr
		pipeErrCh = make(chan error, 1)
		go func() {
			err := streamBuildContextTar(buildCtx, pw, sourceContextDir, containerfileBytes)
			// CloseWithError signals EOF or the tar streaming failure to podman build stdin.
			_ = pw.CloseWithError(err)
			pipeErrCh <- err
		}()
	}
	_, buildErr := u.Runner.RunAsUser(buildCtx, user, runOpts, "podman", podmanArgs...)
	cancelBuild()
	if pipeReader != nil {
		// Close read end before awaiting the writer goroutine so it unblocks if podman exited early.
		_ = pipeReader.Close()
	}
	if pipeErrCh != nil {
		if tarErr := <-pipeErrCh; tarErr != nil {
			if buildErr == nil {
				buildErr = fmt.Errorf("stream build context: %w", tarErr)
			} else if !errors.Is(tarErr, io.ErrClosedPipe) && !errors.Is(tarErr, context.Canceled) {
				buildErr = fmt.Errorf("stream build context: %w (podman build: %v)", tarErr, buildErr)
			}
		}
	}
	if buildErr != nil {
		res.Action = "error"
		res.ErrorDetail = buildErr.Error()
		return res, false, fmt.Errorf("build %s: %w", build.LocalImage, buildErr)
	}

	newIDRes, err := u.Runner.RunAsUser(ctx, user, execx.RunOptions{},
		"podman", "image", "inspect", "--format", "{{.Id}}", build.LocalImage)
	if err != nil {
		rbRes, rbErr := u.rollbackImageTag(ctx, user, build.LocalImage, prevID, res, fmt.Errorf("inspect updated image %s: %w", build.LocalImage, err))
		return rbRes, false, rbErr
	}
	newID := execx.TrimOutput(newIDRes.Stdout)

	restarted, rbRes, rbErr := u.restartServiceOrRollback(ctx, stackName, user, build.Service, build.LocalImage, prevID, res)
	if rbErr != nil {
		return rbRes, false, rbErr
	}

	stateLine := fmt.Sprintf("build %s %s\n", fingerprint, newID)
	if _, err := fsutil.WriteFileAsUser(ctx, u.Runner, user, stateFile, []byte(stateLine), 0o600); err != nil {
		res.Action = "error"
		res.ErrorDetail = err.Error()
		return res, false, fmt.Errorf("write update state %s: %w", stateFile, err)
	}

	res.Action = "updated"
	u.recordLastCheck(ctx, user, checkFile, now)
	u.logf("[INFO] Rebuilt %s/%s with %s\n", stackName, build.Service, targetSummary)
	return res, restarted, nil
}

func (u *Updater) restartServiceOrRollback(
	ctx context.Context,
	stackName string,
	user execx.TargetUser,
	service string,
	localImage string,
	prevID string,
	res Result,
) (bool, Result, error) {
	activeArgs := execx.SystemctlArgs(user, "is-active", "--quiet", service)
	// RunAsUser returns a value Result with ExitCode populated even when err is non-nil.
	// nosemgrep: trailofbits.go.invalid-usage-of-modified-variable.invalid-usage-of-modified-variable
	activeRes, activeErr := u.Runner.RunAsUser(ctx, user, execx.RunOptions{}, "systemctl", activeArgs...)
	if activeErr != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			rbRes, rbErr := u.rollbackImageTag(ctx, user, localImage, prevID, res, fmt.Errorf("check service %s state: %w", service, ctxErr))
			return false, rbRes, rbErr
		}
		// Exit code 3 means inactive and exit code 4 means unknown or not found on systemd 250+.
		if activeRes.ExitCode != 3 && activeRes.ExitCode != 4 {
			rbRes, rbErr := u.rollbackImageTag(ctx, user, localImage, prevID, res, fmt.Errorf("check service %s state: %w", service, activeErr))
			return false, rbRes, rbErr
		}
		return false, res, nil
	}

	u.logf("[INFO] Restarting %s/%s\n", stackName, service)
	restartArgs := execx.SystemctlArgs(user, "restart", service)
	if _, restartErr := u.Runner.RunAsUser(ctx, user, execx.RunOptions{}, "systemctl", restartArgs...); restartErr != nil {
		u.logf("[ERROR] Restart failed for %s/%s\n", stackName, service)
		wrappedRestart := fmt.Errorf("restart %s after update: %w", service, restartErr)
		if prevID == "" {
			res.Action = "error"
			res.ErrorDetail = restartErr.Error()
			return false, res, wrappedRestart
		}
		u.logf("[WARN] Restoring %s to previous image %s\n", localImage, prevID)
		rbCtx, cancelRB := context.WithTimeout(context.WithoutCancel(ctx), rollbackTimeout)
		defer cancelRB()
		if _, rbTagErr := u.Runner.RunAsUser(rbCtx, user, execx.RunOptions{}, "podman", "tag", prevID, localImage); rbTagErr != nil {
			u.logf("[ERROR] Rollback tag failed for %s: %v\n", localImage, rbTagErr)
			rbErr := fmt.Errorf("rollback tag %s to %s: %w", localImage, prevID, rbTagErr)
			joined := errors.Join(wrappedRestart, rbErr)
			res.Action = "rollback-failed"
			res.ErrorDetail = joined.Error()
			return false, res, joined
		}
		u.logf("[INFO] Restarting %s/%s with previous image\n", stackName, service)
		if _, rbRestartErr := u.Runner.RunAsUser(rbCtx, user, execx.RunOptions{}, "systemctl", restartArgs...); rbRestartErr != nil {
			u.logf("[ERROR] Rollback restart failed for %s/%s: %v\n", stackName, service, rbRestartErr)
			rbErr := fmt.Errorf("rollback restart %s: %w", service, rbRestartErr)
			joined := errors.Join(wrappedRestart, rbErr)
			res.Action = "rollback-failed"
			res.ErrorDetail = joined.Error()
			return false, res, joined
		}
		res.Action = "rolled-back"
		res.ErrorDetail = restartErr.Error()
		return false, res, wrappedRestart
	}
	return true, res, nil
}

func (u *Updater) rollbackImageTag(
	ctx context.Context,
	user execx.TargetUser,
	localImage string,
	prevID string,
	res Result,
	cause error,
) (Result, error) {
	if prevID == "" {
		res.Action = "error"
		res.ErrorDetail = cause.Error()
		return res, cause
	}
	u.logf("[WARN] Restoring %s to previous image %s\n", localImage, prevID)
	rbCtx, cancelRB := context.WithTimeout(context.WithoutCancel(ctx), rollbackTimeout)
	defer cancelRB()
	if _, rbTagErr := u.Runner.RunAsUser(rbCtx, user, execx.RunOptions{}, "podman", "tag", prevID, localImage); rbTagErr != nil {
		u.logf("[ERROR] Rollback tag failed for %s: %v\n", localImage, rbTagErr)
		rbErr := fmt.Errorf("rollback tag %s to %s: %w", localImage, prevID, rbTagErr)
		joined := errors.Join(cause, rbErr)
		res.Action = "rollback-failed"
		res.ErrorDetail = joined.Error()
		return res, joined
	}
	res.Action = "rolled-back"
	res.ErrorDetail = cause.Error()
	return res, cause
}

func (u *Updater) isBuildAlreadyCurrent(ctx context.Context, user execx.TargetUser, localImage, fingerprint, stateFile string) bool {
	idRes, err := u.Runner.RunAsUser(ctx, user, execx.RunOptions{},
		"podman", "image", "inspect", "--format", "{{.Id}}", localImage)
	if err != nil {
		return false
	}
	localID := execx.TrimOutput(idRes.Stdout)
	if localID == "" {
		return false
	}
	data, _, exists, err := fsutil.ReadFileNoFollowLimited(stateFile, maxStateFileBytes)
	if err != nil {
		u.logf("[WARN] Cannot read state file %s: %v\n", stateFile, err)
		return false
	}
	if !exists {
		return false
	}
	return strings.TrimSpace(string(data)) == fmt.Sprintf("build %s %s", fingerprint, localID)
}

func (u *Updater) isAlreadyCurrent(ctx context.Context, user execx.TargetUser, localImage, tag, digest, stateFile string) bool {
	if _, err := u.Runner.RunAsUser(ctx, user, execx.RunOptions{}, "podman", "image", "inspect", localImage); err != nil {
		return false
	}

	digRes, err := u.Runner.RunAsUser(ctx, user, execx.RunOptions{},
		"podman", "image", "inspect", "--format", "{{.Digest}} {{range .RepoDigests}}{{.}} {{end}}", localImage)
	if err == nil && strings.Contains(digRes.Stdout, digest) {
		return true
	}

	idRes, err := u.Runner.RunAsUser(ctx, user, execx.RunOptions{},
		"podman", "image", "inspect", "--format", "{{.Id}}", localImage)
	if err != nil {
		return false
	}
	localID := execx.TrimOutput(idRes.Stdout)
	if localID == "" {
		return false
	}

	data, _, exists, err := fsutil.ReadFileNoFollowLimited(stateFile, maxStateFileBytes)
	if err != nil {
		u.logf("[WARN] Cannot read state file %s: %v\n", stateFile, err)
		return false
	}
	if !exists {
		return false
	}
	return strings.TrimSpace(string(data)) == fmt.Sprintf("%s %s %s", tag, digest, localID)
}

func (u *Updater) warnNewerMajor(stackName, service, repo, newerMajorTag string) {
	if newerMajorTag == "" {
		return
	}
	u.logf("[WARN] Newer major tag %s is available for %s/%s (%s). Update tag_pattern and local_image in stacks/%s/stack.toml. Then run: sudo podctl apply %s && sudo podctl update run %s\n",
		newerMajorTag, stackName, service, repo, stackName, stackName, stackName)
}

func (u *Updater) localImageExists(ctx context.Context, user execx.TargetUser, localImage string) bool {
	_, err := u.Runner.RunAsUser(ctx, user, execx.RunOptions{}, "podman", "image", "inspect", localImage)
	return err == nil
}

func (u *Updater) shouldSkipRecentCheck(checkFile string, interval time.Duration, now time.Time) (bool, time.Duration) {
	data, _, exists, err := fsutil.ReadFileNoFollowLimited(checkFile, maxStateFileBytes)
	if err != nil {
		u.logf("[WARN] Cannot read check timestamp %s: %v\n", checkFile, err)
		return false, 0
	}
	if !exists {
		return false, 0
	}
	lastChecked, err := time.Parse(time.RFC3339, strings.TrimSpace(string(data)))
	if err != nil {
		return false, 0
	}
	elapsed := now.Sub(lastChecked)
	if elapsed >= 0 && elapsed < interval {
		return true, elapsed
	}
	return false, 0
}

func (u *Updater) recordLastCheck(ctx context.Context, user execx.TargetUser, checkFile string, now time.Time) {
	stamp := now.UTC().Format(time.RFC3339) + "\n"
	if _, err := fsutil.WriteFileAsUser(ctx, u.Runner, user, checkFile, []byte(stamp), 0o600); err != nil {
		u.logf("[WARN] Cannot write check timestamp %s: %v\n", checkFile, err)
	}
}

func (u *Updater) logf(format string, args ...any) {
	if u.Out != nil {
		// Ignore log write errors because operational progress output is best-effort.
		_, _ = fmt.Fprintf(u.Out, format, args...)
	}
}
