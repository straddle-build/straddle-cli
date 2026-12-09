// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

package client

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/straddle-build/straddle-cli/internal/cliutil"
	"github.com/straddle-build/straddle-cli/internal/config"
)

const BinaryResponseHeader = "X-Straddle-Binary-Response"

// cacheTTL is the maximum age of a read-through HTTP GET cache entry. An
// entry past this age is both ignored for replay and removed from disk so
// the TTL governs on-disk retention, not just replay eligibility. Cached
// bodies routinely contain customer PII, so expired entries must not
// linger until a later mutation wholesale-invalidates the cache directory.
const cacheTTL = 5 * time.Minute

// httpCacheVersion namespaces the on-disk HTTP GET cache so upgrades from
// unversioned v1.1.1 layouts cannot replay stale opaque entries that may
// hold unmasked PII.
const httpCacheVersion = "v2"

// userAgentProduct is the product token sent on every outbound request.
// The Straddle API parses User-Agent as an RFC 9110 product list and
// answers HTTP 500 to module-path style values such as
// "github.com/org/repo/v1", so every value must come from UserAgent.
const userAgentProduct = "straddle-cli"

// UserAgent formats the CLI's User-Agent header: the product token, the
// CLI version when known, and an optional parenthesised comment naming
// the subsystem (deliver, feedback) that sent the request.
func UserAgent(version, comment string) string {
	value := userAgentProduct
	if version != "" {
		value += "/" + version
	}
	if comment != "" {
		value += " (" + comment + ")"
	}
	return value
}

type Client struct {
	BaseURL    string
	Config     *config.Config
	HTTPClient *http.Client
	DryRun     bool
	NoCache    bool
	// ConfirmWrite runs once before a live write enters the retry loop.
	// The CLI supplies its consent policy; dry runs and read-only calls skip it.
	ConfirmWrite func(method, targetURL string) error
	// Version is the CLI version reported in the User-Agent header.
	Version         string
	cacheDir        string
	defaultCacheDir string
	legacyCacheDir  string
	legacyCacheOnce sync.Once
	limiter         *cliutil.AdaptiveLimiter
}

// APIError carries HTTP status information for structured exit codes.
type APIError struct {
	Method     string
	Path       string
	StatusCode int
	Body       string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("%s %s returned HTTP %d: %s", e.Method, e.Path, e.StatusCode, e.Body)
}

type nonRetryableError struct {
	err error
}

func (e *nonRetryableError) Error() string {
	return e.err.Error()
}

func (e *nonRetryableError) Unwrap() error {
	return e.err
}

// NonRetryable marks err for immediate return from the request retry loop.
func NonRetryable(err error) error {
	if err == nil {
		return nil
	}
	return &nonRetryableError{err: err}
}

func newHTTPClient(timeout time.Duration, jar http.CookieJar) *http.Client {
	return &http.Client{Timeout: timeout, Jar: jar}
}

func New(cfg *config.Config, timeout time.Duration, rateLimit float64) *Client {
	homeDir, homeErr := os.UserHomeDir()
	var legacyCacheDir, cacheDir string
	if homeErr == nil && homeDir != "" {
		legacyCacheDir = filepath.Join(homeDir, ".cache", "straddle", "http")
		cacheDir = filepath.Join(legacyCacheDir, httpCacheVersion)
	}
	httpClient := newHTTPClient(timeout, nil)
	c := &Client{
		BaseURL:         strings.TrimRight(cfg.EffectiveBaseURL(), "/"),
		Config:          cfg,
		HTTPClient:      httpClient,
		cacheDir:        cacheDir,
		defaultCacheDir: cacheDir,
		legacyCacheDir:  legacyCacheDir,
		limiter:         cliutil.NewAdaptiveLimiter(rateLimit),
	}
	// CheckRedirect re-derives auth on each hop. Go's default replays the
	// original Authorization header verbatim, which breaks nonce-bound
	// schemes (OAuth 1.0a PLAINTEXT, SigV4, Hawk): the duplicate nonce
	// trips the server's replay detector with a 401. c.authHeader()
	// returns a fresh value for those schemes and the same static value
	// for Bearer/api_key, so post-redirect headers are byte-identical for
	// static auth and freshly-signed for nonce-bound auth.
	httpClient.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return NonRetryable(errors.New("stopped after 10 redirects"))
		}
		prev := via[len(via)-1]
		if isMutatingVerb(prev.Method) && req.Method != prev.Method {
			if req.Response != nil {
				return NonRetryable(fmt.Errorf("refused HTTP %d redirect that would rewrite %s to %s", req.Response.StatusCode, prev.Method, req.Method))
			}
			return NonRetryable(fmt.Errorf("refused redirect that would rewrite %s to %s", prev.Method, req.Method))
		}
		if prev.URL.Scheme == "https" && req.URL.Scheme == "http" &&
			(isMutatingVerb(prev.Method) || prev.Body != nil || prev.GetBody != nil || req.Body != nil || req.GetBody != nil) {
			return NonRetryable(errors.New("refused HTTPS to HTTP redirect for a write or request with a body"))
		}
		// net/http copies custom headers even to unrelated hosts. Forward only
		// the headers needed to negotiate and replay the request.
		if !redirectAllowsAuth(via, req) {
			for key := range req.Header {
				switch key {
				case "Accept", "Content-Type", "User-Agent", idempotencyKeyHeader:
				default:
					delete(req.Header, key)
				}
			}
			return nil
		}
		if h, err := c.authHeader(); err == nil && h != "" {
			req.Header.Set("Authorization", h) //nolint:gosec // deliberate: re-derived per hop for nonce-bound schemes; cross-origin and https downgrades are stripped above
		}
		return nil
	}
	return c
}

