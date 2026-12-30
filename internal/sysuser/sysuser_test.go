package sysuser

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/podctl/podctl/internal/execx"
	"github.com/podctl/podctl/internal/fsutil"
)

type fakeRunner struct {
	calls          []string
	passwdEntry    map[string]string
	groupsByUsr    map[string]string
	lingerYes      bool
	homeBase       string
	getentExitCode int
	getentErr      error
}

func (f *fakeRunner) LookPath(file string) (string, error) { return "/usr/bin/" + file, nil }

func (f *fakeRunner) Run(_ context.Context, _ execx.RunOptions, name string, args ...string) (execx.Result, error) {
	cmd := name + " " + strings.Join(args, " ")
	f.calls = append(f.calls, cmd)

	switch name {
	case "getent":
		if len(args) == 3 && args[0] == "passwd" && args[1] == "--" {
			if f.getentErr != nil {
				return execx.Result{ExitCode: f.getentExitCode}, f.getentErr
			}
			if entry, ok := f.passwdEntry[args[2]]; ok {
				return execx.Result{Stdout: entry + "\n"}, nil
			}
			return execx.Result{ExitCode: 2}, fmt.Errorf("exit 2")
		}
	case "useradd":
		u := args[len(args)-1]
		home := filepath.Join(f.homeBase, u)
		if err := os.MkdirAll(home, 0o755); err != nil {
			return execx.Result{ExitCode: 1}, err
		}
		f.passwdEntry[u] = fmt.Sprintf("%s:x:1001:1001:podctl:%s:/usr/sbin/nologin", u, home)
		return execx.Result{}, nil
	case "loginctl":
		if len(args) > 0 && args[0] == "show-user" {
			if f.lingerYes {
				return execx.Result{Stdout: "yes\n"}, nil
			}
			return execx.Result{Stdout: "no\n"}, nil
		}
		return execx.Result{}, nil
	case "id":
		if len(args) == 3 && args[0] == "-Gn" && args[1] == "--" {
			u := args[2]
			if g, ok := f.groupsByUsr[u]; ok {
				return execx.Result{Stdout: g + "\n"}, nil
			}
			return execx.Result{Stdout: u + "\n"}, nil
		}
	case "passwd", "usermod", "systemctl", "install":
		return execx.Result{}, nil
	}
	return execx.Result{}, nil
}

func (f *fakeRunner) RunAsUser(ctx context.Context, _ execx.TargetUser, opts execx.RunOptions, name string, args ...string) (execx.Result, error) {
	return f.Run(ctx, opts, name, args...)
}

