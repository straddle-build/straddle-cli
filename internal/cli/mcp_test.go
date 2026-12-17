// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"
)

func makeMCPTestJWT(t *testing.T, envClaim, sub string) string {
	t.Helper()
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	claims := map[string]any{"sub": sub}
	if envClaim != "" {
		claims["environment"] = envClaim
	}
	raw, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	payload := base64.RawURLEncoding.EncodeToString(raw)
	return hdr + "." + payload + ".mcpsyntheticsig000"
}

func writeMCPConfig(t *testing.T, tomlBody string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(tomlBody), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func withMCPTestServer(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewTLSServer(handler)
	prevEndpoint := mcpEndpoint
	prevTransport := mcpHTTPTransport
	mcpEndpoint = srv.URL + "/mcp"
	mcpHTTPTransport = srv.Client().Transport
	t.Cleanup(func() {
		mcpEndpoint = prevEndpoint
		mcpHTTPTransport = prevTransport
		srv.Close()
	})
	return srv
}

type failOnReadReader struct {
	t *testing.T
}

func (r failOnReadReader) Read(_ []byte) (int, error) {
	r.t.Errorf("stdin Read was called before credential validation failed")
	return 0, io.EOF
}

func runMCPStdioCommand(t *testing.T, args []string, stdin io.Reader) (stdout, stderr string, err error) {
	t.Helper()
	var outBuf, errBuf bytes.Buffer
	root := RootCmd()
	root.SetArgs(args)
	root.SetIn(stdin)
	root.SetOut(&outBuf)
	root.SetErr(&errBuf)
	err = root.Execute()
	return outBuf.String(), errBuf.String(), err
}

func TestMCPStdio_CredentialAndFlagBoundaries(t *testing.T) {
	sandboxKey := makeMCPTestJWT(t, "sandbox", "acct_sandbox_01")
	prodKey := makeMCPTestJWT(t, "production", "acct_prod_01")

	cases := []struct {
		name         string
		toml         string
		envAPIKey    string
		envStraddle  string
		args         []string
		wantExit     int
		wantErrSub   string
		forbidKeySub []string
	}{
		{
			name:         "missing sandbox slot exits 4",
			toml:         "",
			args:         []string{"mcp", "stdio"},
			wantExit:     4,
			wantErrSub:   "no saved sandbox credential",
			forbidKeySub: []string{sandboxKey, prodKey},
		},
		{
			name:         "STRADDLE_API_KEY env var is ignored",
			toml:         "",
			envAPIKey:    sandboxKey,
			args:         []string{"mcp", "stdio"},
			wantExit:     4,
			wantErrSub:   "no saved sandbox credential",
			forbidKeySub: []string{sandboxKey, "mcpsyntheticsig000"},
		},
		{
			name:         "missing production slot exits 4 even when sandbox slot exists",
			toml:         fmt.Sprintf("[environments.sandbox]\napi_key = %q\n", sandboxKey),
			args:         []string{"mcp", "stdio", "--env", "production"},
			wantExit:     4,
			wantErrSub:   "no saved production credential",
			forbidKeySub: []string{sandboxKey},
		},
		{
			name:         "legacy sandbox credentials do not satisfy the default environment",
			toml:         fmt.Sprintf("api_key = %q\naccess_token = %q\nauth_header = %q\n", sandboxKey, sandboxKey, "Bearer "+sandboxKey),
			args:         []string{"mcp", "stdio"},
			wantExit:     4,
			wantErrSub:   "no saved sandbox credential",
			forbidKeySub: []string{sandboxKey, "mcpsyntheticsig000"},
		},
		{
			name:         "legacy top-level production api_key does not satisfy --env production",
			toml:         fmt.Sprintf("api_key = %q\n", prodKey),
			args:         []string{"mcp", "stdio", "--env", "production"},
			wantExit:     4,
			wantErrSub:   "no saved production credential",
			forbidKeySub: []string{prodKey, "mcpsyntheticsig000"},
		},
		{
			name:         "production slot containing sandbox-claimed JWT exits 4",
			toml:         fmt.Sprintf("[environments.production]\napi_key = %q\n", sandboxKey),
			args:         []string{"mcp", "stdio", "--env", "production"},
			wantExit:     4,
			wantErrSub:   "belongs to sandbox, not production",
			forbidKeySub: []string{sandboxKey, "mcpsyntheticsig000"},
		},
		{
			name:         "sandbox slot containing production-claimed JWT exits 4",
			toml:         fmt.Sprintf("[environments.sandbox]\napi_key = %q\n", prodKey),
			args:         []string{"mcp", "stdio"},
			wantExit:     4,
			wantErrSub:   "belongs to production, not sandbox",
			forbidKeySub: []string{prodKey, "mcpsyntheticsig000"},
		},
		{
			name:         "explicit empty --env flag exits 2",
			toml:         fmt.Sprintf("[environments.sandbox]\napi_key = %q\n", sandboxKey),
			args:         []string{"mcp", "stdio", "--env", ""},
			wantExit:     2,
			wantErrSub:   "invalid Straddle environment",
			forbidKeySub: []string{sandboxKey},
		},
		{
			name:         "invalid STRADDLE_ENVIRONMENT exits 2",
			toml:         fmt.Sprintf("[environments.sandbox]\napi_key = %q\n", sandboxKey),
			envStraddle:  "staging",
			args:         []string{"mcp", "stdio"},
			wantExit:     2,
			wantErrSub:   "invalid Straddle environment",
			forbidKeySub: []string{sandboxKey},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("STRADDLE_API_KEY", tc.envAPIKey)
			t.Setenv("STRADDLE_ENVIRONMENT", tc.envStraddle)
			cfgPath := writeMCPConfig(t, tc.toml)

			var dialed atomic.Int32
			withMCPTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				dialed.Add(1)
				w.WriteHeader(http.StatusInternalServerError)
			})

			args := append(append([]string{}, tc.args...), "--config", cfgPath)
			stdout, stderr, err := runMCPStdioCommand(t, args, failOnReadReader{t: t})
			if err == nil {
				t.Fatalf("expected error (exit %d), got nil", tc.wantExit)
			}
			if got := ExitCode(err); got != tc.wantExit {
				t.Fatalf("ExitCode = %d, want %d (err=%v)", got, tc.wantExit, err)
			}
			if dialed.Load() != 0 {
				t.Fatalf("upstream dialed %d times before auth/flag failure", dialed.Load())
			}
			if stdout != "" {
				t.Fatalf("stdout must be empty on startup error, got %q", stdout)
			}
			trimmedErr := strings.TrimSpace(stderr)
			if strings.Count(trimmedErr, "\n") != 0 {
				t.Fatalf("stderr must be a single line, got %q", stderr)
			}
			if !strings.Contains(trimmedErr, tc.wantErrSub) {
				t.Fatalf("stderr = %q, want substring %q", stderr, tc.wantErrSub)
			}
			for _, secret := range tc.forbidKeySub {
				if strings.Contains(stdout, secret) || strings.Contains(stderr, secret) {
					t.Fatalf("credential leaked into output")
				}
			}
		})
	}
}

