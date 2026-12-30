// Package cli implements the podctl command-line interface.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"regexp"
	"runtime/debug"
	"strings"
	"sync"
	"syscall"
	"text/tabwriter"
	"time"
	"unsafe"

	"github.com/podctl/podctl/internal/config"
	"github.com/podctl/podctl/internal/execx"
	"github.com/podctl/podctl/internal/fleet"
	"github.com/podctl/podctl/internal/gomod"
	"github.com/podctl/podctl/internal/oci"
	"github.com/podctl/podctl/internal/reconcile"
	"github.com/podctl/podctl/internal/state"
	"github.com/podctl/podctl/internal/sysuser"
	"github.com/podctl/podctl/internal/updater"
	"github.com/podctl/podctl/internal/vcs"
)

// Version holds the podctl version string. Build scripts override it with -ldflags.
var Version = "dev"

// App holds injected dependencies for podctl execution.
type App struct {
	Runner         execx.Runner
	Selector       oci.Selector
	ModuleSelector gomod.Selector
	Prompter       reconcile.Prompter
	Stdin          io.Reader
	Stdout         io.Writer
	Stderr         io.Writer
}

type globalOpts struct {
	cfgPath  string
	repoFlag string
	stateDir string
	varsPath string
	jsonOut  bool
}

// NewDefaultApp constructs an App backed by real OS tools and HTTPS clients.
func NewDefaultApp() *App {
	return &App{
		Runner:         execx.NewOSRunner(),
		Selector:       oci.NewClient(),
		ModuleSelector: gomod.NewClient(),
		Prompter:       &TTYPrompter{In: os.Stdin, Err: os.Stderr},
		Stdin:          os.Stdin,
		Stdout:         os.Stdout,
		Stderr:         os.Stderr,
	}
}

// TTYPrompter reads interactive values from a terminal, hiding input when sensitive.
type TTYPrompter struct {
	In  *os.File
	Err io.Writer
}

// Prompt requests one value from the user. It fails closed if stdin is not a TTY.
func (p *TTYPrompter) Prompt(ctx context.Context, label string, sensitive bool) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if p.In == nil {
		return "", fmt.Errorf("missing value for %s and standard input is not a terminal", label)
	}
	origTermios, err := getTermios(p.In.Fd())
	if err != nil {
		return "", fmt.Errorf("missing value for %s and standard input is not a terminal", label)
	}
	if _, err := fmt.Fprintf(p.Err, "Enter value for %s: ", label); err != nil {
		return "", err
	}
	if sensitive {
		noEcho := origTermios
		noEcho.Lflag &^= syscall.ECHO
		if err := setTermios(p.In.Fd(), &noEcho); err != nil {
			return "", fmt.Errorf("disable terminal echo for %s: %w", label, err)
		}
		defer func() {
			// Ignore restore error during cleanup because the terminal can close first.
			_ = setTermios(p.In.Fd(), &origTermios)
			// Ignore newline write error during prompt cleanup because the function already finished reading.
			_, _ = fmt.Fprintln(p.Err)
		}()
	}
	return readLineContext(ctx, p.In)
}

func readLineContext(ctx context.Context, in *os.File) (string, error) {
	wakeR, wakeW, err := os.Pipe()
	if err != nil {
		return "", fmt.Errorf("create prompt wakeup pipe: %w", err)
	}
	doneCh := make(chan struct{})
	var closeWakeOnce sync.Once
	closeWake := func() {
		closeWakeOnce.Do(func() {
			// Ignore close error on wakeup pipe because it only unblocks select.
			_ = wakeW.Close()
		})
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		select {
		case <-ctx.Done():
			closeWake()
		case <-doneCh:
		}
	}()
	defer func() {
		close(doneCh)
		wg.Wait()
		closeWake()
		// Ignore close error on wakeup read end during prompt cleanup.
		_ = wakeR.Close()
	}()

	inFd := int(in.Fd())
	wakeFd := int(wakeR.Fd())
	var probeSet syscall.FdSet
	maxSelectFD := len(probeSet.Bits) * int(unsafe.Sizeof(probeSet.Bits[0])*8)
	if inFd < 0 || wakeFd < 0 || inFd >= maxSelectFD || wakeFd >= maxSelectFD {
		return "", errors.New("prompt file descriptor exceeds select limit")
	}

	var line []byte
	var buf [1]byte
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		var readSet syscall.FdSet
		fdSet(&readSet, inFd)
		fdSet(&readSet, wakeFd)
		maxFd := inFd
		if wakeFd > maxFd {
			maxFd = wakeFd
		}
		_, err := syscall.Select(maxFd+1, &readSet, nil, nil, nil)
		if err != nil {
			if errors.Is(err, syscall.EINTR) {
				continue
			}
			return "", err
		}
		if fdIsSet(&readSet, wakeFd) {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			return "", context.Canceled
		}
		if !fdIsSet(&readSet, inFd) {
			continue
		}
		n, readErr := syscall.Read(inFd, buf[:])
		if readErr != nil {
			if errors.Is(readErr, syscall.EINTR) {
				continue
			}
			// Linux PTYs return EIO on the slave descriptor when the master closes.
			if errors.Is(readErr, syscall.EIO) && len(line) > 0 {
				return strings.TrimRight(string(line), "\r\n"), nil
			}
			return "", readErr
		}
		if n == 0 {
			if len(line) == 0 {
				return "", io.EOF
			}
			return strings.TrimRight(string(line), "\r\n"), nil
		}
		if buf[0] == '\n' {
			return strings.TrimRight(string(line), "\r\n"), nil
		}
		line = append(line, buf[0])
	}
}

