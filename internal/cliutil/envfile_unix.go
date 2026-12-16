// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

//go:build unix

package cliutil

import (
	"os"
	"syscall"
)

// The lock openEnvFile takes must cover the rename.
const holdEnvFileThroughRename = true

func openEnvFile(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) // #nosec G304 -- explicit --write-env path, checked against Lstat before reading.
	if err != nil {
		return nil, err
	}
	// Hold the inode lock through rename. A waiting writer will see a
	// different inode at path before it can publish its replacement.
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}
