// Package gomod queries the Go module proxy for delayed SemVer releases.
package gomod

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	defaultProxyBaseURL     = "https://proxy.golang.org"
	defaultMaxVersionsCheck = 20
	maxListBodyBytes        = 4 << 20
	maxInfoBodyBytes        = 64 * 1024
)

var (
	validModuleRe     = regexp.MustCompile(`^[A-Za-z0-9._~/-]+$`)
	stableTagRe       = regexp.MustCompile(`^v([0-9]+)\.([0-9]+)\.([0-9]+)$`)
	defaultHTTPClient = newDefaultHTTPClient()
)

// Candidate represents an eligible Go module release.
type Candidate struct {
	Module  string
	Version string
	Time    time.Time
}

// Selector chooses the newest Go module version older than minAge.
type Selector interface {
	SelectEligible(ctx context.Context, modulePath string, minAge time.Duration, now time.Time) (Candidate, error)
}

// Client queries a Go module proxy over HTTP.
type Client struct {
	HTTPClient           *http.Client
	BaseURL              string
	MaxVersionsToInspect int
}

// NewClient returns a Client configured for proxy.golang.org.
func NewClient() *Client {
	return &Client{
		HTTPClient:           newDefaultHTTPClient(),
		BaseURL:              defaultProxyBaseURL,
		MaxVersionsToInspect: defaultMaxVersionsCheck,
	}
}

func newDefaultHTTPClient() *http.Client {
	return &http.Client{
		Timeout:       30 * time.Second,
		CheckRedirect: checkProxyRedirect,
	}
}

func checkProxyRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 5 {
		return errors.New("stopped after 5 redirects")
	}
	prev := via[len(via)-1].URL
	if prev.Scheme == "https" && req.URL.Scheme != "https" {
		return fmt.Errorf("reject redirect from %s to %s", prev.Scheme, req.URL.Scheme)
	}
	return nil
}

// ValidateModulePath verifies that modulePath is a safe Go module path.
func ValidateModulePath(modulePath string) error {
	if modulePath == "" {
		return errors.New("module path cannot be empty")
	}
	if strings.HasPrefix(modulePath, "/") || strings.HasSuffix(modulePath, "/") || strings.Contains(modulePath, "..") || strings.Contains(modulePath, "//") {
		return fmt.Errorf("invalid module path %q", modulePath)
	}
	if !validModuleRe.MatchString(modulePath) || !strings.Contains(modulePath, "/") {
		return fmt.Errorf("invalid module path %q", modulePath)
	}
	return nil
}

// EscapeModulePath encodes uppercase ASCII letters per the Go module proxy protocol.
func EscapeModulePath(modulePath string) (string, error) {
	if err := ValidateModulePath(modulePath); err != nil {
		return "", err
	}
	var b strings.Builder
	b.Grow(len(modulePath))
	for i := 0; i < len(modulePath); i++ {
		ch := modulePath[i]
		if ch >= 'A' && ch <= 'Z' {
			b.WriteByte('!')
			b.WriteByte(ch + ('a' - 'A'))
		} else {
			b.WriteByte(ch)
		}
	}
	return b.String(), nil
}

// SelectEligible returns the newest stable SemVer version at least minAge old.
func (c *Client) SelectEligible(ctx context.Context, modulePath string, minAge time.Duration, now time.Time) (Candidate, error) {
	if minAge < 0 {
		return Candidate{}, fmt.Errorf("minimum age must be non-negative: %s", minAge)
	}
	escaped, err := EscapeModulePath(modulePath)
	if err != nil {
		return Candidate{}, err
	}

	versions, err := c.listVersions(ctx, escaped)
	if err != nil {
		return Candidate{}, err
	}

	matched := make([]semverVersion, 0, len(versions))
	for _, raw := range versions {
		sv, ok := parseStableSemver(raw)
		if !ok {
			continue
		}
		matched = append(matched, sv)
	}
	if len(matched) == 0 {
		return Candidate{}, fmt.Errorf("no stable versions found for %s", modulePath)
	}

	sort.Slice(matched, func(i, j int) bool {
		return compareSemver(matched[i], matched[j]) > 0
	})

	limit := c.MaxVersionsToInspect
	if limit <= 0 {
		limit = defaultMaxVersionsCheck
	}
	if len(matched) > limit {
		matched = matched[:limit]
	}

	inspected := 0
	var lastErr error
	for _, sv := range matched {
		if err := ctx.Err(); err != nil {
			return Candidate{}, err
		}
		releaseTime, infoErr := c.fetchVersionTime(ctx, escaped, sv.raw)
		if infoErr != nil {
			if err := ctx.Err(); err != nil {
				return Candidate{}, err
			}
			lastErr = infoErr
			continue
		}
		inspected++
		if now.Sub(releaseTime) >= minAge {
			return Candidate{
				Module:  modulePath,
				Version: sv.raw,
				Time:    releaseTime,
			}, nil
		}
	}

	if inspected == 0 {
		return Candidate{}, fmt.Errorf("failed to inspect any version for %s: %w", modulePath, lastErr)
	}
	return Candidate{}, fmt.Errorf("no version for %s met minimum age %s", modulePath, minAge)
}

