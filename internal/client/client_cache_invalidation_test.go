// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

package client

import (
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/straddle-build/straddle-cli/internal/config"
)

// errorBodyReader is a response body that returns a fixed error on the first
// Read, simulating a truncated or dropped response that fails io.ReadAll
// after Do returned successfully (status code and headers already received).
type errorBodyReader struct{ err error }

func (r *errorBodyReader) Read(p []byte) (int, error) { return 0, r.err }

// newCacheTestClient builds a Client whose GET /items response flips from the
// pre-mutation snapshot to the post-mutation snapshot after the first call.
// This lets a test distinguish a stale cache hit (old) from a fresh fetch
// (new) without inspecting the cache directory directly. The returned counter
// tallies mutating requests the transport observed, proving the write reached
// the wire.
func newCacheTestClient(t *testing.T, mutateFn func(*http.Response, *http.Request) (*http.Response, error)) (*Client, *atomic.Int32) {
	t.Helper()
	var getCount atomic.Int32
	var mutateCount atomic.Int32
	c := New(&config.Config{BaseURL: "https://api.example.com"}, time.Second, 0)
	c.cacheDir = t.TempDir()
	c.HTTPClient.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodGet && req.URL.Path == "/items" {
			n := getCount.Add(1)
			body := `{"items":["old","new"]}`
			if n == 1 {
				body = `{"items":["old"]}`
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(body)),
			}, nil
		}
		mutateCount.Add(1)
		resp := &http.Response{
			Header: http.Header{"Content-Type": []string{"application/json"}},
		}
		return mutateFn(resp, req)
	})
	return c, &mutateCount
}

