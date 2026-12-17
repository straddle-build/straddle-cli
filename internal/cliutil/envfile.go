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
	envAssignLine   = regexp.MustCompile(`^[ \t]*(?:export[ \t]+)?([A-Za-z_][A-Za-z0-9_]*)[ \t]*=`)

	browserBundledPrefixes = []string{
		"NEXT_PUBLIC_",
		"VITE_",
		"PUBLIC_",
		"REACT_APP_",
	}
)

// EnvPair is one KEY=VALUE entry for WriteEnvSecrets.
type EnvPair struct {
	Key   string
	Value string
}

// WriteEnvResult describes what WriteEnvSecrets observed and did.
type WriteEnvResult struct {
	Written    bool
	AlreadySet bool
}

// HasBrowserBundledPrefix reports whether key starts with a client-bundle
// public env prefix (NEXT_PUBLIC_, VITE_, PUBLIC_, REACT_APP_).
func HasBrowserBundledPrefix(key string) bool {
	upper := strings.ToUpper(strings.TrimSpace(key))
	for _, prefix := range browserBundledPrefixes {
		if strings.HasPrefix(upper, prefix) {
			return true
		}
	}
	return false
}

// FindBrowserBundledVar detects public names and dotenv references to baseKey.
func FindBrowserBundledVar(contents, baseKey string) (string, bool) {
	baseKey = strings.ToUpper(strings.TrimSpace(baseKey))
	suffix := "_" + baseKey
	for line := range strings.SplitSeq(strings.TrimPrefix(contents, "\ufeff"), "\n") {
		m := envAssignLine.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		name := m[1]
		if !HasBrowserBundledPrefix(name) {
			continue
		}
		value := line[len(m[0]):]
		if strings.HasSuffix(strings.ToUpper(name), suffix) ||
			strings.Contains(value, "$"+baseKey) || strings.Contains(value, "${"+baseKey+"}") {
			return name, true
		}
	}
	return "", false
}

// GenerateWebhookSecret returns a fresh Standard Webhooks signing secret.
func GenerateWebhookSecret() string {
	var key [32]byte
	_, _ = rand.Read(key[:])
	return "whsec_" + base64.StdEncoding.EncodeToString(key[:])
}

// WriteEnvSecret atomically sets one unquoted secret, preserving unrelated lines.
// An existing identical value is an idempotent no-op.
func WriteEnvSecret(path, key, value string, force bool) error {
	_, err := WriteEnvSecrets(path, []EnvPair{{Key: key, Value: value}}, force, false, nil)
	return err
}

