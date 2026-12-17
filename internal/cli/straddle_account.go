// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.
//
// Per-call Straddle-Account-Id header for Embed platform scoping.
//
// A platform call must name the embedded account it acts on behalf of. The
// shared client applies cfg.Headers to every request, so injecting the
// header through newClient reaches every endpoint command without editing each
// per-command file. resolveStraddleAccount runs in the root PersistentPreRunE:
// it finds the command's registered contract surface, applies integration-type
// policy to that surface's account-header capability, then resolves the value
// from --account or the sticky current account. Commands without a registered
// surface retain the resource-level fallback used by internal and raw API
// commands. See https://docs.straddle.com/guides/embed/api-headers
// and internal/straddleacct.
package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/straddle-build/straddle-cli/internal/config"
	"github.com/straddle-build/straddle-cli/internal/straddleacct"
)

// straddleAccountHeader scopes a platform API call to one embedded account.
const straddleAccountHeader = straddleacct.Header

// resolveStraddleAccount classifies the running command against the configured
// integration type and resolves the Straddle-Account-Id value to send. It
// stashes the result on flags for newClient to apply, or returns an actionable
// usage error when the account is required-but-missing or forbidden-but-given.
func resolveStraddleAccount(cmd *cobra.Command, f *rootFlags, args []string) error {
	if cmd.Name() == "setup" || cmd.Name() == "use-account" || cmd.Parent() != nil && cmd.Parent().Name() == "auth" {
		// Saving either TOML document over the other discards credentials
		// or account scoping. Check aliases as well as a not-yet-created path.
		credentials := config.ResolvePath(f.configPath)
		platform := straddleacct.ContextPathForConfig(f.configPath)
		credInfo, _ := os.Stat(credentials)
		platformInfo, _ := os.Stat(platform)
		if filepath.Clean(credentials) == filepath.Clean(platform) || os.SameFile(credInfo, platformInfo) {
			return configErr(errors.New("credentials and platform settings must use different files; set STRADDLE_PLATFORM_CONFIG to a separate path"))
		}
	}
	ctx, err := straddleacct.LoadContextForConfig(f.configPath)
	if err != nil {
		return err
	}
	// One platform-context read serves both the header decision and the
	// command's local store scope, so a concurrent use-account cannot
	// split them.
	recordStoreSelection(cmd, f, ctx)
	// Local-store commands take --account as their store context and send
	// no header of their own; sync resolves the header per request.
	if cmd.Annotations[storeScopeAnnotation] == "true" {
		f.straddleAccountResolved = ""
		return nil
	}
	// `straddle api` with anything other than exactly `<HTTP_METHOD> /path`
	// is a local-only browse (listing interfaces or an interface's methods):
	// it makes no network call, so account-scope policy has nothing to gate.
	// Skip Classify/Resolve (and therefore skip rejecting an explicit
	// --account on these forms), matching the sticky/profile behavior that
	// already passes silently. See api_discovery.go's RunE for the same
	// reshape: a recognized HTTP method dispatches to runAPIPassthrough,
	// everything else prints from the in-memory cobra tree.
	if cmd.Name() == "api" {
		if len(args) != 2 {
			f.straddleAccountResolved = ""
			return nil
		}
		if _, ok := normalizeRawAPIMethod(args[0]); !ok || !strings.HasPrefix(args[1], "/") {
			f.straddleAccountResolved = ""
			return nil
		}
	}
	path, method, acceptsHeader := straddleAccountPolicyTarget(cmd, args)
	decision := straddleacct.Classify(
		path,
		method,
		ctx.IntegrationType,
		acceptsHeader,
	)
	value, _, rerr := straddleacct.Resolve(
		decision,
		f.straddleAccount,
		cmd.Flags().Changed("account"),
		ctx.CurrentAccount,
	)
	if rerr != nil {
		return accountPolicyErr(cmd, rerr)
	}
	f.straddleAccountResolved = value
	return nil
}

func straddleAccountPolicyTarget(cmd *cobra.Command, args []string) (string, string, bool) {
	path := cmd.Annotations["straddle:path"]
	method := cmd.Annotations["straddle:method"]
	if path != "" || method != "" {
		return path, method, acceptsAccountHeader(path, method)
	}
	if cmd.Name() == "tail" && len(args) > 0 {
		if p, err := syncResourcePath(args[0]); err == nil {
			return p, "GET", acceptsAccountHeader(p, "GET")
		}
	}
	if cmd.Name() == "import" && len(args) > 0 {
		if p, err := syncResourcePath(args[0]); err == nil {
			return p, "POST", acceptsAccountHeader(p, "POST")
		}
	}
	if cmd.Name() != "api" || len(args) != 2 {
		return path, method, false
	}
	rawMethod, ok := normalizeRawAPIMethod(args[0])
	if !ok || !strings.HasPrefix(args[1], "/") {
		return path, method, false
	}
	path = rawAPIPathForPolicy(args[1])
	return path, rawMethod, straddleacct.FallbackAcceptsHeader(path)
}

// acceptsAccountHeader reports the contract's header capability for an
// operation, falling back to the legacy resource-level capability for
// operations without a registered surface.
func acceptsAccountHeader(path, method string) bool {
	for _, registered := range registeredSurfaces() {
		if registered.Path == path && registered.Method == method {
			return registered.AcceptsAccountHeader
		}
	}
	return straddleacct.FallbackAcceptsHeader(path)
}

func rawAPIPathForPolicy(path string) string {
	cut := len(path)
	for _, marker := range []string{"?", "#"} {
		if idx := strings.Index(path, marker); idx >= 0 && idx < cut {
			cut = idx
		}
	}
	return path[:cut]
}

// accountPolicyErr turns a straddleacct.PolicyError into a usage error with a
// concrete next step. Non-policy errors pass through unchanged.
func accountPolicyErr(cmd *cobra.Command, err error) error {
	var pe *straddleacct.PolicyError
	if !errors.As(err, &pe) {
		return err
	}
	if pe.Reason == "required" {
		name := cmd.Root().Name()
		return usageErr(fmt.Errorf("%s\nset one with '%s use-account <acct_id>', pass --account <acct_id>, or run '%s setup' if you are not a platform",
			pe.Message, name, name))
	}
	return usageErr(err)
}

// applyStraddleAccount injects the resolved Straddle-Account-Id onto the
// request headers. No-op when nothing was resolved.
func applyStraddleAccount(cfg *config.Config, f *rootFlags) {
	if f == nil || f.straddleAccountResolved == "" {
		return
	}
	if cfg.Headers == nil {
		cfg.Headers = map[string]string{}
	}
	cfg.Headers[straddleAccountHeader] = f.straddleAccountResolved
}
