// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/straddle-build/straddle-cli/internal/client"
	"github.com/straddle-build/straddle-cli/internal/cliutil"
	"github.com/straddle-build/straddle-cli/internal/config"
)

// looksLikeDoctorInterstitial reports whether the response body matches a known
// bot-detection challenge page (Cloudflare, Akamai, Vercel, AWS WAF, DataDome,
// PerimeterX). Only fires on the doctor probe — used to distinguish "transport
// reached the wall" from "transport failed entirely." Returns the vendor name
// when matched, or empty string when no match.
//
// Markers are anchored to <title> or vendor-specific strings to avoid
// false-positives on benign content. For example, a recipe titled "Just A
// Moment of Pause Cookies" must NOT match the Cloudflare challenge marker;
// only "<title>just a moment" (the actual interstitial title) does.
func looksLikeDoctorInterstitial(body []byte) string {
	if len(body) == 0 {
		return ""
	}
	limit := len(body)
	if limit > 8192 {
		limit = 8192
	}
	prefix := strings.ToLower(string(body[:limit]))
	if !strings.Contains(prefix, "<title") {
		// Every bot interstitial we recognize sets a <title>; bodies without
		// one are body-only API responses, not challenge pages.
		return ""
	}
	switch {
	case strings.Contains(prefix, "<title>just a moment") || // CF JS challenge
		strings.Contains(prefix, "challenges.cloudflare.com") || // CF Turnstile
		(strings.Contains(prefix, "attention required") && strings.Contains(prefix, "cloudflare")):
		return "Cloudflare"
	case strings.Contains(prefix, "akamai") && (strings.Contains(prefix, "request unsuccessful") || strings.Contains(prefix, "access denied")):
		return "Akamai"
	case strings.Contains(prefix, "x-vercel-mitigated") || strings.Contains(prefix, "x-vercel-challenge-token") ||
		(strings.Contains(prefix, "vercel") && strings.Contains(prefix, "challenge")):
		return "Vercel"
	case strings.Contains(prefix, "request blocked") && strings.Contains(prefix, "aws waf"):
		return "AWS WAF"
	case strings.Contains(prefix, "datadome") && (strings.Contains(prefix, "blocked") || strings.Contains(prefix, "captcha") || strings.Contains(prefix, "challenge")):
		return "DataDome"
	case strings.Contains(prefix, "perimeterx") || strings.Contains(prefix, "px-captcha"):
		return "PerimeterX"
	}
	return ""
}

// suggestReadCommand walks the Cobra tree to find an endpoint-mirror command
// an operator can run to confirm credentials work end-to-end. Picks the
// first leaf that (a) carries the `straddle:endpoint` annotation, so it
// actually dials the API rather than reading a local file like `feedback list` or
// `profile list`; (b) has a list/get verb; and (c) takes no positional
// arguments, so the suggestion is copy-paste runnable. Returns the dotted
// command path (e.g. "issues list") or "" when no such command exists —
// common in mutation-only CLIs and in CLIs where every read command has
// required positional arguments.
func suggestReadCommand(root *cobra.Command) string {
	if root == nil {
		return ""
	}
	var found string
	var walk func(*cobra.Command, []string)
	walk = func(cmd *cobra.Command, path []string) {
		if found != "" {
			return
		}
		for _, child := range cmd.Commands() {
			childPath := append(append([]string{}, path...), child.Name())
			if isSuggestableReadLeaf(child) {
				found = strings.Join(childPath, " ")
				return
			}
			// Recurse even into Hidden parents: the CLI marks raw resource
			// parents Hidden to keep --help curated, but their endpoint leaves
			// remain runnable (`<cli> projects list` works). Skipping hidden
			// subtrees would make this return "" in nearly every CLI.
			// isSuggestableReadLeaf still rejects a leaf that is itself Hidden.
			walk(child, childPath)
			if found != "" {
				return
			}
		}
	}
	walk(root, nil)
	return found
}

func isSuggestableReadLeaf(cmd *cobra.Command) bool {
	if cmd == nil || cmd.Hidden || cmd.HasSubCommands() || !cmd.Runnable() {
		return false
	}
	// Only endpoint-mirror commands count; framework commands like
	// `feedback list` and `profile list` read local files and would
	// recreate the false-confidence failure mode the suggestion is
	// supposed to avoid.
	if cmd.Annotations["straddle:endpoint"] == "" {
		return false
	}
	verb := strings.ToLower(strings.SplitN(cmd.Use, " ", 2)[0])
	if verb != "list" && verb != "get" {
		return false
	}
	// Endpoint commands with positional path params advertise them in
	// Use as `<id>` (required) or `[id]` (optional). The runtime body
	// rejects empty args by printing help, so suggesting one would not
	// actually exercise the token — reject before the Args probe below.
	if strings.ContainsAny(cmd.Use, "<[") {
		return false
	}
	// Probe the Args validator with an empty positional-arg list. A nil
	// validator accepts anything (including zero args); a non-nil validator
	// that returns nil for [] accepts zero args. Either qualifies — the
	// suggestion `<cli> list` is then a complete command.
	if cmd.Args == nil {
		return true
	}
	return cmd.Args(cmd, []string{}) == nil
}

