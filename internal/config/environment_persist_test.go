// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/straddle-build/straddle-cli/internal/config"
)

// TestLoad_PreservesFileStoredEnvironment pins the core fix: when
// STRADDLE_ENVIRONMENT is unset, Load() must return the environment value
// loaded from [template_vars] in config.toml, not unconditionally rewrite it
// to "sandbox". Without this, a production-configured user is silently routed
// to the sandbox and the next save destroys the configured value on disk.
func TestLoad_PreservesFileStoredEnvironment(t *testing.T) {
	cases := []struct {
		name string
		file string
		want string
	}{
		{name: "production", file: "[template_vars]\nenvironment = 'production'\n", want: "production"},
		{name: "sandbox", file: "[template_vars]\nenvironment = 'sandbox'\n", want: "sandbox"},
		{name: "custom host", file: "[template_vars]\nenvironment = 'staging.straddle.example'\n", want: "staging.straddle.example"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("STRADDLE_ENVIRONMENT", "")
			t.Setenv("STRADDLE_API_KEY", "")
			t.Setenv("STRADDLE_BASE_URL", "")
			path := filepath.Join(t.TempDir(), "config.toml")
			if err := os.WriteFile(path, []byte(tc.file), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := config.Load(path)
			if err != nil {
				t.Fatal(err)
			}
			if got := cfg.TemplateVars["environment"]; got != tc.want {
				t.Fatalf("TemplateVars[environment] = %q, want %q (file value)", got, tc.want)
			}
		})
	}
}

