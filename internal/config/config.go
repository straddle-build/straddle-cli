// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/pelletier/go-toml/v2"
)

// defaultBaseURL is the Straddle API base URL. STRADDLE_ENVIRONMENT or
// template_vars.environment selects its host.
const defaultBaseURL = "https://{environment}.straddle.com"

type Config struct {
	BaseURL        string            `toml:"base_url"`
	AuthHeaderVal  string            `toml:"auth_header"`
	Headers        map[string]string `toml:"headers,omitempty"`
	AuthSource     string            `toml:"-"`
	AccessToken    string            `toml:"access_token"`
	RefreshToken   string            `toml:"refresh_token"`
	TokenExpiry    time.Time         `toml:"token_expiry"`
	ClientID       string            `toml:"client_id"`
	ClientSecret   string            `toml:"client_secret"`
	Path           string            `toml:"-"`
	StraddleApiKey string            `toml:"api_key"`
	// Keep the environment override separate from legacy file credentials so
	// saving a token cannot persist a runtime-only key.
	envAPIKey string
	// envBaseURL holds the STRADDLE_BASE_URL environment override. Kept
	// separate from the TOML-serialized BaseURL field so SaveTokens/ClearTokens
	// never persist a runtime-only override (e.g. a verify-mode mock URL) to
	// config.toml — same invariant as envAPIKey/envPolling*.
	envBaseURL string
	// envEnvironment holds the STRADDLE_ENVIRONMENT environment override. Kept
	// separate from the TOML-serialized TemplateVars["environment"] so
	// SaveTokens/ClearTokens never persist a runtime-only override to
	// config.toml — same invariant as envAPIKey/envBaseURL/envPolling*.
	envEnvironment string
	// PollingURL and PollingToken locate and authenticate the notification
	// polling endpoint shown in the Straddle dashboard (`events tail`). The
	// token authenticates only that endpoint, never the Straddle API.
	PollingURL   string `toml:"polling_url,omitempty"`
	PollingToken string `toml:"polling_token,omitempty"`
	// Environment overrides stay separate so a save never persists them.
	envPollingURL   string
	envPollingToken string
	// TemplateVars holds the runtime values for {placeholder} markers in
	// BaseURL and the request path (e.g. Shopify's {shop}/{version}). Populated
	// at Load() time from env vars; consumed by the client's buildURL helper.
	// Stored as a serializable map so non-default values survive a config save.
	TemplateVars map[string]string `toml:"template_vars,omitempty"`
}

// Windows can report a missing path when an ancestor is a regular file.
func checkConfigParent(path string) error {
	for {
		dir := filepath.Dir(path)
		info, err := os.Stat(dir) //nolint:gosec // inspect the parent of the user-selected local config
		if err == nil {
			if !info.IsDir() {
				return fmt.Errorf("%s is not a directory", dir)
			}
			return nil
		}
		if !errors.Is(err, os.ErrNotExist) || dir == path {
			return err
		}
		path = dir
	}
}

