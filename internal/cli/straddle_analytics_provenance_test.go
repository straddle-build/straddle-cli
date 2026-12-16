// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

package cli

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func analyticsOutput(t *testing.T, path string, args ...string) string {
	t.Helper()
	stdout, _ := analyticsStreams(t, append(args, "--db", path)...)
	return stdout
}

func analyticsStreams(t *testing.T, args ...string) (stdout, stderr string) {
	t.Helper()
	terminal := true
	oldTerminal, oldHuman, oldColor, oldResource := isTerminalOverride, humanFriendly, noColor, currentResource
	defer func() {
		isTerminalOverride, humanFriendly, noColor, currentResource = oldTerminal, oldHuman, oldColor, oldResource
	}()
	isTerminalOverride = &terminal
	stdout, stderr, err := runRootForAPITest(t, args, "")
	if err != nil {
		t.Fatalf("%v: %v %s", args, err, stderr)
	}
	return stdout, stderr
}

func TestAnalyticsProjectionKeepsRowsAndProvenance(t *testing.T) {
	created := time.Now().UTC().Format(time.RFC3339)
	server, _ := newListAPI(t, map[string]string{"/v1/payments": `{"data":[{"id":"one","payment_type":"charge","amount":43,"status":"scheduled","created_at":"` + created + `"}],"next_cursor":"2"}`})
	isolateStoreScopeEnv(t, server.URL)
	path := filepath.Join(t.TempDir(), "data.db")
	analyticsOutput(t, path, "sync", "--resources", "payments", "--max-pages", "1")
	encoded := func(v any) string {
		t.Helper()
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	incomplete := func(result map[string]any) bool {
		p, ok := result["provenance"].(map[string]any)
		return ok && p["complete"] == false && p["source"] == "local"
	}

	rows := decodeAPIEnvelope(t, analyticsOutput(t, path, "pipeline", "--cancelable", "--json", "--select", "id,type,status,amount"))
	if got := encoded(rows["payments"]); got != `[{"amount":43,"id":"one","status":"scheduled","type":"charge"}]` || !incomplete(rows) {
		t.Errorf("selected cancelable rows: %v", rows)
	}

	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--csv"}, "amount,cancelable,id,status,type\n43,true,one,scheduled,charge\n"},
		{[]string{"--csv", "--select", "id,amount"}, "amount,id\n43,one\n"},
	} {
		stdout, stderr := analyticsStreams(t, append([]string{"pipeline", "--cancelable", "--db", path}, tc.args...)...)
		if stdout != tc.want || !strings.Contains(stderr, "Incomplete sync") {
			t.Errorf("%v: stdout %q, stderr %q", tc.args, stdout, stderr)
		}
	}

	totals := decodeAPIEnvelope(t, analyticsOutput(t, path, "cashflow", "--json", "--select", "total_in,total_out"))
	if len(totals) != 3 || totals["total_in"] != float64(43) || totals["total_out"] != float64(0) || !incomplete(totals) {
		t.Errorf("selected totals: %v", totals)
	}
	narrowed := decodeAPIEnvelope(t, analyticsOutput(t, path, "cashflow", "--json", "--select", "total_in,provenance.complete"))
	if got := encoded(narrowed); got != `{"provenance":{"complete":false},"total_in":43}` {
		t.Errorf("explicit provenance selection: %s", got)
	}
	if _, _, err := runRootForAPITest(t, []string{"cashflow", "--json", "--select", "no_such_field", "--db", path}, ""); err == nil {
		t.Fatal("unmatched --select succeeded")
	}
}

