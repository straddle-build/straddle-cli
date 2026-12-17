// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"

	"github.com/spf13/cobra"
	"github.com/straddle-build/straddle-cli/internal/cliutil"
	"github.com/straddle-build/straddle-cli/internal/config"
	"github.com/straddle-build/straddle-cli/internal/straddleacct"
)

func newAuthCmd(flags *rootFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "auth",
		Short: "Manage authentication for Straddle",
		RunE:  parentNoSubcommandRunE(flags),
	}

	cmd.AddCommand(newAuthSetupCmd(flags))
	cmd.AddCommand(newAuthLoginCmd(flags))
	cmd.AddCommand(newAuthStatusCmd(flags))
	cmd.AddCommand(newAuthSetTokenCmd(flags))
	cmd.AddCommand(newAuthLogoutCmd(flags))
	cmd.AddCommand(newAuthWriteEnvCmd(flags))

	return cmd
}

// newAuthSetupCmd prints concrete steps for getting a credential. Side-effect
// rule: print by default, --launch opt-in to open the URL, short-circuit when
// the verifier is running this in a sandboxed subprocess.
func newAuthSetupCmd(_ *rootFlags) *cobra.Command {
	var launch bool
	cmd := &cobra.Command{
		Use:     "setup",
		Short:   "Print steps for obtaining a credential (use --launch to open the URL)",
		Example: "  straddle auth setup\n  straddle auth setup --launch",
		RunE: func(cmd *cobra.Command, args []string) error {
			w := cmd.OutOrStdout()
			fmt.Fprintln(w, "Get a key at: https://dashboard.straddle.com")
			fmt.Fprintln(w, "")
			fmt.Fprintln(w, "Then set:")
			fmt.Fprintln(w, "  export STRADDLE_API_KEY=\"<your-token>\"")
			fmt.Fprintln(w, "  straddle auth set-token --stdin   # pipe token via stdin")
			fmt.Fprintln(w, "")
			fmt.Fprintln(w, "Docs: https://docs.straddle.com/api-reference/authentication")
			if !launch {
				return nil
			}
			launchURL := "https://dashboard.straddle.com"
			if cliutil.IsVerifyEnv() {
				fmt.Fprintf(w, "would launch: %s\n", launchURL)
				return nil
			}
			if err := openSetupURL(launchURL); err != nil {
				fmt.Fprintf(cmd.ErrOrStderr(), "could not open browser automatically: %v\nopen this URL manually: %s\n", err, launchURL)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&launch, "launch", false, "Open the setup URL in your default browser")
	return cmd
}

// openSetupURL opens url in the OS default browser. Per the side-effect rule,
// the caller short-circuits with cliutil.IsVerifyEnv() before this is reached.
func openSetupURL(url string) error {
	var c *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		c = exec.Command("open", url) //nolint:gosec // url is the hardcoded dashboard constant
	case "linux":
		c = exec.Command("xdg-open", url) //nolint:gosec // url is the hardcoded dashboard constant
	case "windows":
		c = exec.Command("rundll32", "url.dll,FileProtocolHandler", url) //nolint:gosec // url is the hardcoded dashboard constant
	default:
		return fmt.Errorf("unsupported OS: %s", runtime.GOOS)
	}
	return c.Start()
}

type authWorkspaceJSON struct {
	BusinessName   string  `json:"business_name"`
	WorkspaceType  string  `json:"workspace_type"`
	OrganizationID *string `json:"organization_id"`
	AccountID      *string `json:"account_id"`
	PlatformID     *string `json:"platform_id"`
}

func nullableStringPtr(s string) *string {
	if s == "" {
		return nil
	}
	v := s
	return &v
}

func workspaceToJSON(ws *straddleacct.Workspace) *authWorkspaceJSON {
	if ws == nil {
		return nil
	}
	return &authWorkspaceJSON{
		BusinessName:   ws.BusinessName,
		WorkspaceType:  ws.WorkspaceType,
		OrganizationID: nullableStringPtr(ws.OrganizationID),
		AccountID:      nullableStringPtr(ws.AccountID),
		PlatformID:     nullableStringPtr(ws.PlatformID),
	}
}

func newAuthStatusCmd(flags *rootFlags) *cobra.Command {
	return &cobra.Command{
		Use:     "status",
		Short:   "Show authentication status",
		Example: "  straddle auth status\n  straddle auth status --env production --json",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := flags.loadConfig()
			if err != nil {
				return err
			}
			platformCtx, err := straddleacct.LoadContextForConfig(flags.configPath)
			if err != nil {
				return configErr(err)
			}

			w := cmd.OutOrStdout()
			header := cfg.AuthHeader()
			mismatchErr := cfg.ValidateActiveAuth()
			authed := header != "" && mismatchErr == nil
			env := cfg.Environment()
			if env != config.EnvSandbox {
				platformCtx.Workspace = nil
			}
			envsConfigured := cfg.EnvironmentsConfigured()

			if flags.asJSON {
				out := map[string]any{
					"authenticated":           authed,
					"verified":                false,
					"source":                  cfg.AuthSource,
					"config":                  cfg.Path,
					"environment":             env,
					"environments_configured": envsConfigured,
				}
				if ws := workspaceToJSON(platformCtx.Workspace); ws != nil {
					out["workspace"] = ws
				}
				if printErr := printJSONFiltered(w, out, flags); printErr != nil {
					return printErr
				}
				if mismatchErr != nil {
					return authErr(mismatchErr)
				}
				if !authed {
					return authErr(fmt.Errorf("no credentials configured"))
				}
				return nil
			}
			if mismatchErr != nil {
				fmt.Fprintln(w, red("Not authenticated"))
				fmt.Fprintf(w, "  Environment: %s\n", env)
				return authErr(mismatchErr)
			}
			if !authed {
				fmt.Fprintln(w, red("Not authenticated"))
				fmt.Fprintf(w, "  Environment: %s\n", env)
				fmt.Fprintln(w, "")
				fmt.Fprintln(w, "Set your token:")
				fmt.Fprintln(w, "  export STRADDLE_API_KEY=\"your-token-here\"")
				fmt.Fprintln(w, "  straddle auth set-token --stdin   # pipe token via stdin")
				return authErr(fmt.Errorf("no credentials configured"))
			}

			fmt.Fprintln(w, green("Credentials present (not verified)"))
			fmt.Fprintf(w, "  Environment: %s\n", env)
			fmt.Fprintf(w, "  Source: %s\n", cfg.AuthSource)
			fmt.Fprintf(w, "  Config: %s\n", cfg.Path)
			if platformCtx.Workspace != nil && platformCtx.Workspace.BusinessName != "" {
				fmt.Fprintf(w, "  Workspace: %s (%s)\n", platformCtx.Workspace.BusinessName, platformCtx.Workspace.WorkspaceType)
			}
			return nil
		},
	}
}

