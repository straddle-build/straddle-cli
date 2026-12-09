// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// unreadableConfigSetup isolates HOME and config env and places a directory at
// STRADDLE_CONFIG so config.Load hits a non-ENOENT error even when running as
// root.
func unreadableConfigSetup(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("STRADDLE_PLATFORM_CONFIG", filepath.Join(home, "platform.toml"))
	t.Setenv("STRADDLE_BASE_URL", "")
	t.Setenv("STRADDLE_VERIFY", "")
	t.Setenv("STRADDLE_VERIFY_LIVE_HTTP", "")
	configPath := filepath.Join(home, "config.toml")
	if err := os.Mkdir(configPath, 0o700); err != nil {
		t.Fatalf("mkdir at config path: %v", err)
	}
	t.Setenv("STRADDLE_CONFIG", configPath)
	return configPath
}

func TestDoctorSurfacesUnreadableConfigError(t *testing.T) {
	configPath := unreadableConfigSetup(t)
	t.Setenv("STRADDLE_API_KEY", "fixture-key")

	t.Run("human output reports Config error and trips --fail-on=error", func(t *testing.T) {
		stdout, _, err := runDoctor(t, []string{"doctor", "--fail-on=error"})
		if err == nil {
			t.Fatal("doctor --fail-on=error exited nil with an unreadable config; expected non-zero")
		}
		if !strings.Contains(err.Error(), "--fail-on=error triggered") {
			t.Fatalf("error = %v, want --fail-on=error triggered", err)
		}
		if strings.Contains(stdout, "OK Config:") {
			t.Fatalf("doctor painted Config as OK for an unreadable config; output:\n%s", stdout)
		}
		if !strings.Contains(stdout, "FAIL Config:") {
			t.Fatalf("doctor output missing FAIL Config line; output:\n%s", stdout)
		}
		if !strings.Contains(stdout, "reading config") {
			t.Fatalf("doctor Config line missing actionable read error; output:\n%s", stdout)
		}
		if !strings.Contains(stdout, configPath) {
			t.Fatalf("doctor output missing config path %q; output:\n%s", configPath, stdout)
		}
	})

	t.Run("json report surfaces config error, not ok", func(t *testing.T) {
		stdout, _, err := runDoctor(t, []string{"doctor", "--json"})
		if err != nil {
			t.Fatalf("doctor --json returned error: %v", err)
		}
		var report map[string]any
		if err := json.Unmarshal([]byte(stdout), &report); err != nil {
			t.Fatalf("decode doctor json: %v\n%s", err, stdout)
		}
		got, _ := report["config"].(string)
		if got == "ok" {
			t.Fatalf("doctor json config = %q; want an error for an unreadable config", got)
		}
		if !strings.Contains(got, "error") || !strings.Contains(got, "reading config") {
			t.Fatalf("doctor json config = %q; want an error with reading config", got)
		}
		if _, ok := report["config_path"]; ok {
			t.Fatalf("doctor json must not report config_path when Load failed; got %v", report["config_path"])
		}
	})
}

func TestAuthStatusReportsConfigErrorNotNotConfigured(t *testing.T) {
	unreadableConfigSetup(t)
	t.Setenv("STRADDLE_API_KEY", "")

	stdout, _, err := runDoctor(t, []string{"auth", "status"})
	if err == nil {
		t.Fatal("auth status exited nil for an unreadable config; expected a config error")
	}
	if got := ExitCode(err); got != 10 {
		t.Fatalf("ExitCode = %d, want 10 (config error); err = %v", got, err)
	}
	if !strings.Contains(err.Error(), "reading config") {
		t.Fatalf("error = %v, want reading config error", err)
	}
	if strings.Contains(err.Error(), "no credentials configured") {
		t.Fatalf("error = %v; unreadable config masked as no credentials configured", err)
	}
	if strings.Contains(stdout, "Not authenticated") {
		t.Fatalf("auth status reported Not authenticated for an unreadable config; output:\n%s", stdout)
	}
}

