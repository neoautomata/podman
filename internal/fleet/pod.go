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

// PodRow represents one Podman pod in cross-user pod ps output.
type PodRow struct {
	Stack      string `json:"stack"`
	User       string `json:"user"`
	ID         string `json:"id"`
	Name       string `json:"name"`
	Status     string `json:"status"`
	Containers int    `json:"containers"`
	InfraID    string `json:"infra_id"`
}

// PodStatsRow represents resource stats for one pod across stacks.
type PodStatsRow struct {
	Stack    string `json:"stack"`
	User     string `json:"user"`
	PodID    string `json:"pod_id"`
	Name     string `json:"name"`
	CPUPerc  string `json:"cpu_percent"`
	MemUsage string `json:"mem_usage"`
	MemPerc  string `json:"mem_percent"`
	NetIO    string `json:"net_io"`
	BlockIO  string `json:"block_io"`
	PIDs     string `json:"pids"`
}

type podmanPodItem struct {
	ID         string `json:"Id"`
	Name       string `json:"Name"`
	Status     string `json:"Status"`
	InfraID    string `json:"InfraId"`
	Containers []any  `json:"Containers"`
}

type podmanPodStatsItem struct {
	Pod      string `json:"Pod"`
	PodAlt   string `json:"pod"`
	Name     string `json:"Name"`
	NameAlt  string `json:"name"`
	CPU      string `json:"CPU"`
	CPUAlt   string `json:"cpu_percent"`
	MemUsage string `json:"MemUsage"`
	MemAlt   string `json:"mem_usage"`
	MemPerc  string `json:"Mem"`
	MemPAlt  string `json:"mem_percent"`
	NetIO    string `json:"NetIO"`
	NetAlt   string `json:"net_io"`
	BlockIO  string `json:"BlockIO"`
	BlockAlt string `json:"block_io"`
	PIDs     string `json:"PIDS"`
	PIDsAlt  string `json:"pids"`
}

// PodPS aggregates podman pod ps across selected stacks.
func (m *Manager) PodPS(ctx context.Context, allStacks map[string]*config.Stack, filter []string) ([]PodRow, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	targets, err := m.resolveTargets(ctx, allStacks, filter)
	if err != nil {
		return nil, err
	}

	rows := make([]PodRow, 0)
	for _, t := range targets {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		res, runErr := m.Runner.RunAsUser(ctx, t.user, execx.RunOptions{}, "podman", "pod", "ps", "--format", "json")
		if runErr != nil {
			return nil, fmt.Errorf("podman pod ps for stack %s (user %s): %w", t.stack.Name, t.user.Name, runErr)
		}
		trimmed := strings.TrimSpace(res.Stdout)
		if trimmed == "" || trimmed == "[]" || trimmed == "null" {
			continue
		}
		var items []podmanPodItem
		if err := json.Unmarshal([]byte(trimmed), &items); err != nil {
			return nil, fmt.Errorf("parse podman pod ps JSON for %s: %w", t.stack.Name, err)
		}
		for _, item := range items {
			shortID := item.ID
			if len(shortID) > 12 {
				shortID = shortID[:12]
			}
			infraID := item.InfraID
			if len(infraID) > 12 {
				infraID = infraID[:12]
			}
			rows = append(rows, PodRow{
				Stack:      t.stack.Name,
				User:       t.user.Name,
				ID:         shortID,
				Name:       item.Name,
				Status:     item.Status,
				Containers: len(item.Containers),
				InfraID:    infraID,
			})
		}
	}
	return rows, nil
}

// PodInspect writes Podman JSON metadata for one or more pods to stdout.
func (m *Manager) PodInspect(ctx context.Context, st *config.Stack, pods []string, stdout, stderr io.Writer) error {
	if len(pods) == 0 {
		return errors.New("pod inspect requires at least one pod")
	}
	for _, p := range pods {
		if err := validatePodName(p); err != nil {
			return err
		}
	}
	user, err := m.lookupStackUser(ctx, st)
	if err != nil {
		return err
	}
	args := append([]string{"pod", "inspect", "--"}, pods...)
	_, err = m.Runner.RunAsUser(ctx, user, execx.RunOptions{Stdout: stdout, Stderr: stderr}, "podman", args...)
	if err != nil {
		return fmt.Errorf("inspect pods for %s: %w", st.Name, err)
	}
	return nil
}

// PodStats aggregates podman pod stats --no-stream across selected stacks.
func (m *Manager) PodStats(ctx context.Context, allStacks map[string]*config.Stack, filter []string) ([]PodStatsRow, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	targets, err := m.resolveTargets(ctx, allStacks, filter)
	if err != nil {
		return nil, err
	}

	rows := make([]PodStatsRow, 0)
	for _, t := range targets {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		res, runErr := m.Runner.RunAsUser(ctx, t.user, execx.RunOptions{}, "podman", "pod", "stats", "--no-stream", "--format", "json")
		if runErr != nil {
			return nil, fmt.Errorf("podman pod stats for stack %s (user %s): %w", t.stack.Name, t.user.Name, runErr)
		}
		trimmed := strings.TrimSpace(res.Stdout)
		if trimmed == "" || trimmed == "[]" || trimmed == "null" {
			continue
		}
		var items []podmanPodStatsItem
		if err := json.Unmarshal([]byte(trimmed), &items); err != nil {
			return nil, fmt.Errorf("parse podman pod stats JSON for %s: %w", t.stack.Name, err)
		}
		for _, item := range items {
			podID := firstNonEmpty(item.Pod, item.PodAlt)
			if len(podID) > 12 {
				podID = podID[:12]
			}
			rows = append(rows, PodStatsRow{
				Stack:    t.stack.Name,
				User:     t.user.Name,
				PodID:    podID,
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

// PodStatsStream streams live podman pod stats for one stack to stdout.
func (m *Manager) PodStatsStream(ctx context.Context, st *config.Stack, stdout, stderr io.Writer) error {
	user, err := m.lookupStackUser(ctx, st)
	if err != nil {
		return err
	}
	_, err = m.Runner.RunAsUser(ctx, user, execx.RunOptions{Stdout: stdout, Stderr: stderr}, "podman", "pod", "stats")
	return err
}

// PodTop displays running processes of one pod under the stack's user.
func (m *Manager) PodTop(ctx context.Context, st *config.Stack, pod string, psArgs []string, stdout, stderr io.Writer) error {
	if err := validatePodName(pod); err != nil {
		return err
	}
	user, err := m.lookupStackUser(ctx, st)
	if err != nil {
		return err
	}
	args := []string{"pod", "top", "--", pod}
	args = append(args, psArgs...)
	_, err = m.Runner.RunAsUser(ctx, user, execx.RunOptions{Stdout: stdout, Stderr: stderr}, "podman", args...)
	if err != nil {
		return fmt.Errorf("pod top %s for %s: %w", pod, st.Name, err)
	}
	return nil
}

func validatePodName(name string) error {
	if name == "" || strings.HasPrefix(name, "-") || strings.Contains(name, "/") || strings.ContainsAny(name, " \t\r\n\x00") {
		return fmt.Errorf("invalid pod name: %q", name)
	}
	return nil
}
