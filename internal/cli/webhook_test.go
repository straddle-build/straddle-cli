// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

package cli

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sigs.k8s.io/yaml"
)

// webhookTestSecret is a Standard Webhooks secret: whsec_ and base64 key bytes.
var webhookTestSecret = "whsec_" + base64.StdEncoding.EncodeToString([]byte("straddle-cli webhook fire test key"))

// verifyStandardWebhook is an independent receiver-side check of the
// Standard Webhooks scheme Straddle documents: HMAC-SHA256 over
// "{id}.{timestamp}.{body}" with the base64-decoded secret, compared
// against every space-separated v1 signature, with a five-minute window.
func verifyStandardWebhook(secret, prefix string, header http.Header, body []byte) error {
	id, timestamp, signatures := header.Get(prefix+"-id"), header.Get(prefix+"-timestamp"), header.Get(prefix+"-signature")
	if id == "" || timestamp == "" || signatures == "" {
		return errors.New("missing signature headers")
	}
	seconds, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil {
		return fmt.Errorf("timestamp %q: %w", timestamp, err)
	}
	if skew := time.Since(time.Unix(seconds, 0)); skew > 5*time.Minute || skew < -5*time.Minute {
		return fmt.Errorf("timestamp %s outside the tolerance window", timestamp)
	}
	key, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(secret, "whsec_"))
	if err != nil {
		return err
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(id + "." + timestamp + "." + string(body)))
	want := mac.Sum(nil)
	for _, signature := range strings.Fields(signatures) {
		version, value, _ := strings.Cut(signature, ",")
		got, err := base64.StdEncoding.DecodeString(value)
		if version == "v1" && err == nil && hmac.Equal(got, want) {
			return nil
		}
	}
	return errors.New("no signature matches")
}

type receivedWebhook struct {
	header   http.Header
	body     []byte
	prefix   string // webhook or svix: whichever id header arrived
	verified error
}

// webhookTestReceiver records every delivery and verifies its signature.
// By default it answers 204 to a verified delivery and 401 otherwise;
// respond, given the delivery and every earlier one, overrides that.
type webhookTestReceiver struct {
	secret  string
	respond func(d receivedWebhook, earlier []receivedWebhook) int
	mu      sync.Mutex
	got     []receivedWebhook
}

func (rv *webhookTestReceiver) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	d := receivedWebhook{header: r.Header.Clone(), body: body, prefix: "webhook"}
	if r.Header.Get("webhook-id") == "" {
		d.prefix = "svix"
	}
	d.verified = verifyStandardWebhook(rv.secret, d.prefix, r.Header, body)
	rv.mu.Lock()
	defer rv.mu.Unlock()
	status := http.StatusUnauthorized
	if d.verified == nil {
		status = http.StatusNoContent
	}
	if rv.respond != nil {
		status = rv.respond(d, rv.got)
	}
	rv.got = append(rv.got, d)
	w.WriteHeader(status)
}

func (rv *webhookTestReceiver) deliveries() []receivedWebhook {
	rv.mu.Lock()
	defer rv.mu.Unlock()
	return slices.Clone(rv.got)
}

func newWebhookTestReceiver(t *testing.T) (*webhookTestReceiver, *httptest.Server) {
	t.Helper()
	rv := &webhookTestReceiver{secret: webhookTestSecret}
	srv := httptest.NewServer(rv)
	t.Cleanup(srv.Close)
	return rv, srv
}

// The published Standard Webhooks example: Straddle's manual-verification
// guide shows this message's signature in its webhook-signature sample.
func TestSignWebhookMatchesPublishedExample(t *testing.T) {
	const (
		exampleID        = "msg_p5jXN8AQM9LWM0D4loKWxJek"
		exampleTimestamp = 1614265330
		exampleBody      = `{"test": 2432232314}`
		exampleSignature = "v1,g0hM9SsE+OTPJTGt/tmIKtSyZlE3uFJELVlNIOLJ1OE="
	)
	key, err := parseWebhookSecret("whsec_" + "MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw")
	if err != nil {
		t.Fatalf("parse example secret: %v", err)
	}
	if got := signWebhook(key, exampleID, exampleTimestamp, []byte(exampleBody), false); got != exampleSignature {
		t.Fatalf("signature = %q, want %q", got, exampleSignature)
	}
}

