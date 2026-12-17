// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

package config_test

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/straddle-build/straddle-cli/internal/config"
)

// makeSyntheticJWT builds an unsigned synthetic JWT at runtime so no
// JWT-shaped secret literal appears in source.
func makeSyntheticJWT(t *testing.T, claims map[string]any) string {
	t.Helper()
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	raw, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	payload := base64.RawURLEncoding.EncodeToString(raw)
	return hdr + "." + payload + ".syntheticsig000"
}

func TestKeyEnvironmentAndValidation(t *testing.T) {
	sandboxJWT := makeSyntheticJWT(t, map[string]any{"environment": "sandbox", "sub": "acct_1"})
	prodJWT := makeSyntheticJWT(t, map[string]any{"environment": "production", "sub": "acct_2"})
	upperProdJWT := makeSyntheticJWT(t, map[string]any{"environment": "Production"})
	unknownEnvJWT := makeSyntheticJWT(t, map[string]any{"environment": "staging"})
	noEnvJWT := makeSyntheticJWT(t, map[string]any{"sub": "acct_3"})

	cases := []struct {
		name    string
		token   string
		wantEnv string
		wantOK  bool
	}{
		{name: "sandbox claim", token: sandboxJWT, wantEnv: "sandbox", wantOK: true},
		{name: "production claim", token: prodJWT, wantEnv: "production", wantOK: true},
		{name: "case-insensitive production claim", token: upperProdJWT, wantEnv: "production", wantOK: true},
		{name: "unknown environment claim ignored", token: unknownEnvJWT, wantEnv: "", wantOK: false},
		{name: "no environment claim", token: noEnvJWT, wantEnv: "", wantOK: false},
		{name: "opaque token", token: "sk_test_opaque", wantEnv: "", wantOK: false},
		{name: "malformed jwt", token: "a.!!!.c", wantEnv: "", wantOK: false},
		{name: "empty", token: "", wantEnv: "", wantOK: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotEnv, gotOK := config.KeyEnvironment(tc.token)
			if gotEnv != tc.wantEnv || gotOK != tc.wantOK {
				t.Fatalf("KeyEnvironment() = (%q, %v), want (%q, %v)", gotEnv, gotOK, tc.wantEnv, tc.wantOK)
			}
		})
	}

	// Bidirectional mismatch rejection without leaking key material or other claims.
	for _, tc := range []struct {
		name     string
		target   string
		token    string
		wantHint string
	}{
		{name: "prod key in sandbox", target: config.EnvSandbox, token: prodJWT, wantHint: "--env production"},
		{name: "sandbox key in production", target: config.EnvProduction, token: sandboxJWT, wantHint: "--env sandbox"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := config.ValidateKeyEnvironment(tc.target, tc.token)
			if !errors.Is(err, config.ErrEnvironmentMismatch) {
				t.Fatalf("err = %v, want ErrEnvironmentMismatch", err)
			}
			msg := err.Error()
			if !strings.Contains(msg, tc.wantHint) {
				t.Fatalf("err = %q, want hint %q", msg, tc.wantHint)
			}
			if strings.Contains(msg, "syntheticsig") || strings.Contains(msg, "acct_") {
				t.Fatalf("err leaked key material or claims: %q", msg)
			}
		})
	}
}

