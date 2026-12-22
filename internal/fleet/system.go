package fleet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"

	"github.com/podctl/podctl/internal/config"
	"github.com/podctl/podctl/internal/execx"
)

// SystemDFRow summarizes Podman disk usage for one stack.
type SystemDFRow struct {
	Stack           string `json:"stack"`
	User            string `json:"user"`
	ImagesCount     int    `json:"images_count"`
	ImagesSize      int64  `json:"images_size"`
	ContainersCount int    `json:"containers_count"`
	ContainersSize  int64  `json:"containers_size"`
	VolumesCount    int    `json:"volumes_count"`
	VolumesSize     int64  `json:"volumes_size"`
	Reclaimable     int64  `json:"reclaimable"`
}

// SystemPruneOptions configures podman system prune across stacks.
type SystemPruneOptions struct {
	All     bool
	Volumes bool
	Force   bool
}

// SystemPruneResult reports podman system prune output for one stack.
type SystemPruneResult struct {
	Stack       string `json:"stack"`
	User        string `json:"user"`
	Output      string `json:"output"`
	ErrorDetail string `json:"error,omitempty"`
}

// SystemInfoRow summarizes podman system info for one stack.
type SystemInfoRow struct {
	Stack         string          `json:"stack"`
	User          string          `json:"user"`
	Version       string          `json:"version"`
	GraphDriver   string          `json:"graph_driver"`
	CgroupVersion string          `json:"cgroup_version"`
	Rootless      bool            `json:"rootless"`
	Info          json.RawMessage `json:"info,omitempty"`
}

// SystemEventsOptions configures podman system events streaming.
type SystemEventsOptions struct {
	Since   string
	Until   string
	JSONOut bool
}

type podmanDFReport struct {
	ImagesSize int64 `json:"ImagesSize"`
	Images     []struct {
		Size       int64 `json:"Size"`
		UniqueSize int64 `json:"UniqueSize"`
		Containers int   `json:"Containers"`
	} `json:"Images"`
	Containers []struct {
		Size   int64 `json:"Size"`
		RWSize int64 `json:"RWSize"`
	} `json:"Containers"`
	Volumes []struct {
		Size            int64 `json:"Size"`
		ReclaimableSize int64 `json:"ReclaimableSize"`
	} `json:"Volumes"`
}

type flexByteSize int64

func (f *flexByteSize) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		*f = 0
		return nil
	}
	if !strings.HasPrefix(trimmed, `"`) {
		var n int64
		if err := json.Unmarshal(data, &n); err != nil {
			return err
		}
		*f = flexByteSize(n)
		return nil
	}
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return err
	}
	n, err := parseHumanBytes(s)
	if err != nil {
		return err
	}
	*f = flexByteSize(n)
	return nil
}

func parseHumanBytes(s string) (int64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, nil
	}
	// Podman formats reclaimable values like "128.2MB (50%)".
	if fields := strings.Fields(s); len(fields) > 0 {
		s = fields[0]
	}
	idx := 0
	for idx < len(s) && ((s[idx] >= '0' && s[idx] <= '9') || s[idx] == '.') {
		idx++
	}
	if idx == 0 {
		return 0, fmt.Errorf("invalid byte size: %q", s)
	}
	val, err := strconv.ParseFloat(s[:idx], 64)
	if err != nil {
		return 0, fmt.Errorf("parse byte size %q: %w", s, err)
	}
	unit := strings.ToLower(strings.TrimSpace(s[idx:]))
	var mult float64
	switch unit {
	case "", "b":
		mult = 1
	case "kb", "k":
		mult = 1e3
	case "kib":
		mult = 1024
	case "mb", "m":
		mult = 1e6
	case "mib":
		mult = 1024 * 1024
	case "gb", "g":
		mult = 1e9
	case "gib":
		mult = 1024 * 1024 * 1024
	case "tb", "t":
		mult = 1e12
	case "tib":
		mult = 1024 * 1024 * 1024 * 1024
	case "pb", "p":
		mult = 1e15
	case "pib":
		mult = 1024 * 1024 * 1024 * 1024 * 1024
	default:
		return 0, fmt.Errorf("unknown byte size unit %q in %q", unit, s)
	}
	return int64(math.Round(val * mult)), nil
}

type podmanDFSummaryItem struct {
	Type        string       `json:"Type"`
	Total       int          `json:"Total"`
	Size        flexByteSize `json:"Size"`
	Reclaimable flexByteSize `json:"Reclaimable"`
}

type podmanInfoSummary struct {
	Version struct {
		Version string `json:"Version"`
	} `json:"version"`
	Store struct {
		GraphDriverName string `json:"graphDriverName"`
	} `json:"store"`
	Host struct {
		CgroupVersion string `json:"cgroupVersion"`
		Security      struct {
			Rootless bool `json:"rootless"`
		} `json:"security"`
	} `json:"host"`
}

// SystemDF aggregates podman system df across selected stacks.
func (m *Manager) SystemDF(ctx context.Context, allStacks map[string]*config.Stack, filter []string) ([]SystemDFRow, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	targets, err := m.resolveTargets(ctx, allStacks, filter)
	if err != nil {
		return nil, err
	}

	rows := make([]SystemDFRow, 0, len(targets))
	for _, t := range targets {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		res, runErr := m.Runner.RunAsUser(ctx, t.user, execx.RunOptions{}, "podman", "system", "df", "--format", "json")
		if runErr != nil {
			return nil, fmt.Errorf("podman system df for stack %s (user %s): %w", t.stack.Name, t.user.Name, runErr)
		}
		row, parseErr := parseSystemDF(t.stack.Name, t.user.Name, res.Stdout)
		if parseErr != nil {
			return nil, fmt.Errorf("parse podman system df JSON for %s: %w", t.stack.Name, parseErr)
		}
		rows = append(rows, row)
	}
	return rows, nil
}