func TestReturnsRepeatOffendersStableOrder(t *testing.T) {
	server, _ := newListAPI(t, map[string]string{"/v1/payments": `[
		{"id":"1","status":"failed","amount":10,"paykey":"pk_b"},
		{"id":"2","status":"failed","amount":10,"paykey":"pk_b"},
		{"id":"3","status":"failed","amount":10,"customer_details":{"id":"cus_b"}},
		{"id":"4","status":"failed","amount":10,"customer_details":{"id":"cus_b"}},
		{"id":"5","status":"failed","amount":10,"paykey":"pk_a"},
		{"id":"6","status":"failed","amount":10,"paykey":"pk_a"},
		{"id":"7","status":"failed","amount":10,"customer_details":{"id":"cus_a"}},
		{"id":"8","status":"failed","amount":10,"customer_details":{"id":"cus_a"}},
		{"id":"9","status":"failed","amount":20,"paykey":"pk_c"},
		{"id":"10","status":"failed","amount":20,"paykey":"pk_c"},
		{"id":"11","status":"failed","amount":5,"paykey":"pk_top"},
		{"id":"12","status":"failed","amount":5,"paykey":"pk_top"},
		{"id":"13","status":"failed","amount":5,"paykey":"pk_top"}
	]`})
	isolateStoreScopeEnv(t, server.URL)
	path := filepath.Join(t.TempDir(), "data.db")
	analyticsOutput(t, path, "sync", "--resources", "payments")
	want := []returnOffender{
		{Paykey: "pk_top", Returns: 3, Total: 15},
		{Paykey: "pk_c", Returns: 2, Total: 40},
		{CustomerID: "cus_a", Returns: 2, Total: 20},
		{CustomerID: "cus_b", Returns: 2, Total: 20},
		{Paykey: "pk_a", Returns: 2, Total: 20},
		{Paykey: "pk_b", Returns: 2, Total: 20},
	}
	var first string
	for i := range 20 {
		raw := analyticsOutput(t, path, "returns", "--repeat-offenders", "--days", "0", "--json")
		if i == 0 {
			var result returnsResult
			if err := json.Unmarshal([]byte(raw), &result); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(result.Offenders, want) {
				t.Fatalf("offenders = %+v, want %+v", result.Offenders, want)
			}
			first = raw
		} else if raw != first {
			t.Fatalf("returns JSON changed on run %d:\n%s\nfirst run:\n%s", i+1, raw, first)
		}
	}
}

func TestIncompleteSyncHintTargetsReportedScope(t *testing.T) {
	const hint = "To refresh all pages, run: straddle sync --full --max-pages 0"
	t.Run("default scope", func(t *testing.T) {
		isolateStoreScopeEnv(t, "https://sandbox.example")
		if out, _ := analyticsStreams(t, "returns"); !strings.Contains(out, hint+"\n") {
			t.Fatalf("hint: %s", out)
		}
	})
	t.Run("explicit scope", func(t *testing.T) {
		isolateStoreScopeEnv(t, "https://sandbox.example")
		useAccount(t, "saas", "sticky")
		if err := saveProfileStore(&profileStore{Profiles: map[string]Profile{"report": {Name: "report", Values: map[string]string{"account": "acct_a"}}}}); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(t.TempDir(), "data.db")
		if out := analyticsOutput(t, path, "returns", "--profile", "report"); !strings.Contains(out, hint+" --profile report --account acct_a --db "+path+"\n") {
			t.Fatalf("hint: %s", out)
		}
		spaced := filepath.Join(t.TempDir(), "month end", "data.db")
		if err := os.MkdirAll(filepath.Dir(spaced), 0o755); err != nil {
			t.Fatal(err)
		}
		if out := analyticsOutput(t, spaced, "cashflow", "--account", "acct_b"); !strings.Contains(out, hint+" --account acct_b --db '"+spaced+"'\n") {
			t.Fatalf("hint: %s", out)
		}
	})
}

func TestShellWordQuotesOnlyWhenNeeded(t *testing.T) {
	for _, tc := range []struct {
		in      string
		windows bool
		want    string
	}{
		{"/tmp/reports/data.db", false, "/tmp/reports/data.db"},
		{"/tmp/month end/data.db", false, "'/tmp/month end/data.db'"},
		{"it's $HOME", false, `'it'\''s $HOME'`},
		{"", false, "''"},
		{`C:\Users\me\data.db`, false, `'C:\Users\me\data.db'`},
		{`C:\Users\me\data.db`, true, `C:\Users\me\data.db`},
		{`C:\Users\me\month end\data.db`, true, `"C:\Users\me\month end\data.db"`},
	} {
		if got := shellWord(tc.in, tc.windows); got != tc.want {
			t.Errorf("shellWord(%q, windows=%t) = %s, want %s", tc.in, tc.windows, got, tc.want)
		}
	}
}

