// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

package cli

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/straddle-build/straddle-cli/internal/store"
)

func readCheckpoint(t *testing.T, path, environment, resource string) store.SyncState {
	t.Helper()
	db, err := store.Open(path, store.Scope{Environment: environment})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	state, err := db.GetSyncStateRecord(resource)
	if err != nil {
		t.Fatal(err)
	}
	return state
}

func TestSyncCompleteness(t *testing.T) {
	const more = `{"data":[{"id":"a"}],"next_cursor":"2"}`
	for _, tc := range []struct {
		name, body, status, reason, cursor string
		args                               []string
	}{
		{"max pages", more, "capped", "max_pages_cap_hit", "2", []string{"--max-pages", "1"}},
		{"latest truncated", more, "capped", "latest_only_cap_hit", "", []string{"--latest-only"}},
		{"latest fits", `[{"id":"a"}]`, "complete", "", "", []string{"--latest-only"}},
		{"stuck", more, "incomplete", "stuck_pagination", "2", nil},
		{"missing cursor", `{"data":[{"id":"a"}],"has_more":true}`, "incomplete", "missing_next_cursor", "", nil},
		{"lost id", `[{"id":"a"},{"amount":2}]`, "incomplete", "id_extraction_failed", "", nil},
		{"bad object", `{"amount":2}`, "error", "upsert_error", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, tc.body) }))
			defer srv.Close()
			path := filepath.Join(t.TempDir(), "data.db")
			res := runSyncCommand(t, path, srv.URL, append([]string{"--resources", "payments"}, tc.args...)...)
			got := readCheckpoint(t, path, srv.URL, "payments")
			if (res.err != nil) != (tc.status == "error") || string(got.Status) != tc.status || got.Reason != tc.reason || got.LastCursor != tc.cursor {
				t.Fatalf("checkpoint = %+v, sync = %s %v", got, res.stdout, res.err)
			}
		})
	}
}

func TestSyncFailureAndRecovery(t *testing.T) {
	var status atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		code := int(status.Load())
		w.WriteHeader(code)
		if code == 200 {
			_, _ = io.WriteString(w, `[{"id":"a"}]`)
		} else {
			_, _ = io.WriteString(w, `{"error":"Bearer `+`synthetic-test-value"}`)
		}
	}))
	defer srv.Close()
	path := filepath.Join(t.TempDir(), "data.db")
	run := func(code int) store.SyncState {
		t.Helper()
		status.Store(int32(code))
		res := runSyncCommand(t, path, srv.URL, "--resources", "payments", "--full")
		if (res.err == nil) != (code == 200) {
			t.Fatalf("HTTP %d: %v %s", code, res.err, res.stdout)
		}
		got := readCheckpoint(t, path, srv.URL, "payments")
		if strings.Contains(got.ErrorDetail, "synthetic-test-value") {
			t.Fatal("persisted credential")
		}
		return got
	}
	if got := run(422); got.Status != "error" || got.LastSyncedAt.Valid || got.Reason != "fetch_error" {
		t.Fatalf("first failure: %+v", got)
	}
	before := run(200)
	for _, tc := range []struct {
		code   int
		status store.SyncStatus
	}{{403, "denied"}, {422, "error"}} {
		if got := run(tc.code); got.Status != tc.status || got.LastSyncedAt != before.LastSyncedAt || got.TotalCount != 1 {
			t.Fatalf("lost progress: %+v", got)
		}
	}
	if got := run(200); got.Status != "complete" || got.Reason != "" || got.ErrorDetail != "" || !got.LastSyncedAt.Valid {
		t.Fatalf("recovery: %+v", got)
	}
}

func TestSyncDryRunNoDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.db")
	res := runSyncCommand(t, path, "", "--resources", "payments,capability_requests", "--dry-run", "--full")
	if _, err := os.Stat(path); res.err != nil || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("sync: %v; database: %v", res.err, err)
	}
}

