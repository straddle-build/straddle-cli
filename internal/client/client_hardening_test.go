// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

package client

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/straddle-build/straddle-cli/internal/config"
)

// TestClient_CheckRedirectCredentialPolicy pins the redirect credential
// boundary. Go copies Authorization before CheckRedirect and only strips it
// on host changes, so the downgrade case must start with the header already
// present and prove our hook actively deletes it.
func TestClient_CheckRedirectCredentialPolicy(t *testing.T) {
	t.Parallel()

	client := New(&config.Config{
		BaseURL:       "https://api.straddle.com",
		AuthHeaderVal: "Bearer secret123",
	}, time.Second, 0)

	cases := []struct {
		name      string
		from      string
		to        string
		startAuth string
		wantAuth  string
	}{
		{
			name:      "same host https downgrade drops copied credential",
			from:      "https://api.straddle.com/original",
			to:        "http://api.straddle.com/redirected",
			startAuth: "Bearer secret123",
		},
		{
			name:      "same host http keeps credential for loopback-style mocks",
			from:      "http://api.straddle.com/original",
			to:        "http://api.straddle.com/redirected",
			startAuth: "Bearer secret123",
			wantAuth:  "Bearer secret123",
		},
		{
			name:      "same host https keeps credential",
			from:      "https://api.straddle.com/original",
			to:        "https://api.straddle.com/redirected",
			startAuth: "Bearer secret123",
			wantAuth:  "Bearer secret123",
		},
		{
			name: "cross host https does not add credential",
			from: "https://api.straddle.com/original",
			to:   "https://evil.example/redirected",
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			original, err := http.NewRequest(http.MethodGet, tc.from, nil)
			if err != nil {
				t.Fatalf("original request: %v", err)
			}
			target, err := http.NewRequest(http.MethodGet, tc.to, nil)
			if err != nil {
				t.Fatalf("target request: %v", err)
			}
			if tc.startAuth != "" {
				target.Header.Set("Authorization", tc.startAuth)
			}

			if err := client.HTTPClient.CheckRedirect(target, []*http.Request{original}); err != nil {
				t.Fatalf("CheckRedirect() error = %v", err)
			}
			if got := target.Header.Get("Authorization"); got != tc.wantAuth {
				t.Fatalf("Authorization after redirect = %q, want %q", got, tc.wantAuth)
			}
		})
	}
}

// TestClient_APIErrorRedactsReflectedCredentials exercises the real HTTP error
// path: a hostile or misconfigured server that reflects a credential in a 4xx
// body must not leak that credential through APIError.Error().
func TestClient_APIErrorRedactsReflectedCredentials(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		credential string
		body       string
	}{
		{"bearer token", "abc123", `{"msg":"echo Authorization: Bearer abc123"}`},
		{"percent-encoded base64 query key", "fixture%2Bpart%2Fwith%3Dpadding", `{"msg":"echo ?key=fixture%2Bpart%2Fwith%3Dpadding"}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()

			client := New(&config.Config{
				BaseURL:       server.URL,
				AuthHeaderVal: "Bearer abc123",
			}, time.Second, 0)
			client.NoCache = true

			_, err := client.Get("/leak", nil)
			if err == nil {
				t.Fatal("Get() error = nil, want APIError")
			}
			var apiErr *APIError
			if !errors.As(err, &apiErr) {
				t.Fatalf("Get() error type = %T, want *APIError", err)
			}
			msg := err.Error()
			if strings.Contains(msg, tc.credential) {
				t.Fatalf("API error leaked credential: %q", msg)
			}
			if !strings.Contains(msg, "[REDACTED]") {
				t.Fatalf("API error = %q, want redaction marker", msg)
			}
			t.Logf("user-visible API error: %s", msg)
		})
	}
}

func TestClient_GETCacheKeyIncludesHeaderOverrides(t *testing.T) {
	t.Parallel()

	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"tenant":%q}`, r.Header.Get("X-Tenant"))
	}))
	defer server.Close()

	client := New(&config.Config{BaseURL: server.URL}, time.Second, 0)
	client.cacheDir = t.TempDir()

	first, err := client.GetWithHeaders("/cache", nil, map[string]string{"X-Tenant": "one"})
	if err != nil {
		t.Fatalf("first GetWithHeaders: %v", err)
	}
	second, err := client.GetWithHeaders("/cache", nil, map[string]string{"X-Tenant": "two"})
	if err != nil {
		t.Fatalf("second GetWithHeaders: %v", err)
	}
	if !strings.Contains(string(first), `"tenant":"one"`) {
		t.Fatalf("first response = %s, want tenant one", first)
	}
	if !strings.Contains(string(second), `"tenant":"two"`) {
		t.Fatalf("second response = %s, want tenant two", second)
	}
	if requests != 2 {
		t.Fatalf("requests = %d, want 2 distinct cache entries", requests)
	}
}

