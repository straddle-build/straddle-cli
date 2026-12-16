// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.
//
// Novel-feature support for the Straddle CLI. Provides the local-store record
// types, loaders, status helpers, and output plumbing shared by the reconcile,
// pipeline, returns, review-queue, cashflow, and expiring commands. All data is
// read from the SQLite store populated by `sync`; nothing here calls the API.
package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"runtime"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/straddle-build/straddle-cli/internal/store"
)

// straddleStatusDetails mirrors the status_details object Straddle attaches to
// payments and paykeys. Reason/code carry the ACH return semantics (R01, R02,
// R05, ...) the returns command ranks.
type straddleStatusDetails struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Reason  string `json:"reason"`
	Source  string `json:"source"`
}

// straddleCustomerRef is the customer_details sub-object embedded on payments.
type straddleCustomerRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// straddlePayment is the subset of PaymentSummaryV1 the analytics commands use.
// The payments table (populated by `sync` from GET /v1/payments) is the unified
// source for both charges and payouts; payment_type distinguishes them.
type straddlePayment struct {
	ID              string                `json:"id"`
	PaymentType     string                `json:"payment_type"` // "charge" or "payout"
	Status          string                `json:"status"`
	Amount          int64                 `json:"amount"` // cents
	Currency        string                `json:"currency"`
	Paykey          string                `json:"paykey"`
	ExternalID      string                `json:"external_id"`
	CreatedAt       string                `json:"created_at"`
	PaymentDate     string                `json:"payment_date"`
	FundingID       string                `json:"funding_id"`
	FundingIDs      []string              `json:"funding_ids"`
	StatusDetails   straddleStatusDetails `json:"status_details"`
	CustomerDetails straddleCustomerRef   `json:"customer_details"`
}

// settled reports whether this payment has been tied to a funding event.
func (p straddlePayment) settled() bool {
	return p.FundingID != "" || len(p.FundingIDs) > 0
}

// fundingRefs returns the distinct funding-event ids this payment references.
// Deduped so a payment is never counted twice within the same funding event
// (e.g. when FundingID duplicates an entry in FundingIDs).
func (p straddlePayment) fundingRefs() []string {
	seen := map[string]bool{}
	var refs []string
	for _, id := range p.FundingIDs {
		if id != "" && !seen[id] {
			seen[id] = true
			refs = append(refs, id)
		}
	}
	if p.FundingID != "" && !seen[p.FundingID] {
		refs = append(refs, p.FundingID)
	}
	return refs
}

type straddlePaykey struct {
	ID              string                `json:"id"`
	Status          string                `json:"status"`
	CustomerID      string                `json:"customer_id"`
	ExpiresAt       string                `json:"expires_at"`
	CreatedAt       string                `json:"created_at"`
	UnblockEligible bool                  `json:"unblock_eligible"`
	Label           string                `json:"label"`
	InstitutionName string                `json:"institution_name"`
	StatusDetails   straddleStatusDetails `json:"status_details"`
}

type straddleCustomer struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Email     string `json:"email"`
	Status    string `json:"status"`
	Type      string `json:"type"`
	CreatedAt string `json:"created_at"`
}

type straddleFundingEvent struct {
	ID           string `json:"id"`
	Amount       int64  `json:"amount"`
	Direction    string `json:"direction"`
	Status       string `json:"status"`
	PaymentCount int    `json:"payment_count"`
	CreatedAt    string `json:"created_at"`
	TransferDate string `json:"transfer_date"`
}

// openStraddleStore opens the local SQLite store, returning an actionable error
// pointing at `sync` when it cannot be opened.
func openStraddleStore(cmd *cobra.Command, dbPath string) (*store.Store, error) {
	if dbPath == "" {
		dbPath = defaultDBPath("straddle")
	}
	db, err := openScopedStore(cmd.Context(), dbPath)
	if err != nil {
		return nil, fmt.Errorf("opening local database: %w\nRun 'straddle sync' first.", err)
	}
	return db, nil
}

type analyticsScope struct {
	Profile         *string `json:"profile"`
	Environment     *string `json:"environment"`
	IntegrationType *string `json:"integration_type"`
	ActingAccount   *string `json:"acting_account"`
}

type analyticsResourceSync struct {
	Resource     string           `json:"resource"`
	LastSyncedAt *string          `json:"last_synced_at"`
	Status       store.SyncStatus `json:"status"`
	Complete     bool             `json:"complete"`
	TotalCount   int              `json:"total_count"`
	Reason       string           `json:"reason,omitempty"`
	Detail       string           `json:"detail,omitempty"`
}

