// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/straddle-build/straddle-cli/internal/config"
	"github.com/straddle-build/straddle-cli/internal/straddleacct"
)

func TestParseNodeVersion(t *testing.T) {
	tests := []struct {
		raw       string
		wantMajor int
		wantMinor int
		wantOK    bool
		wantMeets bool
	}{
		{raw: "v22.18.0", wantMajor: 22, wantMinor: 18, wantOK: true, wantMeets: true},
		{raw: "v22.18.1\n", wantMajor: 22, wantMinor: 18, wantOK: true, wantMeets: true},
		{raw: "v22.19.0", wantMajor: 22, wantMinor: 19, wantOK: true, wantMeets: true},
		{raw: "v23.0.0", wantMajor: 23, wantMinor: 0, wantOK: true, wantMeets: true},
		{raw: "v24.20.0", wantMajor: 24, wantMinor: 20, wantOK: true, wantMeets: true},
		{raw: "22.18", wantMajor: 22, wantMinor: 18, wantOK: true, wantMeets: true},
		{raw: "v22.18.0-nightly20260101", wantMajor: 22, wantMinor: 18, wantOK: true, wantMeets: true},
		{raw: "v22.17.9", wantMajor: 22, wantMinor: 17, wantOK: true, wantMeets: false},
		{raw: "v22.0.0", wantMajor: 22, wantMinor: 0, wantOK: true, wantMeets: false},
		{raw: "v20.19.0", wantMajor: 20, wantMinor: 19, wantOK: true, wantMeets: false},
		{raw: "v18.20.4", wantMajor: 18, wantMinor: 20, wantOK: true, wantMeets: false},
		{raw: "", wantOK: false},
		{raw: "v22", wantOK: false},
		{raw: "not-a-version", wantOK: false},
		{raw: "v22.18.abc", wantOK: false},
		{raw: "v-22.18.0", wantOK: false},
		{raw: "v22.18.0.1", wantOK: false},
	}

	for _, tc := range tests {
		t.Run(tc.raw, func(t *testing.T) {
			major, minor, ok := parseNodeVersion(tc.raw)
			if ok != tc.wantOK {
				t.Fatalf("parseNodeVersion(%q) ok = %v, want %v", tc.raw, ok, tc.wantOK)
			}
			if !ok {
				return
			}
			if major != tc.wantMajor || minor != tc.wantMinor {
				t.Fatalf("parseNodeVersion(%q) = (%d, %d), want (%d, %d)", tc.raw, major, minor, tc.wantMajor, tc.wantMinor)
			}
			if got := meetsMinNodeVersion(major, minor); got != tc.wantMeets {
				t.Fatalf("meetsMinNodeVersion(%d, %d) = %v, want %v", major, minor, got, tc.wantMeets)
			}
		})
	}
}