func fdSet(set *syscall.FdSet, fd int) {
	bits := int(unsafe.Sizeof(set.Bits[0]) * 8)
	set.Bits[fd/bits] |= 1 << (uint(fd) % uint(bits))
}

func fdIsSet(set *syscall.FdSet, fd int) bool {
	bits := int(unsafe.Sizeof(set.Bits[0]) * 8)
	return (set.Bits[fd/bits] & (1 << (uint(fd) % uint(bits)))) != 0
}

func getTermios(fd uintptr) (syscall.Termios, error) {
	var termios syscall.Termios
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd, syscall.TCGETS, uintptr(unsafe.Pointer(&termios)))
	if errno != 0 {
		return syscall.Termios{}, errno
	}
	return termios, nil
}

func setTermios(fd uintptr, termios *syscall.Termios) error {
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd, syscall.TCSETS, uintptr(unsafe.Pointer(termios)))
	if errno != 0 {
		return errno
	}
	return nil
}

// Run parses global flags and dispatches to the requested subcommand.
func (a *App) Run(ctx context.Context, args []string) int {
	global := flag.NewFlagSet("podctl", flag.ContinueOnError)
	global.SetOutput(a.Stderr)
	global.Usage = a.printUsage

	cfgPath := global.String("config", config.DefaultConfigPath, "Path to host config.toml")
	repoFlag := global.String("repo", "", "Path to podman stack repository")
	stateDirFlag := global.String("state-dir", "", "Path to podctl state directory")
	varsPathFlag := global.String("vars", "", "Path to host vars.toml")
	jsonOut := global.Bool("json", false, "Emit JSON output")

	if err := global.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 1
	}

	rest := global.Args()
	if len(rest) == 0 || rest[0] == "help" || rest[0] == "-h" || rest[0] == "--help" {
		if err := a.writeUsage(a.Stdout); err != nil {
			a.writeStderr("[ERROR] %v\n", err)
			return 1
		}
		return 0
	}

	cmd := rest[0]
	subArgs := rest[1:]

	if cmd == "version" {
		if err := a.runVersionCmd(subArgs); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return 0
			}
			a.writeStderr("[ERROR] %v\n", err)
			return 1
		}
		return 0
	}
	if cmd == "completion" {
		if err := a.runCompletionCmd(subArgs); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return 0
			}
			a.writeStderr("[ERROR] %v\n", err)
			return 1
		}
		return 0
	}

	hostCfg, err := config.LoadHostConfig(*cfgPath)
	if err != nil {
		if cmd == "__complete" {
			return 0
		}
		a.writeStderr("[ERROR] %v\n", err)
		return 1
	}
	if *repoFlag != "" {
		hostCfg.RepoPath = *repoFlag
	}
	if *stateDirFlag != "" {
		hostCfg.StateDir = *stateDirFlag
	}
	if *varsPathFlag != "" {
		hostCfg.VarsPath = *varsPathFlag
	}
	if hostCfg.RepoPath == "" {
		cwd, cwdErr := os.Getwd()
		if cwdErr == nil {
			hostCfg.RepoPath = cwd
		}
	}

	gopts := globalOpts{
		cfgPath:  *cfgPath,
		repoFlag: *repoFlag,
		stateDir: *stateDirFlag,
		varsPath: *varsPathFlag,
		jsonOut:  *jsonOut,
	}
	if err := a.dispatch(ctx, cmd, subArgs, hostCfg, gopts); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		a.writeStderr("[ERROR] %v\n", err)
		return 1
	}
	return 0
}

func (a *App) newFlagSet(name, usage string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(a.Stderr)
	fs.Usage = func() {
		// Ignore usage write errors because flag.FlagSet.Usage does not return an error.
		_, _ = fmt.Fprintf(a.Stderr, "Usage: %s\n", usage)
		fs.PrintDefaults()
	}
	return fs
}

func (a *App) runVersionCmd(args []string) error {
	fs := a.newFlagSet("version", "podctl version")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("usage: podctl version")
	}
	_, err := fmt.Fprintf(a.Stdout, "podctl %s\n", resolveVersion(Version, debug.ReadBuildInfo))
	return err
}

func resolveVersion(configured string, readBuildInfo func() (*debug.BuildInfo, bool)) string {
	trimmed := strings.TrimSpace(configured)
	if trimmed != "" && trimmed != "dev" {
		return trimmed
	}
	if readBuildInfo != nil {
		if info, ok := readBuildInfo(); ok && info != nil {
			var vcsTime, vcsRev string
			for _, s := range info.Settings {
				switch s.Key {
				case "vcs.time":
					vcsTime = s.Value
				case "vcs.revision":
					vcsRev = s.Value
				}
			}
			if parsed, err := time.Parse(time.RFC3339Nano, vcsTime); err == nil {
				return vcs.FormatVersion(parsed, vcsRev)
			}
		}
	}
	return "dev"
}

