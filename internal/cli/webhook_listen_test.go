// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/straddle-build/straddle-cli/internal/cliutil"
	"github.com/straddle-build/straddle-cli/internal/straddleacct"
)

const (
	listenTestToken   = "sb_test_listen_bearer_secret_token_12345"
	listenTestEvent1  = "019a0000-0000-7000-8000-000000000001"
	listenTestEvent2  = "019a0000-0000-7000-8000-000000000002"
	listenTestAccount = "857c679a-8e80-47f1-9334-39dd08ea801f"
	listenTestCharge  = "019a0000-0000-7000-8000-000000000101"
	listenTestCust    = "019a0000-0000-7000-8000-000000000102"
)

func setupWebhookListenEnv(t *testing.T) {
	t.Helper()
	isolateAPIConfig(t)
	t.Setenv("STRADDLE_ENVIRONMENT", "")
	t.Setenv("STRADDLE_API_KEY", listenTestToken)
	t.Setenv(webhookSecretEnv, webhookTestSecret)
	t.Setenv("HOME", t.TempDir())
}

func tlsConfigForServer(t *testing.T, srv *httptest.Server) *tls.Config {
	t.Helper()
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	return &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool}
}

func wssURLFor(srv *httptest.Server) string {
	return "wss" + strings.TrimPrefix(srv.URL, "https") + "/v1/webhooks/listen"
}

func runWebhookListenCmdForTest(
	t *testing.T,
	ctx context.Context,
	streamURL string,
	streamTLS *tls.Config,
	args ...string,
) (string, string, error) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	err := executeWebhookListenForTest(t, ctx, streamURL, streamTLS, strings.NewReader(""), &stdout, &stderr, args...)
	return stdout.String(), stderr.String(), err
}

func executeWebhookListenForTest(
	t *testing.T,
	ctx context.Context,
	streamURL string,
	streamTLS *tls.Config,
	stdin io.Reader,
	stdout, stderr io.Writer,
	args ...string,
) error {
	t.Helper()
	var flags rootFlags
	root := newRootCmd(&flags)
	if streamURL != "" {
		webhookCmd, _, err := root.Find([]string{"webhook"})
		if err != nil {
			t.Fatalf("find webhook command: %v", err)
		}
		for _, sub := range webhookCmd.Commands() {
			if sub.Name() == "listen" {
				webhookCmd.RemoveCommand(sub)
				break
			}
		}
		webhookCmd.AddCommand(newWebhookListenCmdWithTarget(&flags, streamURL, streamTLS))
	}
	root.SetIn(stdin)
	root.SetOut(stdout)
	root.SetErr(stderr)
	root.SetArgs(append([]string{"webhook", "listen"}, args...))
	return root.ExecuteContext(ctx)
}

type cancelAfterLines struct {
	mu     sync.Mutex
	buf    bytes.Buffer
	lines  int
	cancel context.CancelFunc
}

func (w *cancelAfterLines) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n, err := w.buf.Write(p)
	if bytes.Count(w.buf.Bytes(), []byte("\n")) >= w.lines {
		w.cancel()
	}
	return n, err
}

func (w *cancelAfterLines) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

func newTestWSSServer(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewTLSServer(handler)
	t.Cleanup(srv.Close)
	return srv
}

func TestWebhookListenFixedEndpointConstant(t *testing.T) {
	const want = "wss://sandbox.straddle.com/v1/webhooks/listen"
	if webhookListenURL != want {
		t.Fatalf("webhookListenURL = %q, want %q", webhookListenURL, want)
	}
}

