package gomod

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestEscapeModulePath(t *testing.T) {
	tests := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{in: "github.com/caddy-dns/cloudflare", want: "github.com/caddy-dns/cloudflare"},
		{in: "github.com/Azure/go-Autorest", want: "github.com/!azure/go-!autorest"},
		{in: "", wantErr: true},
		{in: "no-slash", wantErr: true},
		{in: "/leading/slash", wantErr: true},
		{in: "github.com/a/../b", wantErr: true},
		{in: "github.com/a b", wantErr: true},
	}
	for _, tc := range tests {
		got, err := EscapeModulePath(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("EscapeModulePath(%q) expected error, got %q", tc.in, got)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("EscapeModulePath(%q) = (%q, %v), want (%q, nil)", tc.in, got, err, tc.want)
		}
	}
}

func TestClientSelectEligible(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	infos := map[string]string{
		"/github.com/caddy-dns/cloudflare/@v/v0.2.5.info": now.Add(-2 * 24 * time.Hour).Format(time.RFC3339),
		"/github.com/caddy-dns/cloudflare/@v/v0.2.4.info": now.Add(-10 * 24 * time.Hour).Format(time.RFC3339),
		"/github.com/caddy-dns/cloudflare/@v/v0.2.3.info": now.Add(-30 * 24 * time.Hour).Format(time.RFC3339),
		"/github.com/!azure/mod/@v/v1.0.0.info":           now.Add(-14 * 24 * time.Hour).Format(time.RFC3339),
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/github.com/caddy-dns/cloudflare/@v/list":
			_, _ = w.Write([]byte("v0.2.3\nv0.2.4\nv0.2.5\nv0.2.6-rc.1\nv0.0.0-20260101000000-abcdef123456\n")) // Ignore test response write error.
		case "/github.com/!azure/mod/@v/list":
			_, _ = w.Write([]byte("v1.0.0\n")) // Ignore test response write error.
		default:
			ts, ok := infos[r.URL.Path]
			if !ok {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(versionInfo{Version: "ignored", Time: ts}) // Ignore test response encode error.
		}
	}))
	defer srv.Close()

	client := &Client{
		HTTPClient: srv.Client(),
		BaseURL:    srv.URL,
	}

	cand, err := client.SelectEligible(context.Background(), "github.com/caddy-dns/cloudflare", 7*24*time.Hour, now)
	if err != nil {
		t.Fatalf("SelectEligible failed: %v", err)
	}
	if cand.Version != "v0.2.4" {
		t.Fatalf("expected v0.2.4 (skipping rc and too-new v0.2.5), got %+v", cand)
	}

	// Uppercase module path must be escaped per proxy protocol.
	upperCand, err := client.SelectEligible(context.Background(), "github.com/Azure/mod", 7*24*time.Hour, now)
	if err != nil || upperCand.Version != "v1.0.0" {
		t.Fatalf("expected uppercase module v1.0.0, got (%+v, %v)", upperCand, err)
	}

	// Negative minimum age must fail.
	if _, err := client.SelectEligible(context.Background(), "github.com/caddy-dns/cloudflare", -time.Hour, now); err == nil {
		t.Fatal("expected error for negative minAge")
	}

	// Minimum age larger than all releases must fail.
	if _, err := client.SelectEligible(context.Background(), "github.com/caddy-dns/cloudflare", 60*24*time.Hour, now); err == nil || !strings.Contains(err.Error(), "met minimum age") {
		t.Fatalf("expected min age error, got %v", err)
	}
}

func TestCheckProxyRedirectRejectsDowngrade(t *testing.T) {
	prevReq, err := http.NewRequest(http.MethodGet, "https://proxy.golang.org/a", nil)
	if err != nil {
		t.Fatal(err)
	}
	nextReq, err := http.NewRequest(http.MethodGet, "http://proxy.golang.org/a", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := checkProxyRedirect(nextReq, []*http.Request{prevReq}); err == nil {
		t.Fatal("expected HTTPS-to-HTTP redirect rejection")
	}
}

func TestNewClient(t *testing.T) {
	c := NewClient()
	if c.HTTPClient == nil || c.HTTPClient.Timeout != 30*time.Second || c.HTTPClient.CheckRedirect == nil {
		t.Fatalf("unexpected HTTPClient configuration: %+v", c.HTTPClient)
	}
	if c.baseURL() != defaultProxyBaseURL {
		t.Fatalf("expected default base URL %q, got %q", defaultProxyBaseURL, c.baseURL())
	}

	// Verify the client's CheckRedirect enforces redirect limit and scheme protection.
	prevReq, err := http.NewRequest(http.MethodGet, "https://proxy.golang.org/a", nil)
	if err != nil {
		t.Fatal(err)
	}
	nextReq, err := http.NewRequest(http.MethodGet, "http://proxy.golang.org/a", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.HTTPClient.CheckRedirect(nextReq, []*http.Request{prevReq}); err == nil {
		t.Fatal("expected NewClient CheckRedirect to reject HTTPS-to-HTTP downgrade")
	}
	five := []*http.Request{prevReq, prevReq, prevReq, prevReq, prevReq}
	sameSchemeReq, err := http.NewRequest(http.MethodGet, "https://proxy.golang.org/b", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.HTTPClient.CheckRedirect(sameSchemeReq, five); err == nil {
		t.Fatal("expected NewClient CheckRedirect to reject 5+ redirects")
	}
}