func Load(configPath string) (*Config, error) {
	cfg := &Config{
		BaseURL: defaultBaseURL,
	}

	// Resolve config path
	path := configPath
	if path == "" {
		path = os.Getenv("STRADDLE_CONFIG")
	}
	if path == "" {
		home, _ := os.UserHomeDir()
		path = filepath.Join(home, ".config", "straddle", "config.toml")
	}
	cfg.Path = path

	// Load config file; tolerate only an absent file so a fresh install
	// bootstraps with defaults without hiding real read failures.
	data, err := os.ReadFile(path) //nolint:gosec // user-supplied local config path is the feature
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			err = checkConfigParent(path)
		}
		if err != nil {
			return nil, fmt.Errorf("reading config %s: %w", path, err)
		}
	} else {
		if err := toml.Unmarshal(data, cfg); err != nil {
			return nil, fmt.Errorf("parsing config %s: %w", path, err)
		}
	}

	// Env var overrides
	if v := os.Getenv("STRADDLE_API_KEY"); v != "" {
		cfg.envAPIKey = v
	}
	cfg.envPollingURL = strings.TrimSpace(os.Getenv("STRADDLE_POLLING_URL"))
	cfg.envPollingToken = strings.TrimSpace(os.Getenv("STRADDLE_POLLING_TOKEN"))

	// Stamp AuthSource from the credential AuthHeader will send. Readers that
	// run before the first request (the response cache key) must see the same
	// label auth status and doctor report after it.
	_, cfg.AuthSource = cfg.ResolveAuth()

	// Base URL override (used by Straddle verify mode to point at mock/test
	// servers). Stored in the unexported envBaseURL field so SaveTokens/
	// ClearTokens never persist the runtime-only override to config.toml —
	// callers read it via EffectiveBaseURL().
	if v := os.Getenv("STRADDLE_BASE_URL"); v != "" {
		cfg.envBaseURL = v
	}

	// Refuse to send credentials over plaintext: the client attaches
	// Authorization to whatever base URL resolves to, so a non-https scheme
	// would leak the key on the wire. http stays allowed for loopback hosts
	// only — Straddle verify mode and tests point STRADDLE_BASE_URL at local
	// http mock servers.
	if err := RequireSecureURL("STRADDLE_BASE_URL", cfg.EffectiveBaseURL()); err != nil {
		return nil, err
	}

	// Endpoint template vars: resolve each {placeholder} in BaseURL or the
	// GraphQL path against the matching env var. Populated even when values
	// are empty so the client's buildURL helper can issue an actionable
	// "export FOO_BAR=..." error instead of silently sending a request to a
	// URL with literal "{shop}" in it. Under STRADDLE_VERIFY=1, an unset
	// template var falls through to "<name>_placeholder" so dry-run legs
	// reach Cobra instead of hitting buildURL's actionable error first.
	// Placeholders with a spec-declared default (server-URL variables) skip
	// the verify branch; the default is a real value that lets verify probe
	// a real-shaped URL.
	if cfg.TemplateVars == nil {
		cfg.TemplateVars = map[string]string{}
	}
	// STRADDLE_ENVIRONMENT overrides the file value only at runtime, matching
	// the env>config convention every other override in this file follows.
	// Keep the override out of TemplateVars so SaveTokens/ClearTokens never
	// overwrite a saved environment on disk. Default missing or blank file
	// values to "sandbox" so first-run behavior and empty entries both resolve
	// to a valid host.
	if v := strings.TrimSpace(os.Getenv("STRADDLE_ENVIRONMENT")); v != "" {
		cfg.envEnvironment = normalizeEndpointTemplateValue(v)
	}
	if strings.TrimSpace(cfg.TemplateVars["environment"]) == "" {
		cfg.TemplateVars["environment"] = "sandbox"
	}
	return cfg, nil
}

// RequireSecureURL enforces the https-only transport rule for a URL that
// receives a credential (the API base URL, the notification polling URL).
// http is tolerated solely for loopback hosts (localhost, 127.0.0.1, ::1)
// so local mock servers and Straddle verify mode keep working. An empty
// URL passes through: no request can be built from it, so there is no
// credential to leak, and doctor reports it as unconfigured. The scheme is
// checked by prefix because a templated BaseURL (e.g.
// "https://{environment}.straddle.com") does not survive url.Parse; the
// loopback allowance parses the URL, which is fine because loopback
// overrides are always concrete host:port values.
func RequireSecureURL(name, raw string) error {
	if raw == "" {
		return nil
	}
	lower := strings.ToLower(raw)
	if strings.HasPrefix(lower, "https://") {
		return nil
	}
	err := fmt.Errorf("%s must use https (got %q); http is allowed only for loopback hosts", name, raw)
	if !strings.HasPrefix(lower, "http://") {
		return err
	}
	u, parseErr := url.Parse(raw)
	if parseErr != nil {
		return err
	}
	switch u.Hostname() {
	case "localhost", "127.0.0.1", "::1":
		return nil
	}
	return err
}

// normalizeEndpointTemplateValue cleans up a server-URL template value the
// user has likely pasted from a browser address bar; drops the scheme prefix
// and trailing slash so a placeholder like {domain} resolves to a bare host
// whether the user typed `acme.example.com`, `https://acme.example.com`, or
// `https://acme.example.com/`. Applied only to placeholders carrying a
// spec-declared default (server-URL variables); path-positional placeholders
// like {tenant} pass through unchanged because their accepted shapes are
// API-specific.
func normalizeEndpointTemplateValue(v string) string {
	// Strip scheme prefix case-insensitively: users paste `HTTPS://` from
	// some browsers' address bars, and Go's TrimPrefix is exact-match.
	// Callers TrimSpace the env-var value before passing it in.
	if len(v) >= 8 && strings.EqualFold(v[:8], "https://") {
		v = v[8:]
	} else if len(v) >= 7 && strings.EqualFold(v[:7], "http://") {
		v = v[7:]
	}
	return strings.TrimRight(v, "/")
}

