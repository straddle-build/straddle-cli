// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

package cli

import (
	"context"
	"database/sql"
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

func TestCapabilityRequestsListLocalAndOfflineFallbackPaymentTypesOnlyAfterSync(t *testing.T) {
	const accountID = "550e8400-e29b-41d4-a716-446655440010"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/accounts":
			_, _ = w.Write([]byte(`{"data":[{"id":"` + accountID + `"}]}`))
		case "/v1/accounts/" + accountID + "/capability_requests":
			_, _ = w.Write([]byte(`{"data":[` +
				`{"id":"cr-chg-only","account_id":"` + accountID + `","category":"payment_type","Type":"charges","status":"active","enable":true,"settings":{"max_amount":10000,"daily_amount":50000,"monthly_amount":100000,"monthly_count":100},"created_at":"2026-01-15T12:00:00Z","updated_at":"2026-01-15T12:00:00Z"},` +
				`{"id":"cr-pay-only","account_id":"` + accountID + `","category":"payment_type","type":"payouts","status":"in_review","enable":true,"settings":{"max_amount":5000,"daily_amount":25000,"monthly_amount":50000,"monthly_count":50},"created_at":"2026-01-15T12:00:00Z","updated_at":"2026-01-15T12:00:00Z"}` +
				`],"meta":{"api_request_id":"req-pay-only","api_request_timestamp":"2026-01-15T12:00:00Z","page_number":1,"page_size":100,"max_page_size":1000},"response_type":"array"}`))
		default:
			_, _ = w.Write([]byte(`{"data":[]}`))
		}
	}))
	t.Cleanup(server.Close)
	isolateStoreScopeEnv(t, server.URL)

	if _, stderr, err := runRootForAPITest(t, []string{"--json", "sync", "--resources", "accounts,capability_requests"}, ""); err != nil {
		t.Fatalf("sync accounts,capability_requests failed: %v\nstderr: %s", err, stderr)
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
		t.Errorf("meta.synced_at is empty; meta=%v", meta)
	}
	assertCapabilityRequestIDs(t, results, "cr-chg-only", "cr-pay-only")

	server.Close()
	fbStdout, fbStderr, fbErr := runRootForAPITest(t, []string{
		"--json", "--no-cache", "accounts", "capability-requests", "list", accountID,
	}, "")
	if fbErr != nil {
		t.Fatalf("offline fallback capability-requests list failed: %v\nstderr: %s", fbErr, fbStderr)
	}
	fbMeta, fbResults := decodeLocalCapabilityRequestsEnvelope(t, fbStdout)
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
	assertCapabilityRequestIDs(t, fbResults, "cr-chg-only", "cr-pay-only")
}