func TestMultiEnvironmentSlotsAndLegacyMigration(t *testing.T) {
	sandboxJWT := makeSyntheticJWT(t, map[string]any{"environment": "sandbox"})
	prodJWT := makeSyntheticJWT(t, map[string]any{"environment": "production"})

	t.Run("saving production does not touch sandbox and vice versa", func(t *testing.T) {
		t.Setenv("STRADDLE_API_KEY", "")
		t.Setenv("STRADDLE_BASE_URL", "")
		t.Setenv("STRADDLE_ENVIRONMENT", "")
		path := filepath.Join(t.TempDir(), "config.toml")

		cfg, err := config.Load(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := cfg.SaveEnvironmentKey(config.EnvSandbox, sandboxJWT); err != nil {
			t.Fatalf("save sandbox: %v", err)
		}
		if err := cfg.SaveEnvironmentKey(config.EnvProduction, prodJWT); err != nil {
			t.Fatalf("save production: %v", err)
		}

		reloaded, err := config.Load(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := reloaded.Environment(); got != config.EnvSandbox {
			t.Fatalf("default Environment() = %q, want sandbox", got)
		}
		if h, src := reloaded.ResolveAuth(); h != "Bearer "+sandboxJWT || src != "config" {
			t.Fatalf("sandbox ResolveAuth() = (%q, %q)", h, src)
		}
		if got := reloaded.EnvironmentsConfigured(); !reflect.DeepEqual(got, []string{"sandbox", "production"}) {
			t.Fatalf("EnvironmentsConfigured() = %v, want [sandbox production]", got)
		}

		if err := reloaded.SetRuntimeEnvironment(config.EnvProduction); err != nil {
			t.Fatal(err)
		}
		if h, src := reloaded.ResolveAuth(); h != "Bearer "+prodJWT || src != "config" {
			t.Fatalf("production ResolveAuth() = (%q, %q)", h, src)
		}
	})

	for _, operation := range []string{"save", "logout"} {
		t.Run(operation+" sandbox preserves legacy production header beside sandbox api_key", func(t *testing.T) {
			t.Setenv("STRADDLE_API_KEY", "")
			t.Setenv("STRADDLE_ENVIRONMENT", "")
			path := filepath.Join(t.TempDir(), "config.toml")
			legacy := "api_key = '" + sandboxJWT + "'\nauth_header = 'Bearer " + prodJWT + "'\n"
			if err := os.WriteFile(path, []byte(legacy), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := config.Load(path)
			if err != nil {
				t.Fatal(err)
			}
			if got := cfg.EnvironmentsConfigured(); !reflect.DeepEqual(got, []string{"sandbox", "production"}) {
				t.Errorf("legacy environment inventory: %v", got)
			}
			if operation == "save" {
				err = cfg.SaveEnvironmentKey(config.EnvSandbox, "replacement")
			} else {
				err = cfg.ClearEnvironmentKey(config.EnvSandbox)
			}
			if err != nil {
				t.Fatal(err)
			}
			reloaded, err := config.Load(path)
			if err != nil {
				t.Fatal(err)
			}
			if got, err := reloaded.SavedKeyForEnvironment(config.EnvProduction); err != nil || got != prodJWT {
				t.Error("lost the legacy Production key")
			}
			if operation == "logout" && reloaded.StraddleApiKey != "" {
				t.Error("logout left the legacy Sandbox key on disk")
			}
		})
	}

	t.Run("saving sandbox migrates legacy production key instead of dropping it", func(t *testing.T) {
		t.Setenv("STRADDLE_API_KEY", "")
		t.Setenv("STRADDLE_BASE_URL", "")
		t.Setenv("STRADDLE_ENVIRONMENT", "")
		path := filepath.Join(t.TempDir(), "config.toml")
		legacy := "api_key = '" + prodJWT + "'\nclient_id = 'old_id'\nrefresh_token = 'old_rt'\n"
		if err := os.WriteFile(path, []byte(legacy), 0o600); err != nil {
			t.Fatal(err)
		}

		cfg, err := config.Load(path)
		if err != nil {
			t.Fatalf("Load legacy config: %v", err)
		}
		// Legacy production key must NOT authenticate default sandbox.
		if h, _ := cfg.ResolveAuth(); h != "" {
			t.Fatalf("legacy prod key authenticated sandbox: %q", h)
		}
		// Saving sandbox key must migrate the legacy production key into [environments.production].
		if err := cfg.SaveEnvironmentKey(config.EnvSandbox, sandboxJWT); err != nil {
			t.Fatalf("save sandbox: %v", err)
		}

		reloaded, err := config.Load(path)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := reloaded.SavedKeyForEnvironment(config.EnvSandbox); err != nil || got != sandboxJWT {
			t.Fatalf("sandbox slot = (%q, %v), want sandboxJWT", got, err)
		}
		if got, err := reloaded.SavedKeyForEnvironment(config.EnvProduction); err != nil || got != prodJWT {
			t.Fatalf("migrated production slot = (%q, %v), want prodJWT", got, err)
		}
		raw, _ := os.ReadFile(path)
		if strings.Contains(string(raw), "client_id") || strings.Contains(string(raw), "refresh_token") {
			t.Fatalf("legacy OAuth2 fields persisted on save:\n%s", raw)
		}
	})

	t.Run("rejects unknown [environments] key on Load", func(t *testing.T) {
		t.Setenv("STRADDLE_API_KEY", "")
		t.Setenv("STRADDLE_BASE_URL", "")
		t.Setenv("STRADDLE_ENVIRONMENT", "")
		path := filepath.Join(t.TempDir(), "config.toml")
		if err := os.WriteFile(path, []byte("[environments.staging]\napi_key = 'k'\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := config.Load(path); err == nil || !strings.Contains(err.Error(), "unknown environment") {
			t.Fatalf("Load error = %v, want unknown environment error", err)
		}
	})

	t.Run("rejects invalid STRADDLE_ENVIRONMENT with ErrInvalidEnvironment", func(t *testing.T) {
		t.Setenv("STRADDLE_API_KEY", "")
		t.Setenv("STRADDLE_BASE_URL", "")
		t.Setenv("STRADDLE_ENVIRONMENT", "staging")
		_, err := config.Load(filepath.Join(t.TempDir(), "config.toml"))
		if !errors.Is(err, config.ErrInvalidEnvironment) {
			t.Fatalf("Load error = %v, want ErrInvalidEnvironment", err)
		}
	})

	t.Run("saved template_vars.environment = production does not select production", func(t *testing.T) {
		t.Setenv("STRADDLE_API_KEY", "")
		t.Setenv("STRADDLE_BASE_URL", "")
		t.Setenv("STRADDLE_ENVIRONMENT", "")
		path := filepath.Join(t.TempDir(), "config.toml")
		content := "[template_vars]\nenvironment = 'production'\n[environments.production]\napi_key = '" + prodJWT + "'\n"
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := config.Load(path)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Environment() != config.EnvSandbox {
			t.Fatalf("Environment() = %q, want sandbox", cfg.Environment())
		}
		if cfg.EffectiveTemplateVars()["environment"] != config.EnvSandbox {
			t.Fatalf("EffectiveTemplateVars()[environment] = %q, want sandbox", cfg.EffectiveTemplateVars()["environment"])
		}
		if h, _ := cfg.ResolveAuth(); h != "" {
			t.Fatalf("ResolveAuth() returned production credential under default sandbox: %q", h)
		}
	})

	t.Run("ValidateActiveAuth catches STRADDLE_API_KEY cross-environment mismatch both ways", func(t *testing.T) {
		t.Setenv("STRADDLE_BASE_URL", "")
		path := filepath.Join(t.TempDir(), "config.toml")

		t.Setenv("STRADDLE_ENVIRONMENT", "")
		t.Setenv("STRADDLE_API_KEY", prodJWT)
		cfg, err := config.Load(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := cfg.ValidateActiveAuth(); !errors.Is(err, config.ErrEnvironmentMismatch) {
			t.Fatalf("prod env key under sandbox: ValidateActiveAuth() = %v, want ErrEnvironmentMismatch", err)
		}

		t.Setenv("STRADDLE_ENVIRONMENT", "production")
		t.Setenv("STRADDLE_API_KEY", sandboxJWT)
		cfg, err = config.Load(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := cfg.ValidateActiveAuth(); !errors.Is(err, config.ErrEnvironmentMismatch) {
			t.Fatalf("sandbox env key under production: ValidateActiveAuth() = %v, want ErrEnvironmentMismatch", err)
		}
	})
}