// ResolveAuth returns the Authorization header value requests send and the
// label describing where that credential came from, without mutating c. The
// file label is the literal "config" rather than "config:<path>": doctor
// reports the path separately as config_path, and embedding it in auth_source
// would leak the user's home directory through doctor's JSON envelope.
func (c *Config) ResolveAuth() (header, source string) {
	if c.AuthHeaderVal != "" {
		return c.AuthHeaderVal, "config"
	}
	// Env-var token wins over file-stored AccessToken (env > config convention).
	if c.envAPIKey != "" {
		return "Bearer " + c.envAPIKey, "env:STRADDLE_API_KEY"
	}
	if c.StraddleApiKey != "" {
		return "Bearer " + c.StraddleApiKey, "config"
	}
	if c.AccessToken != "" {
		return "Bearer " + c.AccessToken, "oauth2"
	}
	return "", ""
}

// AuthHeader returns the Authorization value requests send and updates
// AuthSource if it has not yet been stamped (for example, on a directly
// constructed &Config{}). Skipping redundant writes keeps concurrent callers
// on a Load()-initialized Config race-free.
func (c *Config) AuthHeader() string {
	header, source := c.ResolveAuth()
	if source != "" && c.AuthSource != source {
		c.AuthSource = source
	}
	return header
}

// Polling returns the notification polling endpoint URL and token.
// STRADDLE_POLLING_URL and STRADDLE_POLLING_TOKEN override polling_url and
// polling_token from the config file, field by field.
func (c *Config) Polling() (endpointURL, token string) {
	endpointURL, token = c.PollingURL, c.PollingToken
	if c.envPollingURL != "" {
		endpointURL = c.envPollingURL
	}
	if c.envPollingToken != "" {
		token = c.envPollingToken
	}
	return endpointURL, token
}

// EffectiveBaseURL returns the base URL requests target, preferring the
// STRADDLE_BASE_URL environment override over the config file's base_url.
// The override lives in an unexported field so SaveTokens/ClearTokens never
// persist a runtime-only value to disk — mirroring the envAPIKey/envPolling*
// invariant. Callers that build requests, derive the response cache key, or
// report the configured endpoint (doctor) must read through this accessor so
// the effective URL stays accurate without leaking into config.toml.
func (c *Config) EffectiveBaseURL() string {
	if c.envBaseURL != "" {
		return c.envBaseURL
	}
	return c.BaseURL
}

// EffectiveTemplateVars returns the template variables requests use,
// preferring the STRADDLE_ENVIRONMENT runtime override over the config file's
// template_vars["environment"] and falling back to "sandbox" when the
// configured environment is blank. The override lives in an unexported field
// so SaveTokens/ClearTokens never persist a runtime-only value to disk.
func (c *Config) EffectiveTemplateVars() map[string]string {
	envVal, hasEnv := c.TemplateVars["environment"]
	needsBlankFallback := hasEnv && strings.TrimSpace(envVal) == ""
	if c.envEnvironment == "" && !needsBlankFallback {
		return c.TemplateVars
	}
	out := make(map[string]string, len(c.TemplateVars)+1)
	for k, v := range c.TemplateVars {
		out[k] = v
	}
	if c.envEnvironment != "" {
		out["environment"] = c.envEnvironment
	} else {
		out["environment"] = "sandbox"
	}
	return out
}

// EnvironmentConflict describes a STRADDLE_BASE_URL override that sends
// requests to a different origin than the Straddle environment
// STRADDLE_ENVIRONMENT selects, so the environment variable has no effect.
type EnvironmentConflict struct {
	// Environment is the STRADDLE_ENVIRONMENT value.
	Environment string
	// EnvironmentOrigin is the origin STRADDLE_ENVIRONMENT selects.
	EnvironmentOrigin string
	// ResolvedOrigin is the origin requests target, taken from
	// STRADDLE_BASE_URL.
	ResolvedOrigin string
}

// EnvironmentConflict reports whether STRADDLE_BASE_URL and
// STRADDLE_ENVIRONMENT are both set and select different origins. A
// STRADDLE_BASE_URL containing {environment} takes its host from
// STRADDLE_ENVIRONMENT, so it never conflicts. Only the runtime overrides
// are compared: a base_url saved in config.toml is the user's chosen target.
func (c *Config) EnvironmentConflict() (EnvironmentConflict, bool) {
	if c.envBaseURL == "" || c.envEnvironment == "" || strings.Contains(c.envBaseURL, "{environment}") {
		return EnvironmentConflict{}, false
	}
	conflict := EnvironmentConflict{
		Environment:       c.envEnvironment,
		EnvironmentOrigin: urlOrigin(strings.ReplaceAll(defaultBaseURL, "{environment}", c.envEnvironment)),
		ResolvedOrigin:    urlOrigin(c.envBaseURL),
	}
	return conflict, conflict.EnvironmentOrigin != conflict.ResolvedOrigin
}

