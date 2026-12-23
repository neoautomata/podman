package reconcile

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/podctl/podctl/internal/templatex"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

const (
	testSiteDomain    = "home.example.test"
	testBaseDomain    = "example.test"
	testTailnetDomain = "tail0000.ts.net"
	testLANIP         = "192.168.1.50"
	testTailnetIP     = "100.64.0.50"
	testExternalIP    = "203.0.113.10"
)

type testPKI struct {
	serverCAPEM         []byte
	serverCertPath      string
	serverKeyPath       string
	clientCAPath        string
	vwClientCert        tls.Certificate
	vwLookalikeCert     tls.Certificate
	immichClientCert    tls.Certificate
	immichLookalikeCert tls.Certificate
	pmClientCert        tls.Certificate
	pmLookalikeCert     tls.Certificate
	pmLegacyKidCert     tls.Certificate
	untrustedCert       tls.Certificate
	serverRootCertPool  *x509.CertPool
}

func buildTestPKI(t *testing.T, dir string) testPKI {
	t.Helper()
	now := time.Now().UTC()

	newCA := func(cn string) (*x509.Certificate, *ecdsa.PrivateKey, []byte) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatalf("generate CA key: %v", err)
		}
		tmpl := &x509.Certificate{
			SerialNumber:          big.NewInt(1),
			Subject:               pkix.Name{CommonName: cn},
			NotBefore:             now.Add(-time.Hour),
			NotAfter:              now.Add(24 * time.Hour),
			KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
			BasicConstraintsValid: true,
			IsCA:                  true,
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
		if err != nil {
			t.Fatalf("create CA cert: %v", err)
		}
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatalf("parse CA cert: %v", err)
		}
		pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
		return cert, key, pemBytes
	}

	issueCert := func(caCert *x509.Certificate, caKey *ecdsa.PrivateKey, serial int64, cn string, dnsNames []string, extUsage x509.ExtKeyUsage) ([]byte, []byte, tls.Certificate) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatalf("generate leaf key: %v", err)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			Subject:      pkix.Name{CommonName: cn},
			DNSNames:     dnsNames,
			NotBefore:    now.Add(-time.Hour),
			NotAfter:     now.Add(24 * time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{extUsage},
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, &key.PublicKey, caKey)
		if err != nil {
			t.Fatalf("create leaf cert %s: %v", cn, err)
		}
		certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
		keyDER, err := x509.MarshalECPrivateKey(key)
		if err != nil {
			t.Fatalf("marshal key %s: %v", cn, err)
		}
		keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
		tlsCert, err := tls.X509KeyPair(certPEM, keyPEM)
		if err != nil {
			t.Fatalf("load tls cert %s: %v", cn, err)
		}
		return certPEM, keyPEM, tlsCert
	}

	srvCA, srvCAKey, srvCAPEM := newCA("podctl-test-server-ca")
	srvCertPEM, srvKeyPEM, _ := issueCert(srvCA, srvCAKey, 2, "*."+testSiteDomain, []string{"*." + testSiteDomain, testSiteDomain}, x509.ExtKeyUsageServerAuth)
	srvCertPath := filepath.Join(dir, "wildcard.crt")
	srvKeyPath := filepath.Join(dir, "wildcard.key")
	writeBackupTestFile(t, srvCertPath, string(srvCertPEM))
	writeBackupTestFile(t, srvKeyPath, string(srvKeyPEM))

	clientCA, clientCAKey, clientCAPEM := newCA("podctl-test-client-ca")
	clientCAPath := filepath.Join(dir, "private-ca.crt")
	writeBackupTestFile(t, clientCAPath, string(clientCAPEM))

	_, _, vwCert := issueCert(clientCA, clientCAKey, 3, "vw."+testSiteDomain, nil, x509.ExtKeyUsageClientAuth)
	_, _, vwLookalikeCert := issueCert(clientCA, clientCAKey, 4, "vw.homeXexampleYtest", nil, x509.ExtKeyUsageClientAuth)
	_, _, immichCert := issueCert(clientCA, clientCAKey, 9, "immich."+testSiteDomain, nil, x509.ExtKeyUsageClientAuth)
	_, _, immichLookalikeCert := issueCert(clientCA, clientCAKey, 10, "immich.homeXexampleYtest", nil, x509.ExtKeyUsageClientAuth)
	_, _, pmCert := issueCert(clientCA, clientCAKey, 5, "pm."+testSiteDomain, nil, x509.ExtKeyUsageClientAuth)
	_, _, pmLookalikeCert := issueCert(clientCA, clientCAKey, 6, "pm.homeXexampleYtest", nil, x509.ExtKeyUsageClientAuth)
	_, _, pmLegacyKidCert := issueCert(clientCA, clientCAKey, 7, "pm-kid1", nil, x509.ExtKeyUsageClientAuth)

	badCA, badCAKey, _ := newCA("podctl-test-untrusted-ca")
	_, _, untrustedCert := issueCert(badCA, badCAKey, 8, "vw."+testSiteDomain, nil, x509.ExtKeyUsageClientAuth)

	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(srvCAPEM) {
		t.Fatal("append test server CA to pool")
	}

	return testPKI{
		serverCAPEM:         srvCAPEM,
		serverCertPath:      srvCertPath,
		serverKeyPath:       srvKeyPath,
		clientCAPath:        clientCAPath,
		vwClientCert:        vwCert,
		vwLookalikeCert:     vwLookalikeCert,
		immichClientCert:    immichCert,
		immichLookalikeCert: immichLookalikeCert,
		pmClientCert:        pmCert,
		pmLookalikeCert:     pmLookalikeCert,
		pmLegacyKidCert:     pmLegacyKidCert,
		untrustedCert:       untrustedCert,
		serverRootCertPool:  pool,
	}
}

func mintTestJWT(t *testing.T, secret string, roles []string) string {
	t.Helper()
	now := time.Now().UTC().Unix()
	header := `{"alg":"HS256","typ":"JWT"}`
	payloadObj := map[string]any{
		"exp":   now + 3600,
		"iat":   now - 10,
		"nbf":   now - 10,
		"iss":   "https://auth." + testSiteDomain + "/oauth2/google",
		"sub":   "test-user-1",
		"email": "test@example.test",
		"roles": roles,
	}
	payloadBytes, err := json.Marshal(payloadObj)
	if err != nil {
		t.Fatalf("marshal JWT payload: %v", err)
	}
	hEnc := base64.RawURLEncoding.EncodeToString([]byte(header))
	pEnc := base64.RawURLEncoding.EncodeToString(payloadBytes)
	signingInput := hEnc + "." + pEnc
	mac := hmac.New(sha256.New, []byte(secret))
	if _, err := mac.Write([]byte(signingInput)); err != nil {
		t.Fatalf("sign JWT: %v", err)
	}
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return signingInput + "." + sig
}

func testCaddyEnv(jwtKey string) []string {
	return append(os.Environ(),
		"ADMIN_EMAIL=admin@example.test",
		"BASE_DOMAIN="+testBaseDomain,
		"SITE_DOMAIN="+testSiteDomain,
		"TAILNET_DOMAIN="+testTailnetDomain,
		`PARENT_EMAILS_REGEX=^parent@example\.test$`,
		`KID_EMAILS_REGEX=^kid@example\.test$`,
		"TRUSTED_PROXIES=127.0.0.1/32",
		"LOCAL_IP_CIDRS=192.168.1.0/24",
		"REMOTE_IP_CIDRS=100.64.0.0/10",
		"CLOUDFLARE_API_TOKEN="+strings.Repeat("0", 40),
		"GOOGLE_CLIENT_ID=test-google-client-id",
		"GOOGLE_CLIENT_SECRET=test-google-client-secret",
		"JWT_SHARED_KEY="+jwtKey,
	)
}

