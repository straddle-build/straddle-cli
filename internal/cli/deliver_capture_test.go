// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/straddle-build/straddle-cli/internal/store"
)

// deliverTestEnv isolates env vars for a --deliver capture test. Mirrors the
// env setup runSyncCommand uses but does NOT swap os.Stdout (the MultiWriter
// set up by PersistentPreRunE writes to both os.Stdout and deliverBuf; we
// only check deliverBuf, so real stdout output is harmless).
func deliverTestEnv(t *testing.T, baseURL string) {
	t.Helper()
	configDir := t.TempDir()
	t.Setenv("HOME", configDir)
	t.Setenv("STRADDLE_CONFIG", filepath.Join(configDir, "config.toml"))
	t.Setenv("STRADDLE_PLATFORM_CONFIG", filepath.Join(configDir, "platform.toml"))
	t.Setenv("STRADDLE_API_KEY", "test_key")
	t.Setenv("STRADDLE_BASE_URL", baseURL)
	t.Setenv("STRADDLE_VERIFY", "")
	t.Setenv("STRADDLE_VERIFY_LIVE_HTTP", "")
	t.Setenv("NO_COLOR", "1")
	t.Setenv("TERM", "dumb")
}

// assertDeliverBufNonEmpty fails the test if the deliver buffer is nil or empty,
// which is the symptom of the bug: raw os.Stdout writes bypass the MultiWriter
// so deliverBuf never receives the output.
func assertDeliverBufNonEmpty(t *testing.T, flags *rootFlags) {
	t.Helper()
	if flags.deliverBuf == nil {
		t.Fatal("deliverBuf is nil; --deliver did not set up capture (PersistentPreRunE did not run?)")
	}
	if flags.deliverBuf.Len() == 0 {
		t.Fatal("deliverBuf is empty; the command wrote to raw os.Stdout instead of cmd.OutOrStdout()")
	}
}

// assertEveryLineValidJSON fails the test if any non-empty line in buf is not
// valid JSON. Sync and tail emit NDJSON, so every line must be a standalone
// JSON object for line-by-line consumers to work.
func assertEveryLineValidJSON(t *testing.T, buf []byte) {
	t.Helper()
	for i, line := range bytes.Split(buf, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var ev map[string]any
		if err := json.Unmarshal(line, &ev); err != nil {
			t.Fatalf("deliverBuf line %d is not valid JSON: %v\nline=%s\nfull buf:\n%s", i, err, string(line), string(buf))
		}
	}
}

