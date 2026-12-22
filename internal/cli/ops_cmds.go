package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"text/tabwriter"

	"github.com/podctl/podctl/internal/config"
	"github.com/podctl/podctl/internal/fleet"
)

func (a *App) confirmAction(ctx context.Context, label string, force bool) (bool, error) {
	if force {
		return true, nil
	}
	if a.Prompter == nil {
		return false, fmt.Errorf("%s requires -f or interactive confirmation", label)
	}
	answer, err := a.Prompter.Prompt(ctx, label+" (y/N)", false)
	if err != nil {
		return false, err
	}
	reply := strings.ToLower(strings.TrimSpace(answer))
	return reply == "y" || reply == "yes", nil
}

func validateStackFilter(stacks map[string]*config.Stack, names []string) error {
	for _, name := range names {
		if _, ok := stacks[name]; !ok {
			return fmt.Errorf("unknown stack: %s", name)
		}
	}
	return nil
}

func lookupStackArg(repoPath, stackName string) (*config.Stack, error) {
	stacks, err := config.DiscoverStacks(repoPath)
	if err != nil {
		return nil, err
	}
	st, ok := stacks[stackName]
	if !ok {
		return nil, fmt.Errorf("unknown stack: %s", stackName)
	}
	return st, nil
}

func (a *App) runSystemCmd(ctx context.Context, args []string, hostCfg config.HostConfig, flt *fleet.Manager, jsonOut bool) error {
	fs := a.newFlagSet("system", "podctl system <df|prune|info|events> [ARGS]")
	if err := fs.Parse(args); err != nil {
		return err
	}
	pos := fs.Args()
	if len(pos) < 1 {
		return errors.New("usage: podctl system <df|prune|info|events> [ARGS]")
	}
	sub := pos[0]
	subArgs := pos[1:]

	switch sub {
	case "df":
		subFS := a.newFlagSet("system df", "podctl system df [stack...]")
		if err := subFS.Parse(subArgs); err != nil {
			return err
		}
		stacks, err := config.DiscoverStacks(hostCfg.RepoPath)
		if err != nil {
			return err
		}
		rows, err := flt.SystemDF(ctx, stacks, subFS.Args())
		if err != nil {
			return err
		}
		return a.outputSystemDF(rows, jsonOut)
	case "prune":
		subFS := a.newFlagSet("system prune", "podctl system prune [-a|--all] [--volumes] [-f|--force] [stack...]")
		var all, volumes, force bool
		subFS.BoolVar(&all, "a", false, "Remove all unused images, not only dangling images")
		subFS.BoolVar(&all, "all", false, "Remove all unused images, not only dangling images")
		subFS.BoolVar(&volumes, "volumes", false, "Also prune unused volumes")
		subFS.BoolVar(&force, "f", false, "Do not prompt for confirmation")
		subFS.BoolVar(&force, "force", false, "Do not prompt for confirmation")
		if err := subFS.Parse(subArgs); err != nil {
			return err
		}
		stacks, err := config.DiscoverStacks(hostCfg.RepoPath)
		if err != nil {
			return err
		}
		if err := validateStackFilter(stacks, subFS.Args()); err != nil {
			return err
		}
		ok, err := a.confirmAction(ctx, "confirm system prune", force)
		if err != nil {
			return err
		}
		if !ok {
			a.writeStderr("[INFO] System prune canceled.\n")
			if jsonOut {
				return a.outputSystemPrune(make([]fleet.SystemPruneResult, 0), true)
			}
			return nil
		}
		results, pruneErr := flt.SystemPrune(ctx, stacks, subFS.Args(), fleet.SystemPruneOptions{
			All:     all,
			Volumes: volumes,
			Force:   true,
		})
		if results != nil {
			if outErr := a.outputSystemPrune(results, jsonOut); outErr != nil {
				if pruneErr != nil {
					return errors.Join(pruneErr, outErr)
				}
				return outErr
			}
		}
		return pruneErr
	case "info":
		subFS := a.newFlagSet("system info", "podctl system info [stack...]")
		if err := subFS.Parse(subArgs); err != nil {
			return err
		}
		stacks, err := config.DiscoverStacks(hostCfg.RepoPath)
		if err != nil {
			return err
		}
		rows, err := flt.SystemInfo(ctx, stacks, subFS.Args())
		if err != nil {
			return err
		}
		return a.outputSystemInfo(rows, jsonOut)
	case "events":
		subFS := a.newFlagSet("system events", "podctl system events [--since time] [--until time] <stack>")
		since := subFS.String("since", "", "Show events created since timestamp")
		until := subFS.String("until", "", "Show events created until timestamp")
		if err := subFS.Parse(subArgs); err != nil {
			return err
		}
		if subFS.NArg() != 1 {
			return errors.New("usage: podctl system events [--since time] [--until time] <stack>")
		}
		st, err := lookupStackArg(hostCfg.RepoPath, subFS.Arg(0))
		if err != nil {
			return err
		}
		return flt.SystemEvents(ctx, st, fleet.SystemEventsOptions{
			Since:   *since,
			Until:   *until,
			JSONOut: jsonOut,
		}, a.Stdout, a.Stderr)
	default:
		return fmt.Errorf("unknown system subcommand: %s", sub)
	}
}