func effectivePort(u *url.URL) string {
	if port := u.Port(); port != "" {
		return port
	}
	if u.Scheme == "https" {
		return "443"
	}
	return "80"
}

func sameOrigin(a, b *url.URL) bool {
	if a.Scheme != b.Scheme || effectivePort(a) != effectivePort(b) {
		return false
	}
	left, right := a.Hostname(), b.Hostname()
	if left == right {
		return true
	}
	if strings.Contains(left, ":") || strings.Contains(right, ":") {
		// Compare the address numerically, but the interface zone verbatim.
		x, err := netip.ParseAddr(left)
		y, otherErr := netip.ParseAddr(right)
		return err == nil && otherErr == nil && x == y
	}
	return strings.EqualFold(left, right)
}

func redirectAllowsAuth(via []*http.Request, target *http.Request) bool {
	origin := via[0].URL
	if !sameOrigin(origin, target.URL) {
		return false
	}
	for _, hop := range via[1:] {
		if !sameOrigin(origin, hop.URL) {
			return false
		}
	}
	return true
}

// RateLimit returns the current effective rate limit in req/s. Returns 0 if disabled.
func (c *Client) RateLimit() float64 {
	return c.limiter.Rate()
}

func (c *Client) Get(path string, params map[string]string) (json.RawMessage, error) {
	return c.GetWithHeaders(path, params, nil)
}

func (c *Client) GetWithHeaders(path string, params map[string]string, headers map[string]string) (json.RawMessage, error) {
	c.retireLegacyCache()
	// Check cache for GET requests
	if !c.NoCache && !c.DryRun && c.cacheDir != "" {
		if cached, ok := c.readCache(path, params, headers); ok {
			return cached, nil
		}
	}
	result, _, err := c.do("GET", path, params, nil, headers)
	if err == nil && !c.NoCache && !c.DryRun && c.cacheDir != "" {
		c.writeCache(path, params, headers, result)
	}
	return result, err
}

func (c *Client) GetWithValues(path string, query url.Values, headers map[string]string) (json.RawMessage, error) {
	c.retireLegacyCache()
	cachePath := path
	if encodedQuery := query.Encode(); encodedQuery != "" {
		cachePath += "?" + encodedQuery
	}

	if !c.NoCache && !c.DryRun && c.cacheDir != "" {
		if cached, ok := c.readCache(cachePath, nil, headers); ok {
			return cached, nil
		}
	}
	result, _, err := c.doInternalWithValues("GET", path, nil, query, nil, headers, false)
	if err == nil && !c.NoCache && !c.DryRun && c.cacheDir != "" {
		c.writeCache(cachePath, nil, headers, result)
	}
	return result, err
}

func (c *Client) DoWithValues(method, path string, query url.Values, body any, headers map[string]string) (json.RawMessage, int, error) {
	return c.doInternalWithValues(method, path, nil, query, body, headers, false)
}

func (c *Client) ProbeGet(path string) (int, error) {
	_, status, err := c.do("GET", path, nil, nil, nil)
	return status, err
}

func (c *Client) cacheKey(path string, params map[string]string, headers map[string]string) string {
	key := path
	key += "|base_url=" + c.BaseURL
	if c.Config != nil {
		authHeader, authSource := c.Config.ResolveAuth()
		key += "|auth_source=" + authSource
		if authHeader != "" {
			authHash := sha256.Sum256([]byte(authHeader))
			key += "|auth=" + hex.EncodeToString(authHash[:8])
		}
		if c.Config.Path != "" {
			key += "|config_path=" + c.Config.Path
		}
		key += normalizedHeaderKey("config_headers", c.Config.Headers)
	}
	key += "|params=" + stringMapCacheKey(params)
	// Include resolved template-var values in the cache identity so two
	// tenants (different SHOPIFY_SHOP) never collide on the same path, and
	// flipping a value back to unset misses the warm cache and surfaces
	// the actionable error from buildURL instead of returning stale data.
	if c.Config != nil {
		key += "|template_vars=" + stringMapCacheKey(c.Config.EffectiveTemplateVars())
	}
	key += normalizedHeaderKey("request_headers", headers)
	h := sha256.Sum256([]byte(key))
	return hex.EncodeToString(h[:8])
}