func newDoctorCmd(flags *rootFlags) *cobra.Command {
	var failOn string
	var verifyAuth bool
	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "Check CLI health",
		Example: `  straddle doctor
  straddle doctor --json
  straddle doctor --verify-auth --json
  straddle doctor --fail-on warn`,
		RunE: func(cmd *cobra.Command, args []string) error {
			report := map[string]any{}

			// Check config
			cfg, err := flags.loadConfig()
			if err != nil {
				if errors.Is(err, config.ErrInvalidEnvironment) {
					return err
				}
				report["config"] = fmt.Sprintf("error: %s", err)
			} else {
				report["config"] = "ok"
				report["config_path"] = cfg.Path
				report["base_url"] = cfg.EffectiveBaseURL()
				if conflict, ok := cfg.EnvironmentConflict(); ok {
					selector := "STRADDLE_ENVIRONMENT=" + conflict.Environment
					if flags.environment != "" {
						selector = "--env " + conflict.Environment
					}
					report["environment_conflict"] = doctorEnvironmentConflict{
						Detail: fmt.Sprintf("STRADDLE_BASE_URL overrides %s: requests go to %s, not %s. Unset STRADDLE_BASE_URL to use %s.",
							selector, conflict.ResolvedOrigin, conflict.EnvironmentOrigin, selector),
						Environment:       conflict.Environment,
						EnvironmentOrigin: conflict.EnvironmentOrigin,
						ResolvedOrigin:    conflict.ResolvedOrigin,
					}
				}
			}

			// Check auth
			authConfigured := false
			if cfg != nil {
				header := cfg.AuthHeader()
				if header == "" {
					report["auth"] = "not configured"
					report["auth_hint"] = "export STRADDLE_API_KEY=<your-key>"
					report["auth_key_url"] = "https://dashboard.straddle.com"
				} else {
					authConfigured = true
					report["auth"] = "configured"
					report["auth_source"] = cfg.AuthSource
				}
			}

			// Check auth environment variables
			authEnvSet := []string{}
			authEnvRequiredMissing := []string{}
			authEnvInfo := []string{}
			authEnvOptionalNames := []string{}
			// Validation rejects multi-OR-group specs upstream, so the single optional-satisfied state is sufficient at runtime.
			authEnvOptionalSatisfied := false
			if os.Getenv("STRADDLE_API_KEY") != "" {
				authEnvSet = append(authEnvSet, "STRADDLE_API_KEY")
			} else if authConfigured {
				authSource, _ := report["auth_source"].(string)
				if authSource == "" {
					authSource = "config"
				}
				authEnvInfo = append(authEnvInfo, "credentials available from "+authSource)
			} else {
				authEnvRequiredMissing = append(authEnvRequiredMissing, "STRADDLE_API_KEY")
			}
			switch {
			case len(authEnvRequiredMissing) > 0:
				report["env_vars"] = "ERROR missing required: " + strings.Join(authEnvRequiredMissing, ", ")
			case len(authEnvOptionalNames) > 1 && !authEnvOptionalSatisfied:
				report["env_vars"] = "INFO set one of: " + strings.Join(authEnvOptionalNames, " or ")
			case len(authEnvInfo) > 0 && authConfigured:
				report["env_vars"] = "OK " + strings.Join(authEnvInfo, "; ")
			case len(authEnvInfo) > 0:
				report["env_vars"] = "INFO " + strings.Join(authEnvInfo, "; ")
			default:
				report["env_vars"] = fmt.Sprintf("OK %d/%d available", len(authEnvSet), 1)
			}

			runtimeCtx := resolveRuntimeContext(cmd.Context())
			report["runtime_context"] = runtimeCtx

			// Check API connectivity and validate credentials.
			//
			// The doctor uses the same client every other command uses --
			// flags.newClient() returns a *client.Client wrapping whatever
			// transport the spec declared (Surf for browser-chrome, stdlib
			// for standard). A separate stdlib http.Client would silently
			// bypass that choice and report false negatives against
			// Cloudflare-fronted, Akamai-fronted, or otherwise bot-detected
			// sites. By going through flags.newClient(), the doctor's
			// reachability verdict matches what real commands experience.
			if cfg != nil && cfg.EffectiveBaseURL() != "" {
				c, clientErr := flags.newClient()
				if errors.Is(clientErr, config.ErrEnvironmentMismatch) {
					report["api"] = "skipped (wrong environment)"
					verification := doctorAuthVerification{
						Status: doctorAuthWrongEnvironment,
						Detail: clientErr.Error(),
					}
					if runtimeCtx.Environment != nil {
						verification.Origin = *runtimeCtx.Environment
					}
					if cfg.Environment() == config.EnvProduction {
						verification.KeyOrigin = "https://sandbox.straddle.com"
					} else {
						verification.KeyOrigin = "https://production.straddle.com"
					}
					report["credentials"] = verification.summary()
					if verifyAuth {
						report["auth_verification"] = verification
						report["capabilities"] = doctorCapabilities{Detail: "credentials were not verified"}
					}
				} else if clientErr != nil {
					report["api"] = fmt.Sprintf("client init error: %s", clientErr)
				} else {
					// The reachability probe must dial the network — a cached
					// replay of a prior GET / would report "reachable" while the
					// endpoint is down, yielding a false-positive health check
					// (and a stale body for the interstitial-detection step).
					// Mirror tail.go/sync.go/channel_workflow.go and force the
					// read-through response cache off for the probe.
					c.NoCache = true
					// Step 1: Basic reachability via the configured transport.
					reachBody, reachErr := c.Get("/", nil)
					var reachAPIErr *client.APIError
					switch {
					case reachErr == nil:
						// 2xx response — clearly reachable. Still inspect the
						// body for a known interstitial; some bot walls return
						// 200 with a JS challenge page.
						if vendor := looksLikeDoctorInterstitial(reachBody); vendor != "" {
							report["api"] = fmt.Sprintf("blocked by %s interstitial — the configured transport reached the wall. Try a different network, wait for the IP-level rate limit to clear, or check that the browser-chrome transport is bound correctly.", vendor)
						} else {
							report["api"] = "reachable"
						}
					case errors.As(reachErr, &reachAPIErr):
						// Non-2xx from the server. The network reached, the
						// server responded — that's "reachable" for our
						// purposes. Inspect the response body for a known
						// interstitial first; otherwise note the status.
						status := reachAPIErr.StatusCode
						if vendor := looksLikeDoctorInterstitial([]byte(reachAPIErr.Body)); vendor != "" {
							report["api"] = fmt.Sprintf("blocked by %s interstitial (HTTP %d) — the configured transport reached the wall.", vendor, status)
						} else {
							report["api"] = fmt.Sprintf("reachable (HTTP %d at /)", status)
						}
					default:
						// Network-level failure: DNS, connection refused, TLS,
						// transport init, etc. The transport itself didn't
						// connect.
						report["api"] = fmt.Sprintf("unreachable: %s", reachErr)
					}

					// Step 2: Validate credentials with an authenticated probe.
					authHeader := cfg.AuthHeader()
					switch {
					case authHeader == "":
						// No auth configured — skip credential validation
					case reachErr != nil && !errors.As(reachErr, &reachAPIErr):
						report["credentials"] = "skipped (API unreachable)"
					case verifyAuth:
						verification, capabilities := verifyDoctorAuth(flags, c, runtimeCtx)
						report["credentials"] = verification.summary()
						report["auth_verification"] = verification
						report["capabilities"] = capabilities
					default:
						suggestion := suggestReadCommand(cmd.Root())
						if suggestion != "" {
							report["credentials"] = fmt.Sprintf("present, not verified. Run `%s %s` to confirm the token works end-to-end.", "straddle", suggestion)
						} else {
							report["credentials"] = "present, not verified. Run any read command to confirm the token works end-to-end."
						}
					}
				}
			} else if cfg != nil && cfg.EffectiveBaseURL() == "" {
				report["api"] = "not configured (set base_url in config file)"
			}
			// Cache health: only reported when this CLI has a local store.
			// Surfaces rows + last_synced_at per resource, schema version,
			// and a fresh/stale/unknown verdict so agents can introspect
			// whether to trust the cached data before issuing queries.
			report["cache"] = collectCacheReport(cmd.Context(), "")

			// Verify mode state. Surfaced so an operator who unintentionally
			// inherits STRADDLE_VERIFY=1 (parent shell, CI runner, container
			// image) detects the foot-gun without inspecting a response body.
			// Pairs with the synthetic envelope's verify_noop / reason literals
			// as a second diagnosis anchor.
			if cliutil.IsVerifyEnv() {
				if cliutil.IsVerifyLiveHTTPEnv() {
					report["verify_mode"] = "INFO ACTIVE — live HTTP opt-in (mutating verbs dial out)"
				} else {
					report["verify_mode"] = "INFO ACTIVE — mutating HTTP verbs short-circuit (STRADDLE_VERIFY=1; no network calls for DELETE/POST/PUT/PATCH)"
				}
			} else {
				report["verify_mode"] = "normal operation"
			}

			report["version"] = version

			if flags.asJSON {
				if err := printJSONFiltered(cmd.OutOrStdout(), report, flags); err != nil {
					return err
				}
				return doctorExitForFailOn(failOn, report)
			}

			// Human-readable output with color
			w := cmd.OutOrStdout()
			for _, ck := range doctorChecks {
				v, ok := report[ck.key]
				if !ok {
					continue
				}
				s := fmt.Sprintf("%v", v)
				fmt.Fprintf(w, "  %s %s: %s\n", colorDoctorIndicator(doctorCheckIndicator(s)), ck.label, s)
			}
			if conflict, ok := report["environment_conflict"].(doctorEnvironmentConflict); ok {
				fmt.Fprintf(w, "  %s Environment Conflict: %s\n", red("FAIL"), conflict.Detail)
			}
			// Print info keys without status indicator
			for _, key := range []string{"config_path", "base_url", "auth_source", "version"} {
				if v, ok := report[key]; ok {
					fmt.Fprintf(w, "  %s: %v\n", key, v)
				}
			}
			// Print auth setup hints (indented under Auth line)
			if hint, ok := report["auth_hint"]; ok {
				fmt.Fprintf(w, "  hint: %v\n", hint)
			}
			if keyURL, ok := report["auth_key_url"]; ok {
				fmt.Fprintf(w, "  Get a key at: %v\n", keyURL)
			}
			renderRuntimeContext(w, runtimeCtx)
			if capabilities, ok := report["capabilities"].(doctorCapabilities); ok {
				renderCapabilities(w, capabilities)
			}
			// Cache section: render after the primary health block so it
			// sits next to version info, mirroring the JSON report layout.
			if cacheAny, ok := report["cache"]; ok {
				if cacheRep, ok := cacheAny.(map[string]any); ok {
					renderCacheReport(w, cacheRep)
				}
			}
			return doctorExitForFailOn(failOn, report)
		},
	}
	cmd.Flags().StringVar(&failOn, "fail-on", "", "Exit non-zero at a health level or worse: error (any failure), stale (a failure or stale cache), warn (a failure, stale cache, or warning). Default is never.")
	cmd.Flags().BoolVar(&verifyAuth, "verify-auth", false, "Verify the credentials with live read-only API requests and report the charges, payouts, and embed capabilities")
	return markStoreScoped(cmd)
}

