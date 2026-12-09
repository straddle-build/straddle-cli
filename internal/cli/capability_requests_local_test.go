// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/straddle-build/straddle-cli/internal/store"
)

func capabilityRequestsTestServer(t *testing.T, accountID string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/accounts":
			_, _ = w.Write([]byte(`{"data":[{"id":"` + accountID + `"}]}`))
		case "/v1/accounts/" + accountID + "/capability_requests":
			_, _ = w.Write([]byte(`{"data":[` +
				`{"id":"cr-ind-1","account_id":"` + accountID + `","category":"customer_type","type":"individuals","status":"active","enable":true,"created_at":"2026-01-15T12:00:00Z","updated_at":"2026-01-15T12:00:00Z"},` +
				`{"id":"cr-biz-2","account_id":"` + accountID + `","category":"customer_type","type":"businesses","status":"in_review","enable":true,"created_at":"2026-01-15T12:00:00Z","updated_at":"2026-01-15T12:00:00Z"}` +
				`],"meta":{"api_request_id":"req-1","api_request_timestamp":"2026-01-15T12:00:00Z","page_number":1,"page_size":100,"max_page_size":1000},"response_type":"array"}`))
		default:
			_, _ = w.Write([]byte(`{"data":[]}`))
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func decodeLocalCapabilityRequestsEnvelope(t *testing.T, stdout string) (map[string]any, []map[string]any) {
	t.Helper()
	var envelope struct {
		Meta    map[string]any   `json:"meta"`
		Results []map[string]any `json:"results"`
	}
	if err := json.Unmarshal([]byte(stdout), &envelope); err != nil {
		t.Fatalf("decode capability-requests local response: %v\nstdout:\n%s", err, stdout)
	}
	return envelope.Meta, envelope.Results
}

func assertCapabilityRequestIDs(t *testing.T, results []map[string]any, want ...string) {
	t.Helper()
	got := map[string]bool{}
	for _, item := range results {
		id, _ := item["id"].(string)
		got[id] = true
	}
	if len(got) != len(want) {
		t.Fatalf("returned %d capability requests (%v), want %d (%v)", len(got), got, len(want), want)
	}
	for _, id := range want {
		if !got[id] {
			t.Errorf("missing expected capability request %q in results %v", id, results)
		}
	}
}

func TestCapabilityRequestsListLocalAndOfflineFallbackAfterSync(t *testing.T) {
	const accountID = "550e8400-e29b-41d4-a716-446655440000"
	server := capabilityRequestsTestServer(t, accountID)
	isolateStoreScopeEnv(t, server.URL)

	if _, stderr, err := runRootForAPITest(t, []string{"--json", "sync", "--resources", "accounts,capability_requests"}, ""); err != nil {
		t.Fatalf("sync accounts,capability_requests failed: %v\nstderr: %s", err, stderr)
	}
	db, err := store.Open(defaultDBPath("straddle"), testStoreScope(t))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.UpsertCapabilityRequests(json.RawMessage(`{"id":"other-request","accounts_id":"other-account"}`)); err != nil {
		t.Fatal(err)
	}

	stdout, stderr, err := runRootForAPITest(t, []string{
		"--json", "--data-source", "local", "accounts", "capability-requests", "list", accountID,
	}, "")
	if err != nil {
		t.Fatalf("local capability-requests list failed: %v\nstderr: %s", err, stderr)
	}

	meta, results := decodeLocalCapabilityRequestsEnvelope(t, stdout)
	if got := meta["source"]; got != "local" {
		t.Errorf("meta.source = %v, want local", got)
	}
	if got := meta["reason"]; got != "user_requested" {
		t.Errorf("meta.reason = %v, want user_requested", got)
	}
	if got := meta["resource_type"]; got != "capability_requests" {
		t.Errorf("meta.resource_type = %v, want capability_requests", got)
	}
	if syncedAt, _ := meta["synced_at"].(string); syncedAt == "" {
		t.Errorf("meta.synced_at is empty; expected sync freshness metadata from sync_state, meta=%v", meta)
	}
	assertCapabilityRequestIDs(t, results, "cr-ind-1", "cr-biz-2")

	// Shut down the mock API so auto mode hits a network error and falls back to the local store.
	server.Close()

	fallbackStdout, fallbackStderr, fallbackErr := runRootForAPITest(t, []string{
		"--json", "--no-cache", "accounts", "capability-requests", "list", accountID,
	}, "")
	if fallbackErr != nil {
		t.Fatalf("offline fallback capability-requests list failed: %v\nstderr: %s", fallbackErr, fallbackStderr)
	}

	fbMeta, fbResults := decodeLocalCapabilityRequestsEnvelope(t, fallbackStdout)
	if got := fbMeta["source"]; got != "local" {
		t.Errorf("fallback meta.source = %v, want local", got)
	}
	if got := fbMeta["reason"]; got != "api_unreachable" {
		t.Errorf("fallback meta.reason = %v, want api_unreachable", got)
	}
	if got := fbMeta["resource_type"]; got != "capability_requests" {
		t.Errorf("fallback meta.resource_type = %v, want capability_requests", got)
	}
	if syncedAt, _ := fbMeta["synced_at"].(string); syncedAt == "" {
		t.Errorf("fallback meta.synced_at is empty; meta=%v", fbMeta)
	}
	assertCapabilityRequestIDs(t, fbResults, "cr-ind-1", "cr-biz-2")
}

func TestCapabilityRequestsListLocalAfterWorkflowArchive(t *testing.T) {
	const accountID = "550e8400-e29b-41d4-a716-446655440000"
	server := capabilityRequestsTestServer(t, accountID)
	isolateStoreScopeEnv(t, server.URL)

	if _, stderr, err := runRootForAPITest(t, []string{"workflow", "archive", "--json"}, ""); err != nil {
		t.Fatalf("workflow archive failed: %v\nstderr: %s", err, stderr)
	}

	stdout, stderr, err := runRootForAPITest(t, []string{
		"--json", "--data-source", "local", "accounts", "capability-requests", "list", accountID,
	}, "")
	if err != nil {
		t.Fatalf("local capability-requests list after archive failed: %v\nstderr: %s", err, stderr)
	}

	meta, results := decodeLocalCapabilityRequestsEnvelope(t, stdout)
	if got := meta["resource_type"]; got != "capability_requests" {
		t.Errorf("meta.resource_type = %v, want capability_requests", got)
	}
	assertCapabilityRequestIDs(t, results, "cr-ind-1", "cr-biz-2")
}

func TestCapabilityRequestsLiveWriteThroughUsesCanonicalKeyAndTypedTable(t *testing.T) {
	const accountID = "550e8400-e29b-41d4-a716-446655440000"
	server := capabilityRequestsTestServer(t, accountID)
	isolateStoreScopeEnv(t, server.URL)

	var liveErr error
	var liveStderr string
	osStderr := captureStderr(t, func() {
		_, liveStderr, liveErr = runRootForAPITest(t, []string{
			"--json", "--no-cache", "accounts", "capability-requests", "list", accountID,
		}, "")
	})
	if liveErr != nil {
		t.Fatalf("live capability-requests list failed: %v\nstderr: %s", liveErr, liveStderr)
	}
	if strings.Contains(osStderr, "typed-table upsert failed") {
		t.Fatalf("live write-through emitted typed-table warning on stderr: %q", osStderr)
	}

	db, err := store.Open(defaultDBPath("straddle"), testStoreScope(t))
	if err != nil {
		t.Fatalf("opening store: %v", err)
	}
	defer db.Close()

	canonicalRows, err := db.List("capability_requests", 0)
	if err != nil {
		t.Fatalf("listing capability_requests: %v", err)
	}
	if len(canonicalRows) != 2 {
		t.Fatalf("resources[capability_requests] count = %d, want 2", len(canonicalRows))
	}

	hyphenRows, err := db.List("capability-requests", 0)
	if err != nil {
		t.Fatalf("listing capability-requests: %v", err)
	}
	if len(hyphenRows) != 0 {
		t.Fatalf("resources[capability-requests] count = %d, want 0 (must not split writes under hyphenated key)", len(hyphenRows))
	}

	var typedIDs []string
	if err := db.ScanTable(context.Background(), "capability_requests", func(id string, _ []byte) {
		typedIDs = append(typedIDs, id)
	}); err != nil {
		t.Fatalf("scanning typed capability_requests table: %v", err)
	}
	if len(typedIDs) != 2 {
		t.Fatalf("typed capability_requests table count = %d (%v), want 2", len(typedIDs), typedIDs)
	}

	// Confirm the write-through-cached rows are immediately readable offline.
	server.Close()
	localStdout, localStderr, localErr := runRootForAPITest(t, []string{
		"--json", "--data-source", "local", "accounts", "capability-requests", "list", accountID,
	}, "")
	if localErr != nil {
		t.Fatalf("local capability-requests list after live write-through failed: %v\nstderr: %s", localErr, localStderr)
	}
	_, results := decodeLocalCapabilityRequestsEnvelope(t, localStdout)
	assertCapabilityRequestIDs(t, results, "cr-ind-1", "cr-biz-2")
	for _, row := range results {
		if row["parent_id"] != accountID {
			t.Errorf("cached request %v lost parent_id", row)
		}
	}
}

func TestCapabilityRequestsListIncludesLegacyWrites(t *testing.T) {
	const account = "550e8400-e29b-41d4-a716-446655440000"
	isolateStoreScopeEnv(t, "https://example.invalid")
	db, err := store.Open(defaultDBPath("straddle"), testStoreScope(t))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, row := range []struct{ key, id, status string }{
		{"capability-requests", "legacy", "only"},
		{"capability-requests", "duplicate", "old"},
		{"capability_requests", "duplicate", "new"},
		{"capability_requests", "reverse", "old"},
		{"capability-requests", "reverse", "new"},
	} {
		if err := db.Upsert(row.key, row.id, json.RawMessage(`{"account_id":"`+account+`","id":"`+row.id+`","status":"`+row.status+`"}`)); err != nil {
			t.Fatal(err)
		}
	}
	stdout, stderr, err := runRootForAPITest(t, []string{"--json", "--data-source", "local", "accounts", "capability-requests", "list", account}, "")
	if err != nil {
		t.Fatalf("local list: %v: %s", err, stderr)
	}
	_, results := decodeLocalCapabilityRequestsEnvelope(t, stdout)
	assertCapabilityRequestIDs(t, results, "legacy", "duplicate", "reverse")
	if len(results) != 3 {
		t.Fatalf("duplicate requests: %v", results)
	}
	for _, row := range results {
		if row["status"] == "old" {
			t.Errorf("read stale request %v", row)
		}
	}
}

func TestCapabilityRequestsLiveListPreservesSyncedParent(t *testing.T) {
	const accountID = "550e8400-e29b-41d4-a716-446655440000"
	server := capabilityRequestsTestServer(t, accountID)
	isolateStoreScopeEnv(t, server.URL)
	if _, stderr, err := runRootForAPITest(t, []string{"--json", "sync", "--resources", "accounts,capability_requests"}, ""); err != nil {
		t.Fatalf("sync: %v: %s", err, stderr)
	}
	if _, stderr, err := runRootForAPITest(t, []string{"--json", "--no-cache", "accounts", "capability-requests", "list", accountID}, ""); err != nil {
		t.Fatalf("live list after sync: %v: %s", err, stderr)
	}
	snapshot, err := store.OpenSnapshot(context.Background(), defaultDBPath("straddle"), testStoreScope(t))
	if err != nil {
		t.Fatal(err)
	}
	defer snapshot.Close()
	rows, err := snapshot.Query(context.Background(), `SELECT id FROM capability_requests WHERE parent_id = '`+accountID+`' ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil || strings.Join(ids, ",") != "cr-biz-2,cr-ind-1" {
		t.Fatalf("SQL by parent_id after live list: ids=%v err=%v", ids, err)
	}
}