// stringMapCacheKey length-prefixes each name and value so that distinct
// maps can never encode to the same string (e.g. {a:b, c:d} vs {a:"bc=d"}).
func stringMapCacheKey(vars map[string]string) string {
	names := make([]string, 0, len(vars))
	for name := range vars {
		names = append(names, name)
	}
	sort.Strings(names)
	var canonical strings.Builder
	for _, name := range names {
		value := vars[name]
		canonical.WriteString(strconv.Itoa(len(name)))
		canonical.WriteByte(':')
		canonical.WriteString(name)
		canonical.WriteString(strconv.Itoa(len(value)))
		canonical.WriteByte(':')
		canonical.WriteString(value)
	}
	hash := sha256.Sum256([]byte(canonical.String()))
	return hex.EncodeToString(hash[:])
}

func normalizedHeaderKey(prefix string, headers map[string]string) string {
	if len(headers) == 0 {
		return ""
	}
	byName := map[string][]string{}
	for name, value := range headers {
		name = strings.ToLower(strings.TrimSpace(name))
		if name == "" {
			continue
		}
		byName[name] = append(byName[name], value)
	}
	names := make([]string, 0, len(byName))
	for name := range byName {
		names = append(names, name)
	}
	sort.Strings(names)
	var key strings.Builder
	for _, name := range names {
		values := byName[name]
		sort.Strings(values)
		for _, value := range values {
			valueHash := sha256.Sum256([]byte(value))
			key.WriteString("|")
			key.WriteString(prefix)
			key.WriteString(":")
			key.WriteString(name)
			key.WriteString("=")
			key.WriteString(hex.EncodeToString(valueHash[:8]))
		}
	}
	return key.String()
}

func (c *Client) readCache(path string, params map[string]string, headers map[string]string) (json.RawMessage, bool) {
	cacheFile := filepath.Join(c.cacheDir, c.cacheKey(path, params, headers)+".json")
	info, err := os.Stat(cacheFile)
	if err != nil {
		return nil, false
	}
	if time.Since(info.ModTime()) > cacheTTL {
		// Remove expired entries so the TTL governs on-disk retention rather
		// than merely replay eligibility. A cached body may contain unmasked
		// PII; without this it lingers until a later mutation wholesale-
		// invalidates the cache directory (or forever, in read-only sessions).
		_ = os.Remove(cacheFile)
		return nil, false
	}
	data, err := os.ReadFile(cacheFile) //nolint:gosec // path is sha256-derived inside the owned cache dir
	if err != nil {
		return nil, false
	}
	return json.RawMessage(data), true
}

// writeCache persists a response body for the read-through GET cache.
// Owner-only permissions: cached bodies routinely contain customer PII
// and payment data.
func (c *Client) writeCache(path string, params map[string]string, headers map[string]string, data json.RawMessage) {
	_ = os.MkdirAll(c.cacheDir, 0o700)
	cacheFile := filepath.Join(c.cacheDir, c.cacheKey(path, params, headers)+".json")
	_ = os.WriteFile(cacheFile, []byte(data), 0o600)
}

// invalidateCache wholesale-removes the cache directory so the next read
// after a mutation cannot return a stale snapshot. Selective per-resource
// invalidation rejected: cache keys are opaque sha256 hashes.
func (c *Client) invalidateCache() {
	c.retireLegacyCache()
	if c.cacheDir == "" {
		return
	}
	_ = os.RemoveAll(c.cacheDir)
}

func (c *Client) retireLegacyCache() {
	if c.DryRun || c.legacyCacheDir == "" || c.cacheDir != c.defaultCacheDir {
		return
	}
	c.legacyCacheOnce.Do(func() {
		entries, err := os.ReadDir(c.legacyCacheDir)
		if err != nil {
			return
		}
		for _, entry := range entries {
			if entry.Name() == httpCacheVersion && entry.IsDir() {
				continue
			}
			_ = os.RemoveAll(filepath.Join(c.legacyCacheDir, entry.Name()))
		}
	})
}

func (c *Client) Post(path string, body any) (json.RawMessage, int, error) {
	return c.do("POST", path, nil, body, nil)
}

func (c *Client) PostWithParams(path string, params map[string]string, body any) (json.RawMessage, int, error) {
	return c.do("POST", path, params, body, nil)
}

func (c *Client) PostWithHeaders(path string, body any, headers map[string]string) (json.RawMessage, int, error) {
	return c.do("POST", path, nil, body, headers)
}

func (c *Client) PostWithParamsAndHeaders(path string, params map[string]string, body any, headers map[string]string) (json.RawMessage, int, error) {
	return c.do("POST", path, params, body, headers)
}

