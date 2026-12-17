// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.
//
// webhook fire sends signed Straddle webhook deliveries to a developer's own
// receiver. It is not a Straddle API operation: its requests carry only the
// signature headers Straddle sends, never the API key or Straddle-Account-Id.
//
// Signing follows docs.straddle.com/webhooks/security/manual (Standard
// Webhooks, Svix v1): the HMAC key is the base64 decoding of the endpoint
// secret after its whsec_ prefix, and the signature header is
// "v1," + base64(HMAC-SHA256(key, "{id}.{timestamp}.{raw body}")).
package cli

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/straddle-build/straddle-cli/internal/client"
	"github.com/straddle-build/straddle-cli/internal/cliutil"
	"github.com/straddle-build/straddle-cli/internal/config"
)

const (
	webhookSecretEnv      = "STRADDLE_WEBHOOK_SECRET"
	maxWebhookSecretBytes = 64 << 10
	// maxWebhookResponseBytes bounds how much of a receiver's answer is
	// drained; only its status code is judged.
	maxWebhookResponseBytes = 1 << 20
)

// webhookFormat is how Straddle delivers to one kind of endpoint: the
// headers that carry the signature and how events are framed in the body.
type webhookFormat struct {
	name            string
	idHeader        string
	timestampHeader string
	signatureHeader string
	// batch endpoints (FIFO) receive events in order inside one
	// {"data":[{"payload","eventType"}]} body instead of one per request.
	batch bool
}

var webhookFormats = []webhookFormat{
	{name: "standard", idHeader: "webhook-id", timestampHeader: "webhook-timestamp", signatureHeader: "webhook-signature"},
	{name: "fifo", idHeader: "svix-id", timestampHeader: "svix-timestamp", signatureHeader: "svix-signature", batch: true},
}

func (f webhookFormat) headers() []string {
	return []string{f.idHeader, f.timestampHeader, f.signatureHeader}
}

// body frames events the way this kind of endpoint receives them. A
// standard endpoint gets exactly one event per request.
func (f webhookFormat) body(events []webhookEnvelope) ([]byte, error) {
	if !f.batch {
		return json.Marshal(events[0])
	}
	type fifoMessage struct {
		Payload   webhookEnvelope `json:"payload"`
		EventType string          `json:"eventType"`
	}
	batch := struct {
		Data []fifoMessage `json:"data"`
	}{Data: make([]fifoMessage, 0, len(events))}
	for _, event := range events {
		batch.Data = append(batch.Data, fifoMessage{Payload: event, EventType: event.EventType})
	}
	return json.Marshal(batch)
}

// webhookStatus is one status a resource reaches and the status_details
// Straddle reports with it (docs.straddle.com/guides/payments/statuses).
type webhookStatus struct {
	status  string
	reason  string
	source  string
	code    string // ACH return code; empty is sent as null
	message string
}

func (s webhookStatus) details(changedAt time.Time) map[string]any {
	var code any
	if s.code != "" {
		code = s.code
	}
	return map[string]any{
		"message":    s.message,
		"reason":     s.reason,
		"source":     s.source,
		"code":       code,
		"changed_at": changedAt.Format(time.RFC3339),
	}
}

var webhookPaymentPath = []webhookStatus{
	{status: "created", reason: "ok", source: "system", message: "Payment created and awaiting verification"},
	{status: "scheduled", reason: "ok", source: "system", message: "Payment validated and scheduled"},
	{status: "pending", reason: "ok", source: "system", message: "Payment submitted to ACH network"},
	{status: "paid", reason: "ok", source: "system", message: "Payment successfully funded"},
}

// webhookLifecycles list each resource's statuses in the order it reaches
// them. A status's position sets its changed_at, so a later status is always
// later in time. A returned payout fails rather than reverses.
var webhookLifecycles = map[string][]webhookStatus{
	"paykey": {
		{status: "review", reason: "risk_review", source: "watchtower", message: "Paykey held for review"},
		{status: "active", reason: "ok", source: "system", message: "Paykey active"},
	},
	"charge": append(slices.Clip(webhookPaymentPath), webhookStatus{status: "reversed", reason: "insufficient_funds", source: "bank_decline", code: "R01", message: "Late ACH return R01"}),
	"payout": webhookPaymentPath,
}