func (a *App) runImageCmd(ctx context.Context, args []string, hostCfg config.HostConfig, flt *fleet.Manager, jsonOut bool) error {
	fs := a.newFlagSet("image", "podctl image <ls|inspect|rm|history|pull|tag|save|load|prune> [ARGS]")
	if err := fs.Parse(args); err != nil {
		return err
	}
	pos := fs.Args()
	if len(pos) < 1 {
		return errors.New("usage: podctl image <ls|inspect|rm|history|pull|tag|save|load|prune> [ARGS]")
	}
	sub := pos[0]
	subArgs := pos[1:]

	switch sub {
	case "ls", "list":
		subFS := a.newFlagSet("image ls", "podctl image ls [stack...]")
		if err := subFS.Parse(subArgs); err != nil {
			return err
		}
		stacks, err := config.DiscoverStacks(hostCfg.RepoPath)
		if err != nil {
			return err
		}
		rows, err := flt.ImageList(ctx, stacks, subFS.Args())
		if err != nil {
			return err
		}
		return a.outputImages(rows, jsonOut)
	case "inspect":
		subFS := a.newFlagSet("image inspect", "podctl image inspect <stack> <image...>")
		if err := subFS.Parse(subArgs); err != nil {
			return err
		}
		if subFS.NArg() < 2 {
			return errors.New("usage: podctl image inspect <stack> <image...>")
		}
		st, err := lookupStackArg(hostCfg.RepoPath, subFS.Arg(0))
		if err != nil {
			return err
		}
		return flt.ImageInspect(ctx, st, subFS.Args()[1:], a.Stdout, a.Stderr)
	case "rm", "rmi":
		subFS := a.newFlagSet("image rm", "podctl image rm [-f|--force] <stack> <image...>")
		var force bool
		subFS.BoolVar(&force, "f", false, "Force image removal")
		subFS.BoolVar(&force, "force", false, "Force image removal")
		if err := subFS.Parse(subArgs); err != nil {
			return err
		}
		if subFS.NArg() < 2 {
			return errors.New("usage: podctl image rm [-f|--force] <stack> <image...>")
		}
		st, err := lookupStackArg(hostCfg.RepoPath, subFS.Arg(0))
		if err != nil {
			return err
		}
		return flt.ImageRemove(ctx, st, subFS.Args()[1:], force, a.Stdout, a.Stderr)
	case "history":
		subFS := a.newFlagSet("image history", "podctl image history <stack> <image>")
		if err := subFS.Parse(subArgs); err != nil {
			return err
		}
		if subFS.NArg() != 2 {
			return errors.New("usage: podctl image history <stack> <image>")
		}
		st, err := lookupStackArg(hostCfg.RepoPath, subFS.Arg(0))
		if err != nil {
			return err
		}
		return flt.ImageHistory(ctx, st, subFS.Arg(1), jsonOut, a.Stdout, a.Stderr)
	case "pull":
		subFS := a.newFlagSet("image pull", "podctl image pull <stack> <image>")
		if err := subFS.Parse(subArgs); err != nil {
			return err
		}
		if subFS.NArg() != 2 {
			return errors.New("usage: podctl image pull <stack> <image>")
		}
		st, err := lookupStackArg(hostCfg.RepoPath, subFS.Arg(0))
		if err != nil {
			return err
		}
		return flt.ImagePull(ctx, st, subFS.Arg(1), a.Stdout, a.Stderr)
	case "tag":
		subFS := a.newFlagSet("image tag", "podctl image tag <stack> <source> <target>")
		if err := subFS.Parse(subArgs); err != nil {
			return err
		}
		if subFS.NArg() != 3 {
			return errors.New("usage: podctl image tag <stack> <source> <target>")
		}
		st, err := lookupStackArg(hostCfg.RepoPath, subFS.Arg(0))
		if err != nil {
			return err
		}
		return flt.ImageTag(ctx, st, subFS.Arg(1), subFS.Arg(2))
	case "save":
		subFS := a.newFlagSet("image save", "podctl image save <stack> <image> <file>")
		if err := subFS.Parse(subArgs); err != nil {
			return err
		}
		if subFS.NArg() != 3 {
			return errors.New("usage: podctl image save <stack> <image> <file>")
		}
		st, err := lookupStackArg(hostCfg.RepoPath, subFS.Arg(0))
		if err != nil {
			return err
		}
		return flt.ImageSave(ctx, st, subFS.Arg(1), subFS.Arg(2))
	case "load":
		subFS := a.newFlagSet("image load", "podctl image load <stack> <file>")
		if err := subFS.Parse(subArgs); err != nil {
			return err
		}
		if subFS.NArg() != 2 {
			return errors.New("usage: podctl image load <stack> <file>")
		}
		st, err := lookupStackArg(hostCfg.RepoPath, subFS.Arg(0))
		if err != nil {
			return err
		}
		return flt.ImageLoad(ctx, st, subFS.Arg(1), a.Stdout, a.Stderr)
	case "prune":
		subFS := a.newFlagSet("image prune", "podctl image prune [-a|--all] [-f|--force] [stack...]")
		var all, force bool
		subFS.BoolVar(&all, "a", false, "Remove all unused images, not only dangling images")
		subFS.BoolVar(&all, "all", false, "Remove all unused images, not only dangling images")
		subFS.BoolVar(&force, "f", false, "Do not prompt for confirmation")
		subFS.BoolVar(&force, "force", false, "Do not prompt for confirmation")
		if err := subFS.Parse(subArgs); err != nil {
			return err
		}
		stacks, err := config.DiscoverStacks(hostCfg.RepoPath)
		if err != nil {
			return err
		}
		if err := validateStackFilter(stacks, subFS.Args()); err != nil {
			return err
		}
		ok, err := a.confirmAction(ctx, "confirm image prune", force)
		if err != nil {
			return err
		}
		if !ok {
			a.writeStderr("[INFO] Image prune canceled.\n")
			if jsonOut {
				return a.outputImagePrune(make([]fleet.ImagePruneResult, 0), true)
			}
			return nil
		}
		results, pruneErr := flt.ImagePrune(ctx, stacks, subFS.Args(), fleet.ImagePruneOptions{
			All:   all,
			Force: true,
		})
		if results != nil {
			if outErr := a.outputImagePrune(results, jsonOut); outErr != nil {
				if pruneErr != nil {
					return errors.Join(pruneErr, outErr)
				}
				return outErr
			}
		}
		return pruneErr
	default:
		return fmt.Errorf("unknown image subcommand: %s", sub)
	}
}

