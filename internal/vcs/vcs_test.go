package vcs

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/podctl/podctl/internal/execx"
)

type mockVCSRunner struct {
	calls        []string
	dirty        bool
	revStep      int
	diffOut      string
	jjBefore     string
	jjParent     string
	jjAfter      string
	jjLogStep    int
	fakeBinBytes []byte
}

func (m *mockVCSRunner) LookPath(file string) (string, error) { return "/usr/bin/" + file, nil }

func (m *mockVCSRunner) Run(_ context.Context, _ execx.RunOptions, name string, args ...string) (execx.Result, error) {
	cmd := name + " " + strings.Join(args, " ")
	m.calls = append(m.calls, cmd)

	if name == "git" {
		switch args[0] {
		case "status":
			if m.dirty {
				return execx.Result{Stdout: " M stacks/vw/stack.toml\n"}, nil
			}
			return execx.Result{}, nil
		case "rev-parse":
			m.revStep++
			if m.revStep == 1 {
				return execx.Result{Stdout: "aaa111\n"}, nil
			}
			return execx.Result{Stdout: "bbb222\n"}, nil
		case "diff":
			return execx.Result{Stdout: m.diffOut}, nil
		}
	}
	if name == "jj" {
		switch args[0] {
		case "diff":
			if len(args) == 2 && args[1] == "--summary" {
				if m.dirty {
					return execx.Result{Stdout: "M stacks/vw/stack.toml\n"}, nil
				}
				return execx.Result{}, nil
			}
			return execx.Result{Stdout: m.diffOut}, nil
		case "log":
			if len(args) >= 3 && args[1] == "-r" && args[2] == "@-" {
				parent := m.jjParent
				if parent == "" {
					parent = "jj111"
				}
				return execx.Result{Stdout: parent + "\n"}, nil
			}
			m.jjLogStep++
			if m.jjLogStep == 1 {
				before := m.jjBefore
				if before == "" {
					before = "jj111"
				}
				return execx.Result{Stdout: before + "\n"}, nil
			}
			after := m.jjAfter
			if after == "" {
				after = "jj222"
			}
			return execx.Result{Stdout: after + "\n"}, nil
		}
	}
	if name == "go" && len(args) >= 3 && args[0] == "build" && args[1] == "-o" {
		outPath := args[2]
		data := m.fakeBinBytes
		if len(data) == 0 {
			data = []byte("#!/bin/sh\necho fake-podctl\n")
		}
		if err := os.WriteFile(outPath, data, 0o755); err != nil {
			return execx.Result{}, err
		}
	}
	return execx.Result{}, nil
}

func (m *mockVCSRunner) RunAsUser(ctx context.Context, _ execx.TargetUser, opts execx.RunOptions, name string, args ...string) (execx.Result, error) {
	return m.Run(ctx, opts, name, args...)
}

func TestDetectAndSyncGitAndJJ(t *testing.T) {
	gitDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(gitDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if Detect(gitDir) != KindGit {
		t.Fatalf("expected KindGit, got %s", Detect(gitDir))
	}

	rDirty := &mockVCSRunner{dirty: true}
	if _, err := Sync(context.Background(), rDirty, gitDir, "main", false); err == nil {
		t.Fatal("expected dirty git working tree error")
	}

	rGit := &mockVCSRunner{diffOut: "internal/cli/cli.go\nstacks/vw/stack.toml\n"}
	res, err := Sync(context.Background(), rGit, gitDir, "release/v1", false)
	if err != nil || !res.AnyChanged || !res.GoChanged {
		t.Fatalf("unexpected git sync result: %+v err=%v", res, err)
	}
	sawPull := false
	for _, c := range rGit.calls {
		if c == "git pull --ff-only origin release/v1" {
			sawPull = true
		}
	}
	if !sawPull {
		t.Fatalf("expected git pull with branch, got calls: %v", rGit.calls)
	}

	jjDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(jjDir, ".jj"), 0o755); err != nil {
		t.Fatal(err)
	}
	if Detect(jjDir) != KindJJ {
		t.Fatalf("expected KindJJ, got %s", Detect(jjDir))
	}
	rJJ := &mockVCSRunner{
		jjBefore: "jj111",
		jjParent: "jj111",
		jjAfter:  "jj222",
		diffOut:  "M stacks/vw/stack.toml\n",
	}
	resJJ, err := Sync(context.Background(), rJJ, jjDir, "main", false)
	if err != nil || !resJJ.AnyChanged || resJJ.GoChanged {
		t.Fatalf("unexpected jj sync result: %+v err=%v", resJJ, err)
	}
	sawNew := false
	for _, c := range rJJ.calls {
		if c == "jj new -- jj222" {
			sawNew = true
		}
	}
	if !sawNew {
		t.Fatalf("expected jj new -- jj222, got calls: %v", rJJ.calls)
	}
}

