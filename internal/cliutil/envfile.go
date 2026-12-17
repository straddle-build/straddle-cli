// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

package cliutil

import (
	"cmp"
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
	_, _ = rand.Read(key[:])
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
		if !original.Mode().IsRegular() {
			return errors.New("env file must be a regular file, not a symlink or device")
		}
		f, err := openEnvFile(path)
		if err != nil {
			return err
		}
		contents, err = readEnvFile(f, original)
		if holdEnvFileThroughRename {
			defer f.Close()
		} else {
			_ = f.Close()
		}
		if err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	assignment := envAssignmentRegexp(key)
	var out strings.Builder
	found := false
	for line := range strings.SplitAfterSeq(contents, "\n") {
		if parts := assignment.FindStringSubmatch(line); parts != nil {
			head, gap, current, tail := parts[1], parts[2], parts[3], parts[4]
			if strings.HasPrefix(current, "#") {
				// "KEY= # note" is an empty value with a comment, which
				// stays a comment only while whitespace precedes it.
				gap, current, tail = "", "", cmp.Or(gap, " ")+current+tail
			}
			if !force && current != "" && current != `""` && current != `''` {
				return ErrEnvKeyExists
			}
			found = true
			out.WriteString(head + gap + value + tail)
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

func readEnvFile(f *os.File, original os.FileInfo) (string, error) {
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

// ReadEnvSecret reads one variable from a regular env file without creating or
// modifying it. Returns ("", false, nil) if the file does not exist or leaves
// key unset or empty.
func ReadEnvSecret(path, key string) (string, bool, error) {
	if !envName.MatchString(key) {
		return "", false, errors.New("invalid environment variable name")
	}
	original, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if !original.Mode().IsRegular() {
		return "", false, errors.New("env file must be a regular file, not a symlink or device")
	}
	f, err := openEnvFile(path)
	if err != nil {
		return "", false, err
	}
	contents, err := readEnvFile(f, original)
	_ = f.Close()
	if err != nil {
		return "", false, err
	}

	assignment := envAssignmentRegexp(key)
	var value string
	found := false
	for line := range strings.SplitAfterSeq(contents, "\n") {
		parts := assignment.FindStringSubmatch(line)
		if parts == nil {
			continue
		}
		current := parts[3]
		if strings.HasPrefix(current, "#") || current == "" || current == `""` || current == `''` {
			continue
		}
		if found {
			return "", false, errors.New("env file contains duplicate assignments for " + key)
		}
		if len(current) >= 2 && ((current[0] == '"' && current[len(current)-1] == '"') || (current[0] == '\'' && current[len(current)-1] == '\'')) {
			current = current[1 : len(current)-1]
		}
		value = current
		found = true
	}
	return value, found, nil
}

func envAssignmentRegexp(key string) *regexp.Regexp {
	return regexp.MustCompile(`^([ \t]*(?:export[ \t]+)?` + key + `[ \t]*=)([ \t]*)(.*?)((?:[ \t]+#[^\r\n]*|[ \t]*)\r?\n?)$`)
}
