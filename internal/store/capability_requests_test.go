// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

package store

import (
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

func TestListAccountCapabilityRequestsIncludesDispatchedPaymentCapabilitiesAndExcludesPayments(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "data.db")
	s, err := Open(dbPath, testScope)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer s.Close()

	const acctA = "acct-a"

	seed := []struct {
		resourceType string
		id           string
		payload      string
	}{
		// acct-a capability requests across every storage location and owner field.
		{"capability_requests", "cr-ind-a", `{"id":"cr-ind-a","account_id":"acct-a","category":"customer_type","type":"individuals","status":"active","enable":true}`},
		{"capability-requests", "cr-leg-a", `{"id":"cr-leg-a","accounts_id":"acct-a","type":"businesses","status":"in_review"}`},
		{"charges", "cr-chg-a", `{"id":"cr-chg-a","account_id":"acct-a","parent_id":"acct-a","category":"payment_type","type":"charges","status":"active","enable":true}`},
		{"payouts", "cr-pay-a", `{"id":"cr-pay-a","parent_id":"acct-a","type":"payouts","status":"in_review"}`},

		// acct-b capability requests must never appear for acct-a.
		{"capability_requests", "cr-ind-b", `{"id":"cr-ind-b","account_id":"acct-b","type":"individuals","status":"active"}`},
		{"charges", "cr-chg-b", `{"id":"cr-chg-b","account_id":"acct-b","parent_id":"acct-b","type":"charges","status":"active"}`},
		{"payouts", "cr-pay-b", `{"id":"cr-pay-b","account_id":"acct-b","parent_id":"acct-b","type":"payouts","status":"active"}`},

		{"charges", "charges", `<html>err</html>`},

		// Real Charge and Payout payment rows (schema-compliant and adversarial synthetic shapes).
		{"charges", "chg-real-1", `{"id":"chg-real-1","paykey":"pk_1","amount":10000,"currency":"USD","payment_date":"2026-01-15","status":"paid"}`},
		{"payouts", "pay-real-1", `{"id":"pay-real-1","paykey":"pk_2","amount":5000,"currency":"USD","payment_date":"2026-01-15","status":"paid"}`},
		{"charges", "chg-with-acct", `{"id":"chg-with-acct","account_id":"acct-a","paykey":"pk_3","amount":2500,"payment_date":"2026-01-15","status":"paid"}`},
		{"charges", "chg-adv-paykey", `{"id":"chg-adv-paykey","account_id":"acct-a","type":"charges","paykey":"pk_4","status":"paid"}`},
		{"charges", "chg-adv-paykey-null", `{"id":"chg-adv-paykey-null","account_id":"acct-a","type":"charges","paykey":null,"status":"paid"}`},
		{"charges", "chg-adv-amount-zero", `{"id":"chg-adv-amount-zero","account_id":"acct-a","type":"charges","amount":0,"status":"paid"}`},
		{"payouts", "pay-adv-date", `{"id":"pay-adv-date","parent_id":"acct-a","type":"payouts","payment_date":"2026-01-15","status":"paid"}`},

		// Mismatched discriminator under charges/payouts must not match.
		{"charges", "cr-wrong-bucket-1", `{"id":"cr-wrong-bucket-1","account_id":"acct-a","type":"payouts","status":"active"}`},
		{"payouts", "cr-wrong-bucket-2", `{"id":"cr-wrong-bucket-2","account_id":"acct-a","type":"charges","status":"active"}`},
		{"charges", "cr-null-type", `{"id":"cr-null-type","account_id":"acct-a","type":null,"Type":"charges"}`},
	}

	for _, row := range seed {
		if err := s.Upsert(row.resourceType, row.id, json.RawMessage(row.payload)); err != nil {
			t.Fatalf("upsert %s/%s: %v", row.resourceType, row.id, err)
		}
	}

	rows, err := s.ListAccountCapabilityRequests(acctA)
	if err != nil {
		t.Fatalf("ListAccountCapabilityRequests(%q): %v", acctA, err)
	}
	got := decodeRowIDsAndStatuses(t, rows)
	want := map[string]string{
		"cr-ind-a": "active",
		"cr-leg-a": "in_review",
		"cr-chg-a": "active",
		"cr-pay-a": "in_review",
	}
	if len(got) != len(want) {
		t.Fatalf("got %d rows (%v), want %d (%v)", len(got), got, len(want), want)
	}
	for id, wantStatus := range want {
		if got[id] != wantStatus {
			t.Errorf("row %q status = %q, want %q", id, got[id], wantStatus)
		}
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

	if err := s.Upsert("charges", "cr-newer-canonical", json.RawMessage(`{"id":"cr-newer-canonical","account_id":"acct-1","type":"charges","status":"stale"}`)); err != nil {
		t.Fatal(err)
	}
	if err := s.Upsert("capability_requests", "cr-newer-canonical", json.RawMessage(`{"id":"cr-newer-canonical","account_id":"acct-1","type":"charges","status":"fresh"}`)); err != nil {
		t.Fatal(err)
	}
	setUpdatedAt("charges", "cr-newer-canonical", t1)
	setUpdatedAt("capability_requests", "cr-newer-canonical", t2)

	if err := s.Upsert("capability_requests", "cr-newer-dispatched", json.RawMessage(`{"id":"cr-newer-dispatched","account_id":"acct-1","type":"payouts","status":"stale"}`)); err != nil {
		t.Fatal(err)
	}
	if err := s.Upsert("payouts", "cr-newer-dispatched", json.RawMessage(`{"id":"cr-newer-dispatched","account_id":"acct-1","type":"payouts","status":"fresh"}`)); err != nil {
		t.Fatal(err)
	}
	setUpdatedAt("capability_requests", "cr-newer-dispatched", t1.In(time.FixedZone("+0545", 5*3600+45*60)))
	setUpdatedAt("payouts", "cr-newer-dispatched", t2)

	for _, rt := range []string{"payouts", "capability-requests", "capability_requests"} {
		status := "loser-" + rt
		if rt == "capability_requests" {
			status = "winner-canonical"
		}
		if err := s.Upsert(rt, "cr-tie-canonical", json.RawMessage(`{"id":"cr-tie-canonical","account_id":"acct-1","type":"payouts","status":"`+status+`"}`)); err != nil {
			t.Fatal(err)
		}
		setUpdatedAt(rt, "cr-tie-canonical", t1)
	}

	for _, rt := range []string{"charges", "capability-requests"} {
		status := "loser-" + rt
		if rt == "capability-requests" {
			status = "winner-legacy"
		}
		if err := s.Upsert(rt, "cr-tie-legacy", json.RawMessage(`{"id":"cr-tie-legacy","account_id":"acct-1","type":"charges","status":"`+status+`"}`)); err != nil {
			t.Fatal(err)
		}
		setUpdatedAt(rt, "cr-tie-legacy", t1)
	}

	if err := s.Upsert("charges", "cr-reassigned", json.RawMessage(`{"id":"cr-reassigned","account_id":"acct-1","type":"charges","status":"old-owner"}`)); err != nil {
		t.Fatal(err)
	}
	if err := s.Upsert("capability_requests", "cr-reassigned", json.RawMessage(`{"id":"cr-reassigned","account_id":"acct-2","type":"charges","status":"new-owner"}`)); err != nil {
		t.Fatal(err)
	}
	setUpdatedAt("charges", "cr-reassigned", t1)
	setUpdatedAt("capability_requests", "cr-reassigned", t2)

	acct1Rows, err := s.ListAccountCapabilityRequests("acct-1")
	if err != nil {
		t.Fatalf("ListAccountCapabilityRequests(acct-1): %v", err)
	}
	got1 := decodeRowIDsAndStatuses(t, acct1Rows)
	want1 := map[string]string{
		"cr-newer-canonical":  "fresh",
		"cr-newer-dispatched": "fresh",
		"cr-tie-canonical":    "winner-canonical",
		"cr-tie-legacy":       "winner-legacy",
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
