package cli

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestCompletionBashCommand(t *testing.T) {
	var stdout, stderr bytes.Buffer
	app := &App{Stdout: &stdout, Stderr: &stderr}

	code := app.Run(context.Background(), []string{"completion", "bash"})
	if code != 0 {
		t.Fatalf("completion bash failed (code=%d): %s", code, stderr.String())
	}
	script := stdout.String()
	for _, want := range []string{
		"_podctl_completions()",
		"_podctl_complete_dynamic()",
		"complete -F _podctl_completions podctl",
		"update:--pull-timeout|update:--build-timeout",
		"--min-age-days --pull-timeout --build-timeout --force --help",
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("completion script missing %q", want)
		}
	}

	// Execute the bash completion function to verify update flags and multi-stack control completion.
	bashBin, lookErr := exec.LookPath("bash")
	if lookErr == nil {
		scriptPath := filepath.Join(t.TempDir(), "podctl.bash")
		writeTestFile(t, scriptPath, script)
		bashCases := []struct {
			name   string
			invoke string
			want   string
		}{
			{
				name:   "update flag completion includes pull and build timeouts",
				invoke: `COMP_WORDS=(podctl update run --); COMP_CWORD=3; _podctl_completions; printf '%s\n' "${COMPREPLY[@]}"`,
				want:   "--pull-timeout",
			},
			{
				name:   "update after --pull-timeout value completes stack names",
				invoke: `COMP_WORDS=(podctl update run --pull-timeout 5m ""); COMP_CWORD=5; _podctl_completions; printf '%s\n' "${COMPREPLY[@]}"`,
				want:   "vw",
			},
			{
				name:   "update value position after --build-timeout returns empty",
				invoke: `COMP_WORDS=(podctl update run --build-timeout ""); COMP_CWORD=4; _podctl_completions; printf '%s\n' "${COMPREPLY[@]}"`,
				want:   "",
			},
			{
				name:   "restart completes second stack argument",
				invoke: `COMP_WORDS=(podctl restart gw ""); COMP_CWORD=3; _podctl_completions; printf '%s\n' "${COMPREPLY[@]}"`,
				want:   "vw",
			},
			{
				name:   "exec flag completion includes -u and --user",
				invoke: `COMP_WORDS=(podctl exec -); COMP_CWORD=2; _podctl_completions; printf '%s\n' "${COMPREPLY[@]}"`,
				want:   "--user",
			},
			{
				name:   "exec after -u value completes stack names",
				invoke: `COMP_WORDS=(podctl exec -u 1883 ""); COMP_CWORD=4; _podctl_completions; printf '%s\n' "${COMPREPLY[@]}"`,
				want:   "vw",
			},
			{
				name:   "secret completes inspect subcommand",
				invoke: `COMP_WORDS=(podctl secret ""); COMP_CWORD=2; _podctl_completions; printf '%s\n' "${COMPREPLY[@]}"`,
				want:   "inspect",
			},
			{
				name:   "secret inspect flag completion includes --showsecret",
				invoke: `COMP_WORDS=(podctl secret inspect --); COMP_CWORD=3; _podctl_completions; printf '%s\n' "${COMPREPLY[@]}"`,
				want:   "--showsecret",
			},
			{
				name:   "image completes prune subcommand",
				invoke: `COMP_WORDS=(podctl image ""); COMP_CWORD=2; _podctl_completions; printf '%s\n' "${COMPREPLY[@]}"`,
				want:   "prune",
			},
			{
				name:   "image prune flag completion includes --all and --force",
				invoke: `COMP_WORDS=(podctl image prune --); COMP_CWORD=3; _podctl_completions; printf '%s\n' "${COMPREPLY[@]}"`,
				want:   "--all",
			},
			{
				name:   "image prune after flags completes stack names",
				invoke: `COMP_WORDS=(podctl image prune -a -f ""); COMP_CWORD=5; _podctl_completions; printf '%s\n' "${COMPREPLY[@]}"`,
				want:   "vw",
			},
			{
				name:   "system completes df and prune subcommands",
				invoke: `COMP_WORDS=(podctl system ""); COMP_CWORD=2; _podctl_completions; printf '%s\n' "${COMPREPLY[@]}"`,
				want:   "prune",
			},
			{
				name:   "system prune flag completion includes --volumes",
				invoke: `COMP_WORDS=(podctl system prune --); COMP_CWORD=3; _podctl_completions; printf '%s\n' "${COMPREPLY[@]}"`,
				want:   "--volumes",
			},
			{
				name:   "secret list flag completion includes --all",
				invoke: `COMP_WORDS=(podctl secret list --); COMP_CWORD=3; _podctl_completions; printf '%s\n' "${COMPREPLY[@]}"`,
				want:   "--all",
			},
			{
				name:   "network completes ls inspect prune",
				invoke: `COMP_WORDS=(podctl network ""); COMP_CWORD=2; _podctl_completions; printf '%s\n' "${COMPREPLY[@]}"`,
				want:   "inspect",
			},
			{
				name:   "pod completes ps stats top",
				invoke: `COMP_WORDS=(podctl pod ""); COMP_CWORD=2; _podctl_completions; printf '%s\n' "${COMPREPLY[@]}"`,
				want:   "stats",
			},
			{
				name:   "container completes kill and diff",
				invoke: `COMP_WORDS=(podctl container ""); COMP_CWORD=2; _podctl_completions; printf '%s\n' "${COMPREPLY[@]}"`,
				want:   "diff",
			},
			{
				name:   "healthcheck completes run",
				invoke: `COMP_WORDS=(podctl healthcheck ""); COMP_CWORD=2; _podctl_completions; printf '%s\n' "${COMPREPLY[@]}"`,
				want:   "run",
			},
			{
				name:   "logs completes service unit stem instead of ContainerName",
				invoke: `COMP_WORDS=(podctl logs vw ""); COMP_CWORD=3; _podctl_completions; printf '%s\n' "${COMPREPLY[@]}"`,
				want:   "vw-ts-unit",
			},
			{
				name:   "exec completes ContainerName instead of unit stem",
				invoke: `COMP_WORDS=(podctl exec vw ""); COMP_CWORD=3; _podctl_completions; printf '%s\n' "${COMPREPLY[@]}"`,
				want:   "vw-ts-custom",
			},
			{
				name:   "secret rm completes first secret name",
				invoke: `COMP_WORDS=(podctl secret rm vw ""); COMP_CWORD=4; _podctl_completions; printf '%s\n' "${COMPREPLY[@]}"`,
				want:   "vw_admin_token",
			},
			{
				name:   "secret rm completes additional secret names",
				invoke: `COMP_WORDS=(podctl secret rm vw vw_admin_token ""); COMP_CWORD=5; _podctl_completions; printf '%s\n' "${COMPREPLY[@]}"`,
				want:   "vw_ts_authkey",
			},
			{
				name:   "secret set completes first secret name",
				invoke: `COMP_WORDS=(podctl secret set vw ""); COMP_CWORD=4; _podctl_completions; printf '%s\n' "${COMPREPLY[@]}"`,
				want:   "vw_admin_token",
			},
			{
				name:   "secret set returns empty after first secret name",
				invoke: `COMP_WORDS=(podctl secret set vw vw_admin_token ""); COMP_CWORD=5; _podctl_completions; printf '%s\n' "${COMPREPLY[@]}"`,
				want:   "",
			},
			{
				name:   "secret inspect completes first secret name",
				invoke: `COMP_WORDS=(podctl secret inspect vw ""); COMP_CWORD=4; _podctl_completions; printf '%s\n' "${COMPREPLY[@]}"`,
				want:   "vw_admin_token",
			},
			{
				name:   "secret inspect returns empty after first secret name",
				invoke: `COMP_WORDS=(podctl secret inspect vw vw_admin_token ""); COMP_CWORD=5; _podctl_completions; printf '%s\n' "${COMPREPLY[@]}"`,
				want:   "",
			},
			{
				name:   "volume inspect completes multiple volume names",
				invoke: `COMP_WORDS=(podctl volume inspect vw vw_data ""); COMP_CWORD=5; _podctl_completions; printf '%s\n' "${COMPREPLY[@]}"`,
				want:   "vw_cache",
			},
			{
				name:   "volume rm completes multiple volume names",
				invoke: `COMP_WORDS=(podctl volume rm vw vw_data ""); COMP_CWORD=5; _podctl_completions; printf '%s\n' "${COMPREPLY[@]}"`,
				want:   "vw_cache",
			},
			{
				name:   "inspect completes multiple container names",
				invoke: `COMP_WORDS=(podctl inspect vw vw-ts-custom ""); COMP_CWORD=4; _podctl_completions; printf '%s\n' "${COMPREPLY[@]}"`,
				want:   "vw-ts-custom",
			},
			{
				name:   "top completes container name at first positional after stack",
				invoke: `COMP_WORDS=(podctl top vw ""); COMP_CWORD=3; _podctl_completions; printf '%s\n' "${COMPREPLY[@]}"`,
				want:   "vw-ts-custom",
			},
			{
				name:   "top returns empty after container name",
				invoke: `COMP_WORDS=(podctl top vw vw-ts-custom ""); COMP_CWORD=4; _podctl_completions; printf '%s\n' "${COMPREPLY[@]}"`,
				want:   "",
			},
			{
				name:   "port completes container name at first positional after stack",
				invoke: `COMP_WORDS=(podctl port vw ""); COMP_CWORD=3; _podctl_completions; printf '%s\n' "${COMPREPLY[@]}"`,
				want:   "vw-ts-custom",
			},
			{
				name:   "port returns empty after container name",
				invoke: `COMP_WORDS=(podctl port vw vw-ts-custom ""); COMP_CWORD=4; _podctl_completions; printf '%s\n' "${COMPREPLY[@]}"`,
				want:   "",
			},
			{
				name:   "container top returns empty after container name",
				invoke: `COMP_WORDS=(podctl container top vw vw-ts-custom ""); COMP_CWORD=5; _podctl_completions; printf '%s\n' "${COMPREPLY[@]}"`,
				want:   "",
			},
			{
				name:   "container port returns empty after container name",
				invoke: `COMP_WORDS=(podctl container port vw vw-ts-custom ""); COMP_CWORD=5; _podctl_completions; printf '%s\n' "${COMPREPLY[@]}"`,
				want:   "",
			},
		}
		for _, tc := range bashCases {
			t.Run(tc.name, func(t *testing.T) {
				harness := `source "$1"; _podctl_complete_dynamic() { case "$1" in services) printf 'vw-ts-unit\n' ;; containers) printf 'vw-ts-custom\n' ;; secrets) printf 'vw_admin_token\nvw_ts_authkey\n' ;; volumes) printf 'vw_data\nvw_cache\n' ;; *) printf 'gw\nvw\n' ;; esac; }; ` + tc.invoke
				out, err := exec.Command(bashBin, "-c", harness, "_", scriptPath).CombinedOutput()
				if err != nil {
					t.Fatalf("bash completion harness failed: %v\n%s", err, out)
				}
				got := strings.TrimSpace(string(out))
				if tc.want == "" {
					if got != "" {
						t.Fatalf("expected empty completion, got %q", got)
					}
				} else if !strings.Contains(got, tc.want) {
					t.Fatalf("expected %q in completion output %q", tc.want, got)
				}
			})
		}
	}

	stdout.Reset()
	stderr.Reset()
	if code := app.Run(context.Background(), []string{"completion", "zsh"}); code == 0 {
		t.Fatal("expected error for unsupported shell zsh")
	}

	stdout.Reset()
	stderr.Reset()
	if code := app.Run(context.Background(), []string{"completion"}); code == 0 {
		t.Fatal("expected error when shell argument is omitted")
	}

	stdout.Reset()
	stderr.Reset()
	if code := app.Run(context.Background(), []string{"completion", "--help"}); code != 0 {
		t.Fatalf("expected exit 0 for completion --help, got %d", code)
	}
}