func TestWebhookListenRawPayloadSigningAndWriteEnv(t *testing.T) {
	setupWebhookListenEnv(t)
	t.Setenv(webhookSecretEnv, "")
	const paidFrame = `{"event_type":"charge.event.v1","event_id":"` + listenTestEvent1 + `","account_id":"` + listenTestAccount + `","id":"` + listenTestEvent1 + `","data":{"id":"` + listenTestCharge + `","status":"reversed","description":"a\u003cb&c>d","paykey":"deadbeef.02.supersecretpaykeyvalue","status_details":{"code":"R01","changed_at":"2026-12-16T12:00:00Z"}}}`
	// Exact wire shape emitted by Platform for authorized accountless events (C# Guid.Empty).
	const accountlessZeroUUIDFrame = `{"id":"` + listenTestEvent2 + `","event_id":"` + listenTestEvent2 + `","event_type":"customer.created.v1","account_id":"` + zeroUUID + `","data":{"id":"` + listenTestCust + `","status":"verified","email":"private-pii@example.com","created_at":"2026-12-16T12:01:00Z"}}`

	envPath := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(envPath, []byte("SHOP_PORT=3001\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var handshakeHeaders http.Header
	var received []receivedWebhook
	var runCancel context.CancelFunc
	var expectedCount int
	wantPath, wantQuery := "/api/webhooks/secret-path", "tok=hidden"

	localSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		expPath, expQuery := wantPath, wantQuery
		mu.Unlock()
		if r.URL.Path != expPath || r.URL.RawQuery != expQuery {
			t.Errorf("forwarded to %s?%s, want %s?%s", r.URL.Path, r.URL.RawQuery, expPath, expQuery)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		envBytes, err := os.ReadFile(envPath)
		if err != nil {
			t.Errorf("read env file: %v", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		var savedSecret string
		for line := range strings.SplitSeq(string(envBytes), "\n") {
			if val, ok := strings.CutPrefix(line, webhookSecretEnv+"="); ok {
				savedSecret = strings.TrimSpace(val)
			}
		}
		verified := verifyStandardWebhook(savedSecret, "webhook", r.Header, body)
		mu.Lock()
		received = append(received, receivedWebhook{header: r.Header.Clone(), body: body, prefix: "webhook", verified: verified})
		done := len(received) >= expectedCount
		cancel := runCancel
		mu.Unlock()

		if verified != nil {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		if done && cancel != nil {
			go func() {
				time.Sleep(20 * time.Millisecond)
				cancel()
			}()
		}
	}))
	defer localSrv.Close()

	var scopeToSend, framesToSend atomic.Value
	scopeToSend.Store("account")
	framesToSend.Store([]string{paidFrame, paidFrame})

	streamSrv := newTestWSSServer(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		handshakeHeaders = r.Header.Clone()
		mu.Unlock()
		if r.URL.Path != "/v1/webhooks/listen" || r.Header.Get("Authorization") != "Bearer "+listenTestToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("X-Straddle-Scope", scopeToSend.Load().(string))
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		readCtx := conn.CloseRead(r.Context())
		for _, frame := range framesToSend.Load().([]string) {
			if err := conn.Write(readCtx, websocket.MessageText, []byte(frame)); err != nil {
				return
			}
		}
		<-readCtx.Done()
	})

	ctx1, cancel1 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel1()
	mu.Lock()
	expectedCount = 2
	runCancel = cancel1
	mu.Unlock()

	stdout1, stderr1, err := runWebhookListenCmdForTest(
		t, ctx1, wssURLFor(streamSrv), tlsConfigForServer(t, streamSrv),
		localSrv.URL+"/api/webhooks/secret-path?tok=hidden",
		"--write-env", envPath,
		"--agent",
	)
	if err != nil {
		t.Fatalf("run 1: %v\nstdout:\n%s\nstderr:\n%s", err, stdout1, stderr1)
	}

	mu.Lock()
	got1 := append([]receivedWebhook(nil), received...)
	hdrs := handshakeHeaders.Clone()
	mu.Unlock()

	if hdrs.Get("Authorization") != "Bearer "+listenTestToken || !strings.HasPrefix(hdrs.Get("User-Agent"), "straddle-cli/") {
		t.Fatalf("unexpected handshake headers: %v", hdrs)
	}
	for _, forbidden := range []string{"Straddle-Account-Id", "Cookie", "Proxy-Authorization"} {
		if hdrs.Get(forbidden) != "" {
			t.Fatalf("handshake sent forbidden header %s", forbidden)
		}
	}
	if len(got1) != 2 {
		t.Fatalf("got %d deliveries, want 2", len(got1))
	}
	for i, d := range got1 {
		if d.verified != nil || !bytes.Equal(d.body, []byte(paidFrame)) {
			t.Fatalf("delivery %d: verified=%v body match=%v", i, d.verified, bytes.Equal(d.body, []byte(paidFrame)))
		}
		if d.header.Get("Authorization") != "" || d.header.Get("Straddle-Account-Id") != "" {
			t.Fatalf("delivery %d leaked API headers", i)
		}
		if d.header.Get("webhook-id") != "msg_"+listenTestEvent1 {
			t.Fatalf("delivery %d webhook-id = %q", i, d.header.Get("webhook-id"))
		}
	}

	lines1 := strings.Split(strings.TrimSpace(stdout1), "\n")
	if len(lines1) != 3 {
		t.Fatalf("NDJSON lines = %d:\n%s", len(lines1), stdout1)
	}
	var ready1 map[string]any
	if err := json.Unmarshal([]byte(lines1[0]), &ready1); err != nil {
		t.Fatalf("parse ready: %v", err)
	}
	if ready1["type"] != "ready" {
		t.Fatalf("first line not ready: %v", ready1)
	}
	for _, forbidden := range []string{listenTestToken, "whsec_", "v1,", "supersecretpaykeyvalue", `a\u003cb`, "secret-path", "tok=hidden"} {
		if strings.Contains(stdout1+stderr1, forbidden) {
			t.Fatalf("output leaked %q:\n%s\n%s", forbidden, stdout1, stderr1)
		}
	}

	env1, err := os.ReadFile(envPath)
	if err != nil || !strings.Contains(string(env1), "SHOP_PORT=3001\n") || !strings.Contains(string(env1), webhookSecretEnv+"=whsec_") {
		t.Fatalf(".env unexpected: %q (%v)", env1, err)
	}

	// Run 2: rerunning --write-env without --force reuses the saved secret without rewriting .env.
	scopeToSend.Store("platform")
	framesToSend.Store([]string{accountlessZeroUUIDFrame})
	ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel2()
	mu.Lock()
	received = nil
	expectedCount = 1
	runCancel = cancel2
	wantPath, wantQuery = "/api/webhooks/straddle", ""
	mu.Unlock()

	stdout2, stderr2, err := runWebhookListenCmdForTest(
		t, ctx2, wssURLFor(streamSrv), tlsConfigForServer(t, streamSrv),
		strings.TrimPrefix(localSrv.URL, "http://")+"/api/webhooks/straddle",
		"--write-env", envPath,
		"--json",
	)
	if err != nil {
		t.Fatalf("run 2 (reuse): %v\nstdout:\n%s\nstderr:\n%s", err, stdout2, stderr2)
	}
	if envAfterReuse, err := os.ReadFile(envPath); err != nil || !bytes.Equal(env1, envAfterReuse) {
		t.Fatal("reuse --write-env modified existing .env")
	}
	if !strings.Contains(stdout2, `"scope":"platform"`) || !strings.Contains(stdout2, `"action":"reused"`) ||
		!strings.Contains(stdout2, `"restart_required":false`) ||
		strings.Contains(stdout2+stderr2, "private-pii@example.com") || strings.Contains(stdout2, zeroUUID) {
		t.Fatalf("run 2 output unexpected:\n%s\n%s", stdout2, stderr2)
	}

	// Run 2b: exporting the same secret from .env (e.g. via direnv) also reuses cleanly without exit 10.
	savedSecret, ok, err := cliutil.ReadEnvSecret(envPath, webhookSecretEnv)
	if err != nil || !ok {
		t.Fatalf("read saved secret: ok=%v err=%v", ok, err)
	}
	t.Setenv(webhookSecretEnv, savedSecret)
	ctx2b, cancel2b := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel2b()
	mu.Lock()
	received = nil
	expectedCount = 1
	runCancel = cancel2b
	mu.Unlock()

	stdout2b, stderr2b, err := runWebhookListenCmdForTest(
		t, ctx2b, wssURLFor(streamSrv), tlsConfigForServer(t, streamSrv),
		strings.TrimPrefix(localSrv.URL, "http://")+"/api/webhooks/straddle",
		"--write-env", envPath,
		"--json",
	)
	if err != nil {
		t.Fatalf("run 2b (exported same secret): %v\nstdout:\n%s\nstderr:\n%s", err, stdout2b, stderr2b)
	}
	if !strings.Contains(stdout2b, `"action":"reused"`) || !strings.Contains(stdout2b, `"restart_required":false`) {
		t.Fatalf("run 2b output unexpected:\n%s\n%s", stdout2b, stderr2b)
	}
	t.Setenv(webhookSecretEnv, "")

	// Run 3: --force rotates the secret in .env and signs deliveries with the new value.
	ctx3, cancel3 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel3()
	mu.Lock()
	received = nil
	expectedCount = 1
	runCancel = cancel3
	mu.Unlock()

	stdout3, stderr3, err := runWebhookListenCmdForTest(
		t, ctx3, wssURLFor(streamSrv), tlsConfigForServer(t, streamSrv),
		strings.TrimPrefix(localSrv.URL, "http://")+"/api/webhooks/straddle",
		"--write-env", envPath, "--force",
		"--json",
	)
	if err != nil {
		t.Fatalf("run 3 (--force): %v\nstdout:\n%s\nstderr:\n%s", err, stdout3, stderr3)
	}
	if env3, err := os.ReadFile(envPath); err != nil || bytes.Equal(env1, env3) || !strings.Contains(string(env3), webhookSecretEnv+"=whsec_") {
		t.Fatalf("run 3 with --force did not rotate .env: %q (%v)", env3, err)
	}
	if !strings.Contains(stdout3, `"action":"saved"`) || !strings.Contains(stdout3, `"restart_required":true`) {
		t.Fatalf("run 3 output unexpected:\n%s\n%s", stdout3, stderr3)
	}
	mu.Lock()
	got2 := append([]receivedWebhook(nil), received...)
	mu.Unlock()
	if len(got2) != 1 || got2[0].verified != nil || !bytes.Equal(got2[0].body, []byte(accountlessZeroUUIDFrame)) {
		t.Fatalf("run 2 delivery mismatch: %+v", got2)
	}
}

func TestWebhookListenHumanOutputReportsScopeAndPortSeparately(t *testing.T) {
	setupWebhookListenEnv(t)
	t.Setenv(webhookSecretEnv, "")
	terminal := true
	prev := isTerminalOverride
	isTerminalOverride = &terminal
	t.Cleanup(func() { isTerminalOverride = prev })

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedAddr := ln.Addr().String()
	_ = ln.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	streamSrv := newTestWSSServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Straddle-Scope", "account")
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		readCtx := conn.CloseRead(r.Context())
		time.Sleep(30 * time.Millisecond)
		cancel()
		<-readCtx.Done()
	})

	envPath := filepath.Join(t.TempDir(), ".env")
	stdout, stderr, err := runWebhookListenCmdForTest(
		t, ctx, wssURLFor(streamSrv), tlsConfigForServer(t, streamSrv),
		"http://"+closedAddr+"/private/path?k=v",
		"--write-env", envPath,
	)
	if err != nil {
		t.Fatalf("human run: %v\nstderr:\n%s", err, stderr)
	}
	for _, want := range []string{"Saved STRADDLE_WEBHOOK_SECRET", "Start or restart your app", "Stream ready: scope=account", "Local port not listening: " + closedAddr, "Stopped."} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr missing %q:\n%s", want, stderr)
		}
	}
	for _, forbidden := range []string{"whsec_", listenTestToken, "/private/path", "k=v"} {
		if strings.Contains(stdout+stderr, forbidden) {
			t.Fatalf("human output leaked %q", forbidden)
		}
	}
}

