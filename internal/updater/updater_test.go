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
	"github.com/podctl/podctl/internal/gomod"
	"github.com/podctl/podctl/internal/oci"
)

type stubModuleSelector struct {
	versions map[string]string
	err      error
}

func (s *stubModuleSelector) SelectEligible(_ context.Context, modulePath string, _ time.Duration, _ time.Time) (gomod.Candidate, error) {
	if s.err != nil {
		return gomod.Candidate{}, s.err
	}
	return gomod.Candidate{Module: modulePath, Version: s.versions[modulePath]}, nil
}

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
	calls              []string
	localDigest        string
	localDigests       map[string]string
	localID            string
	pullFails          bool
	pullStallRepo      string
	pullHadDeadline    bool
	buildStall         bool
	buildHadDeadline   bool
	failPostTagInspect bool
	rollbackTagFail    bool
	restartFailOnce    bool
	restartAlways      bool
	restartCount       int
	serviceActive      bool
	serviceActiveMap   map[string]bool
	isActiveExitCode   int
	isActiveErr        error
	pruneErr           error
	cancelOnPrune      context.CancelFunc
}

func (m *mockUpdaterRunner) LookPath(file string) (string, error) { return "/usr/bin/" + file, nil }

func (m *mockUpdaterRunner) Run(ctx context.Context, opts execx.RunOptions, name string, args ...string) (execx.Result, error) {
	m.calls = append(m.calls, name+" "+strings.Join(args, " "))
	switch name {
	case "bash", "chmod":
		osRunner := execx.NewOSRunner()
		return osRunner.Run(ctx, opts, name, args...)
	case "podman":
		if len(args) >= 2 && args[0] == "image" && args[1] == "prune" {
			if m.cancelOnPrune != nil {
				m.cancelOnPrune()
			}
			if m.pruneErr != nil {
				return execx.Result{ExitCode: 125}, m.pruneErr
			}
			return execx.Result{}, nil
		}
		if len(args) >= 2 && args[0] == "image" && args[1] == "inspect" {
			if m.localID == "" {
				return execx.Result{ExitCode: 1}, errors.New("not found")
			}
			if len(args) >= 4 && args[2] == "--format" {
				if args[3] == "{{.Id}}" {
					if m.failPostTagInspect && m.localID == "new-img-id" {
						return execx.Result{ExitCode: 1}, errors.New("inspect failed")
					}
					return execx.Result{Stdout: m.localID + "\n"}, nil
				}
				if m.localDigests != nil && len(args) >= 5 {
					if d, ok := m.localDigests[args[4]]; ok {
						return execx.Result{Stdout: d + "\n"}, nil
					}
				}
				return execx.Result{Stdout: m.localDigest + "\n"}, nil
			}
			return execx.Result{}, nil
		}
		if len(args) >= 1 && args[0] == "build" {
			if _, ok := ctx.Deadline(); ok {
				m.buildHadDeadline = true
			}
			if m.buildStall {
				<-ctx.Done()
				return execx.Result{ExitCode: -1}, ctx.Err()
			}
			m.localID = "built-img-id"
			return execx.Result{}, nil
		}
		if len(args) >= 1 && args[0] == "pull" {
			if _, ok := ctx.Deadline(); ok {
				m.pullHadDeadline = true
			}
			if m.pullStallRepo != "" && len(args) >= 3 && strings.HasPrefix(args[2], m.pullStallRepo+"@") {
				<-ctx.Done()
				return execx.Result{ExitCode: -1}, ctx.Err()
			}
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
			if m.isActiveErr != nil {
				return execx.Result{ExitCode: m.isActiveExitCode}, m.isActiveErr
			}
			if m.serviceActiveMap != nil && len(args) > 0 {
				svc := args[len(args)-1]
				if active, ok := m.serviceActiveMap[svc]; ok {
					if active {
						return execx.Result{}, nil
					}
					return execx.Result{ExitCode: 3}, errors.New("inactive")
				}
			}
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
	if strings.Contains(buf.String(), "[INFO] Restarting") {
		t.Fatalf("unexpected restart log on pull failure: %q", buf.String())
	}

	// 2. Restart failure rolls back to prev-id and does not write failed state.
	stateDir2 := t.TempDir()
	r2 := &mockUpdaterRunner{localID: "prev-id", localDigest: "sha256:old", restartFailOnce: true, serviceActive: true}
	var buf2 bytes.Buffer
	u2 := New(r2, sel, &buf2)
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
	if !strings.Contains(buf2.String(), "[INFO] Restarting vw/vw-vw.service\n") {
		t.Fatalf("expected initial restart log, got %q", buf2.String())
	}
	if !strings.Contains(buf2.String(), "[INFO] Restarting vw/vw-vw.service with previous image\n") {
		t.Fatalf("expected rollback restart log, got %q", buf2.String())
	}

	// 3. Successful update + idempotent rerun.
	stateDir3 := t.TempDir()
	r3 := &mockUpdaterRunner{localID: "prev-id", localDigest: "sha256:old", serviceActive: true}
	var buf3 bytes.Buffer
	u3 := New(r3, sel, &buf3)
	results, err := u3.UpdateStack(context.Background(), st, rootUser, Options{MinAgeDays: &sevenDays, StateDir: stateDir3})
	if err != nil || len(results) != 1 || results[0].Action != "updated" {
		t.Fatalf("update failed: results=%+v err=%v", results, err)
	}
	if !strings.Contains(buf3.String(), "[INFO] Restarting vw/vw-vw.service\n") {
		t.Fatalf("expected restart log on update, got %q", buf3.String())
	}

	results2, err := u3.UpdateStack(context.Background(), st, rootUser, Options{MinAgeDays: &sevenDays, StateDir: stateDir3, Force: true})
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
	rerunRes, err := uNonRoot.UpdateStack(context.Background(), baseStack("vw-vw.service"), nonRootUser, Options{Force: true})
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

func TestUpdaterMaxMinAgeDaysRejected(t *testing.T) {
	st := &config.Stack{
		Name: "vw",
		Update: config.UpdateSpec{
			Mode:       "delayed",
			MinAgeDays: config.MaxMinAgeDays + 1,
		},
	}
	rootUser := execx.TargetUser{Name: "root", UID: 0, GID: 0, Home: "/root"}
	sel := &stubSelector{}
	u := New(&mockUpdaterRunner{}, sel, nil)

	if _, err := u.UpdateStack(context.Background(), st, rootUser, Options{}); err == nil || !strings.Contains(err.Error(), "exceeds maximum") {
		t.Fatalf("expected max min_age_days error from stack config, got %v", err)
	}

	st.Update.MinAgeDays = 7
	tooLarge := config.MaxMinAgeDays + 1
	if _, err := u.UpdateStack(context.Background(), st, rootUser, Options{MinAgeDays: &tooLarge}); err == nil || !strings.Contains(err.Error(), "exceeds maximum") {
		t.Fatalf("expected max min_age_days error from options override, got %v", err)
	}
}

func TestUpdaterIsActiveHandling(t *testing.T) {
	const digest = "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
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
		Tag:    "1.35.0",
		Digest: digest,
	}}

	t.Run("exit code 4 treats service as inactive", func(t *testing.T) {
		stateDir := t.TempDir()
		r := &mockUpdaterRunner{
			localID:          "prev-id",
			localDigest:      "sha256:old",
			isActiveExitCode: 4,
			isActiveErr:      errors.New("unit not found"),
		}
		var buf bytes.Buffer
		u := New(r, sel, &buf)
		results, err := u.UpdateStack(context.Background(), st, rootUser, Options{StateDir: stateDir})
		if err != nil || len(results) != 1 || results[0].Action != "updated" {
			t.Fatalf("expected updated on exit code 4, got results=%+v err=%v", results, err)
		}
		if r.restartCount != 0 {
			t.Fatalf("expected 0 restarts when unit is inactive, got %d", r.restartCount)
		}
		if _, err := os.Stat(filepath.Join(stateDir, "vw-vw.service.state")); err != nil {
			t.Fatalf("expected state file to be written: %v", err)
		}
	})

	t.Run("non-3/4 error rolls back image tag and skips state write", func(t *testing.T) {
		stateDir := t.TempDir()
		r := &mockUpdaterRunner{
			localID:          "prev-id",
			localDigest:      "sha256:old",
			isActiveExitCode: 1,
			isActiveErr:      errors.New("dbus unavailable"),
		}
		var buf bytes.Buffer
		u := New(r, sel, &buf)
		results, err := u.UpdateStack(context.Background(), st, rootUser, Options{StateDir: stateDir})
		if err == nil || len(results) != 1 || results[0].Action != "rolled-back" {
			t.Fatalf("expected rolled-back on is-active exit 1, got results=%+v err=%v", results, err)
		}
		if r.localID != "prev-id" {
			t.Fatalf("expected image tag rollback to prev-id, got %q", r.localID)
		}
		if r.restartCount != 0 {
			t.Fatalf("expected 0 restarts on is-active failure, got %d", r.restartCount)
		}
		if _, err := os.Stat(filepath.Join(stateDir, "vw-vw.service.state")); err == nil {
			t.Fatal("state file must not exist after is-active rollback")
		}
	})

	t.Run("non-3/4 error with rollback tag failure returns rollback-failed", func(t *testing.T) {
		stateDir := t.TempDir()
		r := &mockUpdaterRunner{
			localID:          "prev-id",
			localDigest:      "sha256:old",
			rollbackTagFail:  true,
			isActiveExitCode: 1,
			isActiveErr:      errors.New("dbus unavailable"),
		}
		var buf bytes.Buffer
		u := New(r, sel, &buf)
		results, err := u.UpdateStack(context.Background(), st, rootUser, Options{StateDir: stateDir})
		if err == nil || len(results) != 1 || results[0].Action != "rollback-failed" {
			t.Fatalf("expected rollback-failed, got results=%+v err=%v", results, err)
		}
		if !strings.Contains(err.Error(), "rollback tag") {
			t.Fatalf("expected joined rollback tag error, got %v", err)
		}
	})
}

func TestUpdaterPostTagInspectRollback(t *testing.T) {
	const digest = "sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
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
		Tag:    "1.35.1",
		Digest: digest,
	}}
	stateDir := t.TempDir()
	r := &mockUpdaterRunner{
		localID:            "prev-id",
		localDigest:        "sha256:old",
		failPostTagInspect: true,
		serviceActive:      true,
	}
	var buf bytes.Buffer
	u := New(r, sel, &buf)

	results, err := u.UpdateStack(context.Background(), st, rootUser, Options{StateDir: stateDir})
	if err == nil || !strings.Contains(err.Error(), "inspect updated image") {
		t.Fatalf("expected inspect updated image error, got results=%+v err=%v", results, err)
	}
	if len(results) != 1 || results[0].Action != "rolled-back" {
		t.Fatalf("expected rolled-back action, got results=%+v", results)
	}
	if r.localID != "prev-id" {
		t.Fatalf("expected image tag rollback to prev-id, got %q", r.localID)
	}
	if r.restartCount != 0 {
		t.Fatalf("expected 0 restarts when post-tag inspect fails, got %d", r.restartCount)
	}
	if _, statErr := os.Stat(filepath.Join(stateDir, "vw-vw.service.state")); statErr == nil {
		t.Fatal("state file must not exist after post-tag inspect rollback")
	}
}

