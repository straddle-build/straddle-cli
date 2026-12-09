// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

package config

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestLoad_UnreadableConfigReturnsError(t *testing.T) {
	t.Setenv("STRADDLE_API_KEY", "")
	t.Setenv("STRADDLE_BASE_URL", "")
	t.Setenv("STRADDLE_ENVIRONMENT", "")

	t.Run("directory at config path", func(t *testing.T) {
		// A directory fails os.ReadFile even when running as root.
		dir := t.TempDir()
		path := filepath.Join(dir, "config.toml")
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatalf("mkdir at config path: %v", err)
		}
		cfg, err := Load(path)
		if err == nil {
			t.Fatalf("Load() with directory at config path returned nil error; read failure swallowed")
		}
		if cfg != nil {
			t.Fatalf("Load() returned non-nil config (%v) alongside an error", cfg)
		}
		if errors.Is(err, os.ErrNotExist) {
			t.Fatalf("Load() error %q unexpectedly matches os.ErrNotExist", err)
		}
		if !strings.Contains(err.Error(), path) {
			t.Fatalf("Load() error = %q; want config path %q", err.Error(), path)
		}
		if !strings.Contains(err.Error(), "reading config") {
			t.Fatalf("Load() error = %q; want actionable 'reading config' prefix", err.Error())
		}
	})

	t.Run("permission-denied regular file", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("requires unprivileged Unix file permissions")
		}
		dir := t.TempDir()
		path := filepath.Join(dir, "config.toml")
		writeFileLoose(t, path, "api_key = 'fixture-key'\n", 0o000)

		cfg, err := Load(path)
		if err == nil {
			t.Fatalf("Load() with unreadable (0000) file returned nil error; read failure swallowed")
		}
		if cfg != nil {
			t.Fatalf("Load() returned non-nil config (%v) alongside an error", cfg)
		}
		if !errors.Is(err, os.ErrPermission) {
			t.Fatalf("Load() error = %v; want os.ErrPermission", err)
		}
		if !strings.Contains(err.Error(), path) {
			t.Fatalf("Load() error = %q; want config path %q", err.Error(), path)
		}
	})

	t.Run("parent path is a regular file", func(t *testing.T) {
		dir := t.TempDir()
		parentFile := filepath.Join(dir, "not-a-dir")
		if err := os.WriteFile(parentFile, []byte("x"), 0o600); err != nil {
			t.Fatalf("write parent file: %v", err)
		}
		path := filepath.Join(parentFile, "missing", "config.toml")
		if err := checkConfigParent(filepath.Join(parentFile, "config.toml")); err == nil {
			t.Fatal("regular file accepted as config directory")
		}
		cfg, err := Load(path)
		if err == nil {
			t.Fatalf("Load() with non-directory parent returned nil error")
		}
		if cfg != nil {
			t.Fatalf("Load() returned non-nil config (%v) alongside an error", cfg)
		}
		if !strings.Contains(err.Error(), path) {
			t.Fatalf("Load() error = %q; want config path %q", err.Error(), path)
		}
	})
}

func TestLoad_MissingConfigTolerated(t *testing.T) {
	t.Run("missing file without env overrides bootstraps defaults", func(t *testing.T) {
		t.Setenv("STRADDLE_API_KEY", "")
		t.Setenv("STRADDLE_BASE_URL", "")
		t.Setenv("STRADDLE_CONFIG", "")
		t.Setenv("STRADDLE_ENVIRONMENT", "")

		path := filepath.Join(t.TempDir(), "nonexistent-dir", "config.toml")
		cfg, err := Load(path)
		if err != nil {
			t.Fatalf("Load() on absent config returned error %v; want nil", err)
		}
		if cfg == nil {
			t.Fatal("Load() on absent config returned nil config")
		}
		if cfg.BaseURL != "https://{environment}.straddle.com" {
			t.Fatalf("BaseURL = %q, want https://{environment}.straddle.com", cfg.BaseURL)
		}
		if cfg.Path != path {
			t.Fatalf("cfg.Path = %q, want %q", cfg.Path, path)
		}
		if got := cfg.AuthHeader(); got != "" {
			t.Fatalf("AuthHeader() = %q, want empty", got)
		}
		if cfg.AuthSource != "" {
			t.Fatalf("AuthSource = %q, want empty", cfg.AuthSource)
		}
		if got := cfg.EffectiveTemplateVars()["environment"]; got != "sandbox" {
			t.Fatalf("EffectiveTemplateVars()[environment] = %q, want sandbox", got)
		}
	})

	t.Run("missing file preserves ME-2151 and ME-2152 env invariants", func(t *testing.T) {
		t.Setenv("STRADDLE_API_KEY", "fixture-env-key")
		t.Setenv("STRADDLE_BASE_URL", "")
		t.Setenv("STRADDLE_CONFIG", "")
		t.Setenv("STRADDLE_ENVIRONMENT", "production")

		path := filepath.Join(t.TempDir(), "config.toml")
		cfg, err := Load(path)
		if err != nil {
			t.Fatalf("Load() on absent config returned error %v; want nil", err)
		}
		header, source := cfg.ResolveAuth()
		if header != "Bearer fixture-env-key" || source != "env:STRADDLE_API_KEY" {
			t.Fatalf("ResolveAuth() = (%q, %q), want (%q, %q)", header, source, "Bearer fixture-env-key", "env:STRADDLE_API_KEY")
		}
		if cfg.AuthSource != "env:STRADDLE_API_KEY" {
			t.Fatalf("AuthSource = %q, want env:STRADDLE_API_KEY", cfg.AuthSource)
		}
		if got := cfg.EffectiveTemplateVars()["environment"]; got != "production" {
			t.Fatalf("EffectiveTemplateVars()[environment] = %q, want production", got)
		}
		if got := cfg.TemplateVars["environment"]; got != "sandbox" {
			t.Fatalf("TemplateVars[environment] = %q, want sandbox (env override must stay separate)", got)
		}
	})
}

func TestLoad_ReadableFileStillLoads(t *testing.T) {
	t.Setenv("STRADDLE_API_KEY", "")
	t.Setenv("STRADDLE_BASE_URL", "")
	t.Setenv("STRADDLE_ENVIRONMENT", "")

	dir := t.TempDir()
	const wantKey = "fixture-readable-key"
	const wantHeader = "Bearer " + wantKey
	path := filepath.Join(dir, "config.toml")
	content := "base_url = 'https://sandbox.straddle.com'\napi_key = '" + wantKey + "'\npolling_token = 'fixture-poll'\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write readable config: %v", err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load() on readable config returned error %v", err)
	}
	if cfg.BaseURL != "https://sandbox.straddle.com" {
		t.Fatalf("BaseURL = %q, want https://sandbox.straddle.com", cfg.BaseURL)
	}
	if got := cfg.AuthHeader(); got != wantHeader {
		t.Fatalf("AuthHeader() = %q, want %q", got, wantHeader)
	}
	if cfg.AuthSource != "config" {
		t.Fatalf("AuthSource = %q, want config", cfg.AuthSource)
	}
	if cfg.PollingToken != "fixture-poll" {
		t.Fatalf("PollingToken = %q, want fixture-poll", cfg.PollingToken)
	}
}
