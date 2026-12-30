package fsutil

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/podctl/podctl/internal/execx"
)

type mockRunner struct {
	calls []string
	stdin string
}

func (m *mockRunner) LookPath(file string) (string, error) { return "/usr/bin/" + file, nil }

func (m *mockRunner) Run(_ context.Context, opts execx.RunOptions, name string, args ...string) (execx.Result, error) {
	m.calls = append(m.calls, name+" "+strings.Join(args, " "))
	if opts.Stdin != nil {
		b, err := io.ReadAll(opts.Stdin)
		if err != nil {
			return execx.Result{ExitCode: 1}, err
		}
		m.stdin = string(b)
	}
	return execx.Result{}, nil
}

func (m *mockRunner) RunAsUser(ctx context.Context, _ execx.TargetUser, opts execx.RunOptions, name string, args ...string) (execx.Result, error) {
	return m.Run(ctx, opts, name, args...)
}

func TestValidateNoSymlinkAncestors(t *testing.T) {
	tmp := t.TempDir()
	realDir := filepath.Join(tmp, "real")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(tmp, "link")
	if err := os.Symlink(realDir, linkPath); err != nil {
		t.Fatal(err)
	}
	regularFile := filepath.Join(tmp, "file")
	if err := os.WriteFile(regularFile, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name    string
		path    string
		wantErr bool
	}{
		{"valid existing dir", realDir, false},
		{"valid nested new dir", filepath.Join(realDir, "a", "b"), false},
		{"relative path rejected", "relative/path", true},
		{"traversal rejected", realDir + "/../real", true},
		{"symlink ancestor rejected", filepath.Join(linkPath, "child"), true},
		{"file as ancestor rejected", filepath.Join(regularFile, "child"), true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateNoSymlinkAncestors(tc.path)
			if (err != nil) != tc.wantErr {
				t.Fatalf("ValidateNoSymlinkAncestors(%q) err=%v, wantErr=%v", tc.path, err, tc.wantErr)
			}
		})
	}
}

func TestValidateTargetHome(t *testing.T) {
	tmp := t.TempDir()
	if err := ValidateTargetHome(tmp); err != nil {
		t.Fatalf("expected valid home %s, got %v", tmp, err)
	}
	for _, bad := range []string{"", "/", "//", "home/vw", "/home/my user", "/home/vw%s", `/home/vw"bad`} {
		if err := ValidateTargetHome(bad); err == nil {
			t.Fatalf("expected error for invalid home %q", bad)
		}
	}
}

