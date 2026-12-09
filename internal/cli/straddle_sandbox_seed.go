// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"time"

	"github.com/spf13/cobra"

	"github.com/straddle-build/straddle-cli/internal/client"
	"github.com/straddle-build/straddle-cli/internal/straddleacct"
)

const defaultSeedKey = "default"

// The key becomes part of every external_id and customer email, so it is
// limited to characters both accept. 32 characters keep the longest
// email local part within the 64 characters RFC 5321 allows.
var seedKeyPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

// seedResource is one Straddle resource seed creates: where to look for an
// existing fixture and where to create a missing one.
type seedResource struct {
	kind       string
	listPath   string
	createPath string
}

var (
	seedCustomer = seedResource{kind: "customer", listPath: "/v1/customers", createPath: "/v1/customers"}
	seedPaykey   = seedResource{kind: "paykey", listPath: "/v1/paykeys", createPath: "/v1/bridge/bank_account"}
	seedCharge   = seedResource{kind: "charge", listPath: "/v1/payments", createPath: "/v1/charges"}
	seedPayout   = seedResource{kind: "payout", listPath: "/v1/payments", createPath: "/v1/payouts"}
)

// Reserved values: 192.0.2.0/24 is TEST-NET-1, 555-01xx phone numbers are
// for fiction, and 021000021 with account 123456789 is the Sandbox test bank.
const (
	seedDeviceIP      = "192.0.2.1"
	seedRevealPath    = "/v1/paykeys/{id}/reveal"
	seedRoutingNumber = "021000021"
)

const (
	seedStateCreated = "created"
	seedStateReused  = "reused"
	seedStateDryRun  = "dry_run"
)

// seededFixture reports one fixture: the external_id a re-run finds it by,
// what the API holds for it, and whether this run created or reused it.
type seededFixture struct {
	Name           string `json:"name"`
	Resource       string `json:"resource"`
	SandboxOutcome string `json:"sandbox_outcome"`
	ExternalID     string `json:"external_id"`
	ID             string `json:"id"`
	Status         string `json:"status"`
	State          string `json:"state"`
}

type seedReport struct {
	SeedKey     string          `json:"seed_key"`
	Environment string          `json:"environment"`
	Fixtures    []seededFixture `json:"fixtures"`
	NextSteps   []string        `json:"next_steps"`
}

// seedItem is the part of a customer, paykey or payment that seed reads.
// Paykey is the token charges and payouts are created against.
type seedItem struct {
	ID         string `json:"id"`
	ExternalID string `json:"external_id"`
	Status     string `json:"status"`
	Paykey     string `json:"paykey"`
}

type sandboxSeeder struct {
	client      *client.Client
	seedKey     string
	paymentDate string
	dryRun      bool
	// headers holds the Straddle-Account-Id header for each "METHOD /path"
	// that takes one, resolved before the first request.
	headers  map[string]map[string]string
	fixtures []seededFixture
}

