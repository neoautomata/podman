package fleet

import (
	"archive/tar"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/podctl/podctl/internal/config"
	"github.com/podctl/podctl/internal/execx"
	"github.com/podctl/podctl/internal/fsutil"
)

// ContainerStatsRow represents resource stats for one container across stacks.
type ContainerStatsRow struct {
	Stack    string `json:"stack"`
	User     string `json:"user"`
	ID       string `json:"id"`
	Name     string `json:"name"`
	CPUPerc  string `json:"cpu_percent"`
	MemUsage string `json:"mem_usage"`
	MemPerc  string `json:"mem_percent"`
	NetIO    string `json:"net_io"`
	BlockIO  string `json:"block_io"`
	PIDs     string `json:"pids"`
}

// ContainerControlOptions configures single-container control commands.
type ContainerControlOptions struct {
	Signal string
}

type podmanStatsItem struct {
	ID       string `json:"id"`
	IDAlt    string `json:"ID"`
	Name     string `json:"name"`
	NameAlt  string `json:"Name"`
	CPU      string `json:"cpu_percent"`
	CPUAlt   string `json:"CPUPerc"`
	MemUsage string `json:"mem_usage"`
	MemAlt   string `json:"MemUsage"`
	MemPerc  string `json:"mem_percent"`
	MemPAlt  string `json:"MemPerc"`
	NetIO    string `json:"net_io"`
	NetAlt   string `json:"NetIO"`
	BlockIO  string `json:"block_io"`
	BlockAlt string `json:"BlockIO"`
	PIDs     string `json:"pids"`
	PIDsAlt  string `json:"PIDs"`
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// ContainerInspect writes Podman JSON metadata for one or more containers to stdout.
func (m *Manager) ContainerInspect(ctx context.Context, st *config.Stack, containers []string, stdout, stderr io.Writer) error {
	if len(containers) == 0 {
		return errors.New("inspect requires at least one container")
	}
	for _, c := range containers {
		if err := validateContainerName(c); err != nil {
			return err
		}
	}
	user, err := m.lookupStackUser(ctx, st)
	if err != nil {
		return err
	}
	args := append([]string{"container", "inspect", "--"}, containers...)
	_, err = m.Runner.RunAsUser(ctx, user, execx.RunOptions{Stdout: stdout, Stderr: stderr}, "podman", args...)
	if err != nil {
		return fmt.Errorf("inspect containers for %s: %w", st.Name, err)
	}
	return nil
}

// ContainerStats aggregates podman stats --no-stream across selected stacks.
func (m *Manager) ContainerStats(ctx context.Context, allStacks map[string]*config.Stack, filter []string) ([]ContainerStatsRow, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	targets, err := m.resolveTargets(ctx, allStacks, filter)
	if err != nil {
		return nil, err
	}

	rows := make([]ContainerStatsRow, 0)
	for _, t := range targets {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		res, runErr := m.Runner.RunAsUser(ctx, t.user, execx.RunOptions{}, "podman", "stats", "--no-stream", "--format", "json")
		if runErr != nil {
			return nil, fmt.Errorf("podman stats for stack %s (user %s): %w", t.stack.Name, t.user.Name, runErr)
		}
		trimmed := strings.TrimSpace(res.Stdout)
		if trimmed == "" || trimmed == "[]" || trimmed == "null" {
			continue
		}
		var items []podmanStatsItem
		if err := json.Unmarshal([]byte(trimmed), &items); err != nil {
			return nil, fmt.Errorf("parse podman stats JSON for %s: %w", t.stack.Name, err)
		}
		for _, item := range items {
			id := firstNonEmpty(item.ID, item.IDAlt)
			if len(id) > 12 {
				id = id[:12]
			}
			rows = append(rows, ContainerStatsRow{
				Stack:    t.stack.Name,
				User:     t.user.Name,
				ID:       id,
				Name:     firstNonEmpty(item.Name, item.NameAlt),
				CPUPerc:  firstNonEmpty(item.CPU, item.CPUAlt),
				MemUsage: firstNonEmpty(item.MemUsage, item.MemAlt),
				MemPerc:  firstNonEmpty(item.MemPerc, item.MemPAlt),
				NetIO:    firstNonEmpty(item.NetIO, item.NetAlt),
				BlockIO:  firstNonEmpty(item.BlockIO, item.BlockAlt),
				PIDs:     firstNonEmpty(item.PIDs, item.PIDsAlt),
			})
		}
	}
	return rows, nil
}

// ContainerStatsStream streams live podman stats for one stack to stdout.
func (m *Manager) ContainerStatsStream(ctx context.Context, st *config.Stack, stdout, stderr io.Writer) error {
	user, err := m.lookupStackUser(ctx, st)
	if err != nil {
		return err
	}
	_, err = m.Runner.RunAsUser(ctx, user, execx.RunOptions{Stdout: stdout, Stderr: stderr}, "podman", "stats")
	return err
}

// ContainerTop displays running processes for one container under the stack's user.
func (m *Manager) ContainerTop(ctx context.Context, st *config.Stack, container string, psArgs []string, stdout, stderr io.Writer) error {
	if err := validateContainerName(container); err != nil {
		return err
	}
	user, err := m.lookupStackUser(ctx, st)
	if err != nil {
		return err
	}
	args := []string{"top", "--", container}
	args = append(args, psArgs...)
	_, err = m.Runner.RunAsUser(ctx, user, execx.RunOptions{Stdout: stdout, Stderr: stderr}, "podman", args...)
	if err != nil {
		return fmt.Errorf("top container %s for %s: %w", container, st.Name, err)
	}
	return nil
}

// ContainerPort lists port mappings for one container or all containers in a stack.
func (m *Manager) ContainerPort(ctx context.Context, st *config.Stack, container string, stdout, stderr io.Writer) error {
	if container != "" {
		if err := validateContainerName(container); err != nil {
			return err
		}
	}
	user, err := m.lookupStackUser(ctx, st)
	if err != nil {
		return err
	}
	args := []string{"port"}
	if container == "" {
		args = append(args, "--all")
	} else {
		args = append(args, "--", container)
	}
	_, err = m.Runner.RunAsUser(ctx, user, execx.RunOptions{Stdout: stdout, Stderr: stderr}, "podman", args...)
	if err != nil {
		return fmt.Errorf("port mappings for %s: %w", st.Name, err)
	}
	return nil
}

// ContainerDiff displays filesystem changes for one container under the stack's user.
func (m *Manager) ContainerDiff(ctx context.Context, st *config.Stack, container string, jsonOut bool, stdout, stderr io.Writer) error {
	if err := validateContainerName(container); err != nil {
		return err
	}
	user, err := m.lookupStackUser(ctx, st)
	if err != nil {
		return err
	}
	args := []string{"container", "diff"}
	if jsonOut {
		args = append(args, "--format", "json")
	}
	args = append(args, "--", container)
	_, err = m.Runner.RunAsUser(ctx, user, execx.RunOptions{Stdout: stdout, Stderr: stderr}, "podman", args...)
	if err != nil {
		return fmt.Errorf("diff container %s for %s: %w", container, st.Name, err)
	}
	return nil
}

// ContainerHealthcheckRun executes a container's healthcheck immediately.
func (m *Manager) ContainerHealthcheckRun(ctx context.Context, st *config.Stack, container string, stdout, stderr io.Writer) error {
	if err := validateContainerName(container); err != nil {
		return err
	}
	user, err := m.lookupStackUser(ctx, st)
	if err != nil {
		return err
	}
	_, err = m.Runner.RunAsUser(ctx, user, execx.RunOptions{Stdout: stdout, Stderr: stderr}, "podman", "healthcheck", "run", "--", container)
	if err != nil {
		return fmt.Errorf("healthcheck run %s for %s: %w", container, st.Name, err)
	}
	return nil
}

// ContainerControl runs start, stop, restart, kill, pause, or unpause on individual containers.
func (m *Manager) ContainerControl(ctx context.Context, st *config.Stack, action string, containers []string, opts ContainerControlOptions, stdout, stderr io.Writer) error {
	switch action {
	case "start", "stop", "restart", "kill", "pause", "unpause":
	default:
		return fmt.Errorf("unsupported container control action: %s", action)
	}
	if len(containers) == 0 {
		return fmt.Errorf("container %s requires at least one container", action)
	}
	for _, c := range containers {
		if err := validateContainerName(c); err != nil {
			return err
		}
	}
	if opts.Signal != "" {
		if action != "kill" {
			return fmt.Errorf("signal option is valid only for container kill")
		}
		if strings.HasPrefix(opts.Signal, "-") || strings.ContainsAny(opts.Signal, " \t\r\n\x00") {
			return fmt.Errorf("invalid signal: %q", opts.Signal)
		}
	}
	user, err := m.lookupStackUser(ctx, st)
	if err != nil {
		return err
	}
	args := []string{"container", action}
	if opts.Signal != "" {
		args = append(args, "--signal", opts.Signal)
	}
	args = append(args, "--")
	args = append(args, containers...)
	_, err = m.Runner.RunAsUser(ctx, user, execx.RunOptions{Stdout: stdout, Stderr: stderr}, "podman", args...)
	if err != nil {
		return fmt.Errorf("container %s for %s: %w", action, st.Name, err)
	}
	return nil
}

// ContainerCopy copies files between the host and a container without giving the stack user host path access.
func (m *Manager) ContainerCopy(ctx context.Context, st *config.Stack, src, dst string, stdin io.Reader, stdout, stderr io.Writer) error {
	srcCtr, srcPath, srcIsCtr := parseCopyEndpoint(src)
	dstCtr, dstPath, dstIsCtr := parseCopyEndpoint(dst)
	if srcIsCtr == dstIsCtr {
		return errors.New("cp requires one container endpoint (<container>:<path>) and one host path")
	}
	user, err := m.lookupStackUser(ctx, st)
	if err != nil {
		return err
	}
	if srcIsCtr {
		if err := validateContainerName(srcCtr); err != nil {
			return err
		}
		if err := validateContainerPath(srcPath); err != nil {
			return err
		}
		return m.copyFromContainer(ctx, st.Name, user, srcCtr, srcPath, dst, stdout, stderr)
	}
	if err := validateContainerName(dstCtr); err != nil {
		return err
	}
	if err := validateContainerPath(dstPath); err != nil {
		return err
	}
	return m.copyToContainer(ctx, st.Name, user, src, dstCtr, dstPath, stdin, stdout, stderr)
}

func parseCopyEndpoint(arg string) (container, targetPath string, isContainer bool) {
	if arg == "" || arg == "-" {
		return "", arg, false
	}
	idx := strings.Index(arg, ":")
	if idx <= 0 {
		return "", arg, false
	}
	prefix := arg[:idx]
	if strings.Contains(prefix, "/") {
		return "", arg, false
	}
	return prefix, arg[idx+1:], true
}

func validateContainerPath(p string) error {
	if p == "" || strings.ContainsRune(p, '\x00') {
		return fmt.Errorf("invalid container path: %q", p)
	}
	return nil
}

func (m *Manager) copyFromContainer(ctx context.Context, stackName string, user execx.TargetUser, ctr, ctrPath, hostDst string, stdout, stderr io.Writer) error {
	if hostDst == "-" {
		_, err := m.Runner.RunAsUser(ctx, user, execx.RunOptions{Stdout: stdout, Stderr: stderr}, "podman", "cp", "--", ctr+":"+ctrPath, "-")
		if err != nil {
			return fmt.Errorf("copy from %s:%s for %s: %w", ctr, ctrPath, stackName, err)
		}
		return nil
	}

	destIsDirHint := strings.HasSuffix(hostDst, "/")
	cleanDst := hostDst
	if destIsDirHint && cleanDst != "/" {
		cleanDst = strings.TrimRight(cleanDst, "/")
	}
	absDest, err := resolveSafeFilePath(cleanDst)
	if err != nil {
		return err
	}

	pr, pw := io.Pipe()
	extractErrCh := make(chan error, 1)
	go func() {
		err := extractTarToHost(pr, absDest, destIsDirHint)
		// Close read end so a failing extractor unblocks podman cp stdout.
		_ = pr.Close()
		extractErrCh <- err
	}()

	_, runErr := m.Runner.RunAsUser(ctx, user, execx.RunOptions{Stdout: pw, Stderr: stderr}, "podman", "cp", "--", ctr+":"+ctrPath, "-")
	// Close write end to signal EOF to the tar extractor.
	_ = pw.Close()
	extractErr := <-extractErrCh

	if runErr != nil {
		return fmt.Errorf("copy from %s:%s for %s: %w", ctr, ctrPath, stackName, runErr)
	}
	if extractErr != nil {
		return fmt.Errorf("extract %s:%s to %s: %w", ctr, ctrPath, absDest, extractErr)
	}
	return nil
}

func (m *Manager) copyToContainer(ctx context.Context, stackName string, user execx.TargetUser, hostSrc, ctr, ctrPath string, stdin io.Reader, stdout, stderr io.Writer) error {
	if hostSrc == "-" {
		_, err := m.Runner.RunAsUser(ctx, user, execx.RunOptions{Stdin: stdin, Stdout: stdout, Stderr: stderr}, "podman", "cp", "--", "-", ctr+":"+ctrPath)
		if err != nil {
			return fmt.Errorf("copy to %s:%s for %s: %w", ctr, ctrPath, stackName, err)
		}
		return nil
	}

	cleanSrc := hostSrc
	if strings.HasSuffix(cleanSrc, "/") && cleanSrc != "/" {
		cleanSrc = strings.TrimRight(cleanSrc, "/")
	}
	absSrc, err := resolveSafeFilePath(cleanSrc)
	if err != nil {
		return err
	}
	info, err := os.Lstat(absSrc)
	if err != nil {
		return fmt.Errorf("inspect copy source %s: %w", absSrc, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("copy source must not be a symlink: %s", absSrc)
	}
	if !info.Mode().IsRegular() && !info.IsDir() {
		return fmt.Errorf("copy source must be a regular file or directory: %s", absSrc)
	}

	tarDestDir := ctrPath
	entryName := filepath.Base(absSrc)
	if info.Mode().IsRegular() {
		if !strings.HasSuffix(ctrPath, "/") && ctrPath != "." && ctrPath != "/" {
			tarDestDir = path.Dir(ctrPath)
			entryName = path.Base(ctrPath)
		}
	}

	pr, pw := io.Pipe()
	tarErrCh := make(chan error, 1)
	go func() {
		err := streamHostPathAsTar(ctx, pw, absSrc, info, entryName)
		// Signal EOF or error to podman cp stdin.
		_ = pw.CloseWithError(err)
		tarErrCh <- err
	}()

	_, runErr := m.Runner.RunAsUser(ctx, user, execx.RunOptions{Stdin: pr, Stdout: stdout, Stderr: stderr}, "podman", "cp", "--", "-", ctr+":"+tarDestDir)
	// Close read end before awaiting writer so it unblocks if podman exited early.
	_ = pr.Close()
	tarErr := <-tarErrCh

	if tarErr != nil && !errors.Is(tarErr, io.ErrClosedPipe) {
		if runErr != nil {
			return fmt.Errorf("stream %s to %s:%s: %w (podman cp: %v)", absSrc, ctr, ctrPath, tarErr, runErr)
		}
		return fmt.Errorf("stream %s to %s:%s: %w", absSrc, ctr, ctrPath, tarErr)
	}
	if runErr != nil {
		return fmt.Errorf("copy %s to %s:%s for %s: %w", absSrc, ctr, ctrPath, stackName, runErr)
	}
	return nil
}

func streamHostPathAsTar(ctx context.Context, w io.Writer, absSrc string, info os.FileInfo, entryName string) error {
	tw := tar.NewWriter(w)
	if info.Mode().IsRegular() {
		if err := writeTarFileEntry(tw, absSrc, info, entryName); err != nil {
			// Ignore close error because write error is primary.
			_ = tw.Close()
			return err
		}
		return tw.Close()
	}

	err := filepath.WalkDir(absSrc, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(absSrc, p)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		tarName := filepath.ToSlash(rel)
		if fi.Mode()&os.ModeSymlink != 0 {
			linkTarget, err := os.Readlink(p)
			if err != nil {
				return err
			}
			resolved := linkTarget
			if !filepath.IsAbs(resolved) {
				resolved = filepath.Join(filepath.Dir(p), linkTarget)
			}
			resolved = filepath.Clean(resolved)
			if resolved != absSrc && !strings.HasPrefix(resolved, absSrc+string(os.PathSeparator)) {
				return fmt.Errorf("symlink %s escapes source directory %s", p, absSrc)
			}
			hdr, err := tar.FileInfoHeader(fi, linkTarget)
			if err != nil {
				return err
			}
			hdr.Name = tarName
			return tw.WriteHeader(hdr)
		}
		if fi.IsDir() {
			hdr, err := tar.FileInfoHeader(fi, "")
			if err != nil {
				return err
			}
			hdr.Name = tarName + "/"
			return tw.WriteHeader(hdr)
		}
		if fi.Mode().IsRegular() {
			return writeTarFileEntry(tw, p, fi, tarName)
		}
		return fmt.Errorf("unsupported file type in copy source: %s", p)
	})
	if err != nil {
		// Ignore close error because walk error is primary.
		_ = tw.Close()
		return err
	}
	return tw.Close()
}

func writeTarFileEntry(tw *tar.Writer, absPath string, info os.FileInfo, tarName string) error {
	f, err := os.OpenFile(absPath, syscall.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer func() {
		// Ignore close error on read-only input file.
		_ = f.Close()
	}()
	hdr, err := tar.FileInfoHeader(info, "")
	if err != nil {
		return err
	}
	hdr.Name = tarName
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	_, err = io.Copy(tw, f)
	return err
}

func extractTarToHost(r io.Reader, absDest string, destIsDirHint bool) error {
	tr := tar.NewReader(r)

	destExistsAsDir := false
	if info, err := os.Lstat(absDest); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("copy destination must not be a symlink: %s", absDest)
		}
		destExistsAsDir = info.IsDir()
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}

	firstHdr, err := tr.Next()
	if errors.Is(err, io.EOF) {
		return errors.New("empty tar stream from container")
	}
	if err != nil {
		return err
	}

	// Single regular file copied to a non-directory host path writes directly to absDest.
	if firstHdr.Typeflag == tar.TypeReg && !destExistsAsDir && !destIsDirHint {
		if err := validateTarEntryPath(firstHdr.Name); err != nil {
			return err
		}
		if err := writeAtomicFileFromReader(absDest, tr, fs.FileMode(firstHdr.Mode)&0o777); err != nil {
			return err
		}
		if _, nextErr := tr.Next(); nextErr != nil && !errors.Is(nextErr, io.EOF) {
			return nextErr
		}
		return nil
	}

	if err := os.MkdirAll(absDest, 0o755); err != nil {
		return err
	}
	if err := extractOneTarEntry(tr, firstHdr, absDest); err != nil {
		return err
	}
	for {
		hdr, nextErr := tr.Next()
		if errors.Is(nextErr, io.EOF) {
			break
		}
		if nextErr != nil {
			return nextErr
		}
		if err := extractOneTarEntry(tr, hdr, absDest); err != nil {
			return err
		}
	}
	return nil
}

