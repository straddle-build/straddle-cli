// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.
//
// Tests for the cashflow command's status-aware aggregation. Terminal payments
// (failed before funding, cancelled, reversed after funding) must not be
// booked as money that moved, mirroring the reconcile command's policy (commit
// a74ce9a). Only settleable / in-flight / settled statuses count toward
// charge_in, payout_out, and net, in both the JSON and human-table outputs.
package cli

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/straddle-build/straddle-cli/internal/store"
)

// todayStr returns today's date in the date-only layout the cashflow loop
// buckets on (len == 10), so seeded payments always land inside the --days
// window regardless of the host clock. The cashflow command computes "today"
// from the same time.Now() instant in the same process.
func todayStr(t *testing.T) string {
	t.Helper()
	return time.Now().Format("2006-01-02")
}

// seedCashflowStore opens a fresh store at dbPath, seeds it with the given
// payments, and closes it so the cashflow command reopens it read-only. The
// environment is isolated before opening so the store scope resolves the way
// the command under test will read it (mirrors seedReconcileStore, commit
// 826f20c).
func seedCashflowStore(t *testing.T, dbPath string, payments []json.RawMessage) {
	t.Helper()
	isolateAPIConfig(t)
	t.Setenv("HOME", t.TempDir())
	db, err := store.Open(dbPath, testStoreScope(t))
	if err != nil {
		t.Fatalf("open seed store: %v", err)
	}
	if len(payments) > 0 {
		if _, _, err := db.UpsertBatch("payments", payments); err != nil {
			t.Fatalf("seed payments: %v", err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close seed store: %v", err)
	}
}

// runCashflowCmd drives RootCmd() with `cashflow --db dbPath <args>` and
// returns stdout/stderr/err. Environment isolation is assumed to already be
// in place from seedCashflowStore or the caller.
func runCashflowCmd(t *testing.T, dbPath string, args ...string) (string, string, error) {
	t.Helper()
	cmd := RootCmd()
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetIn(strings.NewReader(""))
	cmd.SetArgs(append([]string{"cashflow", "--db", dbPath}, args...))
	err := cmd.Execute()
	return stdout.String(), stderr.String(), err
}

// TestCashflowStatusesExcluded is a table-driven test that pins whether a
// single payment in each lifecycle status is counted toward the day's
// charge_in. Only terminal statuses that never settled or came back (failed,
// cancelled, reversed) are excluded; every other lifecycle status (created,
// validating, scheduled, on_hold, pending, paid) is counted as volume in
// flight or settled cash.
func TestCashflowStatusesExcluded(t *testing.T) {
	cases := []struct {
		status  string
		counted bool
	}{
		{"created", true},
		{"validating", true},
		{"scheduled", true},
		{"on_hold", true},
		{"pending", true},
		{"paid", true},
		{"failed", false},
		{"cancelled", false},
		{"reversed", false},
	}
	for _, tc := range cases {
		t.Run(tc.status, func(t *testing.T) {
			payments := []json.RawMessage{
				json.RawMessage(`{"id":"pay_` + tc.status + `","payment_type":"charge","status":"` + tc.status + `","amount":10000,"currency":"USD","created_at":"` + todayStr(t) + `"}`),
			}
			dbPath := filepath.Join(t.TempDir(), "cashflow.db")
			seedCashflowStore(t, dbPath, payments)

			stdout, stderr, err := runCashflowCmd(t, dbPath, "--days", "1", "--json")
			if err != nil {
				t.Fatalf("cashflow --json failed: %v\nstderr: %s", err, stderr)
			}

			var result cashflowResult
			if err := json.Unmarshal([]byte(stdout), &result); err != nil {
				t.Fatalf("expected JSON result, got: %s\nerr: %v", stdout, err)
			}
			if len(result.Buckets) != 1 {
				t.Fatalf("expected 1 day bucket, got %d\nresult: %s", len(result.Buckets), stdout)
			}
			b := result.Buckets[0]
			if tc.counted {
				if b.ChargeCount != 1 || b.ChargeIn != 10000 {
					t.Errorf("status %q should be counted: charge_count = %d, charge_in = %d, want 1 / 10000\nbucket: %s",
						tc.status, b.ChargeCount, b.ChargeIn, stdout)
				}
				if result.TotalIn != 10000 {
					t.Errorf("status %q: total_in = %d, want 10000\nresult: %s", tc.status, result.TotalIn, stdout)
				}
				if result.Net != 10000 {
					t.Errorf("status %q: net = %d, want 10000\nresult: %s", tc.status, result.Net, stdout)
				}
			} else {
				if b.ChargeCount != 0 || b.ChargeIn != 0 {
					t.Errorf("status %q must NOT be counted: charge_count = %d, charge_in = %d, want 0 / 0\nbucket: %s",
						tc.status, b.ChargeCount, b.ChargeIn, stdout)
				}
				if result.TotalIn != 0 {
					t.Errorf("status %q: total_in = %d, want 0\nresult: %s", tc.status, result.TotalIn, stdout)
				}
				if result.Net != 0 {
					t.Errorf("status %q: net = %d, want 0\nresult: %s", tc.status, result.Net, stdout)
				}
			}
		})
	}
}

// TestCashflowExcludesTerminalStatuses is the core regression test mirroring
// TestReconcileOutstandingJSONExcludesTerminalStatuses. It seeds a realistic
// mix of charges and payouts across counted statuses (paid, created,
// scheduled, pending) and excluded terminal statuses (failed, cancelled,
// reversed) for BOTH directions, all sharing today's date, then asserts the
// JSON totals and the single day bucket.
//
//	Counted money in:  paid 40000 + created 10000 + scheduled 10000 = 60000
//	Counted money out: pending 25000 = 25000
//	Excluded:          failed charge 50000, reversed charge 20000,
//	                   cancelled payout 30000, reversed payout 15000
//	Net:               60000 - 25000 = 35000
//
// Without the fix the totals are inflated to total_in 130000, total_out 55000,
// net 75000 (the figures from the bug report).
func TestCashflowExcludesTerminalStatuses(t *testing.T) {
	today := todayStr(t)
	payments := []json.RawMessage{
		// Counted charges (money in / in flight).
		json.RawMessage(`{"id":"pay_paid","payment_type":"charge","status":"paid","amount":40000,"currency":"USD","created_at":"` + today + `"}`),
		json.RawMessage(`{"id":"pay_created","payment_type":"charge","status":"created","amount":10000,"currency":"USD","created_at":"` + today + `"}`),
		json.RawMessage(`{"id":"pay_scheduled","payment_type":"charge","status":"scheduled","amount":10000,"currency":"USD","created_at":"` + today + `"}`),
		// Counted payouts (money out / in flight).
		json.RawMessage(`{"id":"pay_pending_payout","payment_type":"payout","status":"pending","amount":25000,"currency":"USD","created_at":"` + today + `"}`),
		// Excluded: terminal charges (money never moved / came back).
		json.RawMessage(`{"id":"pay_failed","payment_type":"charge","status":"failed","amount":50000,"currency":"USD","created_at":"` + today + `","status_details":{"code":"R01","reason":"nsf"}}`),
		json.RawMessage(`{"id":"pay_reversed","payment_type":"charge","status":"reversed","amount":20000,"currency":"USD","created_at":"` + today + `"}`),
		// Excluded: terminal payouts (money never moved / came back).
		json.RawMessage(`{"id":"pay_cancelled_payout","payment_type":"payout","status":"cancelled","amount":30000,"currency":"USD","created_at":"` + today + `"}`),
		json.RawMessage(`{"id":"pay_reversed_payout","payment_type":"payout","status":"reversed","amount":15000,"currency":"USD","created_at":"` + today + `"}`),
	}
	dbPath := filepath.Join(t.TempDir(), "cashflow.db")
	seedCashflowStore(t, dbPath, payments)

	stdout, stderr, err := runCashflowCmd(t, dbPath, "--days", "1", "--json")
	if err != nil {
		t.Fatalf("cashflow --json failed: %v\nstderr: %s", err, stderr)
	}

	var result cashflowResult
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("expected JSON result, got: %s\nerr: %v", stdout, err)
	}

	if result.TotalIn != 60000 {
		t.Errorf("total_in = %d, want 60000 (paid 40000 + created 10000 + scheduled 10000; failed/reversed charges excluded)\nresult: %s",
			result.TotalIn, stdout)
	}
	if result.TotalOut != 25000 {
		t.Errorf("total_out = %d, want 25000 (pending payout only; cancelled/reversed payouts excluded)\nresult: %s",
			result.TotalOut, stdout)
	}
	if result.Net != 35000 {
		t.Errorf("net = %d, want 35000 (60000 - 25000)\nresult: %s", result.Net, stdout)
	}
	if len(result.Buckets) != 1 {
		t.Fatalf("expected 1 day bucket, got %d\nresult: %s", len(result.Buckets), stdout)
	}
	b := result.Buckets[0]
	if b.ChargeCount != 3 || b.ChargeIn != 60000 {
		t.Errorf("bucket charge_count = %d / charge_in = %d, want 3 / 60000\nbucket: %s",
			b.ChargeCount, b.ChargeIn, stdout)
	}
	if b.PayoutCount != 1 || b.PayoutOut != 25000 {
		t.Errorf("bucket payout_count = %d / payout_out = %d, want 1 / 25000\nbucket: %s",
			b.PayoutCount, b.PayoutOut, stdout)
	}
	if b.Net != 35000 {
		t.Errorf("bucket net = %d, want 35000\nbucket: %s", b.Net, stdout)
	}
}

// TestCashflowHumanFooterExcludesTerminalStatuses asserts the human-readable
// footer ("Total in ... | total out ... | net ...") reflects the same
// status-aware totals as the JSON path, so users reading the terminal are not
// misled by inflated figures that include money which never moved.
func TestCashflowHumanFooterExcludesTerminalStatuses(t *testing.T) {
	today := todayStr(t)
	payments := []json.RawMessage{
		json.RawMessage(`{"id":"pay_paid","payment_type":"charge","status":"paid","amount":40000,"currency":"USD","created_at":"` + today + `"}`),
		json.RawMessage(`{"id":"pay_created","payment_type":"charge","status":"created","amount":10000,"currency":"USD","created_at":"` + today + `"}`),
		json.RawMessage(`{"id":"pay_failed","payment_type":"charge","status":"failed","amount":50000,"currency":"USD","created_at":"` + today + `"}`),
		json.RawMessage(`{"id":"pay_reversed","payment_type":"charge","status":"reversed","amount":20000,"currency":"USD","created_at":"` + today + `"}`),
		json.RawMessage(`{"id":"pay_pending_payout","payment_type":"payout","status":"pending","amount":25000,"currency":"USD","created_at":"` + today + `"}`),
		json.RawMessage(`{"id":"pay_cancelled_payout","payment_type":"payout","status":"cancelled","amount":30000,"currency":"USD","created_at":"` + today + `"}`),
	}
	dbPath := filepath.Join(t.TempDir(), "cashflow.db")
	seedCashflowStore(t, dbPath, payments)

	// The human table path is selected when stdout is a terminal and neither
	// --json nor --compact is set. Force a terminal-like render the same way
	// TestCashflowOutputHonorsCompactOnTerminal does.
	terminal := true
	previousTerminal, previousHuman := isTerminalOverride, humanFriendly
	previousColor, previousResource := noColor, currentResource
	isTerminalOverride, humanFriendly = &terminal, false
	t.Cleanup(func() {
		isTerminalOverride, humanFriendly = previousTerminal, previousHuman
		noColor, currentResource = previousColor, previousResource
	})

	stdout, stderr, err := runCashflowCmd(t, dbPath, "--days", "1")
	if err != nil {
		t.Fatalf("cashflow (human) failed: %v\nstderr: %s", err, stderr)
	}

	// Counted in: 40000 + 10000 = 50000 ($500.00). Out: 25000 ($250.00). Net: 25000 ($250.00).
	for _, want := range []string{"Total in $500.00", "total out $250.00", "net $250.00"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("human footer should contain %q\ngot:\n%s", want, stdout)
		}
	}
	// The inflated figures the bug produced must NOT appear.
	for _, banned := range []string{"Total in $1,200.00", "Total in $1,300.00", "total out $550.00", "net $650.00", "net $750.00"} {
		if strings.Contains(stdout, banned) {
			t.Errorf("human footer must not include inflated total %q\ngot:\n%s", banned, stdout)
		}
	}
}

