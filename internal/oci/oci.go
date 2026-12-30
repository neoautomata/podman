// Package oci implements a pure-Go OCI Registry v2 client for delayed SemVer image selection.
package oci

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

const (
	defaultMaxTagsToInspect = 20
	maxTagListPages         = 20
	defaultMaxRetries       = 4
	defaultBaseRetryDelay   = 2 * time.Second
	defaultMaxRetryDelay    = 60 * time.Second
	maxResponseBytes        = 8 << 20 // 8 MiB response safety cap.
	maxTokenResponseBytes   = 1 << 20 // 1 MiB token response safety cap.
	defaultGitHubAPIBase    = "https://api.github.com"
)

var (
	validDigestRe     = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	pinnedMajorRe     = regexp.MustCompile(`^\^(v?)([0-9]+)\\\.`)
	defaultHTTPClient = newDefaultHTTPClient()
)

var acceptManifestHeader = strings.Join([]string{
	"application/vnd.oci.image.index.v1+json",
	"application/vnd.docker.distribution.manifest.list.v2+json",
	"application/vnd.oci.image.manifest.v1+json",
	"application/vnd.docker.distribution.manifest.v2+json",
}, ", ")

// Candidate represents a resolved SemVer image release eligible for deployment.
type Candidate struct {
	Repo          string
	Tag           string
	Digest        string
	Created       time.Time
	NewerMajorTag string
}

// Selector finds the newest SemVer tag aged at least minAge.
type Selector interface {
	SelectEligible(ctx context.Context, repo, tagPattern string, minAge time.Duration, now time.Time) (Candidate, error)
}

// ReleaseSelector extends Selector to discover candidate tags from GitHub Releases
// for registries whose OCI tag catalogs exceed pagination limits.
type ReleaseSelector interface {
	Selector
	SelectEligibleWithGitHubReleases(ctx context.Context, repo, githubRepo, tagPattern string, minAge time.Duration, now time.Time) (Candidate, error)
}

// Client queries OCI Registry v2 endpoints over HTTP or HTTPS.
type Client struct {
	HTTPClient       *http.Client
	Scheme           string
	TargetOS         string
	TargetArch       string
	MaxTagsToInspect int
	GitHubAPIBase    string

	maxRetries     int
	baseRetryDelay time.Duration
	maxRetryDelay  time.Duration
	sleep          func(context.Context, time.Duration) error
	now            func() time.Time

	tokenMu sync.Mutex
	tokens  map[string]string
}

// NewClient returns an OCI client configured for the current host architecture.
func NewClient() *Client {
	return &Client{
		HTTPClient:       newDefaultHTTPClient(),
		Scheme:           "https",
		TargetOS:         "linux",
		TargetArch:       runtime.GOARCH,
		MaxTagsToInspect: defaultMaxTagsToInspect,
	}
}

func newDefaultHTTPClient() *http.Client {
	return &http.Client{
		Timeout:       30 * time.Second,
		CheckRedirect: checkRegistryRedirect,
	}
}

func checkRegistryRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	prev := via[len(via)-1]
	if strings.EqualFold(prev.URL.Scheme, "https") && !strings.EqualFold(req.URL.Scheme, "https") {
		return fmt.Errorf("reject redirect from %s to %s", prev.URL.Scheme, req.URL.Scheme)
	}
	if !strings.EqualFold(req.URL.Host, prev.URL.Host) || !strings.EqualFold(req.URL.Host, via[0].URL.Host) {
		req.Header.Del("Authorization")
	}
	return nil
}

func (c *Client) httpClient() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return defaultHTTPClient
}

func (c *Client) scheme() string {
	if c.Scheme != "" {
		return c.Scheme
	}
	return "https"
}

func (c *Client) retryLimit() int {
	if c.maxRetries > 0 {
		return c.maxRetries
	}
	return defaultMaxRetries
}

func (c *Client) baseDelay() time.Duration {
	if c.baseRetryDelay > 0 {
		return c.baseRetryDelay
	}
	return defaultBaseRetryDelay
}

func (c *Client) maxDelay() time.Duration {
	if c.maxRetryDelay > 0 {
		return c.maxRetryDelay
	}
	return defaultMaxRetryDelay
}

