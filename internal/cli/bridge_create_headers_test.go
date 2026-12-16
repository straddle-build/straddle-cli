// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

package cli

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
)

type capturedBridgeRequest struct {
	method  string
	path    string
	headers http.Header
}

func bridgeCreateTanRequiredArgs() []string {
	return []string{
		"--account-type=checking",
		"--customer-id=" + goldenUUID,
		"--routing-number=110000000",
		"--tan=tan-idem-token",
	}
}

func bridgeCreateSpeedchexRequiredArgs() []string {
	return []string{
		"--customer-id=" + goldenUUID,
		"--speedchex-token=speedchex-idem-token",
	}
}

func TestBridgeCreateTanHeadersReachServer(t *testing.T) {
	runBridgeCreateHeadersReachServer(t, "tan", "/v1/bridge/tan", bridgeCreateTanRequiredArgs())
}

func TestBridgeCreateSpeedchexHeadersReachServer(t *testing.T) {
	runBridgeCreateHeadersReachServer(t, "speedchex", "/v1/bridge/speedchex", bridgeCreateSpeedchexRequiredArgs())
}

func TestBridgeCreateStdinHeadersReachServer(t *testing.T) {
	for _, tc := range []struct {
		sub      string
		wantPath string
		stdin    string
	}{
		{
			sub:      "tan",
			wantPath: "/v1/bridge/tan",
			stdin:    `{"account_type":"checking","customer_id":"` + goldenUUID + `","routing_number":"110000000","tan":"tan-idem-token"}`,
		},
		{
			sub:      "speedchex",
			wantPath: "/v1/bridge/speedchex",
			stdin:    `{"customer_id":"` + goldenUUID + `","speedchex_token":"speedchex-idem-token"}`,
		},
	} {
		t.Run(tc.sub, func(t *testing.T) {
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatalf("pipe stdin: %v", err)
			}
			origStdin := os.Stdin
			os.Stdin = r
			t.Cleanup(func() {
				os.Stdin = origStdin
				_ = r.Close()
			})
			if _, err := w.WriteString(tc.stdin); err != nil {
				t.Fatalf("write stdin: %v", err)
			}
			if err := w.Close(); err != nil {
				t.Fatalf("close stdin writer: %v", err)
			}
			runBridgeCreateHeadersReachServer(t, tc.sub, tc.wantPath, []string{"--stdin"})
		})
	}
}

func runBridgeCreateHeadersReachServer(t *testing.T, sub, wantPath string, extraArgs []string) {
	t.Helper()

	var (
		mu       sync.Mutex
		gotReq   capturedBridgeRequest
		requests int
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests++
		gotReq = capturedBridgeRequest{method: r.Method, path: r.URL.Path, headers: r.Header.Clone()}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"id":"created"}}`))
	}))
	t.Cleanup(server.Close)
	isolateSurfaceConfig(t, server.URL)

	headerArgs := []string{
		"--correlation-id=cid-bridge-" + sub,
		"--idempotency-key=idem-bridge-" + sub,
		"--request-id=rid-bridge-" + sub,
	}
	args := append([]string{"--json", "--no-cache", "bridge", "create-" + sub}, extraArgs...)
	args = append(args, headerArgs...)

	if _, _, err := runRootForAPITest(t, args, ""); err != nil {
		t.Fatalf("bridge create-%s returned error: %v", sub, err)
	}

	mu.Lock()
	defer mu.Unlock()
	if requests != 1 {
		t.Fatalf("sent %d requests, want 1", requests)
	}
	if gotReq.method != http.MethodPost || gotReq.path != wantPath {
		t.Fatalf("request = %s %s, want POST %s", gotReq.method, gotReq.path, wantPath)
	}
	for _, tc := range []struct{ header, want string }{
		{"Correlation-Id", "cid-bridge-" + sub},
		{"Idempotency-Key", "idem-bridge-" + sub},
		{"Request-Id", "rid-bridge-" + sub},
	} {
		if got := gotReq.headers.Get(tc.header); got != tc.want {
			t.Errorf("%s header = %q, want %q", tc.header, got, tc.want)
		}
	}
}

func TestBridgeCreateHeadersOmittedWhenFlagsAbsent(t *testing.T) {
	for _, tc := range []struct {
		sub          string
		requiredArgs []string
	}{
		{"tan", bridgeCreateTanRequiredArgs()},
		{"speedchex", bridgeCreateSpeedchexRequiredArgs()},
	} {
		t.Run(tc.sub, func(t *testing.T) {
			var requests int
			var headers http.Header
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				headers = r.Header.Clone()
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"data":{"id":"created"}}`))
			}))
			t.Cleanup(server.Close)
			isolateSurfaceConfig(t, server.URL)

			args := append([]string{"--json", "--no-cache", "bridge", "create-" + tc.sub}, tc.requiredArgs...)
			if _, _, err := runRootForAPITest(t, args, ""); err != nil {
				t.Fatalf("bridge create-%s returned error: %v", tc.sub, err)
			}
			if requests != 1 {
				t.Fatalf("sent %d requests, want 1", requests)
			}
			for _, h := range []string{"Correlation-Id", "Request-Id"} {
				if v := headers.Get(h); v != "" {
					t.Errorf("%s header = %q, want absent when flag not set", h, v)
				}
			}
			if v := headers.Get("Idempotency-Key"); len(v) < 10 || len(v) > 40 {
				t.Errorf("auto-generated Idempotency-Key = %q (len %d), want 10..40 chars", v, len(v))
			}
		})
	}
}