// doctorChecks lists the report keys rendered as health checks, in display
// order. The --fail-on=warn gate reads the same list, so a check rendered
// WARN always trips it.
var doctorChecks = []struct{ key, label string }{
	{"config", "Config"},
	{"auth", "Auth"},
	{"env_vars", "Env Vars"},
	{"verify_mode", "Verify Mode"},
	{"api", "API"},
	{"credentials", "Credentials"},
}

// doctorCheckIndicator classifies a check value as OK, INFO, WARN, or FAIL.
// The human renderer colors it and the --fail-on gate reads it, so the
// output and the exit code agree on what counts as a warning.
func doctorCheckIndicator(s string) string {
	switch {
	case strings.HasPrefix(s, "INFO"):
		return "INFO"
	case strings.HasPrefix(s, "ERROR"):
		return "FAIL"
	case strings.HasPrefix(s, "optional"):
		// Optional-auth CLI with no key set — informational, not a failure.
		return "INFO"
	case strings.Contains(s, "scope-limited"):
		return "WARN"
	case strings.Contains(s, "not verified"):
		// "present, not verified" — credentials are loaded but no
		// probe ran. Informational, not a warning; a clean config
		// shouldn't render yellow WARN in CI dashboards.
		return "INFO"
	case doctorValueIsError(s):
		return "FAIL"
	case s == "not required":
		// Public APIs: no auth needed is a healthy state, not a warning.
		return "OK"
	case strings.Contains(s, "not ") || strings.Contains(s, "skipped") || strings.Contains(s, "inferred"):
		return "WARN"
	}
	return "OK"
}

