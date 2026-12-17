// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

//go:build windows

package config

import (
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

func TestSaveEnvironmentKey_WindowsOwnerOnlyDACL(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "straddle")
	path := filepath.Join(dir, "config.toml")
	cfg := &Config{Path: path, BaseURL: defaultBaseURL}
	if err := cfg.SaveEnvironmentKey(EnvSandbox, "fixture-windows-token"); err != nil {
		t.Fatalf("SaveEnvironmentKey: %v", err)
	}
	for _, target := range []string{dir, path} {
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
}
