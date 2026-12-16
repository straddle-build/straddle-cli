// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

package cli

import (
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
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

type pagedPayments struct {
	server *httptest.Server
	mu     sync.Mutex
	seen   []url.Values
}

func (p *pagedPayments) requests() []url.Values {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]url.Values(nil), p.seen...)
}

func (p *pagedPayments) reset() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.seen = nil
}

// newPagedPayments serves pages[page_number-1] for /v1/payments and an empty
// list past the end, recording each request's query.
func newPagedPayments(t *testing.T, pages ...string) *pagedPayments {
	t.Helper()
	p := &pagedPayments{}
	p.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		p.seen = append(p.seen, r.URL.Query())
		p.mu.Unlock()
		page := 1
		if raw := r.URL.Query().Get("page_number"); raw != "" {
			page, _ = strconv.Atoi(raw)
		}
		body := `[]`
		if page >= 1 && page <= len(pages) {
			body = pages[page-1]
		}
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(p.server.Close)
	isolateStoreScopeEnv(t, p.server.URL)
	return p
}

func paymentsProvenance(t *testing.T, path string) (complete any, resource map[string]any) {
	t.Helper()
	p := decodeAPIEnvelope(t, analyticsOutput(t, path, "returns", "--agent"))["provenance"].(map[string]any)
	return p["complete"], p["resources"].([]any)[0].(map[string]any)
}

func TestFilteredSyncCannotCertifyFullHistory(t *testing.T) {
	const filter = "payments:payment_type=charge"
	api := newPagedPayments(t, `{"data":[{"id":"p1"}],"next_cursor":"2"}`, `{"data":[{"id":"p2"}]}`)
	runSync := func(path string, args ...string) store.SyncState {
		t.Helper()
		api.reset()
		analyticsOutput(t, path, append([]string{"sync", "--resources", "payments"}, args...)...)
		return readCheckpoint(t, path, api.server.URL, "payments")
	}

	t.Run("fresh store", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "data.db")
		got := runSync(path, "--resource-param", filter)
		if got.Status != "incomplete" || got.Reason != "filtered_sync" || got.LastCursor != "" || got.TotalCount != 2 {
			t.Fatalf("filtered checkpoint = %+v", got)
		}
		for _, q := range api.requests() {
			if q.Get("payment_type") != "charge" {
				t.Fatalf("filter not sent: %v", q)
			}
		}
		if complete, resource := paymentsProvenance(t, path); complete != false || resource["reason"] != "filtered_sync" {
			t.Fatalf("analytics after filtered sync: complete=%v resource=%v", complete, resource)
		}
	})

	t.Run("after complete sync", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "data.db")
		if got := runSync(path); got.Status != "complete" {
			t.Fatalf("unfiltered checkpoint = %+v", got)
		}
		if got := runSync(path, "--global-param", "payment_type=charge"); got.Status != "incomplete" || got.Reason != "filtered_sync" {
			t.Fatalf("filtered checkpoint = %+v", got)
		}
		if got := runSync(path); got.Status != "complete" || got.Reason != "" {
			t.Fatalf("unfiltered recovery = %+v", got)
		}
	})

	t.Run("capped filter does not seed an unfiltered resume", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "data.db")
		got := runSync(path, "--param", "payment_type=charge", "--max-pages", "1")
		if got.Status != "capped" || got.Reason != "max_pages_cap_hit" || got.LastCursor != "" {
			t.Fatalf("capped filtered checkpoint = %+v", got)
		}
		got = runSync(path)
		requests := api.requests()
		if len(requests) != 2 || requests[0].Get("page_number") != "" || requests[0].Has("payment_type") {
			t.Fatalf("unfiltered run requests = %v", requests)
		}
		if got.Status != "complete" || got.TotalCount != 2 {
			t.Fatalf("unfiltered checkpoint = %+v", got)
		}
	})

	t.Run("resumable checkpoint is not resumed by a filter", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "data.db")
		if got := runSync(path, "--max-pages", "1"); got.LastCursor != "2" {
			t.Fatalf("capped checkpoint = %+v", got)
		}
		runSync(path, "--resource-param", filter)
		if first := api.requests()[0]; first.Get("page_number") != "" {
			t.Fatalf("filtered run resumed page %q", first.Get("page_number"))
		}
	})
}

