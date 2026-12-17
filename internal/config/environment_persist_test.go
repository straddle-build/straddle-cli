// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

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
			if got := cfg.EffectiveTemplateVars()["environment"]; got != tc.want {
				t.Fatalf("EffectiveTemplateVars()[environment] = %q, want %q (env override)", got, tc.want)
			}
			if tc.file == "" && cfg.TemplateVars["environment"] != "sandbox" {
				t.Fatalf("TemplateVars[environment] = %q, want sandbox (env override must not mutate file field)", cfg.TemplateVars["environment"])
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

	t.Run("file with empty environment key", func(t *testing.T) {
		for _, raw := range []string{"", "   "} {
			path := filepath.Join(t.TempDir(), "config.toml")
			if err := os.WriteFile(path, []byte("[template_vars]\nenvironment = '"+raw+"'\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := config.Load(path)
			if err != nil {
				t.Fatal(err)
			}
			if got := cfg.EffectiveTemplateVars()["environment"]; got != "sandbox" {
				t.Fatalf("raw=%q: EffectiveTemplateVars()[environment] = %q, want sandbox", raw, got)
			}
			if got := cfg.TemplateVars["environment"]; got != "sandbox" {
				t.Fatalf("raw=%q: TemplateVars[environment] = %q, want sandbox", raw, got)
			}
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
		{name: "SaveEnvironmentKey", op: func(c *config.Config) error {
			return c.SaveEnvironmentKey(config.EnvSandbox, "fixture-token")
		}},
		{name: "ClearTokens", op: func(c *config.Config) error {
			c.AccessToken = "fixture-pre"
			if err := c.SaveEnvironmentKey(config.EnvSandbox, "fixture-token"); err != nil {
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

// TestEnvSetThenUnsetInSameProcess verifies that a process-level
// STRADDLE_ENVIRONMENT override does not leak into config.toml on SaveTokens:
// a subsequent load with STRADDLE_ENVIRONMENT unset must see the persisted
// file value (or the "sandbox" default when none was saved).
func TestEnvSetThenUnsetInSameProcess(t *testing.T) {
	t.Setenv("STRADDLE_API_KEY", "")
	t.Setenv("STRADDLE_BASE_URL", "")
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("[template_vars]\nenvironment = 'production'\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// env set to sandbox for one invocation: runtime uses sandbox, disk keeps production.
	t.Setenv("STRADDLE_ENVIRONMENT", "sandbox")
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.EffectiveTemplateVars()["environment"]; got != "sandbox" {
		t.Fatalf("env-set load: EffectiveTemplateVars()[environment] = %q, want sandbox", got)
	}
	if err := cfg.SaveEnvironmentKey(config.EnvSandbox, "fixture-token"); err != nil {
		t.Fatal(err)
	}

	// env unset: sandbox is always the default even if template_vars.environment = 'production'.
	t.Setenv("STRADDLE_ENVIRONMENT", "")
	reloaded, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := reloaded.EffectiveTemplateVars()["environment"]; got != "sandbox" {
		t.Fatalf("env-unset load: EffectiveTemplateVars()[environment] = %q, want sandbox (saved template_vars.environment must not select production)", got)
	}
	if got := reloaded.TemplateVars["environment"]; got != "production" {
		t.Fatalf("env-unset load: TemplateVars[environment] = %q, want production (file value preserved untouched)", got)
	}
}

// TestSaveTokens_DoesNotPersistEnvDerivedEnvironment pins that
// STRADDLE_ENVIRONMENT is a runtime-only override (matching STRADDLE_BASE_URL
// and STRADDLE_API_KEY): SaveTokens and ClearTokens never write the temporary
// env override into config.toml.
func TestSaveTokens_DoesNotPersistEnvDerivedEnvironment(t *testing.T) {
	t.Setenv("STRADDLE_API_KEY", "")
	t.Setenv("STRADDLE_BASE_URL", "")

	t.Run("preserves saved production on SaveEnvironmentKey and ClearTokens", func(t *testing.T) {
		for _, op := range []string{"SaveEnvironmentKey", "ClearTokens"} {
			t.Run(op, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "config.toml")
				if err := os.WriteFile(path, []byte("[template_vars]\nenvironment = 'production'\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				t.Setenv("STRADDLE_ENVIRONMENT", "sandbox")
				cfg, err := config.Load(path)
				if err != nil {
					t.Fatal(err)
				}
				if got := cfg.EffectiveTemplateVars()["environment"]; got != "sandbox" {
					t.Fatalf("EffectiveTemplateVars()[environment] = %q, want sandbox", got)
				}
				if op == "SaveEnvironmentKey" {
					err = cfg.SaveEnvironmentKey(config.EnvSandbox, "fixture-token")
				} else {
					err = cfg.ClearTokens()
				}
				if err != nil {
					t.Fatal(err)
				}
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(string(data), "environment = 'production'") {
					t.Fatalf("%s overwrote saved production environment on disk:\n%s", op, data)
				}
			})
		}
	})

	t.Run("does not persist env override when no file value exists", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.toml")
		t.Setenv("STRADDLE_ENVIRONMENT", "production")
		cfg, err := config.Load(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := cfg.EffectiveTemplateVars()["environment"]; got != "production" {
			t.Fatalf("EffectiveTemplateVars()[environment] = %q, want production", got)
		}
		if err := cfg.SaveEnvironmentKey(config.EnvSandbox, "fixture-token"); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), "environment = 'production'") {
			t.Fatalf("SaveTokens leaked runtime STRADDLE_ENVIRONMENT to disk:\n%s", data)
		}
	})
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
	if err := cfg.SaveEnvironmentKey(config.EnvSandbox, "fixture-token"); err != nil {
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
