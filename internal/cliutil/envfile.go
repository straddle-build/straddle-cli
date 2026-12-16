// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

package cliutil

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

var (
	ErrEnvKeyExists = errors.New("secret already set in env file; use --force to replace it")
	envName         = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	envSecret       = regexp.MustCompile(`^[a-zA-Z0-9_./+=-]+$`)
)

// GenerateWebhookSecret returns a fresh Standard Webhooks signing secret.
func GenerateWebhookSecret() string {
	var key [32]byte
	rand.Read(key[:])
	return "whsec_" + base64.StdEncoding.EncodeToString(key[:])
}

// WriteEnvSecret atomically sets one unquoted secret, preserving unrelated lines.
func WriteEnvSecret(path, key, value string, force bool) error {
	if !envName.MatchString(key) || !envSecret.MatchString(value) {
		return errors.New("invalid environment variable name or unsafe secret value")
	}
	original, err := os.Lstat(path)
	var contents string
	if err == nil {
		contents, err = readEnvFile(path, original)
		if err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	assignment := regexp.MustCompile(`^([ \t]*(?:export[ \t]+)?` + key + `[ \t]*=[ \t]*)(.*?)((?:[ \t]+#[^\r\n]*|[ \t]*)\r?\n?)$`)
	var out strings.Builder
	found := false
	for line := range strings.SplitAfterSeq(contents, "\n") {
		if parts := assignment.FindStringSubmatch(line); parts != nil {
			if !force && parts[2] != "" && parts[2] != `""` && parts[2] != `''` {
				return ErrEnvKeyExists
			}
			found = true
			out.WriteString(parts[1])
			out.WriteString(value)
			out.WriteString(parts[3])
		} else {
			out.WriteString(line)
		}
	}
	if !found {
		if contents != "" && !strings.HasSuffix(contents, "\n") {
			out.WriteByte('\n')
		}
		out.WriteString(key + "=" + value + "\n")
	}

	tmp, err := os.CreateTemp(filepath.Dir(path), ".env-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err = tmp.Chmod(0600); err == nil {
		_, err = tmp.WriteString(out.String())
	}
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err != nil {
		return err
	} else if closeErr != nil {
		return closeErr
	}
	if original == nil {
		// A concurrent creator must win rather than have its secret replaced.
		return os.Link(tmp.Name(), path)
	}
	current, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !os.SameFile(original, current) {
		return errors.New("env file changed while writing")
	}
	return os.Rename(tmp.Name(), path)
}

func readEnvFile(path string, original os.FileInfo) (string, error) {
	if !original.Mode().IsRegular() {
		return "", errors.New("env file must be a regular file, not a symlink or device")
	}
	f, err := os.OpenFile(path, os.O_RDONLY|envOpenFlags, 0)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !os.SameFile(original, info) {
		return "", errors.New("env file changed while opening")
	}
	const maxSize = 1 << 20
	data, err := io.ReadAll(io.LimitReader(f, maxSize+1))
	if err != nil {
		return "", err
	}
	if len(data) > maxSize {
		return "", errors.New("env file exceeds 1 MiB")
	}
	return string(data), nil
}