func TestSyncFollowsAdvertisedTotalPages(t *testing.T) {
	const (
		first  = `{"data":[{"id":"a"},{"id":"b"}],"meta":{"page_number":1,"page_size":100,"total_pages":2}}`
		second = `{"data":[{"id":"c"},{"id":"d"}],"meta":{"page_number":2,"page_size":100,"total_pages":2}}`
	)
	for _, tc := range []struct {
		name, status, reason string
		pages, args          []string
		count, requests      int
	}{
		{"short pages", "complete", "", []string{first, second}, nil, 4, 2},
		{"latest only", "capped", "latest_only_cap_hit", []string{first, second}, []string{"--latest-only"}, 2, 1},
		{"single page", "complete", "", []string{`{"data":[{"id":"a"}],"meta":{"page_number":1,"total_pages":1}}`}, nil, 1, 1},
		{"requested page size", "complete", "", []string{`[{"id":"a"},{"id":"b"}]`, `[{"id":"c"},{"id":"d"}]`},
			[]string{"--resource-param", "payments:page_size=2"}, 4, 3},
		{"requested page size latest only", "capped", "latest_only_cap_hit", []string{`[{"id":"a"},{"id":"b"}]`, `[{"id":"c"}]`},
			[]string{"--resource-param", "payments:page_size=2", "--latest-only"}, 2, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := newPagedPayments(t, tc.pages...)
			path := filepath.Join(t.TempDir(), "data.db")
			analyticsOutput(t, path, append([]string{"sync", "--resources", "payments"}, tc.args...)...)
			got := readCheckpoint(t, path, api.server.URL, "payments")
			if string(got.Status) != tc.status || got.Reason != tc.reason || got.TotalCount != tc.count || len(api.requests()) != tc.requests {
				t.Fatalf("checkpoint = %+v after %d requests", got, len(api.requests()))
			}
		})
	}
}

func TestSyncTypedTableFailureIsIncomplete(t *testing.T) {
	api := newPagedPayments(t, `[{"id":"good","status":"failed","amount":5},{"id":"bad","status":"failed","amount":7}]`)
	path := filepath.Join(t.TempDir(), "data.db")
	readCheckpoint(t, path, api.server.URL, "payments")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`CREATE TRIGGER reject_bad_payment BEFORE INSERT ON payments WHEN NEW.id = 'bad'
		BEGIN SELECT RAISE(ABORT, 'typed insert rejected'); END`); err != nil {
		t.Fatal(err)
	}
	analyticsOutput(t, path, "sync", "--resources", "payments")
	got := readCheckpoint(t, path, api.server.URL, "payments")
	if got.Status != "incomplete" || got.Reason != "typed_upsert_failed" || got.LastCursor != "" || got.TotalCount != 2 {
		t.Fatalf("checkpoint = %+v", got)
	}
	result := decodeAPIEnvelope(t, analyticsOutput(t, path, "returns", "--days", "0", "--agent"))
	if result["count"] != float64(1) || result["provenance"].(map[string]any)["complete"] != false {
		t.Fatalf("returns over a partial typed table: %v", result)
	}
}

func TestDependentSyncCapMatchesFlatSync(t *testing.T) {
	var capped atomic.Bool
	capped.Store(true)
	server := depTestServer(t, `[{"id":"acc1"}]`, func(string) (int, string) {
		if capped.Load() {
			return http.StatusOK, `{"data":[{"id":"cr1"}],"next_cursor":"2"}`
		}
		return http.StatusOK, `[{"id":"cr1"}]`
	})
	defer server.Close()
	isolateStoreScopeEnv(t, server.URL)
	path := filepath.Join(t.TempDir(), "data.db")
	dependentErrors := func() any {
		t.Helper()
		return decodeAPIEnvelope(t, analyticsOutput(t, path, "returns", "--agent"))["provenance"].(map[string]any)["dependent_errors"]
	}

	analyticsOutput(t, path, "sync", "--resources", "accounts,payments", "--concurrency", "1", "--max-pages", "1")
	got := readCheckpoint(t, path, server.URL, "capability_requests")
	if got.Status != "capped" || got.Reason != "max_pages_cap_hit" || got.TotalCount != 1 {
		t.Fatalf("dependent checkpoint = %+v", got)
	}
	deps := dependentErrors().([]any)
	if dep := deps[0].(map[string]any); len(deps) != 1 || dep["resource"] != "capability_requests" || dep["status"] != "capped" || dep["reason"] != "max_pages_cap_hit" {
		t.Fatalf("dependent errors = %v", deps)
	}

	capped.Store(false)
	analyticsOutput(t, path, "sync", "--resources", "capability_requests")
	if got := readCheckpoint(t, path, server.URL, "capability_requests"); got.Status != "complete" || got.Reason != "" || got.TotalCount != 1 {
		t.Fatalf("uncapped dependent checkpoint = %+v", got)
	}
	if deps := dependentErrors(); deps != nil {
		t.Fatalf("dependent errors after a full pass = %v", deps)
	}
}