func (a *App) dispatch(ctx context.Context, cmd string, args []string, hostCfg config.HostConfig, gopts globalOpts) error {
	prov := sysuser.NewProvisioner(a.Runner)
	store := state.NewStore(hostCfg.StateDir)
	eng := &reconcile.Engine{
		Runner:      a.Runner,
		Provisioner: prov,
		StateStore:  store,
		Prompter:    a.Prompter,
		Out:         a.Stderr,
	}
	flt := &fleet.Manager{
		Runner:      a.Runner,
		Provisioner: prov,
		StateStore:  store,
	}

	switch cmd {
	case "apply", "diff":
		return a.runApplyCmd(ctx, cmd, args, hostCfg, eng, gopts.jsonOut)
	case "remove":
		return a.runRemoveCmd(ctx, args, hostCfg, eng)
	case "sync":
		return a.runSyncCmd(ctx, args, hostCfg, eng, gopts)
	case "self-build":
		return a.runSelfBuildCmd(ctx, args, hostCfg)
	case "ps":
		return a.runPSCmd(ctx, args, hostCfg, flt, gopts.jsonOut)
	case "status":
		return a.runStatusCmd(ctx, args, hostCfg, flt, gopts.jsonOut)
	case "start", "stop", "restart":
		return a.runControlCmd(ctx, cmd, args, hostCfg, flt)
	case "logs":
		return a.runLogsCmd(ctx, args, hostCfg, flt)
	case "exec":
		return a.runExecCmd(ctx, args, hostCfg, flt)
	case "inspect":
		return a.runInspectCmd(ctx, args, hostCfg, flt)
	case "stats":
		return a.runStatsCmd(ctx, args, hostCfg, flt, gopts.jsonOut)
	case "top":
		return a.runTopCmd(ctx, args, hostCfg, flt)
	case "port":
		return a.runPortCmd(ctx, args, hostCfg, flt)
	case "cp":
		return a.runCopyCmd(ctx, args, hostCfg, flt)
	case "healthcheck":
		return a.runHealthcheckCmd(ctx, args, hostCfg, flt)
	case "container":
		return a.runContainerCmd(ctx, args, hostCfg, flt, gopts.jsonOut)
	case "secret":
		return a.runSecretCmd(ctx, args, hostCfg, flt, gopts.jsonOut)
	case "volume":
		return a.runVolumeCmd(ctx, args, hostCfg, flt, gopts.jsonOut)
	case "image":
		return a.runImageCmd(ctx, args, hostCfg, flt, gopts.jsonOut)
	case "images":
		return a.runImageCmd(ctx, append([]string{"ls"}, args...), hostCfg, flt, gopts.jsonOut)
	case "network":
		return a.runNetworkCmd(ctx, args, hostCfg, flt, gopts.jsonOut)
	case "pod":
		return a.runPodCmd(ctx, args, hostCfg, flt, gopts.jsonOut)
	case "system":
		return a.runSystemCmd(ctx, args, hostCfg, flt, gopts.jsonOut)
	case "update":
		return a.runUpdateCmd(ctx, args, hostCfg, prov, store, gopts.jsonOut)
	case "doctor":
		return a.runDoctorCmd(ctx, args, flt, gopts.jsonOut)
	case "__complete":
		return a.runDynamicCompleteCmd(args, hostCfg)
	default:
		return fmt.Errorf("unknown command: %s", cmd)
	}
}

func (a *App) runApplyCmd(ctx context.Context, cmd string, args []string, hostCfg config.HostConfig, eng *reconcile.Engine, jsonOut bool) error {
	fs := a.newFlagSet(cmd, fmt.Sprintf("podctl %s [FLAGS] [stack...]", cmd))
	noStart := fs.Bool("no-start", false, "Install units without starting services")
	dryRun := fs.Bool("dry-run", cmd == "diff", "Preview changes without modifying the host")
	allowRootful := fs.Bool("rootful", false, "Allow installing rootful stacks under root")
	updateMode := fs.String("update-mode", "", "Override update mode (delayed, podman, none)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	stacks, err := config.DiscoverStacks(hostCfg.RepoPath)
	if err != nil {
		return err
	}
	report, err := eng.Apply(ctx, stacks, fs.Args(), reconcile.Options{
		DryRun:           *dryRun || cmd == "diff",
		NoStart:          *noStart,
		AllowRootful:     *allowRootful,
		UpdateModeOver:   *updateMode,
		BinPath:          hostCfg.BinPath,
		VarsPath:         hostCfg.VarsPath,
		ResticConfDir:    hostCfg.ResticConfDir,
		ResticConfigPath: hostCfg.ResticConfigPath,
	})
	if err != nil {
		return err
	}
	return a.outputReport(report, jsonOut)
}

func (a *App) runRemoveCmd(ctx context.Context, args []string, hostCfg config.HostConfig, eng *reconcile.Engine) error {
	fs := a.newFlagSet("remove", "podctl remove [--purge-user] <stack>")
	purgeUser := fs.Bool("purge-user", false, "Also remove the dedicated Linux user and home directory")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("usage: podctl remove [--purge-user] <stack>")
	}
	stacks, err := config.DiscoverStacks(hostCfg.RepoPath)
	if err != nil {
		return err
	}
	return eng.Remove(ctx, stacks, fs.Arg(0), *purgeUser)
}