// webhookScenario is one status change fire can deliver, named
// "<resource>.<status>" on the command line.
type webhookScenario struct {
	resource string
	status   string
}

// webhookScenarios are in lifecycle order, which is also the default
// delivery order.
var webhookScenarios = []webhookScenario{
	{resource: "paykey", status: "review"},
	{resource: "paykey", status: "active"},
	{resource: "charge", status: "paid"},
	{resource: "charge", status: "reversed"},
	{resource: "payout", status: "paid"},
}

func (s webhookScenario) name() string      { return s.resource + "." + s.status }
func (s webhookScenario) eventType() string { return s.resource + ".event.v1" }

// path is every status the resource has reached by this scenario, oldest
// first.
func (s webhookScenario) path() []webhookStatus {
	lifecycle := webhookLifecycles[s.resource]
	return lifecycle[:slices.IndexFunc(lifecycle, func(st webhookStatus) bool { return st.status == s.status })+1]
}

func webhookScenarioNames() []string {
	names := make([]string, len(webhookScenarios))
	for i, s := range webhookScenarios {
		names[i] = s.name()
	}
	return names
}

func selectWebhookScenarios(names []string) ([]webhookScenario, error) {
	if len(names) == 0 {
		return nil, fmt.Errorf("--event needs at least one of %s", strings.Join(webhookScenarioNames(), ", "))
	}
	selected := make([]webhookScenario, 0, len(names))
	for _, name := range names {
		i := slices.IndexFunc(webhookScenarios, func(s webhookScenario) bool { return s.name() == strings.TrimSpace(name) })
		if i < 0 {
			return nil, fmt.Errorf("unknown --event %q; choose from %s", name, strings.Join(webhookScenarioNames(), ", "))
		}
		selected = append(selected, webhookScenarios[i])
	}
	return selected, nil
}

// webhookEnvelope is one Straddle event as a webhook endpoint receives it.
// Field order follows the contract.
type webhookEnvelope struct {
	EventType string         `json:"event_type"`
	EventID   string         `json:"event_id"`
	AccountID string         `json:"account_id"`
	Data      map[string]any `json:"data"`
}

// webhookFixture is the account and resources one run's events describe, so
// charge.paid and charge.reversed are two changes to the same charge.
type webhookFixture struct {
	start      time.Time // changed_at of each resource's first status
	accountID  string
	customerID string
	paykeyID   string
	paykey     string
	chargeID   string
	payoutID   string
	fundingID  string
}

func newWebhookFixture(now time.Time) webhookFixture {
	return webhookFixture{
		start:      now.UTC().Truncate(time.Second).Add(-10 * time.Minute),
		accountID:  newWebhookUUID(),
		customerID: newWebhookUUID(),
		paykeyID:   newWebhookUUID(),
		paykey:     newWebhookPaykey(),
		chargeID:   newWebhookUUID(),
		payoutID:   newWebhookUUID(),
		fundingID:  newWebhookUUID(),
	}
}

// event builds a new event, with its own event_id, for the scenario.
func (f webhookFixture) event(s webhookScenario) webhookEnvelope {
	data := f.paymentData(s)
	if s.resource == "paykey" {
		data = f.paykeyData(s)
	}
	return webhookEnvelope{EventType: s.eventType(), EventID: newWebhookUUID(), AccountID: f.accountID, Data: data}
}

// changedAt is when a resource reached the status at position step of its
// lifecycle.
func (f webhookFixture) changedAt(step int) time.Time {
	return f.start.Add(time.Duration(step) * time.Minute)
}

func (f webhookFixture) paykeyData(s webhookScenario) map[string]any {
	path := s.path()
	current := len(path) - 1
	return map[string]any{
		"id":               f.paykeyID,
		"customer_id":      f.customerID,
		"label":            "Bank of America ****1234",
		"source":           "bank_account",
		"institution_name": "Bank of America",
		"status":           s.status,
		"status_details":   path[current].details(f.changedAt(current)),
		"expires_at":       nil,
		"created_at":       f.changedAt(0).Format(time.RFC3339),
		"updated_at":       f.changedAt(current).Format(time.RFC3339),
		"paykey":           f.paykey,
		"bank_data": map[string]any{
			"routing_number": "021000021",
			"account_number": "******1234",
			"account_type":   "checking",
		},
		"metadata": nil,
	}
}