type analyticsProvenance struct {
	Source              string                  `json:"source"`
	Scope               analyticsScope          `json:"scope"`
	Complete            bool                    `json:"complete"`
	IncompleteReasons   []string                `json:"incomplete_reasons,omitempty"`
	Resources           []analyticsResourceSync `json:"resources"`
	DependentErrors     []analyticsResourceSync `json:"dependent_errors,omitempty"`
	HiddenLegacyRecords int                     `json:"hidden_legacy_records,omitempty"`
	Warnings            []string                `json:"warnings,omitempty"`
}

func loadAnalyticsProvenance(cmd *cobra.Command, flags *rootFlags, db *store.Store, resources ...string) (analyticsProvenance, error) {
	var p analyticsProvenance
	platform, err := platformContext(cmd.Context())
	if err != nil {
		return p, err
	}
	scope := db.Scope()
	p.Source = "local"
	p.Scope.Environment = &scope.Environment
	if flags.profileName != "" {
		p.Scope.Profile = &flags.profileName
	}
	if platform.IntegrationType != "" {
		p.Scope.IntegrationType = &platform.IntegrationType
	}
	if scope.Account != "" {
		p.Scope.ActingAccount = &scope.Account
	}
	p.HiddenLegacyRecords, err = db.HiddenLegacyCount()
	if err != nil {
		return p, fmt.Errorf("counting hidden legacy records: %w", err)
	}
	if p.HiddenLegacyRecords > 0 {
		p.Warnings = append(p.Warnings, fmt.Sprintf("Excluded %d hidden legacy records from before account scoping.", p.HiddenLegacyRecords))
	}
	states, err := db.SyncStates()
	if err != nil {
		return p, fmt.Errorf("reading sync history: %w", err)
	}
	byName := make(map[string]store.SyncState, len(states))
	for _, state := range states {
		if state.ResourceType == "funding-events" {
			state.ResourceType = "funding_events"
		}
		old, ok := byName[state.ResourceType]
		// A failed first attempt has no timestamp to compare with the other alias.
		if !ok || preferSyncState(state, old) {
			byName[state.ResourceType] = state
		}
	}
	for _, name := range resources {
		state, ok := byName[name]
		if !ok {
			state = store.SyncState{ResourceType: name, Status: store.SyncStatusNeverSynced, Reason: "never_synced"}
		}
		p.Resources = append(p.Resources, p.resourceSync(state))
	}
	for _, dep := range dependentResourceDefs() {
		if state, ok := byName[dep.Name]; ok && state.Status != store.SyncStatusComplete {
			p.DependentErrors = append(p.DependentErrors, p.resourceSync(state))
		}
	}
	p.Complete = len(p.IncompleteReasons) == 0
	return p, nil
}

func preferSyncState(candidate, previous store.SyncState) bool {
	a, b := candidate.LastSyncedAt, previous.LastSyncedAt
	if a.Valid && b.Valid && !a.Time.Equal(b.Time) {
		return a.Time.After(b.Time)
	}
	return previous.Status == store.SyncStatusComplete && candidate.Status != store.SyncStatusComplete
}

func (p *analyticsProvenance) resourceSync(state store.SyncState) analyticsResourceSync {
	r := analyticsResourceSync{Resource: state.ResourceType, Status: state.Status, Complete: state.Status == store.SyncStatusComplete,
		TotalCount: state.TotalCount, Reason: state.Reason, Detail: state.ErrorDetail}
	if state.LastSyncedAt.Valid {
		stamp := state.LastSyncedAt.Time.UTC().Format(time.RFC3339)
		r.LastSyncedAt = &stamp
	}
	if !r.Complete {
		reason := string(r.Status)
		if r.Reason != "" {
			reason = r.Reason
		}
		p.IncompleteReasons = append(p.IncompleteReasons, r.Resource+": "+reason)
		if r.Status == store.SyncStatusNeverSynced {
			p.Warnings = append(p.Warnings, fmt.Sprintf("No sync recorded for %s.", r.Resource))
		} else {
			p.Warnings = append(p.Warnings, fmt.Sprintf("%s sync: %s (%s).", r.Resource, r.Status, reason))
		}
	}
	return r
}