func TestResolveWizardTarget(t *testing.T) {
	notFound := func(name string) error {
		return &exec.Error{Name: name, Err: exec.ErrNotFound}
	}
	noFile := func(string) bool { return false }
	testPrefix := "/var/cache/straddle/wizard-npx"
	fixedPrefix := func() (string, error) { return testPrefix, nil }

	t.Run("prefers local straddle-wizard without checking node or npx", func(t *testing.T) {
		nodeChecked := false
		target, err := resolveWizardTarget(
			context.Background(),
			[]string{"resume", "--plain"},
			func(name string) (string, error) {
				if name == "straddle-wizard" {
					return "/usr/local/bin/straddle-wizard", nil
				}
				return "", notFound(name)
			},
			func(context.Context, string) (string, error) {
				nodeChecked = true
				return "", errors.New("should not be called")
			},
			noFile,
			fixedPrefix,
		)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if nodeChecked {
			t.Fatal("expected node version check to be skipped when straddle-wizard is on PATH")
		}
		if target.binary != "/usr/local/bin/straddle-wizard" {
			t.Fatalf("binary = %q, want /usr/local/bin/straddle-wizard", target.binary)
		}
		wantArgs := []string{"resume", "--plain"}
		if strings.Join(target.args, "\x00") != strings.Join(wantArgs, "\x00") {
			t.Fatalf("args = %q, want %q", target.args, wantArgs)
		}
	})

	t.Run("bypasses global Windows .cmd shim for straddle-wizard preferring sibling node.exe", func(t *testing.T) {
		npmDir := t.TempDir()
		cliJS := filepath.Join(npmDir, "node_modules", "@straddlecom", "wizard", "dist", "cli.js")
		shim := filepath.Join(npmDir, "straddle-wizard.cmd")
		siblingNode := filepath.Join(npmDir, "node.exe")
		target, err := resolveWizardTarget(
			context.Background(),
			[]string{"--dir", `C:\R&D\app`},
			func(name string) (string, error) {
				switch name {
				case "straddle-wizard":
					return shim, nil
				case "node":
					return "/other/older/node.exe", nil
				default:
					return "", notFound(name)
				}
			},
			func(context.Context, string) (string, error) { return "", errors.New("should not be called") },
			func(path string) bool { return path == cliJS || path == siblingNode },
			fixedPrefix,
		)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if target.binary != siblingNode {
			t.Fatalf("binary = %q, want %q", target.binary, siblingNode)
		}
		wantArgs := []string{cliJS, "--dir", `C:\R&D\app`}
		if strings.Join(target.args, "\x00") != strings.Join(wantArgs, "\x00") {
			t.Fatalf("args = %q, want %q", target.args, wantArgs)
		}
	})

	t.Run("bypasses project-local Windows node_modules/.bin .cmd shim for straddle-wizard", func(t *testing.T) {
		repoDir := t.TempDir()
		binDir := filepath.Join(repoDir, "node_modules", ".bin")
		cliJS := filepath.Join(repoDir, "node_modules", "@straddlecom", "wizard", "dist", "cli.js")
		shim := filepath.Join(binDir, "straddle-wizard.cmd")
		pathNode := filepath.Join(t.TempDir(), "node.exe")
		target, err := resolveWizardTarget(
			context.Background(),
			[]string{"--dir", `C:\R&D\app`},
			func(name string) (string, error) {
				switch name {
				case "straddle-wizard":
					return shim, nil
				case "node":
					return pathNode, nil
				default:
					return "", notFound(name)
				}
			},
			func(context.Context, string) (string, error) { return "", errors.New("should not be called") },
			func(path string) bool { return path == cliJS },
			fixedPrefix,
		)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if target.binary != pathNode {
			t.Fatalf("binary = %q, want %q", target.binary, pathNode)
		}
		wantArgs := []string{cliJS, "--dir", `C:\R&D\app`}
		if strings.Join(target.args, "\x00") != strings.Join(wantArgs, "\x00") {
			t.Fatalf("args = %q, want %q", target.args, wantArgs)
		}
	})

	t.Run("rejects unsafe batch metacharacters on unresolved Windows .cmd shim", func(t *testing.T) {
		shim := filepath.Join(t.TempDir(), "straddle-wizard.cmd")
		_, err := resolveWizardTarget(
			context.Background(),
			[]string{"--dir", `C:\R&D\app`},
			func(name string) (string, error) {
				if name == "straddle-wizard" {
					return shim, nil
				}
				return "", notFound(name)
			},
			func(context.Context, string) (string, error) { return "", errors.New("should not be called") },
			noFile,
			fixedPrefix,
		)
		if err == nil {
			t.Fatal("expected error when passing cmd.exe metacharacters through unresolved .cmd shim")
		}
		if !strings.Contains(err.Error(), "cmd.exe metacharacters") || !strings.Contains(err.Error(), "R&D") {
			t.Fatalf("unexpected error: %q", err.Error())
		}
	})

	t.Run("allows safe arguments through unresolved Windows .cmd shim", func(t *testing.T) {
		shim := filepath.Join(t.TempDir(), "straddle-wizard.cmd")
		target, err := resolveWizardTarget(
			context.Background(),
			[]string{"resume", "--plain", "--dir", `C:\Projects\app`},
			func(name string) (string, error) {
				if name == "straddle-wizard" {
					return shim, nil
				}
				return "", notFound(name)
			},
			func(context.Context, string) (string, error) { return "", errors.New("should not be called") },
			noFile,
			fixedPrefix,
		)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if target.binary != shim {
			t.Fatalf("binary = %q, want %q", target.binary, shim)
		}
	})

	t.Run("falls back to isolated npx when straddle-wizard absent and node >= 22.18", func(t *testing.T) {
		target, err := resolveWizardTarget(
			context.Background(),
			[]string{"ask", "--json", "--dir", "/tmp/app"},
			func(name string) (string, error) {
				switch name {
				case "node":
					return "/usr/bin/node", nil
				case "npx":
					return "/usr/bin/npx", nil
				default:
					return "", notFound(name)
				}
			},
			func(context.Context, string) (string, error) {
				return "v22.18.0", nil
			},
			noFile,
			fixedPrefix,
		)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if target.binary != "/usr/bin/npx" {
			t.Fatalf("binary = %q, want /usr/bin/npx", target.binary)
		}
		wantArgs := []string{"--prefix", testPrefix, "--yes", "@straddlecom/wizard@latest", "ask", "--json", "--dir", "/tmp/app"}
		if strings.Join(target.args, "\x00") != strings.Join(wantArgs, "\x00") {
			t.Fatalf("args = %q, want %q", target.args, wantArgs)
		}
	})

	t.Run("bypasses Windows npx.cmd shim via sibling npx-cli.js with isolated prefix", func(t *testing.T) {
		nodeDir := t.TempDir()
		npxCLI := filepath.Join(nodeDir, "node_modules", "npm", "bin", "npx-cli.js")
		npxShim := filepath.Join(nodeDir, "npx.cmd")
		nodeBin := filepath.Join(nodeDir, "node.exe")
		target, err := resolveWizardTarget(
			context.Background(),
			[]string{"--dir", `C:\R&D\app`},
			func(name string) (string, error) {
				switch name {
				case "node":
					return nodeBin, nil
				case "npx":
					return npxShim, nil
				default:
					return "", notFound(name)
				}
			},
			func(context.Context, string) (string, error) { return "v22.18.0", nil },
			func(path string) bool { return path == npxCLI },
			fixedPrefix,
		)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if target.binary != nodeBin {
			t.Fatalf("binary = %q, want %q", target.binary, nodeBin)
		}
		wantArgs := []string{npxCLI, "--prefix", testPrefix, "--yes", "@straddlecom/wizard@latest", "--dir", `C:\R&D\app`}
		if strings.Join(target.args, "\x00") != strings.Join(wantArgs, "\x00") {
			t.Fatalf("args = %q, want %q", target.args, wantArgs)
		}
	})

	t.Run("rejects unsafe batch metacharacters on unresolved Windows npx.cmd shim", func(t *testing.T) {
		npxShim := filepath.Join(t.TempDir(), "npx.cmd")
		_, err := resolveWizardTarget(
			context.Background(),
			[]string{"--dir", `C:\R&D\app`},
			func(name string) (string, error) {
				switch name {
				case "node":
					return "/usr/bin/node", nil
				case "npx":
					return npxShim, nil
				default:
					return "", notFound(name)
				}
			},
			func(context.Context, string) (string, error) { return "v22.18.0", nil },
			noFile,
			fixedPrefix,
		)
		if err == nil {
			t.Fatal("expected error when passing cmd.exe metacharacters through unresolved npx.cmd")
		}
		if !strings.Contains(err.Error(), "cmd.exe metacharacters") {
			t.Fatalf("unexpected error: %q", err.Error())
		}
	})

	t.Run("errors when isolated npm prefix directory cannot be prepared", func(t *testing.T) {
		_, err := resolveWizardTarget(
			context.Background(),
			nil,
			func(name string) (string, error) {
				if name == "node" || name == "npx" {
					return "/usr/bin/" + name, nil
				}
				return "", notFound(name)
			},
			func(context.Context, string) (string, error) { return "v24.20.0", nil },
			noFile,
			func() (string, error) { return "", errors.New("read-only cache") },
		)
		if err == nil {
			t.Fatal("expected error when isolated npm prefix directory fails")
		}
		if !strings.Contains(err.Error(), "isolated npm prefix") {
			t.Fatalf("unexpected error: %q", err.Error())
		}
	})

	t.Run("errors when node is missing", func(t *testing.T) {
		_, err := resolveWizardTarget(
			context.Background(),
			nil,
			func(name string) (string, error) { return "", notFound(name) },
			func(context.Context, string) (string, error) { return "", nil },
			noFile,
			fixedPrefix,
		)
		if err == nil {
			t.Fatal("expected error when node is missing")
		}
		for _, want := range []string{"Node.js 22.18", "node was not found", "https://nodejs.org"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q missing %q", err.Error(), want)
			}
		}
	})

	t.Run("errors when node is older than 22.18", func(t *testing.T) {
		_, err := resolveWizardTarget(
			context.Background(),
			nil,
			func(name string) (string, error) {
				if name == "node" || name == "npx" {
					return "/usr/bin/" + name, nil
				}
				return "", notFound(name)
			},
			func(context.Context, string) (string, error) { return "v22.17.9", nil },
			noFile,
			fixedPrefix,
		)
		if err == nil {
			t.Fatal("expected error when node is older than 22.18")
		}
		for _, want := range []string{"Node.js 22.18", "v22.17.9", "https://nodejs.org"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q missing %q", err.Error(), want)
			}
		}
	})

	t.Run("errors when node version output is unparseable", func(t *testing.T) {
		_, err := resolveWizardTarget(
			context.Background(),
			nil,
			func(name string) (string, error) {
				if name == "node" {
					return "/usr/bin/node", nil
				}
				return "", notFound(name)
			},
			func(context.Context, string) (string, error) { return "weird-node", nil },
			noFile,
			fixedPrefix,
		)
		if err == nil {
			t.Fatal("expected error for unparseable node version")
		}
		if !strings.Contains(err.Error(), "weird-node") || !strings.Contains(err.Error(), "22.18") {
			t.Errorf("unexpected error: %q", err.Error())
		}
	})

	t.Run("errors when npx is missing", func(t *testing.T) {
		_, err := resolveWizardTarget(
			context.Background(),
			nil,
			func(name string) (string, error) {
				if name == "node" {
					return "/usr/bin/node", nil
				}
				return "", notFound(name)
			},
			func(context.Context, string) (string, error) { return "v24.20.0", nil },
			noFile,
			fixedPrefix,
		)
		if err == nil {
			t.Fatal("expected error when npx is missing")
		}
		for _, want := range []string{"npx", "22.18", "https://nodejs.org"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q missing %q", err.Error(), want)
			}
		}
	})
}

