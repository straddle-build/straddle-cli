// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"sigs.k8s.io/yaml"

	"github.com/straddle-build/straddle-cli/internal/straddleacct"
)

const seedTestAccount = "7c9e6679-7425-40de-944b-e07fc1f90ae7"

var wantSeedFixtures = []struct {
	name, resource, createPath, outcome, status string
}{
	{"customer_verified", "customer", "/v1/customers", "verified", "verified"},
	{"customer_review", "customer", "/v1/customers", "review", "review"},
	{"paykey_active", "paykey", "/v1/bridge/bank_account", "active", "active"},
	{"paykey_rejected", "paykey", "/v1/bridge/bank_account", "rejected", "rejected"},
	{"charge_paid", "charge", "/v1/charges", "paid", "created"},
	{"charge_returned", "charge", "/v1/charges", "failed_insufficient_funds", "created"},
	{"payout_paid", "payout", "/v1/payouts", "paid", "created"},
}

var wantSeedNextSteps = []string{
	"straddle sync", "straddle pipeline", "straddle returns", "straddle reconcile", "straddle review-queue",
}

type seedCall struct {
	method string
	path   string
	query  url.Values
	header http.Header
	body   map[string]any
}

func (c seedCall) operation() string { return c.method + " " + c.path }

// fakeSandbox is an in-memory stand-in for the Sandbox API: it stores what
// seed creates and answers the list lookups seed uses to find it again.
type fakeSandbox struct {
	url     string
	mu      sync.Mutex
	calls   []seedCall
	records map[string][]map[string]any
	created int
}

func startFakeSandbox(t *testing.T) *fakeSandbox {
	t.Helper()
	fake := &fakeSandbox{records: map[string][]map[string]any{}}
	server := httptest.NewServer(http.HandlerFunc(fake.serve))
	t.Cleanup(server.Close)
	fake.url = server.URL
	t.Setenv("STRADDLE_BASE_URL", server.URL)
	return fake
}

func (f *fakeSandbox) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var body map[string]any
	if r.Method == http.MethodPost {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	f.calls = append(f.calls, seedCall{method: r.Method, path: r.URL.Path, query: r.URL.Query(), header: r.Header.Clone(), body: body})
	query := r.URL.Query()
	if r.Method == http.MethodGet {
		for _, pk := range f.records["paykeys"] {
			if r.URL.Path == fmt.Sprintf("/v1/paykeys/%s/reveal", pk["id"]) {
				writeSandboxJSON(w, http.StatusOK, map[string]any{"data": pk})
				return
			}
		}
	}
	if r.Method == http.MethodPost && (r.URL.Path == "/v1/charges" || r.URL.Path == "/v1/payouts") {
		if !slices.ContainsFunc(f.records["paykeys"], func(pk map[string]any) bool {
			return pk["status"] == "active" && pk["paykey"] == body["paykey"]
		}) {
			http.Error(w, "invalid paykey", http.StatusBadRequest)
			return
		}
	}
	switch r.Method + " " + r.URL.Path {
	case "GET /v1/customers":
		f.list(w, "customers", "external_id", query.Get("external_id"))
	case "GET /v1/paykeys":
		f.list(w, "paykeys", "customer_id", query.Get("customer_id"))
	case "GET /v1/payments":
		f.list(w, "payments", "external_id", query.Get("external_id"))
	case "POST /v1/customers":
		f.create(w, "customers", body, map[string]any{"status": sandboxOutcomeOf(body)})
	case "POST /v1/bridge/bank_account":
		f.create(w, "paykeys", body, map[string]any{"status": sandboxOutcomeOf(body), "paykey": fmt.Sprintf("paykey-token-%d", f.created+1)})
	case "POST /v1/charges":
		f.create(w, "payments", body, map[string]any{"status": "created", "payment_type": "charge"})
	case "POST /v1/payouts":
		f.create(w, "payments", body, map[string]any{"status": "created", "payment_type": "payout"})
	default:
		http.NotFound(w, r)
	}
}

func sandboxOutcomeOf(body map[string]any) any {
	config, _ := body["config"].(map[string]any)
	return config["sandbox_outcome"]
}