func (a *App) runSyncCmd(ctx context.Context, args []string, hostCfg config.HostConfig, eng *reconcile.Engine, gopts globalOpts) error {
	fs := a.newFlagSet("sync", "podctl sync [FLAGS] [stack...]")
	branch := fs.String("branch", "main", "Branch or bookmark to sync")
	allowDirty := fs.Bool("allow-dirty", false, "Allow syncing with uncommitted changes")
	skipTests := fs.Bool("skip-tests", false, "Skip go test -race during self-build")
	allowRootful := fs.Bool("rootful", false, "Allow installing rootful stacks under root")
	if err := fs.Parse(args); err != nil {
		return err
	}
	syncRes, err := vcs.Sync(ctx, a.Runner, hostCfg.RepoPath, *branch, *allowDirty)
	if err != nil {
		return err
	}
	a.writeStderr("[INFO] Synced %s (%s -> %s)\n", syncRes.VCS, shortRev(syncRes.BeforeRev), shortRev(syncRes.AfterRev))
	needRebuild := syncRes.GoChanged
	if !needRebuild {
		if builtRev := vcs.ExtractVersionCommit(resolveVersion(Version, debug.ReadBuildInfo)); builtRev != "" && !vcs.SameCommitPrefix(builtRev, syncRes.AfterRev) {
			goChanged, diffErr := vcs.HasGoSourceChangeBetween(ctx, a.Runner, hostCfg.RepoPath, syncRes.VCS, builtRev, syncRes.AfterRev)
			if diffErr != nil {
				a.writeStderr("[WARN] Cannot compare running binary commit %s against %s (%v). Skipping automatic rebuild.\n", shortRev(builtRev), shortRev(syncRes.AfterRev), diffErr)
			} else if goChanged {
				needRebuild = true
			}
		}
	}
	if needRebuild {
		a.writeStderr("[INFO] Go source changed. Rebuilding podctl.\n")
		if err := vcs.SelfBuild(ctx, a.Runner, hostCfg.RepoPath, hostCfg.BinPath, *skipTests); err != nil {
			return err
		}
		reexecArgs := []string{"--config", gopts.cfgPath}
		if gopts.repoFlag != "" {
			reexecArgs = append(reexecArgs, "--repo", gopts.repoFlag)
		}
		if gopts.stateDir != "" {
			reexecArgs = append(reexecArgs, "--state-dir", gopts.stateDir)
		}
		if gopts.varsPath != "" {
			reexecArgs = append(reexecArgs, "--vars", gopts.varsPath)
		}
		if gopts.jsonOut {
			reexecArgs = append(reexecArgs, "--json")
		}
		reexecArgs = append(reexecArgs, "apply")
		if *allowRootful {
			reexecArgs = append(reexecArgs, "--rootful")
		}
		reexecArgs = append(reexecArgs, fs.Args()...)
		_, err := a.Runner.Run(ctx, execx.RunOptions{
			Stdin:  a.Stdin,
			Stdout: a.Stdout,
			Stderr: a.Stderr,
		}, hostCfg.BinPath, reexecArgs...)
		return err
	}
	stacks, err := config.DiscoverStacks(hostCfg.RepoPath)
	if err != nil {
		return err
	}
	report, err := eng.Apply(ctx, stacks, fs.Args(), reconcile.Options{
		AllowRootful:     *allowRootful,
		BinPath:          hostCfg.BinPath,
		VarsPath:         hostCfg.VarsPath,
		ResticConfDir:    hostCfg.ResticConfDir,
		ResticConfigPath: hostCfg.ResticConfigPath,
	})
	if err != nil {
		return err
	}
	return a.outputReport(report, gopts.jsonOut)
}

func (a *App) runSelfBuildCmd(ctx context.Context, args []string, hostCfg config.HostConfig) error {
	fs := a.newFlagSet("self-build", "podctl self-build [--skip-tests]")
	skipTests := fs.Bool("skip-tests", false, "Skip go test -race before building")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("usage: podctl self-build [--skip-tests]")
	}
	if err := vcs.SelfBuild(ctx, a.Runner, hostCfg.RepoPath, hostCfg.BinPath, *skipTests); err != nil {
		return err
	}
	a.writeStderr("[INFO] Built and installed %s\n", hostCfg.BinPath)
	return nil
}

func (a *App) runPSCmd(ctx context.Context, args []string, hostCfg config.HostConfig, flt *fleet.Manager, jsonOut bool) error {
	fs := a.newFlagSet("ps", "podctl ps [stack...]")
	if err := fs.Parse(args); err != nil {
		return err
	}
	stacks, err := config.DiscoverStacks(hostCfg.RepoPath)
	if err != nil {
		return err
	}
	rows, err := flt.PS(ctx, stacks, fs.Args())
	if err != nil {
		return err
	}
	return a.outputPS(rows, jsonOut)
}

func (a *App) runStatusCmd(ctx context.Context, args []string, hostCfg config.HostConfig, flt *fleet.Manager, jsonOut bool) error {
	fs := a.newFlagSet("status", "podctl status [stack...]")
	if err := fs.Parse(args); err != nil {
		return err
	}
	stacks, err := config.DiscoverStacks(hostCfg.RepoPath)
	if err != nil {
		return err
	}
	statuses, err := flt.Status(ctx, stacks, fs.Args())
	if err != nil {
		return err
	}
	return a.outputStatus(statuses, jsonOut)
}

