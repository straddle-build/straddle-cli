// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/straddle-build/straddle-cli/internal/config"
	"github.com/straddle-build/straddle-cli/internal/straddleacct"
)

func withAuthLoginTestSeams(t *testing.T, isTTY, hasBrowser bool, opener func(string) error) {
	t.Helper()
	origOpener := authLoginBrowserOpener
	origTTY := authLoginStdinIsTTY
	origHasBrowser := authLoginHasBrowserFunc

	authLoginStdinIsTTY = func(io.Reader) bool { return isTTY }
	authLoginHasBrowserFunc = func() bool { return hasBrowser }
	if opener != nil {
		authLoginBrowserOpener = opener
	}
	t.Cleanup(func() {
		authLoginBrowserOpener = origOpener
		authLoginStdinIsTTY = origTTY
		authLoginHasBrowserFunc = origHasBrowser
	})
}

func TestAuthLoginDryRunSkipsExchange(t *testing.T) {
	t.Setenv("CI", "")
	t.Setenv("STRADDLE_ENVIRONMENT", "")
	withAuthLoginTestSeams(t, true, false, nil)
	dashboard := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("dry run contacted Dashboard")
	}))
	defer dashboard.Close()
	t.Setenv("STRADDLE_DASHBOARD_URL", dashboard.URL)
	path := filepath.Join(t.TempDir(), "config.toml")
	out, _, err := runAuthCmdForTest(t, path, []string{"auth", "login", "--dry-run", "--paste"}, "one-shot\n")
	if err != nil || !strings.Contains(out, dashboard.URL+"/cli/connect") {
		t.Fatalf("login preview = %q, %v", out, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Error("dry run created a credential file")
	}
}