func (f webhookFixture) paymentData(s webhookScenario) map[string]any {
	path := s.path()
	current := len(path) - 1
	history := make([]map[string]any, len(path))
	for i, st := range path {
		history[i] = st.details(f.changedAt(i))
		history[i]["status"] = st.status
	}
	data := map[string]any{
		"paykey":         f.paykey,
		"description":    "Straddle CLI test " + s.resource,
		"payment_rail":   "ach",
		"paykey_details": map[string]any{"id": f.paykeyID, "customer_id": f.customerID, "label": "Bank of America ****1234"},
		"customer_details": map[string]any{
			"id":            f.customerID,
			"name":          "Ada Lovelace",
			"email":         "ada@example.com",
			"phone":         "+12125550123",
			"customer_type": "individual",
		},
		"amount":         10000,
		"currency":       "USD",
		"payment_date":   f.start.Format(time.DateOnly),
		"consent_type":   "internet",
		"device":         map[string]any{"ip_address": "**.**.**.**"},
		"external_id":    nil,
		"created_at":     f.changedAt(0).Format(time.RFC3339),
		"updated_at":     f.changedAt(current).Format(time.RFC3339),
		"status":         s.status,
		"status_details": path[current].details(f.changedAt(current)),
		"status_history": history,
		"metadata":       nil,
		"funding_ids":    []string{f.fundingID},
		"is_resubmit":    false,
		"has_resubmit":   false,
	}
	if s.resource == "charge" {
		data["id"] = f.chargeID
		data["config"] = map[string]any{"balance_check": "enabled"}
		data["has_refund"] = false
	} else {
		data["id"] = f.payoutID
		data["config"] = map[string]any{}
		data["is_refund"] = false
	}
	return data
}

func newWebhookUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

func newWebhookPaykey() string {
	var b [32]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:4]) + ".02." + hex.EncodeToString(b[4:])
}

// webhookCheck is what one delivery tests about the receiver.
type webhookCheck string

const (
	checkDelivery         webhookCheck = "delivery"
	checkDuplicate        webhookCheck = "duplicate"
	checkInvalidSignature webhookCheck = "invalid_signature"
)

func (c webhookCheck) expect() string {
	if c == checkInvalidSignature {
		return "4xx"
	}
	return "2xx"
}

// judge reports whether the receiver's status meets the check and, when it
// does not, why. Redirects are never followed: Straddle counts a 3xx as a
// failed delivery.
func (c webhookCheck) judge(status int) (bool, string) {
	accepted := status >= 200 && status <= 299
	redirect := status >= 300 && status <= 399
	if c == checkInvalidSignature {
		switch {
		case status >= 400 && status <= 499:
			return true, ""
		case accepted:
			return false, "receiver accepted a tampered signature; it must reject it with 4xx"
		case redirect:
			return false, "redirect not followed; a tampered signature must be rejected with 4xx"
		}
		return false, fmt.Sprintf("want 4xx for a tampered signature, got %d", status)
	}
	switch {
	case accepted:
		return true, ""
	case redirect:
		return false, "redirect not followed; Straddle counts a 3xx as a failed delivery"
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return false, fmt.Sprintf("want 2xx, got %d; check that the receiver verifies with this endpoint's signing secret", status)
	case c == checkDuplicate:
		return false, fmt.Sprintf("want 2xx for a redelivered message, got %d; handle redeliveries idempotently", status)
	}
	return false, fmt.Sprintf("want 2xx, got %d", status)
}

// webhookEventRef identifies one event inside a delivery.
type webhookEventRef struct {
	Name      string `json:"name"`
	EventType string `json:"event_type"`
	EventID   string `json:"event_id"`
}

// webhookDelivery is one planned POST. Its body appears only in --dry-run
// output, which previews it.
type webhookDelivery struct {
	Check     webhookCheck      `json:"check"`
	WebhookID string            `json:"webhook_id"`
	Events    []webhookEventRef `json:"events"`
	Expect    string            `json:"expect"`
	body      []byte            // the exact bytes signed and sent
}

