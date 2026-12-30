package fleet

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/podctl/podctl/internal/config"
	"github.com/podctl/podctl/internal/execx"
	"github.com/podctl/podctl/internal/state"
	"github.com/podctl/podctl/internal/sysuser"
)

type mockFleetRunner struct {
	calls     []string
	lookErr   map[string]error
	runFn     func(ctx context.Context, opts execx.RunOptions, name string, args ...string) (execx.Result, error)
	runUserFn func(ctx context.Context, user execx.TargetUser, opts execx.RunOptions, name string, args ...string) (execx.Result, error)
}

func (m *mockFleetRunner) LookPath(file string) (string, error) {
	if m.lookErr != nil {
		if err, ok := m.lookErr[file]; ok {
			return "", err
		}
	}
	return "/usr/bin/" + file, nil
}

func (m *mockFleetRunner) Run(ctx context.Context, opts execx.RunOptions, name string, args ...string) (execx.Result, error) {
	m.calls = append(m.calls, name+" "+strings.Join(args, " "))
	if m.runFn != nil {
		return m.runFn(ctx, opts, name, args...)
	}
	switch name {
	case "getent":
		if len(args) >= 2 {
			target := args[len(args)-1]
			if target == "caddy" {
				return execx.Result{Stdout: "caddy:x:1001:1001::/home/caddy:/usr/sbin/nologin\n"}, nil
			}
			if target == "vw" {
				return execx.Result{Stdout: "vw:x:1002:1002::/home/vw:/usr/sbin/nologin\n"}, nil
			}
		}
		return execx.Result{ExitCode: 2}, errors.New("exit status 2")
	case "podman":
		if len(args) > 0 && args[0] == "--version" {
			return execx.Result{Stdout: "podman version 5.3.0\n"}, nil
		}
	case "systemctl":
		if len(args) >= 2 && args[0] == "is-active" {
			return execx.Result{Stdout: "active\n"}, nil
		}
	}
	return execx.Result{}, nil
}

func (m *mockFleetRunner) RunAsUser(ctx context.Context, user execx.TargetUser, opts execx.RunOptions, name string, args ...string) (execx.Result, error) {
	m.calls = append(m.calls, fmt.Sprintf("[%s] %s %s", user.Name, name, strings.Join(args, " ")))
	if m.runUserFn != nil {
		return m.runUserFn(ctx, user, opts, name, args...)
	}
	if name == "podman" && len(args) > 0 && args[0] == "ps" {
		if user.Name == "caddy" {
			return execx.Result{Stdout: `[{"Id":"111111111111aaaa","Names":["caddy"],"State":"running","Status":"Up 2h","Health":"healthy","Image":"docker.io/library/caddy:2"}]`}, nil
		}
		if user.Name == "vw" {
			return execx.Result{Stdout: `[{"Id":"222222222222bbbb","Names":["vw-ts"],"State":"running","Status":"Up 2h","Health":"healthy","Image":"ghcr.io/tailscale/tailscale:stable"},{"Id":"333333333333cccc","Names":["vw-vw"],"State":"running","Status":"Up 2h","Health":"healthy","Image":"docker.io/vaultwarden/server:latest"}]`}, nil
		}
	}
	if name == "systemctl" {
		if strings.Contains(strings.Join(args, " "), "show") {
			return execx.Result{Stdout: "active\nrunning\n"}, nil
		}
		return execx.Result{Stdout: "active\n"}, nil
	}
	if name == "podman" && len(args) >= 3 && args[0] == "secret" && args[1] == "inspect" {
		return execx.Result{}, nil
	}
	return execx.Result{}, nil
}

func newTestManager(t *testing.T, r *mockFleetRunner) *Manager {
	t.Helper()
	return &Manager{
		Runner:      r,
		Provisioner: sysuser.NewProvisioner(r),
		StateStore:  state.NewStore(t.TempDir()),
	}
}

func markApplied(t *testing.T, m *Manager, stackName, userName string) {
	t.Helper()
	if err := m.StateStore.Save(state.StackState{Stack: stackName, User: userName}); err != nil {
		t.Fatalf("save state for %s: %v", stackName, err)
	}
}

func TestPSAggregatesAcrossMultipleRootlessUsers(t *testing.T) {
	r := &mockFleetRunner{}
	m := newTestManager(t, r)

	stacks := map[string]*config.Stack{
		"caddy": {Name: "caddy", User: "caddy", PrimaryUnit: "caddy.service"},
		"vw":    {Name: "vw", User: "vw", PrimaryUnit: "vw-pod.service", Secrets: []config.SecretSpec{{Name: "vw_domain"}}},
	}

	rows, err := m.PS(context.Background(), stacks, nil)
	if err != nil {
		t.Fatalf("PS failed: %v", err)
	}
	if len(rows) != 3 {
		t.Fatalf("expected 3 containers across caddy+vw, got %d: %+v", len(rows), rows)
	}
	if rows[0].User != "caddy" || rows[1].User != "vw" || rows[2].User != "vw" {
		t.Fatalf("unexpected container user aggregation: %+v", rows)
	}

	markApplied(t, m, "caddy", "caddy")
	markApplied(t, m, "vw", "vw")
	statuses, err := m.Status(context.Background(), stacks, nil)
	if err != nil || len(statuses) != 2 || statuses[0].State != "active" {
		t.Fatalf("unexpected statuses: %+v err=%v", statuses, err)
	}
	// Verify system-level systemctl was used for delayed podctl-update timer.
	joinedCalls := strings.Join(r.calls, "\n")
	if !strings.Contains(joinedCalls, "systemctl is-active podctl-update.timer") {
		t.Fatalf("expected system systemctl query for podctl-update timer, got:\n%s", joinedCalls)
	}

	secList, err := m.SecretList(context.Background(), stacks["vw"])
	if err != nil || len(secList) != 1 || !secList[0].Exists {
		t.Fatalf("unexpected secret list: %+v err=%v", secList, err)
	}

	if err := m.Control(context.Background(), stacks["vw"], "restart"); err != nil {
		t.Fatalf("Control restart failed: %v", err)
	}
	if err := m.Control(context.Background(), stacks["vw"], "invalid"); err == nil {
		t.Fatal("expected error for invalid control action")
	}
}