func colorDoctorIndicator(indicator string) string {
	switch indicator {
	case "FAIL":
		return red(indicator)
	case "WARN", "INFO":
		return yellow(indicator)
	}
	return green(indicator)
}

// doctorValueIsError reports whether a doctor report string value represents
// a failure-classified state. It is the single source of truth shared by the
// human renderer's red FAIL indicator (see doctorCheckIndicator) and the
// --fail-on exit gate (see doctorExitForFailOn), so the colored output and
// the exit code cannot diverge on what counts as an error.
//
// "not configured" is included because a CLI with no base URL or no auth
// cannot function — the renderer already paints these states red, and the
// exit gate must honor the same contract for CI consumers relying on the
// exit code. This closed a latent bug where `straddle doctor --fail-on=error`
// printed `FAIL API: not configured ...` yet exited 0.
func doctorValueIsError(s string) bool {
	return strings.Contains(s, "error") || strings.Contains(s, "not configured") || strings.Contains(s, "unreachable") || strings.Contains(s, "invalid") || strings.Contains(s, "missing") || strings.Contains(s, "wrong environment")
}

// doctorExitForFailOn returns a non-nil error when the report's worst
// status meets or exceeds the --fail-on threshold. "error" trips when any
// section reports an error; "stale" also trips when the cache section is
// stale; "warn" also trips when a check renders WARN. An environment
// conflict is an error: the environment the user selected is ignored. The
// default empty string means never fail on status.
func doctorExitForFailOn(failOn string, report map[string]any) error {
	if failOn == "" {
		return nil
	}
	worstError := false
	worstStale := false
	for _, v := range report {
		switch v := v.(type) {
		case string:
			if doctorValueIsError(v) {
				worstError = true
			}
		case map[string]any:
			if st, _ := v["status"].(string); st == "error" {
				worstError = true
			} else if st == "stale" {
				worstStale = true
			}
		case runtimeContext:
			if v.Error != "" {
				worstError = true
			}
		case doctorEnvironmentConflict:
			worstError = true
		}
	}
	worstWarn := false
	for _, ck := range doctorChecks {
		if s, ok := report[ck.key].(string); ok && doctorCheckIndicator(s) == "WARN" {
			worstWarn = true
		}
	}
	switch failOn {
	case "error":
		if worstError {
			return fmt.Errorf("doctor: --fail-on=error triggered")
		}
	case "stale":
		if worstError || worstStale {
			return fmt.Errorf("doctor: --fail-on=stale triggered")
		}
	case "warn":
		if worstError || worstStale || worstWarn {
			return fmt.Errorf("doctor: --fail-on=warn triggered")
		}
	default:
		return fmt.Errorf("doctor: unknown --fail-on value %q (valid: error, stale, warn)", failOn)
	}
	return nil
}