func (f *fakeSandbox) list(w http.ResponseWriter, collection, field, value string) {
	data := []map[string]any{}
	for _, record := range f.records[collection] {
		if fmt.Sprint(record[field]) == value {
			if collection == "paykeys" {
				record = maps.Clone(record)
				record["paykey"] = "****masked"
			}
			data = append(data, record)
		}
	}
	writeSandboxJSON(w, http.StatusOK, map[string]any{"meta": map[string]any{"total_items": len(data)}, "response_type": "array", "data": data})
}

func (f *fakeSandbox) create(w http.ResponseWriter, collection string, body, fields map[string]any) {
	f.created++
	record := map[string]any{"id": fmt.Sprintf("00000000-0000-4000-8000-%012d", f.created)}
	for k, v := range body {
		record[k] = v
	}
	for k, v := range fields {
		record[k] = v
	}
	f.records[collection] = append(f.records[collection], record)
	writeSandboxJSON(w, http.StatusCreated, map[string]any{"meta": map[string]any{}, "response_type": "object", "data": record})
}

func writeSandboxJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func (f *fakeSandbox) snapshot() []seedCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

func (f *fakeSandbox) posts() []seedCall {
	var posts []seedCall
	for _, call := range f.snapshot() {
		if call.method == http.MethodPost {
			posts = append(posts, call)
		}
	}
	return posts
}

func seedTestEnv(t *testing.T, platform straddleacct.Context) *fakeSandbox {
	t.Helper()
	isolateAccountPlatform(t, platform)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("STRADDLE_ENVIRONMENT", "")
	t.Setenv("STRADDLE_API_KEY", "test_key")
	return startFakeSandbox(t)
}

func runSandboxSeed(t *testing.T, args ...string) (seedReport, error) {
	t.Helper()
	stdout, stderr, err := runRootForAPITest(t, append([]string{"sandbox", "seed"}, args...), "")
	if err != nil {
		return seedReport{}, fmt.Errorf("%w (stderr: %s)", err, stderr)
	}
	var report seedReport
	if decodeErr := json.Unmarshal([]byte(stdout), &report); decodeErr != nil {
		t.Fatalf("sandbox seed output is not a report: %v\n%s", decodeErr, stdout)
	}
	return report, nil
}

func TestSandboxSeedResumesMissingPayments(t *testing.T) {
	fake := seedTestEnv(t, straddleacct.Context{IntegrationType: straddleacct.TypeSaaS, CurrentAccount: seedTestAccount})
	first, err := runSandboxSeed(t, "--json")
	if err != nil {
		t.Fatal(err)
	}
	fake.mu.Lock()
	delete(fake.records, "payments")
	fake.calls = nil
	fake.mu.Unlock()
	for _, mode := range []string{"--json", "--agent"} {
		start := len(fake.snapshot())
		stdout, stderr, err := runRootForAPITest(t, []string{"sandbox", "seed", mode}, "")
		if err != nil || strings.Contains(stdout+stderr, "paykey-token-") {
			t.Fatalf("%s: seed failed or exposed a paykey (error: %v)", mode, err)
		}
		reveals, posts := 0, 0
		for _, call := range fake.snapshot()[start:] {
			if strings.HasSuffix(call.path, "/reveal") {
				reveals++
				if call.header.Get(straddleacct.Header) != seedTestAccount || call.path != "/v1/paykeys/"+first.Fixtures[2].ID+"/reveal" {
					t.Error("revealed the wrong paykey or account")
				}
			}
			if call.method == http.MethodPost {
				posts++
			}
		}
		if (mode == "--json" && (reveals != 1 || posts != 3)) || (mode == "--agent" && (reveals != 0 || posts != 0)) {
			t.Fatalf("%s: got %d reveals and %d creates", mode, reveals, posts)
		}
	}
}

