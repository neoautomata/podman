// Package cli implements the podctl command-line interface.
package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"text/tabwriter"
	"unsafe"

	"github.com/podctl/podctl/internal/config"
	"github.com/podctl/podctl/internal/execx"
	"github.com/podctl/podctl/internal/fleet"
	"github.com/podctl/podctl/internal/oci"
	"github.com/podctl/podctl/internal/reconcile"
	"github.com/podctl/podctl/internal/state"
	"github.com/podctl/podctl/internal/sysuser"
	"github.com/podctl/podctl/internal/updater"
	"github.com/podctl/podctl/internal/vcs"
)

// Version is overridden at build time with -ldflags.
var Version = "dev"

// App holds injected dependencies for podctl execution.
type App struct {
	Runner   execx.Runner
	Selector oci.Selector
	Prompter reconcile.Prompter
	Stdin    io.Reader
	Stdout   io.Writer
	Stderr   io.Writer
}

type globalOpts struct {
	cfgPath  string
	repoFlag string
	stateDir string
	varsPath string
	jsonOut  bool
}

// NewDefaultApp constructs an App backed by real OS tools and OCI HTTPS client.
func NewDefaultApp() *App {
	return &App{
		Runner:   execx.NewOSRunner(),
		Selector: oci.NewClient(),
		Prompter: &TTYPrompter{In: os.Stdin, Err: os.Stderr},
		Stdin:    os.Stdin,
		Stdout:   os.Stdout,
		Stderr:   os.Stderr,
	}
}

// TTYPrompter reads interactive values from a terminal, hiding input when sensitive.
type TTYPrompter struct {
	In  *os.File
	Err io.Writer
}

// Prompt requests one value from the user. It fails closed if stdin is not a TTY.
func (p *TTYPrompter) Prompt(label string, sensitive bool) (string, error) {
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
		var restoreOnce sync.Once
		restore := func() {
			restoreOnce.Do(func() {
				// Ignore restore error during cleanup because the terminal may already be closed.
				_ = setTermios(p.In.Fd(), &origTermios)
			})
		}
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
		doneCh := make(chan struct{})
		go func() {
			select {
			case <-sigCh:
				restore()
			case <-doneCh:
			}
		}()
		defer func() {
			signal.Stop(sigCh)
			close(doneCh)
			restore()
			// Ignore newline write error during prompt cleanup because the value is already read.
			_, _ = fmt.Fprintln(p.Err)
		}()
	}
	reader := bufio.NewReader(p.In)
	line, err := reader.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	if err != nil && line == "" {
		return "", io.EOF
	}
	return strings.TrimRight(line, "\r\n"), nil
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
		if _, err := fmt.Fprintf(a.Stdout, "podctl %s\n", Version); err != nil {
			a.writeStderr("[ERROR] %v\n", err)
			return 1
		}
		return 0
	}

	hostCfg, err := config.LoadHostConfig(*cfgPath)
	if err != nil {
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
		fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
		fs.SetOutput(a.Stderr)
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
			DryRun:         *dryRun || cmd == "diff",
			NoStart:        *noStart,
			AllowRootful:   *allowRootful,
			UpdateModeOver: *updateMode,
			BinPath:        hostCfg.BinPath,
			VarsPath:       hostCfg.VarsPath,
		})
		if err != nil {
			return err
		}
		return a.outputReport(report, gopts.jsonOut)

	case "remove":
		fs := flag.NewFlagSet("remove", flag.ContinueOnError)
		fs.SetOutput(a.Stderr)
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

	case "sync":
		fs := flag.NewFlagSet("sync", flag.ContinueOnError)
		fs.SetOutput(a.Stderr)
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
		if syncRes.GoChanged {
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
			AllowRootful: *allowRootful,
			BinPath:      hostCfg.BinPath,
			VarsPath:     hostCfg.VarsPath,
		})
		if err != nil {
			return err
		}
		return a.outputReport(report, gopts.jsonOut)

	case "self-build":
		fs := flag.NewFlagSet("self-build", flag.ContinueOnError)
		fs.SetOutput(a.Stderr)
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

	case "ps":
		stacks, err := config.DiscoverStacks(hostCfg.RepoPath)
		if err != nil {
			return err
		}
		rows, err := flt.PS(ctx, stacks, args)
		if err != nil {
			return err
		}
		return a.outputPS(rows, gopts.jsonOut)

	case "status":
		stacks, err := config.DiscoverStacks(hostCfg.RepoPath)
		if err != nil {
			return err
		}
		statuses, err := flt.Status(ctx, stacks, args)
		if err != nil {
			return err
		}
		return a.outputStatus(statuses, gopts.jsonOut)

	case "start", "stop", "restart":
		if len(args) == 0 {
			return fmt.Errorf("usage: podctl %s <stack...>", cmd)
		}
		stacks, err := config.DiscoverStacks(hostCfg.RepoPath)
		if err != nil {
			return err
		}
		for _, name := range args {
			st, ok := stacks[name]
			if !ok {
				return fmt.Errorf("unknown stack: %s", name)
			}
			if err := flt.Control(ctx, st, cmd); err != nil {
				return err
			}
		}
		return nil

	case "logs":
		fs := flag.NewFlagSet("logs", flag.ContinueOnError)
		fs.SetOutput(a.Stderr)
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

	case "exec":
		if len(args) < 3 {
			return errors.New("usage: podctl exec <stack> <container> -- <command...>")
		}
		stacks, err := config.DiscoverStacks(hostCfg.RepoPath)
		if err != nil {
			return err
		}
		st, ok := stacks[args[0]]
		if !ok {
			return fmt.Errorf("unknown stack: %s", args[0])
		}
		cmdArgs := args[2:]
		if len(cmdArgs) > 0 && cmdArgs[0] == "--" {
			cmdArgs = cmdArgs[1:]
		}
		return flt.Exec(ctx, st, args[1], cmdArgs, a.Stdin, a.Stdout, a.Stderr)

	case "secret":
		return a.runSecretCmd(ctx, args, hostCfg, flt, gopts.jsonOut)

	case "volume":
		return a.runVolumeCmd(ctx, args, hostCfg, flt)

	case "update":
		return a.runUpdateCmd(ctx, args, hostCfg, prov, gopts.jsonOut)

	case "doctor":
		if len(args) != 0 {
			return errors.New("usage: podctl doctor")
		}
		checks := flt.Doctor(ctx)
		if err := a.outputDoctor(checks, gopts.jsonOut); err != nil {
			return err
		}
		for _, c := range checks {
			if !c.OK {
				return errors.New("one or more prerequisite checks failed")
			}
		}
		return nil

	default:
		return fmt.Errorf("unknown command: %s", cmd)
	}
}