func TestUnwrapStdioWriterPreservesOSFile(t *testing.T) {
	got, ok := unwrapStdioWriter(cobraErrorWriter{stderr: os.Stderr}).(*os.File)
	if !ok || got != os.Stderr {
		t.Fatalf("unwrapStdioWriter(cobraErrorWriter{os.Stderr}) = %T (%v), want os.Stderr", got, got)
	}
	var buf bytes.Buffer
	if unwrapStdioWriter(&buf) != &buf {
		t.Fatal("unwrapStdioWriter altered non-cobraErrorWriter")
	}
}

func TestWithEnv(t *testing.T) {
	orig := []string{"PATH=/bin", "STRADDLE_WIZARD_COMMAND=old", "HOME=/tmp/home", "STRADDLE_WIZARD_COMMAND=dup"}
	origCopy := append([]string(nil), orig...)

	got := withEnv(orig, "STRADDLE_WIZARD_COMMAND", "straddle wizard")
	if strings.Join(orig, "\n") != strings.Join(origCopy, "\n") {
		t.Fatal("withEnv mutated caller slice")
	}

	count := 0
	var val string
	for _, kv := range got {
		if k, v, ok := strings.Cut(kv, "="); ok && k == "STRADDLE_WIZARD_COMMAND" {
			count++
			val = v
		}
	}
	if count != 1 || val != "straddle wizard" {
		t.Fatalf("got %d STRADDLE_WIZARD_COMMAND entries (val=%q), want 1 with %q", count, val, "straddle wizard")
	}
}