func (a *App) runVolumeCmd(ctx context.Context, args []string, hostCfg config.HostConfig, flt *fleet.Manager, jsonOut bool) error {
	fs := a.newFlagSet("volume", "podctl volume <ls|inspect|create|rm|prune|export|import> [ARGS]")
	if err := fs.Parse(args); err != nil {
		return err
	}
	pos := fs.Args()
	if len(pos) < 1 {
		return errors.New("usage: podctl volume <ls|inspect|create|rm|prune|export|import> [ARGS]")
	}
	sub := pos[0]
	subArgs := pos[1:]

	switch sub {
	case "ls", "list":
		subFS := a.newFlagSet("volume ls", "podctl volume ls [stack...]")
		if err := subFS.Parse(subArgs); err != nil {
			return err
		}
		stacks, err := config.DiscoverStacks(hostCfg.RepoPath)
		if err != nil {
			return err
		}
		rows, err := flt.VolumeList(ctx, stacks, subFS.Args())
		if err != nil {
			return err
		}
		return a.outputVolumes(rows, jsonOut)
	case "inspect":
		subFS := a.newFlagSet("volume inspect", "podctl volume inspect <stack> <volume...>")
		if err := subFS.Parse(subArgs); err != nil {
			return err
		}
		if subFS.NArg() < 2 {
			return errors.New("usage: podctl volume inspect <stack> <volume...>")
		}
		st, err := lookupStackArg(hostCfg.RepoPath, subFS.Arg(0))
		if err != nil {
			return err
		}
		return flt.VolumeInspect(ctx, st, subFS.Args()[1:], a.Stdout, a.Stderr)
	case "create":
		subFS := a.newFlagSet("volume create", "podctl volume create <stack> <volume>")
		if err := subFS.Parse(subArgs); err != nil {
			return err
		}
		if subFS.NArg() != 2 {
			return errors.New("usage: podctl volume create <stack> <volume>")
		}
		st, err := lookupStackArg(hostCfg.RepoPath, subFS.Arg(0))
		if err != nil {
			return err
		}
		return flt.VolumeCreate(ctx, st, subFS.Arg(1), a.Stdout, a.Stderr)
	case "rm":
		subFS := a.newFlagSet("volume rm", "podctl volume rm [-f|--force] <stack> <volume...>")
		var force bool
		subFS.BoolVar(&force, "f", false, "Force volume removal")
		subFS.BoolVar(&force, "force", false, "Force volume removal")
		if err := subFS.Parse(subArgs); err != nil {
			return err
		}
		if subFS.NArg() < 2 {
			return errors.New("usage: podctl volume rm [-f|--force] <stack> <volume...>")
		}
		st, err := lookupStackArg(hostCfg.RepoPath, subFS.Arg(0))
		if err != nil {
			return err
		}
		return flt.VolumeRemove(ctx, st, subFS.Args()[1:], force, a.Stdout, a.Stderr)
	case "prune":
		subFS := a.newFlagSet("volume prune", "podctl volume prune [-f|--force] [stack...]")
		var force bool
		subFS.BoolVar(&force, "f", false, "Do not prompt for confirmation")
		subFS.BoolVar(&force, "force", false, "Do not prompt for confirmation")
		if err := subFS.Parse(subArgs); err != nil {
			return err
		}
		stacks, err := config.DiscoverStacks(hostCfg.RepoPath)
		if err != nil {
			return err
		}
		if err := validateStackFilter(stacks, subFS.Args()); err != nil {
			return err
		}
		ok, err := a.confirmAction(ctx, "confirm volume prune", force)
		if err != nil {
			return err
		}
		if !ok {
			a.writeStderr("[INFO] Volume prune canceled.\n")
			if jsonOut {
				return a.outputVolumePrune(make([]fleet.VolumePruneResult, 0), true)
			}
			return nil
		}
		results, pruneErr := flt.VolumePrune(ctx, stacks, subFS.Args(), true)
		if results != nil {
			if outErr := a.outputVolumePrune(results, jsonOut); outErr != nil {
				if pruneErr != nil {
					return errors.Join(pruneErr, outErr)
				}
				return outErr
			}
		}
		return pruneErr
	case "export", "import":
		subFS := a.newFlagSet("volume "+sub, fmt.Sprintf("podctl volume %s <stack> <volume> <file>", sub))
		if err := subFS.Parse(subArgs); err != nil {
			return err
		}
		if subFS.NArg() != 3 {
			return fmt.Errorf("usage: podctl volume %s <stack> <volume> <file>", sub)
		}
		st, err := lookupStackArg(hostCfg.RepoPath, subFS.Arg(0))
		if err != nil {
			return err
		}
		if sub == "export" {
			return flt.VolumeExport(ctx, st, subFS.Arg(1), subFS.Arg(2))
		}
		return flt.VolumeImport(ctx, st, subFS.Arg(1), subFS.Arg(2))
	default:
		return fmt.Errorf("unknown volume subcommand: %s", sub)
	}
}

