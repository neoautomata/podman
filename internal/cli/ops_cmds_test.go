package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/podctl/podctl/internal/execx"
	"github.com/podctl/podctl/internal/fleet"
)

func setupOpsCLIFixture(t *testing.T) (string, *cliMockRunner) {
	t.Helper()
	repo := t.TempDir()
	for _, name := range []string{"caddy", "vw"} {
		dir := filepath.Join(repo, "stacks", name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		unit := "[Container]\nImage=docker.io/example/" + name + ":latest\n"
		if err := os.WriteFile(filepath.Join(dir, name+".container"), []byte(unit), 0o644); err != nil {
			t.Fatal(err)
		}
		manifest := fmt.Sprintf("name = %q\nuser = %q\nprimary_unit = \"%s.service\"\nunits = [\"%s.container\"]\n\n[[secrets]]\nname = \"%s_sec\"\n", name, name, name, name, name)
		if err := os.WriteFile(filepath.Join(dir, "stack.toml"), []byte(manifest), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	stateDir := t.TempDir()
	varsPath := filepath.Join(t.TempDir(), "vars.toml")
	if err := os.WriteFile(cfgPath, []byte(fmt.Sprintf("repo_path = %q\nstate_dir = %q\nvars_path = %q\n", repo, stateDir, varsPath)), 0o644); err != nil {
		t.Fatal(err)
	}

	runner := &cliMockRunner{
		runFn: func(_ context.Context, _ execx.RunOptions, name string, args ...string) (execx.Result, error) {
			if name == "getent" && len(args) >= 2 {
				u := args[len(args)-1]
				return execx.Result{Stdout: fmt.Sprintf("%s:x:1001:1001::/home/%s:/usr/sbin/nologin\n", u, u)}, nil
			}
			return execx.Result{}, nil
		},
		runAsUsrFn: func(_ context.Context, user execx.TargetUser, opts execx.RunOptions, name string, args ...string) (execx.Result, error) {
			if name != "podman" || len(args) == 0 {
				return execx.Result{}, nil
			}
			switch args[0] {
			case "system":
				if len(args) >= 2 {
					switch args[1] {
					case "df":
						return execx.Result{Stdout: `{"ImagesSize":2048,"Images":[{"Size":2048,"Containers":1}],"Containers":[{"Size":512}],"Volumes":[{"Size":1024,"ReclaimableSize":256}]}`}, nil
					case "prune":
						return execx.Result{Stdout: "Total reclaimed space: 1MB\n"}, nil
					case "info":
						return execx.Result{Stdout: `{"version":{"Version":"5.3.0"},"store":{"graphDriverName":"overlay"},"host":{"cgroupVersion":"v2","security":{"rootless":true}}}`}, nil
					case "events":
						if opts.Stdout != nil {
							if _, err := io.WriteString(opts.Stdout, "event-line\n"); err != nil {
								return execx.Result{}, err
							}
						}
					}
				}
			case "images":
				return execx.Result{Stdout: fmt.Sprintf(`[{"Id":"sha256:1122334455667788","Names":["docker.io/example/%s:1.0"],"Size":1048576,"CreatedSince":"1 day ago"}]`, user.Name)}, nil
			case "image":
				if len(args) >= 2 && args[1] == "save" && opts.Stdout != nil {
					if _, err := opts.Stdout.Write([]byte("SAVED")); err != nil {
						return execx.Result{}, err
					}
				}
				if len(args) >= 2 && args[1] == "load" && opts.Stdin != nil {
					if _, err := io.ReadAll(opts.Stdin); err != nil {
						return execx.Result{}, err
					}
				}
				if opts.Stdout != nil && (len(args) < 2 || args[1] != "save") {
					if _, err := io.WriteString(opts.Stdout, "ok\n"); err != nil {
						return execx.Result{}, err
					}
				}
			case "volume":
				if len(args) >= 2 && args[1] == "ls" {
					return execx.Result{Stdout: fmt.Sprintf(`[{"Name":"%s-data","Driver":"local","Mountpoint":"/home/%s/vol"}]`, user.Name, user.Name)}, nil
				}
				if len(args) >= 2 && args[1] == "prune" {
					return execx.Result{Stdout: "old-vol\n"}, nil
				}
			case "secret":
				if len(args) >= 2 && args[1] == "ls" {
					return execx.Result{Stdout: fmt.Sprintf(`[{"Spec":{"Name":"%s_sec"}},{"Spec":{"Name":"orphan_sec"}}]`, user.Name)}, nil
				}
			case "network":
				if len(args) >= 2 && args[1] == "ls" {
					return execx.Result{Stdout: fmt.Sprintf(`[{"id":"aabbccddeeff","name":"%s-net","driver":"bridge","internal":true,"subnets":[{"subnet":"10.89.0.0/24"}]}]`, user.Name)}, nil
				}
				if len(args) >= 2 && args[1] == "prune" {
					return execx.Result{Stdout: "unused-net\n"}, nil
				}
			case "pod":
				if len(args) >= 2 && args[1] == "ps" {
					return execx.Result{Stdout: fmt.Sprintf(`[{"Id":"111122223333","Name":"%s-pod","Status":"Running","InfraId":"999988887777","Containers":[{}]}]`, user.Name)}, nil
				}
				if len(args) >= 2 && args[1] == "stats" {
					if opts.Stdout != nil {
						if _, err := io.WriteString(opts.Stdout, "streamed-pod-stats\n"); err != nil {
							return execx.Result{}, err
						}
					}
					return execx.Result{Stdout: fmt.Sprintf(`[{"Pod":"111122223333","Name":"%s-pod","CPU":"0.5%%","MemUsage":"32MiB","Mem":"1%%","NetIO":"1B / 2B","BlockIO":"0B / 0B","PIDS":"4"}]`, user.Name)}, nil
				}
			case "stats":
				if opts.Stdout != nil {
					if _, err := io.WriteString(opts.Stdout, "streamed-stats\n"); err != nil {
						return execx.Result{}, err
					}
				}
				return execx.Result{Stdout: fmt.Sprintf(`[{"id":"111122223333","name":"%s","cpu_percent":"0.5%%","mem_usage":"32MiB","mem_percent":"1%%","net_io":"1B / 2B","block_io":"0B / 0B","pids":"4"}]`, user.Name)}, nil
			case "cp":
				if opts.Stdout != nil {
					if _, err := io.WriteString(opts.Stdout, "TAR"); err != nil {
						return execx.Result{}, err
					}
				}
			default:
				if opts.Stdout != nil {
					if _, err := io.WriteString(opts.Stdout, "ok\n"); err != nil {
						return execx.Result{}, err
					}
				}
			}
			return execx.Result{}, nil
		},
	}
	return cfgPath, runner
}

func TestCLISystemImageVolumeNetworkPodSecretCommands(t *testing.T) {
	cfgPath, r := setupOpsCLIFixture(t)
	run := func(prompter *staticPrompter, args ...string) (int, string, string) {
		var stdout, stderr bytes.Buffer
		app := &App{Runner: r, Stdout: &stdout, Stderr: &stderr}
		if prompter != nil {
			app.Prompter = prompter
		}
		code := app.Run(context.Background(), append([]string{"--config", cfgPath}, args...))
		return code, stdout.String(), stderr.String()
	}

	// System commands.
	if code, out, errOut := run(nil, "system", "df"); code != 0 || !strings.Contains(out, "RECLAIMABLE") || !strings.Contains(out, "vw") {
		t.Fatalf("system df failed: code=%d out=%q err=%q", code, out, errOut)
	}
	if code, out, errOut := run(nil, "--json", "system", "info"); code != 0 {
		t.Fatalf("system info failed: code=%d err=%q", code, errOut)
	} else {
		var rows []fleet.SystemInfoRow
		if err := json.Unmarshal([]byte(out), &rows); err != nil || len(rows) != 2 {
			t.Fatalf("unexpected system info JSON: %q err=%v", out, err)
		}
	}
	if code, out, errOut := run(nil, "system", "prune", "-a", "--volumes", "-f"); code != 0 || !strings.Contains(out, "STATUS") {
		t.Fatalf("system prune failed: code=%d out=%q err=%q", code, out, errOut)
	}
	if code, _, _ := run(&staticPrompter{val: "n"}, "system", "prune"); code != 0 {
		t.Fatalf("canceled system prune should exit 0, got %d", code)
	}
	if code, out, errOut := run(nil, "system", "events", "--since", "5m", "vw"); code != 0 || !strings.Contains(out, "event-line") {
		t.Fatalf("system events failed: code=%d out=%q err=%q", code, out, errOut)
	}

	// Image commands + top-level images alias.
	if code, out, errOut := run(nil, "images"); code != 0 || !strings.Contains(out, "REPOSITORY") || !strings.Contains(out, "docker.io/example/vw") {
		t.Fatalf("images alias failed: code=%d out=%q err=%q", code, out, errOut)
	}
	for _, tc := range []struct {
		cmd      []string
		wantCall string
	}{
		{[]string{"image", "ls", "vw"}, "[vw] podman images --format json"},
		{[]string{"image", "inspect", "vw", "docker.io/example/vw:1.0"}, "[vw] podman image inspect -- docker.io/example/vw:1.0"},
		{[]string{"image", "rm", "-f", "vw", "docker.io/example/vw:1.0"}, "[vw] podman image rm --force -- docker.io/example/vw:1.0"},
		{[]string{"image", "rmi", "vw", "docker.io/example/vw:1.0"}, "[vw] podman image rm -- docker.io/example/vw:1.0"},
		{[]string{"image", "history", "vw", "docker.io/example/vw:1.0"}, "[vw] podman image history -- docker.io/example/vw:1.0"},
		{[]string{"image", "pull", "vw", "docker.io/example/vw:1.0"}, "[vw] podman image pull -- docker.io/example/vw:1.0"},
		{[]string{"image", "tag", "vw", "docker.io/example/vw:1.0", "localhost/vw:stable"}, "[vw] podman image tag -- docker.io/example/vw:1.0 localhost/vw:stable"},
	} {
		startIdx := len(r.calls)
		if code, _, errOut := run(nil, tc.cmd...); code != 0 {
			t.Fatalf("%v failed: code=%d err=%q", tc.cmd, code, errOut)
		}
		joined := strings.Join(r.calls[startIdx:], "\n")
		if !strings.Contains(joined, tc.wantCall) {
			t.Fatalf("%v: expected call %q in:\n%s", tc.cmd, tc.wantCall, joined)
		}
	}
	tarFile := filepath.Join(t.TempDir(), "img.tar")
	if code, _, errOut := run(nil, "image", "save", "vw", "docker.io/example/vw:1.0", tarFile); code != 0 {
		t.Fatalf("image save failed: code=%d err=%q", code, errOut)
	}
	if code, _, errOut := run(nil, "image", "load", "vw", tarFile); code != 0 {
		t.Fatalf("image load failed: code=%d err=%q", code, errOut)
	}

	// Volume commands.
	if code, out, errOut := run(nil, "volume", "ls"); code != 0 || !strings.Contains(out, "vw-data") {
		t.Fatalf("volume ls failed: code=%d out=%q err=%q", code, out, errOut)
	}
	if code, _, errOut := run(nil, "volume", "inspect", "vw", "vw-data"); code != 0 {
		t.Fatalf("volume inspect failed: code=%d err=%q", code, errOut)
	}
	if code, _, errOut := run(nil, "volume", "create", "vw", "vw-new"); code != 0 {
		t.Fatalf("volume create failed: code=%d err=%q", code, errOut)
	}
	if code, _, errOut := run(nil, "volume", "rm", "-f", "vw", "vw-new"); code != 0 {
		t.Fatalf("volume rm failed: code=%d err=%q", code, errOut)
	}
	if code, out, errOut := run(nil, "volume", "prune", "-f"); code != 0 || !strings.Contains(out, "PRUNED") {
		t.Fatalf("volume prune failed: code=%d out=%q err=%q", code, out, errOut)
	}

	// Secret list --all and secret rm.
	if code, out, errOut := run(nil, "secret", "list", "--all", "vw"); code != 0 || !strings.Contains(out, "DECLARED") || !strings.Contains(out, "orphan_sec") {
		t.Fatalf("secret list --all failed: code=%d out=%q err=%q", code, out, errOut)
	}
	if code, _, errOut := run(nil, "secret", "rm", "vw", "orphan_sec"); code != 0 {
		t.Fatalf("secret rm failed: code=%d err=%q", code, errOut)
	}

	// Network commands.
	if code, out, errOut := run(nil, "network", "ls"); code != 0 || !strings.Contains(out, "vw-net") {
		t.Fatalf("network ls failed: code=%d out=%q err=%q", code, out, errOut)
	}
	if code, _, errOut := run(nil, "network", "inspect", "vw", "vw-net"); code != 0 {
		t.Fatalf("network inspect failed: code=%d err=%q", code, errOut)
	}
	if code, out, errOut := run(nil, "network", "prune", "-f"); code != 0 || !strings.Contains(out, "PRUNED") {
		t.Fatalf("network prune failed: code=%d out=%q err=%q", code, out, errOut)
	}

	// Pod commands.
	if code, out, errOut := run(nil, "pod", "ps"); code != 0 || !strings.Contains(out, "vw-pod") {
		t.Fatalf("pod ps failed: code=%d out=%q err=%q", code, out, errOut)
	}
	if code, _, errOut := run(nil, "pod", "inspect", "vw", "vw-pod"); code != 0 {
		t.Fatalf("pod inspect failed: code=%d err=%q", code, errOut)
	}
	if code, out, errOut := run(nil, "pod", "stats", "--no-stream"); code != 0 || !strings.Contains(out, "vw-pod") {
		t.Fatalf("pod stats --no-stream failed: code=%d out=%q err=%q", code, out, errOut)
	}
	if code, out, errOut := run(nil, "pod", "stats", "vw"); code != 0 || !strings.Contains(out, "streamed-pod-stats") {
		t.Fatalf("pod stats stream failed: code=%d out=%q err=%q", code, out, errOut)
	}
	if code, _, errOut := run(nil, "pod", "top", "vw", "vw-pod"); code != 0 {
		t.Fatalf("pod top failed: code=%d err=%q", code, errOut)
	}

	// Container top-level and subcommands.
	for _, tc := range []struct {
		cmd      []string
		wantCall string
	}{
		{[]string{"inspect", "vw", "vw"}, "[vw] podman container inspect -- vw"},
		{[]string{"stats", "--no-stream"}, "[vw] podman stats --no-stream --format json"},
		{[]string{"stats", "vw"}, "[vw] podman stats"},
		{[]string{"top", "vw", "vw"}, "[vw] podman top -- vw"},
		{[]string{"port", "vw"}, "[vw] podman port --all"},
		{[]string{"port", "vw", "vw"}, "[vw] podman port -- vw"},
		{[]string{"cp", "vw", "vw:/etc/hosts", "-"}, "[vw] podman cp -- vw:/etc/hosts -"},
		{[]string{"healthcheck", "run", "vw", "vw"}, "[vw] podman healthcheck run -- vw"},
		{[]string{"container", "diff", "vw", "vw"}, "[vw] podman container diff -- vw"},
		{[]string{"container", "start", "vw", "vw"}, "[vw] podman container start -- vw"},
		{[]string{"container", "stop", "vw", "vw"}, "[vw] podman container stop -- vw"},
		{[]string{"container", "restart", "vw", "vw"}, "[vw] podman container restart -- vw"},
		{[]string{"container", "kill", "-s", "SIGTERM", "vw", "vw"}, "[vw] podman container kill --signal SIGTERM -- vw"},
		{[]string{"container", "pause", "vw", "vw"}, "[vw] podman container pause -- vw"},
		{[]string{"container", "unpause", "vw", "vw"}, "[vw] podman container unpause -- vw"},
	} {
		startIdx := len(r.calls)
		if code, _, errOut := run(nil, tc.cmd...); code != 0 {
			t.Fatalf("%v failed: code=%d err=%q", tc.cmd, code, errOut)
		}
		joined := strings.Join(r.calls[startIdx:], "\n")
		if !strings.Contains(joined, tc.wantCall) {
			t.Fatalf("%v: expected call %q in:\n%s", tc.cmd, tc.wantCall, joined)
		}
	}

	// Unknown subcommands and missing args fail closed.
	for _, bad := range [][]string{
		{"system"},
		{"system", "bogus"},
		{"volume"},
		{"volume", "bogus"},
		{"network"},
		{"network", "bogus"},
		{"pod"},
		{"pod", "bogus"},
		{"container"},
		{"container", "bogus"},
		{"healthcheck"},
		{"healthcheck", "bogus"},
	} {
		if code, _, _ := run(nil, bad...); code == 0 {
			t.Fatalf("expected non-zero exit for %v", bad)
		}
	}
}