func TestSyncJJSlashBranchQuotesRevset(t *testing.T) {
	branches := []string{"release/v1", "main-", "release@1"}
	for _, branch := range branches {
		t.Run(branch, func(t *testing.T) {
			jjDir := t.TempDir()
			if err := os.MkdirAll(filepath.Join(jjDir, ".jj"), 0o755); err != nil {
				t.Fatal(err)
			}
			rJJ := &mockVCSRunner{
				jjBefore: "jj111",
				jjParent: "jj111",
				jjAfter:  "jj222",
				diffOut:  "M stacks/vw/stack.toml\n",
			}
			res, err := Sync(context.Background(), rJJ, jjDir, branch, false)
			if err != nil || !res.AnyChanged || res.GoChanged {
				t.Fatalf("unexpected jj sync result for branch %q: %+v err=%v", branch, res, err)
			}
			wantLog := fmt.Sprintf(`jj log -r bookmarks(exact:%q) --no-graph -T commit_id ++ "\n"`, branch)
			logCount := 0
			sawNew := false
			for _, c := range rJJ.calls {
				if c == wantLog {
					logCount++
				}
				if c == "jj new -- jj222" {
					sawNew = true
				}
			}
			if logCount != 2 {
				t.Fatalf("expected 2 quoted jj log calls (%s), got %d in calls: %v", wantLog, logCount, rJJ.calls)
			}
			if !sawNew {
				t.Fatalf("expected jj new -- jj222, got calls: %v", rJJ.calls)
			}
		})
	}
}

func TestSyncJJNoOpAndRenameDetection(t *testing.T) {
	jjDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(jjDir, ".jj"), 0o755); err != nil {
		t.Fatal(err)
	}

	// No-op sync: bookmark did not move and @- matches bookmark.
	rNoOp := &mockVCSRunner{
		jjBefore: "jj111",
		jjParent: "jj111",
		jjAfter:  "jj111",
	}
	res, err := Sync(context.Background(), rNoOp, jjDir, "main", false)
	if err != nil {
		t.Fatalf("Sync failed: %v", err)
	}
	if res.AnyChanged || res.GoChanged {
		t.Fatalf("expected no changes on jj no-op sync, got %+v", res)
	}
	for _, c := range rNoOp.calls {
		if strings.HasPrefix(c, "jj new") {
			t.Fatalf("unexpected jj new call on no-op sync: %v", rNoOp.calls)
		}
	}

	// Rename detection in jj diff --summary.
	rRename := &mockVCSRunner{
		jjBefore: "jj111",
		jjParent: "jj111",
		jjAfter:  "jj222",
		diffOut:  "R internal/cli/{old.go => new.go}\n",
	}
	resRename, err := Sync(context.Background(), rRename, jjDir, "main", false)
	if err != nil {
		t.Fatalf("Sync rename failed: %v", err)
	}
	if !resRename.AnyChanged || !resRename.GoChanged {
		t.Fatalf("expected GoChanged=true for renamed Go file, got %+v", resRename)
	}
}