func TestEmptyPSAndStatusSerializeAsJSONArray(t *testing.T) {
	r := &mockFleetRunner{}
	m := newTestManager(t, r)
	stacks := map[string]*config.Stack{
		"unprovisioned": {Name: "unprovisioned", User: "missinguser", PrimaryUnit: "app.service"},
	}

	rows, err := m.PS(context.Background(), stacks, nil)
	if err != nil {
		t.Fatalf("PS failed: %v", err)
	}
	b, err := json.Marshal(rows)
	if err != nil || string(b) != "[]" {
		t.Fatalf("expected empty PS JSON [], got %q err=%v", string(b), err)
	}

	emptyStatuses, err := m.Status(context.Background(), map[string]*config.Stack{}, nil)
	if err != nil {
		t.Fatalf("empty Status failed: %v", err)
	}
	b, err = json.Marshal(emptyStatuses)
	if err != nil || string(b) != "[]" {
		t.Fatalf("expected empty Status JSON [], got %q err=%v", string(b), err)
	}

	statuses, err := m.Status(context.Background(), stacks, nil)
	if err != nil {
		t.Fatalf("Status failed: %v", err)
	}
	if len(statuses) != 1 || statuses[0].Stack != "unprovisioned" || statuses[0].Applied || statuses[0].State != "not-applied" {
		t.Fatalf("expected one not-applied status row, got %+v", statuses)
	}
}

func TestResolveTargetsReturnsLookupError(t *testing.T) {
	r := &mockFleetRunner{
		runFn: func(_ context.Context, _ execx.RunOptions, name string, _ ...string) (execx.Result, error) {
			if name == "getent" {
				return execx.Result{ExitCode: 1}, errors.New("getent internal failure")
			}
			return execx.Result{}, nil
		},
	}
	m := newTestManager(t, r)
	stacks := map[string]*config.Stack{
		"vw": {Name: "vw", User: "vw", PrimaryUnit: "vw.service"},
	}
	if _, err := m.PS(context.Background(), stacks, nil); err == nil {
		t.Fatal("expected lookup error to propagate instead of being swallowed")
	}
}

func TestStatusTimerModesAndErrors(t *testing.T) {
	t.Run("podman mode queries user timer and handles inactive exit 3", func(t *testing.T) {
		r := &mockFleetRunner{}
		r.runUserFn = func(_ context.Context, _ execx.TargetUser, _ execx.RunOptions, name string, args ...string) (execx.Result, error) {
			if name == "systemctl" && strings.Contains(strings.Join(args, " "), "is-active") {
				return execx.Result{Stdout: "inactive\n", ExitCode: 3}, errors.New("exit status 3")
			}
			if name == "systemctl" && strings.Contains(strings.Join(args, " "), "show") {
				return execx.Result{Stdout: "active\nrunning\n"}, nil
			}
			return execx.Result{}, nil
		}
		m := newTestManager(t, r)
		markApplied(t, m, "vw", "vw")
		stacks := map[string]*config.Stack{
			"vw": {Name: "vw", User: "vw", PrimaryUnit: "vw.service", Update: config.UpdateSpec{Mode: "podman"}},
		}
		got, err := m.Status(context.Background(), stacks, nil)
		if err != nil {
			t.Fatalf("Status failed: %v", err)
		}
		if len(got) != 1 || got[0].Timer != "inactive" || got[0].TimerUnit != "podman-auto-update.timer" {
			t.Fatalf("unexpected status: %+v", got)
		}
	})

	t.Run("system timer execution error propagates", func(t *testing.T) {
		r := &mockFleetRunner{}
		r.runFn = func(_ context.Context, _ execx.RunOptions, name string, args ...string) (execx.Result, error) {
			if name == "getent" {
				return execx.Result{Stdout: "vw:x:1002:1002::/home/vw:/usr/sbin/nologin\n"}, nil
			}
			if name == "systemctl" {
				return execx.Result{ExitCode: 1}, errors.New("dbus unavailable")
			}
			return execx.Result{}, nil
		}
		m := newTestManager(t, r)
		markApplied(t, m, "vw", "vw")
		stacks := map[string]*config.Stack{
			"vw": {
				Name:        "vw",
				User:        "vw",
				PrimaryUnit: "vw.service",
				Update: config.UpdateSpec{
					Mode:   "delayed",
					Images: []config.UpdateImageSpec{{Repo: "docker.io/vaultwarden/server"}},
				},
			},
		}
		if _, err := m.Status(context.Background(), stacks, nil); err == nil {
			t.Fatal("expected systemctl error to propagate")
		}
	})

	t.Run("systemctl show error propagates", func(t *testing.T) {
		r := &mockFleetRunner{}
		r.runUserFn = func(_ context.Context, _ execx.TargetUser, _ execx.RunOptions, name string, args ...string) (execx.Result, error) {
			if name == "systemctl" && strings.Contains(strings.Join(args, " "), "show") {
				return execx.Result{ExitCode: 1}, errors.New("runuser failed")
			}
			return execx.Result{}, nil
		}
		m := newTestManager(t, r)
		markApplied(t, m, "vw", "vw")
		stacks := map[string]*config.Stack{
			"vw": {Name: "vw", User: "vw", PrimaryUnit: "vw.service", Update: config.UpdateSpec{Mode: "none"}},
		}
		if _, err := m.Status(context.Background(), stacks, nil); err == nil {
			t.Fatal("expected systemctl show error to propagate")
		}
	})

	t.Run("none mode leaves TimerUnit empty and skips timer query", func(t *testing.T) {
		r := &mockFleetRunner{}
		m := newTestManager(t, r)
		markApplied(t, m, "vw", "vw")
		stacks := map[string]*config.Stack{
			"vw": {Name: "vw", User: "vw", PrimaryUnit: "vw.service", Update: config.UpdateSpec{Mode: "none"}},
		}
		got, err := m.Status(context.Background(), stacks, nil)
		if err != nil {
			t.Fatalf("Status failed: %v", err)
		}
		if len(got) != 1 || got[0].TimerUnit != "" || got[0].Timer != "disabled" {
			t.Fatalf("expected empty TimerUnit and disabled Timer, got %+v", got)
		}
		if strings.Contains(strings.Join(r.calls, "\n"), "is-active") {
			t.Fatalf("did not expect systemctl is-active call for mode=none, calls:\n%s", strings.Join(r.calls, "\n"))
		}
	})

	t.Run("exit code 4 treats timer as inactive", func(t *testing.T) {
		r := &mockFleetRunner{}
		r.runFn = func(_ context.Context, _ execx.RunOptions, name string, args ...string) (execx.Result, error) {
			if name == "getent" {
				return execx.Result{Stdout: "vw:x:1002:1002::/home/vw:/usr/sbin/nologin\n"}, nil
			}
			if name == "systemctl" && len(args) > 0 && args[0] == "is-active" {
				return execx.Result{ExitCode: 4}, errors.New("exit status 4")
			}
			return execx.Result{}, nil
		}
		m := newTestManager(t, r)
		markApplied(t, m, "vw", "vw")
		stacks := map[string]*config.Stack{
			"vw": {
				Name:        "vw",
				User:        "vw",
				PrimaryUnit: "vw.service",
				Update: config.UpdateSpec{
					Mode:   "delayed",
					Images: []config.UpdateImageSpec{{Repo: "docker.io/vaultwarden/server"}},
				},
			},
		}
		got, err := m.Status(context.Background(), stacks, nil)
		if err != nil {
			t.Fatalf("Status failed on exit code 4: %v", err)
		}
		if len(got) != 1 || got[0].Timer != "inactive" || got[0].TimerUnit != "podctl-update.timer" {
			t.Fatalf("unexpected status on exit code 4: %+v", got)
		}
	})

	t.Run("persisted podman mode overrides config delayed mode", func(t *testing.T) {
		r := &mockFleetRunner{}
		m := newTestManager(t, r)
		if err := m.StateStore.Save(state.StackState{Stack: "vw", User: "vw", UpdateMode: "podman"}); err != nil {
			t.Fatalf("save state: %v", err)
		}
		stacks := map[string]*config.Stack{
			"vw": {
				Name:        "vw",
				User:        "vw",
				PrimaryUnit: "vw.service",
				Update: config.UpdateSpec{
					Mode:   "delayed",
					Images: []config.UpdateImageSpec{{Repo: "docker.io/vaultwarden/server"}},
				},
			},
		}
		got, err := m.Status(context.Background(), stacks, nil)
		if err != nil {
			t.Fatalf("Status failed: %v", err)
		}
		if len(got) != 1 || got[0].TimerUnit != "podman-auto-update.timer" || got[0].Timer != "active" {
			t.Fatalf("expected podman-auto-update.timer active, got %+v", got)
		}
		joined := strings.Join(r.calls, "\n")
		if strings.Contains(joined, "podctl-update.timer") {
			t.Fatalf("did not expect podctl-update.timer query when persisted mode is podman:\n%s", joined)
		}
	})

	t.Run("persisted none mode skips timer query", func(t *testing.T) {
		r := &mockFleetRunner{}
		m := newTestManager(t, r)
		if err := m.StateStore.Save(state.StackState{Stack: "vw", User: "vw", UpdateMode: "none"}); err != nil {
			t.Fatalf("save state: %v", err)
		}
		stacks := map[string]*config.Stack{
			"vw": {
				Name:        "vw",
				User:        "vw",
				PrimaryUnit: "vw.service",
				Update: config.UpdateSpec{
					Mode:   "delayed",
					Images: []config.UpdateImageSpec{{Repo: "docker.io/vaultwarden/server"}},
				},
			},
		}
		got, err := m.Status(context.Background(), stacks, nil)
		if err != nil {
			t.Fatalf("Status failed: %v", err)
		}
		if len(got) != 1 || got[0].TimerUnit != "" || got[0].Timer != "disabled" {
			t.Fatalf("expected empty TimerUnit and disabled Timer, got %+v", got)
		}
		if strings.Contains(strings.Join(r.calls, "\n"), "is-active") {
			t.Fatalf("did not expect systemctl is-active call for persisted none mode:\n%s", strings.Join(r.calls, "\n"))
		}
	})

	t.Run("delayed mode with zero update targets skips timer query", func(t *testing.T) {
		r := &mockFleetRunner{}
		m := newTestManager(t, r)
		if err := m.StateStore.Save(state.StackState{Stack: "vw", User: "vw", UpdateMode: "delayed"}); err != nil {
			t.Fatalf("save state: %v", err)
		}
		stacks := map[string]*config.Stack{
			"vw": {
				Name:        "vw",
				User:        "vw",
				PrimaryUnit: "vw.service",
				Update:      config.UpdateSpec{Mode: "delayed"},
			},
		}
		got, err := m.Status(context.Background(), stacks, nil)
		if err != nil {
			t.Fatalf("Status failed: %v", err)
		}
		if len(got) != 1 || got[0].TimerUnit != "" || got[0].Timer != "disabled" {
			t.Fatalf("expected empty TimerUnit and disabled Timer, got %+v", got)
		}
		if strings.Contains(strings.Join(r.calls, "\n"), "is-active") {
			t.Fatalf("did not expect systemctl is-active call when stack has no update targets:\n%s", strings.Join(r.calls, "\n"))
		}
	})

	t.Run("cancelled context returns error", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		m := newTestManager(t, &mockFleetRunner{})
		if _, err := m.Status(ctx, map[string]*config.Stack{}, nil); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	})
}