// doctorEnvironmentConflict reports STRADDLE_BASE_URL overriding a
// STRADDLE_ENVIRONMENT that selects another origin.
type doctorEnvironmentConflict struct {
	Detail            string `json:"detail"`
	Environment       string `json:"environment"`
	EnvironmentOrigin string `json:"environment_origin"`
	ResolvedOrigin    string `json:"resolved_origin"`
}

// doctorAuthStatus is the outcome of --verify-auth.
type doctorAuthStatus string

const (
	doctorAuthValid            doctorAuthStatus = "valid"
	doctorAuthInvalid          doctorAuthStatus = "invalid"
	doctorAuthWrongEnvironment doctorAuthStatus = "wrong_environment"
	doctorAuthError            doctorAuthStatus = "error"
	doctorAuthSkipped          doctorAuthStatus = "skipped"
)

// doctorAuthVerification is what --verify-auth learned about the
// credentials at the resolved origin.
type doctorAuthVerification struct {
	Status doctorAuthStatus `json:"status"`
	Origin string           `json:"origin"`
	// KeyOrigin is the official Straddle origin the key authenticates
	// against when Status is wrong_environment.
	KeyOrigin string `json:"key_origin,omitempty"`
	Detail    string `json:"detail"`
}

// summary is the credentials check line; its wording carries the keywords
// doctorCheckIndicator classifies.
func (v doctorAuthVerification) summary() string {
	switch v.Status {
	case doctorAuthValid:
		return "verified: " + v.Detail
	case doctorAuthInvalid:
		return "invalid: " + v.Detail
	case doctorAuthWrongEnvironment:
		return "wrong environment: " + v.Detail
	case doctorAuthSkipped:
		return "skipped (" + v.Detail + ")"
	default:
		return "error: " + v.Detail
	}
}

// doctorCapabilities reports what the verified key may do. Null means the
// API did not say; doctor never infers a capability.
type doctorCapabilities struct {
	Charges *string `json:"charges"`
	Payouts *string `json:"payouts"`
	Embed   *bool   `json:"embed"`
	// AccountID names the embedded account whose payment types are reported.
	AccountID *string `json:"account_id"`
	Detail    string  `json:"detail,omitempty"`
}

const (
	doctorAccountsPath  = "/v1/accounts"
	doctorCustomersPath = "/v1/customers"
)

// straddleEnvironment is an official Straddle API environment.
type straddleEnvironment struct{ name, origin string }