// TestLoad_EnvOverridesFileEnvironment pins the env>config convention for
// the environment placeholder: STRADDLE_ENVIRONMENT wins over the file value,
// matching how STRADDLE_API_KEY, STRADDLE_BASE_URL, and the polling fields
// all behave.
func TestLoad_EnvOverridesFileEnvironment(t *testing.T) {
	cases := []struct {
		name string
		env  string
		file string
		want string
	}{
		{name: "env production over file sandbox", env: "production", file: "[template_vars]\nenvironment = 'sandbox'\n", want: "production"},
		{name: "env sandbox over file production", env: "sandbox", file: "[template_vars]\nenvironment = 'production'\n", want: "sandbox"},
		{name: "env with scheme is normalized", env: "https://production.straddle.com/", file: "", want: "production.straddle.com"},
		{name: "env whitespace trimmed", env: "  production  ", file: "", want: "production"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("STRADDLE_ENVIRONMENT", tc.env)
			t.Setenv("STRADDLE_API_KEY", "")
			t.Setenv("STRADDLE_BASE_URL", "")
			path := filepath.Join(t.TempDir(), "config.toml")
			if tc.file != "" {
				if err := os.WriteFile(path, []byte(tc.file), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			cfg, err := config.Load(path)
			if err != nil {
				t.Fatal(err)
			}
			if got := cfg.TemplateVars["environment"]; got != tc.want {
				t.Fatalf("TemplateVars[environment] = %q, want %q (env override)", got, tc.want)
			}
		})
	}
}

// TestLoad_DefaultsToSandboxWhenMissing pins first-run behavior: when neither
// the file nor STRADDLE_ENVIRONMENT provides a value, Load() defaults to
// "sandbox" so the templated BaseURL "https://{environment}.straddle.com"
// resolves to a real URL instead of surfacing a placeholder error.
func TestLoad_DefaultsToSandboxWhenMissing(t *testing.T) {
	t.Setenv("STRADDLE_ENVIRONMENT", "")
	t.Setenv("STRADDLE_API_KEY", "")
	t.Setenv("STRADDLE_BASE_URL", "")

	t.Run("no file at all", func(t *testing.T) {
		cfg, err := config.Load(filepath.Join(t.TempDir(), "config.toml"))
		if err != nil {
			t.Fatal(err)
		}
		if got := cfg.TemplateVars["environment"]; got != "sandbox" {
			t.Fatalf("TemplateVars[environment] = %q, want sandbox (default)", got)
		}
	})

	t.Run("file with no template_vars section", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.toml")
		if err := os.WriteFile(path, []byte("api_key = 'fixture-key'\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := config.Load(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := cfg.TemplateVars["environment"]; got != "sandbox" {
			t.Fatalf("TemplateVars[environment] = %q, want sandbox (default)", got)
		}
	})

	t.Run("file with template_vars but no environment key", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.toml")
		if err := os.WriteFile(path, []byte("[template_vars]\nshop = 'acme'\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := config.Load(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := cfg.TemplateVars["environment"]; got != "sandbox" {
			t.Fatalf("TemplateVars[environment] = %q, want sandbox (default)", got)
		}
		if got := cfg.TemplateVars["shop"]; got != "acme" {
			t.Fatalf("TemplateVars[shop] = %q, want acme (other keys untouched)", got)
		}
	})
}

// TestSaveTokens_PreservesFileEnvironment pins that a token save performed
// without STRADDLE_ENVIRONMENT exported (the auth set-token flow) does not
// destroy the configured environment on disk. This is the on-disk half of the
// bug: the clobbered value was marshaled back into config.toml, permanently
// replacing the user's value.
func TestSaveTokens_PreservesFileEnvironment(t *testing.T) {
	t.Setenv("STRADDLE_ENVIRONMENT", "")
	t.Setenv("STRADDLE_API_KEY", "")
	t.Setenv("STRADDLE_BASE_URL", "")
	const file = "[template_vars]\nenvironment = 'production'\n"

	cases := []struct {
		name string
		op   func(*config.Config) error
	}{
		{name: "SaveTokens", op: func(c *config.Config) error {
			return c.SaveTokens("cid", "sec", "fixture-token", "rt", time.Unix(1e9, 0))
		}},
		{name: "ClearTokens", op: func(c *config.Config) error {
			c.AccessToken = "fixture-pre"
			if err := c.SaveTokens("cid", "sec", "fixture-token", "rt", time.Unix(1e9, 0)); err != nil {
				return err
			}
			return c.ClearTokens()
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			if err := os.WriteFile(path, []byte(file), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := config.Load(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := tc.op(cfg); err != nil {
				t.Fatalf("op returned error: %v", err)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(data), "environment = 'production'") {
				t.Errorf("save rewrote the configured environment on disk:\n%s", data)
			}
			reloaded, err := config.Load(path)
			if err != nil {
				t.Fatal(err)
			}
			if got := reloaded.TemplateVars["environment"]; got != "production" {
				t.Fatalf("reloaded TemplateVars[environment] = %q, want production (survived save)", got)
			}
		})
	}
}

// TestEnvSetThenUnsetInSameProcess reproduces the bug's process-lifetime flap:
// the env var is set, Load+SaveTokens persists it; then the env var is unset
// and a fresh Load must return the persisted value, not "sandbox". This is the
// scenario where the production value "survives a save" exactly as the
// field's own struct comment promises — previously it was destroyed by the
// next load.
func TestEnvSetThenUnsetInSameProcess(t *testing.T) {
	t.Setenv("STRADDLE_API_KEY", "")
	t.Setenv("STRADDLE_BASE_URL", "")
	path := filepath.Join(t.TempDir(), "config.toml")

	// env set: Load + SaveTokens persists the env-derived environment.
	t.Setenv("STRADDLE_ENVIRONMENT", "production")
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.TemplateVars["environment"]; got != "production" {
		t.Fatalf("env-set load: TemplateVars[environment] = %q, want production", got)
	}
	if err := cfg.SaveTokens("", "", "fixture-token", "", time.Time{}); err != nil {
		t.Fatal(err)
	}

	// env unset: a fresh Load must honor the persisted file value.
	t.Setenv("STRADDLE_ENVIRONMENT", "")
	reloaded, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := reloaded.TemplateVars["environment"]; got != "production" {
		t.Fatalf("env-unset load: TemplateVars[environment] = %q, want production (persisted value preserved)", got)
	}
}

// TestSaveTokens_PersistsEnvDerivedEnvironment pins that the env-derived
// environment value IS persisted to disk (the file is the durable source of
// truth once the env var is removed), matching the field's documented role
// as a serializable map. This guards the inverse of the bug: the env-derived
// override must reach disk when no file value exists, otherwise the resolved
// environment would regress to "sandbox" on the next env-unset load.
func TestSaveTokens_PersistsEnvDerivedEnvironment(t *testing.T) {
	t.Setenv("STRADDLE_API_KEY", "")
	t.Setenv("STRADDLE_BASE_URL", "")
	path := filepath.Join(t.TempDir(), "config.toml")

	t.Setenv("STRADDLE_ENVIRONMENT", "production")
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.SaveTokens("", "", "fixture-token", "", time.Time{}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "environment = 'production'") {
		t.Fatalf("save did not persist the env-derived environment:\n%s", data)
	}
}

// TestLoad_PreservesOtherTemplateVars confirms the fix is scoped to the
// "environment" key: Load() must not drop other keys loaded from
// [template_vars] (e.g. a {shop} placeholder), and a save must round-trip
// them unchanged.
func TestLoad_PreservesOtherTemplateVars(t *testing.T) {
	t.Setenv("STRADDLE_ENVIRONMENT", "")
	t.Setenv("STRADDLE_API_KEY", "")
	t.Setenv("STRADDLE_BASE_URL", "")
	const file = "[template_vars]\nenvironment = 'production'\nshop = 'acme.myshopify.com'\nversion = '2025-01'\n"
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(file), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.TemplateVars["environment"]; got != "production" {
		t.Fatalf("environment = %q, want production", got)
	}
	if got := cfg.TemplateVars["shop"]; got != "acme.myshopify.com" {
		t.Fatalf("shop = %q, want acme.myshopify.com", got)
	}
	if got := cfg.TemplateVars["version"]; got != "2025-01" {
		t.Fatalf("version = %q, want 2025-01", got)
	}
	if err := cfg.SaveTokens("", "", "fixture-token", "", time.Time{}); err != nil {
		t.Fatal(err)
	}
	reloaded, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]string{
		"environment": "production",
		"shop":        "acme.myshopify.com",
		"version":     "2025-01",
	} {
		if got := reloaded.TemplateVars[k]; got != want {
			t.Errorf("reloaded TemplateVars[%q] = %q, want %q", k, got, want)
		}
	}
}
