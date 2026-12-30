// Package vcs integrates with Git and Jujutsu repositories for sync and self-build.
package vcs

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/podctl/podctl/internal/execx"
	"github.com/podctl/podctl/internal/fsutil"
)

const versionLDFlagVar = "github.com/podctl/podctl/internal/cli.Version"

var (
	validBranchRe     = regexp.MustCompile(`^[A-Za-z0-9._/@-]+$`)
	validCommitHashRe = regexp.MustCompile(`^[0-9a-fA-F]{4,64}$`)
)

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
		return readSingleJJRev(ctx, runner, opts, "@-", fmt.Sprintf("jj working copy parent in %s", repoPath))
	default:
		return "", fmt.Errorf("unsupported VCS kind %q", kind)
	}
}

func readSingleJJRev(ctx context.Context, runner execx.Runner, opts execx.RunOptions, revset, desc string) (string, error) {
	out, err := runner.Run(ctx, opts, "jj", "log", "-r", revset, "--no-graph", "-T", `commit_id ++ "\n"`)
	if err != nil {
		return "", fmt.Errorf("read %s commit id: %w", desc, err)
	}
	var revs []string
	for _, line := range strings.Split(out.Stdout, "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			revs = append(revs, trimmed)
		}
	}
	if len(revs) == 0 {
		return "", fmt.Errorf("empty %s commit id", desc)
	}
	if len(revs) > 1 {
		if revset == "@-" {
			return "", fmt.Errorf("%s has %d parents, expected one", desc, len(revs))
		}
		return "", fmt.Errorf("%s matched %d commits, expected one", desc, len(revs))
	}
	return revs[0], nil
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
		beforeBranchRev, err := readSingleJJRev(ctx, runner, opts, bookmarkRevset, fmt.Sprintf("jj bookmark %s", branch))
		if err != nil {
			return res, err
		}

		parentRev, err := readSingleJJRev(ctx, runner, opts, "@-", fmt.Sprintf("jj working copy parent in %s", repoPath))
		if err != nil {
			return res, err
		}
		res.BeforeRev = parentRev

		if _, err := runner.Run(ctx, opts, "jj", "git", "fetch"); err != nil {
			return res, fmt.Errorf("jj git fetch: %w", err)
		}
		afterBranchRev, err := readSingleJJRev(ctx, runner, opts, bookmarkRevset, fmt.Sprintf("updated jj bookmark %s", branch))
		if err != nil {
			return res, err
		}
		res.AfterRev = afterBranchRev

		if beforeBranchRev != afterBranchRev || parentRev != afterBranchRev {
			if _, err := runner.Run(ctx, opts, "jj", "new", "--", afterBranchRev); err != nil {
				return res, fmt.Errorf("jj new -- %s: %w", afterBranchRev, err)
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

// FormatVersion builds a version string as YYYY.MM.DD_HHMM-<commit> in UTC,
// or YYYY.MM.DD_HHMM when no valid hexadecimal commit hash is provided.
func FormatVersion(t time.Time, commit string) string {
	ts := t.UTC().Format("2006.01.02_1504")
	trimmed := strings.TrimSpace(commit)
	if !validCommitHashRe.MatchString(trimmed) {
		return ts
	}
	if len(trimmed) > 12 {
		trimmed = trimmed[:12]
	}
	return ts + "-" + strings.ToLower(trimmed)
}

// ExtractVersionCommit returns the lowercase commit hash suffix embedded by FormatVersion,
// or an empty string when version carries no valid commit hash.
func ExtractVersionCommit(version string) string {
	_, suffix, ok := strings.Cut(strings.TrimSpace(version), "-")
	if !ok || !validCommitHashRe.MatchString(suffix) {
		return ""
	}
	return strings.ToLower(suffix)
}

// SameCommitPrefix reports whether two valid hexadecimal commit hashes refer to the same prefix.
func SameCommitPrefix(a, b string) bool {
	a = strings.ToLower(strings.TrimSpace(a))
	b = strings.ToLower(strings.TrimSpace(b))
	if !validCommitHashRe.MatchString(a) || !validCommitHashRe.MatchString(b) {
		return false
	}
	return strings.HasPrefix(a, b) || strings.HasPrefix(b, a)
}

// HasGoSourceChangeBetween reports whether Go source files changed between fromRev and toRev.
func HasGoSourceChangeBetween(ctx context.Context, runner execx.Runner, repoPath string, kind Kind, fromRev, toRev string) (bool, error) {
	fromRev = strings.ToLower(strings.TrimSpace(fromRev))
	toRev = strings.ToLower(strings.TrimSpace(toRev))
	if !validCommitHashRe.MatchString(fromRev) || !validCommitHashRe.MatchString(toRev) {
		return false, fmt.Errorf("invalid commit revision range %q..%q", fromRev, toRev)
	}
	if SameCommitPrefix(fromRev, toRev) {
		return false, nil
	}
	opts := execx.RunOptions{Dir: repoPath}
	switch kind {
	case KindGit:
		diff, err := runner.Run(ctx, opts, "git", "diff", "--name-only", fromRev, toRev)
		if err != nil {
			return false, fmt.Errorf("inspect changed files: %w", err)
		}
		return hasGoSourceChange(diff.Stdout), nil
	case KindJJ:
		diff, err := runner.Run(ctx, opts, "jj", "diff", "--from", fromRev, "--to", toRev, "--summary")
		if err != nil {
			return false, fmt.Errorf("inspect jj changed files: %w", err)
		}
		return hasGoSourceChange(diff.Stdout), nil
	default:
		return false, fmt.Errorf("unsupported VCS kind: %s", kind)
	}
}

// BuildVersion resolves the current repository commit hash when available and
// returns the formatted build version string for now.
func BuildVersion(ctx context.Context, runner execx.Runner, repoPath string, now time.Time) string {
	rev, err := HeadRev(ctx, runner, repoPath)
	if err != nil {
		// Ignore VCS lookup errors so builds without .git/.jj still embed the build timestamp.
		rev = ""
	}
	return FormatVersion(now, rev)
}

// SubtreeVersion returns a deterministic YYYY.MM.DD_HHMM-<short7> version string
// from the most recent commit touching any of paths in repoPath.
func SubtreeVersion(ctx context.Context, runner execx.Runner, repoPath string, paths []string) (string, error) {
	if len(paths) == 0 {
		return "", errors.New("subtree version requires at least one path")
	}
	for _, p := range paths {
		if err := validateSubtreePath(p); err != nil {
			return "", err
		}
	}
	kind := Detect(repoPath)
	if kind == KindNone {
		return "", fmt.Errorf("no .jj or .git repository found in %s", repoPath)
	}
	opts := execx.RunOptions{Dir: repoPath}
	switch kind {
	case KindGit:
		args := make([]string, 0, 5+len(paths))
		args = append(args, "log", "-1", "--format=%ct %H", "--")
		args = append(args, paths...)
		out, err := runner.Run(ctx, opts, "git", args...)
		if err != nil {
			return "", fmt.Errorf("read git subtree log in %s: %w", repoPath, err)
		}
		fields := strings.Fields(strings.TrimSpace(out.Stdout))
		if len(fields) != 2 {
			return "", fmt.Errorf("no git commit found for subtree paths %v in %s", paths, repoPath)
		}
		epoch, err := strconv.ParseInt(fields[0], 10, 64)
		if err != nil {
			return "", fmt.Errorf("parse git commit timestamp %q: %w", fields[0], err)
		}
		hash := strings.ToLower(fields[1])
		if !validCommitHashRe.MatchString(hash) {
			return "", fmt.Errorf("invalid git commit hash %q", fields[1])
		}
		if len(hash) > 7 {
			hash = hash[:7]
		}
		return time.Unix(epoch, 0).UTC().Format("2006.01.02_1504") + "-" + hash, nil

	case KindJJ:
		args := make([]string, 0, 9+len(paths))
		args = append(args, "log", "-r", "::@-", "--limit", "1", "--no-graph",
			"-T", `committer.timestamp().utc().format("%Y.%m.%d_%H%M") ++ " " ++ commit_id ++ "\n"`, "--")
		args = append(args, paths...)
		out, err := runner.Run(ctx, opts, "jj", args...)
		if err != nil {
			return "", fmt.Errorf("read jj subtree log in %s: %w", repoPath, err)
		}
		fields := strings.Fields(strings.TrimSpace(out.Stdout))
		if len(fields) != 2 {
			return "", fmt.Errorf("no jj commit found for subtree paths %v in %s", paths, repoPath)
		}
		if _, err := time.Parse("2006.01.02_1504", fields[0]); err != nil {
			return "", fmt.Errorf("parse jj commit timestamp %q: %w", fields[0], err)
		}
		hash := strings.ToLower(fields[1])
		if !validCommitHashRe.MatchString(hash) {
			return "", fmt.Errorf("invalid jj commit hash %q", fields[1])
		}
		if len(hash) > 7 {
			hash = hash[:7]
		}
		return fields[0] + "-" + hash, nil

	default:
		return "", fmt.Errorf("unsupported VCS kind %q", kind)
	}
}

func validateSubtreePath(p string) error {
	if p == "" {
		return errors.New("subtree path cannot be empty")
	}
	if filepath.IsAbs(p) {
		return fmt.Errorf("subtree path must be relative: %q", p)
	}
	if strings.HasPrefix(p, "-") {
		return fmt.Errorf("subtree path cannot start with '-': %q", p)
	}
	if strings.HasPrefix(p, ":") {
		return fmt.Errorf("subtree path cannot start with ':': %q", p)
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("subtree path contains control characters: %q", p)
		}
	}
	if strings.ContainsAny(p, "~|&()") {
		return fmt.Errorf("subtree path contains reserved fileset characters: %q", p)
	}
	clean := filepath.Clean(p)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return fmt.Errorf("subtree path must stay inside the repository: %q", p)
	}
	for _, seg := range strings.Split(filepath.ToSlash(p), "/") {
		if seg == ".." {
			return fmt.Errorf("subtree path cannot contain '..': %q", p)
		}
	}
	return nil
}

// SelfBuild runs go test -race, builds ./cmd/podctl, and atomically installs it to binPath.
func SelfBuild(ctx context.Context, runner execx.Runner, repoPath, binPath string, skipTests bool) error {
	if err := validateBinPath(binPath); err != nil {
		return err
	}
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
	ver := BuildVersion(ctx, runner, repoPath, time.Now())
	ldflags := fmt.Sprintf("-X %s=%s", versionLDFlagVar, ver)
	if _, err := runner.Run(ctx, opts, "go", "build", "-o", builtPath, "-ldflags", ldflags, "./cmd/podctl"); err != nil {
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

func validateBinPath(binPath string) error {
	if binPath == "" || !filepath.IsAbs(binPath) {
		return fmt.Errorf("binary path must be absolute: %q", binPath)
	}
	if filepath.Clean(binPath) != binPath {
		return fmt.Errorf("binary path must be clean: %q", binPath)
	}
	if err := fsutil.ValidateNoSymlinkAncestors(filepath.Dir(binPath)); err != nil {
		return fmt.Errorf("validate binary path %s: %w", binPath, err)
	}
	info, err := os.Lstat(binPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("inspect binary path %s: %w", binPath, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("binary path must be a regular file: %s", binPath)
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