func newSandboxSeedCmd(flags *rootFlags) *cobra.Command {
	var seedKey string
	cmd := &cobra.Command{
		Use:   "seed",
		Short: "Create deterministic Sandbox customers, paykeys, charges and a payout",
		Long: "Create a fixed set of Sandbox fixtures so sync, pipeline, returns, reconcile\n" +
			"and review-queue have data to show:\n\n" +
			"  customer_verified  customer, sandbox_outcome verified\n" +
			"  customer_review    customer, sandbox_outcome review\n" +
			"  paykey_active      paykey for customer_verified, sandbox_outcome active\n" +
			"  paykey_rejected    paykey for customer_verified, sandbox_outcome rejected\n" +
			"  charge_paid        charge on paykey_active, sandbox_outcome paid\n" +
			"  charge_returned    charge on paykey_active, sandbox_outcome\n" +
			"                     failed_insufficient_funds (R01, keeps the paykey active)\n" +
			"  payout_paid        payout on paykey_active, sandbox_outcome paid\n\n" +
			"Sandbox moves new payments to their outcomes asynchronously, usually within\n" +
			"1-2 minutes. Run seed again to see their current statuses.\n\n" +
			"Every fixture's external_id comes from --seed-key. Running seed again with\n" +
			"the same key finds the existing fixtures by external_id and reuses them, so\n" +
			"it never creates duplicates, with or without --idempotent. A run that stops\n" +
			"partway resumes where it stopped.\n\n" +
			"Platforms follow the Straddle-Account-Id rules of their integration type:\n" +
			"charges and payouts need an embedded account (--account or use-account).\n\n" +
			"seed only writes to Sandbox (sandbox.straddle.com) or a local test server.\n" +
			"It refuses production and every other host, and --yes cannot override that.",
		Example: "  straddle sandbox seed\n" +
			"  straddle sandbox seed --seed-key demo --agent",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if !seedKeyPattern.MatchString(seedKey) {
				return usageErr(fmt.Errorf("--seed-key must be 1-32 lowercase letters, digits or hyphens, starting with a letter or digit (got %q)", seedKey))
			}
			c, err := flags.newClient()
			if err != nil {
				return err
			}
			// The destination the client will send to, resolved the same
			// way as the local store scope. Nothing has been sent yet.
			scope, err := storeScopeFor(cmd.Context(), c.BaseURL, c.Config.EffectiveTemplateVars())
			if err != nil {
				return err
			}
			destination, err := url.Parse(scope.Environment)
			if err != nil {
				return configErr(err)
			}
			if err := sandboxOnly(destination); err != nil {
				return err
			}
			guardSandboxClient(c)

			platform, err := platformContext(cmd.Context())
			if err != nil {
				return err
			}
			headers, err := seedAccountHeaders(cmd, platform.IntegrationType, scope.Account)
			if err != nil {
				return err
			}

			seeder := &sandboxSeeder{
				client:  c,
				seedKey: seedKey,
				// A UTC date is never earlier than the date at Straddle in
				// any US time zone, so the API never sees a past date.
				paymentDate: time.Now().UTC().Format(time.DateOnly),
				dryRun:      flags.dryRun,
				headers:     headers,
			}
			if err := seeder.run(); err != nil {
				return err
			}
			report := seedReport{
				SeedKey:     seedKey,
				Environment: scope.Environment,
				Fixtures:    seeder.fixtures,
				NextSteps:   seedNextSteps(cmd, flags),
			}
			if straddleWantsJSON(cmd, flags) {
				return printWriteJSONFiltered(cmd.OutOrStdout(), report, flags)
			}
			return printSeedReport(cmd, flags, report)
		},
	}
	cmd.Flags().StringVar(&seedKey, "seed-key", defaultSeedKey, "Key that names this fixture set; re-running with the same key reuses its fixtures")
	// Like sync, seed sends several operations with different account
	// policies, so it takes --account as its context and resolves the
	// Straddle-Account-Id header per request instead of once per command.
	return markStoreScoped(cmd)
}

// sandboxOnly refuses any destination that is not Sandbox or a loopback
// test server. Unlike production write consent, --yes cannot lift it.
func sandboxOnly(target *url.URL) error {
	if !requiresProductionConsent(target) {
		return nil
	}
	return usageErr(fmt.Errorf("sandbox seed only writes to Sandbox, but the API destination is %s://%s; "+
		"point the CLI at https://sandbox.straddle.com (check STRADDLE_BASE_URL, STRADDLE_ENVIRONMENT and base_url in your config). "+
		"--yes does not override this", target.Scheme, target.Host))
}

// guardSandboxClient applies sandboxOnly to every write the client sends
// and to every redirect it would follow, so a Sandbox response cannot move
// a request anywhere else. Lookups decide whether a fixture is created, so
// they must come from the API, never from the response cache.
func guardSandboxClient(c *client.Client) {
	c.NoCache = true
	c.ConfirmWrite = func(_, targetURL string) error {
		target, err := url.Parse(targetURL)
		if err != nil {
			return fmt.Errorf("parsing write target: %w", err)
		}
		return sandboxOnly(target)
	}
	checkRedirect := c.HTTPClient.CheckRedirect
	c.HTTPClient.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if err := sandboxOnly(req.URL); err != nil {
			return client.NonRetryable(err)
		}
		return checkRedirect(req, via)
	}
}

// seedAccountHeaders resolves the Straddle-Account-Id policy for every
// operation seed can send, so a missing account fails before any request.
func seedAccountHeaders(cmd *cobra.Command, integrationType, account string) (map[string]map[string]string, error) {
	headers := map[string]map[string]string{}
	for _, op := range []struct{ method, path string }{
		{http.MethodGet, seedCustomer.listPath}, {http.MethodPost, seedCustomer.createPath},
		{http.MethodGet, seedPaykey.listPath}, {http.MethodPost, seedPaykey.createPath},
		{http.MethodGet, seedRevealPath}, {http.MethodGet, seedCharge.listPath},
		{http.MethodPost, seedCharge.createPath}, {http.MethodPost, seedPayout.createPath},
	} {
		decision := straddleacct.Classify(op.path, op.method, integrationType, acceptsAccountHeader(op.path, op.method))
		value, send, err := straddleacct.Resolve(decision, "", false, account)
		if err != nil {
			return nil, accountPolicyErr(cmd, err)
		}
		if send {
			headers[op.method+" "+op.path] = map[string]string{straddleacct.Header: value}
		}
	}
	return headers, nil
}

