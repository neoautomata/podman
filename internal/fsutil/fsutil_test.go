package fsutil

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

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

	// Non-root unchanged file runs chmod without rewriting.
	if err := os.WriteFile(userDst, []byte("user-data"), 0o600); err != nil {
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