func TestMCPStdio_RejectsUnsupportedFlagsBeforeReadingInput(t *testing.T) {
	t.Setenv("STRADDLE_ENVIRONMENT", "")
	path := writeMCPConfig(t, "[environments.sandbox]\napi_key = 'opaque-test-key'\n")
	for _, args := range [][]string{
		{"--account", "acct_test", "mcp", "stdio"},
		{"mcp", "--profile", "production", "stdio"},
		{"mcp", "stdio", "--dry-run"},
		{"mcp", "stdio", "--data-source", "local"},
		{"mcp", "stdio", "--deliver", "file:output"},
		{"mcp", "stdio", "--rate-limit", "2"},
		{"mcp", "stdio", "--timeout", "1s"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			stdout, stderr, err := runMCPStdioCommand(t, append(args, "--config", path), failOnReadReader{t})
			if err == nil || ExitCode(err) != 2 || stdout != "" || !strings.Contains(stderr, "not supported") {
				t.Fatalf("expected usage error, got stdout=%q stderr=%q err=%v", stdout, stderr, err)
			}
		})
	}
}

func TestMCPStdio_SandboxAndProductionHeadersAndProtocol(t *testing.T) {
	sandboxKey := makeMCPTestJWT(t, "sandbox", "acct_sandbox_02")
	prodKey := makeMCPTestJWT(t, "production", "acct_prod_02")

	t.Run("sandbox omits X-Straddle-Environment and echoes Mcp-Protocol-Version and Mcp-Session-Id", func(t *testing.T) {
		t.Setenv("STRADDLE_API_KEY", "")
		t.Setenv("STRADDLE_ENVIRONMENT", "")
		cfgPath := writeMCPConfig(t, fmt.Sprintf("[environments.sandbox]\napi_key = %q\n", sandboxKey))

		var mu sync.Mutex
		type seenReq struct {
			method          string
			path            string
			auth            string
			contentType     string
			accept          string
			userAgent       string
			hasEnvHeader    bool
			protocolVersion string
			sessionID       string
			body            string
		}
		var seen []seenReq

		withMCPTestServer(t, func(w http.ResponseWriter, r *http.Request) {
			rawBody, _ := io.ReadAll(r.Body)
			_, hasEnv := r.Header["X-Straddle-Environment"]
			mu.Lock()
			seen = append(seen, seenReq{
				method:          r.Method,
				path:            r.URL.Path,
				auth:            r.Header.Get("Authorization"),
				contentType:     r.Header.Get("Content-Type"),
				accept:          r.Header.Get("Accept"),
				userAgent:       r.Header.Get("User-Agent"),
				hasEnvHeader:    hasEnv,
				protocolVersion: r.Header.Get("Mcp-Protocol-Version"),
				sessionID:       r.Header.Get("Mcp-Session-Id"),
				body:            string(rawBody),
			})
			mu.Unlock()

			var env struct {
				Method string `json:"method"`
			}
			_ = json.Unmarshal(rawBody, &env)

			switch env.Method {
			case "initialize":
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Mcp-Session-Id", "sess-test-123")
				_, _ = io.WriteString(w, "{\n  \"jsonrpc\": \"2.0\",\n  \"id\": 1,\n  \"result\": {\"protocolVersion\": \"2025-06-18\"}\n}\n")
			case "notifications/initialized":
				w.WriteHeader(http.StatusAccepted)
			case "tools/list":
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":2,"result":{"tools":[]}}`)
			default:
				w.WriteHeader(http.StatusBadRequest)
			}
		})

		// Feed initialize first, wait for response before sending notification and tools/list,
		// matching real MCP client turn-taking.
		pr, pw := io.Pipe()
		defer pw.Close()
		outR, outW := io.Pipe()
		defer outR.Close()
		var errBuf bytes.Buffer
		done := make(chan error, 1)
		go func() {
			defer outW.Close()
			defer pr.Close()
			root := RootCmd()
			root.SetArgs([]string{"mcp", "stdio", "--config", cfgPath})
			root.SetIn(pr)
			root.SetOut(outW)
			root.SetErr(&errBuf)
			done <- root.Execute()
		}()

		initLine := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`
		_, _ = io.WriteString(pw, "\n   \n"+initLine+"\n")

		reader := bufio.NewReader(outR)
		first, err := reader.ReadString('\n')
		if err != nil || first != "{\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"protocolVersion\":\"2025-06-18\"}}\n" {
			t.Fatalf("initialize reply = %q, err=%v", first, err)
		}

		notifLine := `{"jsonrpc":"2.0","method":"notifications/initialized"}`
		toolsLine := `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`
		_, _ = io.WriteString(pw, notifLine+"\n"+toolsLine+"\n")
		_ = pw.Close()
		rest, err := io.ReadAll(reader)
		if err != nil {
			t.Fatal(err)
		}

		if err := <-done; err != nil {
			t.Fatalf("unexpected error: %v (stderr=%q)", err, errBuf.String())
		}
		if errBuf.String() != "" {
			t.Fatalf("unexpected stderr: %q", errBuf.String())
		}

		if string(rest) != "{\"jsonrpc\":\"2.0\",\"id\":2,\"result\":{\"tools\":[]}}\n" {
			t.Fatalf("expected only tools/list after initialize, got %q", rest)
		}

		if len(seen) != 3 {
			t.Fatalf("saw %d requests, want 3", len(seen))
		}
		for i, req := range seen {
			if req.method != http.MethodPost || req.path != "/mcp" {
				t.Fatalf("req %d: %s %s, want POST /mcp", i, req.method, req.path)
			}
			if req.auth != "Bearer "+sandboxKey {
				t.Fatalf("req %d: unexpected Authorization header", i)
			}
			if req.contentType != "application/json" {
				t.Fatalf("req %d: Content-Type = %q", i, req.contentType)
			}
			if req.accept != "application/json, text/event-stream" {
				t.Fatalf("req %d: Accept = %q", i, req.accept)
			}
			if !strings.HasPrefix(req.userAgent, "straddle-cli/") || !strings.HasSuffix(req.userAgent, " (mcp)") {
				t.Fatalf("req %d: User-Agent = %q", i, req.userAgent)
			}
			if req.hasEnvHeader {
				t.Fatalf("req %d: X-Straddle-Environment must be omitted for sandbox", i)
			}
		}
		if seen[0].body != initLine {
			t.Fatalf("initialize body not forwarded verbatim: got %q, want %q", seen[0].body, initLine)
		}
		if seen[0].protocolVersion != "" {
			t.Fatalf("initialize request itself should not send Mcp-Protocol-Version, got %q", seen[0].protocolVersion)
		}
		for _, req := range seen[1:] {
			if req.protocolVersion != "2025-06-18" || req.sessionID != "sess-test-123" {
				t.Fatalf("missing negotiated headers for %s: version=%q session=%q", req.body, req.protocolVersion, req.sessionID)
			}
		}
	})

	t.Run("STRADDLE_ENVIRONMENT=production selects production slot without --env flag", func(t *testing.T) {
		t.Setenv("STRADDLE_API_KEY", "")
		t.Setenv("STRADDLE_ENVIRONMENT", "production")
		cfgPath := writeMCPConfig(t, fmt.Sprintf("[environments.production]\napi_key = %q\n", prodKey))

		var gotEnvHeader, gotAuth string
		withMCPTestServer(t, func(w http.ResponseWriter, r *http.Request) {
			gotEnvHeader = r.Header.Get("X-Straddle-Environment")
			gotAuth = r.Header.Get("Authorization")
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":"p-env","result":{"ok":true}}`)
		})

		stdout, stderr, err := runMCPStdioCommand(
			t,
			[]string{"mcp", "stdio", "--config", cfgPath},
			strings.NewReader(`{"jsonrpc":"2.0","id":"p-env","method":"tools/list"}`+"\n"),
		)
		if err != nil {
			t.Fatalf("unexpected error: %v (stderr=%q)", err, stderr)
		}
		if gotEnvHeader != "production" || gotAuth != "Bearer "+prodKey {
			t.Fatalf("unexpected production env forwarding: envHeader=%q authMatch=%v", gotEnvHeader, gotAuth == "Bearer "+prodKey)
		}
		if stdout != `{"jsonrpc":"2.0","id":"p-env","result":{"ok":true}}`+"\n" {
			t.Fatalf("stdout = %q", stdout)
		}
	})

	t.Run("production sends X-Straddle-Environment: production", func(t *testing.T) {
		t.Setenv("STRADDLE_API_KEY", "")
		t.Setenv("STRADDLE_ENVIRONMENT", "")
		cfgPath := writeMCPConfig(t, fmt.Sprintf("[environments.production]\napi_key = %q\n", prodKey))

		var gotEnvHeader, gotAuth string
		withMCPTestServer(t, func(w http.ResponseWriter, r *http.Request) {
			gotEnvHeader = r.Header.Get("X-Straddle-Environment")
			gotAuth = r.Header.Get("Authorization")
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":"p1","result":{"ok":true}}`)
		})

		stdout, stderr, err := runMCPStdioCommand(
			t,
			[]string{"mcp", "stdio", "--env", "production", "--config", cfgPath},
			strings.NewReader(`{"jsonrpc":"2.0","id":"p1","method":"tools/list"}`+"\n"),
		)
		if err != nil {
			t.Fatalf("unexpected error: %v (stderr=%q)", err, stderr)
		}
		if gotEnvHeader != "production" {
			t.Fatalf("X-Straddle-Environment = %q, want production", gotEnvHeader)
		}
		if gotAuth != "Bearer "+prodKey {
			t.Fatalf("Authorization did not use production key")
		}
		if stdout != `{"jsonrpc":"2.0","id":"p1","result":{"ok":true}}`+"\n" {
			t.Fatalf("stdout = %q", stdout)
		}
	})
}