func (a *App) runControlCmd(ctx context.Context, cmd string, args []string, hostCfg config.HostConfig, flt *fleet.Manager) error {
	fs := a.newFlagSet(cmd, fmt.Sprintf("podctl %s <stack...>", cmd))
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() == 0 {
		return fmt.Errorf("usage: podctl %s <stack...>", cmd)
	}
	stacks, err := config.DiscoverStacks(hostCfg.RepoPath)
	if err != nil {
		return err
	}
	for _, name := range fs.Args() {
		st, ok := stacks[name]
		if !ok {
			return fmt.Errorf("unknown stack: %s", name)
		}
		if err := flt.Control(ctx, st, cmd); err != nil {
			return err
		}
	}
	return nil
}

func (a *App) runLogsCmd(ctx context.Context, args []string, hostCfg config.HostConfig, flt *fleet.Manager) error {
	fs := a.newFlagSet("logs", "podctl logs [-f] [-n lines] [--since time] <stack> [container]")
	follow := fs.Bool("f", false, "Follow log output")
	lines := fs.Int("n", 100, "Number of lines to show")
	since := fs.String("since", "", "Show logs since timestamp")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *lines <= 0 {
		return errors.New("logs -n must be a positive integer")
	}
	if fs.NArg() < 1 || fs.NArg() > 2 {
		return errors.New("usage: podctl logs [-f] [-n lines] [--since time] <stack> [container]")
	}
	stacks, err := config.DiscoverStacks(hostCfg.RepoPath)
	if err != nil {
		return err
	}
	st, ok := stacks[fs.Arg(0)]
	if !ok {
		return fmt.Errorf("unknown stack: %s", fs.Arg(0))
	}
	container := ""
	if fs.NArg() == 2 {
		container = fs.Arg(1)
	}
	return flt.Logs(ctx, st, container, *follow, *lines, *since, a.Stdout, a.Stderr)
}

func (a *App) runExecCmd(ctx context.Context, args []string, hostCfg config.HostConfig, flt *fleet.Manager) error {
	fs := a.newFlagSet("exec", "podctl exec [-u user] <stack> <container> -- <command...>")
	var execUser string
	fs.StringVar(&execUser, "u", "", "Run command as container user or UID[:GID]")
	fs.StringVar(&execUser, "user", "", "Run command as container user or UID[:GID]")
	if err := fs.Parse(args); err != nil {
		return err
	}
	pos := fs.Args()
	if len(pos) < 3 {
		return errors.New("usage: podctl exec [-u user] <stack> <container> -- <command...>")
	}
	cmdArgs := pos[2:]
	if len(cmdArgs) > 0 && cmdArgs[0] == "--" {
		cmdArgs = cmdArgs[1:]
	}
	if len(cmdArgs) == 0 {
		return errors.New("usage: podctl exec [-u user] <stack> <container> -- <command...>")
	}
	stacks, err := config.DiscoverStacks(hostCfg.RepoPath)
	if err != nil {
		return err
	}
	st, ok := stacks[pos[0]]
	if !ok {
		return fmt.Errorf("unknown stack: %s", pos[0])
	}
	return flt.Exec(ctx, st, pos[1], cmdArgs, fleet.ExecOptions{User: execUser}, a.Stdin, a.Stdout, a.Stderr)
}

func (a *App) runDoctorCmd(ctx context.Context, args []string, flt *fleet.Manager, jsonOut bool) error {
	fs := a.newFlagSet("doctor", "podctl doctor")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("usage: podctl doctor")
	}
	checks := flt.Doctor(ctx)
	if err := a.outputDoctor(checks, jsonOut); err != nil {
		return err
	}
	for _, c := range checks {
		if !c.OK {
			return errors.New("one or more prerequisite checks failed")
		}
	}
	return nil
}

