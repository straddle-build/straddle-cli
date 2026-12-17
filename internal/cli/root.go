// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

package cli

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime/debug"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"github.com/straddle-build/straddle-cli/internal/client"
	"github.com/straddle-build/straddle-cli/internal/cliutil"
	"github.com/straddle-build/straddle-cli/internal/config"
)

// version is stamped by GoReleaser via ldflags
// (-X .../internal/cli.version={{ .Version }}). Empty when the build
// skipped the ldflag; Version() then falls back to module build info.
var version = ""

// Version resolves the CLI version: the ldflags-stamped value when
// present (release builds); else the module version recorded in build
// info (covers `go install module@vX`); else "dev" (local builds, tests).
func Version() string {
	if version != "" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		if v := info.Main.Version; v != "" && v != "(devel)" {
			return v
		}
	}
	return "dev"
}

type rootFlags struct {
	asJSON        bool
	compact       bool
	csv           bool
	plain         bool
	quiet         bool
	dryRun        bool
	noCache       bool
	noInput       bool
	idempotent    bool
	ignoreMissing bool
	yes           bool
	agent         bool
	confirmWrite  func(method, targetURL string) error
	// allowPartialFailure downgrades a detected response-body partial-failure
	// (e.g. Google Ads `partialFailureError`) from a non-zero exit to a
	// stderr warning. Default false so silent partial successes surface as
	// failures by default.
	allowPartialFailure bool
	selectFields        string
	configPath          string
	environment         string
	profileName         string
	deliverSpec         string
	timeout             time.Duration
	rateLimit           float64
	dataSource          string
	freshnessMeta       any

	// straddleAccount holds --account: the embedded account a platform call
	// acts on behalf of, sent as the Straddle-Account-Id header. See
	// straddle_account.go.
	straddleAccount string
	// straddleAccountResolved is the account value resolved in the pre-run
	// (flag or sticky, after integration-type gating); newClient applies it.
	straddleAccountResolved string

	// deliverBuf captures command output when --deliver is set to a
	// non-stdout sink. Flushed to the sink after Execute returns.
	deliverBuf  *bytes.Buffer
	deliverSink DeliverSink

	// out is the resolved Cobra output writer (cmd.OutOrStdout()),
	// captured in PersistentPreRunE so helpers that lack a *cobra.Command
	// reference (writeNoop, writeAPIErrorEnvelope) can still route through
	// the same writer --deliver tees. nil falls back to os.Stdout in the
	// helpers, preserving correctness for unit tests that bypass PreRun.
	out io.Writer
}

// syncWriter serializes concurrent Write calls so multi-goroutine commands
// such as `straddle sync` do not race on deliverBuf or interleave NDJSON lines.
type syncWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (sw *syncWriter) Write(p []byte) (int, error) {
	sw.mu.Lock()
	defer sw.mu.Unlock()
	return sw.w.Write(p)
}

// RootCmd returns the Cobra command tree without executing it, for tests
// and tooling.
func RootCmd() *cobra.Command {
	var flags rootFlags
	return newRootCmd(&flags)
}

// Execute runs the CLI. Live production writes require explicit consent.
func Execute() error {
	var flags rootFlags
	rootCmd := newRootCmd(&flags)
	rootCmd.SetErr(cobraErrorWriter{os.Stderr})

	err := rootCmd.Execute()
	if err != nil && strings.Contains(err.Error(), "unknown flag") {
		msg := err.Error()
		// Extract the flag name from the error message (e.g., "unknown flag: --foob")
		if idx := strings.Index(msg, "unknown flag: "); idx >= 0 {
			flagStr := strings.TrimSpace(msg[idx+len("unknown flag: "):])
			if suggestion := suggestFlag(flagStr, rootCmd); suggestion != "" {
				// Cobra already printed `Error: unknown flag: --foob` before
				// returning; the wrap below attaches the hint to err.Error()
				// for downstream consumers and exit-code classification, but
				// would never reach stderr now that main.go no longer prints
				// err. Emit the hint explicitly so the suggestion still
				// shows up under Cobra's error line.
				fmt.Fprintf(os.Stderr, "hint: did you mean --%s?\n", suggestion)
				err = fmt.Errorf("%w\nhint: did you mean --%s?", err, suggestion)
			}
		}
	}
	if err == nil && flags.deliverBuf != nil {
		if derr := Deliver(flags.deliverSink, flags.deliverBuf.Bytes(), flags.compact); derr != nil {
			fmt.Fprintf(os.Stderr, "warning: deliver to %s:%s failed: %v\n", flags.deliverSink.Scheme, flags.deliverSink.Target, derr)
			return derr
		}
	}
	if err != nil && isCobraUsageError(err) {
		// Cobra/pflag pre-RunE errors (unknown flag, unknown command,
		// missing required, etc.) never flow through usageErr() because
		// they originate inside rootCmd.Execute() before any user RunE
		// runs. Without this wrap, ExitCode() falls through to the
		// default and emits 1 — clobbering the conventional code-2 for
		// usage errors that the helpers.go contract already promises.
		return usageErr(err)
	}
	return err
}