func TestMCPStdio_ResponseMappingAndRedaction(t *testing.T) {
	sandboxKey := makeMCPTestJWT(t, "sandbox", "acct_sandbox_03")
	cfgPath := writeMCPConfig(t, fmt.Sprintf("[environments.sandbox]\napi_key = %q\n", sandboxKey))

	t.Run("2xx text/event-stream forwards each data JSON payload as one compact line", func(t *testing.T) {
		t.Setenv("STRADDLE_API_KEY", "")
		t.Setenv("STRADDLE_ENVIRONMENT", "")

		withMCPTestServer(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			_, _ = io.WriteString(w, ": keepalive\n\n")
			_, _ = io.WriteString(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\",\"params\":{\"step\":1}}\n\n")
			_, _ = io.WriteString(w, "data: {\ndata:   \"jsonrpc\": \"2.0\",\ndata:   \"id\": 9,\ndata:   \"result\": {\"done\": true}\ndata: }\n\n")
		})

		stdout, stderr, err := runMCPStdioCommand(
			t,
			[]string{"mcp", "stdio", "--config", cfgPath},
			strings.NewReader(`{"jsonrpc":"2.0","id":9,"method":"tools/call"}`+"\n"),
		)
		if err != nil {
			t.Fatalf("unexpected error: %v (stderr=%q)", err, stderr)
		}
		lines := strings.Split(strings.TrimSuffix(stdout, "\n"), "\n")
		if len(lines) != 2 {
			t.Fatalf("got %d lines (%q), want 2", len(lines), stdout)
		}
		if lines[0] != `{"jsonrpc":"2.0","method":"notifications/progress","params":{"step":1}}` {
			t.Fatalf("sse line 0 = %q", lines[0])
		}
		if lines[1] != `{"jsonrpc":"2.0","id":9,"result":{"done":true}}` {
			t.Fatalf("sse line 1 = %q", lines[1])
		}
	})

	t.Run("non-2xx with JSON-RPC error body is forwarded verbatim", func(t *testing.T) {
		t.Setenv("STRADDLE_API_KEY", "")
		t.Setenv("STRADDLE_ENVIRONMENT", "")

		for _, status := range []int{http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusInternalServerError} {
			status := status
			t.Run(fmt.Sprintf("http_%d", status), func(t *testing.T) {
				withMCPTestServer(t, func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(status)
					_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":11,"error":{"code":-32602,"message":"upstream rpc error"}}`)
				})
				stdout, stderr, err := runMCPStdioCommand(
					t,
					[]string{"mcp", "stdio", "--config", cfgPath},
					strings.NewReader(`{"jsonrpc":"2.0","id":11,"method":"tools/call"}`+"\n"),
				)
				if err != nil {
					t.Fatalf("unexpected error: %v (stderr=%q)", err, stderr)
				}
				if stdout != `{"jsonrpc":"2.0","id":11,"error":{"code":-32602,"message":"upstream rpc error"}}`+"\n" {
					t.Fatalf("stdout = %q", stdout)
				}
			})
		}
	})

	t.Run("401 403 503 synthesize JSON-RPC -32001 with exact id and zero key leakage", func(t *testing.T) {
		t.Setenv("STRADDLE_API_KEY", "")
		t.Setenv("STRADDLE_ENVIRONMENT", "production")

		for _, tc := range []struct {
			status  int
			reqID   string
			wantSub string
		}{
			{status: http.StatusUnauthorized, reqID: `"req-401"`, wantSub: "straddle auth login --env sandbox"},
			{status: http.StatusForbidden, reqID: `403`, wantSub: "not allowed to read customers"},
			{status: http.StatusServiceUnavailable, reqID: `503`, wantSub: "could not verify"},
		} {
			t.Run(fmt.Sprintf("http_%d", tc.status), func(t *testing.T) {
				withMCPTestServer(t, func(w http.ResponseWriter, r *http.Request) {
					// Intentionally echo sensitive-looking WWW-Authenticate and body fragments
					// to prove none of them ever reach stdout or stderr.
					w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token", token="`+sandboxKey+`"`)
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, `{"error":"upstream","leaked":"`+sandboxKey+`"}`)
				})

				// Send both a request (with id) and a notification (without id).
				input := fmt.Sprintf(
					"{\"jsonrpc\":\"2.0\",\"id\":%s,\"method\":\"tools/list\"}\n{\"jsonrpc\":\"2.0\",\"method\":\"notifications/ping\"}\n",
					tc.reqID,
				)
				stdout, stderr, err := runMCPStdioCommand(
					t,
					[]string{"mcp", "stdio", "--env", "sandbox", "--config", cfgPath},
					strings.NewReader(input),
				)
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if strings.Contains(stdout, sandboxKey) || strings.Contains(stderr, sandboxKey) ||
					strings.Contains(stdout, "mcpsyntheticsig000") || strings.Contains(stderr, "mcpsyntheticsig000") ||
					strings.Contains(stdout, "WWW-Authenticate") || strings.Contains(stderr, "WWW-Authenticate") {
					t.Fatalf("secret or auth header leaked: stdout=%q stderr=%q", stdout, stderr)
				}

				lines := strings.Split(strings.TrimSuffix(stdout, "\n"), "\n")
				if len(lines) != 1 {
					t.Fatalf("want exactly 1 stdout line (request only, not notification), got %d: %q", len(lines), stdout)
				}
				var resp struct {
					JSONRPC string          `json:"jsonrpc"`
					ID      json.RawMessage `json:"id"`
					Error   struct {
						Code    int    `json:"code"`
						Message string `json:"message"`
					} `json:"error"`
				}
				if err := json.Unmarshal([]byte(lines[0]), &resp); err != nil {
					t.Fatalf("invalid JSON-RPC stdout line %q: %v", lines[0], err)
				}
				if resp.JSONRPC != "2.0" || string(resp.ID) != tc.reqID || resp.Error.Code != -32001 {
					t.Fatalf("unexpected synthesized error: %+v (id=%s)", resp, string(resp.ID))
				}
				if !strings.Contains(resp.Error.Message, tc.wantSub) {
					t.Fatalf("error message = %q, want substring %q", resp.Error.Message, tc.wantSub)
				}
				if !strings.Contains(stderr, tc.wantSub) {
					t.Fatalf("notification failure should log to stderr, got %q", stderr)
				}
			})
		}
	})

	t.Run("302 redirect is refused and Bearer header never reaches target", func(t *testing.T) {
		t.Setenv("STRADDLE_API_KEY", "")
		t.Setenv("STRADDLE_ENVIRONMENT", "")

		var evilHits atomic.Int32
		evil := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			evilHits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer evil.Close()

		withMCPTestServer(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", evil.URL+"/steal")
			w.WriteHeader(http.StatusFound)
		})

		stdout, stderr, err := runMCPStdioCommand(
			t,
			[]string{"mcp", "stdio", "--config", cfgPath},
			strings.NewReader(`{"jsonrpc":"2.0","id":302,"method":"tools/list"}`+"\n"),
		)
		if err != nil {
			t.Fatalf("unexpected error: %v (stderr=%q)", err, stderr)
		}
		if evilHits.Load() != 0 {
			t.Fatalf("redirect target was contacted %d times!", evilHits.Load())
		}
		if !strings.Contains(stdout, `"id":302`) || !strings.Contains(stdout, `"code":-32001`) || !strings.Contains(stdout, "redirect") {
			t.Fatalf("unexpected stdout on redirect: %q", stdout)
		}
		if strings.Contains(stdout, sandboxKey) || strings.Contains(stderr, sandboxKey) {
			t.Fatalf("key leaked on redirect error")
		}
	})

	t.Run("transport error synthesizes redacted -32001 without leaking key", func(t *testing.T) {
		t.Setenv("STRADDLE_API_KEY", "")
		t.Setenv("STRADDLE_ENVIRONMENT", "")

		prevEndpoint := mcpEndpoint
		prevTransport := mcpHTTPTransport
		mcpEndpoint = "https://mcp.straddle.com/mcp"
		mcpHTTPTransport = roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			return nil, errors.New("dial tcp failed with Bearer " + sandboxKey)
		})
		t.Cleanup(func() {
			mcpEndpoint = prevEndpoint
			mcpHTTPTransport = prevTransport
		})

		stdout, stderr, err := runMCPStdioCommand(
			t,
			[]string{"mcp", "stdio", "--config", cfgPath},
			strings.NewReader(`{"jsonrpc":"2.0","id":"net-1","method":"ping"}`+"\n"),
		)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if strings.Contains(stdout, sandboxKey) || strings.Contains(stderr, sandboxKey) || strings.Contains(stdout, "mcpsyntheticsig000") {
			t.Fatalf("key leaked on transport error: stdout=%q stderr=%q", stdout, stderr)
		}
		if !strings.Contains(stdout, `"id":"net-1"`) || !strings.Contains(stdout, `"code":-32001`) {
			t.Fatalf("unexpected stdout: %q", stdout)
		}
	})
}

