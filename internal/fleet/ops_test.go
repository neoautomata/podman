package fleet

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/podctl/podctl/internal/config"
	"github.com/podctl/podctl/internal/execx"
)

func TestSystemDF(t *testing.T) {
	stacks := map[string]*config.Stack{
		"caddy": {Name: "caddy", User: "caddy", PrimaryUnit: "caddy.service"},
		"vw":    {Name: "vw", User: "vw", PrimaryUnit: "vw-pod.service"},
	}

	r := &mockFleetRunner{
		runUserFn: func(_ context.Context, user execx.TargetUser, _ execx.RunOptions, name string, args ...string) (execx.Result, error) {
			if name == "podman" && strings.Join(args, " ") == "system df --format json" {
				if user.Name == "caddy" {
					// Podman object format.
					return execx.Result{Stdout: `{
						"ImagesSize": 3000,
						"Images": [
							{"Size": 2000, "UniqueSize": 1500, "Containers": 1},
							{"Size": 1000, "UniqueSize": 800, "Containers": 0}
						],
						"Containers": [{"Size": 400, "RWSize": 100}],
						"Volumes": [{"Size": 5000, "ReclaimableSize": 1200}]
					}`}, nil
				}
				// Podman 5 summary array format with human-readable byte strings.
				return execx.Result{Stdout: `[
					{"Type": "Images", "Total": 3, "Size": "256.5MB", "Reclaimable": "128.5MB (50%)"},
					{"Type": "Containers", "Total": 2, "Size": "12.5kB", "Reclaimable": "0B (0%)"},
					{"Type": "Local Volumes", "Total": 1, "Size": "1.5GiB", "Reclaimable": "512MiB (33%)"}
				]`}, nil
			}
			return execx.Result{}, nil
		},
	}

	m := newTestManager(t, r)
	rows, err := m.SystemDF(context.Background(), stacks, nil)
	if err != nil {
		t.Fatalf("SystemDF failed: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("expected 2 rows, got %+v", rows)
	}
	if rows[0].Stack != "caddy" || rows[0].ImagesCount != 2 || rows[0].ImagesSize != 3000 || rows[0].ContainersCount != 1 || rows[0].VolumesSize != 5000 || rows[0].Reclaimable != 2000 {
		t.Fatalf("unexpected caddy df row: %+v", rows[0])
	}
	wantImages := int64(256500000)
	wantContainers := int64(12500)
	wantVolumes := int64(1610612736)
	wantReclaimable := int64(128500000) + int64(536870912)
	if rows[1].Stack != "vw" || rows[1].ImagesCount != 3 || rows[1].ImagesSize != wantImages || rows[1].ContainersCount != 2 || rows[1].ContainersSize != wantContainers || rows[1].VolumesCount != 1 || rows[1].VolumesSize != wantVolumes || rows[1].Reclaimable != wantReclaimable {
		t.Fatalf("unexpected vw df row: %+v", rows[1])
	}

	// Numeric summary array format must also remain supported.
	numRow, err := parseSystemDF("num", "num", `[{"Type":"Images","Total":1,"Size":9000,"Reclaimable":1000}]`)
	if err != nil || numRow.ImagesSize != 9000 || numRow.Reclaimable != 1000 {
		t.Fatalf("unexpected numeric df row: %+v err=%v", numRow, err)
	}

	// Invalid unit string must return an error.
	if _, err := parseSystemDF("bad", "bad", `[{"Type":"Images","Total":1,"Size":"10ZB","Reclaimable":"0B"}]`); err == nil {
		t.Fatal("expected error for unknown byte unit")
	}

	// Malformed JSON must return an error.
	rBad := &mockFleetRunner{
		runUserFn: func(_ context.Context, _ execx.TargetUser, _ execx.RunOptions, _ string, _ ...string) (execx.Result, error) {
			return execx.Result{Stdout: "{bad-json"}, nil
		},
	}
	if _, err := newTestManager(t, rBad).SystemDF(context.Background(), stacks, []string{"vw"}); err == nil {
		t.Fatal("expected error for malformed system df JSON")
	}
}

func TestSystemPruneInfoAndEvents(t *testing.T) {
	stacks := map[string]*config.Stack{
		"caddy": {Name: "caddy", User: "caddy", PrimaryUnit: "caddy.service"},
		"vw":    {Name: "vw", User: "vw", PrimaryUnit: "vw-pod.service"},
	}

	r := &mockFleetRunner{
		runUserFn: func(_ context.Context, user execx.TargetUser, opts execx.RunOptions, name string, args ...string) (execx.Result, error) {
			if name != "podman" || len(args) < 2 || args[0] != "system" {
				return execx.Result{}, nil
			}
			switch args[1] {
			case "prune":
				if user.Name == "caddy" {
					return execx.Result{ExitCode: 125}, errors.New("prune lock busy")
				}
				return execx.Result{Stdout: "Total reclaimed space: 12MB\n"}, nil
			case "info":
				return execx.Result{Stdout: `{"version":{"Version":"5.3.0"},"store":{"graphDriverName":"overlay"},"host":{"cgroupVersion":"v2","security":{"rootless":true}}}`}, nil
			case "events":
				if opts.Stdout != nil {
					if _, err := io.WriteString(opts.Stdout, `{"Type":"container","Status":"start"}`+"\n"); err != nil {
						return execx.Result{}, err
					}
				}
				return execx.Result{}, nil
			}
			return execx.Result{}, nil
		},
	}
	m := newTestManager(t, r)

	pruneRes, pruneErr := m.SystemPrune(context.Background(), stacks, nil, SystemPruneOptions{All: true, Volumes: true, Force: true})
	if pruneErr == nil || !strings.Contains(pruneErr.Error(), "prune lock busy") {
		t.Fatalf("expected partial prune error, got %v", pruneErr)
	}
	if len(pruneRes) != 2 || pruneRes[0].ErrorDetail == "" || !strings.Contains(pruneRes[1].Output, "12MB") {
		t.Fatalf("unexpected prune results: %+v", pruneRes)
	}
	joined := strings.Join(r.calls, "\n")
	if !strings.Contains(joined, "[vw] podman system prune --all --volumes --force") {
		t.Fatalf("expected --all --volumes --force in calls:\n%s", joined)
	}

	infoRows, err := m.SystemInfo(context.Background(), stacks, []string{"vw"})
	if err != nil {
		t.Fatalf("SystemInfo failed: %v", err)
	}
	if len(infoRows) != 1 || infoRows[0].Version != "5.3.0" || infoRows[0].GraphDriver != "overlay" || infoRows[0].CgroupVersion != "v2" || !infoRows[0].Rootless {
		t.Fatalf("unexpected SystemInfo: %+v", infoRows)
	}

	var out bytes.Buffer
	if err := m.SystemEvents(context.Background(), stacks["vw"], SystemEventsOptions{Since: "1h", Until: "now", JSONOut: true}, &out, io.Discard); err != nil {
		t.Fatalf("SystemEvents failed: %v", err)
	}
	if !strings.Contains(out.String(), `"Status":"start"`) {
		t.Fatalf("unexpected events stdout: %q", out.String())
	}
	if !strings.Contains(strings.Join(r.calls, "\n"), "[vw] podman system events --since 1h --until now --format json") {
		t.Fatalf("missing expected system events call:\n%s", strings.Join(r.calls, "\n"))
	}
}

func TestImageListOperationsSaveAndLoad(t *testing.T) {
	splitCases := []struct {
		ref      string
		wantRepo string
		wantTag  string
	}{
		{"docker.io/library/caddy:2.9", "docker.io/library/caddy", "2.9"},
		{"localhost:5000/app/srv:v1", "localhost:5000/app/srv", "v1"},
		{"localhost:5000/app/srv", "localhost:5000/app/srv", "<none>"},
		{"docker.io/org/app@sha256:abcd", "docker.io/org/app", "@sha256:abcd"},
		{"<none>:<none>", "<none>", "<none>"},
		{"", "<none>", "<none>"},
	}
	for _, tc := range splitCases {
		repo, tag := splitImageRef(tc.ref)
		if repo != tc.wantRepo || tag != tc.wantTag {
			t.Errorf("splitImageRef(%q) = (%q, %q), want (%q, %q)", tc.ref, repo, tag, tc.wantRepo, tc.wantTag)
		}
	}

	stacks := map[string]*config.Stack{
		"vw": {Name: "vw", User: "vw", PrimaryUnit: "vw-pod.service"},
	}

	var loadedBytes []byte
	r := &mockFleetRunner{
		runUserFn: func(_ context.Context, _ execx.TargetUser, opts execx.RunOptions, name string, args ...string) (execx.Result, error) {
			if name != "podman" || len(args) == 0 {
				return execx.Result{}, nil
			}
			if args[0] == "images" {
				return execx.Result{Stdout: `[
					{"Id":"sha256:1234567890abcdef1234","Names":["docker.io/vaultwarden/server:1.33.0"],"Size":104857600,"CreatedSince":"2 days ago"},
					{"Id":"sha256:fedcba98765432100000","Names":[],"Size":1024,"CreatedAt":"2026-01-01","Dangling":true}
				]`}, nil
			}
			if args[0] == "image" && len(args) >= 2 {
				switch args[1] {
				case "save":
					if opts.Stdout != nil {
						if _, err := opts.Stdout.Write([]byte("IMAGE-TAR-PAYLOAD")); err != nil {
							return execx.Result{}, err
						}
					}
				case "load":
					if opts.Stdin != nil {
						data, err := io.ReadAll(opts.Stdin)
						if err != nil {
							return execx.Result{ExitCode: 1}, err
						}
						loadedBytes = data
					}
					if opts.Stdout != nil {
						if _, err := io.WriteString(opts.Stdout, "Loaded image: localhost/test:1\n"); err != nil {
							return execx.Result{}, err
						}
					}
				case "inspect", "history", "pull", "rm":
					if opts.Stdout != nil {
						if _, err := io.WriteString(opts.Stdout, "ok\n"); err != nil {
							return execx.Result{}, err
						}
					}
				}
			}
			return execx.Result{}, nil
		},
	}
	m := newTestManager(t, r)

	rows, err := m.ImageList(context.Background(), stacks, nil)
	if err != nil {
		t.Fatalf("ImageList failed: %v", err)
	}
	if len(rows) != 2 || rows[0].Repository != "docker.io/vaultwarden/server" || rows[0].Tag != "1.33.0" || rows[0].ID != "1234567890ab" {
		t.Fatalf("unexpected image rows: %+v", rows)
	}
	if rows[1].Repository != "<none>" || !rows[1].Dangling {
		t.Fatalf("expected dangling image row, got %+v", rows[1])
	}

	var out bytes.Buffer
	if err := m.ImageInspect(context.Background(), stacks["vw"], []string{"localhost/app:1"}, &out, io.Discard); err != nil {
		t.Fatalf("ImageInspect failed: %v", err)
	}
	if err := m.ImageRemove(context.Background(), stacks["vw"], []string{"localhost/app:1"}, true, &out, io.Discard); err != nil {
		t.Fatalf("ImageRemove failed: %v", err)
	}
	if err := m.ImageHistory(context.Background(), stacks["vw"], "localhost/app:1", true, &out, io.Discard); err != nil {
		t.Fatalf("ImageHistory failed: %v", err)
	}
	if err := m.ImagePull(context.Background(), stacks["vw"], "docker.io/library/alpine:3.21", &out, io.Discard); err != nil {
		t.Fatalf("ImagePull failed: %v", err)
	}
	if err := m.ImageTag(context.Background(), stacks["vw"], "localhost/app:1", "localhost/app:stable"); err != nil {
		t.Fatalf("ImageTag failed: %v", err)
	}

	// Save writes atomically with 0600 mode and streams from stdout.
	// Load streams archive bytes over stdin.
	dir := t.TempDir()
	tarPath := filepath.Join(dir, "img.tar")
	if err := m.ImageSave(context.Background(), stacks["vw"], "localhost/app:1", tarPath); err != nil {
		t.Fatalf("ImageSave failed: %v", err)
	}
	data, err := os.ReadFile(tarPath)
	if err != nil || string(data) != "IMAGE-TAR-PAYLOAD" {
		t.Fatalf("unexpected saved image content: %q err=%v", data, err)
	}
	if info, statErr := os.Stat(tarPath); statErr != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 mode on saved archive, got %v err=%v", info.Mode().Perm(), statErr)
	}

	out.Reset()
	if err := m.ImageLoad(context.Background(), stacks["vw"], tarPath, &out, io.Discard); err != nil {
		t.Fatalf("ImageLoad failed: %v", err)
	}
	if string(loadedBytes) != "IMAGE-TAR-PAYLOAD" {
		t.Fatalf("expected streamed payload on ImageLoad stdin, got %q", loadedBytes)
	}

	// Validation checks.
	if err := m.ImageInspect(context.Background(), stacks["vw"], nil, &out, io.Discard); err == nil {
		t.Fatal("expected error for empty image inspect list")
	}
	if err := m.ImagePull(context.Background(), stacks["vw"], "-bad", &out, io.Discard); err == nil {
		t.Fatal("expected error for flag-like image ref")
	}
	sym := filepath.Join(dir, "sym.tar")
	if err := os.Symlink(tarPath, sym); err != nil {
		t.Fatal(err)
	}
	if err := m.ImageLoad(context.Background(), stacks["vw"], sym, &out, io.Discard); err == nil {
		t.Fatal("expected error for symlink input to ImageLoad")
	}
}

