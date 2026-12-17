// Package vcs integrates with Git and Jujutsu repositories for sync and self-build.
package vcs

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/podctl/podctl/internal/execx"
	"github.com/podctl/podctl/internal/fsutil"
)

var validBranchRe = regexp.MustCompile(`^[A-Za-z0-9._/@-]+$`)

// Kind identifies the detected version-control system.
type Kind string

const (
	KindJJ   Kind = "jj"
	KindGit  Kind = "git"
	KindNone Kind = "none"
)

// Detect returns KindJJ if .jj exists, KindGit if .git exists, or KindNone.
func Detect(repoPath string) Kind {
	if info, err := os.Stat(filepath.Join(repoPath, ".jj")); err == nil && info.IsDir() {
		return KindJJ
	}
	if _, err := os.Stat(filepath.Join(repoPath, ".git")); err == nil {
		return KindGit
	}
	return KindNone
}

// SyncResult describes the result of pulling updates from the repository.
type SyncResult struct {
	VCS        Kind
	BeforeRev  string
	AfterRev   string
	GoChanged  bool
	AnyChanged bool
}

// HeadRev returns the current HEAD commit ID for a git or jj repository without changing it.
func HeadRev(ctx context.Context, runner execx.Runner, repoPath string) (string, error) {
	kind := Detect(repoPath)
	if kind == KindNone {
		return "", fmt.Errorf("no .jj or .git repository found in %s", repoPath)
	}
	opts := execx.RunOptions{Dir: repoPath}
	switch kind {
	case KindGit:
		out, err := runner.Run(ctx, opts, "git", "rev-parse", "HEAD")
		if err != nil {
			return "", fmt.Errorf("read git HEAD in %s: %w", repoPath, err)
		}
		return execx.TrimOutput(out.Stdout), nil
	case KindJJ:
		out, err := runner.Run(ctx, opts, "jj", "log", "-r", "@-", "--no-graph", "-T", `commit_id ++ "\n"`)
		if err != nil {
			return "", fmt.Errorf("read jj commit id in %s: %w", repoPath, err)
		}
		var revs []string
		for _, line := range strings.Split(out.Stdout, "\n") {
			if trimmed := strings.TrimSpace(line); trimmed != "" {
				revs = append(revs, trimmed)
			}
		}
		if len(revs) == 0 {
			return "", fmt.Errorf("empty jj parent commit id in %s", repoPath)
		}
		if len(revs) > 1 {
			return "", fmt.Errorf("jj working copy in %s has %d parents, expected one", repoPath, len(revs))
		}
		return revs[0], nil
	default:
		return "", fmt.Errorf("unsupported VCS kind %q", kind)
	}
}

// Sync pulls the latest commits using git or jj and reports whether Go sources changed.
func Sync(ctx context.Context, runner execx.Runner, repoPath, branch string, allowDirty bool) (SyncResult, error) {
	kind := Detect(repoPath)
	if kind == KindNone {
		return SyncResult{}, fmt.Errorf("no .jj or .git repository found in %s", repoPath)
	}
	if branch == "" {
		branch = "main"
	}
	if err := validateBranch(branch); err != nil {
		return SyncResult{}, err
	}

	opts := execx.RunOptions{Dir: repoPath}
	res := SyncResult{VCS: kind}

	switch kind {
	case KindGit:
		if !allowDirty {
			st, err := runner.Run(ctx, opts, "git", "status", "--porcelain")
			if err != nil {
				return res, fmt.Errorf("check git working tree: %w", err)
			}
			if strings.TrimSpace(st.Stdout) != "" {
				return res, fmt.Errorf("git working tree in %s is dirty. Commit changes or pass --allow-dirty", repoPath)
			}
		}
		before, err := runner.Run(ctx, opts, "git", "rev-parse", "HEAD")
		if err != nil {
			return res, fmt.Errorf("read git HEAD: %w", err)
		}
		res.BeforeRev = execx.TrimOutput(before.Stdout)

		if _, err := runner.Run(ctx, opts, "git", "pull", "--ff-only", "origin", branch); err != nil {
			return res, fmt.Errorf("git pull --ff-only origin %s: %w", branch, err)
		}
		after, err := runner.Run(ctx, opts, "git", "rev-parse", "HEAD")
		if err != nil {
			return res, fmt.Errorf("read updated git HEAD: %w", err)
		}
		res.AfterRev = execx.TrimOutput(after.Stdout)
		res.AnyChanged = res.BeforeRev != res.AfterRev

		if res.AnyChanged {
			diff, err := runner.Run(ctx, opts, "git", "diff", "--name-only", res.BeforeRev, res.AfterRev)
			if err != nil {
				return res, fmt.Errorf("inspect changed files: %w", err)
			}
			res.GoChanged = hasGoSourceChange(diff.Stdout)
		}

	case KindJJ:
		if !allowDirty {
			st, err := runner.Run(ctx, opts, "jj", "diff", "--summary")
			if err != nil {
				return res, fmt.Errorf("check jj working copy: %w", err)
			}
			if strings.TrimSpace(st.Stdout) != "" {
				return res, fmt.Errorf("jj working copy in %s is dirty. Commit changes or pass --allow-dirty", repoPath)
			}
		}
		bookmarkRevset := fmt.Sprintf("bookmarks(exact:%q)", branch)
		beforeBookmark, err := runner.Run(ctx, opts, "jj", "log", "-r", bookmarkRevset, "--no-graph", "-T", "commit_id")
		if err != nil {
			return res, fmt.Errorf("read jj bookmark %s commit id: %w", branch, err)
		}
		beforeBranchRev := execx.TrimOutput(beforeBookmark.Stdout)

		parentOut, err := runner.Run(ctx, opts, "jj", "log", "-r", "@-", "--no-graph", "-T", "commit_id")
		if err != nil {
			return res, fmt.Errorf("read jj parent commit id: %w", err)
		}
		parentRev := execx.TrimOutput(parentOut.Stdout)
		res.BeforeRev = parentRev

		if _, err := runner.Run(ctx, opts, "jj", "git", "fetch"); err != nil {
			return res, fmt.Errorf("jj git fetch: %w", err)
		}
		afterBookmark, err := runner.Run(ctx, opts, "jj", "log", "-r", bookmarkRevset, "--no-graph", "-T", "commit_id")
		if err != nil {
			return res, fmt.Errorf("read updated jj bookmark %s commit id: %w", branch, err)
		}
		afterBranchRev := execx.TrimOutput(afterBookmark.Stdout)
		res.AfterRev = afterBranchRev

		if beforeBranchRev != afterBranchRev || parentRev != afterBranchRev {
			if _, err := runner.Run(ctx, opts, "jj", "new", "--", branch); err != nil {
				return res, fmt.Errorf("jj new -- %s: %w", branch, err)
			}
		}
		res.AnyChanged = res.BeforeRev != res.AfterRev

		if res.AnyChanged {
			diff, err := runner.Run(ctx, opts, "jj", "diff", "--from", res.BeforeRev, "--to", res.AfterRev, "--summary")
			if err != nil {
				return res, fmt.Errorf("inspect jj changed files: %w", err)
			}
			res.GoChanged = hasGoSourceChange(diff.Stdout)
		}
	}

	return res, nil
}

