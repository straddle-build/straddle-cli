// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

//go:build !windows

package cli

import "syscall"

// execWizardInPlace replaces the current process with the Wizard target on
// Unix when standard stdio descriptors are inherited directly. This preserves
// native TTY job control, SIGWINCH, and exact single-delivery Ctrl+C handling
// without an extra wrapper process in the signal path.
func execWizardInPlace(binary string, args, env []string) (bool, error) {
	argv := make([]string, 0, 1+len(args))
	argv = append(argv, binary)
	argv = append(argv, args...)
	return true, syscall.Exec(binary, argv, env) //nolint:gosec // binary is resolved via LookPath for straddle-wizard, node, or npx; args are explicitly forwarded by straddle wizard
}