func TestAuthLoginLoopbackSuccess(t *testing.T) {
	sandboxJWT := makeCLITestJWT(t, "sandbox")
	var capturedChallenge string
	var capturedCode string

	dashboard := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/cli/exchange" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Origin") != "" || r.Header.Get("Cookie") != "" {
			t.Errorf("unexpected Origin/Cookie headers on exchange request")
		}
		var req struct {
			Code         string `json:"code"`
			CodeVerifier string `json:"code_verifier"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode exchange body: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		sum := sha256.Sum256([]byte(req.CodeVerifier))
		gotChallenge := base64.RawURLEncoding.EncodeToString(sum[:])
		if req.Code != capturedCode || gotChallenge != capturedChallenge {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"code":   "VALIDATION",
				"title":  "Invalid exchange code",
				"detail": "This code is invalid or has expired. Run straddle auth login again.",
			})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"api_key":     sandboxJWT,
			"api_key_id":  "key_01",
			"environment": "sandbox",
			"workspace": map[string]any{
				"business_name":   "Acme Inc",
				"workspace_type":  "direct",
				"organization_id": "org_01",
				"account_id":      "acct_01",
				"platform_id":     nil,
			},
		})
	}))
	defer dashboard.Close()

	t.Setenv("STRADDLE_DASHBOARD_URL", dashboard.URL)
	t.Setenv("CI", "")
	t.Setenv("SSH_CONNECTION", "")
	t.Setenv("SSH_TTY", "")

	withAuthLoginTestSeams(t, true, true, func(rawURL string) error {
		u, err := url.Parse(rawURL)
		if err != nil {
			return err
		}
		q := u.Query()
		if q.Get("mode") != "" {
			t.Errorf("loopback connect URL must omit mode, got %q", q.Get("mode"))
		}
		if q.Get("code_challenge_method") != "S256" || len(q.Get("code_challenge")) != 43 {
			t.Errorf("unexpected PKCE params: %v", q)
		}
		capturedChallenge = q.Get("code_challenge")
		capturedCode = "jwe.compact.test.code.value"

		redirectURI := q.Get("redirect_uri")
		state := q.Get("state")
		go func() {
			cbURL := redirectURI + "?code=" + url.QueryEscape(capturedCode) + "&state=" + url.QueryEscape(state)
			resp, err := http.Get(cbURL) //nolint:gosec // local test callback
			if err == nil {
				_ = resp.Body.Close()
			}
		}()
		return nil
	})

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	out, errOut, err := runAuthCmdForTest(t, cfgPath, []string{"auth", "login", "--json"}, "")
	if err != nil {
		t.Fatalf("auth login failed: %v\nstderr: %s", err, errOut)
	}
	if strings.Contains(out, sandboxJWT) || strings.Contains(errOut, sandboxJWT) {
		t.Fatalf("auth login leaked API key in output")
	}

	var resp map[string]any
	if err := json.Unmarshal([]byte(out), &resp); err != nil {
		t.Fatalf("decode json: %v\n%s", err, out)
	}
	if resp["saved"] != true || resp["environment"] != "sandbox" {
		t.Fatalf("unexpected login json: %+v", resp)
	}

	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := cfg.SavedKeyForEnvironment(config.EnvSandbox); err != nil || got != sandboxJWT {
		t.Fatalf("saved sandbox key = (%q, %v), want sandboxJWT", got, err)
	}
	plat, err := straddleacct.LoadContextForConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if plat.IntegrationType != straddleacct.TypeAccount || plat.Workspace == nil || plat.Workspace.BusinessName != "Acme Inc" || plat.Workspace.AccountID != "acct_01" {
		t.Fatalf("unexpected platform.toml context: %+v", plat)
	}
}

func TestAuthLoginPreservesProductionSettings(t *testing.T) {
	t.Setenv("CI", "")
	t.Setenv("STRADDLE_ENVIRONMENT", "")
	t.Setenv("STRADDLE_PLATFORM_CONFIG", "")
	withAuthLoginTestSeams(t, true, false, nil)
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := straddleacct.SaveContextForConfig(path, straddleacct.Context{
		IntegrationType: straddleacct.TypeSaaS,
		CurrentAccount:  "acct_existing",
	}); err != nil {
		t.Fatal(err)
	}
	sandbox := makeCLITestJWT(t, "sandbox")
	production := makeCLITestJWT(t, "production")
	dashboard := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// Another terminal saves a Production credential during browser approval.
		if err := os.WriteFile(path, []byte("[environments.production]\napi_key = '"+production+"'\n"), 0o600); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"api_key": sandbox, "environment": "sandbox",
			"workspace": map[string]string{"workspace_type": "direct", "account_id": "acct_sandbox"},
		})
	}))
	defer dashboard.Close()
	t.Setenv("STRADDLE_DASHBOARD_URL", dashboard.URL)
	_, stderr, err := runAuthCmdForTest(t, path, []string{"auth", "login", "--paste"}, "one-shot\n")
	if err != nil {
		t.Fatal(err)
	}
	platform, err := straddleacct.LoadContextForConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if platform.IntegrationType != straddleacct.TypeSaaS || platform.CurrentAccount != "acct_existing" ||
		platform.Workspace == nil || platform.Workspace.AccountID != "acct_sandbox" {
		t.Errorf("expected existing SaaS policy and new Sandbox workspace, got %+v", platform)
	}
	if !strings.Contains(stderr, "keeping integration_type saas") {
		t.Error("missing warning about the shared integration type")
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Environments["production"].APIKey != production || cfg.Environments["sandbox"].APIKey != sandbox {
		t.Error("login did not preserve both saved credentials")
	}
}

func TestAuthLoginPasteModeSuccess(t *testing.T) {
	sandboxJWT := makeCLITestJWT(t, "sandbox")
	const pastedCode = "jwe.pasted.one.shot.code"

	dashboard := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Code         string `json:"code"`
			CodeVerifier string `json:"code_verifier"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if req.Code != pastedCode || len(req.CodeVerifier) != 43 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"api_key":     sandboxJWT,
			"api_key_id":  "key_02",
			"environment": "sandbox",
			"workspace": map[string]any{
				"business_name":   "Platform Co",
				"workspace_type":  "saas",
				"organization_id": nil,
				"account_id":      nil,
				"platform_id":     "plat_01",
			},
		})
	}))
	defer dashboard.Close()

	t.Setenv("STRADDLE_DASHBOARD_URL", dashboard.URL)
	t.Setenv("CI", "")
	withAuthLoginTestSeams(t, true, false, func(string) error {
		t.Error("paste mode should not invoke browser opener")
		return nil
	})

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	out, errOut, err := runAuthCmdForTest(t, cfgPath, []string{"auth", "login", "--paste"}, pastedCode+"\n")
	if err != nil {
		t.Fatalf("paste login failed: %v\nstderr: %s", err, errOut)
	}
	if !strings.Contains(errOut, "mode=paste") || strings.Contains(errOut, "redirect_uri=") || strings.Contains(errOut, "state=") {
		t.Fatalf("paste URL violated contract: %s", errOut)
	}
	if !strings.Contains(out, "Logged in to Sandbox as Platform Co (saas)") {
		t.Fatalf("unexpected stdout: %s", out)
	}
	plat, err := straddleacct.LoadContextForConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if plat.IntegrationType != straddleacct.TypeSaaS || plat.Workspace == nil || plat.Workspace.PlatformID != "plat_01" {
		t.Fatalf("unexpected platform context: %+v", plat)
	}
}