func (a *App) runSecretCmd(ctx context.Context, args []string, hostCfg config.HostConfig, flt *fleet.Manager, jsonOut bool) error {
	fs := a.newFlagSet("secret", "podctl secret <list|inspect|set|rm> <stack> [name...]")
	if err := fs.Parse(args); err != nil {
		return err
	}
	pos := fs.Args()
	if len(pos) < 1 {
		return errors.New("usage: podctl secret <list|inspect|set|rm> <stack> [name...]")
	}
	sub := pos[0]
	subArgs := pos[1:]

	switch sub {
	case "list", "ls":
		subFS := a.newFlagSet("secret list", "podctl secret list [-a|--all] <stack>")
		var includeAll bool
		subFS.BoolVar(&includeAll, "a", false, "Include undeclared secrets from the Podman store")
		subFS.BoolVar(&includeAll, "all", false, "Include undeclared secrets from the Podman store")
		if err := subFS.Parse(subArgs); err != nil {
			return err
		}
		if subFS.NArg() != 1 {
			return errors.New("usage: podctl secret list [-a|--all] <stack>")
		}
		st, err := lookupStackArg(hostCfg.RepoPath, subFS.Arg(0))
		if err != nil {
			return err
		}
		var items []fleet.SecretStatus
		if includeAll {
			items, err = flt.SecretListAll(ctx, st)
		} else {
			items, err = flt.SecretList(ctx, st)
		}
		if err != nil {
			return err
		}
		if jsonOut {
			return writeJSON(a.Stdout, items)
		}
		tw := tabwriter.NewWriter(a.Stdout, 0, 4, 2, ' ', 0)
		ew := &errWriter{w: tw}
		if includeAll {
			ew.println("STACK\tUSER\tSECRET\tEXISTS\tDECLARED")
			for _, item := range items {
				decl := false
				if item.Declared != nil {
					decl = *item.Declared
				}
				ew.printf("%s\t%s\t%s\t%t\t%t\n", item.Stack, item.User, item.Name, item.Exists, decl)
			}
		} else {
			ew.println("STACK\tUSER\tSECRET\tEXISTS")
			for _, item := range items {
				ew.printf("%s\t%s\t%s\t%t\n", item.Stack, item.User, item.Name, item.Exists)
			}
		}
		if ew.err != nil {
			return ew.err
		}
		return tw.Flush()
	case "inspect":
		subFS := a.newFlagSet("secret inspect", "podctl secret inspect [--showsecret] <stack> <name>")
		showSecret := subFS.Bool("showsecret", false, "Include secret value in output")
		if err := subFS.Parse(subArgs); err != nil {
			return err
		}
		if subFS.NArg() != 2 {
			return errors.New("usage: podctl secret inspect [--showsecret] <stack> <name>")
		}
		st, err := lookupStackArg(hostCfg.RepoPath, subFS.Arg(0))
		if err != nil {
			return err
		}
		return flt.SecretInspect(ctx, st, subFS.Arg(1), *showSecret, a.Stdout, a.Stderr)
	case "set":
		subFS := a.newFlagSet("secret set", "podctl secret set <stack> <name>")
		if err := subFS.Parse(subArgs); err != nil {
			return err
		}
		if subFS.NArg() != 2 {
			return errors.New("usage: podctl secret set <stack> <name>")
		}
		st, err := lookupStackArg(hostCfg.RepoPath, subFS.Arg(0))
		if err != nil {
			return err
		}
		secretName := subFS.Arg(1)
		sensitive := true
		pattern := ""
		for _, spec := range st.Secrets {
			if spec.Name == secretName {
				sensitive = spec.Sensitive
				pattern = spec.Pattern
				break
			}
		}
		if a.Prompter == nil {
			return errors.New("secret set requires an interactive prompter")
		}
		val, err := a.Prompter.Prompt(ctx, secretName, sensitive)
		if err != nil {
			return err
		}
		if val == "" {
			return errors.New("secret value cannot be empty")
		}
		if pattern != "" {
			re, err := regexp.Compile(pattern)
			if err != nil {
				return fmt.Errorf("compile pattern for secret %s: %w", secretName, err)
			}
			if !re.MatchString(val) {
				return fmt.Errorf("value for secret %s does not match pattern %s", secretName, pattern)
			}
		}
		return flt.SecretSet(ctx, st, secretName, val)
	case "rm":
		subFS := a.newFlagSet("secret rm", "podctl secret rm <stack> <name...>")
		if err := subFS.Parse(subArgs); err != nil {
			return err
		}
		if subFS.NArg() < 2 {
			return errors.New("usage: podctl secret rm <stack> <name...>")
		}
		st, err := lookupStackArg(hostCfg.RepoPath, subFS.Arg(0))
		if err != nil {
			return err
		}
		return flt.SecretRemove(ctx, st, subFS.Args()[1:])
	default:
		return fmt.Errorf("unknown secret subcommand: %s", sub)
	}
}