func TestClient_GETCacheKeyIncludesConfigHeaders(t *testing.T) {
	t.Parallel()

	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"account":%q}`, r.Header.Get("Straddle-Account-Id"))
	}))
	defer server.Close()

	cfg := &config.Config{
		BaseURL: server.URL,
		Headers: map[string]string{
			"Straddle-Account-Id": "acct_one",
		},
	}
	client := New(cfg, time.Second, 0)
	client.cacheDir = t.TempDir()

	first, err := client.Get("/cache", nil)
	if err != nil {
		t.Fatalf("first Get: %v", err)
	}
	cfg.Headers["Straddle-Account-Id"] = "acct_two"
	second, err := client.Get("/cache", nil)
	if err != nil {
		t.Fatalf("second Get: %v", err)
	}
	if !strings.Contains(string(first), `"account":"acct_one"`) {
		t.Fatalf("first response = %s, want acct_one", first)
	}
	if !strings.Contains(string(second), `"account":"acct_two"`) {
		t.Fatalf("second response = %s, want acct_two", second)
	}
	if requests != 2 {
		t.Fatalf("requests = %d, want 2 distinct cache entries", requests)
	}
}

func TestClient_GETCacheDistinguishesAmbiguousTemplateVars(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"path":%q}`, r.URL.Path)
	}))
	defer server.Close()

	cfg := &config.Config{
		BaseURL:      server.URL + "/{x}",
		TemplateVars: map[string]string{"x": "a|template_var:y=b"},
	}
	client := New(cfg, time.Second, 0)
	client.cacheDir = t.TempDir()

	first, err := client.Get("", nil)
	if err != nil {
		t.Fatalf("first Get: %v", err)
	}
	cfg.TemplateVars = map[string]string{"x": "a", "y": "b"}
	second, err := client.Get("", nil)
	if err != nil {
		t.Fatalf("second Get: %v", err)
	}
	if string(first) == string(second) {
		t.Fatalf("responses share a cache entry: %s", second)
	}
	if requests != 2 {
		t.Fatalf("requests = %d, want 2 distinct cache entries", requests)
	}
}

