// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

package cli

import (
	"bytes"
	"io/fs"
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
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		return nil
	}
	var files []string
	err = filepath.WalkDir(dir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !d.IsDir() {
			files = append(files, path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("WalkDir(%s): %v", dir, err)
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

func TestAPIPassthroughGETDoesNotCacheOrReplay(t *testing.T) {
	cases := []struct {
		name string
		path string
	}{
		{name: "unmask path", path: "/v1/charges/ch_1/unmask"},
		{name: "unmasked path", path: "/v1/customers/cust_1/unmasked"},
		{name: "reveal path", path: "/v1/paykeys/pk_1/reveal"},
		{name: "ordinary path", path: "/v1/charges/ch_1"},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			isolateAPIConfig(t)
			t.Setenv("STRADDLE_API_KEY", "test_key")

			hits := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits++
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"data":{"id":"x","ssn":"123-45-6789"},"meta":{},"response_type":"object"}`))
			}))
			defer server.Close()
			t.Setenv("STRADDLE_BASE_URL", server.URL)

			args := []string{"--json", "api", "get", tc.path}
			for i := range 2 {
				stdout, _, err := runRootForAPITest(t, args, "")
				if err != nil {
					t.Fatalf("api get run %d: %v", i+1, err)
				}
				if !strings.Contains(stdout, "123-45-6789") {
					t.Fatalf("run %d missing response body: %s", i+1, stdout)
				}
			}
			if hits != 2 {
				t.Fatalf("server hits = %d, want 2 (raw api get must not replay cache)", hits)
			}
			if files := httpCacheFiles(t); len(files) > 0 {
				body, _ := os.ReadFile(files[0])
				t.Fatalf("raw api get wrote HTTP cache file %s: %s", files[0], body)
			}
		})
	}
}

func TestAPIPassthroughGETIgnoresPreSeededCacheWhileTypedGETStillCaches(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	isolateAPIConfig(t)
	t.Setenv("STRADDLE_API_KEY", "test_key")

	hits := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.Header().Set("Content-Type", "application/json")
		if hits == 1 {
			_, _ = w.Write([]byte(`{"data":{"id":"ch_1","status":"first"},"meta":{},"response_type":"object"}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":{"id":"ch_1","status":"fresh"},"meta":{},"response_type":"object"}`))
	}))
	defer server.Close()
	t.Setenv("STRADDLE_BASE_URL", server.URL)

	typedArgs := []string{"--json", "--data-source", "live", "charges", "get", "ch_1"}
	firstTyped, _, err := runRootForAPITest(t, typedArgs, "")
	if err != nil {
		t.Fatalf("first typed charges get: %v", err)
	}
	if !strings.Contains(firstTyped, "first") {
		t.Fatalf("first typed stdout = %s, want first", firstTyped)
	}
	if files := httpCacheFiles(t); len(files) == 0 {
		t.Fatal("typed non-sensitive GET did not write HTTP cache file")
	}

	secondTyped, _, err := runRootForAPITest(t, typedArgs, "")
	if err != nil {
		t.Fatalf("second typed charges get: %v", err)
	}
	if !strings.Contains(secondTyped, "first") || hits != 1 {
		t.Fatalf("typed GET did not replay cache: hits=%d stdout=%s", hits, secondTyped)
	}

	rawOut, _, err := runRootForAPITest(t, []string{"--json", "api", "get", "/v1/charges/ch_1"}, "")
	if err != nil {
		t.Fatalf("raw api get: %v", err)
	}
	if hits != 2 {
		t.Fatalf("hits = %d, want 2 (raw api get replayed pre-seeded cache)", hits)
	}
	if !strings.Contains(rawOut, "fresh") {
		t.Fatalf("raw api get stdout = %s, want fresh response from server", rawOut)
	}
}

func TestUpgradeRetiresLegacyHTTPCacheWithoutAlteringDataDB(t *testing.T) {
	cases := []struct {
		name       string
		args       []string
		wantCached bool
	}{
		{
			name:       "typed non-sensitive read retires legacy files and caches in v2",
			args:       []string{"--json", "--data-source", "live", "charges", "get", "ch_1"},
			wantCached: true,
		},
		{
			name:       "raw api get unmask retires legacy files and leaves zero cache files",
			args:       []string{"--json", "api", "get", "/v1/charges/ch_1/unmask"},
			wantCached: false,
		},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			isolateAPIConfig(t)
			t.Setenv("STRADDLE_API_KEY", "test_key")

			dbDir := filepath.Join(home, ".local", "share", "straddle")
			if err := os.MkdirAll(dbDir, 0o700); err != nil {
				t.Fatalf("MkdirAll dbDir: %v", err)
			}
			dbPath := filepath.Join(dbDir, "data.db")
			wantDB := []byte("SQLite format 3\x00sentinel-ledger-data")
			if err := os.WriteFile(dbPath, wantDB, 0o600); err != nil {
				t.Fatalf("WriteFile data.db: %v", err)
			}

			legacyDir := filepath.Join(home, ".cache", "straddle", "http")
			if err := os.MkdirAll(legacyDir, 0o700); err != nil {
				t.Fatalf("MkdirAll legacyDir: %v", err)
			}
			legacyFile := filepath.Join(legacyDir, "0123456789abcdef.json")
			if err := os.WriteFile(legacyFile, []byte(`{"ssn":"123-45-6789"}`), 0o600); err != nil {
				t.Fatalf("seed legacy file: %v", err)
			}

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"data":{"id":"ch_1","status":"fresh"},"meta":{},"response_type":"object"}`))
			}))
			defer server.Close()
			t.Setenv("STRADDLE_BASE_URL", server.URL)

			stdout, _, err := runRootForAPITest(t, tc.args, "")
			if err != nil {
				t.Fatalf("command error: %v", err)
			}
			if !strings.Contains(stdout, "fresh") {
				t.Fatalf("stdout = %s, want fresh response", stdout)
			}

			if _, err := os.Stat(legacyFile); !os.IsNotExist(err) {
				t.Fatalf("legacy cache file %s still exists (stat err=%v)", legacyFile, err)
			}

			files := httpCacheFiles(t)
			if tc.wantCached {
				if len(files) != 1 || filepath.Base(filepath.Dir(files[0])) != "v2" {
					t.Fatalf("cache files = %v, want 1 file under v2/", files)
				}
			} else if len(files) != 0 {
				t.Fatalf("cache files = %v, want none", files)
			}

			gotDB, err := os.ReadFile(dbPath)
			if err != nil {
				t.Fatalf("ReadFile data.db: %v", err)
			}
			if !bytes.Equal(gotDB, wantDB) {
				t.Fatalf("data.db modified: got %q, want %q", gotDB, wantDB)
			}
		})
	}
}
