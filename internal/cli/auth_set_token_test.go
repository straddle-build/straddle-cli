// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func runAuthCmdForTest(t *testing.T, configPath string, args []string, stdin string) (string, string, error) {
	t.Helper()
	t.Setenv("STRADDLE_CONFIG", configPath)
	t.Setenv("STRADDLE_PLATFORM_CONFIG", filepath.Join(filepath.Dir(configPath), "platform.toml"))
	t.Setenv("STRADDLE_API_KEY", "")
	t.Setenv("STRADDLE_BASE_URL", "")
	t.Setenv("STRADDLE_VERIFY", "")
	t.Setenv("STRADDLE_VERIFY_LIVE_HTTP", "")

	cmd := RootCmd()
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetIn(strings.NewReader(stdin))
	cmd.SetArgs(args)
	err := cmd.Execute()
	return stdout.String(), stderr.String(), err
}

func TestAuthSetTokenStdinMatchesPositional(t *testing.T) {
	const token = "sk_test_synthetic_token_value"

	posDir := t.TempDir()
	posConfig := filepath.Join(posDir, "config.toml")
	posOut, _, err := runAuthCmdForTest(t, posConfig, []string{"auth", "set-token", token}, "")
	if err != nil {
		t.Fatalf("positional set-token failed: %v", err)
	}
	wantBytes, err := os.ReadFile(posConfig)
	if err != nil {
		t.Fatalf("read positional config: %v", err)
	}
	if !strings.Contains(posOut, "Token saved to "+posConfig) {
		t.Fatalf("unexpected positional stdout: %q", posOut)
	}

	cases := []struct {
		name  string
		stdin string
	}{
		{name: "exact token without newline", stdin: token},
		{name: "single LF", stdin: token + "\n"},
		{name: "CRLF", stdin: token + "\r\n"},
		{name: "multiple trailing newlines", stdin: token + "\n\n"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cfgPath := filepath.Join(dir, "config.toml")

			out, _, err := runAuthCmdForTest(t, cfgPath, []string{"auth", "set-token", "--stdin"}, tc.stdin)
			if err != nil {
				t.Fatalf("set-token --stdin failed: %v", err)
			}
			if !strings.Contains(out, "Token saved to "+cfgPath) {
				t.Fatalf("unexpected stdin stdout: %q", out)
			}
			assertConfigMode0600(t, cfgPath, "after set-token --stdin")

			gotBytes, err := os.ReadFile(cfgPath)
			if err != nil {
				t.Fatalf("read stdin config: %v", err)
			}
			if !bytes.Equal(gotBytes, wantBytes) {
				t.Fatalf("config bytes differ from positional save.\nwant:\n%s\ngot:\n%s", wantBytes, gotBytes)
			}

			statusOut, _, err := runAuthCmdForTest(t, cfgPath, []string{"auth", "status", "--json"}, "")
			if err != nil {
				t.Fatalf("auth status --json after set-token --stdin failed: %v", err)
			}
			var status map[string]any
			if err := json.Unmarshal([]byte(statusOut), &status); err != nil {
				t.Fatalf("decode auth status json: %v\nraw: %s", err, statusOut)
			}
			if status["authenticated"] != true {
				t.Fatalf("status authenticated = %v, want true", status["authenticated"])
			}
		})
	}
}

func TestAuthSetTokenStdinJSONAndMaxBound(t *testing.T) {
	t.Run("json output via stdin", func(t *testing.T) {
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "config.toml")

		out, _, err := runAuthCmdForTest(t, cfgPath, []string{"auth", "set-token", "--stdin", "--json"}, "sk_test_json\n")
		if err != nil {
			t.Fatalf("auth set-token --stdin --json failed: %v", err)
		}
		var env map[string]any
		if err := json.Unmarshal([]byte(out), &env); err != nil {
			t.Fatalf("decode json: %v\nraw: %s", err, out)
		}
		if env["saved"] != true {
			t.Fatalf("saved = %v, want true", env["saved"])
		}
		if env["config_path"] != cfgPath {
			t.Fatalf("config_path = %v, want %q", env["config_path"], cfgPath)
		}
	})

	t.Run("accepts exact 64 KiB token", func(t *testing.T) {
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "config.toml")
		exactMax := strings.Repeat("k", 64<<10)

		if _, _, err := runAuthCmdForTest(t, cfgPath, []string{"auth", "set-token", "--stdin"}, exactMax); err != nil {
			t.Fatalf("expected 64 KiB token to succeed, got: %v", err)
		}
		data, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatalf("read config: %v", err)
		}
		if !bytes.Contains(data, []byte(exactMax)) {
			t.Fatal("saved config missing 64 KiB token")
		}
	})
}