func (s *sandboxSeeder) run() error {
	verified, err := s.ensureCustomer("customer_verified", "verified", "Sandbox Seed Verified", "+12025550101")
	if err != nil {
		return err
	}
	if _, err := s.ensureCustomer("customer_review", "review", "Sandbox Seed Review", "+12025550102"); err != nil {
		return err
	}
	active, err := s.ensurePaykey("paykey_active", "active", verified.ID, "123456789")
	if err != nil {
		return err
	}
	// A dedicated account number keeps the rejected paykey from sharing a
	// bank account with the active one the payments use.
	if _, err := s.ensurePaykey("paykey_rejected", "rejected", verified.ID, "987654321"); err != nil {
		return err
	}
	for _, payment := range []struct {
		name     string
		resource seedResource
		outcome  string
		amount   int
	}{
		{"charge_paid", seedCharge, "paid", 10000},
		{"charge_returned", seedCharge, "failed_insufficient_funds", 2500},
		{"payout_paid", seedPayout, "paid", 5000},
	} {
		if err := s.ensurePayment(payment.name, payment.resource, payment.outcome, payment.amount, &active); err != nil {
			return err
		}
	}
	return nil
}

func (s *sandboxSeeder) ensureCustomer(name, outcome, customerName, phone string) (seedItem, error) {
	externalID := s.externalID(name)
	return s.ensure(name, seedCustomer, outcome, map[string]string{"external_id": externalID}, map[string]any{
		"name":   customerName,
		"type":   "individual",
		"email":  externalID + "@example.com",
		"phone":  phone,
		"device": map[string]any{"ip_address": seedDeviceIP},
		"config": map[string]any{"sandbox_outcome": outcome},
	})
}

func (s *sandboxSeeder) ensurePaykey(name, outcome, customerID, accountNumber string) (seedItem, error) {
	return s.ensure(name, seedPaykey, outcome, map[string]string{"customer_id": customerID}, map[string]any{
		"customer_id":    customerID,
		"routing_number": seedRoutingNumber,
		"account_number": accountNumber,
		"account_type":   "checking",
		"config":         map[string]any{"sandbox_outcome": outcome},
	})
}

func (s *sandboxSeeder) ensurePayment(name string, resource seedResource, outcome string, amount int, active *seedItem) error {
	if _, found, err := s.reuse(name, resource, outcome, map[string]string{"external_id": s.externalID(name)}); err != nil || found {
		return err
	}
	if active.Paykey == "" && !s.dryRun {
		raw, err := s.client.GetWithHeaders("/v1/paykeys/"+url.PathEscape(active.ID)+"/reveal", nil, s.headers["GET "+seedRevealPath])
		if err != nil {
			return seedStepErr(name, err)
		}
		var revealed struct {
			Data seedItem `json:"data"`
		}
		if err := json.Unmarshal(raw, &revealed); err != nil || revealed.Data.Paykey == "" {
			return seedStepErr(name, errors.New("paykey reveal response has no usable data.paykey"))
		}
		active.Paykey = revealed.Data.Paykey
	}
	body := map[string]any{
		"paykey":       active.Paykey,
		"amount":       amount,
		"currency":     "USD",
		"description":  "Sandbox seed " + name,
		"payment_date": s.paymentDate,
		"device":       map[string]any{"ip_address": seedDeviceIP},
		"config":       map[string]any{"sandbox_outcome": outcome},
	}
	if resource == seedCharge {
		body["consent_type"] = "internet"
		body["config"] = map[string]any{"balance_check": "disabled", "sandbox_outcome": outcome}
	}
	_, err := s.create(name, resource, outcome, body)
	return err
}

// ensure reuses the fixture whose external_id the lookup returns, or
// creates it. Every create goes through the client, which sends one
// Idempotency-Key for all of its retries.
func (s *sandboxSeeder) ensure(name string, resource seedResource, outcome string, lookup map[string]string, body map[string]any) (seedItem, error) {
	if item, found, err := s.reuse(name, resource, outcome, lookup); err != nil || found {
		return item, err
	}
	return s.create(name, resource, outcome, body)
}

