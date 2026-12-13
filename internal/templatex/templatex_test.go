package templatex

import (
	"strings"
	"testing"
)

func TestRenderStrictMissingKey(t *testing.T) {
	data := RenderData{
		Stack:    "vw",
		User:     "vw",
		UID:      1001,
		Home:     "/home/vw",
		Vars:     map[string]string{"port": "80"},
		HostVars: map[string]string{"domain": "vault.example.test"},
	}

	out, err := Render("site.tmpl", []byte("{{.HostVars.domain}} -> 127.0.0.1:{{.Vars.port}} ({{.User}})"), data)
	if err != nil {
		t.Fatalf("Render failed: %v", err)
	}
	if string(out) != "vault.example.test -> 127.0.0.1:80 (vw)" {
		t.Fatalf("unexpected output: %q", string(out))
	}

	if _, err := Render("bad.tmpl", []byte("{{.HostVars.missing}}"), data); err == nil {
		t.Fatal("expected error for missing template key")
	}
}

func TestInjectPodmanAutoUpdate(t *testing.T) {
	src := "[Container]\nImage=example/app:latest\nPull=missing\nPod=app.pod\n"
	out, err := InjectPodmanAutoUpdate([]byte(src))
	if err != nil {
		t.Fatalf("InjectPodmanAutoUpdate failed: %v", err)
	}
	if !strings.Contains(string(out), "Pull=missing\nAutoUpdate=registry\nPod=app.pod") {
		t.Fatalf("unexpected injected output:\n%s", string(out))
	}

	// Idempotent when already present.
	out2, err := InjectPodmanAutoUpdate(out)
	if err != nil || string(out2) != string(out) {
		t.Fatalf("expected idempotent result, got err=%v out=%q", err, string(out2))
	}

	// Error when neither Pull=missing nor Image= exists.
	if _, err := InjectPodmanAutoUpdate([]byte("[Unit]\nDescription=empty\n")); err == nil {
		t.Fatal("expected error for container unit without Image= or Pull=missing")
	}

	// Ignore commented Pull=missing and [Unit] Description containing Pull=missing.
	tricky := strings.Join([]string{
		"[Unit]",
		"Description=Uses Pull=missing in docs",
		"# Pull=missing",
		"[Container]",
		"# Pull=missing",
		"; Pull=missing",
		"Image=example/app:latest",
		"Pod=app.pod",
	}, "\n") + "\n"
	got, err := InjectPodmanAutoUpdate([]byte(tricky))
	if err != nil {
		t.Fatalf("InjectPodmanAutoUpdate tricky failed: %v", err)
	}
	want := strings.Join([]string{
		"[Unit]",
		"Description=Uses Pull=missing in docs",
		"# Pull=missing",
		"[Container]",
		"# Pull=missing",
		"; Pull=missing",
		"Image=example/app:latest",
		"AutoUpdate=registry",
		"Pod=app.pod",
	}, "\n") + "\n"
	if string(got) != want {
		t.Fatalf("unexpected tricky output:\ngot:\n%s\nwant:\n%s", string(got), want)
	}

	// Preserve CRLF line endings.
	crlfSrc := "[Container]\r\nImage=example/app:latest\r\nPull=missing\r\nPod=app.pod\r\n"
	crlfOut, err := InjectPodmanAutoUpdate([]byte(crlfSrc))
	if err != nil {
		t.Fatalf("InjectPodmanAutoUpdate CRLF failed: %v", err)
	}
	crlfWant := "[Container]\r\nImage=example/app:latest\r\nPull=missing\r\nAutoUpdate=registry\r\nPod=app.pod\r\n"
	if string(crlfOut) != crlfWant {
		t.Fatalf("unexpected CRLF output: %q, want %q", string(crlfOut), crlfWant)
	}
}