// urlOrigin returns the lowercase scheme://host[:port] of raw, or raw itself
// when it has no parsable host, so an unusable URL never matches an origin.
func urlOrigin(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return raw
	}
	return strings.ToLower(u.Scheme + "://" + u.Host)
}

// SetRuntimeTemplateVar applies a call-site template override (such as
// `sync --path-context`) that wins over both config.toml and
// STRADDLE_ENVIRONMENT for the current process.
func (c *Config) SetRuntimeTemplateVar(key, value string) {
	if c.TemplateVars == nil {
		c.TemplateVars = map[string]string{}
	}
	c.TemplateVars[key] = value
	if key == "environment" {
		c.envEnvironment = value
	}
}

func (c *Config) SaveTokens(clientID, clientSecret, accessToken, refreshToken string, expiry time.Time) error {
	// Explicit token replacement supersedes older file formats, while the
	// environment override continues to apply only to this loaded config.
	c.AuthHeaderVal = ""
	c.StraddleApiKey = ""
	c.ClientID = clientID
	c.ClientSecret = clientSecret
	c.AccessToken = accessToken
	c.RefreshToken = refreshToken
	c.TokenExpiry = expiry
	return c.save()
}

func (c *Config) ClearTokens() error {
	// AuthHeader() falls back to the env-var-derived fields when AuthHeaderVal
	// and AccessToken are empty, so dropping the working credential requires
	// zeroing every emitted credential field, not just the OAuth trio.
	// ClientID/ClientSecret persist to disk via SaveTokens for the oauth2
	// and oauth2-cc flows, so logout must wipe them too; otherwise
	// `auth login` can re-mint a new access token unattended.
	c.AuthHeaderVal = ""
	c.AccessToken = ""
	c.RefreshToken = ""
	c.TokenExpiry = time.Time{}
	c.ClientID = ""
	c.ClientSecret = ""
	c.StraddleApiKey = ""
	c.envAPIKey = ""
	c.PollingToken = ""
	c.envPollingToken = ""
	return c.save()
}

func (c *Config) save() error {
	dir := filepath.Dir(c.Path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("creating config dir: %w", err)
	}
	data, err := toml.Marshal(c) //nolint:gosec // persisting tokens to the 0600 config file is the auth set-token feature
	if err != nil {
		return fmt.Errorf("marshaling config: %w", err)
	}
	return writeConfigAtomically(c.Path, data)
}

func writeConfigAtomically(path string, data []byte) error {
	targetPath := path
	info, err := os.Lstat(path)
	if err == nil && info.Mode()&os.ModeSymlink != 0 {
		targetPath, err = filepath.EvalSymlinks(path)
		if err != nil {
			return fmt.Errorf("resolving config symlink: %w", err)
		}
	} else if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("inspecting config path: %w", err)
	}

	temp, err := os.CreateTemp(filepath.Dir(targetPath), "."+filepath.Base(targetPath)+".tmp-*")
	if err != nil {
		return fmt.Errorf("creating temporary config: %w", err)
	}
	tempPath := temp.Name()
	cleanup := func(cause error) error {
		if removeErr := os.Remove(tempPath); removeErr != nil && !os.IsNotExist(removeErr) {
			return fmt.Errorf("%w (removing temporary config: %w)", cause, removeErr)
		}
		return cause
	}

	if err := temp.Chmod(0o600); err != nil {
		_ = temp.Close()
		return cleanup(fmt.Errorf("restricting temporary config permissions: %w", err))
	}
	if _, err := temp.Write(data); err != nil {
		_ = temp.Close()
		return cleanup(fmt.Errorf("writing temporary config: %w", err))
	}
	if err := temp.Sync(); err != nil {
		_ = temp.Close()
		return cleanup(fmt.Errorf("syncing temporary config: %w", err))
	}
	if err := temp.Close(); err != nil {
		return cleanup(fmt.Errorf("closing temporary config: %w", err))
	}
	if err := os.Rename(tempPath, targetPath); err != nil {
		return cleanup(fmt.Errorf("replacing config: %w", err))
	}
	return nil
}