// TestSyncOutputCapturedByDeliver verifies that straddle sync's NDJSON event
// stream (sync_start, sync_progress, sync_complete, sync_summary) is captured
// by the --deliver buffer. Before the fix, sync wrote every event to raw
// os.Stdout via fmt.Fprintf(os.Stdout, ...), bypassing the
// io.MultiWriter(os.Stdout, deliverBuf) that PersistentPreRunE installs via
// cmd.SetOut — so the deliver buffer stayed empty while stdout showed the
// full stream.
//
// This is the sync counterpart to TestAnalyticsOutputCapturedByDeliver.
func TestSyncOutputCapturedByDeliver(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"id":"c1"},{"id":"c2"}]`))
	}))
	defer server.Close()

	deliverTestEnv(t, server.URL)
	dbPath := filepath.Join(t.TempDir(), "data.db")

	var flags rootFlags
	cmd := newRootCmd(&flags)
	cmd.SetArgs([]string{
		"sync", "--resources", "customers",
		"--db", dbPath, "--max-pages", "1",
		"--deliver", "file:" + filepath.Join(t.TempDir(), "out.json"),
	})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("sync with --deliver failed: %v", err)
	}

	assertDeliverBufNonEmpty(t, &flags)
	buf := flags.deliverBuf.Bytes()

	// The deliver buffer must contain the key sync events.
	for _, want := range []string{
		`"event":"sync_start"`,
		`"event":"sync_complete"`,
		`"event":"sync_summary"`,
	} {
		if !bytes.Contains(buf, []byte(want)) {
			t.Errorf("deliverBuf missing %s\ndeliverBuf:\n%s", want, string(buf))
		}
	}

	// Every line must be valid JSON (the NDJSON contract).
	assertEveryLineValidJSON(t, buf)

	// The sync_summary must be parseable and report the expected counts.
	summary := parseSyncSummary(t, buf)
	if summary.Success != 1 {
		t.Errorf("sync_summary success = %d, want 1\ndeliverBuf:\n%s", summary.Success, string(buf))
	}
	if summary.Errored != 0 {
		t.Errorf("sync_summary errored = %d, want 0\ndeliverBuf:\n%s", summary.Errored, string(buf))
	}
}

// TestSyncDependentOutputCapturedByDeliver verifies that the dependent-resource
// sync path (syncDependentResource) also routes its NDJSON events through the
// Cobra output writer. Before the fix, per-parent sync_warning, sync_error,
// and sync_anomaly events were emitted via fmt.Fprintf(os.Stdout, ...) inside
// syncDependentResource, bypassing the deliver buffer.
func TestSyncDependentOutputCapturedByDeliver(t *testing.T) {
	server := depTestServer(t, `[{"id":"acc1"}]`, func(parentID string) (int, string) {
		return http.StatusOK, `[{"id":"cr1"},{"id":"cr2"}]`
	})
	defer server.Close()

	deliverTestEnv(t, server.URL)
	dbPath := filepath.Join(t.TempDir(), "data.db")
	seedAccountsSync(t, dbPath, server.URL)

	var flags rootFlags
	cmd := newRootCmd(&flags)
	cmd.SetArgs([]string{
		"sync", "--resources", "capability_requests",
		"--db", dbPath, "--max-pages", "1",
		"--deliver", "file:" + filepath.Join(t.TempDir(), "out.json"),
	})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("sync dependent with --deliver failed: %v", err)
	}

	assertDeliverBufNonEmpty(t, &flags)
	buf := flags.deliverBuf.Bytes()

	// The dependent sync must produce a sync_summary with success=1.
	summary := parseSyncSummary(t, buf)
	if summary.Success != 1 {
		t.Errorf("sync_summary success = %d, want 1\ndeliverBuf:\n%s", summary.Success, string(buf))
	}
	if summary.Errored != 0 {
		t.Errorf("sync_summary errored = %d, want 0\ndeliverBuf:\n%s", summary.Errored, string(buf))
	}

	// Every line must be valid JSON.
	assertEveryLineValidJSON(t, buf)
}

// TestSyncDryRunOutputCapturedByDeliver verifies that the sync_dryrun event
// (sync.go's dry-run sentinel emission) is captured by --deliver. This is
// one of the 26 raw-os.Stdout emission sites the fix covers.
func TestSyncDryRunOutputCapturedByDeliver(t *testing.T) {
	deliverTestEnv(t, "")
	dbPath := filepath.Join(t.TempDir(), "data.db")

	var flags rootFlags
	cmd := newRootCmd(&flags)
	cmd.SetArgs([]string{
		"sync", "--resources", "customers",
		"--db", dbPath, "--dry-run",
		"--deliver", "file:" + filepath.Join(t.TempDir(), "out.json"),
	})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("sync --dry-run with --deliver failed: %v", err)
	}

	assertDeliverBufNonEmpty(t, &flags)
	buf := flags.deliverBuf.Bytes()

	if !bytes.Contains(buf, []byte(`"event":"sync_dryrun"`)) {
		t.Errorf("deliverBuf missing sync_dryrun event\ndeliverBuf:\n%s", string(buf))
	}
	if !bytes.Contains(buf, []byte(`"event":"sync_start"`)) {
		t.Errorf("deliverBuf missing sync_start event\ndeliverBuf:\n%s", string(buf))
	}
	if !bytes.Contains(buf, []byte(`"event":"sync_summary"`)) {
		t.Errorf("deliverBuf missing sync_summary event\ndeliverBuf:\n%s", string(buf))
	}

	assertEveryLineValidJSON(t, buf)
}

// tailSignalMu serializes tests that send signals to the current process.
// Only one test at a time may register for SIGINT/SIGTERM via signal.Notify
// inside tail's RunE; without serialization, a signal intended for one
// test's tail goroutine could be swallowed by another's handler.
var tailSignalMu sync.Mutex

// TestTailOutputCapturedByDeliver verifies that straddle tail's NDJSON data
// events are captured by the --deliver buffer. Before the fix, tail created
// its encoder via json.NewEncoder(os.Stdout), bypassing the MultiWriter so
// the deliver buffer stayed empty.
//
// The test starts tail with a long interval, waits for the initial fetch to
// complete, then sends SIGINT to stop the polling loop and inspects the
// deliver buffer.
func TestTailOutputCapturedByDeliver(t *testing.T) {
	tailSignalMu.Lock()
	defer tailSignalMu.Unlock()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"id":"c1"},{"id":"c2"}]`))
	}))
	defer server.Close()

	deliverTestEnv(t, server.URL)

	var flags rootFlags
	cmd := newRootCmd(&flags)
	cmd.SetArgs([]string{
		"tail", "customers", "--interval", "10s",
		"--deliver", "file:" + filepath.Join(t.TempDir(), "out.json"),
	})

	done := make(chan error, 1)
	go func() { done <- cmd.Execute() }()

	// Wait for the initial fetch to complete and the signal handler to be
	// registered. 500ms is generous enough for the httptest round-trip
	// even on a loaded CI runner.
	time.Sleep(500 * time.Millisecond)

	// Send SIGINT to stop the polling loop.
	p, err := os.FindProcess(os.Getpid())
	if err != nil {
		t.Fatalf("finding process: %v", err)
	}
	if err := p.Signal(syscall.SIGINT); err != nil {
		t.Fatalf("sending SIGINT: %v", err)
	}

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("tail with --deliver failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("tail did not stop after SIGINT (5s timeout)")
	}

	// Restore default signal handling so the test runner's SIGINT works.
	signal.Reset(syscall.SIGINT, syscall.SIGTERM)

	assertDeliverBufNonEmpty(t, &flags)
	buf := flags.deliverBuf.Bytes()

	if !bytes.Contains(buf, []byte(`"event":"data"`)) {
		t.Errorf("deliverBuf missing data event\ndeliverBuf:\n%s", string(buf))
	}

	assertEveryLineValidJSON(t, buf)

	// Verify at least 2 data events were emitted (one per item).
	events := 0
	for _, line := range bytes.Split(buf, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var ev map[string]any
		if json.Unmarshal(line, &ev) == nil && ev["event"] == "data" {
			events++
		}
	}
	if events < 2 {
		t.Errorf("expected at least 2 data events, got %d\ndeliverBuf:\n%s", events, string(buf))
	}
}