func TestReadFileNoFollowLimited(t *testing.T) {
	tmp := t.TempDir()
	regPath := filepath.Join(tmp, "data.txt")
	if err := os.WriteFile(regPath, []byte("abcdef"), 0o640); err != nil {
		t.Fatal(err)
	}

	// Normal read and exact size-limit read.
	data, perm, exists, err := ReadFileNoFollowLimited(regPath, 10)
	if err != nil || !exists || string(data) != "abcdef" || perm != 0o640 {
		t.Fatalf("normal read: data=%q perm=%o exists=%v err=%v", data, perm, exists, err)
	}
	data, perm, exists, err = ReadFileNoFollowLimited(regPath, 6)
	if err != nil || !exists || string(data) != "abcdef" || perm != 0o640 {
		t.Fatalf("exact limit read: data=%q perm=%o exists=%v err=%v", data, perm, exists, err)
	}

	// Missing file and missing ancestor directory return exists=false, err=nil.
	data, perm, exists, err = ReadFileNoFollowLimited(filepath.Join(tmp, "missing.txt"), 10)
	if err != nil || exists || data != nil || perm != 0 {
		t.Fatalf("missing read: data=%v perm=%o exists=%v err=%v", data, perm, exists, err)
	}
	data, perm, exists, err = ReadFileNoFollowLimited(filepath.Join(tmp, "no-such-dir", "missing.txt"), 10)
	if err != nil || exists || data != nil || perm != 0 {
		t.Fatalf("missing ancestor read: data=%v perm=%o exists=%v err=%v", data, perm, exists, err)
	}

	// Oversized file fails with ErrFileTooLarge.
	if _, _, _, err := ReadFileNoFollowLimited(regPath, 5); !errors.Is(err, ErrFileTooLarge) {
		t.Fatalf("expected ErrFileTooLarge, got %v", err)
	}

	// Negative limit fails.
	if _, _, _, err := ReadFileNoFollowLimited(regPath, -1); err == nil {
		t.Fatal("expected error for negative maxBytes")
	}

	// Symlink leaf target fails.
	sym := filepath.Join(tmp, "sym")
	if err := os.Symlink(regPath, sym); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := ReadFileNoFollowLimited(sym, 10); err == nil {
		t.Fatal("expected error reading symlink")
	}

	// Directory target fails.
	realDir := filepath.Join(tmp, "real")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := ReadFileNoFollowLimited(realDir, 10); err == nil {
		t.Fatal("expected error reading directory")
	}

	// FIFO target fails without blocking.
	fifo := filepath.Join(tmp, "pipe")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := ReadFileNoFollowLimited(fifo, 10); err == nil {
		t.Fatal("expected error reading FIFO")
	}

	// Non-directory ancestor fails.
	if _, _, _, err := ReadFileNoFollowLimited(filepath.Join(regPath, "child"), 10); err == nil {
		t.Fatal("expected error for non-directory ancestor")
	}

	// Symlink ancestor fails directly and with parent traversal.
	insideReal := filepath.Join(realDir, "inside.txt")
	if err := os.WriteFile(insideReal, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(tmp, "linkdir")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := ReadFileNoFollowLimited(filepath.Join(linkDir, "inside.txt"), 10); err == nil {
		t.Fatal("expected error reading file through symlink ancestor")
	}
	if _, _, _, err := ReadFileNoFollowLimited(linkDir+"/../data.txt", 10); err == nil {
		t.Fatal("expected error for .. after symlink")
	}
}

func TestReadRegularFileLimited(t *testing.T) {
	tmp := t.TempDir()
	regPath := filepath.Join(tmp, "data.txt")
	if err := os.WriteFile(regPath, []byte("abcdef"), 0o640); err != nil {
		t.Fatal(err)
	}

	// Regular file normal read and exact size-limit read.
	data, err := ReadRegularFileLimited(regPath, 10)
	if err != nil || string(data) != "abcdef" {
		t.Fatalf("normal read: data=%q err=%v", data, err)
	}
	data, err = ReadRegularFileLimited(regPath, 6)
	if err != nil || string(data) != "abcdef" {
		t.Fatalf("exact limit read: data=%q err=%v", data, err)
	}

	// Symlink to regular file is followed and read.
	sym := filepath.Join(tmp, "sym.txt")
	if err := os.Symlink(regPath, sym); err != nil {
		t.Fatal(err)
	}
	data, err = ReadRegularFileLimited(sym, 10)
	if err != nil || string(data) != "abcdef" {
		t.Fatalf("symlink read: data=%q err=%v", data, err)
	}

	// Missing file returns os.ErrNotExist.
	if _, err := ReadRegularFileLimited(filepath.Join(tmp, "missing.txt"), 10); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected os.ErrNotExist, got %v", err)
	}

	// Oversized file fails with ErrFileTooLarge.
	if _, err := ReadRegularFileLimited(regPath, 5); !errors.Is(err, ErrFileTooLarge) {
		t.Fatalf("expected ErrFileTooLarge, got %v", err)
	}

	// Negative limit fails.
	if _, err := ReadRegularFileLimited(regPath, -1); err == nil {
		t.Fatal("expected error for negative maxBytes")
	}

	// Directory target fails.
	dirPath := filepath.Join(tmp, "subdir")
	if err := os.MkdirAll(dirPath, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadRegularFileLimited(dirPath, 10); err == nil {
		t.Fatal("expected error reading directory")
	}

	// FIFO target fails without blocking.
	fifo := filepath.Join(tmp, "pipe")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadRegularFileLimited(fifo, 10); err == nil {
		t.Fatal("expected error reading FIFO")
	}
}

func TestWriteFileAtomic(t *testing.T) {
	tmp := t.TempDir()
	dst := filepath.Join(tmp, "sub", "test.conf")

	changed, err := WriteFileAtomic(dst, []byte("v1\n"), 0o644)
	if err != nil || !changed {
		t.Fatalf("first write: changed=%v err=%v", changed, err)
	}

	// Corrupt permissions and verify unchanged write repairs mode.
	if err := os.Chmod(dst, 0o600); err != nil {
		t.Fatal(err)
	}
	changed, err = WriteFileAtomic(dst, []byte("v1\n"), 0o644)
	if err != nil || changed {
		t.Fatalf("unchanged write: changed=%v err=%v", changed, err)
	}
	info, err := os.Stat(dst)
	if err != nil || info.Mode().Perm() != 0o644 {
		t.Fatalf("expected mode 0644 repaired, got %v err=%v", info.Mode().Perm(), err)
	}

	// Symlink target must be rejected.
	sym := filepath.Join(tmp, "sym")
	if err := os.Symlink(dst, sym); err != nil {
		t.Fatal(err)
	}
	if _, err := WriteFileAtomic(sym, []byte("v2"), 0o644); err == nil {
		t.Fatal("expected error writing to symlink target")
	}

	// Directory target must be rejected.
	if _, err := WriteFileAtomic(filepath.Join(tmp, "sub"), []byte("v2"), 0o644); err == nil {
		t.Fatal("expected error writing to directory target")
	}

	// FIFO target must be rejected.
	fifo := filepath.Join(tmp, "atomic.fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := WriteFileAtomic(fifo, []byte("v2"), 0o644); err == nil {
		t.Fatal("expected error writing to FIFO target")
	}

	// Overwriting a larger file with smaller data succeeds.
	changed, err = WriteFileAtomic(dst, []byte("v"), 0o644)
	if err != nil || !changed {
		t.Fatalf("shrink overwrite: changed=%v err=%v", changed, err)
	}

	// Invalid paths rejected before filepath.Dir cleans them.
	realDir := filepath.Join(tmp, "realdir")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(tmp, "linkdir")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", "relative/file", tmp + "/", linkDir + "/..", linkDir + "/../escape"} {
		if _, err := WriteFileAtomic(bad, []byte("x"), 0o644); err == nil {
			t.Fatalf("expected error for invalid dst %q", bad)
		}
	}
}