func TestUpdaterPullTimeoutBoundsStalledPull(t *testing.T) {
	const digest = "sha256:eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	st := &config.Stack{
		Name: "gw",
		Update: config.UpdateSpec{
			Mode:       "delayed",
			MinAgeDays: 7,
			Images: []config.UpdateImageSpec{
				{
					Repo:       "docker.io/slow/image",
					LocalImage: "docker.io/slow/image:latest",
					TagPattern: `^[0-9]+\.[0-9]+\.[0-9]+$`,
					Service:    "gw-slow.service",
				},
				{
					Repo:       "docker.io/fast/image",
					LocalImage: "docker.io/fast/image:latest",
					TagPattern: `^[0-9]+\.[0-9]+\.[0-9]+$`,
					Service:    "gw-fast.service",
				},
			},
		},
	}
	rootUser := execx.TargetUser{Name: "root", UID: 0, GID: 0, Home: "/root"}
	sel := &stubSelector{cand: oci.Candidate{
		Tag:    "2.0.0",
		Digest: digest,
	}}
	stateDir := t.TempDir()
	r := &mockUpdaterRunner{
		localID:       "prev-id",
		localDigest:   "sha256:old",
		pullStallRepo: "docker.io/slow/image",
		serviceActive: true,
	}
	var buf bytes.Buffer
	u := New(r, sel, &buf)

	if _, err := u.UpdateStack(context.Background(), st, rootUser, Options{
		StateDir:    stateDir,
		PullTimeout: -1 * time.Second,
	}); err == nil || !strings.Contains(err.Error(), "pull timeout must be non-negative") {
		t.Fatalf("expected negative pull timeout error, got %v", err)
	}

	results, err := u.UpdateStack(context.Background(), st, rootUser, Options{
		StateDir:    stateDir,
		PullTimeout: 25 * time.Millisecond,
	})
	if err == nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected deadline exceeded error for stalled pull, got results=%+v err=%v", results, err)
	}
	if !r.pullHadDeadline {
		t.Fatal("expected podman pull context to have a deadline")
	}
	if len(results) != 2 {
		t.Fatalf("expected 2 results, got %+v", results)
	}
	if results[0].Action != "error" {
		t.Fatalf("expected stalled image action=error, got %+v", results[0])
	}
	if results[1].Action != "updated" {
		t.Fatalf("expected second image to update after first timed out, got %+v", results[1])
	}
}

