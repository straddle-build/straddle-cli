// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/straddle-build/straddle-cli/internal/store"
)

// TestWorkflowArchiveStoresDependentCapabilityRequests is the regression
// test for the "workflow archive omits dependent resources" bug. Before the
// fix, newWorkflowArchiveCmd ran only the flat-resource loop and never
// invoked syncDependentResources, so capability_requests (a parent-child
// dependent owned by that runner) was never archived by any `workflow
// archive` invocation — even though `straddle sync` archived it. After the
// fix, archive runs the dependent pass after the flat loop, mirroring sync.
//
// All capability requests, including type=charges and type=payouts, stay in
// capability_requests and must never be written into the charges or payouts
// payment tables.
func TestWorkflowArchiveStoresDependentCapabilityRequests(t *testing.T) {
	isolateAPIConfig(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("STRADDLE_API_KEY", "test_key")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/v1/accounts":
			_, _ = w.Write([]byte(`[{"id":"acc1"},{"id":"acc2"}]`))
		case strings.HasPrefix(r.URL.Path, "/v1/accounts/") && strings.HasSuffix(r.URL.Path, "/capability_requests"):
			parentID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/accounts/"), "/capability_requests")
			switch parentID {
			case "acc1":
				_, _ = w.Write([]byte(`[{"id":"cr-doc-1","type":"documents"},{"id":"cr-chg-1","type":"charges"}]`))
			case "acc2":
				_, _ = w.Write([]byte(`[{"id":"cr-doc-2","type":"documents"},{"id":"cr-pay-1","type":"payouts"}]`))
			default:
				_, _ = w.Write([]byte(`[]`))
			}
		default:
			// Other flat resources: succeed with empty pages so they do not
			// muddle the capability_request item counts but still count as
			// synced resources (matching the bare `[]` page contract).
			_, _ = w.Write([]byte(`[]`))
		}
	}))
	defer server.Close()
	t.Setenv("STRADDLE_BASE_URL", server.URL)

	dbPath := filepath.Join(t.TempDir(), "archive.db")
	stdout, stderr, runErr, _ := capturedRun(t, []string{"workflow", "archive", "--db", dbPath, "--json"})
	if runErr != nil {
		t.Fatalf("workflow archive returned error: %v\nstderr: %s", runErr, stderr)
	}
	assertFreshCapabilityTables(t, dbPath, 4)
	// Stdout must remain a single JSON summary object (no NDJSON leakage
	// from the dependent pass, which runs under the forced humanFriendly=true
	// that keeps archive's stdout clean for its own summary).
	if strings.Contains(stdout, `{"event":"sync_`) {
		t.Errorf("stdout leaked NDJSON sync events from the dependent pass; stdout:\n%s", stdout)
	}
	var summary struct {
		ResourcesSynced int `json:"resources_synced"`
		TotalItems      int `json:"total_items"`
	}
	if err := json.Unmarshal([]byte(stdout), &summary); err != nil {
		t.Fatalf("stdout is not a single JSON object: %v\nstdout:\n%s", err, stdout)
	}
	// 8 flat resources (accounts + 7 empty others) + capability_requests.
	// Items: 2 accounts + 4 capability_request items (2 documents + 1
	// charges + 1 payouts) = 6.
	if summary.ResourcesSynced != 9 {
		t.Errorf("resources_synced = %d, want 9 (8 flat + capability_requests)", summary.ResourcesSynced)
	}
	if summary.TotalItems != 6 {
		t.Errorf("total_items = %d, want 6 (2 accounts + 4 capability_requests)", summary.TotalItems)
	}

	// Read back the store with the same scope archive wrote under and
	// confirm the dependent resource actually landed — the core regression.
	db, err := store.Open(dbPath, testStoreScope(t))
	if err != nil {
		t.Fatalf("opening store: %v", err)
	}
	defer db.Close()

	capReqs, err := db.List("capability_requests", 100)
	if err != nil {
		t.Fatalf("listing capability_requests: %v", err)
	}
	if len(capReqs) != 4 {
		t.Fatalf("capability_requests rows = %d, want 4", len(capReqs))
	}
	parentByID := map[string]string{}
	for _, raw := range capReqs {
		var obj map[string]any
		if err := json.Unmarshal(raw, &obj); err != nil {
			t.Fatalf("unmarshaling capability_request: %v", err)
		}
		id, _ := obj["id"].(string)
		parent, _ := obj["parent_id"].(string)
		parentByID[id] = parent
	}
	wantParents := map[string]string{
		"cr-doc-1": "acc1",
		"cr-chg-1": "acc1",
		"cr-doc-2": "acc2",
		"cr-pay-1": "acc2",
	}
	for id, wantParent := range wantParents {
		if parentByID[id] != wantParent {
			t.Errorf("capability_request %q parent_id = %q, want %q (all=%v)", id, parentByID[id], wantParent, parentByID)
		}
	}

	charges, err := db.List("charges", 100)
	if err != nil {
		t.Fatalf("listing charges: %v", err)
	}
	if len(charges) != 0 {
		t.Errorf("charges rows = %d, want 0", len(charges))
	}
	payouts, err := db.List("payouts", 100)
	if err != nil {
		t.Fatalf("listing payouts: %v", err)
	}
	if len(payouts) != 0 {
		t.Errorf("payouts rows = %d, want 0", len(payouts))
	}

	for _, tc := range []struct {
		table string
		want  int
	}{
		{"capability_requests", 4},
		{"charges", 0},
		{"payouts", 0},
	} {
		var count int
		if err := db.ScanTable(context.Background(), tc.table, func(string, []byte) { count++ }); err != nil {
			t.Fatalf("scanning typed %s table: %v", tc.table, err)
		}
		if count != tc.want {
			t.Errorf("typed %s rows = %d, want %d", tc.table, count, tc.want)
		}
	}

	status, err := db.Status()
	if err != nil {
		t.Fatalf("store status: %v", err)
	}
	if got := status["capability_requests"]; got != 4 {
		t.Errorf("status capability_requests = %d, want 4", got)
	}
	if got := status["charges"]; got != 0 {
		t.Errorf("status charges = %d, want 0", got)
	}
	if got := status["payouts"]; got != 0 {
		t.Errorf("status payouts = %d, want 0", got)
	}
}