// planWebhookDeliveries builds every request a run sends, in order: each
// delivery followed by its redelivery when duplicate is set, then one new
// message with a tampered signature when invalidSignature is set.
func planWebhookDeliveries(format webhookFormat, scenarios []webhookScenario, duplicate, invalidSignature bool) ([]webhookDelivery, error) {
	fixture := newWebhookFixture(time.Now())
	var plan []webhookDelivery
	add := func(check webhookCheck, batch []webhookScenario) error {
		events := make([]webhookEnvelope, len(batch))
		refs := make([]webhookEventRef, len(batch))
		for i, s := range batch {
			events[i] = fixture.event(s)
			refs[i] = webhookEventRef{Name: s.name(), EventType: events[i].EventType, EventID: events[i].EventID}
		}
		body, err := format.body(events)
		if err != nil {
			return err
		}
		plan = append(plan, webhookDelivery{Check: check, WebhookID: newWebhookMessageID(), Events: refs, Expect: check.expect(), body: body})
		if duplicate && check == checkDelivery {
			redelivery := plan[len(plan)-1]
			redelivery.Check = checkDuplicate
			plan = append(plan, redelivery)
		}
		return nil
	}

	batches := [][]webhookScenario{scenarios}
	if !format.batch {
		batches = make([][]webhookScenario, len(scenarios))
		for i := range scenarios {
			batches[i] = scenarios[i : i+1]
		}
	}
	for _, batch := range batches {
		if err := add(checkDelivery, batch); err != nil {
			return nil, err
		}
	}
	if invalidSignature {
		if err := add(checkInvalidSignature, scenarios[:1]); err != nil {
			return nil, err
		}
	}
	return plan, nil
}

func newWebhookMessageID() string {
	return "msg_" + rand.Text()
}

// parseWebhookSecret turns an endpoint signing secret into its HMAC key.
// Errors never include the secret.
func parseWebhookSecret(raw string) ([]byte, error) {
	encoded := strings.TrimPrefix(strings.TrimSpace(raw), "whsec_")
	if encoded == "" {
		return nil, errors.New("is empty")
	}
	key, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, errors.New("is not a Standard Webhooks secret: after its optional whsec_ prefix it must be base64")
	}
	if len(key) == 0 {
		return nil, errors.New("is empty")
	}
	return key, nil
}

type webhookSecretOptions struct {
	fromStdin bool
	writeEnv  string
	force     bool
}

func (o *webhookSecretOptions) addFlags(cmd *cobra.Command) {
	cmd.Flags().BoolVar(&o.fromStdin, "secret-stdin", false, "Read the whsec_ signing secret from stdin instead of "+webhookSecretEnv)
	cmd.Flags().StringVar(&o.writeEnv, "write-env", "", "Save "+webhookSecretEnv+" to this env file (generate a secret if none is configured)")
	cmd.Flags().BoolVar(&o.force, "force", false, "Replace an existing signing secret in --write-env")
}

func (o webhookSecretOptions) prepare(stdin io.Reader) (string, []byte, error) {
	if o.force && o.writeEnv == "" {
		return "", nil, usageErr(errors.New("--force requires --write-env"))
	}
	const hint = "\nhint: copy the signing secret shown with your webhook endpoint in the Straddle dashboard, then export " + webhookSecretEnv + "=<secret> or pipe it to --secret-stdin"
	raw, source := os.Getenv(webhookSecretEnv), webhookSecretEnv
	if o.fromStdin {
		data, err := readWebhookSecretStdin(stdin)
		if err != nil {
			return "", nil, err
		}
		raw, source = data, "stdin"
	} else if strings.TrimSpace(raw) == "" {
		if o.writeEnv == "" {
			return "", nil, configErr(errors.New("no webhook signing secret configured" + hint + ", or generate one with --write-env <path>"))
		}
		raw = cliutil.GenerateWebhookSecret()
	}
	key, err := parseWebhookSecret(raw)
	if err != nil {
		return "", nil, configErr(fmt.Errorf("the signing secret from %s %w%s", source, err, hint))
	}
	return strings.TrimSpace(raw), key, nil
}

