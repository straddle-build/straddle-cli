// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

package cliutil

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// TestRedactCredentials pins the credential shapes that must be scrubbed from
// user-visible error output while leaving benign prose untouched.
func TestRedactCredentials(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "bearer token",
			input: "upstream echoed Bearer abc123.def456",
			want:  "upstream echoed [REDACTED]",
		},
		{
			name:  "sk key",
			input: "token sk-abcdefghijklmnop failed",
			want:  "token [REDACTED] failed",
		},
		{
			name:  "sk_test key",
			input: "failed with sk_test_synthetic_000001, retry later",
			want:  "failed with [REDACTED], retry later",
		},
		{
			name:  "sk_live key",
			input: "failed with sk_live_synthetic_000002. Check config.",
			want:  "failed with [REDACTED]. Check config.",
		},
		{
			name:  "lowercase basic credential",
			input: "err Basic azpr here",
			want:  "err [REDACTED] here",
		},
		{"webhook secret", "bad whsec_ab+/cd-_==.", "bad [REDACTED]."},
		{"application key", "bad appsk_ab-_cd.us.", "bad [REDACTED]."},
		{"basic webhook secret", "Basic whsec_example", "[REDACTED]"},
		{"bearer application key", "Bearer appsk_example.us", "[REDACTED]"},
		{"query webhook secret", "?key=whsec_example%3D", "?[REDACTED]"},
		{"basic application key", "Basic appsk_example.us", "[REDACTED]"},
		{"query application key", "?key=appsk_example.eu", "?[REDACTED]"},
		{"percent-encoded webhook secret", "?secret=whsec_ab%2Bcd%2Fef%3D%3D", "?secret=[REDACTED]"},
		{"percent-encoded application key", "?token=appsk_foo%2Bbar.us", "?token=[REDACTED]"},
		{"percent-encoded secret before another parameter", "?secret=whsec_ab%2Bcd%3D&next=1", "?secret=[REDACTED]&next=1"},
		{"percent-encoded secret before punctuation", "bad ?secret=whsec_ab%2Bcd%3D.", "bad ?secret=[REDACTED]."},
		{"bearer webhook secret", "Bearer whsec_example==", "[REDACTED]"},
		{"contract paykey", "bad pk_test_example_bank_account.", "bad [REDACTED]."},
		{"masked contract paykey", "bad pk_test_****_bank_account.", "bad [REDACTED]."},
		{"live paykey", "bad pk_live_example_bank_account.", "bad [REDACTED]."},
		{"basic prose", "Basic rate-limit exceeded; basic end-to-end test; Basic auth.", "Basic rate-limit exceeded; basic end-to-end test; Basic auth."},
		{"basic jwt", "Basic eyJfake.eyJpayload.signature", "[REDACTED]"},
		{"authorization basic jwt", "Authorization: Basic eyJfake.eyJpayload.signature", "Authorization: [REDACTED]"},
		{"basic api key", "Basic sk_test_example", "[REDACTED]"},
		{"basic masked paykey", "Basic pk_test_****_bank_account", "[REDACTED]"},
		{"bearer masked paykey", "Bearer pk_test_****_bank_account", "[REDACTED]"},
		{"query masked paykey", "key=pk_test_****_bank_account", "[REDACTED]"},
		{
			name:  "basic header base64 user:pass",
			input: "upstream echoed Basic dXNlcjpwYXNz, check auth",
			want:  "upstream echoed [REDACTED], check auth",
		},
		{
			name:  "authorization basic header",
			input: "Authorization: Basic example",
			want:  "Authorization: [REDACTED]",
		},
		{
			name:  "basic synthetic token",
			input: "header Basic synthetic_token_123 rejected",
			want:  "header [REDACTED] rejected",
		},
		{
			name:  "pk1 paykey",
			input: "invalid paykey pk1.synthetic123.tokenvalue.",
			want:  "invalid paykey [REDACTED].",
		},
		{
			name:  "jwt token",
			input: "token " + "eyJhbGciOiJub25lIn0." + "eyJzdWIiOiJ0ZXN0In0." + "syntheticsig000" + " expired",
			want:  "token [REDACTED] expired",
		},
		{
			name:  "bearer jwt redacts whole header",
			input: "Authorization: Bearer " + "eyJhbGciOiJub25lIn0." + "eyJzdWIiOiJ0ZXN0In0." + "syntheticsig000",
			want:  "Authorization: [REDACTED]",
		},
		{
			name:  "non-eyJ three-segment synthetic jwt",
			input: "tok=" + strings.Repeat("a", 20) + "." + strings.Repeat("b", 20) + "." + strings.Repeat("c", 20) + ";",
			want:  "tok=[REDACTED];",
		},
		{
			name:  "key parameter",
			input: "request rejected for key=secretvalue",
			want:  "request rejected for [REDACTED]",
		},
		{
			name:  "benign text",
			input: "request rejected for missing page number",
			want:  "request rejected for missing page number",
		},
		{
			name:  "benign basic prose preserved",
			input: "Basic auth failed; Basic Auth required; Basic HTTP error; risk-assessment api.straddle.com v1.2.3",
			want:  "Basic auth failed; Basic Auth required; Basic HTTP error; risk-assessment api.straddle.com v1.2.3",
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := RedactCredentials(tc.input); got != tc.want {
				t.Fatalf("RedactCredentials(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

func TestRedactCredentialsBase64StandardValues(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"bearer token", "Bearer fixture+part/with=padding", "[REDACTED]"},
		{"key query parameter", `{"detail":"?key=fixture+part/with=padding"}`, `{"detail":"?[REDACTED]"}`},
		{"percent-encoded key query parameter", `{"detail":"?key=fixture%2Bpart%2Fwith%3Dpadding"}`, `{"detail":"?[REDACTED]"}`},
		{"sanitized error body", `{"error":"Bearer fixture+part/with=padding"}`, `{"error":"[REDACTED]"}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := RedactCredentials(tc.in); got != tc.want {
				t.Fatalf("RedactCredentials(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestSanitizeErrorBody(t *testing.T) {
	t.Parallel()

	jwt := "eyJhbGciOiJub25lIn0." + "eyJzdWIiOiJ0ZXN0In0." + "syntheticsig000"
	cases := []struct {
		name       string
		input      string
		secretPart string
		wantExact  string
	}{
		{
			name:      "webhook secret straddling byte 200",
			input:     strings.Repeat("a", 194) + " whsec_ab+/cd== tail",
			wantExact: strings.Repeat("a", 194) + " [REDA...",
		},
		{
			name:      "application key straddling byte 200",
			input:     strings.Repeat("a", 194) + " appsk_example.us tail",
			wantExact: strings.Repeat("a", 194) + " [REDA...",
		},
		{
			name:       "percent-encoded webhook secret straddling byte 200",
			input:      strings.Repeat("a", 185) + " whsec_ab%2Bcd%2Fef%3D%3D tail",
			secretPart: "%2B",
			wantExact:  strings.Repeat("a", 185) + " [REDACTED] tai...",
		},
		{
			name:       "sk_test straddling byte 200",
			input:      strings.Repeat("a", 194) + " sk_test_synthetic_000001 tail",
			secretPart: "sk_test",
			wantExact:  strings.Repeat("a", 194) + " [REDA...",
		},
		{
			name:       "sk_live straddling byte 200",
			input:      strings.Repeat("a", 194) + " sk_live_synthetic_000002 tail",
			secretPart: "sk_live",
			wantExact:  strings.Repeat("a", 194) + " [REDA...",
		},
		{
			name:       "sk- straddling byte 200",
			input:      strings.Repeat("a", 194) + " sk-abcdefgh123456 tail",
			secretPart: "sk-",
			wantExact:  strings.Repeat("a", 194) + " [REDA...",
		},
		{
			name:       "basic header straddling byte 200",
			input:      strings.Repeat("a", 191) + " Basic dXNlcjpwYXNz tail",
			secretPart: "dXNlcjpwYXNz",
			wantExact:  strings.Repeat("a", 191) + " [REDACTE...",
		},
		{
			name:       "bearer header straddling byte 200",
			input:      strings.Repeat("a", 191) + " Bearer synthetic_token_123 tail",
			secretPart: "synthetic_token",
			wantExact:  strings.Repeat("a", 191) + " [REDACTE...",
		},
		{
			name:       "pk1 paykey straddling byte 200",
			input:      strings.Repeat("a", 195) + " pk1.synthetic123.tokenvalue tail",
			secretPart: "pk1",
			wantExact:  strings.Repeat("a", 195) + " [RED...",
		},
		{
			name:       "jwt straddling byte 200",
			input:      strings.Repeat("a", 189) + " " + jwt + " tail",
			secretPart: "eyJhbG",
			wantExact:  strings.Repeat("a", 189) + " [REDACTED]...",
		},
		{
			name:      "utf8 multi-byte rune at boundary",
			input:     strings.Repeat("a", 199) + "€" + strings.Repeat("b", 20),
			wantExact: strings.Repeat("a", 199) + "...",
		},
		{
			name:      "utf8 all multi-byte runes past cap",
			input:     strings.Repeat("é", 120),
			wantExact: strings.Repeat("é", 100) + "...",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := SanitizeErrorBody(tc.input)
			if !utf8.ValidString(got) {
				t.Fatalf("SanitizeErrorBody produced invalid UTF-8: %q", got)
			}
			if strings.ContainsRune(got, utf8.RuneError) {
				t.Fatalf("SanitizeErrorBody produced replacement rune U+FFFD: %q", got)
			}
			if tc.secretPart != "" && strings.Contains(got, tc.secretPart) {
				t.Fatalf("SanitizeErrorBody leaked secret fragment %q in %q", tc.secretPart, got)
			}
			if tc.wantExact != "" && got != tc.wantExact {
				t.Fatalf("SanitizeErrorBody = %q, want %q", got, tc.wantExact)
			}
			if len(got) > 203 {
				t.Fatalf("len(SanitizeErrorBody) = %d, want <= 203", len(got))
			}
		})
	}
}