func TestCapabilityRequestsListMixedAccountsExcludesRealPayments(t *testing.T) {
	const acctA = "550e8400-e29b-41d4-a716-446655440011"
	const acctB = "550e8400-e29b-41d4-a716-446655440012"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/accounts":
			_, _ = w.Write([]byte(`{"data":[{"id":"` + acctA + `"},{"id":"` + acctB + `"}]}`))
		case "/v1/accounts/" + acctA + "/capability_requests":
			_, _ = w.Write([]byte(`{"data":[` +
				`{"id":"cr-a-ind","account_id":"` + acctA + `","category":"customer_type","type":"individuals","status":"active","enable":true},` +
				`{"id":"cr-a-biz","account_id":"` + acctA + `","category":"customer_type","type":"businesses","status":"in_review","enable":true},` +
				`{"id":"cr-a-chg","account_id":"` + acctA + `","category":"payment_type","type":"charges","status":"active","enable":true},` +
				`{"id":"cr-a-pay","account_id":"` + acctA + `","category":"payment_type","type":"payouts","status":"approved","enable":true}` +
				`]}`))
		case "/v1/accounts/" + acctB + "/capability_requests":
			_, _ = w.Write([]byte(`{"data":[` +
				`{"id":"cr-b-ind","account_id":"` + acctB + `","category":"customer_type","type":"individuals","status":"active","enable":true},` +
				`{"id":"cr-b-chg","account_id":"` + acctB + `","category":"payment_type","type":"charges","status":"active","enable":true},` +
				`{"id":"cr-b-pay","account_id":"` + acctB + `","category":"payment_type","type":"payouts","status":"active","enable":true}` +
				`]}`))
		case "/v1/charges":
			_, _ = w.Write([]byte(`{"data":[{"id":"chg-real-1","paykey":"pk_1","amount":10000,"currency":"USD","payment_date":"2026-01-15","status":"paid"}]}`))
		case "/v1/payouts":
			_, _ = w.Write([]byte(`{"data":[{"id":"pay-real-1","paykey":"pk_2","amount":5000,"currency":"USD","payment_date":"2026-01-15","status":"paid"}]}`))
		default:
			_, _ = w.Write([]byte(`{"data":[]}`))
		}
	}))
	t.Cleanup(server.Close)
	isolateStoreScopeEnv(t, server.URL)

	if _, stderr, err := runRootForAPITest(t, []string{"--json", "sync", "--resources", "accounts,capability_requests,charges,payouts"}, ""); err != nil {
		t.Fatalf("sync failed: %v\nstderr: %s", err, stderr)
	}

	// Seed synthetic payment rows carrying acctA's account_id so the filter is
	// tested against rows that would otherwise pass the owner check.
	db, err := store.Open(defaultDBPath("straddle"), testStoreScope(t))
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Upsert("charges", "chg-synth-acct-a", json.RawMessage(`{"id":"chg-synth-acct-a","account_id":"`+acctA+`","paykey":"pk_synth","amount":1234,"payment_date":"2026-01-15","status":"paid"}`)); err != nil {
		t.Fatal(err)
	}
	if err := db.Upsert("payouts", "pay-synth-acct-a", json.RawMessage(`{"id":"pay-synth-acct-a","parent_id":"`+acctA+`","type":"payouts","paykey":"pk_synth2","amount":4321,"payment_date":"2026-01-15","status":"paid"}`)); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	stdout, stderr, err := runRootForAPITest(t, []string{
		"--json", "--data-source", "local", "accounts", "capability-requests", "list", acctA,
	}, "")
	if err != nil {
		t.Fatalf("local capability-requests list failed: %v\nstderr: %s", err, stderr)
	}
	_, results := decodeLocalCapabilityRequestsEnvelope(t, stdout)
	assertCapabilityRequestIDs(t, results, "cr-a-ind", "cr-a-biz", "cr-a-chg", "cr-a-pay")

	server.Close()
	fbStdout, fbStderr, fbErr := runRootForAPITest(t, []string{
		"--json", "--no-cache", "accounts", "capability-requests", "list", acctA,
	}, "")
	if fbErr != nil {
		t.Fatalf("offline fallback capability-requests list failed: %v\nstderr: %s", fbErr, fbStderr)
	}
	_, fbResults := decodeLocalCapabilityRequestsEnvelope(t, fbStdout)
	assertCapabilityRequestIDs(t, fbResults, "cr-a-ind", "cr-a-biz", "cr-a-chg", "cr-a-pay")
}

