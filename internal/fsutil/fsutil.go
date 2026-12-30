// Package fsutil provides symlink-safe path checks, hashing, and atomic file writes.
package fsutil

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/podctl/podctl/internal/execx"
)

// ErrFileTooLarge indicates that a file exceeds the requested read limit.
var ErrFileTooLarge = errors.New("file exceeds maximum size")

// ValidateNoSymlinkAncestors rejects non-absolute paths, traversal segments,
// symlinks, and non-directory existing ancestors.
func ValidateNoSymlinkAncestors(targetPath string) error {
	if targetPath == "" || !filepath.IsAbs(targetPath) {
		return fmt.Errorf("path must be absolute: %q", targetPath)
	}

	rawParts := strings.Split(targetPath, "/")
	current := ""
	for _, part := range rawParts {
		if part == "" || part == "." {
			continue
		}
		if part == ".." {
			return fmt.Errorf("path must not contain parent traversal: %q", targetPath)
		}
		current = current + "/" + part
		info, err := os.Lstat(current)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return fmt.Errorf("inspect ancestor %s: %w", current, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("ancestor path must not be a symlink: %s", current)
		}
		if !info.IsDir() {
			return fmt.Errorf("ancestor path must be a directory: %s", current)
		}
	}
	return nil
}

func validateTargetFilePath(dst string) error {
	if dst == "" || !filepath.IsAbs(dst) {
		return fmt.Errorf("path must be absolute: %q", dst)
	}
	if strings.HasSuffix(dst, "/") {
		return fmt.Errorf("file path must not end with slash: %q", dst)
	}
	for _, part := range strings.Split(dst, "/") {
		if part == ".." {
			return fmt.Errorf("path must not contain parent traversal: %q", dst)
		}
	}
	return ValidateNoSymlinkAncestors(filepath.Dir(dst))
}

// ValidateTargetHome checks that a user home path is absolute and free of unsafe characters.
func ValidateTargetHome(homePath string) error {
	if homePath == "" || !filepath.IsAbs(homePath) {
		return fmt.Errorf("home directory must be an absolute path: %q", homePath)
	}
	if filepath.Clean(homePath) == "/" {
		return fmt.Errorf("home directory must not be root: %q", homePath)
	}
	if strings.ContainsAny(homePath, " \t\r\n\"'\\%") {
		return fmt.Errorf("home directory contains unsupported characters: %q", homePath)
	}
	return ValidateNoSymlinkAncestors(homePath)
}