func TestParseWebhookSecret(t *testing.T) {
	key := []byte("straddle-cli webhook fire test key")
	encoded := base64.StdEncoding.EncodeToString(key)
	for _, tc := range []struct {
		name    string
		raw     string
		wantErr string
	}{
		{name: "prefixed", raw: "whsec_" + encoded},
		{name: "surrounding whitespace and newline", raw: "  whsec_" + encoded + "\n"},
		{name: "bare base64", raw: encoded},
		{name: "empty", raw: "  \n", wantErr: "is empty"},
		{name: "prefix only", raw: "whsec_", wantErr: "is empty"},
		{name: "not base64", raw: "whsec_not*base64!", wantErr: "must be base64"},
		{name: "api key pasted by mistake", raw: "straddle-api-key-not-a-signing-secret", wantErr: "must be base64"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseWebhookSecret(tc.raw)
			if tc.wantErr == "" {
				if err != nil || string(got) != string(key) {
					t.Fatalf("parseWebhookSecret = %q, %v; want the decoded key", got, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want %q", err, tc.wantErr)
			}
			if secret := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(tc.raw), "whsec_")); secret != "" && strings.Contains(err.Error(), secret) {
				t.Fatalf("error %q leaks the secret", err)
			}
		})
	}
}

func sendWebhookPlan(t *testing.T, target, format string, duplicate, invalidSignature bool) []webhookOutcome {
	t.Helper()
	i := slices.IndexFunc(webhookFormats, func(f webhookFormat) bool { return f.name == format })
	plan, err := planWebhookDeliveries(webhookFormats[i], webhookScenarios, duplicate, invalidSignature)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	key, err := parseWebhookSecret(webhookTestSecret)
	if err != nil {
		t.Fatalf("parse secret: %v", err)
	}
	sender := &webhookSender{url: target, format: webhookFormats[i], key: key, http: &http.Client{Timeout: 5 * time.Second}}
	outcomes := make([]webhookOutcome, len(plan))
	for n, d := range plan {
		outcomes[n] = sender.send(context.Background(), d)
	}
	return outcomes
}

// Each endpoint type gets exactly its own signature header set, every valid
// delivery verifies, and the tampered one keeps the v1,<base64> shape but
// does not verify.
func TestWebhookDeliveriesCarryOnlyTheirFormatsSignatureHeaders(t *testing.T) {
	for _, tc := range []struct {
		format, prefix, other string
		requests              int
	}{
		{format: "standard", prefix: "webhook", other: "svix", requests: 2*len(webhookScenarios) + 1},
		{format: "fifo", prefix: "svix", other: "webhook", requests: 3},
	} {
		t.Run(tc.format, func(t *testing.T) {
			rv, srv := newWebhookTestReceiver(t)
			outcomes := sendWebhookPlan(t, srv.URL, tc.format, true, true)
			got := rv.deliveries()
			if len(got) != tc.requests || len(outcomes) != tc.requests {
				t.Fatalf("receiver got %d requests, outcomes %d; want %d", len(got), len(outcomes), tc.requests)
			}
			signatureShape := regexp.MustCompile(`^v1,[A-Za-z0-9+/]{43}=$`)
			for n, d := range got {
				for _, name := range []string{"id", "timestamp", "signature"} {
					if d.header.Get(tc.prefix+"-"+name) == "" {
						t.Errorf("request %d has no %s-%s header", n, tc.prefix, name)
					}
					if d.header.Get(tc.other+"-"+name) != "" {
						t.Errorf("request %d carries %s-%s on a %s endpoint", n, tc.other, name, tc.format)
					}
				}
				for _, name := range []string{"Authorization", "Straddle-Account-Id"} {
					if d.header.Get(name) != "" {
						t.Errorf("request %d sent %s to the webhook receiver", n, name)
					}
				}
				if ct := d.header.Get("Content-Type"); ct != "application/json" {
					t.Errorf("request %d Content-Type = %q", n, ct)
				}
				if !signatureShape.MatchString(d.header.Get(tc.prefix + "-signature")) {
					t.Errorf("request %d signature is not v1,<base64 SHA-256>", n)
				}
				tampered := outcomes[n].Check == checkInvalidSignature
				if tampered != (d.verified != nil) {
					t.Errorf("request %d (%s) verification error = %v", n, outcomes[n].Check, d.verified)
				}
				wantStatus := http.StatusNoContent
				if tampered {
					wantStatus = http.StatusUnauthorized
				}
				if !outcomes[n].Pass || outcomes[n].Status != wantStatus {
					t.Errorf("request %d outcome = %+v, want a pass with status %d", n, outcomes[n], wantStatus)
				}
			}
		})
	}
}