func TestAnalyticsViews(t *testing.T) {
	isolateStoreScopeEnv(t, "https://sandbox.example")
	path := filepath.Join(t.TempDir(), "data.db")
	for _, tc := range []struct{ command, resources, core string }{
		{"reconcile", "payments funding_events", "funding_events"},
		{"reconcile --outstanding", "payments funding_events", "payment_total"},
		{"reconcile --funding-event fe_one", "payments funding_events", "funding_event_id"},
		{"cashflow", "payments", "buckets"}, {"cashflow --weekly", "payments", "total_in"},
		{"returns", "payments", "total"}, {"returns --repeat-offenders", "payments", "count"},
		{"pipeline", "payments", "by_status"}, {"pipeline --cancelable", "payments", "payments"},
		{"expiring", "paykeys", "paykeys"}, {"review-queue", "customers paykeys", "items"},
		{"review-queue --type paykeys", "paykeys", "items"}, {"review-queue --type customers", "customers", "items"},
	} {
		t.Run(tc.command, func(t *testing.T) {
			args := strings.Fields(tc.command)
			dryPath := filepath.Join(t.TempDir(), "dry.db")
			analyticsOutput(t, dryPath, append(args, "--dry-run")...)
			if _, err := os.Stat(dryPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("dry run touched SQLite: %v", err)
			}
			raw := analyticsOutput(t, path, append(args, "--agent")...)
			result := decodeAPIEnvelope(t, raw)
			if _, ok := result[tc.core]; !ok {
				t.Fatalf("missing %s in %s", tc.core, raw)
			}
			p, ok := result["provenance"].(map[string]any)
			if !ok || p["source"] != "local" || p["complete"] != false || p["hidden_legacy_records"] != nil || p["dependent_errors"] != nil || p["incomplete_reasons"] == nil || p["warnings"] == nil {
				t.Fatalf("provenance: %s", raw)
			}
			scope := p["scope"].(map[string]any)
			if len(scope) != 4 || scope["profile"] != nil || scope["acting_account"] != nil || scope["environment"] != "https://sandbox.example" {
				t.Fatalf("scope: %v", scope)
			}
			human := analyticsOutput(t, path, args...)
			for _, part := range []string{"profile=none", "environment=https://sandbox.example", "Incomplete sync", "partial totals", "last_synced_at=none"} {
				if !strings.Contains(human, part) {
					t.Errorf("missing %q in %s", part, human)
				}
			}
			var names []string
			for _, row := range p["resources"].([]any) {
				r := row.(map[string]any)
				name := r["resource"].(string)
				names = append(names, name)
				stamp, present := r["last_synced_at"]
				if !present || stamp != nil || r["status"] != "never_synced" || r["complete"] != false || r["total_count"] != float64(0) || !strings.Contains(human, name+" status=never_synced") {
					t.Errorf("resource: %v, human: %s", r, human)
				}
			}
			if strings.Join(names, " ") != tc.resources {
				t.Fatalf("resources = %v", names)
			}
		})
	}
}

func TestAnalyticsProfileFundingAndLegacy(t *testing.T) {
	server, _ := newListAPI(t, map[string]string{"/v1/payments": `[{"id":"one","amount":43,"status":"scheduled"}]`, "/v1/funding_events": `[{"id":"fe_one"}]`})
	isolateStoreScopeEnv(t, server.URL)
	useAccount(t, "saas", "sticky")
	if err := saveProfileStore(&profileStore{Profiles: map[string]Profile{"report": {Name: "report", Values: map[string]string{"account": "acct_a"}}}}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "data.db")
	analyticsOutput(t, path, "sync", "--profile", "report", "--resources", "payments,funding-events", "--concurrency", "1")
	result := decodeAPIEnvelope(t, analyticsOutput(t, path, "reconcile", "--json", "--profile", "report"))
	p := result["provenance"].(map[string]any)
	scope := p["scope"].(map[string]any)
	if p["complete"] != true || scope["profile"] != "report" || scope["acting_account"] != "acct_a" || scope["integration_type"] != "saas" || scope["environment"] != server.URL {
		t.Fatalf("provenance = %v", p)
	}
	funding := p["resources"].([]any)[1].(map[string]any)
	if funding["resource"] != "funding_events" || funding["complete"] != true || funding["total_count"] != float64(1) {
		t.Fatalf("funding = %v", funding)
	}
	stamp := funding["last_synced_at"].(string)
	if _, err := time.Parse(time.RFC3339, stamp); err != nil || !strings.HasSuffix(stamp, "Z") {
		t.Fatalf("timestamp = %s", stamp)
	}
	cancel := decodeAPIEnvelope(t, analyticsOutput(t, path, "pipeline", "--cancelable", "--profile", "report", "--json"))
	if cancel["cancelable_count"] != float64(1) || cancel["cancelable_total"] != float64(43) || cancel["payments"].([]any)[0].(map[string]any)["id"] != "one" {
		t.Fatalf("cancelable: %v", cancel)
	}
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`INSERT INTO resources (id,resource_type,data) VALUES ('old','customers','{}');
 INSERT INTO sync_state(scope_environment,scope_account,resource_type,last_synced_at) SELECT scope_environment,scope_account,'funding_events',last_synced_at FROM sync_state WHERE resource_type='funding-events'`); err != nil {
		t.Fatal(err)
	}
	human := analyticsOutput(t, path, "reconcile", "--profile", "report")
	for _, part := range []string{"profile=report", "acting_account=acct_a", "integration_type=saas", "1 hidden legacy", "funding_events status=unknown", "last_synced_at=" + stamp} {
		if !strings.Contains(human, part) {
			t.Errorf("missing %s in %s", part, human)
		}
	}
	p = decodeAPIEnvelope(t, analyticsOutput(t, path, "reconcile", "--profile", "report", "--agent"))["provenance"].(map[string]any)
	if p["complete"] != false || p["hidden_legacy_records"] != float64(1) || p["resources"].([]any)[1].(map[string]any)["reason"] != "legacy_sync_state_unknown" {
		t.Fatalf("alias tie: %v", p)
	}
	for _, failed := range []string{"funding-events", "funding_events"} {
		if _, err := raw.Exec(`UPDATE sync_state SET last_synced_at = CURRENT_TIMESTAMP, sync_status = 'complete'
			WHERE resource_type IN ('funding-events','funding_events');
			UPDATE sync_state SET last_synced_at = NULL, sync_status = 'error', status_reason = 'fetch_error'
			WHERE resource_type = ?`, failed); err != nil {
			t.Fatal(err)
		}
		p = decodeAPIEnvelope(t, analyticsOutput(t, path, "reconcile", "--profile", "report", "--agent"))["provenance"].(map[string]any)
		resource := p["resources"].([]any)[1].(map[string]any)
		if p["complete"] != false || resource["status"] != "error" || resource["last_synced_at"] != nil {
			t.Fatalf("lost %s failure: %v", failed, p)
		}
	}
}