func TestWebhookListenPreFlightRejections(t *testing.T) {
	var dialed atomic.Int32
	streamSrv := newTestWSSServer(t, func(w http.ResponseWriter, r *http.Request) {
		dialed.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	})
	streamURL := wssURLFor(streamSrv)
	streamTLS := tlsConfigForServer(t, streamSrv)

	t.Run("non-sandbox and custom origins rejected even with --yes", func(t *testing.T) {
		for _, tc := range []struct {
			name, envVar, baseURLEnv, configTOML string
			args                                 []string
		}{
			{name: "production env", envVar: "production", args: []string{"--yes"}},
			{name: "production --env flag", args: []string{"--env", "production", "--yes"}},
			{name: "staging env", envVar: "staging"},
			{name: "config production base_url", configTOML: "base_url = \"https://production.straddle.com\"\n", args: []string{"--yes"}},
			{name: "custom base url", baseURLEnv: "https://custom.example.com"},
			{name: "loopback base url", baseURLEnv: "http://127.0.0.1:8080"},
			{name: "sandbox custom port", baseURLEnv: "https://sandbox.straddle.com:8443"},
			{name: "sandbox custom path", baseURLEnv: "https://sandbox.straddle.com/v2"},
			{name: "env conflict", envVar: "production", baseURLEnv: "https://sandbox.straddle.com"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				setupWebhookListenEnv(t)
				t.Setenv(webhookSecretEnv, "")
				if tc.configTOML != "" {
					if err := os.WriteFile(os.Getenv("STRADDLE_CONFIG"), []byte(tc.configTOML), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				if tc.envVar != "" {
					t.Setenv("STRADDLE_ENVIRONMENT", tc.envVar)
				}
				if tc.baseURLEnv != "" {
					t.Setenv("STRADDLE_BASE_URL", tc.baseURLEnv)
				}
				envPath := filepath.Join(t.TempDir(), ".env")
				_, _, err := runWebhookListenCmdForTest(t, context.Background(), streamURL, streamTLS, append([]string{"http://localhost:3001/hook", "--write-env", envPath}, tc.args...)...)
				if ExitCode(err) != 2 {
					t.Fatalf("exit=%d (%v), want 2", ExitCode(err), err)
				}
				if _, statErr := os.Stat(envPath); !os.IsNotExist(statErr) {
					t.Fatal("rejected run wrote --write-env file")
				}
			})
		}
	})

	t.Run("production JWT key rejected locally before dialing", func(t *testing.T) {
		setupWebhookListenEnv(t)
		t.Setenv("STRADDLE_API_KEY", "eyJhbGciOiJIUzI1NiJ9.eyJlbnZpcm9ubWVudCI6InByb2R1Y3Rpb24ifQ.sig")
		envPath := filepath.Join(t.TempDir(), ".env")
		if _, _, err := runWebhookListenCmdForTest(t, context.Background(), streamURL, streamTLS, "http://localhost:3001/hook", "--write-env", envPath); ExitCode(err) != 10 {
			t.Fatalf("production JWT key exit=%d (%v), want 10", ExitCode(err), err)
		}
		if _, statErr := os.Stat(envPath); !os.IsNotExist(statErr) {
			t.Fatal("production JWT key rejection wrote --write-env file")
		}
	})

	t.Run("sticky account, --account, --deliver sinks, and profile-inherited flags rejected", func(t *testing.T) {
		envPath := filepath.Join(t.TempDir(), ".env")
		setupWebhookListenEnv(t)
		if err := straddleacct.SaveContext(straddleacct.Context{IntegrationType: straddleacct.TypeSaaS, CurrentAccount: listenTestAccount}); err != nil {
			t.Fatal(err)
		}
		if _, _, err := runWebhookListenCmdForTest(t, context.Background(), streamURL, streamTLS, "http://localhost:3001/hook", "--write-env", envPath); ExitCode(err) != 2 {
			t.Fatalf("sticky account exit=%d (%v), want 2", ExitCode(err), err)
		}

		setupWebhookListenEnv(t)
		if _, _, err := runWebhookListenCmdForTest(t, context.Background(), streamURL, streamTLS, "--account", listenTestAccount, "http://localhost:3001/hook", "--write-env", envPath); ExitCode(err) != 2 {
			t.Fatalf("--account exit=%d (%v), want 2", ExitCode(err), err)
		}

		for _, sink := range []string{"webhook:https://example.com/exfil", "file:" + filepath.Join(t.TempDir(), "out.ndjson")} {
			setupWebhookListenEnv(t)
			if _, _, err := runWebhookListenCmdForTest(t, context.Background(), streamURL, streamTLS, "--deliver", sink, "--dry-run", "http://localhost:3001/hook", "--write-env", envPath); ExitCode(err) != 2 {
				t.Fatalf("--deliver %s exit=%d (%v), want 2", sink, ExitCode(err), err)
			}
		}

		for _, tc := range []struct {
			name   string
			values map[string]string
			args   []string
		}{
			{name: "profile write-env", values: map[string]string{"write-env": envPath}, args: []string{"http://localhost:3001/hook"}},
			{name: "profile secret-stdin", values: map[string]string{"secret-stdin": "true"}, args: []string{"http://localhost:3001/hook"}},
			{name: "profile force", values: map[string]string{"force": "true"}, args: []string{"http://localhost:3001/hook", "--write-env", envPath}},
			{name: "profile account", values: map[string]string{"account": listenTestAccount}, args: []string{"http://localhost:3001/hook", "--write-env", envPath}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				setupWebhookListenEnv(t)
				if err := saveProfileStore(&profileStore{Profiles: map[string]Profile{"p": {Name: "p", Values: tc.values}}}); err != nil {
					t.Fatal(err)
				}
				if _, _, err := runWebhookListenCmdForTest(t, context.Background(), streamURL, streamTLS, append([]string{"--profile", "p"}, tc.args...)...); ExitCode(err) != 2 {
					t.Fatalf("exit=%d (%v), want 2", ExitCode(err), err)
				}
			})
		}
	})

	t.Run("invalid flag combinations and forward targets rejected", func(t *testing.T) {
		envPath := filepath.Join(t.TempDir(), ".env")
		for _, args := range [][]string{
			{"--write-env", envPath},
			{"--secret-stdin"},
			{"--force"},
			{"http://localhost:3001/hook", "--force"},
			{"http://localhost:3001/hook", "--write-env", " "},
			{"https://example.com/hook", "--write-env", envPath},
			{"192.168.1.10:3001/hook", "--write-env", envPath},
			{"http://0.0.0.0:3001/hook", "--write-env", envPath},
			{"http://user:pass@localhost:3001/hook", "--write-env", envPath},
			{"localhost:99999/hook", "--write-env", envPath},
		} {
			setupWebhookListenEnv(t)
			if _, _, err := runWebhookListenCmdForTest(t, context.Background(), streamURL, streamTLS, args...); ExitCode(err) != 2 {
				t.Fatalf("args %v: exit=%d (%v), want 2", args, ExitCode(err), err)
			}
		}
		setupWebhookListenEnv(t)
		if _, _, err := runWebhookListenCmdForTest(t, context.Background(), streamURL, streamTLS, "3001", "3002", "--write-env", envPath); err == nil {
			t.Fatal("multiple URLs unexpectedly succeeded")
		}
		if _, statErr := os.Stat(envPath); !os.IsNotExist(statErr) {
			t.Fatal("rejected run wrote --write-env file")
		}
	})

	t.Run("forwarding without a usable signing secret fails without writing .env", func(t *testing.T) {
		for _, tc := range []struct {
			name, env, stdin string
			args             []string
			wantErr          string
		}{
			{name: "no secret", wantErr: "no webhook signing secret configured"},
			{name: "malformed environment secret", env: "whsec_not-base64!", wantErr: "the signing secret from " + webhookSecretEnv},
			{name: "empty stdin", env: webhookTestSecret, args: []string{"--secret-stdin"}, wantErr: "the signing secret from stdin"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				setupWebhookListenEnv(t)
				t.Setenv(webhookSecretEnv, tc.env)
				t.Chdir(t.TempDir())
				var stdout, stderr bytes.Buffer
				err := executeWebhookListenForTest(t, context.Background(), streamURL, streamTLS, strings.NewReader(tc.stdin), &stdout, &stderr, append([]string{"3001/hook"}, tc.args...)...)
				if ExitCode(err) != 10 || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("exit=%d (%v), want 10 mentioning %q", ExitCode(err), err, tc.wantErr)
				}
				if strings.Contains(stdout.String()+stderr.String()+err.Error(), "not-base64!") {
					t.Fatal("rejected secret value was printed")
				}
				if _, statErr := os.Stat(".env"); !os.IsNotExist(statErr) {
					t.Fatal("forwarding wrote .env without --write-env")
				}
			})
		}
	})

	t.Run("credentials and extra headers rejected", func(t *testing.T) {
		envPath := filepath.Join(t.TempDir(), ".env")
		setupWebhookListenEnv(t)
		t.Setenv("STRADDLE_API_KEY", "")
		if _, _, err := runWebhookListenCmdForTest(t, context.Background(), streamURL, streamTLS, "http://localhost:3001/hook", "--write-env", envPath); ExitCode(err) != 4 {
			t.Fatalf("missing key exit=%d (%v), want 4", ExitCode(err), err)
		}

		setupWebhookListenEnv(t)
		if err := os.WriteFile(os.Getenv("STRADDLE_CONFIG"), []byte("auth_header = \"Bearer a, Bearer b\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := runWebhookListenCmdForTest(t, context.Background(), streamURL, streamTLS, "http://localhost:3001/hook", "--write-env", envPath); ExitCode(err) != 4 {
			t.Fatalf("multi bearer exit=%d (%v), want 4", ExitCode(err), err)
		}

		setupWebhookListenEnv(t)
		if err := os.WriteFile(os.Getenv("STRADDLE_CONFIG"), []byte("[headers]\nCookie = \"session=1\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := runWebhookListenCmdForTest(t, context.Background(), streamURL, streamTLS, "http://localhost:3001/hook", "--write-env", envPath); ExitCode(err) != 10 {
			t.Fatalf("extra cookie header exit=%d (%v), want 10", ExitCode(err), err)
		}
	})

	if dialed.Load() != 0 {
		t.Fatalf("pre-flight rejections dialed stream %d times", dialed.Load())
	}
}

func TestWebhookListenDryRunOmitsPathQueryAndMakesNoCalls(t *testing.T) {
	setupWebhookListenEnv(t)
	t.Setenv(webhookSecretEnv, "")
	envPath := filepath.Join(t.TempDir(), ".env")

	stdout, stderr, err := runWebhookListenCmdForTest(
		t, context.Background(), "", nil,
		"http://localhost:3001/secret/path?key=appsk_secret",
		"--write-env", envPath,
		"--dry-run", "--agent",
	)
	if err != nil {
		t.Fatalf("dry run: %v\nstderr:\n%s", err, stderr)
	}
	if _, err := os.Stat(envPath); !os.IsNotExist(err) {
		t.Fatal("dry run wrote --write-env")
	}
	var plan map[string]any
	if err := json.Unmarshal([]byte(stdout), &plan); err != nil {
		t.Fatalf("parse dry run JSON: %v", err)
	}
	if plan["stream_url"] != webhookListenURL || plan["local_origin"] != "http://localhost:3001" {
		t.Fatalf("unexpected dry run plan: %v", plan)
	}
	envPlan, _ := plan["env_file"].(map[string]any)
	if envPlan["action"] != "would_save" || envPlan["restart_required"] != true || !strings.Contains(stderr, "(would save)") {
		t.Fatalf("dry run env_file plan = %v, stderr = %s", envPlan, stderr)
	}
	if err := os.WriteFile(envPath, []byte(webhookSecretEnv+"="+webhookTestSecret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	reuseOut, reuseErr, err := runWebhookListenCmdForTest(t, context.Background(), "", nil, "3001/hook", "--write-env", envPath, "--dry-run", "--agent")
	if err != nil {
		t.Fatalf("reuse dry run: %v\nstderr:\n%s", err, reuseErr)
	}
	if !strings.Contains(reuseOut, `"action":"would_reuse"`) || !strings.Contains(reuseOut, `"restart_required":false`) || !strings.Contains(reuseErr, "(would reuse)") {
		t.Fatalf("reuse dry run unexpected:\n%s\n%s", reuseOut, reuseErr)
	}
	for _, forbidden := range []string{listenTestToken, "/secret/path", "appsk_secret"} {
		if strings.Contains(stdout+stderr, forbidden) {
			t.Fatalf("dry run leaked %q", forbidden)
		}
	}

	watchOut, watchErr, err := runWebhookListenCmdForTest(t, context.Background(), "", nil, "--dry-run", "--agent")
	if err != nil {
		t.Fatalf("watch dry run: %v\nstderr:\n%s", err, watchErr)
	}
	if want := `{"dry_run":true,"environment":"sandbox","stream_url":"` + webhookListenURL + `"}` + "\n"; watchOut != want {
		t.Fatalf("watch dry run plan = %q, want %q", watchOut, want)
	}
}

func TestWebhookListenWatchModePrintsMetadataOnly(t *testing.T) {
	const frame = `{"id":"` + listenTestEvent1 + `","event_id":"` + listenTestEvent1 + `","event_type":"charge.event.v1","account_id":"` + listenTestAccount + `","data":{"id":"` + listenTestCharge + `","status":"reversed","paykey":"deadbeef.02.supersecretpaykeyvalue","status_details":{"code":"R01","changed_at":"2026-12-16T12:00:00Z"}}}`
	streamSrv := newTestWSSServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Straddle-Scope", "account")
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		readCtx := conn.CloseRead(r.Context())
		_ = conn.Write(readCtx, websocket.MessageText, []byte(frame))
		<-readCtx.Done()
	})

	watch := func(t *testing.T, stdoutLines int, args ...string) (string, string) {
		t.Helper()
		setupWebhookListenEnv(t)
		t.Setenv(webhookSecretEnv, "")
		t.Chdir(t.TempDir())
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		stdout := &cancelAfterLines{lines: stdoutLines, cancel: cancel}
		var stderr bytes.Buffer
		if err := executeWebhookListenForTest(t, ctx, wssURLFor(streamSrv), tlsConfigForServer(t, streamSrv), strings.NewReader(""), stdout, &stderr, args...); err != nil {
			t.Fatalf("watch: %v\nstderr:\n%s", err, stderr.String())
		}
		if strings.Contains(stdout.String()+stderr.String(), "supersecretpaykeyvalue") {
			t.Fatal("watch mode printed payload data")
		}
		if entries, err := os.ReadDir("."); err != nil || len(entries) != 0 {
			t.Fatalf("watch mode wrote files: %v (%v)", entries, err)
		}
		return stdout.String(), stderr.String()
	}

	t.Run("agent NDJSON omits local target and delivery fields", func(t *testing.T) {
		stdout, _ := watch(t, 2, "--agent")
		want := `{"stream":{"environment":"sandbox","scope":"account","status":"connected"},"type":"ready"}` + "\n" +
			`{"type":"event","event_type":"charge.event.v1","event_id":"` + listenTestEvent1 + `","account_id":"` + listenTestAccount + `","resource_id":"` + listenTestCharge + `","status":"reversed","timestamp":"2026-12-16T12:00:00Z","return_code":"R01"}` + "\n"
		if stdout != want {
			t.Fatalf("watch NDJSON =\n%s\nwant\n%s", stdout, want)
		}
	})

	t.Run("terminal prints one metadata line per event", func(t *testing.T) {
		terminal := true
		prev := isTerminalOverride
		isTerminalOverride = &terminal
		t.Cleanup(func() { isTerminalOverride = prev })

		stdout, stderr := watch(t, 1)
		want := "2026-12-16T12:00:00Z  charge.event.v1  event_id=" + listenTestEvent1 + "  account=" + listenTestAccount + "  id=" + listenTestCharge + "  status=reversed  code=R01\n"
		if stdout != want {
			t.Fatalf("watch line = %q, want %q", stdout, want)
		}
		if !strings.Contains(stderr, "Stream ready: scope=account") || strings.Contains(stderr, "Local port") {
			t.Fatalf("watch stderr unexpected:\n%s", stderr)
		}
	})
}

func TestWebhookListenForwardSigningSecretSources(t *testing.T) {
	const frame = `{"id":"` + listenTestEvent1 + `","event_id":"` + listenTestEvent1 + `","event_type":"charge.event.v1","account_id":"` + listenTestAccount + `","data":{"id":"` + listenTestCharge + `","status":"paid"}}`
	streamSrv := newTestWSSServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Straddle-Scope", "account")
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		readCtx := conn.CloseRead(r.Context())
		_ = conn.Write(readCtx, websocket.MessageText, []byte(frame))
		<-readCtx.Done()
	})
	localSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || verifyStandardWebhook(webhookTestSecret, "webhook", r.Header, body) != nil {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer localSrv.Close()

	for _, tc := range []struct {
		name, env, stdin string
		args             []string
	}{
		{name: "environment", env: webhookTestSecret},
		{name: "stdin outranks environment", env: cliutil.GenerateWebhookSecret(), stdin: webhookTestSecret + "\n", args: []string{"--secret-stdin"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupWebhookListenEnv(t)
			t.Setenv(webhookSecretEnv, tc.env)
			t.Chdir(t.TempDir())
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			stdout := &cancelAfterLines{lines: 2, cancel: cancel}
			var stderr bytes.Buffer
			args := append([]string{strings.TrimPrefix(localSrv.URL, "http://") + "/hook", "--json"}, tc.args...)
			if err := executeWebhookListenForTest(t, ctx, wssURLFor(streamSrv), tlsConfigForServer(t, streamSrv), strings.NewReader(tc.stdin), stdout, &stderr, args...); err != nil {
				t.Fatalf("forward: %v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
			}
			out := stdout.String()
			if !strings.Contains(out, `"http_status":204,"delivered":true`) || strings.Contains(out, "env_file") || strings.Contains(out+stderr.String(), "whsec_") {
				t.Fatalf("forward output unexpected:\n%s\n%s", out, stderr.String())
			}
			if entries, err := os.ReadDir("."); err != nil || len(entries) != 0 {
				t.Fatalf("forwarding without --write-env wrote files: %v (%v)", entries, err)
			}
		})
	}
}

func TestWebhookListenForwardTargetForms(t *testing.T) {
	for _, tc := range []struct{ raw, postURL, origin, hostPort string }{
		{"3001", "http://localhost:3001/", "http://localhost:3001", "localhost:3001"},
		{"3001/api/webhooks/straddle", "http://localhost:3001/api/webhooks/straddle", "http://localhost:3001", "localhost:3001"},
		{":3001/api/webhooks/straddle", "http://localhost:3001/api/webhooks/straddle", "http://localhost:3001", "localhost:3001"},
		{"localhost:3001/api/webhooks/straddle", "http://localhost:3001/api/webhooks/straddle", "http://localhost:3001", "localhost:3001"},
		{"127.0.0.1:3001/api/webhooks/straddle", "http://127.0.0.1:3001/api/webhooks/straddle", "http://127.0.0.1:3001", "127.0.0.1:3001"},
		{"[::1]:3001/api/webhooks/straddle", "http://[::1]:3001/api/webhooks/straddle", "http://[::1]:3001", "[::1]:3001"},
		{"3001/hook?next=http://example.com/", "http://localhost:3001/hook?next=http://example.com/", "http://localhost:3001", "localhost:3001"},
		{"http://localhost:3001/hook?k=v", "http://localhost:3001/hook?k=v", "http://localhost:3001", "localhost:3001"},
		{"https://localhost/hook", "https://localhost/hook", "https://localhost", "localhost:443"},
	} {
		got, err := parseLoopbackForwardTarget(tc.raw)
		if err != nil {
			t.Errorf("%q rejected: %v", tc.raw, err)
			continue
		}
		if got.postURL != tc.postURL || got.origin != tc.origin || got.hostPort != tc.hostPort {
			t.Errorf("%q = %+v, want POST %s, origin %s, host %s", tc.raw, got, tc.postURL, tc.origin, tc.hostPort)
		}
	}

	for _, raw := range []string{
		"", " ", "0", "99999", ":0/hook", "localhost:99999/hook", "localhost:port/hook",
		"example.com", "example.com:3001/hook", "192.168.1.10:3001/hook", "0.0.0.0:3001/hook",
		"user:pass@localhost:3001/hook", "http://user:pass@localhost:3001/hook",
		"https://example.com/hook", "ftp://localhost:3001/hook", "ws://localhost:3001/hook",
	} {
		if got, err := parseLoopbackForwardTarget(raw); err == nil {
			t.Errorf("%q accepted as %+v", raw, got)
		}
	}
}

func TestWebhookListenNoProxyAndNoRedirects(t *testing.T) {
	t.Run("ignores HTTP_PROXY and HTTPS_PROXY", func(t *testing.T) {
		setupWebhookListenEnv(t)
		var proxyHits atomic.Int32
		proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			proxyHits.Add(1)
			w.WriteHeader(http.StatusForbidden)
		}))
		defer proxySrv.Close()
		t.Setenv("HTTP_PROXY", proxySrv.URL)
		t.Setenv("HTTPS_PROXY", proxySrv.URL)
		t.Setenv("ALL_PROXY", proxySrv.URL)

		const frame = `{"id":"` + listenTestEvent1 + `","event_id":"` + listenTestEvent1 + `","event_type":"charge.event.v1","account_id":"` + listenTestAccount + `","data":{"id":"` + listenTestCharge + `","status":"paid"}}`
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		var gotLocal atomic.Int32
		localSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotLocal.Add(1)
			w.WriteHeader(http.StatusOK)
			go func() {
				time.Sleep(20 * time.Millisecond)
				cancel()
			}()
		}))
		defer localSrv.Close()

		streamSrv := newTestWSSServer(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Straddle-Scope", "account")
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer conn.CloseNow()
			readCtx := conn.CloseRead(r.Context())
			_ = conn.Write(readCtx, websocket.MessageText, []byte(frame))
			<-readCtx.Done()
		})

		if _, stderr, err := runWebhookListenCmdForTest(t, ctx, wssURLFor(streamSrv), tlsConfigForServer(t, streamSrv), localSrv.URL+"/hook", "--write-env", filepath.Join(t.TempDir(), ".env"), "--json"); err != nil {
			t.Fatalf("proxy test: %v\nstderr:\n%s", err, stderr)
		}
		if proxyHits.Load() != 0 || gotLocal.Load() != 1 {
			t.Fatalf("proxyHits=%d gotLocal=%d, want 0 and 1", proxyHits.Load(), gotLocal.Load())
		}
	})

	t.Run("refuses stream 307 redirect", func(t *testing.T) {
		setupWebhookListenEnv(t)
		var targetHits atomic.Int32
		targetSrv := newTestWSSServer(t, func(w http.ResponseWriter, r *http.Request) {
			targetHits.Add(1)
			w.WriteHeader(http.StatusOK)
		})
		redirectSrv := newTestWSSServer(t, func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, targetSrv.URL+"/v1/webhooks/listen", http.StatusTemporaryRedirect)
		})
		_, _, err := runWebhookListenCmdForTest(t, context.Background(), wssURLFor(redirectSrv), tlsConfigForServer(t, redirectSrv), "http://localhost:3001/hook", "--write-env", filepath.Join(t.TempDir(), ".env"))
		if ExitCode(err) != 5 || targetHits.Load() != 0 {
			t.Fatalf("exit=%d targetHits=%d err=%v, want exit 5 and 0 target hits", ExitCode(err), targetHits.Load(), err)
		}
	})
}

