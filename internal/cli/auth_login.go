// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

package cli

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/mattn/go-isatty"
	"github.com/spf13/cobra"
	"github.com/straddle-build/straddle-cli/internal/client"
	"github.com/straddle-build/straddle-cli/internal/cliutil"
	"github.com/straddle-build/straddle-cli/internal/config"
	"github.com/straddle-build/straddle-cli/internal/straddleacct"
)

const (
	defaultDashboardURL      = "https://dashboard.straddle.com"
	authLoginDefaultWait     = 5 * time.Minute
	authLoginExchangeTimeout = 15 * time.Second
	authLoginMaxCodeBytes    = 16 * 1024
	authLoginMaxRespBytes    = 64 * 1024
)

// Test seams for hermetic unit tests. Production builds always use the defaults.
var (
	authLoginBrowserOpener  = openSetupURL
	authLoginStdinIsTTY     = defaultStdinIsTTY
	authLoginHasBrowserFunc = defaultHasBrowserOpener
)

func defaultStdinIsTTY(r io.Reader) bool {
	f, ok := r.(*os.File)
	return ok && isatty.IsTerminal(f.Fd())
}

func defaultHasBrowserOpener() bool {
	switch runtime.GOOS {
	case "darwin":
		_, err := exec.LookPath("open")
		return err == nil
	case "linux":
		_, err := exec.LookPath("xdg-open")
		return err == nil
	case "windows":
		_, err := exec.LookPath("rundll32")
		return err == nil
	default:
		return false
	}
}

func isTruthyCI(raw string) bool {
	v := strings.ToLower(strings.TrimSpace(raw))
	return v != "" && v != "false" && v != "0"
}

func resolveDashboardOrigin() (string, error) {
	raw := strings.TrimSpace(os.Getenv("STRADDLE_DASHBOARD_URL"))
	if raw == "" {
		return defaultDashboardURL, nil
	}
	if err := config.RequireSecureURL("STRADDLE_DASHBOARD_URL", raw); err != nil {
		return "", err
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("STRADDLE_DASHBOARD_URL is not a valid URL: %q", raw)
	}
	if u.User != nil {
		return "", errors.New("STRADDLE_DASHBOARD_URL must not contain userinfo")
	}
	if u.Path != "" && u.Path != "/" {
		return "", fmt.Errorf("STRADDLE_DASHBOARD_URL must be an origin without a path (got %q)", u.Path)
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("STRADDLE_DASHBOARD_URL must not contain a query string or fragment")
	}
	return u.Scheme + "://" + u.Host, nil
}

func generatePKCE() (verifier, challenge string, err error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", "", fmt.Errorf("generating PKCE verifier: %w", err)
	}
	verifier = base64.RawURLEncoding.EncodeToString(raw[:])
	sum := sha256.Sum256([]byte(verifier))
	challenge = base64.RawURLEncoding.EncodeToString(sum[:])
	return verifier, challenge, nil
}

func generateLoginState() (string, error) {
	var raw [24]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generating login state: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(raw[:]), nil
}