// TestClient_MutationReachingWireInvalidatesCache verifies that a mutating
// request which reaches the transport invalidates the GET disk cache
// regardless of outcome. The success branch already invalidated, but every
// error exit after Do (5xx/429 retries exhausted, transport error, 4xx
// client error, io.ReadAll failure, NonRetryable transport error) previously
// skipped invalidation, leaving a stale snapshot for the next GET.
func TestClient_MutationReachingWireInvalidatesCache(t *testing.T) {
	cases := []struct {
		name         string
		method       string
		mutateFn     func(*http.Response, *http.Request) (*http.Response, error)
		wantAttempts int32
		wantSuccess  bool
	}{
		{
			name:   "POST 5xx after retries exhausted",
			method: http.MethodPost,
			mutateFn: func(resp *http.Response, _ *http.Request) (*http.Response, error) {
				resp.StatusCode = http.StatusServiceUnavailable
				resp.Body = io.NopCloser(strings.NewReader(`{"error":"failed"}`))
				return resp, nil
			},
			wantAttempts: 4,
		},
		{
			name:   "POST 429 after retries exhausted",
			method: http.MethodPost,
			mutateFn: func(resp *http.Response, _ *http.Request) (*http.Response, error) {
				resp.StatusCode = http.StatusTooManyRequests
				resp.Header.Set("Retry-After", "1")
				resp.Body = io.NopCloser(strings.NewReader(`{"error":"slow down"}`))
				return resp, nil
			},
			wantAttempts: 4,
		},
		{
			name:   "POST transport error after retries exhausted",
			method: http.MethodPost,
			mutateFn: func(_ *http.Response, _ *http.Request) (*http.Response, error) {
				return nil, errors.New("connection reset by peer")
			},
			wantAttempts: 4,
		},
		{
			name:   "POST non-retryable transport error",
			method: http.MethodPost,
			mutateFn: func(_ *http.Response, _ *http.Request) (*http.Response, error) {
				return nil, NonRetryable(errors.New("permanent failure"))
			},
			wantAttempts: 1,
		},
		{
			name:   "POST 4xx client error (not retried)",
			method: http.MethodPost,
			mutateFn: func(resp *http.Response, _ *http.Request) (*http.Response, error) {
				resp.StatusCode = http.StatusBadRequest
				resp.Body = io.NopCloser(strings.NewReader(`{"error":"bad request"}`))
				return resp, nil
			},
			wantAttempts: 1,
		},
		{
			name:   "POST io.ReadAll failure (truncated 200 response)",
			method: http.MethodPost,
			mutateFn: func(resp *http.Response, _ *http.Request) (*http.Response, error) {
				resp.StatusCode = http.StatusOK
				resp.Body = io.NopCloser(&errorBodyReader{err: io.ErrUnexpectedEOF})
				return resp, nil
			},
			wantAttempts: 1,
		},
		{
			name:   "PUT 5xx after retries exhausted",
			method: http.MethodPut,
			mutateFn: func(resp *http.Response, _ *http.Request) (*http.Response, error) {
				resp.StatusCode = http.StatusBadGateway
				resp.Body = io.NopCloser(strings.NewReader(`{"error":"failed"}`))
				return resp, nil
			},
			wantAttempts: 4,
		},
		{
			name:   "DELETE 5xx after retries exhausted",
			method: http.MethodDelete,
			mutateFn: func(resp *http.Response, _ *http.Request) (*http.Response, error) {
				resp.StatusCode = http.StatusGatewayTimeout
				resp.Body = io.NopCloser(strings.NewReader(`{"error":"failed"}`))
				return resp, nil
			},
			wantAttempts: 4,
		},
		{
			name:   "PATCH 5xx after retries exhausted",
			method: http.MethodPatch,
			mutateFn: func(resp *http.Response, _ *http.Request) (*http.Response, error) {
				resp.StatusCode = http.StatusInternalServerError
				resp.Body = io.NopCloser(strings.NewReader(`{"error":"failed"}`))
				return resp, nil
			},
			wantAttempts: 4,
		},
		{
			name:   "POST success (regression: success still invalidates)",
			method: http.MethodPost,
			mutateFn: func(resp *http.Response, _ *http.Request) (*http.Response, error) {
				resp.StatusCode = http.StatusOK
				resp.Body = io.NopCloser(strings.NewReader(`{"ok":true}`))
				return resp, nil
			},
			wantAttempts: 1,
			wantSuccess:  true,
		},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client, mutateCount := newCacheTestClient(t, tc.mutateFn)

				// 1. Populate the GET cache with the pre-mutation snapshot.
				first, err := client.Get("/items", nil)
				if err != nil {
					t.Fatalf("first Get: %v", err)
				}
				if !strings.Contains(string(first), `"old"`) || strings.Contains(string(first), `"new"`) {
					t.Fatalf("first Get = %s, want stale snapshot with only \"old\"", first)
				}

				// 2. Attempt the mutating request.
				var body any = map[string]any{"amount": 100}
				if tc.method == http.MethodDelete {
					body = nil
				}
				_, _, err = client.do(tc.method, "/items", nil, body, nil)
				if tc.wantSuccess {
					if err != nil {
						t.Fatalf("do() error = %v, want nil (success)", err)
					}
				} else {
					if err == nil {
						t.Fatal("do() error = nil, want the failure from the transport")
					}
				}
				if got := mutateCount.Load(); got != tc.wantAttempts {
					t.Fatalf("mutation attempts = %d, want %d", got, tc.wantAttempts)
				}

				// 3. The next GET must NOT return the stale cached snapshot.
				second, err := client.Get("/items", nil)
				if err != nil {
					t.Fatalf("second Get: %v", err)
				}
				if !strings.Contains(string(second), `"new"`) {
					t.Fatalf("BUG CONFIRMED: second Get returned stale cached snapshot: %q instead of fresh server data containing \"new\"", string(second))
				}
			})
		})
	}
}

