// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

package cli

import (
	"bytes"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/straddle-build/straddle-cli/internal/store"
)

// depTestServer builds an httptest server for the dependent-resource error
// classification scenarios. The flat accounts list endpoint always returns
// accountsJSON (a JSON array) so the parent table can be seeded; each
// per-parent capability_requests call is routed through depResp, which
// returns the HTTP status and body to write for that parent ID. HTTP 422
// is used for hard errors (rather than 5xx) so the client does not retry
// with exponential backoff, keeping the tests fast.
func depTestServer(t *testing.T, accountsJSON string, depResp func(parentID string) (int, string)) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/v1/payments":
			_, _ = io.WriteString(w, `[]`)
		case r.URL.Path == "/v1/accounts":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(accountsJSON))
		case strings.HasPrefix(r.URL.Path, "/v1/accounts/") && strings.HasSuffix(r.URL.Path, "/capability_requests"):
			parentID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/accounts/"), "/capability_requests")
			status, body := depResp(parentID)
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}

// seedAccountsSync runs `straddle sync --resources accounts` against the
// server to populate the parent table. The dependent runner cannot make
// per-parent capability_requests calls until at least one parent row
// exists, so the dependent scenarios are driven as two runs against the
// same DB: first seed accounts, then sync the dependent alone.
func seedAccountsSync(t *testing.T, dbPath, serverURL string) {
	t.Helper()
	res := runSyncCommand(t, dbPath, serverURL, "--resources", "accounts")
	if res.err != nil {
		t.Fatalf("seed accounts sync failed: %v\nstdout: %s\nstderr: %s", res.err, res.stdout, res.stderr)
	}
}

// TestSyncDependentAllParentsHardErrorFails is the regression test for the
// "dependent resources report success when all parent fetches hard-fail" bug.
// Before the fix, a sync where the only selected resource is a dependent and
// every parent call returns a hard error (HTTP 422) exited 0 with sync_summary
// reporting success:1, errored:0 — indistinguishable from a clean sync. After
// the fix, the dependent surfaces as Err so the run-level exit-code policy's
// "all-resource failure exits non-zero" contract holds.
func TestSyncDependentAllParentsHardErrorFails(t *testing.T) {
	server := depTestServer(t, `[{"id":"acc1"}]`, func(parentID string) (int, string) {
		return http.StatusUnprocessableEntity, `{"error":"invalid","reason":"server rejected filter"}`
	})
	defer server.Close()

	dbPath := filepath.Join(t.TempDir(), "data.db")
	seedAccountsSync(t, dbPath, server.URL)

	res := runSyncCommand(t, dbPath, server.URL, "--resources", "capability_requests")
	if state := readCheckpoint(t, dbPath, server.URL, "capability_requests"); state.Status != "error" || state.Reason != "dependent_parent_errors" || state.LastSyncedAt.Valid {
		t.Errorf("hard failure = %+v", state)
	}

	if res.exitCode == 0 {
		t.Errorf("exitCode = 0, want non-zero: every selected resource's parent call failed (all-resource failure must exit non-zero)\nstdout: %s\nstderr: %s", res.stdout, res.stderr)
	}
	summary := parseSyncSummary(t, res.stdout)
	if summary.Errored != 1 {
		t.Errorf("sync_summary errored = %d, want 1 (dependent hard failure must be classified as a resource error)\nstdout: %s", summary.Errored, res.stdout)
	}
	if summary.Success != 0 {
		t.Errorf("sync_summary success = %d, want 0 (dependent must not be counted as success when every parent hard-errored)\nstdout: %s", summary.Success, res.stdout)
	}
	if summary.Warned != 0 {
		t.Errorf("sync_summary warned = %d, want 0 (hard errors are Err, not Warn)\nstdout: %s", summary.Warned, res.stdout)
	}
	if summary.Resources != 1 {
		t.Errorf("sync_summary resources = %d, want 1\nstdout: %s", summary.Resources, res.stdout)
	}
	if !bytes.Contains(res.stdout, []byte(`"event":"sync_error"`)) {
		t.Errorf("stdout should contain a sync_error event for the failed parent\nstdout: %s", res.stdout)
	}
	if !bytes.Contains(res.stdout, []byte(`"resource":"capability_requests"`)) {
		t.Errorf("stdout should reference capability_requests\nstdout: %s", res.stdout)
	}
}