// TestCashflowWeeklyExcludesTerminalStatuses verifies the --weekly roll-up
// inherits the status filtering from the day buckets (rollWeekly operates on
// already-filtered buckets), so terminal payments do not reappear when days
// are rolled up into 7-day groups.
func TestCashflowWeeklyExcludesTerminalStatuses(t *testing.T) {
	today := todayStr(t)
	payments := []json.RawMessage{
		json.RawMessage(`{"id":"pay_paid","payment_type":"charge","status":"paid","amount":40000,"currency":"USD","created_at":"` + today + `"}`),
		json.RawMessage(`{"id":"pay_failed","payment_type":"charge","status":"failed","amount":50000,"currency":"USD","created_at":"` + today + `"}`),
		json.RawMessage(`{"id":"pay_reversed","payment_type":"charge","status":"reversed","amount":20000,"currency":"USD","created_at":"` + today + `"}`),
		json.RawMessage(`{"id":"pay_cancelled_payout","payment_type":"payout","status":"cancelled","amount":30000,"currency":"USD","created_at":"` + today + `"}`),
	}
	dbPath := filepath.Join(t.TempDir(), "cashflow.db")
	seedCashflowStore(t, dbPath, payments)

	stdout, stderr, err := runCashflowCmd(t, dbPath, "--days", "7", "--weekly", "--json")
	if err != nil {
		t.Fatalf("cashflow --weekly --json failed: %v\nstderr: %s", err, stderr)
	}

	var result cashflowResult
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("expected JSON result, got: %s\nerr: %v", stdout, err)
	}
	if result.Granularity != "week" {
		t.Errorf("granularity = %q, want \"week\"\nresult: %s", result.Granularity, stdout)
	}
	// Only the paid charge counts: 40000 in, 0 out, net 40000.
	if result.TotalIn != 40000 {
		t.Errorf("weekly total_in = %d, want 40000 (failed/reversed charges excluded)\nresult: %s",
			result.TotalIn, stdout)
	}
	if result.TotalOut != 0 {
		t.Errorf("weekly total_out = %d, want 0 (cancelled payout excluded)\nresult: %s",
			result.TotalOut, stdout)
	}
	if result.Net != 40000 {
		t.Errorf("weekly net = %d, want 40000\nresult: %s", result.Net, stdout)
	}
}