// PostQueryWithParams is a POST that does not mutate remote state — used
// by read-only operations that ride a mutating verb on the wire (GraphQL
// queries, JSON-RPC reads, POST-based search endpoints). The verify-mode
// short-circuit does not fire for these calls; the request reaches the
// real transport even under STRADDLE_VERIFY=1 without
// STRADDLE_VERIFY_LIVE_HTTP=1.
func (c *Client) PostQueryWithParams(path string, params map[string]string, body any) (json.RawMessage, int, error) {
	return c.doRead("POST", path, params, body, nil)
}

// PostQueryWithParamsAndHeaders is the headers-aware counterpart to
// PostQueryWithParams. See PostQueryWithParams for the verify-mode rationale.
func (c *Client) PostQueryWithParamsAndHeaders(path string, params map[string]string, body any, headers map[string]string) (json.RawMessage, int, error) {
	return c.doRead("POST", path, params, body, headers)
}

func (c *Client) Delete(path string) (json.RawMessage, int, error) {
	return c.do("DELETE", path, nil, nil, nil)
}

func (c *Client) DeleteWithParams(path string, params map[string]string) (json.RawMessage, int, error) {
	return c.do("DELETE", path, params, nil, nil)
}

func (c *Client) DeleteWithHeaders(path string, headers map[string]string) (json.RawMessage, int, error) {
	return c.do("DELETE", path, nil, nil, headers)
}

func (c *Client) DeleteWithParamsAndHeaders(path string, params map[string]string, headers map[string]string) (json.RawMessage, int, error) {
	return c.do("DELETE", path, params, nil, headers)
}

func (c *Client) Put(path string, body any) (json.RawMessage, int, error) {
	return c.do("PUT", path, nil, body, nil)
}

func (c *Client) PutWithParams(path string, params map[string]string, body any) (json.RawMessage, int, error) {
	return c.do("PUT", path, params, body, nil)
}

func (c *Client) PutWithHeaders(path string, body any, headers map[string]string) (json.RawMessage, int, error) {
	return c.do("PUT", path, nil, body, headers)
}

func (c *Client) PutWithParamsAndHeaders(path string, params map[string]string, body any, headers map[string]string) (json.RawMessage, int, error) {
	return c.do("PUT", path, params, body, headers)
}

func (c *Client) Patch(path string, body any) (json.RawMessage, int, error) {
	return c.do("PATCH", path, nil, body, nil)
}

func (c *Client) PatchWithParams(path string, params map[string]string, body any) (json.RawMessage, int, error) {
	return c.do("PATCH", path, params, body, nil)
}

func (c *Client) PatchWithHeaders(path string, body any, headers map[string]string) (json.RawMessage, int, error) {
	return c.do("PATCH", path, nil, body, headers)
}

func (c *Client) PatchWithParamsAndHeaders(path string, params map[string]string, body any, headers map[string]string) (json.RawMessage, int, error) {
	return c.do("PATCH", path, params, body, headers)
}

// isMutatingVerb reports whether the HTTP method writes server state.
// Used by do()'s verify-mode short-circuit to gate dial-out: under
// STRADDLE_VERIFY=1 (without STRADDLE_VERIFY_LIVE_HTTP=1 opt-in),
// commands must not actually issue mutating requests, even if a
// handler-level dry-run check was missed.
func isMutatingVerb(method string) bool {
	switch method {
	case "DELETE", "POST", "PUT", "PATCH":
		return true
	}
	return false
}

// idempotencyKeyHeader names the header Straddle uses to replay a write
// instead of performing it again. Every mutating operation in spec.yaml
// accepts it, and the API requires a value of 10 to 40 characters.
const idempotencyKeyHeader = "Idempotency-Key"

// withIdempotencyKey returns a copy of headerOverrides with one canonical
// Idempotency-Key. It rejects conflicting non-empty values from config.toml
// [headers] and per-request overrides.
func (c *Client) withIdempotencyKey(headerOverrides map[string]string) (map[string]string, error) {
	key, err := c.idempotencyKey(headerOverrides)
	if err != nil {
		return nil, err
	}

	withKey := make(map[string]string, len(headerOverrides)+1)
	for name, value := range headerOverrides {
		if !strings.EqualFold(name, idempotencyKeyHeader) {
			withKey[name] = value
		}
	}
	withKey[idempotencyKeyHeader] = key
	return withKey, nil
}

func (c *Client) idempotencyKey(headerOverrides map[string]string) (string, error) {
	var key string
	collect := func(headers map[string]string) error {
		for name, value := range headers {
			if !strings.EqualFold(name, idempotencyKeyHeader) || value == "" {
				continue
			}
			if key == "" {
				key = value
				continue
			}
			if value != key {
				return fmt.Errorf("conflicting %s values", idempotencyKeyHeader)
			}
		}
		return nil
	}

	if c.Config != nil {
		if err := collect(c.Config.Headers); err != nil {
			return "", err
		}
	}
	if err := collect(headerOverrides); err != nil {
		return "", err
	}
	if key == "" {
		key = rand.Text()
	}
	return key, nil
}

