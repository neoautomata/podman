// Package updater performs delayed SemVer container image updates with rollback.
package updater

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"github.com/podctl/podctl/internal/config"
	"github.com/podctl/podctl/internal/execx"
	"github.com/podctl/podctl/internal/fsutil"
	"github.com/podctl/podctl/internal/oci"
)

const maxStateFileBytes = 64 * 1024

// Options controls an update run.
type Options struct {
	MinAgeDays *int
	DryRun     bool
	StateDir   string
}

// Result summarizes one image update check or execution.
type Result struct {
	Stack       string `json:"stack"`
	Service     string `json:"service"`
	Repo        string `json:"repo"`
	TargetTag   string `json:"target_tag"`
	Digest      string `json:"digest"`
	Action      string `json:"action"`
	ErrorDetail string `json:"error,omitempty"`
}

// Updater coordinates OCI registry checks with rootless Podman and systemd restarts.
type Updater struct {
	Runner   execx.Runner
	Selector oci.Selector
	Now      func() time.Time
	Out      io.Writer
}

// New returns an Updater with default clock.
func New(runner execx.Runner, selector oci.Selector, out io.Writer) *Updater {
	return &Updater{
		Runner:   runner,
		Selector: selector,
		Now:      time.Now,
		Out:      out,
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
	minAge := time.Duration(minAgeDays) * 24 * time.Hour
	now := u.Now().UTC()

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
	for _, img := range st.Update.Images {
		res, err := u.updateOneImage(ctx, st.Name, user, img, minAge, now, stateDir, opts.DryRun)
		results = append(results, res)
		if err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return results, errors.Join(errs...)
	}
	return results, nil
}

func (u *Updater) updateOneImage(
	ctx context.Context,
	stackName string,
	user execx.TargetUser,
	img config.UpdateImageSpec,
	minAge time.Duration,
	now time.Time,
	stateDir string,
	dryRun bool,
) (Result, error) {
	res := Result{
		Stack:   stackName,
		Service: img.Service,
		Repo:    img.Repo,
	}

	if img.Service == "" || strings.ContainsAny(img.Service, "/\\") || strings.Contains(img.Service, "..") {
		err := fmt.Errorf("invalid service name: %q", img.Service)
		res.Action = "error"
		res.ErrorDetail = err.Error()
		return res, err
	}

	cand, err := u.Selector.SelectEligible(ctx, img.Repo, img.TagPattern, minAge, now)
	if err != nil {
		res.Action = "error"
		res.ErrorDetail = err.Error()
		return res, err
	}
	res.TargetTag = cand.Tag
	res.Digest = cand.Digest

	stateFile := filepath.Join(stateDir, img.Service+".state")
	if u.isAlreadyCurrent(ctx, user, img.LocalImage, cand.Tag, cand.Digest, stateFile) {
		res.Action = "up-to-date"
		u.logf("[INFO] %s/%s already uses %s:%s\n", stackName, img.Service, img.Repo, cand.Tag)
		return res, nil
	}

	if dryRun {
		res.Action = "would-update"
		u.logf("[INFO] Dry run: would update %s/%s to %s:%s (%s)\n", stackName, img.Service, img.Repo, cand.Tag, cand.Digest)
		return res, nil
	}

	prevID := ""
	if inspectRes, inspectErr := u.Runner.RunAsUser(ctx, user, execx.RunOptions{},
		"podman", "image", "inspect", "--format", "{{.Id}}", img.LocalImage); inspectErr == nil {
		prevID = execx.TrimOutput(inspectRes.Stdout)
	}

	digestRef := fmt.Sprintf("%s@%s", img.Repo, cand.Digest)
	u.logf("[INFO] Pulling %s:%s (%s) for %s/%s\n", img.Repo, cand.Tag, cand.Digest, stackName, img.Service)
	if _, err := u.Runner.RunAsUser(ctx, user, execx.RunOptions{}, "podman", "pull", "--quiet", digestRef); err != nil {
		res.Action = "error"
		res.ErrorDetail = err.Error()
		return res, fmt.Errorf("pull %s: %w", digestRef, err)
	}

	if _, err := u.Runner.RunAsUser(ctx, user, execx.RunOptions{}, "podman", "tag", digestRef, img.LocalImage); err != nil {
		res.Action = "error"
		res.ErrorDetail = err.Error()
		return res, fmt.Errorf("tag %s as %s: %w", digestRef, img.LocalImage, err)
	}

	newIDRes, err := u.Runner.RunAsUser(ctx, user, execx.RunOptions{},
		"podman", "image", "inspect", "--format", "{{.Id}}", img.LocalImage)
	if err != nil {
		res.Action = "error"
		res.ErrorDetail = err.Error()
		return res, fmt.Errorf("inspect updated image %s: %w", img.LocalImage, err)
	}
	newID := execx.TrimOutput(newIDRes.Stdout)

	activeArgs := execx.SystemctlArgs(user, "is-active", "--quiet", img.Service)
	if _, activeErr := u.Runner.RunAsUser(ctx, user, execx.RunOptions{}, "systemctl", activeArgs...); activeErr == nil {
		u.logf("[INFO] Restarting %s/%s\n", stackName, img.Service)
		restartArgs := execx.SystemctlArgs(user, "restart", img.Service)
		if _, restartErr := u.Runner.RunAsUser(ctx, user, execx.RunOptions{}, "systemctl", restartArgs...); restartErr != nil {
			u.logf("[ERROR] Restart failed for %s/%s\n", stackName, img.Service)
			wrappedRestart := fmt.Errorf("restart %s after update: %w", img.Service, restartErr)
			if prevID == "" {
				res.Action = "error"
				res.ErrorDetail = restartErr.Error()
				return res, wrappedRestart
			}
			u.logf("[WARN] Restoring %s to previous image %s\n", img.LocalImage, prevID)
			if _, rbTagErr := u.Runner.RunAsUser(ctx, user, execx.RunOptions{}, "podman", "tag", prevID, img.LocalImage); rbTagErr != nil {
				u.logf("[ERROR] Rollback tag failed for %s: %v\n", img.LocalImage, rbTagErr)
				rbErr := fmt.Errorf("rollback tag %s to %s: %w", img.LocalImage, prevID, rbTagErr)
				joined := errors.Join(wrappedRestart, rbErr)
				res.Action = "rollback-failed"
				res.ErrorDetail = joined.Error()
				return res, joined
			}
			if _, rbRestartErr := u.Runner.RunAsUser(ctx, user, execx.RunOptions{}, "systemctl", restartArgs...); rbRestartErr != nil {
				u.logf("[ERROR] Rollback restart failed for %s/%s: %v\n", stackName, img.Service, rbRestartErr)
				rbErr := fmt.Errorf("rollback restart %s: %w", img.Service, rbRestartErr)
				joined := errors.Join(wrappedRestart, rbErr)
				res.Action = "rollback-failed"
				res.ErrorDetail = joined.Error()
				return res, joined
			}
			res.Action = "rolled-back"
			res.ErrorDetail = restartErr.Error()
			return res, wrappedRestart
		}
	}

	stateLine := fmt.Sprintf("%s %s %s\n", cand.Tag, cand.Digest, newID)
	if _, err := fsutil.WriteFileAsUser(ctx, u.Runner, user, stateFile, []byte(stateLine), 0o600); err != nil {
		res.Action = "error"
		res.ErrorDetail = err.Error()
		return res, fmt.Errorf("write update state %s: %w", stateFile, err)
	}

	res.Action = "updated"
	u.logf("[INFO] Updated %s/%s to %s:%s\n", stackName, img.Service, img.Repo, cand.Tag)
	return res, nil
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

func (u *Updater) logf(format string, args ...any) {
	if u.Out != nil {
		// Ignore log write errors because operational progress output is best-effort.
		_, _ = fmt.Fprintf(u.Out, format, args...)
	}
}