func (a *App) runSecretCmd(ctx context.Context, args []string, hostCfg config.HostConfig, flt *fleet.Manager, jsonOut bool) error {
	if len(args) < 2 {
		return errors.New("usage: podctl secret <list|set> <stack> [name]")
	}
	stacks, err := config.DiscoverStacks(hostCfg.RepoPath)
	if err != nil {
		return err
	}
	st, ok := stacks[args[1]]
	if !ok {
		return fmt.Errorf("unknown stack: %s", args[1])
	}
	switch args[0] {
	case "list":
		if len(args) != 2 {
			return errors.New("usage: podctl secret list <stack>")
		}
		items, err := flt.SecretList(ctx, st)
		if err != nil {
			return err
		}
		if jsonOut {
			return writeJSON(a.Stdout, items)
		}
		tw := tabwriter.NewWriter(a.Stdout, 0, 4, 2, ' ', 0)
		ew := &errWriter{w: tw}
		ew.println("STACK\tUSER\tSECRET\tEXISTS")
		for _, item := range items {
			ew.printf("%s\t%s\t%s\t%t\n", item.Stack, item.User, item.Name, item.Exists)
		}
		if ew.err != nil {
			return ew.err
		}
		return tw.Flush()
	case "set":
		if len(args) != 3 {
			return errors.New("usage: podctl secret set <stack> <name>")
		}
		secretName := args[2]
		sensitive := true
		pattern := ""
		for _, spec := range st.Secrets {
			if spec.Name == secretName {
				sensitive = spec.Sensitive
				pattern = spec.Pattern
				break
			}
		}
		val, err := a.Prompter.Prompt(secretName, sensitive)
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
	default:
		return fmt.Errorf("unknown secret subcommand: %s", args[0])
	}
}