func TestPSErrorPaths(t *testing.T) {
	stacks := map[string]*config.Stack{
		"vw": {Name: "vw", User: "vw", PrimaryUnit: "vw.service"},
	}

	t.Run("podman ps command error", func(t *testing.T) {
		r := &mockFleetRunner{
			runUserFn: func(_ context.Context, _ execx.TargetUser, _ execx.RunOptions, _ string, _ ...string) (execx.Result, error) {
				return execx.Result{ExitCode: 125}, errors.New("podman failed")
			},
		}
		m := newTestManager(t, r)
		if _, err := m.PS(context.Background(), stacks, nil); err == nil {
			t.Fatal("expected PS error")
		}
	})

	t.Run("invalid JSON from podman ps", func(t *testing.T) {
		r := &mockFleetRunner{
			runUserFn: func(_ context.Context, _ execx.TargetUser, _ execx.RunOptions, _ string, _ ...string) (execx.Result, error) {
				return execx.Result{Stdout: "{bad-json"}, nil
			},
		}
		m := newTestManager(t, r)
		if _, err := m.PS(context.Background(), stacks, nil); err == nil {
			t.Fatal("expected JSON parse error")
		}
	})
}

func TestPSReportsMissingDeclaredContainers(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "vw-ts.container"), []byte("[Container]\nContainerName=vw-ts\nImage=ghcr.io/tailscale/tailscale:stable\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "vw-vw.container"), []byte("[Container]\nContainerName=vw-vw\nImage=docker.io/vaultwarden/server:latest\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	stacks := map[string]*config.Stack{
		"vw": {
			Name:        "vw",
			User:        "vw",
			PrimaryUnit: "vw-pod.service",
			Units:       []string{"vw.pod", "vw-ts.container", "vw-vw.container"},
			Dir:         dir,
		},
	}

	t.Run("one running and one missing", func(t *testing.T) {
		r := &mockFleetRunner{
			runUserFn: func(_ context.Context, _ execx.TargetUser, _ execx.RunOptions, name string, args ...string) (execx.Result, error) {
				if name == "podman" && len(args) > 0 && args[0] == "ps" {
					return execx.Result{Stdout: `[{"Id":"222222222222bbbb","Names":["vw-ts"],"State":"running","Status":"Up 2h","Image":"ghcr.io/tailscale/tailscale:stable"}]`}, nil
				}
				return execx.Result{}, nil
			},
		}
		m := newTestManager(t, r)
		rows, err := m.PS(context.Background(), stacks, nil)
		if err != nil {
			t.Fatalf("PS failed: %v", err)
		}
		if len(rows) != 2 {
			t.Fatalf("expected 2 rows (1 running + 1 missing), got %+v", rows)
		}
		if rows[0].Name != "vw-ts" || rows[0].Unit != "vw-ts.service" || rows[0].State != "running" {
			t.Fatalf("unexpected first row: %+v", rows[0])
		}
		if rows[1].Name != "vw-vw" || rows[1].Unit != "vw-vw.service" || rows[1].State != "missing" || rows[1].Status != "not running" || rows[1].Image != "docker.io/vaultwarden/server:latest" {
			t.Fatalf("unexpected missing row: %+v", rows[1])
		}
	})

	t.Run("all containers missing when podman ps returns empty list", func(t *testing.T) {
		r := &mockFleetRunner{
			runUserFn: func(_ context.Context, _ execx.TargetUser, _ execx.RunOptions, name string, args ...string) (execx.Result, error) {
				if name == "podman" && len(args) > 0 && args[0] == "ps" {
					return execx.Result{Stdout: `[]`}, nil
				}
				return execx.Result{}, nil
			},
		}
		m := newTestManager(t, r)
		rows, err := m.PS(context.Background(), stacks, nil)
		if err != nil {
			t.Fatalf("PS failed: %v", err)
		}
		if len(rows) != 2 || rows[0].Name != "vw-ts" || rows[0].State != "missing" || rows[1].Name != "vw-vw" || rows[1].State != "missing" {
			t.Fatalf("expected both containers as missing, got %+v", rows)
		}
	})

	t.Run("exited container in podman ps is not duplicated as missing", func(t *testing.T) {
		r := &mockFleetRunner{
			runUserFn: func(_ context.Context, _ execx.TargetUser, _ execx.RunOptions, name string, args ...string) (execx.Result, error) {
				if name == "podman" && len(args) > 0 && args[0] == "ps" {
					return execx.Result{Stdout: `[{"Id":"222222222222bbbb","Names":["vw-ts"],"State":"running","Status":"Up 2h","Image":"ghcr.io/tailscale/tailscale:stable"},{"Id":"333333333333cccc","Names":["vw-vw"],"State":"exited","Status":"Exited (1) 5m ago","Image":"docker.io/vaultwarden/server:latest"}]`}, nil
				}
				return execx.Result{}, nil
			},
		}
		m := newTestManager(t, r)
		rows, err := m.PS(context.Background(), stacks, nil)
		if err != nil {
			t.Fatalf("PS failed: %v", err)
		}
		if len(rows) != 2 || rows[1].Name != "vw-vw" || rows[1].State != "exited" {
			t.Fatalf("expected 2 rows with exited vw-vw, got %+v", rows)
		}
	})
}

