package updater

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/podctl/podctl/internal/config"
	"github.com/podctl/podctl/internal/execx"
	"github.com/podctl/podctl/internal/oci"
)

type stubSelector struct {
	cand       oci.Candidate
	err        error
	lastMinAge time.Duration
}

func (s *stubSelector) SelectEligible(_ context.Context, _, _ string, minAge time.Duration, _ time.Time) (oci.Candidate, error) {
	s.lastMinAge = minAge
	return s.cand, s.err
}

type mockUpdaterRunner struct {
	calls           []string
	localDigest     string
	localID         string
	pullFails       bool
	rollbackTagFail bool
	restartFailOnce bool
	restartAlways   bool
	restartCount    int
	serviceActive   bool
}

func (m *mockUpdaterRunner) LookPath(file string) (string, error) { return "/usr/bin/" + file, nil }

func (m *mockUpdaterRunner) Run(ctx context.Context, opts execx.RunOptions, name string, args ...string) (execx.Result, error) {
	m.calls = append(m.calls, name+" "+strings.Join(args, " "))
	switch name {
	case "bash", "chmod":
		osRunner := execx.NewOSRunner()
		return osRunner.Run(ctx, opts, name, args...)
	case "podman":
		if len(args) >= 2 && args[0] == "image" && args[1] == "inspect" {
			if m.localID == "" {
				return execx.Result{ExitCode: 1}, errors.New("not found")
			}
			if len(args) >= 4 && args[2] == "--format" {
				if args[3] == "{{.Id}}" {
					return execx.Result{Stdout: m.localID + "\n"}, nil
				}
				return execx.Result{Stdout: m.localDigest + "\n"}, nil
			}
			return execx.Result{}, nil
		}
		if len(args) >= 1 && args[0] == "pull" {
			if m.pullFails {
				return execx.Result{ExitCode: 1}, errors.New("pull failed")
			}
			return execx.Result{}, nil
		}
		if len(args) >= 3 && args[0] == "tag" {
			if strings.Contains(args[1], "@sha256:") {
				m.localID = "new-img-id"
				m.localDigest = strings.SplitN(args[1], "@", 2)[1]
			} else {
				if m.rollbackTagFail {
					return execx.Result{ExitCode: 1}, errors.New("rollback tag failed")
				}
				m.localID = args[1]
				m.localDigest = "sha256:prev"
			}
			return execx.Result{}, nil
		}
	case "systemctl":
		sub := args[0]
		if sub == "--user" {
			sub = args[1]
		}
		if sub == "is-active" {
			if m.serviceActive {
				return execx.Result{}, nil
			}
			return execx.Result{ExitCode: 3}, errors.New("inactive")
		}
		if sub == "restart" {
			m.restartCount++
			if m.restartAlways || (m.restartFailOnce && m.restartCount == 1) {
				return execx.Result{ExitCode: 1}, errors.New("restart failed")
			}
			return execx.Result{}, nil
		}
	}
	return execx.Result{}, nil
}

func (m *mockUpdaterRunner) RunAsUser(ctx context.Context, _ execx.TargetUser, opts execx.RunOptions, name string, args ...string) (execx.Result, error) {
	return m.Run(ctx, opts, name, args...)
}