// ReadFileNoFollowLimited reads a regular file without following symlinks and enforces maxBytes.
// It returns exists=false and a nil error when path does not exist.
func ReadFileNoFollowLimited(path string, maxBytes int64) ([]byte, fs.FileMode, bool, error) {
	if maxBytes < 0 {
		return nil, 0, false, fmt.Errorf("maxBytes must be non-negative: %d", maxBytes)
	}
	if path == "" || !filepath.IsAbs(path) {
		return nil, 0, false, fmt.Errorf("path must be absolute: %q", path)
	}
	if strings.HasSuffix(path, "/") {
		return nil, 0, false, fmt.Errorf("file path must not end with slash: %q", path)
	}

	var parts []string
	for _, part := range strings.Split(path, "/") {
		if part == "" || part == "." {
			continue
		}
		if part == ".." {
			return nil, 0, false, fmt.Errorf("path must not contain parent traversal: %q", path)
		}
		parts = append(parts, part)
	}
	if len(parts) == 0 {
		return nil, 0, false, fmt.Errorf("target path must be a regular file: %s", path)
	}

	dirFD, err := syscall.Open("/", syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, 0, false, fmt.Errorf("open root directory: %w", err)
	}
	defer func() {
		if dirFD >= 0 {
			// Ignore close error on a read-only directory descriptor after traversal.
			_ = syscall.Close(dirFD)
		}
	}()

	current := ""
	for _, part := range parts[:len(parts)-1] {
		current = current + "/" + part
		nextFD, openErr := syscall.Openat(dirFD, part, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
		// Ignore close error on a read-only directory descriptor after traversal.
		_ = syscall.Close(dirFD)
		dirFD = -1
		if openErr != nil {
			if errors.Is(openErr, syscall.ENOENT) {
				return nil, 0, false, nil
			}
			if errors.Is(openErr, syscall.ELOOP) {
				return nil, 0, false, fmt.Errorf("ancestor path must not be a symlink: %s", current)
			}
			if errors.Is(openErr, syscall.ENOTDIR) {
				return nil, 0, false, fmt.Errorf("ancestor path must be a directory: %s", current)
			}
			return nil, 0, false, fmt.Errorf("open ancestor %s: %w", current, openErr)
		}
		dirFD = nextFD
	}

	leaf := parts[len(parts)-1]
	fileFD, err := syscall.Openat(dirFD, leaf, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC|syscall.O_NONBLOCK, 0)
	// Ignore close error on a read-only directory descriptor after traversal.
	_ = syscall.Close(dirFD)
	dirFD = -1
	if err != nil {
		if errors.Is(err, syscall.ENOENT) {
			return nil, 0, false, nil
		}
		if errors.Is(err, syscall.ELOOP) {
			return nil, 0, false, fmt.Errorf("target path must not be a symlink: %s", path)
		}
		return nil, 0, false, fmt.Errorf("open %s: %w", path, err)
	}

	f := os.NewFile(uintptr(fileFD), path)
	defer func() {
		// Ignore close error on a read-only descriptor because the read result is complete.
		_ = f.Close()
	}()

	info, err := f.Stat()
	if err != nil {
		return nil, 0, false, fmt.Errorf("inspect %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return nil, 0, false, fmt.Errorf("target path must be a regular file: %s", path)
	}

	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, 0, false, fmt.Errorf("read %s: %w", path, err)
	}
	if int64(len(data)) > maxBytes {
		return nil, 0, false, fmt.Errorf("read %s (%d byte limit): %w", path, maxBytes, ErrFileTooLarge)
	}
	return data, info.Mode().Perm(), true, nil
}

// ReadRegularFileLimited reads a regular file, follows symlinks, and enforces maxBytes.
func ReadRegularFileLimited(path string, maxBytes int64) ([]byte, error) {
	if maxBytes < 0 {
		return nil, fmt.Errorf("maxBytes must be non-negative: %d", maxBytes)
	}
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}

	f := os.NewFile(uintptr(fd), path)
	defer func() {
		// Ignore close error on a read-only descriptor because the read result is complete.
		_ = f.Close()
	}()

	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("inspect %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("target path must be a regular file: %s", path)
	}

	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("read %s (%d byte limit): %w", path, maxBytes, ErrFileTooLarge)
	}
	return data, nil
}

// SHA256Hex returns the lowercase hexadecimal SHA-256 digest of data.
func SHA256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// WriteFileAtomic writes data directly as the current user with symlink checks and temp-file rename.
// It returns true when file contents changed.
func WriteFileAtomic(dst string, data []byte, perm fs.FileMode) (bool, error) {
	if err := validateTargetFilePath(dst); err != nil {
		return false, err
	}
	dstDir := filepath.Dir(dst)

	if info, err := os.Lstat(dst); err == nil {
		if !info.Mode().IsRegular() {
			return false, fmt.Errorf("target path must be a regular file: %s", dst)
		}
		existing, existingPerm, exists, readErr := ReadFileNoFollowLimited(dst, int64(len(data)))
		if readErr != nil && !errors.Is(readErr, ErrFileTooLarge) {
			return false, readErr
		}
		if readErr == nil && exists && bytes.Equal(existing, data) {
			if existingPerm != perm.Perm() {
				if chmodErr := os.Chmod(dst, perm.Perm()); chmodErr != nil {
					return false, fmt.Errorf("set permissions on %s: %w", dst, chmodErr)
				}
			}
			return false, nil
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false, fmt.Errorf("inspect target %s: %w", dst, err)
	}

	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		return false, fmt.Errorf("create directory %s: %w", dstDir, err)
	}

	tmpFile, err := os.CreateTemp(dstDir, "."+filepath.Base(dst)+".tmp.*")
	if err != nil {
		return false, fmt.Errorf("create temp file in %s: %w", dstDir, err)
	}
	tmpPath := tmpFile.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			// Ignore temp removal errors during failure cleanup because the primary error is returned.
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmpFile.Write(data); err != nil {
		// Ignore close error on write failure because the write error is primary.
		_ = tmpFile.Close()
		return false, fmt.Errorf("write temp file %s: %w", tmpPath, err)
	}
	if err := tmpFile.Chmod(perm); err != nil {
		// Ignore close error on chmod failure because the chmod error is primary.
		_ = tmpFile.Close()
		return false, fmt.Errorf("chmod temp file %s: %w", tmpPath, err)
	}
	if err := tmpFile.Sync(); err != nil {
		// Ignore close error on sync failure because the sync error is primary.
		_ = tmpFile.Close()
		return false, fmt.Errorf("sync temp file %s: %w", tmpPath, err)
	}
	if err := tmpFile.Close(); err != nil {
		return false, fmt.Errorf("close temp file %s: %w", tmpPath, err)
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		return false, fmt.Errorf("rename temp file to %s: %w", dst, err)
	}
	cleanupTmp = false

	dirFile, err := os.Open(dstDir)
	if err != nil {
		return false, fmt.Errorf("open directory %s: %w", dstDir, err)
	}
	if err := dirFile.Sync(); err != nil {
		// Ignore close error on directory sync failure because the sync error is primary.
		_ = dirFile.Close()
		return false, fmt.Errorf("sync directory %s: %w", dstDir, err)
	}
	if err := dirFile.Close(); err != nil {
		return false, fmt.Errorf("close directory %s: %w", dstDir, err)
	}
	return true, nil
}

