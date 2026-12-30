package updater

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/podctl/podctl/internal/config"
	"github.com/podctl/podctl/internal/execx"
)

func TestStreamBuildContextTar(t *testing.T) {
	ctxDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ctxDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ctxDir, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ctxDir, "cmd"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ctxDir, "cmd", "main.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("cmd/main.go", filepath.Join(ctxDir, "link.go")); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	cf := []byte("FROM scratch\nCOPY . .\n")
	if err := streamBuildContextTar(context.Background(), &buf, ctxDir, cf); err != nil {
		t.Fatalf("streamBuildContextTar: %v", err)
	}

	tr := tar.NewReader(&buf)
	found := make(map[string]string)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("tar next: %v", err)
		}
		if strings.HasPrefix(hdr.Name, ".git") {
			t.Fatalf("expected .git skipped, saw %q", hdr.Name)
		}
		body, err := io.ReadAll(tr)
		if err != nil {
			t.Fatalf("read tar entry %s: %v", hdr.Name, err)
		}
		found[hdr.Name] = string(body)
	}
	if found[tarContainerfileName] != string(cf) {
		t.Fatalf("missing or mismatched containerfile entry: %q", found[tarContainerfileName])
	}
	if found["cmd/main.go"] != "package main\n" {
		t.Fatalf("missing cmd/main.go entry: %q", found["cmd/main.go"])
	}
	if _, ok := found["link.go"]; !ok {
		t.Fatal("expected valid relative symlink link.go in archive")
	}

	// Symlink escaping contextDir must be rejected.
	if err := os.Symlink("../../etc/passwd", filepath.Join(ctxDir, "escape")); err != nil {
		t.Fatal(err)
	}
	buf.Reset()
	if err := streamBuildContextTar(context.Background(), &buf, ctxDir, cf); err == nil || !strings.Contains(err.Error(), "escapes") {
		t.Fatalf("expected symlink escape error, got %v", err)
	}
}

func TestStreamBuildContextTarRejectsReservedContainerfile(t *testing.T) {
	ctxDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(ctxDir, tarContainerfileName), []byte("FROM scratch\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	err := streamBuildContextTar(context.Background(), &buf, ctxDir, []byte("FROM scratch\n"))
	if err == nil || !strings.Contains(err.Error(), "reserved file") {
		t.Fatalf("expected reserved file error, got %v", err)
	}
}

func TestStreamBuildContextTarRejectsChainedSymlinkEscape(t *testing.T) {
	ctxDir := t.TempDir()
	subDir := filepath.Join(ctxDir, "sub")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("..", filepath.Join(subDir, "up")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("sub/up/../../etc/passwd", filepath.Join(ctxDir, "escape")); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	err := streamBuildContextTar(context.Background(), &buf, ctxDir, []byte("FROM scratch\n"))
	if err == nil || !strings.Contains(err.Error(), "escapes") {
		t.Fatalf("expected chained symlink escape error, got %v", err)
	}
}

func TestStreamBuildContextTarRejectsFIFOWithoutHanging(t *testing.T) {
	ctxDir := t.TempDir()
	fifoPath := filepath.Join(ctxDir, "pipe")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatal(err)
	}

	// Verify the direct FIFO walk path rejects without hanging.
	var buf bytes.Buffer
	err := streamBuildContextTar(context.Background(), &buf, ctxDir, []byte("FROM scratch\n"))
	if err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("expected non-regular file error from tar stream, got %v", err)
	}

	// Verify openRegularBuildFile fails fast with O_NONBLOCK when a regular file is swapped with a FIFO.
	f, _, openErr := openRegularBuildFile(fifoPath, "pipe")
	if f != nil {
		if closeErr := f.Close(); closeErr != nil {
			t.Fatalf("close unexpected file: %v", closeErr)
		}
	}
	if openErr == nil || !strings.Contains(openErr.Error(), "not a regular file") {
		t.Fatalf("expected non-regular file error from openRegularBuildFile, got %v", openErr)
	}
}

func TestResolveSourceRepoContextRejectsParentTraversal(t *testing.T) {
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	runner := &sourceBuildMockRunner{rev: "abcdef123456"}

	traversalRepo := filepath.Join(repo, "sub") + "/.."
	if _, _, err := resolveSourceRepoContext(context.Background(), runner, traversalRepo, "", "main", false, true); err == nil || !strings.Contains(err.Error(), "parent traversal") {
		t.Fatalf("expected parent traversal error for repo path, got %v", err)
	}

	if _, _, err := resolveSourceRepoContext(context.Background(), runner, repo, "sub/..", "main", false, true); err == nil || !strings.Contains(err.Error(), "parent traversal") {
		t.Fatalf("expected parent traversal error for subdir, got %v", err)
	}
}