func TestUpdaterPullTagRestartAndRollback(t *testing.T) {
	const digest = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	st := &config.Stack{
		Name: "vw",
		Update: config.UpdateSpec{
			Mode:       "delayed",
			MinAgeDays: 7,
			Images: []config.UpdateImageSpec{{
				Repo:       "docker.io/vaultwarden/server",
				LocalImage: "docker.io/vaultwarden/server:latest",
				TagPattern: `^[0-9]+\.[0-9]+\.[0-9]+$`,
				Service:    "vw-vw.service",
			}},
		},
	}
	rootUser := execx.TargetUser{Name: "root", UID: 0, GID: 0, Home: "/root"}
	sel := &stubSelector{cand: oci.Candidate{
		Repo:   "docker.io/vaultwarden/server",
		Tag:    "1.33.2",
		Digest: digest,
	}}
	sevenDays := 7

	// 1. Pull failure must not restart or write state.
	stateDir1 := t.TempDir()
	r1 := &mockUpdaterRunner{localID: "prev-id", localDigest: "sha256:old", pullFails: true, serviceActive: true}
	var buf bytes.Buffer
	u1 := New(r1, sel, &buf)
	if _, err := u1.UpdateStack(context.Background(), st, rootUser, Options{MinAgeDays: &sevenDays, StateDir: stateDir1}); err == nil {
		t.Fatal("expected error on pull failure")
	}
	if r1.restartCount != 0 {
		t.Fatalf("expected 0 restarts on pull failure, got %d", r1.restartCount)
	}
	if _, err := os.Stat(filepath.Join(stateDir1, "vw-vw.service.state")); err == nil {
		t.Fatal("state file must not be written when pull fails")
	}

	// 2. Restart failure rolls back to prev-id and does not write failed state.
	stateDir2 := t.TempDir()
	r2 := &mockUpdaterRunner{localID: "prev-id", localDigest: "sha256:old", restartFailOnce: true, serviceActive: true}
	u2 := New(r2, sel, &buf)
	rbResults, err := u2.UpdateStack(context.Background(), st, rootUser, Options{MinAgeDays: &sevenDays, StateDir: stateDir2})
	if err == nil {
		t.Fatal("expected error on restart failure")
	}
	if len(rbResults) != 1 || rbResults[0].Action != "rolled-back" {
		t.Fatalf("expected rolled-back action, got %+v", rbResults)
	}
	if r2.restartCount != 2 {
		t.Fatalf("expected 2 restarts (initial + rollback), got %d", r2.restartCount)
	}
	if r2.localID != "prev-id" {
		t.Fatalf("expected rollback to prev-id, got %q", r2.localID)
	}
	if _, err := os.Stat(filepath.Join(stateDir2, "vw-vw.service.state")); err == nil {
		t.Fatal("state file must not be written after rollback")
	}

	// 3. Successful update + idempotent rerun.
	stateDir3 := t.TempDir()
	r3 := &mockUpdaterRunner{localID: "prev-id", localDigest: "sha256:old", serviceActive: true}
	u3 := New(r3, sel, &buf)
	results, err := u3.UpdateStack(context.Background(), st, rootUser, Options{MinAgeDays: &sevenDays, StateDir: stateDir3})
	if err != nil || len(results) != 1 || results[0].Action != "updated" {
		t.Fatalf("update failed: results=%+v err=%v", results, err)
	}

	results2, err := u3.UpdateStack(context.Background(), st, rootUser, Options{MinAgeDays: &sevenDays, StateDir: stateDir3})
	if err != nil || len(results2) != 1 || results2[0].Action != "up-to-date" {
		t.Fatalf("expected up-to-date on rerun: results=%+v err=%v", results2, err)
	}
}