func TestWizardPrefersLocalBinaryForwardsArgsEnvAndSkipsStoreAndConfig(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell script fixture")
	}

	binDir := t.TempDir()
	writeExecutable(t, filepath.Join(binDir, "straddle-wizard"), `#!/bin/sh
printf "BIN=straddle-wizard\n"
printf "CMD=%s\n" "$STRADDLE_WIZARD_COMMAND"
printf "ARGC=%d\n" "$#"
for arg in "$@"; do
  printf "ARG=%s\n" "$arg"
done
if IFS= read -r line; then
  printf "STDIN=%s\n" "$line"
fi
printf "child stderr line\n" >&2
`)
	writeExecutable(t, filepath.Join(binDir, "npx"), `#!/bin/sh
printf "npx should not be invoked when straddle-wizard is on PATH\n" >&2
exit 99
`)

	home := t.TempDir()
	configHome := filepath.Join(home, ".config")
	dataHome := filepath.Join(home, ".local", "share")
	if err := os.MkdirAll(filepath.Join(configHome, "straddle"), 0o700); err != nil {
		t.Fatal(err)
	}
	// Corrupted config/platform files at the CLI's real $HOME/.config/straddle
	// paths must not interfere because wizard skips credential, profile, and
	// account-scoping pre-run hooks.
	if err := os.WriteFile(filepath.Join(configHome, "straddle", "config.toml"), []byte("[[[ invalid toml"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configHome, "straddle", "platform.toml"), []byte("[[[ invalid toml"), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("PATH", binDir)
	t.Setenv("HOME", home)
	t.Setenv("STRADDLE_CONFIG", "")
	t.Setenv("STRADDLE_PLATFORM_CONFIG", "")
	t.Setenv("STRADDLE_API_KEY", "")
	t.Setenv("STRADDLE_WIZARD_COMMAND", "stale-override")

	// Verify the corrupt fixtures sit at the actual paths read by config/store.
	if _, err := config.Load(""); err == nil {
		t.Fatal("expected corrupt config.toml fixture to fail config.Load")
	}
	if _, err := straddleacct.LoadContext(); err == nil {
		t.Fatal("expected corrupt platform.toml fixture to fail straddleacct.LoadContext")
	}
	if got := defaultDBPath("straddle"); got != filepath.Join(dataHome, "straddle", "data.db") {
		t.Fatalf("defaultDBPath = %q, want %q", got, filepath.Join(dataHome, "straddle", "data.db"))
	}
	tests := []struct {
		name string
		args []string
	}{
		{
			name: "subcommand and wizard flags including --help",
			args: []string{"resume", "--plain", "--json", "--dir", "/tmp/my app", "--help"},
		},
		{
			name: "flags that collide with root persistent flags",
			args: []string{"ask", "--profile", "missing", "--account", "acc_bad", "--data-source", "invalid", "--deliver", "file:/nonexistent"},
		},
		{
			name: "no arguments",
			args: nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root := RootCmd()
			var stdout, stderr bytes.Buffer
			root.SetIn(strings.NewReader("hello-tty\n"))
			root.SetOut(&stdout)
			root.SetErr(cobraErrorWriter{&stderr})
			root.SetArgs(append([]string{"wizard"}, tc.args...))

			if err := root.Execute(); err != nil {
				t.Fatalf("wizard failed: %v (stderr=%q)", err, stderr.String())
			}

			out := stdout.String()
			if !strings.Contains(out, "BIN=straddle-wizard\n") {
				t.Fatalf("expected local straddle-wizard to run, got stdout:\n%s", out)
			}
			if !strings.Contains(out, "CMD=straddle wizard\n") {
				t.Fatalf("expected STRADDLE_WIZARD_COMMAND=\"straddle wizard\", got stdout:\n%s", out)
			}
			if !strings.Contains(out, fmt.Sprintf("ARGC=%d\n", len(tc.args))) {
				t.Fatalf("unexpected argc in stdout:\n%s", out)
			}
			for _, arg := range tc.args {
				if !strings.Contains(out, "ARG="+arg+"\n") {
					t.Errorf("missing forwarded arg %q in stdout:\n%s", arg, out)
				}
			}
			if !strings.Contains(out, "STDIN=hello-tty\n") {
				t.Errorf("stdin not forwarded; stdout:\n%s", out)
			}
			if stderr.String() != "child stderr line\n" {
				t.Errorf("stderr = %q, want %q", stderr.String(), "child stderr line\n")
			}

			storeDir := filepath.Join(dataHome, "straddle")
			if _, err := os.Stat(storeDir); !os.IsNotExist(err) {
				t.Fatalf("wizard created local store directory %s (stat err=%v)", storeDir, err)
			}
		})
	}
}