func TestCapabilityRequestsSyncThenLiveWriteThroughDeduplicatesPaymentTypes(t *testing.T) {
	const accountID = "550e8400-e29b-41d4-a716-446655440013"
	chgStatus := "in_review"
	payStatus := "in_review"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/accounts":
			_, _ = w.Write([]byte(`{"data":[{"id":"` + accountID + `"}]}`))
		case "/v1/accounts/" + accountID + "/capability_requests":
			_, _ = w.Write([]byte(`{"data":[` +
				`{"id":"cr-chg-dup","account_id":"` + accountID + `","category":"payment_type","type":"charges","status":"` + chgStatus + `","enable":true},` +
				`{"id":"cr-pay-dup","account_id":"` + accountID + `","category":"payment_type","type":"payouts","status":"` + payStatus + `","enable":true}` +
				`]}`))
		default:
			_, _ = w.Write([]byte(`{"data":[]}`))
		}
	}))
	t.Cleanup(server.Close)
	isolateStoreScopeEnv(t, server.URL)

	if _, stderr, err := runRootForAPITest(t, []string{"--json", "sync", "--resources", "accounts,capability_requests"}, ""); err != nil {
		t.Fatalf("sync failed: %v\nstderr: %s", err, stderr)
	}

	chgStatus = "active"
	payStatus = "approved"
	if _, stderr, err := runRootForAPITest(t, []string{"--json", "--no-cache", "accounts", "capability-requests", "list", accountID}, ""); err != nil {
		t.Fatalf("live list failed: %v\nstderr: %s", err, stderr)
	}

	stdout, stderr, err := runRootForAPITest(t, []string{
		"--json", "--data-source", "local", "accounts", "capability-requests", "list", accountID,
	}, "")
	if err != nil {
		t.Fatalf("local list after live write-through failed: %v\nstderr: %s", err, stderr)
	}
	_, results := decodeLocalCapabilityRequestsEnvelope(t, stdout)
	assertCapabilityRequestIDs(t, results, "cr-chg-dup", "cr-pay-dup")
	if len(results) != 2 {
		t.Fatalf("expected 2 deduplicated rows, got %d: %v", len(results), results)
	}
	statusByID := map[string]string{}
	for _, row := range results {
		id, _ := row["id"].(string)
		status, _ := row["status"].(string)
		statusByID[id] = status
	}
	if statusByID["cr-chg-dup"] != "active" || statusByID["cr-pay-dup"] != "approved" {
		t.Fatalf("deduplicated statuses = %v, want cr-chg-dup=active, cr-pay-dup=approved", statusByID)
	}
}

func TestCapabilityRequestsListLocalIncludesPaymentTypesAfterWorkflowArchive(t *testing.T) {
	const accountID = "550e8400-e29b-41d4-a716-446655440014"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/accounts":
			_, _ = w.Write([]byte(`{"data":[{"id":"` + accountID + `"}]}`))
		case "/v1/accounts/" + accountID + "/capability_requests":
			_, _ = w.Write([]byte(`{"data":[` +
				`{"id":"cr-arch-ind","account_id":"` + accountID + `","category":"customer_type","type":"individuals","status":"active","enable":true},` +
				`{"id":"cr-arch-chg","account_id":"` + accountID + `","category":"payment_type","type":"charges","status":"active","enable":true},` +
				`{"id":"cr-arch-pay","account_id":"` + accountID + `","category":"payment_type","type":"payouts","status":"in_review","enable":true}` +
				`]}`))
		case "/v1/charges":
			_, _ = w.Write([]byte(`{"data":[{"id":"chg-arch-real","paykey":"pk_arch","amount":9900,"currency":"USD","payment_date":"2026-01-15","status":"paid"}]}`))
		case "/v1/payouts":
			_, _ = w.Write([]byte(`{"data":[{"id":"pay-arch-real","paykey":"pk_arch2","amount":4400,"currency":"USD","payment_date":"2026-01-15","status":"paid"}]}`))
		default:
			_, _ = w.Write([]byte(`{"data":[]}`))
		}
	}))
	t.Cleanup(server.Close)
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
	_, results := decodeLocalCapabilityRequestsEnvelope(t, stdout)
	assertCapabilityRequestIDs(t, results, "cr-arch-ind", "cr-arch-chg", "cr-arch-pay")

	for _, table := range []string{"charges", "payouts"} {
		sqlOut, sqlStderr, sqlErr := runRootForAPITest(t, []string{"--json", "sql", "SELECT id FROM " + table + " ORDER BY id"}, "")
		if sqlErr != nil {
			t.Fatalf("sql SELECT from %s after archive failed: %v\nstderr: %s", table, sqlErr, sqlStderr)
		}
		var rows []map[string]any
		if err := json.Unmarshal([]byte(sqlOut), &rows); err != nil {
			t.Fatalf("decode sql %s: %v\nstdout:\n%s", table, err, sqlOut)
		}
		if len(rows) != 0 {
			t.Errorf("sql %s after archive = %v, want empty", table, rows)
		}
	}
}

