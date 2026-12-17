// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

//go:build windows

package config

import (
	"path/filepath"
	"testing"

	"github.com/straddle-build/straddle-cli/internal/cliutil"
	"golang.org/x/sys/windows"
)

func TestSaveEnvironmentKey_WindowsPreservesExistingDirectoryDACL(t *testing.T) {
	dir := t.TempDir()
	dacl := func() string {
		t.Helper()
		sd, err := windows.GetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
		if err != nil {
			t.Fatal(err)
		}
		sddl := sd.String()
		if sddl == "" {
			t.Fatal("expected a readable directory DACL")
		}
		return sddl
	}
	before := dacl()
	cfg := &Config{Path: filepath.Join(dir, "custom.toml")}
	if err := cfg.SaveEnvironmentKey(EnvSandbox, "fixture-windows-token"); err != nil {
		t.Fatal(err)
	}
	envFile := filepath.Join(dir, ".env.local")
	if _, err := cliutil.WriteEnvSecrets(envFile, []cliutil.EnvPair{{Key: "STRADDLE_API_KEY", Value: "fixture"}}, false, false, nil); err != nil {
		t.Fatal(err)
	}
	assertOwnerOnlyDACL(t, cfg.Path)
	assertOwnerOnlyDACL(t, envFile)
	if after := dacl(); after != before {
		t.Errorf("save changed existing directory DACL from %s to %s", before, after)
	}
}

func TestSaveEnvironmentKey_WindowsOwnerOnlyDACL(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "straddle")
	path := filepath.Join(dir, "config.toml")
	cfg := &Config{Path: path, BaseURL: defaultBaseURL}
	if err := cfg.SaveEnvironmentKey(EnvSandbox, "fixture-windows-token"); err != nil {
		t.Fatalf("SaveEnvironmentKey: %v", err)
	}
	assertOwnerOnlyDACL(t, dir)
	assertOwnerOnlyDACL(t, path)
}

func assertOwnerOnlyDACL(t *testing.T, target string) {
	t.Helper()
	sd, err := windows.GetNamedSecurityInfo(target, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatalf("GetNamedSecurityInfo(%s): %v", target, err)
	}
	ctrl, _, err := sd.Control()
	if err != nil {
		t.Fatalf("Control(%s): %v", target, err)
	}
	if ctrl&windows.SE_DACL_PROTECTED == 0 {
		t.Fatalf("%s DACL is not protected (control=%#x)", target, ctrl)
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		t.Fatalf("DACL(%s): %v", target, err)
	}
	if dacl == nil || dacl.AceCount != 1 {
		var count uint16
		if dacl != nil {
			count = dacl.AceCount
		}
		t.Fatalf("%s DACL ACE count = %d, want 1", target, count)
	}
}