func TestSandboxSeedCreatesEveryFixture(t *testing.T) {
	fake := seedTestEnv(t, straddleacct.Context{})
	report, err := runSandboxSeed(t, "--json")
	if err != nil {
		t.Fatal(err)
	}

	posts := fake.posts()
	if len(posts) != len(wantSeedFixtures) {
		t.Fatalf("sent %d creates, want %d: %v", len(posts), len(wantSeedFixtures), posts)
	}
	if len(report.Fixtures) != len(wantSeedFixtures) {
		t.Fatalf("report has %d fixtures, want %d: %+v", len(report.Fixtures), len(wantSeedFixtures), report.Fixtures)
	}
	contract := loadSeedContract(t)
	idempotencyKeys := map[string]bool{}
	for i, want := range wantSeedFixtures {
		post, got := posts[i], report.Fixtures[i]
		if post.path != want.createPath {
			t.Errorf("create %d went to %s, want %s", i, post.path, want.createPath)
		}
		if outcome := sandboxOutcomeOf(post.body); outcome != want.outcome {
			t.Errorf("%s sandbox_outcome = %v, want %s", want.name, outcome, want.outcome)
		}
		checkSeedContract(t, contract, post.path, post.body)
		key := post.header.Get("Idempotency-Key")
		if key == "" || idempotencyKeys[key] {
			t.Errorf("%s Idempotency-Key = %q, want a key of its own", want.name, key)
		}
		idempotencyKeys[key] = true

		wantID := fmt.Sprintf("00000000-0000-4000-8000-%012d", i+1)
		wantFixture := seededFixture{
			Name: want.name, Resource: want.resource, SandboxOutcome: want.outcome,
			ExternalID: "straddle-seed-default-" + want.name, ID: wantID, Status: want.status, State: "created",
		}
		if got != wantFixture {
			t.Errorf("fixture %d = %+v, want %+v", i, got, wantFixture)
		}
		if post.body["external_id"] != wantFixture.ExternalID {
			t.Errorf("%s external_id = %v, want %s", want.name, post.body["external_id"], wantFixture.ExternalID)
		}
	}

	verifiedID := report.Fixtures[0].ID
	for _, paykey := range posts[2:4] {
		if paykey.body["customer_id"] != verifiedID {
			t.Errorf("paykey customer_id = %v, want customer_verified %s", paykey.body["customer_id"], verifiedID)
		}
	}
	if posts[2].body["account_number"] == posts[3].body["account_number"] {
		t.Errorf("active and rejected paykeys share bank account %v", posts[2].body["account_number"])
	}
	for _, payment := range posts[4:] {
		if payment.body["paykey"] != "paykey-token-3" {
			t.Errorf("%s paykey = %v, want paykey_active's token paykey-token-3", payment.path, payment.body["paykey"])
		}
	}
	if report.SeedKey != "default" || report.Environment != strings.ToLower(fake.url) {
		t.Errorf("report seed_key=%q environment=%q, want default and %s", report.SeedKey, report.Environment, fake.url)
	}
	if !slices.Equal(report.NextSteps, wantSeedNextSteps) {
		t.Errorf("next_steps = %v, want %v", report.NextSteps, wantSeedNextSteps)
	}
}

func TestSandboxSeedRerunReusesFixtures(t *testing.T) {
	fake := seedTestEnv(t, straddleacct.Context{})
	first, err := runSandboxSeed(t, "--json")
	if err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"--json"}, {"--json", "--idempotent"}} {
		again, err := runSandboxSeed(t, args...)
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		if posts := fake.posts(); len(posts) != len(wantSeedFixtures) {
			t.Fatalf("%v: re-run sent %d creates in total, want only the first run's %d", args, len(posts), len(wantSeedFixtures))
		}
		for i, fixture := range again.Fixtures {
			if fixture.State != "reused" || fixture.ID != first.Fixtures[i].ID || fixture.Status != first.Fixtures[i].Status {
				t.Errorf("%v: fixture %+v, want reused %s", args, fixture, first.Fixtures[i].ID)
			}
		}
		if len(again.Fixtures) != len(wantSeedFixtures) {
			t.Errorf("%v: re-run reported %d fixtures, want %d", args, len(again.Fixtures), len(wantSeedFixtures))
		}
	}
}