// TestCashflowReversedPayoutExcludedFromOut guards the money-out direction
// specifically: a reversed payout (funds sent out, then returned) must not
// remain booked as money that left, which would understate net.
func TestCashflowReversedPayoutExcludedFromOut(t *testing.T) {
	today := todayStr(t)
	payments := []json.RawMessage{
		json.RawMessage(`{"id":"pay_paid","payment_type":"charge","status":"paid","amount":40000,"currency":"USD","created_at":"` + today + `"}`),
		json.RawMessage(`{"id":"pay_reversed_payout","payment_type":"payout","status":"reversed","amount":30000,"currency":"USD","created_at":"` + today + `"}`),
	}
	dbPath := filepath.Join(t.TempDir(), "cashflow.db")
	seedCashflowStore(t, dbPath, payments)

	stdout, stderr, err := runCashflowCmd(t, dbPath, "--days", "1", "--json")
	if err != nil {
		t.Fatalf("cashflow --json failed: %v\nstderr: %s", err, stderr)
	}

	var result cashflowResult
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("expected JSON result, got: %s\nerr: %v", stdout, err)
	}
	if result.TotalOut != 0 {
		t.Errorf("total_out = %d, want 0 (reversed payout must not count as money out)\nresult: %s",
			result.TotalOut, stdout)
	}
	if result.TotalIn != 40000 {
		t.Errorf("total_in = %d, want 40000\nresult: %s", result.TotalIn, stdout)
	}
	if result.Net != 40000 {
		t.Errorf("net = %d, want 40000 (no offsetting out-flow)\nresult: %s", result.Net, stdout)
	}
}
