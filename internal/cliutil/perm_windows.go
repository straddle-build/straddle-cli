// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

//go:build windows

package cliutil

import (
	"fmt"
	"runtime"

	"golang.org/x/sys/windows"
)

// RestrictToOwner replaces path's DACL with a protected DACL granting full
// access solely to the current process user's SID, removing inherited ACEs.
func RestrictToOwner(path string, isDir bool) error {
	tu, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return fmt.Errorf("reading current user SID: %w", err)
	}
	var pinner runtime.Pinner
	pinner.Pin(tu.User.Sid)
	defer pinner.Unpin()

	inheritance := uint32(windows.NO_INHERITANCE)
	if isDir {
		inheritance = windows.SUB_CONTAINERS_AND_OBJECTS_INHERIT
	}
	entry := windows.EXPLICIT_ACCESS{
		AccessPermissions: windows.GENERIC_ALL,
		AccessMode:        windows.SET_ACCESS,
		Inheritance:       inheritance,
		Trustee: windows.TRUSTEE{
			TrusteeForm:  windows.TRUSTEE_IS_SID,
			TrusteeType:  windows.TRUSTEE_IS_USER,
			TrusteeValue: windows.TrusteeValueFromSID(tu.User.Sid),
		},
	}
	acl, err := windows.ACLFromEntries([]windows.EXPLICIT_ACCESS{entry}, nil)
	if err != nil {
		return fmt.Errorf("building owner-only ACL: %w", err)
	}
	const flags = windows.DACL_SECURITY_INFORMATION | windows.PROTECTED_DACL_SECURITY_INFORMATION
	if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, flags, nil, nil, acl, nil); err != nil {
		return fmt.Errorf("applying owner-only ACL to %s: %w", path, err)
	}
	return nil
}