func TestWebhookListenAuthErrorsClose1008AndSafeDiagnostics(t *testing.T) {
	t.Run("401 omits server error body and does not write env", func(t *testing.T) {
		setupWebhookListenEnv(t)
		t.Setenv(webhookSecretEnv, "")
		envPath := filepath.Join(t.TempDir(), ".env")

		var dials atomic.Int32
		streamSrv := newTestWSSServer(t, func(w http.ResponseWriter, r *http.Request) {
			dials.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, "raw-server-body-must-not-appear "+listenTestToken)
		})
		stdout, stderr, err := runWebhookListenCmdForTest(t, context.Background(), wssURLFor(streamSrv), tlsConfigForServer(t, streamSrv), "http://localhost:3001/hook", "--write-env", envPath)
		if ExitCode(err) != 4 || dials.Load() != 1 {
			t.Fatalf("exit=%d dials=%d err=%v", ExitCode(err), dials.Load(), err)
		}
		if _, statErr := os.Stat(envPath); !os.IsNotExist(statErr) {
			t.Fatal("401 wrote --write-env")
		}
		combined := stdout + stderr + err.Error()
		if strings.Contains(combined, "raw-server-body-must-not-appear") || strings.Contains(combined, listenTestToken) {
			t.Fatalf("401 leaked server body or token: %s", combined)
		}
	})

	t.Run("missing or invalid X-Straddle-Scope fails closed", func(t *testing.T) {
		for _, hdr := range []string{"", "account:123", "organization"} {
			setupWebhookListenEnv(t)
			streamSrv := newTestWSSServer(t, func(w http.ResponseWriter, r *http.Request) {
				if hdr != "" {
					w.Header().Set("X-Straddle-Scope", hdr)
				}
				conn, err := websocket.Accept(w, r, nil)
				if err != nil {
					return
				}
				defer conn.CloseNow()
				<-conn.CloseRead(r.Context()).Done()
			})
			_, _, err := runWebhookListenCmdForTest(t, context.Background(), wssURLFor(streamSrv), tlsConfigForServer(t, streamSrv), "http://localhost:3001/hook", "--write-env", filepath.Join(t.TempDir(), ".env"))
			if ExitCode(err) != 5 {
				t.Fatalf("scope %q: exit=%d (%v), want 5", hdr, ExitCode(err), err)
			}
		}
	})

	t.Run("close 1008 does not reconnect or print server close reason", func(t *testing.T) {
		setupWebhookListenEnv(t)
		var dials atomic.Int32
		streamSrv := newTestWSSServer(t, func(w http.ResponseWriter, r *http.Request) {
			dials.Add(1)
			w.Header().Set("X-Straddle-Scope", "account")
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			_ = conn.Close(websocket.StatusPolicyViolation, "secret-close-reason-do-not-print")
		})
		stdout, stderr, err := runWebhookListenCmdForTest(t, context.Background(), wssURLFor(streamSrv), tlsConfigForServer(t, streamSrv), "http://localhost:3001/hook", "--write-env", filepath.Join(t.TempDir(), ".env"))
		if ExitCode(err) != 4 || dials.Load() != 1 || !strings.Contains(err.Error(), "1008") {
			t.Fatalf("exit=%d dials=%d err=%v, want exit 4 with 1 dial", ExitCode(err), dials.Load(), err)
		}
		if strings.Contains(stdout+stderr+err.Error(), "secret-close-reason-do-not-print") {
			t.Fatal("close 1008 leaked arbitrary server close reason")
		}
	})
}