func TestVolumeNetworkPodAndSecretOperations(t *testing.T) {
	stacks := map[string]*config.Stack{
		"vw": {
			Name:        "vw",
			User:        "vw",
			PrimaryUnit: "vw-pod.service",
			Secrets:     []config.SecretSpec{{Name: "declared_present"}, {Name: "declared_missing"}},
		},
	}

	r := &mockFleetRunner{
		runUserFn: func(_ context.Context, _ execx.TargetUser, opts execx.RunOptions, name string, args ...string) (execx.Result, error) {
			if name != "podman" || len(args) < 2 {
				return execx.Result{}, nil
			}
			switch args[0] {
			case "volume":
				switch args[1] {
				case "ls":
					return execx.Result{Stdout: `[{"Name":"vw-data","Driver":"local","Mountpoint":"/home/vw/vols/vw-data"}]`}, nil
				case "prune":
					return execx.Result{Stdout: "unused-vol\n"}, nil
				}
			case "network":
				switch args[1] {
				case "ls":
					return execx.Result{Stdout: `[{"id":"1122334455667788","name":"vw-internal","driver":"bridge","internal":true,"subnets":[{"subnet":"10.89.0.0/24"}]}]`}, nil
				case "prune":
					return execx.Result{Stdout: "stale-net\n"}, nil
				}
			case "pod":
				switch args[1] {
				case "ps":
					return execx.Result{Stdout: `[{"Id":"aabbccddeeff0011","Name":"vw-pod","Status":"Running","InfraId":"9988776655443322","Containers":[{},{}]}]`}, nil
				case "stats":
					return execx.Result{Stdout: `[{"Pod":"aabbccddeeff0011","Name":"vw-pod","CPU":"1.5%","MemUsage":"64MiB / 4GiB","Mem":"1.5%","NetIO":"1kB / 2kB","BlockIO":"0B / 0B","PIDS":"12"}]`}, nil
				}
			case "secret":
				if args[1] == "ls" {
					return execx.Result{Stdout: `[{"Spec":{"Name":"declared_present"}},{"Spec":{"Name":"orphan_b"}},{"Spec":{"Name":"orphan_a"}}]`}, nil
				}
			}
			if opts.Stdout != nil {
				if _, err := io.WriteString(opts.Stdout, "ok\n"); err != nil {
					return execx.Result{}, err
				}
			}
			return execx.Result{}, nil
		},
	}
	m := newTestManager(t, r)

	// Volumes.
	vols, err := m.VolumeList(context.Background(), stacks, nil)
	if err != nil || len(vols) != 1 || vols[0].Name != "vw-data" {
		t.Fatalf("unexpected VolumeList: %+v err=%v", vols, err)
	}
	if err := m.VolumeInspect(context.Background(), stacks["vw"], []string{"vw-data"}, io.Discard, io.Discard); err != nil {
		t.Fatalf("VolumeInspect failed: %v", err)
	}
	if err := m.VolumeCreate(context.Background(), stacks["vw"], "vw-extra", io.Discard, io.Discard); err != nil {
		t.Fatalf("VolumeCreate failed: %v", err)
	}
	if err := m.VolumeRemove(context.Background(), stacks["vw"], []string{"vw-extra"}, true, io.Discard, io.Discard); err != nil {
		t.Fatalf("VolumeRemove failed: %v", err)
	}
	vPrune, err := m.VolumePrune(context.Background(), stacks, nil, true)
	if err != nil || len(vPrune) != 1 || len(vPrune[0].Removed) != 1 {
		t.Fatalf("unexpected VolumePrune: %+v err=%v", vPrune, err)
	}

	// Networks.
	nets, err := m.NetworkList(context.Background(), stacks, nil)
	if err != nil || len(nets) != 1 || !nets[0].Internal || len(nets[0].Subnets) != 1 || nets[0].ID != "112233445566" {
		t.Fatalf("unexpected NetworkList: %+v err=%v", nets, err)
	}
	if err := m.NetworkInspect(context.Background(), stacks["vw"], []string{"vw-internal"}, io.Discard, io.Discard); err != nil {
		t.Fatalf("NetworkInspect failed: %v", err)
	}
	nPrune, err := m.NetworkPrune(context.Background(), stacks, nil, true)
	if err != nil || len(nPrune) != 1 || len(nPrune[0].Removed) != 1 {
		t.Fatalf("unexpected NetworkPrune: %+v err=%v", nPrune, err)
	}
	if err := m.NetworkInspect(context.Background(), stacks["vw"], []string{"-bad"}, io.Discard, io.Discard); err == nil {
		t.Fatal("expected error for invalid network name")
	}

	// Pods.
	pods, err := m.PodPS(context.Background(), stacks, nil)
	if err != nil || len(pods) != 1 || pods[0].Containers != 2 || pods[0].ID != "aabbccddeeff" {
		t.Fatalf("unexpected PodPS: %+v err=%v", pods, err)
	}
	if err := m.PodInspect(context.Background(), stacks["vw"], []string{"vw-pod"}, io.Discard, io.Discard); err != nil {
		t.Fatalf("PodInspect failed: %v", err)
	}
	pStats, err := m.PodStats(context.Background(), stacks, nil)
	if err != nil || len(pStats) != 1 || pStats[0].CPUPerc != "1.5%" || pStats[0].PIDs != "12" {
		t.Fatalf("unexpected PodStats: %+v err=%v", pStats, err)
	}
	if err := m.PodStatsStream(context.Background(), stacks["vw"], io.Discard, io.Discard); err != nil {
		t.Fatalf("PodStatsStream failed: %v", err)
	}
	if err := m.PodTop(context.Background(), stacks["vw"], "vw-pod", []string{"-eo", "pid,comm"}, io.Discard, io.Discard); err != nil {
		t.Fatalf("PodTop failed: %v", err)
	}
	if err := m.PodTop(context.Background(), stacks["vw"], "-bad", nil, io.Discard, io.Discard); err == nil {
		t.Fatal("expected error for invalid pod name")
	}

	// Secrets: SecretListAll merges declared and undeclared secrets in deterministic order.
	secAll, err := m.SecretListAll(context.Background(), stacks["vw"])
	if err != nil || len(secAll) != 4 {
		t.Fatalf("unexpected SecretListAll: %+v err=%v", secAll, err)
	}
	if secAll[0].Name != "declared_present" || !secAll[0].Exists || secAll[0].Declared == nil || !*secAll[0].Declared {
		t.Fatalf("unexpected secAll[0]: %+v", secAll[0])
	}
	if secAll[1].Name != "declared_missing" || secAll[1].Exists || secAll[1].Declared == nil || !*secAll[1].Declared {
		t.Fatalf("unexpected secAll[1]: %+v", secAll[1])
	}
	if secAll[2].Name != "orphan_a" || !secAll[2].Exists || secAll[2].Declared == nil || *secAll[2].Declared {
		t.Fatalf("unexpected secAll[2]: %+v", secAll[2])
	}
	if secAll[3].Name != "orphan_b" || !secAll[3].Exists || secAll[3].Declared == nil || *secAll[3].Declared {
		t.Fatalf("unexpected secAll[3]: %+v", secAll[3])
	}

	if err := m.SecretRemove(context.Background(), stacks["vw"], []string{"orphan_a", "orphan_b"}); err != nil {
		t.Fatalf("SecretRemove failed: %v", err)
	}
	if err := m.SecretRemove(context.Background(), stacks["vw"], nil); err == nil {
		t.Fatal("expected error for empty SecretRemove list")
	}
	if err := m.SecretRemove(context.Background(), stacks["vw"], []string{"../bad"}); err == nil {
		t.Fatal("expected error for invalid secret name")
	}

	joinedCalls := strings.Join(r.calls, "\n")
	for _, want := range []string{
		"[vw] podman volume inspect -- vw-data",
		"[vw] podman volume create -- vw-extra",
		"[vw] podman volume rm --force -- vw-extra",
		"[vw] podman network inspect -- vw-internal",
		"[vw] podman pod inspect -- vw-pod",
		"[vw] podman pod stats",
		"[vw] podman pod top -- vw-pod -eo pid,comm",
		"[vw] podman secret rm -- orphan_a orphan_b",
	} {
		if !strings.Contains(joinedCalls, want) {
			t.Fatalf("missing expected call %q in:\n%s", want, joinedCalls)
		}
	}
}