func TestStatusReportsContainerCounts(t *testing.T) {
	t.Run("pod unit counts running declared containers and ignores infra and exited", func(t *testing.T) {
		r := &mockFleetRunner{
			runUserFn: func(_ context.Context, _ execx.TargetUser, _ execx.RunOptions, name string, args ...string) (execx.Result, error) {
				if name == "podman" && len(args) > 0 && args[0] == "ps" {
					return execx.Result{Stdout: `[{"Id":"000000000000aaaa","Names":["vw-infra"],"State":"running","IsInfra":true},{"Id":"222222222222bbbb","Names":["vw-ts"],"State":"running"},{"Id":"333333333333cccc","Names":["vw-vw"],"State":"exited"}]`}, nil
				}
				if name == "systemctl" && strings.Contains(strings.Join(args, " "), "show") {
					return execx.Result{Stdout: "active\nrunning\n"}, nil
				}
				return execx.Result{}, nil
			},
		}
		m := newTestManager(t, r)
		markApplied(t, m, "vw", "vw")
		stacks := map[string]*config.Stack{
			"vw": {
				Name:        "vw",
				User:        "vw",
				PrimaryUnit: "vw-pod.service",
				Units:       []string{"vw.pod", "vw-ts.container", "vw-vw.container"},
				Update:      config.UpdateSpec{Mode: "none"},
			},
		}
		got, err := m.Status(context.Background(), stacks, nil)
		if err != nil {
			t.Fatalf("Status failed: %v", err)
		}
		if len(got) != 1 || !got[0].Applied || got[0].State != "active" || got[0].SubState != "running" || got[0].RunningContainers != 1 || got[0].ExpectedContainers != 2 {
			t.Fatalf("expected 1/2 containers on pod unit, got %+v", got)
		}
	})

	t.Run("multi-unit stack collapses into one row with aggregated state and container count", func(t *testing.T) {
		r := &mockFleetRunner{
			runUserFn: func(_ context.Context, _ execx.TargetUser, _ execx.RunOptions, name string, args ...string) (execx.Result, error) {
				if name == "podman" && len(args) > 0 && args[0] == "ps" {
					return execx.Result{Stdout: `[{"Id":"222222222222bbbb","Names":["vw-ts"],"State":"running"}]`}, nil
				}
				if name == "systemctl" && strings.Contains(strings.Join(args, " "), "show") {
					unit := args[len(args)-1]
					if unit == "vw-ts.service" {
						return execx.Result{Stdout: "active\nrunning\n"}, nil
					}
					return execx.Result{Stdout: "inactive\ndead\n"}, nil
				}
				return execx.Result{}, nil
			},
		}
		m := newTestManager(t, r)
		markApplied(t, m, "vw", "vw")
		stacks := map[string]*config.Stack{
			"vw": {
				Name:       "vw",
				User:       "vw",
				StartUnits: []string{"vw-ts.service", "vw-vw.service"},
				Units:      []string{"vw-ts.container", "vw-vw.container"},
				Update:     config.UpdateSpec{Mode: "none"},
			},
		}
		got, err := m.Status(context.Background(), stacks, nil)
		if err != nil {
			t.Fatalf("Status failed: %v", err)
		}
		if len(got) != 1 {
			t.Fatalf("expected 1 collapsed stack row, got %+v", got)
		}
		if got[0].State != "degraded" || got[0].SubState != "partial" || got[0].RunningContainers != 1 || got[0].ExpectedContainers != 2 || len(got[0].Units) != 2 {
			t.Fatalf("unexpected collapsed multi-unit status: %+v", got[0])
		}
	})

	t.Run("podman ps error propagates in status", func(t *testing.T) {
		r := &mockFleetRunner{
			runUserFn: func(_ context.Context, _ execx.TargetUser, _ execx.RunOptions, name string, args ...string) (execx.Result, error) {
				if name == "podman" && len(args) > 0 && args[0] == "ps" {
					return execx.Result{ExitCode: 125}, errors.New("podman failed")
				}
				return execx.Result{}, nil
			},
		}
		m := newTestManager(t, r)
		markApplied(t, m, "vw", "vw")
		stacks := map[string]*config.Stack{
			"vw": {
				Name:        "vw",
				User:        "vw",
				PrimaryUnit: "vw-pod.service",
				Units:       []string{"vw-vw.container"},
				Update:      config.UpdateSpec{Mode: "none"},
			},
		}
		if _, err := m.Status(context.Background(), stacks, nil); err == nil {
			t.Fatal("expected podman ps error to propagate in Status")
		}
	})
}