type sourceBuildMockRunner struct {
	calls              []string
	rev                string
	imageID            string
	receivedTarLen     int
	stateFiles         map[string][]byte
	pullCalled         bool
	failFirstRestart   bool
	restartCount       int
	taggedFrom         string
	taggedTo           string
	buildErrOnReadFail error
	subtreeLogs        map[string]string
	lastBuildArgs      []string
}

func (m *sourceBuildMockRunner) LookPath(file string) (string, error) { return "/usr/bin/" + file, nil }

func (m *sourceBuildMockRunner) Run(_ context.Context, _ execx.RunOptions, name string, args ...string) (execx.Result, error) {
	m.calls = append(m.calls, name+" "+strings.Join(args, " "))
	if name == "git" && len(args) > 0 {
		switch args[0] {
		case "status":
			return execx.Result{Stdout: ""}, nil
		case "rev-parse":
			return execx.Result{Stdout: m.rev + "\n"}, nil
		case "pull":
			m.pullCalled = true
			return execx.Result{}, nil
		case "diff":
			return execx.Result{}, nil
		case "log":
			for i, a := range args {
				if a == "--" && i+1 < len(args) {
					key := strings.Join(args[i+1:], ",")
					return execx.Result{Stdout: m.subtreeLogs[key]}, nil
				}
			}
			return execx.Result{}, nil
		}
	}
	return execx.Result{}, nil
}

func (m *sourceBuildMockRunner) RunAsUser(_ context.Context, _ execx.TargetUser, opts execx.RunOptions, name string, args ...string) (execx.Result, error) {
	m.calls = append(m.calls, name+" "+strings.Join(args, " "))
	if name == "podman" && len(args) > 0 {
		switch args[0] {
		case "build":
			m.lastBuildArgs = append([]string(nil), args...)
			if opts.Stdin != nil {
				data, err := io.ReadAll(opts.Stdin)
				if err != nil {
					if m.buildErrOnReadFail != nil {
						return execx.Result{ExitCode: 125}, m.buildErrOnReadFail
					}
					return execx.Result{ExitCode: 1}, err
				}
				m.receivedTarLen = len(data)
			}
			m.imageID = "sha256:newsourceimage"
			return execx.Result{}, nil
		case "tag":
			if len(args) >= 3 {
				m.taggedFrom = args[1]
				m.taggedTo = args[2]
				m.imageID = args[1]
			}
			return execx.Result{}, nil
		case "image":
			if m.imageID == "" {
				return execx.Result{ExitCode: 125}, io.EOF
			}
			return execx.Result{Stdout: m.imageID + "\n"}, nil
		}
	}
	if name == "systemctl" {
		for _, a := range args {
			if a == "restart" {
				m.restartCount++
				if m.failFirstRestart && m.restartCount == 1 {
					return execx.Result{ExitCode: 1}, errors.New("restart failed")
				}
			}
		}
		return execx.Result{}, nil
	}
	if name == "bash" && opts.Stdin != nil {
		data, err := io.ReadAll(opts.Stdin)
		if err != nil {
			return execx.Result{ExitCode: 1}, err
		}
		if len(args) >= 4 {
			dst := args[3]
			m.stateFiles[dst] = data
			if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
				return execx.Result{ExitCode: 1}, err
			}
			if err := os.WriteFile(dst, data, 0o600); err != nil {
				return execx.Result{ExitCode: 1}, err
			}
		}
		return execx.Result{}, nil
	}
	return execx.Result{}, nil
}

