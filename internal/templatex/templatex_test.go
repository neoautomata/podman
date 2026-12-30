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

func TestEscapeSystemdEnv(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		want    string
		wantErr bool
	}{
		{name: "empty", in: "", want: ""},
		{name: "plain", in: "https://vault.example.test:443", want: "https://vault.example.test:443"},
		{name: "backslash", in: `a\b\c`, want: `a\\b\\c`},
		{name: "double quote", in: `say "hi"`, want: `say \"hi\"`},
		{name: "percent specifier", in: "100% %i %%", want: "100%% %%i %%%%"},
		{name: "combined", in: `\"%s`, want: `\\\"%%s`},
		{name: "reject newline", in: "line1\nline2", wantErr: true},
		{name: "reject carriage return", in: "line1\rline2", wantErr: true},
		{name: "reject nul", in: "abc\x00def", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := EscapeSystemdEnv(tc.in)
			if (err != nil) != tc.wantErr {
				t.Fatalf("EscapeSystemdEnv(%q) err=%v, wantErr=%v", tc.in, err, tc.wantErr)
			}
			if !tc.wantErr && got != tc.want {
				t.Fatalf("EscapeSystemdEnv(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestRenderSystemdEnv(t *testing.T) {
	tmpl := `Environment="DOMAIN={{systemdEnv .HostVars.domain}}"`
	out, err := Render("unit.tmpl", []byte(tmpl), RenderData{
		HostVars: map[string]string{"domain": `a"b\c%i`},
	})
	if err != nil {
		t.Fatalf("Render systemdEnv failed: %v", err)
	}
	want := `Environment="DOMAIN=a\"b\\c%%i"`
	if string(out) != want {
		t.Fatalf("Render systemdEnv = %q, want %q", string(out), want)
	}

	for _, bad := range []string{"bad\nline", "bad\rline", "bad\x00nul"} {
		if _, err := Render("unit.tmpl", []byte(tmpl), RenderData{
			HostVars: map[string]string{"domain": bad},
		}); err == nil {
			t.Fatalf("expected Render systemdEnv error for %q", bad)
		}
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

	// Idempotent when AutoUpdate is already present with whitespace around '='.
	spacedCases := []string{
		"[Container]\nImage=example/app:latest\nAutoUpdate = registry\n",
		"[Container]\nImage=example/app:latest\nAutoUpdate= local\n",
		"[Container]\nImage=example/app:latest\nAutoUpdate\t=\tregistry\n",
	}
	for _, spaced := range spacedCases {
		gotSpaced, err := InjectPodmanAutoUpdate([]byte(spaced))
		if err != nil || string(gotSpaced) != spaced {
			t.Fatalf("expected unchanged output for %q, got err=%v out=%q", spaced, err, string(gotSpaced))
		}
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

	// Match Image and Pull=missing with whitespace around '='.
	wsCases := []struct {
		name string
		src  string
		want string
	}{
		{
			name: "spaced Image without Pull",
			src:  "[Container]\nImage = example/app:latest\nPod=app.pod\n",
			want: "[Container]\nImage = example/app:latest\nAutoUpdate=registry\nPod=app.pod\n",
		},
		{
			name: "spaced Pull=missing preferred over spaced Image",
			src:  "[Container]\nImage = example/app:latest\nPull\t=\tmissing\nPod=app.pod\n",
			want: "[Container]\nImage = example/app:latest\nPull\t=\tmissing\nAutoUpdate=registry\nPod=app.pod\n",
		},
	}
	for _, tc := range wsCases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := InjectPodmanAutoUpdate([]byte(tc.src))
			if err != nil {
				t.Fatalf("InjectPodmanAutoUpdate failed: %v", err)
			}
			if string(got) != tc.want {
				t.Fatalf("got:\n%s\nwant:\n%s", string(got), tc.want)
			}
		})
	}
}