func TestAuthLoginFailureModesLeaveTOMLsByteIdentical(t *testing.T) {
	prodJWT := makeCLITestJWT(t, "production")

	seedBothTOMLs := func(t *testing.T) (cfgPath, platPath string, cfgOrig, platOrig []byte) {
		t.Helper()
		dir := t.TempDir()
		cfgPath = filepath.Join(dir, "config.toml")
		platPath = filepath.Join(dir, "platform.toml")
		cfgOrig = []byte("base_url = 'https://sandbox.straddle.com'\n")
		platOrig = []byte("integration_type = 'account'\n")
		if err := os.WriteFile(cfgPath, cfgOrig, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(platPath, platOrig, 0o600); err != nil {
			t.Fatal(err)
		}
		return cfgPath, platPath, cfgOrig, platOrig
	}

	assertUnchanged := func(t *testing.T, cfgPath, platPath string, cfgOrig, platOrig []byte) {
		t.Helper()
		gotCfg, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		gotPlat, err := os.ReadFile(platPath)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(gotCfg, cfgOrig) {
			t.Fatalf("config.toml changed on failed login:\nwant: %q\ngot:  %q", cfgOrig, gotCfg)
		}
		if !bytes.Equal(gotPlat, platOrig) {
			t.Fatalf("platform.toml changed on failed login:\nwant: %q\ngot:  %q", platOrig, gotPlat)
		}
	}

	t.Run("access_denied callback exits 4 and leaves TOMLs byte-identical", func(t *testing.T) {
		cfgPath, platPath, cfgOrig, platOrig := seedBothTOMLs(t)
		t.Setenv("STRADDLE_DASHBOARD_URL", "http://127.0.0.1:19999")
		t.Setenv("CI", "")
		t.Setenv("SSH_CONNECTION", "")
		t.Setenv("SSH_TTY", "")

		withAuthLoginTestSeams(t, true, true, func(rawURL string) error {
			u, _ := url.Parse(rawURL)
			cb := u.Query().Get("redirect_uri") + "?error=access_denied&state=" + url.QueryEscape(u.Query().Get("state"))
			go func() {
				resp, err := http.Get(cb) //nolint:gosec // local test callback
				if err == nil {
					_ = resp.Body.Close()
				}
			}()
			return nil
		})

		_, _, err := runAuthCmdForTest(t, cfgPath, []string{"auth", "login"}, "")
		if ExitCode(err) != 4 {
			t.Fatalf("access_denied exit = %d (%v), want 4", ExitCode(err), err)
		}
		assertUnchanged(t, cfgPath, platPath, cfgOrig, platOrig)
	})

	t.Run("state mismatch exits 4 and leaves TOMLs byte-identical", func(t *testing.T) {
		cfgPath, platPath, cfgOrig, platOrig := seedBothTOMLs(t)
		t.Setenv("STRADDLE_DASHBOARD_URL", "http://127.0.0.1:19999")
		t.Setenv("CI", "")
		t.Setenv("SSH_CONNECTION", "")
		t.Setenv("SSH_TTY", "")

		withAuthLoginTestSeams(t, true, true, func(rawURL string) error {
			u, _ := url.Parse(rawURL)
			cb := u.Query().Get("redirect_uri") + "?code=abc&state=wrong-state-value-123456"
			go func() {
				resp, err := http.Get(cb) //nolint:gosec // local test callback
				if err == nil {
					_ = resp.Body.Close()
				}
			}()
			return nil
		})

		_, _, err := runAuthCmdForTest(t, cfgPath, []string{"auth", "login"}, "")
		if ExitCode(err) != 4 {
			t.Fatalf("state mismatch exit = %d (%v), want 4", ExitCode(err), err)
		}
		assertUnchanged(t, cfgPath, platPath, cfgOrig, platOrig)
	})

	t.Run("timeout exits 4 and leaves TOMLs byte-identical", func(t *testing.T) {
		cfgPath, platPath, cfgOrig, platOrig := seedBothTOMLs(t)
		t.Setenv("STRADDLE_DASHBOARD_URL", "http://127.0.0.1:19999")
		t.Setenv("CI", "")
		t.Setenv("SSH_CONNECTION", "")
		t.Setenv("SSH_TTY", "")

		withAuthLoginTestSeams(t, true, true, func(string) error { return nil })

		_, _, err := runAuthCmdForTest(t, cfgPath, []string{"auth", "login", "--wait", "50ms"}, "")
		if ExitCode(err) != 4 {
			t.Fatalf("timeout exit = %d (%v), want 4", ExitCode(err), err)
		}
		assertUnchanged(t, cfgPath, platPath, cfgOrig, platOrig)
	})

	t.Run("exchange returning production JWT is rejected and leaves TOMLs byte-identical", func(t *testing.T) {
		cfgPath, platPath, cfgOrig, platOrig := seedBothTOMLs(t)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"api_key":     prodJWT,
				"api_key_id":  "key_bad",
				"environment": "sandbox",
			})
		}))
		defer srv.Close()

		t.Setenv("STRADDLE_DASHBOARD_URL", srv.URL)
		t.Setenv("CI", "")
		withAuthLoginTestSeams(t, true, false, nil)

		_, _, err := runAuthCmdForTest(t, cfgPath, []string{"auth", "login", "--paste"}, "some-code\n")
		if ExitCode(err) != 4 {
			t.Fatalf("prod JWT in exchange exit = %d (%v), want 4", ExitCode(err), err)
		}
		assertUnchanged(t, cfgPath, platPath, cfgOrig, platOrig)
	})

	t.Run("exchange 500 exits 5 and leaves TOMLs byte-identical", func(t *testing.T) {
		cfgPath, platPath, cfgOrig, platOrig := seedBothTOMLs(t)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer srv.Close()

		t.Setenv("STRADDLE_DASHBOARD_URL", srv.URL)
		t.Setenv("CI", "")
		withAuthLoginTestSeams(t, true, false, nil)

		_, _, err := runAuthCmdForTest(t, cfgPath, []string{"auth", "login", "--paste"}, "some-code\n")
		if ExitCode(err) != 5 {
			t.Fatalf("exchange 500 exit = %d (%v), want 5", ExitCode(err), err)
		}
		assertUnchanged(t, cfgPath, platPath, cfgOrig, platOrig)
	})

	t.Run("exchange 400 invalid/expired code exits 4 and leaves TOMLs byte-identical", func(t *testing.T) {
		cfgPath, platPath, cfgOrig, platOrig := seedBothTOMLs(t)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"code":   "VALIDATION",
				"title":  "Invalid exchange code",
				"detail": "This code is invalid or has expired. Run straddle auth login again.",
			})
		}))
		defer srv.Close()

		t.Setenv("STRADDLE_DASHBOARD_URL", srv.URL)
		t.Setenv("CI", "")
		withAuthLoginTestSeams(t, true, false, nil)

		_, _, err := runAuthCmdForTest(t, cfgPath, []string{"auth", "login", "--paste"}, "expired-code\n")
		if ExitCode(err) != 4 || !strings.Contains(err.Error(), "Invalid exchange code") {
			t.Fatalf("exchange 400 exit=%d err=%v, want 4 with Invalid exchange code", ExitCode(err), err)
		}
		assertUnchanged(t, cfgPath, platPath, cfgOrig, platOrig)
	})

	t.Run("SSH_CONNECTION triggers paste mode, CI=0/false stay interactive, and current_account is preserved", func(t *testing.T) {
		sandboxJWT := makeCLITestJWT(t, "sandbox")
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"api_key":     sandboxJWT,
				"api_key_id":  "key_03",
				"environment": "sandbox",
				"workspace": map[string]any{
					"business_name":   "Market Co",
					"workspace_type":  "marketplace",
					"organization_id": nil,
					"account_id":      nil,
					"platform_id":     "plat_mkt",
				},
			})
		}))
		defer srv.Close()

		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "config.toml")
		if err := straddleacct.SaveContextForConfig(cfgPath, straddleacct.Context{
			CurrentAccount: "acct_existing",
		}); err != nil {
			t.Fatal(err)
		}

		for _, ciVal := range []string{"0", "false"} {
			t.Setenv("CI", ciVal)
			t.Setenv("SSH_CONNECTION", "10.0.0.1 12345 10.0.0.2 22")
			t.Setenv("STRADDLE_DASHBOARD_URL", srv.URL)
			withAuthLoginTestSeams(t, true, true, func(string) error {
				t.Fatal("SSH_CONNECTION should use paste mode without launching browser")
				return nil
			})
			_, errOut, err := runAuthCmdForTest(t, cfgPath, []string{"auth", "login"}, "pasted-ssh-code\n")
			if err != nil {
				t.Fatalf("CI=%q SSH paste login failed: %v\n%s", ciVal, err, errOut)
			}
			if !strings.Contains(errOut, "mode=paste") {
				t.Fatalf("expected mode=paste under SSH_CONNECTION, got stderr: %s", errOut)
			}
		}
		plat, err := straddleacct.LoadContextForConfig(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		if plat.IntegrationType != straddleacct.TypeMarketplace || plat.CurrentAccount != "acct_existing" {
			t.Fatalf("platform context = %+v, want marketplace + preserved acct_existing", plat)
		}
	})
}