func TestContainerOperations(t *testing.T) {
	stacks := map[string]*config.Stack{
		"vw": {Name: "vw", User: "vw", PrimaryUnit: "vw-pod.service"},
	}

	r := &mockFleetRunner{
		runUserFn: func(_ context.Context, _ execx.TargetUser, opts execx.RunOptions, name string, args ...string) (execx.Result, error) {
			if name == "podman" && len(args) >= 1 && args[0] == "stats" {
				return execx.Result{Stdout: `[{"id":"1111222233334444","name":"vw-vw","cpu_percent":"0.42%","mem_usage":"32MiB / 4GiB","mem_percent":"0.8%","net_io":"10kB / 20kB","block_io":"0B / 0B","pids":"8"}]`}, nil
			}
			if opts.Stdout != nil {
				if _, err := io.WriteString(opts.Stdout, "ok\n"); err != nil {
					return execx.Result{}, err
				}
			}
			return execx.Result{}, nil
		},
	}
	m := newTestManager(t, r)

	if err := m.ContainerInspect(context.Background(), stacks["vw"], []string{"vw-vw"}, io.Discard, io.Discard); err != nil {
		t.Fatalf("ContainerInspect failed: %v", err)
	}
	stats, err := m.ContainerStats(context.Background(), stacks, nil)
	if err != nil || len(stats) != 1 || stats[0].Name != "vw-vw" || stats[0].CPUPerc != "0.42%" {
		t.Fatalf("unexpected ContainerStats: %+v err=%v", stats, err)
	}
	if err := m.ContainerStatsStream(context.Background(), stacks["vw"], io.Discard, io.Discard); err != nil {
		t.Fatalf("ContainerStatsStream failed: %v", err)
	}
	if err := m.ContainerTop(context.Background(), stacks["vw"], "vw-vw", []string{"aux"}, io.Discard, io.Discard); err != nil {
		t.Fatalf("ContainerTop failed: %v", err)
	}
	if err := m.ContainerPort(context.Background(), stacks["vw"], "", io.Discard, io.Discard); err != nil {
		t.Fatalf("ContainerPort all failed: %v", err)
	}
	if err := m.ContainerPort(context.Background(), stacks["vw"], "vw-vw", io.Discard, io.Discard); err != nil {
		t.Fatalf("ContainerPort single failed: %v", err)
	}
	if err := m.ContainerDiff(context.Background(), stacks["vw"], "vw-vw", true, io.Discard, io.Discard); err != nil {
		t.Fatalf("ContainerDiff failed: %v", err)
	}
	if err := m.ContainerHealthcheckRun(context.Background(), stacks["vw"], "vw-vw", io.Discard, io.Discard); err != nil {
		t.Fatalf("ContainerHealthcheckRun failed: %v", err)
	}
	for _, action := range []string{"start", "stop", "restart", "pause", "unpause"} {
		if err := m.ContainerControl(context.Background(), stacks["vw"], action, []string{"vw-vw"}, ContainerControlOptions{}, io.Discard, io.Discard); err != nil {
			t.Fatalf("ContainerControl %s failed: %v", action, err)
		}
	}
	if err := m.ContainerControl(context.Background(), stacks["vw"], "kill", []string{"vw-vw"}, ContainerControlOptions{Signal: "SIGTERM"}, io.Discard, io.Discard); err != nil {
		t.Fatalf("ContainerControl kill failed: %v", err)
	}

	joined := strings.Join(r.calls, "\n")
	for _, want := range []string{
		"[vw] podman container inspect -- vw-vw",
		"[vw] podman top -- vw-vw aux",
		"[vw] podman port --all",
		"[vw] podman port -- vw-vw",
		"[vw] podman container diff --format json -- vw-vw",
		"[vw] podman healthcheck run -- vw-vw",
		"[vw] podman container kill --signal SIGTERM -- vw-vw",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing call %q in:\n%s", want, joined)
		}
	}

	// Validation checks.
	if err := m.ContainerControl(context.Background(), stacks["vw"], "bogus", []string{"vw-vw"}, ContainerControlOptions{}, io.Discard, io.Discard); err == nil {
		t.Fatal("expected error for unsupported container action")
	}
	if err := m.ContainerControl(context.Background(), stacks["vw"], "stop", []string{"vw-vw"}, ContainerControlOptions{Signal: "TERM"}, io.Discard, io.Discard); err == nil {
		t.Fatal("expected error for signal on non-kill action")
	}
	if err := m.ContainerControl(context.Background(), stacks["vw"], "kill", []string{"vw-vw"}, ContainerControlOptions{Signal: "-bad"}, io.Discard, io.Discard); err == nil {
		t.Fatal("expected error for invalid signal")
	}
}