func (a *App) runNetworkCmd(ctx context.Context, args []string, hostCfg config.HostConfig, flt *fleet.Manager, jsonOut bool) error {
	fs := a.newFlagSet("network", "podctl network <ls|inspect|prune> [ARGS]")
	if err := fs.Parse(args); err != nil {
		return err
	}
	pos := fs.Args()
	if len(pos) < 1 {
		return errors.New("usage: podctl network <ls|inspect|prune> [ARGS]")
	}
	sub := pos[0]
	subArgs := pos[1:]

	switch sub {
	case "ls", "list":
		subFS := a.newFlagSet("network ls", "podctl network ls [stack...]")
		if err := subFS.Parse(subArgs); err != nil {
			return err
		}
		stacks, err := config.DiscoverStacks(hostCfg.RepoPath)
		if err != nil {
			return err
		}
		rows, err := flt.NetworkList(ctx, stacks, subFS.Args())
		if err != nil {
			return err
		}
		return a.outputNetworks(rows, jsonOut)
	case "inspect":
		subFS := a.newFlagSet("network inspect", "podctl network inspect <stack> <network...>")
		if err := subFS.Parse(subArgs); err != nil {
			return err
		}
		if subFS.NArg() < 2 {
			return errors.New("usage: podctl network inspect <stack> <network...>")
		}
		st, err := lookupStackArg(hostCfg.RepoPath, subFS.Arg(0))
		if err != nil {
			return err
		}
		return flt.NetworkInspect(ctx, st, subFS.Args()[1:], a.Stdout, a.Stderr)
	case "prune":
		subFS := a.newFlagSet("network prune", "podctl network prune [-f|--force] [stack...]")
		var force bool
		subFS.BoolVar(&force, "f", false, "Do not prompt for confirmation")
		subFS.BoolVar(&force, "force", false, "Do not prompt for confirmation")
		if err := subFS.Parse(subArgs); err != nil {
			return err
		}
		stacks, err := config.DiscoverStacks(hostCfg.RepoPath)
		if err != nil {
			return err
		}
		if err := validateStackFilter(stacks, subFS.Args()); err != nil {
			return err
		}
		ok, err := a.confirmAction(ctx, "confirm network prune", force)
		if err != nil {
			return err
		}
		if !ok {
			a.writeStderr("[INFO] Network prune canceled.\n")
			if jsonOut {
				return a.outputNetworkPrune(make([]fleet.NetworkPruneResult, 0), true)
			}
			return nil
		}
		results, pruneErr := flt.NetworkPrune(ctx, stacks, subFS.Args(), true)
		if results != nil {
			if outErr := a.outputNetworkPrune(results, jsonOut); outErr != nil {
				if pruneErr != nil {
					return errors.Join(pruneErr, outErr)
				}
				return outErr
			}
		}
		return pruneErr
	default:
		return fmt.Errorf("unknown network subcommand: %s", sub)
	}
}