func TestMCPStdio_UpstreamReplyBoundaries(t *testing.T) {
	t.Setenv("STRADDLE_ENVIRONMENT", "")
	key := makeMCPTestJWT(t, "sandbox", "reply-boundaries")
	path := writeMCPConfig(t, fmt.Sprintf("[environments.sandbox]\napi_key = %q\n", key))
	const request = `{"jsonrpc":"2.0","method":"tools/list","id":12}`
	const result = `{"jsonrpc":"2.0","id":12,"result":{}}`
	const sse = "text/event-stream"
	const event = "data: " + result + "\n\n"
	previous := mcpHTTPTransport
	t.Cleanup(func() { mcpHTTPTransport = previous })
	for _, tc := range []struct {
		name, contentType string
		status            int
		body              io.Reader
		want              string
	}{
		{"empty", "application/json", 200, strings.NewReader(""), "invalid JSON-RPC"},
		{"gateway JSON", "application/json", 200, strings.NewReader(`{"error":"gateway"}`), "invalid JSON-RPC"},
		{"401 with result", "application/json", 401, strings.NewReader(result), "rejected the saved API key"},
		{"key in error", "application/json", 400, strings.NewReader(`{"jsonrpc":"2.0","id":12,"error":{"code":-1,"message":"` + key + `"}}`), "credential"},
		{"key in result", "application/json", 200, strings.NewReader(`{"jsonrpc":"2.0","id":12,"result":{"text":"` + key + `"}}`), "credential"},
		{"invalid event", sse, 200, strings.NewReader("data: broken\n\n"), "invalid JSON-RPC"},
		{"incomplete stream", sse, 200, strings.NewReader(": heartbeat\n\n"), "ended before"},
		{"oversized stream", sse, 200, io.MultiReader(strings.NewReader(strings.Repeat(":"+strings.Repeat("x", 4094)+"\n", 4096)), strings.NewReader(event)), "exceeded"},
		{"disconnect after result", sse, 200, io.MultiReader(strings.NewReader(event), iotest.ErrReader(io.ErrUnexpectedEOF)), result},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mcpHTTPTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				h := http.Header{"Content-Type": {tc.contentType}}
				return &http.Response{StatusCode: tc.status, Header: h, Body: io.NopCloser(tc.body)}, nil
			})
			out, stderr, err := runMCPStdioCommand(t, []string{"mcp", "stdio", "--config", path}, strings.NewReader(request))
			if err != nil || stderr != "" || strings.Contains(out, key) || strings.Count(out, "\n") != 1 {
				t.Fatal("expected one reply with no credential or diagnostics")
			}
			if tc.want == result {
				if out != result+"\n" {
					t.Fatalf("unexpected result: %s", out)
				}
			} else if !strings.Contains(out, `"id":12`) || !strings.Contains(out, `"code":-32001`) || !strings.Contains(out, tc.want) {
				t.Fatalf("expected correlated %q error, got %s", tc.want, out)
			}
		})
	}
}