func TestWriteAndRemoveFileAsUser(t *testing.T) {
	tmp := t.TempDir()
	rootUser := execx.TargetUser{Name: "root", UID: 0, GID: 0, Home: "/root"}
	nonRoot := execx.TargetUser{Name: "vw", UID: 1001, GID: 1001, Home: tmp}
	runner := &mockRunner{}

	// Root write and remove operate directly.
	rootDst := filepath.Join(tmp, "root.conf")
	changed, err := WriteFileAsUser(context.Background(), runner, rootUser, rootDst, []byte("root-data"), 0o600)
	if err != nil || !changed {
		t.Fatalf("root WriteFileAsUser: changed=%v err=%v", changed, err)
	}
	if err := RemoveFileAsUser(context.Background(), runner, rootUser, rootDst); err != nil {
		t.Fatalf("root RemoveFileAsUser: %v", err)
	}
	if _, err := os.Stat(rootDst); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected rootDst removed, got err=%v", err)
	}

	// Non-root new write streams content over stdin via runner.
	userDst := filepath.Join(tmp, "user.conf")
	changed, err = WriteFileAsUser(context.Background(), runner, nonRoot, userDst, []byte("user-data"), 0o640)
	if err != nil || !changed {
		t.Fatalf("non-root WriteFileAsUser new: changed=%v err=%v", changed, err)
	}
	if runner.stdin != "user-data" || len(runner.calls) != 1 || !strings.HasPrefix(runner.calls[0], "bash -c ") {
		t.Fatalf("unexpected runner state: calls=%v stdin=%q", runner.calls, runner.stdin)
	}

	// Non-root unchanged content and unchanged mode skips chmod.
	if err := os.WriteFile(userDst, []byte("user-data"), 0o640); err != nil {
		t.Fatal(err)
	}
	runner.calls = nil
	changed, err = WriteFileAsUser(context.Background(), runner, nonRoot, userDst, []byte("user-data"), 0o640)
	if err != nil || changed {
		t.Fatalf("non-root WriteFileAsUser unchanged mode: changed=%v err=%v", changed, err)
	}
	if len(runner.calls) != 0 {
		t.Fatalf("expected no runner calls when mode matches, got %v", runner.calls)
	}

	// Non-root unchanged content with changed mode runs chmod without rewriting.
	if err := os.Chmod(userDst, 0o600); err != nil {
		t.Fatal(err)
	}
	runner.calls = nil
	changed, err = WriteFileAsUser(context.Background(), runner, nonRoot, userDst, []byte("user-data"), 0o640)
	if err != nil || changed {
		t.Fatalf("non-root WriteFileAsUser unchanged: changed=%v err=%v", changed, err)
	}
	if len(runner.calls) != 1 || runner.calls[0] != "chmod 0640 -- "+userDst {
		t.Fatalf("expected chmod call, got %v", runner.calls)
	}

	// Non-root remove calls rm -f -- dst.
	runner.calls = nil
	if err := RemoveFileAsUser(context.Background(), runner, nonRoot, userDst); err != nil {
		t.Fatalf("non-root RemoveFileAsUser: %v", err)
	}
	if len(runner.calls) != 1 || runner.calls[0] != "rm -f -- "+userDst {
		t.Fatalf("expected rm call, got %v", runner.calls)
	}

	// Remove missing file is a no-op.
	if err := RemoveFileAsUser(context.Background(), runner, nonRoot, filepath.Join(tmp, "absent")); err != nil {
		t.Fatalf("RemoveFileAsUser missing: %v", err)
	}

	// Reject FIFO in both WriteFileAsUser and RemoveFileAsUser.
	fifo := filepath.Join(tmp, "user.fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := WriteFileAsUser(context.Background(), runner, nonRoot, fifo, []byte("x"), 0o600); err == nil {
		t.Fatal("expected WriteFileAsUser to reject FIFO")
	}
	if err := RemoveFileAsUser(context.Background(), runner, nonRoot, fifo); err == nil {
		t.Fatal("expected RemoveFileAsUser to reject FIFO")
	}
}