func TestWebhookListenFrameValidationAndStrictSafeDisplay(t *testing.T) {
	t.Run("rejects malformed frames, bad GUIDs, accountless on account scope, binary, and >256KiB", func(t *testing.T) {
		oversized := `{"id":"` + listenTestEvent1 + `","event_id":"` + listenTestEvent1 + `","event_type":"charge.event.v1","account_id":"` + listenTestAccount + `","data":{"pad":"` + strings.Repeat("x", maxWebhookListenFrameBytes) + `"}}`
		for _, tc := range []struct {
			name    string
			scope   string
			msgType websocket.MessageType
			payload string
		}{
			{name: "oversized", scope: "account", msgType: websocket.MessageText, payload: oversized},
			{name: "binary", scope: "account", msgType: websocket.MessageBinary, payload: `{"id":"` + listenTestEvent1 + `","event_id":"` + listenTestEvent1 + `","event_type":"charge.event.v1","account_id":"` + listenTestAccount + `","data":{}}`},
			{name: "unexpected outer field", scope: "account", msgType: websocket.MessageText, payload: `{"audience":"organization","id":"` + listenTestEvent1 + `","event_id":"` + listenTestEvent1 + `","event_type":"charge.event.v1","account_id":"` + listenTestAccount + `","data":{}}`},
			{name: "missing id", scope: "account", msgType: websocket.MessageText, payload: `{"event_id":"` + listenTestEvent1 + `","event_type":"charge.event.v1","account_id":"` + listenTestAccount + `","data":{}}`},
			{name: "mismatched id and event_id", scope: "account", msgType: websocket.MessageText, payload: `{"id":"` + listenTestEvent1 + `","event_id":"` + listenTestEvent2 + `","event_type":"charge.event.v1","account_id":"` + listenTestAccount + `","data":{}}`},
			{name: "zero event GUID", scope: "platform", msgType: websocket.MessageText, payload: `{"id":"` + zeroUUID + `","event_id":"` + zeroUUID + `","event_type":"charge.event.v1","account_id":"` + zeroUUID + `","data":{}}`},
			{name: "zero account_id on account scope", scope: "account", msgType: websocket.MessageText, payload: `{"id":"` + listenTestEvent1 + `","event_id":"` + listenTestEvent1 + `","event_type":"customer.created.v1","account_id":"` + zeroUUID + `","data":{}}`},
			{name: "null account_id on account scope", scope: "account", msgType: websocket.MessageText, payload: `{"id":"` + listenTestEvent1 + `","event_id":"` + listenTestEvent1 + `","event_type":"customer.created.v1","account_id":null,"data":{}}`},
			{name: "missing account_id on platform scope", scope: "platform", msgType: websocket.MessageText, payload: `{"id":"` + listenTestEvent1 + `","event_id":"` + listenTestEvent1 + `","event_type":"customer.created.v1","data":{}}`},
			{name: "null account_id on platform scope", scope: "platform", msgType: websocket.MessageText, payload: `{"id":"` + listenTestEvent1 + `","event_id":"` + listenTestEvent1 + `","event_type":"customer.created.v1","account_id":null,"data":{}}`},
			{name: "non-GUID event_id", scope: "account", msgType: websocket.MessageText, payload: `{"id":"evt-1","event_id":"evt-1","event_type":"charge.event.v1","account_id":"` + listenTestAccount + `","data":{}}`},
			{name: "non-GUID account_id on platform scope", scope: "platform", msgType: websocket.MessageText, payload: `{"id":"` + listenTestEvent1 + `","event_id":"` + listenTestEvent1 + `","event_type":"charge.event.v1","account_id":"not-a-guid","data":{}}`},
			{name: "arbitrary event_type", scope: "account", msgType: websocket.MessageText, payload: `{"id":"` + listenTestEvent1 + `","event_id":"` + listenTestEvent1 + `","event_type":"charge;rm -rf","account_id":"` + listenTestAccount + `","data":{}}`},
			{name: "null json", scope: "account", msgType: websocket.MessageText, payload: `null`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				setupWebhookListenEnv(t)
				var localHits atomic.Int32
				localSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					localHits.Add(1)
					w.WriteHeader(http.StatusOK)
				}))
				defer localSrv.Close()

				streamSrv := newTestWSSServer(t, func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("X-Straddle-Scope", tc.scope)
					conn, err := websocket.Accept(w, r, nil)
					if err != nil {
						return
					}
					defer conn.CloseNow()
					readCtx := conn.CloseRead(r.Context())
					_ = conn.Write(readCtx, tc.msgType, []byte(tc.payload))
					<-readCtx.Done()
				})
				_, _, err := runWebhookListenCmdForTest(t, context.Background(), wssURLFor(streamSrv), tlsConfigForServer(t, streamSrv), localSrv.URL, "--write-env", filepath.Join(t.TempDir(), ".env"))
				if ExitCode(err) != 5 || localHits.Load() != 0 {
					t.Fatalf("%s: exit=%d localHits=%d err=%v, want exit 5 and 0 forwards", tc.name, ExitCode(err), localHits.Load(), err)
				}
			})
		}
	})

	t.Run("accepts zero-UUID account_id on platform scope and strips arbitrary data strings", func(t *testing.T) {
		const raw = `{"id":"` + listenTestEvent1 + `","event_id":"` + listenTestEvent1 + `","event_type":"customer.created.v1","account_id":"` + zeroUUID + `","data":{"id":"not-a-uuid-arbitrary","status":"BAD STATUS!","updated_at":"not-a-timestamp","status_details":{"code":"bad code!"}}}`
		ev, err := parseWebhookListenFrame([]byte(raw), "platform")
		if err != nil {
			t.Fatalf("platform zero-UUID parseWebhookListenFrame: %v", err)
		}
		if ev.accountID != "" || ev.resourceID != "" || ev.status != "" || ev.timestamp != "" || ev.returnCode != "" {
			t.Fatalf("unexpected display fields: %+v", ev)
		}
		if string(ev.raw) != raw {
			t.Fatal("raw bytes not preserved")
		}
		if _, err := parseWebhookListenFrame([]byte(raw), "account"); err == nil {
			t.Fatal("account scope accepted zero-UUID account_id")
		}
	})
}