func TestMCPStdio_InvalidFramesStayLocal(t *testing.T) {
	t.Setenv("STRADDLE_ENVIRONMENT", "")
	path := writeMCPConfig(t, "[environments.sandbox]\napi_key='opaque-test-key'\n")
	withMCPTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("invalid frame reached hosted endpoint")
	})
	input := "[]\nnot-json\n{\"jsonrpc\":\"2.0\",\"method\":\"\xff\"}\n"
	out, stderr, err := runMCPStdioCommand(t, []string{"mcp", "stdio", "--config", path}, strings.NewReader(input))
	if err != nil || stderr != "" || strings.Count(out, `"code":-32600`) != 3 {
		t.Fatalf("expected three local frame errors: %q, %q, %v", out, stderr, err)
	}
}

func TestMCPStdio_StdinReadError(t *testing.T) {
	t.Setenv("STRADDLE_ENVIRONMENT", "")
	path := writeMCPConfig(t, "[environments.sandbox]\napi_key='opaque-test-key'\n")
	in := iotest.ErrReader(errors.New("failed reading opaque-test-key"))
	out, stderr, err := runMCPStdioCommand(t, []string{"mcp", "stdio", "--config", path}, in)
	if err == nil || !strings.Contains(err.Error(), "stdin read error") || out != "" ||
		strings.Contains(err.Error(), "opaque-test-key") || strings.Contains(stderr, "opaque-test-key") {
		t.Fatal("expected a redacted stdin read error and no stdout")
	}
}

