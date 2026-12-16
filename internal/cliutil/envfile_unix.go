// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

//go:build unix

package cliutil

import "syscall"

const envOpenFlags = syscall.O_NOFOLLOW | syscall.O_NONBLOCK
