package sysuser

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/podctl/podctl/internal/execx"
)

type fakeRunner struct {
	calls       []string
	passwdEntry map[string]string
	lingerYes   bool
	homeBase    string
}

func (f *fakeRunner) LookPath(file string) (string, error) { return "/usr/bin/" + file, nil }

func (f *fakeRunner) Run(_ context.Context, _ execx.RunOptions, name string, args ...string) (execx.Result, error) {
	cmd := name + " " + strings.Join(args, " ")
	f.calls = append(f.calls, cmd)

	switch name {
	case "getent":
		if len(args) == 3 && args[0] == "passwd" && args[1] == "--" {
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
}

func TestNewProvisionerAndParsePasswdEntry(t *testing.T) {
	r := &fakeRunner{passwdEntry: map[string]string{}}
	p := NewProvisioner(r)
	if p.Runner != r || p.SubUIDFile != "/etc/subuid" || p.SubGIDFile != "/etc/subgid" {
		t.Fatalf("unexpected NewProvisioner: %+v", p)
	}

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

	// Reject UID-0 alias account.
	r.passwdEntry["toor"] = "toor:x:0:0:root:/root:/bin/bash"
	if _, err := p.Ensure(context.Background(), "toor", false); err == nil || !strings.Contains(err.Error(), "UID 0") {
		t.Fatalf("expected UID 0 rejection, got %v", err)
	}
}