func TestAggregateUnitStates(t *testing.T) {
	cases := []struct {
		name      string
		in        []unitState
		wantState string
		wantSub   string
	}{
		{"empty", nil, "unknown", "unknown"},
		{"all_active_running", []unitState{{"active", "running"}, {"active", "running"}}, "active", "running"},
		{"all_active_mixed_sub", []unitState{{"active", "running"}, {"active", "exited"}}, "active", "mixed"},
		{"active_and_inactive", []unitState{{"active", "running"}, {"inactive", "dead"}}, "degraded", "partial"},
		{"any_failed", []unitState{{"active", "running"}, {"failed", "failed"}}, "failed", "mixed"},
		{"any_activating", []unitState{{"active", "running"}, {"activating", "start"}}, "activating", "mixed"},
		{"any_deactivating", []unitState{{"active", "running"}, {"deactivating", "stop"}}, "deactivating", "mixed"},
		{"all_inactive", []unitState{{"inactive", "dead"}, {"inactive", "dead"}}, "inactive", "dead"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotState, gotSub := aggregateUnitStates(tc.in)
			if gotState != tc.wantState || gotSub != tc.wantSub {
				t.Fatalf("aggregateUnitStates(%+v) = (%q, %q), want (%q, %q)", tc.in, gotState, gotSub, tc.wantState, tc.wantSub)
			}
		})
	}
}

func TestLogsBuildsJournalctlArgs(t *testing.T) {
	r := &mockFleetRunner{}
	m := newTestManager(t, r)
	st := &config.Stack{
		Name:  "vw",
		User:  "vw",
		Units: []string{"vw-internal.network", "vw-ts.container", "vw-vw.container.tmpl"},
	}

	var out, errBuf bytes.Buffer
	if err := m.Logs(context.Background(), st, "", true, 50, "1h ago", &out, &errBuf); err != nil {
		t.Fatalf("Logs stack-wide failed: %v", err)
	}
	wantAll := "[vw] journalctl --no-pager --user -u vw-ts.service -u vw-vw.service -f -n 50 --since 1h ago"
	if got := r.calls[len(r.calls)-1]; got != wantAll {
		t.Fatalf("unexpected journalctl call:\ngot:  %s\nwant: %s", got, wantAll)
	}

	if err := m.Logs(context.Background(), st, "vw-vw", false, 10, "", &out, &errBuf); err != nil {
		t.Fatalf("Logs single container failed: %v", err)
	}
	wantOne := "[vw] journalctl --no-pager --user -u vw-vw.service -n 10"
	if got := r.calls[len(r.calls)-1]; got != wantOne {
		t.Fatalf("unexpected single-container journalctl call:\ngot:  %s\nwant: %s", got, wantOne)
	}

	for _, badContainer := range []string{"-u", "--unit=evil", "a/b", "foo bar", "foo\x00bar"} {
		if err := m.Logs(context.Background(), st, badContainer, false, 10, "", &out, &errBuf); err == nil {
			t.Fatalf("expected error for invalid container name %q", badContainer)
		}
	}

	stNoContainers := &config.Stack{
		Name:       "vw",
		User:       "vw",
		StartUnits: []string{"vw-kube.service", "vw-helper.service"},
		Units:      []string{"vw.kube"},
	}
	if err := m.Logs(context.Background(), stNoContainers, "", false, 20, "", &out, &errBuf); err != nil {
		t.Fatalf("Logs fallback to EffectiveStartUnits failed: %v", err)
	}
	wantFallback := "[vw] journalctl --no-pager --user -u vw-kube.service -u vw-helper.service -n 20"
	if got := r.calls[len(r.calls)-1]; got != wantFallback {
		t.Fatalf("unexpected fallback journalctl call:\ngot:  %s\nwant: %s", got, wantFallback)
	}

	callsBefore := len(r.calls)
	stNoUnits := &config.Stack{
		Name:  "vw",
		User:  "vw",
		Units: []string{"vw-internal.network"},
	}
	if err := m.Logs(context.Background(), stNoUnits, "", false, 20, "", &out, &errBuf); err == nil {
		t.Fatal("expected error when stack has no container or start units")
	}
	if len(r.calls) != callsBefore+1 {
		// Only getent lookup runs. The journalctl command must not run.
		t.Fatalf("expected only user lookup without journalctl call, got calls: %v", r.calls[callsBefore:])
	}
}