func TestUpdaterOptionsNonRootDryRunAndFailureModes(t *testing.T) {
	const digest = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	baseStack := func(service string) *config.Stack {
		return &config.Stack{
			Name: "vw",
			Update: config.UpdateSpec{
				Mode:       "delayed",
				MinAgeDays: 7,
				Images: []config.UpdateImageSpec{{
					Repo:       "docker.io/vaultwarden/server",
					LocalImage: "docker.io/vaultwarden/server:latest",
					TagPattern: `^[0-9]+\.[0-9]+\.[0-9]+$`,
					Service:    service,
				}},
			},
		}
	}

	// 1. Options{} (nil MinAgeDays) preserves stack's 7-day delay and DryRun returns would-update.
	sel := &stubSelector{cand: oci.Candidate{Repo: "docker.io/vaultwarden/server", Tag: "1.34.0", Digest: digest}}
	rDry := &mockUpdaterRunner{localID: "prev-id", localDigest: "sha256:old", serviceActive: true}
	var buf bytes.Buffer
	uDry := New(rDry, sel, &buf)
	dryResults, err := uDry.UpdateStack(context.Background(), baseStack("vw-vw.service"), execx.TargetUser{
		Name: "vw", UID: 1001, GID: 1001, Home: t.TempDir(),
	}, Options{DryRun: true})
	if err != nil || len(dryResults) != 1 || dryResults[0].Action != "would-update" {
		t.Fatalf("DryRun failed: results=%+v err=%v", dryResults, err)
	}
	if sel.lastMinAge != 7*24*time.Hour {
		t.Fatalf("expected stack default 7d minAge, got %v", sel.lastMinAge)
	}
	if rDry.restartCount != 0 {
		t.Fatalf("DryRun must not restart service, got %d", rDry.restartCount)
	}

	// 2. Explicit MinAgeDays=0 overrides stack default and writes non-root state under user Home.
	zeroDays := 0
	userHome := t.TempDir()
	nonRootUser := execx.TargetUser{Name: "vw", UID: 1001, GID: 1001, Home: userHome}
	rNonRoot := &mockUpdaterRunner{localID: "prev-id", localDigest: "sha256:old", serviceActive: true}
	uNonRoot := New(rNonRoot, sel, &buf)
	nonRootRes, err := uNonRoot.UpdateStack(context.Background(), baseStack("vw-vw.service"), nonRootUser, Options{
		MinAgeDays: &zeroDays,
	})
	if err != nil || len(nonRootRes) != 1 || nonRootRes[0].Action != "updated" {
		t.Fatalf("non-root update failed: results=%+v err=%v", nonRootRes, err)
	}
	if sel.lastMinAge != 0 {
		t.Fatalf("expected explicit 0 minAge, got %v", sel.lastMinAge)
	}
	expectedStatePath := filepath.Join(userHome, ".local", "state", "podctl-update", "vw-vw.service.state")
	if _, err := os.Stat(expectedStatePath); err != nil {
		t.Fatalf("expected non-root state file at %s: %v", expectedStatePath, err)
	}
	// Verify state-file idempotency path when localDigest does not match digest string directly.
	rNonRoot.localDigest = "sha256:different-repodigest"
	rerunRes, err := uNonRoot.UpdateStack(context.Background(), baseStack("vw-vw.service"), nonRootUser, Options{})
	if err != nil || len(rerunRes) != 1 || rerunRes[0].Action != "up-to-date" {
		t.Fatalf("expected up-to-date via state file: results=%+v err=%v", rerunRes, err)
	}

	// 3. Restart failure with rollback tag failure returns rollback-failed and joined error.
	rootUser := execx.TargetUser{Name: "root", UID: 0, GID: 0, Home: "/root"}
	rTagFail := &mockUpdaterRunner{
		localID:         "prev-id",
		localDigest:     "sha256:old",
		restartFailOnce: true,
		rollbackTagFail: true,
		serviceActive:   true,
	}
	uTagFail := New(rTagFail, sel, &buf)
	tagFailRes, err := uTagFail.UpdateStack(context.Background(), baseStack("vw-vw.service"), rootUser, Options{
		StateDir: t.TempDir(),
	})
	if err == nil || len(tagFailRes) != 1 || tagFailRes[0].Action != "rollback-failed" {
		t.Fatalf("expected rollback-failed on tag error: results=%+v err=%v", tagFailRes, err)
	}
	if !strings.Contains(err.Error(), "restart vw-vw.service after update") || !strings.Contains(err.Error(), "rollback tag") {
		t.Fatalf("expected joined restart and rollback tag error, got: %v", err)
	}

	// 4. Restart failure with rollback restart failure returns rollback-failed and joined error.
	rRestartFail := &mockUpdaterRunner{
		localID:       "prev-id",
		localDigest:   "sha256:old",
		restartAlways: true,
		serviceActive: true,
	}
	uRestartFail := New(rRestartFail, sel, &buf)
	restartFailRes, err := uRestartFail.UpdateStack(context.Background(), baseStack("vw-vw.service"), rootUser, Options{
		StateDir: t.TempDir(),
	})
	if err == nil || len(restartFailRes) != 1 || restartFailRes[0].Action != "rollback-failed" {
		t.Fatalf("expected rollback-failed on rollback restart error: results=%+v err=%v", restartFailRes, err)
	}
	if !strings.Contains(err.Error(), "rollback restart") {
		t.Fatalf("expected joined rollback restart error, got: %v", err)
	}

	// 5. Restart failure with empty prevID sets action to error (no rollback possible).
	rNoPrev := &mockUpdaterRunner{
		localID:         "",
		restartFailOnce: true,
		serviceActive:   true,
	}
	uNoPrev := New(rNoPrev, sel, &buf)
	noPrevRes, err := uNoPrev.UpdateStack(context.Background(), baseStack("vw-vw.service"), rootUser, Options{
		StateDir: t.TempDir(),
	})
	if err == nil || len(noPrevRes) != 1 || noPrevRes[0].Action != "error" {
		t.Fatalf("expected action=error when prevID is empty: results=%+v err=%v", noPrevRes, err)
	}

	// 6. Service name traversal rejection.
	for _, badSvc := range []string{"../evil.service", "sub/evil.service", ""} {
		rBad := &mockUpdaterRunner{}
		uBad := New(rBad, sel, &buf)
		badRes, err := uBad.UpdateStack(context.Background(), baseStack(badSvc), rootUser, Options{StateDir: t.TempDir()})
		if err == nil || len(badRes) != 1 || badRes[0].Action != "error" {
			t.Fatalf("expected error for service %q: results=%+v err=%v", badSvc, badRes, err)
		}
	}
}