func TestInspectSubIDFile(t *testing.T) {
	tmp := t.TempDir()
	path := filepath.Join(tmp, "subuid")

	// Missing file -> not present, starts at 100000.
	present, next, err := InspectSubIDFile(path, "vw", 1001)
	if err != nil || present || next != 100000 {
		t.Fatalf("missing file: present=%v next=%d err=%v", present, next, err)
	}

	// Pre-populated file -> next range starts at 165536.
	if err := os.WriteFile(path, []byte("alice:100000:65536\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	present, next, err = InspectSubIDFile(path, "vw", 1001)
	if err != nil || present || next != 165536 {
		t.Fatalf("prepopulated: present=%v next=%d err=%v", present, next, err)
	}

	// Existing user detected.
	present, _, err = InspectSubIDFile(path, "alice", 1000)
	if err != nil || !present {
		t.Fatalf("existing user: present=%v err=%v", present, err)
	}

	// Malformed, negative, and zero-count entries must not count as present.
	content := strings.Join([]string{
		"# comment",
		"badline",
		"vw:notanumber:65536",
		"vw:100000:0",
		"vw:-10:65536",
		"vw:200000:1000",
	}, "\n") + "\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	present, next, err = InspectSubIDFile(path, "vw", 1001)
	if err != nil || present || next != 201000 {
		t.Fatalf("malformed/small entries: present=%v next=%d err=%v", present, next, err)
	}

	// Oversized file fails with fsutil.ErrFileTooLarge.
	oversized := bytes.Repeat([]byte("#\n"), (maxSubIDFileBytes/2)+1)
	if err := os.WriteFile(path, oversized, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := InspectSubIDFile(path, "vw", 1001); !errors.Is(err, fsutil.ErrFileTooLarge) {
		t.Fatalf("expected ErrFileTooLarge for oversized subid file, got %v", err)
	}
}

func TestInspectSubIDFileOverflow(t *testing.T) {
	cases := []struct {
		name string
		line string
	}{
		{name: "sum overflows int", line: "alice:9223372036854775807:65536\n"},
		{name: "start overflows int", line: "alice:99999999999999999999:65536\n"},
		{name: "count overflows int", line: "alice:100000:99999999999999999999\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "subuid")
			if err := os.WriteFile(path, []byte(tc.line), 0o644); err != nil {
				t.Fatal(err)
			}
			_, _, err := InspectSubIDFile(path, "vw", 1001)
			if err == nil || !strings.Contains(err.Error(), "overflows") {
				t.Fatalf("expected overflow error for %q, got %v", tc.line, err)
			}
		})
	}
}

func TestParsePasswdEntry(t *testing.T) {
	// Multi-line output uses only the first line.
	u, err := ParsePasswdEntry("vw:x:1001:1002:desc:/home/vw:/sbin/nologin\nother:x:1003:1003::/home/other:/bin/sh\n")
	if err != nil || u.Name != "vw" || u.UID != 1001 || u.GID != 1002 || u.Home != "/home/vw" {
		t.Fatalf("ParsePasswdEntry multiline: user=%+v err=%v", u, err)
	}

	for _, bad := range []string{
		"",
		"too:few:fields",
		":x:1001:1001::/home/vw:/sbin/nologin",
		"vw:x:1001:1001:::/sbin/nologin",
		"vw:x:-1:1001::/home/vw:/sbin/nologin",
		"vw:x:1001:-1::/home/vw:/sbin/nologin",
		"vw:x:abc:1001::/home/vw:/sbin/nologin",
		"vw:x:1001:abc::/home/vw:/sbin/nologin",
	} {
		if _, err := ParsePasswdEntry(bad); err == nil {
			t.Fatalf("expected ParsePasswdEntry error for %q", bad)
		}
	}
}

func TestEnsureSubIDOverflowRejected(t *testing.T) {
	tmp := t.TempDir()
	subuid := filepath.Join(tmp, "subuid")
	subgid := filepath.Join(tmp, "subgid")
	if err := os.WriteFile(subuid, []byte("alice:4294901760:65536\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(subgid, []byte("alice:100000:65536\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r := &fakeRunner{
		passwdEntry: map[string]string{},
		homeBase:    filepath.Join(tmp, "homes"),
	}
	p := &Provisioner{Runner: r, SubUIDFile: subuid, SubGIDFile: subgid}
	if _, err := p.Ensure(context.Background(), "vw", false); err == nil || !strings.Contains(err.Error(), "uint32") {
		t.Fatalf("expected uint32 overflow error, got %v", err)
	}
}

func TestProvisionerEnsureAndIdempotency(t *testing.T) {
	tmp := t.TempDir()
	subuid := filepath.Join(tmp, "subuid")
	subgid := filepath.Join(tmp, "subgid")
	if err := os.WriteFile(subuid, []byte("alice:100000:65536\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(subgid, []byte("alice:100000:65536\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	r := &fakeRunner{
		passwdEntry: map[string]string{},
		homeBase:    filepath.Join(tmp, "homes"),
	}
	p := &Provisioner{Runner: r, SubUIDFile: subuid, SubGIDFile: subgid}

	user, err := p.Ensure(context.Background(), "vw", false)
	if err != nil {
		t.Fatalf("Ensure fresh user failed: %v", err)
	}
	if user.Name != "vw" || user.UID != 1001 {
		t.Fatalf("unexpected user: %+v", user)
	}

	info, err := os.Stat(user.Home)
	if err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("expected 0700 home, got %v err=%v", info.Mode().Perm(), err)
	}

	joined := strings.Join(r.calls, "\n")
	for _, want := range []string{
		"useradd --create-home --shell",
		"passwd -l -- vw",
		"usermod --add-subuids 165536-231071 -- vw",
		"usermod --add-subgids 165536-231071 -- vw",
		"loginctl enable-linger -- vw",
		"systemctl start user@1001.service",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected call %q in:\n%s", want, joined)
		}
	}

	// Second Ensure call must be idempotent once user, subids, and linger exist.
	if err := os.WriteFile(subuid, []byte("alice:100000:65536\nvw:165536:65536\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(subgid, []byte("alice:100000:65536\nvw:165536:65536\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r.lingerYes = true
	r.calls = nil

	user2, err := p.Ensure(context.Background(), "vw", false)
	if err != nil {
		t.Fatalf("second Ensure call failed: %v", err)
	}
	if user2 != user {
		t.Fatalf("expected identical user on rerun: got %+v want %+v", user2, user)
	}
	secondCalls := strings.Join(r.calls, "\n")
	for _, call := range r.calls {
		for _, forbidden := range []string{"useradd ", "passwd ", "usermod ", "loginctl enable-linger "} {
			if strings.HasPrefix(call, forbidden) {
				t.Fatalf("second Ensure call must not run %q, calls:\n%s", strings.TrimSpace(forbidden), secondCalls)
			}
		}
	}
	if !strings.Contains(secondCalls, "systemctl start user@1001.service") {
		t.Fatalf("expected systemctl start on second Ensure, calls:\n%s", secondCalls)
	}

	// Reject UID-0 alias account.
	r.passwdEntry["toor"] = "toor:x:0:0:root:/root:/bin/bash"
	if _, err := p.Ensure(context.Background(), "toor", false); err == nil || !strings.Contains(err.Error(), "UID 0") {
		t.Fatalf("expected UID 0 rejection, got %v", err)
	}
}

func TestEnsureExistingUserHomeHardening(t *testing.T) {
	t.Run("hardens existing 0755 home to 0700", func(t *testing.T) {
		tmp := t.TempDir()
		home := filepath.Join(tmp, "vw")
		if err := os.MkdirAll(home, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(home, 0o755); err != nil {
			t.Fatal(err)
		}
		subuid := filepath.Join(tmp, "subuid")
		subgid := filepath.Join(tmp, "subgid")
		if err := os.WriteFile(subuid, []byte("vw:100000:65536\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(subgid, []byte("vw:100000:65536\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		r := &fakeRunner{
			passwdEntry: map[string]string{
				"vw": fmt.Sprintf("vw:x:1001:1001:podctl:%s:/usr/sbin/nologin", home),
			},
			lingerYes: true,
		}
		p := &Provisioner{Runner: r, SubUIDFile: subuid, SubGIDFile: subgid}
		if _, err := p.Ensure(context.Background(), "vw", false); err != nil {
			t.Fatalf("Ensure existing user failed: %v", err)
		}
		info, err := os.Stat(home)
		if err != nil || info.Mode().Perm() != 0o700 {
			t.Fatalf("expected 0700 home after Ensure, got %v err=%v", info.Mode().Perm(), err)
		}
	})

	t.Run("creates missing home for existing user", func(t *testing.T) {
		tmp := t.TempDir()
		home := filepath.Join(tmp, "missing-home")
		subuid := filepath.Join(tmp, "subuid")
		subgid := filepath.Join(tmp, "subgid")
		if err := os.WriteFile(subuid, []byte("vw:100000:65536\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(subgid, []byte("vw:100000:65536\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		r := &fakeRunner{
			passwdEntry: map[string]string{
				"vw": fmt.Sprintf("vw:x:1001:1001:podctl:%s:/usr/sbin/nologin", home),
			},
			lingerYes: true,
		}
		p := &Provisioner{Runner: r, SubUIDFile: subuid, SubGIDFile: subgid}
		if _, err := p.Ensure(context.Background(), "vw", false); err != nil {
			t.Fatalf("Ensure existing user with missing home failed: %v", err)
		}
		joined := strings.Join(r.calls, "\n")
		if !strings.Contains(joined, "install -d -o 1001 -g 1001 -m 0700 -- "+home) {
			t.Fatalf("expected install -d call for missing home, got:\n%s", joined)
		}
	})

	t.Run("returns non-ErrNotExist stat error", func(t *testing.T) {
		tmp := t.TempDir()
		blocker := filepath.Join(tmp, "notadir")
		if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		home := filepath.Join(blocker, "vw")
		subuid := filepath.Join(tmp, "subuid")
		subgid := filepath.Join(tmp, "subgid")
		if err := os.WriteFile(subuid, []byte("vw:100000:65536\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(subgid, []byte("vw:100000:65536\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		r := &fakeRunner{
			passwdEntry: map[string]string{
				"vw": fmt.Sprintf("vw:x:1001:1001:podctl:%s:/usr/sbin/nologin", home),
			},
			lingerYes: true,
		}
		p := &Provisioner{Runner: r, SubUIDFile: subuid, SubGIDFile: subgid}
		if _, err := p.Ensure(context.Background(), "vw", false); err == nil {
			t.Fatal("expected error when os.Stat fails with ENOTDIR")
		}
	})
}

func TestEnsureSupplementaryGroups(t *testing.T) {
	t.Run("fresh user gets supplementary groups before user manager start", func(t *testing.T) {
		tmp := t.TempDir()
		subuid := filepath.Join(tmp, "subuid")
		subgid := filepath.Join(tmp, "subgid")
		if err := os.WriteFile(subuid, []byte("alice:100000:65536\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(subgid, []byte("alice:100000:65536\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		r := &fakeRunner{
			passwdEntry: map[string]string{},
			groupsByUsr: map[string]string{"iot": "iot"},
			homeBase:    filepath.Join(tmp, "homes"),
		}
		p := &Provisioner{Runner: r, SubUIDFile: subuid, SubGIDFile: subgid}
		if _, err := p.Ensure(context.Background(), "iot", false, "dialout", "video"); err != nil {
			t.Fatalf("Ensure failed: %v", err)
		}
		joined := strings.Join(r.calls, "\n")
		if !strings.Contains(joined, "usermod -aG dialout,video -- iot") {
			t.Fatalf("expected usermod -aG call, got:\n%s", joined)
		}
		if !strings.Contains(joined, "systemctl start user@1001.service") {
			t.Fatalf("expected systemctl start for fresh user, got:\n%s", joined)
		}
		if strings.Index(joined, "usermod -aG dialout,video -- iot") > strings.Index(joined, "systemctl start user@1001.service") {
			t.Fatalf("expected usermod -aG before systemctl start, got:\n%s", joined)
		}
	})

	t.Run("existing user missing group restarts user manager", func(t *testing.T) {
		tmp := t.TempDir()
		home := filepath.Join(tmp, "iot")
		if err := os.MkdirAll(home, 0o700); err != nil {
			t.Fatal(err)
		}
		subuid := filepath.Join(tmp, "subuid")
		subgid := filepath.Join(tmp, "subgid")
		if err := os.WriteFile(subuid, []byte("iot:100000:65536\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(subgid, []byte("iot:100000:65536\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		r := &fakeRunner{
			passwdEntry: map[string]string{
				"iot": fmt.Sprintf("iot:x:1001:1001:podctl:%s:/usr/sbin/nologin", home),
			},
			groupsByUsr: map[string]string{"iot": "iot"},
			lingerYes:   true,
		}
		p := &Provisioner{Runner: r, SubUIDFile: subuid, SubGIDFile: subgid}
		if _, err := p.Ensure(context.Background(), "iot", false, "dialout"); err != nil {
			t.Fatalf("Ensure failed: %v", err)
		}
		joined := strings.Join(r.calls, "\n")
		if !strings.Contains(joined, "usermod -aG dialout -- iot") {
			t.Fatalf("expected usermod -aG dialout call, got:\n%s", joined)
		}
		if !strings.Contains(joined, "systemctl restart user@1001.service") {
			t.Fatalf("expected systemctl restart for existing user, got:\n%s", joined)
		}
	})

	t.Run("existing user with group already present is idempotent", func(t *testing.T) {
		tmp := t.TempDir()
		home := filepath.Join(tmp, "iot")
		if err := os.MkdirAll(home, 0o700); err != nil {
			t.Fatal(err)
		}
		subuid := filepath.Join(tmp, "subuid")
		subgid := filepath.Join(tmp, "subgid")
		if err := os.WriteFile(subuid, []byte("iot:100000:65536\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(subgid, []byte("iot:100000:65536\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		r := &fakeRunner{
			passwdEntry: map[string]string{
				"iot": fmt.Sprintf("iot:x:1001:1001:podctl:%s:/usr/sbin/nologin", home),
			},
			groupsByUsr: map[string]string{"iot": "iot dialout"},
			lingerYes:   true,
		}
		p := &Provisioner{Runner: r, SubUIDFile: subuid, SubGIDFile: subgid}
		if _, err := p.Ensure(context.Background(), "iot", false, "dialout"); err != nil {
			t.Fatalf("Ensure failed: %v", err)
		}
		joined := strings.Join(r.calls, "\n")
		if strings.Contains(joined, "usermod -aG") {
			t.Fatalf("unexpected usermod -aG when group already present:\n%s", joined)
		}
		if !strings.Contains(joined, "systemctl start user@1001.service") {
			t.Fatalf("expected systemctl start when no group changed, got:\n%s", joined)
		}
	})

	t.Run("rejects invalid group name", func(t *testing.T) {
		tmp := t.TempDir()
		home := filepath.Join(tmp, "iot")
		if err := os.MkdirAll(home, 0o700); err != nil {
			t.Fatal(err)
		}
		r := &fakeRunner{
			passwdEntry: map[string]string{
				"iot": fmt.Sprintf("iot:x:1001:1001:podctl:%s:/usr/sbin/nologin", home),
			},
		}
		p := &Provisioner{Runner: r, SubUIDFile: filepath.Join(tmp, "subuid"), SubGIDFile: filepath.Join(tmp, "subgid")}
		if _, err := p.Ensure(context.Background(), "iot", false, "root"); err == nil {
			t.Fatal("expected error for root supplementary group")
		}
	})
}

func TestEnsureRootful(t *testing.T) {
	r := &fakeRunner{}
	p := NewProvisioner(r)
	user, err := p.Ensure(context.Background(), "ignored", true)
	if err != nil {
		t.Fatalf("Ensure rootful failed: %v", err)
	}
	want := execx.TargetUser{Name: "root", UID: 0, GID: 0, Home: "/root"}
	if user != want {
		t.Fatalf("Ensure rootful user = %+v, want %+v", user, want)
	}
	if len(r.calls) != 0 {
		t.Fatalf("expected no runner calls for rootful Ensure, got %v", r.calls)
	}
}

func TestLookupNonExit2Error(t *testing.T) {
	r := &fakeRunner{
		getentExitCode: 3,
		getentErr:      errors.New("database enumeration failed"),
	}
	p := NewProvisioner(r)

	_, exists, err := p.Lookup(context.Background(), "vw")
	if err == nil || exists {
		t.Fatalf("Lookup non-exit-2: exists=%v err=%v, want error", exists, err)
	}

	r.calls = nil
	if _, err := p.Ensure(context.Background(), "vw", false); err == nil {
		t.Fatal("expected Ensure to propagate non-exit-2 Lookup error")
	}
	for _, call := range r.calls {
		if strings.HasPrefix(call, "useradd ") {
			t.Fatalf("Ensure must not invoke useradd after non-exit-2 Lookup error: %v", r.calls)
		}
	}
}

func TestValidateNonRootfulUser(t *testing.T) {
	tmp := t.TempDir()
	validHome := filepath.Join(tmp, "vw")
	if err := os.MkdirAll(validHome, 0o700); err != nil {
		t.Fatal(err)
	}
	linkHome := filepath.Join(tmp, "link")
	if err := os.Symlink(validHome, linkHome); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name    string
		user    execx.TargetUser
		wantErr string
	}{
		{
			name: "valid user",
			user: execx.TargetUser{Name: "vw", UID: 1001, GID: 1001, Home: validHome},
		},
		{
			name:    "uid zero rejected",
			user:    execx.TargetUser{Name: "toor", UID: 0, GID: 0, Home: validHome},
			wantErr: "UID 0",
		},
		{
			name:    "root home rejected",
			user:    execx.TargetUser{Name: "vw", UID: 1001, GID: 1001, Home: "/"},
			wantErr: "must not be root",
		},
		{
			name:    "relative home rejected",
			user:    execx.TargetUser{Name: "vw", UID: 1001, GID: 1001, Home: "home/vw"},
			wantErr: "absolute path",
		},
		{
			name:    "symlink home rejected",
			user:    execx.TargetUser{Name: "vw", UID: 1001, GID: 1001, Home: linkHome},
			wantErr: "symlink",
		},
		{
			name:    "whitespace in home rejected",
			user:    execx.TargetUser{Name: "vw", UID: 1001, GID: 1001, Home: "/home/bad user"},
			wantErr: "unsupported characters",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateNonRootfulUser(tc.user)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("expected nil error, got %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("ValidateNonRootfulUser(%+v) error = %v, want substring %q", tc.user, err, tc.wantErr)
			}
		})
	}
}