func (c *Client) baseURL() string {
	if c.BaseURL != "" {
		return strings.TrimRight(c.BaseURL, "/")
	}
	return defaultProxyBaseURL
}

func (c *Client) httpClient() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return defaultHTTPClient
}

func (c *Client) listVersions(ctx context.Context, escapedModule string) ([]string, error) {
	url := fmt.Sprintf("%s/%s/@v/list", c.baseURL(), escapedModule)
	body, err := c.doGET(ctx, url, maxListBodyBytes)
	if err != nil {
		return nil, fmt.Errorf("list versions for %s: %w", escapedModule, err)
	}
	lines := strings.Split(string(body), "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line != "" {
			out = append(out, line)
		}
	}
	return out, nil
}

type versionInfo struct {
	Version string `json:"Version"`
	Time    string `json:"Time"`
}

func (c *Client) fetchVersionTime(ctx context.Context, escapedModule, version string) (time.Time, error) {
	url := fmt.Sprintf("%s/%s/@v/%s.info", c.baseURL(), escapedModule, version)
	body, err := c.doGET(ctx, url, maxInfoBodyBytes)
	if err != nil {
		return time.Time{}, fmt.Errorf("fetch info for %s@%s: %w", escapedModule, version, err)
	}
	var info versionInfo
	if err := json.Unmarshal(body, &info); err != nil {
		return time.Time{}, fmt.Errorf("decode info for %s@%s: %w", escapedModule, version, err)
	}
	if info.Time == "" {
		return time.Time{}, fmt.Errorf("missing timestamp for %s@%s", escapedModule, version)
	}
	parsed, err := time.Parse(time.RFC3339Nano, info.Time)
	if err != nil {
		return time.Time{}, fmt.Errorf("parse timestamp %q for %s@%s: %w", info.Time, escapedModule, version, err)
	}
	return parsed.UTC(), nil
}

func (c *Client) doGET(ctx context.Context, targetURL string, maxBytes int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer func() {
		// Ignore close error because the response body was already read or drained.
		_ = resp.Body.Close()
	}()
	if resp.StatusCode != http.StatusOK {
		// Ignore drain error because the HTTP status error takes precedence.
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("proxy HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("proxy response exceeds %d bytes", maxBytes)
	}
	return data, nil
}

type semverVersion struct {
	raw   string
	major int
	minor int
	patch int
}

func parseStableSemver(tag string) (semverVersion, bool) {
	m := stableTagRe.FindStringSubmatch(tag)
	if len(m) != 4 {
		return semverVersion{}, false
	}
	maj, err1 := strconv.Atoi(m[1])
	min, err2 := strconv.Atoi(m[2])
	pat, err3 := strconv.Atoi(m[3])
	if err1 != nil || err2 != nil || err3 != nil || maj < 0 || min < 0 || pat < 0 {
		return semverVersion{}, false
	}
	return semverVersion{raw: tag, major: maj, minor: min, patch: pat}, true
}

func compareSemver(a, b semverVersion) int {
	if a.major != b.major {
		if a.major > b.major {
			return 1
		}
		return -1
	}
	if a.minor != b.minor {
		if a.minor > b.minor {
			return 1
		}
		return -1
	}
	if a.patch != b.patch {
		if a.patch > b.patch {
			return 1
		}
		return -1
	}
	return 0
}
