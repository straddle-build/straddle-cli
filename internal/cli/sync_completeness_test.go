// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

package cli

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/straddle-build/straddle-cli/internal/store"
)

func readCheckpoint(t *testing.T, path, environment, resource string) store.SyncState {
	t.Helper()
	db, err := store.Open(path, store.Scope{Environment: environment})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	state, err := db.GetSyncStateRecord(resource)
	if err != nil {
		t.Fatal(err)
	}
	return state
}

func TestSyncCompleteness(t *testing.T) {
	const more = `{"data":[{"id":"a"}],"next_cursor":"2"}`
	for _, tc := range []struct {
		name, body, status, reason, cursor string
		args                               []string
	}{
		{"max pages", more, "capped", "max_pages_cap_hit", "2", []string{"--max-pages", "1"}},
		{"latest truncated", more, "capped", "latest_only_cap_hit", "", []string{"--latest-only"}},
		{"latest fits", `[{"id":"a"}]`, "complete", "", "", []string{"--latest-only"}},
		{"stuck", more, "incomplete", "stuck_pagination", "2", nil},
		{"missing cursor", `{"data":[{"id":"a"}],"has_more":true}`, "incomplete", "missing_next_cursor", "", nil},
		{"lost id", `[{"id":"a"},{"amount":2}]`, "incomplete", "id_extraction_failed", "", nil},
		{"bad object", `{"amount":2}`, "error", "upsert_error", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, tc.body) }))
			defer srv.Close()
			path := filepath.Join(t.TempDir(), "data.db")
			res := runSyncCommand(t, path, srv.URL, append([]string{"--resources", "payments"}, tc.args...)...)
			got := readCheckpoint(t, path, srv.URL, "payments")
			if (res.err != nil) != (tc.status == "error") || string(got.Status) != tc.status || got.Reason != tc.reason || got.LastCursor != tc.cursor {
				t.Fatalf("checkpoint = %+v, sync = %s %v", got, res.stdout, res.err)
			}
		})
	}
}

func TestSyncFailureAndRecovery(t *testing.T) {
	var status atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		code := int(status.Load())
		w.WriteHeader(code)
		if code == 200 {
			_, _ = io.WriteString(w, `[{"id":"a"}]`)
		} else {
			_, _ = io.WriteString(w, `{"error":"Bearer `+`synthetic-test-value"}`)
		}
	}))
	defer srv.Close()
	path := filepath.Join(t.TempDir(), "data.db")
	run := func(code int) store.SyncState {
		t.Helper()
		status.Store(int32(code))
		res := runSyncCommand(t, path, srv.URL, "--resources", "payments", "--full")
		if (res.err == nil) != (code == 200) {
			t.Fatalf("HTTP %d: %v %s", code, res.err, res.stdout)
		}
		got := readCheckpoint(t, path, srv.URL, "payments")
		if strings.Contains(got.ErrorDetail, "synthetic-test-value") {
			t.Fatal("persisted credential")
		}
		return got
	}
	if got := run(422); got.Status != "error" || got.LastSyncedAt.Valid || got.Reason != "fetch_error" {
		t.Fatalf("first failure: %+v", got)
	}
	before := run(200)
	for _, tc := range []struct {
		code   int
		status store.SyncStatus
	}{{403, "denied"}, {422, "error"}} {
		if got := run(tc.code); got.Status != tc.status || got.LastSyncedAt != before.LastSyncedAt || got.TotalCount != 1 {
			t.Fatalf("lost progress: %+v", got)
		}
	}
	if got := run(200); got.Status != "complete" || got.Reason != "" || got.ErrorDetail != "" || !got.LastSyncedAt.Valid {
		t.Fatalf("recovery: %+v", got)
	}
}

func TestSyncDryRunNoDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.db")
	res := runSyncCommand(t, path, "", "--resources", "payments,capability_requests", "--dry-run", "--full")
	if _, err := os.Stat(path); res.err != nil || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("sync: %v; database: %v", res.err, err)
	}
}