func parseSystemDF(stackName, userName, stdout string) (SystemDFRow, error) {
	row := SystemDFRow{Stack: stackName, User: userName}
	trimmed := strings.TrimSpace(stdout)
	if trimmed == "" || trimmed == "null" || trimmed == "{}" || trimmed == "[]" {
		return row, nil
	}
	if strings.HasPrefix(trimmed, "[") {
		var items []podmanDFSummaryItem
		if err := json.Unmarshal([]byte(trimmed), &items); err != nil {
			return row, err
		}
		for _, it := range items {
			switch strings.ToLower(it.Type) {
			case "images":
				row.ImagesCount = it.Total
				row.ImagesSize = int64(it.Size)
			case "containers":
				row.ContainersCount = it.Total
				row.ContainersSize = int64(it.Size)
			case "local volumes", "volumes":
				row.VolumesCount = it.Total
				row.VolumesSize = int64(it.Size)
			}
			row.Reclaimable += int64(it.Reclaimable)
		}
		return row, nil
	}

	var rep podmanDFReport
	if err := json.Unmarshal([]byte(trimmed), &rep); err != nil {
		return row, err
	}
	row.ImagesCount = len(rep.Images)
	row.ImagesSize = rep.ImagesSize
	if row.ImagesSize == 0 {
		for _, img := range rep.Images {
			row.ImagesSize += img.Size
		}
	}
	for _, img := range rep.Images {
		if img.Containers == 0 {
			if img.UniqueSize > 0 {
				row.Reclaimable += img.UniqueSize
			} else {
				row.Reclaimable += img.Size
			}
		}
	}
	row.ContainersCount = len(rep.Containers)
	for _, c := range rep.Containers {
		if c.Size > 0 {
			row.ContainersSize += c.Size
		} else {
			row.ContainersSize += c.RWSize
		}
	}
	row.VolumesCount = len(rep.Volumes)
	for _, v := range rep.Volumes {
		row.VolumesSize += v.Size
		row.Reclaimable += v.ReclaimableSize
	}
	return row, nil
}

// SystemPrune runs podman system prune across selected stacks.
func (m *Manager) SystemPrune(ctx context.Context, allStacks map[string]*config.Stack, filter []string, opts SystemPruneOptions) ([]SystemPruneResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	targets, err := m.resolveTargets(ctx, allStacks, filter)
	if err != nil {
		return nil, err
	}

	args := []string{"system", "prune"}
	if opts.All {
		args = append(args, "--all")
	}
	if opts.Volumes {
		args = append(args, "--volumes")
	}
	if opts.Force {
		args = append(args, "--force")
	}

	results := make([]SystemPruneResult, 0, len(targets))
	var errs []error
	for _, t := range targets {
		if err := ctx.Err(); err != nil {
			return results, err
		}
		res, runErr := m.Runner.RunAsUser(ctx, t.user, execx.RunOptions{}, "podman", args...)
		item := SystemPruneResult{
			Stack:  t.stack.Name,
			User:   t.user.Name,
			Output: strings.TrimSpace(res.Stdout),
		}
		if runErr != nil {
			wrapped := fmt.Errorf("podman system prune for stack %s (user %s): %w", t.stack.Name, t.user.Name, runErr)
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

// SystemInfo aggregates podman system info across selected stacks.
func (m *Manager) SystemInfo(ctx context.Context, allStacks map[string]*config.Stack, filter []string) ([]SystemInfoRow, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	targets, err := m.resolveTargets(ctx, allStacks, filter)
	if err != nil {
		return nil, err
	}

	rows := make([]SystemInfoRow, 0, len(targets))
	for _, t := range targets {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		res, runErr := m.Runner.RunAsUser(ctx, t.user, execx.RunOptions{}, "podman", "system", "info", "--format", "json")
		if runErr != nil {
			return nil, fmt.Errorf("podman system info for stack %s (user %s): %w", t.stack.Name, t.user.Name, runErr)
		}
		trimmed := strings.TrimSpace(res.Stdout)
		if trimmed == "" {
			trimmed = "{}"
		}
		var parsed podmanInfoSummary
		if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil {
			return nil, fmt.Errorf("parse podman system info JSON for %s: %w", t.stack.Name, err)
		}
		rows = append(rows, SystemInfoRow{
			Stack:         t.stack.Name,
			User:          t.user.Name,
			Version:       parsed.Version.Version,
			GraphDriver:   parsed.Store.GraphDriverName,
			CgroupVersion: parsed.Host.CgroupVersion,
			Rootless:      parsed.Host.Security.Rootless,
			Info:          json.RawMessage(trimmed),
		})
	}
	return rows, nil
}

// SystemEvents streams podman system events for one stack.
func (m *Manager) SystemEvents(ctx context.Context, st *config.Stack, opts SystemEventsOptions, stdout, stderr io.Writer) error {
	user, err := m.lookupStackUser(ctx, st)
	if err != nil {
		return err
	}
	args := []string{"system", "events"}
	if opts.Since != "" {
		args = append(args, "--since", opts.Since)
	}
	if opts.Until != "" {
		args = append(args, "--until", opts.Until)
	}
	if opts.JSONOut {
		args = append(args, "--format", "json")
	}
	_, err = m.Runner.RunAsUser(ctx, user, execx.RunOptions{Stdout: stdout, Stderr: stderr}, "podman", args...)
	return err
}