func (o webhookSecretOptions) writeEnvFile(raw string) error {
	if o.writeEnv == "" {
		return nil
	}
	if err := cliutil.WriteEnvSecret(o.writeEnv, webhookSecretEnv, raw, o.force); err != nil {
		return configErr(fmt.Errorf("--write-env: %w", err))
	}
	return nil
}

func (o webhookSecretOptions) resolve(stdin io.Reader, dryRun bool) ([]byte, error) {
	raw, key, err := o.prepare(stdin)
	if err != nil {
		return nil, err
	}
	if !dryRun {
		if err := o.writeEnvFile(raw); err != nil {
			return nil, err
		}
	}
	return key, nil
}

func readWebhookSecretStdin(stdin io.Reader) (string, error) {
	data, err := io.ReadAll(io.LimitReader(stdin, maxWebhookSecretBytes+1))
	if err != nil {
		return "", configErr(fmt.Errorf("reading the signing secret from stdin: %w", err))
	}
	if len(data) > maxWebhookSecretBytes {
		return "", configErr(fmt.Errorf("the signing secret from stdin exceeds %d bytes", maxWebhookSecretBytes))
	}
	return string(data), nil
}

// postSignedWebhook POSTs one raw event payload signed with Standard Webhooks
// headers; any non-2xx response is returned as an error.
func postSignedWebhook(ctx context.Context, httpClient *http.Client, targetURL string, key []byte, webhookID, product string, body []byte) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", client.UserAgent(Version(), product))
	webhookFormats[0].sign(req.Header, key, webhookID, body, false)
	resp, err := httpClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxWebhookResponseBytes))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return resp.StatusCode, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return resp.StatusCode, nil
}

func (f webhookFormat) sign(header http.Header, key []byte, id string, body []byte, tamper bool) {
	timestamp := time.Now().Unix()
	header.Set(f.idHeader, id)
	header.Set(f.timestampHeader, strconv.FormatInt(timestamp, 10))
	header.Set(f.signatureHeader, signWebhook(key, id, timestamp, body, tamper))
}

// signWebhook returns the signature header value for one attempt. tamper
// flips the MAC so the value keeps its v1,<base64> shape but cannot verify.
func signWebhook(key []byte, id string, timestamp int64, body []byte, tamper bool) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(id + "." + strconv.FormatInt(timestamp, 10) + "."))
	mac.Write(body)
	sum := mac.Sum(nil)
	if tamper {
		sum[0] ^= 0xff
	}
	return "v1," + base64.StdEncoding.EncodeToString(sum)
}

// webhookOutcome is one delivery and the receiver's answer to it.
type webhookOutcome struct {
	webhookDelivery
	Status    int    `json:"status"`
	LatencyMS int64  `json:"latency_ms"`
	Pass      bool   `json:"pass"`
	Error     string `json:"error,omitempty"`
}

type webhookSender struct {
	url    string
	format webhookFormat
	key    []byte
	http   *http.Client
}

// send POSTs one delivery, signed at the moment of the attempt as Straddle
// signs each retry, and judges the receiver's status.
func (s *webhookSender) send(ctx context.Context, d webhookDelivery) webhookOutcome {
	outcome := webhookOutcome{webhookDelivery: d}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.url, bytes.NewReader(d.body))
	if err != nil {
		outcome.Error = err.Error()
		return outcome
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", client.UserAgent(Version(), "webhook"))
	s.format.sign(req.Header, s.key, d.WebhookID, d.body, d.Check == checkInvalidSignature)
	start := time.Now()
	resp, err := s.http.Do(req)
	if err != nil {
		outcome.LatencyMS = time.Since(start).Milliseconds()
		outcome.Error = err.Error()
		return outcome
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxWebhookResponseBytes))
	_ = resp.Body.Close()
	outcome.LatencyMS = time.Since(start).Milliseconds()
	outcome.Status = resp.StatusCode
	outcome.Pass, outcome.Error = d.Check.judge(resp.StatusCode)
	return outcome
}