func TestExecPassesInteractiveFlagWhenStdinProvided(t *testing.T) {
	r := &mockFleetRunner{}
	m := newTestManager(t, r)
	st := &config.Stack{Name: "vw", User: "vw"}

	var out, errBuf bytes.Buffer
	if err := m.Exec(context.Background(), st, "vw-vw", []string{"sh", "-c", "cat"}, ExecOptions{}, strings.NewReader("hi"), &out, &errBuf); err != nil {
		t.Fatalf("Exec with stdin failed: %v", err)
	}
	wantWithStdin := "[vw] podman exec -i -- vw-vw sh -c cat"
	if got := r.calls[len(r.calls)-1]; got != wantWithStdin {
		t.Fatalf("expected -i and -- with stdin:\ngot:  %s\nwant: %s", got, wantWithStdin)
	}

	if err := m.Exec(context.Background(), st, "vw-vw", []string{"id"}, ExecOptions{}, nil, &out, &errBuf); err != nil {
		t.Fatalf("Exec without stdin failed: %v", err)
	}
	wantNoStdin := "[vw] podman exec -- vw-vw id"
	if got := r.calls[len(r.calls)-1]; got != wantNoStdin {
		t.Fatalf("expected -- without -i when stdin is nil:\ngot:  %s\nwant: %s", got, wantNoStdin)
	}

	if err := m.Exec(context.Background(), st, "vw-vw", []string{"id"}, ExecOptions{User: "1883:1883"}, nil, &out, &errBuf); err != nil {
		t.Fatalf("Exec with user failed: %v", err)
	}
	wantWithUser := "[vw] podman exec --user 1883:1883 -- vw-vw id"
	if got := r.calls[len(r.calls)-1]; got != wantWithUser {
		t.Fatalf("expected --user with ExecOptions.User:\ngot:  %s\nwant: %s", got, wantWithUser)
	}

	if err := m.Exec(context.Background(), st, "vw-vw", nil, ExecOptions{}, nil, &out, &errBuf); err == nil {
		t.Fatal("expected error for empty exec command")
	}

	for _, badContainer := range []string{"", "-u", "--privileged", "a/b", "foo bar", "foo\x00bar"} {
		if err := m.Exec(context.Background(), st, badContainer, []string{"id"}, ExecOptions{}, nil, &out, &errBuf); err == nil {
			t.Fatalf("expected error for invalid container name %q", badContainer)
		}
	}

	for _, badUser := range []string{"-u", "--privileged", "root/wheel", "bad user", "u\x001", ":", "1883:", ":1883", "a:b:c"} {
		if err := m.Exec(context.Background(), st, "vw-vw", []string{"id"}, ExecOptions{User: badUser}, nil, &out, &errBuf); err == nil {
			t.Fatalf("expected error for invalid container user %q", badUser)
		}
	}
}

func TestSecretListAndSet(t *testing.T) {
	st := &config.Stack{
		Name:    "vw",
		User:    "vw",
		Secrets: []config.SecretSpec{{Name: "present"}, {Name: "absent"}},
	}

	t.Run("distinguishes missing secret from execution failure", func(t *testing.T) {
		r := &mockFleetRunner{
			runUserFn: func(_ context.Context, _ execx.TargetUser, _ execx.RunOptions, _ string, args ...string) (execx.Result, error) {
				if len(args) != 4 || args[0] != "secret" || args[1] != "inspect" || args[2] != "--" {
					return execx.Result{}, fmt.Errorf("unexpected inspect args: %v", args)
				}
				if args[3] == "absent" {
					return execx.Result{ExitCode: 125, Stderr: "Error: no such secret: absent"}, errors.New("exit status 125")
				}
				return execx.Result{}, nil
			},
		}
		m := newTestManager(t, r)
		got, err := m.SecretList(context.Background(), st)
		if err != nil {
			t.Fatalf("SecretList failed: %v", err)
		}
		if len(got) != 2 || !got[0].Exists || got[1].Exists {
			t.Fatalf("unexpected SecretList result: %+v", got)
		}
	})

	t.Run("rejects invalid secret names in SecretList, SecretInspect, and SecretSet", func(t *testing.T) {
		m := newTestManager(t, &mockFleetRunner{})
		var out, errBuf bytes.Buffer
		for _, badName := range []string{"", "-f", "--driver=file", "a/b"} {
			badStack := &config.Stack{
				Name:    "vw",
				User:    "vw",
				Secrets: []config.SecretSpec{{Name: badName}},
			}
			if _, err := m.SecretList(context.Background(), badStack); err == nil {
				t.Fatalf("expected SecretList error for %q", badName)
			}
			if err := m.SecretInspect(context.Background(), st, badName, false, &out, &errBuf); err == nil {
				t.Fatalf("expected SecretInspect error for %q", badName)
			}
			if err := m.SecretSet(context.Background(), st, badName, "val"); err == nil {
				t.Fatalf("expected SecretSet error for %q", badName)
			}
		}
	})

	t.Run("SecretInspect passes showsecret flag and streams stdout", func(t *testing.T) {
		r := &mockFleetRunner{
			runUserFn: func(_ context.Context, _ execx.TargetUser, opts execx.RunOptions, _ string, args ...string) (execx.Result, error) {
				if opts.Stdout != nil {
					if _, err := fmt.Fprintf(opts.Stdout, "[{\"Args\":%q}]\n", strings.Join(args, " ")); err != nil {
						return execx.Result{}, err
					}
				}
				return execx.Result{}, nil
			},
		}
		m := newTestManager(t, r)
		var out, errBuf bytes.Buffer
		if err := m.SecretInspect(context.Background(), st, "present", false, &out, &errBuf); err != nil {
			t.Fatalf("SecretInspect failed: %v", err)
		}
		if got := r.calls[len(r.calls)-1]; got != "[vw] podman secret inspect -- present" {
			t.Fatalf("unexpected SecretInspect call: %s", got)
		}
		if !strings.Contains(out.String(), "secret inspect -- present") {
			t.Fatalf("expected stdout from SecretInspect, got %q", out.String())
		}

		out.Reset()
		if err := m.SecretInspect(context.Background(), st, "present", true, &out, &errBuf); err != nil {
			t.Fatalf("SecretInspect --showsecret failed: %v", err)
		}
		if got := r.calls[len(r.calls)-1]; got != "[vw] podman secret inspect --showsecret -- present" {
			t.Fatalf("unexpected SecretInspect --showsecret call: %s", got)
		}
	})

	t.Run("propagates runuser failure", func(t *testing.T) {
		r := &mockFleetRunner{
			runUserFn: func(_ context.Context, _ execx.TargetUser, _ execx.RunOptions, _ string, _ ...string) (execx.Result, error) {
				return execx.Result{ExitCode: 126, Stderr: "runuser: permission denied"}, errors.New("exit status 126")
			},
		}
		m := newTestManager(t, r)
		if _, err := m.SecretList(context.Background(), st); err == nil {
			t.Fatal("expected runuser failure to propagate")
		}
	})

	t.Run("SecretSet streams value on stdin", func(t *testing.T) {
		var captured string
		r := &mockFleetRunner{
			runUserFn: func(_ context.Context, _ execx.TargetUser, opts execx.RunOptions, _ string, args ...string) (execx.Result, error) {
				if strings.Join(args, " ") != "secret create --replace -- present -" {
					return execx.Result{}, fmt.Errorf("unexpected create args: %v", args)
				}
				data, err := io.ReadAll(opts.Stdin)
				if err != nil {
					return execx.Result{}, err
				}
				captured = string(data)
				return execx.Result{}, nil
			},
		}
		m := newTestManager(t, r)
		if err := m.SecretSet(context.Background(), st, "present", "s3cr3t"); err != nil {
			t.Fatalf("SecretSet failed: %v", err)
		}
		if captured != "s3cr3t" {
			t.Fatalf("expected secret streamed on stdin, got %q", captured)
		}
	})
}