func TestSyncKeepsCapabilityRequestsOutOfPaymentTables(t *testing.T) {
	const accountID = "550e8400-e29b-41d4-a716-446655440015"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/accounts":
			_, _ = w.Write([]byte(`{"data":[{"id":"` + accountID + `"}]}`))
		case "/v1/accounts/" + accountID + "/capability_requests":
			_, _ = w.Write([]byte(`{"data":[` +
				`{"id":"cr-chg-1","account_id":"` + accountID + `","category":"payment_type","type":"charges","status":"active","enable":true},` +
				`{"id":"cr-pay-1","account_id":"` + accountID + `","category":"payment_type","type":"payouts","status":"in_review","enable":true},` +
				`{"id":"cr-ind-1","account_id":"` + accountID + `","category":"customer_type","type":"individuals","status":"active","enable":true}` +
				`]}`))
		default:
			_, _ = w.Write([]byte(`{"data":[]}`))
		}
	}))
	t.Cleanup(server.Close)
	isolateStoreScopeEnv(t, server.URL)

	if _, stderr, err := runRootForAPITest(t, []string{"--json", "sync", "--resources", "accounts,capability_requests"}, ""); err != nil {
		t.Fatalf("sync failed: %v\nstderr: %s", err, stderr)
	}
	assertFreshCapabilityTables(t, defaultDBPath("straddle"), 3)

	for _, table := range []string{"charges", "payouts"} {
		sqlOut, stderr, err := runRootForAPITest(t, []string{"--json", "sql", "SELECT id FROM " + table}, "")
		if err != nil {
			t.Fatalf("sql SELECT from %s failed: %v\nstderr: %s", table, err, stderr)
		}
		var rows []map[string]any
		if err := json.Unmarshal([]byte(sqlOut), &rows); err != nil {
			t.Fatalf("decode sql %s output: %v\nstdout:\n%s", table, err, sqlOut)
		}
		if len(rows) != 0 {
			t.Errorf("sql SELECT id FROM %s = %v, want empty", table, rows)
		}
	}

	if _, _, err := runRootForAPITest(t, []string{"--json", "--data-source", "local", "charges", "get", "cr-chg-1"}, ""); err == nil {
		t.Errorf("charges get cr-chg-1 --data-source local succeeded, want not-found error")
	}
	if _, _, err := runRootForAPITest(t, []string{"--json", "--data-source", "local", "payouts", "get", "cr-pay-1"}, ""); err == nil {
		t.Errorf("payouts get cr-pay-1 --data-source local succeeded, want not-found error")
	}

	searchOut, stderr, err := runRootForAPITest(t, []string{"--json", "search", "cr-chg-1", "--type", "charges"}, "")
	if err != nil {
		t.Fatalf("search --type charges failed: %v\nstderr: %s", err, stderr)
	}
	_, searchResults := decodeLocalCapabilityRequestsEnvelope(t, searchOut)
	if len(searchResults) != 0 {
		t.Errorf("search cr-chg-1 --type charges = %v, want empty", searchResults)
	}

	statusOut, stderr, err := runRootForAPITest(t, []string{"--json", "workflow", "status"}, "")
	if err != nil {
		t.Fatalf("workflow status failed: %v\nstderr: %s", err, stderr)
	}
	var counts map[string]int
	if err := json.Unmarshal([]byte(statusOut), &counts); err != nil {
		t.Fatalf("decode workflow status: %v\nstdout:\n%s", err, statusOut)
	}
	if counts["capability_requests"] != 3 || counts["charges"] != 0 || counts["payouts"] != 0 {
		t.Errorf("workflow status = %v, want capability_requests=3 charges=0 payouts=0", counts)
	}

	listOut, stderr, err := runRootForAPITest(t, []string{"--json", "--data-source", "local", "accounts", "capability-requests", "list", accountID}, "")
	if err != nil {
		t.Fatalf("local capability-requests list failed: %v\nstderr: %s", err, stderr)
	}
	_, listResults := decodeLocalCapabilityRequestsEnvelope(t, listOut)
	assertCapabilityRequestIDs(t, listResults, "cr-chg-1", "cr-pay-1", "cr-ind-1")
}