// Cobra writes each formatted error as one write, before its usage hint.
type cobraErrorWriter struct{ stderr io.Writer }

func (w cobraErrorWriter) Write(p []byte) (int, error) {
	if !bytes.HasPrefix(p, []byte("Error: ")) {
		return w.stderr.Write(p)
	}
	if _, err := io.WriteString(w.stderr, cliutil.RedactCredentials(string(p))); err != nil {
		return 0, err
	}
	return len(p), nil
}

// isCobraUsageError reports whether err matches one of Cobra/pflag's
// pre-RunE usage-error shapes. Detection is by message prefix to match
// the same approach the unknown-flag hint path uses above; neither
// Cobra nor pflag exports typed sentinels for these.
//
// Patterns are anchored to the literal punctuation Cobra and pflag
// emit so an application's own RunE error that happens to contain the
// substring "required flag" or "invalid argument" doesn't get
// misclassified as a usage error.
//
// Patterns covered (Cobra v1.x + pflag v1.x as of 2026-05):
//   - "unknown flag: --foo"                            (pflag)
//   - "unknown shorthand flag: 'x' in -x"              (pflag)
//   - "unknown command \"foo\" for ..."                (Cobra)
//   - "required flag \"foo\" not set"                  (Cobra, single missing)
//   - "required flag(s) \"foo\" not set"               (Cobra, multiple missing)
//   - "flag needs an argument: --foo"                  (pflag, missing value)
//   - "invalid argument \"x\" for \"--y\" flag: ..."   (pflag, parse failure)
//
// Cobra emits the singular form ("required flag") when exactly one
// MarkFlagRequired flag is missing, and the plural form ("required
// flag(s)") only when multiple are missing on the same command. Both
// shapes must be anchored to avoid matching app-level errors that
// happen to mention "required flag" as prose; the trailing space + quote
// (`required flag "`) is the literal punctuation cobra emits.
//
// Returns false for nil err.
func isCobraUsageError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.HasPrefix(msg, "unknown flag") ||
		strings.HasPrefix(msg, "unknown shorthand flag") ||
		strings.HasPrefix(msg, "unknown command") ||
		strings.HasPrefix(msg, `required flag "`) ||
		strings.HasPrefix(msg, `required flag(s) "`) ||
		strings.HasPrefix(msg, "flag needs an argument:") ||
		strings.HasPrefix(msg, `invalid argument "`)
}