func TestVolumeExportHardening(t *testing.T) {
	st := &config.Stack{Name: "vw", User: "vw"}

	t.Run("happy path atomic 0600 export", func(t *testing.T) {
		dir := t.TempDir()
		dst := filepath.Join(dir, "vol.tar")
		r := &mockFleetRunner{
			runUserFn: func(_ context.Context, _ execx.TargetUser, opts execx.RunOptions, _ string, args ...string) (execx.Result, error) {
				if strings.Join(args, " ") != "volume export -- vw_data" {
					return execx.Result{}, fmt.Errorf("unexpected args: %v", args)
				}
				_, err := opts.Stdout.Write([]byte("tar-archive-bytes"))
				return execx.Result{}, err
			},
		}
		m := newTestManager(t, r)
		if err := m.VolumeExport(context.Background(), st, "vw_data", dst); err != nil {
			t.Fatalf("VolumeExport failed: %v", err)
		}
		data, err := os.ReadFile(dst)
		if err != nil || string(data) != "tar-archive-bytes" {
			t.Fatalf("unexpected export contents: %q err=%v", string(data), err)
		}
		info, err := os.Stat(dst)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("expected 0600 mode, got %v err=%v", info.Mode().Perm(), err)
		}
	})

	t.Run("rejects invalid volume names and symlink targets", func(t *testing.T) {
		dir := t.TempDir()
		realFile := filepath.Join(dir, "real.tar")
		if err := os.WriteFile(realFile, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		symFile := filepath.Join(dir, "link.tar")
		if err := os.Symlink(realFile, symFile); err != nil {
			t.Fatal(err)
		}
		m := newTestManager(t, &mockFleetRunner{})

		for _, badVol := range []string{"", "-flag", "--output=x", "a/b", "vol\x00name"} {
			if err := m.VolumeExport(context.Background(), st, badVol, filepath.Join(dir, "out.tar")); err == nil {
				t.Fatalf("expected error for volume name %q", badVol)
			}
		}
		if err := m.VolumeExport(context.Background(), st, "vw_data", symFile); err == nil {
			t.Fatal("expected error for symlink export target")
		}
		if err := m.VolumeExport(context.Background(), st, "vw_data", dir); err == nil {
			t.Fatal("expected error for directory export target")
		}
	})

	t.Run("cleans up temp file on export failure", func(t *testing.T) {
		dir := t.TempDir()
		dst := filepath.Join(dir, "failed.tar")
		r := &mockFleetRunner{
			runUserFn: func(_ context.Context, _ execx.TargetUser, opts execx.RunOptions, _ string, _ ...string) (execx.Result, error) {
				if _, err := opts.Stdout.Write([]byte("partial")); err != nil {
					return execx.Result{ExitCode: 1}, err
				}
				return execx.Result{ExitCode: 1}, errors.New("podman export failed")
			},
		}
		m := newTestManager(t, r)
		if err := m.VolumeExport(context.Background(), st, "vw_data", dst); err == nil {
			t.Fatal("expected export failure")
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Fatalf("expected temp file cleanup, found leftover entries: %v", entries)
		}
	})
}

func TestVolumeImportHardening(t *testing.T) {
	st := &config.Stack{Name: "vw", User: "vw"}

	t.Run("happy path streams regular file", func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "in.tar")
		if err := os.WriteFile(src, []byte("archive-data"), 0o600); err != nil {
			t.Fatal(err)
		}
		var captured string
		r := &mockFleetRunner{
			runUserFn: func(_ context.Context, _ execx.TargetUser, opts execx.RunOptions, _ string, args ...string) (execx.Result, error) {
				if strings.Join(args, " ") != "volume import -- vw_data -" {
					return execx.Result{}, fmt.Errorf("unexpected args: %v", args)
				}
				b, err := io.ReadAll(opts.Stdin)
				captured = string(b)
				return execx.Result{}, err
			},
		}
		m := newTestManager(t, r)
		if err := m.VolumeImport(context.Background(), st, "vw_data", src); err != nil {
			t.Fatalf("VolumeImport failed: %v", err)
		}
		if captured != "archive-data" {
			t.Fatalf("unexpected imported bytes: %q", captured)
		}
	})

	t.Run("rejects symlink, FIFO, and invalid volume names", func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "real.tar")
		if err := os.WriteFile(src, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		sym := filepath.Join(dir, "sym.tar")
		if err := os.Symlink(src, sym); err != nil {
			t.Fatal(err)
		}
		fifo := filepath.Join(dir, "pipe.tar")
		if err := syscall.Mkfifo(fifo, 0o600); err != nil {
			t.Fatalf("mkfifo failed: %v", err)
		}

		m := newTestManager(t, &mockFleetRunner{})
		if err := m.VolumeImport(context.Background(), st, "-bad", src); err == nil {
			t.Fatal("expected error for flag-like volume name")
		}
		if err := m.VolumeImport(context.Background(), st, "a/b", src); err == nil {
			t.Fatal("expected error for slash in volume name")
		}
		if err := m.VolumeImport(context.Background(), st, "vw_data", sym); err == nil {
			t.Fatal("expected error for symlink input")
		}
		if err := m.VolumeImport(context.Background(), st, "vw_data", fifo); err == nil {
			t.Fatal("expected error for FIFO input")
		}
	})
}