func (a *App) runPodCmd(ctx context.Context, args []string, hostCfg config.HostConfig, flt *fleet.Manager, jsonOut bool) error {
	fs := a.newFlagSet("pod", "podctl pod <ps|inspect|stats|top> [ARGS]")
	if err := fs.Parse(args); err != nil {
		return err
	}
	pos := fs.Args()
	if len(pos) < 1 {
		return errors.New("usage: podctl pod <ps|inspect|stats|top> [ARGS]")
	}
	sub := pos[0]
	subArgs := pos[1:]

	switch sub {
	case "ps", "ls", "list":
		subFS := a.newFlagSet("pod ps", "podctl pod ps [stack...]")
		if err := subFS.Parse(subArgs); err != nil {
			return err
		}
		stacks, err := config.DiscoverStacks(hostCfg.RepoPath)
		if err != nil {
			return err
		}
		rows, err := flt.PodPS(ctx, stacks, subFS.Args())
		if err != nil {
			return err
		}
		return a.outputPods(rows, jsonOut)
	case "inspect":
		subFS := a.newFlagSet("pod inspect", "podctl pod inspect <stack> <pod...>")
		if err := subFS.Parse(subArgs); err != nil {
			return err
		}
		if subFS.NArg() < 2 {
			return errors.New("usage: podctl pod inspect <stack> <pod...>")
		}
		st, err := lookupStackArg(hostCfg.RepoPath, subFS.Arg(0))
		if err != nil {
			return err
		}
		return flt.PodInspect(ctx, st, subFS.Args()[1:], a.Stdout, a.Stderr)
	case "stats":
		subFS := a.newFlagSet("pod stats", "podctl pod stats [--no-stream] [stack...]")
		noStream := subFS.Bool("no-stream", false, "Print one snapshot instead of streaming")
		if err := subFS.Parse(subArgs); err != nil {
			return err
		}
		if !*noStream && !jsonOut && subFS.NArg() == 1 {
			st, err := lookupStackArg(hostCfg.RepoPath, subFS.Arg(0))
			if err != nil {
				return err
			}
			return flt.PodStatsStream(ctx, st, a.Stdout, a.Stderr)
		}
		stacks, err := config.DiscoverStacks(hostCfg.RepoPath)
		if err != nil {
			return err
		}
		rows, err := flt.PodStats(ctx, stacks, subFS.Args())
		if err != nil {
			return err
		}
		return a.outputPodStats(rows, jsonOut)
	case "top":
		subFS := a.newFlagSet("pod top", "podctl pod top <stack> <pod> [ps-options...]")
		if err := subFS.Parse(subArgs); err != nil {
			return err
		}
		if subFS.NArg() < 2 {
			return errors.New("usage: podctl pod top <stack> <pod> [ps-options...]")
		}
		st, err := lookupStackArg(hostCfg.RepoPath, subFS.Arg(0))
		if err != nil {
			return err
		}
		return flt.PodTop(ctx, st, subFS.Arg(1), subFS.Args()[2:], a.Stdout, a.Stderr)
	default:
		return fmt.Errorf("unknown pod subcommand: %s", sub)
	}
}