// print writes the human provenance block. dbPath is the report's --db value
// ("" for the default database); the refresh hint repeats it.
func (p analyticsProvenance) print(w io.Writer, dbPath string) {
	value := func(s *string) string {
		if s == nil {
			return "none"
		}
		return *s
	}
	fmt.Fprintf(w, "Local scope: profile=%s environment=%s integration_type=%s acting_account=%s\n",
		value(p.Scope.Profile), value(p.Scope.Environment), value(p.Scope.IntegrationType), value(p.Scope.ActingAccount))
	for _, rows := range [][]analyticsResourceSync{p.Resources, p.DependentErrors} {
		for _, r := range rows {
			fmt.Fprintf(w, "  %s status=%s last_synced_at=%s\n", r.Resource, r.Status, value(r.LastSyncedAt))
		}
	}
	if !p.Complete {
		fmt.Fprintf(w, "WARNING: Incomplete sync. These are partial totals. To refresh all pages, run: %s\n", p.refreshCommand(dbPath))
	}
	for _, warning := range p.Warnings {
		fmt.Fprintln(w, "Warning:", warning)
	}
	fmt.Fprintln(w)
}

// refreshCommand is the sync invocation that refills the scope this report
// read. A bare `straddle sync` resolves the default profile, the sticky
// account and the default database, which can be a different scope.
func (p analyticsProvenance) refreshCommand(dbPath string) string {
	windows := runtime.GOOS == "windows"
	command := "straddle sync --full --max-pages 0"
	if p.Scope.Profile != nil {
		command += " --profile " + shellWord(*p.Scope.Profile, windows)
	}
	if p.Scope.ActingAccount != nil {
		command += " --account " + shellWord(*p.Scope.ActingAccount, windows)
	}
	if dbPath != "" {
		command += " --db " + shellWord(dbPath, windows)
	}
	return command
}