func TestDoctorAndParsePodmanMajor(t *testing.T) {
	r := &mockFleetRunner{
		lookErr: map[string]error{"runuser": errors.New("not found")},
	}
	m := newTestManager(t, r)
	checks := m.Doctor(context.Background())
	if len(checks) < 10 {
		t.Fatalf("expected at least 10 doctor checks, got %d", len(checks))
	}
	foundRunuserFail := false
	foundPodmanOK := false
	for _, c := range checks {
		if c.Name == "cmd:runuser" && !c.OK {
			foundRunuserFail = true
		}
		if c.Name == "podman-version" && c.OK {
			foundPodmanOK = true
		}
	}
	if !foundRunuserFail || !foundPodmanOK {
		t.Fatalf("unexpected doctor checks: %+v", checks)
	}

	cases := []struct {
		in   string
		want int
	}{
		{"podman version 5.3.0", 5},
		{"podman version 4.9.3", 4},
		{"5.0.0-rc1", 5},
		{"no version here", 0},
		{"", 0},
	}
	for _, tc := range cases {
		if got := parsePodmanMajor(tc.in); got != tc.want {
			t.Errorf("parsePodmanMajor(%q) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

func TestImagePruneAcrossStacks(t *testing.T) {
	stacks := map[string]*config.Stack{
		"caddy": {Name: "caddy", User: "caddy", PrimaryUnit: "caddy.service"},
		"vw":    {Name: "vw", User: "vw", PrimaryUnit: "vw-pod.service"},
		"root":  {Name: "root", User: "root", Rootful: true, PrimaryUnit: "root.service"},
		"skip":  {Name: "skip", User: "missinguser", PrimaryUnit: "skip.service"},
	}

	t.Run("all and force across all provisioned stacks", func(t *testing.T) {
		r := &mockFleetRunner{
			runUserFn: func(_ context.Context, user execx.TargetUser, _ execx.RunOptions, name string, args ...string) (execx.Result, error) {
				if name == "podman" && len(args) >= 2 && args[0] == "image" && args[1] == "prune" {
					switch user.Name {
					case "caddy":
						return execx.Result{Stdout: "sha256:1111\nsha256:2222\n"}, nil
					case "vw":
						return execx.Result{Stdout: "\n"}, nil
					case "root":
						return execx.Result{Stdout: "sha256:3333\n"}, nil
					}
				}
				return execx.Result{}, nil
			},
		}
		m := newTestManager(t, r)
		got, err := m.ImagePrune(context.Background(), stacks, nil, ImagePruneOptions{All: true, Force: true})
		if err != nil {
			t.Fatalf("ImagePrune failed: %v", err)
		}
		if len(got) != 3 {
			t.Fatalf("expected 3 stack results (caddy, root, vw), got %d: %+v", len(got), got)
		}
		if got[0].Stack != "caddy" || len(got[0].Removed) != 2 {
			t.Fatalf("unexpected caddy result: %+v", got[0])
		}
		if got[1].Stack != "root" || len(got[1].Removed) != 1 {
			t.Fatalf("unexpected root result: %+v", got[1])
		}
		if got[2].Stack != "vw" || got[2].Removed == nil || len(got[2].Removed) != 0 {
			t.Fatalf("unexpected vw result: %+v", got[2])
		}
		joined := strings.Join(r.calls, "\n")
		for _, want := range []string{
			"[caddy] podman image prune --all --force",
			"[root] podman image prune --all --force",
			"[vw] podman image prune --all --force",
		} {
			if !strings.Contains(joined, want) {
				t.Fatalf("missing call %q in:\n%s", want, joined)
			}
		}
		raw, err := json.Marshal(got)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), `"removed":null`) {
			t.Fatalf("expected empty removed array in JSON, got %s", raw)
		}
	})

	t.Run("filtered stack without all flag", func(t *testing.T) {
		r := &mockFleetRunner{}
		m := newTestManager(t, r)
		got, err := m.ImagePrune(context.Background(), stacks, []string{"vw"}, ImagePruneOptions{All: false, Force: true})
		if err != nil {
			t.Fatalf("ImagePrune failed: %v", err)
		}
		if len(got) != 1 || got[0].Stack != "vw" {
			t.Fatalf("unexpected result: %+v", got)
		}
		joined := strings.Join(r.calls, "\n")
		if !strings.Contains(joined, "[vw] podman image prune --force") || strings.Contains(joined, "--all") {
			t.Fatalf("unexpected calls:\n%s", joined)
		}
	})

	t.Run("partial failure continues remaining stacks", func(t *testing.T) {
		r := &mockFleetRunner{
			runUserFn: func(_ context.Context, user execx.TargetUser, _ execx.RunOptions, name string, args ...string) (execx.Result, error) {
				if name == "podman" && len(args) >= 2 && args[0] == "image" && args[1] == "prune" {
					if user.Name == "caddy" {
						return execx.Result{ExitCode: 125}, errors.New("storage busy")
					}
					return execx.Result{Stdout: "sha256:aaaa\n"}, nil
				}
				return execx.Result{}, nil
			},
		}
		m := newTestManager(t, r)
		got, err := m.ImagePrune(context.Background(), stacks, []string{"caddy", "vw"}, ImagePruneOptions{All: true, Force: true})
		if err == nil || !strings.Contains(err.Error(), "storage busy") {
			t.Fatalf("expected storage busy error, got %v", err)
		}
		if len(got) != 2 || got[0].ErrorDetail == "" || len(got[1].Removed) != 1 {
			t.Fatalf("expected partial results with vw succeeding, got %+v", got)
		}
	})

	t.Run("unknown stack and canceled context", func(t *testing.T) {
		m := newTestManager(t, &mockFleetRunner{})
		if _, err := m.ImagePrune(context.Background(), stacks, []string{"nope"}, ImagePruneOptions{Force: true}); err == nil {
			t.Fatal("expected error for unknown stack")
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := m.ImagePrune(ctx, stacks, nil, ImagePruneOptions{Force: true}); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	})
}

func TestNonRootfulUserValidation(t *testing.T) {
	cases := []struct {
		name       string
		passwdLine string
		wantSubstr string
	}{
		{
			name:       "UID 0 rejected for non-rootful stack",
			passwdLine: "evil:x:0:0::/home/evil:/usr/sbin/nologin\n",
			wantSubstr: "UID 0",
		},
		{
			name:       "relative home rejected for non-rootful stack",
			passwdLine: "evil:x:1005:1005::home/evil:/usr/sbin/nologin\n",
			wantSubstr: "home",
		},
		{
			name:       "slash home rejected for non-rootful stack",
			passwdLine: "evil:x:1005:1005::/:/usr/sbin/nologin\n",
			wantSubstr: "home",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := &mockFleetRunner{
				runFn: func(_ context.Context, _ execx.RunOptions, name string, _ ...string) (execx.Result, error) {
					if name == "getent" {
						return execx.Result{Stdout: tc.passwdLine}, nil
					}
					return execx.Result{}, nil
				},
			}
			m := newTestManager(t, r)
			st := &config.Stack{Name: "evil", User: "evil", PrimaryUnit: "evil.service"}
			stacks := map[string]*config.Stack{"evil": st}

			if _, err := m.PS(context.Background(), stacks, nil); err == nil || !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(tc.wantSubstr)) {
				t.Fatalf("resolveTargets via PS error = %v, want substring %q", err, tc.wantSubstr)
			}
			if err := m.Control(context.Background(), st, "restart"); err == nil || !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(tc.wantSubstr)) {
				t.Fatalf("lookupStackUser via Control error = %v, want substring %q", err, tc.wantSubstr)
			}
		})
	}
}