// TestSyncDependentAllParentsAccessDeniedStaysWarn guards the existing
// all-denied Warn branch against the fix. The fix restructured the shared
// per-parent error-handling block; this test ensures access denials (HTTP
// 403) still surface as Warn (not Err) and still exit non-zero via the
// all-warned exit-code policy. A hard error and an access denial must
// remain distinct classifications.
func TestSyncDependentAllParentsAccessDeniedStaysWarn(t *testing.T) {
	server := depTestServer(t, `[{"id":"acc1"}]`, func(parentID string) (int, string) {
		return http.StatusForbidden, `{"error":"forbidden","reason":"insufficient scope"}`
	})
	defer server.Close()

	dbPath := filepath.Join(t.TempDir(), "data.db")
	seedAccountsSync(t, dbPath, server.URL)

	res := runSyncCommand(t, dbPath, server.URL, "--resources", "capability_requests")
	if state := readCheckpoint(t, dbPath, server.URL, "capability_requests"); state.Status != "denied" || state.Reason != "dependent_parent_denials" || state.LastSyncedAt.Valid {
		t.Errorf("denial = %+v", state)
	}

	if res.exitCode == 0 {
		t.Errorf("exitCode = 0, want non-zero: all-warned dependent must exit non-zero\nstdout: %s\nstderr: %s", res.stdout, res.stderr)
	}
	summary := parseSyncSummary(t, res.stdout)
	if summary.Warned != 1 {
		t.Errorf("sync_summary warned = %d, want 1 (all-denied dependent must surface as Warn)\nstdout: %s", summary.Warned, res.stdout)
	}
	if summary.Errored != 0 {
		t.Errorf("sync_summary errored = %d, want 0 (access denials are Warn, not Err)\nstdout: %s", summary.Errored, res.stdout)
	}
	if summary.Success != 0 {
		t.Errorf("sync_summary success = %d, want 0 (all-denied dependent must not be counted as success)\nstdout: %s", summary.Success, res.stdout)
	}
	if !bytes.Contains(res.stdout, []byte(`"event":"sync_warning"`)) {
		t.Errorf("stdout should contain a sync_warning event for the access denial\nstdout: %s", res.stdout)
	}
}

// TestSyncDependentMixedDeniedAndHardErrorFails covers total failure split
// across both classifications: one parent access-denied, the other
// hard-errored, zero rows. Neither all-denied nor all-hard-errored holds on
// its own, yet nothing synced, so the dependent must surface as Err (a hard
// error outranks a denial) and the run must exit non-zero.
func TestSyncDependentMixedDeniedAndHardErrorFails(t *testing.T) {
	accountsJSON := `[{"id":"acc1"},{"id":"acc2"}]`
	server := depTestServer(t, accountsJSON, func(parentID string) (int, string) {
		switch parentID {
		case "acc1":
			return http.StatusForbidden, `{"error":"forbidden","reason":"insufficient scope"}`
		default:
			return http.StatusUnprocessableEntity, `{"error":"invalid","reason":"server rejected filter"}`
		}
	})
	defer server.Close()

	dbPath := filepath.Join(t.TempDir(), "data.db")
	seedAccountsSync(t, dbPath, server.URL)

	res := runSyncCommand(t, dbPath, server.URL, "--resources", "capability_requests")

	if res.exitCode == 0 {
		t.Errorf("exitCode = 0, want non-zero: every parent failed (one denied, one hard error) and nothing synced\nstdout: %s\nstderr: %s", res.stdout, res.stderr)
	}
	summary := parseSyncSummary(t, res.stdout)
	if summary.Errored != 1 {
		t.Errorf("sync_summary errored = %d, want 1 (a hard error among all-failed parents must surface as Err)\nstdout: %s", summary.Errored, res.stdout)
	}
	if summary.Success != 0 {
		t.Errorf("sync_summary success = %d, want 0 (all-failed dependent must not be counted as success)\nstdout: %s", summary.Success, res.stdout)
	}
	if summary.Warned != 0 {
		t.Errorf("sync_summary warned = %d, want 0 (a hard error outranks the denial)\nstdout: %s", summary.Warned, res.stdout)
	}
	if !bytes.Contains(res.stdout, []byte(`"event":"sync_warning"`)) {
		t.Errorf("stdout should contain a per-parent sync_warning for the denied parent\nstdout: %s", res.stdout)
	}
	if !bytes.Contains(res.stdout, []byte(`"event":"sync_error"`)) {
		t.Errorf("stdout should contain a per-parent sync_error for the hard-errored parent\nstdout: %s", res.stdout)
	}
}