func TestUpdaterBuildLifecycleAndRollback(t *testing.T) {
	const digest = "sha256:ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"
	st := &config.Stack{
		Name: "gw",
		Update: config.UpdateSpec{
			Mode:       "delayed",
			MinAgeDays: 7,
			Builds: []config.UpdateBuildSpec{{
				Containerfile: "caddy-custom.containerfile",
				LocalImage:    "localhost/caddy-cloudflare:latest",
				Service:       "gw-caddy.service",
				BaseImage: &config.UpdateBuildBaseSpec{
					Repo:       "docker.io/caddy",
					TagPattern: `^[0-9]+\.[0-9]+\.[0-9]+$`,
					BuildArg:   "CADDY_VERSION",
				},
				GoModules: []config.UpdateGoModuleSpec{
					{Module: "github.com/caddy-dns/cloudflare", BuildArg: "CF_DNS_VERSION"},
					{Module: "github.com/greenpau/caddy-security", BuildArg: "CADDY_SECURITY_VERSION"},
				},
			}},
		},
	}
	rootUser := execx.TargetUser{Name: "root", UID: 0, GID: 0, Home: "/root"}
	sel := &stubSelector{cand: oci.Candidate{Repo: "docker.io/caddy", Tag: "2.11.9", Digest: digest}}
	modSel := &stubModuleSelector{versions: map[string]string{
		"github.com/caddy-dns/cloudflare":    "v0.2.4",
		"github.com/greenpau/caddy-security": "v1.8.1",
	}}
	stateDir := t.TempDir()
	r := &mockUpdaterRunner{
		localID:       "prev-caddy-id",
		serviceActive: true,
	}
	var buf bytes.Buffer
	u := New(r, sel, &buf)
	u.ModuleSelector = modSel

	// 1. Dry run reports would-update without running podman build.
	dryRes, err := u.UpdateStack(context.Background(), st, rootUser, Options{StateDir: stateDir, DryRun: true})
	if err != nil || len(dryRes) != 1 || dryRes[0].Action != "would-update" {
		t.Fatalf("expected would-update on dry run, got (%+v, %v)", dryRes, err)
	}
	if strings.Contains(strings.Join(r.calls, "\n"), "podman build") {
		t.Fatalf("dry run must not execute podman build: %v", r.calls)
	}

	// 2. Real build passes --build-arg flags, restarts service, and persists state.
	r.calls = nil
	res, err := u.UpdateStack(context.Background(), st, rootUser, Options{StateDir: stateDir})
	if err != nil || len(res) != 1 || res[0].Action != "updated" {
		t.Fatalf("expected updated build, got (%+v, %v)", res, err)
	}
	if !r.buildHadDeadline {
		t.Fatal("expected podman build context to have a deadline")
	}
	joined := strings.Join(r.calls, "\n")
	for _, want := range []string{
		"podman build --pull=missing",
		"--build-arg CADDY_VERSION=2.11.9",
		"--build-arg CF_DNS_VERSION=v0.2.4",
		"--build-arg CADDY_SECURITY_VERSION=v1.8.1",
		"systemctl restart gw-caddy.service",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q in build calls:\n%s", want, joined)
		}
	}

	// 3. Re-running with unchanged versions is up-to-date and does not rebuild.
	r.calls = nil
	res2, err := u.UpdateStack(context.Background(), st, rootUser, Options{StateDir: stateDir, Force: true})
	if err != nil || len(res2) != 1 || res2[0].Action != "up-to-date" {
		t.Fatalf("expected up-to-date on second run, got (%+v, %v)", res2, err)
	}
	if strings.Contains(strings.Join(r.calls, "\n"), "podman build") {
		t.Fatalf("up-to-date build must not run podman build: %v", r.calls)
	}

	// 4. Newer plugin version triggers rebuild. Restart failure rolls back to previous image ID.
	modSel.versions["github.com/caddy-dns/cloudflare"] = "v0.2.5"
	r.restartCount = 0
	r.restartFailOnce = true
	r.calls = nil
	res3, err := u.UpdateStack(context.Background(), st, rootUser, Options{StateDir: stateDir, Force: true})
	if err == nil || len(res3) != 1 || res3[0].Action != "rolled-back" {
		t.Fatalf("expected rolled-back on restart failure, got (%+v, %v)", res3, err)
	}
	if r.localID != "built-img-id" {
		t.Fatalf("expected rollback to previous image ID built-img-id, got %q", r.localID)
	}

	// 5. Stalled podman build respects BuildTimeout.
	r.restartFailOnce = false
	r.buildStall = true
	res4, err := u.UpdateStack(context.Background(), st, rootUser, Options{
		StateDir:     stateDir,
		Force:        true,
		BuildTimeout: 25 * time.Millisecond,
	})
	if err == nil || !errors.Is(err, context.DeadlineExceeded) || len(res4) != 1 || res4[0].Action != "error" {
		t.Fatalf("expected build deadline exceeded error, got (%+v, %v)", res4, err)
	}
}