// webhookFireReport is the result of one run, as --json and --agent print it.
type webhookFireReport struct {
	OK         bool             `json:"ok"`
	URL        string           `json:"url"`
	Format     string           `json:"format"`
	Passed     int              `json:"passed"`
	Failed     int              `json:"failed"`
	Deliveries []webhookOutcome `json:"deliveries"`
}

type webhookFireOptions struct {
	events           []string
	format           string
	duplicate        bool
	invalidSignature bool
	secret           webhookSecretOptions
}

func newWebhookCmd(flags *rootFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "webhook",
		Short: "Test your webhook receiver with signed Straddle deliveries",
		RunE:  parentNoSubcommandRunE(flags),
	}
	cmd.AddCommand(newWebhookFireCmd(flags))
	cmd.AddCommand(newWebhookListenCmd(flags))
	return cmd
}

func newWebhookFireCmd(flags *rootFlags) *cobra.Command {
	var opts webhookFireOptions
	cmd := &cobra.Command{
		Use:   "fire <url>",
		Short: "Send signed Straddle webhook events to your receiver and check its answers",
		Long: `Fire sends realistic Straddle events to your webhook receiver, signed with
your endpoint's signing secret exactly as Straddle signs them, and checks each
answer. A delivery passes on 2xx; a redirect is not followed and fails, as it
does for Straddle.

Events: ` + strings.Join(webhookScenarioNames(), ", ") + `.
--event sends them in the order given. One run's events describe the same
account, customer, paykey, charge and payout, so a receiver sees lifecycle
transitions such as charge.paid then charge.reversed for one charge.

--format standard (default) sends one event per request with webhook-id,
webhook-timestamp and webhook-signature. --format fifo sends every event in
one ordered batch, {"data":[{"payload":<event>,"eventType":...}]}, with
svix-id, svix-timestamp and svix-signature.

--duplicate redelivers each message with the same message ID and event_id;
your receiver must accept it again with 2xx. --invalid-signature also sends a
new message with a wrong signature; your receiver must reject it with 4xx.

The signing secret (whsec_...) is read from STRADDLE_WEBHOOK_SECRET or, with
--secret-stdin, from standard input. It and the signatures are never printed.
--write-env .env saves the secret for your receiver and generates one if
none is configured. Use --force to replace an existing secret.
The URL must be https, or http on localhost, 127.0.0.1 or ::1.

Exits non-zero when any check fails.`,
		Example: `  # Every event, one request each, to a local handler
  export STRADDLE_WEBHOOK_SECRET=whsec_...
  straddle webhook fire http://localhost:3000/webhooks

  # A reversal after payment, redelivered, plus a forged delivery
  straddle webhook fire http://localhost:3000/webhooks --event charge.paid,charge.reversed --duplicate --invalid-signature

  # A FIFO endpoint, secret from a password manager, as JSON
  op read "op://Vault/Straddle/webhook-secret" | straddle webhook fire http://localhost:3000/fifo --format fifo --secret-stdin --json`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			target := args[0]
			if err := config.RequireSecureURL("the webhook URL", target); err != nil {
				return usageErr(err)
			}
			if u, err := url.Parse(target); err != nil || u.Host == "" {
				return usageErr(fmt.Errorf("the webhook URL %q must be an absolute http or https URL", target))
			}
			formatIndex := slices.IndexFunc(webhookFormats, func(f webhookFormat) bool { return f.name == opts.format })
			if formatIndex < 0 {
				return usageErr(fmt.Errorf("unknown --format %q; choose standard or fifo", opts.format))
			}
			format := webhookFormats[formatIndex]
			scenarios, err := selectWebhookScenarios(opts.events)
			if err != nil {
				return usageErr(err)
			}
			plan, err := planWebhookDeliveries(format, scenarios, opts.duplicate, opts.invalidSignature)
			if err != nil {
				return err
			}
			key, err := opts.secret.resolve(cmd.InOrStdin(), flags.dryRun)
			if err != nil {
				return err
			}
			asJSON := straddleWantsJSON(cmd, flags)
			if flags.dryRun {
				return printWebhookDryRun(cmd, flags, asJSON, target, format, plan)
			}

			sender := &webhookSender{
				url:    target,
				format: format,
				key:    key,
				http: &http.Client{
					Timeout: flags.timeout,
					// Straddle treats a 3xx as a failed delivery, so the
					// redirect itself is the receiver's answer.
					CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
				},
			}
			report := webhookFireReport{URL: target, Format: format.name, Deliveries: make([]webhookOutcome, 0, len(plan))}
			for _, delivery := range plan {
				outcome := sender.send(cmd.Context(), delivery)
				if outcome.Pass {
					report.Passed++
				} else {
					report.Failed++
				}
				report.Deliveries = append(report.Deliveries, outcome)
			}
			report.OK = report.Failed == 0

			if asJSON {
				if err := printWriteJSONFiltered(cmd.OutOrStdout(), report, flags); err != nil {
					return err
				}
			} else if err := printWebhookReport(cmd.OutOrStdout(), format, report); err != nil {
				return err
			}
			if !report.OK {
				return fmt.Errorf("webhook fire: %d of %d checks failed", report.Failed, len(report.Deliveries))
			}
			return nil
		},
	}
	cmd.Flags().StringSliceVar(&opts.events, "event", webhookScenarioNames(), "Events to send, in order; repeat or comma-separate (choose from "+strings.Join(webhookScenarioNames(), ", ")+")")
	cmd.Flags().StringVar(&opts.format, "format", "standard", "Endpoint type: standard (one event per request, webhook-* headers) or fifo (one ordered batch, svix-* headers)")
	cmd.Flags().BoolVar(&opts.duplicate, "duplicate", false, "Redeliver each message with the same message ID and event_id; the receiver must answer 2xx both times")
	cmd.Flags().BoolVar(&opts.invalidSignature, "invalid-signature", false, "Also send a new message with a tampered signature; the receiver must reject it with 4xx")
	opts.secret.addFlags(cmd)
	return cmd
}

