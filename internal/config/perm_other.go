// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

//go:build !windows

package config

func restrictToOwner(_ string, _ bool) error {
	return nil
}