// otherStraddleEnvironment pairs each official Straddle API origin with the
// other environment. After a 401, doctor asks the other environment whether
// it accepts the key, to tell a wrong-environment key from an invalid one.
// The key is never sent to an origin outside this table. Tests replace it to
// point at local servers.
var otherStraddleEnvironment = map[string]straddleEnvironment{
	"https://sandbox.straddle.com":    {name: "production", origin: "https://production.straddle.com"},
	"https://production.straddle.com": {name: "sandbox", origin: "https://sandbox.straddle.com"},
}

// verifyDoctorAuth confirms the credentials authenticate with uncached,
// read-only requests and reports the capabilities those reads expose.
// GET /v1/accounts answers only Embed platform keys; a 403 there marks a
// direct account key, which GET /v1/customers then verifies. Each request
// follows the Straddle-Account-Id policy for its operation.
func verifyDoctorAuth(flags *rootFlags, c *client.Client, rc runtimeContext) (doctorAuthVerification, doctorCapabilities) {
	origin, err := apiEnvironment(c.BaseURL, c.Config.EffectiveTemplateVars())
	if err != nil {
		origin = c.BaseURL
	}
	if c.DryRun {
		return doctorAuthVerification{Status: doctorAuthSkipped, Origin: origin, Detail: "--dry-run sends no requests"},
			doctorCapabilities{Detail: "credentials were not verified"}
	}
	c.NoCache = true
	getter := syncGetter{client: c}
	if rc.IntegrationType != nil {
		getter.integrationType = *rc.IntegrationType
	}
	if rc.ActingAccount != nil {
		getter.account = *rc.ActingAccount
	}
	firstPage := map[string]string{"page_size": "1"}

	accounts, err := getter.Get(doctorAccountsPath, firstPage)
	var apiErr *client.APIError
	switch {
	case err == nil:
		embed := true
		capabilities := doctorCapabilities{Embed: &embed}
		readAccountPaymentTypes(getter, accounts, rc.ActingAccount, &capabilities)
		return doctorAuthVerification{Status: doctorAuthValid, Origin: origin, Detail: "authenticated GET " + doctorAccountsPath}, capabilities
	case errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusForbidden:
		if _, err := getter.Get(doctorCustomersPath, firstPage); err != nil {
			return doctorAuthFailure(flags, origin, doctorCustomersPath, err)
		}
		embed := false
		verification := doctorAuthVerification{
			Status: doctorAuthValid,
			Origin: origin,
			Detail: "authenticated GET " + doctorCustomersPath + "; GET " + doctorAccountsPath + " answered HTTP 403, so the key belongs to a direct account",
		}
		capabilities := doctorCapabilities{
			Embed:  &embed,
			Detail: "charge and payout status is read from an embedded account's settings, which a direct account key cannot list",
		}
		return verification, capabilities
	default:
		return doctorAuthFailure(flags, origin, doctorAccountsPath, err)
	}
}

// doctorAuthFailure classifies a failed verification read. A 401 from an
// official Straddle origin is retried read-only against the other official
// environment: if that one accepts the key, the key is valid but belongs to
// the other environment.
func doctorAuthFailure(flags *rootFlags, origin, path string, err error) (doctorAuthVerification, doctorCapabilities) {
	unknown := doctorCapabilities{Detail: "credentials were not verified"}
	failure := doctorRequestFailure(path, err)
	var apiErr *client.APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusUnauthorized {
		return doctorAuthVerification{Status: doctorAuthError, Origin: origin, Detail: failure}, unknown
	}
	other, ok := otherStraddleEnvironment[origin]
	if !ok {
		return doctorAuthVerification{Status: doctorAuthInvalid, Origin: origin, Detail: failure}, unknown
	}
	accepted, otherErr := keyAuthenticatesAt(flags, other.origin)
	switch {
	case otherErr != nil:
		failure += fmt.Sprintf("; could not ask %s whether it accepts the key: %s", other.origin, otherErr)
	case accepted:
		return doctorAuthVerification{
			Status:    doctorAuthWrongEnvironment,
			Origin:    origin,
			KeyOrigin: other.origin,
			Detail: fmt.Sprintf("the key authenticates against %s, not %s; select %s (STRADDLE_ENVIRONMENT=%s) or use a key issued for %s",
				other.origin, origin, other.name, other.name, origin),
		}, unknown
	default:
		failure += "; " + other.origin + " rejects it too"
	}
	return doctorAuthVerification{Status: doctorAuthInvalid, Origin: origin, Detail: failure}, unknown
}

