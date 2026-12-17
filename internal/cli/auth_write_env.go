// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

package cli

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
	"github.com/straddle-build/straddle-cli/internal/cliutil"
	"github.com/straddle-build/straddle-cli/internal/config"
)

const (
	envVarStraddleEnvironment = "STRADDLE_ENVIRONMENT"
	envVarStraddleAPIKey      = "STRADDLE_API_KEY" //nolint:gosec // environment variable name, not a credential value
)

func newAuthWriteEnvCmd(flags *rootFlags) *cobra.Command {
	var filePath string
	var force bool

	cmd := &cobra.Command{
		Use:   "write-env",
		Short: "Write saved Sandbox credentials to a gitignored .env file",
		Long: `Write STRADDLE_ENVIRONMENT=sandbox and your saved Sandbox STRADDLE_API_KEY
to a local gitignored .env file (default .env.local).

This command writes Sandbox credentials only and fails closed unless the target
file is ignored by Git and untracked.`,
		Example: `  straddle auth write-env --file .env.local
  straddle auth write-env --file .env.local --force
  straddle auth write-env --file .env.local --dry-run --json`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if strings.TrimSpace(filePath) == "" {
				return usageErr(errors.New("--file path must not be empty"))
			}

			cfg, err := flags.loadConfig()
			if err != nil {
				return err
			}
			if cfg.Environment() != config.EnvSandbox {
				return usageErr(errors.New("auth write-env writes Sandbox credentials only; Production keys are never written to local .env files"))
			}

			sandboxKey, err := cfg.SavedKeyForEnvironment(config.EnvSandbox)
			if err != nil {
				return configErr(err)
			}
			if sandboxKey == "" {
				return authErr(errors.New("no saved Sandbox credentials configured\nhint: run 'straddle auth login' or 'straddle auth set-token --stdin'"))
			}

			absPath, err := resolveAndVerifyGitIgnoredEnvPath(filePath)
			if err != nil {
				return configErr(err)
			}

			pairs := []cliutil.EnvPair{
				{Key: envVarStraddleEnvironment, Value: config.EnvSandbox},
				{Key: envVarStraddleAPIKey, Value: sandboxKey},
			}
			res, err := cliutil.WriteEnvSecrets(absPath, pairs, force, flags.dryRun, []string{envVarStraddleAPIKey})
			if err != nil {
				return configErr(err)
			}

			keys := []string{envVarStraddleEnvironment, envVarStraddleAPIKey}
			if flags.asJSON {
				out := map[string]any{
					"written": res.Written,
					"path":    absPath,
					"keys":    keys,
				}
				if res.AlreadySet {
					out["reason"] = "already_set"
				}
				if flags.dryRun && !res.AlreadySet {
					out["dry_run"] = true
				}
				return printWriteJSONFiltered(cmd.OutOrStdout(), out, flags)
			}

			w := cmd.OutOrStdout()
			switch {
			case res.AlreadySet:
				fmt.Fprintf(w, "Sandbox credentials already set in %s (no changes)\n", absPath)
			case flags.dryRun:
				fmt.Fprintf(w, "Dry run: would write %s to %s\n", strings.Join(keys, ", "), absPath)
			default:
				fmt.Fprintf(w, "Wrote %s to %s\n", strings.Join(keys, ", "), absPath)
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&filePath, "file", ".env.local", "Path to gitignored .env file to update")
	cmd.Flags().BoolVar(&force, "force", false, "Replace existing conflicting values in the target file")
	return cmd
}

func resolveAndVerifyGitIgnoredEnvPath(filePath string) (string, error) {
	absPath, err := filepath.Abs(filePath)
	if err != nil {
		return "", fmt.Errorf("resolving env file path: %w", err)
	}
	if info, statErr := os.Lstat(absPath); statErr == nil {
		if !info.Mode().IsRegular() {
			return "", errors.New("env file must be a regular file, not a symlink or directory")
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return "", fmt.Errorf("inspecting env file path: %w", statErr)
	}

	dir := filepath.Dir(absPath)
	dirInfo, err := os.Stat(dir)
	if err != nil {
		return "", fmt.Errorf("inspecting target directory %s: %w", dir, err)
	}
	if !dirInfo.IsDir() {
		return "", fmt.Errorf("target parent %s is not a directory", dir)
	}

	base := filepath.Base(absPath)

	// Git hooks and automation can redirect Git to a different worktree
	// or index. Never certify a target against that alternate view.
	for _, key := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_COMMON_DIR"} {
		if os.Getenv(key) != "" {
			return "", fmt.Errorf("unset %s before writing credentials so Git can verify the target repository", key)
		}
	}

	// Confirm the target is NOT tracked by Git (even if it also matches .gitignore).
	trackedCmd := exec.Command("git", "-C", dir, "--literal-pathspecs", "ls-files", "--", base) //nolint:gosec // fixed Git command and literal filename
	tracked, err := trackedCmd.Output()
	if err != nil {
		return "", fmt.Errorf("could not check whether Git tracks %s: %w", absPath, err)
	}
	if len(tracked) != 0 {
		return "", fmt.Errorf("%s is tracked by Git; remove it from the index and add it to .gitignore before writing credentials", absPath)
	}

	// Verify the target is matched by .gitignore inside a Git repository.
	ignoreCmd := exec.Command("git", "-C", dir, "check-ignore", "-q", "--", base) //nolint:gosec // args are fixed git subcommand plus user-selected file path
	if err := ignoreCmd.Run(); err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return "", errors.New("git is required to verify .gitignore before writing credentials")
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			return "", fmt.Errorf("%s is not ignored by .gitignore; add %s to .gitignore before writing credentials", absPath, base)
		}
		return "", fmt.Errorf("could not verify .gitignore for %s (target directory must be inside a Git repository): %w", absPath, err)
	}

	return absPath, nil
}