// WriteEnvSecrets atomically sets all pairs in one locked read-modify-write
// transaction. Every pair is validated and checked for conflicts before any
// bytes are written, so a conflict on a later key leaves the file untouched.
// Identical existing values for all pairs are an idempotent no-op.
// forbidBrowserPrefixed lists base key names (such as "STRADDLE_API_KEY") that
// must not already appear under a browser-bundled prefix in the target file.
func WriteEnvSecrets(path string, pairs []EnvPair, force, dryRun bool, forbidBrowserPrefixed []string) (WriteEnvResult, error) {
	if len(pairs) == 0 {
		return WriteEnvResult{}, errors.New("at least one environment variable is required")
	}
	for _, p := range pairs {
		if !envName.MatchString(p.Key) || !envSecret.MatchString(p.Value) {
			return WriteEnvResult{}, errors.New("invalid environment variable name or unsafe secret value")
		}
		if HasBrowserBundledPrefix(p.Key) {
			return WriteEnvResult{}, errors.New("refusing to write secret to browser-bundled environment variable prefix")
		}
	}

	original, err := os.Lstat(path)
	var contents string
	if err == nil {
		if !original.Mode().IsRegular() {
			return WriteEnvResult{}, errors.New("env file must be a regular file, not a symlink or device")
		}
		f, err := openEnvFile(path)
		if err != nil {
			return WriteEnvResult{}, err
		}
		contents, err = readEnvFile(f, original)
		if holdEnvFileThroughRename {
			defer f.Close()
		} else {
			_ = f.Close()
		}
		if err != nil {
			return WriteEnvResult{}, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return WriteEnvResult{}, err
	}

	for _, baseKey := range forbidBrowserPrefixed {
		if badVar, found := FindBrowserBundledVar(contents, baseKey); found {
			return WriteEnvResult{}, errors.New("env file defines browser-bundled key " + badVar + "; remove it so the secret is not exposed to client code")
		}
	}

	updated := contents
	allAlreadySet := original != nil
	for _, p := range pairs {
		next, alreadySet, applyErr := applyEnvPair(updated, p.Key, p.Value, force)
		if applyErr != nil {
			return WriteEnvResult{}, applyErr
		}
		if !alreadySet {
			allAlreadySet = false
		}
		updated = next
	}

	if allAlreadySet {
		return WriteEnvResult{Written: false, AlreadySet: true}, nil
	}
	if dryRun {
		return WriteEnvResult{Written: false, AlreadySet: false}, nil
	}

	tmp, err := os.CreateTemp(filepath.Dir(path), ".env-*")
	if err != nil {
		return WriteEnvResult{}, err
	}
	defer os.Remove(tmp.Name())
	if err = tmp.Chmod(0o600); err == nil {
		err = RestrictToOwner(tmp.Name(), false)
	}
	if err == nil {
		_, err = tmp.WriteString(updated)
	}
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err != nil {
		return WriteEnvResult{}, err
	} else if closeErr != nil {
		return WriteEnvResult{}, closeErr
	}
	if original == nil {
		// A concurrent creator must win rather than have its secret replaced.
		if err := os.Link(tmp.Name(), path); err != nil {
			return WriteEnvResult{}, err
		}
		return WriteEnvResult{Written: true}, nil
	}
	current, err := os.Lstat(path)
	if err != nil {
		return WriteEnvResult{}, err
	}
	if !os.SameFile(original, current) {
		return WriteEnvResult{}, errors.New("env file changed while writing")
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return WriteEnvResult{}, err
	}
	return WriteEnvResult{Written: true}, nil
}

func applyEnvPair(contents, key, value string, force bool) (string, bool, error) {
	assignment := envAssignmentRegexp(key)
	var out strings.Builder
	found := false
	changed := false
	for line := range strings.SplitAfterSeq(contents, "\n") {
		if parts := assignment.FindStringSubmatch(line); parts != nil {
			head, gap, current, tail := parts[1], parts[2], parts[3], parts[4]
			if strings.HasPrefix(current, "#") {
				// "KEY= # note" is an empty value with a comment, which
				// stays a comment only while whitespace precedes it.
				gap, current, tail = "", "", cmp.Or(gap, " ")+current+tail
			}
			found = true
			if unquoteEnvValue(current) == value {
				out.WriteString(line)
				continue
			}
			if !force && current != "" && current != `""` && current != `''` {
				return "", false, ErrEnvKeyExists
			}
			changed = true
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
		changed = true
	}
	return out.String(), found && !changed, nil
}

func unquoteEnvValue(raw string) string {
	if len(raw) >= 2 && ((raw[0] == '"' && raw[len(raw)-1] == '"') || (raw[0] == '\'' && raw[len(raw)-1] == '\'')) {
		return raw[1 : len(raw)-1]
	}
	return raw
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
	matches := 0
	found := false
	for line := range strings.SplitAfterSeq(contents, "\n") {
		parts := assignment.FindStringSubmatch(line)
		if parts == nil {
			continue
		}
		matches++
		if matches > 1 {
			return "", false, errors.New("env file contains duplicate assignments for " + key)
		}
		current := parts[3]
		if strings.HasPrefix(current, "#") || current == "" || current == `""` || current == `''` {
			continue
		}
		value = unquoteEnvValue(current)
		found = true
	}
	return value, found, nil
}

func envAssignmentRegexp(key string) *regexp.Regexp {
	return regexp.MustCompile(`^([ \t]*(?:export[ \t]+)?` + key + `[ \t]*=)([ \t]*)(.*?)((?:[ \t]+#[^\r\n]*|[ \t]*)\r?\n?)$`)
}
