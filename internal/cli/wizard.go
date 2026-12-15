// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"
)

const (
	wizardBinName           = "straddle-wizard"
	wizardNPXPackage        = "@straddlecom/wizard@latest"
	wizardCommandEnvVar     = "STRADDLE_WIZARD_COMMAND"
	wizardCommandEnvValue   = "straddle wizard"
	wizardMinNodeMajor      = 22
	wizardMinNodeMinor      = 18
	nodeVersionProbeTimeout = 5 * time.Second
)

type wizardTarget struct {
	binary string
	args   []string
}

func newWizardCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "wizard [args...]",
		Short: "Launch Straddle Wizard to set up or update a Straddle integration",
		Long: `Launch Straddle Wizard directly from the Straddle CLI.

All subcommands and flags (such as resume, ask, --help, --plain, --json,
and --dir) are forwarded directly to Straddle Wizard without requiring
Straddle credentials, a CLI profile, or the local SQLite store.

Uses a locally installed straddle-wizard executable on PATH when present,
otherwise launches @straddlecom/wizard@latest via npx (requires Node.js 22.18+).`,
		DisableFlagParsing: true,
		SilenceErrors:      true,
		SilenceUsage:       true,
		// Override root PersistentPreRunE so wizard never loads profiles,
		// platform account context, or the local SQLite store.
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			return runWizard(cmd, args)
		},
	}
}

func runWizard(cmd *cobra.Command, args []string) error {
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	stdin := cmd.InOrStdin()
	stdout := cmd.OutOrStdout()
	errOut := unwrapStdioWriter(cmd.ErrOrStderr())

	target, err := resolveWizardTarget(ctx, args, exec.LookPath, probeNodeVersion, isRegularFile)
	if err != nil {
		_, _ = fmt.Fprintln(errOut, err)
		return &cliError{code: 1, err: err}
	}

	env := withEnv(os.Environ(), wizardCommandEnvVar, wizardCommandEnvValue)
	if stdin == os.Stdin && stdout == os.Stdout && errOut == os.Stderr {
		if attempted, execErr := execWizardInPlace(target.binary, target.args, env); attempted {
			launchErr := fmt.Errorf("failed to launch Straddle Wizard (%s): %w", target.binary, execErr)
			_, _ = fmt.Fprintln(errOut, launchErr)
			return &cliError{code: 1, err: launchErr}
		}
	}

	child := exec.CommandContext(ctx, target.binary, target.args...) //nolint:gosec // binary is resolved via LookPath for straddle-wizard, node, or npx; args are explicitly forwarded by straddle wizard
	child.Stdin = stdin
	child.Stdout = stdout
	child.Stderr = errOut
	child.Env = env

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	if err := child.Start(); err != nil {
		launchErr := fmt.Errorf("failed to launch Straddle Wizard (%s): %w", target.binary, err)
		_, _ = fmt.Fprintln(errOut, launchErr)
		return &cliError{code: 1, err: launchErr}
	}

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- child.Wait()
	}()

	var waitErr error
	for done := false; !done; {
		select {
		case waitErr = <-waitCh:
			done = true
		case sig := <-sigCh:
			if child.Process != nil {
				_ = child.Process.Signal(sig)
			}
		}
	}

	if waitErr == nil {
		return nil
	}
	var exitErr *exec.ExitError
	if errors.As(waitErr, &exitErr) {
		return &cliError{code: childExitCode(exitErr), err: waitErr}
	}
	_, _ = fmt.Fprintln(errOut, waitErr)
	return &cliError{code: 1, err: waitErr}
}