func TestAuthSetTokenRejectsInvalidInputs(t *testing.T) {
	cases := []struct {
		name    string
		args    []string
		stdin   string
		wantSub string
	}{
		{
			name:    "missing argument and no stdin flag",
			args:    []string{"auth", "set-token"},
			wantSub: "--stdin",
		},
		{
			name:    "conflicting positional argument and stdin flag",
			args:    []string{"auth", "set-token", "sk_test_arg", "--stdin"},
			stdin:   "sk_test_stdin\n",
			wantSub: "both",
		},
		{
			name:    "too many positional arguments",
			args:    []string{"auth", "set-token", "sk_one", "sk_two"},
			wantSub: "at most 1",
		},
		{
			name:    "empty positional argument",
			args:    []string{"auth", "set-token", ""},
			wantSub: "empty",
		},
		{
			name:    "whitespace-only positional argument",
			args:    []string{"auth", "set-token", "   \t"},
			wantSub: "empty",
		},
		{
			name:    "stdin empty",
			args:    []string{"auth", "set-token", "--stdin"},
			stdin:   "",
			wantSub: "empty",
		},
		{
			name:    "stdin newline only",
			args:    []string{"auth", "set-token", "--stdin"},
			stdin:   "\n",
			wantSub: "empty",
		},
		{
			name:    "stdin crlf only",
			args:    []string{"auth", "set-token", "--stdin"},
			stdin:   "\r\n",
			wantSub: "empty",
		},
		{
			name:    "stdin whitespace only",
			args:    []string{"auth", "set-token", "--stdin"},
			stdin:   "  \t \n",
			wantSub: "empty",
		},
		{
			name:    "stdin exceeds 64 KiB bound",
			args:    []string{"auth", "set-token", "--stdin"},
			stdin:   strings.Repeat("x", (64<<10)+1),
			wantSub: "64 KiB",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cfgPath := filepath.Join(dir, "config.toml")
			sentinel := "base_url = \"https://sandbox.straddle.com\"\n"
			if err := os.WriteFile(cfgPath, []byte(sentinel), 0o600); err != nil {
				t.Fatalf("seed config: %v", err)
			}

			_, _, err := runAuthCmdForTest(t, cfgPath, tc.args, tc.stdin)
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			if got := ExitCode(err); got != 2 {
				t.Fatalf("ExitCode = %d, want 2 (usage error); err = %v", got, err)
			}
			if !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(tc.wantSub)) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantSub)
			}

			gotBytes, readErr := os.ReadFile(cfgPath)
			if readErr != nil {
				t.Fatalf("read config after rejected input: %v", readErr)
			}
			if string(gotBytes) != sentinel {
				t.Fatalf("rejected input modified config.\nwant:\n%s\ngot:\n%s", sentinel, gotBytes)
			}
		})
	}
}

func TestAuthSetTokenHelpShowsStdinAndBound(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")

	out, _, err := runAuthCmdForTest(t, cfgPath, []string{"auth", "set-token", "--help"}, "")
	if err != nil {
		t.Fatalf("auth set-token --help failed: %v", err)
	}
	for _, want := range []string{"--stdin", "64 KiB", "| straddle auth set-token --stdin"} {
		if !strings.Contains(out, want) {
			t.Fatalf("help output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "YOUR_TOKEN_HERE") {
		t.Fatalf("help output still shows literal token example:\n%s", out)
	}
}

func TestAuthSetupAndStatusHintsUseStdin(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")

	setupOut, _, err := runAuthCmdForTest(t, cfgPath, []string{"auth", "setup"}, "")
	if err != nil {
		t.Fatalf("auth setup failed: %v", err)
	}
	if !strings.Contains(setupOut, "straddle auth set-token --stdin") {
		t.Fatalf("auth setup hint missing --stdin:\n%s", setupOut)
	}
	if strings.Contains(setupOut, "straddle auth set-token <token>") {
		t.Fatalf("auth setup hint still shows positional <token>:\n%s", setupOut)
	}

	statusOut, _, err := runAuthCmdForTest(t, cfgPath, []string{"auth", "status"}, "")
	if err == nil {
		t.Fatal("expected auth status without credentials to fail")
	}
	if !strings.Contains(statusOut, "straddle auth set-token --stdin") {
		t.Fatalf("auth status hint missing --stdin:\n%s", statusOut)
	}
	if strings.Contains(statusOut, "straddle auth set-token <token>") {
		t.Fatalf("auth status hint still shows positional <token>:\n%s", statusOut)
	}
}
