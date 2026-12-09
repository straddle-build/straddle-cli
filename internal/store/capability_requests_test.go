// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

package store

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"
)

func decodeRowIDsAndStatuses(t *testing.T, rows []json.RawMessage) map[string]string {
	t.Helper()
	got := make(map[string]string, len(rows))
	for _, raw := range rows {
		var obj map[string]any
		if err := json.Unmarshal(raw, &obj); err != nil {
			t.Fatalf("unmarshal row %s: %v", string(raw), err)
		}
		id, _ := obj["id"].(string)
		if _, dup := got[id]; dup {
			t.Fatalf("duplicate capability request id %q in results", id)
		}
		status, _ := obj["status"].(string)
		got[id] = status
	}
	return got
}

func decodeResourceIDs(t *testing.T, rows []json.RawMessage) map[string]bool {
	t.Helper()
	ids := make(map[string]bool, len(rows))
	for _, raw := range rows {
		var obj map[string]any
		if err := json.Unmarshal(raw, &obj); err != nil {
			continue
		}
		if id, ok := obj["id"].(string); ok && id != "" {
			ids[id] = true
		}
	}
	return ids
}

func scanTableIDs(t *testing.T, s *Store, table string) map[string]bool {
	t.Helper()
	ids := map[string]bool{}
	if err := s.ScanTable(context.Background(), table, func(id string, _ []byte) {
		ids[id] = true
	}); err != nil {
		t.Fatalf("ScanTable(%q): %v", table, err)
	}
	return ids
}