// TestSyncDependentPartialHardErrorStaysSuccess pins the per-parent
// resilience boundary: when only SOME parents hard-error (and at least one
// parent call succeeds, even with zero rows), the dependent still returns
// Err: nil and is counted as success. The guard only fires when every parent
// failed; this test guards against a future change that makes the
// all-failed guard fire too broadly and breaks the intentional per-parent
// resilience (which the all-denied pattern also relies on).
func TestSyncDependentPartialHardErrorStaysSuccess(t *testing.T) {
	accountsJSON := `[{"id":"acc1"},{"id":"acc2"}]`
	server := depTestServer(t, accountsJSON, func(parentID string) (int, string) {
		switch parentID {
		case "acc1":
			return http.StatusOK, `[]`
		default:
			return http.StatusUnprocessableEntity, `{"error":"invalid","reason":"server rejected filter"}`
		}
	})
	defer server.Close()

	dbPath := filepath.Join(t.TempDir(), "data.db")
	seedAccountsSync(t, dbPath, server.URL)

	res := runSyncCommand(t, dbPath, server.URL, "--resources", "capability_requests")
	if state := readCheckpoint(t, dbPath, server.URL, "capability_requests"); state.Status != "incomplete" || state.Reason != "dependent_parent_errors" || !state.LastSyncedAt.Valid {
		t.Errorf("partial failure = %+v", state)
	}

	if res.exitCode != 0 {
		t.Errorf("exitCode = %d, want 0: a partial hard error (one parent succeeded) must not fail the dependent\nstdout: %s\nstderr: %s", res.exitCode, res.stdout, res.stderr)
	}
	summary := parseSyncSummary(t, res.stdout)
	if summary.Success != 1 {
		t.Errorf("sync_summary success = %d, want 1 (partial hard error must still count the dependent as success)\nstdout: %s", summary.Success, res.stdout)
	}
	if summary.Errored != 0 {
		t.Errorf("sync_summary errored = %d, want 0 (partial hard error must not surface as Err)\nstdout: %s", summary.Errored, res.stdout)
	}
	if summary.Warned != 0 {
		t.Errorf("sync_summary warned = %d, want 0 (partial hard error must not surface as Warn)\nstdout: %s", summary.Warned, res.stdout)
	}
	if !bytes.Contains(res.stdout, []byte(`"event":"sync_error"`)) {
		t.Errorf("stdout should still contain a per-parent sync_error for the failed parent\nstdout: %s", res.stdout)
	}
}

