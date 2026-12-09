// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

package client

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"github.com/straddle-build/straddle-cli/internal/config"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestClient_FinalRateLimitResponseAdjustsSharedRate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := New(&config.Config{BaseURL: "https://api.example.com"}, time.Second, 8)
		client.NoCache = true
		client.HTTPClient.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusTooManyRequests,
				Header:     http.Header{"Retry-After": []string{"1"}},
				Body:       io.NopCloser(strings.NewReader(`{"error":"slow down"}`)),
			}, nil
		})

		_, err := client.Get("/limited", nil)
		if err == nil {
			t.Fatal("Get() error = nil, want exhausted HTTP 429 error")
		}
		if got := client.RateLimit(); got != 0.5 {
			t.Fatalf("rate after four HTTP 429 responses = %v, want 0.5", got)
		}
	})
}

func TestTruncateBody(t *testing.T) {
	t.Parallel()

	const maxBytes = 4096

	cases := []struct {
		name        string
		input       []byte
		wantLen     int
		wantHasTail bool
	}{
		{"empty", nil, 0, false},
		{"under cap", []byte("hello"), 5, false},
		{"at cap", bytes.Repeat([]byte("a"), maxBytes), maxBytes, false},
		{"one over cap", bytes.Repeat([]byte("a"), maxBytes+1), maxBytes + 3, true},
		{"huge body", bytes.Repeat([]byte("a"), maxBytes*8), maxBytes + 3, true},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := truncateBody(tc.input)
			if len(got) != tc.wantLen {
				t.Fatalf("len = %d, want %d", len(got), tc.wantLen)
			}
			if tc.wantHasTail && !strings.HasSuffix(got, "...") {
				t.Fatalf("want trailing %q", "...")
			}
			if !tc.wantHasTail && strings.HasSuffix(got, "...") {
				t.Fatalf("unexpected trailing %q in %q", "...", got)
			}
		})
	}
}

func TestTruncateBody_UTF8RuneAtBoundary(t *testing.T) {
	t.Parallel()

	// '€' is 3 bytes (0xE2 0x82 0xAC). Place it so the slice at byte 4096 cuts
	// mid-rune; strings.ToValidUTF8 should drop the partial rune cleanly rather
	// than emit U+FFFD or invalid UTF-8.
	prefix := strings.Repeat("a", 4094)
	body := []byte(prefix + "€" + strings.Repeat("b", 100))
	got := truncateBody(body)

	if !utf8.ValidString(got) {
		t.Fatalf("output is not valid UTF-8")
	}
	if strings.ContainsRune(got, utf8.RuneError) {
		t.Fatalf("output contains replacement rune U+FFFD")
	}
	if !strings.HasSuffix(got, "...") {
		t.Fatalf("want trailing %q", "...")
	}
	// Partial rune must be dropped, not replaced: 4094 valid bytes + "...".
	if want := 4094 + 3; len(got) != want {
		t.Fatalf("len = %d, want %d (partial rune should be dropped, not replaced)", len(got), want)
	}
}

func TestTruncateBody_RedactsBeforeTruncation(t *testing.T) {
	t.Parallel()

	jwt := "eyJhbGciOiJub25lIn0." + "eyJzdWIiOiJ0ZXN0In0." + "syntheticsig000"
	cases := []struct {
		name       string
		input      []byte
		secretPart string
	}{
		{
			name:       "basic straddling byte 4096",
			input:      []byte(strings.Repeat("a", 4088) + " Basic dXNlcjpwYXNz tail"),
			secretPart: "dXNlcjpwYXNz",
		},
		{
			name:       "bearer straddling byte 4096",
			input:      []byte(strings.Repeat("a", 4088) + " Bearer synthetic_token_123 tail"),
			secretPart: "synthetic_token",
		},
		{
			name:       "sk_test straddling byte 4096",
			input:      []byte(strings.Repeat("a", 4090) + " sk_test_synthetic_000001 tail"),
			secretPart: "sk_test",
		},
		{
			name:       "sk_live straddling byte 4096",
			input:      []byte(strings.Repeat("a", 4090) + " sk_live_synthetic_000002 tail"),
			secretPart: "sk_live",
		},
		{
			name:       "pk1 paykey straddling byte 4096",
			input:      []byte(strings.Repeat("a", 4091) + " pk1.synthetic123.tokenvalue tail"),
			secretPart: "pk1",
		},
		{
			name:       "jwt straddling byte 4096",
			input:      []byte(strings.Repeat("a", 4085) + " " + jwt + " tail"),
			secretPart: "eyJhbG",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := truncateBody(tc.input)
			if !utf8.ValidString(got) {
				t.Fatalf("output is not valid UTF-8: %q", got)
			}
			if strings.Contains(got, tc.secretPart) {
				t.Fatalf("truncateBody leaked secret fragment %q in %q", tc.secretPart, got)
			}
			if !strings.Contains(got, "[RED") {
				t.Fatalf("expected redaction marker prefix in %q", got)
			}
			if len(got) > 4096+3 {
				t.Fatalf("len(truncateBody) = %d, want <= %d", len(got), 4096+3)
			}
		})
	}
}

func TestClient_APIErrorBodyRedactsBeforeTruncation(t *testing.T) {
	c := New(&config.Config{BaseURL: "https://api.example.com"}, time.Second, 0)
	c.NoCache = true
	payload := "Basic azpr " + strings.Repeat("a", 4069) + " pk1.synthetic123.tokenvalue" + " €" + strings.Repeat("b", 50)
	c.HTTPClient.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusBadRequest,
			Body:       io.NopCloser(strings.NewReader(payload)),
		}, nil
	})

	_, err := c.Get("/fail", nil)
	if err == nil {
		t.Fatal("Get() error = nil, want *APIError")
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("error = %T, want *APIError", err)
	}
	if !strings.HasPrefix(apiErr.Body, "[REDACTED] ") {
		t.Fatal("APIError.Body did not redact the Basic credential")
	}
	if strings.Contains(apiErr.Body, "pk1") || strings.Contains(apiErr.Body, "synthetic123") {
		t.Fatalf("APIError.Body leaked paykey: %q", apiErr.Body)
	}
	if !strings.Contains(apiErr.Body, "[REDACTED]") {
		t.Fatalf("APIError.Body missing [REDACTED]: %q", apiErr.Body)
	}
	if !utf8.ValidString(apiErr.Body) {
		t.Fatalf("APIError.Body is not valid UTF-8: %q", apiErr.Body)
	}
}