func printWebhookReport(w io.Writer, format webhookFormat, report webhookFireReport) error {
	fmt.Fprintf(w, "POST %s (%s: %s)\n", report.URL, format.name, strings.Join(format.headers(), ", "))
	tw := tabwriter.NewWriter(w, 2, 4, 2, ' ', 0)
	for _, o := range report.Deliveries {
		verdict := green("PASS")
		if !o.Pass {
			verdict = red("FAIL")
		}
		names := make([]string, len(o.Events))
		for i, e := range o.Events {
			names[i] = e.Name
		}
		status := "-"
		if o.Status != 0 {
			status = strconv.Itoa(o.Status)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%dms", verdict, o.Check, strings.Join(names, ","), status, o.LatencyMS)
		if o.Error != "" {
			fmt.Fprintf(tw, "\t%s", o.Error)
		}
		fmt.Fprintln(tw)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	_, err := fmt.Fprintf(w, "%d of %d checks passed\n", report.Passed, len(report.Deliveries))
	return err
}

// printWebhookDryRun describes the requests fire would send without sending
// any. Signatures depend on the send time and are shown only as a mask.
func printWebhookDryRun(cmd *cobra.Command, flags *rootFlags, asJSON bool, target string, format webhookFormat, plan []webhookDelivery) error {
	type plannedDelivery struct {
		webhookDelivery
		Body json.RawMessage `json:"body"`
	}
	planned := make([]plannedDelivery, len(plan))
	warn := cmd.ErrOrStderr()
	for i, d := range plan {
		planned[i] = plannedDelivery{webhookDelivery: d, Body: d.body}
		fmt.Fprintf(warn, "POST %s (%s, expect %s)\n  %s: %s\n  %s: <unix time at send>\n  %s: v1,****\n  %s\n",
			target, d.Check, d.Expect, format.idHeader, d.WebhookID, format.timestampHeader, format.signatureHeader, d.body)
	}
	fmt.Fprintf(warn, "\n(dry run - no request sent)\n")
	if !asJSON {
		return nil
	}
	return printJSONFiltered(cmd.OutOrStdout(), struct {
		DryRun     bool              `json:"dry_run"`
		URL        string            `json:"url"`
		Format     string            `json:"format"`
		Headers    []string          `json:"headers"`
		Deliveries []plannedDelivery `json:"deliveries"`
	}{true, target, format.name, format.headers(), planned}, flags)
}