func (c *Client) currentTime() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *Client) wait(ctx context.Context, d time.Duration) error {
	if c.sleep != nil {
		return c.sleep(ctx, d)
	}
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (c *Client) getToken(key string) string {
	if key == "" {
		return ""
	}
	c.tokenMu.Lock()
	defer c.tokenMu.Unlock()
	return c.tokens[key]
}

func (c *Client) setToken(key, token string) {
	if key == "" {
		return
	}
	c.tokenMu.Lock()
	defer c.tokenMu.Unlock()
	if c.tokens == nil {
		c.tokens = make(map[string]string)
	}
	c.tokens[key] = token
}

type registryStatusError struct {
	url        string
	statusCode int
}

func (e *registryStatusError) Error() string {
	return fmt.Sprintf("registry GET %s returned status %d", e.url, e.statusCode)
}

func isRateLimited(err error) bool {
	var statusErr *registryStatusError
	return errors.As(err, &statusErr) && statusErr.statusCode == http.StatusTooManyRequests
}

func isRetryableStatus(code int) bool {
	return code == http.StatusTooManyRequests || code == http.StatusServiceUnavailable
}

func parseRetryAfter(header string, now time.Time) (time.Duration, bool) {
	v := strings.TrimSpace(header)
	if v == "" {
		return 0, false
	}
	if secs, err := strconv.Atoi(v); err == nil {
		if secs < 0 {
			return 0, false
		}
		if int64(secs) > math.MaxInt64/int64(time.Second) {
			return time.Duration(math.MaxInt64), true
		}
		return time.Duration(secs) * time.Second, true
	}
	if t, err := http.ParseTime(v); err == nil {
		d := t.Sub(now)
		if d < 0 {
			d = 0
		}
		return d, true
	}
	return 0, false
}

func computeRetryDelay(attempt int, retryAfter string, now time.Time, base, maxDelay time.Duration) time.Duration {
	if d, ok := parseRetryAfter(retryAfter, now); ok {
		if d <= 0 {
			return base
		}
		if d > maxDelay {
			return maxDelay
		}
		return d
	}
	shift := attempt
	if shift > 10 {
		shift = 10
	}
	d := base << shift
	if d <= 0 || d > maxDelay {
		return maxDelay
	}
	return d
}

func drainAndClose(body io.ReadCloser) {
	// Ignore drain error because the caller discards this response.
	_, _ = io.Copy(io.Discard, io.LimitReader(body, 4096))
	// Ignore close error because the caller discards this response.
	_ = body.Close()
}

// ParseRepo splits an image repository into registry host and repository path.
func ParseRepo(repo string) (host string, path string, err error) {
	if repo == "" || strings.HasPrefix(repo, "-") || strings.ContainsAny(repo, "@?#") {
		return "", "", fmt.Errorf("invalid image repository: %q", repo)
	}
	for _, r := range repo {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return "", "", fmt.Errorf("invalid image repository: %q", repo)
		}
	}
	parts := strings.SplitN(repo, "/", 2)
	if len(parts) < 2 {
		host = "registry-1.docker.io"
		path = "library/" + repo
	} else if isRegistryHost(parts[0]) {
		host = parts[0]
		path = parts[1]
		if host == "docker.io" || host == "index.docker.io" {
			host = "registry-1.docker.io"
			if path != "" && !strings.Contains(path, "/") {
				path = "library/" + path
			}
		}
	} else {
		host = "registry-1.docker.io"
		path = repo
	}
	if host == "" || host == "." || host == ".." || strings.HasPrefix(host, ":") || strings.HasSuffix(host, ":") {
		return "", "", fmt.Errorf("invalid image repository host: %q", repo)
	}
	if path == "" || strings.Contains(path, ":") {
		return "", "", fmt.Errorf("invalid image repository path: %q", repo)
	}
	for _, seg := range strings.Split(path, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", "", fmt.Errorf("invalid image repository path segment in %q", repo)
		}
	}
	return host, path, nil
}

func isRegistryHost(segment string) bool {
	return segment == "localhost" || strings.ContainsAny(segment, ".:")
}