// TestClient_ReadOrPreWireFailureDoesNotInvalidateCache verifies that the
// deferred invalidation is correctly gated: GET errors, read-only-on-POST
// (PostQuery) errors, and pre-wire failures (ConfirmWrite rejection,
// conflicting Idempotency-Key) must not evict a warm cache because no
// mutation could have reached the server.
func TestClient_ReadOrPreWireFailureDoesNotInvalidateCache(t *testing.T) {
	cases := []struct {
		name string
		// setup runs the operation expected to fail without invalidating.
		setup func(t *testing.T, client *Client)
	}{
		{
			name: "GET 5xx on a different path preserves cache",
			setup: func(t *testing.T, client *Client) {
				_, err := client.Get("/error", nil)
				if err == nil {
					t.Fatal("Get(/error) error = nil, want 5xx exhaustion")
				}
			},
		},
		{
			name: "PostQuery 5xx after retries preserves cache",
			setup: func(t *testing.T, client *Client) {
				_, _, err := client.PostQueryWithParams("/items", nil, map[string]any{"q": "test"})
				if err == nil {
					t.Fatal("PostQueryWithParams error = nil, want 5xx exhaustion")
				}
			},
		},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				mutateFn := func(resp *http.Response, req *http.Request) (*http.Response, error) {
					if req.URL.Path == "/error" && req.Method == http.MethodGet {
						resp.StatusCode = http.StatusServiceUnavailable
						resp.Body = io.NopCloser(strings.NewReader(`{"error":"failed"}`))
						return resp, nil
					}
					resp.StatusCode = http.StatusServiceUnavailable
					resp.Body = io.NopCloser(strings.NewReader(`{"error":"failed"}`))
					return resp, nil
				}
				client, _ := newCacheTestClient(t, mutateFn)

				// 1. Populate the GET cache with the pre-mutation snapshot.
				first, err := client.Get("/items", nil)
				if err != nil {
					t.Fatalf("first Get: %v", err)
				}
				if !strings.Contains(string(first), `"old"`) || strings.Contains(string(first), `"new"`) {
					t.Fatalf("first Get = %s, want stale snapshot with only \"old\"", first)
				}

				// 2. Run the non-mutating or pre-wire failure.
				tc.setup(t, client)

				// 3. The next GET must return the cached snapshot (not invalidated).
				second, err := client.Get("/items", nil)
				if err != nil {
					t.Fatalf("second Get: %v", err)
				}
				if strings.Contains(string(second), `"new"`) {
					t.Fatalf("cache was unexpectedly invalidated: second Get returned %s, want cached snapshot", string(second))
				}
				if !strings.Contains(string(second), `"old"`) {
					t.Fatalf("second Get = %s, want cached snapshot containing \"old\"", string(second))
				}
			})
		})
	}

	// Pre-wire failures return before the deferred invalidation is even
	// registered, so they cannot evict the cache. These use a transport
	// that would return errors if called — proving the request never
	// reached the wire.
	t.Run("ConfirmWrite rejection preserves cache", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			mutateFn := func(resp *http.Response, _ *http.Request) (*http.Response, error) {
				resp.StatusCode = http.StatusOK
				resp.Body = io.NopCloser(strings.NewReader(`{"ok":true}`))
				return resp, nil
			}
			client, mutateCount := newCacheTestClient(t, mutateFn)
			client.ConfirmWrite = func(method, targetURL string) error {
				return errors.New("user declined")
			}

			first, err := client.Get("/items", nil)
			if err != nil {
				t.Fatalf("first Get: %v", err)
			}
			if !strings.Contains(string(first), `"old"`) {
				t.Fatalf("first Get = %s, want \"old\"", first)
			}

			_, _, err = client.Post("/items", map[string]any{"amount": 100})
			if err == nil || !strings.Contains(err.Error(), "declined") {
				t.Fatalf("Post error = %v, want ConfirmWrite rejection", err)
			}
			if got := mutateCount.Load(); got != 0 {
				t.Fatalf("mutation attempts = %d, want 0 (pre-wire rejection)", got)
			}

			second, err := client.Get("/items", nil)
			if err != nil {
				t.Fatalf("second Get: %v", err)
			}
			if strings.Contains(string(second), `"new"`) {
				t.Fatalf("cache invalidated by pre-wire ConfirmWrite rejection: %s", second)
			}
		})
	})

	t.Run("conflicting Idempotency-Key preserves cache", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			mutateFn := func(resp *http.Response, _ *http.Request) (*http.Response, error) {
				resp.StatusCode = http.StatusOK
				resp.Body = io.NopCloser(strings.NewReader(`{"ok":true}`))
				return resp, nil
			}
			client, mutateCount := newCacheTestClient(t, mutateFn)

			first, err := client.Get("/items", nil)
			if err != nil {
				t.Fatalf("first Get: %v", err)
			}
			if !strings.Contains(string(first), `"old"`) {
				t.Fatalf("first Get = %s, want \"old\"", first)
			}

			headers := map[string]string{
				"Idempotency-Key": "caller-key-0001",
				"idempotency-key": "caller-key-0002",
			}
			_, _, err = client.PostWithHeaders("/items", map[string]any{"amount": 100}, headers)
			if err == nil || !strings.Contains(err.Error(), "conflicting Idempotency-Key values") {
				t.Fatalf("PostWithHeaders error = %v, want conflicting Idempotency-Key values", err)
			}
			if got := mutateCount.Load(); got != 0 {
				t.Fatalf("mutation attempts = %d, want 0 (pre-wire conflict)", got)
			}

			second, err := client.Get("/items", nil)
			if err != nil {
				t.Fatalf("second Get: %v", err)
			}
			if strings.Contains(string(second), `"new"`) {
				t.Fatalf("cache invalidated by pre-wire idempotency conflict: %s", second)
			}
		})
	})
}