func TestMigrateMisroutedCapabilityRequestsOnOpen(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "data.db")
	scopeA := testScope
	scopeB := Scope{Environment: "https://sandbox.straddle.com", Account: "acct-scope-b"}

	sA, err := Open(dbPath, scopeA)
	if err != nil {
		t.Fatalf("open scopeA: %v", err)
	}
	sB, err := Open(dbPath, scopeB)
	if err != nil {
		_ = sA.Close()
		t.Fatalf("open scopeB: %v", err)
	}
	setUpdatedAt := func(s *Store, resourceType, id string, ts time.Time) {
		t.Helper()
		res, err := s.db.Exec(
			`UPDATE resources SET updated_at = ? WHERE scope_environment = ? AND scope_account = ? AND resource_type = ? AND id = ?`,
			ts, s.scope.Environment, s.scope.Account, resourceType, id,
		)
		if err != nil {
			t.Fatalf("update updated_at %s/%s: %v", resourceType, id, err)
		}
		if n, _ := res.RowsAffected(); n != 1 {
			t.Fatalf("update updated_at %s/%s affected %d rows, want 1", resourceType, id, n)
		}
	}

	t1 := time.Date(2026, 11, 1, 1, 55, 0, 0, time.FixedZone("EDT", -4*60*60))
	t2 := time.Date(2026, 11, 1, 1, 5, 0, 0, time.FixedZone("EST", -5*60*60))

	// Seed pre-upgrade misrouted capability requests across generic resources,
	// FTS, and typed charges/payouts tables, alongside real payments and edge cases.
	if err := sA.UpsertCapabilityRequests(json.RawMessage(`{"id":"cr-ind-a","account_id":"acct-a","category":"customer_type","type":"individuals","status":"active","enable":true}`)); err != nil {
		t.Fatal(err)
	}
	if err := sA.Upsert("capability-requests", "cr-leg-a", json.RawMessage(`{"id":"cr-leg-a","accounts_id":"acct-a","type":"businesses","status":"in_review"}`)); err != nil {
		t.Fatal(err)
	}
	if err := sA.UpsertCharges(json.RawMessage(`{"id":"cr-chg-a","account_id":"acct-a","category":"payment_type","Type":"charges","status":"active","enable":true,"marker":"migrated_chg_token"}`)); err != nil {
		t.Fatal(err)
	}
	if err := sA.UpsertPayouts(json.RawMessage(`{"id":"cr-pay-a","parent_id":"acct-a","type":"payouts","status":"in_review","marker":"migrated_pay_token"}`)); err != nil {
		t.Fatal(err)
	}
	if err := sA.UpsertCharges(json.RawMessage(`{"id":"cr-no-owner","type":"charges","status":"inactive","marker":"no_owner_token"}`)); err != nil {
		t.Fatal(err)
	}
	if err := sA.UpsertCharges(json.RawMessage(`{"id":"cr-chg-b","account_id":"acct-b","parent_id":"acct-b","type":"charges","status":"active"}`)); err != nil {
		t.Fatal(err)
	}

	// Canonical copy is ten minutes newer across the DST rollback; migration must preserve it.
	if err := sA.UpsertCharges(json.RawMessage(`{"id":"cr-newer-canonical","account_id":"acct-a","type":"charges","status":"stale"}`)); err != nil {
		t.Fatal(err)
	}
	if err := sA.UpsertCapabilityRequests(json.RawMessage(`{"id":"cr-newer-canonical","account_id":"acct-a","type":"charges","status":"fresh"}`)); err != nil {
		t.Fatal(err)
	}
	setUpdatedAt(sA, "charges", "cr-newer-canonical", t1)
	setUpdatedAt(sA, "capability_requests", "cr-newer-canonical", t2)

	// Misrouted copy is ten minutes newer than canonical copy with an offset zone.
	if err := sA.UpsertCapabilityRequests(json.RawMessage(`{"id":"cr-newer-misrouted","account_id":"acct-a","type":"payouts","status":"stale"}`)); err != nil {
		t.Fatal(err)
	}
	if err := sA.UpsertPayouts(json.RawMessage(`{"id":"cr-newer-misrouted","account_id":"acct-a","type":"payouts","status":"fresh"}`)); err != nil {
		t.Fatal(err)
	}
	setUpdatedAt(sA, "capability_requests", "cr-newer-misrouted", t1.In(time.FixedZone("+0545", 5*3600+45*60)))
	setUpdatedAt(sA, "payouts", "cr-newer-misrouted", t2)

	// Tied timestamp: canonical capability_requests must win over misrouted charges.
	if err := sA.UpsertCharges(json.RawMessage(`{"id":"cr-tie","account_id":"acct-a","type":"charges","status":"stale-tie"}`)); err != nil {
		t.Fatal(err)
	}
	if err := sA.UpsertCapabilityRequests(json.RawMessage(`{"id":"cr-tie","account_id":"acct-a","type":"charges","status":"winner-tie"}`)); err != nil {
		t.Fatal(err)
	}
	setUpdatedAt(sA, "charges", "cr-tie", t1)
	setUpdatedAt(sA, "capability_requests", "cr-tie", t1)

	// Legacy hyphenated row is newer than misrouted row: preserving updated_at on migration keeps legacy newer.
	if err := sA.UpsertCharges(json.RawMessage(`{"id":"cr-newer-legacy","account_id":"acct-a","type":"charges","status":"stale-from-charges"}`)); err != nil {
		t.Fatal(err)
	}
	if err := sA.Upsert("capability-requests", "cr-newer-legacy", json.RawMessage(`{"id":"cr-newer-legacy","account_id":"acct-a","type":"charges","status":"fresh-legacy"}`)); err != nil {
		t.Fatal(err)
	}
	setUpdatedAt(sA, "charges", "cr-newer-legacy", t1)
	setUpdatedAt(sA, "capability-requests", "cr-newer-legacy", t2)

	for _, rt := range []string{"charges", "capability-requests"} {
		if err := sA.Upsert(rt, "cr-tie-legacy", json.RawMessage(`{"id":"cr-tie-legacy","account_id":"acct-a","type":"charges","status":"`+rt+`"}`)); err != nil {
			t.Fatal(err)
		}
		setUpdatedAt(sA, rt, "cr-tie-legacy", t1)
	}
	if err := sA.UpsertCapabilityRequests(json.RawMessage(`{"id":"cr-no-owner","account_id":"old-owner"}`)); err != nil {
		t.Fatal(err)
	}
	setUpdatedAt(sA, "capability_requests", "cr-no-owner", t1)
	setUpdatedAt(sA, "charges", "cr-no-owner", t2)
	if err := sA.Upsert("capability_requests", "cr-pay-a", json.RawMessage(`broken`)); err != nil {
		t.Fatal(err)
	}
	if _, err := sA.db.Exec(`UPDATE resources SET updated_at = NULL WHERE id = 'cr-pay-a' AND resource_type = 'payouts'`); err != nil {
		t.Fatal(err)
	}

	// Orphaned misrouted rows present only in typed charges/payouts tables.
	if _, err := sA.db.Exec(
		`INSERT INTO "charges" ("scope_environment", "scope_account", "id", "data") VALUES (?, ?, ?, ?)`,
		scopeA.Environment, scopeA.Account, "cr-orphan-chg", `{"id":"cr-orphan-chg","account_id":"acct-a","type":"charges","status":"active"}`,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := sA.db.Exec(
		`INSERT INTO "payouts" ("scope_environment", "scope_account", "id", "data") VALUES (?, ?, ?, ?)`,
		scopeA.Environment, scopeA.Account, "cr-orphan-pay", `{"id":"cr-orphan-pay","account_id":"acct-a","Type":"payouts","status":"active"}`,
	); err != nil {
		t.Fatal(err)
	}

	// Malformed non-JSON raw charge row and real/adversarial payment rows must stay untouched.
	if err := sA.Upsert("charges", "charges", json.RawMessage(`<html>err</html>`)); err != nil {
		t.Fatal(err)
	}
	untouchedCharges := []struct {
		id      string
		payload string
	}{
		{"chg-real-1", `{"id":"chg-real-1","paykey":"pk_1","amount":10000,"currency":"USD","payment_date":"2026-01-15","status":"paid"}`},
		{"chg-with-acct", `{"id":"chg-with-acct","account_id":"acct-a","paykey":"pk_3","amount":2500,"payment_date":"2026-01-15","status":"paid"}`},
		{"chg-adv-paykey", `{"id":"chg-adv-paykey","account_id":"acct-a","type":"charges","paykey":"pk_4","status":"paid"}`},
		{"chg-adv-paykey-null", `{"id":"chg-adv-paykey-null","account_id":"acct-a","type":"charges","paykey":null,"status":"paid"}`},
		{"chg-adv-amount-zero", `{"id":"chg-adv-amount-zero","account_id":"acct-a","type":"charges","amount":0,"status":"paid"}`},
		{"cr-wrong-bucket-1", `{"id":"cr-wrong-bucket-1","account_id":"acct-a","type":"payouts","status":"active"}`},
		{"cr-null-type", `{"id":"cr-null-type","account_id":"acct-a","type":null,"Type":"charges"}`},
	}
	for _, row := range untouchedCharges {
		if err := sA.UpsertCharges(json.RawMessage(row.payload)); err != nil {
			t.Fatalf("seed charge %s: %v", row.id, err)
		}
	}
	untouchedPayouts := []struct {
		id      string
		payload string
	}{
		{"pay-real-1", `{"id":"pay-real-1","paykey":"pk_2","amount":5000,"currency":"USD","payment_date":"2026-01-15","status":"paid"}`},
		{"pay-adv-date", `{"id":"pay-adv-date","parent_id":"acct-a","type":"payouts","payment_date":"2026-01-15","status":"paid"}`},
		{"cr-wrong-bucket-2", `{"id":"cr-wrong-bucket-2","account_id":"acct-a","type":"charges","status":"active"}`},
	}
	for _, row := range untouchedPayouts {
		if err := sA.UpsertPayouts(json.RawMessage(row.payload)); err != nil {
			t.Fatalf("seed payout %s: %v", row.id, err)
		}
	}
	if err := sA.Close(); err != nil {
		t.Fatal(err)
	}

	// Seed a second scope before closing so both scopes are unmigrated prior to first reopen.
	if err := sB.UpsertCharges(json.RawMessage(`{"id":"cr-scope-b","account_id":"acct-sb","type":"charges","status":"active"}`)); err != nil {
		t.Fatal(err)
	}
	if err := sB.UpsertCharges(json.RawMessage(`{"id":"chg-scope-b","paykey":"pk_sb","amount":500,"payment_date":"2026-02-01","status":"paid"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := sB.db.Exec(`PRAGMA user_version = 3`); err != nil {
		t.Fatal(err)
	}
	if err := sB.Close(); err != nil {
		t.Fatal(err)
	}
	// Opening the v3 database from either scope upgrades both scopes.
	verifyScopeA := func(pass string) {
		t.Helper()
		s, err := Open(dbPath, scopeA)
		if err != nil {
			t.Fatalf("%s: reopen scopeA: %v", pass, err)
		}
		defer s.Close()

		ver, err := s.SchemaVersion()
		if err != nil {
			t.Fatalf("%s: SchemaVersion: %v", pass, err)
		}
		if ver != StoreSchemaVersion {
			t.Fatalf("%s: schema version = %d, want %d", pass, ver, StoreSchemaVersion)
		}

		rows, err := s.ListAccountCapabilityRequests("acct-a")
		if err != nil {
			t.Fatalf("%s: ListAccountCapabilityRequests(acct-a): %v", pass, err)
		}
		got := decodeRowIDsAndStatuses(t, rows)
		want := map[string]string{
			"cr-ind-a":           "active",
			"cr-leg-a":           "in_review",
			"cr-chg-a":           "active",
			"cr-pay-a":           "in_review",
			"cr-newer-canonical": "fresh",
			"cr-newer-misrouted": "fresh",
			"cr-tie":             "winner-tie",
			"cr-newer-legacy":    "fresh-legacy",
			"cr-orphan-chg":      "active",
			"cr-orphan-pay":      "active",
			"cr-tie-legacy":      "capability-requests",
		}
		if len(got) != len(want) {
			t.Fatalf("%s: acct-a capability requests = %v, want %v", pass, got, want)
		}
		for id, wantStatus := range want {
			if got[id] != wantStatus {
				t.Errorf("%s: acct-a %q status = %q, want %q", pass, id, got[id], wantStatus)
			}
		}

		// No-owner misrouted row must survive in generic resources[capability_requests] and leave charges.
		if _, err := s.Get("capability_requests", "cr-no-owner"); err != nil {
			t.Errorf("%s: expected cr-no-owner in capability_requests: %v", pass, err)
		}
		if _, err := s.Get("charges", "cr-no-owner"); err == nil {
			t.Errorf("%s: cr-no-owner still present in charges", pass)
		}

		// Normalized parent_id must be stamped on migrated cr-chg-a in both generic and typed tables.
		rawChgCR, err := s.Get("capability_requests", "cr-chg-a")
		if err != nil {
			t.Fatalf("%s: get migrated cr-chg-a: %v", pass, err)
		}
		var chgCRObj map[string]any
		if err := json.Unmarshal(rawChgCR, &chgCRObj); err != nil {
			t.Fatalf("%s: unmarshal cr-chg-a: %v", pass, err)
		}
		if chgCRObj["parent_id"] != "acct-a" {
			t.Errorf("%s: migrated cr-chg-a parent_id = %v, want acct-a", pass, chgCRObj["parent_id"])
		}

		// Malformed non-JSON raw charge row must remain untouched.
		rawHTML, err := s.Get("charges", "charges")
		if err != nil || string(rawHTML) != `<html>err</html>` {
			t.Errorf("%s: malformed charge row = (%q, %v), want <html>err</html>", pass, string(rawHTML), err)
		}

		// Generic charges/payouts must contain only the untouched rows (no migrated capability requests).
		chargeRows, err := s.List("charges", 0)
		if err != nil {
			t.Fatalf("%s: list charges: %v", pass, err)
		}
		chargeIDs := decodeResourceIDs(t, chargeRows)
		if len(chargeIDs) != len(untouchedCharges) {
			t.Errorf("%s: generic charges IDs = %v, want %d untouched rows", pass, chargeIDs, len(untouchedCharges))
		}
		for _, row := range untouchedCharges {
			if !chargeIDs[row.id] {
				t.Errorf("%s: missing untouched charge %q in generic resources", pass, row.id)
			}
		}
		payoutRows, err := s.List("payouts", 0)
		if err != nil {
			t.Fatalf("%s: list payouts: %v", pass, err)
		}
		payoutIDs := decodeResourceIDs(t, payoutRows)
		if len(payoutIDs) != len(untouchedPayouts) {
			t.Errorf("%s: generic payouts IDs = %v, want %d untouched rows", pass, payoutIDs, len(untouchedPayouts))
		}
		for _, row := range untouchedPayouts {
			if !payoutIDs[row.id] {
				t.Errorf("%s: missing untouched payout %q in generic resources", pass, row.id)
			}
		}

		// Typed charges/payouts must exclude migrated and orphaned capability requests and keep real payments.
		typedCharges := scanTableIDs(t, s, "charges")
		if len(typedCharges) != len(untouchedCharges) {
			t.Errorf("%s: typed charges = %v, want %d untouched rows", pass, typedCharges, len(untouchedCharges))
		}
		typedPayouts := scanTableIDs(t, s, "payouts")
		if len(typedPayouts) != len(untouchedPayouts) {
			t.Errorf("%s: typed payouts = %v, want %d untouched rows", pass, typedPayouts, len(untouchedPayouts))
		}
		typedCapReqs := scanTableIDs(t, s, "capability_requests")
		for _, id := range []string{"cr-ind-a", "cr-chg-a", "cr-pay-a", "cr-chg-b", "cr-newer-canonical", "cr-newer-misrouted", "cr-tie", "cr-orphan-chg", "cr-orphan-pay"} {
			if !typedCapReqs[id] {
				t.Errorf("%s: typed capability_requests missing %q (got %v)", pass, id, typedCapReqs)
			}
		}
		if typedCapReqs["cr-no-owner"] {
			t.Errorf("%s: typed capability_requests should not contain ownerless cr-no-owner", pass)
		}

		// FTS entries must move out of charges/payouts and into capability_requests.
		for _, tc := range []struct {
			resourceType string
			query        string
			wantCount    int
		}{
			{"charges", "migrated_chg_token", 0},
			{"payouts", "migrated_pay_token", 0},
			{"charges", "no_owner_token", 0},
			{"capability_requests", "migrated_chg_token", 1},
			{"capability_requests", "migrated_pay_token", 1},
			{"capability_requests", "no_owner_token", 1},
		} {
			hits, err := s.SearchTyped(tc.resourceType, tc.query, 10)
			if err != nil {
				t.Fatalf("%s: SearchTyped(%q, %q): %v", pass, tc.resourceType, tc.query, err)
			}
			if len(hits) != tc.wantCount {
				t.Errorf("%s: SearchTyped(%q, %q) = %d hits, want %d", pass, tc.resourceType, tc.query, len(hits), tc.wantCount)
			}
		}
	}

	verifyScopeA("first-reopen")
	verifyScopeA("second-reopen-idempotent")

	// Verify scopeB was also migrated by the Open on scopeA.
	sBCheck, err := Open(dbPath, scopeB)
	if err != nil {
		t.Fatalf("reopen scopeB: %v", err)
	}
	defer sBCheck.Close()
	sbCapReqs, err := sBCheck.ListAccountCapabilityRequests("acct-sb")
	if err != nil {
		t.Fatalf("scopeB ListAccountCapabilityRequests: %v", err)
	}
	if got := decodeRowIDsAndStatuses(t, sbCapReqs); len(got) != 1 || got["cr-scope-b"] != "active" {
		t.Errorf("scopeB capability requests = %v, want cr-scope-b=active", got)
	}
	sbCharges := scanTableIDs(t, sBCheck, "charges")
	if len(sbCharges) != 1 || !sbCharges["chg-scope-b"] {
		t.Errorf("scopeB typed charges = %v, want only chg-scope-b", sbCharges)
	}
}

func TestListAccountCapabilityRequestsDeduplicationTieBreakAndOwnership(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "data.db")
	s, err := Open(dbPath, testScope)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer s.Close()

	setUpdatedAt := func(resourceType, id string, ts time.Time) {
		t.Helper()
		res, err := s.db.Exec(
			`UPDATE resources SET updated_at = ? WHERE scope_environment = ? AND scope_account = ? AND resource_type = ? AND id = ?`,
			ts, s.scope.Environment, s.scope.Account, resourceType, id,
		)
		if err != nil {
			t.Fatalf("update updated_at %s/%s: %v", resourceType, id, err)
		}
		if n, _ := res.RowsAffected(); n != 1 {
			t.Fatalf("update updated_at %s/%s affected %d rows, want 1", resourceType, id, n)
		}
	}

	// The clock rolls back, but the second write is ten minutes newer.
	t1 := time.Date(2026, 11, 1, 1, 55, 0, 0, time.FixedZone("EDT", -4*60*60))
	t2 := time.Date(2026, 11, 1, 1, 5, 0, 0, time.FixedZone("EST", -5*60*60))

	if err := s.Upsert("capability-requests", "cr-newer-canonical", json.RawMessage(`{"id":"cr-newer-canonical","account_id":"acct-1","type":"charges","status":"stale"}`)); err != nil {
		t.Fatal(err)
	}
	if err := s.Upsert("capability_requests", "cr-newer-canonical", json.RawMessage(`{"id":"cr-newer-canonical","account_id":"acct-1","type":"charges","status":"fresh"}`)); err != nil {
		t.Fatal(err)
	}
	setUpdatedAt("capability-requests", "cr-newer-canonical", t1)
	setUpdatedAt("capability_requests", "cr-newer-canonical", t2)

	if err := s.Upsert("capability_requests", "cr-newer-legacy", json.RawMessage(`{"id":"cr-newer-legacy","account_id":"acct-1","type":"payouts","status":"stale"}`)); err != nil {
		t.Fatal(err)
	}
	if err := s.Upsert("capability-requests", "cr-newer-legacy", json.RawMessage(`{"id":"cr-newer-legacy","account_id":"acct-1","type":"payouts","status":"fresh"}`)); err != nil {
		t.Fatal(err)
	}
	setUpdatedAt("capability_requests", "cr-newer-legacy", t1.In(time.FixedZone("+0545", 5*3600+45*60)))
	setUpdatedAt("capability-requests", "cr-newer-legacy", t2)

	for _, rt := range []string{"capability-requests", "capability_requests"} {
		status := "loser-" + rt
		if rt == "capability_requests" {
			status = "winner-canonical"
		}
		if err := s.Upsert(rt, "cr-tie-canonical", json.RawMessage(`{"id":"cr-tie-canonical","account_id":"acct-1","type":"payouts","status":"`+status+`"}`)); err != nil {
			t.Fatal(err)
		}
		setUpdatedAt(rt, "cr-tie-canonical", t1)
	}

	if err := s.Upsert("capability-requests", "cr-reassigned", json.RawMessage(`{"id":"cr-reassigned","account_id":"acct-1","type":"charges","status":"old-owner"}`)); err != nil {
		t.Fatal(err)
	}
	if err := s.Upsert("capability_requests", "cr-reassigned", json.RawMessage(`{"id":"cr-reassigned","account_id":"acct-2","type":"charges","status":"new-owner"}`)); err != nil {
		t.Fatal(err)
	}
	setUpdatedAt("capability-requests", "cr-reassigned", t1)
	setUpdatedAt("capability_requests", "cr-reassigned", t2)

	if err := s.Upsert("capability_requests", "malformed", json.RawMessage(`<html>err</html>`)); err != nil {
		t.Fatal(err)
	}

	acct1Rows, err := s.ListAccountCapabilityRequests("acct-1")
	if err != nil {
		t.Fatalf("ListAccountCapabilityRequests(acct-1): %v", err)
	}
	got1 := decodeRowIDsAndStatuses(t, acct1Rows)
	want1 := map[string]string{
		"cr-newer-canonical": "fresh",
		"cr-newer-legacy":    "fresh",
		"cr-tie-canonical":   "winner-canonical",
	}
	if len(got1) != len(want1) {
		t.Fatalf("acct-1 got %d rows (%v), want %d (%v)", len(got1), got1, len(want1), want1)
	}
	for id, wantStatus := range want1 {
		if got1[id] != wantStatus {
			t.Errorf("acct-1 row %q status = %q, want %q", id, got1[id], wantStatus)
		}
	}

	acct2Rows, err := s.ListAccountCapabilityRequests("acct-2")
	if err != nil {
		t.Fatalf("ListAccountCapabilityRequests(acct-2): %v", err)
	}
	got2 := decodeRowIDsAndStatuses(t, acct2Rows)
	want2 := map[string]string{"cr-reassigned": "new-owner"}
	if len(got2) != len(want2) || got2["cr-reassigned"] != "new-owner" {
		t.Fatalf("acct-2 got %v, want %v", got2, want2)
	}
}

func TestCapabilityRequestUpgradePreservesCollidingSearchHits(t *testing.T) {
	path := filepath.Join(t.TempDir(), "collision.db")
	s, err := Open(path, testScope)
	if err != nil {
		t.Fatal(err)
	}
	// Aa and BB have the same legacy rowid in each bucket. Source and
	// destination slots both belong to unrelated BB records.
	for _, row := range []struct{ bucket, id, payload string }{
		{"charges", "BB", `{"id":"BB","amount":250,"marker":"realcharge"}`},
		{"capability_requests", "BB", `{"id":"BB","marker":"otherrequest"}`},
		{"charges", "Aa", `{"id":"Aa","type":"charges","marker":"movedrequest"}`},
	} {
		if err := s.Upsert(row.bucket, row.id, json.RawMessage(row.payload)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.db.Exec(`PRAGMA user_version = 3`); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path, testScope)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for marker, bucket := range map[string]string{"realcharge": "charges", "otherrequest": "capability_requests", "movedrequest": "capability_requests"} {
		hits, err := s.SearchTyped(bucket, marker, 10)
		if err != nil || len(hits) != 1 {
			t.Errorf("search %s for %s: got %s, %v", bucket, marker, hits, err)
		}
	}
	// Regression: insert colliding A ("Aa") then B ("BB") in charges (A takes H,
	// B probes to H+1); delete A via upgrade, then update B and confirm search
	// finds only B's new text with zero stale or duplicate hits.
	path2 := filepath.Join(t.TempDir(), "collision-update.db")
	s2, err := Open(path2, testScope)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct{ id, payload string }{
		{"Aa", `{"id":"Aa","type":"charges","marker":"misroutedfirst"}`},
		{"BB", `{"id":"BB","amount":250,"marker":"stalecharge"}`},
	} {
		if err := s2.Upsert("charges", row.id, json.RawMessage(row.payload)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s2.db.Exec(`PRAGMA user_version = 3`); err != nil {
		t.Fatal(err)
	}
	if err := s2.Close(); err != nil {
		t.Fatal(err)
	}
	s2, err = Open(path2, testScope)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if err := s2.Upsert("charges", "BB", json.RawMessage(`{"id":"BB","amount":300,"marker":"updatedcharge"}`)); err != nil {
		t.Fatal(err)
	}
	if staleHits, err := s2.SearchTyped("charges", "stalecharge", 10); err != nil || len(staleHits) != 0 {
		t.Errorf("search charges for stalecharge: got %d hits (%s), err=%v; want 0", len(staleHits), staleHits, err)
	}
	if freshHits, err := s2.SearchTyped("charges", "updatedcharge", 10); err != nil || len(freshHits) != 1 {
		t.Errorf("search charges for updatedcharge: got %d hits (%s), err=%v; want 1", len(freshHits), freshHits, err)
	}
}
