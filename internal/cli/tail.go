// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/spf13/cobra"
)

func newTailCmd(flags *rootFlags) *cobra.Command {
	var resource string
	var interval time.Duration
	var follow bool

	cmd := &cobra.Command{
		Use:         "tail [resource]",
		Short:       "Stream live changes by polling the API at regular intervals",
		Annotations: map[string]string{"mcp:read-only": "true"},
		Long: `Tail polls a syncable resource endpoint and emits records as NDJSON to stdout
for piping to other tools. Valid resources: accounts, customers,
funding-events, linked-bank-accounts, organizations, paykeys, payments,
representatives.

By default, tail polls continuously at --interval and shuts down gracefully on
SIGTERM/SIGINT. Pass --follow=false to perform a single poll and exit.

For payment-lifecycle webhook events and polling notification streams, use
` + "`straddle events tail`" + ` instead.`,
		Example: `  # Poll customers every 10 seconds
  straddle tail customers --interval 10s

  # Fetch payments once and exit
  straddle tail payments --follow=false

  # Poll paykeys every 30 seconds and filter with jq
  straddle tail paykeys --interval 30s | jq '.data'`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 {
				resource = args[0]
			}
			// JSON help envelope: when called with no resource AND --json,
			// surface the list of known resources so agents can discover
			// what to pass without parsing a usage error message.
			// Envelope: {resources: [...], note}.
			if resource == "" && flags.asJSON {
				return printJSONFiltered(cmd.OutOrStdout(), map[string]any{
					"resources": tailKnownResources(),
					"note":      "tail requires a resource name; pass one of the listed names",
				}, flags)
			}
			if resource == "" {
				return fmt.Errorf("resource name required (e.g., 'tail customers')")
			}

			c, err := flags.newClient()
			if err != nil {
				return err
			}
			c.NoCache = true

			// Reuse sync's resource->path table so the request targets the
			// versioned, underscored endpoint the API actually exposes
			// (e.g. "funding-events" -> "/v1/funding_events") instead of the
			// unversioned, hyphenated path "/" + resource would produce.
			path, err := syncResourcePath(resource)
			if err != nil {
				return fmt.Errorf("unknown tail resource %q: %w", resource, err)
			}

			enc := json.NewEncoder(cmd.OutOrStdout())

			if !follow {
				if err := fetchAndEmit(c, path, enc); err != nil {
					return classifyAPIError(err, flags)
				}
				return nil
			}

			sig := make(chan os.Signal, 1)
			signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)

			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			fmt.Fprintf(os.Stderr, "Tailing %s every %s (Ctrl+C to stop)\n", resource, interval)

			// Initial fetch
			if err := fetchAndEmit(c, path, enc); err != nil {
				fmt.Fprintf(os.Stderr, "warning: initial fetch failed: %v\n", err)
			}

			for {
				select {
				case <-sig:
					fmt.Fprintln(os.Stderr, "\nShutting down gracefully...")
					return nil
				case <-ticker.C:
					if err := fetchAndEmit(c, path, enc); err != nil {
						fmt.Fprintf(os.Stderr, "warning: poll failed: %v\n", err)
					}
				}
			}
		},
	}

	cmd.Flags().StringVar(&resource, "resource", "", "Resource type to tail")
	cmd.Flags().DurationVar(&interval, "interval", 10*time.Second, "Poll interval")
	cmd.Flags().BoolVar(&follow, "follow", true, "Keep running (set --follow=false for single poll)")

	return cmd
}

// tailKnownResources returns the resource names tail can stream: the
// resources with a flat GET list endpoint. This is exactly sync's
// defaultSyncResources, which is also the set syncResourcePath maps to a
// "/v1/<resource>" path (with the hyphen->underscore translation baked in).
// Resources that require path parameters or have no flat list endpoint
// (account-settings, bridge, charges, funding-event-payments, payouts,
// reports) are omitted because tail cannot stream them — advertising them
// would produce silent "poll failed" warnings with no events.
func tailKnownResources() []string {
	return defaultSyncResources()
}

func fetchAndEmit(c interface {
	Get(string, map[string]string) (json.RawMessage, error)
}, path string, enc *json.Encoder) error {
	data, err := c.Get(path, nil)
	if err != nil {
		return err
	}

	var items []json.RawMessage
	if err := json.Unmarshal(data, &items); err != nil {
		event := map[string]any{
			"event":     "data",
			"timestamp": time.Now().UTC().Format(time.RFC3339),
			"data":      json.RawMessage(data),
		}
		return enc.Encode(event)
	}

	for _, item := range items {
		event := map[string]any{
			"event":     "data",
			"timestamp": time.Now().UTC().Format(time.RFC3339),
			"data":      item,
		}
		if err := enc.Encode(event); err != nil {
			return err
		}
	}
	return nil
}