func TestUpdaterBuildPullNewerWithoutBaseImage(t *testing.T) {
	st := &config.Stack{
		Name: "pm",
		Update: config.UpdateSpec{
			Mode:       "delayed",
			MinAgeDays: 7,
			Builds: []config.UpdateBuildSpec{{
				Containerfile: "pm-server.containerfile",
				LocalImage:    "localhost/phonemon-server:latest",
				Service:       "pm-pm.service",
				GoModules: []config.UpdateGoModuleSpec{
					{Module: "github.com/example/mod", BuildArg: "MOD_VERSION"},
				},
			}},
		},
	}
	rootUser := execx.TargetUser{Name: "root", UID: 0, GID: 0, Home: "/root"}
	r := &mockUpdaterRunner{localID: "prev-pm-id", serviceActive: true}
	var buf bytes.Buffer
	u := New(r, &stubSelector{}, &buf)
	u.ModuleSelector = &stubModuleSelector{versions: map[string]string{"github.com/example/mod": "v1.0.0"}}

	res, err := u.UpdateStack(context.Background(), st, rootUser, Options{StateDir: t.TempDir()})
	if err != nil || len(res) != 1 || res[0].Action != "updated" {
		t.Fatalf("expected updated build, got (%+v, %v)", res, err)
	}
	joined := strings.Join(r.calls, "\n")
	if !strings.Contains(joined, "podman build --pull=newer") {
		t.Fatalf("expected --pull=newer when BaseImage is nil, calls:\n%s", joined)
	}
}

type cancelAwareRollbackRunner struct {
	base                  *mockUpdaterRunner
	cancelOnFirstRestart  bool
	cancelOnIsActive      bool
	cancelFn              context.CancelFunc
	rollbackTagDeadline   bool
	rollbackRestDeadline  bool
	sawRollbackTag        bool
	sawRollbackRestart    bool
	firstRestartCancelled bool
}

func (r *cancelAwareRollbackRunner) LookPath(file string) (string, error) {
	return r.base.LookPath(file)
}

func (r *cancelAwareRollbackRunner) Run(ctx context.Context, opts execx.RunOptions, name string, args ...string) (execx.Result, error) {
	if err := ctx.Err(); err != nil {
		return execx.Result{ExitCode: -1}, err
	}
	return r.base.Run(ctx, opts, name, args...)
}

func (r *cancelAwareRollbackRunner) RunAsUser(ctx context.Context, user execx.TargetUser, opts execx.RunOptions, name string, args ...string) (execx.Result, error) {
	if err := ctx.Err(); err != nil {
		return execx.Result{ExitCode: -1}, err
	}
	if name == "systemctl" && len(args) > 0 {
		sub := args[0]
		if sub == "--user" && len(args) > 1 {
			sub = args[1]
		}
		if sub == "is-active" && r.cancelOnIsActive {
			r.cancelFn()
			return execx.Result{ExitCode: -1}, context.Canceled
		}
		if sub == "restart" {
			if r.cancelOnFirstRestart && !r.firstRestartCancelled {
				r.firstRestartCancelled = true
				r.cancelFn()
				return execx.Result{ExitCode: -1}, context.Canceled
			}
			r.sawRollbackRestart = true
			if _, ok := ctx.Deadline(); ok {
				r.rollbackRestDeadline = true
			}
		}
	}
	if name == "podman" && len(args) >= 3 && args[0] == "tag" && !strings.Contains(args[1], "@sha256:") {
		r.sawRollbackTag = true
		if _, ok := ctx.Deadline(); ok {
			r.rollbackTagDeadline = true
		}
	}
	return r.base.RunAsUser(ctx, user, opts, name, args...)
}

func TestUpdaterRollbackSucceedsWhenParentContextCancelled(t *testing.T) {
	const digest = "sha256:1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef"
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
	sel := &stubSelector{cand: oci.Candidate{Repo: "docker.io/vaultwarden/server", Tag: "1.36.0", Digest: digest}}

	t.Run("restartServiceOrRollback uses detached context", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		base := &mockUpdaterRunner{localID: "prev-id", localDigest: "sha256:old", serviceActive: true}
		runner := &cancelAwareRollbackRunner{
			base:                 base,
			cancelOnFirstRestart: true,
			cancelFn:             cancel,
		}
		var buf bytes.Buffer
		u := New(runner, sel, &buf)
		res, err := u.UpdateStack(ctx, st, rootUser, Options{StateDir: t.TempDir()})
		if err == nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled error, got (%+v, %v)", res, err)
		}
		if len(res) != 1 || res[0].Action != "rolled-back" {
			t.Fatalf("expected rolled-back action, got %+v", res)
		}
		if !runner.sawRollbackTag || !runner.rollbackTagDeadline {
			t.Fatalf("expected rollback podman tag with deadline, saw=%v deadline=%v", runner.sawRollbackTag, runner.rollbackTagDeadline)
		}
		if !runner.sawRollbackRestart || !runner.rollbackRestDeadline {
			t.Fatalf("expected rollback systemctl restart with deadline, saw=%v deadline=%v", runner.sawRollbackRestart, runner.rollbackRestDeadline)
		}
		if base.localID != "prev-id" {
			t.Fatalf("expected localID restored to prev-id, got %q", base.localID)
		}
	})

	t.Run("rollbackImageTag uses detached context", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		base := &mockUpdaterRunner{localID: "prev-id", localDigest: "sha256:old", serviceActive: true}
		runner := &cancelAwareRollbackRunner{
			base:             base,
			cancelOnIsActive: true,
			cancelFn:         cancel,
		}
		var buf bytes.Buffer
		u := New(runner, sel, &buf)
		res, err := u.UpdateStack(ctx, st, rootUser, Options{StateDir: t.TempDir()})
		if err == nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled error, got (%+v, %v)", res, err)
		}
		if len(res) != 1 || res[0].Action != "rolled-back" {
			t.Fatalf("expected rolled-back action, got %+v", res)
		}
		if !runner.sawRollbackTag || !runner.rollbackTagDeadline {
			t.Fatalf("expected rollback podman tag with deadline, saw=%v deadline=%v", runner.sawRollbackTag, runner.rollbackTagDeadline)
		}
		if base.localID != "prev-id" {
			t.Fatalf("expected localID restored to prev-id, got %q", base.localID)
		}
	})
}

