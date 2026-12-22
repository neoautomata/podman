package fleet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/podctl/podctl/internal/config"
	"github.com/podctl/podctl/internal/execx"
)

// NetworkRow represents one Podman network in cross-user network list output.
type NetworkRow struct {
	Stack    string   `json:"stack"`
	User     string   `json:"user"`
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	Driver   string   `json:"driver"`
	Subnets  []string `json:"subnets"`
	Internal bool     `json:"internal"`
}

// NetworkPruneResult reports pruned networks for one managed stack.
type NetworkPruneResult struct {
	Stack       string   `json:"stack"`
	User        string   `json:"user"`
	Removed     []string `json:"removed"`
	ErrorDetail string   `json:"error,omitempty"`
}

type podmanNetworkItem struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Driver   string `json:"driver"`
	Internal bool   `json:"internal"`
	Subnets  []struct {
		Subnet string `json:"subnet"`
	} `json:"subnets"`
}

// NetworkList aggregates podman network ls across selected stacks.
func (m *Manager) NetworkList(ctx context.Context, allStacks map[string]*config.Stack, filter []string) ([]NetworkRow, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	targets, err := m.resolveTargets(ctx, allStacks, filter)
	if err != nil {
		return nil, err
	}

	rows := make([]NetworkRow, 0)
	for _, t := range targets {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		res, runErr := m.Runner.RunAsUser(ctx, t.user, execx.RunOptions{}, "podman", "network", "ls", "--format", "json")
		if runErr != nil {
			return nil, fmt.Errorf("podman network ls for stack %s (user %s): %w", t.stack.Name, t.user.Name, runErr)
		}
		trimmed := strings.TrimSpace(res.Stdout)
		if trimmed == "" || trimmed == "[]" || trimmed == "null" {
			continue
		}
		var items []podmanNetworkItem
		if err := json.Unmarshal([]byte(trimmed), &items); err != nil {
			return nil, fmt.Errorf("parse podman network ls JSON for %s: %w", t.stack.Name, err)
		}
		for _, item := range items {
			shortID := item.ID
			if len(shortID) > 12 {
				shortID = shortID[:12]
			}
			subnets := make([]string, 0, len(item.Subnets))
			for _, s := range item.Subnets {
				if s.Subnet != "" {
					subnets = append(subnets, s.Subnet)
				}
			}
			rows = append(rows, NetworkRow{
				Stack:    t.stack.Name,
				User:     t.user.Name,
				ID:       shortID,
				Name:     item.Name,
				Driver:   item.Driver,
				Subnets:  subnets,
				Internal: item.Internal,
			})
		}
	}
	return rows, nil
}

// NetworkInspect writes Podman JSON metadata for one or more networks to stdout.
func (m *Manager) NetworkInspect(ctx context.Context, st *config.Stack, networks []string, stdout, stderr io.Writer) error {
	if len(networks) == 0 {
		return errors.New("network inspect requires at least one network")
	}
	for _, n := range networks {
		if err := validateNetworkName(n); err != nil {
			return err
		}
	}
	user, err := m.lookupStackUser(ctx, st)
	if err != nil {
		return err
	}
	args := append([]string{"network", "inspect", "--"}, networks...)
	_, err = m.Runner.RunAsUser(ctx, user, execx.RunOptions{Stdout: stdout, Stderr: stderr}, "podman", args...)
	if err != nil {
		return fmt.Errorf("inspect networks for %s: %w", st.Name, err)
	}
	return nil
}

// NetworkPrune runs podman network prune across selected stacks.
func (m *Manager) NetworkPrune(ctx context.Context, allStacks map[string]*config.Stack, filter []string, force bool) ([]NetworkPruneResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	targets, err := m.resolveTargets(ctx, allStacks, filter)
	if err != nil {
		return nil, err
	}

	args := []string{"network", "prune"}
	if force {
		args = append(args, "--force")
	}

	results := make([]NetworkPruneResult, 0, len(targets))
	var errs []error
	for _, t := range targets {
		if err := ctx.Err(); err != nil {
			return results, err
		}
		res, runErr := m.Runner.RunAsUser(ctx, t.user, execx.RunOptions{}, "podman", args...)
		item := NetworkPruneResult{
			Stack:   t.stack.Name,
			User:    t.user.Name,
			Removed: parsePrunedLines(res.Stdout),
		}
		if runErr != nil {
			wrapped := fmt.Errorf("podman network prune for stack %s (user %s): %w", t.stack.Name, t.user.Name, runErr)
			item.ErrorDetail = runErr.Error()
			errs = append(errs, wrapped)
		}
		results = append(results, item)
	}
	if len(errs) > 0 {
		return results, errors.Join(errs...)
	}
	return results, nil
}

func validateNetworkName(name string) error {
	if name == "" || strings.HasPrefix(name, "-") || strings.Contains(name, "/") || strings.ContainsAny(name, " \t\r\n\x00") {
		return fmt.Errorf("invalid network name: %q", name)
	}
	return nil
}
