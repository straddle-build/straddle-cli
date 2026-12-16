// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

//go:build windows

package cli

// execWizardInPlace reports that Windows has no execve process replacement;
// callers fall through to child-process execution with stdio and signal forwarding.
func execWizardInPlace(string, []string, []string) (bool, error) {
	return false, nil
}