// --duplicate redelivers the very same message: same message ID and body,
// so the same event_id, with a fresh signature for the new attempt.
func TestWebhookRedeliveryRepeatsMessageIDAndEvent(t *testing.T) {
	rv, srv := newWebhookTestReceiver(t)
	outcomes := sendWebhookPlan(t, srv.URL, "standard", true, false)
	got := rv.deliveries()
	if len(got) != 2*len(webhookScenarios) {
		t.Fatalf("receiver got %d requests, want %d", len(got), 2*len(webhookScenarios))
	}
	seen := map[string]bool{}
	for n := 0; n < len(got); n += 2 {
		first, again := got[n], got[n+1]
		if outcomes[n].Check != checkDelivery || outcomes[n+1].Check != checkDuplicate {
			t.Fatalf("requests %d,%d checks = %s,%s", n, n+1, outcomes[n].Check, outcomes[n+1].Check)
		}
		if id := first.header.Get("webhook-id"); id == "" || id != again.header.Get("webhook-id") || seen[id] {
			t.Errorf("requests %d,%d webhook-id %q / %q, want one new id repeated", n, n+1, id, again.header.Get("webhook-id"))
		}
		seen[first.header.Get("webhook-id")] = true
		if string(first.body) != string(again.body) {
			t.Errorf("redelivery %d body differs from the original", n+1)
		}
		if again.verified != nil {
			t.Errorf("redelivery %d does not verify: %v", n+1, again.verified)
		}
	}
}

// webhookContract validates values against the webhook request schemas in
// spec.yaml, the published contract Straddle's deliveries follow.
type webhookContract struct {
	doc map[string]any
}

var loadWebhookContract = sync.OnceValues(func() (webhookContract, error) {
	raw, err := os.ReadFile("../../spec.yaml")
	if err != nil {
		return webhookContract{}, err
	}
	var doc map[string]any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return webhookContract{}, err
	}
	return webhookContract{doc: doc}, nil
})

func (c webhookContract) lookup(path ...string) map[string]any {
	node := c.doc
	for _, key := range path {
		next, _ := node[key].(map[string]any)
		node = next
	}
	return node
}

// check returns every way value breaks schema: missing required fields,
// wrong types, values outside an enum, and malformed uuid/date/date-time.
func (c webhookContract) check(schema map[string]any, value any, at string) []string {
	if ref, ok := schema["$ref"].(string); ok {
		return c.check(c.lookup(strings.Split(strings.TrimPrefix(ref, "#/"), "/")...), value, at)
	}
	var problems []string
	for _, member := range anySlice(schema["allOf"]) {
		problems = append(problems, c.check(member.(map[string]any), value, at)...)
	}
	if alternatives := append(anySlice(schema["oneOf"]), anySlice(schema["anyOf"])...); len(alternatives) > 0 {
		if !slices.ContainsFunc(alternatives, func(m any) bool { return len(c.check(m.(map[string]any), value, at)) == 0 }) {
			problems = append(problems, at+": matches no oneOf/anyOf alternative")
		}
	}
	if types, ok := schema["type"]; ok && !jsonTypeAllowed(types, value) {
		return append(problems, fmt.Sprintf("%s: %v is not %v", at, value, types))
	}
	if enum := anySlice(schema["enum"]); value != nil && len(enum) > 0 && !slices.Contains(enum, value) {
		problems = append(problems, fmt.Sprintf("%s: %v is not one of %v", at, value, enum))
	}
	switch v := value.(type) {
	case map[string]any:
		for _, name := range anySlice(schema["required"]) {
			if _, ok := v[name.(string)]; !ok {
				problems = append(problems, at+"."+name.(string)+": required")
			}
		}
		properties, _ := schema["properties"].(map[string]any)
		for name, field := range v {
			if sub, ok := properties[name].(map[string]any); ok {
				problems = append(problems, c.check(sub, field, at+"."+name)...)
			} else if schema["additionalProperties"] == false {
				problems = append(problems, at+"."+name+": not in the contract")
			}
		}
	case []any:
		if items, ok := schema["items"].(map[string]any); ok {
			for i, item := range v {
				problems = append(problems, c.check(items, item, fmt.Sprintf("%s[%d]", at, i))...)
			}
		}
	case string:
		if problem := checkStringFormat(schema["format"], v); problem != "" {
			problems = append(problems, at+": "+problem)
		}
	}
	return problems
}

var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func checkStringFormat(format any, v string) string {
	var err error
	switch format {
	case "uuid":
		if !uuidPattern.MatchString(v) {
			return fmt.Sprintf("%q is not a uuid", v)
		}
	case "date-time":
		_, err = time.Parse(time.RFC3339, v)
	case "date":
		_, err = time.Parse(time.DateOnly, v)
	}
	if err != nil {
		return err.Error()
	}
	return ""
}

func anySlice(v any) []any {
	s, _ := v.([]any)
	return s
}