func TestSyncDependentParentQueryError(t *testing.T) {
	cases := []struct {
		name       string
		dep        dependentResourceDef
		closeDB    bool
		wantErr    bool
		wantErrSub string
	}{
		{
			name: "list_ids_closed_db_returns_error",
			dep: dependentResourceDef{
				Name:          "capability_requests",
				ParentTable:   "accounts",
				ParentIDParam: "account_id",
				PathTemplate:  "/v1/accounts/{account_id}/capability_requests",
			},
			closeDB:    true,
			wantErr:    true,
			wantErrSub: "querying parent table accounts",
		},
		{
			name: "list_field_closed_db_returns_error",
			dep: dependentResourceDef{
				Name:          "capability_requests",
				ParentTable:   "accounts",
				ParentIDParam: "account_id",
				PathTemplate:  "/v1/accounts/{account_id}/capability_requests",
				KeyField:      "external_id",
			},
			closeDB:    true,
			wantErr:    true,
			wantErrSub: "querying parent table accounts",
		},
		{
			name: "list_field_invalid_field_returns_error",
			dep: dependentResourceDef{
				Name:          "capability_requests",
				ParentTable:   "accounts",
				ParentIDParam: "account_id",
				PathTemplate:  "/v1/accounts/{account_id}/capability_requests",
				KeyField:      "bad-field!",
			},
			closeDB:    false,
			wantErr:    true,
			wantErrSub: "querying parent table accounts",
		},
		{
			name: "empty_parent_table_skips_cleanly",
			dep: dependentResourceDef{
				Name:          "capability_requests",
				ParentTable:   "accounts",
				ParentIDParam: "account_id",
				PathTemplate:  "/v1/accounts/{account_id}/capability_requests",
			},
			closeDB: false,
			wantErr: false,
		},
		{
			name: "empty_parent_table_list_field_skips_cleanly",
			dep: dependentResourceDef{
				Name:          "capability_requests",
				ParentTable:   "accounts",
				ParentIDParam: "account_id",
				PathTemplate:  "/v1/accounts/{account_id}/capability_requests",
				KeyField:      "external_id",
			},
			closeDB: false,
			wantErr: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dbPath := filepath.Join(t.TempDir(), "data.db")
			db, err := store.Open(dbPath, testStoreScope(t))
			if err != nil {
				t.Fatalf("open store: %v", err)
			}
			if tc.closeDB {
				if err := db.Close(); err != nil {
					t.Fatalf("close store: %v", err)
				}
			} else {
				t.Cleanup(func() { _ = db.Close() })
			}

			res := syncDependentResource(stubConcurrentSyncGetter{}, db, tc.dep, "", false, 1, false, nil, io.Discard)

			if res.Resource != tc.dep.Name {
				t.Errorf("Resource = %q, want %q", res.Resource, tc.dep.Name)
			}
			if res.Warn != nil {
				t.Errorf("Warn = %v, want nil", res.Warn)
			}
			if res.Count != 0 {
				t.Errorf("Count = %d, want 0", res.Count)
			}
			if tc.wantErr {
				if res.Err == nil {
					t.Fatalf("Err = nil, want error containing %q", tc.wantErrSub)
				}
				if !strings.Contains(res.Err.Error(), tc.wantErrSub) {
					t.Errorf("Err = %q, want substring %q", res.Err.Error(), tc.wantErrSub)
				}
				if tc.closeDB && !errors.Is(res.Err, sql.ErrConnDone) && !strings.Contains(res.Err.Error(), "database is closed") {
					t.Errorf("Err = %q, want underlying closed-DB error", res.Err.Error())
				}
			} else if res.Err != nil {
				t.Errorf("Err = %v, want nil for empty parent table", res.Err)
			}
		})
	}
}

func corruptAccountsParentSchema(t *testing.T, dbPath string) {
	t.Helper()
	db, err := store.Open(dbPath, testStoreScope(t))
	if err != nil {
		t.Fatalf("seed store: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close seeded store: %v", err)
	}

	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open raw sqlite: %v", err)
	}
	defer raw.Close()

	stmts := []string{
		`DROP TABLE accounts`,
		`CREATE TABLE accounts (scope_environment TEXT, scope_account TEXT, data JSON)`,
		`DROP TABLE resources`,
		`CREATE TABLE resources (scope_environment TEXT, scope_account TEXT, resource_type TEXT, data JSON, synced_at DATETIME, updated_at DATETIME)`,
	}
	for _, stmt := range stmts {
		if _, err := raw.Exec(stmt); err != nil {
			t.Fatalf("corrupt schema (%s): %v", stmt, err)
		}
	}
}