func TestUpdaterPrunesUnusedImagesAfterSuccessfulUpdate(t *testing.T) {
	const digest = "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	rootUser := execx.TargetUser{Name: "root", UID: 0, GID: 0, Home: "/root"}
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
	sel := &stubSelector{cand: oci.Candidate{
		Repo:   "docker.io/vaultwarden/server",
		Tag:    "1.34.0",
		Digest: digest,
	}}

	t.Run("prunes after active update and skips on up-to-date rerun", func(t *testing.T) {
		stateDir := t.TempDir()
		r := &mockUpdaterRunner{localID: "prev-id", localDigest: "sha256:old", serviceActive: true}
		var buf bytes.Buffer
		u := New(r, sel, &buf)

		res, err := u.UpdateStack(context.Background(), st, rootUser, Options{StateDir: stateDir})
		if err != nil || len(res) != 1 || res[0].Action != "updated" {
			t.Fatalf("update failed: res=%+v err=%v", res, err)
		}
		if !strings.Contains(strings.Join(r.calls, "\n"), "podman image prune --all --force") {
			t.Fatalf("expected podman image prune --all --force after update, got:\n%s", strings.Join(r.calls, "\n"))
		}

		r.calls = nil
		res2, err := u.UpdateStack(context.Background(), st, rootUser, Options{StateDir: stateDir, Force: true})
		if err != nil || len(res2) != 1 || res2[0].Action != "up-to-date" {
			t.Fatalf("expected up-to-date rerun, got res=%+v err=%v", res2, err)
		}
		if strings.Contains(strings.Join(r.calls, "\n"), "podman image prune") {
			t.Fatalf("up-to-date rerun must not prune images, got:\n%s", strings.Join(r.calls, "\n"))
		}
	})

	t.Run("does not prune on dry run or rollback", func(t *testing.T) {
		rDry := &mockUpdaterRunner{localID: "prev-id", localDigest: "sha256:old", serviceActive: true}
		uDry := New(rDry, sel, &bytes.Buffer{})
		if _, err := uDry.UpdateStack(context.Background(), st, rootUser, Options{StateDir: t.TempDir(), DryRun: true}); err != nil {
			t.Fatalf("dry run failed: %v", err)
		}
		if strings.Contains(strings.Join(rDry.calls, "\n"), "podman image prune") {
			t.Fatalf("dry run must not prune images: %v", rDry.calls)
		}

		rFail := &mockUpdaterRunner{localID: "prev-id", localDigest: "sha256:old", restartFailOnce: true, serviceActive: true}
		uFail := New(rFail, sel, &bytes.Buffer{})
		if _, err := uFail.UpdateStack(context.Background(), st, rootUser, Options{StateDir: t.TempDir()}); err == nil {
			t.Fatal("expected restart failure")
		}
		if strings.Contains(strings.Join(rFail.calls, "\n"), "podman image prune") {
			t.Fatalf("failed update must not prune images: %v", rFail.calls)
		}
	})

	t.Run("prunes only dangling images when updated service is inactive", func(t *testing.T) {
		r := &mockUpdaterRunner{localID: "prev-id", localDigest: "sha256:old", serviceActive: false}
		var buf bytes.Buffer
		u := New(r, sel, &buf)
		res, err := u.UpdateStack(context.Background(), st, rootUser, Options{StateDir: t.TempDir()})
		if err != nil || len(res) != 1 || res[0].Action != "updated" {
			t.Fatalf("inactive service update failed: res=%+v err=%v", res, err)
		}
		joined := strings.Join(r.calls, "\n")
		if !strings.Contains(joined, "podman image prune --force") {
			t.Fatalf("inactive service update must run dangling-only prune, got:\n%s", joined)
		}
		if strings.Contains(joined, "podman image prune --all") {
			t.Fatalf("inactive service update must not pass --all to prune, got:\n%s", joined)
		}
		if !strings.Contains(buf.String(), "Pruning dangling images") {
			t.Fatalf("expected dangling prune log message, got %q", buf.String())
		}
	})

	t.Run("multi-service stack drops --all when up-to-date service is inactive", func(t *testing.T) {
		const (
			digestA = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
			digestB = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
		)
		multiStack := &config.Stack{
			Name: "multi",
			Update: config.UpdateSpec{
				Mode:       "delayed",
				MinAgeDays: 7,
				Images: []config.UpdateImageSpec{
					{
						Repo:       "docker.io/example/svc-a",
						LocalImage: "docker.io/example/svc-a:latest",
						TagPattern: `^[0-9]+\.[0-9]+\.[0-9]+$`,
						Service:    "multi-a.service",
					},
					{
						Repo:       "docker.io/example/svc-b",
						LocalImage: "docker.io/example/svc-b:latest",
						TagPattern: `^[0-9]+\.[0-9]+\.[0-9]+$`,
						Service:    "multi-b.service",
					},
				},
			},
		}
		multiSel := &mapSelector{
			cands: map[string]oci.Candidate{
				"docker.io/example/svc-a": {Repo: "docker.io/example/svc-a", Tag: "2.0.0", Digest: digestA},
				"docker.io/example/svc-b": {Repo: "docker.io/example/svc-b", Tag: "1.0.0", Digest: digestB},
			},
		}

		// Service A updates (active), Service B is up-to-date (inactive) -> dangling-only prune.
		rInactiveB := &mockUpdaterRunner{
			localID: "prev-id",
			localDigests: map[string]string{
				"docker.io/example/svc-a:latest": "sha256:old-a",
				"docker.io/example/svc-b:latest": digestB,
			},
			serviceActiveMap: map[string]bool{
				"multi-a.service": true,
				"multi-b.service": false,
			},
		}
		var bufInactive bytes.Buffer
		uInactive := New(rInactiveB, multiSel, &bufInactive)
		res, err := uInactive.UpdateStack(context.Background(), multiStack, rootUser, Options{StateDir: t.TempDir()})
		if err != nil || len(res) != 2 || res[0].Action != "updated" || res[1].Action != "up-to-date" {
			t.Fatalf("unexpected multi-service result: res=%+v err=%v", res, err)
		}
		joined := strings.Join(rInactiveB.calls, "\n")
		if !strings.Contains(joined, "podman image prune --force") {
			t.Fatalf("expected dangling-only prune, got:\n%s", joined)
		}
		if strings.Contains(joined, "podman image prune --all") {
			t.Fatalf("must not pass --all when up-to-date service is inactive, got:\n%s", joined)
		}

		// Service A updates (active), Service B is up-to-date (active) -> full --all prune.
		rActiveB := &mockUpdaterRunner{
			localID: "prev-id",
			localDigests: map[string]string{
				"docker.io/example/svc-a:latest": "sha256:old-a",
				"docker.io/example/svc-b:latest": digestB,
			},
			serviceActiveMap: map[string]bool{
				"multi-a.service": true,
				"multi-b.service": true,
			},
		}
		uActive := New(rActiveB, multiSel, &bytes.Buffer{})
		res2, err := uActive.UpdateStack(context.Background(), multiStack, rootUser, Options{StateDir: t.TempDir()})
		if err != nil || len(res2) != 2 || res2[0].Action != "updated" || res2[1].Action != "up-to-date" {
			t.Fatalf("unexpected all-active multi-service result: res=%+v err=%v", res2, err)
		}
		if !strings.Contains(strings.Join(rActiveB.calls, "\n"), "podman image prune --all --force") {
			t.Fatalf("expected --all prune when every tracked service is active, got:\n%s", strings.Join(rActiveB.calls, "\n"))
		}
	})

	t.Run("logs warning on prune error without failing update", func(t *testing.T) {
		r := &mockUpdaterRunner{localID: "prev-id", localDigest: "sha256:old", serviceActive: true, pruneErr: errors.New("prune failed")}
		var buf bytes.Buffer
		u := New(r, sel, &buf)
		res, err := u.UpdateStack(context.Background(), st, rootUser, Options{StateDir: t.TempDir()})
		if err != nil || len(res) != 1 || res[0].Action != "updated" {
			t.Fatalf("prune failure should warn without failing update: res=%+v err=%v", res, err)
		}
		if !strings.Contains(buf.String(), "[WARN] Image prune failed for vw") {
			t.Fatalf("expected warn log for prune failure, got %q", buf.String())
		}
	})

	t.Run("returns context error if canceled during prune", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		r := &mockUpdaterRunner{
			localID:       "prev-id",
			localDigest:   "sha256:old",
			serviceActive: true,
			pruneErr:      context.Canceled,
			cancelOnPrune: cancel,
		}
		u := New(r, sel, &bytes.Buffer{})
		if _, err := u.UpdateStack(ctx, st, rootUser, Options{StateDir: t.TempDir()}); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	})
}