// keyAuthenticatesAt reports whether origin accepts the configured key for
// an uncached read. Direct-account keys can read customers but not accounts.
func keyAuthenticatesAt(flags *rootFlags, origin string) (bool, error) {
	c, err := flags.newClient()
	if err != nil {
		return false, err
	}
	c.NoCache = true
	c.BaseURL = origin
	firstPage := map[string]string{"page_size": "1"}
	path := doctorAccountsPath
	for {
		_, err := c.Get(path, firstPage)
		if err == nil {
			return true, nil
		}
		var apiErr *client.APIError
		if errors.As(err, &apiErr) {
			switch apiErr.StatusCode {
			case http.StatusUnauthorized:
				return false, nil
			case http.StatusForbidden:
				if vendor := looksLikeDoctorInterstitial([]byte(apiErr.Body)); vendor != "" {
					return false, fmt.Errorf("GET %s blocked by %s interstitial", path, vendor)
				}
				if path == doctorAccountsPath {
					path = doctorCustomersPath
					continue
				}
			}
		}
		return false, errors.New(doctorRequestFailure(path, err))
	}
}

// readAccountPaymentTypes reports charge and payout status from the acting
// account's settings, or from the first listed account's when no account is
// selected. Missing values stay null.
func readAccountPaymentTypes(getter syncGetter, accounts json.RawMessage, acting *string, capabilities *doctorCapabilities) {
	accountID := ""
	if acting != nil {
		accountID = *acting
	} else {
		var list struct {
			Data []struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		if json.Unmarshal(accounts, &list) == nil && len(list.Data) > 0 {
			accountID = list.Data[0].ID
		}
	}
	if accountID == "" {
		capabilities.Detail = "no embedded account to read charge and payout status from; select one with 'straddle use-account <acct_id>'"
		return
	}
	capabilities.AccountID = &accountID
	path := "/v1/account_settings/" + url.PathEscape(accountID)
	body, err := getter.Get(path, nil)
	if err != nil {
		capabilities.Detail = doctorRequestFailure(path, err)
		return
	}
	var settings struct {
		Data struct {
			PaymentTypes struct {
				Charges string `json:"charges"`
				Payouts string `json:"payouts"`
			} `json:"payment_types"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &settings); err != nil {
		capabilities.Detail = fmt.Sprintf("GET %s returned an unreadable body: %s", path, err)
		return
	}
	if v := settings.Data.PaymentTypes.Charges; v != "" {
		capabilities.Charges = &v
	}
	if v := settings.Data.PaymentTypes.Payouts; v != "" {
		capabilities.Payouts = &v
	}
}

// doctorRequestFailure describes a failed read: the HTTP status and the
// Straddle error title and detail when the server sent one (error bodies are
// already credential-redacted by the client), else the transport error.
func doctorRequestFailure(path string, err error) string {
	var apiErr *client.APIError
	if !errors.As(err, &apiErr) {
		return err.Error()
	}
	failure := fmt.Sprintf("GET %s returned HTTP %d", path, apiErr.StatusCode)
	var envelope struct {
		Error struct {
			Title  string `json:"title"`
			Detail string `json:"detail"`
		} `json:"error"`
	}
	if json.Unmarshal([]byte(apiErr.Body), &envelope) != nil {
		return failure
	}
	if reason := strings.Trim(envelope.Error.Title+": "+envelope.Error.Detail, ": "); reason != "" {
		failure += " (" + reason + ")"
	}
	return failure
}

// collectCacheReport opens the local store, reads per-resource sync state,
// and returns a map summarising cache health. Never panics on missing DB
// or open failure; returns a map with status=unknown or status=error so the
// caller can render and agents can interpret.
//
// staleAfterSpec is the CLI's configured threshold (e.g. "6h"); empty means
// use the runtime default. The default is deliberately conservative (6h)
// because the alternative is no freshness story at all.
func collectCacheReport(ctx context.Context, staleAfterSpec string) map[string]any {
	report := map[string]any{}
	dbPath := defaultDBPath("straddle")
	report["db_path"] = dbPath

	fi, err := os.Stat(dbPath)
	if err != nil {
		if os.IsNotExist(err) {
			report["status"] = "unknown"
			report["hint"] = "Database not created yet; run 'straddle sync' to hydrate."
			return report
		}
		report["status"] = "error"
		report["error"] = err.Error()
		return report
	}
	report["db_bytes"] = fi.Size()

	s, err := openScopedStore(ctx, dbPath)
	if err != nil {
		report["status"] = "error"
		report["error"] = err.Error()
		return report
	}
	defer s.Close()
	if hidden := hiddenLegacyRecords(s); hidden > 0 {
		report["hidden_legacy_records"] = hidden
	}

	if v, verr := s.SchemaVersion(); verr == nil {
		report["schema_version"] = v
	}

	staleAfter := 6 * time.Hour
	if staleAfterSpec != "" {
		if d, derr := time.ParseDuration(staleAfterSpec); derr == nil {
			staleAfter = d
		}
	}

	states, qerr := s.SyncStates()
	if qerr != nil {
		// sync_state may not exist on a fresh DB that has migrated but not
		// yet had any sync runs — treat as unknown rather than error.
		report["status"] = "unknown"
		report["hint"] = "No sync state recorded; run 'straddle sync' to populate."
		return report
	}

	var resources []map[string]any
	fresh := true
	haveAny := false
	oldest := time.Duration(0)
	for _, state := range states {
		rtype, count, lastSynced := state.ResourceType, int64(state.TotalCount), state.LastSyncedAt
		r := map[string]any{"type": rtype, "rows": count}
		if lastSynced.Valid {
			haveAny = true
			r["last_synced_at"] = lastSynced.Time.UTC().Format(time.RFC3339)
			age := time.Since(lastSynced.Time)
			r["staleness"] = age.Round(time.Minute).String()
			if age > staleAfter {
				fresh = false
			}
			if age > oldest {
				oldest = age
			}
		} else {
			r["staleness"] = "never"
			fresh = false
		}
		resources = append(resources, r)
	}
	report["resources"] = resources
	report["stale_after"] = staleAfter.String()

	switch {
	case !haveAny && len(resources) == 0:
		report["status"] = "unknown"
		report["hint"] = "sync_state is empty; run 'straddle sync' to hydrate."
	case fresh:
		report["status"] = "fresh"
	default:
		report["status"] = "stale"
		report["oldest_age"] = oldest.Round(time.Minute).String()
		report["hint"] = "Some resources are older than stale_after; run 'straddle sync' to refresh."
	}
	return report
}

func renderRuntimeContext(w io.Writer, rc runtimeContext) {
	indicator := green("OK")
	status := "selected"
	if rc.Error != "" {
		indicator, status = red("FAIL"), "error"
	}
	fmt.Fprintf(w, "  %s Runtime Context: %s\n", indicator, status)
	for _, field := range []struct {
		label string
		value *string
	}{
		{"environment", rc.Environment},
		{"integration_type", rc.IntegrationType},
		{"acting_account", rc.ActingAccount},
	} {
		value := "(none)"
		if field.value != nil {
			value = *field.value
		}
		fmt.Fprintf(w, "    %s: %s\n", field.label, value)
	}
	if rc.Error != "" {
		fmt.Fprintf(w, "    error: %s\n", rc.Error)
	}
}

func renderCapabilities(w io.Writer, capabilities doctorCapabilities) {
	status := func(s *string) string {
		if s == nil {
			return "unknown"
		}
		return *s
	}
	embed := "unknown"
	if capabilities.Embed != nil {
		embed = strconv.FormatBool(*capabilities.Embed)
	}
	fmt.Fprintf(w, "  Capabilities: charges=%s payouts=%s embed=%s\n", status(capabilities.Charges), status(capabilities.Payouts), embed)
	if capabilities.AccountID != nil {
		fmt.Fprintf(w, "    account_id: %s\n", *capabilities.AccountID)
	}
	if capabilities.Detail != "" {
		fmt.Fprintf(w, "    detail: %s\n", capabilities.Detail)
	}
}

func renderCacheReport(w io.Writer, rep map[string]any) {
	status, _ := rep["status"].(string)
	indicator := green("OK")
	switch status {
	case "stale":
		indicator = yellow("WARN")
	case "error":
		indicator = red("FAIL")
	case "unknown":
		indicator = yellow("INFO")
	}
	fmt.Fprintf(w, "  %s Cache: %s\n", indicator, status)
	if v, ok := rep["db_path"]; ok {
		fmt.Fprintf(w, "    db_path: %v\n", v)
	}
	if v, ok := rep["schema_version"]; ok {
		fmt.Fprintf(w, "    schema_version: %v\n", v)
	}
	if v, ok := rep["db_bytes"]; ok {
		fmt.Fprintf(w, "    db_bytes: %v\n", v)
	}
	if v, ok := rep["stale_after"]; ok {
		fmt.Fprintf(w, "    stale_after: %v\n", v)
	}
	if v, ok := rep["oldest_age"]; ok {
		fmt.Fprintf(w, "    oldest_age: %v\n", v)
	}
	if resourcesAny, ok := rep["resources"]; ok {
		if resources, ok := resourcesAny.([]map[string]any); ok && len(resources) > 0 {
			fmt.Fprintf(w, "    resources:\n")
			for _, r := range resources {
				rtype, _ := r["type"].(string)
				rows := r["rows"]
				staleness, _ := r["staleness"].(string)
				fmt.Fprintf(w, "      - %s: %v rows, %s\n", rtype, rows, staleness)
			}
		}
	}
	if hint, ok := rep["hint"]; ok {
		fmt.Fprintf(w, "    hint: %v\n", hint)
	}
}
