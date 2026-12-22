package reconcile

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/podctl/podctl/internal/config"
	"github.com/podctl/podctl/internal/state"
	"github.com/podctl/podctl/internal/sysuser"
)

func TestRenderUdevRules(t *testing.T) {
	cases := []struct {
		name       string
		owner      string
		devices    []config.UdevDeviceSpec
		hostVars   map[string]string
		wantSubstr []string
		wantSubs   []string
		wantErr    string
	}{
		{
			name:  "symlink under /dev/serial/by-id",
			owner: "iot",
			devices: []config.UdevDeviceSpec{
				{Subsystem: "tty", DeviceVar: "zigbee_device", Mode: "0660"},
			},
			hostVars: map[string]string{
				"zigbee_device": "/dev/serial/by-id/usb-SONOFF_Dongle-if00-port0",
			},
			wantSubstr: []string{
				`ACTION!="remove", SUBSYSTEM=="tty", SYMLINK=="serial/by-id/usb-SONOFF_Dongle-if00-port0", OWNER="iot", MODE="0660"`,
			},
			wantSubs: []string{"tty"},
		},
		{
			name:  "direct device node under /dev",
			owner: "iot",
			devices: []config.UdevDeviceSpec{
				{Subsystem: "tty", DeviceVar: "zigbee_device", Mode: "0600"},
			},
			hostVars: map[string]string{
				"zigbee_device": "/dev/ttyUSB0",
			},
			wantSubstr: []string{
				`ACTION!="remove", SUBSYSTEM=="tty", KERNEL=="ttyUSB0", OWNER="iot", MODE="0600"`,
			},
			wantSubs: []string{"tty"},
		},
		{
			name:  "rejects path outside /dev",
			owner: "iot",
			devices: []config.UdevDeviceSpec{
				{Subsystem: "tty", DeviceVar: "zigbee_device", Mode: "0660"},
			},
			hostVars: map[string]string{
				"zigbee_device": "/etc/passwd",
			},
			wantErr: "invalid device path",
		},
		{
			name:  "rejects traversal escaping /dev",
			owner: "iot",
			devices: []config.UdevDeviceSpec{
				{Subsystem: "tty", DeviceVar: "zigbee_device", Mode: "0660"},
			},
			hostVars: map[string]string{
				"zigbee_device": "/dev/../etc/passwd",
			},
			wantErr: "must stay under /dev/",
		},
		{
			name:  "rejects quote injection in device path",
			owner: "iot",
			devices: []config.UdevDeviceSpec{
				{Subsystem: "tty", DeviceVar: "zigbee_device", Mode: "0660"},
			},
			hostVars: map[string]string{
				"zigbee_device": `/dev/ttyUSB0",RUN+="/bin/sh`,
			},
			wantErr: "invalid device path",
		},
		{
			name:  "rejects missing host_var",
			owner: "iot",
			devices: []config.UdevDeviceSpec{
				{Subsystem: "tty", DeviceVar: "zigbee_device", Mode: "0660"},
			},
			hostVars: map[string]string{},
			wantErr:  "is empty",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, subs, err := renderUdevRules("iot", tc.owner, tc.devices, tc.hostVars)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("renderUdevRules error = %v, want substring %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("renderUdevRules unexpected error: %v", err)
			}
			text := string(got)
			for _, want := range tc.wantSubstr {
				if !strings.Contains(text, want) {
					t.Fatalf("rendered rules missing %q:\n%s", want, text)
				}
			}
			if len(subs) != len(tc.wantSubs) || subs[0] != tc.wantSubs[0] {
				t.Fatalf("subsystems = %v, want %v", subs, tc.wantSubs)
			}
		})
	}
}

