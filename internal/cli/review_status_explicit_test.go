// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestCustomerReviewUpdateCustomerRequiresExplicitStatus mirrors the
// customers.update hazard guard (#54) for the sibling review-decision endpoint
// customers.set-customer-verification-decision, whose contract also carries a
// Default: "verified" on a required body status. The --stdin path must reject a
// missing or enum-invalid status rather than transmit it (the contract default
// would silently approve a review decision if the server applied it).
func TestCustomerReviewUpdateCustomerRequiresExplicitStatus(t *testing.T) {
	cases := []struct {
		name       string
		args       []string
		stdin      string
		profile    map[string]string
		wantStatus string
		wantError  bool
		dryRun     bool
	}{
		{name: "omitted", wantError: true},
		{name: "omitted dry run", wantError: true, dryRun: true},
		{name: "verified", args: []string{"--status", "verified"}, wantStatus: "verified"},
		{name: "rejected", args: []string{"--status", "rejected"}, wantStatus: "rejected"},
		{name: "invalid", args: []string{"--status", "bogus"}, wantError: true},
		{name: "empty", args: []string{"--status="}, wantError: true},
		{name: "profile omits", profile: map[string]string{}, wantError: true},
		{name: "profile supplies", profile: map[string]string{"status": "rejected"}, wantStatus: "rejected"},
		{name: "flag overrides profile", profile: map[string]string{"status": "rejected"}, args: []string{"--status", "verified"}, wantStatus: "verified"},
		{name: "stdin empty", args: []string{"--stdin"}, stdin: `{}`, wantError: true},
		{name: "stdin empty dry run", args: []string{"--stdin"}, stdin: `{}`, wantError: true, dryRun: true},
		{name: "stdin omits", args: []string{"--stdin"}, stdin: `{"request-id":"x"}`, wantError: true},
		{name: "stdin null", args: []string{"--stdin"}, stdin: `{"status":null}`, wantError: true},
		{name: "stdin empty string", args: []string{"--stdin"}, stdin: `{"status":""}`, wantError: true},
		{name: "stdin invalid", args: []string{"--stdin"}, stdin: `{"status":"bogus"}`, wantError: true},
		{name: "stdin wrong type", args: []string{"--stdin"}, stdin: `{"status":true}`, wantError: true},
		{name: "stdin ignores profile", profile: map[string]string{"status": "rejected"}, args: []string{"--stdin"}, stdin: `{}`, wantError: true},
		{name: "stdin cannot use flag", args: []string{"--stdin", "--status", "verified"}, stdin: `{}`, wantError: true},
		{name: "stdin verified", args: []string{"--stdin"}, stdin: `{"status":"verified"}`, wantStatus: "verified"},
		{name: "stdin rejected", args: []string{"--stdin"}, stdin: `{"status":"rejected"}`, wantStatus: "rejected"},
		{name: "dry run explicit", args: []string{"--status", "verified"}, wantStatus: "verified", dryRun: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			received := make(chan map[string]any, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPatch || r.URL.Path != "/v1/customers/"+goldenUUID+"/review" {
					t.Errorf("request = %s %s, want PATCH /v1/customers/%s/review", r.Method, r.URL.Path, goldenUUID)
				}
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				received <- body
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"data":{"id":"reviewed"}}`))
			}))
			defer server.Close()
			isolateSurfaceConfig(t, server.URL)
			t.Setenv("HOME", t.TempDir())
			if tc.profile != nil {
				if err := saveProfileStore(&profileStore{Profiles: map[string]Profile{"review": {Name: "review", Values: tc.profile}}}); err != nil {
					t.Fatal(err)
				}
			}
			args := []string{"--agent", "--no-cache", "customers", "review", "update-customer", goldenUUID}
			args = append(args, tc.args...)
			if tc.profile != nil {
				args = append(args, "--profile", "review")
			}
			if tc.dryRun {
				args = append(args, "--dry-run")
			}
			_, _, err := runRootForAPITest(t, args, tc.stdin)
			if tc.wantError {
				if err == nil || !strings.Contains(err.Error(), "status") {
					t.Errorf("error = %v, want explicit status error", err)
				}
				if len(received) != 0 {
					t.Error("invalid status reached the API")
				}
				return
			}
			if err != nil {
				t.Fatalf("review update-customer: %v", err)
			}
			if tc.dryRun {
				if len(received) != 0 {
					t.Fatal("dry run reached the API")
				}
				return
			}
			select {
			case body := <-received:
				if body["status"] != tc.wantStatus {
					t.Errorf("status = %v, want %s", body["status"], tc.wantStatus)
				}
			default:
				t.Fatal("review update-customer did not reach the API")
			}
		})
	}
}

// TestPaykeyReviewUpdateRequiresExplicitStatus mirrors the same hazard guard
// for paykeys.set-paykey-verification-decision. The paykey overlay already
// declared the flag-path enum; without requireExplicit the --stdin body
// bypassed both the presence and the enum check.
func TestPaykeyReviewUpdateRequiresExplicitStatus(t *testing.T) {
	cases := []struct {
		name       string
		args       []string
		stdin      string
		wantStatus string
		wantError  bool
		dryRun     bool
	}{
		{name: "omitted", wantError: true},
		{name: "omitted dry run", wantError: true, dryRun: true},
		{name: "active", args: []string{"--status", "active"}, wantStatus: "active"},
		{name: "rejected", args: []string{"--status", "rejected"}, wantStatus: "rejected"},
		{name: "invalid", args: []string{"--status", "bogus"}, wantError: true},
		{name: "empty", args: []string{"--status="}, wantError: true},
		{name: "stdin empty", args: []string{"--stdin"}, stdin: `{}`, wantError: true},
		{name: "stdin empty dry run", args: []string{"--stdin"}, stdin: `{}`, wantError: true, dryRun: true},
		{name: "stdin omits", args: []string{"--stdin"}, stdin: `{"request-id":"x"}`, wantError: true},
		{name: "stdin null", args: []string{"--stdin"}, stdin: `{"status":null}`, wantError: true},
		{name: "stdin empty string", args: []string{"--stdin"}, stdin: `{"status":""}`, wantError: true},
		{name: "stdin invalid", args: []string{"--stdin"}, stdin: `{"status":"bogus"}`, wantError: true},
		{name: "stdin wrong type", args: []string{"--stdin"}, stdin: `{"status":true}`, wantError: true},
		{name: "stdin cannot use flag", args: []string{"--stdin", "--status", "active"}, stdin: `{}`, wantError: true},
		{name: "stdin active", args: []string{"--stdin"}, stdin: `{"status":"active"}`, wantStatus: "active"},
		{name: "stdin rejected", args: []string{"--stdin"}, stdin: `{"status":"rejected"}`, wantStatus: "rejected"},
		{name: "dry run explicit", args: []string{"--status", "active"}, wantStatus: "active", dryRun: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			received := make(chan map[string]any, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPatch || r.URL.Path != "/v1/paykeys/"+goldenUUID+"/review" {
					t.Errorf("request = %s %s, want PATCH /v1/paykeys/%s/review", r.Method, r.URL.Path, goldenUUID)
				}
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				received <- body
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"data":{"id":"reviewed"}}`))
			}))
			defer server.Close()
			isolateSurfaceConfig(t, server.URL)
			t.Setenv("HOME", t.TempDir())
			args := []string{"--agent", "--no-cache", "paykeys", "review", "update", goldenUUID}
			args = append(args, tc.args...)
			if tc.dryRun {
				args = append(args, "--dry-run")
			}
			_, _, err := runRootForAPITest(t, args, tc.stdin)
			if tc.wantError {
				if err == nil || !strings.Contains(err.Error(), "status") {
					t.Errorf("error = %v, want explicit status error", err)
				}
				if len(received) != 0 {
					t.Error("invalid status reached the API")
				}
				return
			}
			if err != nil {
				t.Fatalf("review update: %v", err)
			}
			if tc.dryRun {
				if len(received) != 0 {
					t.Fatal("dry run reached the API")
				}
				return
			}
			select {
			case body := <-received:
				if body["status"] != tc.wantStatus {
					t.Errorf("status = %v, want %s", body["status"], tc.wantStatus)
				}
			default:
				t.Fatal("review update did not reach the API")
			}
		})
	}
}