func makeTestTar(t *testing.T, entries []struct {
	name     string
	typeflag byte
	body     string
	link     string
}) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		hdr := &tar.Header{
			Name:     e.name,
			Typeflag: e.typeflag,
			Mode:     0o644,
			Size:     int64(len(e.body)),
			Linkname: e.link,
		}
		if e.typeflag == tar.TypeDir {
			hdr.Mode = 0o755
			hdr.Size = 0
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if e.typeflag == tar.TypeReg {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestContainerCopyHostAndContainerDirections(t *testing.T) {
	st := &config.Stack{Name: "vw", User: "vw", PrimaryUnit: "vw-pod.service"}

	t.Run("host file to container streams tar on stdin", func(t *testing.T) {
		srcDir := t.TempDir()
		srcFile := filepath.Join(srcDir, "app.conf")
		if err := os.WriteFile(srcFile, []byte("port=8080\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		var gotTar []byte
		var gotArgs []string
		r := &mockFleetRunner{
			runUserFn: func(_ context.Context, _ execx.TargetUser, opts execx.RunOptions, _ string, args ...string) (execx.Result, error) {
				gotArgs = append([]string(nil), args...)
				if opts.Stdin != nil {
					var err error
					gotTar, err = io.ReadAll(opts.Stdin)
					if err != nil {
						return execx.Result{ExitCode: 1}, err
					}
				}
				return execx.Result{}, nil
			},
		}
		m := newTestManager(t, r)
		if err := m.ContainerCopy(context.Background(), st, srcFile, "vw-vw:/etc/app/custom.conf", nil, io.Discard, io.Discard); err != nil {
			t.Fatalf("ContainerCopy host->container failed: %v", err)
		}
		if strings.Join(gotArgs, " ") != "cp -- - vw-vw:/etc/app" {
			t.Fatalf("unexpected podman cp args: %v", gotArgs)
		}
		tr := tar.NewReader(bytes.NewReader(gotTar))
		hdr, err := tr.Next()
		if err != nil {
			t.Fatalf("read tar header: %v", err)
		}
		body, err := io.ReadAll(tr)
		if err != nil {
			t.Fatalf("read tar body: %v", err)
		}
		if hdr.Name != "custom.conf" || string(body) != "port=8080\n" {
			t.Fatalf("unexpected tar entry: name=%q body=%q", hdr.Name, body)
		}
	})

	t.Run("container single file to host writes atomically", func(t *testing.T) {
		tarData := makeTestTar(t, []struct {
			name     string
			typeflag byte
			body     string
			link     string
		}{{name: "hosts", typeflag: tar.TypeReg, body: "127.0.0.1 localhost\n"}})

		r := &mockFleetRunner{
			runUserFn: func(_ context.Context, _ execx.TargetUser, opts execx.RunOptions, _ string, _ ...string) (execx.Result, error) {
				if opts.Stdout != nil {
					if _, err := opts.Stdout.Write(tarData); err != nil {
						return execx.Result{}, err
					}
				}
				return execx.Result{}, nil
			},
		}
		m := newTestManager(t, r)
		dstFile := filepath.Join(t.TempDir(), "copied-hosts")
		if err := m.ContainerCopy(context.Background(), st, "vw-vw:/etc/hosts", dstFile, nil, io.Discard, io.Discard); err != nil {
			t.Fatalf("ContainerCopy container->host failed: %v", err)
		}
		got, err := os.ReadFile(dstFile)
		if err != nil || string(got) != "127.0.0.1 localhost\n" {
			t.Fatalf("unexpected extracted file: %q err=%v", got, err)
		}
	})

	t.Run("multi-entry archive to single file destination returns error", func(t *testing.T) {
		multiTar := makeTestTar(t, []struct {
			name     string
			typeflag byte
			body     string
			link     string
		}{
			{name: "first.txt", typeflag: tar.TypeReg, body: "one\n"},
			{name: "second.txt", typeflag: tar.TypeReg, body: "two\n"},
		})
		r := &mockFleetRunner{
			runUserFn: func(_ context.Context, _ execx.TargetUser, opts execx.RunOptions, _ string, _ ...string) (execx.Result, error) {
				if opts.Stdout != nil {
					if _, err := opts.Stdout.Write(multiTar); err != nil {
						return execx.Result{}, err
					}
				}
				return execx.Result{}, nil
			},
		}
		dstFile := filepath.Join(t.TempDir(), "single-target")
		err := newTestManager(t, r).ContainerCopy(context.Background(), st, "vw-vw:/data", dstFile, nil, io.Discard, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "multi-entry archive requires a directory destination") {
			t.Fatalf("expected multi-entry destination error, got %v", err)
		}
		if _, statErr := os.Lstat(dstFile); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected destination file to remain absent on error, statErr=%v", statErr)
		}
	})

	t.Run("container directory to host rejects path traversal and symlink escape", func(t *testing.T) {
		badTraversal := makeTestTar(t, []struct {
			name     string
			typeflag byte
			body     string
			link     string
		}{{name: "../evil", typeflag: tar.TypeReg, body: "nope"}})

		rBad := &mockFleetRunner{
			runUserFn: func(_ context.Context, _ execx.TargetUser, opts execx.RunOptions, _ string, _ ...string) (execx.Result, error) {
				if opts.Stdout != nil {
					if _, err := opts.Stdout.Write(badTraversal); err != nil {
						return execx.Result{}, err
					}
				}
				return execx.Result{}, nil
			},
		}
		dstDir := filepath.Join(t.TempDir(), "out")
		if err := newTestManager(t, rBad).ContainerCopy(context.Background(), st, "vw-vw:/data", dstDir+"/", nil, io.Discard, io.Discard); err == nil {
			t.Fatal("expected error for tar path traversal")
		}

		badSymlink := makeTestTar(t, []struct {
			name     string
			typeflag byte
			body     string
			link     string
		}{{name: "escape", typeflag: tar.TypeSymlink, link: "../../etc/passwd"}})
		rSym := &mockFleetRunner{
			runUserFn: func(_ context.Context, _ execx.TargetUser, opts execx.RunOptions, _ string, _ ...string) (execx.Result, error) {
				if opts.Stdout != nil {
					if _, err := opts.Stdout.Write(badSymlink); err != nil {
						return execx.Result{}, err
					}
				}
				return execx.Result{}, nil
			},
		}
		if err := newTestManager(t, rSym).ContainerCopy(context.Background(), st, "vw-vw:/data", dstDir+"/", nil, io.Discard, io.Discard); err == nil {
			t.Fatal("expected error for escaping symlink in tar")
		}

		// Two-step symlink parent escape: d1/d2 -> . followed by d1/d2/escape -> ../../etc/passwd.
		twoStepEscape := makeTestTar(t, []struct {
			name     string
			typeflag byte
			body     string
			link     string
		}{
			{name: "d1/d2", typeflag: tar.TypeSymlink, link: "."},
			{name: "d1/d2/escape", typeflag: tar.TypeSymlink, link: "../../etc/passwd"},
		})
		rTwoStep := &mockFleetRunner{
			runUserFn: func(_ context.Context, _ execx.TargetUser, opts execx.RunOptions, _ string, _ ...string) (execx.Result, error) {
				if opts.Stdout != nil {
					if _, err := opts.Stdout.Write(twoStepEscape); err != nil {
						return execx.Result{}, err
					}
				}
				return execx.Result{}, nil
			},
		}
		dstTwoStep := filepath.Join(t.TempDir(), "two-step")
		if err := newTestManager(t, rTwoStep).ContainerCopy(context.Background(), st, "vw-vw:/data", dstTwoStep+"/", nil, io.Discard, io.Discard); err == nil {
			t.Fatal("expected error for two-step symlink parent escape in tar")
		}

		// Symlink chain escape: sub/link1 -> .. followed by sub/link2 -> link1/../etc/passwd.
		chainEscape := makeTestTar(t, []struct {
			name     string
			typeflag byte
			body     string
			link     string
		}{
			{name: "sub/link1", typeflag: tar.TypeSymlink, link: ".."},
			{name: "sub/link2", typeflag: tar.TypeSymlink, link: "link1/../etc/passwd"},
		})
		rChain := &mockFleetRunner{
			runUserFn: func(_ context.Context, _ execx.TargetUser, opts execx.RunOptions, _ string, _ ...string) (execx.Result, error) {
				if opts.Stdout != nil {
					if _, err := opts.Stdout.Write(chainEscape); err != nil {
						return execx.Result{}, err
					}
				}
				return execx.Result{}, nil
			},
		}
		dstChain := filepath.Join(t.TempDir(), "chain")
		if err := newTestManager(t, rChain).ContainerCopy(context.Background(), st, "vw-vw:/data", dstChain+"/", nil, io.Discard, io.Discard); err == nil {
			t.Fatal("expected error for symlink chain escape in tar")
		}

		// Reverse-order symlink chain escape: create escape before pivot so second pass catches it.
		reverseChainEscape := makeTestTar(t, []struct {
			name     string
			typeflag byte
			body     string
			link     string
		}{
			{name: "a/b/c/d/escape", typeflag: tar.TypeSymlink, link: "pivot/../../../etc/passwd"},
			{name: "a/b/c/d/pivot", typeflag: tar.TypeSymlink, link: "../../.."},
		})
		rReverseChain := &mockFleetRunner{
			runUserFn: func(_ context.Context, _ execx.TargetUser, opts execx.RunOptions, _ string, _ ...string) (execx.Result, error) {
				if opts.Stdout != nil {
					if _, err := opts.Stdout.Write(reverseChainEscape); err != nil {
						return execx.Result{}, err
					}
				}
				return execx.Result{}, nil
			},
		}
		dstReverseChain := filepath.Join(t.TempDir(), "reverse-chain")
		if err := newTestManager(t, rReverseChain).ContainerCopy(context.Background(), st, "vw-vw:/data", dstReverseChain+"/", nil, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "escapes destination") {
			t.Fatalf("expected reverse-order symlink escape error, got %v", err)
		}
		if _, statErr := os.Lstat(filepath.Join(dstReverseChain, "a", "b", "c", "d", "escape")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected escaping symlink to be removed, statErr=%v", statErr)
		}
		if _, statErr := os.Lstat(filepath.Join(dstReverseChain, "a", "b", "c", "d", "pivot")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected pivot symlink to be removed, statErr=%v", statErr)
		}

		// Symlink loop created in two entries must fail post-extraction validation and remove both links.
		symlinkLoop := makeTestTar(t, []struct {
			name     string
			typeflag byte
			body     string
			link     string
		}{
			{name: "loop-a", typeflag: tar.TypeSymlink, link: "loop-b"},
			{name: "loop-b", typeflag: tar.TypeSymlink, link: "loop-a"},
		})
		rLoop := &mockFleetRunner{
			runUserFn: func(_ context.Context, _ execx.TargetUser, opts execx.RunOptions, _ string, _ ...string) (execx.Result, error) {
				if opts.Stdout != nil {
					if _, err := opts.Stdout.Write(symlinkLoop); err != nil {
						return execx.Result{}, err
					}
				}
				return execx.Result{}, nil
			},
		}
		dstLoop := filepath.Join(t.TempDir(), "symlink-loop")
		if err := newTestManager(t, rLoop).ContainerCopy(context.Background(), st, "vw-vw:/data", dstLoop+"/", nil, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "too many levels of symbolic links") {
			t.Fatalf("expected symlink loop error, got %v", err)
		}
		if _, statErr := os.Lstat(filepath.Join(dstLoop, "loop-a")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected loop-a symlink to be removed, statErr=%v", statErr)
		}
		if _, statErr := os.Lstat(filepath.Join(dstLoop, "loop-b")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected loop-b symlink to be removed, statErr=%v", statErr)
		}

		// Directory entry traversing an existing symlink ancestor must fail.
		dirThroughSym := makeTestTar(t, []struct {
			name     string
			typeflag byte
			body     string
			link     string
		}{
			{name: "d1/d2", typeflag: tar.TypeSymlink, link: "."},
			{name: "d1/d2/sub", typeflag: tar.TypeDir},
		})
		rDirSym := &mockFleetRunner{
			runUserFn: func(_ context.Context, _ execx.TargetUser, opts execx.RunOptions, _ string, _ ...string) (execx.Result, error) {
				if opts.Stdout != nil {
					if _, err := opts.Stdout.Write(dirThroughSym); err != nil {
						return execx.Result{}, err
					}
				}
				return execx.Result{}, nil
			},
		}
		dstDirSym := filepath.Join(t.TempDir(), "dir-sym")
		if err := newTestManager(t, rDirSym).ContainerCopy(context.Background(), st, "vw-vw:/data", dstDirSym+"/", nil, io.Discard, io.Discard); err == nil {
			t.Fatal("expected error for directory entry through symlink ancestor")
		}
	})

	t.Run("rejects invalid endpoints, symlink escape, and FIFO in host source dir", func(t *testing.T) {
		m := newTestManager(t, &mockFleetRunner{})
		if err := m.ContainerCopy(context.Background(), st, "/tmp/a", "/tmp/b", nil, io.Discard, io.Discard); err == nil {
			t.Fatal("expected error for host-to-host copy")
		}
		if err := m.ContainerCopy(context.Background(), st, "c1:/a", "c2:/b", nil, io.Discard, io.Discard); err == nil {
			t.Fatal("expected error for container-to-container copy")
		}

		dir := t.TempDir()
		if err := os.Symlink("/etc/passwd", filepath.Join(dir, "badlink")); err != nil {
			t.Fatal(err)
		}
		if err := m.ContainerCopy(context.Background(), st, dir, "vw-vw:/tmp", nil, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "escapes") {
			t.Fatalf("expected symlink escape error, got %v", err)
		}

		fifoDir := t.TempDir()
		fifoPath := filepath.Join(fifoDir, "named.pipe")
		if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
			t.Fatalf("mkfifo failed: %v", err)
		}
		if err := m.ContainerCopy(context.Background(), st, fifoDir, "vw-vw:/tmp", nil, io.Discard, io.Discard); err == nil {
			t.Fatal("expected error for FIFO inside host source directory")
		}
		var tarBuf bytes.Buffer
		tw := tar.NewWriter(&tarBuf)
		if err := writeTarFileEntry(tw, fifoPath, "named.pipe"); err == nil {
			t.Fatal("expected writeTarFileEntry to reject FIFO without blocking")
		}
		if err := tw.Close(); err != nil {
			t.Fatalf("close tar writer: %v", err)
		}
	})

	t.Run("dash streams raw tar directly without touching host filesystem", func(t *testing.T) {
		var out bytes.Buffer
		r := &mockFleetRunner{
			runUserFn: func(_ context.Context, _ execx.TargetUser, opts execx.RunOptions, _ string, args ...string) (execx.Result, error) {
				if opts.Stdout != nil {
					if _, err := opts.Stdout.Write([]byte("RAW-TAR")); err != nil {
						return execx.Result{}, err
					}
				}
				if opts.Stdin != nil {
					if _, err := io.ReadAll(opts.Stdin); err != nil {
						return execx.Result{}, err
					}
				}
				return execx.Result{}, nil
			},
		}
		m := newTestManager(t, r)
		if err := m.ContainerCopy(context.Background(), st, "vw-vw:/etc/hosts", "-", nil, &out, io.Discard); err != nil {
			t.Fatalf("cp to stdout failed: %v", err)
		}
		if out.String() != "RAW-TAR" {
			t.Fatalf("unexpected raw tar output: %q", out.String())
		}
		if err := m.ContainerCopy(context.Background(), st, "-", "vw-vw:/tmp", strings.NewReader("IN-TAR"), io.Discard, io.Discard); err != nil {
			t.Fatalf("cp from stdin failed: %v", err)
		}
	})

	// Sanity check JSON serialization of empty slices for new cross-stack list methods.
	rEmpty := &mockFleetRunner{}
	mEmpty := newTestManager(t, rEmpty)
	emptyStacks := map[string]*config.Stack{"missing": {Name: "missing", User: "missinguser"}}
	imgs, err := mEmpty.ImageList(context.Background(), emptyStacks, nil)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(imgs)
	if err != nil {
		t.Fatalf("marshal empty ImageList: %v", err)
	}
	if string(b) != "[]" {
		t.Fatalf("expected [] for empty ImageList, got %s", b)
	}
}

func TestWriteAtomicFileFromReader(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "target.txt")

	if err := writeAtomicFileFromReader(dst, strings.NewReader("first-version"), 0o600, nil); err != nil {
		t.Fatalf("initial writeAtomicFileFromReader failed: %v", err)
	}
	data, err := os.ReadFile(dst)
	if err != nil || string(data) != "first-version" {
		t.Fatalf("read written file: data=%q err=%v", string(data), err)
	}
	info, err := os.Stat(dst)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 mode, got %v err=%v", info.Mode().Perm(), err)
	}

	hookErr := errors.New("abort rename")
	if err := writeAtomicFileFromReader(dst, strings.NewReader("second-version"), 0o640, func() error {
		return hookErr
	}); !errors.Is(err, hookErr) {
		t.Fatalf("expected hookErr, got %v", err)
	}
	data, err = os.ReadFile(dst)
	if err != nil || string(data) != "first-version" {
		t.Fatalf("expected original content preserved after beforeRename error, got %q err=%v", string(data), err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "target.txt" {
		t.Fatalf("expected no leftover temp files, got %v", entries)
	}
}