func TestBridgeCreateRetryPreservesIdempotencyKey(t *testing.T) {
	for _, tc := range []struct {
		sub          string
		requiredArgs []string
	}{
		{"tan", bridgeCreateTanRequiredArgs()},
		{"speedchex", bridgeCreateSpeedchexRequiredArgs()},
	} {
		t.Run(tc.sub, func(t *testing.T) {
			var (
				mu       sync.Mutex
				attempts []http.Header
			)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				attempt := len(attempts)
				attempts = append(attempts, r.Header.Clone())
				mu.Unlock()

				if attempt == 0 {
					if hj, ok := w.(http.Hijacker); ok {
						conn, _, err := hj.Hijack()
						if err == nil {
							_ = conn.Close()
							return
						}
					}
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"data":{"id":"created"}}`))
			}))
			t.Cleanup(server.Close)
			isolateSurfaceConfig(t, server.URL)

			args := append([]string{"--json", "--no-cache", "bridge", "create-" + tc.sub}, tc.requiredArgs...)
			args = append(args,
				"--correlation-id=cid-retry-"+tc.sub,
				"--idempotency-key=idem-retry-"+tc.sub,
				"--request-id=rid-retry-"+tc.sub,
			)
			if _, _, err := runRootForAPITest(t, args, ""); err != nil {
				t.Fatalf("bridge create-%s returned error: %v", tc.sub, err)
			}

			mu.Lock()
			defer mu.Unlock()
			if len(attempts) != 2 {
				t.Fatalf("attempts = %d, want 2", len(attempts))
			}
			for i, hdrs := range attempts {
				if got := hdrs.Get("Idempotency-Key"); got != "idem-retry-"+tc.sub {
					t.Errorf("attempt %d Idempotency-Key = %q, want %q", i, got, "idem-retry-"+tc.sub)
				}
				if got := hdrs.Get("Correlation-Id"); got != "cid-retry-"+tc.sub {
					t.Errorf("attempt %d Correlation-Id = %q, want %q", i, got, "cid-retry-"+tc.sub)
				}
				if got := hdrs.Get("Request-Id"); got != "rid-retry-"+tc.sub {
					t.Errorf("attempt %d Request-Id = %q, want %q", i, got, "rid-retry-"+tc.sub)
				}
			}
		})
	}
}

func TestBridgeCreateHeadersDryRunPreview(t *testing.T) {
	for _, tc := range []struct {
		sub          string
		requiredArgs []string
	}{
		{"tan", bridgeCreateTanRequiredArgs()},
		{"speedchex", bridgeCreateSpeedchexRequiredArgs()},
	} {
		t.Run(tc.sub, func(t *testing.T) {
			isolateAPIConfig(t)
			t.Setenv("STRADDLE_API_KEY", "test_key")
			t.Setenv("STRADDLE_BASE_URL", "http://127.0.0.1:1")

			args := append([]string{"--dry-run", "--agent", "bridge", "create-" + tc.sub}, tc.requiredArgs...)
			args = append(args, "--correlation-id=cid-"+tc.sub, "--idempotency-key=idem-"+tc.sub, "--request-id=rid-"+tc.sub)
			_, stderr, err, _ := capturedRun(t, args)
			if err != nil {
				t.Fatalf("dry run returned error: %v", err)
			}
			for _, want := range []string{
				"  Correlation-Id: cid-" + tc.sub + "\n",
				"  Idempotency-Key: idem-" + tc.sub + "\n",
				"  Request-Id: rid-" + tc.sub + "\n",
			} {
				if !strings.Contains(stderr, want) {
					t.Errorf("dry run missing %q\nstderr:\n%s", want, stderr)
				}
			}
		})
	}
}

func TestBridgeCreateRejectsBlankIdempotencyKey(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("sent a request with a blank idempotency key")
	}))
	t.Cleanup(server.Close)
	isolateSurfaceConfig(t, server.URL)
	args := append([]string{"--json", "bridge", "create-tan", "--idempotency-key= \t "}, bridgeCreateTanRequiredArgs()...)
	_, _, err := runRootForAPITest(t, args, "")
	if err == nil || !strings.Contains(err.Error(), "--idempotency-key must not be blank") {
		t.Fatalf("expected blank idempotency key error, got %v", err)
	}
}

func TestBridgeCreateEmptyTracingFlagsOverrideConfig(t *testing.T) {
	requests := make(chan http.Header, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.Header.Clone()
		_, _ = w.Write([]byte(`{"data":{"id":"created"}}`))
	}))
	t.Cleanup(server.Close)
	isolateSurfaceConfig(t, server.URL)
	config := "[headers]\nCorrelation-Id = \"configured\"\nRequest-Id = \"configured\"\n"
	if err := os.WriteFile(os.Getenv("STRADDLE_CONFIG"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	args := append([]string{"--json", "bridge", "create-speedchex"}, bridgeCreateSpeedchexRequiredArgs()...)
	for _, want := range []string{"configured", ""} {
		if want == "" {
			args = append(args, "--correlation-id=", "--request-id=")
		}
		if _, _, err := runRootForAPITest(t, args, ""); err != nil {
			t.Fatal(err)
		}
		select {
		case headers := <-requests:
			for _, name := range []string{"Correlation-Id", "Request-Id"} {
				if got := headers.Get(name); got != want {
					t.Errorf("%s = %q, want %q", name, got, want)
				}
			}
		default:
			t.Fatal("no request received")
		}
	}
}

func TestBridgeCreateHeaderFlagParityWithGenerated(t *testing.T) {
	root := RootCmd()
	sibling, _, err := root.Find([]string{"bridge", "create-bank-account-paykey"})
	if err != nil {
		t.Fatalf("find sibling: %v", err)
	}
	for _, path := range [][]string{
		{"bridge", "create-tan"},
		{"bridge", "create-speedchex"},
		{"bridge", "create-bank-account-paykey"},
		{"charges", "create"},
	} {
		cmd, _, err := root.Find(path)
		if err != nil {
			t.Fatalf("find %v: %v", path, err)
		}
		for _, name := range []string{"correlation-id", "idempotency-key", "request-id"} {
			flag := cmd.Flags().Lookup(name)
			if flag == nil {
				t.Errorf("%s is missing --%s header flag", strings.Join(path, " "), name)
				continue
			}
			wantFlag := sibling.Flags().Lookup(name)
			if flag.Usage != wantFlag.Usage {
				t.Errorf("%s --%s usage = %q, want %q", strings.Join(path, " "), name, flag.Usage, wantFlag.Usage)
			}
		}
	}
}