func TestCLICommandsRepairPreExistingMisroutedCapabilityRequests(t *testing.T) {
	const accountID = "550e8400-e29b-41d4-a716-446655440016"
	isolateStoreScopeEnv(t, "https://sandbox.straddle.com")

	db, err := store.Open(defaultDBPath("straddle"), testStoreScope(t))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if err := db.UpsertCharges(json.RawMessage(`{"id":"cr-misrouted-chg","account_id":"` + accountID + `","category":"payment_type","type":"charges","status":"active","enable":true}`)); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertPayouts(json.RawMessage(`{"id":"cr-misrouted-pay","account_id":"` + accountID + `","category":"payment_type","type":"payouts","status":"in_review","enable":true}`)); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertCharges(json.RawMessage(`{"id":"chg-real-keep","paykey":"pk_keep","amount":2500,"currency":"USD","payment_date":"2026-01-15","status":"paid"}`)); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertPayouts(json.RawMessage(`{"id":"pay-real-keep","paykey":"pk_keep2","amount":1500,"currency":"USD","payment_date":"2026-01-15","status":"paid"}`)); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", defaultDBPath("straddle")+"?mode=rw")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec("PRAGMA user_version = 3"); err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	sqlOut, stderr, err := runRootForAPITest(t, []string{"--json", "sql", "SELECT id FROM charges ORDER BY id"}, "")
	if err != nil {
		t.Fatalf("sql SELECT from charges failed: %v\nstderr: %s", err, stderr)
	}
	var chargeRows []map[string]any
	if err := json.Unmarshal([]byte(sqlOut), &chargeRows); err != nil {
		t.Fatalf("decode sql charges: %v\nstdout:\n%s", err, sqlOut)
	}
	if len(chargeRows) != 1 || chargeRows[0]["id"] != "chg-real-keep" {
		t.Errorf("sql charges after repair = %v, want only chg-real-keep", chargeRows)
	}

	listOut, stderr, err := runRootForAPITest(t, []string{"--json", "--data-source", "local", "accounts", "capability-requests", "list", accountID}, "")
	if err != nil {
		t.Fatalf("local capability-requests list after repair failed: %v\nstderr: %s", err, stderr)
	}
	_, listResults := decodeLocalCapabilityRequestsEnvelope(t, listOut)
	assertCapabilityRequestIDs(t, listResults, "cr-misrouted-chg", "cr-misrouted-pay")

	if _, _, err := runRootForAPITest(t, []string{"--json", "--data-source", "local", "charges", "get", "cr-misrouted-chg"}, ""); err == nil {
		t.Errorf("charges get cr-misrouted-chg --data-source local succeeded after repair, want not-found")
	}
}

func assertFreshCapabilityTables(t *testing.T, path string, want int) {
	t.Helper()
	db, err := sql.Open("sqlite", path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for table, expected := range map[string]int{"capability_requests": want, "charges": 0, "payouts": 0} {
		var typed, generic int
		if err := db.QueryRow(`SELECT (SELECT count(*) FROM `+table+`), (SELECT count(*) FROM resources WHERE resource_type = ?)`, table).Scan(&typed, &generic); err != nil {
			t.Fatal(err)
		}
		if typed != expected || generic != expected {
			t.Errorf("fresh %s: typed=%d generic=%d, want %d each", table, typed, generic, expected)
		}
	}
}
