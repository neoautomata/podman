package cli

import (
	"bytes"
	"context"
	"os"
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
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("completion script missing %q", want)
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
		{"secrets", []string{"--config", cfgPath, "__complete", "secrets", "vw"}, "vw_admin_token\nvw_ts_authkey\n"},
		{"volumes", []string{"--config", cfgPath, "__complete", "volumes", "vw"}, "vw-data-custom\n"},
		{"unknown stack", []string{"--config", cfgPath, "__complete", "containers", "missing"}, ""},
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