func TestWizardFallsBackToNPXWithNode2218(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell script fixture")
	}

	binDir := t.TempDir()
	writeExecutable(t, filepath.Join(binDir, "node"), `#!/bin/sh
if [ "$1" = "--version" ]; then
  printf "v22.18.0\n"
  exit 0
fi
exit 1
`)
	writeExecutable(t, filepath.Join(binDir, "npx"), `#!/bin/sh
printf "CMD=%s\n" "$STRADDLE_WIZARD_COMMAND"
for arg in "$@"; do
  printf "ARG=%s\n" "$arg"
done
`)

	home := t.TempDir()
	t.Setenv("PATH", binDir)
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, ".cache"))
	t.Setenv("STRADDLE_API_KEY", "")

	wantPrefix, err := ensureNPXPrefixDir()
	if err != nil {
		t.Fatalf("ensureNPXPrefixDir: %v", err)
	}

	root := RootCmd()
	var stdout, stderr bytes.Buffer
	root.SetOut(&stdout)
	root.SetErr(cobraErrorWriter{&stderr})
	root.SetArgs([]string{"wizard", "resume", "--plain", "--help"})

	if err := root.Execute(); err != nil {
		t.Fatalf("wizard npx fallback failed: %v (stderr=%q)", err, stderr.String())
	}

	wantOut := strings.Join([]string{
		"CMD=straddle wizard",
		"ARG=--prefix",
		"ARG=" + wantPrefix,
		"ARG=--yes",
		"ARG=@straddlecom/wizard@latest",
		"ARG=resume",
		"ARG=--plain",
		"ARG=--help",
		"",
	}, "\n")
	if stdout.String() != wantOut {
		t.Fatalf("stdout =\n%s\nwant:\n%s", stdout.String(), wantOut)
	}
	if stderr.Len() != 0 {
		t.Fatalf("unexpected stderr: %q", stderr.String())
	}
}