func jsonTypeAllowed(types, value any) bool {
	allowed := anySlice(types)
	if name, ok := types.(string); ok {
		allowed = []any{name}
	}
	return slices.ContainsFunc(allowed, func(t any) bool {
		switch v := value.(type) {
		case nil:
			return t == "null"
		case bool:
			return t == "boolean"
		case string:
			return t == "string"
		case float64:
			return t == "number" || (t == "integer" && v == float64(int64(v)))
		case []any:
			return t == "array"
		case map[string]any:
			return t == "object"
		}
		return false
	})
}

// assertWebhookEventMatchesContract checks one delivered event against the
// spec.yaml schema for its event_type and the scenario it was fired for.
func assertWebhookEventMatchesContract(t *testing.T, raw json.RawMessage, scenario webhookScenario) {
	t.Helper()
	contract, err := loadWebhookContract()
	if err != nil {
		t.Fatalf("load spec.yaml: %v", err)
	}
	var event map[string]any
	if err := json.Unmarshal(raw, &event); err != nil {
		t.Fatalf("event is not JSON: %v\n%s", err, raw)
	}
	eventType, _ := event["event_type"].(string)
	schema := contract.lookup("webhooks", eventType, "post", "requestBody", "content", "application/json", "schema")
	if eventType != scenario.resource+".event.v1" || schema == nil {
		t.Fatalf("%s: event_type %q, want %s.event.v1 with a contract schema", scenario.name(), eventType, scenario.resource)
	}
	for _, problem := range contract.check(schema, event, scenario.name()) {
		t.Errorf("%s breaks the %s contract: %s", scenario.name(), eventType, problem)
	}
	data, _ := event["data"].(map[string]any)
	details, _ := data["status_details"].(map[string]any)
	if data["status"] != scenario.status || details["changed_at"] == nil {
		t.Errorf("%s: data.status = %v, status_details = %v", scenario.name(), data["status"], details)
	}
}

func TestWebhookPayloadsMatchContract(t *testing.T) {
	t.Run("standard", func(t *testing.T) {
		rv, srv := newWebhookTestReceiver(t)
		sendWebhookPlan(t, srv.URL, "standard", false, false)
		got := rv.deliveries()
		if len(got) != len(webhookScenarios) {
			t.Fatalf("receiver got %d requests, want %d", len(got), len(webhookScenarios))
		}
		events := map[string]map[string]any{}
		for n, d := range got {
			assertWebhookEventMatchesContract(t, d.body, webhookScenarios[n])
			var event map[string]any
			_ = json.Unmarshal(d.body, &event)
			events[webhookScenarios[n].name()] = event
		}
		paid, reversed := events["charge.paid"]["data"].(map[string]any), events["charge.reversed"]["data"].(map[string]any)
		if paid["id"] != reversed["id"] || events["charge.paid"]["event_id"] == events["charge.reversed"]["event_id"] {
			t.Errorf("charge.paid and charge.reversed must be two events about one charge")
		}
		if events["paykey.active"]["account_id"] != events["payout.paid"]["account_id"] {
			t.Errorf("one run's events must share one account_id")
		}
	})
	t.Run("fifo", func(t *testing.T) {
		rv, srv := newWebhookTestReceiver(t)
		sendWebhookPlan(t, srv.URL, "fifo", false, false)
		got := rv.deliveries()
		if len(got) != 1 {
			t.Fatalf("receiver got %d requests, want one batch", len(got))
		}
		var batch struct {
			Data []struct {
				Payload   json.RawMessage `json:"payload"`
				EventType string          `json:"eventType"`
			} `json:"data"`
		}
		if err := json.Unmarshal(got[0].body, &batch); err != nil || len(batch.Data) != len(webhookScenarios) {
			t.Fatalf("batch = %s (%v), want %d messages in data", got[0].body, err, len(webhookScenarios))
		}
		for n, message := range batch.Data {
			assertWebhookEventMatchesContract(t, message.Payload, webhookScenarios[n])
			if message.EventType != webhookScenarios[n].resource+".event.v1" {
				t.Errorf("message %d eventType = %q", n, message.EventType)
			}
		}
	})
}

// firedWebhookReport is the --json/--agent wire shape of a fire run.
type firedWebhookReport struct {
	OK         bool   `json:"ok"`
	URL        string `json:"url"`
	Format     string `json:"format"`
	Passed     int    `json:"passed"`
	Failed     int    `json:"failed"`
	Deliveries []struct {
		Check     string `json:"check"`
		WebhookID string `json:"webhook_id"`
		Events    []struct {
			Name      string `json:"name"`
			EventType string `json:"event_type"`
			EventID   string `json:"event_id"`
		} `json:"events"`
		Expect    string `json:"expect"`
		Status    int    `json:"status"`
		LatencyMS *int64 `json:"latency_ms"`
		Pass      bool   `json:"pass"`
		Error     string `json:"error"`
	} `json:"deliveries"`
}