func resolveWizardTarget(
	ctx context.Context,
	userArgs []string,
	lookPath func(string) (string, error),
	nodeVersion func(context.Context, string) (string, error),
	fileExists func(string) bool,
) (wizardTarget, error) {
	if binPath, err := lookPath(wizardBinName); err == nil {
		if isWindowsBatchShim(binPath) {
			cliJS := filepath.Join(filepath.Dir(binPath), "node_modules", "@straddlecom", "wizard", "dist", "cli.js")
			if fileExists(cliJS) {
				if nodePath, nodeErr := lookPath("node"); nodeErr == nil {
					args := make([]string, 0, 1+len(userArgs))
					args = append(args, cliJS)
					args = append(args, userArgs...)
					return wizardTarget{binary: nodePath, args: args}, nil
				}
			}
		}
		return wizardTarget{
			binary: binPath,
			args:   append([]string(nil), userArgs...),
		}, nil
	}

	nodePath, err := lookPath("node")
	if err != nil {
		return wizardTarget{}, fmt.Errorf(
			"straddle wizard requires Node.js %d.%d or later (or %s on PATH), but node was not found on PATH.\nInstall Node.js %d.%d+ from https://nodejs.org, or install the standalone CLI with: npm install -g @straddlecom/wizard",
			wizardMinNodeMajor, wizardMinNodeMinor, wizardBinName, wizardMinNodeMajor, wizardMinNodeMinor,
		)
	}

	rawVersion, err := nodeVersion(ctx, nodePath)
	if err != nil {
		return wizardTarget{}, fmt.Errorf(
			"straddle wizard could not check the installed Node.js version (%w).\nInstall Node.js %d.%d+ from https://nodejs.org, or install the standalone CLI with: npm install -g @straddlecom/wizard",
			err, wizardMinNodeMajor, wizardMinNodeMinor,
		)
	}

	trimmedVersion := strings.TrimSpace(rawVersion)
	major, minor, ok := parseNodeVersion(trimmedVersion)
	if !ok {
		return wizardTarget{}, fmt.Errorf(
			"straddle wizard could not parse Node.js version %q.\nInstall Node.js %d.%d+ from https://nodejs.org, or install the standalone CLI with: npm install -g @straddlecom/wizard",
			trimmedVersion, wizardMinNodeMajor, wizardMinNodeMinor,
		)
	}
	if !meetsMinNodeVersion(major, minor) {
		return wizardTarget{}, fmt.Errorf(
			"straddle wizard requires Node.js %d.%d or later, but found Node.js %s.\nUpgrade Node.js from https://nodejs.org, or install the standalone CLI with: npm install -g @straddlecom/wizard",
			wizardMinNodeMajor, wizardMinNodeMinor, trimmedVersion,
		)
	}

	npxPath, err := lookPath("npx")
	if err != nil {
		return wizardTarget{}, fmt.Errorf(
			"straddle wizard requires npx (bundled with Node.js %d.%d+ / npm) or %s on PATH, but npx was not found on PATH.\nInstall Node.js %d.%d+ from https://nodejs.org, or install the standalone CLI with: npm install -g @straddlecom/wizard",
			wizardMinNodeMajor, wizardMinNodeMinor, wizardBinName, wizardMinNodeMajor, wizardMinNodeMinor,
		)
	}

	// On Windows, npm installs npx as a .cmd batch shim whose cmd.exe argument
	// parser splits characters like '&' (for example C:\R&D). Launching the
	// sibling npx-cli.js directly with node avoids cmd.exe completely.
	if isWindowsBatchShim(npxPath) {
		npxCLI := filepath.Join(filepath.Dir(npxPath), "node_modules", "npm", "bin", "npx-cli.js")
		if fileExists(npxCLI) {
			nodeArgs := make([]string, 0, 3+len(userArgs))
			nodeArgs = append(nodeArgs, npxCLI, "--yes", wizardNPXPackage)
			nodeArgs = append(nodeArgs, userArgs...)
			return wizardTarget{
				binary: nodePath,
				args:   nodeArgs,
			}, nil
		}
	}

	npxArgs := make([]string, 0, 2+len(userArgs))
	npxArgs = append(npxArgs, "--yes", wizardNPXPackage)
	npxArgs = append(npxArgs, userArgs...)
	return wizardTarget{
		binary: npxPath,
		args:   npxArgs,
	}, nil
}

func isWindowsBatchShim(path string) bool {
	ext := filepath.Ext(path)
	return strings.EqualFold(ext, ".cmd") || strings.EqualFold(ext, ".bat")
}

func isRegularFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func probeNodeVersion(ctx context.Context, nodePath string) (string, error) {
	probeCtx, cancel := context.WithTimeout(ctx, nodeVersionProbeTimeout)
	defer cancel()
	out, err := exec.CommandContext(probeCtx, nodePath, "--version").Output() //nolint:gosec // nodePath is resolved via exec.LookPath("node") with fixed --version arg
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func parseNodeVersion(raw string) (major, minor int, ok bool) {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "v")
	s = strings.TrimPrefix(s, "V")
	if idx := strings.IndexAny(s, "-+"); idx >= 0 {
		s = s[:idx]
	}
	parts := strings.Split(s, ".")
	if len(parts) < 2 || len(parts) > 3 {
		return 0, 0, false
	}
	for _, part := range parts {
		if part == "" {
			return 0, 0, false
		}
		for i := 0; i < len(part); i++ {
			if part[i] < '0' || part[i] > '9' {
				return 0, 0, false
			}
		}
	}
	major, err := strconv.Atoi(parts[0])
	if err != nil {
		return 0, 0, false
	}
	minor, err = strconv.Atoi(parts[1])
	if err != nil {
		return 0, 0, false
	}
	if len(parts) == 3 {
		if _, err := strconv.Atoi(parts[2]); err != nil {
			return 0, 0, false
		}
	}
	return major, minor, true
}

func meetsMinNodeVersion(major, minor int) bool {
	return major > wizardMinNodeMajor || (major == wizardMinNodeMajor && minor >= wizardMinNodeMinor)
}

func childExitCode(exitErr *exec.ExitError) int {
	if code := exitErr.ExitCode(); code >= 0 {
		return code
	}
	if ws, ok := exitErr.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	return 1
}

// unwrapStdioWriter extracts the underlying *os.File from cobraErrorWriter so
// wizard inherits the real TTY stderr file descriptor instead of a pipe.
func unwrapStdioWriter(w io.Writer) io.Writer {
	if cw, ok := w.(cobraErrorWriter); ok {
		return cw.stderr
	}
	return w
}

// withEnv replaces any existing entry for key instead of appending a duplicate,
// because syscall.Exec passes envv directly to execve without deduplication.
func withEnv(environ []string, key, value string) []string {
	entry := key + "=" + value
	out := make([]string, 0, len(environ)+1)
	replaced := false
	for _, kv := range environ {
		name, _, ok := strings.Cut(kv, "=")
		if ok && envKeyEqual(name, key) {
			if !replaced {
				out = append(out, entry)
				replaced = true
			}
			continue
		}
		out = append(out, kv)
	}
	if !replaced {
		out = append(out, entry)
	}
	return out
}

func envKeyEqual(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}