func TestSyncDependentParentQueryFailureCLI(t *testing.T) {
	cases := []struct {
		name           string
		corrupt        bool
		args           []string
		humanFriendly  bool
		wantNonZero    bool
		wantSuccess    int
		wantErrored    int
		wantWarned     int
		wantResources  int
		wantStdoutSub  string
		wantNoStdSub   string
		wantStderrSubs []string
	}{
		{
			name:          "corrupted_schema_dependent_alone_exits_nonzero",
			corrupt:       true,
			args:          []string{"--resources", "capability_requests"},
			wantNonZero:   true,
			wantSuccess:   0,
			wantErrored:   1,
			wantWarned:    0,
			wantResources: 1,
		},
		{
			name:          "corrupted_schema_with_flat_success_warns_default_policy",
			corrupt:       true,
			args:          []string{"--resources", "customers,capability_requests"},
			wantNonZero:   false,
			wantSuccess:   1,
			wantErrored:   1,
			wantWarned:    0,
			wantResources: 2,
			wantStdoutSub: `"reason":"exit_policy_default_changed"`,
		},
		{
			name:          "corrupted_schema_with_flat_success_strict_exits_nonzero",
			corrupt:       true,
			args:          []string{"--resources", "customers,capability_requests", "--strict"},
			wantNonZero:   true,
			wantSuccess:   1,
			wantErrored:   1,
			wantWarned:    0,
			wantResources: 2,
			wantNoStdSub:  `"reason":"exit_policy_default_changed"`,
		},
		{
			name:           "corrupted_schema_human_friendly_writes_error_to_stderr",
			corrupt:        true,
			args:           []string{"--resources", "capability_requests", "--human-friendly"},
			humanFriendly:  true,
			wantNonZero:    true,
			wantStderrSubs: []string{"capability_requests: error: querying parent table accounts:", "no such column: id"},
		},
		{
			name:          "empty_parent_table_dependent_alone_skips_cleanly",
			corrupt:       false,
			args:          []string{"--resources", "capability_requests"},
			wantNonZero:   false,
			wantSuccess:   1,
			wantErrored:   0,
			wantWarned:    0,
			wantResources: 1,
		},
		{
			name:           "empty_parent_table_human_friendly_skips_to_stderr",
			corrupt:        false,
			args:           []string{"--resources", "capability_requests", "--human-friendly"},
			humanFriendly:  true,
			wantNonZero:    false,
			wantStderrSubs: []string{"capability_requests: skipping (parent table accounts is empty, sync it first)"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var depCalls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/v1/customers" {
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(`[]`))
					return
				}
				depCalls.Add(1)
				w.WriteHeader(http.StatusInternalServerError)
			}))
			defer server.Close()

			dbPath := filepath.Join(t.TempDir(), "data.db")
			if tc.corrupt {
				corruptAccountsParentSchema(t, dbPath)
			}

			res := runSyncCommand(t, dbPath, server.URL, tc.args...)

			if got := depCalls.Load(); got != 0 {
				t.Errorf("unexpected dependent HTTP calls = %d, want 0", got)
			}
			if tc.wantNonZero && res.exitCode == 0 {
				t.Errorf("exitCode = 0, want non-zero\nstdout: %s\nstderr: %s", res.stdout, res.stderr)
			}
			if !tc.wantNonZero && res.exitCode != 0 {
				t.Errorf("exitCode = %d, want 0\nstdout: %s\nstderr: %s", res.exitCode, res.stdout, res.stderr)
			}

			if tc.humanFriendly {
				if len(bytes.TrimSpace(res.stdout)) != 0 {
					t.Errorf("human-friendly stdout = %q, want empty", string(res.stdout))
				}
				for _, sub := range tc.wantStderrSubs {
					if !bytes.Contains(res.stderr, []byte(sub)) {
						t.Errorf("stderr missing %q\nstderr: %s", sub, res.stderr)
					}
				}
				return
			}

			errorEvents := 0
			for _, event := range decodeSyncNDJSONLines(t, res.stdout) {
				if event["event"] != "sync_error" {
					continue
				}
				errorEvents++
				message, _ := event["error"].(string)
				if event["resource"] != "capability_requests" || !strings.Contains(message, "querying parent table accounts:") || !strings.Contains(message, "no such column: id") {
					t.Errorf("sync_error does not identify the failed lookup: %v", event)
				}
				if _, ok := event["parent"]; ok {
					t.Errorf("sync_error has a parent ID before lookup succeeded: %v", event)
				}
			}
			if errorEvents != tc.wantErrored {
				t.Errorf("got %d sync_error events, want %d\nstdout: %s", errorEvents, tc.wantErrored, res.stdout)
			}
			summary := parseSyncSummary(t, res.stdout)
			if summary.Success != tc.wantSuccess || summary.Errored != tc.wantErrored || summary.Warned != tc.wantWarned || summary.Resources != tc.wantResources {
				t.Errorf("sync_summary = {success:%d errored:%d warned:%d resources:%d}, want {success:%d errored:%d warned:%d resources:%d}\nstdout: %s",
					summary.Success, summary.Errored, summary.Warned, summary.Resources,
					tc.wantSuccess, tc.wantErrored, tc.wantWarned, tc.wantResources, res.stdout)
			}
			if tc.wantStdoutSub != "" && !bytes.Contains(res.stdout, []byte(tc.wantStdoutSub)) {
				t.Errorf("stdout missing %q\nstdout: %s", tc.wantStdoutSub, res.stdout)
			}
			if tc.wantNoStdSub != "" && bytes.Contains(res.stdout, []byte(tc.wantNoStdSub)) {
				t.Errorf("stdout unexpectedly contains %q\nstdout: %s", tc.wantNoStdSub, res.stdout)
			}
		})
	}
}