func (a *App) runContainerCmd(ctx context.Context, args []string, hostCfg config.HostConfig, flt *fleet.Manager, jsonOut bool) error {
	fs := a.newFlagSet("container", "podctl container <inspect|stats|top|port|cp|diff|healthcheck|start|stop|restart|kill|pause|unpause> [ARGS]")
	if err := fs.Parse(args); err != nil {
		return err
	}
	pos := fs.Args()
	if len(pos) < 1 {
		return errors.New("usage: podctl container <inspect|stats|top|port|cp|diff|healthcheck|start|stop|restart|kill|pause|unpause> [ARGS]")
	}
	sub := pos[0]
	subArgs := pos[1:]

	switch sub {
	case "inspect":
		return a.runInspectCmd(ctx, subArgs, hostCfg, flt)
	case "stats":
		return a.runStatsCmd(ctx, subArgs, hostCfg, flt, jsonOut)
	case "top":
		return a.runTopCmd(ctx, subArgs, hostCfg, flt)
	case "port":
		return a.runPortCmd(ctx, subArgs, hostCfg, flt)
	case "cp":
		return a.runCopyCmd(ctx, subArgs, hostCfg, flt)
	case "healthcheck":
		return a.runHealthcheckCmd(ctx, subArgs, hostCfg, flt)
	case "diff":
		subFS := a.newFlagSet("container diff", "podctl container diff <stack> <container>")
		if err := subFS.Parse(subArgs); err != nil {
			return err
		}
		if subFS.NArg() != 2 {
			return errors.New("usage: podctl container diff <stack> <container>")
		}
		st, err := lookupStackArg(hostCfg.RepoPath, subFS.Arg(0))
		if err != nil {
			return err
		}
		return flt.ContainerDiff(ctx, st, subFS.Arg(1), jsonOut, a.Stdout, a.Stderr)
	case "start", "stop", "restart", "pause", "unpause":
		subFS := a.newFlagSet("container "+sub, fmt.Sprintf("podctl container %s <stack> <container...>", sub))
		if err := subFS.Parse(subArgs); err != nil {
			return err
		}
		if subFS.NArg() < 2 {
			return fmt.Errorf("usage: podctl container %s <stack> <container...>", sub)
		}
		st, err := lookupStackArg(hostCfg.RepoPath, subFS.Arg(0))
		if err != nil {
			return err
		}
		return flt.ContainerControl(ctx, st, sub, subFS.Args()[1:], fleet.ContainerControlOptions{}, a.Stdout, a.Stderr)
	case "kill":
		subFS := a.newFlagSet("container kill", "podctl container kill [-s|--signal sig] <stack> <container...>")
		var sig string
		subFS.StringVar(&sig, "s", "", "Signal to send to the container")
		subFS.StringVar(&sig, "signal", "", "Signal to send to the container")
		if err := subFS.Parse(subArgs); err != nil {
			return err
		}
		if subFS.NArg() < 2 {
			return errors.New("usage: podctl container kill [-s|--signal sig] <stack> <container...>")
		}
		st, err := lookupStackArg(hostCfg.RepoPath, subFS.Arg(0))
		if err != nil {
			return err
		}
		return flt.ContainerControl(ctx, st, "kill", subFS.Args()[1:], fleet.ContainerControlOptions{Signal: sig}, a.Stdout, a.Stderr)
	default:
		return fmt.Errorf("unknown container subcommand: %s", sub)
	}
}

func (a *App) runInspectCmd(ctx context.Context, args []string, hostCfg config.HostConfig, flt *fleet.Manager) error {
	fs := a.newFlagSet("inspect", "podctl inspect <stack> <container...>")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() < 2 {
		return errors.New("usage: podctl inspect <stack> <container...>")
	}
	st, err := lookupStackArg(hostCfg.RepoPath, fs.Arg(0))
	if err != nil {
		return err
	}
	return flt.ContainerInspect(ctx, st, fs.Args()[1:], a.Stdout, a.Stderr)
}

func (a *App) runStatsCmd(ctx context.Context, args []string, hostCfg config.HostConfig, flt *fleet.Manager, jsonOut bool) error {
	fs := a.newFlagSet("stats", "podctl stats [--no-stream] [stack...]")
	noStream := fs.Bool("no-stream", false, "Print one snapshot instead of streaming")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if !*noStream && !jsonOut && fs.NArg() == 1 {
		st, err := lookupStackArg(hostCfg.RepoPath, fs.Arg(0))
		if err != nil {
			return err
		}
		return flt.ContainerStatsStream(ctx, st, a.Stdout, a.Stderr)
	}
	stacks, err := config.DiscoverStacks(hostCfg.RepoPath)
	if err != nil {
		return err
	}
	rows, err := flt.ContainerStats(ctx, stacks, fs.Args())
	if err != nil {
		return err
	}
	return a.outputContainerStats(rows, jsonOut)
}

func (a *App) runTopCmd(ctx context.Context, args []string, hostCfg config.HostConfig, flt *fleet.Manager) error {
	fs := a.newFlagSet("top", "podctl top <stack> <container> [ps-options...]")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() < 2 {
		return errors.New("usage: podctl top <stack> <container> [ps-options...]")
	}
	st, err := lookupStackArg(hostCfg.RepoPath, fs.Arg(0))
	if err != nil {
		return err
	}
	return flt.ContainerTop(ctx, st, fs.Arg(1), fs.Args()[2:], a.Stdout, a.Stderr)
}