func (s *sandboxSeeder) reuse(name string, resource seedResource, outcome string, lookup map[string]string) (seedItem, bool, error) {
	externalID := s.externalID(name)
	raw, err := s.client.GetWithHeaders(resource.listPath, lookup, s.headers[http.MethodGet+" "+resource.listPath])
	if err != nil {
		return seedItem{}, false, seedStepErr(name, err)
	}
	var page struct {
		Data []seedItem `json:"data"`
	}
	if err := json.Unmarshal(raw, &page); err != nil {
		return seedItem{}, false, seedStepErr(name, fmt.Errorf("decoding GET %s response: %w", resource.listPath, err))
	}
	for _, item := range page.Data {
		if item.ExternalID == externalID {
			s.record(name, resource, outcome, externalID, item, seedStateReused)
			item.Paykey = "" // List responses mask this value; it cannot authorize a payment.
			return item, true, nil
		}
	}
	return seedItem{}, false, nil
}

func (s *sandboxSeeder) create(name string, resource seedResource, outcome string, body map[string]any) (seedItem, error) {
	externalID := s.externalID(name)

	body["external_id"] = externalID
	raw, _, err := s.client.PostWithHeaders(resource.createPath, body, s.headers[http.MethodPost+" "+resource.createPath])
	if err != nil {
		return seedItem{}, seedStepErr(name, err)
	}
	if s.dryRun {
		s.record(name, resource, outcome, externalID, seedItem{}, seedStateDryRun)
		// Later previews show which fixture they would reference.
		return seedItem{ID: "<" + name + ".id>", Paykey: "<" + name + ".paykey>"}, nil
	}
	var created struct {
		Data seedItem `json:"data"`
	}
	if err := json.Unmarshal(raw, &created); err != nil {
		return seedItem{}, seedStepErr(name, fmt.Errorf("decoding POST %s response: %w", resource.createPath, err))
	}
	if created.Data.ID == "" {
		return seedItem{}, seedStepErr(name, fmt.Errorf("POST %s response has no data.id", resource.createPath))
	}
	s.record(name, resource, outcome, externalID, created.Data, seedStateCreated)
	return created.Data, nil
}

func (s *sandboxSeeder) externalID(name string) string {
	return "straddle-seed-" + s.seedKey + "-" + name
}

func (s *sandboxSeeder) record(name string, resource seedResource, outcome, externalID string, item seedItem, state string) {
	s.fixtures = append(s.fixtures, seededFixture{
		Name:           name,
		Resource:       resource.kind,
		SandboxOutcome: outcome,
		ExternalID:     externalID,
		ID:             item.ID,
		Status:         item.Status,
		State:          state,
	})
}

// seedStepErr names the fixture a request failed for. Errors already
// classified, such as the Sandbox-only refusal, keep their exit code.
func seedStepErr(name string, err error) error {
	var classified *cliError
	if errors.As(err, &classified) {
		return err
	}
	return classifyAPIError(fmt.Errorf("seeding %s: %w", name, err), nil)
}

// seedNextSteps lists commands that read the seeded data. An explicit
// --account is carried over so they read the same account's data.
func seedNextSteps(cmd *cobra.Command, flags *rootFlags) []string {
	suffix := ""
	if cmd.Flags().Changed("account") && flags.straddleAccount != "" {
		suffix = " --account " + flags.straddleAccount
	}
	steps := []string{"sync", "pipeline", "returns", "reconcile", "review-queue"}
	for i, step := range steps {
		steps[i] = "straddle " + step + suffix
	}
	return steps
}

func printSeedReport(cmd *cobra.Command, flags *rootFlags, report seedReport) error {
	w := cmd.OutOrStdout()
	fmt.Fprintf(w, "Sandbox fixtures for seed key %q at %s:\n\n", report.SeedKey, report.Environment)
	rows := make([][]string, 0, len(report.Fixtures))
	for _, f := range report.Fixtures {
		rows = append(rows, []string{f.Name, f.SandboxOutcome, f.State, f.Status, f.ID})
	}
	if err := flags.printTable(cmd, []string{"FIXTURE", "OUTCOME", "STATE", "STATUS", "ID"}, rows); err != nil {
		return err
	}
	fmt.Fprintln(w, "\nSandbox moves new payments to their outcomes asynchronously, usually within 1-2 minutes.")
	fmt.Fprintln(w, "STATUS is each fixture's status now; run seed again later to see updated statuses.")
	fmt.Fprintln(w, "reconcile matches payments to funding events. To simulate one, run")
	fmt.Fprintln(w, "'straddle funding-events create --funding-event-job-type charges'; it applies to the whole account.")
	fmt.Fprintln(w, "\nNext steps:")
	for _, step := range report.NextSteps {
		fmt.Fprintf(w, "  %s\n", step)
	}
	return nil
}