// verifyShortCircuitEnvelope returns the synthetic JSON body that
// stands in for a real mutating response when do() short-circuits in
// verify mode. The __straddle_verify_synthetic__ sentinel is namespace-
// reserved so downstream consumers (validate-narrative, agent
// inspections) can key on one obvious field instead of trying to
// disambiguate common literals like status:"noop".
// method and path are echoed back as diagnostic prose for human/agent
// inspection.
func verifyShortCircuitEnvelope(method, path string) json.RawMessage {
	body, _ := json.Marshal(map[string]any{
		"__straddle_verify_synthetic__": true,
		"status":                        "noop",
		"reason":                        "verify_short_circuit",
		"method":                        method,
		"path":                          path,
	})
	return json.RawMessage(body)
}

// do executes an HTTP request. headerOverrides, when non-nil, override global
// RequiredHeaders for this specific request (used for per-endpoint API versioning).
func (c *Client) do(method, path string, params map[string]string, body any, headerOverrides map[string]string) (json.RawMessage, int, error) {
	return c.doInternal(method, path, params, body, headerOverrides, false)
}

// doRead is do() minus the verify-mode mutating-verb gate. Used by the
// PostQuery* family for read-only operations that ride a mutating verb on
// the wire (GraphQL queries, JSON-RPC reads, POST-based search endpoints).
// The wire verb is still POST/PUT/PATCH so the server sees a real request,
// but the verify-mode short-circuit does not fire because the operation
// does not mutate remote state.
func (c *Client) doRead(method, path string, params map[string]string, body any, headerOverrides map[string]string) (json.RawMessage, int, error) {
	return c.doInternal(method, path, params, body, headerOverrides, true)
}

func (c *Client) doInternal(method, path string, params map[string]string, body any, headerOverrides map[string]string, readOnlyIntent bool) (json.RawMessage, int, error) {
	return c.doInternalWithValues(method, path, params, nil, body, headerOverrides, readOnlyIntent)
}