func TestSandboxSeedKeysSeparateFixtureSets(t *testing.T) {
	fake := seedTestEnv(t, straddleacct.Context{})
	if _, err := runSandboxSeed(t, "--json"); err != nil {
		t.Fatal(err)
	}
	demo, err := runSandboxSeed(t, "--json", "--seed-key", "demo")
	if err != nil {
		t.Fatal(err)
	}
	posts := fake.posts()
	if len(posts) != 2*len(wantSeedFixtures) {
		t.Fatalf("a second seed key sent %d creates in total, want %d", len(posts), 2*len(wantSeedFixtures))
	}
	if demo.SeedKey != "demo" || demo.Fixtures[0].State != "created" {
		t.Fatalf("demo report = %+v", demo)
	}
	emails := map[any]bool{}
	for _, post := range posts {
		if post.path != "/v1/customers" {
			continue
		}
		if emails[post.body["email"]] {
			t.Errorf("customer email %v is shared by two seed keys", post.body["email"])
		}
		emails[post.body["email"]] = true
	}
	if len(emails) != 4 {
		t.Errorf("customer emails = %v, want 4 distinct", emails)
	}
}

func TestSandboxSeedRejectsInvalidSeedKey(t *testing.T) {
	fake := seedTestEnv(t, straddleacct.Context{})
	for _, key := range []string{"", "Demo", "-demo", "demo_key", strings.Repeat("a", 33)} {
		_, err := runSandboxSeed(t, "--seed-key", key)
		if err == nil || ExitCode(err) != 2 || !strings.Contains(err.Error(), "--seed-key") {
			t.Errorf("--seed-key %q: error=%v, want a usage error", key, err)
		}
	}
	if calls := fake.snapshot(); len(calls) != 0 {
		t.Fatalf("invalid seed keys sent %d requests", len(calls))
	}
}

func TestSandboxSeedRefusesNonSandboxDestinations(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  map[string]string
		args []string
	}{
		{name: "production environment", env: map[string]string{"STRADDLE_ENVIRONMENT": "production"}},
		{name: "production base URL despite sandbox environment and --yes", env: map[string]string{"STRADDLE_ENVIRONMENT": "sandbox", "STRADDLE_BASE_URL": "https://production.straddle.com"}, args: []string{"--yes", "--agent"}},
		{name: "unknown remote host", env: map[string]string{"STRADDLE_BASE_URL": "https://api.example.com"}, args: []string{"--yes"}},
		{name: "sandbox suffix spoof", env: map[string]string{"STRADDLE_BASE_URL": "https://sandbox.straddle.com.example.com"}, args: []string{"--yes"}},
		{name: "production dry run", env: map[string]string{"STRADDLE_ENVIRONMENT": "production"}, args: []string{"--dry-run"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateAPIConfig(t)
			t.Setenv("HOME", t.TempDir())
			t.Setenv("STRADDLE_API_KEY", "test_key")
			t.Setenv("STRADDLE_ENVIRONMENT", "")
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			requests := 0
			mockConfirmationTransport(t, func(req *http.Request) (*http.Response, error) {
				requests++
				return confirmationResponse(req), nil
			})
			stdout, _, err := runRootForAPITest(t, append([]string{"sandbox", "seed"}, tc.args...), "")
			if err == nil || ExitCode(err) != 2 || !strings.Contains(err.Error(), "only writes to Sandbox") {
				t.Fatalf("error = %v, want the Sandbox-only refusal with exit 2", err)
			}
			if requests != 0 || stdout != "" {
				t.Fatalf("refused seed sent %d requests and printed %q", requests, stdout)
			}
		})
	}
}

func TestSandboxSeedRefusesRedirectOutOfSandbox(t *testing.T) {
	isolateAPIConfig(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("STRADDLE_API_KEY", "test_key")
	t.Setenv("STRADDLE_ENVIRONMENT", "")
	t.Setenv("STRADDLE_BASE_URL", "https://sandbox.straddle.com")
	productionRequests := 0
	mockConfirmationTransport(t, func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "sandbox.straddle.com" {
			productionRequests++
			return confirmationResponse(req), nil
		}
		resp := confirmationResponse(req)
		if req.Method == http.MethodGet {
			resp.Body = io.NopCloser(strings.NewReader(`{"data":[]}`))
			return resp, nil
		}
		resp.StatusCode = http.StatusTemporaryRedirect
		resp.Header.Set("Location", "https://production.straddle.com"+req.URL.Path)
		return resp, nil
	})
	_, _, err := runRootForAPITest(t, []string{"sandbox", "seed", "--agent", "--yes"}, "")
	if err == nil || ExitCode(err) != 2 || !strings.Contains(err.Error(), "only writes to Sandbox") {
		t.Fatalf("error = %v, want the Sandbox-only refusal with exit 2", err)
	}
	if productionRequests != 0 {
		t.Fatalf("followed a Sandbox redirect: %d requests left Sandbox", productionRequests)
	}
}