func TestSHA256Hex(t *testing.T) {
	cases := []struct {
		name string
		in   []byte
		want string
	}{
		{
			name: "nil input",
			in:   nil,
			want: "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
		},
		{
			name: "empty slice",
			in:   []byte(""),
			want: "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
		},
		{
			name: "abc vector",
			in:   []byte("abc"),
			want: "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad",
		},
		{
			name: "hello world newline",
			in:   []byte("hello world\n"),
			want: "a948904f2f0f479b8f8197694b30184b0d2ed1c1cd2a1ec0fb85d299a192a447",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := SHA256Hex(tc.in); got != tc.want {
				t.Fatalf("SHA256Hex(%q) = %s, want %s", tc.in, got, tc.want)
			}
		})
	}
}

type localBashRunner struct {
	mu            sync.Mutex
	calls         []string
	overrideStdin io.Reader
	startedPID    chan int
}

func (r *localBashRunner) LookPath(file string) (string, error) {
	return exec.LookPath(file)
}

func (r *localBashRunner) Run(ctx context.Context, opts execx.RunOptions, name string, args ...string) (execx.Result, error) {
	r.mu.Lock()
	r.calls = append(r.calls, name)
	stdin := opts.Stdin
	if r.overrideStdin != nil {
		stdin = r.overrideStdin
	}
	pidCh := r.startedPID
	r.mu.Unlock()

	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = stdin
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if pidCh != nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	}

	if err := cmd.Start(); err != nil {
		return execx.Result{ExitCode: -1}, err
	}
	if pidCh != nil {
		pidCh <- cmd.Process.Pid
	}

	err := cmd.Wait()
	res := execx.Result{
		Stdout: stdout.String(),
		Stderr: stderr.String(),
	}
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			res.ExitCode = exitErr.ExitCode()
		} else {
			res.ExitCode = -1
		}
		return res, err
	}
	return res, nil
}

func (r *localBashRunner) RunAsUser(ctx context.Context, _ execx.TargetUser, opts execx.RunOptions, name string, args ...string) (execx.Result, error) {
	return r.Run(ctx, opts, name, args...)
}

func (r *localBashRunner) callCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.calls)
}

func (r *localBashRunner) resetCalls() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = nil
}