func (c *Client) doInternalWithValues(method, path string, params map[string]string, query url.Values, body any, headerOverrides map[string]string, readOnlyIntent bool) (json.RawMessage, int, error) {
	// Verify-mode transport-layer gate. When the verifier (or any consumer
	// that sets STRADDLE_VERIFY=1) drives a mutating verb without the
	// STRADDLE_VERIFY_LIVE_HTTP=1 opt-in, return a synthetic envelope
	// without dialing, minting auth, or touching the cache. The verify
	// pipeline itself sets both env vars in mock mode so its httptest server
	// still sees real requests; every other consumer gets a safe no-op.
	//
	// readOnlyIntent suppresses the gate for read-only operations that
	// happen to ride a mutating verb on the wire (GraphQL queries, JSON-RPC
	// reads, POST-based search endpoints). The handler-level annotation
	// `mcp:read-only: true` drives the codegen choice of doRead() vs do().
	//
	// Placement note: this fires BEFORE URL building, auth header
	// minting, and the success-branch invalidateCache() call below — so
	// no cache invalidation runs (no remote state changed) and no
	// client_credentials mint happens unnecessarily.
	if !readOnlyIntent && isMutatingVerb(method) && cliutil.IsVerifyEnv() && !cliutil.IsVerifyLiveHTTPEnv() {
		return verifyShortCircuitEnvelope(method, path), http.StatusOK, nil
	}
	// EndpointTemplateVars are declared in the spec — resolve {placeholder}
	// markers in BaseURL (and, for non-proxy clients, the request path)
	// against env-backed Config.TemplateVars. Done once at the top of every
	// request so a missing env var surfaces an actionable error instead of
	// quietly sending a literal "{shop}" to the API.
	var endpointVars map[string]string
	if c.Config != nil {
		endpointVars = c.Config.EffectiveTemplateVars()
	}
	targetURL, urlErr := buildURL(c.BaseURL, path, endpointVars)
	if urlErr != nil {
		return nil, 0, urlErr
	}

	form, isForm := body.(MultipartForm)
	var bodyBytes []byte
	if body != nil && !isForm {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, 0, fmt.Errorf("marshaling body: %w", err)
		}
		bodyBytes = b
	}

	// Resolve auth material before the dry-run branch so --dry-run can preview
	// exactly what would be sent. Uses only cached credentials; a token that
	// requires a network refresh will be re-fetched on the live request path,
	// not during dry-run.
	authHeader, err := c.authHeader()
	if err != nil {
		return nil, 0, err
	}

	// Build the request for dry-run display or actual execution
	if c.DryRun {
		var formPreview *MultipartForm
		if isForm {
			formPreview = &form
		}
		if encodedQuery := query.Encode(); encodedQuery != "" {
			targetURL += "?" + encodedQuery
			return c.dryRun(method, targetURL, path, nil, bodyBytes, formPreview, headerOverrides, authHeader)
		}
		return c.dryRun(method, targetURL, path, params, bodyBytes, formPreview, headerOverrides, authHeader)
	}

	// Every attempt below may reach the API even when it reports a network
	// error or a 5xx, so a repeated write could create a second charge.
	// A live write therefore carries one Idempotency-Key, reused by every
	// attempt: Straddle replays the first result for a repeated key instead
	// of performing the write again. Reads, and reads that ride a mutating
	// verb, retry without one. The key is added after the dry-run branch,
	// like the other transport defaults, so dry-run output stays stable.
	write := !readOnlyIntent && isMutatingVerb(method)
	if write {
		if c.ConfirmWrite != nil {
			if err := c.ConfirmWrite(method, targetURL); err != nil {
				return nil, 0, err
			}
		}
		var idempotencyErr error
		headerOverrides, idempotencyErr = c.withIdempotencyKey(headerOverrides)
		if idempotencyErr != nil {
			return nil, 0, idempotencyErr
		}
	}

	// A mutating attempt that reaches the wire may have committed
	// server-side even when the client observes an error: a 5xx or 429
	// after retries are exhausted, a transport error after the handler
	// received the body, or a truncated response that fails io.ReadAll.
	// The success-branch invalidateCache() below only covers the
	// unambiguous success path, so without this deferred invalidation a
	// follow-up GET within the 5-minute TTL would silently serve the
	// pre-mutation snapshot after an ambiguous server-side commit.
	// wireAttempted is set immediately before Do and gates the deferred
	// invalidation: pre-wire failures (URL build, auth mint, ConfirmWrite
	// rejection, request creation, form open) never attempted a wire
	// request and must not evict a warm cache for a request that never
	// reached the server. The Idempotency-Key comment above applies
	// verbatim here — the client cannot distinguish "the server never saw
	// it" from "the server committed but the response was lost."
	var wireAttempted bool
	if write {
		defer func() {
			if wireAttempted {
				c.invalidateCache()
			}
		}()
	}

	const maxRetries = 3
	var lastErr error

	formBoundary := ""
	if isForm {
		formBoundary = newBoundary()
	}

	for attempt := 0; attempt <= maxRetries; attempt++ {
		// Proactive rate limiting — wait before sending
		c.limiter.Wait()
		var bodyReader io.Reader
		var contentLength int64
		contentType := ""
		if bodyBytes != nil {
			bodyReader = strings.NewReader(string(bodyBytes))
			contentType = "application/json"
		}
		if isForm {
			formReader, length, formType, err := form.openWithBoundary(formBoundary)
			if err != nil {
				return nil, 0, fmt.Errorf("opening upload: %w", err)
			}
			bodyReader, contentLength, contentType = formReader, length, formType
		}

		req, err := http.NewRequest(method, targetURL, bodyReader)
		if err != nil {
			if closer, ok := bodyReader.(io.Closer); ok {
				_ = closer.Close()
			}
			return nil, 0, fmt.Errorf("creating request: %w", err)
		}
		if isForm {
			req.ContentLength = contentLength
			expectedLength := contentLength
			// http.NewRequest only sets GetBody for in-memory readers. Provide
			// a fresh streaming reopen with the same boundary so 307/308 hops
			// replay the upload instead of returning the 3xx unfollowed.
			req.GetBody = func() (io.ReadCloser, error) {
				r, length, _, err := form.openWithBoundary(formBoundary)
				if err != nil {
					return nil, err
				}
				if length != expectedLength {
					_ = r.Close()
					return nil, NonRetryable(fmt.Errorf("reopening upload: size changed from %d to %d bytes", expectedLength, length))
				}
				return r, nil
			}
		}
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}

		if query != nil {
			req.URL.RawQuery = query.Encode()
		} else if params != nil {
			q := req.URL.Query()
			for k, v := range params {
				if v != "" {
					q.Set(k, v)
				}
			}
			req.URL.RawQuery = q.Encode()
		}

		if authHeader != "" {
			req.Header.Set("Authorization", authHeader)
		}
		if c.Config != nil {
			for k, v := range c.Config.Headers {
				if write && strings.EqualFold(k, idempotencyKeyHeader) {
					continue
				}
				req.Header.Set(k, v)
			}
		}
		// Per-endpoint header overrides (e.g., different API version per resource)
		for k, v := range headerOverrides {
			req.Header.Set(k, v)
		}
		binaryResponse := strings.EqualFold(req.Header.Get(BinaryResponseHeader), "true")
		if binaryResponse {
			req.Header.Del(BinaryResponseHeader)
		}
		if req.Header.Get("User-Agent") == "" {
			req.Header.Set("User-Agent", UserAgent(c.Version, ""))
		}
		// Go's net/http omits Accept by default; browsers, curl, and other
		// stdlibs always send it. Fingerprint-checking WAFs (Imperva, Akamai,
		// Cloudflare bot-mode, DataDome) flag the absence as a bot signal
		// and answer with empty-body 5xx, 403, or a challenge redirect
		// depending on vendor and rule tier. The value is application/json
		// rather than */* because strict-JSON APIs (Zendesk, Atlassian REST,
		// Salesforce) return 415 on anything that isn't literally
		// application/json; specs that need a different content type
		// (vendor mediatypes, XML, HTML) declare it via RequiredHeaders or
		// per-endpoint headerOverrides, both of which run before this
		// if-empty default.
		if req.Header.Get("Accept") == "" {
			if binaryResponse {
				req.Header.Set("Accept", "*/*")
			} else {
				req.Header.Set("Accept", "application/json")
			}
		}

		wireAttempted = true
		resp, err := c.HTTPClient.Do(req)
		if err != nil {
			var nonRetryable *nonRetryableError
			if errors.As(err, &nonRetryable) {
				return nil, 0, nonRetryable.Unwrap()
			}
			lastErr = fmt.Errorf("%s %s: %w", method, path, err)
			continue
		}

		respBody, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			return nil, 0, fmt.Errorf("reading response: %w", err)
		}

		// Only 2xx indicates completion; unfollowed 3xx responses must fail.
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			c.limiter.OnSuccess()
			if method != http.MethodGet && !c.DryRun {
				c.invalidateCache()
			}
			// Non-textual bodies (PDF, zip, image, octet-stream) must not be
			// run through the JSON sanitizer or returned as raw json.RawMessage
			// — return a self-describing base64 envelope instead. Textual and
			// JSON responses fall through to the unchanged path.
			if isBinaryResponseContentType(resp.Header.Get("Content-Type")) {
				env, encErr := wrapBinaryResponse(resp.Header.Get("Content-Type"), respBody)
				if encErr != nil {
					return nil, 0, encErr
				}
				return env, resp.StatusCode, nil
			}
			return json.RawMessage(sanitizeJSONResponse(respBody)), resp.StatusCode, nil
		}

		if !binaryResponse {
			respBody = sanitizeJSONResponse(respBody)
		}

		apiErr := &APIError{
			Method:     method,
			Path:       path,
			StatusCode: resp.StatusCode,
			Body:       truncateBody(respBody),
		}

		// Rate limited - adjust adaptive limiter and retry
		if resp.StatusCode == 429 {
			c.limiter.OnRateLimit()
			if attempt >= maxRetries {
				return nil, resp.StatusCode, apiErr
			}
			wait := cliutil.RetryAfter(resp)
			fmt.Fprintf(os.Stderr, "rate limited, waiting %s (attempt %d/%d, rate adjusted to %.1f req/s)\n", wait, attempt+1, maxRetries, c.limiter.Rate())
			time.Sleep(wait)
			lastErr = apiErr
			continue
		}

		// Server error - retry with backoff
		if resp.StatusCode >= 500 && attempt < maxRetries {
			wait := time.Duration(math.Pow(2, float64(attempt))) * time.Second
			fmt.Fprintf(os.Stderr, "server error %d, retrying in %s (attempt %d/%d)\n", resp.StatusCode, wait, attempt+1, maxRetries)
			time.Sleep(wait)
			lastErr = apiErr
			continue
		}

		// Client error or retries exhausted - return the error
		return nil, resp.StatusCode, apiErr
	}

	return nil, 0, lastErr
}

