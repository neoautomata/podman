package fleet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/podctl/podctl/internal/config"
	"github.com/podctl/podctl/internal/execx"
)

// ImageRow represents one container image in cross-user image list output.
type ImageRow struct {
	Stack      string `json:"stack"`
	User       string `json:"user"`
	ID         string `json:"id"`
	Repository string `json:"repository"`
	Tag        string `json:"tag"`
	Size       int64  `json:"size"`
	Created    string `json:"created"`
	Dangling   bool   `json:"dangling"`
}

// ImagePruneOptions configures podman image prune across stacks.
type ImagePruneOptions struct {
	All   bool
	Force bool
}

// ImagePruneResult reports pruned images for one managed stack.
type ImagePruneResult struct {
	Stack       string   `json:"stack"`
	User        string   `json:"user"`
	Removed     []string `json:"removed"`
	ErrorDetail string   `json:"error,omitempty"`
}

type podmanImageItem struct {
	ID           string   `json:"Id"`
	Names        []string `json:"Names"`
	RepoTags     []string `json:"RepoTags"`
	Size         int64    `json:"Size"`
	CreatedSince string   `json:"CreatedSince"`
	CreatedAt    string   `json:"CreatedAt"`
	Dangling     bool     `json:"Dangling"`
}

// ImageList aggregates podman images across selected stacks.
func (m *Manager) ImageList(ctx context.Context, allStacks map[string]*config.Stack, filter []string) ([]ImageRow, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	targets, err := m.resolveTargets(ctx, allStacks, filter)
	if err != nil {
		return nil, err
	}

	rows := make([]ImageRow, 0)
	for _, t := range targets {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		res, runErr := m.Runner.RunAsUser(ctx, t.user, execx.RunOptions{}, "podman", "images", "--format", "json")
		if runErr != nil {
			return nil, fmt.Errorf("podman images for stack %s (user %s): %w", t.stack.Name, t.user.Name, runErr)
		}
		trimmed := strings.TrimSpace(res.Stdout)
		if trimmed == "" || trimmed == "[]" || trimmed == "null" {
			continue
		}
		var items []podmanImageItem
		if err := json.Unmarshal([]byte(trimmed), &items); err != nil {
			return nil, fmt.Errorf("parse podman images JSON for %s: %w", t.stack.Name, err)
		}
		for _, item := range items {
			shortID := strings.TrimPrefix(item.ID, "sha256:")
			if len(shortID) > 12 {
				shortID = shortID[:12]
			}
			created := item.CreatedSince
			if created == "" {
				created = item.CreatedAt
			}
			names := item.Names
			if len(names) == 0 {
				names = item.RepoTags
			}
			if len(names) == 0 {
				rows = append(rows, ImageRow{
					Stack:      t.stack.Name,
					User:       t.user.Name,
					ID:         shortID,
					Repository: "<none>",
					Tag:        "<none>",
					Size:       item.Size,
					Created:    created,
					Dangling:   item.Dangling || true,
				})
				continue
			}
			for _, ref := range names {
				repo, tag := splitImageRef(ref)
				rows = append(rows, ImageRow{
					Stack:      t.stack.Name,
					User:       t.user.Name,
					ID:         shortID,
					Repository: repo,
					Tag:        tag,
					Size:       item.Size,
					Created:    created,
					Dangling:   item.Dangling,
				})
			}
		}
	}
	return rows, nil
}

func splitImageRef(ref string) (string, string) {
	if ref == "" || ref == "<none>:<none>" {
		return "<none>", "<none>"
	}
	// Digest references use @sha256:... without a mutable tag.
	if idx := strings.Index(ref, "@"); idx >= 0 {
		return ref[:idx], ref[idx:]
	}
	lastSlash := strings.LastIndex(ref, "/")
	lastColon := strings.LastIndex(ref, ":")
	if lastColon > lastSlash {
		return ref[:lastColon], ref[lastColon+1:]
	}
	return ref, "<none>"
}

// ImageInspect writes Podman JSON metadata for one or more images to stdout.
func (m *Manager) ImageInspect(ctx context.Context, st *config.Stack, images []string, stdout, stderr io.Writer) error {
	if len(images) == 0 {
		return errors.New("image inspect requires at least one image")
	}
	for _, img := range images {
		if err := validateImageRef(img); err != nil {
			return err
		}
	}
	user, err := m.lookupStackUser(ctx, st)
	if err != nil {
		return err
	}
	args := append([]string{"image", "inspect", "--"}, images...)
	_, err = m.Runner.RunAsUser(ctx, user, execx.RunOptions{Stdout: stdout, Stderr: stderr}, "podman", args...)
	if err != nil {
		return fmt.Errorf("inspect images for %s: %w", st.Name, err)
	}
	return nil
}

// ImageRemove deletes one or more images under the stack's user.
func (m *Manager) ImageRemove(ctx context.Context, st *config.Stack, images []string, force bool, stdout, stderr io.Writer) error {
	if len(images) == 0 {
		return errors.New("image rm requires at least one image")
	}
	for _, img := range images {
		if err := validateImageRef(img); err != nil {
			return err
		}
	}
	user, err := m.lookupStackUser(ctx, st)
	if err != nil {
		return err
	}
	args := []string{"image", "rm"}
	if force {
		args = append(args, "--force")
	}
	args = append(args, "--")
	args = append(args, images...)
	_, err = m.Runner.RunAsUser(ctx, user, execx.RunOptions{Stdout: stdout, Stderr: stderr}, "podman", args...)
	if err != nil {
		return fmt.Errorf("remove images for %s: %w", st.Name, err)
	}
	return nil
}