func (a *App) runPortCmd(ctx context.Context, args []string, hostCfg config.HostConfig, flt *fleet.Manager) error {
	fs := a.newFlagSet("port", "podctl port <stack> [container]")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() < 1 || fs.NArg() > 2 {
		return errors.New("usage: podctl port <stack> [container]")
	}
	st, err := lookupStackArg(hostCfg.RepoPath, fs.Arg(0))
	if err != nil {
		return err
	}
	container := ""
	if fs.NArg() == 2 {
		container = fs.Arg(1)
	}
	return flt.ContainerPort(ctx, st, container, a.Stdout, a.Stderr)
}

func (a *App) runCopyCmd(ctx context.Context, args []string, hostCfg config.HostConfig, flt *fleet.Manager) error {
	fs := a.newFlagSet("cp", "podctl cp <stack> <src> <dst>")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 3 {
		return errors.New("usage: podctl cp <stack> <src> <dst>")
	}
	st, err := lookupStackArg(hostCfg.RepoPath, fs.Arg(0))
	if err != nil {
		return err
	}
	return flt.ContainerCopy(ctx, st, fs.Arg(1), fs.Arg(2), a.Stdin, a.Stdout, a.Stderr)
}

func (a *App) runHealthcheckCmd(ctx context.Context, args []string, hostCfg config.HostConfig, flt *fleet.Manager) error {
	fs := a.newFlagSet("healthcheck", "podctl healthcheck run <stack> <container>")
	if err := fs.Parse(args); err != nil {
		return err
	}
	pos := fs.Args()
	if len(pos) < 1 {
		return errors.New("usage: podctl healthcheck run <stack> <container>")
	}
	if pos[0] != "run" {
		return fmt.Errorf("unknown healthcheck subcommand: %s", pos[0])
	}
	subFS := a.newFlagSet("healthcheck run", "podctl healthcheck run <stack> <container>")
	if err := subFS.Parse(pos[1:]); err != nil {
		return err
	}
	if subFS.NArg() != 2 {
		return errors.New("usage: podctl healthcheck run <stack> <container>")
	}
	st, err := lookupStackArg(hostCfg.RepoPath, subFS.Arg(0))
	if err != nil {
		return err
	}
	return flt.ContainerHealthcheckRun(ctx, st, subFS.Arg(1), a.Stdout, a.Stderr)
}

func formatBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%dB", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit && exp < 4; v /= unit {
		div *= unit
		exp++
	}
	suffixes := []string{"KiB", "MiB", "GiB", "TiB", "PiB"}
	return fmt.Sprintf("%.1f%s", float64(n)/float64(div), suffixes[exp])
}

func (a *App) outputSystemDF(rows []fleet.SystemDFRow, jsonOut bool) error {
	if jsonOut {
		return writeJSON(a.Stdout, rows)
	}
	tw := tabwriter.NewWriter(a.Stdout, 0, 4, 2, ' ', 0)
	ew := &errWriter{w: tw}
	ew.println("STACK\tUSER\tIMAGES\tCONTAINERS\tVOLUMES\tRECLAIMABLE")
	for _, r := range rows {
		ew.printf("%s\t%s\t%d (%s)\t%d (%s)\t%d (%s)\t%s\n",
			r.Stack, r.User,
			r.ImagesCount, formatBytes(r.ImagesSize),
			r.ContainersCount, formatBytes(r.ContainersSize),
			r.VolumesCount, formatBytes(r.VolumesSize),
			formatBytes(r.Reclaimable))
	}
	if ew.err != nil {
		return ew.err
	}
	return tw.Flush()
}

func (a *App) outputSystemPrune(items []fleet.SystemPruneResult, jsonOut bool) error {
	if jsonOut {
		return writeJSON(a.Stdout, items)
	}
	tw := tabwriter.NewWriter(a.Stdout, 0, 4, 2, ' ', 0)
	ew := &errWriter{w: tw}
	ew.println("STACK\tUSER\tSTATUS")
	for _, it := range items {
		status := "ok"
		if it.ErrorDetail != "" {
			status = "error"
		}
		ew.printf("%s\t%s\t%s\n", it.Stack, it.User, status)
	}
	if ew.err != nil {
		return ew.err
	}
	return tw.Flush()
}

func (a *App) outputSystemInfo(rows []fleet.SystemInfoRow, jsonOut bool) error {
	if jsonOut {
		return writeJSON(a.Stdout, rows)
	}
	tw := tabwriter.NewWriter(a.Stdout, 0, 4, 2, ' ', 0)
	ew := &errWriter{w: tw}
	ew.println("STACK\tUSER\tVERSION\tDRIVER\tCGROUP\tROOTLESS")
	for _, r := range rows {
		ew.printf("%s\t%s\t%s\t%s\t%s\t%t\n", r.Stack, r.User, r.Version, r.GraphDriver, r.CgroupVersion, r.Rootless)
	}
	if ew.err != nil {
		return ew.err
	}
	return tw.Flush()
}