// SelectEligible returns the newest tag matching tagPattern whose Created timestamp
// is at least minAge before now.
func (c *Client) SelectEligible(ctx context.Context, repo, tagPattern string, minAge time.Duration, now time.Time) (Candidate, error) {
	if minAge < 0 {
		return Candidate{}, fmt.Errorf("minimum age must be non-negative: %s", minAge)
	}
	re, err := regexp.Compile(tagPattern)
	if err != nil {
		return Candidate{}, fmt.Errorf("compile tag pattern %q: %w", tagPattern, err)
	}
	host, repoPath, err := ParseRepo(repo)
	if err != nil {
		return Candidate{}, err
	}

	tags, err := c.listTags(ctx, host, repoPath)
	if err != nil {
		return Candidate{}, fmt.Errorf("list tags for %s: %w", repo, err)
	}
	return c.selectEligibleFromTags(ctx, repo, host, repoPath, tagPattern, re, tags, minAge, now)
}

// SelectEligibleWithGitHubReleases discovers candidate tags from GitHub Releases
// and verifies digests and creation timestamps against the OCI registry.
func (c *Client) SelectEligibleWithGitHubReleases(ctx context.Context, repo, githubRepo, tagPattern string, minAge time.Duration, now time.Time) (Candidate, error) {
	if minAge < 0 {
		return Candidate{}, fmt.Errorf("minimum age must be non-negative: %s", minAge)
	}
	re, err := regexp.Compile(tagPattern)
	if err != nil {
		return Candidate{}, fmt.Errorf("compile tag pattern %q: %w", tagPattern, err)
	}
	host, repoPath, err := ParseRepo(repo)
	if err != nil {
		return Candidate{}, err
	}

	tags, err := c.listGitHubReleaseTags(ctx, githubRepo)
	if err != nil {
		return Candidate{}, fmt.Errorf("list GitHub releases for %s: %w", githubRepo, err)
	}
	return c.selectEligibleFromTags(ctx, repo, host, repoPath, tagPattern, re, tags, minAge, now)
}

func (c *Client) selectEligibleFromTags(ctx context.Context, repo, host, repoPath, tagPattern string, re *regexp.Regexp, tags []string, minAge time.Duration, now time.Time) (Candidate, error) {

	var matched []semverTag
	for _, t := range tags {
		if !re.MatchString(t) {
			continue
		}
		sv, ok := parseSemver(t)
		if !ok {
			continue
		}
		matched = append(matched, sv)
	}
	if len(matched) == 0 {
		return Candidate{}, fmt.Errorf("no versioned tags matched %q for %s", tagPattern, repo)
	}

	sort.Slice(matched, func(i, j int) bool {
		return compareSemver(matched[i], matched[j]) > 0
	})

	limit := c.MaxTagsToInspect
	if limit <= 0 {
		limit = defaultMaxTagsToInspect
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
		digest, created, inspectErr := c.inspectTag(ctx, host, repoPath, sv.raw)
		if inspectErr != nil {
			if err := ctx.Err(); err != nil {
				return Candidate{}, err
			}
			if isRateLimited(inspectErr) {
				if inspected == 0 {
					return Candidate{}, fmt.Errorf("failed to inspect any candidate tags for %s: %w", repo, inspectErr)
				}
				return Candidate{}, fmt.Errorf("inspect %s:%s: %w", repo, sv.raw, inspectErr)
			}
			lastErr = inspectErr
			continue
		}
		if !validDigestRe.MatchString(digest) {
			lastErr = fmt.Errorf("invalid digest %q for %s:%s", digest, repo, sv.raw)
			continue
		}
		inspected++
		if now.Sub(created) >= minAge {
			cand := Candidate{
				Repo:    repo,
				Tag:     sv.raw,
				Digest:  digest,
				Created: created,
			}
			cand.NewerMajorTag = c.findNewerMajorTag(ctx, host, repoPath, tagPattern, tags, minAge, now, limit)
			return cand, nil
		}
	}

	if inspected == 0 {
		return Candidate{}, fmt.Errorf("failed to inspect any candidate tags for %s: %w", repo, lastErr)
	}
	return Candidate{}, fmt.Errorf("no tag for %s met minimum age %s", repo, minAge)
}