// dryRun prints the outgoing request's method, URL, query, body and the
// headers the caller controls (Authorization, config headers, per-command
// overrides), using the auth material already resolved in `do()`. It omits the
// transport defaults the live path adds (Content-Type, User-Agent, Accept).
// Never triggers a network call — the caller is responsible for passing cached
// auth material only.
func (c *Client) dryRun(method, targetURL, path string, params map[string]string, body []byte, form *MultipartForm, headerOverrides map[string]string, authHeader string) (json.RawMessage, int, error) {
	fmt.Fprintf(os.Stderr, "%s %s\n", method, targetURL)
	queryPrinted := false
	if params != nil {
		keys := make([]string, 0, len(params))
		for k := range params {
			if params[k] != "" {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		for _, k := range keys {
			sep := "?"
			if queryPrinted {
				sep = "&"
			}
			fmt.Fprintf(os.Stderr, "  %s%s=%s\n", sep, k, params[k])
			queryPrinted = true
		}
	}
	_ = queryPrinted
	if body != nil {
		var pretty json.RawMessage
		if json.Unmarshal(body, &pretty) == nil {
			enc := json.NewEncoder(os.Stderr)
			enc.SetIndent("  ", "  ")
			fmt.Fprintf(os.Stderr, "  Body:\n")
			_ = enc.Encode(pretty)
		}
	}
	if form != nil {
		form.describe(os.Stderr)
	}
	sent := http.Header{}
	if authHeader != "" {
		sent.Set("Authorization", authHeader)
	}
	if c.Config != nil {
		for k, v := range c.Config.Headers {
			sent.Set(k, v)
		}
	}
	for k, v := range headerOverrides {
		sent.Set(k, v)
	}
	sent.Del(BinaryResponseHeader)
	names := make([]string, 0, len(sent))
	for k := range sent {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		v := sent.Get(k)
		if !dryRunShowsValue[k] {
			v = maskToken(v)
		}
		fmt.Fprintf(os.Stderr, "  %s: %s\n", k, v)
	}
	fmt.Fprintf(os.Stderr, "\n(dry run - no request sent)\n")
	return json.RawMessage(`{"dry_run": true}`), 0, nil
}

// dryRunShowsValue lists headers whose values a dry run prints in full. They
// scope or trace a request and carry no credential. Any other header, including
// custom [headers] from config.toml, is masked like Authorization.
var dryRunShowsValue = map[string]bool{
	"Straddle-Account-Id": true,
	"Idempotency-Key":     true,
	"Correlation-Id":      true,
	"Request-Id":          true,
}

func (c *Client) ConfiguredTimeout() time.Duration {
	if c.HTTPClient != nil && c.HTTPClient.Timeout > 0 {
		return c.HTTPClient.Timeout
	}
	return 30 * time.Second
}

func (c *Client) authHeader() (string, error) {
	if c.Config == nil {
		return "", nil
	}
	header, _ := c.Config.ResolveAuth()
	return header, nil
}

// binaryResponseEnvelope wraps a non-textual success body so it survives the
// json.RawMessage contract every consumer (CLI output, --json)
// depends on. Without it, raw bytes (PDF, zip, image) are corrupted by
// sanitizeJSONResponse and emitted as invalid JSON. The _straddle_binary
// discriminator lets callers and agents detect and base64-decode the payload.
type binaryResponseEnvelope struct {
	StraddleBinary bool   `json:"_straddle_binary"`
	ContentType    string `json:"content_type"`
	Encoding       string `json:"encoding"`
	Bytes          int    `json:"bytes"`
	Data           string `json:"data"`
}

// isBinaryResponseContentType reports whether a successful response with this
// Content-Type must be base64-wrapped instead of treated as text/JSON. It is
// deliberately narrow: JSON, */*, XML, and every text/* type (including
// text/html, so response_format:html CLIs are untouched) pass through
// unchanged. Only genuinely binary payloads are wrapped.
func isBinaryResponseContentType(ct string) bool {
	mt := strings.ToLower(strings.TrimSpace(ct))
	if i := strings.IndexByte(mt, ';'); i >= 0 {
		mt = strings.TrimSpace(mt[:i])
	}
	if mt == "" {
		return false
	}
	switch {
	case mt == "application/json", mt == "text/json", mt == "*/*":
		return false
	case strings.HasPrefix(mt, "text/"):
		return false
	case strings.HasSuffix(mt, "+json"), strings.HasSuffix(mt, "+xml"):
		return false
	case mt == "application/xml", mt == "application/xhtml+xml":
		return false
	case mt == "application/javascript", mt == "application/ecmascript",
		mt == "application/x-www-form-urlencoded", mt == "application/graphql":
		return false
	}
	return true
}

// wrapBinaryResponse marshals body into a self-describing base64 envelope.
func wrapBinaryResponse(ct string, body []byte) (json.RawMessage, error) {
	out, err := json.Marshal(binaryResponseEnvelope{
		StraddleBinary: true,
		ContentType:    ct,
		Encoding:       "base64",
		Bytes:          len(body),
		Data:           base64.StdEncoding.EncodeToString(body),
	})
	if err != nil {
		return nil, fmt.Errorf("encoding binary response: %w", err)
	}
	return json.RawMessage(out), nil
}

// sanitizeJSONResponse strips known JSONP/XSSI prefixes and UTF-8 BOM from
// response bodies so that downstream JSON parsing succeeds. For clean JSON
// responses these checks are no-ops.
func sanitizeJSONResponse(body []byte) []byte {
	// UTF-8 BOM
	body = bytes.TrimPrefix(body, []byte("\xEF\xBB\xBF"))

	// JSONP/XSSI prefixes, ordered longest-first where prefixes overlap
	prefixes := [][]byte{
		[]byte(")]}'\n"),
		[]byte(")]}'"),
		[]byte("{}&&"),
		[]byte("for(;;);"),
		[]byte("while(1);"),
	}
	for _, p := range prefixes {
		if bytes.HasPrefix(body, p) {
			body = bytes.TrimPrefix(body, p)
			body = bytes.TrimLeft(body, " \t\r\n")
			break
		}
	}
	return body
}

// maskToken redacts all but the last 4 characters of a token for safe display.
func maskToken(token string) string {
	if token == "" {
		return ""
	}
	if len(token) <= 4 {
		return "****"
	}
	return "****" + token[len(token)-4:]
}

func truncateBody(b []byte) string {
	const maxBytes = 4096
	redacted := cliutil.RedactCredentials(string(b))
	truncated, ok := cliutil.TruncateUTF8(redacted, maxBytes)
	if !ok {
		return truncated
	}
	return truncated + "..."
}