func newAuthLoginCmd(flags *rootFlags) *cobra.Command {
	var pasteMode bool
	var ciFlag bool
	var wait time.Duration

	cmd := &cobra.Command{
		Use:   "login",
		Short: "Log in to Straddle Sandbox via the browser",
		Long: `Authenticate the CLI to your Straddle Sandbox workspace via the browser
using OAuth PKCE (S256).

On headless or SSH sessions (or with --paste), the CLI prints a Dashboard URL
and prompts you to paste the one-shot code shown after approval.

Production keys are never provisioned through browser login; save a Production
key with 'straddle auth set-token --env production --stdin'.`,
		Example: `  straddle auth login
  straddle auth login --paste
  straddle auth login --wait 2m`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if wait <= 0 {
				return usageErr(errors.New("--wait must be positive"))
			}

			cfg, err := flags.loadConfig()
			if err != nil {
				return err
			}
			if cfg.Environment() != config.EnvSandbox {
				return usageErr(errors.New("auth login provisions Sandbox keys only; save a Production key with 'straddle auth set-token --env production --stdin'"))
			}

			explicitNonInteractive := flags.noInput || ciFlag || flags.agent || isTruthyCI(os.Getenv("CI"))
			if explicitNonInteractive {
				return nonInteractiveLoginErr()
			}

			if flags.dryRun || cliutil.IsVerifyEnv() {
				origin, err := resolveDashboardOrigin()
				if err != nil {
					return configErr(err)
				}
				fmt.Fprintf(cmd.OutOrStdout(), "would launch: %s/cli/connect\n", origin)
				return nil
			}

			if !authLoginStdinIsTTY(cmd.InOrStdin()) {
				return nonInteractiveLoginErr()
			}

			dashboardOrigin, err := resolveDashboardOrigin()
			if err != nil {
				return configErr(err)
			}

			verifier, challenge, err := generatePKCE()
			if err != nil {
				return err
			}

			usePaste := pasteMode || os.Getenv("SSH_CONNECTION") != "" || os.Getenv("SSH_TTY") != "" || !authLoginHasBrowserFunc()

			baseCtx := cmd.Context()
			if baseCtx == nil {
				baseCtx = context.Background()
			}
			sigCtx, stopSignals := signal.NotifyContext(baseCtx, os.Interrupt, syscall.SIGTERM)
			defer stopSignals()

			var code string
			if usePaste {
				code, err = runAuthLoginPaste(sigCtx, cmd, dashboardOrigin, challenge, wait)
			} else {
				code, err = runAuthLoginLoopback(sigCtx, cmd, dashboardOrigin, challenge, wait)
			}
			if err != nil {
				return err
			}

			exchangeResp, err := exchangeCLICode(sigCtx, dashboardOrigin, code, verifier)
			if err != nil {
				return err
			}

			// Browser approval can take minutes. Preserve credentials saved by
			// another command while this login was waiting.
			cfg, err = flags.loadConfig()
			if err != nil {
				return err
			}
			if err := cfg.SaveEnvironmentKey(config.EnvSandbox, exchangeResp.APIKey); err != nil {
				return configErr(fmt.Errorf("saving Sandbox key: %w", err))
			}

			var savedWS *straddleacct.Workspace
			if exchangeResp.Workspace != nil {
				platformCtx, err := straddleacct.LoadContextForConfig(flags.configPath)
				if err != nil {
					return configErr(err)
				}
				ws := &straddleacct.Workspace{
					BusinessName:   exchangeResp.Workspace.BusinessName,
					WorkspaceType:  exchangeResp.Workspace.WorkspaceType,
					OrganizationID: derefString(exchangeResp.Workspace.OrganizationID),
					AccountID:      derefString(exchangeResp.Workspace.AccountID),
					PlatformID:     derefString(exchangeResp.Workspace.PlatformID),
				}
				platformCtx.Workspace = ws
				if intType, ok := straddleacct.IntegrationTypeForWorkspace(ws.WorkspaceType); ok {
					// This policy also controls Production account headers.
					if platformCtx.IntegrationType == "" {
						platformCtx.IntegrationType = intType
					} else if platformCtx.IntegrationType != intType {
						fmt.Fprintf(cmd.ErrOrStderr(), "Sandbox workspace uses %s; keeping integration_type %s for both environments.\n", intType, platformCtx.IntegrationType)
					}
				}
				if err := straddleacct.SaveContextForConfig(flags.configPath, platformCtx); err != nil {
					return configErr(fmt.Errorf("saving workspace metadata: %w", err))
				}
				savedWS = ws
			}

			if flags.asJSON {
				out := map[string]any{
					"saved":       true,
					"environment": config.EnvSandbox,
					"config_path": cfg.Path,
				}
				if wsJSON := workspaceToJSON(savedWS); wsJSON != nil {
					out["workspace"] = wsJSON
				}
				return printWriteJSONFiltered(cmd.OutOrStdout(), out, flags)
			}

			w := cmd.OutOrStdout()
			if savedWS != nil && savedWS.BusinessName != "" {
				fmt.Fprintf(w, "Logged in to Sandbox as %s (%s)\n", savedWS.BusinessName, savedWS.WorkspaceType)
			} else {
				fmt.Fprintln(w, "Logged in to Sandbox")
			}
			fmt.Fprintf(w, "Credentials saved to %s\n", cfg.Path)
			return nil
		},
	}

	cmd.Flags().BoolVar(&pasteMode, "paste", false, "Use one-shot code paste mode instead of a local callback server")
	cmd.Flags().BoolVar(&ciFlag, "ci", false, "Disable interactive login and exit with STRADDLE_API_KEY instructions")
	cmd.Flags().DurationVar(&wait, "wait", authLoginDefaultWait, "Maximum time to wait for browser login")
	return cmd
}

