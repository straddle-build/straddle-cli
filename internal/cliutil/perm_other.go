// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

//go:build !windows

package cliutil

// RestrictToOwner needs no additional ACL on platforms using Unix mode bits.
func RestrictToOwner(_ string, _ bool) error {
	return nil
}