func (c *Client) findNewerMajorTag(ctx context.Context, host, repoPath, tagPattern string, tags []string, minAge time.Duration, now time.Time, limit int) string {
	m := pinnedMajorRe.FindStringSubmatch(tagPattern)
	if len(m) != 3 {
		return ""
	}
	pinnedMajor, err := strconv.Atoi(m[2])
	if err != nil {
		return ""
	}
	relaxedPattern := "^" + m[1] + `[0-9]+\.` + tagPattern[len(m[0]):]
	relaxedRe, err := regexp.Compile(relaxedPattern)
	if err != nil {
		return ""
	}

	var higher []semverTag
	for _, t := range tags {
		if !relaxedRe.MatchString(t) {
			continue
		}
		sv, ok := parseSemver(t)
		if !ok || sv.major <= pinnedMajor {
			continue
		}
		higher = append(higher, sv)
	}
	if len(higher) == 0 {
		return ""
	}

	sort.Slice(higher, func(i, j int) bool {
		return compareSemver(higher[i], higher[j]) > 0
	})
	if len(higher) > limit {
		higher = higher[:limit]
	}

	for _, sv := range higher {
		if ctx.Err() != nil {
			return ""
		}
		// Ignore inspection errors on this advisory check so they never fail a valid update.
		digest, created, inspectErr := c.inspectTag(ctx, host, repoPath, sv.raw)
		if inspectErr != nil {
			if isRateLimited(inspectErr) {
				return ""
			}
			continue
		}
		if !validDigestRe.MatchString(digest) {
			continue
		}
		if now.Sub(created) >= minAge {
			return sv.raw
		}
	}
	return ""
}

type semverTag struct {
	raw   string
	major int
	minor int
	patch int
}

func parseSemver(tag string) (semverTag, bool) {
	s := strings.TrimPrefix(tag, "v")
	parts := strings.Split(s, ".")
	if len(parts) != 2 && len(parts) != 3 {
		return semverTag{}, false
	}
	maj, err1 := strconv.Atoi(parts[0])
	var min, pat int
	var err2, err3 error
	if len(parts) == 2 {
		minPart, _, _ := strings.Cut(parts[1], "-")
		min, err2 = strconv.Atoi(minPart)
	} else {
		min, err2 = strconv.Atoi(parts[1])
		patchPart, _, _ := strings.Cut(parts[2], "-")
		pat, err3 = strconv.Atoi(patchPart)
	}
	if err1 != nil || err2 != nil || err3 != nil || maj < 0 || min < 0 || pat < 0 {
		return semverTag{}, false
	}
	return semverTag{raw: tag, major: maj, minor: min, patch: pat}, true
}

func compareSemver(a, b semverTag) int {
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
	return strings.Compare(a.raw, b.raw)
}

type tagsResponse struct {
	Tags []string `json:"tags"`
}

type githubRelease struct {
	TagName string `json:"tag_name"`
	Draft   bool   `json:"draft"`
}

func (c *Client) listGitHubReleaseTags(ctx context.Context, githubRepo string) ([]string, error) {
	owner, name, ok := strings.Cut(githubRepo, "/")
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") || owner == "." || owner == ".." || name == "." || name == ".." {
		return nil, fmt.Errorf("invalid GitHub repository: %q", githubRepo)
	}
	base := strings.TrimRight(c.GitHubAPIBase, "/")
	if base == "" {
		base = defaultGitHubAPIBase
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/releases?per_page=100", base, url.PathEscape(owner), url.PathEscape(name))
	var resp *http.Response
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("User-Agent", "podctl")

		resp, err = c.httpClient().Do(req)
		if err != nil {
			return nil, err
		}
		if isRetryableStatus(resp.StatusCode) && attempt < c.retryLimit() {
			delay := computeRetryDelay(attempt, resp.Header.Get("Retry-After"), c.currentTime(), c.baseDelay(), c.maxDelay())
			drainAndClose(resp.Body)
			if err := c.wait(ctx, delay); err != nil {
				return nil, err
			}
			continue
		}
		break
	}
	defer func() {
		// Ignore close error after reading the response body.
		_ = resp.Body.Close()
	}()
	body, err := readBodyLimited(resp.Body, maxResponseBytes)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s returned HTTP %d: %s", endpoint, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var releases []githubRelease
	if err := json.Unmarshal(body, &releases); err != nil {
		return nil, fmt.Errorf("parse GitHub releases JSON: %w", err)
	}
	tags := make([]string, 0, len(releases))
	for _, rel := range releases {
		if rel.Draft || rel.TagName == "" {
			continue
		}
		tags = append(tags, rel.TagName)
	}
	return tags, nil
}