func nonInteractiveLoginErr() error {
	return authErr(errors.New("no credentials configured; interactive login is disabled\nhint: export STRADDLE_API_KEY=<sandbox-key> (and STRADDLE_ENVIRONMENT=sandbox), or pipe one to 'straddle auth set-token --stdin'"))
}

func derefString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

type loopbackCallbackResult struct {
	code string
	err  error
}

func runAuthLoginLoopback(ctx context.Context, cmd *cobra.Command, dashboardOrigin, challenge string, wait time.Duration) (string, error) {
	state, err := generateLoginState()
	if err != nil {
		return "", err
	}

	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return "", fmt.Errorf("starting local login callback listener: %w", err)
	}
	defer ln.Close()

	tcpAddr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		return "", errors.New("unexpected listener address type")
	}
	redirectURI := fmt.Sprintf("http://127.0.0.1:%d/callback", tcpAddr.Port)

	q := url.Values{}
	q.Set("code_challenge", challenge)
	q.Set("code_challenge_method", "S256")
	q.Set("redirect_uri", redirectURI)
	q.Set("state", state)
	connectURL := dashboardOrigin + "/cli/connect?" + q.Encode()

	resultCh := make(chan loopbackCallbackResult, 1)
	var once sync.Once
	deliver := func(res loopbackCallbackResult) {
		once.Do(func() {
			resultCh <- res
		})
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/callback", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")

		params := r.URL.Query()
		gotState := params.Get("state")
		if subtle.ConstantTimeCompare([]byte(gotState), []byte(state)) != 1 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, "<!doctype html><html><body><p>Invalid login state. Return to your terminal and run straddle auth login again.</p></body></html>")
			deliver(loopbackCallbackResult{err: authErr(errors.New("login callback state mismatch; run 'straddle auth login' again"))})
			return
		}
		if errCode := strings.TrimSpace(params.Get("error")); errCode != "" {
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "<!doctype html><html><body><p>Login canceled. You can close this tab.</p></body></html>")
			deliver(loopbackCallbackResult{err: authErr(fmt.Errorf("login canceled in browser (%s)", errCode))})
			return
		}
		code := strings.TrimSpace(params.Get("code"))
		if code == "" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, "<!doctype html><html><body><p>Missing login code. Return to your terminal and run straddle auth login again.</p></body></html>")
			deliver(loopbackCallbackResult{err: authErr(errors.New("login callback did not include an exchange code"))})
			return
		}

		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "<!doctype html><html><body><h1>Straddle CLI</h1><p>You can close this tab and return to your terminal.</p></body></html>")
		deliver(loopbackCallbackResult{code: code})
	})

	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		_ = srv.Serve(ln)
	}()
	defer func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()

	errW := cmd.ErrOrStderr()
	fmt.Fprintf(errW, "Open this URL in your browser to log in to Straddle Sandbox:\n  %s\n", connectURL)
	if openErr := authLoginBrowserOpener(connectURL); openErr != nil {
		fmt.Fprintf(errW, "Could not open browser automatically (%v); open the URL above manually.\n", openErr)
	}

	timer := time.NewTimer(wait)
	defer timer.Stop()

	select {
	case res := <-resultCh:
		return res.code, res.err
	case <-ctx.Done():
		return "", &cliError{code: 130, err: errors.New("login canceled")}
	case <-timer.C:
		return "", authErr(fmt.Errorf("login timed out after %s; run 'straddle auth login' again", wait))
	}
}