func TestDynamicCompleteCommand(t *testing.T) {
	repo := t.TempDir()
	vwDir := filepath.Join(repo, "stacks", "vw")
	if err := os.MkdirAll(vwDir, 0o755); err != nil {
		t.Fatalf("mkdir vwDir: %v", err)
	}
	writeTestFile(t, filepath.Join(vwDir, "stack.toml"), `
name = "vw"
user = "vw"
primary_unit = "vw-pod.service"
units = ["vw.pod", "vw-data.volume", "vw-ts.container", "vw-vw.container.tmpl"]

[[secrets]]
name = "vw_admin_token"
prompt = "Admin token"

[[secrets]]
name = "vw_ts_authkey"
prompt = "TS auth key"
`)
	writeTestFile(t, filepath.Join(vwDir, "vw.pod"), "[Pod]\nPodName=vw\n")
	writeTestFile(t, filepath.Join(vwDir, "vw-data.volume"), "[Volume]\nVolumeName=vw-data-custom\n")
	writeTestFile(t, filepath.Join(vwDir, "vw-ts.container"), "[Container]\nContainerName=vw-ts-custom\nImage=ghcr.io/tailscale/tailscale:stable\n")
	writeTestFile(t, filepath.Join(vwDir, "vw-vw.container.tmpl"), "[Container]\nImage=docker.io/vaultwarden/server:latest\n")

	gwDir := filepath.Join(repo, "stacks", "gw")
	if err := os.MkdirAll(gwDir, 0o755); err != nil {
		t.Fatalf("mkdir gwDir: %v", err)
	}
	writeTestFile(t, filepath.Join(gwDir, "stack.toml"), `
name = "gw"
user = "gw"
primary_unit = "gw-pod.service"
units = ["gw-caddy.container"]
`)
	writeTestFile(t, filepath.Join(gwDir, "gw-caddy.container"), "[Container]\nContainerName=gw-caddy\nImage=localhost/caddy:latest\n")

	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	writeTestFile(t, cfgPath, "repo_path = \""+repo+"\"\n")

	cases := []struct {
		name string
		args []string
		want string
	}{
		{"stacks", []string{"--config", cfgPath, "__complete", "stacks"}, "gw\nvw\n"},
		{"containers", []string{"--config", cfgPath, "__complete", "containers", "vw"}, "vw-ts-custom\nvw-vw\n"},
		{"services", []string{"--config", cfgPath, "__complete", "services", "vw"}, "vw-ts\nvw-vw\n"},
		{"secrets", []string{"--config", cfgPath, "__complete", "secrets", "vw"}, "vw_admin_token\nvw_ts_authkey\n"},
		{"volumes", []string{"--config", cfgPath, "__complete", "volumes", "vw"}, "vw-data-custom\n"},
		{"unknown stack", []string{"--config", cfgPath, "__complete", "containers", "missing"}, ""},
		{"services unknown stack", []string{"--config", cfgPath, "__complete", "services", "missing"}, ""},
		{"unknown kind", []string{"--config", cfgPath, "__complete", "bogus"}, ""},
		{"missing config fails silently", []string{"--config", filepath.Join(repo, "missing.toml"), "__complete", "stacks"}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			app := &App{Stdout: &stdout, Stderr: &stderr}
			code := app.Run(context.Background(), tc.args)
			if code != 0 {
				t.Fatalf("expected exit 0, got %d (stderr=%q)", code, stderr.String())
			}
			if stdout.String() != tc.want {
				t.Fatalf("got %q, want %q", stdout.String(), tc.want)
			}
		})
	}
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(strings.TrimLeft(content, "\n")), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}