func stageTestCaddyDir(t *testing.T, pki testPKI) (string, string) {
	t.Helper()
	repoRoot := filepath.Join("..", "..")
	dir := t.TempDir()
	for _, sub := range []string{"services", "http-services", "portal-links"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", sub, err)
		}
	}
	renderData := templatex.RenderData{
		HostVars: map[string]string{
			"site_domain": testSiteDomain,
		},
	}
	for _, cp := range []struct {
		src    string
		dst    string
		render bool
	}{
		{filepath.Join(repoRoot, "stacks", "vw", "drops", "vw.caddy.tmpl"), filepath.Join(dir, "services", "vw.caddy"), true},
		{filepath.Join(repoRoot, "stacks", "vw", "drops", "vw-links.caddy"), filepath.Join(dir, "portal-links", "vw.caddy"), false},
		{filepath.Join(repoRoot, "stacks", "immich", "drops", "immich.caddy.tmpl"), filepath.Join(dir, "services", "immich.caddy"), true},
		{filepath.Join(repoRoot, "stacks", "immich", "drops", "immich-links.caddy"), filepath.Join(dir, "portal-links", "immich.caddy"), false},
		{filepath.Join(repoRoot, "stacks", "pm", "drops", "pm.caddy.tmpl"), filepath.Join(dir, "services", "pm.caddy"), true},
		{filepath.Join(repoRoot, "stacks", "pm", "drops", "pm-links.caddy"), filepath.Join(dir, "portal-links", "pm.caddy"), false},
		{filepath.Join(repoRoot, "stacks", "iot", "drops", "iot.caddy"), filepath.Join(dir, "services", "iot.caddy"), false},
		{filepath.Join(repoRoot, "stacks", "iot", "drops", "iot-links.caddy"), filepath.Join(dir, "portal-links", "iot.caddy"), false},
		{filepath.Join(repoRoot, "stacks", "vmetrics", "drops", "vmetrics.caddy"), filepath.Join(dir, "services", "vmetrics.caddy"), false},
		{filepath.Join(repoRoot, "stacks", "vmetrics", "drops", "vmetrics-http.caddy"), filepath.Join(dir, "http-services", "vmetrics.caddy"), false},
		{filepath.Join(repoRoot, "stacks", "vmetrics", "drops", "vmetrics-links.caddy"), filepath.Join(dir, "portal-links", "vmetrics.caddy"), false},
		{filepath.Join(repoRoot, "stacks", "brd", "drops", "brd.caddy"), filepath.Join(dir, "services", "brd.caddy"), false},
		{filepath.Join(repoRoot, "stacks", "brd", "drops", "brd-http.caddy"), filepath.Join(dir, "http-services", "brd.caddy"), false},
		{filepath.Join(repoRoot, "stacks", "brd", "drops", "brd-links.caddy"), filepath.Join(dir, "portal-links", "brd.caddy"), false},
		{filepath.Join(repoRoot, "stacks", "mt", "drops", "mt.caddy"), filepath.Join(dir, "services", "mt.caddy"), false},
		{filepath.Join(repoRoot, "stacks", "mt", "drops", "mt-links.caddy"), filepath.Join(dir, "portal-links", "mt.caddy"), false},
	} {
		raw, err := os.ReadFile(cp.src)
		if err != nil {
			t.Fatalf("read %s: %v", cp.src, err)
		}
		if cp.render {
			raw, err = templatex.Render(filepath.Base(cp.src), raw, renderData)
			if err != nil {
				t.Fatalf("render %s: %v", cp.src, err)
			}
		}
		writeBackupTestFile(t, cp.dst, string(raw))
	}

	rawCaddyfile, err := os.ReadFile(filepath.Join(repoRoot, "stacks", "gw", "templates", "Caddyfile.tmpl"))
	if err != nil {
		t.Fatalf("read gw Caddyfile.tmpl: %v", err)
	}
	renderedCaddyfile, err := templatex.Render("Caddyfile.tmpl", rawCaddyfile, renderData)
	if err != nil {
		t.Fatalf("render gw Caddyfile.tmpl: %v", err)
	}
	text := string(renderedCaddyfile)
	text = strings.ReplaceAll(text, "/etc/caddy/services/*.caddy", filepath.Join(dir, "services", "*.caddy"))
	text = strings.ReplaceAll(text, "/etc/caddy/http-services/*.caddy", filepath.Join(dir, "http-services", "*.caddy"))
	text = strings.ReplaceAll(text, "/etc/caddy/portal-links/*.caddy", filepath.Join(dir, "portal-links", "*.caddy"))
	text = strings.ReplaceAll(text, "/data/certs/private-ca.crt", pki.clientCAPath)

	caddyfilePath := filepath.Join(dir, "Caddyfile")
	writeBackupTestFile(t, caddyfilePath, text)
	return dir, caddyfilePath
}

// TestCaddyAdaptRoutePolicyAST statically verifies the adapted JSON route tree
// and caddy-security authorization policies for gw, vw, and pm.
func TestCaddyAdaptRoutePolicyAST(t *testing.T) {
	caddyBin, err := exec.LookPath("caddy")
	if err != nil {
		// Skip when caddy binary is not installed in the test environment.
		t.Skip("caddy binary not found on PATH")
	}

	pki := buildTestPKI(t, t.TempDir())
	_, caddyfilePath := stageTestCaddyDir(t, pki)
	jwtKey := strings.Repeat("a", 32)

	var stdout, stderr bytes.Buffer
	cmd := exec.Command(caddyBin, "adapt", "--config", caddyfilePath, "--adapter", "caddyfile")
	cmd.Env = testCaddyEnv(jwtKey)
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("caddy adapt failed: %v\n%s", err, stderr.String())
	}
	jsonText := stdout.String()

	var adapted map[string]any
	if err := json.Unmarshal([]byte(jsonText), &adapted); err != nil {
		t.Fatalf("unmarshal adapted JSON: %v", err)
	}

	// Verify all three authorization policies are present in caddy-security config.
	for _, want := range []string{
		`"name":"google_auth"`,
		`"name":"google_auth_parent"`,
		`"name":"google_auth_admin"`,
		`"gatekeeper_name":"google_auth_admin"`,
		`"gatekeeper_name":"google_auth_parent"`,
		`"gatekeeper_name":"google_auth"`,
		`"delete":["X-Client-Cert-CN"]`,
		`"/ingest/v1"`,
		`"/ingest/v1/*"`,
		`"/edit*"`,
		`"/update*"`,
		`"/newtoken*"`,
		`"/savetoken*"`,
		`"delete":["X-WEBAUTH-USER"]`,
		`(^|,)CN=pm\\.home\\.example\\.test(,|$)`,
		`^CN=vw\\.home\\.example\\.test(,|$)`,
	} {
		if !strings.Contains(jsonText, want) {
			t.Fatalf("adapted Caddy JSON missing %s", want)
		}
	}

	// Verify auth.home.example.test sets Secure HttpOnly SameSite=Lax cookie without Domain=.
	if !strings.Contains(jsonText, `post_auth_redirect={http.request.uri.query.redirect_url}; Path=/; Max-Age=300; HttpOnly; Secure; SameSite=Lax`) {
		t.Fatal("adapted Caddy JSON missing hardened post_auth_redirect Set-Cookie header")
	}
	if strings.Contains(jsonText, `post_auth_redirect={http.request.uri.query.redirect_url}; Path=/; Domain=`) {
		t.Fatal("post_auth_redirect cookie must be host-only without Domain=")
	}
}