func TestUpdaterWarnsOnNewerMajorTag(t *testing.T) {
	const digest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	rootUser := execx.TargetUser{Name: "root", UID: 0, GID: 0, Home: "/root"}

	assertWarning := func(t *testing.T, logOut, wantTag, stackName string) {
		t.Helper()
		for _, want := range []string{
			"[WARN] Newer major tag " + wantTag,
			"stacks/" + stackName + "/stack.toml",
			"sudo podctl apply " + stackName + " && sudo podctl update run " + stackName,
		} {
			if !strings.Contains(logOut, want) {
				t.Fatalf("expected %q in warning log, got %q", want, logOut)
			}
		}
	}

	t.Run("image check and run warn on newer major when updated or up-to-date", func(t *testing.T) {
		st := &config.Stack{
			Name: "fj",
			Update: config.UpdateSpec{
				Mode:       "delayed",
				MinAgeDays: 7,
				Images: []config.UpdateImageSpec{{
					Repo:       "codeberg.org/forgejo/forgejo",
					LocalImage: "codeberg.org/forgejo/forgejo:17",
					TagPattern: `^17\.[0-9]+\.[0-9]+$`,
					Service:    "fj-fj.service",
				}},
			},
		}
		sel := &stubSelector{cand: oci.Candidate{
			Repo:          "codeberg.org/forgejo/forgejo",
			Tag:           "17.2.1",
			Digest:        digest,
			NewerMajorTag: "18.0.0",
		}}
		stateDir := t.TempDir()
		r := &mockUpdaterRunner{localID: "prev-id", localDigest: "sha256:old", serviceActive: true}

		// DryRun (update check) before update.
		var checkBuf bytes.Buffer
		uCheck := New(r, sel, &checkBuf)
		checkRes, err := uCheck.UpdateStack(context.Background(), st, rootUser, Options{StateDir: stateDir, DryRun: true})
		if err != nil || len(checkRes) != 1 || checkRes[0].Action != "would-update" || checkRes[0].NewerMajorTag != "18.0.0" {
			t.Fatalf("unexpected dry-run result: res=%+v err=%v", checkRes, err)
		}
		assertWarning(t, checkBuf.String(), "18.0.0", "fj")

		// Live run (update run) transitions to updated.
		var runBuf bytes.Buffer
		uRun := New(r, sel, &runBuf)
		runRes, err := uRun.UpdateStack(context.Background(), st, rootUser, Options{StateDir: stateDir})
		if err != nil || len(runRes) != 1 || runRes[0].Action != "updated" || runRes[0].NewerMajorTag != "18.0.0" {
			t.Fatalf("unexpected run result: res=%+v err=%v", runRes, err)
		}
		assertWarning(t, runBuf.String(), "18.0.0", "fj")

		// Up-to-date check still warns about the newer major tag.
		var upToDateCheckBuf bytes.Buffer
		uCheck2 := New(r, sel, &upToDateCheckBuf)
		checkRes2, err := uCheck2.UpdateStack(context.Background(), st, rootUser, Options{StateDir: stateDir, DryRun: true})
		if err != nil || len(checkRes2) != 1 || checkRes2[0].Action != "up-to-date" || checkRes2[0].NewerMajorTag != "18.0.0" {
			t.Fatalf("unexpected up-to-date check result: res=%+v err=%v", checkRes2, err)
		}
		assertWarning(t, upToDateCheckBuf.String(), "18.0.0", "fj")

		// Up-to-date live run still warns about the newer major tag.
		var upToDateRunBuf bytes.Buffer
		uRun2 := New(r, sel, &upToDateRunBuf)
		runRes2, err := uRun2.UpdateStack(context.Background(), st, rootUser, Options{StateDir: stateDir, Force: true})
		if err != nil || len(runRes2) != 1 || runRes2[0].Action != "up-to-date" || runRes2[0].NewerMajorTag != "18.0.0" {
			t.Fatalf("unexpected up-to-date run result: res=%+v err=%v", runRes2, err)
		}
		assertWarning(t, upToDateRunBuf.String(), "18.0.0", "fj")
	})

	t.Run("build base_image check and run warn on newer major", func(t *testing.T) {
		st := &config.Stack{
			Name: "gw",
			Update: config.UpdateSpec{
				Mode:       "delayed",
				MinAgeDays: 7,
				Builds: []config.UpdateBuildSpec{{
					Containerfile: "caddy-custom.containerfile",
					LocalImage:    "localhost/caddy-cloudflare:latest",
					Service:       "gw-caddy.service",
					BaseImage: &config.UpdateBuildBaseSpec{
						Repo:       "docker.io/caddy",
						TagPattern: `^2\.[0-9]+\.[0-9]+$`,
						BuildArg:   "CADDY_VERSION",
					},
				}},
			},
		}
		sel := &stubSelector{cand: oci.Candidate{
			Repo:          "docker.io/caddy",
			Tag:           "2.11.9",
			Digest:        digest,
			NewerMajorTag: "3.0.0",
		}}
		stateDir := t.TempDir()
		r := &mockUpdaterRunner{localID: "prev-caddy-id", serviceActive: true}

		var dryBuf bytes.Buffer
		uDry := New(r, sel, &dryBuf)
		dryRes, err := uDry.UpdateStack(context.Background(), st, rootUser, Options{StateDir: stateDir, DryRun: true})
		if err != nil || len(dryRes) != 1 || dryRes[0].Action != "would-update" || dryRes[0].NewerMajorTag != "3.0.0" {
			t.Fatalf("unexpected dry-run build result: res=%+v err=%v", dryRes, err)
		}
		assertWarning(t, dryBuf.String(), "3.0.0", "gw")

		var runBuf bytes.Buffer
		uRun := New(r, sel, &runBuf)
		runRes, err := uRun.UpdateStack(context.Background(), st, rootUser, Options{StateDir: stateDir})
		if err != nil || len(runRes) != 1 || runRes[0].Action != "updated" || runRes[0].NewerMajorTag != "3.0.0" {
			t.Fatalf("unexpected live build result: res=%+v err=%v", runRes, err)
		}
		assertWarning(t, runBuf.String(), "3.0.0", "gw")
	})
}