func TestApplyAndRemoveUdevRules(t *testing.T) {
	tmp := t.TempDir()
	stackDir := filepath.Join(tmp, "stacks", "iot")
	if err := os.MkdirAll(stackDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stackDir, "iot.container"), []byte("[Container]\nImage=app:1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	stackToml := `
name = "iot"
user = "iot"
primary_unit = "iot.service"
units = ["iot.container"]

[[host_vars]]
name = "zigbee_device"
prompt = "Zigbee device"

[[udev_devices]]
subsystem = "tty"
device_var = "zigbee_device"
mode = "0660"

[update]
mode = "none"
`
	if err := os.WriteFile(filepath.Join(stackDir, "stack.toml"), []byte(stackToml), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := config.LoadStack(stackDir)
	if err != nil {
		t.Fatalf("LoadStack: %v", err)
	}
	allStacks := map[string]*config.Stack{"iot": st}

	homesDir := filepath.Join(tmp, "homes")
	udevDir := filepath.Join(tmp, "udev", "rules.d")
	sysDir := filepath.Join(tmp, "systemd")
	nftDir := filepath.Join(tmp, "nft")
	stateDir := filepath.Join(tmp, "state")
	varsPath := filepath.Join(tmp, "vars.toml")

	runner := newMockReconcileRunner(homesDir)
	prov := &sysuser.Provisioner{
		Runner:     runner,
		SubUIDFile: filepath.Join(tmp, "subuid"),
		SubGIDFile: filepath.Join(tmp, "subgid"),
	}
	var out bytes.Buffer
	eng := &Engine{
		Runner:      runner,
		Provisioner: prov,
		StateStore:  state.NewStore(stateDir),
		Prompter: mapPrompter{values: map[string]string{
			"zigbee_device": "/dev/serial/by-id/usb-test-dongle-if00-port0",
		}},
		Out:        &out,
		SystemdDir: sysDir,
	}

	opts := Options{
		BinPath:      "/usr/local/bin/podctl",
		VarsPath:     varsPath,
		SystemdDir:   sysDir,
		NftablesDir:  nftDir,
		UdevRulesDir: udevDir,
	}

	// First apply writes udev rule and reloads/triggers/settles udev.
	if _, err := eng.Apply(context.Background(), allStacks, []string{"iot"}, opts); err != nil {
		t.Fatalf("first Apply failed: %v", err)
	}
	rulePath := filepath.Join(udevDir, "90-podctl-iot.rules")
	raw, err := os.ReadFile(rulePath)
	if err != nil {
		t.Fatalf("read udev rule: %v", err)
	}
	wantLine := `ACTION!="remove", SUBSYSTEM=="tty", SYMLINK=="serial/by-id/usb-test-dongle-if00-port0", OWNER="iot", MODE="0660"`
	if !strings.Contains(string(raw), wantLine) {
		t.Fatalf("unexpected udev rule content:\n%s", string(raw))
	}
	calls := strings.Join(runner.calls, "\n")
	for _, want := range []string{
		"[root] udevadm control --reload-rules",
		"[root] udevadm trigger --subsystem-match=tty",
		"[root] udevadm settle",
	} {
		if !strings.Contains(calls, want) {
			t.Fatalf("expected %q in calls:\n%s", want, calls)
		}
	}

	// Second apply is idempotent and does not re-trigger udev.
	runner.calls = nil
	if _, err := eng.Apply(context.Background(), allStacks, nil, opts); err != nil {
		t.Fatalf("second Apply failed: %v", err)
	}
	if strings.Contains(strings.Join(runner.calls, "\n"), "udevadm") {
		t.Fatalf("expected no udevadm calls on unchanged rerun, got:\n%s", strings.Join(runner.calls, "\n"))
	}

	// Remove deletes the rule file and reloads udev.
	runner.calls = nil
	if err := eng.Remove(context.Background(), allStacks, "iot", false); err != nil {
		t.Fatalf("Remove failed: %v", err)
	}
	if _, err := os.Stat(rulePath); !os.IsNotExist(err) {
		t.Fatalf("expected udev rule removed, stat err=%v", err)
	}
	if !strings.Contains(strings.Join(runner.calls, "\n"), "[root] udevadm control --reload-rules") {
		t.Fatalf("expected udevadm control --reload-rules on Remove, got:\n%s", strings.Join(runner.calls, "\n"))
	}
}