// TestNoopOutputCapturedByDeliver verifies that the no-op envelope emitted by
// writeNoop (used by --idempotent on 409 and --ignore-missing on 404) is
// captured by --deliver. Before the fix, writeNoop used
// json.NewEncoder(os.Stdout).Encode(...) which bypassed the MultiWriter.
//
// The test drives `straddle api delete /v1/customers/xyz --ignore-missing`
// against a 404 mock server. classifyDeleteError calls writeNoop which
// returns nil (success), so Execute flushes the deliver buffer to the sink.
func TestNoopOutputCapturedByDeliver(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"not found"}`))
	}))
	defer server.Close()

	deliverTestEnv(t, server.URL)

	var flags rootFlags
	cmd := newRootCmd(&flags)
	cmd.SetArgs([]string{
		"api", "delete", "/v1/customers/xyz",
		"--ignore-missing", "--json",
		"--deliver", "file:" + filepath.Join(t.TempDir(), "out.json"),
	})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("api delete --ignore-missing with --deliver failed: %v", err)
	}

	assertDeliverBufNonEmpty(t, &flags)

	var result noopResult
	if err := json.Unmarshal(flags.deliverBuf.Bytes(), &result); err != nil {
		t.Fatalf("deliverBuf is not valid JSON: %v\nraw: %s", err, flags.deliverBuf.String())
	}
	if result.Status != "noop" {
		t.Errorf("noop status = %q, want \"noop\"", result.Status)
	}
	if result.Reason != "already_deleted" {
		t.Errorf("noop reason = %q, want \"already_deleted\"", result.Reason)
	}
}

// TestSyncErrorEnvelopeOutputCapturedByDeliver verifies that sync_error events
// (emitted when a sync resource fetch fails with a non-access-denial error)
// are captured by --deliver. This covers additional emission sites in
// syncResource that were previously writing to raw os.Stdout.
func TestSyncErrorEnvelopeOutputCapturedByDeliver(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte(`{"error":"invalid","reason":"server rejected"}`))
	}))
	defer server.Close()

	deliverTestEnv(t, server.URL)
	dbPath := filepath.Join(t.TempDir(), "data.db")

	var flags rootFlags
	cmd := newRootCmd(&flags)
	cmd.SetArgs([]string{
		"sync", "--resources", "customers",
		"--db", dbPath, "--max-pages", "1",
		"--deliver", "file:" + filepath.Join(t.TempDir(), "out.json"),
	})
	// sync returns an error when all resources fail (success == 0).
	// The deliver buffer is still populated because the error events go
	// through the Cobra output writer.
	_ = cmd.Execute()

	assertDeliverBufNonEmpty(t, &flags)
	buf := flags.deliverBuf.Bytes()

	if !bytes.Contains(buf, []byte(`"event":"sync_error"`)) {
		t.Errorf("deliverBuf missing sync_error event\ndeliverBuf:\n%s", string(buf))
	}
	if !bytes.Contains(buf, []byte(`"event":"sync_summary"`)) {
		t.Errorf("deliverBuf missing sync_summary event\ndeliverBuf:\n%s", string(buf))
	}

	assertEveryLineValidJSON(t, buf)
}

// stubConcurrentSyncGetter returns static list payloads without touching
// shared Config state so the race test isolates syncResource + --deliver writer
// synchronization.
type stubConcurrentSyncGetter struct{}

func (stubConcurrentSyncGetter) Get(string, map[string]string) (json.RawMessage, error) {
	return json.RawMessage(`[{"id":"rec1"},{"id":"rec2"}]`), nil
}

func (stubConcurrentSyncGetter) RateLimit() float64 { return 0 }

// TestSyncConcurrentOutputCapturedByDeliver verifies that concurrent
// syncResource workers writing to the --deliver writer installed by
// PersistentPreRunE do not race on deliverBuf or corrupt NDJSON framing.
func TestSyncConcurrentOutputCapturedByDeliver(t *testing.T) {
	deliverTestEnv(t, "http://127.0.0.1:1")
	db, err := store.Open(filepath.Join(t.TempDir(), "data.db"), testStoreScope(t))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer db.Close()

	var flags rootFlags
	cmd := newRootCmd(&flags)
	flags.deliverSpec = "file:" + filepath.Join(t.TempDir(), "concurrent.ndjson")
	if err := cmd.PersistentPreRunE(cmd, nil); err != nil {
		t.Fatalf("PersistentPreRunE failed: %v", err)
	}

	out := cmd.OutOrStdout()
	resources := []string{"customers", "payments", "paykeys", "organizations"}
	var wg sync.WaitGroup
	errs := make(chan error, len(resources))
	for _, resName := range resources {
		wg.Add(1)
		go func(resource string) {
			defer wg.Done()
			res := syncResource(stubConcurrentSyncGetter{}, db, resource, "", false, 1, false, nil, out)
			if res.Err != nil {
				errs <- res.Err
			}
		}(resName)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent syncResource error: %v", err)
	}

	assertDeliverBufNonEmpty(t, &flags)
	buf := flags.deliverBuf.Bytes()
	assertEveryLineValidJSON(t, buf)

	for _, resName := range resources {
		wantStart := `"event":"sync_start","resource":"` + resName + `"`
		wantComplete := `"event":"sync_complete","resource":"` + resName + `"`
		if !bytes.Contains(buf, []byte(wantStart)) {
			t.Errorf("deliverBuf missing %s\ndeliverBuf:\n%s", wantStart, string(buf))
		}
		if !bytes.Contains(buf, []byte(wantComplete)) {
			t.Errorf("deliverBuf missing %s\ndeliverBuf:\n%s", wantComplete, string(buf))
		}
	}
}