func TestWizardPrerequisiteFailures(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell script fixture")
	}

	tests := []struct {
		name        string
		nodeScript  string
		npxScript   string
		wantSubstrs []string
	}{
		{
			name:        "missing node",
			wantSubstrs: []string{"Node.js 22.18", "node was not found", "https://nodejs.org"},
		},
		{
			name: "node older than 22.18",
			nodeScript: `#!/bin/sh
printf "v20.19.0\n"
`,
			npxScript: `#!/bin/sh
printf "npx should not run when node is too old\n" >&2
exit 99
`,
			wantSubstrs: []string{"Node.js 22.18", "v20.19.0", "https://nodejs.org"},
		},
		{
			name: "node version probe fails",
			nodeScript: `#!/bin/sh
exit 1
`,
			wantSubstrs: []string{"could not check the installed Node.js version", "Node.js 22.18", "https://nodejs.org"},
		},
		{
			name: "missing npx with node 22.18",
			nodeScript: `#!/bin/sh
printf "v22.18.0\n"
`,
			wantSubstrs: []string{"npx was not found", "Node.js 22.18", "https://nodejs.org"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			binDir := t.TempDir()
			if tc.nodeScript != "" {
				writeExecutable(t, filepath.Join(binDir, "node"), tc.nodeScript)
			}
			if tc.npxScript != "" {
				writeExecutable(t, filepath.Join(binDir, "npx"), tc.npxScript)
			}
			t.Setenv("PATH", binDir)

			root := RootCmd()
			var stdout, stderr bytes.Buffer
			root.SetOut(&stdout)
			root.SetErr(cobraErrorWriter{&stderr})
			root.SetArgs([]string{"wizard", "--plain"})

			err := root.Execute()
			if err == nil {
				t.Fatalf("expected non-zero failure, got nil (stdout=%q stderr=%q)", stdout.String(), stderr.String())
			}
			if code := ExitCode(err); code != 1 {
				t.Fatalf("ExitCode(err) = %d, want 1", code)
			}
			if stdout.Len() != 0 {
				t.Errorf("expected empty stdout, got %q", stdout.String())
			}
			for _, want := range tc.wantSubstrs {
				if !strings.Contains(stderr.String(), want) {
					t.Errorf("stderr %q missing %q", stderr.String(), want)
				}
			}
			if strings.Contains(stderr.String(), "npx should not run") {
				t.Fatalf("npx ran despite prerequisite failure: %q", stderr.String())
			}
		})
	}
}

func TestWizardForwardsExitCodesWithoutExtraErrorText(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell script fixture")
	}

	for _, code := range []int{1, 2, 42, 130} {
		t.Run(fmt.Sprintf("exit_%d", code), func(t *testing.T) {
			binDir := t.TempDir()
			writeExecutable(t, filepath.Join(binDir, "straddle-wizard"), fmt.Sprintf(`#!/bin/sh
printf "wizard failure %d\n" >&2
exit %d
`, code, code))
			t.Setenv("PATH", binDir)

			root := RootCmd()
			var stdout, stderr bytes.Buffer
			root.SetOut(&stdout)
			root.SetErr(cobraErrorWriter{&stderr})
			root.SetArgs([]string{"wizard"})

			err := root.Execute()
			if err == nil {
				t.Fatalf("expected error for child exit %d, got nil", code)
			}
			if got := ExitCode(err); got != code {
				t.Fatalf("ExitCode(err) = %d, want %d", got, code)
			}
			wantStderr := fmt.Sprintf("wizard failure %d\n", code)
			if stderr.String() != wantStderr {
				t.Fatalf("stderr = %q, want exact child stderr %q (no extra Cobra Error line)", stderr.String(), wantStderr)
			}
		})
	}
}

