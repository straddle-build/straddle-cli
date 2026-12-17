// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

package cli

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/straddle-build/straddle-cli/internal/straddleacct"
)

func makeCLITestJWT(t *testing.T, env string) string {
	t.Helper()
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	raw, err := json.Marshal(map[string]any{"environment": env, "sub": "acct_test"})
	if err != nil {
		t.Fatal(err)
	}
	payload := base64.RawURLEncoding.EncodeToString(raw)
	return hdr + "." + payload + ".syntheticsig000"
}

func TestAuthMultiEnvStatusSetTokenAndLogout(t *testing.T) {
	sandboxJWT := makeCLITestJWT(t, "sandbox")
	prodJWT := makeCLITestJWT(t, "production")

	t.Run("separate sandbox and production slots with default sandbox", func(t *testing.T) {
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "config.toml")

		out, _, err := runAuthCmdForTest(t, cfgPath, []string{"auth", "set-token", "--stdin", "--json"}, sandboxJWT+"\n")
		if err != nil {
			t.Fatalf("set-token sandbox: %v", err)
		}
		var setResp map[string]any
		if err := json.Unmarshal([]byte(out), &setResp); err != nil {
			t.Fatalf("decode set-token json: %v\n%s", err, out)
		}
		if setResp["saved"] != true || setResp["environment"] != "sandbox" || setResp["config_path"] != cfgPath {
			t.Fatalf("unexpected set-token envelope: %+v", setResp)
		}

		// Production is unauthenticated (exit 4) when only sandbox is configured.
		statusOut, _, err := runAuthCmdForTest(t, cfgPath, []string{"auth", "status", "--env", "production", "--json"}, "")
		if ExitCode(err) != 4 {
			t.Fatalf("production status exit = %d (%v), want 4", ExitCode(err), err)
		}
		var prodStatus map[string]any
		if err := json.Unmarshal([]byte(statusOut), &prodStatus); err != nil {
			t.Fatalf("decode status: %v", err)
		}
		if prodStatus["authenticated"] != false || prodStatus["environment"] != "production" {
			t.Fatalf("unexpected prod status: %+v", prodStatus)
		}
		if _, hasWS := prodStatus["workspace"]; hasWS {
			t.Fatalf("workspace should be omitted when absent from platform.toml: %+v", prodStatus)
		}

		// Save production key into production slot without touching sandbox.
		out, _, err = runAuthCmdForTest(t, cfgPath, []string{"auth", "set-token", "--env", "production", "--stdin", "--json"}, prodJWT+"\n")
		if err != nil {
			t.Fatalf("set-token production: %v", err)
		}
		if err := json.Unmarshal([]byte(out), &setResp); err != nil {
			t.Fatal(err)
		}
		if setResp["environment"] != "production" {
			t.Fatalf("environment = %v, want production", setResp["environment"])
		}

		// Seed workspace metadata in platform.toml and confirm auth status --json includes it.
		if err := straddleacct.SaveContextForConfig(cfgPath, straddleacct.Context{
			IntegrationType: straddleacct.TypeAccount,
			Workspace: &straddleacct.Workspace{
				BusinessName:  "Acme Inc",
				WorkspaceType: straddleacct.WorkspaceDirect,
				AccountID:     "acct_01",
			},
		}); err != nil {
			t.Fatal(err)
		}

		statusOut, _, err = runAuthCmdForTest(t, cfgPath, []string{"auth", "status", "--json"}, "")
		if err != nil {
			t.Fatalf("sandbox status: %v", err)
		}
		var sbStatus map[string]any
		if err := json.Unmarshal([]byte(statusOut), &sbStatus); err != nil {
			t.Fatal(err)
		}
		if sbStatus["authenticated"] != true || sbStatus["source"] != "config" || sbStatus["environment"] != "sandbox" {
			t.Fatalf("unexpected sandbox status: %+v", sbStatus)
		}
		envs := sbStatus["environments_configured"].([]any)
		if !reflect.DeepEqual(envs, []any{"sandbox", "production"}) {
			t.Fatalf("environments_configured = %v, want [sandbox production]", envs)
		}
		ws := sbStatus["workspace"].(map[string]any)
		if ws["business_name"] != "Acme Inc" || ws["workspace_type"] != "direct" || ws["account_id"] != "acct_01" {
			t.Fatalf("unexpected workspace: %+v", ws)
		}
		if orgID, ok := ws["organization_id"]; !ok || orgID != nil {
			t.Fatalf("organization_id = (%v, %v), want (nil, true)", orgID, ok)
		}
		if platID, ok := ws["platform_id"]; !ok || platID != nil {
			t.Fatalf("platform_id = (%v, %v), want (nil, true)", platID, ok)
		}
		if strings.Contains(statusOut, sandboxJWT) || strings.Contains(statusOut, prodJWT) {
			t.Fatalf("auth status leaked API key: %s", statusOut)
		}

		for _, format := range []string{"--json", "--json=false"} {
			out, _, err := runAuthCmdForTest(t, cfgPath, []string{"auth", "status", "--env", "production", format}, "")
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(out, `"workspace"`) || strings.Contains(out, "Workspace:") || strings.Contains(out, "Acme Inc") {
				t.Errorf("production status %s included the Sandbox workspace", format)
			}
		}

		// Scoped logout clears only production slot, keeping sandbox.
		if _, _, err := runAuthCmdForTest(t, cfgPath, []string{"auth", "logout", "--env", "production", "--json"}, ""); err != nil {
			t.Fatalf("logout production: %v", err)
		}
		if _, _, err := runAuthCmdForTest(t, cfgPath, []string{"auth", "status", "--json"}, ""); err != nil {
			t.Fatalf("sandbox should remain authenticated after production logout: %v", err)
		}
		if _, _, err := runAuthCmdForTest(t, cfgPath, []string{"auth", "status", "--env", "production", "--json"}, ""); ExitCode(err) != 4 {
			t.Fatalf("production should be unauthenticated after scoped logout: %v", err)
		}
	})

	t.Run("rejects cross-environment key on set-token both directions (exit 10)", func(t *testing.T) {
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "config.toml")

		_, _, err := runAuthCmdForTest(t, cfgPath, []string{"auth", "set-token", "--stdin"}, prodJWT)
		if ExitCode(err) != 10 || !strings.Contains(err.Error(), "--env production") {
			t.Fatalf("prod key in sandbox: exit=%d err=%v, want exit 10 with --env production hint", ExitCode(err), err)
		}

		_, _, err = runAuthCmdForTest(t, cfgPath, []string{"auth", "set-token", "--env", "production", "--stdin"}, sandboxJWT)
		if ExitCode(err) != 10 || !strings.Contains(err.Error(), "--env sandbox") {
			t.Fatalf("sandbox key in prod: exit=%d err=%v, want exit 10 with --env sandbox hint", ExitCode(err), err)
		}
	})

	t.Run("empty --env cannot log out of inherited production", func(t *testing.T) {
		t.Setenv("STRADDLE_ENVIRONMENT", "production")
		path := filepath.Join(t.TempDir(), "config.toml")
		if _, _, err := runAuthCmdForTest(t, path, []string{"auth", "set-token", "--stdin"}, prodJWT); err != nil {
			t.Fatal(err)
		}
		_, _, err := runAuthCmdForTest(t, path, []string{"auth", "logout", "--env", ""}, "")
		if ExitCode(err) != 2 {
			t.Errorf("empty --env exit = %d, want 2", ExitCode(err))
		}
		if _, _, err := runAuthCmdForTest(t, path, []string{"auth", "status", "--env", "production"}, ""); err != nil {
			t.Errorf("production credential lost: %v", err)
		}
	})

	t.Run("config and platform context cannot overwrite each other", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "platform.toml")
		original := "[environments.production]\napi_key = '" + prodJWT + "'\n"
		if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
			t.Fatal(err)
		}
		_, _, err := runAuthCmdForTest(t, path, []string{"setup", "--config", path, "--type", "saas"}, "")
		if ExitCode(err) != 10 {
			t.Errorf("overlapping config paths exit = %d, want 10", ExitCode(err))
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != original {
			t.Error("setup replaced the credential file")
		}
	})

	t.Run("rejects invalid --env and STRADDLE_ENVIRONMENT with exit 2", func(t *testing.T) {
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "config.toml")

		_, _, err := runAuthCmdForTest(t, cfgPath, []string{"auth", "status", "--env", "staging"}, "")
		if ExitCode(err) != 2 {
			t.Fatalf("invalid --env exit = %d (%v), want 2", ExitCode(err), err)
		}

		t.Setenv("STRADDLE_ENVIRONMENT", "staging")
		_, _, err = runAuthCmdForTest(t, cfgPath, []string{"auth", "status"}, "")
		if ExitCode(err) != 2 {
			t.Fatalf("invalid STRADDLE_ENVIRONMENT exit = %d (%v), want 2", ExitCode(err), err)
		}
	})

	t.Run("rejects mismatched STRADDLE_API_KEY at use time (exit 4)", func(t *testing.T) {
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "config.toml")

		t.Setenv("STRADDLE_CONFIG", cfgPath)
		t.Setenv("STRADDLE_PLATFORM_CONFIG", filepath.Join(dir, "platform.toml"))
		t.Setenv("STRADDLE_ENVIRONMENT", "")
		t.Setenv("STRADDLE_API_KEY", prodJWT)

		cmd := RootCmd()
		var out, errOut strings.Builder
		cmd.SetOut(&out)
		cmd.SetErr(&errOut)
		cmd.SetArgs([]string{"auth", "status", "--json"})
		err := cmd.Execute()
		if ExitCode(err) != 4 {
			t.Fatalf("mismatched STRADDLE_API_KEY exit = %d (%v), want 4", ExitCode(err), err)
		}
		var env map[string]any
		if uerr := json.Unmarshal([]byte(out.String()), &env); uerr != nil {
			t.Fatalf("decode json: %v\n%s", uerr, out.String())
		}
		if env["authenticated"] != false {
			t.Fatalf("authenticated = %v, want false on mismatch", env["authenticated"])
		}
		if strings.Contains(out.String(), prodJWT) || strings.Contains(err.Error(), prodJWT) {
			t.Fatalf("mismatch error leaked JWT")
		}
	})

	t.Run("saved template_vars.environment = production does not select production", func(t *testing.T) {
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "config.toml")
		content := "[template_vars]\nenvironment = 'production'\n[environments.production]\napi_key = '" + prodJWT + "'\n"
		if err := os.WriteFile(cfgPath, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}

		statusOut, _, err := runAuthCmdForTest(t, cfgPath, []string{"auth", "status", "--json"}, "")
		if ExitCode(err) != 4 {
			t.Fatalf("exit = %d (%v), want 4 (sandbox default has no key)", ExitCode(err), err)
		}
		var env map[string]any
		if uerr := json.Unmarshal([]byte(statusOut), &env); uerr != nil {
			t.Fatal(uerr)
		}
		if env["environment"] != "sandbox" {
			t.Fatalf("environment = %v, want sandbox", env["environment"])
		}
	})
}