func runAuthLoginPaste(ctx context.Context, cmd *cobra.Command, dashboardOrigin, challenge string, wait time.Duration) (string, error) {
	q := url.Values{}
	q.Set("mode", "paste")
	q.Set("code_challenge", challenge)
	q.Set("code_challenge_method", "S256")
	connectURL := dashboardOrigin + "/cli/connect?" + q.Encode()

	errW := cmd.ErrOrStderr()
	fmt.Fprintf(errW, "Open this URL in your browser to log in to Straddle Sandbox:\n  %s\n", connectURL)
	fmt.Fprint(errW, "Paste the code from your browser and press Enter: ")

	type lineRes struct {
		line string
		err  error
	}
	lineCh := make(chan lineRes, 1)
	go func() {
		reader := bufio.NewReader(io.LimitReader(cmd.InOrStdin(), authLoginMaxCodeBytes+1))
		line, err := reader.ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			lineCh <- lineRes{err: err}
			return
		}
		lineCh <- lineRes{line: line}
	}()

	timer := time.NewTimer(wait)
	defer timer.Stop()

	select {
	case res := <-lineCh:
		if res.err != nil {
			return "", fmt.Errorf("reading login code: %w", res.err)
		}
		if len(res.line) > authLoginMaxCodeBytes {
			return "", authErr(errors.New("pasted login code exceeds maximum size (16 KiB)"))
		}
		code := strings.TrimSpace(res.line)
		if code == "" {
			return "", authErr(errors.New("login canceled: no code entered"))
		}
		return code, nil
	case <-ctx.Done():
		return "", &cliError{code: 130, err: errors.New("login canceled")}
	case <-timer.C:
		return "", authErr(fmt.Errorf("login timed out after %s; run 'straddle auth login' again", wait))
	}
}

type cliExchangeRequest struct {
	Code         string `json:"code"`
	CodeVerifier string `json:"code_verifier"`
}

type cliExchangeResponse struct {
	APIKey      string             `json:"api_key"`
	APIKeyID    string             `json:"api_key_id"`
	Environment string             `json:"environment"`
	Workspace   *authWorkspaceJSON `json:"workspace"`
}

type cliExchangeErrorBody struct {
	Code   string `json:"code"`
	Title  string `json:"title"`
	Detail string `json:"detail"`
}

func exchangeCLICode(ctx context.Context, dashboardOrigin, code, verifier string) (*cliExchangeResponse, error) {
	payload, err := json.Marshal(cliExchangeRequest{
		Code:         code,
		CodeVerifier: verifier,
	})
	if err != nil {
		return nil, fmt.Errorf("encoding exchange request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, dashboardOrigin+"/api/cli/exchange", bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("building exchange request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", client.UserAgent(Version(), "auth"))

	httpClient := &http.Client{
		Timeout: authLoginExchangeTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, &cliError{code: 130, err: errors.New("login canceled")}
		}
		return nil, apiErr(fmt.Errorf("exchanging login code: %s", cliutil.RedactCredentials(err.Error())))
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, authLoginMaxRespBytes+1))
	if err != nil {
		return nil, apiErr(fmt.Errorf("reading exchange response: %w", err))
	}
	if len(body) > authLoginMaxRespBytes {
		return nil, apiErr(errors.New("exchange response exceeded size limit"))
	}

	if resp.StatusCode != http.StatusOK {
		msg := formatExchangeError(resp.StatusCode, body)
		if resp.StatusCode >= 400 && resp.StatusCode < 500 {
			return nil, authErr(errors.New(msg))
		}
		return nil, apiErr(errors.New(msg))
	}

	var decoded cliExchangeResponse
	if err := json.Unmarshal(body, &decoded); err != nil {
		return nil, apiErr(fmt.Errorf("parsing exchange response: %w", err))
	}
	if strings.TrimSpace(decoded.APIKey) == "" {
		return nil, apiErr(errors.New("exchange response omitted api_key"))
	}
	if decoded.Environment != config.EnvSandbox {
		return nil, authErr(fmt.Errorf("exchange returned %q credentials; auth login accepts only sandbox credentials", decoded.Environment))
	}
	if err := config.ValidateKeyEnvironment(config.EnvSandbox, decoded.APIKey); err != nil {
		return nil, authErr(fmt.Errorf("refusing exchanged key: %w", err))
	}
	if decoded.Workspace != nil && decoded.Workspace.WorkspaceType != "" && !straddleacct.ValidWorkspaceType(decoded.Workspace.WorkspaceType) {
		return nil, apiErr(fmt.Errorf("exchange returned unrecognized workspace_type %q", decoded.Workspace.WorkspaceType))
	}
	return &decoded, nil
}

func formatExchangeError(statusCode int, body []byte) string {
	var e cliExchangeErrorBody
	if json.Unmarshal(body, &e) == nil && (e.Detail != "" || e.Title != "") {
		parts := make([]string, 0, 2)
		if e.Title != "" {
			parts = append(parts, e.Title)
		}
		if e.Detail != "" {
			parts = append(parts, e.Detail)
		}
		return cliutil.RedactCredentials(strings.Join(parts, ": "))
	}
	return fmt.Sprintf("dashboard exchange failed with HTTP %d", statusCode)
}