// TestWizardSignalHelper runs inside a child process spawned by
// TestWizardForwardsInterruptSignals so real OS signals can be sent to the
// straddle CLI process without interrupting the parent `go test` runner.
// When STRADDLE_WIZARD_SIGNAL_MODE=proxy it redirects stdout/stderr through
// writers to exercise the child-process signal-forwarding path; otherwise it
// inherits os.Stdin/os.Stdout/os.Stderr to exercise the Unix in-place exec path.
func TestWizardSignalHelper(t *testing.T) {
	if os.Getenv("STRADDLE_WIZARD_SIGNAL_HELPER") != "1" {
		return
	}
	root := RootCmd()
	if os.Getenv("STRADDLE_WIZARD_SIGNAL_MODE") == "proxy" {
		root.SetOut(&syncWriter{w: os.Stdout})
		root.SetErr(&syncWriter{w: os.Stderr})
	} else {
		root.SetErr(cobraErrorWriter{os.Stderr})
	}
	root.SetArgs([]string{"wizard"})
	if err := root.Execute(); err != nil {
		os.Exit(ExitCode(err))
	}
	os.Exit(0)
}

func TestWizardForwardsInterruptSignals(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX signal test")
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	tests := []struct {
		name         string
		mode         string
		script       string
		sig          syscall.Signal
		wantExitCode int
		wantStdout   string
	}{
		{
			name: "exec in-place SIGINT with stale env override",
			mode: "direct",
			script: `#!/bin/sh
sleep 30 </dev/null >/dev/null 2>&1 &
pid=$!
trap 'kill "$pid" 2>/dev/null; printf "caught-sigint cmd=%s\n" "$STRADDLE_WIZARD_COMMAND"; exit 130' INT
printf "ready\n" > "$WIZARD_READY_FILE"
wait "$pid"
`,
			sig:          syscall.SIGINT,
			wantExitCode: 130,
			wantStdout:   "caught-sigint cmd=straddle wizard\n",
		},
		{
			name: "exec in-place SIGTERM",
			mode: "direct",
			script: `#!/bin/sh
sleep 30 </dev/null >/dev/null 2>&1 &
pid=$!
trap 'kill "$pid" 2>/dev/null; printf "caught-sigterm\n"; exit 143' TERM
printf "ready\n" > "$WIZARD_READY_FILE"
wait "$pid"
`,
			sig:          syscall.SIGTERM,
			wantExitCode: 143,
			wantStdout:   "caught-sigterm\n",
		},
		{
			name: "exec in-place uncaught SIGINT exits 130",
			mode: "direct",
			script: `#!/bin/sh
printf "ready\n" > "$WIZARD_READY_FILE"
exec sleep 30
`,
			sig:          syscall.SIGINT,
			wantExitCode: 130,
		},
		{
			name: "proxy mode forwards SIGINT to child trap",
			mode: "proxy",
			script: `#!/bin/sh
sleep 30 </dev/null >/dev/null 2>&1 &
pid=$!
trap 'kill "$pid" 2>/dev/null; printf "proxy-sigint\n"; exit 130' INT
printf "ready\n" > "$WIZARD_READY_FILE"
wait "$pid"
`,
			sig:          syscall.SIGINT,
			wantExitCode: 130,
			wantStdout:   "proxy-sigint\n",
		},
		{
			name: "proxy mode forwards uncaught SIGINT as 130",
			mode: "proxy",
			script: `#!/bin/sh
printf "ready\n" > "$WIZARD_READY_FILE"
exec sleep 30
`,
			sig:          syscall.SIGINT,
			wantExitCode: 130,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			binDir := t.TempDir()
			writeExecutable(t, filepath.Join(binDir, "straddle-wizard"), tc.script)
			readyFile := filepath.Join(t.TempDir(), "ready")

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			// cmd.Process.Signal targets only the helper PID, proving signals
			// reach Wizard cleanly in both in-place exec and proxy modes.
			cmd := exec.CommandContext(ctx, exe, "-test.run=^TestWizardSignalHelper$")
			cmd.Env = append(
				withEnv(os.Environ(), "PATH", binDir+":"+os.Getenv("PATH")),
				"STRADDLE_WIZARD_SIGNAL_HELPER=1",
				"STRADDLE_WIZARD_SIGNAL_MODE="+tc.mode,
				"STRADDLE_WIZARD_COMMAND=stale-override",
				"WIZARD_READY_FILE="+readyFile,
			)
			var stdout, stderr bytes.Buffer
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr

			if err := cmd.Start(); err != nil {
				t.Fatalf("start signal helper: %v", err)
			}

			deadline := time.Now().Add(5 * time.Second)
			for {
				if _, statErr := os.Stat(readyFile); statErr == nil {
					break
				}
				if time.Now().After(deadline) {
					_ = cmd.Process.Kill()
					_ = cmd.Wait()
					t.Fatalf("timed out waiting for fake straddle-wizard to start (stdout=%q stderr=%q)", stdout.String(), stderr.String())
				}
				time.Sleep(20 * time.Millisecond)
			}

			if err := cmd.Process.Signal(tc.sig); err != nil {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
				t.Fatalf("send signal %v: %v", tc.sig, err)
			}

			waitErr := cmd.Wait()
			var exitErr *exec.ExitError
			if !errors.As(waitErr, &exitErr) {
				t.Fatalf("expected ExitError with code %d, got %v (stdout=%q stderr=%q)", tc.wantExitCode, waitErr, stdout.String(), stderr.String())
			}
			if got := childExitCode(exitErr); got != tc.wantExitCode {
				t.Fatalf("exit code = %d, want %d (stdout=%q stderr=%q)", got, tc.wantExitCode, stdout.String(), stderr.String())
			}
			if tc.wantStdout != "" && !strings.Contains(stdout.String(), tc.wantStdout) {
				t.Fatalf("stdout = %q, want substring %q (stderr=%q)", stdout.String(), tc.wantStdout, stderr.String())
			}
		})
	}
}