func setupWebhookFire(t *testing.T) {
	t.Helper()
	isolateAPIConfig(t)
	t.Setenv("STRADDLE_API_KEY", "straddle-test-api-key-never-sent")
	t.Setenv(webhookSecretEnv, webhookTestSecret)
}

func runWebhookFire(t *testing.T, stdin string, args ...string) (firedWebhookReport, string, string, error) {
	t.Helper()
	stdout, stderr, err := runRootForAPITest(t, append([]string{"webhook", "fire"}, args...), stdin)
	var report firedWebhookReport
	if strings.TrimSpace(stdout) != "" {
		if jerr := json.Unmarshal([]byte(stdout), &report); jerr != nil {
			t.Fatalf("stdout is not a fire report: %v\n%s", jerr, stdout)
		}
	}
	return report, stdout, stderr, err
}

func TestWebhookFireReportsEveryCheck(t *testing.T) {
	setupWebhookFire(t)
	rv, srv := newWebhookTestReceiver(t)
	report, _, stderr, err := runWebhookFire(t, "", srv.URL, "--duplicate", "--invalid-signature", "--agent")
	if err != nil {
		t.Fatalf("fire: %v\nstderr: %s", err, stderr)
	}
	total := 2*len(webhookScenarios) + 1
	if !report.OK || report.Passed != total || report.Failed != 0 || report.URL != srv.URL || report.Format != "standard" || len(report.Deliveries) != total {
		t.Fatalf("report = %+v, want %d passing deliveries", report, total)
	}
	got := rv.deliveries()
	if len(got) != total {
		t.Fatalf("receiver got %d requests, want %d", len(got), total)
	}
	for n, d := range report.Deliveries {
		wantCheck, wantStatus, scenario := "delivery", http.StatusNoContent, webhookScenarios[0]
		switch {
		case n == total-1:
			wantCheck, wantStatus = "invalid_signature", http.StatusUnauthorized
		case n%2 == 1:
			wantCheck, scenario = "duplicate", webhookScenarios[n/2]
		default:
			scenario = webhookScenarios[n/2]
		}
		var sent struct {
			EventID string `json:"event_id"`
		}
		_ = json.Unmarshal(got[n].body, &sent)
		if d.Check != wantCheck || d.Status != wantStatus || !d.Pass || d.LatencyMS == nil || len(d.Events) != 1 ||
			d.Events[0].Name != scenario.name() || d.Events[0].EventID != sent.EventID || d.WebhookID != got[n].header.Get("webhook-id") {
			t.Errorf("delivery %d = %+v, want %s of %s answered %d", n, d, wantCheck, scenario.name(), wantStatus)
		}
		if got[n].header.Get("Authorization") != "" || got[n].header.Get("Straddle-Account-Id") != "" {
			t.Errorf("delivery %d sent Straddle API credentials to the receiver", n)
		}
	}
}

func TestWebhookFireFailsWhenARedeliveryIsRejected(t *testing.T) {
	setupWebhookFire(t)
	rv, srv := newWebhookTestReceiver(t)
	rv.respond = func(d receivedWebhook, earlier []receivedWebhook) int {
		if slices.ContainsFunc(earlier, func(e receivedWebhook) bool { return e.header.Get("webhook-id") == d.header.Get("webhook-id") }) {
			return http.StatusConflict
		}
		return http.StatusOK
	}
	report, _, _, err := runWebhookFire(t, "", srv.URL, "--event", "charge.paid", "--duplicate", "--json")
	if ExitCode(err) != 1 {
		t.Fatalf("exit code = %d (%v), want 1", ExitCode(err), err)
	}
	if report.OK || report.Passed != 1 || report.Failed != 1 || len(report.Deliveries) != 2 {
		t.Fatalf("report = %+v, want the delivery to pass and its redelivery to fail", report)
	}
	first, again := report.Deliveries[0], report.Deliveries[1]
	if !first.Pass || first.Status != http.StatusOK || again.Pass || again.Status != http.StatusConflict || !strings.Contains(again.Error, "redelivered") {
		t.Fatalf("deliveries = %+v", report.Deliveries)
	}
}