type stubReleaseSelector struct {
	stubSelector
	gotGitHubRepo string
}

func (s *stubReleaseSelector) SelectEligibleWithGitHubReleases(_ context.Context, _, githubRepo, _ string, _ time.Duration, _ time.Time) (oci.Candidate, error) {
	s.gotGitHubRepo = githubRepo
	return s.cand, s.err
}

func TestUpdaterDispatchesGitHubReleases(t *testing.T) {
	digest := "sha256:" + strings.Repeat("5", 64)
	sel := &stubReleaseSelector{
		stubSelector: stubSelector{
			cand: oci.Candidate{
				Repo:   "ghcr.io/immich-app/immich-server",
				Tag:    "v4.0.0",
				Digest: digest,
			},
		},
	}
	st := &config.Stack{
		Name: "immich",
		Update: config.UpdateSpec{
			Mode:       "delayed",
			MinAgeDays: 7,
			Images: []config.UpdateImageSpec{{
				Repo:       "ghcr.io/immich-app/immich-server",
				LocalImage: "ghcr.io/immich-app/immich-server:v4",
				TagPattern: `^v4\.[0-9]+\.[0-9]+$`,
				GitHubRepo: "immich-app/immich",
				Service:    "immich-server.service",
			}},
		},
	}
	var buf bytes.Buffer
	r := &mockUpdaterRunner{localID: "old-id", serviceActive: true}
	u := New(r, sel, &buf)
	res, err := u.UpdateStack(context.Background(), st, execx.TargetUser{Name: "root", UID: 0, GID: 0, Home: "/root"}, Options{
		StateDir: t.TempDir(),
		DryRun:   true,
	})
	if err != nil || len(res) != 1 || res[0].Action != "would-update" {
		t.Fatalf("unexpected result: res=%+v err=%v", res, err)
	}
	if sel.gotGitHubRepo != "immich-app/immich" {
		t.Fatalf("gotGitHubRepo = %q, want immich-app/immich", sel.gotGitHubRepo)
	}
}

type countingSelector struct {
	cand  oci.Candidate
	err   error
	calls int
}

func (s *countingSelector) SelectEligible(_ context.Context, _, _ string, _ time.Duration, _ time.Time) (oci.Candidate, error) {
	s.calls++
	return s.cand, s.err
}

func TestUpdaterCachesSharedImageSelectionAcrossStacks(t *testing.T) {
	digest := "sha256:" + strings.Repeat("7", 64)
	sel := &countingSelector{
		cand: oci.Candidate{
			Repo:   "ghcr.io/tailscale/tailscale",
			Tag:    "v1.90.0",
			Digest: digest,
		},
	}
	makeStack := func(name, service string) *config.Stack {
		return &config.Stack{
			Name: name,
			Update: config.UpdateSpec{
				Mode:       "delayed",
				MinAgeDays: 7,
				Images: []config.UpdateImageSpec{{
					Repo:       "ghcr.io/tailscale/tailscale",
					LocalImage: "ghcr.io/tailscale/tailscale:stable",
					TagPattern: `^v[0-9]+\.[0-9]+\.[0-9]+$`,
					Service:    service,
				}},
			},
		}
	}

	var buf bytes.Buffer
	r := &mockUpdaterRunner{localID: "old-id", serviceActive: true}
	u := New(r, sel, &buf)
	rootUser := execx.TargetUser{Name: "root", UID: 0, GID: 0, Home: "/root"}

	for _, tc := range []struct {
		name    string
		service string
	}{
		{name: "gw", service: "gw-ts.service"},
		{name: "vw", service: "vw-ts.service"},
		{name: "immich", service: "immich-ts.service"},
	} {
		res, err := u.UpdateStack(context.Background(), makeStack(tc.name, tc.service), rootUser, Options{
			StateDir: t.TempDir(),
			DryRun:   true,
		})
		if err != nil || len(res) != 1 || res[0].Action != "would-update" {
			t.Fatalf("stack %s: unexpected result (%+v, %v)", tc.name, res, err)
		}
	}
	if sel.calls != 1 {
		t.Fatalf("expected 1 registry lookup across 3 stacks, got %d", sel.calls)
	}
}