// ImageHistory displays layer history for one image under the stack's user.
func (m *Manager) ImageHistory(ctx context.Context, st *config.Stack, image string, jsonOut bool, stdout, stderr io.Writer) error {
	if err := validateImageRef(image); err != nil {
		return err
	}
	user, err := m.lookupStackUser(ctx, st)
	if err != nil {
		return err
	}
	args := []string{"image", "history"}
	if jsonOut {
		args = append(args, "--format", "json")
	}
	args = append(args, "--", image)
	_, err = m.Runner.RunAsUser(ctx, user, execx.RunOptions{Stdout: stdout, Stderr: stderr}, "podman", args...)
	if err != nil {
		return fmt.Errorf("image history for %s: %w", st.Name, err)
	}
	return nil
}

// ImagePull pulls an image under the stack's user.
func (m *Manager) ImagePull(ctx context.Context, st *config.Stack, image string, stdout, stderr io.Writer) error {
	if err := validateImageRef(image); err != nil {
		return err
	}
	user, err := m.lookupStackUser(ctx, st)
	if err != nil {
		return err
	}
	_, err = m.Runner.RunAsUser(ctx, user, execx.RunOptions{Stdout: stdout, Stderr: stderr}, "podman", "image", "pull", "--", image)
	if err != nil {
		return fmt.Errorf("pull image %s for %s: %w", image, st.Name, err)
	}
	return nil
}

// ImageTag adds a target tag to a source image under the stack's user.
func (m *Manager) ImageTag(ctx context.Context, st *config.Stack, source, target string) error {
	if err := validateImageRef(source); err != nil {
		return err
	}
	if err := validateImageRef(target); err != nil {
		return err
	}
	user, err := m.lookupStackUser(ctx, st)
	if err != nil {
		return err
	}
	_, err = m.Runner.RunAsUser(ctx, user, execx.RunOptions{}, "podman", "image", "tag", "--", source, target)
	if err != nil {
		return fmt.Errorf("tag image %s as %s for %s: %w", source, target, st.Name, err)
	}
	return nil
}

// ImageSave exports an image archive to outputPath without giving the stack user host path access.
func (m *Manager) ImageSave(ctx context.Context, st *config.Stack, image, outputPath string) error {
	if err := validateImageRef(image); err != nil {
		return err
	}
	user, err := m.lookupStackUser(ctx, st)
	if err != nil {
		return err
	}
	if err := m.writeAtomicFromUserCmd(ctx, user, outputPath, "podman", "image", "save", "--", image); err != nil {
		return fmt.Errorf("save image %s for %s: %w", image, st.Name, err)
	}
	return nil
}

// ImageLoad imports an image archive from inputPath by streaming bytes over stdin.
func (m *Manager) ImageLoad(ctx context.Context, st *config.Stack, inputPath string, stdout, stderr io.Writer) error {
	f, absPath, err := openSafeRegularFile(inputPath)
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
	if _, err := m.Runner.RunAsUser(ctx, user, execx.RunOptions{Stdin: f, Stdout: stdout, Stderr: stderr}, "podman", "image", "load"); err != nil {
		return fmt.Errorf("load image from %s for %s: %w", absPath, st.Name, err)
	}
	return nil
}

// ImagePrune runs podman image prune across selected stacks.
func (m *Manager) ImagePrune(ctx context.Context, allStacks map[string]*config.Stack, filter []string, opts ImagePruneOptions) ([]ImagePruneResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	targets, err := m.resolveTargets(ctx, allStacks, filter)
	if err != nil {
		return nil, err
	}

	args := []string{"image", "prune"}
	if opts.All {
		args = append(args, "--all")
	}
	if opts.Force {
		args = append(args, "--force")
	}

	results := make([]ImagePruneResult, 0, len(targets))
	var errs []error
	for _, t := range targets {
		if err := ctx.Err(); err != nil {
			return results, err
		}
		res, runErr := m.Runner.RunAsUser(ctx, t.user, execx.RunOptions{}, "podman", args...)
		item := ImagePruneResult{
			Stack:   t.stack.Name,
			User:    t.user.Name,
			Removed: parsePrunedLines(res.Stdout),
		}
		if runErr != nil {
			wrapped := fmt.Errorf("podman image prune for stack %s (user %s): %w", t.stack.Name, t.user.Name, runErr)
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

func validateImageRef(ref string) error {
	if ref == "" || strings.HasPrefix(ref, "-") || strings.ContainsAny(ref, " \t\r\n\x00") {
		return fmt.Errorf("invalid image reference: %q", ref)
	}
	return nil
}

func parsePrunedLines(stdout string) []string {
	removed := make([]string, 0)
	for _, line := range strings.Split(stdout, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		removed = append(removed, trimmed)
	}
	return removed
}