func TestWebhookFireJudgesTheTamperedSignature(t *testing.T) {
	for _, tc := range []struct {
		tamperedStatus int
		wantPass       bool
	}{
		{http.StatusBadRequest, true},
		{http.StatusUnauthorized, true},
		{http.StatusForbidden, true},
		{http.StatusOK, false},
		{http.StatusInternalServerError, false},
	} {
		t.Run(strconv.Itoa(tc.tamperedStatus), func(t *testing.T) {
			setupWebhookFire(t)
			rv, srv := newWebhookTestReceiver(t)
			rv.respond = func(d receivedWebhook, _ []receivedWebhook) int {
				if d.verified != nil {
					return tc.tamperedStatus
				}
				return http.StatusOK
			}
			report, _, _, err := runWebhookFire(t, "", srv.URL, "--event", "charge.paid", "--invalid-signature", "--json")
			got := rv.deliveries()
			if len(got) != 2 || len(report.Deliveries) != 2 {
				t.Fatalf("receiver got %d requests, report %+v", len(got), report)
			}
			valid, tampered := report.Deliveries[0], report.Deliveries[1]
			if got[1].verified == nil || tampered.Check != "invalid_signature" || tampered.Expect != "4xx" {
				t.Fatalf("second request = %+v (verification error %v), want a tampered signature", tampered, got[1].verified)
			}
			if tampered.WebhookID == valid.WebhookID || tampered.Events[0].EventID == valid.Events[0].EventID {
				t.Errorf("the tampered delivery must be a new message, not a redelivery")
			}
			if tampered.Status != tc.tamperedStatus || tampered.Pass != tc.wantPass || report.OK != tc.wantPass {
				t.Errorf("tampered delivery = %+v, report ok %v; want pass %v", tampered, report.OK, tc.wantPass)
			}
			wantExit := 0
			if !tc.wantPass {
				wantExit = 1
			}
			if (err == nil) != tc.wantPass || (err != nil && ExitCode(err) != wantExit) {
				t.Errorf("error = %v (exit %d), want exit %d", err, ExitCode(err), wantExit)
			}
		})
	}
}

func TestWebhookFireReadsTheSigningSecret(t *testing.T) {
	encodedKey := strings.TrimPrefix(webhookTestSecret, "whsec_")
	otherSecret := "whsec_" + base64.StdEncoding.EncodeToString([]byte("some other endpoint's key"))
	for _, tc := range []struct {
		name     string
		env      string
		stdin    string
		args     []string
		wantExit int
	}{
		{name: "env with whitespace", env: "  " + webhookTestSecret + "\n"},
		{name: "env without the whsec_ prefix", env: encodedKey},
		{name: "stdin with a trailing newline", stdin: webhookTestSecret + "\n", args: []string{"--secret-stdin"}},
		{name: "stdin over env", env: otherSecret, stdin: webhookTestSecret, args: []string{"--secret-stdin"}},
		{name: "missing", wantExit: 10},
		{name: "not base64", env: webhookTestSecret + "!", wantExit: 10},
		{name: "empty stdin", env: webhookTestSecret, args: []string{"--secret-stdin"}, wantExit: 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupWebhookFire(t)
			t.Setenv(webhookSecretEnv, tc.env)
			rv, srv := newWebhookTestReceiver(t)
			_, stdout, stderr, err := runWebhookFire(t, tc.stdin, append([]string{srv.URL, "--event", "paykey.review", "--json"}, tc.args...)...)
			got := rv.deliveries()
			if tc.wantExit != 0 {
				if ExitCode(err) != tc.wantExit || len(got) != 0 {
					t.Fatalf("exit %d (%v) after %d requests, want exit %d before any request", ExitCode(err), err, len(got), tc.wantExit)
				}
				if strings.Contains(err.Error()+stdout+stderr, encodedKey) {
					t.Fatalf("output leaks the secret: %v", err)
				}
				return
			}
			if err != nil || len(got) != 1 || got[0].verified != nil {
				t.Fatalf("fire: %v; receiver got %d requests, verification %v", err, len(got), got)
			}
		})
	}
}

func TestWebhookFireNeverPrintsTheSecretOrSignatures(t *testing.T) {
	encodedKey := strings.TrimPrefix(webhookTestSecret, "whsec_")
	for _, tc := range []struct {
		name     string
		args     []string
		terminal bool
	}{
		{name: "json", args: []string{"--json"}},
		{name: "agent", args: []string{"--agent"}},
		{name: "human", terminal: true},
		{name: "dry run agent", args: []string{"--dry-run", "--agent"}},
		{name: "dry run human", args: []string{"--dry-run"}, terminal: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupWebhookFire(t)
			previous := isTerminalOverride
			isTerminalOverride = &tc.terminal
			t.Cleanup(func() { isTerminalOverride = previous })
			rv, srv := newWebhookTestReceiver(t)
			rv.respond = func(receivedWebhook, []receivedWebhook) int { return http.StatusOK }
			stdout, stderr, err := runRootForAPITest(t, append([]string{"webhook", "fire", srv.URL, "--duplicate", "--invalid-signature"}, tc.args...), "")
			printed := stdout + stderr
			if err != nil {
				printed += err.Error()
			}
			if strings.TrimSpace(printed) == "" {
				t.Fatal("fire printed nothing")
			}
			if strings.Contains(printed, encodedKey) {
				t.Fatal("output contains the signing secret")
			}
			for _, d := range rv.deliveries() {
				for _, signature := range strings.Fields(d.header.Get("webhook-signature")) {
					if _, value, _ := strings.Cut(signature, ","); strings.Contains(printed, value) {
						t.Fatalf("output contains a signature sent to the receiver")
					}
				}
			}
		})
	}
}

