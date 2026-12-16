// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

//go:build !unix

package cliutil

import "os"

// Windows refuses to replace a file that is still open.
const holdEnvFileThroughRename = false

func openEnvFile(path string) (*os.File, error) {
	return os.Open(path) // #nosec G304 -- explicit --write-env path, checked against Lstat before reading.
}