func TestSyncInvalidBranch(t *testing.T) {
	gitDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(gitDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}

	badBranches := []string{
		"-main",
		"--upload-pack=evil",
		"main..dev",
		"main branch",
		"main;id",
		"bad$branch",
		"   ",
	}
	for _, branch := range badBranches {
		r := &mockVCSRunner{}
		if _, err := Sync(context.Background(), r, gitDir, branch, false); err == nil {
			t.Errorf("Sync with invalid branch %q succeeded, want error", branch)
		}
		if len(r.calls) != 0 {
			t.Errorf("Sync ran commands for invalid branch %q: %v", branch, r.calls)
		}
	}
}

func TestHasGoSourceChange(t *testing.T) {
	cases := []struct {
		name    string
		summary string
		want    bool
	}{
		{name: "git go file", summary: "internal/cli/cli.go\n", want: true},
		{name: "jj brace rename in internal", summary: "R internal/cli/{old.go => new.go}\n", want: true},
		{name: "jj top-level brace rename go file", summary: "R {old.go => new.go}\n", want: true},
		{name: "jj rename non-go file", summary: "R stacks/vw/{a.toml => b.toml}\n", want: false},
		{name: "jj modified go.mod", summary: "M go.mod\n", want: true},
		{name: "jj modified stack file", summary: "M stacks/vw/stack.toml\n", want: false},
		{name: "empty summary", summary: "\n   \n", want: false},
	}
	for _, tc := range cases {
		if got := hasGoSourceChange(tc.summary); got != tc.want {
			t.Errorf("%s: hasGoSourceChange(%q) = %v, want %v", tc.name, tc.summary, got, tc.want)
		}
	}
}

func TestSelfBuild(t *testing.T) {
	repoDir := t.TempDir()
	outDir := t.TempDir()
	binPath := filepath.Join(outDir, "podctl")
	wantBytes := []byte("fake-compiled-podctl-binary")

	r := &mockVCSRunner{fakeBinBytes: wantBytes}
	if err := SelfBuild(context.Background(), r, repoDir, binPath, false); err != nil {
		t.Fatalf("SelfBuild failed: %v", err)
	}

	sawTest := false
	sawBuild := false
	versionFlagRe := regexp.MustCompile(`-ldflags -X github\.com/podctl/podctl/internal/cli\.Version=[0-9]{4}\.[0-9]{2}\.[0-9]{2}_[0-9]{4} \./cmd/podctl$`)
	for _, c := range r.calls {
		if c == "go test -race ./..." {
			sawTest = true
		}
		if strings.HasPrefix(c, "go build -o ") && versionFlagRe.MatchString(c) {
			sawBuild = true
		}
	}
	if !sawTest {
		t.Fatalf("expected go test -race ./..., got calls: %v", r.calls)
	}
	if !sawBuild {
		t.Fatalf("expected go build with version ldflags, got calls: %v", r.calls)
	}

	gotBytes, err := os.ReadFile(binPath)
	if err != nil {
		t.Fatalf("read installed binary: %v", err)
	}
	if string(gotBytes) != string(wantBytes) {
		t.Fatalf("installed binary content = %q, want %q", string(gotBytes), string(wantBytes))
	}
	info, err := os.Stat(binPath)
	if err != nil {
		t.Fatalf("stat installed binary: %v", err)
	}
	if info.Mode().Perm() != 0o755 {
		t.Fatalf("installed binary mode = %o, want 0755", info.Mode().Perm())
	}

	// Verify skipTests skips go test.
	rSkip := &mockVCSRunner{fakeBinBytes: []byte("second-build")}
	if err := SelfBuild(context.Background(), rSkip, repoDir, binPath, true); err != nil {
		t.Fatalf("SelfBuild(skipTests=true) failed: %v", err)
	}
	for _, c := range rSkip.calls {
		if strings.HasPrefix(c, "go test") {
			t.Fatalf("unexpected go test call when skipTests=true: %v", rSkip.calls)
		}
	}
}

