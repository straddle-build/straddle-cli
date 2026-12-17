// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.
package straddleacct

import (
	"path/filepath"
	"testing"
)

func TestContextRoundTrip(t *testing.T) {
	t.Setenv("STRADDLE_PLATFORM_CONFIG", filepath.Join(t.TempDir(), "platform.toml"))

	want := Context{IntegrationType: TypeSaaS, CurrentAccount: "acct_123"}
	if err := SaveContext(want); err != nil {
		t.Fatalf("SaveContext: %v", err)
	}
	got, err := LoadContext()
	if err != nil {
		t.Fatalf("LoadContext: %v", err)
	}
	if got != want {
		t.Errorf("round-trip = %+v, want %+v", got, want)
	}
}

func TestLoadContextAbsentFile(t *testing.T) {
	t.Setenv("STRADDLE_PLATFORM_CONFIG", filepath.Join(t.TempDir(), "does-not-exist.toml"))
	got, err := LoadContext()
	if err != nil {
		t.Fatalf("LoadContext on absent file should not error: %v", err)
	}
	if got != (Context{}) {
		t.Errorf("absent file = %+v, want empty Context", got)
	}
}

func TestSaveContextRejectsInvalidType(t *testing.T) {
	t.Setenv("STRADDLE_PLATFORM_CONFIG", filepath.Join(t.TempDir(), "platform.toml"))
	if err := SaveContext(Context{IntegrationType: "enterprise"}); err == nil {
		t.Fatal("SaveContext should reject an invalid integration type")
	}
}

func TestSaveContextAllowsEmptyType(t *testing.T) {
	t.Setenv("STRADDLE_PLATFORM_CONFIG", filepath.Join(t.TempDir(), "platform.toml"))
	// Setting only the account before declaring a type is valid (unset type).
	if err := SaveContext(Context{CurrentAccount: "acct_x"}); err != nil {
		t.Fatalf("SaveContext with empty type should be allowed: %v", err)
	}
}

func TestValidIntegrationType(t *testing.T) {
	for _, ok := range []string{TypeAccount, TypeSaaS, TypeMarketplace} {
		if !ValidIntegrationType(ok) {
			t.Errorf("ValidIntegrationType(%q) = false, want true", ok)
		}
	}
	for _, bad := range []string{"", "enterprise", "Account", "SAAS"} {
		if ValidIntegrationType(bad) {
			t.Errorf("ValidIntegrationType(%q) = true, want false", bad)
		}
	}
}

func TestContextWorkspaceRoundTripAndForConfig(t *testing.T) {
	t.Setenv("STRADDLE_PLATFORM_CONFIG", "")
	t.Setenv("STRADDLE_CONFIG", "")

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	want := Context{
		IntegrationType: TypeAccount,
		CurrentAccount:  "acct_123",
		Workspace: &Workspace{
			BusinessName:   "Acme Inc",
			WorkspaceType:  WorkspaceDirect,
			OrganizationID: "org_1",
			AccountID:      "acct_123",
		},
	}
	if err := SaveContextForConfig(cfgPath, want); err != nil {
		t.Fatalf("SaveContextForConfig: %v", err)
	}
	got, err := LoadContextForConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadContextForConfig: %v", err)
	}
	if got.IntegrationType != want.IntegrationType || got.CurrentAccount != want.CurrentAccount {
		t.Fatalf("context mismatch: got %+v, want %+v", got, want)
	}
	if got.Workspace == nil || *got.Workspace != *want.Workspace {
		t.Fatalf("workspace mismatch: got %+v, want %+v", got.Workspace, want.Workspace)
	}
}

func TestSaveContextRejectsInvalidWorkspaceType(t *testing.T) {
	t.Setenv("STRADDLE_PLATFORM_CONFIG", filepath.Join(t.TempDir(), "platform.toml"))
	err := SaveContext(Context{
		Workspace: &Workspace{WorkspaceType: "standard"},
	})
	if err == nil {
		t.Fatal("SaveContext should reject invalid workspace_type")
	}
}

func TestIntegrationTypeForWorkspace(t *testing.T) {
	cases := []struct {
		in   string
		want string
		ok   bool
	}{
		{WorkspaceDirect, TypeAccount, true},
		{WorkspaceSaaS, TypeSaaS, true},
		{WorkspaceMarketplace, TypeMarketplace, true},
		{"standard", "", false},
		{"", "", false},
	}
	for _, tc := range cases {
		got, ok := IntegrationTypeForWorkspace(tc.in)
		if got != tc.want || ok != tc.ok {
			t.Errorf("IntegrationTypeForWorkspace(%q) = (%q, %v), want (%q, %v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}