func (c *Client) listTags(ctx context.Context, host, repoPath string) ([]string, error) {
	scheme := c.scheme()
	tokenKey := host + "/" + repoPath
	nextURL := fmt.Sprintf("%s://%s/v2/%s/tags/list?n=1000", scheme, host, repoPath)
	var allTags []string

	for page := 0; page < maxTagListPages && nextURL != ""; page++ {
		body, headers, err := c.doRegistryGET(ctx, nextURL, "application/json", tokenKey)
		if err != nil {
			return nil, err
		}
		var resp tagsResponse
		if err := json.Unmarshal(body, &resp); err != nil {
			return nil, fmt.Errorf("parse tags list JSON: %w", err)
		}
		allTags = append(allTags, resp.Tags...)
		nextURL, err = parseNextLink(headers.Get("Link"), scheme, host)
		if err != nil {
			return nil, err
		}
	}
	if nextURL != "" {
		return nil, fmt.Errorf("tags list exceeded %d pages", maxTagListPages)
	}
	return allTags, nil
}

func parseNextLink(linkHeader, scheme, host string) (string, error) {
	if linkHeader == "" {
		return "", nil
	}
	for _, part := range strings.Split(linkHeader, ",") {
		part = strings.TrimSpace(part)
		if !hasNextRel(part) {
			continue
		}
		start := strings.Index(part, "<")
		end := strings.Index(part, ">")
		if start < 0 || end <= start+1 {
			return "", fmt.Errorf("invalid pagination link header %q", linkHeader)
		}
		ref := part[start+1 : end]
		u, err := url.Parse(ref)
		if err != nil {
			return "", fmt.Errorf("parse pagination link %q: %w", ref, err)
		}
		if u.Scheme != "" || u.Host != "" {
			if !strings.EqualFold(u.Scheme, scheme) || !strings.EqualFold(u.Host, host) || u.User != nil {
				return "", fmt.Errorf("reject pagination link %q with mismatched host or scheme", ref)
			}
			return u.String(), nil
		}
		if strings.HasPrefix(ref, "/") {
			return fmt.Sprintf("%s://%s%s", scheme, host, ref), nil
		}
		return "", fmt.Errorf("reject relative pagination link %q", ref)
	}
	return "", nil
}

func hasNextRel(linkPart string) bool {
	paramPart := linkPart
	if end := strings.Index(linkPart, ">"); end >= 0 {
		paramPart = linkPart[end+1:]
	}
	for _, param := range strings.Split(paramPart, ";") {
		k, v, ok := strings.Cut(param, "=")
		if !ok {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(k), "rel") {
			continue
		}
		v = strings.TrimSpace(v)
		if len(v) >= 2 && v[0] == '"' && v[len(v)-1] == '"' {
			v = v[1 : len(v)-1]
		}
		for _, token := range strings.Fields(v) {
			if strings.EqualFold(token, "next") {
				return true
			}
		}
	}
	return false
}

type manifestEnvelope struct {
	MediaType string `json:"mediaType"`
	Config    *struct {
		Digest string `json:"digest"`
	} `json:"config"`
	Manifests []struct {
		Digest   string `json:"digest"`
		Platform *struct {
			OS           string `json:"os"`
			Architecture string `json:"architecture"`
		} `json:"platform"`
	} `json:"manifests"`
}

type imageConfigBlob struct {
	Created string `json:"created"`
}