func TestAuthSetTokenDoesNotDestroyUnreadableConfig(t *testing.T) {
	t.Setenv("STRADDLE_API_KEY", "")
	t.Setenv("STRADDLE_BASE_URL", "")
	t.Setenv("STRADDLE_CONFIG", "")

	t.Run("directory at config path errors and does not write", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "config.toml")
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatalf("mkdir at config path: %v", err)
		}
		var out, errOut bytes.Buffer
		cmd := newAuthSetTokenCmd(&rootFlags{configPath: path})
		cmd.SetOut(&out)
		cmd.SetErr(&errOut)
		cmd.SetArgs([]string{"fixture_new_token"})
		err := cmd.Execute()
		if err == nil {
			t.Fatal("auth set-token exited nil for an unreadable config; expected a config error")
		}
		if got := ExitCode(err); got != 10 {
			t.Fatalf("ExitCode = %d, want 10 (config error); err = %v", got, err)
		}
		if !strings.Contains(err.Error(), "reading config") {
			t.Fatalf("error = %v, want reading config error", err)
		}
		if strings.Contains(out.String(), "Token saved") {
			t.Fatalf("auth set-token reported success despite unreadable config; output: %s", out.String())
		}
		info, statErr := os.Stat(path)
		if statErr != nil {
			t.Fatalf("stat config path: %v", statErr)
		}
		if !info.IsDir() {
			t.Fatalf("config path changed from directory to %v", info.Mode())
		}
	})

	t.Run("unreadable regular file is preserved, not overwritten", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("requires unprivileged Unix file permissions")
		}
		dir := t.TempDir()
		path := filepath.Join(dir, "config.toml")
		original := "base_url = 'https://sandbox.straddle.com'\n" +
			"api_key = 'fixture-original-key'\n" +
			"headers = { 'X-Tenant' = 'fixture-tenant' }\n" +
			"polling_url = 'https://poll.example/consumer/{consumer_id}'\n" +
			"polling_token = 'fixture-poll-token'\n" +
			"[template_vars]\n" +
			"environment = 'production'\n"
		writeFileLoose(t, path, original, 0o000)

		var out, errOut bytes.Buffer
		cmd := newAuthSetTokenCmd(&rootFlags{configPath: path})
		cmd.SetOut(&out)
		cmd.SetErr(&errOut)
		cmd.SetArgs([]string{"fixture_new_token"})
		err := cmd.Execute()
		if err == nil {
			t.Fatal("auth set-token exited nil for an unreadable (0000) file; expected a config error")
		}
		if got := ExitCode(err); got != 10 {
			t.Fatalf("ExitCode = %d, want 10 (config error); err = %v", got, err)
		}
		if !strings.Contains(err.Error(), "reading config") {
			t.Fatalf("error = %v, want reading config error", err)
		}
		if strings.Contains(out.String(), "Token saved") {
			t.Fatalf("auth set-token reported success despite unreadable file; output: %s", out.String())
		}

		if err := os.Chmod(path, 0o600); err != nil {
			t.Fatalf("chmod config back to readable: %v", err)
		}
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			t.Fatalf("read preserved config: %v", readErr)
		}
		if string(data) != original {
			t.Fatalf("unreadable config was modified by set-token.\nwant:\n%s\ngot:\n%s", original, data)
		}
	})
}

func TestAuthLogoutDoesNotDestroyUnreadableConfig(t *testing.T) {
	t.Setenv("STRADDLE_API_KEY", "")
	t.Setenv("STRADDLE_BASE_URL", "")
	t.Setenv("STRADDLE_CONFIG", "")

	t.Run("directory at config path errors and does not write", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "config.toml")
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatalf("mkdir at config path: %v", err)
		}
		var out, errOut bytes.Buffer
		cmd := newAuthLogoutCmd(&rootFlags{configPath: path})
		cmd.SetOut(&out)
		cmd.SetErr(&errOut)
		err := cmd.Execute()
		if err == nil {
			t.Fatal("auth logout exited nil for an unreadable config; expected a config error")
		}
		if got := ExitCode(err); got != 10 {
			t.Fatalf("ExitCode = %d, want 10 (config error); err = %v", got, err)
		}
		if !strings.Contains(err.Error(), "reading config") {
			t.Fatalf("error = %v, want reading config error", err)
		}
		if strings.Contains(out.String(), "Logged out") {
			t.Fatalf("auth logout reported success despite unreadable config; output: %s", out.String())
		}
		info, statErr := os.Stat(path)
		if statErr != nil {
			t.Fatalf("stat config path: %v", statErr)
		}
		if !info.IsDir() {
			t.Fatalf("config path changed from directory to %v", info.Mode())
		}
	})

	t.Run("unreadable regular file is preserved, not overwritten", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("requires unprivileged Unix file permissions")
		}
		dir := t.TempDir()
		path := filepath.Join(dir, "config.toml")
		original := "base_url = 'https://sandbox.straddle.com'\n" +
			"api_key = 'fixture-original-key'\n" +
			"[template_vars]\n" +
			"environment = 'production'\n"
		writeFileLoose(t, path, original, 0o000)

		var out, errOut bytes.Buffer
		cmd := newAuthLogoutCmd(&rootFlags{configPath: path})
		cmd.SetOut(&out)
		cmd.SetErr(&errOut)
		err := cmd.Execute()
		if err == nil {
			t.Fatal("auth logout exited nil for an unreadable (0000) file; expected a config error")
		}
		if got := ExitCode(err); got != 10 {
			t.Fatalf("ExitCode = %d, want 10 (config error); err = %v", got, err)
		}
		if !strings.Contains(err.Error(), "reading config") {
			t.Fatalf("error = %v, want reading config error", err)
		}
		if strings.Contains(out.String(), "Logged out") {
			t.Fatalf("auth logout reported success despite unreadable file; output: %s", out.String())
		}

		if err := os.Chmod(path, 0o600); err != nil {
			t.Fatalf("chmod config back to readable: %v", err)
		}
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			t.Fatalf("read preserved config: %v", readErr)
		}
		if string(data) != original {
			t.Fatalf("unreadable config was modified by logout.\nwant:\n%s\ngot:\n%s", original, data)
		}
	})
}