func (a *App) outputImages(rows []fleet.ImageRow, jsonOut bool) error {
	if jsonOut {
		return writeJSON(a.Stdout, rows)
	}
	tw := tabwriter.NewWriter(a.Stdout, 0, 4, 2, ' ', 0)
	ew := &errWriter{w: tw}
	ew.println("STACK\tUSER\tREPOSITORY\tTAG\tID\tSIZE\tCREATED")
	for _, r := range rows {
		ew.printf("%s\t%s\t%s\t%s\t%s\t%s\t%s\n", r.Stack, r.User, r.Repository, r.Tag, r.ID, formatBytes(r.Size), r.Created)
	}
	if ew.err != nil {
		return ew.err
	}
	return tw.Flush()
}

func (a *App) outputVolumes(rows []fleet.VolumeRow, jsonOut bool) error {
	if jsonOut {
		return writeJSON(a.Stdout, rows)
	}
	tw := tabwriter.NewWriter(a.Stdout, 0, 4, 2, ' ', 0)
	ew := &errWriter{w: tw}
	ew.println("STACK\tUSER\tVOLUME\tDRIVER\tMOUNTPOINT")
	for _, r := range rows {
		ew.printf("%s\t%s\t%s\t%s\t%s\n", r.Stack, r.User, r.Name, r.Driver, r.Mountpoint)
	}
	if ew.err != nil {
		return ew.err
	}
	return tw.Flush()
}

func (a *App) outputVolumePrune(items []fleet.VolumePruneResult, jsonOut bool) error {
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

func (a *App) outputNetworks(rows []fleet.NetworkRow, jsonOut bool) error {
	if jsonOut {
		return writeJSON(a.Stdout, rows)
	}
	tw := tabwriter.NewWriter(a.Stdout, 0, 4, 2, ' ', 0)
	ew := &errWriter{w: tw}
	ew.println("STACK\tUSER\tNETWORK\tDRIVER\tSUBNETS\tINTERNAL")
	for _, r := range rows {
		subnets := strings.Join(r.Subnets, ",")
		if subnets == "" {
			subnets = "-"
		}
		ew.printf("%s\t%s\t%s\t%s\t%s\t%t\n", r.Stack, r.User, r.Name, r.Driver, subnets, r.Internal)
	}
	if ew.err != nil {
		return ew.err
	}
	return tw.Flush()
}

func (a *App) outputNetworkPrune(items []fleet.NetworkPruneResult, jsonOut bool) error {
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

func (a *App) outputPods(rows []fleet.PodRow, jsonOut bool) error {
	if jsonOut {
		return writeJSON(a.Stdout, rows)
	}
	tw := tabwriter.NewWriter(a.Stdout, 0, 4, 2, ' ', 0)
	ew := &errWriter{w: tw}
	ew.println("STACK\tUSER\tPOD ID\tNAME\tSTATUS\tCONTAINERS\tINFRA ID")
	for _, r := range rows {
		ew.printf("%s\t%s\t%s\t%s\t%s\t%d\t%s\n", r.Stack, r.User, r.ID, r.Name, r.Status, r.Containers, r.InfraID)
	}
	if ew.err != nil {
		return ew.err
	}
	return tw.Flush()
}

func (a *App) outputPodStats(rows []fleet.PodStatsRow, jsonOut bool) error {
	if jsonOut {
		return writeJSON(a.Stdout, rows)
	}
	tw := tabwriter.NewWriter(a.Stdout, 0, 4, 2, ' ', 0)
	ew := &errWriter{w: tw}
	ew.println("STACK\tUSER\tPOD\tCPU %\tMEM USAGE\tMEM %\tNET IO\tBLOCK IO\tPIDS")
	for _, r := range rows {
		ew.printf("%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			r.Stack, r.User, r.Name, r.CPUPerc, r.MemUsage, r.MemPerc, r.NetIO, r.BlockIO, r.PIDs)
	}
	if ew.err != nil {
		return ew.err
	}
	return tw.Flush()
}

func (a *App) outputContainerStats(rows []fleet.ContainerStatsRow, jsonOut bool) error {
	if jsonOut {
		return writeJSON(a.Stdout, rows)
	}
	tw := tabwriter.NewWriter(a.Stdout, 0, 4, 2, ' ', 0)
	ew := &errWriter{w: tw}
	ew.println("STACK\tUSER\tCONTAINER\tCPU %\tMEM USAGE\tMEM %\tNET IO\tBLOCK IO\tPIDS")
	for _, r := range rows {
		ew.printf("%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			r.Stack, r.User, r.Name, r.CPUPerc, r.MemUsage, r.MemPerc, r.NetIO, r.BlockIO, r.PIDs)
	}
	if ew.err != nil {
		return ew.err
	}
	return tw.Flush()
}