func TestClient_GETCacheDistinguishesAmbiguousParams(t *testing.T) {
	t.Parallel()

	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"query":%q}`, r.URL.RawQuery)
	}))
	defer server.Close()

	client := New(&config.Config{BaseURL: server.URL}, time.Second, 0)
	client.cacheDir = t.TempDir()

	// Naive "k=v" concatenation encodes both maps as "a=bc=d".
	first, err := client.Get("/cache", map[string]string{"a": "b", "c": "d"})
	if err != nil {
		t.Fatalf("first Get: %v", err)
	}
	second, err := client.Get("/cache", map[string]string{"a": "bc=d"})
	if err != nil {
		t.Fatalf("second Get: %v", err)
	}
	if string(first) == string(second) {
		t.Fatalf("responses share a cache entry: %s", second)
	}
	if requests != 2 {
		t.Fatalf("requests = %d, want 2 distinct cache entries", requests)
	}
}

// TestClient_ReadCacheRemovesExpiredFile is the defense-in-depth half of the
// sensitive-envelope cache fix: the 5-minute TTL must govern on-disk retention,
// not just replay eligibility. A body past its TTL (which may contain unmasked
// PII) is deleted when readCache touches it, so it cannot linger until a later
// mutation wholesale-invalidates the cache directory.
func TestClient_ReadCacheRemovesExpiredFile(t *testing.T) {
	t.Parallel()

	client := New(&config.Config{BaseURL: "https://api.example.com"}, time.Second, 0)
	client.cacheDir = t.TempDir()

	path := "/v1/charges/ch_1"
	body := json.RawMessage(`{"id":"ch_1","ssn":"123-45-6789"}`)
	client.writeCache(path, nil, nil, body)
	cacheFile := filepath.Join(client.cacheDir, client.cacheKey(path, nil, nil)+".json")

	past := time.Now().Add(-2 * cacheTTL)
	if err := os.Chtimes(cacheFile, past, past); err != nil {
		t.Fatalf("Chtimes: %v", err)
	}

	if _, ok := client.readCache(path, nil, nil); ok {
		t.Fatal("readCache returned expired entry, want miss")
	}
	if _, err := os.Stat(cacheFile); !os.IsNotExist(err) {
		t.Fatalf("expired cache file still on disk; stat err = %v, want IsNotExist", err)
	}
}

// TestClient_ReadCacheKeepsFreshFile is the positive control for the retention
// change: an entry within its TTL is still served and left on disk.
func TestClient_ReadCacheKeepsFreshFile(t *testing.T) {
	t.Parallel()

	client := New(&config.Config{BaseURL: "https://api.example.com"}, time.Second, 0)
	client.cacheDir = t.TempDir()

	path := "/v1/charges/ch_1"
	body := json.RawMessage(`{"id":"ch_1","status":"pending"}`)
	client.writeCache(path, nil, nil, body)
	cacheFile := filepath.Join(client.cacheDir, client.cacheKey(path, nil, nil)+".json")

	got, ok := client.readCache(path, nil, nil)
	if !ok {
		t.Fatal("readCache missed a fresh entry")
	}
	if string(got) != string(body) {
		t.Fatalf("readCache body = %s, want %s", got, body)
	}
	if _, err := os.Stat(cacheFile); err != nil {
		t.Fatalf("fresh cache file removed; stat err = %v", err)
	}
}

// TestClient_ReadCacheNoFileIsMiss confirms a missing cache entry is a clean
// miss without any removal side effect (regression guard for the Stat-error
// branch split out from the expired branch).
func TestClient_ReadCacheNoFileIsMiss(t *testing.T) {
	t.Parallel()

	client := New(&config.Config{BaseURL: "https://api.example.com"}, time.Second, 0)
	client.cacheDir = t.TempDir()

	if _, ok := client.readCache("/v1/charges/missing", nil, nil); ok {
		t.Fatal("readCache hit a non-existent entry")
	}
}

func TestClient_RetiresLegacyCacheAndVersionsDirectory(t *testing.T) {
	t.Run("normal GET ignores and deletes legacy cache files without altering data.db", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)

		dbDir := filepath.Join(home, ".local", "share", "straddle")
		if err := os.MkdirAll(dbDir, 0o700); err != nil {
			t.Fatalf("MkdirAll dbDir: %v", err)
		}
		dbPath := filepath.Join(dbDir, "data.db")
		wantDB := []byte("SQLite format 3\x00sentinel-ledger-payload")
		if err := os.WriteFile(dbPath, wantDB, 0o600); err != nil {
			t.Fatalf("WriteFile data.db: %v", err)
		}

		var hits int
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits++
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"ch_1","source":"server"}`))
		}))
		defer server.Close()

		cfg := &config.Config{BaseURL: server.URL}
		c := New(cfg, time.Second, 0)

		legacyRoot := filepath.Join(home, ".cache", "straddle", "http")
		if err := os.MkdirAll(legacyRoot, 0o700); err != nil {
			t.Fatalf("MkdirAll legacyRoot: %v", err)
		}
		matchingLegacy := filepath.Join(legacyRoot, c.cacheKey("/v1/charges/ch_1", nil, nil)+".json")
		opaqueLegacy := filepath.Join(legacyRoot, "deadbeef01020304.json")
		for _, path := range []string{matchingLegacy, opaqueLegacy} {
			if err := os.WriteFile(path, []byte(`{"id":"ch_1","source":"legacy-1.1.1"}`), 0o600); err != nil {
				t.Fatalf("seed legacy file %s: %v", path, err)
			}
		}

		got, err := c.Get("/v1/charges/ch_1", nil)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if !strings.Contains(string(got), `"source":"server"`) || hits != 1 {
			t.Fatalf("Get = %s (hits=%d), want fresh server response without legacy replay", got, hits)
		}
		for _, path := range []string{matchingLegacy, opaqueLegacy} {
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("legacy cache file %s still exists (stat err=%v)", path, err)
			}
		}
		v2File := filepath.Join(legacyRoot, "v2", c.cacheKey("/v1/charges/ch_1", nil, nil)+".json")
		if _, err := os.Stat(v2File); err != nil {
			t.Fatalf("expected versioned cache file %s: %v", v2File, err)
		}
		replayed, err := c.Get("/v1/charges/ch_1", nil)
		if err != nil {
			t.Fatalf("second Get: %v", err)
		}
		if hits != 1 || string(replayed) != string(got) {
			t.Fatalf("second Get did not replay versioned cache: hits=%d body=%s", hits, replayed)
		}
		gotDB, err := os.ReadFile(dbPath)
		if err != nil {
			t.Fatalf("ReadFile data.db: %v", err)
		}
		if !bytes.Equal(gotDB, wantDB) {
			t.Fatalf("data.db changed: got %q, want %q", gotDB, wantDB)
		}
	})

	t.Run("first POST retires legacy cache files", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		root := filepath.Join(home, ".cache", "straddle", "http")
		if err := os.MkdirAll(root, 0o700); err != nil {
			t.Fatal(err)
		}
		legacy := filepath.Join(root, "deadbeef01020304.json")
		if err := os.WriteFile(legacy, []byte(`{"old":true}`), 0o600); err != nil {
			t.Fatal(err)
		}

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		}))
		defer server.Close()
		c := New(&config.Config{BaseURL: server.URL}, time.Second, 0)
		if _, _, err := c.Post("/v1/charges", nil); err != nil {
			t.Fatalf("Post: %v", err)
		}
		if _, err := os.Stat(legacy); !os.IsNotExist(err) {
			t.Fatalf("expected legacy cache file to be gone after POST, stat returned %v", err)
		}
	})

	t.Run("NoCache GET retires legacy cache files without writing v2 files", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)

		legacyRoot := filepath.Join(home, ".cache", "straddle", "http")
		if err := os.MkdirAll(legacyRoot, 0o700); err != nil {
			t.Fatalf("MkdirAll legacyRoot: %v", err)
		}
		opaqueLegacy := filepath.Join(legacyRoot, "deadbeef01020304.json")
		if err := os.WriteFile(opaqueLegacy, []byte(`{"ssn":"123-45-6789"}`), 0o600); err != nil {
			t.Fatalf("seed legacy file: %v", err)
		}

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ssn":"123-45-6789"}`))
		}))
		defer server.Close()

		c := New(&config.Config{BaseURL: server.URL}, time.Second, 0)
		c.NoCache = true
		if _, err := c.Get("/v1/representatives/rep_1/unmask", nil); err != nil {
			t.Fatalf("Get: %v", err)
		}
		if _, err := os.Stat(opaqueLegacy); !os.IsNotExist(err) {
			t.Fatalf("legacy cache file still exists after NoCache GET (stat err=%v)", err)
		}
		entries, err := os.ReadDir(legacyRoot)
		if err != nil {
			t.Fatalf("ReadDir legacyRoot: %v", err)
		}
		if len(entries) != 0 {
			t.Fatalf("expected empty http cache dir after NoCache GET, found %d entries", len(entries))
		}
	})

	t.Run("DryRun does not delete legacy cache files", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)

		legacyRoot := filepath.Join(home, ".cache", "straddle", "http")
		if err := os.MkdirAll(legacyRoot, 0o700); err != nil {
			t.Fatalf("MkdirAll legacyRoot: %v", err)
		}
		opaqueLegacy := filepath.Join(legacyRoot, "deadbeef01020304.json")
		if err := os.WriteFile(opaqueLegacy, []byte(`{"old":true}`), 0o600); err != nil {
			t.Fatalf("seed legacy file: %v", err)
		}

		c := New(&config.Config{BaseURL: "https://api.example.com"}, time.Second, 0)
		c.DryRun = true
		if _, err := c.Get("/v1/charges/ch_1", nil); err != nil {
			t.Fatalf("DryRun Get: %v", err)
		}
		if _, err := os.Stat(opaqueLegacy); err != nil {
			t.Fatalf("DryRun removed legacy cache file: %v", err)
		}
	})

	t.Run("fresh client preserves existing v2 entries while retiring legacy files", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)

		var hits int
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits++
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"ch_1","source":"server"}`))
		}))
		defer server.Close()

		first := New(&config.Config{BaseURL: server.URL}, time.Second, 0)
		if _, err := first.Get("/v1/charges/ch_1", nil); err != nil {
			t.Fatalf("first Get: %v", err)
		}
		if hits != 1 {
			t.Fatalf("hits = %d, want 1", hits)
		}

		legacyRoot := filepath.Join(home, ".cache", "straddle", "http")
		strayLegacy := filepath.Join(legacyRoot, "stray-1.1.1.json")
		if err := os.WriteFile(strayLegacy, []byte(`{"stale":true}`), 0o600); err != nil {
			t.Fatalf("seed stray legacy file: %v", err)
		}

		second := New(&config.Config{BaseURL: server.URL}, time.Second, 0)
		got, err := second.Get("/v1/charges/ch_1", nil)
		if err != nil {
			t.Fatalf("second Get: %v", err)
		}
		if hits != 1 || !strings.Contains(string(got), `"source":"server"`) {
			t.Fatalf("second Get did not preserve/replay v2 entry: hits=%d got=%s", hits, got)
		}
		if _, err := os.Stat(strayLegacy); !os.IsNotExist(err) {
			t.Fatalf("stray legacy file still exists (stat err=%v)", err)
		}
	})
}