// WriteFileAsUser writes data atomically under the target user's UID and GID.
// For root targets (UID 0), it writes directly. For non-root targets, it streams bytes
// over stdin to an unprivileged helper so root never writes inside a user-owned tree.
func WriteFileAsUser(ctx context.Context, runner execx.Runner, user execx.TargetUser, dst string, data []byte, perm fs.FileMode) (bool, error) {
	if err := validateTargetFilePath(dst); err != nil {
		return false, err
	}
	if user.UID == 0 {
		return WriteFileAtomic(dst, data, perm)
	}

	if info, err := os.Lstat(dst); err == nil {
		if !info.Mode().IsRegular() {
			return false, fmt.Errorf("target path must be a regular file: %s", dst)
		}
		existing, existingPerm, exists, readErr := ReadFileNoFollowLimited(dst, int64(len(data)))
		if readErr != nil && !errors.Is(readErr, ErrFileTooLarge) {
			return false, readErr
		}
		if readErr == nil && exists && bytes.Equal(existing, data) {
			if existingPerm != perm.Perm() {
				modeStr := fmt.Sprintf("%04o", perm.Perm())
				if _, chmodErr := runner.RunAsUser(ctx, user, execx.RunOptions{}, "chmod", modeStr, "--", dst); chmodErr != nil {
					return false, fmt.Errorf("set permissions on %s as %s: %w", dst, user.Name, chmodErr)
				}
			}
			return false, nil
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false, fmt.Errorf("inspect target %s: %w", dst, err)
	}

	modeStr := fmt.Sprintf("%04o", perm.Perm())
	script := `set -euo pipefail
dst="$1"
perm="$2"
dst_dir="$(dirname -- "$dst")"
dst_base="$(basename -- "$dst")"
mkdir -p -- "$dst_dir"
tmp_file=""
trap 'if [[ -n "$tmp_file" ]]; then rm -f -- "$tmp_file" 2>/dev/null || true; fi' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
trap 'exit 129' HUP
tmp_file="$(mktemp "$dst_dir/.${dst_base}.tmp.XXXXXX")"
cat >"$tmp_file"
chmod "$perm" -- "$tmp_file"
sync -- "$tmp_file"
mv -fT -- "$tmp_file" "$dst"
sync -- "$dst_dir"
trap - EXIT INT TERM HUP
`
	_, err := runner.RunAsUser(ctx, user, execx.RunOptions{
		Stdin: bytes.NewReader(data),
	}, "bash", "-c", script, "_", dst, modeStr)
	if err != nil {
		return false, fmt.Errorf("write %s as %s: %w", dst, user.Name, err)
	}
	return true, nil
}

// RemoveFileAsUser removes a regular file safely after validating ancestor paths.
func RemoveFileAsUser(ctx context.Context, runner execx.Runner, user execx.TargetUser, dst string) error {
	if err := validateTargetFilePath(dst); err != nil {
		return err
	}
	info, err := os.Lstat(dst)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("inspect file %s: %w", dst, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("refusing to remove non-regular path: %s", dst)
	}
	if user.UID == 0 {
		if err := os.Remove(dst); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("remove %s: %w", dst, err)
		}
		return nil
	}
	if _, err := runner.RunAsUser(ctx, user, execx.RunOptions{}, "rm", "-f", "--", dst); err != nil {
		return fmt.Errorf("remove %s as %s: %w", dst, user.Name, err)
	}
	return nil
}