func TestSelfBuildRejectsInvalidBinPathBeforeRunningGo(t *testing.T) {
	repoDir := t.TempDir()
	outDir := t.TempDir()

	realFile := filepath.Join(outDir, "real-podctl")
	if err := os.WriteFile(realFile, []byte("bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	symlinkBin := filepath.Join(outDir, "link-podctl")
	if err := os.Symlink(realFile, symlinkBin); err != nil {
		t.Fatal(err)
	}
	realSubDir := filepath.Join(outDir, "real-dir")
	if err := os.MkdirAll(realSubDir, 0o755); err != nil {
		t.Fatal(err)
	}
	symlinkDir := filepath.Join(outDir, "link-dir")
	if err := os.Symlink(realSubDir, symlinkDir); err != nil {
		t.Fatal(err)
	}

	badPaths := []struct {
		name string
		path string
	}{
		{name: "empty", path: ""},
		{name: "relative", path: "podctl"},
		{name: "unclean_traversal", path: outDir + "/sub/../podctl"},
		{name: "trailing_slash", path: outDir + "/podctl/"},
		{name: "symlink_target", path: symlinkBin},
		{name: "directory_target", path: realSubDir},
		{name: "symlink_ancestor", path: filepath.Join(symlinkDir, "podctl")},
	}

	for _, tc := range badPaths {
		t.Run(tc.name, func(t *testing.T) {
			r := &mockVCSRunner{}
			if err := SelfBuild(context.Background(), r, repoDir, tc.path, false); err == nil {
				t.Fatalf("SelfBuild(%q) succeeded, expected error", tc.path)
			}
			if len(r.calls) != 0 {
				t.Fatalf("SelfBuild(%q) ran commands before validating binPath: %v", tc.path, r.calls)
			}
		})
	}
}

func TestSyncJJRejectsMultiParentAndEmptyRevs(t *testing.T) {
	jjDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(jjDir, ".jj"), 0o755); err != nil {
		t.Fatal(err)
	}

	rMultiParent := &mockVCSRunner{
		jjBefore: "jj111",
		jjParent: "jj111\njj222",
		jjAfter:  "jj333",
	}
	if _, err := Sync(context.Background(), rMultiParent, jjDir, "main", false); err == nil || !strings.Contains(err.Error(), "parents") {
		t.Fatalf("expected multi-parent error, got %v", err)
	}

	rMultiBookmark := &mockVCSRunner{
		jjBefore: "jj111\njj222",
		jjParent: "jj111",
		jjAfter:  "jj333",
	}
	if _, err := Sync(context.Background(), rMultiBookmark, jjDir, "main", false); err == nil || !strings.Contains(err.Error(), "matched 2 commits") {
		t.Fatalf("expected multi-commit bookmark error, got %v", err)
	}

	rEmptyBookmark := &mockVCSRunner{
		jjBefore: "   ",
		jjParent: "jj111",
		jjAfter:  "jj333",
	}
	if _, err := Sync(context.Background(), rEmptyBookmark, jjDir, "main", false); err == nil || !strings.Contains(err.Error(), "empty") {
		t.Fatalf("expected empty bookmark error, got %v", err)
	}
}

func TestHeadRev(t *testing.T) {
	noRepo := t.TempDir()
	if _, err := HeadRev(context.Background(), &mockVCSRunner{}, noRepo); err == nil || !strings.Contains(err.Error(), "no .jj or .git") {
		t.Fatalf("expected no repo error, got %v", err)
	}

	gitDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(gitDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	rev, err := HeadRev(context.Background(), &mockVCSRunner{}, gitDir)
	if err != nil || rev != "aaa111" {
		t.Fatalf("HeadRev git: rev=%q err=%v", rev, err)
	}

	jjDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(jjDir, ".jj"), 0o755); err != nil {
		t.Fatal(err)
	}
	jjRev, err := HeadRev(context.Background(), &mockVCSRunner{jjParent: "jj999"}, jjDir)
	if err != nil || jjRev != "jj999" {
		t.Fatalf("HeadRev jj single parent: rev=%q err=%v", jjRev, err)
	}
	if _, err := HeadRev(context.Background(), &mockVCSRunner{jjParent: "jj1\njj2"}, jjDir); err == nil || !strings.Contains(err.Error(), "parents") {
		t.Fatalf("HeadRev jj multi-parent expected error, got %v", err)
	}
	if _, err := HeadRev(context.Background(), &mockVCSRunner{jjParent: "   "}, jjDir); err == nil || !strings.Contains(err.Error(), "empty") {
		t.Fatalf("HeadRev jj empty expected error, got %v", err)
	}
}

func TestFormatAndBuildVersion(t *testing.T) {
	loc := time.FixedZone("UTC+2", 2*3600)
	ts := time.Date(2026, 12, 20, 15, 34, 56, 0, loc) // 13:34 UTC

	tests := []struct {
		name   string
		commit string
		want   string
	}{
		{"full_hex_truncated_and_lowered", "ABCDEF1234567890abcdef1234567890abcdef12", "2026.12.20_1334-abcdef123456"},
		{"short_hex", "deadbeef", "2026.12.20_1334-deadbeef"},
		{"empty_commit", "", "2026.12.20_1334"},
		{"invalid_non_hex", "not-a-hash", "2026.12.20_1334"},
		{"too_short_hex", "abc", "2026.12.20_1334"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := FormatVersion(ts, tc.commit); got != tc.want {
				t.Fatalf("FormatVersion(%q) = %q, want %q", tc.commit, got, tc.want)
			}
		})
	}

	noRepo := t.TempDir()
	if got := BuildVersion(context.Background(), &mockVCSRunner{}, noRepo, ts); got != "2026.12.20_1334" {
		t.Fatalf("BuildVersion no repo = %q, want 2026.12.20_1334", got)
	}

	gitDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(gitDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := BuildVersion(context.Background(), &mockVCSRunner{}, gitDir, ts); got != "2026.12.20_1334-aaa111" {
		t.Fatalf("BuildVersion git repo = %q, want 2026.12.20_1334-aaa111", got)
	}

	jjDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(jjDir, ".jj"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := BuildVersion(context.Background(), &mockVCSRunner{jjParent: "0123456789abcdef9999"}, jjDir, ts); got != "2026.12.20_1334-0123456789ab" {
		t.Fatalf("BuildVersion jj repo = %q, want 2026.12.20_1334-0123456789ab", got)
	}
}

func TestExtractVersionCommitAndSameCommitPrefix(t *testing.T) {
	if got := ExtractVersionCommit("2026.12.22_1200-1a59a2d34e0c"); got != "1a59a2d34e0c" {
		t.Fatalf("ExtractVersionCommit got %q", got)
	}
	if got := ExtractVersionCommit("dev"); got != "" {
		t.Fatalf("ExtractVersionCommit(dev) = %q, want empty", got)
	}
	if got := ExtractVersionCommit("2026.12.22_1200"); got != "" {
		t.Fatalf("ExtractVersionCommit(timestamp only) = %q, want empty", got)
	}
	if !SameCommitPrefix("1a59a2d34e0c", "1a59a2d34e0c9999") {
		t.Fatal("expected matching commit prefix")
	}
	if SameCommitPrefix("1a59a2d34e0c", "deadbeef1234") {
		t.Fatal("expected non-matching commit prefixes")
	}
	if SameCommitPrefix("not-hex", "not-hex") {
		t.Fatal("expected invalid hex to return false")
	}
}

func TestHasGoSourceChangeBetween(t *testing.T) {
	dir := t.TempDir()
	r := &mockVCSRunner{diffOut: "M internal/cli/cli.go\n"}

	changed, err := HasGoSourceChangeBetween(context.Background(), r, dir, KindGit, "000000000000", "1a59a2d34e0c")
	if err != nil || !changed {
		t.Fatalf("git Go change: changed=%v err=%v", changed, err)
	}
	changed, err = HasGoSourceChangeBetween(context.Background(), r, dir, KindJJ, "000000000000", "1a59a2d34e0c")
	if err != nil || !changed {
		t.Fatalf("jj Go change: changed=%v err=%v", changed, err)
	}
	changed, err = HasGoSourceChangeBetween(context.Background(), r, dir, KindJJ, "1a59a2d34e0c", "1a59a2d34e0c9999")
	if err != nil || changed {
		t.Fatalf("same prefix: changed=%v err=%v", changed, err)
	}
	if _, err := HasGoSourceChangeBetween(context.Background(), r, dir, KindJJ, "bad", "1a59a2d34e0c"); err == nil {
		t.Fatal("expected error for invalid revision")
	}
}

func TestSubtreeVersion(t *testing.T) {
	noRepo := t.TempDir()
	if _, err := SubtreeVersion(context.Background(), &mockVCSRunner{}, noRepo, []string{"server"}); err == nil {
		t.Fatal("expected error without repo")
	}
	if _, err := SubtreeVersion(context.Background(), &mockVCSRunner{}, noRepo, nil); err == nil {
		t.Fatal("expected error with empty paths")
	}

	gitDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(gitDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	ts := time.Date(2026, 12, 24, 15, 30, 0, 0, time.UTC)
	rGit := &subtreeMockRunner{stdout: fmt.Sprintf("%d ABCDEF1234567890\n", ts.Unix())}
	got, err := SubtreeVersion(context.Background(), rGit, gitDir, []string{"server", "go.mod"})
	if err != nil {
		t.Fatalf("SubtreeVersion git: %v", err)
	}
	if got != "2026.12.24_1530-abcdef1" {
		t.Fatalf("SubtreeVersion git = %q, want 2026.12.24_1530-abcdef1", got)
	}
	wantGitArgs := []string{"log", "-1", "--format=%ct %H", "--", "server", "go.mod"}
	if rGit.gotName != "git" || rGit.gotDir != gitDir || !reflect.DeepEqual(rGit.gotArgs, wantGitArgs) {
		t.Fatalf("git command = (%q, %q, %v), want (%q, %q, %v)", rGit.gotName, rGit.gotDir, rGit.gotArgs, "git", gitDir, wantGitArgs)
	}

	jjDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(jjDir, ".jj"), 0o755); err != nil {
		t.Fatal(err)
	}
	rJJ := &subtreeMockRunner{stdout: "2026.12.25_0915 1234567890abcdef\n"}
	gotJJ, err := SubtreeVersion(context.Background(), rJJ, jjDir, []string{"android", "docs"})
	if err != nil {
		t.Fatalf("SubtreeVersion jj: %v", err)
	}
	if gotJJ != "2026.12.25_0915-1234567" {
		t.Fatalf("SubtreeVersion jj = %q, want 2026.12.25_0915-1234567", gotJJ)
	}
	wantJJArgs := []string{
		"log", "-r", "::@-", "--limit", "1", "--no-graph",
		"-T", `committer.timestamp().utc().format("%Y.%m.%d_%H%M") ++ " " ++ commit_id ++ "\n"`,
		"--", "android", "docs",
	}
	if rJJ.gotName != "jj" || rJJ.gotDir != jjDir || !reflect.DeepEqual(rJJ.gotArgs, wantJJArgs) {
		t.Fatalf("jj command = (%q, %q, %v), want (%q, %q, %v)", rJJ.gotName, rJJ.gotDir, rJJ.gotArgs, "jj", jjDir, wantJJArgs)
	}
}

func TestSubtreeVersionRejectsInvalidPathsAndBadOutputs(t *testing.T) {
	gitDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(gitDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	jjDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(jjDir, ".jj"), 0o755); err != nil {
		t.Fatal(err)
	}

	badPaths := []string{
		"",
		"/etc/passwd",
		".",
		"..",
		"../server",
		"sub/../server",
		"-flag",
		":!server",
		"server\n",
		"server\x00",
		"a~b",
		"a|b",
		"a&b",
		"a(b)",
	}
	for _, bad := range badPaths {
		t.Run("bad_path_"+fmt.Sprintf("%q", bad), func(t *testing.T) {
			r := &subtreeMockRunner{stdout: "1766590200 abcdef1234567890\n"}
			if _, err := SubtreeVersion(context.Background(), r, gitDir, []string{"server", bad}); err == nil {
				t.Fatalf("SubtreeVersion accepted invalid path %q", bad)
			}
			if r.gotName != "" {
				t.Fatalf("SubtreeVersion ran command %q for invalid path %q", r.gotName, bad)
			}
		})
	}

	validTS := time.Date(2026, 12, 24, 15, 30, 0, 0, time.UTC).Unix()
	errCases := []struct {
		name    string
		repoDir string
		runner  *subtreeMockRunner
		wantErr string
	}{
		{
			name:    "git runner error",
			repoDir: gitDir,
			runner:  &subtreeMockRunner{err: errors.New("git failed")},
			wantErr: "read git subtree log",
		},
		{
			name:    "git empty stdout",
			repoDir: gitDir,
			runner:  &subtreeMockRunner{stdout: "  \n"},
			wantErr: "no git commit found",
		},
		{
			name:    "git single field stdout",
			repoDir: gitDir,
			runner:  &subtreeMockRunner{stdout: "12345\n"},
			wantErr: "no git commit found",
		},
		{
			name:    "git bad timestamp",
			repoDir: gitDir,
			runner:  &subtreeMockRunner{stdout: "not-epoch abcdef1234567890\n"},
			wantErr: "parse git commit timestamp",
		},
		{
			name:    "git bad hash non-hex",
			repoDir: gitDir,
			runner:  &subtreeMockRunner{stdout: fmt.Sprintf("%d not-hex\n", validTS)},
			wantErr: "invalid git commit hash",
		},
		{
			name:    "git bad hash too short",
			repoDir: gitDir,
			runner:  &subtreeMockRunner{stdout: fmt.Sprintf("%d abc\n", validTS)},
			wantErr: "invalid git commit hash",
		},
		{
			name:    "jj runner error",
			repoDir: jjDir,
			runner:  &subtreeMockRunner{err: errors.New("jj failed")},
			wantErr: "read jj subtree log",
		},
		{
			name:    "jj empty stdout",
			repoDir: jjDir,
			runner:  &subtreeMockRunner{stdout: ""},
			wantErr: "no jj commit found",
		},
		{
			name:    "jj single field stdout",
			repoDir: jjDir,
			runner:  &subtreeMockRunner{stdout: "2026.12.25_0915\n"},
			wantErr: "no jj commit found",
		},
		{
			name:    "jj bad timestamp format",
			repoDir: jjDir,
			runner:  &subtreeMockRunner{stdout: "2026-12-25_0915 1234567890abcdef\n"},
			wantErr: "parse jj commit timestamp",
		},
		{
			name:    "jj bad hash non-hex",
			repoDir: jjDir,
			runner:  &subtreeMockRunner{stdout: "2026.12.25_0915 not-hex\n"},
			wantErr: "invalid jj commit hash",
		},
		{
			name:    "jj bad hash too short",
			repoDir: jjDir,
			runner:  &subtreeMockRunner{stdout: "2026.12.25_0915 abc\n"},
			wantErr: "invalid jj commit hash",
		},
	}

	for _, tc := range errCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := SubtreeVersion(context.Background(), tc.runner, tc.repoDir, []string{"server"})
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("SubtreeVersion error = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

type subtreeMockRunner struct {
	mockVCSRunner
	stdout  string
	err     error
	gotDir  string
	gotName string
	gotArgs []string
}

func (m *subtreeMockRunner) Run(_ context.Context, opts execx.RunOptions, name string, args ...string) (execx.Result, error) {
	m.gotDir = opts.Dir
	m.gotName = name
	m.gotArgs = append([]string(nil), args...)
	if m.err != nil {
		return execx.Result{}, m.err
	}
	return execx.Result{Stdout: m.stdout}, nil
}

func TestDetectAndSyncRealGitRepo(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		// Skip this real-git integration test when the host omits the git binary.
		t.Skip("git binary not available")
	}

	ctx := context.Background()
	runner := execx.NewOSRunner()
	runGit := func(dir string, args ...string) {
		t.Helper()
		fullArgs := append([]string{"-c", "user.name=Test", "-c", "user.email=test@example.com"}, args...)
		res, err := runner.Run(ctx, execx.RunOptions{Dir: dir}, "git", fullArgs...)
		if err != nil {
			t.Fatalf("git %v in %s failed: %v\nstdout: %s\nstderr: %s", args, dir, err, res.Stdout, res.Stderr)
		}
	}

	base := t.TempDir()
	bareDir := filepath.Join(base, "origin.git")
	producerDir := filepath.Join(base, "producer")
	consumerDir := filepath.Join(base, "consumer")

	runGit(base, "init", "--bare", "--initial-branch=main", bareDir)
	runGit(base, "clone", bareDir, producerDir)
	runGit(producerDir, "checkout", "-B", "main")

	if err := os.WriteFile(filepath.Join(producerDir, "README.md"), []byte("initial\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(producerDir, "add", "README.md")
	runGit(producerDir, "commit", "-m", "initial commit")
	runGit(producerDir, "push", "-u", "origin", "main")

	runGit(base, "clone", "--branch", "main", bareDir, consumerDir)
	if got := Detect(consumerDir); got != KindGit {
		t.Fatalf("Detect(%s) = %q, want %q", consumerDir, got, KindGit)
	}

	// Up-to-date sync reports no changes.
	noopRes, err := Sync(ctx, runner, consumerDir, "main", false)
	if err != nil {
		t.Fatalf("Sync no-op failed: %v", err)
	}
	if noopRes.VCS != KindGit || noopRes.AnyChanged || noopRes.GoChanged || noopRes.BeforeRev != noopRes.AfterRev {
		t.Fatalf("unexpected no-op sync result: %+v", noopRes)
	}

	// Push a Go source change from producer and verify Sync detects it.
	if err := os.MkdirAll(filepath.Join(producerDir, "internal", "cli"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(producerDir, "internal", "cli", "cli.go"), []byte("package cli\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(producerDir, "add", "internal/cli/cli.go")
	runGit(producerDir, "commit", "-m", "add go file")
	runGit(producerDir, "push", "origin", "main")

	updatedRes, err := Sync(ctx, runner, consumerDir, "main", false)
	if err != nil {
		t.Fatalf("Sync update failed: %v", err)
	}
	if updatedRes.VCS != KindGit || !updatedRes.AnyChanged || !updatedRes.GoChanged || updatedRes.BeforeRev == updatedRes.AfterRev {
		t.Fatalf("unexpected updated sync result: %+v", updatedRes)
	}

	// Dirty working tree fails when allowDirty is false.
	if err := os.WriteFile(filepath.Join(consumerDir, "README.md"), []byte("dirty\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Sync(ctx, runner, consumerDir, "main", false); err == nil || !strings.Contains(err.Error(), "dirty") {
		t.Fatalf("expected dirty working tree error, got %v", err)
	}
}