func TestWebhookFireHumanSummary(t *testing.T) {
	setupWebhookFire(t)
	terminal := true
	previous := isTerminalOverride
	isTerminalOverride = &terminal
	t.Cleanup(func() { isTerminalOverride = previous })
	rv, srv := newWebhookTestReceiver(t)
	rv.respond = func(receivedWebhook, []receivedWebhook) int { return http.StatusOK }
	stdout, _, err := runRootForAPITest(t, []string{"webhook", "fire", srv.URL, "--event", "charge.paid", "--invalid-signature"}, "")
	if ExitCode(err) != 1 {
		t.Fatalf("exit code = %d (%v), want 1", ExitCode(err), err)
	}
	lines := strings.Split(strings.TrimSpace(stdout), "\n")
	want := []*regexp.Regexp{
		regexp.MustCompile(`^POST ` + regexp.QuoteMeta(srv.URL) + ` \(standard: webhook-id, webhook-timestamp, webhook-signature\)$`),
		regexp.MustCompile(`^PASS\s+delivery\s+charge\.paid\s+200\s+\d+ms\s*$`),
		regexp.MustCompile(`^FAIL\s+invalid_signature\s+charge\.paid\s+200\s+\d+ms\s+receiver accepted a tampered signature`),
		regexp.MustCompile(`^1 of 2 checks passed$`),
	}
	if len(lines) != len(want) {
		t.Fatalf("human output:\n%s", stdout)
	}
	for i, pattern := range want {
		if !pattern.MatchString(lines[i]) {
			t.Errorf("line %d = %q, want %s", i, lines[i], pattern)
		}
	}
}

func TestWebhookFireRejectsInvalidInputBeforeSending(t *testing.T) {
	setupWebhookFire(t)
	rv, srv := newWebhookTestReceiver(t)
	for _, tc := range []struct {
		name string
		args []string
	}{
		{name: "plaintext http to a remote host", args: []string{"http://example.com/webhooks"}},
		{name: "plaintext http to a private address", args: []string{"http://192.168.1.10:3000/webhooks"}},
		{name: "not http", args: []string{"ftp://localhost/webhooks"}},
		{name: "no scheme", args: []string{"localhost:3000/webhooks"}},
		{name: "no host", args: []string{"https://"}},
		{name: "unknown event", args: []string{srv.URL, "--event", "charge.failed"}},
		{name: "no events", args: []string{srv.URL, "--event", ""}},
		{name: "unknown format", args: []string{srv.URL, "--format", "batch"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, _, err := runWebhookFire(t, "", append(tc.args, "--timeout", "1s")...)
			if ExitCode(err) != 2 {
				t.Fatalf("exit code = %d (%v), want 2", ExitCode(err), err)
			}
		})
	}
	if n := len(rv.deliveries()); n != 0 {
		t.Fatalf("receiver got %d requests from rejected runs", n)
	}

	localhost := strings.Replace(srv.URL, "127.0.0.1", "localhost", 1)
	if _, _, _, err := runWebhookFire(t, "", localhost, "--event", "charge.paid", "--json"); err != nil || len(rv.deliveries()) != 1 {
		t.Fatalf("plaintext http to localhost: %v", err)
	}
}

func TestWebhookFireDoesNotFollowRedirects(t *testing.T) {
	setupWebhookFire(t)
	final, finalSrv := newWebhookTestReceiver(t)
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, finalSrv.URL, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(redirect.Close)
	report, _, _, err := runWebhookFire(t, "", redirect.URL, "--event", "charge.paid", "--invalid-signature", "--json")
	if ExitCode(err) != 1 {
		t.Fatalf("exit code = %d (%v), want 1", ExitCode(err), err)
	}
	if n := len(final.deliveries()); n != 0 {
		t.Fatalf("the redirect target got %d requests", n)
	}
	if report.Failed != 2 || len(report.Deliveries) != 2 {
		t.Fatalf("report = %+v, want both deliveries failed", report)
	}
	for _, d := range report.Deliveries {
		if d.Pass || d.Status != http.StatusTemporaryRedirect || !strings.Contains(d.Error, "redirect not followed") {
			t.Errorf("delivery = %+v, want a failed 307", d)
		}
	}
}