func TestSandboxSeedAccountScoping(t *testing.T) {
	allOperations := []string{
		"GET /v1/customers", "POST /v1/customers", "GET /v1/paykeys", "POST /v1/bridge/bank_account",
		"GET /v1/payments", "POST /v1/charges", "POST /v1/payouts",
	}
	for _, tc := range []struct {
		name          string
		platform      straddleacct.Context
		args          []string
		scoped        []string
		wantErr       string
		wantNextSteps []string
	}{
		{name: "direct account sends no header", platform: straddleacct.Context{IntegrationType: straddleacct.TypeAccount}},
		{name: "empty account omits next step suffix", args: []string{"--account", ""}},
		{name: "direct account rejects --account", platform: straddleacct.Context{IntegrationType: straddleacct.TypeAccount}, args: []string{"--account", seedTestAccount}, wantErr: "remove --account"},
		{name: "saas scopes every request", platform: straddleacct.Context{IntegrationType: straddleacct.TypeSaaS, CurrentAccount: seedTestAccount}, scoped: allOperations},
		{
			name: "saas --account flag", platform: straddleacct.Context{IntegrationType: straddleacct.TypeSaaS},
			args: []string{"--account", seedTestAccount}, scoped: allOperations,
			wantNextSteps: []string{
				"straddle sync --account " + seedTestAccount, "straddle pipeline --account " + seedTestAccount,
				"straddle returns --account " + seedTestAccount, "straddle reconcile --account " + seedTestAccount,
				"straddle review-queue --account " + seedTestAccount,
			},
		},
		{name: "saas requires an account", platform: straddleacct.Context{IntegrationType: straddleacct.TypeSaaS}, wantErr: "account id is required"},
		{
			name: "marketplace scopes only payments", platform: straddleacct.Context{IntegrationType: straddleacct.TypeMarketplace, CurrentAccount: seedTestAccount},
			scoped: []string{"GET /v1/payments", "POST /v1/charges", "POST /v1/payouts"},
		},
		{name: "marketplace requires an account", platform: straddleacct.Context{IntegrationType: straddleacct.TypeMarketplace}, wantErr: "account id is required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := seedTestEnv(t, tc.platform)
			report, err := runSandboxSeed(t, append([]string{"--json"}, tc.args...)...)
			calls := fake.snapshot()
			if tc.wantErr != "" {
				if err == nil || ExitCode(err) != 2 || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %v, want usage error containing %q", err, tc.wantErr)
				}
				if len(calls) != 0 {
					t.Fatalf("rejected seed sent %d requests", len(calls))
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			sent := map[string]bool{}
			for _, call := range calls {
				sent[call.operation()] = true
				want := ""
				if slices.Contains(tc.scoped, call.operation()) {
					want = seedTestAccount
				}
				if got := call.header.Get(straddleacct.Header); got != want {
					t.Errorf("%s Straddle-Account-Id = %q, want %q", call.operation(), got, want)
				}
			}
			for _, operation := range allOperations {
				if !sent[operation] {
					t.Errorf("seed never sent %s", operation)
				}
			}
			wantNextSteps := tc.wantNextSteps
			if wantNextSteps == nil {
				wantNextSteps = wantSeedNextSteps
			}
			if !slices.Equal(report.NextSteps, wantNextSteps) {
				t.Errorf("next_steps = %v, want %v", report.NextSteps, wantNextSteps)
			}
		})
	}
}