func (a *App) runVolumeCmd(ctx context.Context, args []string, hostCfg config.HostConfig, flt *fleet.Manager) error {
	if len(args) != 4 {
		return errors.New("usage: podctl volume <export|import> <stack> <volume> <file>")
	}
	stacks, err := config.DiscoverStacks(hostCfg.RepoPath)
	if err != nil {
		return err
	}
	st, ok := stacks[args[1]]
	if !ok {
		return fmt.Errorf("unknown stack: %s", args[1])
	}
	switch args[0] {
	case "export":
		return flt.VolumeExport(ctx, st, args[2], args[3])
	case "import":
		return flt.VolumeImport(ctx, st, args[2], args[3])
	default:
		return fmt.Errorf("unknown volume subcommand: %s", args[0])
	}
}

func (a *App) runUpdateCmd(ctx context.Context, args []string, hostCfg config.HostConfig, prov *sysuser.Provisioner, jsonOut bool) error {
	if len(args) < 1 {
		return errors.New("usage: podctl update <check|run> [--min-age-days N] [stack...]")
	}
	sub := args[0]
	if sub != "check" && sub != "run" {
		return fmt.Errorf("unknown update subcommand: %s", sub)
	}
	fs := flag.NewFlagSet("update "+sub, flag.ContinueOnError)
	fs.SetOutput(a.Stderr)
	minAge := fs.Int("min-age-days", -1, "Override minimum release age in days")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}

	stacks, err := config.DiscoverStacks(hostCfg.RepoPath)
	if err != nil {
		return err
	}
	ordered, err := config.TopologicalOrder(stacks, fs.Args())
	if err != nil {
		return err
	}

	var minAgePtr *int
	if *minAge >= 0 {
		v := *minAge
		minAgePtr = &v
	}

	upd := updater.New(a.Runner, a.Selector, a.Stderr)
	allResults := make([]updater.Result, 0)
	var errs []error

	for _, st := range ordered {
		if len(st.Update.Images) == 0 {
			continue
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
		}
		res, updErr := upd.UpdateStack(ctx, st, user, updater.Options{
			MinAgeDays: minAgePtr,
			DryRun:     sub == "check",
		})
		allResults = append(allResults, res...)
		if updErr != nil {
			errs = append(errs, updErr)
		}
	}

	if jsonOut {
		if err := writeJSON(a.Stdout, allResults); err != nil {
			return err
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	return nil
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
	ew.println("STACK\tUSER\tCONTAINER\tSTATE\tHEALTH\tSTATUS\tIMAGE")
	for _, r := range rows {
		ew.printf("%s\t%s\t%s\t%s\t%s\t%s\t%s\n", r.Stack, r.User, r.Name, r.State, r.Health, r.Status, r.Image)
	}
	if ew.err != nil {
		return ew.err
	}
	return tw.Flush()
}

func (a *App) outputStatus(items []fleet.UnitStatus, jsonOut bool) error {
	if jsonOut {
		return writeJSON(a.Stdout, items)
	}
	tw := tabwriter.NewWriter(a.Stdout, 0, 4, 2, ' ', 0)
	ew := &errWriter{w: tw}
	ew.println("STACK\tUSER\tUNIT\tACTIVE\tSUBSTATE\tTIMER")
	for _, it := range items {
		ew.printf("%s\t%s\t%s\t%s\t%s\t%s\n", it.Stack, it.User, it.Unit, it.Active, it.SubState, it.Timer)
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
  apply [stack...]        Provision users, install units/templates/drops, and start stacks
  diff [stack...]         Preview pending changes without modifying the host
  remove [--purge-user] <stack>  Stop a stack and remove its managed files and drops
  sync [stack...]         Pull git/jj updates, rebuild podctl if needed, and apply
  self-build              Test, build, and install podctl from the repository
  ps [stack...]           List containers across all managed rootless users
  status [stack...]       Show systemd unit and timer status across stacks
  logs <stack> [ctr]      Show journalctl logs for a stack or container
  start|stop|restart <s>  Control stack systemd units
  exec <stack> <ctr> --   Run a command inside a container
  secret <list|set>       Inspect or set Podman secrets for a stack
  volume <export|import>  Export or import a stack volume archive
  update <check|run>      Check or apply delayed SemVer image updates
  doctor                  Check host prerequisites
  version                 Show podctl version
`)
	return err
}