func TestWebhookFireHonorsTimeout(t *testing.T) {
	setupWebhookFire(t)
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(slow.Close)
	start := time.Now()
	report, _, _, err := runWebhookFire(t, "", slow.URL, "--event", "charge.paid", "--timeout", "100ms", "--json")
	if ExitCode(err) != 1 || time.Since(start) > 3*time.Second {
		t.Fatalf("exit code = %d (%v) after %s, want 1 within the timeout", ExitCode(err), err, time.Since(start))
	}
	if len(report.Deliveries) != 1 || report.Deliveries[0].Pass || report.Deliveries[0].Status != 0 || !strings.Contains(report.Deliveries[0].Error, "Timeout") {
		t.Fatalf("report = %+v, want a timed-out delivery", report)
	}
}

func TestWebhookFireWriteEnv(t *testing.T) {
	setupWebhookFire(t)
	t.Setenv(webhookSecretEnv, "")
	path := filepath.Join(t.TempDir(), ".env")
	var received atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received.Add(1)
		file, err := os.ReadFile(path)
		if err != nil {
			t.Error(err)
			w.WriteHeader(500)
			return
		}
		secret := strings.TrimPrefix(strings.TrimSpace(string(file)), webhookSecretEnv+"=")
		body, err := io.ReadAll(r.Body)
		if err != nil || !strings.HasPrefix(secret, "whsec_") || verifyStandardWebhook(secret, "webhook", r.Header, body) != nil {
			t.Error("delivery did not verify against saved secret")
		}
	}))
	defer server.Close()
	fire := func(stdin string, args ...string) error {
		t.Helper()
		out, warn, err := runRootForAPITest(t, append([]string{"webhook", "fire", server.URL, "--event", "charge.paid", "--json"}, args...), stdin)
		if strings.Contains(out+warn, "whsec_") || strings.Contains(strings.ReplaceAll(out+warn, "v1,****", ""), "v1,") {
			t.Fatal("secret or signature in output")
		}
		return err
	}
	if err := fire("", "--force"); err == nil {
		t.Fatal("accepted --force alone")
	}
	if err := fire("", "--dry-run", "--write-env", path); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("dry run wrote file")
	}
	if err := fire("", "--write-env", path); err != nil {
		t.Fatal(err)
	}
	if err := fire("", "--write-env", path); err == nil {
		t.Fatal("replaced existing secret")
	}
	if err := fire(webhookTestSecret+"\n", "--secret-stdin", "--write-env", path, "--force"); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != webhookSecretEnv+"="+webhookTestSecret+"\n" {
		t.Fatal("did not save stdin secret")
	}
	if n := received.Load(); n != 2 {
		t.Fatalf("received %d deliveries, want 2", n)
	}
}

func TestWebhookFireDryRunSendsNothing(t *testing.T) {
	setupWebhookFire(t)
	rv, srv := newWebhookTestReceiver(t)
	stdout, stderr, err := runRootForAPITest(t, []string{"webhook", "fire", srv.URL, "--format", "fifo", "--duplicate", "--invalid-signature", "--dry-run", "--agent"}, "")
	if err != nil {
		t.Fatalf("dry run: %v\nstderr: %s", err, stderr)
	}
	if n := len(rv.deliveries()); n != 0 {
		t.Fatalf("dry run sent %d requests", n)
	}
	var plan struct {
		DryRun     bool     `json:"dry_run"`
		URL        string   `json:"url"`
		Format     string   `json:"format"`
		Headers    []string `json:"headers"`
		Deliveries []struct {
			Check     string `json:"check"`
			WebhookID string `json:"webhook_id"`
			Body      struct {
				Data []json.RawMessage `json:"data"`
			} `json:"body"`
		} `json:"deliveries"`
	}
	if err := json.Unmarshal([]byte(stdout), &plan); err != nil {
		t.Fatalf("dry run output is not JSON: %v\n%s", err, stdout)
	}
	checks := make([]string, len(plan.Deliveries))
	for i, d := range plan.Deliveries {
		checks[i] = d.Check
	}
	if !plan.DryRun || plan.URL != srv.URL || plan.Format != "fifo" ||
		!slices.Equal(plan.Headers, []string{"svix-id", "svix-timestamp", "svix-signature"}) ||
		!slices.Equal(checks, []string{"delivery", "duplicate", "invalid_signature"}) ||
		len(plan.Deliveries[0].Body.Data) != len(webhookScenarios) || plan.Deliveries[0].WebhookID != plan.Deliveries[1].WebhookID {
		t.Fatalf("dry run plan = %+v", plan)
	}
	if !strings.Contains(stderr, "svix-signature: v1,****") || !strings.Contains(stderr, "dry run - no request sent") {
		t.Fatalf("dry run stderr:\n%s", stderr)
	}
}
