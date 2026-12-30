package oci

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func writeResponse(t *testing.T, w http.ResponseWriter, body string) {
	t.Helper()
	if _, err := io.WriteString(w, body); err != nil {
		t.Errorf("write test response: %v", err)
	}
}

func writeResponsef(t *testing.T, w http.ResponseWriter, format string, args ...any) {
	t.Helper()
	if _, err := fmt.Fprintf(w, format, args...); err != nil {
		t.Errorf("write test response: %v", err)
	}
}

func TestClientSelectEligibleWithAuthPaginationAndMultiArch(t *testing.T) {
	const (
		digestTooNew = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
		digestExact  = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
		platDigest   = "sha256:3333333333333333333333333333333333333333333333333333333333333333"
		cfgNew       = "sha256:4444444444444444444444444444444444444444444444444444444444444444"
		cfgExact     = "sha256:5555555555555555555555555555555555555555555555555555555555555555"
	)

	var tokenHits atomic.Int32
	var sawPageSize atomic.Bool
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			tokenHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			writeResponse(t, w, `{"token":"test-bearer-token"}`)
			return
		}
		if r.Header.Get("Authorization") != "Bearer test-bearer-token" {
			w.Header().Set("Www-Authenticate", fmt.Sprintf(`Bearer realm="%s/token",service="registry",scope="repository:org/app:pull"`, srv.URL))
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		switch r.URL.Path {
		case "/v2/org/app/tags/list":
			if r.URL.Query().Get("page") == "2" {
				writeResponse(t, w, `{"tags":["v1.10.0","v1.9.5","latest","unstable"]}`)
				return
			}
			if r.URL.Query().Get("n") == "1000" {
				sawPageSize.Store(true)
			}
			w.Header().Set("Link", `</v2/org/app/tags/list?page=2>; rel="next"`)
			writeResponse(t, w, `{"tags":["v1.8.0","v1.11.0"]}`)

		case "/v2/org/app/manifests/v1.11.0":
			// Single-arch manifest, 6d23h59m59s old (1 second too new).
			w.Header().Set("Docker-Content-Digest", digestTooNew)
			writeResponsef(t, w, `{"config":{"digest":"%s"}}`, cfgNew)

		case "/v2/org/app/manifests/v1.10.0":
			// Multi-arch OCI index, exact 7d old -> must be selected over v1.9.5.
			w.Header().Set("Docker-Content-Digest", digestExact)
			writeResponsef(t, w, `{"manifests":[{"digest":"%s","platform":{"os":"linux","architecture":"amd64"}}]}`, platDigest)

		case "/v2/org/app/manifests/" + platDigest:
			w.Header().Set("Docker-Content-Digest", platDigest)
			writeResponsef(t, w, `{"config":{"digest":"%s"}}`, cfgExact)

		case "/v2/org/app/blobs/" + cfgNew:
			writeResponse(t, w, `{"created":"2026-12-05T00:00:01Z"}`)

		case "/v2/org/app/blobs/" + cfgExact:
			writeResponse(t, w, `{"created":"2026-12-05T00:00:00Z"}`)

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	host := strings.TrimPrefix(srv.URL, "http://")
	client := &Client{
		HTTPClient: srv.Client(),
		Scheme:     "http",
		TargetOS:   "linux",
		TargetArch: "amd64",
	}

	now := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
	cand, err := client.SelectEligible(context.Background(), host+"/org/app", `^v[0-9]+\.[0-9]+\.[0-9]+$`, 7*24*time.Hour, now)
	if err != nil {
		t.Fatalf("SelectEligible failed: %v", err)
	}
	if cand.Tag != "v1.10.0" || cand.Digest != digestExact {
		t.Fatalf("unexpected candidate: %+v", cand)
	}
	if !sawPageSize.Load() {
		t.Fatal("expected tags/list request to include n=1000")
	}
	if got := tokenHits.Load(); got != 1 {
		t.Fatalf("expected 1 cached token fetch, got %d", got)
	}
}

func TestNewClientAndRedirectPolicy(t *testing.T) {
	c := NewClient()
	if c.HTTPClient == nil {
		t.Fatal("NewClient returned nil HTTPClient")
	}
	if c.HTTPClient.Timeout != 30*time.Second {
		t.Fatalf("expected 30s timeout, got %s", c.HTTPClient.Timeout)
	}
	if c.HTTPClient.CheckRedirect == nil {
		t.Fatal("NewClient did not configure CheckRedirect")
	}
	if c.Scheme != "https" || c.TargetOS != "linux" {
		t.Fatalf("unexpected client defaults: %+v", c)
	}

	httpsReq, err := http.NewRequest(http.MethodGet, "https://registry.example/v2/org/app/blobs/sha256:abc", nil)
	if err != nil {
		t.Fatal(err)
	}
	httpsReq.Header.Set("Authorization", "Bearer secret")

	downgradeReq, err := http.NewRequest(http.MethodGet, "http://registry.example/blob", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.HTTPClient.CheckRedirect(downgradeReq, []*http.Request{httpsReq}); err == nil {
		t.Fatal("expected HTTPS to HTTP downgrade redirect to fail")
	}

	crossHostReq, err := http.NewRequest(http.MethodGet, "https://cdn.example/blob", nil)
	if err != nil {
		t.Fatal(err)
	}
	crossHostReq.Header.Set("Authorization", "Bearer secret")
	if err := c.HTTPClient.CheckRedirect(crossHostReq, []*http.Request{httpsReq}); err != nil {
		t.Fatalf("expected cross-host HTTPS redirect to succeed: %v", err)
	}
	if got := crossHostReq.Header.Get("Authorization"); got != "" {
		t.Fatalf("expected Authorization header stripped on cross-host redirect, got %q", got)
	}

	sameHostReq, err := http.NewRequest(http.MethodGet, "https://registry.example/v2/other", nil)
	if err != nil {
		t.Fatal(err)
	}
	sameHostReq.Header.Set("Authorization", "Bearer secret")
	if err := c.HTTPClient.CheckRedirect(sameHostReq, []*http.Request{httpsReq}); err != nil {
		t.Fatalf("expected same-host HTTPS redirect to succeed: %v", err)
	}
	if got := sameHostReq.Header.Get("Authorization"); got != "Bearer secret" {
		t.Fatalf("expected Authorization header kept on same-host redirect, got %q", got)
	}
}

func TestClientNilHTTPClientWithBearerAuth(t *testing.T) {
	const (
		digest = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		cfg    = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			writeResponse(t, w, `{"access_token":"nil-client-token"}`)
			return
		}
		if r.Header.Get("Authorization") != "Bearer nil-client-token" {
			// Include leading whitespace to test trimmed challenge slicing.
			w.Header().Set("Www-Authenticate", fmt.Sprintf(`   Bearer realm="%s/token",service="reg"`, srv.URL))
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/v2/org/app/tags/list":
			writeResponse(t, w, `{"tags":["v1.0.0"]}`)
		case "/v2/org/app/manifests/v1.0.0":
			w.Header().Set("Docker-Content-Digest", digest)
			writeResponsef(t, w, `{"config":{"digest":"%s"}}`, cfg)
		case "/v2/org/app/blobs/" + cfg:
			writeResponse(t, w, `{"created":"2026-12-01T00:00:00Z"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	host := strings.TrimPrefix(srv.URL, "http://")
	client := &Client{
		Scheme:     "http",
		TargetOS:   "linux",
		TargetArch: "amd64",
	}

	now := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
	cand, err := client.SelectEligible(context.Background(), host+"/org/app", `^v[0-9]+\.[0-9]+\.[0-9]+$`, 24*time.Hour, now)
	if err != nil {
		t.Fatalf("SelectEligible with nil HTTPClient failed: %v", err)
	}
	if cand.Tag != "v1.0.0" || cand.Digest != digest {
		t.Fatalf("unexpected candidate: %+v", cand)
	}
}

func TestParseRepo(t *testing.T) {
	validCases := []struct {
		repo     string
		wantHost string
		wantPath string
	}{
		{repo: "nginx", wantHost: "registry-1.docker.io", wantPath: "library/nginx"},
		{repo: "vaultwarden/server", wantHost: "registry-1.docker.io", wantPath: "vaultwarden/server"},
		{repo: "docker.io/vaultwarden/server", wantHost: "registry-1.docker.io", wantPath: "vaultwarden/server"},
		{repo: "docker.io/nginx", wantHost: "registry-1.docker.io", wantPath: "library/nginx"},
		{repo: "index.docker.io/nginx", wantHost: "registry-1.docker.io", wantPath: "library/nginx"},
		{repo: "ghcr.io/tailscale/tailscale", wantHost: "ghcr.io", wantPath: "tailscale/tailscale"},
		{repo: "localhost/myapp", wantHost: "localhost", wantPath: "myapp"},
		{repo: "localhost:5000/org/app", wantHost: "localhost:5000", wantPath: "org/app"},
		{repo: "127.0.0.1:5000/org/app", wantHost: "127.0.0.1:5000", wantPath: "org/app"},
	}
	for _, tc := range validCases {
		host, path, err := ParseRepo(tc.repo)
		if err != nil {
			t.Errorf("ParseRepo(%q) returned error: %v", tc.repo, err)
			continue
		}
		if host != tc.wantHost || path != tc.wantPath {
			t.Errorf("ParseRepo(%q) = (%q, %q), want (%q, %q)", tc.repo, host, path, tc.wantHost, tc.wantPath)
		}
	}

	invalidCases := []string{
		"",
		"   ",
		"ghcr.io/",
		"docker.io/",
		"localhost:5000/",
		"vaultwarden/server:latest",
		"nginx:1.25",
		"ghcr.io/org/app?foo=1",
		"ghcr.io/org/app#frag",
		"ghcr.io/org/../secret",
		"../secret",
		"ghcr.io/org//app",
		"ghcr.io/org/app@sha256:abc",
		"/org/app",
		":5000/org/app",
		"--tls-verify=false",
		"-repo",
		" nginx",
		"nginx ",
		"\tnginx",
		"nginx\n",
		"ghcr.io/org/app\x00",
		"ghcr.io/org/app\x1f",
		"ghcr.io/org/app\x7f",
	}
	for _, repo := range invalidCases {
		if host, path, err := ParseRepo(repo); err == nil {
			t.Errorf("ParseRepo(%q) succeeded with (%q, %q), want error", repo, host, path)
		}
	}
}

func TestParseNextLinkSecurity(t *testing.T) {
	got, err := parseNextLink(`</v2/org/app/tags/list?page=2>; rel="next"`, "https", "ghcr.io")
	if err != nil || got != "https://ghcr.io/v2/org/app/tags/list?page=2" {
		t.Fatalf("unexpected relative link parse: got=%q err=%v", got, err)
	}

	got, err = parseNextLink(`<https://ghcr.io/v2/org/app/tags/list?page=2>; rel="next"`, "https", "ghcr.io")
	if err != nil || got != "https://ghcr.io/v2/org/app/tags/list?page=2" {
		t.Fatalf("unexpected same-host link parse: got=%q err=%v", got, err)
	}

	validLinks := []struct {
		name string
		hdr  string
		want string
	}{
		{
			name: "unquoted rel=next",
			hdr:  `</v2/org/app/tags/list?page=2>; rel=next`,
			want: "https://ghcr.io/v2/org/app/tags/list?page=2",
		},
		{
			name: "uppercase parameter name",
			hdr:  `</v2/org/app/tags/list?page=2>; REL=next`,
			want: "https://ghcr.io/v2/org/app/tags/list?page=2",
		},
		{
			name: "multiple params and entries",
			hdr:  `</v2/org/app/tags/list?page=1>; rel="prev", </v2/org/app/tags/list?page=3>; foo="bar"; Rel = next`,
			want: "https://ghcr.io/v2/org/app/tags/list?page=3",
		},
		{
			name: "non-matching rel ignored",
			hdr:  `</v2/org/app/tags/list?page=2>; rel="next-page"`,
			want: "",
		},
	}
	for _, tc := range validLinks {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseNextLink(tc.hdr, "https", "ghcr.io")
			if err != nil || got != tc.want {
				t.Fatalf("parseNextLink(%q) = (%q, %v), want (%q, nil)", tc.hdr, got, err, tc.want)
			}
		})
	}

	badLinks := []string{
		`<https://evil.example/v2/org/app/tags/list?page=2>; rel="next"`,
		`<http://ghcr.io/v2/org/app/tags/list?page=2>; rel="next"`,
		`<//evil.example/v2/org/app/tags/list?page=2>; rel="next"`,
		`<https://user@ghcr.io/v2/org/app/tags/list?page=2>; rel="next"`,
		`<relative/path>; rel="next"`,
		`malformed-without-brackets; rel=next`,
	}
	for _, hdr := range badLinks {
		if next, err := parseNextLink(hdr, "https", "ghcr.io"); err == nil {
			t.Errorf("parseNextLink(%q) succeeded with %q, want error", hdr, next)
		}
	}
}

func TestListTagsUnquotedNextRelPagination(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "2" {
			writeResponse(t, w, `{"tags":["v2.0.0"]}`)
			return
		}
		w.Header().Set("Link", `</v2/org/app/tags/list?page=2>; rel=next`)
		writeResponse(t, w, `{"tags":["v1.0.0"]}`)
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	c := &Client{HTTPClient: srv.Client(), Scheme: "http"}
	tags, err := c.listTags(context.Background(), u.Host, "org/app")
	if err != nil {
		t.Fatalf("listTags failed: %v", err)
	}
	if len(tags) != 2 || tags[0] != "v1.0.0" || tags[1] != "v2.0.0" {
		t.Fatalf("unexpected tags from unquoted rel=next pagination: %v", tags)
	}
}

func TestFetchBearerTokenRealmValidation(t *testing.T) {
	c := &Client{Scheme: "https"}
	badChallenges := []string{
		`Basic realm="https://auth.example/token"`,
		`Bearer realm="http://auth.example/token"`,
		`Bearer realm="/token"`,
		`Bearer realm="https://user:pass@auth.example/token"`,
	}
	for _, ch := range badChallenges {
		if _, err := c.fetchBearerToken(context.Background(), ch); err == nil {
			t.Errorf("fetchBearerToken(%q) succeeded, want error", ch)
		}
	}
}

func TestListTagsRejectsTooManyPages(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Link", `</v2/org/app/tags/list?page=next>; rel="next"`)
		writeResponse(t, w, `{"tags":["v1.0.0"]}`)
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	c := &Client{HTTPClient: srv.Client(), Scheme: "http"}
	if _, err := c.listTags(context.Background(), u.Host, "org/app"); err == nil {
		t.Fatal("expected error when tags list exceeds maxTagListPages")
	}
}

func TestInspectTagRejectsInvalidDigests(t *testing.T) {
	const validDigest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"

	var badPathCalled atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/org/app/manifests/v1.0.0":
			w.Header().Set("Docker-Content-Digest", validDigest)
			writeResponse(t, w, `{"manifests":[{"digest":"../evil","platform":{"os":"linux","architecture":"amd64"}}]}`)
		case "/v2/org/app/manifests/v2.0.0":
			w.Header().Set("Docker-Content-Digest", validDigest)
			writeResponse(t, w, `{"config":{"digest":"../etc/passwd"}}`)
		default:
			badPathCalled.Store(true)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	c := &Client{
		HTTPClient: srv.Client(),
		Scheme:     "http",
		TargetOS:   "linux",
		TargetArch: "amd64",
	}

	if _, _, err := c.inspectTag(context.Background(), u.Host, "org/app", "v1.0.0"); err == nil {
		t.Fatal("expected error for invalid platform digest")
	}
	if _, _, err := c.inspectTag(context.Background(), u.Host, "org/app", "v2.0.0"); err == nil {
		t.Fatal("expected error for invalid config digest")
	}
	if badPathCalled.Load() {
		t.Fatal("registry client requested URL built from invalid digest")
	}
}

func TestReadBodyLimitedAndContextCancel(t *testing.T) {
	if _, err := readBodyLimited(strings.NewReader("123456"), 5); err == nil {
		t.Fatal("expected oversized response error")
	}
	got, err := readBodyLimited(strings.NewReader("12345"), 5)
	if err != nil || string(got) != "12345" {
		t.Fatalf("unexpected readBodyLimited result: %q err=%v", string(got), err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v2/org/app/tags/list" {
			writeResponse(t, w, `{"tags":["v1.0.0","v1.1.0"]}`)
			cancel()
			return
		}
		t.Errorf("unexpected request after context cancel: %s", r.URL.Path)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	host := strings.TrimPrefix(srv.URL, "http://")
	c := &Client{HTTPClient: srv.Client(), Scheme: "http"}
	if _, err := c.SelectEligible(ctx, host+"/org/app", `^v[0-9]+\.[0-9]+\.[0-9]+$`, time.Hour, time.Now()); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled error, got %v", err)
	}
}

func TestClientWaitRealTimerAndCancel(t *testing.T) {
	c := &Client{}

	if err := c.wait(context.Background(), 0); err != nil {
		t.Fatalf("wait(0) returned error: %v", err)
	}

	cancelledCtx, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	if err := c.wait(cancelledCtx, 0); !errors.Is(err, context.Canceled) {
		t.Fatalf("wait(0) with cancelled context = %v, want context.Canceled", err)
	}

	if err := c.wait(context.Background(), 5*time.Millisecond); err != nil {
		t.Fatalf("wait(5ms) returned error: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := c.wait(ctx, 10*time.Second)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("wait(10s) with 20ms timeout = %v, want context.DeadlineExceeded", err)
	}
	if elapsed := time.Since(start); elapsed >= time.Second {
		t.Fatalf("wait did not cancel promptly: elapsed %v", elapsed)
	}
}

func TestClientSelectEligibleVariantSuffix(t *testing.T) {
	const (
		digest17 = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		digest16 = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		cfg17    = "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
		cfg16    = "sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/forgejo/forgejo/tags/list":
			writeResponse(t, w, `{"tags":["16.0.9-rootless","17.0.4-rootless","17.0.5-rc1-rootless","17.0.4","17-rootless"]}`)
		case "/v2/forgejo/forgejo/manifests/17.0.4-rootless":
			w.Header().Set("Docker-Content-Digest", digest17)
			writeResponsef(t, w, `{"config":{"digest":"%s"}}`, cfg17)
		case "/v2/forgejo/forgejo/manifests/16.0.9-rootless":
			w.Header().Set("Docker-Content-Digest", digest16)
			writeResponsef(t, w, `{"config":{"digest":"%s"}}`, cfg16)
		case "/v2/forgejo/forgejo/blobs/" + cfg17:
			writeResponse(t, w, `{"created":"2026-12-01T00:00:00Z"}`)
		case "/v2/forgejo/forgejo/blobs/" + cfg16:
			writeResponse(t, w, `{"created":"2026-11-01T00:00:00Z"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	host := strings.TrimPrefix(srv.URL, "http://")
	client := &Client{
		HTTPClient: srv.Client(),
		Scheme:     "http",
		TargetOS:   "linux",
		TargetArch: "amd64",
	}

	now := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
	cand, err := client.SelectEligible(context.Background(), host+"/forgejo/forgejo", `^[0-9]+\.[0-9]+\.[0-9]+-rootless$`, 7*24*time.Hour, now)
	if err != nil {
		t.Fatalf("SelectEligible rootless failed: %v", err)
	}
	if cand.Tag != "17.0.4-rootless" || cand.Digest != digest17 {
		t.Fatalf("unexpected rootless candidate: %+v", cand)
	}

	// Anchored pattern without suffix must still reject -rootless tags.
	if _, err := client.SelectEligible(context.Background(), host+"/forgejo/forgejo", `^16\.[0-9]+\.[0-9]+$`, 7*24*time.Hour, now); err == nil {
		t.Fatal("expected error when anchored tag_pattern excludes -rootless tags")
	}
}

func TestClientSelectEligibleRejectsNegativeMinAge(t *testing.T) {
	c := NewClient()
	_, err := c.SelectEligible(context.Background(), "ghcr.io/org/app", `^v[0-9]+\.[0-9]+\.[0-9]+$`, -time.Second, time.Now())
	if err == nil || !strings.Contains(err.Error(), "non-negative") {
		t.Fatalf("expected non-negative minimum age error, got %v", err)
	}
}

func TestClientSelectEligiblePreservesInvalidDigestError(t *testing.T) {
	const cfgDigest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/org/app/tags/list":
			writeResponse(t, w, `{"tags":["v1.0.0"]}`)
		case "/v2/org/app/manifests/v1.0.0":
			w.Header().Set("Docker-Content-Digest", "not-a-valid-digest")
			writeResponsef(t, w, `{"config":{"digest":"%s"}}`, cfgDigest)
		case "/v2/org/app/blobs/" + cfgDigest:
			writeResponse(t, w, `{"created":"2026-12-01T00:00:00Z"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	host := strings.TrimPrefix(srv.URL, "http://")
	c := &Client{HTTPClient: srv.Client(), Scheme: "http"}
	now := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)

	_, err := c.SelectEligible(context.Background(), host+"/org/app", `^v[0-9]+\.[0-9]+\.[0-9]+$`, 24*time.Hour, now)
	if err == nil {
		t.Fatal("expected error for invalid digest header")
	}
	if !strings.Contains(err.Error(), "invalid digest") {
		t.Fatalf("expected invalid digest error, got: %v", err)
	}
	if strings.Contains(err.Error(), "minimum age") {
		t.Fatalf("invalid digest must not report minimum age error, got: %v", err)
	}
}

func TestClientSelectEligibleDetectsNewerMajorTag(t *testing.T) {
	const (
		digest17 = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
		digest18 = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
		cfg17    = "sha256:3333333333333333333333333333333333333333333333333333333333333333"
		cfg18    = "sha256:4444444444444444444444444444444444444444444444444444444444444444"
	)

	now := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)

	tests := []struct {
		name         string
		tagPattern   string
		tagsJSON     string
		created18    string
		fail18       bool
		wantTag      string
		wantNewMajor string
	}{
		{
			name:         "eligible_newer_major",
			tagPattern:   `^17\.[0-9]+\.[0-9]+-rootless$`,
			tagsJSON:     `{"tags":["17.0.4-rootless","18.0.1-rootless"]}`,
			created18:    "2026-12-01T00:00:00Z",
			wantTag:      "17.0.4-rootless",
			wantNewMajor: "18.0.1-rootless",
		},
		{
			name:         "too_new_major_ignored",
			tagPattern:   `^17\.[0-9]+\.[0-9]+-rootless$`,
			tagsJSON:     `{"tags":["17.0.4-rootless","18.0.1-rootless"]}`,
			created18:    "2026-12-19T00:00:00Z",
			wantTag:      "17.0.4-rootless",
			wantNewMajor: "",
		},
		{
			name:         "unanchored_pattern_skips_major_check",
			tagPattern:   `17\.[0-9]+\.[0-9]+-rootless$`,
			tagsJSON:     `{"tags":["17.0.4-rootless","18.0.1-rootless"]}`,
			created18:    "2026-12-01T00:00:00Z",
			wantTag:      "17.0.4-rootless",
			wantNewMajor: "",
		},
		{
			name:         "advisory_lookup_error_does_not_fail_update",
			tagPattern:   `^17\.[0-9]+\.[0-9]+-rootless$`,
			tagsJSON:     `{"tags":["17.0.4-rootless","18.0.1-rootless"]}`,
			fail18:       true,
			wantTag:      "17.0.4-rootless",
			wantNewMajor: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v2/forgejo/forgejo/tags/list":
					writeResponse(t, w, tc.tagsJSON)
				case "/v2/forgejo/forgejo/manifests/17.0.4-rootless":
					w.Header().Set("Docker-Content-Digest", digest17)
					writeResponsef(t, w, `{"config":{"digest":"%s"}}`, cfg17)
				case "/v2/forgejo/forgejo/manifests/18.0.1-rootless":
					if tc.fail18 {
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
					w.Header().Set("Docker-Content-Digest", digest18)
					writeResponsef(t, w, `{"config":{"digest":"%s"}}`, cfg18)
				case "/v2/forgejo/forgejo/blobs/" + cfg17:
					writeResponse(t, w, `{"created":"2026-12-01T00:00:00Z"}`)
				case "/v2/forgejo/forgejo/blobs/" + cfg18:
					writeResponsef(t, w, `{"created":"%s"}`, tc.created18)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()

			host := strings.TrimPrefix(srv.URL, "http://")
			c := &Client{HTTPClient: srv.Client(), Scheme: "http"}
			cand, err := c.SelectEligible(context.Background(), host+"/forgejo/forgejo", tc.tagPattern, 7*24*time.Hour, now)
			if err != nil {
				t.Fatalf("SelectEligible failed: %v", err)
			}
			if cand.Tag != tc.wantTag {
				t.Fatalf("Tag = %q, want %q", cand.Tag, tc.wantTag)
			}
			if cand.NewerMajorTag != tc.wantNewMajor {
				t.Fatalf("NewerMajorTag = %q, want %q", cand.NewerMajorTag, tc.wantNewMajor)
			}
		})
	}
}

func TestClientSelectEligibleWithGitHubReleases(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	digest401 := "sha256:" + strings.Repeat("a", 64)
	cfg401 := "sha256:" + strings.Repeat("b", 64)
	digest400 := "sha256:" + strings.Repeat("c", 64)
	cfg400 := "sha256:" + strings.Repeat("d", 64)
	digest500 := "sha256:" + strings.Repeat("e", 64)
	cfg500 := "sha256:" + strings.Repeat("f", 64)

	var tagsListCalled bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/immich-app/immich/releases":
			writeResponse(t, w, `[
				{"tag_name":"v5.0.0","draft":false},
				{"tag_name":"v4.9.9","draft":true},
				{"tag_name":"v4.0.1","draft":false},
				{"tag_name":"v4.0.0","draft":false},
				{"tag_name":"v3.4.3","draft":false}
			]`)
		case "/v2/immich-app/immich-server/tags/list":
			tagsListCalled = true
			w.WriteHeader(http.StatusTooManyRequests)
		case "/v2/immich-app/immich-server/manifests/v4.0.1":
			w.Header().Set("Docker-Content-Digest", digest401)
			writeResponsef(t, w, `{"config":{"digest":"%s"}}`, cfg401)
		case "/v2/immich-app/immich-server/manifests/v4.0.0":
			w.Header().Set("Docker-Content-Digest", digest400)
			writeResponsef(t, w, `{"config":{"digest":"%s"}}`, cfg400)
		case "/v2/immich-app/immich-server/manifests/v5.0.0":
			w.Header().Set("Docker-Content-Digest", digest500)
			writeResponsef(t, w, `{"config":{"digest":"%s"}}`, cfg500)
		case "/v2/immich-app/immich-server/blobs/" + cfg401:
			// Newer than 7 days: should be skipped.
			writeResponse(t, w, `{"created":"2026-12-22T00:00:00Z"}`)
		case "/v2/immich-app/immich-server/blobs/" + cfg400:
			// Older than 7 days: eligible.
			writeResponse(t, w, `{"created":"2026-12-15T00:00:00Z"}`)
		case "/v2/immich-app/immich-server/blobs/" + cfg500:
			// Older than 7 days: triggers NewerMajorTag warning.
			writeResponse(t, w, `{"created":"2026-12-10T00:00:00Z"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	host := strings.TrimPrefix(srv.URL, "http://")
	c := &Client{HTTPClient: srv.Client(), Scheme: "http", GitHubAPIBase: srv.URL}
	cand, err := c.SelectEligibleWithGitHubReleases(context.Background(), host+"/immich-app/immich-server", "immich-app/immich", `^v4\.[0-9]+\.[0-9]+$`, 7*24*time.Hour, now)
	if err != nil {
		t.Fatalf("SelectEligibleWithGitHubReleases failed: %v", err)
	}
	if tagsListCalled {
		t.Fatal("expected GitHub releases mode to skip OCI /tags/list")
	}
	if cand.Tag != "v4.0.0" || cand.Digest != digest400 || cand.NewerMajorTag != "v5.0.0" {
		t.Fatalf("unexpected candidate: %+v", cand)
	}

	if _, err := c.SelectEligibleWithGitHubReleases(context.Background(), host+"/immich-app/immich-server", "badrepo", `^v4\.[0-9]+\.[0-9]+$`, 7*24*time.Hour, now); err == nil {
		t.Fatal("expected error for invalid githubRepo")
	}
}

func TestParseRetryAfterAndComputeRetryDelay(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name       string
		header     string
		wantDelay  time.Duration
		wantParsed bool
	}{
		{name: "empty", header: "", wantDelay: 0, wantParsed: false},
		{name: "seconds", header: "5", wantDelay: 5 * time.Second, wantParsed: true},
		{name: "zero_seconds", header: "0", wantDelay: 0, wantParsed: true},
		{name: "negative_seconds", header: "-3", wantDelay: 0, wantParsed: false},
		{name: "oversized_seconds", header: "999999999999", wantDelay: time.Duration(math.MaxInt64), wantParsed: true},
		{name: "http_date_future", header: "Tue, 29 Dec 2026 12:00:12 GMT", wantDelay: 12 * time.Second, wantParsed: true},
		{name: "http_date_past", header: "Tue, 29 Dec 2026 11:59:50 GMT", wantDelay: 0, wantParsed: true},
		{name: "invalid", header: "not-a-delay", wantDelay: 0, wantParsed: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := parseRetryAfter(tc.header, now)
			if ok != tc.wantParsed || got != tc.wantDelay {
				t.Fatalf("parseRetryAfter(%q) = (%v, %v), want (%v, %v)", tc.header, got, ok, tc.wantDelay, tc.wantParsed)
			}
		})
	}

	base := 2 * time.Second
	maxDelay := 30 * time.Second
	if d := computeRetryDelay(0, "7", now, base, maxDelay); d != 7*time.Second {
		t.Fatalf("expected Retry-After 7s, got %v", d)
	}
	if d := computeRetryDelay(0, "120", now, base, maxDelay); d != maxDelay {
		t.Fatalf("expected Retry-After capped at %v, got %v", maxDelay, d)
	}
	if d := computeRetryDelay(0, "999999999999", now, base, maxDelay); d != maxDelay {
		t.Fatalf("expected oversized Retry-After capped at %v, got %v", maxDelay, d)
	}
	if d := computeRetryDelay(0, "0", now, base, maxDelay); d != base {
		t.Fatalf("expected zero Retry-After to use base %v, got %v", base, d)
	}
	if d := computeRetryDelay(0, "", now, base, maxDelay); d != 2*time.Second {
		t.Fatalf("expected attempt 0 backoff 2s, got %v", d)
	}
	if d := computeRetryDelay(2, "", now, base, maxDelay); d != 8*time.Second {
		t.Fatalf("expected attempt 2 backoff 8s, got %v", d)
	}
	if d := computeRetryDelay(6, "", now, base, maxDelay); d != maxDelay {
		t.Fatalf("expected large attempt backoff capped at %v, got %v", maxDelay, d)
	}
}

func TestClientRetriesRateLimitedRequests(t *testing.T) {
	const (
		digest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
		cfg    = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	)
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)

	var ghHits, tokenHits, blobHits atomic.Int32
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/immich-app/immich/releases":
			if ghHits.Add(1) == 1 {
				w.Header().Set("Retry-After", "3")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			writeResponse(t, w, `[{"tag_name":"v4.0.1","draft":false}]`)
		case "/token":
			if tokenHits.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			writeResponse(t, w, `{"token":"tok-1"}`)
		case "/v2/immich-app/immich-server/manifests/v4.0.1":
			if r.Header.Get("Authorization") != "Bearer tok-1" {
				w.Header().Set("Www-Authenticate", fmt.Sprintf(`Bearer realm="%s/token",service="registry",scope="repository:immich-app/immich-server:pull"`, srv.URL))
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Docker-Content-Digest", digest)
			writeResponsef(t, w, `{"config":{"digest":"%s"}}`, cfg)
		case "/v2/immich-app/immich-server/blobs/" + cfg:
			if blobHits.Add(1) <= 2 {
				w.Header().Set("Retry-After", "4")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			writeResponse(t, w, `{"created":"2026-12-20T00:00:00Z"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	var delays []time.Duration
	host := strings.TrimPrefix(srv.URL, "http://")
	c := &Client{
		HTTPClient:     srv.Client(),
		Scheme:         "http",
		GitHubAPIBase:  srv.URL,
		maxRetries:     3,
		baseRetryDelay: time.Second,
		maxRetryDelay:  10 * time.Second,
		sleep: func(_ context.Context, d time.Duration) error {
			delays = append(delays, d)
			return nil
		},
		now: func() time.Time { return now },
	}

	cand, err := c.SelectEligibleWithGitHubReleases(context.Background(), host+"/immich-app/immich-server", "immich-app/immich", `^v4\.[0-9]+\.[0-9]+$`, 7*24*time.Hour, now)
	if err != nil {
		t.Fatalf("SelectEligibleWithGitHubReleases failed: %v", err)
	}
	if cand.Tag != "v4.0.1" || cand.Digest != digest {
		t.Fatalf("unexpected candidate: %+v", cand)
	}
	if got := blobHits.Load(); got != 3 {
		t.Fatalf("expected 3 blob attempts, got %d", got)
	}
	if len(delays) != 4 {
		t.Fatalf("expected 4 backoff sleeps (1 github + 1 token + 2 blob), got %v", delays)
	}
	if delays[0] != 3*time.Second || delays[1] != time.Second || delays[2] != 4*time.Second || delays[3] != 4*time.Second {
		t.Fatalf("unexpected retry delays: %v", delays)
	}
}

func TestClientStopsInspectingOnPersistentRateLimit(t *testing.T) {
	const (
		digest1 = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
		digest2 = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
		cfg1    = "sha256:3333333333333333333333333333333333333333333333333333333333333333"
		cfg2    = "sha256:4444444444444444444444444444444444444444444444444444444444444444"
	)

	var v400ManifestHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/immich-app/immich-server/tags/list":
			writeResponse(t, w, `{"tags":["v4.0.1","v4.0.0"]}`)
		case "/v2/immich-app/immich-server/manifests/v4.0.1":
			w.Header().Set("Docker-Content-Digest", digest1)
			writeResponsef(t, w, `{"config":{"digest":"%s"}}`, cfg1)
		case "/v2/immich-app/immich-server/manifests/v4.0.0":
			v400ManifestHits.Add(1)
			w.Header().Set("Docker-Content-Digest", digest2)
			writeResponsef(t, w, `{"config":{"digest":"%s"}}`, cfg2)
		case "/v2/immich-app/immich-server/blobs/" + cfg1:
			w.WriteHeader(http.StatusTooManyRequests)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	host := strings.TrimPrefix(srv.URL, "http://")
	c := &Client{
		HTTPClient: srv.Client(),
		Scheme:     "http",
		maxRetries: 2,
		sleep:      func(context.Context, time.Duration) error { return nil },
	}
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)

	_, err := c.SelectEligible(context.Background(), host+"/immich-app/immich-server", `^v4\.[0-9]+\.[0-9]+$`, 7*24*time.Hour, now)
	if err == nil || !strings.Contains(err.Error(), "status 429") {
		t.Fatalf("expected status 429 error, got %v", err)
	}
	if got := v400ManifestHits.Load(); got != 0 {
		t.Fatalf("expected loop to stop after persistent 429, but v4.0.0 was requested %d times", got)
	}
}

func TestClientRetryHonorsContextCancellation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	host := strings.TrimPrefix(srv.URL, "http://")
	c := &Client{
		HTTPClient: srv.Client(),
		Scheme:     "http",
		maxRetries: 3,
		sleep: func(ctx context.Context, _ time.Duration) error {
			cancel()
			return ctx.Err()
		},
	}

	_, err := c.SelectEligible(ctx, host+"/org/app", `^v[0-9]+\.[0-9]+\.[0-9]+$`, time.Hour, time.Now())
	if err == nil || !strings.Contains(err.Error(), context.Canceled.Error()) {
		t.Fatalf("expected context canceled error, got %v", err)
	}
}

func TestClientReusesCachedBearerTokenAcrossCalls(t *testing.T) {
	const (
		digest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
		cfg    = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	)

	var tokenHits atomic.Int32
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			tokenHits.Add(1)
			writeResponse(t, w, `{"token":"cached-tok"}`)
			return
		}
		if r.Header.Get("Authorization") != "Bearer cached-tok" {
			w.Header().Set("Www-Authenticate", fmt.Sprintf(`Bearer realm="%s/token",service="registry",scope="repository:org/app:pull"`, srv.URL))
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/v2/org/app/tags/list":
			writeResponse(t, w, `{"tags":["v1.0.0"]}`)
		case "/v2/org/app/manifests/v1.0.0":
			w.Header().Set("Docker-Content-Digest", digest)
			writeResponsef(t, w, `{"config":{"digest":"%s"}}`, cfg)
		case "/v2/org/app/blobs/" + cfg:
			writeResponse(t, w, `{"created":"2026-12-01T00:00:00Z"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	host := strings.TrimPrefix(srv.URL, "http://")
	c := &Client{HTTPClient: srv.Client(), Scheme: "http"}
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)

	for i := 0; i < 2; i++ {
		if _, err := c.SelectEligible(context.Background(), host+"/org/app", `^v[0-9]+\.[0-9]+\.[0-9]+$`, 24*time.Hour, now); err != nil {
			t.Fatalf("call %d failed: %v", i, err)
		}
	}
	if got := tokenHits.Load(); got != 1 {
		t.Fatalf("expected 1 bearer token fetch across 2 calls, got %d", got)
	}
}

func TestParseAndCompareSemverTwoAndThreePartTags(t *testing.T) {
	cases := []struct {
		tag     string
		wantOK  bool
		wantMaj int
		wantMin int
		wantPat int
	}{
		{"v0.134", true, 0, 134, 0},
		{"v0.16", true, 0, 16, 0},
		{"0.16-alpine", true, 0, 16, 0},
		{"v1.2.3", true, 1, 2, 3},
		{"3.12.8-alpine", true, 3, 12, 8},
		{"latest", false, 0, 0, 0},
		{"v1", false, 0, 0, 0},
		{"v1.2.3.4", false, 0, 0, 0},
		{"v-1.2", false, 0, 0, 0},
	}
	for _, tc := range cases {
		got, ok := parseSemver(tc.tag)
		if ok != tc.wantOK {
			t.Fatalf("parseSemver(%q) ok=%v, want %v", tc.tag, ok, tc.wantOK)
		}
		if ok && (got.major != tc.wantMaj || got.minor != tc.wantMin || got.patch != tc.wantPat) {
			t.Fatalf("parseSemver(%q) = %+v, want %d.%d.%d", tc.tag, got, tc.wantMaj, tc.wantMin, tc.wantPat)
		}
	}

	a, _ := parseSemver("v0.134")
	b, _ := parseSemver("v0.133")
	if compareSemver(a, b) <= 0 {
		t.Fatalf("expected v0.134 > v0.133")
	}
}