func TestMCPStdio_BrokenOutputStopsSession(t *testing.T) {
	t.Setenv("STRADDLE_ENVIRONMENT", "")
	path := writeMCPConfig(t, "[environments.sandbox]\napi_key='opaque-test-key'\n")
	withMCPTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":3,"result":{}}`)
	})
	in, send := io.Pipe()
	defer send.Close()
	out, write := io.Pipe()
	_ = out.Close()
	cmd := RootCmd()
	cmd.SetArgs([]string{"mcp", "stdio", "--config", path})
	cmd.SetIn(in)
	cmd.SetOut(write)
	cmd.SetErr(io.Discard)
	done := make(chan error, 1)
	go func() { done <- cmd.Execute() }()
	_, _ = io.WriteString(send, `{"jsonrpc":"2.0","id":3,"method":"ping"}`+"\n")
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "stdout write error") {
			t.Fatalf("expected output failure, got %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("still accepting input after stdout failed")
	}
}

func TestMCPStdio_FailedNegotiationAndExpiry(t *testing.T) {
	const initialize = `{"jsonrpc":"2.0","method":"initialize","params":{"protocolVersion":"2025-03-26"},"id":1}`
	const ping = `{"jsonrpc":"2.0","method":"ping","id":2}`
	steps := []struct {
		input, wantSession, wantProtocol string
		status                           int
		session, body                    string
	}{
		{initialize, "", "", 200, "bad", `{"jsonrpc":"2.0","id":1,"error":{"code":-1,"message":"failed"}}`},
		{initialize, "", "", 200, "good", `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-06-18"}}`},
		{ping, "good", "2025-06-18", 503, "bad", ""},
		{ping, "good", "2025-06-18", 404, "", ""},
		{initialize, "", "", 200, "fresh", `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-06-18"}}`},
	}
	f := &mcpForwarder{endpoint: mcpEndpoint, http: newMCPHTTPClient(), apiKey: "opaque-test-key", out: &syncWriter{w: io.Discard}, err: &syncWriter{w: io.Discard}}
	for i, step := range steps {
		f.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Header.Get("Mcp-Session-Id") != step.wantSession || r.Header.Get("Mcp-Protocol-Version") != step.wantProtocol {
				t.Fatalf("unexpected negotiated headers at step %d", i)
			}
			h := http.Header{"Content-Type": {"application/json"}, "Mcp-Session-Id": {step.session}}
			return &http.Response{StatusCode: step.status, Header: h, Body: io.NopCloser(strings.NewReader(step.body))}, nil
		})
		f.forwardLine(t.Context(), []byte(step.input))
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return fn(r)
}