func TestUpdateStackSourceBuild(t *testing.T) {
	srcRepo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(srcRepo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(srcRepo, "server"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcRepo, "server", "go.mod"), []byte("module test\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	stackDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(stackDir, "pm-server.containerfile"), []byte("FROM scratch\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	stateDir := t.TempDir()
	homeDir := t.TempDir()

	st := &config.Stack{
		Name: "pm",
		Dir:  stackDir,
		Update: config.UpdateSpec{
			Mode:       "delayed",
			MinAgeDays: 7,
			Builds: []config.UpdateBuildSpec{{
				Containerfile: "pm-server.containerfile",
				LocalImage:    "localhost/phonemon-server:latest",
				Service:       "pm-pm.service",
				SourceRepoVar: "phone_mon_repo",
				SourceSubdir:  "server",
				SourceBranch:  "main",
				SourcePull:    true,
			}},
		},
	}
	user := execx.TargetUser{Name: "pm", UID: 1003, GID: 1003, Home: homeDir}
	runner := &sourceBuildMockRunner{
		rev:        "abcdef1234567890",
		stateFiles: make(map[string][]byte),
	}
	var out bytes.Buffer
	upd := &Updater{
		Runner: runner,
		Now:    func() time.Time { return time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC) },
		Out:    &out,
	}

	// Dry-run checks HEAD without pulling or building.
	dryRes, err := upd.UpdateStack(context.Background(), st, user, Options{
		DryRun:   true,
		StateDir: stateDir,
		HostVars: map[string]string{"phone_mon_repo": srcRepo},
	})
	if err != nil {
		t.Fatalf("dry-run source build failed: %v", err)
	}
	if len(dryRes) != 1 || dryRes[0].Action != "would-update" || runner.pullCalled {
		t.Fatalf("unexpected dry-run result: %+v (pullCalled=%v)", dryRes, runner.pullCalled)
	}

	// Real run pulls, streams tar build context, restarts service, and saves state.
	res, err := upd.UpdateStack(context.Background(), st, user, Options{
		StateDir: stateDir,
		HostVars: map[string]string{"phone_mon_repo": srcRepo},
	})
	if err != nil {
		t.Fatalf("source build failed: %v", err)
	}
	if len(res) != 1 || res[0].Action != "updated" || !runner.pullCalled || runner.receivedTarLen == 0 {
		t.Fatalf("unexpected build result: %+v (pullCalled=%v tarLen=%d)", res, runner.pullCalled, runner.receivedTarLen)
	}

	// Second run on the same commit is up-to-date.
	res2, err := upd.UpdateStack(context.Background(), st, user, Options{
		StateDir: stateDir,
		Force:    true,
		HostVars: map[string]string{"phone_mon_repo": srcRepo},
	})
	if err != nil {
		t.Fatalf("second source build check failed: %v", err)
	}
	if len(res2) != 1 || res2[0].Action != "up-to-date" {
		t.Fatalf("expected up-to-date on same commit, got %+v", res2)
	}
}

func TestUpdateStackSourceBuildRollbackOnRestartFailure(t *testing.T) {
	srcRepo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(srcRepo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(srcRepo, "server"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcRepo, "server", "go.mod"), []byte("module test\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	stackDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(stackDir, "pm-server.containerfile"), []byte("FROM scratch\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	st := &config.Stack{
		Name: "pm",
		Dir:  stackDir,
		Update: config.UpdateSpec{
			Mode:       "delayed",
			MinAgeDays: 7,
			Builds: []config.UpdateBuildSpec{{
				Containerfile: "pm-server.containerfile",
				LocalImage:    "localhost/phonemon-server:latest",
				Service:       "pm-pm.service",
				SourceRepoVar: "phone_mon_repo",
				SourceSubdir:  "server",
			}},
		},
	}
	user := execx.TargetUser{Name: "pm", UID: 1003, GID: 1003, Home: t.TempDir()}
	runner := &sourceBuildMockRunner{
		rev:              "1111222233334444",
		imageID:          "sha256:previmage",
		stateFiles:       make(map[string][]byte),
		failFirstRestart: true,
	}
	upd := &Updater{
		Runner: runner,
		Now:    func() time.Time { return time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC) },
		Out:    io.Discard,
	}

	res, err := upd.UpdateStack(context.Background(), st, user, Options{
		StateDir: t.TempDir(),
		HostVars: map[string]string{"phone_mon_repo": srcRepo},
	})
	if err == nil {
		t.Fatal("expected restart failure error")
	}
	if len(res) != 1 || res[0].Action != "rolled-back" {
		t.Fatalf("expected rolled-back action, got %+v", res)
	}
	if runner.taggedFrom != "sha256:previmage" || runner.taggedTo != "localhost/phonemon-server:latest" {
		t.Fatalf("expected rollback tag from previmage to local image, got %q -> %q", runner.taggedFrom, runner.taggedTo)
	}
	if runner.restartCount != 2 {
		t.Fatalf("expected 2 restart calls (update + rollback), got %d", runner.restartCount)
	}
}

func TestUpdateStackSourceBuildMissingHostVar(t *testing.T) {
	st := &config.Stack{
		Name: "pm",
		Dir:  t.TempDir(),
		Update: config.UpdateSpec{
			Mode:       "delayed",
			MinAgeDays: 7,
			Builds: []config.UpdateBuildSpec{{
				Containerfile: "pm-server.containerfile",
				LocalImage:    "localhost/phonemon-server:latest",
				Service:       "pm-pm.service",
				SourceRepoVar: "phone_mon_repo",
			}},
		},
	}
	user := execx.TargetUser{Name: "pm", UID: 1003, GID: 1003, Home: t.TempDir()}
	upd := &Updater{
		Runner: &sourceBuildMockRunner{stateFiles: make(map[string][]byte)},
		Now:    func() time.Time { return time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC) },
		Out:    io.Discard,
	}

	res, err := upd.UpdateStack(context.Background(), st, user, Options{
		StateDir: t.TempDir(),
		HostVars: map[string]string{},
	})
	if err == nil || !strings.Contains(err.Error(), "missing host var") {
		t.Fatalf("expected missing host var error, got %v", err)
	}
	if len(res) != 1 || res[0].Action != "error" {
		t.Fatalf("expected error action, got %+v", res)
	}
}

func TestUpdateStackSourceBuildPropagatesTarErrorWithNonZeroPodmanBuild(t *testing.T) {
	srcRepo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(srcRepo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(srcRepo, "server"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../etc/passwd", filepath.Join(srcRepo, "server", "escape")); err != nil {
		t.Fatal(err)
	}

	stackDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(stackDir, "pm-server.containerfile"), []byte("FROM scratch\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	st := &config.Stack{
		Name: "pm",
		Dir:  stackDir,
		Update: config.UpdateSpec{
			Mode:       "delayed",
			MinAgeDays: 7,
			Builds: []config.UpdateBuildSpec{{
				Containerfile: "pm-server.containerfile",
				LocalImage:    "localhost/phonemon-server:latest",
				Service:       "pm-pm.service",
				SourceRepoVar: "phone_mon_repo",
				SourceSubdir:  "server",
			}},
		},
	}
	user := execx.TargetUser{Name: "pm", UID: 1003, GID: 1003, Home: t.TempDir()}
	runner := &sourceBuildMockRunner{
		rev:                "abcdef1234567890",
		stateFiles:         make(map[string][]byte),
		buildErrOnReadFail: errors.New("exit status 125"),
	}
	upd := &Updater{
		Runner: runner,
		Now:    func() time.Time { return time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC) },
		Out:    io.Discard,
	}

	res, err := upd.UpdateStack(context.Background(), st, user, Options{
		StateDir: t.TempDir(),
		HostVars: map[string]string{"phone_mon_repo": srcRepo},
	})
	if err == nil {
		t.Fatal("expected tar streaming error")
	}
	if !strings.Contains(err.Error(), "stream build context") || !strings.Contains(err.Error(), "escapes") || !strings.Contains(err.Error(), "podman build") {
		t.Fatalf("expected propagated tar error with podman build error, got %v", err)
	}
	if len(res) != 1 || res[0].Action != "error" {
		t.Fatalf("expected error action, got %+v", res)
	}
}

type secretStageMockRunner struct {
	secrets           map[string]string
	files             map[string][]byte
	removed           []string
	removeErr         error
	removeHadDeadline bool
	removeCtxErr      error
}

func (m *secretStageMockRunner) LookPath(file string) (string, error) { return "/usr/bin/" + file, nil }

func (m *secretStageMockRunner) Run(ctx context.Context, opts execx.RunOptions, name string, args ...string) (execx.Result, error) {
	return m.RunAsUser(ctx, execx.TargetUser{}, opts, name, args...)
}

func (m *secretStageMockRunner) RunAsUser(ctx context.Context, _ execx.TargetUser, opts execx.RunOptions, name string, args ...string) (execx.Result, error) {
	if name == "podman" && len(args) >= 6 && args[0] == "secret" && args[1] == "inspect" {
		secName := args[len(args)-1]
		val, ok := m.secrets[secName]
		if !ok {
			return execx.Result{ExitCode: 125}, errors.New("no such secret")
		}
		return execx.Result{Stdout: val + "\n"}, nil
	}
	if name == "rm" && len(args) > 0 {
		dst := args[len(args)-1]
		m.removed = append(m.removed, dst)
		if _, ok := ctx.Deadline(); ok {
			m.removeHadDeadline = true
		}
		m.removeCtxErr = ctx.Err()
		if m.removeErr != nil {
			return execx.Result{ExitCode: 1}, m.removeErr
		}
		delete(m.files, dst)
		if err := os.Remove(dst); err != nil && !errors.Is(err, os.ErrNotExist) {
			return execx.Result{ExitCode: 1}, err
		}
		return execx.Result{}, nil
	}
	if (name == "bash" || name == "sh") && len(args) >= 3 && args[0] == "-c" {
		if opts.Stdin != nil && len(args) >= 4 {
			data, err := io.ReadAll(opts.Stdin)
			if err != nil {
				return execx.Result{ExitCode: 1}, err
			}
			dst := args[3]
			m.files[dst] = data
			if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
				return execx.Result{ExitCode: 1}, err
			}
			if err := os.WriteFile(dst, data, 0o600); err != nil {
				return execx.Result{ExitCode: 1}, err
			}
			return execx.Result{}, nil
		}
	}
	return execx.Result{}, nil
}

