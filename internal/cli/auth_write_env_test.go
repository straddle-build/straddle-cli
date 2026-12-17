// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

package cli

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func initTempGitRepo(t *testing.T, gitignore string) string {
	t.Helper()
	dir := t.TempDir()
	cmd := exec.Command("git", "init", "-q", dir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	for _, kv := range [][2]string{{"user.email", "test@example.com"}, {"user.name", "Test"}} {
		c := exec.Command("git", "-C", dir, "config", kv[0], kv[1])
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git config: %v\n%s", err, out)
		}
	}
	if gitignore != "" {
		if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte(gitignore), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestAuthWriteEnv(t *testing.T) {
	sandboxJWT := makeCLITestJWT(t, "sandbox")
	prodJWT := makeCLITestJWT(t, "production")

	seedSandboxConfig := func(t *testing.T) string {
		t.Helper()
		cfgPath := filepath.Join(t.TempDir(), "config.toml")
		if _, _, err := runAuthCmdForTest(t, cfgPath, []string{"auth", "set-token", "--stdin"}, sandboxJWT+"\n"); err != nil {
			t.Fatalf("seed sandbox token: %v", err)
		}
		return cfgPath
	}

	t.Run("writes gitignored file, is idempotent on rerun, and never prints secrets", func(t *testing.T) {
		cfgPath := seedSandboxConfig(t)
		repo := initTempGitRepo(t, ".env.local\n")
		envFile := filepath.Join(repo, ".env.local")

		out, errOut, err := runAuthCmdForTest(t, cfgPath, []string{"auth", "write-env", "--file", envFile, "--json"}, "")
		if err != nil {
			t.Fatalf("write-env failed: %v\nstderr: %s", err, errOut)
		}
		if strings.Contains(out, sandboxJWT) || strings.Contains(errOut, sandboxJWT) {
			t.Fatalf("write-env printed secret! out=%q err=%q", out, errOut)
		}
		var resp map[string]any
		if err := json.Unmarshal([]byte(out), &resp); err != nil {
			t.Fatalf("decode json: %v\n%s", err, out)
		}
		if resp["written"] != true || resp["path"] != envFile {
			t.Fatalf("unexpected response: %+v", resp)
		}

		data, err := os.ReadFile(envFile)
		if err != nil {
			t.Fatal(err)
		}
		want := "STRADDLE_ENVIRONMENT=sandbox\nSTRADDLE_API_KEY=" + sandboxJWT + "\n"
		if string(data) != want {
			t.Fatalf("env file = %q, want %q", string(data), want)
		}

		// Idempotent rerun returns written:false, reason:"already_set", exit 0.
		out2, _, err := runAuthCmdForTest(t, cfgPath, []string{"auth", "write-env", "--file", envFile, "--json"}, "")
		if err != nil {
			t.Fatalf("idempotent rerun failed: %v", err)
		}
		var resp2 map[string]any
		if err := json.Unmarshal([]byte(out2), &resp2); err != nil {
			t.Fatal(err)
		}
		if resp2["written"] != false || resp2["reason"] != "already_set" {
			t.Fatalf("idempotent response = %+v, want written:false reason:already_set", resp2)
		}
	})

	t.Run("rejects --env production and STRADDLE_ENVIRONMENT=production with exit 2", func(t *testing.T) {
		cfgPath := seedSandboxConfig(t)
		repo := initTempGitRepo(t, ".env.local\n")
		envFile := filepath.Join(repo, ".env.local")

		_, _, err := runAuthCmdForTest(t, cfgPath, []string{"auth", "write-env", "--env", "production", "--file", envFile}, "")
		if ExitCode(err) != 2 {
			t.Fatalf("--env production exit = %d (%v), want 2", ExitCode(err), err)
		}

		t.Setenv("STRADDLE_ENVIRONMENT", "production")
		_, _, err = runAuthCmdForTest(t, cfgPath, []string{"auth", "write-env", "--file", envFile}, "")
		if ExitCode(err) != 2 {
			t.Fatalf("STRADDLE_ENVIRONMENT=production exit = %d (%v), want 2", ExitCode(err), err)
		}
	})

	t.Run("exits 4 when sandbox slot is missing and ignores STRADDLE_API_KEY env", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "config.toml")
		repo := initTempGitRepo(t, ".env.local\n")
		envFile := filepath.Join(repo, ".env.local")

		t.Setenv("STRADDLE_CONFIG", cfgPath)
		t.Setenv("STRADDLE_PLATFORM_CONFIG", filepath.Join(filepath.Dir(cfgPath), "platform.toml"))
		t.Setenv("STRADDLE_ENVIRONMENT", "")
		t.Setenv("STRADDLE_API_KEY", sandboxJWT)
		cmd := RootCmd()
		cmd.SetOut(&strings.Builder{})
		cmd.SetErr(&strings.Builder{})
		cmd.SetArgs([]string{"auth", "write-env", "--file", envFile})
		err := cmd.Execute()
		if ExitCode(err) != 4 {
			t.Fatalf("missing saved key exit = %d (%v), want 4", ExitCode(err), err)
		}
	})

	t.Run("requires a Sandbox claim before exporting a legacy key", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "config.toml")
		envFile := filepath.Join(initTempGitRepo(t, ".env.local\n"), ".env.local")
		for _, tc := range []struct {
			key  string
			exit int
		}{{"unscoped", 4}, {sandboxJWT, 0}} {
			if err := os.WriteFile(cfgPath, []byte("api_key = '"+tc.key+"'\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			_, _, err := runAuthCmdForTest(t, cfgPath, []string{"auth", "write-env", "--file", envFile}, "")
			if tc.exit == 0 && err != nil || tc.exit != 0 && ExitCode(err) != tc.exit {
				t.Fatalf("legacy export exit = %d, want %d", ExitCode(err), tc.exit)
			}
		}
	})

	t.Run("exits 10 when legacy or sandbox slot holds production key", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "config.toml")
		if err := os.WriteFile(cfgPath, []byte("api_key = '"+prodJWT+"'\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		repo := initTempGitRepo(t, ".env.local\n")
		envFile := filepath.Join(repo, ".env.local")

		_, _, err := runAuthCmdForTest(t, cfgPath, []string{"auth", "write-env", "--file", envFile}, "")
		if ExitCode(err) != 10 {
			t.Fatalf("prod key in legacy slot exit = %d (%v), want 10", ExitCode(err), err)
		}
	})

	t.Run("fails closed (exit 10) on unignored, tracked, non-git, and symlink paths", func(t *testing.T) {
		cfgPath := seedSandboxConfig(t)

		// Unignored file in git repo
		repoNoIgnore := initTempGitRepo(t, "")
		_, _, err := runAuthCmdForTest(t, cfgPath, []string{"auth", "write-env", "--file", filepath.Join(repoNoIgnore, ".env.local")}, "")
		if ExitCode(err) != 10 {
			t.Fatalf("unignored file exit = %d (%v), want 10", ExitCode(err), err)
		}

		// Tracked file even when listed in .gitignore
		repoTracked := initTempGitRepo(t, ".env.local\n")
		trackedFile := filepath.Join(repoTracked, ".env.local")
		if err := os.WriteFile(trackedFile, []byte("OTHER=1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if out, addErr := exec.Command("git", "-C", repoTracked, "add", "-f", ".env.local").CombinedOutput(); addErr != nil {
			t.Fatalf("git add -f: %v\n%s", addErr, out)
		}
		_, _, err = runAuthCmdForTest(t, cfgPath, []string{"auth", "write-env", "--file", trackedFile}, "")
		if ExitCode(err) != 10 {
			t.Fatalf("tracked file exit = %d (%v), want 10", ExitCode(err), err)
		}

		// Non-git directory
		nonGit := t.TempDir()
		_, _, err = runAuthCmdForTest(t, cfgPath, []string{"auth", "write-env", "--file", filepath.Join(nonGit, ".env.local")}, "")
		if ExitCode(err) != 10 {
			t.Fatalf("non-git dir exit = %d (%v), want 10", ExitCode(err), err)
		}

		// Symlink target
		repoSym := initTempGitRepo(t, ".env.local\n")
		target := filepath.Join(repoSym, "target.env")
		if err := os.WriteFile(target, []byte("OTHER=1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		sym := filepath.Join(repoSym, ".env.local")
		if err := os.Symlink(target, sym); err != nil {
			t.Skip(err)
		}
		_, _, err = runAuthCmdForTest(t, cfgPath, []string{"auth", "write-env", "--file", sym}, "")
		if ExitCode(err) != 10 {
			t.Fatalf("symlink exit = %d (%v), want 10", ExitCode(err), err)
		}
	})

	t.Run("alternate index cannot hide a tracked credential target", func(t *testing.T) {
		cfgPath := seedSandboxConfig(t)
		repo := initTempGitRepo(t, ".env.local\n")
		path := filepath.Join(repo, ".env.local")
		if err := os.WriteFile(path, []byte("OTHER=1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := exec.Command("git", "-C", repo, "add", "-f", ".env.local").Run(); err != nil {
			t.Fatal(err)
		}
		t.Setenv("GIT_INDEX_FILE", filepath.Join(repo, "alternate-index"))
		_, _, err := runAuthCmdForTest(t, cfgPath, []string{"auth", "write-env", "--file", path}, "")
		if ExitCode(err) != 10 {
			t.Errorf("tracked file with alternate index exit = %d, want 10", ExitCode(err))
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != "OTHER=1\n" {
			t.Error("tracked file changed")
		}
	})

	t.Run("rejects browser-bundled variable in target file and prevents partial writes on conflict", func(t *testing.T) {
		cfgPath := seedSandboxConfig(t)
		repo := initTempGitRepo(t, ".env.local\n")
		envFile := filepath.Join(repo, ".env.local")

		for _, line := range []string{"NEXT_PUBLIC_STRADDLE_API_KEY=bad", "\ufeffVITE_STRADDLE_API_KEY=bad", "PUBLIC_ALIAS=${STRADDLE_API_KEY}", "REACT_APP_ALIAS=$STRADDLE_API_KEY"} {
			if err := os.WriteFile(envFile, []byte(line+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			_, _, err := runAuthCmdForTest(t, cfgPath, []string{"auth", "write-env", "--file", envFile, "--force"}, "")
			if ExitCode(err) != 10 {
				t.Errorf("browser-prefixed var %s exit = %d, want 10", line, ExitCode(err))
			}
		}

		// Conflicting STRADDLE_API_KEY without --force writes zero bytes (does not add STRADDLE_ENVIRONMENT)
		initial := "STRADDLE_API_KEY=old_different_key\n"
		if err := os.WriteFile(envFile, []byte(initial), 0o600); err != nil {
			t.Fatal(err)
		}
		_, _, err := runAuthCmdForTest(t, cfgPath, []string{"auth", "write-env", "--file", envFile}, "")
		if ExitCode(err) != 10 {
			t.Fatalf("conflict without --force exit = %d (%v), want 10", ExitCode(err), err)
		}
		got, _ := os.ReadFile(envFile)
		if string(got) != initial {
			t.Fatalf("conflict modified file: %q", got)
		}

		// --dry-run with --force previews without writing
		dryOut, _, err := runAuthCmdForTest(t, cfgPath, []string{"auth", "write-env", "--file", envFile, "--force", "--dry-run", "--json"}, "")
		if err != nil {
			t.Fatalf("dry-run failed: %v", err)
		}
		if strings.Contains(dryOut, sandboxJWT) {
			t.Fatalf("dry-run leaked secret")
		}
		got, _ = os.ReadFile(envFile)
		if string(got) != initial {
			t.Fatalf("dry-run modified file: %q", got)
		}

		// --force replaces cleanly
		if _, _, err := runAuthCmdForTest(t, cfgPath, []string{"auth", "write-env", "--file", envFile, "--force"}, ""); err != nil {
			t.Fatalf("--force failed: %v", err)
		}
		got, _ = os.ReadFile(envFile)
		if !strings.Contains(string(got), "STRADDLE_ENVIRONMENT=sandbox") || !strings.Contains(string(got), "STRADDLE_API_KEY="+sandboxJWT) {
			t.Fatalf("after --force, file = %q", got)
		}
	})
}
