// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

//go:build !unix

package cliutil

import "os"

func openEnvFile(path string) (*os.File, error) {
	return os.Open(path) // #nosec G304 -- explicit --write-env path, checked against Lstat before reading.
}
