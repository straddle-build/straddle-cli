// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

// Package cliutil contains shared helpers used across the Straddle CLI.
// Helpers live in their own package (not in package cli) to avoid symbol
// collisions with agent-authored commands in package cli. Callers import as
// `cliutil` and invoke `cliutil.RetryAfter(...)`,
// `cliutil.RedactCredentials(...)`, etc.
package cliutil

import (
	"bytes"
	"encoding/base64"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// ParseStoredTime parses timestamps read back from SQLite-backed generated
// stores. modernc.org/sqlite can serialize time.Time using Go's native
// time.String format, while hand-written sync code often stores RFC3339.
// Use this helper instead of a single time.Parse(time.RFC3339, value) call
// when scanning timestamp columns from the store.
func ParseStoredTime(s string) time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}
	}
	for _, layout := range []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05.999999999 -0700 MST",
		"2006-01-02 15:04:05.999999 -0700 MST",
		"2006-01-02 15:04:05.999 -0700 MST",
		"2006-01-02 15:04:05 -0700 MST",
		"2006-01-02 15:04:05.999999999 -0700",
		"2006-01-02 15:04:05 -0700",
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t
		}
	}
	return time.Time{}
}

// LooksLikeAuthError checks if an error message body contains auth-related
// keywords. The key/token patterns require an auth-bearing context (e.g.
// "api key", "access token", "missing … key") so that ordinary validation
// errors whose JSON bodies happen to carry a field named "key" or "token" are
// not misclassified as authentication failures. A bare \bkey\b would match the
// JSON field name "key" because the surrounding quotes are word boundaries.
func LooksLikeAuthError(msg string) bool {
	lower := strings.ToLower(msg)
	patterns := []string{
		`\bunauthorized\b`,
		`\bforbidden\b`,
		`\bauthenticat`,
		`\bcredential`,
		`\bapi[_\s-]?key`,
		`\baccess[_\s-]?token`,
		`\bauth[_\s-]?token`,
		`\bbearer[_\s-]?token`,
		`missing.{0,20}(api[_\s-]?key|token|key)`,
		`required.{0,20}(api[_\s-]?key|token|key)`,
		`invalid.{0,20}(api[_\s-]?key|token|key)`,
		`expired.{0,20}token`,
		`revoked.{0,20}token`,
	}
	for _, p := range patterns {
		if matched, _ := regexp.MatchString(p, lower); matched {
			return true
		}
	}
	return false
}

// credPatterns matches credential-shaped substrings for redaction from
// user-visible output and feedback logs. Branch order matters: Basic/Bearer
// prefixes and key= query parameters must win before inner token patterns
// so "Bearer eyJ..." redacts as one "[REDACTED]" rather than "Bearer [REDACTED]".
const basicValuePattern = `[a-z0-9_*+/=-]+(?:\.[a-z0-9_*+/=-]+)*`

// URLs carry the +, / and = of a base64 value as percent escapes.
const encodedValuePattern = `(?:[a-z0-9_*+/=-]|%[0-9a-f]{2})+(?:\.(?:[a-z0-9_*+/=-]|%[0-9a-f]{2})+)*`

var credPatterns = regexp.MustCompile(`(?i)(?:(?:proxy-)?authorization\s*:\s*)?\bbasic\s+` + basicValuePattern + `|\bbearer\s+[a-z0-9.*_+/=-]+|key=(?:[a-z0-9.*_+/=-]|%[0-9a-f]{2})+|\b(?:whsec|appsk)_` + encodedValuePattern + `|\bsk_(?:live|test)_[a-z0-9_-]+|\bsk-[a-z0-9]{8,}|\bpk_(?:live|test)_[a-z0-9_*-]+|\bpk1\.[a-z0-9_-]+(?:\.[a-z0-9_-]+)*={0,2}|(?-i:\beyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]{3,}\.[A-Za-z0-9_-]{3,}={0,2})|\b[a-z0-9_-]{20,}\.[a-z0-9_-]{20,}\.[a-z0-9_-]{20,}={0,2}`)

var basicHeaderPrefix = regexp.MustCompile(`(?i)^((?:(?:proxy-)?authorization\s*:\s*)?)basic\s+(` + basicValuePattern + `)$`)

func looksLikeBasicCredential(token string) bool {
	upperAfterStart := false
	hasLower := false
	for i := range len(token) {
		c := token[i]
		switch {
		case c >= '0' && c <= '9':
			return true
		case c == '+' || c == '/' || c == '=':
			return true
		case c >= 'A' && c <= 'Z':
			if i > 0 {
				upperAfterStart = true
			}
		case c >= 'a' && c <= 'z':
			hasLower = true
		}
	}
	// Reject plain English words ("auth", "Auth") and all-caps acronyms ("AUTH", "HTTP")
	// while catching mixed-case base64 tokens.
	if hasLower && upperAfterStart {
		return true
	}
	// Padded tokens matched '=' above. Unpadded user:pass can look like a word.
	decoded, err := base64.RawStdEncoding.DecodeString(token)
	if err != nil || bytes.IndexByte(decoded, ':') < 0 {
		return false
	}
	for _, b := range decoded {
		if b < ' ' || b > '~' {
			return false
		}
	}
	return true
}

// RedactCredentials strips credential-shaped strings from s without
// truncating it. Applied to API error bodies and feedback at the source so a
// hostile or misconfigured server cannot reflect a credential back through CLI
// output.
func RedactCredentials(s string) string {
	return credPatterns.ReplaceAllStringFunc(s, func(match string) string {
		if m := basicHeaderPrefix.FindStringSubmatch(match); m != nil {
			headerPrefix, token := m[1], m[2]
			if headerPrefix == "" && !looksLikeBasicCredential(token) && !credPatterns.MatchString(token) {
				return match
			}
			return headerPrefix + "[REDACTED]"
		}
		return "[REDACTED]"
	})
}

// TruncateUTF8 caps s at maxBytes on a valid UTF-8 rune boundary and strips any
// invalid UTF-8 sequences. Returns the resulting string and whether truncation
// occurred.
func TruncateUTF8(s string, maxBytes int) (string, bool) {
	s = strings.ToValidUTF8(s, "")
	if maxBytes <= 0 {
		if s == "" {
			return "", false
		}
		return "", true
	}
	if len(s) <= maxBytes {
		return s, false
	}
	cut := 0
	for i := 0; i < len(s); {
		_, size := utf8.DecodeRuneInString(s[i:])
		if i+size > maxBytes {
			break
		}
		i += size
		cut = i
	}
	return s[:cut], true
}

// SanitizeErrorBody strips credential-shaped strings from error output before
// truncating on a valid UTF-8 rune boundary.
func SanitizeErrorBody(msg string) string {
	const maxErrorBodyBytes = 200
	redacted := RedactCredentials(msg)
	truncated, ok := TruncateUTF8(redacted, maxErrorBodyBytes)
	if !ok {
		return truncated
	}
	return truncated + "..."
}