func TestStageBuildSecrets(t *testing.T) {
	tmp := t.TempDir()
	ksPath := filepath.Join(tmp, "release.keystore")
	if err := os.WriteFile(ksPath, []byte("keystore-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}

	runner := &secretStageMockRunner{
		secrets: map[string]string{"pm_android_keystore_pass": "super-secret"},
		files:   make(map[string][]byte),
	}
	var out bytes.Buffer
	upd := &Updater{Runner: runner, Out: &out}
	user := execx.TargetUser{Name: "pm", UID: 1003, GID: 1003, Home: tmp}
	stateDir := filepath.Join(tmp, "state")

	build := config.UpdateBuildSpec{
		BuildSecrets: []config.UpdateBuildSecretSpec{
			{ID: "android_keystore_pass", Secret: "pm_android_keystore_pass"},
		},
		BuildSecretFiles: []config.UpdateBuildSecretFileSpec{
			{ID: "android_keystore", HostVar: "android_keystore_path"},
		},
	}

	args, cleanup, err := upd.stageBuildSecrets(context.Background(), user, stateDir, build, map[string]string{
		"android_keystore_path": ksPath,
	})
	if err != nil {
		t.Fatalf("stageBuildSecrets failed: %v", err)
	}
	if len(args) != 4 {
		t.Fatalf("expected 4 --secret args, got %v", args)
	}
	passDst := filepath.Join(stateDir, "build-secrets", "android_keystore_pass")
	ksDst := filepath.Join(stateDir, "build-secrets", "android_keystore")
	if string(runner.files[passDst]) != "super-secret" {
		t.Fatalf("unexpected staged secret content: %q", string(runner.files[passDst]))
	}
	if string(runner.files[ksDst]) != "keystore-bytes" {
		t.Fatalf("unexpected staged keystore content: %q", string(runner.files[ksDst]))
	}

	cleanup()
	if len(runner.files) != 0 || len(runner.removed) != 2 {
		t.Fatalf("expected cleanup to remove both staged files, remaining=%v removed=%v", runner.files, runner.removed)
	}

	// Symlink keystore file must be rejected.
	linkPath := filepath.Join(tmp, "link.keystore")
	if err := os.Symlink(ksPath, linkPath); err != nil {
		t.Fatal(err)
	}
	if _, _, err := upd.stageBuildSecrets(context.Background(), user, stateDir, build, map[string]string{
		"android_keystore_path": linkPath,
	}); err == nil {
		t.Fatal("expected symlink build secret file to be rejected")
	}

	// Parent traversal in build secret file path must be rejected before cleaning.
	traversalPath := filepath.Join(tmp, "sub", "..", "release.keystore")
	if _, _, err := upd.stageBuildSecrets(context.Background(), user, stateDir, build, map[string]string{
		"android_keystore_path": tmp + "/sub/../release.keystore",
	}); err == nil || !strings.Contains(err.Error(), "parent traversal") {
		t.Fatalf("expected parent traversal error for %s, got %v", traversalPath, err)
	}
}

func TestStageBuildSecretsCleanupLogsWarningAndDetachesCancel(t *testing.T) {
	tmp := t.TempDir()
	runner := &secretStageMockRunner{
		secrets:   map[string]string{"sec": "val"},
		files:     make(map[string][]byte),
		removeErr: errors.New("rm failed"),
	}
	var out bytes.Buffer
	upd := &Updater{Runner: runner, Out: &out}
	user := execx.TargetUser{Name: "pm", UID: 1003, GID: 1003, Home: tmp}
	stateDir := filepath.Join(tmp, "state")
	build := config.UpdateBuildSpec{
		BuildSecrets: []config.UpdateBuildSecretSpec{{ID: "sec_id", Secret: "sec"}},
	}

	ctx, cancel := context.WithCancel(context.Background())
	_, cleanup, err := upd.stageBuildSecrets(ctx, user, stateDir, build, nil)
	if err != nil {
		t.Fatalf("stageBuildSecrets failed: %v", err)
	}
	cancel()
	cleanup()

	if !runner.removeHadDeadline {
		t.Fatal("expected cleanup context to carry a timeout deadline")
	}
	if runner.removeCtxErr != nil {
		t.Fatalf("expected cleanup context to detach parent cancellation, got %v", runner.removeCtxErr)
	}
	if !strings.Contains(out.String(), "[WARN] Cannot remove staged build secret") {
		t.Fatalf("expected warning log on cleanup failure, got %q", out.String())
	}
}

func TestStageBuildSecretsWarnsOnPermissiveHostFile(t *testing.T) {
	tmp := t.TempDir()
	permissivePath := filepath.Join(tmp, "wide.keystore")
	if err := os.WriteFile(permissivePath, []byte("secret-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(permissivePath, 0o644); err != nil {
		t.Fatal(err)
	}
	strictPath := filepath.Join(tmp, "strict.keystore")
	if err := os.WriteFile(strictPath, []byte("secret-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}

	user := execx.TargetUser{Name: "pm", UID: 1003, GID: 1003, Home: tmp}
	stateDir := filepath.Join(tmp, "state")
	build := config.UpdateBuildSpec{
		BuildSecretFiles: []config.UpdateBuildSecretFileSpec{
			{ID: "android_keystore", HostVar: "android_keystore_path"},
		},
	}

	var warnOut bytes.Buffer
	updWarn := &Updater{
		Runner: &secretStageMockRunner{files: make(map[string][]byte)},
		Out:    &warnOut,
	}
	_, cleanupWarn, err := updWarn.stageBuildSecrets(context.Background(), user, stateDir, build, map[string]string{
		"android_keystore_path": permissivePath,
	})
	if err != nil {
		t.Fatalf("stageBuildSecrets permissive failed: %v", err)
	}
	cleanupWarn()
	if !strings.Contains(warnOut.String(), "[WARN]") || !strings.Contains(warnOut.String(), "0644") {
		t.Fatalf("expected [WARN] with mode 0644, got %q", warnOut.String())
	}

	var strictOut bytes.Buffer
	updStrict := &Updater{
		Runner: &secretStageMockRunner{files: make(map[string][]byte)},
		Out:    &strictOut,
	}
	_, cleanupStrict, err := updStrict.stageBuildSecrets(context.Background(), user, stateDir, build, map[string]string{
		"android_keystore_path": strictPath,
	})
	if err != nil {
		t.Fatalf("stageBuildSecrets strict failed: %v", err)
	}
	cleanupStrict()
	if strings.Contains(strictOut.String(), "[WARN]") {
		t.Fatalf("unexpected [WARN] for 0600 file: %q", strictOut.String())
	}
}

func TestUpdateStackSourceBuildSubtreeVersions(t *testing.T) {
	srcRepo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(srcRepo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(srcRepo, "server"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcRepo, "server", "main.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	stackDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(stackDir, "pm-server.containerfile"), []byte("FROM scratch\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	stateDir := t.TempDir()
	homeDir := t.TempDir()

	st := &config.Stack{
		Name: "pm",
		Dir:  stackDir,
		Update: config.UpdateSpec{
			Mode:       "delayed",
			MinAgeDays: 7,
			Builds: []config.UpdateBuildSpec{{
				Containerfile: "pm-server.containerfile",
				LocalImage:    "localhost/phonemon-server:latest",
				Service:       "pm-pm.service",
				SourceRepoVar: "phone_mon_repo",
				SubtreeVersions: []config.UpdateSubtreeVersionSpec{
					{BuildArg: "SERVER_VERSION", Paths: []string{"server"}},
					{BuildArg: "ANDROID_VERSION", Paths: []string{"android"}},
				},
			}},
		},
	}

	tsServer := time.Date(2026, 12, 24, 15, 30, 0, 0, time.UTC).Unix()
	tsAndroid := time.Date(2026, 12, 25, 9, 15, 0, 0, time.UTC).Unix()
	tsLinux := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC).Unix()
	runner := &sourceBuildMockRunner{
		rev:        "abcdef1234567890",
		stateFiles: make(map[string][]byte),
		subtreeLogs: map[string]string{
			"server":  fmt.Sprintf("%d abcdef1234567890\n", tsServer),
			"android": fmt.Sprintf("%d 1234567890abcdef\n", tsAndroid),
		},
	}

	wantServerVer := "2026.12.24_1530-abcdef1"
	wantAndroidVer := "2026.12.25_0915-1234567"

	user := execx.TargetUser{Name: "pm", UID: 1003, GID: 1003, Home: homeDir}
	upd := &Updater{
		Runner: runner,
		Now:    func() time.Time { return time.Date(2026, 12, 26, 0, 0, 0, 0, time.UTC) },
		Out:    io.Discard,
	}

	res, err := upd.UpdateStack(context.Background(), st, user, Options{
		StateDir: stateDir,
		HostVars: map[string]string{"phone_mon_repo": srcRepo},
	})
	if err != nil {
		t.Fatalf("UpdateStack failed: %v", err)
	}
	if len(res) != 1 || res[0].Action != "updated" {
		t.Fatalf("unexpected result: %+v", res)
	}

	joinedArgs := strings.Join(runner.lastBuildArgs, " ")
	for _, wantArg := range []string{
		"--build-arg SOURCE_COMMIT=abcdef1",
		"--build-arg BUILD_VERSION=2026.12.26_0000-abcdef1",
		"--build-arg SERVER_VERSION=" + wantServerVer,
		"--build-arg ANDROID_VERSION=" + wantAndroidVer,
	} {
		if !strings.Contains(joinedArgs, wantArg) {
			t.Fatalf("podman build args %q missing %q", joinedArgs, wantArg)
		}
	}
	if !strings.Contains(res[0].Digest, "sub:SERVER_VERSION="+wantServerVer) ||
		!strings.Contains(res[0].Digest, "sub:ANDROID_VERSION="+wantAndroidVer) {
		t.Fatalf("digest %q missing subtree version parts", res[0].Digest)
	}

	// Second run on unchanged subtree_versions is up-to-date.
	res2, err := upd.UpdateStack(context.Background(), st, user, Options{
		StateDir: stateDir,
		Force:    true,
		HostVars: map[string]string{"phone_mon_repo": srcRepo},
	})
	if err != nil {
		t.Fatalf("second UpdateStack failed: %v", err)
	}
	if len(res2) != 1 || res2[0].Action != "up-to-date" {
		t.Fatalf("expected up-to-date on unchanged subtree_versions, got %+v", res2)
	}

	// Editing subtree_versions (even with identical repo HEAD commit) invalidates fingerprint and triggers rebuild.
	st.Update.Builds[0].SubtreeVersions = append(st.Update.Builds[0].SubtreeVersions, config.UpdateSubtreeVersionSpec{
		BuildArg: "LINUX_VERSION",
		Paths:    []string{"desktop", "install-linux.sh"},
	})
	runner.subtreeLogs["desktop,install-linux.sh"] = fmt.Sprintf("%d fedcba0987654321\n", tsLinux)
	wantLinuxVer := "2026.12.25_1200-fedcba0"

	res3, err := upd.UpdateStack(context.Background(), st, user, Options{
		StateDir: stateDir,
		Force:    true,
		HostVars: map[string]string{"phone_mon_repo": srcRepo},
	})
	if err != nil {
		t.Fatalf("third UpdateStack failed: %v", err)
	}
	if len(res3) != 1 || res3[0].Action != "updated" {
		t.Fatalf("expected rebuild when subtree_versions changes, got %+v", res3)
	}
	if !strings.Contains(res3[0].Digest, "sub:LINUX_VERSION="+wantLinuxVer) {
		t.Fatalf("digest %q missing updated subtree version", res3[0].Digest)
	}
	if !strings.Contains(strings.Join(runner.lastBuildArgs, " "), "--build-arg LINUX_VERSION="+wantLinuxVer) {
		t.Fatalf("podman build args %v missing LINUX_VERSION", runner.lastBuildArgs)
	}
}