func (a *App) runUpdateCmd(ctx context.Context, args []string, hostCfg config.HostConfig, prov *sysuser.Provisioner, store *state.Store, jsonOut bool) error {
	topFS := a.newFlagSet("update", "podctl update <check|run> [--min-age-days N] [--force] [stack...]")
	if err := topFS.Parse(args); err != nil {
		return err
	}
	pos := topFS.Args()
	if len(pos) < 1 {
		return errors.New("usage: podctl update <check|run> [--min-age-days N] [--pull-timeout DUR] [--build-timeout DUR] [--force] [stack...]")
	}
	sub := pos[0]
	if sub != "check" && sub != "run" {
		return fmt.Errorf("unknown update subcommand: %s", sub)
	}
	fs := a.newFlagSet("update "+sub, fmt.Sprintf("podctl update %s [--min-age-days N] [--pull-timeout DUR] [--build-timeout DUR] [--force] [stack...]", sub))
	minAge := fs.Int("min-age-days", 0, "Override minimum release age in days")
	pullTimeout := fs.Duration("pull-timeout", updater.DefaultPullTimeout, "Timeout for each podman image pull")
	buildTimeout := fs.Duration("build-timeout", updater.DefaultBuildTimeout, "Timeout for each podman image build")
	force := fs.Bool("force", false, "Ignore the 1-hour check interval and query upstream immediately")
	if err := fs.Parse(pos[1:]); err != nil {
		return err
	}
	if *pullTimeout < 0 {
		return fmt.Errorf("pull-timeout must be non-negative: %s", *pullTimeout)
	}
	if *buildTimeout < 0 {
		return fmt.Errorf("build-timeout must be non-negative: %s", *buildTimeout)
	}

	minAgeSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "min-age-days" {
			minAgeSet = true
		}
	})
	var minAgePtr *int
	if minAgeSet {
		if *minAge < 0 {
			return fmt.Errorf("min-age-days must be non-negative: %d", *minAge)
		}
		v := *minAge
		minAgePtr = &v
	}

	stacks, err := config.DiscoverStacks(hostCfg.RepoPath)
	if err != nil {
		return err
	}
	ordered, err := config.TopologicalOrder(stacks, fs.Args())
	if err != nil {
		return err
	}
	hostVars, err := config.LoadHostVars(hostCfg.VarsPath)
	if err != nil {
		return err
	}

	upd := updater.New(a.Runner, a.Selector, a.Stderr)
	if a.ModuleSelector != nil {
		upd.ModuleSelector = a.ModuleSelector
	}
	allResults := make([]updater.Result, 0)
	var errs []error

	explicitFilter := len(fs.Args()) > 0
	for _, st := range ordered {
		if !st.Update.HasUpdateTargets() {
			continue
		}
		if !explicitFilter {
			stState, stateErr := store.Load(st.Name)
			if stateErr != nil {
				errs = append(errs, stateErr)
				continue
			}
			if stState == nil || stState.UpdateMode != "delayed" {
				continue
			}
		}
		var user execx.TargetUser
		if st.Rootful {
			user = execx.TargetUser{Name: "root", UID: 0, GID: 0, Home: "/root"}
		} else {
			var found bool
			user, found, err = prov.Lookup(ctx, st.User)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			if !found {
				errs = append(errs, fmt.Errorf("user %s for stack %s does not exist", st.User, st.Name))
				continue
			}
			if err := sysuser.ValidateNonRootfulUser(user); err != nil {
				errs = append(errs, fmt.Errorf("stack %s: %w", st.Name, err))
				continue
			}
		}
		stackVars := make(map[string]string, len(st.HostVars))
		for _, hv := range st.HostVars {
			if val, ok := hostVars.Get(st.Name, hv.Name); ok {
				stackVars[hv.Name] = val
			}
		}
		res, updErr := upd.UpdateStack(ctx, st, user, updater.Options{
			MinAgeDays:   minAgePtr,
			DryRun:       sub == "check",
			Force:        *force,
			PullTimeout:  *pullTimeout,
			BuildTimeout: *buildTimeout,
			HostVars:     stackVars,
		})
		allResults = append(allResults, res...)
		if updErr != nil {
			errs = append(errs, updErr)
		}
	}

	if err := a.outputUpdate(allResults, jsonOut); err != nil {
		return err
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	return nil
}

func (a *App) outputUpdate(results []updater.Result, jsonOut bool) error {
	if jsonOut {
		return writeJSON(a.Stdout, results)
	}
	tw := tabwriter.NewWriter(a.Stdout, 0, 4, 2, ' ', 0)
	ew := &errWriter{w: tw}
	ew.println("STACK\tSERVICE\tACTION\tTARGET\tNEWER_MAJOR")
	for _, r := range results {
		target := r.TargetTag
		if target == "" {
			target = "-"
		}
		major := r.NewerMajorTag
		if major == "" {
			major = "-"
		}
		ew.printf("%s\t%s\t%s\t%s\t%s\n", r.Stack, r.Service, r.Action, target, major)
	}
	if ew.err != nil {
		return ew.err
	}
	return tw.Flush()
}

func (a *App) outputReport(report reconcile.Report, jsonOut bool) error {
	if jsonOut {
		return writeJSON(a.Stdout, report)
	}
	tw := tabwriter.NewWriter(a.Stdout, 0, 4, 2, ' ', 0)
	ew := &errWriter{w: tw}
	ew.println("STACK\tACTION\tPATH")
	for _, ch := range report.Changes {
		ew.printf("%s\t%s\t%s\n", ch.Stack, ch.Action, ch.Path)
	}
	if ew.err != nil {
		return ew.err
	}
	return tw.Flush()
}

func (a *App) outputPS(rows []fleet.ContainerRow, jsonOut bool) error {
	if jsonOut {
		return writeJSON(a.Stdout, rows)
	}
	tw := tabwriter.NewWriter(a.Stdout, 0, 4, 2, ' ', 0)
	ew := &errWriter{w: tw}
	ew.println("STACK\tUSER\tUNIT\tCONTAINER\tSTATE\tHEALTH\tSTATUS\tIMAGE")
	for _, r := range rows {
		unit := r.Unit
		if unit == "" {
			unit = "-"
		}
		ew.printf("%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", r.Stack, r.User, unit, r.Name, r.State, r.Health, r.Status, r.Image)
	}
	if ew.err != nil {
		return ew.err
	}
	return tw.Flush()
}