func TestWriteFileAsUserRealBash(t *testing.T) {
	tmp := t.TempDir()
	nonRoot := execx.TargetUser{Name: "app", UID: 1001, GID: 1001, Home: tmp}
	runner := &localBashRunner{}

	t.Run("atomic write creates parent directories and sets mode", func(t *testing.T) {
		runner.resetCalls()
		dst := filepath.Join(tmp, "nested", "dir", "app.conf")
		changed, err := WriteFileAsUser(context.Background(), runner, nonRoot, dst, []byte("hello\n"), 0o640)
		if err != nil || !changed {
			t.Fatalf("WriteFileAsUser: changed=%v err=%v", changed, err)
		}
		got, err := os.ReadFile(dst)
		if err != nil || string(got) != "hello\n" {
			t.Fatalf("read written file: data=%q err=%v", got, err)
		}
		info, err := os.Stat(dst)
		if err != nil || info.Mode().Perm() != 0o640 {
			t.Fatalf("file mode = %o, want 0640 (err=%v)", info.Mode().Perm(), err)
		}
		entries, err := os.ReadDir(filepath.Dir(dst))
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 || entries[0].Name() != "app.conf" {
			t.Fatalf("unexpected directory entries after atomic write: %v", entries)
		}
	})

	t.Run("unchanged content and mode skips chmod", func(t *testing.T) {
		dst := filepath.Join(tmp, "nested", "dir", "app.conf")
		runner.resetCalls()
		changed, err := WriteFileAsUser(context.Background(), runner, nonRoot, dst, []byte("hello\n"), 0o640)
		if err != nil || changed {
			t.Fatalf("unchanged write: changed=%v err=%v", changed, err)
		}
		if got := runner.callCount(); got != 0 {
			t.Fatalf("expected 0 runner calls when content and mode match, got %d", got)
		}
	})

	t.Run("unchanged content with changed mode runs chmod", func(t *testing.T) {
		dst := filepath.Join(tmp, "nested", "dir", "app.conf")
		runner.resetCalls()
		changed, err := WriteFileAsUser(context.Background(), runner, nonRoot, dst, []byte("hello\n"), 0o600)
		if err != nil || changed {
			t.Fatalf("mode-only update: changed=%v err=%v", changed, err)
		}
		if got := runner.callCount(); got != 1 {
			t.Fatalf("expected 1 chmod call, got %d", got)
		}
		info, err := os.Stat(dst)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("file mode = %o, want 0600 (err=%v)", info.Mode().Perm(), err)
		}
	})

	t.Run("special filenames", func(t *testing.T) {
		specialDir := filepath.Join(tmp, "special dir")
		names := []string{
			"-leading-dash.conf",
			"spaces and 'quotes' $HOME.conf",
		}
		for _, name := range names {
			dst := filepath.Join(specialDir, name)
			changed, err := WriteFileAsUser(context.Background(), runner, nonRoot, dst, []byte(name), 0o600)
			if err != nil || !changed {
				t.Fatalf("WriteFileAsUser(%q): changed=%v err=%v", name, changed, err)
			}
			got, err := os.ReadFile(dst)
			if err != nil || string(got) != name {
				t.Fatalf("ReadFile(%q): data=%q err=%v", name, got, err)
			}
		}
	})

	t.Run("signal removes partial temp file", func(t *testing.T) {
		sigDir := filepath.Join(tmp, "sigcleanup")
		if err := os.MkdirAll(sigDir, 0o755); err != nil {
			t.Fatal(err)
		}
		dst := filepath.Join(sigDir, "target.conf")

		pr, pw := io.Pipe()
		sigRunner := &localBashRunner{
			overrideStdin: pr,
			startedPID:    make(chan int, 1),
		}

		errCh := make(chan error, 1)
		go func() {
			_, err := WriteFileAsUser(context.Background(), sigRunner, nonRoot, dst, []byte("ignored"), 0o600)
			errCh <- err
		}()

		pid := <-sigRunner.startedPID
		// Write partial bytes so cat opens and writes to the temp file, then block waiting for EOF.
		if _, err := pw.Write([]byte("partial")); err != nil {
			t.Fatalf("write partial bytes: %v", err)
		}

		deadline := time.Now().Add(5 * time.Second)
		foundTmp := false
		for time.Now().Before(deadline) {
			entries, err := os.ReadDir(sigDir)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range entries {
				if strings.Contains(e.Name(), ".tmp.") {
					if info, statErr := e.Info(); statErr == nil && info.Size() > 0 {
						foundTmp = true
						break
					}
				}
			}
			if foundTmp {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if !foundTmp {
			// Ignore close error on cleanup after timeout failure.
			_ = pw.Close()
			t.Fatal("timed out waiting for temp file creation")
		}

		if err := syscall.Kill(-pid, syscall.SIGTERM); err != nil {
			// Ignore close error on cleanup after kill failure.
			_ = pw.Close()
			t.Fatalf("send SIGTERM to process group %d: %v", pid, err)
		}
		// Close pipe writer so any lingering reader unblocks.
		if err := pw.Close(); err != nil {
			t.Fatalf("close pipe writer: %v", err)
		}

		if err := <-errCh; err == nil {
			t.Fatal("expected WriteFileAsUser to fail after SIGTERM")
		}
		// Ignore close error on read side of test pipe after command exit.
		_ = pr.Close()

		entries, err := os.ReadDir(sigDir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			var names []string
			for _, e := range entries {
				names = append(names, e.Name())
			}
			t.Fatalf("expected temp file removed on SIGTERM, remaining entries: %v", names)
		}
	})
}