// shellWord returns s as one pasteable command-line word, quoted only when it
// holds anything beyond plain path characters. POSIX shells get single
// quotes. Windows gets double quotes, which cmd.exe and PowerShell both
// accept for the usual case of a path with spaces, and keeps backslashes
// bare because they are path separators there.
func shellWord(s string, windows bool) string {
	plain := "@%+=:,./_-"
	if windows {
		plain = `@+=:,./_-\`
	}
	isPlain := func(r rune) bool {
		return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune(plain, r)
	}
	if s != "" && strings.IndexFunc(s, func(r rune) bool { return !isPlain(r) }) < 0 {
		return s
	}
	if windows {
		return `"` + s + `"`
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// straddleScanJSON streams the id and data of every row in a typed table
// within the store's scope.
func straddleScanJSON(ctx context.Context, db *store.Store, table string, fn func(id string, data []byte)) error {
	return db.ScanTable(ctx, table, fn)
}

func loadStraddlePayments(ctx context.Context, db *store.Store) ([]straddlePayment, error) {
	var out []straddlePayment
	err := straddleScanJSON(ctx, db, "payments", func(id string, data []byte) {
		var p straddlePayment
		if json.Unmarshal(data, &p) != nil {
			return
		}
		if p.ID == "" {
			p.ID = id
		}
		out = append(out, p)
	})
	return out, err
}

func loadStraddlePaykeys(ctx context.Context, db *store.Store) ([]straddlePaykey, error) {
	var out []straddlePaykey
	err := straddleScanJSON(ctx, db, "paykeys", func(id string, data []byte) {
		var p straddlePaykey
		if json.Unmarshal(data, &p) != nil {
			return
		}
		if p.ID == "" {
			p.ID = id
		}
		out = append(out, p)
	})
	return out, err
}

func loadStraddleCustomers(ctx context.Context, db *store.Store) ([]straddleCustomer, error) {
	var out []straddleCustomer
	err := straddleScanJSON(ctx, db, "customers", func(id string, data []byte) {
		var c straddleCustomer
		if json.Unmarshal(data, &c) != nil {
			return
		}
		if c.ID == "" {
			c.ID = id
		}
		out = append(out, c)
	})
	return out, err
}

func loadStraddleFundingEvents(ctx context.Context, db *store.Store) ([]straddleFundingEvent, error) {
	var out []straddleFundingEvent
	err := straddleScanJSON(ctx, db, "funding_events", func(id string, data []byte) {
		var f straddleFundingEvent
		if json.Unmarshal(data, &f) != nil {
			return
		}
		if f.ID == "" {
			f.ID = id
		}
		out = append(out, f)
	})
	return out, err
}

// Payment lifecycle helpers, grounded in Straddle's documented status machine:
// created -> validating -> scheduled -> pending -> paid -> reversed, with
// on_hold -> released/cancelled. Once a payment reaches pending it is locked.
var straddleCancelableStatuses = map[string]bool{
	"created":   true,
	"scheduled": true,
	"on_hold":   true,
}

// isCancelableStatus reports whether a payment in this status can still be
// held, released, or cancelled. Anything from pending onward is locked.
func isCancelableStatus(status string) bool {
	return straddleCancelableStatuses[status]
}

var straddleReturnStatuses = map[string]bool{
	"failed":   true,
	"reversed": true,
}

// isReturnStatus reports whether a payment failed before funding or reversed
// after funding (the ACH-return outcomes the returns command analyzes).
func isReturnStatus(status string) bool {
	return straddleReturnStatuses[status]
}

// parseStraddleTime parses the RFC3339 timestamps Straddle returns. ok is false
// for empty or unparseable values so callers can treat them as "unknown".
func parseStraddleTime(s string) (t time.Time, ok bool) {
	if s == "" {
		return time.Time{}, false
	}
	// Straddle is inconsistent: some fields carry a zone (created_at:
	// "2026-02-13T06:34:00.168Z"), others omit it (created_at:
	// "2026-02-13T06:38:39"). Try zoned layouts first, then the bare forms
	// (parsed as UTC, which is fine for day/age math).
	for _, layout := range []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05.999999999",
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05",
		"2006-01-02",
	} {
		if parsed, err := time.Parse(layout, s); err == nil {
			return parsed, true
		}
	}
	return time.Time{}, false
}

// daysUntil returns the floored whole days from now until the given timestamp.
// ok is false when the timestamp is empty or unparseable. A negative result
// means the timestamp is already in the past; flooring (not truncating toward
// zero) ensures something that expired a few hours ago reads as -1, not 0.
func daysUntil(ts string, now time.Time) (int, bool) {
	parsed, ok := parseStraddleTime(ts)
	if !ok {
		return 0, false
	}
	return int(math.Floor(parsed.Sub(now).Hours() / 24)), true
}

func straddleWantsJSON(cmd *cobra.Command, flags *rootFlags) bool {
	return !wantsHumanTable(cmd.OutOrStdout(), flags)
}

// printAnalyticsJSON writes an analytics result as machine output. --select
// projects the result but always keeps its top-level provenance, so selected
// totals cannot shed their incomplete-sync flag. A selector that names
// provenance fields (provenance.complete) keeps that narrower projection.
func printAnalyticsJSON(cmd *cobra.Command, flags *rootFlags, result any) error {
	raw, err := json.Marshal(result)
	if err != nil {
		return err
	}
	if flags.selectFields == "" {
		return printOutputWithFlags(cmd.OutOrStdout(), raw, flags)
	}
	projected, err := filterFields(raw, flags.selectFields)
	if err != nil {
		return err
	}
	var kept map[string]json.RawMessage
	if err := json.Unmarshal(projected, &kept); err != nil {
		return err
	}
	if _, selected := kept["provenance"]; !selected {
		var full struct {
			Provenance json.RawMessage `json:"provenance"`
		}
		if err := json.Unmarshal(raw, &full); err != nil {
			return err
		}
		kept["provenance"] = full.Provenance
		if projected, err = json.Marshal(kept); err != nil {
			return err
		}
	}
	return renderOutputWithFlags(cmd.OutOrStdout(), projected, flags)
}

// dollars formats integer cents as a dollar string for human tables.
func dollars(cents int64) string {
	neg := ""
	if cents < 0 {
		neg = "-"
		cents = -cents
	}
	return neg + "$" + addThousands(cents/100) + "." + twoDigits(cents%100)
}

func twoDigits(n int64) string {
	if n < 10 {
		return "0" + itoa(n)
	}
	return itoa(n)
}

func itoa(n int64) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

func addThousands(n int64) string {
	s := itoa(n)
	if len(s) <= 3 {
		return s
	}
	var out []byte
	pre := len(s) % 3
	if pre > 0 {
		out = append(out, s[:pre]...)
	}
	for i := pre; i < len(s); i += 3 {
		if len(out) > 0 {
			out = append(out, ',')
		}
		out = append(out, s[i:i+3]...)
	}
	return string(out)
}