// SelfBuild runs go test -race, builds ./cmd/podctl, and atomically installs it to binPath.
func SelfBuild(ctx context.Context, runner execx.Runner, repoPath, binPath string, skipTests bool) error {
	opts := execx.RunOptions{Dir: repoPath}
	if !skipTests {
		if _, err := runner.Run(ctx, opts, "go", "test", "-race", "./..."); err != nil {
			return fmt.Errorf("go test -race failed: %w", err)
		}
	}

	tmpDir, err := os.MkdirTemp("", "podctl-build-*")
	if err != nil {
		return fmt.Errorf("create build temp directory: %w", err)
	}
	defer func() {
		// Ignore temp directory removal errors during cleanup.
		_ = os.RemoveAll(tmpDir)
	}()

	builtPath := filepath.Join(tmpDir, "podctl")
	if _, err := runner.Run(ctx, opts, "go", "build", "-o", builtPath, "./cmd/podctl"); err != nil {
		return fmt.Errorf("go build ./cmd/podctl failed: %w", err)
	}

	data, err := os.ReadFile(builtPath)
	if err != nil {
		return fmt.Errorf("read compiled binary: %w", err)
	}
	if _, err := fsutil.WriteFileAtomic(binPath, data, 0o755); err != nil {
		return fmt.Errorf("install binary to %s: %w", binPath, err)
	}
	return nil
}

func validateBranch(branch string) error {
	if branch == "" || strings.HasPrefix(branch, "-") || strings.Contains(branch, "..") || !validBranchRe.MatchString(branch) {
		return fmt.Errorf("invalid branch name %q", branch)
	}
	return nil
}

func hasGoSourceChange(summary string) bool {
	for _, rawLine := range strings.Split(summary, "\n") {
		for _, path := range extractChangedPaths(rawLine) {
			if isGoSourcePath(path) {
				return true
			}
		}
	}
	return false
}

func extractChangedPaths(rawLine string) []string {
	line := strings.TrimSpace(rawLine)
	if line == "" {
		return nil
	}
	if len(line) >= 2 && line[0] >= 'A' && line[0] <= 'Z' && (line[1] == ' ' || line[1] == '\t') {
		line = strings.TrimSpace(line[2:])
	}
	if open := strings.Index(line, "{"); open >= 0 {
		if relClose := strings.Index(line[open:], "}"); relClose > 0 {
			closeIdx := open + relClose
			inner := line[open+1 : closeIdx]
			if parts := strings.SplitN(inner, " => ", 2); len(parts) == 2 {
				prefix := line[:open]
				suffix := line[closeIdx+1:]
				return []string{
					strings.TrimSpace(prefix + parts[0] + suffix),
					strings.TrimSpace(prefix + parts[1] + suffix),
				}
			}
		}
	}
	if parts := strings.SplitN(line, " => ", 2); len(parts) == 2 {
		return []string{strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])}
	}
	return []string{line}
}

func isGoSourcePath(path string) bool {
	return path == "go.mod" || path == "go.sum" || strings.HasPrefix(path, "cmd/") || strings.HasPrefix(path, "internal/") || strings.HasSuffix(path, ".go")
}