func TestSandboxSeedAgentAndHumanOutput(t *testing.T) {
	fake := seedTestEnv(t, straddleacct.Context{})
	agent, err := runSandboxSeed(t, "--agent")
	if err != nil {
		t.Fatal(err)
	}
	if len(agent.Fixtures) != len(wantSeedFixtures) || !slices.Equal(agent.NextSteps, wantSeedNextSteps) {
		t.Fatalf("agent report = %+v", agent)
	}
	for i, fixture := range agent.Fixtures {
		if fixture.Name != wantSeedFixtures[i].name || fixture.ID == "" || fixture.State != "created" {
			t.Errorf("agent fixture %d = %+v", i, fixture)
		}
	}

	terminal := true
	previous := isTerminalOverride
	isTerminalOverride = &terminal
	t.Cleanup(func() { isTerminalOverride = previous })
	stdout, stderr, err := runRootForAPITest(t, []string{"sandbox", "seed"}, "")
	if err != nil {
		t.Fatalf("human seed: %v\n%s", err, stderr)
	}
	for _, fixture := range agent.Fixtures {
		if !regexp.MustCompile(`(?m)^` + fixture.Name + `\s+` + regexp.QuoteMeta(fixture.SandboxOutcome) + `\s+reused\s+\S+\s+` + fixture.ID + `$`).MatchString(stdout) {
			t.Errorf("human output has no reused row for %s %s:\n%s", fixture.Name, fixture.ID, stdout)
		}
	}
	for _, step := range wantSeedNextSteps {
		if !strings.Contains(stdout, "\n  "+step+"\n") {
			t.Errorf("human output lacks next step %q:\n%s", step, stdout)
		}
	}
	if posts := fake.posts(); len(posts) != len(wantSeedFixtures) {
		t.Errorf("human re-run created fixtures again: %d creates", len(posts))
	}
}

func TestSandboxSeedDryRunSendsNothing(t *testing.T) {
	fake := seedTestEnv(t, straddleacct.Context{})
	report, err := runSandboxSeed(t, "--dry-run", "--agent")
	if err != nil {
		t.Fatal(err)
	}
	if calls := fake.snapshot(); len(calls) != 0 {
		t.Fatalf("dry run sent %d requests", len(calls))
	}
	if len(report.Fixtures) != len(wantSeedFixtures) {
		t.Fatalf("dry run reported %d fixtures, want %d", len(report.Fixtures), len(wantSeedFixtures))
	}
	for _, fixture := range report.Fixtures {
		if fixture.State != "dry_run" || fixture.ID != "" {
			t.Errorf("dry-run fixture = %+v, want state dry_run and no id", fixture)
		}
	}
}

func TestSandboxReferenceKeepsTopicsAndReadOnlyAnnotation(t *testing.T) {
	isolateAPIConfig(t)
	for _, args := range [][]string{{"sandbox"}, {"sandbox", "all", "--json"}, {"sandbox", "bank", "--json"}, {"sandbox", "outcomes", "--json"}} {
		stdout, stderr, err := runRootForAPITest(t, args, "")
		if err != nil || !json.Valid([]byte(stdout)) {
			t.Errorf("%v: error=%v stderr=%s output=%s", args, err, stderr, stdout)
		}
	}
	if _, _, err := runRootForAPITest(t, []string{"sandbox", "nope"}, ""); err == nil || ExitCode(err) != 2 {
		t.Errorf("unknown topic error = %v, want usage error", err)
	}

	stdout, _, err := runRootForAPITest(t, []string{"agent-context"}, "")
	if err != nil {
		t.Fatal(err)
	}
	var agentContext struct {
		Commands []agentContextCommand `json:"commands"`
	}
	if err := json.Unmarshal([]byte(stdout), &agentContext); err != nil {
		t.Fatal(err)
	}
	for _, command := range agentContext.Commands {
		if command.Name != "sandbox" {
			continue
		}
		if command.Annotations["mcp:read-only"] != "true" {
			t.Errorf("sandbox reference annotations = %v, want mcp:read-only", command.Annotations)
		}
		for _, sub := range command.Subcommands {
			if sub.Name == "seed" && sub.Annotations["mcp:read-only"] != "" {
				t.Errorf("sandbox seed writes but is annotated read-only: %v", sub.Annotations)
			}
			if sub.Name == "seed" {
				return
			}
		}
	}
	t.Fatal("agent-context lists no sandbox seed command")
}

