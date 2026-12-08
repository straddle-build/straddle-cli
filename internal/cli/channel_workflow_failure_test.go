// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

package cli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/straddle-build/straddle-cli/internal/store"
)

func TestWorkflowArchiveReportsResourceFailures(t *testing.T) {
	for _, mode := range []string{"human", "--json", "--agent"} {
		for _, tc := range []struct {
			name                string
			status              int
			all                 bool
			wantFailed          bool
			wantResourcesSynced int
			wantTotalItems      int
		}{
			// capability_requests (parent-child dependent) now runs after
			// flat resources, mirroring `straddle sync`. When accounts fails
			// (partial/total/access-warning) the dependent's parent table is
			// empty, so it no-ops with a neutral syncResult (Count=0, no
			// Err/Warn) — counted as a synced resource contributing 0 items,
			// exactly as bare `straddle sync` classifies it. The command still
			// exits non-zero because accounts (partial/total) is an Err.
			{"success", http.StatusOK, false, false, 9, 9},
			{"partial failure", http.StatusUnauthorized, false, true, 8, 7},
			{"total failure", http.StatusUnauthorized, true, true, 1, 0},
			{"access warning", http.StatusForbidden, false, false, 8, 7},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				isolateAPIConfig(t)
				t.Setenv("HOME", t.TempDir())
				t.Setenv("STRADDLE_API_KEY", "test_key")
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if tc.all || strings.HasSuffix(r.URL.Path, "/accounts") {
						if tc.status != http.StatusOK {
							http.Error(w, "resource denied", tc.status)
							return
						}
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`[{"id":"kept"}]`))
				}))
				defer server.Close()
				t.Setenv("STRADDLE_BASE_URL", server.URL)
				dbPath := filepath.Join(t.TempDir(), "archive.db")
				args := []string{"workflow", "archive", "--db", dbPath}
				if mode != "human" {
					args = append(args, mode)
				}
				stdout, stderr, err, _ := capturedRun(t, args)
				if (err != nil) != tc.wantFailed {
					t.Errorf("archive error=%v, wantFailed=%v; stderr=%s", err, tc.wantFailed, stderr)
				}
				if tc.wantFailed && !strings.Contains(stderr, "accounts: error:") {
					t.Errorf("resource error missing from stderr: %s", stderr)
				}
				if mode == "human" {
					if !strings.HasPrefix(stdout, "Archived ") || strings.Count(stdout, "\n") != 1 {
						t.Fatalf("human stdout must remain one summary line: %q", stdout)
					}
				} else {
					var result struct {
						ResourcesSynced int `json:"resources_synced"`
						TotalItems      int `json:"total_items"`
					}
					if err := json.Unmarshal([]byte(stdout), &result); err != nil {
						t.Fatalf("stdout must remain one JSON document: %v; %s", err, stdout)
					}
					if result.ResourcesSynced != tc.wantResourcesSynced || result.TotalItems != tc.wantTotalItems {
						t.Errorf("summary=%+v, want resources_synced=%d total_items=%d", result, tc.wantResourcesSynced, tc.wantTotalItems)
					}
				}
				db, err := store.Open(dbPath, testStoreScope(t))
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				items, err := db.List("customers", 10)
				if err != nil {
					t.Fatal(err)
				}
				wantCustomers := 1
				if tc.all {
					wantCustomers = 0
				}
				if len(items) != wantCustomers {
					t.Errorf("preserved customers=%d, want %d", len(items), wantCustomers)
				}
			})
		}
	}
}

func TestWorkflowArchivePreservesPartialCountAfterMalformedLaterPage(t *testing.T) {
	isolateAPIConfig(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("STRADDLE_API_KEY", "test_key")
	firstPage := make([]map[string]string, 100)
	for i := range firstPage {
		firstPage[i] = map[string]string{"id": fmt.Sprintf("account-%d", i)}
	}
	firstPageBody, marshalErr := json.Marshal(map[string]any{"data": firstPage, "next_cursor": "next"})
	if marshalErr != nil {
		t.Fatal(marshalErr)
	}
	accountRequests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/accounts") {
			accountRequests++
			if accountRequests == 1 {
				_, _ = w.Write(firstPageBody)
				return
			}
			_, _ = w.Write([]byte(`{"unexpected":"shape"}`))
			return
		}
		// capability_requests per-parent endpoint: return an empty array so
		// the dependent walk completes quickly and contributes 0 items while
		// still being counted as a synced resource. The dependent's job is to
		// run (regression for the archive-omits-dependents bug); whether it
		// stores rows is asserted by TestWorkflowArchiveStoresDependentCapabilityRequests.
		if strings.HasSuffix(r.URL.Path, "/capability_requests") {
			_, _ = w.Write([]byte(`[]`))
			return
		}
		_, _ = w.Write([]byte(`[{"id":"kept"}]`))
	}))
	defer server.Close()
	t.Setenv("STRADDLE_BASE_URL", server.URL)

	dbPath := filepath.Join(t.TempDir(), "archive.db")
	stdout, stderr, err, _ := capturedRun(t, []string{"workflow", "archive", "--db", dbPath, "--json"})
	if err == nil {
		t.Fatal("archive error=nil, want malformed later page failure")
	}
	if !strings.Contains(stderr, "accounts: error:") {
		t.Errorf("resource error missing from stderr: %s", stderr)
	}
	var result struct {
		ResourcesSynced int `json:"resources_synced"`
		TotalItems      int `json:"total_items"`
	}
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("stdout must remain one JSON document: %v; %s", err, stdout)
	}
	// capability_requests runs after the flat loop and no-ops with 0 items
	// (empty per-parent responses), so it counts as 1 synced resource while
	// the stored-item count is unchanged from the flat-only behavior: 100
	// partial accounts + 7 other flat resources × 1 item = 107.
	if result.ResourcesSynced != 8 || result.TotalItems != 107 {
		t.Errorf("summary=%+v, want 8 completed resources (7 flat + capability_requests) and 107 stored items", result)
	}
	db, openErr := store.Open(dbPath, testStoreScope(t))
	if openErr != nil {
		t.Fatal(openErr)
	}
	defer db.Close()
	items, listErr := db.List("accounts", 200)
	if listErr != nil {
		t.Fatal(listErr)
	}
	if len(items) != 100 {
		t.Errorf("preserved accounts=%d, want 100", len(items))
	}
}