// TestCaddyLiveAuthMatrix runs an ephemeral Caddy instance with real TLS/mTLS
// and HS256 JWTs to empirically verify every documented auth rule for gw, vw, pm, and auth.
func TestCaddyLiveAuthMatrix(t *testing.T) {
	caddyBin, err := exec.LookPath("caddy")
	if err != nil {
		// Skip when caddy binary is not installed in the test environment.
		t.Skip("caddy binary not found on PATH")
	}

	// Start a mock upstream that echoes request metadata and X-Client-Cert-CN.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Ignore write error in mock upstream handler because client disconnects are expected in abort tests.
		_ = json.NewEncoder(w).Encode(map[string]string{
			"host":         r.Host,
			"path":         r.URL.Path,
			"client_cert":  r.Header.Get("X-Client-Cert-CN"),
			"webauth_user": r.Header.Get("X-WEBAUTH-USER"),
		})
	}))
	t.Cleanup(upstream.Close)
	upstreamAddr := strings.TrimPrefix(upstream.URL, "http://")

	// Reserve free loopback ports for Caddy HTTPS and HTTP.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve loopback HTTPS port: %v", err)
	}
	httpsPort := ln.Addr().(*net.TCPAddr).Port
	if err := ln.Close(); err != nil {
		t.Fatalf("close HTTPS probe listener: %v", err)
	}
	httpLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve loopback HTTP port: %v", err)
	}
	httpPort := httpLn.Addr().(*net.TCPAddr).Port
	if err := httpLn.Close(); err != nil {
		t.Fatalf("close HTTP probe listener: %v", err)
	}

	pki := buildTestPKI(t, t.TempDir())
	stagedDir, caddyfilePath := stageTestCaddyDir(t, pki)
	raw, err := os.ReadFile(caddyfilePath)
	if err != nil {
		t.Fatalf("read staged Caddyfile: %v", err)
	}

	// Bind staged HTTP drops to the reserved loopback port.
	for _, item := range []struct {
		file  string
		hosts []string
	}{
		{"brd.caddy", []string{"brd"}},
		{"vmetrics.caddy", []string{"vlogs", "vmetrics"}},
	} {
		dropPath := filepath.Join(stagedDir, "http-services", item.file)
		rawDrop, err := os.ReadFile(dropPath)
		if err != nil {
			t.Fatalf("read staged %s: %v", item.file, err)
		}
		updated := string(rawDrop)
		for _, h := range item.hosts {
			oldHeader := fmt.Sprintf("http://%s.{$SITE_DOMAIN} {", h)
			newHeader := fmt.Sprintf("http://%s.{$SITE_DOMAIN}:%d {\n\tbind 127.0.0.1", h, httpPort)
			if !strings.Contains(updated, oldHeader) {
				t.Fatalf("could not locate %s HTTP site header in %s", h, item.file)
			}
			updated = strings.Replace(updated, oldHeader, newHeader, 1)
		}
		writeBackupTestFile(t, dropPath, updated)
	}

	// Replace only Cloudflare ACME TLS, Tailscale dynamic DNS, and listen address for loopback testing.
	text := string(raw)
	text = strings.Replace(text, "{\n\temail {$ADMIN_EMAIL}", "{\n\tadmin off\n\tauto_https disable_redirects\n\temail {$ADMIN_EMAIL}", 1)
	oldWildcardTLS := "(wildcard_tls) {\n\ttls {\n\t\tdns cloudflare {env.CLOUDFLARE_API_TOKEN}\n\t}\n}"
	newWildcardTLS := fmt.Sprintf("(wildcard_tls) {\n\ttls %s %s\n}", pki.serverCertPath, pki.serverKeyPath)
	if !strings.Contains(text, oldWildcardTLS) {
		t.Fatalf("could not locate (wildcard_tls) snippet in Caddyfile")
	}
	text = strings.Replace(text, oldWildcardTLS, newWildcardTLS, 1)

	oldTSUpstream := "(ts_upstream) {\n\tdynamic a {args[0]}.{$TAILNET_DOMAIN} {args[1]} {\n\t\tresolvers 100.100.100.100\n\t\trefresh 1m\n\t}\n}"
	newTSUpstream := fmt.Sprintf("(ts_upstream) {\n\tto %s\n}", upstreamAddr)
	if !strings.Contains(text, oldTSUpstream) {
		t.Fatalf("could not locate (ts_upstream) snippet in Caddyfile")
	}
	text = strings.Replace(text, oldTSUpstream, newTSUpstream, 1)

	oldSiteHeader := "*.{$SITE_DOMAIN} {"
	newSiteHeader := fmt.Sprintf("https://*.{$SITE_DOMAIN}:%d {\n\tbind 127.0.0.1", httpsPort)
	if !strings.Contains(text, oldSiteHeader) {
		t.Fatalf("could not locate wildcard site header in Caddyfile")
	}
	text = strings.Replace(text, oldSiteHeader, newSiteHeader, 1)
	writeBackupTestFile(t, caddyfilePath, text)

	jwtKey := strings.Repeat("b", 32)
	var caddyLog syncBuffer
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, caddyBin, "run", "--config", caddyfilePath, "--adapter", "caddyfile")
	cmd.Env = testCaddyEnv(jwtKey)
	cmd.Stdout = &caddyLog
	cmd.Stderr = &caddyLog
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatalf("start caddy: %v", err)
	}
	t.Cleanup(func() {
		cancel()
		// Ignore wait error after context cancellation stops the test caddy process.
		_ = cmd.Wait()
	})

	// Wait until Caddy accepts TLS connections on 127.0.0.1:httpsPort.
	addr := fmt.Sprintf("127.0.0.1:%d", httpsPort)
	ready := false
	deadline := time.Now().Add(30 * time.Second)
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for time.Now().Before(deadline) {
		conn, dialErr := net.DialTimeout("tcp", addr, 100*time.Millisecond)
		if dialErr == nil {
			// Ignore close error on readiness probe socket.
			_ = conn.Close()
			ready = true
			break
		}
		<-ticker.C
	}
	if !ready {
		t.Fatalf("caddy did not listen on %s in time:\n%s", addr, caddyLog.String())
	}

	newClient := func(clientCert *tls.Certificate, forceSend bool) *http.Client {
		tlsCfg := &tls.Config{
			RootCAs:    pki.serverRootCertPool,
			MinVersion: tls.VersionTLS12,
		}
		if clientCert != nil {
			if forceSend {
				certCopy := *clientCert
				tlsCfg.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
					return &certCopy, nil
				}
			} else {
				tlsCfg.Certificates = []tls.Certificate{*clientCert}
			}
		}
		tr := &http.Transport{
			TLSClientConfig: tlsCfg,
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, network, addr)
			},
		}
		return &http.Client{
			Transport: tr,
			Timeout:   5 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}

	doReq := func(t *testing.T, client *http.Client, host, path, xff, jwt, spoofCertHeader string) (*http.Response, string) {
		t.Helper()
		url := fmt.Sprintf("https://%s:%d%s", host, httpsPort, path)
		req, err := http.NewRequest(http.MethodGet, url, nil)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		if xff != "" {
			req.Header.Set("X-Forwarded-For", xff)
		}
		if jwt != "" {
			req.Header.Set("Authorization", "Bearer "+jwt)
		}
		if spoofCertHeader != "" {
			req.Header.Set("X-Client-Cert-CN", spoofCertHeader)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("GET %s failed: %v", url, err)
		}
		body, readErr := io.ReadAll(resp.Body)
		// Ignore close error after reading full test response body.
		_ = resp.Body.Close()
		if readErr != nil {
			t.Fatalf("read response body: %v", readErr)
		}
		return resp, string(body)
	}

	kidJWT := mintTestJWT(t, jwtKey, []string{"authp/user", "authp/kid"})
	parentJWT := mintTestJWT(t, jwtKey, []string{"authp/user", "authp/parent"})
	adminJWT := mintTestJWT(t, jwtKey, []string{"authp/user", "authp/parent", "authp/admin"})

	noCertClient := newClient(nil, false)
	vwCertClient := newClient(&pki.vwClientCert, false)
	vwLookalikeClient := newClient(&pki.vwLookalikeCert, false)
	immichCertClient := newClient(&pki.immichClientCert, false)
	immichLookalikeClient := newClient(&pki.immichLookalikeCert, false)
	pmCertClient := newClient(&pki.pmClientCert, false)
	pmLookalikeClient := newClient(&pki.pmLookalikeCert, false)
	pmLegacyKidClient := newClient(&pki.pmLegacyKidCert, false)
	untrustedClient := newClient(&pki.untrustedCert, true)

	// --- gw.home.example.test ---
	t.Run("gw_lan_no_auth", func(t *testing.T) {
		resp, body := doReq(t, noCertClient, "gw."+testSiteDomain, "/", testLANIP, "", "")
		if resp.StatusCode != http.StatusOK || body != "Internal connection" {
			t.Fatalf("got %d %q, want 200 Internal connection", resp.StatusCode, body)
		}
	})
	t.Run("gw_tailnet_no_auth", func(t *testing.T) {
		resp, body := doReq(t, noCertClient, "gw."+testSiteDomain, "/", testTailnetIP, "", "")
		if resp.StatusCode != http.StatusOK || body != "Tailscale connection" {
			t.Fatalf("got %d %q, want 200 Tailscale connection", resp.StatusCode, body)
		}
	})
	t.Run("gw_external_unauth_redirects", func(t *testing.T) {
		resp, _ := doReq(t, noCertClient, "gw."+testSiteDomain, "/", testExternalIP, "", "")
		loc := resp.Header.Get("Location")
		if resp.StatusCode != http.StatusFound || !strings.HasPrefix(loc, "https://auth."+testSiteDomain+"/oauth2/google") {
			t.Fatalf("got %d Location=%q, want 302 to auth oauth2/google", resp.StatusCode, loc)
		}
	})
	t.Run("gw_external_kid_jwt_allowed", func(t *testing.T) {
		resp, body := doReq(t, noCertClient, "gw."+testSiteDomain, "/", testExternalIP, kidJWT, "")
		if resp.StatusCode != http.StatusOK || body != "Internet connection" {
			t.Fatalf("got %d %q, want 200 Internet connection", resp.StatusCode, body)
		}
	})

	// --- vw.home.example.test ---
	t.Run("vw_lan_no_auth", func(t *testing.T) {
		resp, _ := doReq(t, noCertClient, "vw."+testSiteDomain, "/", testLANIP, "", "")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("got %d, want 200", resp.StatusCode)
		}
	})
	t.Run("vw_tailnet_no_auth", func(t *testing.T) {
		resp, _ := doReq(t, noCertClient, "vw."+testSiteDomain, "/", testTailnetIP, "", "")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("got %d, want 200", resp.StatusCode)
		}
	})
	t.Run("vw_external_unauth_redirects", func(t *testing.T) {
		resp, _ := doReq(t, noCertClient, "vw."+testSiteDomain, "/", testExternalIP, "", "")
		loc := resp.Header.Get("Location")
		if resp.StatusCode != http.StatusFound || !strings.HasPrefix(loc, "https://auth."+testSiteDomain+"/oauth2/google") {
			t.Fatalf("got %d Location=%q, want 302 to auth", resp.StatusCode, loc)
		}
	})
	t.Run("vw_external_matching_client_cert_bypasses_google_auth", func(t *testing.T) {
		resp, _ := doReq(t, vwCertClient, "vw."+testSiteDomain, "/alive", testExternalIP, "", "")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("got %d, want 200 for CN=vw.%s cert", resp.StatusCode, testSiteDomain)
		}
	})
	t.Run("vw_external_wrong_cn_cert_requires_google_auth", func(t *testing.T) {
		resp, _ := doReq(t, pmCertClient, "vw."+testSiteDomain, "/alive", testExternalIP, "", "")
		loc := resp.Header.Get("Location")
		if resp.StatusCode != http.StatusFound || !strings.HasPrefix(loc, "https://auth."+testSiteDomain+"/oauth2/google") {
			t.Fatalf("got %d Location=%q, want 302 for wrong CN cert", resp.StatusCode, loc)
		}
	})
	t.Run("vw_external_lookalike_cn_cert_requires_google_auth", func(t *testing.T) {
		resp, _ := doReq(t, vwLookalikeClient, "vw."+testSiteDomain, "/alive", testExternalIP, "", "")
		loc := resp.Header.Get("Location")
		if resp.StatusCode != http.StatusFound || !strings.HasPrefix(loc, "https://auth."+testSiteDomain+"/oauth2/google") {
			t.Fatalf("got %d Location=%q, want 302 for lookalike CN cert", resp.StatusCode, loc)
		}
	})
	t.Run("vw_external_valid_jwt_allowed", func(t *testing.T) {
		resp, _ := doReq(t, noCertClient, "vw."+testSiteDomain, "/", testExternalIP, kidJWT, "")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("got %d, want 200", resp.StatusCode)
		}
	})

	// --- immich.home.example.test ---
	t.Run("immich_lan_no_auth", func(t *testing.T) {
		resp, _ := doReq(t, noCertClient, "immich."+testSiteDomain, "/", testLANIP, "", "")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("got %d, want 200", resp.StatusCode)
		}
	})
	t.Run("immich_tailnet_no_auth", func(t *testing.T) {
		resp, _ := doReq(t, noCertClient, "immich."+testSiteDomain, "/", testTailnetIP, "", "")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("got %d, want 200", resp.StatusCode)
		}
	})
	t.Run("immich_external_unauth_redirects", func(t *testing.T) {
		resp, _ := doReq(t, noCertClient, "immich."+testSiteDomain, "/", testExternalIP, "", "")
		loc := resp.Header.Get("Location")
		if resp.StatusCode != http.StatusFound || !strings.HasPrefix(loc, "https://auth."+testSiteDomain+"/oauth2/google") {
			t.Fatalf("got %d Location=%q, want 302 to auth", resp.StatusCode, loc)
		}
	})
	t.Run("immich_external_matching_client_cert_bypasses_google_auth", func(t *testing.T) {
		resp, _ := doReq(t, immichCertClient, "immich."+testSiteDomain, "/api/server/ping", testExternalIP, "", "")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("got %d, want 200 for CN=immich.%s cert", resp.StatusCode, testSiteDomain)
		}
	})
	t.Run("immich_external_wrong_cn_cert_requires_google_auth", func(t *testing.T) {
		resp, _ := doReq(t, vwCertClient, "immich."+testSiteDomain, "/api/server/ping", testExternalIP, "", "")
		loc := resp.Header.Get("Location")
		if resp.StatusCode != http.StatusFound || !strings.HasPrefix(loc, "https://auth."+testSiteDomain+"/oauth2/google") {
			t.Fatalf("got %d Location=%q, want 302 for wrong CN cert", resp.StatusCode, loc)
		}
	})
	t.Run("immich_external_lookalike_cn_cert_requires_google_auth", func(t *testing.T) {
		resp, _ := doReq(t, immichLookalikeClient, "immich."+testSiteDomain, "/api/server/ping", testExternalIP, "", "")
		loc := resp.Header.Get("Location")
		if resp.StatusCode != http.StatusFound || !strings.HasPrefix(loc, "https://auth."+testSiteDomain+"/oauth2/google") {
			t.Fatalf("got %d Location=%q, want 302 for lookalike CN cert", resp.StatusCode, loc)
		}
	})
	t.Run("immich_external_valid_jwt_allowed", func(t *testing.T) {
		resp, _ := doReq(t, noCertClient, "immich."+testSiteDomain, "/", testExternalIP, kidJWT, "")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("got %d, want 200", resp.StatusCode)
		}
	})

	// --- pm.home.example.test ---
	t.Run("pm_ingest_no_cert_forbidden_lan_and_external", func(t *testing.T) {
		for _, tc := range []struct {
			path string
			xff  string
		}{
			{"/ingest/v1/ping", testLANIP},
			{"/ingest/v1/ping", testExternalIP},
			{"/ingest/v1", testLANIP},
		} {
			resp, _ := doReq(t, noCertClient, "pm."+testSiteDomain, tc.path, tc.xff, "", "")
			if resp.StatusCode != http.StatusForbidden {
				t.Fatalf("path=%s xff=%s: got %d, want 403", tc.path, tc.xff, resp.StatusCode)
			}
		}
	})
	t.Run("pm_ingest_valid_cert_allowed_and_forwards_cn", func(t *testing.T) {
		wantCN := "CN=pm." + testSiteDomain
		for _, xff := range []string{testLANIP, testExternalIP} {
			resp, body := doReq(t, pmCertClient, "pm."+testSiteDomain, "/ingest/v1/ping", xff, "", "")
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("xff=%s: got %d, want 200 (body=%q)", xff, resp.StatusCode, body)
			}
			var echo map[string]string
			if err := json.Unmarshal([]byte(body), &echo); err != nil {
				t.Fatalf("unmarshal upstream echo: %v", err)
			}
			if echo["client_cert"] != wantCN {
				t.Fatalf("xff=%s: expected X-Client-Cert-CN=%s, got %q", xff, wantCN, echo["client_cert"])
			}
		}
	})
	t.Run("pm_ingest_vw_cert_forbidden", func(t *testing.T) {
		for _, xff := range []string{testLANIP, testExternalIP} {
			resp, _ := doReq(t, vwCertClient, "pm."+testSiteDomain, "/ingest/v1/ping", xff, "", "")
			if resp.StatusCode != http.StatusForbidden {
				t.Fatalf("xff=%s: expected 403 for vw cert on pm ingest, got %d", xff, resp.StatusCode)
			}
		}
	})
	t.Run("pm_ingest_legacy_kid_cert_forbidden", func(t *testing.T) {
		for _, xff := range []string{testLANIP, testExternalIP} {
			resp, _ := doReq(t, pmLegacyKidClient, "pm."+testSiteDomain, "/ingest/v1/ping", xff, "", "")
			if resp.StatusCode != http.StatusForbidden {
				t.Fatalf("xff=%s: expected 403 for legacy pm-kid1 cert on pm ingest, got %d", xff, resp.StatusCode)
			}
		}
	})
	t.Run("pm_ingest_lookalike_cert_forbidden", func(t *testing.T) {
		for _, xff := range []string{testLANIP, testExternalIP} {
			resp, _ := doReq(t, pmLookalikeClient, "pm."+testSiteDomain, "/ingest/v1/ping", xff, "", "")
			if resp.StatusCode != http.StatusForbidden {
				t.Fatalf("xff=%s: expected 403 for lookalike CN cert on pm ingest, got %d", xff, resp.StatusCode)
			}
		}
	})
	t.Run("pm_web_requires_google_auth_on_all_networks", func(t *testing.T) {
		for _, xff := range []string{testLANIP, testTailnetIP, testExternalIP} {
			resp, _ := doReq(t, noCertClient, "pm."+testSiteDomain, "/", xff, "", "")
			loc := resp.Header.Get("Location")
			if resp.StatusCode != http.StatusFound || !strings.HasPrefix(loc, "https://auth."+testSiteDomain+"/oauth2/google") {
				t.Fatalf("xff=%s: got %d Location=%q, want 302 to auth", xff, resp.StatusCode, loc)
			}
		}
	})
	t.Run("pm_web_rejects_kid_role", func(t *testing.T) {
		for _, xff := range []string{testLANIP, testExternalIP} {
			resp, _ := doReq(t, noCertClient, "pm."+testSiteDomain, "/", xff, kidJWT, "")
			if resp.StatusCode != http.StatusForbidden {
				t.Fatalf("xff=%s: expected 403 for authp/kid, got %d", xff, resp.StatusCode)
			}
		}
	})
	t.Run("pm_web_allows_parent_and_admin_and_strips_spoofed_cert_header", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			path string
			xff  string
			jwt  string
		}{
			{"parent_lan", "/", testLANIP, parentJWT},
			{"admin_external", "/api/v1/devices", testExternalIP, adminJWT},
		} {
			resp, body := doReq(t, noCertClient, "pm."+testSiteDomain, tc.path, tc.xff, tc.jwt, "CN=spoofed")
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("%s: got %d, want 200", tc.name, resp.StatusCode)
			}
			var echo map[string]string
			if err := json.Unmarshal([]byte(body), &echo); err != nil {
				t.Fatalf("%s: unmarshal echo: %v", tc.name, err)
			}
			if echo["client_cert"] != "" {
				t.Fatalf("%s: expected spoofed X-Client-Cert-CN stripped, got %q", tc.name, echo["client_cert"])
			}
		}
	})

	// --- mqtt.home.example.test ---
	t.Run("mqtt_lan_and_tailnet_no_auth", func(t *testing.T) {
		for _, xff := range []string{testLANIP, testTailnetIP} {
			resp, _ := doReq(t, noCertClient, "mqtt."+testSiteDomain, "/", xff, "", "")
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("xff=%s: got %d, want 200", xff, resp.StatusCode)
			}
		}
	})
	t.Run("mqtt_external_unauth_redirects", func(t *testing.T) {
		resp, _ := doReq(t, noCertClient, "mqtt."+testSiteDomain, "/", testExternalIP, "", "")
		loc := resp.Header.Get("Location")
		if resp.StatusCode != http.StatusFound || !strings.HasPrefix(loc, "https://auth."+testSiteDomain+"/oauth2/google") {
			t.Fatalf("got %d Location=%q, want 302 to auth", resp.StatusCode, loc)
		}
	})
	t.Run("mqtt_external_rejects_parent_role", func(t *testing.T) {
		resp, _ := doReq(t, noCertClient, "mqtt."+testSiteDomain, "/", testExternalIP, parentJWT, "")
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("expected 403 for authp/parent on mqtt external, got %d", resp.StatusCode)
		}
	})
	t.Run("mqtt_external_allows_admin_role", func(t *testing.T) {
		resp, _ := doReq(t, noCertClient, "mqtt."+testSiteDomain, "/", testExternalIP, adminJWT, "")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("got %d, want 200 for authp/admin on mqtt external", resp.StatusCode)
		}
	})

	// --- z2m.home.example.test ---
	t.Run("z2m_requires_google_auth_admin_on_all_networks", func(t *testing.T) {
		for _, xff := range []string{testLANIP, testTailnetIP, testExternalIP} {
			resp, _ := doReq(t, noCertClient, "z2m."+testSiteDomain, "/", xff, "", "")
			loc := resp.Header.Get("Location")
			if resp.StatusCode != http.StatusFound || !strings.HasPrefix(loc, "https://auth."+testSiteDomain+"/oauth2/google") {
				t.Fatalf("xff=%s: got %d Location=%q, want 302 to auth", xff, resp.StatusCode, loc)
			}
		}
	})
	t.Run("z2m_rejects_parent_role_on_all_networks", func(t *testing.T) {
		for _, xff := range []string{testLANIP, testTailnetIP, testExternalIP} {
			resp, _ := doReq(t, noCertClient, "z2m."+testSiteDomain, "/", xff, parentJWT, "")
			if resp.StatusCode != http.StatusForbidden {
				t.Fatalf("xff=%s: expected 403 for authp/parent on z2m, got %d", xff, resp.StatusCode)
			}
		}
	})
	t.Run("z2m_allows_admin_role_on_all_networks", func(t *testing.T) {
		for _, xff := range []string{testLANIP, testTailnetIP, testExternalIP} {
			resp, _ := doReq(t, noCertClient, "z2m."+testSiteDomain, "/", xff, adminJWT, "")
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("xff=%s: got %d, want 200 for authp/admin on z2m", xff, resp.StatusCode)
			}
		}
	})

	// --- grafana.home.example.test ---
	t.Run("grafana_requires_google_auth_on_all_networks", func(t *testing.T) {
		for _, xff := range []string{testLANIP, testTailnetIP, testExternalIP} {
			resp, _ := doReq(t, noCertClient, "grafana."+testSiteDomain, "/", xff, "", "")
			loc := resp.Header.Get("Location")
			if resp.StatusCode != http.StatusFound || !strings.HasPrefix(loc, "https://auth."+testSiteDomain+"/oauth2/google") {
				t.Fatalf("xff=%s: got %d Location=%q, want 302 to auth", xff, resp.StatusCode, loc)
			}
		}
	})
	t.Run("grafana_allows_google_auth_and_sets_webauth_user", func(t *testing.T) {
		for _, xff := range []string{testLANIP, testExternalIP} {
			resp, body := doReq(t, noCertClient, "grafana."+testSiteDomain, "/", xff, kidJWT, "")
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("xff=%s: got %d, want 200", xff, resp.StatusCode)
			}
			var echo map[string]string
			if err := json.Unmarshal([]byte(body), &echo); err != nil {
				t.Fatalf("xff=%s: unmarshal echo: %v", xff, err)
			}
			if echo["webauth_user"] != "test@example.test" {
				t.Fatalf("xff=%s: expected X-WEBAUTH-USER=test@example.test, got %q", xff, echo["webauth_user"])
			}
		}
	})

	// --- vmetrics.home.example.test ---
	t.Run("vmetrics_ingest_lan_and_tailnet_no_auth", func(t *testing.T) {
		for _, path := range []string{"/api/v1/write", "/api/v1/import", "/api/v1/query", "/api/v1/query_range", "/snapshot/create", "/snapshot/delete"} {
			for _, xff := range []string{testLANIP, testTailnetIP} {
				resp, _ := doReq(t, noCertClient, "vmetrics."+testSiteDomain, path, xff, "", "")
				if resp.StatusCode != http.StatusOK {
					t.Fatalf("vmetrics path=%s xff=%s: got %d, want 200", path, xff, resp.StatusCode)
				}
			}
		}
	})
	t.Run("vmetrics_ingest_external_unauth_redirects", func(t *testing.T) {
		for _, path := range []string{"/api/v1/write", "/api/v1/query", "/api/v1/query_range"} {
			resp, _ := doReq(t, noCertClient, "vmetrics."+testSiteDomain, path, testExternalIP, "", "")
			loc := resp.Header.Get("Location")
			if resp.StatusCode != http.StatusFound || !strings.HasPrefix(loc, "https://auth."+testSiteDomain+"/oauth2/google") {
				t.Fatalf("vmetrics external %s: got %d Location=%q, want 302 to auth", path, resp.StatusCode, loc)
			}
		}
	})
	t.Run("vmetrics_ui_and_admin_require_google_auth_admin_on_all_networks", func(t *testing.T) {
		for _, path := range []string{"/vmui", "/api/v1/admin/tsdb/delete_series"} {
			for _, xff := range []string{testLANIP, testTailnetIP, testExternalIP} {
				resp, _ := doReq(t, noCertClient, "vmetrics."+testSiteDomain, path, xff, "", "")
				loc := resp.Header.Get("Location")
				if resp.StatusCode != http.StatusFound || !strings.HasPrefix(loc, "https://auth."+testSiteDomain+"/oauth2/google") {
					t.Fatalf("vmetrics path=%s xff=%s: unauth got %d Location=%q, want 302 to auth", path, xff, resp.StatusCode, loc)
				}
				respKid, _ := doReq(t, noCertClient, "vmetrics."+testSiteDomain, path, xff, kidJWT, "")
				if respKid.StatusCode != http.StatusForbidden {
					t.Fatalf("vmetrics path=%s xff=%s: kid JWT got %d, want 403", path, xff, respKid.StatusCode)
				}
				respAdmin, _ := doReq(t, noCertClient, "vmetrics."+testSiteDomain, path, xff, adminJWT, "")
				if respAdmin.StatusCode != http.StatusOK {
					t.Fatalf("vmetrics path=%s xff=%s: admin JWT got %d, want 200", path, xff, respAdmin.StatusCode)
				}
			}
		}
	})

	// --- vlogs.home.example.test ---
	t.Run("vlogs_ingest_lan_and_tailnet_no_auth", func(t *testing.T) {
		for _, path := range []string{
			"/insert/jsonline",
			"/internal/partition/snapshot/create",
			"/internal/partition/snapshot/list",
			"/internal/partition/snapshot/delete",
			"/internal/partition/snapshot/delete_stale",
		} {
			for _, xff := range []string{testLANIP, testTailnetIP} {
				resp, _ := doReq(t, noCertClient, "vlogs."+testSiteDomain, path, xff, "", "")
				if resp.StatusCode != http.StatusOK {
					t.Fatalf("vlogs path=%s xff=%s: got %d, want 200", path, xff, resp.StatusCode)
				}
			}
		}
	})
	t.Run("vlogs_ingest_external_unauth_redirects", func(t *testing.T) {
		for _, path := range []string{"/insert/jsonline", "/internal/partition/snapshot/create", "/internal/partition/snapshot/list"} {
			resp, _ := doReq(t, noCertClient, "vlogs."+testSiteDomain, path, testExternalIP, "", "")
			loc := resp.Header.Get("Location")
			if resp.StatusCode != http.StatusFound || !strings.HasPrefix(loc, "https://auth."+testSiteDomain+"/oauth2/google") {
				t.Fatalf("vlogs external %s: got %d Location=%q, want 302 to auth", path, resp.StatusCode, loc)
			}
		}
	})
	t.Run("vlogs_ui_requires_google_auth_admin_on_all_networks", func(t *testing.T) {
		for _, xff := range []string{testLANIP, testTailnetIP, testExternalIP} {
			resp, _ := doReq(t, noCertClient, "vlogs."+testSiteDomain, "/select/vmui", xff, "", "")
			loc := resp.Header.Get("Location")
			if resp.StatusCode != http.StatusFound || !strings.HasPrefix(loc, "https://auth."+testSiteDomain+"/oauth2/google") {
				t.Fatalf("vlogs xff=%s: unauth got %d Location=%q, want 302 to auth", xff, resp.StatusCode, loc)
			}
			respKid, _ := doReq(t, noCertClient, "vlogs."+testSiteDomain, "/select/vmui", xff, kidJWT, "")
			if respKid.StatusCode != http.StatusForbidden {
				t.Fatalf("vlogs xff=%s: kid JWT got %d, want 403", xff, respKid.StatusCode)
			}
			respAdmin, _ := doReq(t, noCertClient, "vlogs."+testSiteDomain, "/select/vmui", xff, adminJWT, "")
			if respAdmin.StatusCode != http.StatusOK {
				t.Fatalf("vlogs xff=%s: admin JWT got %d, want 200", xff, respAdmin.StatusCode)
			}
		}
	})

	// --- vmalert.home.example.test ---
	t.Run("vmalert_requires_google_auth_admin_on_all_networks", func(t *testing.T) {
		for _, xff := range []string{testLANIP, testTailnetIP, testExternalIP} {
			resp, _ := doReq(t, noCertClient, "vmalert."+testSiteDomain, "/", xff, "", "")
			loc := resp.Header.Get("Location")
			if resp.StatusCode != http.StatusFound || !strings.HasPrefix(loc, "https://auth."+testSiteDomain+"/oauth2/google") {
				t.Fatalf("vmalert xff=%s: unauth got %d Location=%q, want 302 to auth", xff, resp.StatusCode, loc)
			}
			respKid, _ := doReq(t, noCertClient, "vmalert."+testSiteDomain, "/", xff, kidJWT, "")
			if respKid.StatusCode != http.StatusForbidden {
				t.Fatalf("vmalert xff=%s: kid JWT got %d, want 403", xff, respKid.StatusCode)
			}
			respAdmin, _ := doReq(t, noCertClient, "vmalert."+testSiteDomain, "/", xff, adminJWT, "")
			if respAdmin.StatusCode != http.StatusOK {
				t.Fatalf("vmalert xff=%s: admin JWT got %d, want 200", xff, respAdmin.StatusCode)
			}
		}
	})

	// --- brd.home.example.test (HTTPS) ---
	t.Run("brd_readonly_lan_and_tailnet_no_auth_and_no_spoofed_webauth_user", func(t *testing.T) {
		for _, path := range []string{"/", "/img", "/img.sha"} {
			for _, xff := range []string{testLANIP, testTailnetIP} {
				url := fmt.Sprintf("https://brd.%s:%d%s", testSiteDomain, httpsPort, path)
				req, err := http.NewRequest(http.MethodGet, url, nil)
				if err != nil {
					t.Fatalf("new request: %v", err)
				}
				req.Header.Set("X-Forwarded-For", xff)
				req.Header.Set("X-WEBAUTH-USER", "spoofed@example.test")
				req.Header.Set("X-Token-User-Email", "spoofed-token@example.test")
				resp, err := noCertClient.Do(req)
				if err != nil {
					t.Fatalf("path=%s xff=%s: request failed: %v", path, xff, err)
				}
				bodyBytes, readErr := io.ReadAll(resp.Body)
				// Ignore close error after reading the full test response body.
				_ = resp.Body.Close()
				if readErr != nil {
					t.Fatalf("read body: %v", readErr)
				}
				if resp.StatusCode != http.StatusOK {
					t.Fatalf("path=%s xff=%s: got %d, want 200", path, xff, resp.StatusCode)
				}
				var echo map[string]string
				if err := json.Unmarshal(bodyBytes, &echo); err != nil {
					t.Fatalf("path=%s xff=%s: unmarshal echo: %v", path, xff, err)
				}
				if echo["webauth_user"] != "" {
					t.Fatalf("path=%s xff=%s: expected empty X-WEBAUTH-USER on unauthenticated route, got %q", path, xff, echo["webauth_user"])
				}
			}
		}
	})
	t.Run("brd_readonly_external_requires_google_auth", func(t *testing.T) {
		for _, path := range []string{"/", "/img", "/img.sha"} {
			resp, _ := doReq(t, noCertClient, "brd."+testSiteDomain, path, testExternalIP, "", "")
			loc := resp.Header.Get("Location")
			if resp.StatusCode != http.StatusFound || !strings.HasPrefix(loc, "https://auth."+testSiteDomain+"/oauth2/google") {
				t.Fatalf("path=%s: got %d Location=%q, want 302 to auth", path, resp.StatusCode, loc)
			}
		}
	})
	t.Run("brd_readonly_external_allows_kid_jwt_and_sets_webauth_user", func(t *testing.T) {
		resp, body := doReq(t, noCertClient, "brd."+testSiteDomain, "/", testExternalIP, kidJWT, "")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("got %d, want 200", resp.StatusCode)
		}
		var echo map[string]string
		if err := json.Unmarshal([]byte(body), &echo); err != nil {
			t.Fatalf("unmarshal echo: %v", err)
		}
		if echo["webauth_user"] != "test@example.test" {
			t.Fatalf("expected X-WEBAUTH-USER=test@example.test, got %q", echo["webauth_user"])
		}
	})
	t.Run("brd_restricted_paths_require_google_auth_parent_on_all_networks", func(t *testing.T) {
		for _, path := range []string{"/edit", "/update", "/newtoken", "/savetoken"} {
			for _, xff := range []string{testLANIP, testTailnetIP, testExternalIP} {
				resp, _ := doReq(t, noCertClient, "brd."+testSiteDomain, path, xff, "", "")
				loc := resp.Header.Get("Location")
				if resp.StatusCode != http.StatusFound || !strings.HasPrefix(loc, "https://auth."+testSiteDomain+"/oauth2/google") {
					t.Fatalf("path=%s xff=%s: unauth got %d Location=%q, want 302 to auth", path, xff, resp.StatusCode, loc)
				}

				respKid, _ := doReq(t, noCertClient, "brd."+testSiteDomain, path, xff, kidJWT, "")
				if respKid.StatusCode != http.StatusForbidden {
					t.Fatalf("path=%s xff=%s: kid JWT got %d, want 403", path, xff, respKid.StatusCode)
				}

				for _, jwt := range []string{parentJWT, adminJWT} {
					respOK, body := doReq(t, noCertClient, "brd."+testSiteDomain, path, xff, jwt, "")
					if respOK.StatusCode != http.StatusOK {
						t.Fatalf("path=%s xff=%s: parent/admin JWT got %d, want 200", path, xff, respOK.StatusCode)
					}
					var echo map[string]string
					if err := json.Unmarshal([]byte(body), &echo); err != nil {
						t.Fatalf("path=%s xff=%s: unmarshal echo: %v", path, xff, err)
					}
					if echo["webauth_user"] != "test@example.test" {
						t.Fatalf("path=%s xff=%s: expected X-WEBAUTH-USER=test@example.test, got %q", path, xff, echo["webauth_user"])
					}
				}
			}
		}
	})

	// --- brd.home.example.test (HTTP LAN-only drop) ---
	httpClient := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, network, fmt.Sprintf("127.0.0.1:%d", httpPort))
			},
		},
		Timeout: 5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	t.Run("brd_http_lan_allows_epaper_paths_and_strips_webauth_user", func(t *testing.T) {
		for _, path := range []string{"/img", "/img.sha", "/img2", "/img2.sha"} {
			url := fmt.Sprintf("http://brd.%s:%d%s", testSiteDomain, httpPort, path)
			req, err := http.NewRequest(http.MethodGet, url, nil)
			if err != nil {
				t.Fatalf("path=%s: new request: %v", path, err)
			}
			req.Header.Set("X-Forwarded-For", testLANIP)
			req.Header.Set("X-WEBAUTH-USER", "spoofed@example.test")
			resp, err := httpClient.Do(req)
			if err != nil {
				t.Fatalf("path=%s: http request failed: %v", path, err)
			}
			bodyBytes, readErr := io.ReadAll(resp.Body)
			// Ignore close error after reading the full test response body.
			_ = resp.Body.Close()
			if readErr != nil {
				t.Fatalf("path=%s: read body: %v", path, readErr)
			}
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("path=%s: got %d, want 200", path, resp.StatusCode)
			}
			var echo map[string]string
			if err := json.Unmarshal(bodyBytes, &echo); err != nil {
				t.Fatalf("path=%s: unmarshal echo: %v", path, err)
			}
			if echo["webauth_user"] != "" {
				t.Fatalf("path=%s: expected X-WEBAUTH-USER stripped on HTTP route, got %q", path, echo["webauth_user"])
			}
		}
	})
	t.Run("brd_http_lan_redirects_other_paths_to_https", func(t *testing.T) {
		for _, path := range []string{"/", "/edit", "/update", "/newtoken", "/savetoken"} {
			url := fmt.Sprintf("http://brd.%s:%d%s", testSiteDomain, httpPort, path)
			req, err := http.NewRequest(http.MethodGet, url, nil)
			if err != nil {
				t.Fatalf("path=%s: new request: %v", path, err)
			}
			req.Header.Set("X-Forwarded-For", testLANIP)
			resp, err := httpClient.Do(req)
			if err != nil {
				t.Fatalf("path=%s: http request failed: %v", path, err)
			}
			// Ignore discard error because only status and Location header are checked.
			_, _ = io.Copy(io.Discard, resp.Body)
			// Ignore close error after draining the test response body.
			_ = resp.Body.Close()
			loc := resp.Header.Get("Location")
			if resp.StatusCode != http.StatusMovedPermanently || !strings.HasPrefix(loc, "https://brd."+testSiteDomain) {
				t.Fatalf("path=%s: got %d Location=%q, want 301 to https://brd.%s", path, resp.StatusCode, loc, testSiteDomain)
			}
		}
	})
	t.Run("brd_http_non_lan_redirects_to_https", func(t *testing.T) {
		for _, xff := range []string{testTailnetIP, testExternalIP} {
			url := fmt.Sprintf("http://brd.%s:%d/img.sha", testSiteDomain, httpPort)
			req, err := http.NewRequest(http.MethodGet, url, nil)
			if err != nil {
				t.Fatalf("new request: %v", err)
			}
			req.Header.Set("X-Forwarded-For", xff)
			resp, err := httpClient.Do(req)
			if err != nil {
				t.Fatalf("xff=%s: http request failed: %v", xff, err)
			}
			// Ignore discard error because only status and Location header are checked.
			_, _ = io.Copy(io.Discard, resp.Body)
			// Ignore close error after draining the test response body.
			_ = resp.Body.Close()
			loc := resp.Header.Get("Location")
			if resp.StatusCode != http.StatusMovedPermanently || !strings.HasPrefix(loc, "https://brd."+testSiteDomain) {
				t.Fatalf("xff=%s: got %d Location=%q, want 301 to https://brd.%s", xff, resp.StatusCode, loc, testSiteDomain)
			}
		}
	})

	// --- vlogs & vmetrics HTTP LAN-only write drops ---
	t.Run("vlogs_http_lan_allows_write_paths_only", func(t *testing.T) {
		url := fmt.Sprintf("http://vlogs.%s:%d/insert/jsonline", testSiteDomain, httpPort)
		req, err := http.NewRequest(http.MethodPost, url, nil)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		req.Header.Set("X-Forwarded-For", testLANIP)
		resp, err := httpClient.Do(req)
		if err != nil {
			t.Fatalf("http request failed: %v", err)
		}
		// Ignore discard error because only the HTTP status code is checked.
		_, _ = io.Copy(io.Discard, resp.Body)
		// Ignore close error after draining the test response body.
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("vlogs HTTP LAN /insert/jsonline: got %d, want 200", resp.StatusCode)
		}

		for _, path := range []string{"/internal/partition/snapshot/create", "/internal/partition/snapshot/list", "/internal/partition/snapshot/delete", "/select/vmui", "/"} {
			rURL := fmt.Sprintf("http://vlogs.%s:%d%s", testSiteDomain, httpPort, path)
			rReq, err := http.NewRequest(http.MethodGet, rURL, nil)
			if err != nil {
				t.Fatalf("path=%s: new request: %v", path, err)
			}
			rReq.Header.Set("X-Forwarded-For", testLANIP)
			rResp, err := httpClient.Do(rReq)
			if err != nil {
				t.Fatalf("path=%s: http request failed: %v", path, err)
			}
			// Ignore discard error because only status and Location header are checked.
			_, _ = io.Copy(io.Discard, rResp.Body)
			// Ignore close error after draining the test response body.
			_ = rResp.Body.Close()
			loc := rResp.Header.Get("Location")
			if rResp.StatusCode != http.StatusMovedPermanently || !strings.HasPrefix(loc, "https://vlogs."+testSiteDomain) {
				t.Fatalf("vlogs HTTP LAN path=%s: got %d Location=%q, want 301 to https://vlogs.%s", path, rResp.StatusCode, loc, testSiteDomain)
			}
		}

		for _, xff := range []string{testTailnetIP, testExternalIP} {
			rReq, err := http.NewRequest(http.MethodPost, url, nil)
			if err != nil {
				t.Fatalf("xff=%s: new request: %v", xff, err)
			}
			rReq.Header.Set("X-Forwarded-For", xff)
			rResp, err := httpClient.Do(rReq)
			if err != nil {
				t.Fatalf("xff=%s: http request failed: %v", xff, err)
			}
			// Ignore discard error because only status and Location header are checked.
			_, _ = io.Copy(io.Discard, rResp.Body)
			// Ignore close error after draining the test response body.
			_ = rResp.Body.Close()
			loc := rResp.Header.Get("Location")
			if rResp.StatusCode != http.StatusMovedPermanently || !strings.HasPrefix(loc, "https://vlogs."+testSiteDomain) {
				t.Fatalf("vlogs HTTP non-LAN xff=%s: got %d Location=%q, want 301 to https://vlogs.%s", xff, rResp.StatusCode, loc, testSiteDomain)
			}
		}
	})
	t.Run("vmetrics_http_lan_allows_write_paths_only", func(t *testing.T) {
		for _, path := range []string{"/api/v1/write", "/api/v1/import", "/write", "/influx/write", "/prometheus/api/v1/write"} {
			url := fmt.Sprintf("http://vmetrics.%s:%d%s", testSiteDomain, httpPort, path)
			req, err := http.NewRequest(http.MethodPost, url, nil)
			if err != nil {
				t.Fatalf("path=%s: new request: %v", path, err)
			}
			req.Header.Set("X-Forwarded-For", testLANIP)
			resp, err := httpClient.Do(req)
			if err != nil {
				t.Fatalf("path=%s: http request failed: %v", path, err)
			}
			// Ignore discard error because only the HTTP status code is checked.
			_, _ = io.Copy(io.Discard, resp.Body)
			// Ignore close error after draining the test response body.
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("vmetrics HTTP LAN path=%s: got %d, want 200", path, resp.StatusCode)
			}
		}

		for _, path := range []string{"/snapshot/create", "/snapshot/delete", "/vmui", "/api/v1/query"} {
			rURL := fmt.Sprintf("http://vmetrics.%s:%d%s", testSiteDomain, httpPort, path)
			rReq, err := http.NewRequest(http.MethodGet, rURL, nil)
			if err != nil {
				t.Fatalf("path=%s: new request: %v", path, err)
			}
			rReq.Header.Set("X-Forwarded-For", testLANIP)
			rResp, err := httpClient.Do(rReq)
			if err != nil {
				t.Fatalf("path=%s: http request failed: %v", path, err)
			}
			// Ignore discard error because only status and Location header are checked.
			_, _ = io.Copy(io.Discard, rResp.Body)
			// Ignore close error after draining the test response body.
			_ = rResp.Body.Close()
			loc := rResp.Header.Get("Location")
			if rResp.StatusCode != http.StatusMovedPermanently || !strings.HasPrefix(loc, "https://vmetrics."+testSiteDomain) {
				t.Fatalf("vmetrics HTTP LAN path=%s: got %d Location=%q, want 301 to https://vmetrics.%s", path, rResp.StatusCode, loc, testSiteDomain)
			}
		}

		for _, xff := range []string{testTailnetIP, testExternalIP} {
			rURL := fmt.Sprintf("http://vmetrics.%s:%d/api/v1/write", testSiteDomain, httpPort)
			rReq, err := http.NewRequest(http.MethodPost, rURL, nil)
			if err != nil {
				t.Fatalf("xff=%s: new request: %v", xff, err)
			}
			rReq.Header.Set("X-Forwarded-For", xff)
			rResp, err := httpClient.Do(rReq)
			if err != nil {
				t.Fatalf("xff=%s: http request failed: %v", xff, err)
			}
			// Ignore discard error because only status and Location header are checked.
			_, _ = io.Copy(io.Discard, rResp.Body)
			// Ignore close error after draining the test response body.
			_ = rResp.Body.Close()
			loc := rResp.Header.Get("Location")
			if rResp.StatusCode != http.StatusMovedPermanently || !strings.HasPrefix(loc, "https://vmetrics."+testSiteDomain) {
				t.Fatalf("vmetrics HTTP non-LAN xff=%s: got %d Location=%q, want 301 to https://vmetrics.%s", xff, rResp.StatusCode, loc, testSiteDomain)
			}
		}
	})

	// --- mt.home.example.test (HTTPS) ---
	t.Run("mt_readonly_lan_and_tailnet_no_auth_and_no_spoofed_webauth_user", func(t *testing.T) {
		for _, path := range []string{"/", "/rates"} {
			for _, xff := range []string{testLANIP, testTailnetIP} {
				url := fmt.Sprintf("https://mt.%s:%d%s", testSiteDomain, httpsPort, path)
				req, err := http.NewRequest(http.MethodGet, url, nil)
				if err != nil {
					t.Fatalf("new request: %v", err)
				}
				req.Header.Set("X-Forwarded-For", xff)
				req.Header.Set("X-WEBAUTH-USER", "spoofed@example.test")
				req.Header.Set("X-Token-User-Email", "spoofed-token@example.test")
				resp, err := noCertClient.Do(req)
				if err != nil {
					t.Fatalf("path=%s xff=%s: request failed: %v", path, xff, err)
				}
				bodyBytes, readErr := io.ReadAll(resp.Body)
				// Ignore close error after reading the full test response body.
				_ = resp.Body.Close()
				if readErr != nil {
					t.Fatalf("read body: %v", readErr)
				}
				if resp.StatusCode != http.StatusOK {
					t.Fatalf("path=%s xff=%s: got %d, want 200", path, xff, resp.StatusCode)
				}
				var echo map[string]string
				if err := json.Unmarshal(bodyBytes, &echo); err != nil {
					t.Fatalf("path=%s xff=%s: unmarshal echo: %v", path, xff, err)
				}
				if echo["webauth_user"] != "" {
					t.Fatalf("path=%s xff=%s: expected empty X-WEBAUTH-USER on unauthenticated route, got %q", path, xff, echo["webauth_user"])
				}
			}
		}
	})
	t.Run("mt_readonly_external_requires_google_auth", func(t *testing.T) {
		for _, path := range []string{"/", "/rates"} {
			resp, _ := doReq(t, noCertClient, "mt."+testSiteDomain, path, testExternalIP, "", "")
			loc := resp.Header.Get("Location")
			if resp.StatusCode != http.StatusFound || !strings.HasPrefix(loc, "https://auth."+testSiteDomain+"/oauth2/google") {
				t.Fatalf("path=%s: got %d Location=%q, want 302 to auth", path, resp.StatusCode, loc)
			}
		}
	})
	t.Run("mt_readonly_external_allows_kid_jwt_and_sets_webauth_user", func(t *testing.T) {
		resp, body := doReq(t, noCertClient, "mt."+testSiteDomain, "/", testExternalIP, kidJWT, "")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("got %d, want 200", resp.StatusCode)
		}
		var echo map[string]string
		if err := json.Unmarshal([]byte(body), &echo); err != nil {
			t.Fatalf("unmarshal echo: %v", err)
		}
		if echo["webauth_user"] != "test@example.test" {
			t.Fatalf("expected X-WEBAUTH-USER=test@example.test, got %q", echo["webauth_user"])
		}
	})
	t.Run("mt_restricted_paths_require_google_auth_parent_on_all_networks", func(t *testing.T) {
		for _, path := range []string{"/admin", "/admin/settings", "/update"} {
			for _, xff := range []string{testLANIP, testTailnetIP, testExternalIP} {
				resp, _ := doReq(t, noCertClient, "mt."+testSiteDomain, path, xff, "", "")
				loc := resp.Header.Get("Location")
				if resp.StatusCode != http.StatusFound || !strings.HasPrefix(loc, "https://auth."+testSiteDomain+"/oauth2/google") {
					t.Fatalf("path=%s xff=%s: unauth got %d Location=%q, want 302 to auth", path, xff, resp.StatusCode, loc)
				}

				respKid, _ := doReq(t, noCertClient, "mt."+testSiteDomain, path, xff, kidJWT, "")
				if respKid.StatusCode != http.StatusForbidden {
					t.Fatalf("path=%s xff=%s: kid JWT got %d, want 403", path, xff, respKid.StatusCode)
				}

				for _, jwt := range []string{parentJWT, adminJWT} {
					respOK, body := doReq(t, noCertClient, "mt."+testSiteDomain, path, xff, jwt, "")
					if respOK.StatusCode != http.StatusOK {
						t.Fatalf("path=%s xff=%s: parent/admin JWT got %d, want 200", path, xff, respOK.StatusCode)
					}
					var echo map[string]string
					if err := json.Unmarshal([]byte(body), &echo); err != nil {
						t.Fatalf("path=%s xff=%s: unmarshal echo: %v", path, xff, err)
					}
					if echo["webauth_user"] != "test@example.test" {
						t.Fatalf("path=%s xff=%s: expected X-WEBAUTH-USER=test@example.test, got %q", path, xff, echo["webauth_user"])
					}
				}
			}
		}
	})

	// --- Untrusted CA client cert fails TLS handshake ---
	t.Run("untrusted_client_cert_rejected_at_tls", func(t *testing.T) {
		url := fmt.Sprintf("https://pm.%s:%d/ingest/v1/ping", testSiteDomain, httpsPort)
		req, err := http.NewRequest(http.MethodGet, url, nil)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		resp, err := untrustedClient.Do(req)
		if err == nil {
			// Ignore close error before failing the test.
			_ = resp.Body.Close()
			t.Fatalf("expected TLS handshake error for untrusted client cert, got HTTP %d", resp.StatusCode)
		}
	})

	// --- auth.home.example.test post_auth_redirect cookie hardening ---
	t.Run("auth_post_auth_redirect_cookie_hardening", func(t *testing.T) {
		respGood, _ := doReq(t, noCertClient, "auth."+testSiteDomain, "/?redirect_url=https://pm."+testSiteDomain+"/", testExternalIP, "", "")
		cookiesGood := strings.Join(respGood.Header.Values("Set-Cookie"), "\n")
		if !strings.Contains(cookiesGood, "post_auth_redirect=https://pm."+testSiteDomain+"/; Path=/; Max-Age=300; HttpOnly; Secure; SameSite=Lax") {
			t.Fatalf("expected hardened post_auth_redirect cookie, got:\n%s", cookiesGood)
		}

		respEvil, _ := doReq(t, noCertClient, "auth."+testSiteDomain, "/?redirect_url=https://evil.example.net/", testExternalIP, "", "")
		cookiesEvil := strings.Join(respEvil.Header.Values("Set-Cookie"), "\n")
		if strings.Contains(cookiesEvil, "post_auth_redirect=") {
			t.Fatalf("expected open redirect rejected, but Set-Cookie contained post_auth_redirect:\n%s", cookiesEvil)
		}

		respLookalike, _ := doReq(t, noCertClient, "auth."+testSiteDomain, "/?redirect_url=https://home-example.test/", testExternalIP, "", "")
		cookiesLookalike := strings.Join(respLookalike.Header.Values("Set-Cookie"), "\n")
		if strings.Contains(cookiesLookalike, "post_auth_redirect=") {
			t.Fatalf("expected lookalike domain redirect rejected, but Set-Cookie contained post_auth_redirect:\n%s", cookiesLookalike)
		}
	})

	// --- Unknown subdomain aborted ---
	t.Run("unknown_subdomain_aborted", func(t *testing.T) {
		url := fmt.Sprintf("https://unknown.%s:%d/", testSiteDomain, httpsPort)
		req, err := http.NewRequest(http.MethodGet, url, nil)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		resp, err := noCertClient.Do(req)
		if err == nil {
			// Ignore close error before failing the test.
			_ = resp.Body.Close()
			t.Fatalf("expected connection abort for unknown subdomain, got HTTP %d", resp.StatusCode)
		}
	})

	// --- Zero CEL/matcher errors in Caddy logs ---
	if strings.Contains(strings.ToLower(caddyLog.String()), "no such overload") {
		t.Fatalf("Caddy logged CEL overload error:\n%s", caddyLog.String())
	}
}