const maxSetTokenStdinBytes = 64 * 1024

func newAuthSetTokenCmd(flags *rootFlags) *cobra.Command {
	var useStdin bool
	cmd := &cobra.Command{
		Use:   "set-token [<token>]",
		Short: "Save an API token to the config file",
		Long: `Save an API token to the config file.

Pass --stdin to read the token from standard input (max 64 KiB; trailing
newlines are trimmed) so the secret does not appear in command arguments,
shell history, or process listings.`,
		Example: `  printf '%s\n' "$STRADDLE_API_KEY" | straddle auth set-token --stdin
  op read "op://Vault/Straddle/api-key" | straddle auth set-token --stdin
  straddle auth set-token --stdin < /path/to/token-file`,
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			token, err := resolveSetToken(useStdin, cmd.InOrStdin(), args)
			if err != nil {
				return err
			}

			cfg, err := flags.loadConfig()
			if err != nil {
				return err
			}
			env := cfg.Environment()
			if err := cfg.SaveEnvironmentKey(env, token); err != nil {
				return configErr(fmt.Errorf("saving token: %w", err))
			}

			// JSON envelope: {saved, environment, config_path}.
			if flags.asJSON {
				return printWriteJSONFiltered(cmd.OutOrStdout(), map[string]any{
					"saved":       true,
					"environment": env,
					"config_path": cfg.Path,
				}, flags)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Token saved to %s (%s)\n", cfg.Path, env)
			return nil
		},
	}
	cmd.Flags().BoolVar(&useStdin, "stdin", false, "Read API token from stdin (max 64 KiB)")
	return cmd
}

func resolveSetToken(useStdin bool, r io.Reader, args []string) (string, error) {
	if useStdin && len(args) > 0 {
		return "", usageErr(errors.New("cannot pass both a positional token argument and --stdin"))
	}
	if !useStdin {
		switch len(args) {
		case 0:
			return "", usageErr(errors.New("token is required (pass a <token> argument or --stdin)"))
		case 1:
			if strings.TrimSpace(args[0]) == "" {
				return "", usageErr(errors.New("token must not be empty"))
			}
			return args[0], nil
		default:
			return "", usageErr(fmt.Errorf("accepts at most 1 argument, received %d", len(args)))
		}
	}

	raw, err := io.ReadAll(io.LimitReader(r, maxSetTokenStdinBytes+1))
	if err != nil {
		return "", fmt.Errorf("reading token from stdin: %w", err)
	}
	if len(raw) > maxSetTokenStdinBytes {
		return "", usageErr(fmt.Errorf("token from stdin exceeds maximum size of %d bytes (64 KiB)", maxSetTokenStdinBytes))
	}
	token := strings.TrimRight(string(raw), "\r\n")
	if strings.TrimSpace(token) == "" {
		return "", usageErr(errors.New("token from stdin must not be empty"))
	}
	return token, nil
}

func newAuthLogoutCmd(flags *rootFlags) *cobra.Command {
	return &cobra.Command{
		Use:     "logout",
		Short:   "Clear stored credentials",
		Example: "  straddle auth logout",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := flags.loadConfig()
			if err != nil {
				return err
			}
			envScoped := cmd.Flags().Changed("env")
			if envScoped {
				if err := cfg.ClearEnvironmentKey(cfg.Environment()); err != nil {
					return configErr(fmt.Errorf("clearing token: %w", err))
				}
			} else {
				if err := cfg.ClearTokens(); err != nil {
					return configErr(fmt.Errorf("clearing tokens: %w", err))
				}
			}

			envStillSet := ""
			if os.Getenv("STRADDLE_API_KEY") != "" {
				envStillSet = "STRADDLE_API_KEY"
			}

			// JSON envelope: {cleared: true, environment?: "...", note?: "<env_var> env var is still set"}.
			if flags.asJSON {
				out := map[string]any{"cleared": true}
				if envScoped {
					out["environment"] = cfg.Environment()
				}
				if envStillSet != "" {
					out["note"] = envStillSet + " env var is still set"
				}
				return printWriteJSONFiltered(cmd.OutOrStdout(), out, flags)
			}

			if envStillSet != "" {
				fmt.Fprintf(cmd.OutOrStdout(), "Config cleared. Note: %s env var is still set.\n", envStillSet)
				return nil
			}
			if envScoped {
				fmt.Fprintf(cmd.OutOrStdout(), "Logged out of %s. Credentials cleared.\n", cfg.Environment())
				return nil
			}
			fmt.Fprintln(cmd.OutOrStdout(), "Logged out. Credentials cleared.")
			return nil
		},
	}
}