func TestMCPStdio_OversizedLineRejectedLocally(t *testing.T) {
	t.Setenv("STRADDLE_API_KEY", "")
	t.Setenv("STRADDLE_ENVIRONMENT", "")
	sandboxKey := makeMCPTestJWT(t, "sandbox", "acct_sandbox_04")
	cfgPath := writeMCPConfig(t, fmt.Sprintf("[environments.sandbox]\napi_key = %q\n", sandboxKey))

	var upstreamHits atomic.Int32
	withMCPTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			ID int `json:"id"`
		}
		_ = json.Unmarshal(raw, &req)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":{"ok":true}}`, req.ID)
	})

	exactPrefix := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"blob":"`
	exactSuffix := `"}}`
	const limit = 65536
	exact64KiB := exactPrefix + strings.Repeat("a", limit-len(exactPrefix)-len(exactSuffix)) + exactSuffix
	overByOnePrefix := `{"jsonrpc":"2.0","id":98,"method":"tools/call","params":{"blob":"`
	overByOne := overByOnePrefix + strings.Repeat("b", limit-len(overByOnePrefix)-len(exactSuffix)+1) + exactSuffix

	bigPayload := strings.Repeat("x", limit+512)
	oversizedWithID := fmt.Sprintf(`{"jsonrpc":"2.0","id":99,"method":"tools/call","params":{"blob":%q}}`, bigPayload)
	oversizedNoID := fmt.Sprintf(`{"jsonrpc":"2.0","method":"notifications/log","params":{"blob":%q}}`, bigPayload)
	validLine := `{"jsonrpc":"2.0","id":2,"method":"ping"}`
	prefix := `{"jsonrpc":"2.0","method":"tools/call","params":{"blob":"`
	beforeID := `"},"id":`
	splitID := prefix + strings.Repeat("x", limit+1-len(prefix)-len(beforeID)) + beforeID + `123}`

	stdout, stderr, err := runMCPStdioCommand(
		t,
		[]string{"mcp", "stdio", "--config", cfgPath},
		strings.NewReader(exact64KiB+"\n"+overByOne+"\n"+oversizedWithID+"\n"+oversizedNoID+"\n"+splitID+"\n"+validLine+"\n"),
	)
	if err != nil {
		t.Fatalf("unexpected error: %v (stderr=%q)", err, stderr)
	}
	if upstreamHits.Load() != 2 {
		t.Fatalf("upstream received %d requests, want 2 (exact 64 KiB + ping; oversized lines must not be forwarded)", upstreamHits.Load())
	}
	if strings.Count(stderr, "exceeds maximum size") != 2 {
		t.Fatalf("expected stderr for notification and incomplete numeric id, got %q", stderr)
	}

	lines := strings.Split(strings.TrimSuffix(stdout, "\n"), "\n")
	if len(lines) != 4 {
		t.Fatalf("got %d stdout lines (%q), want 4", len(lines), stdout)
	}
	var gotExact, gotOverByOne, gotOversized, gotValid bool
	for _, line := range lines {
		var obj map[string]any
		if err := json.Unmarshal([]byte(line), &obj); err != nil {
			t.Fatalf("invalid JSON line %q: %v", line, err)
		}
		switch obj["id"] {
		case float64(1):
			gotExact = true
		case float64(98):
			errObj, _ := obj["error"].(map[string]any)
			if errObj["code"] != float64(-32600) {
				t.Fatalf("overByOne error code = %v, want -32600", errObj["code"])
			}
			gotOverByOne = true
		case float64(99):
			errObj, _ := obj["error"].(map[string]any)
			if errObj["code"] != float64(-32600) {
				t.Fatalf("oversized error code = %v, want -32600", errObj["code"])
			}
			gotOversized = true
		case float64(2):
			gotValid = true
		}
	}
	if !gotExact || !gotOverByOne || !gotOversized || !gotValid {
		t.Fatalf("missing expected responses: exact=%v overByOne=%v oversized=%v valid=%v stdout=%q",
			gotExact, gotOverByOne, gotOversized, gotValid, stdout)
	}
}