func TestAuthLoginGuardsAndDashboardURLValidation(t *testing.T) {
	t.Run("--env production exits 2", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "config.toml")
		_, _, err := runAuthCmdForTest(t, cfgPath, []string{"auth", "login", "--env", "production"}, "")
		if ExitCode(err) != 2 {
			t.Fatalf("--env production exit = %d (%v), want 2", ExitCode(err), err)
		}
	})

	t.Run("non-interactive guards exit 4 without opening browser or sockets", func(t *testing.T) {
		cases := []struct {
			name  string
			args  []string
			ciEnv string
			isTTY bool
		}{
			{name: "--no-input", args: []string{"auth", "login", "--no-input"}, isTTY: true},
			{name: "--ci", args: []string{"auth", "login", "--ci"}, isTTY: true},
			{name: "--agent", args: []string{"auth", "login", "--agent"}, isTTY: true},
			{name: "CI=1", args: []string{"auth", "login"}, ciEnv: "1", isTTY: true},
			{name: "CI=true", args: []string{"auth", "login"}, ciEnv: "true", isTTY: true},
			{name: "non-TTY stdin", args: []string{"auth", "login"}, isTTY: false},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Setenv("CI", tc.ciEnv)
				browserCalled := false
				withAuthLoginTestSeams(t, tc.isTTY, true, func(string) error {
					browserCalled = true
					return nil
				})
				cfgPath := filepath.Join(t.TempDir(), "config.toml")
				_, _, err := runAuthCmdForTest(t, cfgPath, tc.args, "")
				if ExitCode(err) != 4 {
					t.Fatalf("exit = %d (%v), want 4", ExitCode(err), err)
				}
				if !strings.Contains(err.Error(), "STRADDLE_API_KEY") {
					t.Fatalf("expected STRADDLE_API_KEY instructions in error, got: %v", err)
				}
				if browserCalled {
					t.Fatal("non-interactive login opened browser")
				}
			})
		}
	})

	t.Run("rejects insecure or malformed STRADDLE_DASHBOARD_URL (exit 10)", func(t *testing.T) {
		badURLs := []string{
			"http://dashboard.straddle.com",
			"https://dashboard.straddle.com/some/path",
			"https://dashboard.straddle.com?foo=bar",
			"https://user:pass@dashboard.straddle.com",
			"ftp://dashboard.straddle.com",
		}
		for _, bad := range badURLs {
			t.Run(bad, func(t *testing.T) {
				t.Setenv("STRADDLE_DASHBOARD_URL", bad)
				t.Setenv("CI", "")
				withAuthLoginTestSeams(t, true, true, func(string) error {
					t.Fatal("browser should not open for invalid STRADDLE_DASHBOARD_URL")
					return nil
				})
				cfgPath := filepath.Join(t.TempDir(), "config.toml")
				_, _, err := runAuthCmdForTest(t, cfgPath, []string{"auth", "login", "--wait", time.Second.String()}, "")
				if ExitCode(err) != 10 {
					t.Fatalf("STRADDLE_DASHBOARD_URL=%q exit = %d (%v), want 10", bad, ExitCode(err), err)
				}
			})
		}
	})
}