func (c *Client) inspectTag(ctx context.Context, host, repoPath, tag string) (string, time.Time, error) {
	scheme := c.scheme()
	tokenKey := host + "/" + repoPath
	manifestURL := fmt.Sprintf("%s://%s/v2/%s/manifests/%s", scheme, host, repoPath, url.PathEscape(tag))
	body, headers, err := c.doRegistryGET(ctx, manifestURL, acceptManifestHeader, tokenKey)
	if err != nil {
		return "", time.Time{}, err
	}

	topDigest := strings.TrimSpace(headers.Get("Docker-Content-Digest"))
	var env manifestEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		return "", time.Time{}, fmt.Errorf("parse manifest JSON for %s: %w", tag, err)
	}

	targetManifest := env
	selectedDigest := topDigest

	if len(env.Manifests) > 0 && env.Config == nil {
		targetOS := c.TargetOS
		if targetOS == "" {
			targetOS = "linux"
		}
		targetArch := c.TargetArch
		if targetArch == "" {
			targetArch = runtime.GOARCH
		}
		var platDigest string
		for _, m := range env.Manifests {
			if m.Platform != nil && m.Platform.OS == targetOS && m.Platform.Architecture == targetArch {
				platDigest = m.Digest
				break
			}
		}
		if platDigest == "" {
			return "", time.Time{}, fmt.Errorf("no manifest for %s/%s in %s", targetOS, targetArch, tag)
		}
		if !validDigestRe.MatchString(platDigest) {
			return "", time.Time{}, fmt.Errorf("invalid platform digest %q for %s", platDigest, tag)
		}
		platURL := fmt.Sprintf("%s://%s/v2/%s/manifests/%s", scheme, host, repoPath, platDigest)
		platBody, platHeaders, err := c.doRegistryGET(ctx, platURL, acceptManifestHeader, tokenKey)
		if err != nil {
			return "", time.Time{}, err
		}
		if err := json.Unmarshal(platBody, &targetManifest); err != nil {
			return "", time.Time{}, fmt.Errorf("parse platform manifest for %s: %w", tag, err)
		}
		if selectedDigest == "" {
			selectedDigest = strings.TrimSpace(platHeaders.Get("Docker-Content-Digest"))
		}
		if selectedDigest == "" {
			selectedDigest = platDigest
		}
	}

	if targetManifest.Config == nil || targetManifest.Config.Digest == "" {
		return "", time.Time{}, fmt.Errorf("manifest for %s missing config digest", tag)
	}
	if !validDigestRe.MatchString(targetManifest.Config.Digest) {
		return "", time.Time{}, fmt.Errorf("invalid config digest %q for %s", targetManifest.Config.Digest, tag)
	}

	blobURL := fmt.Sprintf("%s://%s/v2/%s/blobs/%s", scheme, host, repoPath, targetManifest.Config.Digest)
	blobBody, _, err := c.doRegistryGET(ctx, blobURL, "application/json", tokenKey)
	if err != nil {
		return "", time.Time{}, err
	}
	var cfg imageConfigBlob
	if err := json.Unmarshal(blobBody, &cfg); err != nil {
		return "", time.Time{}, fmt.Errorf("parse image config blob for %s: %w", tag, err)
	}
	if cfg.Created == "" {
		return "", time.Time{}, fmt.Errorf("image config for %s missing created timestamp", tag)
	}
	created, err := time.Parse(time.RFC3339Nano, cfg.Created)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("parse created timestamp %q: %w", cfg.Created, err)
	}
	if selectedDigest == "" {
		return "", time.Time{}, fmt.Errorf("registry did not return Docker-Content-Digest for %s", tag)
	}
	return selectedDigest, created, nil
}