func TestMCPStdio_ConcurrentRequestsAtomicLinesAndEOFDrain(t *testing.T) {
	t.Setenv("STRADDLE_API_KEY", "")
	t.Setenv("STRADDLE_ENVIRONMENT", "")
	sandboxKey := makeMCPTestJWT(t, "sandbox", "acct_sandbox_05")
	cfgPath := writeMCPConfig(t, fmt.Sprintf("[environments.sandbox]\napi_key = %q\n", sandboxKey))

	const total = 16
	var inFlight atomic.Int32
	var maxInFlight atomic.Int32

	withMCPTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		cur := inFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer inFlight.Add(-1)

		raw, _ := io.ReadAll(r.Body)
		var req struct {
			ID int `json:"id"`
		}
		_ = json.Unmarshal(raw, &req)

		// Vary sleep so responses race back out of order and overlap writes.
		time.Sleep(time.Duration((total-req.ID)%5+1) * 5 * time.Millisecond)

		w.Header().Set("Content-Type", "application/json")
		pad := strings.Repeat("p", 2048)
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":{"pad":%q}}`, req.ID, pad)
	})

	var stdinBuf strings.Builder
	for i := 1; i <= total; i++ {
		fmt.Fprintf(&stdinBuf, "{\"jsonrpc\":\"2.0\",\"id\":%d,\"method\":\"tools/call\"}\n", i)
	}

	stdout, stderr, err := runMCPStdioCommand(
		t,
		[]string{"mcp", "stdio", "--config", cfgPath},
		strings.NewReader(stdinBuf.String()),
	)
	if err != nil {
		t.Fatalf("unexpected error: %v (stderr=%q)", err, stderr)
	}
	if stderr != "" {
		t.Fatalf("unexpected stderr: %q", stderr)
	}
	if peak := maxInFlight.Load(); peak > mcpMaxConcurrency {
		t.Fatalf("max concurrent requests = %d, exceeds bound %d", peak, mcpMaxConcurrency)
	}
	if peak := maxInFlight.Load(); peak < 2 {
		t.Fatalf("expected concurrent in-flight requests, max observed = %d", peak)
	}

	lines := strings.Split(strings.TrimSuffix(stdout, "\n"), "\n")
	if len(lines) != total {
		t.Fatalf("got %d lines after EOF drain, want %d", len(lines), total)
	}
	seenIDs := make(map[int]bool, total)
	for _, line := range lines {
		var resp struct {
			JSONRPC string `json:"jsonrpc"`
			ID      int    `json:"id"`
			Result  struct {
				Pad string `json:"pad"`
			} `json:"result"`
		}
		if err := json.Unmarshal([]byte(line), &resp); err != nil {
			t.Fatalf("interleaved or invalid JSON line: %v", err)
		}
		if resp.JSONRPC != "2.0" || len(resp.Result.Pad) != 2048 {
			t.Fatalf("corrupted response for id=%d", resp.ID)
		}
		seenIDs[resp.ID] = true
	}
	if len(seenIDs) != total {
		t.Fatalf("got %d unique response IDs, want %d", len(seenIDs), total)
	}
}

func TestMCPStdio_ContextCancelExitsCleanly(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cause error
	}{
		{"plain cancellation", nil},
		{"signal-like parent cause", errors.New("terminated signal received")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("STRADDLE_API_KEY", "")
			t.Setenv("STRADDLE_ENVIRONMENT", "")
			sandboxKey := makeMCPTestJWT(t, "sandbox", "acct_sandbox_06")
			cfgPath := writeMCPConfig(t, fmt.Sprintf("[environments.sandbox]\napi_key = %q\n", sandboxKey))

			started := make(chan struct{})
			withMCPTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				close(started)
				<-r.Context().Done()
			})

			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			pr, pw := io.Pipe()
			t.Cleanup(func() { _ = pw.Close() })

			var outBuf, errBuf bytes.Buffer
			done := make(chan error, 1)
			go func() {
				root := RootCmd()
				root.SetArgs([]string{"mcp", "stdio", "--config", cfgPath})
				root.SetIn(pr)
				root.SetOut(&outBuf)
				root.SetErr(&errBuf)
				done <- root.ExecuteContext(ctx)
			}()

			_, _ = io.WriteString(pw, "{\"jsonrpc\":\"2.0\",\"method\":\"ping\",\"id\":1}\n")
			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("POST did not reach the server")
			}
			cancel(tc.cause)

			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("expected clean exit on context cancel, got %v (stderr=%q)", err, errBuf.String())
				}
			case <-time.After(3 * time.Second):
				t.Fatal("mcp stdio did not exit promptly after context cancel")
			}
		})
	}
}