func (a *App) outputStatus(items []fleet.StackStatus, jsonOut bool) error {
	if jsonOut {
		return writeJSON(a.Stdout, items)
	}
	tw := tabwriter.NewWriter(a.Stdout, 0, 4, 2, ' ', 0)
	ew := &errWriter{w: tw}
	ew.println("STACK\tUSER\tSTATE\tSUBSTATE\tCONTAINERS\tTIMER")
	for _, it := range items {
		if !it.Applied {
			ew.printf("%s\t-\t%s\t-\t-\t-\n", it.Stack, it.State)
			continue
		}
		containers := "-"
		if it.ExpectedContainers > 0 {
			containers = fmt.Sprintf("%d/%d", it.RunningContainers, it.ExpectedContainers)
		}
		timer := it.Timer
		if it.TimerUnit == "" || timer == "" {
			timer = "-"
		}
		ew.printf("%s\t%s\t%s\t%s\t%s\t%s\n", it.Stack, it.User, it.State, it.SubState, containers, timer)
	}
	if ew.err != nil {
		return ew.err
	}
	return tw.Flush()
}

func (a *App) outputDoctor(checks []fleet.DoctorCheck, jsonOut bool) error {
	if jsonOut {
		return writeJSON(a.Stdout, checks)
	}
	tw := tabwriter.NewWriter(a.Stdout, 0, 4, 2, ' ', 0)
	ew := &errWriter{w: tw}
	ew.println("CHECK\tOK\tDETAIL")
	for _, c := range checks {
		ew.printf("%s\t%t\t%s\n", c.Name, c.OK, c.Detail)
	}
	if ew.err != nil {
		return ew.err
	}
	return tw.Flush()
}

func (a *App) outputImagePrune(items []fleet.ImagePruneResult, jsonOut bool) error {
	if jsonOut {
		return writeJSON(a.Stdout, items)
	}
	tw := tabwriter.NewWriter(a.Stdout, 0, 4, 2, ' ', 0)
	ew := &errWriter{w: tw}
	ew.println("STACK\tUSER\tPRUNED")
	for _, it := range items {
		if it.ErrorDetail != "" {
			ew.printf("%s\t%s\terror\n", it.Stack, it.User)
			continue
		}
		ew.printf("%s\t%s\t%d\n", it.Stack, it.User, len(it.Removed))
	}
	if ew.err != nil {
		return ew.err
	}
	return tw.Flush()
}

type errWriter struct {
	w   io.Writer
	err error
}

func (ew *errWriter) printf(format string, args ...any) {
	if ew.err != nil {
		return
	}
	_, ew.err = fmt.Fprintf(ew.w, format, args...)
}

func (ew *errWriter) println(args ...any) {
	if ew.err != nil {
		return
	}
	_, ew.err = fmt.Fprintln(ew.w, args...)
}

func (a *App) writeStderr(format string, args ...any) {
	// Ignore stderr write errors because diagnostic output is best-effort.
	_, _ = fmt.Fprintf(a.Stderr, format, args...)
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func shortRev(rev string) string {
	if len(rev) > 12 {
		return rev[:12]
	}
	return rev
}

func (a *App) printUsage() {
	// Ignore usage write errors because flag.FlagSet.Usage does not return an error.
	_ = a.writeUsage(a.Stdout)
}

func (a *App) writeUsage(w io.Writer) error {
	_, err := fmt.Fprint(w, `Usage: podctl [GLOBAL FLAGS] <command> [ARGS]

Manage multiple rootless Podman Quadlet stacks across dedicated Linux users.

Global Flags:
  --config <path>     Host config file (default: /etc/podctl/config.toml)
  --repo <path>       Path to the stack repository
  --state-dir <path>  Path to podctl state directory
  --vars <path>       Path to host vars.toml
  --json              Emit JSON output

Commands:
  apply [stack...]        Reconcile installed stacks, or install and reconcile named stacks
  diff [stack...]         Preview pending changes for installed or named stacks
  remove [--purge-user] <stack>  Stop a stack and remove its managed files and drops
  sync [stack...]         Pull git/jj updates, rebuild podctl if needed, and apply installed or named stacks
  self-build              Test, build, and install podctl from the repository
  ps [stack...]           List containers across all managed rootless users
  status [stack...]       Show systemd unit and timer status across stacks
  logs <stack> [ctr]      Show journalctl logs for a stack or container
  start|stop|restart <s>  Control stack systemd units
  exec [-u user] <stack> <ctr> --  Run a command inside a container
  inspect <stack> <ctr...>         Inspect container metadata
  stats [--no-stream] [stack...]   Show container resource usage across stacks
  top <stack> <ctr> [ps-opts...]   Show running processes in a container
  port <stack> [ctr]               Show container port mappings
  cp <stack> <src> <dst>           Copy files between host and container
  healthcheck run <stack> <ctr>    Run a container healthcheck
  container <subcmd> [ARGS]        Container ops (diff, start, stop, restart, kill, pause, unpause)
  secret <list|inspect|set|rm>     Manage Podman secrets for a stack
  volume <ls|inspect|create|rm|prune|export|import>  Manage stack volumes
  image <ls|inspect|rm|history|pull|tag|save|load|prune>  Manage stack images
  images [stack...]                List images across stacks (alias for image ls)
  network <ls|inspect|prune>       Manage stack networks
  pod <ps|inspect|stats|top>       Inspect and monitor stack pods
  system <df|prune|info|events>    Inspect disk usage, system info, events, or prune
  update <check|run>      Check or apply delayed SemVer image updates
  doctor                  Check host prerequisites
  completion bash         Print bash tab-completion script
  version                 Show podctl version
`)
	return err
}
