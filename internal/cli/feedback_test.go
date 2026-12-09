// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

package cli

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"
)

func TestFeedback_RedactsCredentialsAcrossLedgerStdoutAndSend(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("STRADDLE_FEEDBACK_AUTO_SEND", "")

	var posted atomic.Int32
	var receivedBody string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posted.Add(1)
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("reading feedback POST body: %v", err)
		}
		receivedBody = string(data)
		w.WriteHeader(http.StatusAccepted)
	}))
	defer server.Close()
	t.Setenv("STRADDLE_FEEDBACK_ENDPOINT", server.URL)

	jwt := "eyJhbGciOiJub25lIn0." + "eyJzdWIiOiJ0ZXN0In0." + "syntheticsig000"
	secrets := []string{
		"Basic dXNlcjpwYXNz",
		"Basic azpr",
		"Basic pk_test_****_bank_account",
		"Bearer synthetic_bearer_000001",
		"sk_test_synthetic_000001",
		"sk_live_synthetic_000002",
		"pk1.synthetic123.tokenvalue",
		jwt,
	}
	input := "hit auth error with " +
		strings.Join(secrets, ", ") +
		" while running charges list"

	// Default invocation stays local even when endpoint is set.
	stdoutLocal, stderrLocal, err := runRootForAPITest(t, []string{"--json", "feedback", input}, "")
	if err != nil {
		t.Fatalf("feedback local failed: %v\nstderr: %s", err, stderrLocal)
	}
	if posted.Load() != 0 {
		t.Fatalf("default feedback unexpectedly POSTed %d times", posted.Load())
	}

	// Explicit --send posts the redacted entry upstream.
	stdoutSend, stderrSend, err := runRootForAPITest(t, []string{"--json", "feedback", "--send", input}, "")
	if err != nil {
		t.Fatalf("feedback --send failed: %v\nstderr: %s", err, stderrSend)
	}
	if posted.Load() != 1 {
		t.Fatalf("feedback --send POST count = %d, want 1", posted.Load())
	}

	ledgerPath := filepath.Join(home, ".straddle", "feedback.jsonl")
	ledgerBytes, err := os.ReadFile(ledgerPath)
	if err != nil {
		t.Fatalf("reading feedback ledger: %v", err)
	}
	ledger := string(ledgerBytes)

	for _, surface := range []struct {
		name string
		body string
	}{
		{"local stdout", stdoutLocal},
		{"send stdout", stdoutSend},
		{"send stderr", stderrSend},
		{"ledger", ledger},
		{"post body", receivedBody},
	} {
		for _, fragment := range []string{
			"dXNlcjpwYXNz",
			"azpr",
			"_bank_account",
			"synthetic_bearer_000001",
			"sk_test_synthetic_000001",
			"sk_live_synthetic_000002",
			"pk1.synthetic123.tokenvalue",
			strings.Split(jwt, ".")[0],
		} {
			if strings.Contains(surface.body, fragment) {
				t.Fatalf("%s leaked secret %q: %s", surface.name, fragment, surface.body)
			}
		}
		if surface.name != "send stderr" && !strings.Contains(surface.body, "while running charges list") {
			t.Fatalf("%s dropped adjacent non-secret prose: %s", surface.name, surface.body)
		}
		if surface.name != "send stderr" && !strings.Contains(surface.body, "[REDACTED]") {
			t.Fatalf("%s missing [REDACTED]: %s", surface.name, surface.body)
		}
	}

	var sentEntry FeedbackEntry
	if err := json.Unmarshal([]byte(receivedBody), &sentEntry); err != nil {
		t.Fatalf("POST body is invalid JSON: %v\nbody: %s", err, receivedBody)
	}
	wantText := "hit auth error with " + strings.Repeat("[REDACTED], ", len(secrets)-1) + "[REDACTED] while running charges list"
	if sentEntry.Text != wantText {
		t.Fatalf("sent entry text = %q, want %q", sentEntry.Text, wantText)
	}
}

