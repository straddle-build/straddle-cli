// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

package cli

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// httpCacheFiles lists the read-through HTTP GET cache files the CLI wrote
// under $HOME/.cache/straddle/http for the current test HOME. Returns nil when
// the directory does not exist (e.g. writeCache was never called because the
// read forced client.NoCache).
func httpCacheFiles(t *testing.T) []string {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("UserHomeDir: %v", err)
	}
	dir := filepath.Join(home, ".cache", "straddle", "http")
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatalf("ReadDir(%s): %v", dir, err)
	}
	var files []string
	for _, e := range entries {
		if !e.IsDir() {
			files = append(files, filepath.Join(dir, e.Name()))
		}
	}
	return files
}

// TestExecuteSurfaceDoesNotPersistSensitiveUnmaskResponse is the primary
// regression for the PII-retention bug: an unmask/reveal surface read must
// never write its response body to the read-through HTTP GET cache on disk,
// mirroring writeThroughCache's exclusion from the SQLite store. The non-
// sensitive control proves the same harness does persist a response, so the
// sensitive result is not a false negative from caching being globally off.
//
// No t.Parallel(): runRootForAPITest drives the process-global RootCmd and
// the cobra flag set, which is not safe to run concurrently.
func TestExecuteSurfaceDoesNotPersistSensitiveUnmaskResponse(t *testing.T) {
	cases := []struct {
		name       string
		args       []string
		wantCached bool
	}{
		{
			name:       "unmask representative response is not cached",
			args:       []string{"--json", "--data-source", "live", "representatives", "unmask", "get", "test-rep-123"},
			wantCached: false,
		},
		{
			name:       "non-sensitive charges response is cached (control)",
			args:       []string{"--json", "--data-source", "live", "charges", "get", "ch_1"},
			wantCached: true,
		},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			isolateAPIConfig(t)
			t.Setenv("STRADDLE_API_KEY", "test_key")

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"data":{"id":"x","ssn":"123-45-6789","dob":"1980-01-01","address":"123 Secret St"},"meta":{},"response_type":"object"}`))
			}))
			defer server.Close()
			t.Setenv("STRADDLE_BASE_URL", server.URL)

			stdout, _, err := runRootForAPITest(t, tc.args, "")
			if err != nil {
				t.Fatalf("%s returned error: %v", tc.name, err)
			}
			// The live read must still succeed and return the unmasked body;
			// only the cache write is suppressed.
			if !strings.Contains(stdout, "123-45-6789") {
				t.Fatalf("%s: live response body not returned; stdout=%s", tc.name, stdout)
			}

			files := httpCacheFiles(t)
			switch {
			case tc.wantCached && len(files) == 0:
				t.Fatalf("%s: expected a cached response file under the HTTP cache dir, found none (control failure)", tc.name)
			case !tc.wantCached && len(files) > 0:
				body, _ := os.ReadFile(files[0])
				t.Fatalf("%s: sensitive response was persisted to the HTTP cache at %s; body=%s", tc.name, files[0], body)
			}
		})
	}
}

// TestExecuteSurfaceUnmaskReplayDoesNotHitDisk proves a second identical
// unmask read re-dials the API rather than replaying a cached copy: there must
// be no on-disk entry to replay from, and the live server must see both reads.
func TestExecuteSurfaceUnmaskReplayDoesNotHitDisk(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	isolateAPIConfig(t)
	t.Setenv("STRADDLE_API_KEY", "test_key")

	hits := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"id":"test-rep-123","ssn":"123-45-6789"},"meta":{},"response_type":"object"}`))
	}))
	defer server.Close()
	t.Setenv("STRADDLE_BASE_URL", server.URL)

	args := []string{"--json", "--data-source", "live", "representatives", "unmask", "get", "test-rep-123"}
	if _, _, err := runRootForAPITest(t, args, ""); err != nil {
		t.Fatalf("first unmask get: %v", err)
	}
	if _, _, err := runRootForAPITest(t, args, ""); err != nil {
		t.Fatalf("second unmask get: %v", err)
	}
	if hits != 2 {
		t.Fatalf("server hits = %d, want 2 (unmask must never replay from the HTTP cache)", hits)
	}
	if files := httpCacheFiles(t); len(files) > 0 {
		body, _ := os.ReadFile(files[0])
		t.Fatalf("unmask response persisted to HTTP cache; body=%s", body)
	}
}