func (c *Client) doRegistryGET(ctx context.Context, rawURL, accept, tokenKey string) ([]byte, http.Header, error) {
	httpClient := c.httpClient()
	refreshedAuth := false

	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		if err != nil {
			return nil, nil, err
		}
		if accept != "" {
			req.Header.Set("Accept", accept)
		}
		if tok := c.getToken(tokenKey); tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}

		resp, err := httpClient.Do(req)
		if err != nil {
			return nil, nil, err
		}

		if resp.StatusCode == http.StatusUnauthorized && !refreshedAuth {
			challenge := resp.Header.Get("Www-Authenticate")
			drainAndClose(resp.Body)

			token, tokenErr := c.fetchBearerToken(ctx, challenge)
			if tokenErr != nil {
				return nil, nil, fmt.Errorf("registry auth failed: %w", tokenErr)
			}
			c.setToken(tokenKey, token)
			refreshedAuth = true
			attempt--
			continue
		}

		if isRetryableStatus(resp.StatusCode) && attempt < c.retryLimit() {
			delay := computeRetryDelay(attempt, resp.Header.Get("Retry-After"), c.currentTime(), c.baseDelay(), c.maxDelay())
			drainAndClose(resp.Body)
			if err := c.wait(ctx, delay); err != nil {
				return nil, nil, err
			}
			continue
		}

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			statusCode := resp.StatusCode
			drainAndClose(resp.Body)
			return nil, nil, &registryStatusError{url: rawURL, statusCode: statusCode}
		}

		body, err := readBodyLimited(resp.Body, maxResponseBytes)
		// Ignore close error after reading the full response body.
		_ = resp.Body.Close()
		if err != nil {
			return nil, nil, err
		}
		return body, resp.Header, nil
	}
}

func (c *Client) fetchBearerToken(ctx context.Context, challenge string) (string, error) {
	trimmed := strings.TrimSpace(challenge)
	if !strings.HasPrefix(strings.ToLower(trimmed), "bearer ") {
		return "", fmt.Errorf("unsupported auth challenge: %q", challenge)
	}
	params := parseAuthParams(strings.TrimSpace(trimmed[len("Bearer "):]))
	realm := params["realm"]
	if realm == "" {
		return "", errors.New("auth challenge missing realm")
	}
	u, err := url.Parse(realm)
	if err != nil {
		return "", fmt.Errorf("invalid auth realm %q: %w", realm, err)
	}
	if !strings.EqualFold(u.Scheme, c.scheme()) || u.Host == "" || u.User != nil {
		return "", fmt.Errorf("invalid auth realm %q", realm)
	}
	q := u.Query()
	if svc := params["service"]; svc != "" {
		q.Set("service", svc)
	}
	if scope := params["scope"]; scope != "" {
		q.Set("scope", scope)
	}
	u.RawQuery = q.Encode()

	tokenURL := u.String()
	var resp *http.Response
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, tokenURL, nil)
		if err != nil {
			return "", err
		}
		resp, err = c.httpClient().Do(req)
		if err != nil {
			return "", err
		}
		if isRetryableStatus(resp.StatusCode) && attempt < c.retryLimit() {
			delay := computeRetryDelay(attempt, resp.Header.Get("Retry-After"), c.currentTime(), c.baseDelay(), c.maxDelay())
			drainAndClose(resp.Body)
			if err := c.wait(ctx, delay); err != nil {
				return "", err
			}
			continue
		}
		break
	}
	defer func() {
		// Ignore close error after reading the auth token response.
		_ = resp.Body.Close()
	}()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// Ignore drain error because the client returns the HTTP status error.
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return "", fmt.Errorf("token endpoint returned status %d", resp.StatusCode)
	}
	body, err := readBodyLimited(resp.Body, maxTokenResponseBytes)
	if err != nil {
		return "", err
	}
	var tokenResp struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(body, &tokenResp); err != nil {
		return "", fmt.Errorf("parse token JSON: %w", err)
	}
	if tokenResp.Token != "" {
		return tokenResp.Token, nil
	}
	if tokenResp.AccessToken != "" {
		return tokenResp.AccessToken, nil
	}
	return "", errors.New("token response did not contain a token")
}

func readBodyLimited(r io.Reader, limit int64) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("response body exceeded %d bytes", limit)
	}
	return body, nil
}

var authParamRe = regexp.MustCompile(`([a-zA-Z0-9_]+)="([^"]*)"`)

func parseAuthParams(s string) map[string]string {
	out := make(map[string]string)
	for _, match := range authParamRe.FindAllStringSubmatch(s, -1) {
		out[match[1]] = match[2]
	}
	return out
}