func TestFeedback_RedactsBeforeTruncationAndPreservesUTF8Boundary(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("STRADDLE_FEEDBACK_ENDPOINT", "")
	t.Setenv("STRADDLE_FEEDBACK_AUTO_SEND", "")

	// Place a secret straddling byte 4096 in the raw input, and in a second run
	// place a 3-byte rune straddling byte 4096.
	straddling := strings.Repeat("a", 4090) + " pk1.synthetic123.tokenvalue tail"
	stdout, stderr, err := runRootForAPITest(t, []string{"--json", "feedback", "--stdin"}, straddling)
	if err != nil {
		t.Fatalf("feedback straddling failed: %v\nstderr: %s", err, stderr)
	}
	if strings.Contains(stdout, "pk1") || strings.Contains(stdout, "synthetic123") {
		t.Fatalf("stdout leaked straddling paykey: %s", stdout)
	}

	utf8Input := strings.Repeat("a", 4094) + "€" + strings.Repeat("b", 50)
	stdoutUTF8, stderrUTF8, err := runRootForAPITest(t, []string{"--json", "feedback", "--stdin"}, utf8Input)
	if err != nil {
		t.Fatalf("feedback utf8 failed: %v\nstderr: %s", err, stderrUTF8)
	}

	var resp struct {
		Recorded  bool          `json:"recorded"`
		Truncated bool          `json:"truncated"`
		Entry     FeedbackEntry `json:"entry"`
	}
	if err := json.Unmarshal([]byte(stdoutUTF8), &resp); err != nil {
		t.Fatalf("invalid stdout JSON: %v\nraw: %s", err, stdoutUTF8)
	}
	if !resp.Recorded || !resp.Truncated {
		t.Fatalf("got recorded=%v truncated=%v, want true/true", resp.Recorded, resp.Truncated)
	}
	if !utf8.ValidString(resp.Entry.Text) || strings.ContainsRune(resp.Entry.Text, utf8.RuneError) {
		t.Fatalf("entry text has invalid UTF-8 or replacement rune: %q", resp.Entry.Text)
	}
	if len(resp.Entry.Text) != 4094 {
		t.Fatalf("len(entry.Text) = %d, want 4094 (partial multi-byte rune dropped cleanly)", len(resp.Entry.Text))
	}

	ledgerBytes, err := os.ReadFile(filepath.Join(home, ".straddle", "feedback.jsonl"))
	if err != nil {
		t.Fatalf("reading feedback ledger: %v", err)
	}
	if !utf8.Valid(ledgerBytes) || strings.ContainsRune(string(ledgerBytes), utf8.RuneError) {
		t.Fatalf("ledger contains invalid UTF-8 or replacement rune: %s", string(ledgerBytes))
	}
}

func TestFeedbackList_RedactsLegacyEntries(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	ledgerDir := filepath.Join(home, ".straddle")
	if err := os.MkdirAll(ledgerDir, 0o700); err != nil {
		t.Fatalf("mkdir ledger dir: %v", err)
	}
	legacy := `{"text":"old sk_test_synthetic_000001 and pk1.synthetic123.tokenvalue","cli":"straddle","version":"1.0.0","timestamp":"2026-12-01T00:00:00Z"}` + "\n"
	if err := os.WriteFile(filepath.Join(ledgerDir, "feedback.jsonl"), []byte(legacy), 0o600); err != nil {
		t.Fatalf("write legacy ledger: %v", err)
	}

	stdout, stderr, err := runRootForAPITest(t, []string{"--json", "feedback", "list"}, "")
	if err != nil {
		t.Fatalf("feedback list failed: %v\nstderr: %s", err, stderr)
	}
	if strings.Contains(stdout, "sk_test_") || strings.Contains(stdout, "pk1.synthetic123") {
		t.Fatalf("feedback list leaked credential: %s", stdout)
	}
	if !strings.Contains(stdout, "[REDACTED] and [REDACTED]") {
		t.Fatalf("feedback list missing expected redaction: %s", stdout)
	}
}

func TestFeedback_SendErrorRedactsEndpointQueryCredential(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("STRADDLE_FEEDBACK_AUTO_SEND", "")
	t.Setenv("STRADDLE_FEEDBACK_ENDPOINT", "http://127.0.0.1:1/feedback?key=synthetic_endpoint_secret")

	stdout, stderr, err := runRootForAPITest(t, []string{"--json", "feedback", "--send", "hello"}, "")
	if err != nil {
		t.Fatalf("feedback --send failed unexpectedly: %v", err)
	}
	for _, out := range []string{stdout, stderr} {
		if strings.Contains(out, "synthetic_endpoint_secret") {
			t.Fatalf("output leaked endpoint query secret: %s", out)
		}
	}
}