func loadSeedContract(t *testing.T) map[string]any {
	t.Helper()
	raw, err := os.ReadFile("../../spec.yaml")
	if err != nil {
		t.Fatalf("read spec.yaml: %v", err)
	}
	var spec map[string]any
	if err := yaml.Unmarshal(raw, &spec); err != nil {
		t.Fatalf("parse spec.yaml: %v", err)
	}
	return spec
}

// checkSeedContract checks a create body against the request schema the
// pinned contract declares for path: required fields, no undeclared
// fields, and each value's type, enum, pattern, length and format.
func checkSeedContract(t *testing.T, spec map[string]any, path string, body map[string]any) {
	t.Helper()
	post := spec["paths"].(map[string]any)[path].(map[string]any)["post"].(map[string]any)
	media := post["requestBody"].(map[string]any)["content"].(map[string]any)["application/json"].(map[string]any)
	schemas := spec["components"].(map[string]any)["schemas"].(map[string]any)
	checkSeedSchema(t, schemas, media["schema"].(map[string]any), body, "POST "+path)
}

func checkSeedSchema(t *testing.T, schemas, schema map[string]any, value any, at string) {
	t.Helper()
	if ref, ok := schema["$ref"].(string); ok {
		schema = schemas[strings.TrimPrefix(ref, "#/components/schemas/")].(map[string]any)
	}
	if !seedTypeMatches(schema["type"], value) {
		t.Errorf("%s = %#v, want type %v", at, value, schema["type"])
		return
	}
	if enum, ok := schema["enum"].([]any); ok && !slices.Contains(enum, value) {
		t.Errorf("%s = %v, want one of %v", at, value, enum)
	}
	if text, ok := value.(string); ok {
		checkSeedString(t, schema, text, at)
	}
	obj, isObject := value.(map[string]any)
	properties, hasProperties := schema["properties"].(map[string]any)
	if !isObject || !hasProperties {
		return
	}
	required, _ := schema["required"].([]any)
	for _, name := range required {
		if _, ok := obj[name.(string)]; !ok {
			t.Errorf("%s is missing required %s", at, name)
		}
	}
	for name, field := range obj {
		fieldSchema, ok := properties[name].(map[string]any)
		if !ok {
			t.Errorf("%s.%s is not declared by the contract", at, name)
			continue
		}
		checkSeedSchema(t, schemas, fieldSchema, field, at+"."+name)
	}
}

func checkSeedString(t *testing.T, schema map[string]any, text, at string) {
	t.Helper()
	if pattern, ok := schema["pattern"].(string); ok && !regexp.MustCompile(pattern).MatchString(text) {
		t.Errorf("%s = %q, want pattern %s", at, text, pattern)
	}
	length := float64(utf8.RuneCountInString(text))
	if minLength, ok := schema["minLength"].(float64); ok && length < minLength {
		t.Errorf("%s = %q, shorter than %v", at, text, minLength)
	}
	if maxLength, ok := schema["maxLength"].(float64); ok && length > maxLength {
		t.Errorf("%s = %q, longer than %v", at, text, maxLength)
	}
	var valid bool
	switch schema["format"] {
	case "date":
		_, err := time.Parse(time.DateOnly, text)
		valid = err == nil
	case "uuid":
		valid = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`).MatchString(text)
	case "email":
		_, err := mail.ParseAddress(text)
		valid = err == nil
	case "ipv4":
		valid = net.ParseIP(text).To4() != nil
	default:
		valid = true
	}
	if !valid {
		t.Errorf("%s = %q, want format %v", at, text, schema["format"])
	}
}

func seedTypeMatches(declared, value any) bool {
	var types []any
	switch d := declared.(type) {
	case string:
		types = []any{d}
	case []any:
		types = d
	default:
		return true
	}
	for _, typ := range types {
		switch typ {
		case "string":
			if _, ok := value.(string); ok {
				return true
			}
		case "integer":
			if n, ok := value.(float64); ok && n == math.Trunc(n) {
				return true
			}
		case "object":
			if _, ok := value.(map[string]any); ok {
				return true
			}
		case "boolean":
			if _, ok := value.(bool); ok {
				return true
			}
		case "null":
			if value == nil {
				return true
			}
		}
	}
	return false
}