func TestAnalyticsDependentScopeAndRecovery(t *testing.T) {
	var mode atomic.Int32
	server := depTestServer(t, `[{"id":"a"},{"id":"b"}]`, func(parent string) (int, string) {
		m := mode.Load()
		if m == 2 || m == 1 && parent == "a" {
			return http.StatusUnprocessableEntity, `{"error":"Bearer ` + `synthetic-test-value"}`
		}
		return http.StatusOK, `[]`
	})
	defer server.Close()
	isolateStoreScopeEnv(t, server.URL)
	useAccount(t, "saas", "acct_a")
	path := filepath.Join(t.TempDir(), "data.db")
	for _, account := range []string{"acct_a", "acct_b"} {
		analyticsOutput(t, path, "sync", "--account", account, "--resources", "accounts,payments", "--concurrency", "1")
	}
	check := func(account, want string) {
		t.Helper()
		out := analyticsOutput(t, path, "returns", "--agent", "--account", account)
		p := decodeAPIEnvelope(t, out)["provenance"].(map[string]any)
		if strings.Contains(out, "synthetic-test-value") || p["complete"] != (want == "") {
			t.Fatalf("%s: %s", account, out)
		}
		if want == "" {
			if p["dependent_errors"] != nil {
				t.Fatalf("unexpected errors: %v", p)
			}
			return
		}
		deps := p["dependent_errors"].([]any)
		dep := deps[0].(map[string]any)
		if len(deps) != 1 || dep["resource"] != "capability_requests" || dep["status"] != want || p["warnings"] == nil || p["incomplete_reasons"] == nil {
			t.Fatalf("dependent failures: %v", p)
		}
	}
	for _, tc := range []struct {
		mode int32
		want string
	}{{1, "incomplete"}, {2, "error"}, {0, ""}} {
		mode.Store(tc.mode)
		_, _, err := runRootForAPITest(t, []string{"sync", "--db", path, "--resources", "capability_requests"}, "")
		if (err != nil) != (tc.want == "error") {
			t.Fatalf("%s: %v", tc.want, err)
		}
		check("acct_a", tc.want)
		check("acct_b", "")
	}
	corruptAccountsParentSchema(t, path)
	if _, _, err := runRootForAPITest(t, []string{"sync", "--db", path, "--resources", "capability_requests"}, ""); err == nil {
		t.Fatal("expected parent query error")
	}
	check("acct_a", "error")
	if out := analyticsOutput(t, path, "returns"); !strings.Contains(out, "parent_query_error") || !strings.Contains(out, "capability_requests") {
		t.Fatal(out)
	}
}