func TestWizardListedInHelpAndAgentContext(t *testing.T) {
	t.Run("root --help lists wizard", func(t *testing.T) {
		root := RootCmd()
		var stdout, stderr bytes.Buffer
		root.SetOut(&stdout)
		root.SetErr(&stderr)
		root.SetArgs([]string{"--help"})

		if err := root.Execute(); err != nil {
			t.Fatalf("--help failed: %v", err)
		}
		if !strings.Contains(stdout.String(), "\n  wizard ") {
			t.Fatalf("root --help does not list wizard:\n%s", stdout.String())
		}
	})

	t.Run("agent-context lists wizard", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		t.Setenv("XDG_DATA_HOME", t.TempDir())

		root := RootCmd()
		var stdout, stderr bytes.Buffer
		root.SetOut(&stdout)
		root.SetErr(&stderr)
		root.SetArgs([]string{"agent-context"})

		if err := root.Execute(); err != nil {
			t.Fatalf("agent-context failed: %v (stderr=%q)", err, stderr.String())
		}
		var ctx agentContext
		if err := json.Unmarshal(stdout.Bytes(), &ctx); err != nil {
			t.Fatalf("unmarshal agent-context JSON: %v", err)
		}
		for _, c := range ctx.Commands {
			if c.Name == "wizard" {
				if c.Use != "wizard [args...]" {
					t.Fatalf("wizard use = %q, want %q", c.Use, "wizard [args...]")
				}
				if strings.TrimSpace(c.Short) == "" {
					t.Fatal("wizard short description is empty")
				}
				return
			}
		}
		t.Fatal("agent-context commands does not include wizard")
	})
}

func TestNPMWrapperDoesNotDependOnWizard(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "npm", "package.json"))
	if err != nil {
		t.Fatalf("read npm/package.json: %v", err)
	}
	var pkg struct {
		Dependencies         map[string]string `json:"dependencies"`
		DevDependencies      map[string]string `json:"devDependencies"`
		OptionalDependencies map[string]string `json:"optionalDependencies"`
		PeerDependencies     map[string]string `json:"peerDependencies"`
	}
	if err := json.Unmarshal(raw, &pkg); err != nil {
		t.Fatalf("parse npm/package.json: %v", err)
	}
	for section, deps := range map[string]map[string]string{
		"dependencies":         pkg.Dependencies,
		"devDependencies":      pkg.DevDependencies,
		"optionalDependencies": pkg.OptionalDependencies,
		"peerDependencies":     pkg.PeerDependencies,
	} {
		if _, exists := deps["@straddlecom/wizard"]; exists {
			t.Fatalf("npm/package.json %s must not depend on @straddlecom/wizard", section)
		}
	}
}

func writeExecutable(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatalf("write executable %s: %v", path, err)
	}
}