type mapSelector struct {
	cands map[string]oci.Candidate
}

func (m *mapSelector) SelectEligible(_ context.Context, repo, _ string, _ time.Duration, _ time.Time) (oci.Candidate, error) {
	cand, ok := m.cands[repo]
	if !ok {
		return oci.Candidate{}, errors.New("not found")
	}
	return cand, nil
}

func TestUpdaterNilNowDefaultsToTimeNow(t *testing.T) {
	digest := "sha256:" + strings.Repeat("9", 64)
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
		Tag:    "1.34.0",
		Digest: digest,
	}}
	r := &mockUpdaterRunner{localID: "prev-id", localDigest: "sha256:old", serviceActive: true}
	// Construct Updater directly with Now == nil.
	u := &Updater{Runner: r, Selector: sel}
	res, err := u.UpdateStack(context.Background(), st, rootUser, Options{StateDir: t.TempDir(), DryRun: true})
	if err != nil || len(res) != 1 || res[0].Action != "would-update" {
		t.Fatalf("UpdateStack with nil Now failed: res=%+v err=%v", res, err)
	}
}

type cooldownCountingSelector struct {
	cand  oci.Candidate
	err   error
	calls int
}

func (c *cooldownCountingSelector) SelectEligible(_ context.Context, _, _ string, _ time.Duration, _ time.Time) (oci.Candidate, error) {
	c.calls++
	if c.err != nil {
		return oci.Candidate{}, c.err
	}
	return c.cand, nil
}

func TestUpdaterCheckIntervalCooldownAndForce(t *testing.T) {
	const digest = "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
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
	stateDir := t.TempDir()
	now := time.Date(2026, 12, 30, 15, 0, 0, 0, time.UTC)

	sel := &cooldownCountingSelector{cand: oci.Candidate{
		Repo:   "docker.io/vaultwarden/server",
		Tag:    "1.34.0",
		Digest: digest,
	}}
	r := &mockUpdaterRunner{localID: "prev-id", localDigest: "sha256:old", serviceActive: true}
	var out bytes.Buffer
	u := &Updater{
		Runner:   r,
		Selector: sel,
		Now:      func() time.Time { return now },
		Out:      &out,
	}

	// 1. First live run queries upstream and records .checked timestamp.
	res1, err := u.UpdateStack(context.Background(), st, rootUser, Options{StateDir: stateDir})
	if err != nil || len(res1) != 1 || res1[0].Action != "updated" {
		t.Fatalf("first run failed: res=%+v err=%v", res1, err)
	}
	if sel.calls != 1 {
		t.Fatalf("expected 1 selector call, got %d", sel.calls)
	}

	// 2. Second live run within 1 hour skips upstream check completely.
	now = now.Add(30 * time.Minute)
	u2 := &Updater{Runner: r, Selector: sel, Now: func() time.Time { return now }, Out: &out}
	res2, err := u2.UpdateStack(context.Background(), st, rootUser, Options{StateDir: stateDir})
	if err != nil || len(res2) != 1 || res2[0].Action != "skipped-recent" {
		t.Fatalf("expected skipped-recent within 1h: res=%+v err=%v", res2, err)
	}
	if sel.calls != 1 {
		t.Fatalf("expected 0 additional selector calls during cooldown, got %d", sel.calls)
	}

	// 3. DryRun (update check) ignores cooldown and queries upstream.
	uDry := &Updater{Runner: r, Selector: sel, Now: func() time.Time { return now }, Out: &out}
	resDry, err := uDry.UpdateStack(context.Background(), st, rootUser, Options{StateDir: stateDir, DryRun: true})
	if err != nil || len(resDry) != 1 || resDry[0].Action != "up-to-date" {
		t.Fatalf("expected dry run to bypass cooldown: res=%+v err=%v", resDry, err)
	}
	if sel.calls != 2 {
		t.Fatalf("expected selector called on DryRun, got %d", sel.calls)
	}

	// 4. Force=true ignores cooldown and queries upstream immediately.
	uForce := &Updater{Runner: r, Selector: sel, Now: func() time.Time { return now }, Out: &out}
	resForce, err := uForce.UpdateStack(context.Background(), st, rootUser, Options{StateDir: stateDir, Force: true})
	if err != nil || len(resForce) != 1 || resForce[0].Action != "up-to-date" {
		t.Fatalf("expected Force to bypass cooldown: res=%+v err=%v", resForce, err)
	}
	if sel.calls != 3 {
		t.Fatalf("expected selector called with Force=true, got %d", sel.calls)
	}

	// 5. After 1 hour elapses from the last check, live run queries upstream again.
	now = now.Add(time.Hour)
	uAfter := &Updater{Runner: r, Selector: sel, Now: func() time.Time { return now }, Out: &out}
	resAfter, err := uAfter.UpdateStack(context.Background(), st, rootUser, Options{StateDir: stateDir})
	if err != nil || len(resAfter) != 1 || resAfter[0].Action != "up-to-date" {
		t.Fatalf("expected check after 1h: res=%+v err=%v", resAfter, err)
	}
	if sel.calls != 4 {
		t.Fatalf("expected selector called after 1h, got %d", sel.calls)
	}

	// 6. Missing local image bypasses cooldown even within 1 hour.
	rMissing := &mockUpdaterRunner{localID: "", serviceActive: true}
	uMissing := &Updater{Runner: rMissing, Selector: sel, Now: func() time.Time { return now }, Out: &out}
	resMissing, err := uMissing.UpdateStack(context.Background(), st, rootUser, Options{StateDir: stateDir})
	if err != nil || len(resMissing) != 1 || resMissing[0].Action != "updated" {
		t.Fatalf("expected missing local image to bypass cooldown: res=%+v err=%v", resMissing, err)
	}
	if sel.calls != 5 {
		t.Fatalf("expected selector called when local image missing, got %d", sel.calls)
	}
}