func validateTarEntryPath(name string) error {
	if name == "" || strings.ContainsRune(name, '\x00') {
		return fmt.Errorf("invalid tar entry path: %q", name)
	}
	cleaned := path.Clean(strings.TrimPrefix(name, "./"))
	if strings.HasPrefix(cleaned, "/") || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return fmt.Errorf("unsafe tar entry path: %q", name)
	}
	return nil
}

func extractOneTarEntry(tr *tar.Reader, hdr *tar.Header, rootDir string) error {
	if err := validateTarEntryPath(hdr.Name); err != nil {
		return err
	}
	rel := path.Clean(strings.TrimPrefix(hdr.Name, "./"))
	if rel == "." {
		return nil
	}
	target := filepath.Join(rootDir, filepath.FromSlash(rel))
	if target != rootDir && !strings.HasPrefix(target, rootDir+string(os.PathSeparator)) {
		return fmt.Errorf("tar entry escapes destination: %q", hdr.Name)
	}
	switch hdr.Typeflag {
	case tar.TypeDir:
		return os.MkdirAll(target, 0o755)
	case tar.TypeReg:
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		if err := fsutil.ValidateNoSymlinkAncestors(filepath.Dir(target)); err != nil {
			return err
		}
		mode := fs.FileMode(hdr.Mode) & 0o777
		if mode == 0 {
			mode = 0o644
		}
		return writeAtomicFileFromReader(target, tr, mode)
	case tar.TypeSymlink:
		resolved := hdr.Linkname
		if !filepath.IsAbs(resolved) {
			resolved = filepath.Join(filepath.Dir(target), hdr.Linkname)
		}
		resolved = filepath.Clean(resolved)
		if resolved != rootDir && !strings.HasPrefix(resolved, rootDir+string(os.PathSeparator)) {
			return fmt.Errorf("tar symlink %q escapes destination", hdr.Name)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		return os.Symlink(hdr.Linkname, target)
	default:
		return fmt.Errorf("unsupported tar entry type %d for %q", hdr.Typeflag, hdr.Name)
	}
}

func writeAtomicFileFromReader(absPath string, r io.Reader, mode fs.FileMode) error {
	if mode == 0 {
		mode = 0o644
	}
	dir := filepath.Dir(absPath)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(absPath)+".tmp.*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			// Ignore temp removal errors during failure cleanup because the function returns the primary error.
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := io.Copy(tmp, r); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, absPath); err != nil {
		return err
	}
	cleanup = false
	return nil
}
