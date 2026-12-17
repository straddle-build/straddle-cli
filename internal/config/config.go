// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/pelletier/go-toml/v2"
	"github.com/straddle-build/straddle-cli/internal/cliutil"
)

// defaultBaseURL is the Straddle API base URL. --env or STRADDLE_ENVIRONMENT
// selects its host; sandbox is always the default.
const defaultBaseURL = "https://{environment}.straddle.com"

// EnvironmentCredential holds the saved API key for one environment slot.
type EnvironmentCredential struct {
	APIKey string `toml:"api_key"`
}

type Config struct {
	BaseURL        string                           `toml:"base_url"`
	AuthHeaderVal  string                           `toml:"auth_header,omitempty"`
	Headers        map[string]string                `toml:"headers,omitempty"`
	AuthSource     string                           `toml:"-"`
	AccessToken    string                           `toml:"access_token,omitempty"`
	Path           string                           `toml:"-"`
	StraddleApiKey string                           `toml:"api_key,omitempty"`
	Environments   map[string]EnvironmentCredential `toml:"environments,omitempty"`
	// Runtime-only overrides stay unexported so save() never persists them.
	envAPIKey      string
	envBaseURL     string
	envEnvironment string
	runtimeEnv     string
	// PollingURL and PollingToken locate and authenticate the notification
	// polling endpoint shown in the Straddle dashboard (`events tail`). The
	// token authenticates only that endpoint, never the Straddle API.
	PollingURL      string `toml:"polling_url,omitempty"`
	PollingToken    string `toml:"polling_token,omitempty"`
	envPollingURL   string
	envPollingToken string
	// TemplateVars holds serialized {placeholder} values for BaseURL or paths.
	// Saved template_vars.environment does not select Production; sandbox is
	// always the default unless --env or STRADDLE_ENVIRONMENT is set.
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

// ResolvePath returns the credentials file selected by --config or STRADDLE_CONFIG.
func ResolvePath(configPath string) string {
	path := configPath
	if path == "" {
		path = os.Getenv("STRADDLE_CONFIG")
	}
	if path == "" {
		home, _ := os.UserHomeDir()
		path = filepath.Join(home, ".config", "straddle", "config.toml")
	}
	return path
}

func Load(configPath string) (*Config, error) {
	path := ResolvePath(configPath)
	cfg := &Config{BaseURL: defaultBaseURL, Path: path}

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
		for envKey := range cfg.Environments {
			if !ValidEnvironment(envKey) {
				return nil, fmt.Errorf("parsing config %s: unknown environment %q in [environments] (must be %s or %s)", path, envKey, EnvSandbox, EnvProduction)
			}
		}
	}

	if v := os.Getenv("STRADDLE_API_KEY"); v != "" {
		cfg.envAPIKey = v
	}
	cfg.envPollingURL = strings.TrimSpace(os.Getenv("STRADDLE_POLLING_URL"))
	cfg.envPollingToken = strings.TrimSpace(os.Getenv("STRADDLE_POLLING_TOKEN"))

	if v := os.Getenv("STRADDLE_BASE_URL"); v != "" {
		cfg.envBaseURL = v
	}
	if err := RequireSecureURL("STRADDLE_BASE_URL", cfg.EffectiveBaseURL()); err != nil {
		return nil, err
	}

	if cfg.TemplateVars == nil {
		cfg.TemplateVars = map[string]string{}
	}
	if v := strings.TrimSpace(os.Getenv("STRADDLE_ENVIRONMENT")); v != "" {
		env, err := ValidateEnvironment(v)
		if err != nil {
			return nil, err
		}
		cfg.envEnvironment = env
	}
	if strings.TrimSpace(cfg.TemplateVars["environment"]) == "" {
		cfg.TemplateVars["environment"] = EnvSandbox
	}

	// Stamp AuthSource after environment resolution so environment-scoped
	// slots and legacy fallback agree with what AuthHeader() will send.
	_, cfg.AuthSource = cfg.ResolveAuth()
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

// ResolveAuth returns the Authorization header value requests send and the
// label describing where that credential came from, without mutating c. The
// file label is the literal "config" rather than "config:<path>": doctor
// reports the path separately as config_path, and embedding it in auth_source
// would leak the user's home directory through doctor's JSON envelope.
func (c *Config) ResolveAuth() (header, source string) {
	if c.AuthHeaderVal != "" {
		return c.AuthHeaderVal, "config"
	}
	if c.envAPIKey != "" {
		return "Bearer " + c.envAPIKey, "env:STRADDLE_API_KEY"
	}
	env := c.Environment()
	if cred, ok := c.Environments[env]; ok && cred.APIKey != "" {
		return "Bearer " + cred.APIKey, "config"
	}
	if c.StraddleApiKey != "" && legacyKeyMatchesEnv(c.StraddleApiKey, env) {
		return "Bearer " + c.StraddleApiKey, "config"
	}
	if c.AccessToken != "" && legacyKeyMatchesEnv(c.AccessToken, env) {
		return "Bearer " + c.AccessToken, "oauth2"
	}
	return "", ""
}

func legacyKeyMatchesEnv(token, env string) bool {
	claim, ok := KeyEnvironment(token)
	if ok {
		return claim == env
	}
	return env == EnvSandbox
}

// Environment returns the active Straddle environment: --env runtime override,
// then STRADDLE_ENVIRONMENT, then "sandbox". Saved template_vars.environment
// never selects Production.
func (c *Config) Environment() string {
	if c.runtimeEnv != "" {
		return c.runtimeEnv
	}
	if c.envEnvironment != "" {
		return c.envEnvironment
	}
	return EnvSandbox
}

// SetRuntimeEnvironment applies an explicit --env override for this process
// without modifying the serialized TemplateVars map, and refreshes AuthSource.
func (c *Config) SetRuntimeEnvironment(raw string) error {
	env, err := ValidateEnvironment(raw)
	if err != nil {
		return err
	}
	c.runtimeEnv = env
	_, c.AuthSource = c.ResolveAuth()
	return nil
}

// ValidateActiveAuth checks that the credential ResolveAuth selects does not
// carry a JWT environment claim contradicting the active environment.
func (c *Config) ValidateActiveAuth() error {
	env := c.Environment()
	if c.AuthHeaderVal != "" {
		if tok := bearerTokenFromHeader(c.AuthHeaderVal); tok != "" {
			if err := ValidateKeyEnvironment(env, tok); err != nil {
				return fmt.Errorf("auth_header: %w", err)
			}
		}
		return nil
	}
	if c.envAPIKey != "" {
		if err := ValidateKeyEnvironment(env, c.envAPIKey); err != nil {
			return fmt.Errorf("STRADDLE_API_KEY: %w", err)
		}
		return nil
	}
	if cred, ok := c.Environments[env]; ok && cred.APIKey != "" {
		return ValidateKeyEnvironment(env, cred.APIKey)
	}
	return nil
}

// SavedKeyForEnvironment returns the saved API key for env from config.toml
// only (ignoring STRADDLE_API_KEY). Returns ("", nil) when no saved key exists
// for env, or ErrEnvironmentMismatch when a key claims the other environment.
// A legacy key must explicitly claim env before it can be exported.
func (c *Config) SavedKeyForEnvironment(env string) (string, error) {
	env, err := ValidateEnvironment(env)
	if err != nil {
		return "", err
	}
	if cred, ok := c.Environments[env]; ok && cred.APIKey != "" {
		if err := ValidateKeyEnvironment(env, cred.APIKey); err != nil {
			return "", err
		}
		return cred.APIKey, nil
	}
	var mismatch string
	for _, legacy := range c.legacyTokens() {
		if claim, ok := KeyEnvironment(legacy); ok {
			if claim == env {
				return legacy, nil
			}
			mismatch = legacy
		}
	}
	if mismatch != "" {
		return "", ValidateKeyEnvironment(env, mismatch)
	}
	return "", nil
}

// EnvironmentsConfigured returns the configured config.toml environment slots
// in deterministic order (sandbox, then production).
func (c *Config) EnvironmentsConfigured() []string {
	hasSandbox := c.Environments[EnvSandbox].APIKey != ""
	hasProd := c.Environments[EnvProduction].APIKey != ""
	for _, legacy := range c.legacyTokens() {
		if legacy == "" {
			continue
		}
		if legacyKeyMatchesEnv(legacy, EnvProduction) {
			hasProd = true
		} else {
			hasSandbox = true
		}
	}
	if c.AuthHeaderVal != "" && bearerTokenFromHeader(c.AuthHeaderVal) == "" {
		hasSandbox = true
	}
	out := make([]string, 0, 2)
	if hasSandbox {
		out = append(out, EnvSandbox)
	}
	if hasProd {
		out = append(out, EnvProduction)
	}
	return out
}

// Older files can contain credentials for both environments. Consider each
// field independently, in the order ResolveAuth uses for legacy credentials.
func (c *Config) legacyTokens() [3]string {
	return [3]string{bearerTokenFromHeader(c.AuthHeaderVal), c.StraddleApiKey, c.AccessToken}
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

// EffectiveTemplateVars returns the template variables requests use.
// "environment" always comes from Environment() (--env > STRADDLE_ENVIRONMENT >
// "sandbox"), never from a saved template_vars.environment value.
func (c *Config) EffectiveTemplateVars() map[string]string {
	out := make(map[string]string, len(c.TemplateVars)+1)
	for k, v := range c.TemplateVars {
		out[k] = v
	}
	out["environment"] = c.Environment()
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
	activeEnv := c.runtimeEnv
	if activeEnv == "" {
		activeEnv = c.envEnvironment
	}
	if c.envBaseURL == "" || activeEnv == "" || strings.Contains(c.envBaseURL, "{environment}") {
		return EnvironmentConflict{}, false
	}
	conflict := EnvironmentConflict{
		Environment:       activeEnv,
		EnvironmentOrigin: urlOrigin(strings.ReplaceAll(defaultBaseURL, "{environment}", activeEnv)),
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

// SetRuntimeTemplateVar applies a request path override. Environment selection
// belongs to SetRuntimeEnvironment, before credentials are validated.
func (c *Config) SetRuntimeTemplateVar(key, value string) {
	if c.TemplateVars == nil {
		c.TemplateVars = map[string]string{}
	}
	c.TemplateVars[key] = value
}

// SaveEnvironmentKey saves key into [environments.<env>] without touching the
// other environment slot. When clearing legacy single-slot fields, any legacy
// key belonging to the other environment is preserved into its slot if empty.
func (c *Config) SaveEnvironmentKey(env, key string) error {
	env, err := ValidateEnvironment(env)
	if err != nil {
		return err
	}
	if strings.TrimSpace(key) == "" {
		return errors.New("API key must not be empty")
	}
	if err := ValidateKeyEnvironment(env, key); err != nil {
		return err
	}
	if c.Environments == nil {
		c.Environments = map[string]EnvironmentCredential{}
	}
	for _, legacy := range c.legacyTokens() {
		if legacy == "" {
			continue
		}
		legacyEnv, ok := KeyEnvironment(legacy)
		if !ok {
			legacyEnv = EnvSandbox
		}
		if legacyEnv != env && c.Environments[legacyEnv].APIKey == "" {
			c.Environments[legacyEnv] = EnvironmentCredential{APIKey: legacy}
		}
	}
	c.Environments[env] = EnvironmentCredential{APIKey: key}
	c.AuthHeaderVal = ""
	c.StraddleApiKey = ""
	c.AccessToken = ""
	_, c.AuthSource = c.ResolveAuth()
	return c.save()
}

// ClearEnvironmentKey removes only the saved credential for env.
func (c *Config) ClearEnvironmentKey(env string) error {
	env, err := ValidateEnvironment(env)
	if err != nil {
		return err
	}
	delete(c.Environments, env)
	if len(c.Environments) == 0 {
		c.Environments = nil
	}
	if legacyKeyMatchesEnv(c.StraddleApiKey, env) {
		c.StraddleApiKey = ""
	}
	if legacyKeyMatchesEnv(c.AccessToken, env) {
		c.AccessToken = ""
	}
	if legacyKeyMatchesEnv(bearerTokenFromHeader(c.AuthHeaderVal), env) {
		c.AuthHeaderVal = ""
	}
	_, c.AuthSource = c.ResolveAuth()
	return c.save()
}

func (c *Config) ClearTokens() error {
	c.Environments = nil
	c.AuthHeaderVal = ""
	c.AccessToken = ""
	c.StraddleApiKey = ""
	c.envAPIKey = ""
	c.PollingToken = ""
	c.envPollingToken = ""
	_, c.AuthSource = c.ResolveAuth()
	return c.save()
}

func (c *Config) save() error {
	dir := filepath.Dir(c.Path)
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return fmt.Errorf("creating config dir: %w", err)
	}
	// Only a successful Mkdir gives us ownership of the directory. An
	// existing --config parent may be shared with other users.
	if err := os.Mkdir(dir, 0o700); err == nil {
		if err := cliutil.RestrictToOwner(dir, true); err != nil {
			return fmt.Errorf("restricting config dir permissions: %w", err)
		}
	} else if !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("creating config dir: %w", err)
	}
	data, err := toml.Marshal(c) //nolint:gosec // persisting tokens to the 0600 config file is the auth feature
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
	if err := cliutil.RestrictToOwner(tempPath, false); err != nil {
		_ = temp.Close()
		return cleanup(fmt.Errorf("restricting temporary config ACL: %w", err))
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