// TestClient_NoCacheMutationStillInvalidatesExistingCache verifies that
// running a mutating request with NoCache=true still evicts previously cached
// GET responses so subsequent cache-enabled reads do not return stale data.
func TestClient_NoCacheMutationStillInvalidatesExistingCache(t *testing.T) {
	cases := []struct {
		name       string
		statusCode int
		body       string
		wantErr    bool
	}{
		{
			name:       "200_success",
			statusCode: http.StatusOK,
			body:       `{"id":"ok"}`,
			wantErr:    false,
		},
		{
			name:       "503_exhausted",
			statusCode: http.StatusServiceUnavailable,
			body:       `{"error":"failed"}`,
			wantErr:    true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				mutateFn := func(resp *http.Response, _ *http.Request) (*http.Response, error) {
					resp.StatusCode = tc.statusCode
					resp.Body = io.NopCloser(strings.NewReader(tc.body))
					return resp, nil
				}
				client, _ := newCacheTestClient(t, mutateFn)

				before, err := client.Get("/items", nil)
				if err != nil {
					t.Fatalf("priming Get: %v", err)
				}
				if !strings.Contains(string(before), `"old"`) {
					t.Fatalf("priming Get = %s, want old snapshot", before)
				}

				client.NoCache = true
				_, _, err = client.Post("/items", map[string]any{"amount": 100})
				if tc.wantErr && err == nil {
					t.Fatal("Post error = nil, want error")
				}
				if !tc.wantErr && err != nil {
					t.Fatalf("Post unexpected error: %v", err)
				}

				client.NoCache = false
				after, err := client.Get("/items", nil)
				if err != nil {
					t.Fatalf("post-mutation Get: %v", err)
				}
				if !strings.Contains(string(after), `"new"`) {
					t.Fatalf("post-mutation Get = %s, want fresh snapshot after NoCache mutation", after)
				}
			})
		})
	}
}

// TestClient_InvalidateCacheRemovesDirWhenCacheEnabled verifies the positive
// counterpart: when caching is enabled, a failed mutation removes the cache
// directory so the next read cannot serve stale data.
func TestClient_InvalidateCacheRemovesDirWhenCacheEnabled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mutateFn := func(resp *http.Response, _ *http.Request) (*http.Response, error) {
			resp.StatusCode = http.StatusServiceUnavailable
			resp.Body = io.NopCloser(strings.NewReader(`{"error":"failed"}`))
			return resp, nil
		}
		client, _ := newCacheTestClient(t, mutateFn)
		// NoCache is false (default) — caching is enabled.

		// Populate the cache to prove the directory exists before the mutation.
		if _, err := client.Get("/items", nil); err != nil {
			t.Fatalf("first Get: %v", err)
		}
		cacheEntries, err := os.ReadDir(client.cacheDir)
		if err != nil {
			t.Fatalf("read cache dir before mutation: %v", err)
		}
		if len(cacheEntries) == 0 {
			t.Fatal("cache dir has no entries after a successful GET")
		}

		_, _, err = client.Post("/items", map[string]any{"amount": 100})
		if err == nil {
			t.Fatal("Post error = nil, want 5xx exhaustion")
		}

		if _, statErr := os.Stat(client.cacheDir); statErr == nil {
			entries, _ := os.ReadDir(client.cacheDir)
			t.Fatalf("cache dir still exists with %d entries after failed mutation", len(entries))
		}
	})
}