func newRootCmd(flags *rootFlags) *cobra.Command {
	rootCmd := &cobra.Command{
		Use:   "straddle",
		Short: `Straddle CLI — Every Straddle API operation, plus a local payments ledger, offline search, and settlement and return analytics no stat…`,
		Long: `Straddle CLI — Every Straddle API operation, plus a local payments ledger, offline search, and settlement and return analytics no stat…

Highlights (not in the official API docs):
  • reconcile   Match synced charges and payouts to their funding events locally, showing what has settled to your account and what is still outstanding.
  • pipeline   Group synced charges and payouts by lifecycle status and flag which are still cancelable (created/scheduled/on_hold) versus locked once they reach pending.
  • returns   Surface failed and reversed payments with their ACH reason codes and rank repeat-offender paykeys and customers from the local store.
  • review-queue   List customers and paykeys sitting in review status, oldest first, with age-in-queue so the KYC backlog is triageable.
  • cashflow   Aggregate synced charge volume in versus payout volume out over a date window, including zero-activity days, with net flow per day or week.
  • expiring   List paykeys approaching their expires_at and blocked paykeys that are unblock-eligible, so payments do not fail on stale tokens.
  • sandbox   Print the deterministic sandbox_outcome values for customers, paykeys, charges, and payouts plus the sandbox test bank values so test scenarios are scriptable.

Agent mode: add --agent to any command for JSON output + non-interactive mode.
Health check: run 'straddle doctor' to verify auth and connectivity.
See README.md or the bundled SKILL.md for recipes.`,
		SilenceUsage: true,
		Version:      Version(),
	}
	rootCmd.SetVersionTemplate("straddle {{ .Version }}\n")

	rootCmd.PersistentFlags().BoolVar(&flags.asJSON, "json", false, "Output as JSON")
	rootCmd.PersistentFlags().BoolVar(&flags.compact, "compact", false, "Return only key fields (id, name, status, timestamps) for minimal token usage")
	rootCmd.PersistentFlags().BoolVar(&flags.csv, "csv", false, "Output as CSV (table and array responses)")
	rootCmd.PersistentFlags().BoolVar(&flags.plain, "plain", false, "Output as plain tab-separated text")
	rootCmd.PersistentFlags().BoolVar(&flags.quiet, "quiet", false, "Bare output, one value per line")
	rootCmd.PersistentFlags().StringVar(&flags.configPath, "config", "", "Config file path")
	rootCmd.PersistentFlags().StringVar(&flags.environment, "env", "", "Straddle environment: sandbox (default) or production")
	rootCmd.PersistentFlags().DurationVar(&flags.timeout, "timeout", 30*time.Second, "Request timeout")
	rootCmd.PersistentFlags().BoolVar(&flags.dryRun, "dry-run", false, "Show request without sending")
	rootCmd.PersistentFlags().BoolVar(&flags.noCache, "no-cache", false, "Bypass response cache")
	rootCmd.PersistentFlags().BoolVar(&flags.noInput, "no-input", false, "Disable all interactive prompts (for CI/agents)")
	rootCmd.PersistentFlags().BoolVar(&flags.idempotent, "idempotent", false, "Treat already-existing create results as a successful no-op")
	rootCmd.PersistentFlags().BoolVar(&flags.ignoreMissing, "ignore-missing", false, "Treat missing delete targets as a successful no-op")
	rootCmd.PersistentFlags().StringVar(&flags.selectFields, "select", "", "Comma-separated fields of each returned resource to include in output (e.g. --select id,status,amount); CLI envelope paths such as results.id or meta.source are not valid selectors")
	rootCmd.PersistentFlags().BoolVar(&flags.yes, "yes", false, "Explicitly consent to production writes and skip confirmation prompts")
	rootCmd.PersistentFlags().BoolVar(&noColor, "no-color", false, "Disable colored output")
	rootCmd.PersistentFlags().BoolVar(&humanFriendly, "human-friendly", false, "Enable colored output and rich formatting")
	rootCmd.PersistentFlags().BoolVar(&flags.agent, "agent", false, "Set agent-friendly defaults (--json --compact --no-input --no-color); production writes still require --yes")
	rootCmd.PersistentFlags().BoolVar(&flags.allowPartialFailure, "allow-partial-failure", false, "Downgrade response-body partial-failure (e.g. partialFailureError) to a warning instead of a non-zero exit")
	rootCmd.PersistentFlags().StringVar(&flags.dataSource, "data-source", "auto", "Data source for read commands: auto (live with local fallback), live (API only), local (synced data only)")
	rootCmd.PersistentFlags().StringVar(&flags.profileName, "profile", "", "Apply values from a saved profile (see 'straddle profile list')")
	rootCmd.PersistentFlags().StringVar(&flags.deliverSpec, "deliver", "", "Route output to a sink: stdout (default), file:<path>, webhook:<url>")
	rootCmd.PersistentFlags().Float64Var(&flags.rateLimit, "rate-limit", 0, "Max requests per second (0 to disable)")
	rootCmd.PersistentFlags().StringVar(&flags.straddleAccount, "account", "", "Embedded account id sent as the Straddle-Account-Id header (Embed platform scoping)")

	rootCmd.PersistentPreRunE = func(cmd *cobra.Command, args []string) error {
		if flags.deliverSpec != "" {
			sink, err := ParseDeliverSink(flags.deliverSpec)
			if err != nil {
				return err
			}
			flags.deliverSink = sink
			if sink.Scheme != "stdout" && sink.Scheme != "" {
				flags.deliverBuf = &bytes.Buffer{}
				cmd.SetOut(&syncWriter{w: io.MultiWriter(os.Stdout, flags.deliverBuf)})
			}
		}
		if flags.profileName != "" {
			profile, err := GetProfile(flags.profileName)
			if err != nil {
				return err
			}
			if profile == nil {
				available := ListProfileNames()
				if len(available) == 0 {
					return fmt.Errorf("profile %q not found (no profiles saved yet; run '%s profile save <name> --<flag> <value>')", flags.profileName, cmd.Root().Name())
				}
				return fmt.Errorf("profile %q not found; available: %s", flags.profileName, strings.Join(available, ", "))
			}
			if err := ApplyProfileToFlags(cmd, profile); err != nil {
				return err
			}
		}
		if err := cliutil.ValidateRateLimit(flags.rateLimit); err != nil {
			return usageErr(err)
		}
		if cmd.Flags().Changed("env") || flags.environment != "" {
			env, err := config.ValidateEnvironment(flags.environment)
			if err != nil {
				return usageErr(err)
			}
			flags.environment = env
		}
		if rawEnv := strings.TrimSpace(os.Getenv("STRADDLE_ENVIRONMENT")); rawEnv != "" {
			if _, err := config.ValidateEnvironment(rawEnv); err != nil {
				return usageErr(err)
			}
		}
		if flags.agent {
			if !cmd.Flags().Changed("json") {
				flags.asJSON = true
			}
			if !cmd.Flags().Changed("compact") {
				flags.compact = true
			}
			if !cmd.Flags().Changed("no-input") {
				flags.noInput = true
			}
			if !cmd.Flags().Changed("no-color") {
				noColor = true
			}
		}
		switch flags.dataSource {
		case "auto", "live", "local":
			// valid
		default:
			return fmt.Errorf("invalid --data-source value %q: must be auto, live, or local", flags.dataSource)
		}
		// Resolve the Straddle-Account-Id header for this command (gated by
		// integration type); runs after profile application so a profile-set
		// --account is honored. See straddle_account.go.
		if err := resolveStraddleAccount(cmd, flags, args); err != nil {
			return err
		}
		// Record the resource name for human detail-card titling (cosmetic;
		// read only on the --human-friendly TTY path). Empty for commands
		// without a straddle:endpoint annotation.
		currentResource = resourceFromEndpoint(cmd.Annotations["straddle:endpoint"])
		flags.confirmWrite = productionWriteConfirmation(cmd, flags)
		// Resolve the Cobra output writer so helpers without a *cobra.Command
		// reference can route output through the same writer --deliver captured
		// above via cmd.SetOut(io.MultiWriter(os.Stdout, deliverBuf)).
		flags.out = cmd.OutOrStdout()
		return nil
	}
	rootCmd.AddCommand(newAccountsCmd(flags))
	rootCmd.AddCommand(newBridgeCmd(flags))
	rootCmd.AddCommand(newChargesCmd(flags))
	rootCmd.AddCommand(newCustomersCmd(flags))
	rootCmd.AddCommand(newFundingEventsCmd(flags))
	rootCmd.AddCommand(newLinkedBankAccountsCmd(flags))
	rootCmd.AddCommand(newOrganizationsCmd(flags))
	rootCmd.AddCommand(newPaykeysCmd(flags))
	rootCmd.AddCommand(newPayoutsCmd(flags))
	rootCmd.AddCommand(newRepresentativesCmd(flags))
	rootCmd.AddCommand(newDoctorCmd(flags))
	rootCmd.AddCommand(newAuthCmd(flags))
	rootCmd.AddCommand(newMCPCmd(flags))
	rootCmd.AddCommand(newAgentContextCmd(rootCmd))
	rootCmd.AddCommand(newProfileCmd(flags))
	rootCmd.AddCommand(newFeedbackCmd(flags))
	rootCmd.AddCommand(newWhichCmd(flags))
	rootCmd.AddCommand(newImportCmd(flags))
	rootCmd.AddCommand(newSearchCmd(flags))
	rootCmd.AddCommand(newSyncCmd(flags))
	rootCmd.AddCommand(newTailCmd(flags))
	rootCmd.AddCommand(newEventsCmd(flags))
	rootCmd.AddCommand(newWebhookCmd(flags))
	rootCmd.AddCommand(newAnalyticsCmd(flags))
	rootCmd.AddCommand(newWorkflowCmd(flags))
	rootCmd.AddCommand(newAPICmd(flags))
	rootCmd.AddCommand(newReportsPromotedCmd(flags))
	// Novel features (hand-authored; see straddle_*.go).
	rootCmd.AddCommand(newReconcileCmd(flags))
	rootCmd.AddCommand(newPipelineCmd(flags))
	rootCmd.AddCommand(newReturnsCmd(flags))
	rootCmd.AddCommand(newReviewQueueCmd(flags))
	rootCmd.AddCommand(newCashflowCmd(flags))
	rootCmd.AddCommand(newExpiringCmd(flags))
	rootCmd.AddCommand(newSandboxCmd(flags))
	rootCmd.AddCommand(newSQLCmd(flags))
	rootCmd.AddCommand(newSetupCmd(flags))
	rootCmd.AddCommand(newUseAccountCmd(flags))
	rootCmd.AddCommand(newVersionCliCmd())
	rootCmd.AddCommand(newWizardCmd())
	installGeneratedEndpoints(rootCmd, flags)

	return rootCmd
}