func TestSyncRestartsUntrustedCheckpoints(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		status                   store.SyncStatus
		reason, cursor, wantPage string
	}{
		{"legacy", "", "", "", ""},
		{"latest", "capped", "latest_only_cap_hit", "", ""},
		{"capped page", "capped", "max_pages_cap_hit", "2", "2"},
		{"checkpoint", "incomplete", "resumable_cursor", "3", "3"},
		{"stuck", "incomplete", "stuck_pagination", "2", ""},
		{"missing", "incomplete", "missing_next_cursor", "2", ""},
		{"failed", "error", "fetch_error", "2", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if page := r.URL.Query().Get("page_number"); page != tc.wantPage {
					t.Errorf("page = %q, want %q", page, tc.wantPage)
				}
				_, _ = io.WriteString(w, `[{"id":"backfilled"}]`)
			}))
			defer server.Close()
			path := filepath.Join(t.TempDir(), "data.db")
			db, err := store.Open(path, store.Scope{Environment: server.URL})
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if err := db.SaveSyncResult("payments", tc.cursor, 1, tc.status, tc.reason, ""); err != nil {
				t.Fatal(err)
			}
			res := runSyncCommand(t, path, server.URL, "--resources", "payments")
			if res.err != nil || strings.Contains(string(res.stdout), "resource_not_incremental") {
				t.Fatalf("unexpected incremental sync: %s %v", res.stdout, res.err)
			}
			state, err := db.GetSyncStateRecord("payments")
			if err != nil || state.Status != "complete" || state.TotalCount != 1 || state.LastCursor != "" {
				t.Fatalf("backfill: %+v %v", state, err)
			}
		})
	}
}

func TestWindowedSyncCannotCertifyMissingHistory(t *testing.T) {
	for _, tc := range []struct {
		before store.SyncState
		status store.SyncStatus
		reason string
	}{
		{store.SyncState{Status: "unknown", Reason: "legacy_sync_state_unknown"}, "unknown", "legacy_sync_state_unknown"},
		{store.SyncState{Status: "capped", Reason: "max_pages_cap_hit"}, "capped", "max_pages_cap_hit"},
		{store.SyncState{Status: "never_synced"}, "incomplete", "windowed_sync"},
		{store.SyncState{Status: "complete"}, "complete", ""},
	} {
		status, reason := windowedSyncOutcome(tc.before)
		if status != tc.status || reason != tc.reason {
			t.Errorf("after %s: got %s %q", tc.before.Status, status, reason)
		}
	}
}

type interruptedSyncGetter struct {
	duringFetch func()
}

func (g interruptedSyncGetter) Get(string, map[string]string) (json.RawMessage, error) {
	g.duringFetch()
	return nil, errors.New("interrupted")
}

func (interruptedSyncGetter) RateLimit() float64 { return 0 }

func TestAnalyticsDuringInterruptedSync(t *testing.T) {
	server, _ := newListAPI(t, map[string]string{"/v1/payments": `[{"id":"one"}]`})
	isolateStoreScopeEnv(t, server.URL)
	path := filepath.Join(t.TempDir(), "data.db")
	analyticsOutput(t, path, "sync", "--resources", "payments")
	db, err := store.Open(path, testStoreScope(t))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	provenance := func() map[string]any {
		return decodeAPIEnvelope(t, analyticsOutput(t, path, "returns", "--agent"))["provenance"].(map[string]any)
	}
	before := provenance()["resources"].([]any)[0].(map[string]any)
	var active map[string]any
	getter := interruptedSyncGetter{duringFetch: func() { active = provenance() }}
	res := syncResource(getter, db, "payments", "", false, 100, false, nil, io.Discard)
	if res.Err == nil || active["complete"] != false {
		t.Fatalf("fetch: %v, active: %v", res.Err, active)
	}
	resource := active["resources"].([]any)[0].(map[string]any)
	if resource["reason"] != "in_progress" || resource["last_synced_at"] != before["last_synced_at"] || resource["total_count"] != float64(1) {
		t.Fatalf("during fetch: %v", resource)
	}
	if provenance()["complete"] != false {
		t.Fatal("interrupted sync reported complete")
	}
	analyticsOutput(t, path, "sync", "--resources", "payments", "--full")
	if provenance()["complete"] != true {
		t.Fatal("successful backfill did not clear interruption")
	}
}
