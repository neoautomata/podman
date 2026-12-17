package updater

import (
	"archive/tar"
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/podctl/podctl/internal/execx"
	"github.com/podctl/podctl/internal/fsutil"
	"github.com/podctl/podctl/internal/vcs"
)

const (
	tarContainerfileName = ".podctl.Containerfile"
	maxContainerfileSize = 256 * 1024
)

func resolveSourceRepoContext(
	ctx context.Context,
	runner execx.Runner,
	repoPath, subdir, branch string,
	pull, dryRun bool,
) (contextDir string, rev string, err error) {
	if repoPath == "" || !filepath.IsAbs(repoPath) {
		return "", "", fmt.Errorf("source repo path must be absolute: %q", repoPath)
	}
	cleanRepo := filepath.Clean(repoPath)
	if err := fsutil.ValidateNoSymlinkAncestors(cleanRepo); err != nil {
		return "", "", fmt.Errorf("validate source repo path %s: %w", cleanRepo, err)
	}
	info, err := os.Stat(cleanRepo)
	if err != nil {
		return "", "", fmt.Errorf("inspect source repo %s: %w", cleanRepo, err)
	}
	if !info.IsDir() {
		return "", "", fmt.Errorf("source repo %s is not a directory", cleanRepo)
	}

	if branch == "" {
		branch = "main"
	}
	if pull && !dryRun {
		syncRes, syncErr := vcs.Sync(ctx, runner, cleanRepo, branch, false)
		if syncErr != nil {
			return "", "", fmt.Errorf("sync source repo %s: %w", cleanRepo, syncErr)
		}
		rev = syncRes.AfterRev
	} else {
		rev, err = vcs.HeadRev(ctx, runner, cleanRepo)
		if err != nil {
			return "", "", fmt.Errorf("read source repo revision %s: %w", cleanRepo, err)
		}
	}
	if rev == "" {
		return "", "", fmt.Errorf("empty revision for source repo %s", cleanRepo)
	}

	contextDir = cleanRepo
	if subdir != "" {
		contextDir = filepath.Join(cleanRepo, subdir)
		if err := fsutil.ValidateNoSymlinkAncestors(contextDir); err != nil {
			return "", "", fmt.Errorf("validate source subdir %s: %w", contextDir, err)
		}
		subInfo, subErr := os.Stat(contextDir)
		if subErr != nil {
			return "", "", fmt.Errorf("inspect source subdir %s: %w", contextDir, subErr)
		}
		if !subInfo.IsDir() {
			return "", "", fmt.Errorf("source subdir %s is not a directory", contextDir)
		}
	}
	return contextDir, rev, nil
}

// streamBuildContextTar writes a tar archive of contextDir plus containerfileBytes
// as .podctl.Containerfile at the archive root. It skips VCS directories and rejects
// symlinks that escape contextDir.
func streamBuildContextTar(ctx context.Context, w io.Writer, contextDir string, containerfileBytes []byte) error {
	tw := tar.NewWriter(w)

	cfHdr := &tar.Header{
		Name:     tarContainerfileName,
		Mode:     0o644,
		Size:     int64(len(containerfileBytes)),
		Typeflag: tar.TypeReg,
	}
	if err := tw.WriteHeader(cfHdr); err != nil {
		return fmt.Errorf("write containerfile header: %w", err)
	}
	if _, err := tw.Write(containerfileBytes); err != nil {
		return fmt.Errorf("write containerfile body: %w", err)
	}

	cleanRoot := filepath.Clean(contextDir)
	err := filepath.WalkDir(cleanRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if path == cleanRoot {
			return nil
		}
		name := d.Name()
		if d.IsDir() && (name == ".git" || name == ".jj") {
			return filepath.SkipDir
		}
		rel, err := filepath.Rel(cleanRoot, path)
		if err != nil {
			return err
		}
		relSlash := filepath.ToSlash(rel)
		if relSlash == tarContainerfileName {
			return fmt.Errorf("source context contains reserved file %s", tarContainerfileName)
		}

		info, err := d.Info()
		if err != nil {
			return err
		}
		mode := info.Mode()
		switch {
		case mode.IsDir():
			hdr := &tar.Header{
				Name:     relSlash + "/",
				Mode:     int64(mode.Perm()),
				Typeflag: tar.TypeDir,
			}
			return tw.WriteHeader(hdr)
		case mode&os.ModeSymlink != 0:
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			if filepath.IsAbs(target) {
				return fmt.Errorf("build context symlink %s must be relative", relSlash)
			}
			resolved := filepath.Clean(filepath.Join(filepath.Dir(path), target))
			if resolved != cleanRoot && !strings.HasPrefix(resolved, cleanRoot+string(filepath.Separator)) {
				return fmt.Errorf("build context symlink %s escapes %s", relSlash, cleanRoot)
			}
			hdr := &tar.Header{
				Name:     relSlash,
				Mode:     0o777,
				Typeflag: tar.TypeSymlink,
				Linkname: target,
			}
			return tw.WriteHeader(hdr)
		case mode.IsRegular():
			f, err := os.OpenFile(path, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
			if err != nil {
				return err
			}
			stInfo, err := f.Stat()
			if err != nil {
				// Ignore close error when returning the stat error.
				_ = f.Close()
				return err
			}
			if !stInfo.Mode().IsRegular() {
				// Ignore close error when rejecting a non-regular file.
				_ = f.Close()
				return fmt.Errorf("build context entry %s is not a regular file", relSlash)
			}
			hdr := &tar.Header{
				Name:     relSlash,
				Mode:     int64(stInfo.Mode().Perm()),
				Size:     stInfo.Size(),
				Typeflag: tar.TypeReg,
			}
			if err := tw.WriteHeader(hdr); err != nil {
				// Ignore close error when returning the tar header write error.
				_ = f.Close()
				return err
			}
			_, copyErr := io.CopyN(tw, f, stInfo.Size())
			closeErr := f.Close()
			if copyErr != nil {
				return copyErr
			}
			return closeErr
		default:
			// Skip sockets, FIFOs, and device nodes inside source trees.
			return nil
		}
	})
	if err != nil {
		// Ignore close error on tar writer when returning the primary walk error.
		_ = tw.Close()
		return err
	}
	return tw.Close()
}

func shortCommit(rev string) string {
	if len(rev) > 12 {
		return rev[:12]
	}
	return rev
}