func ExitCode(err error) int {
	var codeErr *cliError
	if As(err, &codeErr) {
		return codeErr.code
	}
	return 1
}

func (f *rootFlags) loadConfig() (*config.Config, error) {
	if f.environment != "" {
		if _, err := config.ValidateEnvironment(f.environment); err != nil {
			return nil, usageErr(err)
		}
	}
	cfg, err := config.Load(f.configPath)
	if err != nil {
		if errors.Is(err, config.ErrInvalidEnvironment) {
			return nil, usageErr(err)
		}
		return nil, configErr(err)
	}
	if f.environment != "" {
		if err := cfg.SetRuntimeEnvironment(f.environment); err != nil {
			return nil, usageErr(err)
		}
	}
	return cfg, nil
}

func (f *rootFlags) newClient() (*client.Client, error) {
	cfg, err := f.loadConfig()
	if err != nil {
		return nil, err
	}
	if err := cfg.ValidateActiveAuth(); err != nil {
		return nil, authErr(err)
	}
	applyStraddleAccount(cfg, f)
	c := client.New(cfg, f.timeout, f.rateLimit)
	c.Version = Version()
	c.DryRun = f.dryRun
	c.NoCache = f.noCache
	c.ConfirmWrite = f.confirmWrite
	// A 307/308 can preserve a write while changing its destination. Apply
	// consent to that resolved target as well, after the client's auth policy.
	checkRedirect := c.HTTPClient.CheckRedirect
	c.HTTPClient.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if err := checkRedirect(req, via); err != nil {
			return err
		}
		switch req.Method {
		case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
			if f.confirmWrite != nil {
				return client.NonRetryable(f.confirmWrite(req.Method, req.URL.String()))
			}
		}
		return nil
	}
	return c, nil
}

func (f *rootFlags) printJSON(w *cobra.Command, v any) error {
	return printJSONFiltered(w.OutOrStdout(), v, f)
}

func (f *rootFlags) printTable(w *cobra.Command, headers []string, rows [][]string) error {
	if f.asJSON {
		return fmt.Errorf("use printJSON for JSON output")
	}
	tw := tabwriter.NewWriter(w.OutOrStdout(), 2, 4, 2, ' ', 0)
	header := ""
	for i, h := range headers {
		if i > 0 {
			header += "\t"
		}
		header += h
	}
	fmt.Fprintln(tw, header)
	for _, row := range rows {
		line := ""
		for i, cell := range row {
			if i > 0 {
				line += "\t"
			}
			line += cell
		}
		fmt.Fprintln(tw, line)
	}
	return tw.Flush()
}

func newVersionCliCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print version",
		Run: func(cmd *cobra.Command, args []string) {
			fmt.Printf("straddle %s\n", Version())
		},
	}
}