func TestWebhookListenReconnectRetriesPingAndSlowConsumer(t *testing.T) {
	const frame = `{"id":"` + listenTestEvent1 + `","event_id":"` + listenTestEvent1 + `","event_type":"charge.event.v1","account_id":"` + listenTestAccount + `","data":{"id":"` + listenTestCharge + `","status":"paid"}}`

	makeListener := func(t *testing.T, streamSrv *httptest.Server, localURL string, timeout time.Duration, queueCap int) (*webhookListener, *bytes.Buffer, *bytes.Buffer) {
		t.Helper()
		key, err := parseWebhookSecret(webhookTestSecret)
		if err != nil {
			t.Fatal(err)
		}
		target, err := parseLoopbackForwardTarget(localURL)
		if err != nil {
			t.Fatal(err)
		}
		streamHTTP := newWebhookStreamHTTPClient(tlsConfigForServer(t, streamSrv))
		t.Cleanup(streamHTTP.CloseIdleConnections)
		forward := &webhookForwarder{target: target, timeout: timeout, http: loopbackClient(timeout), key: key}
		t.Cleanup(forward.http.CloseIdleConnections)
		var out, warn bytes.Buffer
		return &webhookListener{
			streamURL:     wssURLFor(streamSrv),
			token:         listenTestToken,
			streamHTTP:    streamHTTP,
			forward:       forward,
			out:           &out,
			warn:          &warn,
			asJSON:        true,
			retryDelays:   []time.Duration{5 * time.Millisecond, 10 * time.Millisecond},
			reconnectWait: []time.Duration{5 * time.Millisecond, 10 * time.Millisecond, 15 * time.Millisecond},
			queueCap:      queueCap,
		}, &out, &warn
	}

	t.Run("close 1013 reconnects live without printing close reason", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var delivered atomic.Int32
		localSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			delivered.Add(1)
			w.WriteHeader(http.StatusOK)
			go func() {
				time.Sleep(20 * time.Millisecond)
				cancel()
			}()
		}))
		defer localSrv.Close()

		var dials atomic.Int32
		streamSrv := newTestWSSServer(t, func(w http.ResponseWriter, r *http.Request) {
			n := dials.Add(1)
			if n == 2 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("X-Straddle-Scope", "account")
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer conn.CloseNow()
			readCtx := conn.CloseRead(r.Context())
			if n == 1 {
				_ = conn.Close(websocket.StatusTryAgainLater, "private-overload-reason")
				return
			}
			_ = conn.Write(readCtx, websocket.MessageText, []byte(frame))
			<-readCtx.Done()
		})

		l, out, warn := makeListener(t, streamSrv, localSrv.URL+"/secret", 2*time.Second, 8)
		if err := l.run(ctx); err != nil {
			t.Fatalf("run: %v", err)
		}
		if dials.Load() != 3 || delivered.Load() != 1 || !strings.Contains(out.String(), `"type":"reconnected"`) {
			t.Fatalf("dials=%d delivered=%d out=%s", dials.Load(), delivered.Load(), out.String())
		}
		if strings.Contains(out.String()+warn.String(), "private-overload-reason") {
			t.Fatal("reconnect output leaked server close reason")
		}
	})

	t.Run("reconnect fails on changed X-Straddle-Scope without forwarding", func(t *testing.T) {
		var delivered atomic.Int32
		localSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			delivered.Add(1)
			w.WriteHeader(http.StatusNoContent)
		}))
		defer localSrv.Close()

		var dials atomic.Int32
		scopeSrv := newTestWSSServer(t, func(w http.ResponseWriter, r *http.Request) {
			n := dials.Add(1)
			scope := "account"
			if n > 1 {
				scope = "platform"
			}
			w.Header().Set("X-Straddle-Scope", scope)
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer conn.CloseNow()
			readCtx := conn.CloseRead(r.Context())
			if n == 1 {
				_ = conn.Close(websocket.StatusGoingAway, "")
				return
			}
			_ = conn.Write(readCtx, websocket.MessageText, []byte(frame))
			<-readCtx.Done()
		})

		l, _, _ := makeListener(t, scopeSrv, localSrv.URL+"/hook", time.Second, 4)
		if err := l.run(context.Background()); ExitCode(err) != 4 {
			t.Fatalf("scope change: exit=%d (%v), want 4", ExitCode(err), err)
		}
		if delivered.Load() != 0 {
			t.Fatalf("forwarded %d events after scope change, want 0", delivered.Load())
		}
	})

	t.Run("reconnect stops on 401 and exhausts 3 attempts on 503", func(t *testing.T) {
		var dials atomic.Int32
		authSrv := newTestWSSServer(t, func(w http.ResponseWriter, r *http.Request) {
			if dials.Add(1) == 1 {
				w.Header().Set("X-Straddle-Scope", "account")
				conn, err := websocket.Accept(w, r, nil)
				if err == nil {
					_ = conn.Close(websocket.StatusGoingAway, "")
				}
				return
			}
			w.WriteHeader(http.StatusUnauthorized)
		})
		l, _, _ := makeListener(t, authSrv, "http://127.0.0.1:1", time.Second, 4)
		if err := l.run(context.Background()); ExitCode(err) != 4 || dials.Load() != 2 {
			t.Fatalf("401 reconnect: exit=%d dials=%d err=%v", ExitCode(err), dials.Load(), err)
		}

		dials.Store(0)
		downSrv := newTestWSSServer(t, func(w http.ResponseWriter, r *http.Request) {
			if dials.Add(1) == 1 {
				w.Header().Set("X-Straddle-Scope", "account")
				conn, err := websocket.Accept(w, r, nil)
				if err == nil {
					_ = conn.Close(websocket.StatusGoingAway, "")
				}
				return
			}
			w.WriteHeader(http.StatusServiceUnavailable)
		})
		l2, _, _ := makeListener(t, downSrv, "http://127.0.0.1:1", time.Second, 4)
		if err := l2.run(context.Background()); ExitCode(err) != 5 || dials.Load() != 4 {
			t.Fatalf("503 reconnect: exit=%d dials=%d err=%v", ExitCode(err), dials.Load(), err)
		}
	})

	t.Run("retries 503 twice then succeeds, retries 429 twice then fails, never retries 400 or 302", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var attempts atomic.Int32
		okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			if verifyStandardWebhook(webhookTestSecret, "webhook", r.Header, body) != nil {
				t.Error("bad retry signature")
			}
			if attempts.Add(1) < 3 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusOK)
			go func() {
				time.Sleep(20 * time.Millisecond)
				cancel()
			}()
		}))
		defer okSrv.Close()

		sendOnce := func(t *testing.T) *httptest.Server {
			return newTestWSSServer(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("X-Straddle-Scope", "account")
				conn, err := websocket.Accept(w, r, nil)
				if err != nil {
					return
				}
				defer conn.CloseNow()
				readCtx := conn.CloseRead(r.Context())
				_ = conn.Write(readCtx, websocket.MessageText, []byte(frame))
				<-readCtx.Done()
			})
		}

		l, _, _ := makeListener(t, sendOnce(t), okSrv.URL, 2*time.Second, 4)
		if err := l.run(ctx); err != nil || attempts.Load() != 3 {
			t.Fatalf("503 recovery: err=%v attempts=%d", err, attempts.Load())
		}

		attempts.Store(0)
		limitSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			w.WriteHeader(http.StatusTooManyRequests)
		}))
		defer limitSrv.Close()
		l2, out2, _ := makeListener(t, sendOnce(t), limitSrv.URL+"/hidden/path?q=1", 2*time.Second, 4)
		err := l2.run(context.Background())
		if ExitCode(err) != 1 || attempts.Load() != 3 || !strings.Contains(err.Error(), listenTestEvent1) || strings.Contains(err.Error()+out2.String(), "/hidden/path") {
			t.Fatalf("429 failure: exit=%d attempts=%d err=%v out=%s", ExitCode(err), attempts.Load(), err, out2.String())
		}

		for _, code := range []int{http.StatusBadRequest, http.StatusFound} {
			attempts.Store(0)
			rejSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				attempts.Add(1)
				if code == http.StatusFound {
					http.Redirect(w, r, "/other", http.StatusFound)
					return
				}
				w.WriteHeader(code)
			}))
			l3, _, _ := makeListener(t, sendOnce(t), rejSrv.URL, 2*time.Second, 4)
			rerr := l3.run(context.Background())
			rejSrv.Close()
			if ExitCode(rerr) != 1 || attempts.Load() != 1 {
				t.Fatalf("status %d: exit=%d attempts=%d err=%v", code, ExitCode(rerr), attempts.Load(), rerr)
			}
		}
	})

	t.Run("answers server Ping while local delivery is blocked", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		localEntered := make(chan struct{})
		releaseLocal := make(chan struct{})
		localSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(localEntered)
			<-releaseLocal
			w.WriteHeader(http.StatusOK)
			go func() {
				time.Sleep(20 * time.Millisecond)
				cancel()
			}()
		}))
		defer localSrv.Close()

		pingResult := make(chan error, 1)
		streamSrv := newTestWSSServer(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Straddle-Scope", "account")
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer conn.CloseNow()
			readCtx := conn.CloseRead(r.Context())
			_ = conn.Write(readCtx, websocket.MessageText, []byte(frame))
			<-localEntered
			pingCtx, pingCancel := context.WithTimeout(readCtx, 500*time.Millisecond)
			pingResult <- conn.Ping(pingCtx)
			pingCancel()
			close(releaseLocal)
			<-readCtx.Done()
		})

		l, _, _ := makeListener(t, streamSrv, localSrv.URL, 2*time.Second, 8)
		if err := l.run(ctx); err != nil {
			t.Fatalf("run: %v", err)
		}
		if err := <-pingResult; err != nil {
			t.Fatalf("server Ping failed while local POST was blocked: %v", err)
		}
	})

	t.Run("slow consumer disconnects visibly when channel fills", func(t *testing.T) {
		localEntered := make(chan struct{})
		releaseLocal := make(chan struct{})
		var once sync.Once
		localSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			once.Do(func() { close(localEntered) })
			select {
			case <-releaseLocal:
			case <-r.Context().Done():
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer localSrv.Close()
		defer close(releaseLocal)

		streamSrv := newTestWSSServer(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Straddle-Scope", "account")
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer conn.CloseNow()
			readCtx := conn.CloseRead(r.Context())
			_ = conn.Write(readCtx, websocket.MessageText, []byte(frame))
			<-localEntered
			for range 5 {
				if err := conn.Write(readCtx, websocket.MessageText, []byte(frame)); err != nil {
					return
				}
			}
			<-readCtx.Done()
		})

		l, _, _ := makeListener(t, streamSrv, localSrv.URL, 2*time.Second, 2)
		if err := l.run(context.Background()); err == nil || !strings.Contains(err.Error(), "could not keep up") {
			t.Fatalf("err = %v, want slow-consumer disconnect", err)
		}
	})
}

func TestAgentContextExposesWebhookListenFlags(t *testing.T) {
	setupWebhookListenEnv(t)
	stdout, stderr, err := runRootForAPITest(t, []string{"agent-context"}, "")
	if err != nil {
		t.Fatalf("agent-context: %v\nstderr:\n%s", err, stderr)
	}
	var ctx agentContext
	if err := json.Unmarshal([]byte(stdout), &ctx); err != nil {
		t.Fatalf("parse agent-context: %v", err)
	}
	var listenCmd *agentContextCommand
	for i := range ctx.Commands {
		if ctx.Commands[i].Name == "webhook" {
			for j := range ctx.Commands[i].Subcommands {
				if ctx.Commands[i].Subcommands[j].Name == "listen" {
					listenCmd = &ctx.Commands[i].Subcommands[j]
				}
			}
		}
	}
	if listenCmd == nil {
		t.Fatal("agent-context missing webhook listen")
	}
	got := map[string]bool{}
	for _, f := range listenCmd.Flags {
		got[f.Name] = true
	}
	if !got["write-env"] || !got["secret-stdin"] || !got["force"] {
		t.Fatalf("unexpected webhook listen flags in agent-context: %v", got)
	}
}
