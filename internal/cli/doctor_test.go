// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// doctorSetup creates an isolated config + environment for a doctor run.
// homeDir isolates the cache DB (defaultDBPath derives from $HOME) and the
// config fallback path. The caller-provided configToml is written to the
// STRADDLE_CONFIG path; an empty string writes an (empty) config file so
// config.Load succeeds without a base_url. STRADDLE_API_KEY / base URL
// overrides are the caller's responsibility (passed via t.Setenv after this
// helper runs, or via the returned config path).
func doctorSetup(t *testing.T, configToml string) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("STRADDLE_PLATFORM_CONFIG", filepath.Join(home, "platform.toml"))
	t.Setenv("STRADDLE_BASE_URL", "")
	t.Setenv("STRADDLE_ENVIRONMENT", "")
	t.Setenv("STRADDLE_VERIFY", "")
	t.Setenv("STRADDLE_VERIFY_LIVE_HTTP", "")
	configPath := filepath.Join(home, "config.toml")
	t.Setenv("STRADDLE_CONFIG", configPath)
	if err := os.WriteFile(configPath, []byte(configToml), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return configPath
}

// runDoctor builds a fresh root command tree, disables color so human-mode
// FAIL indicators render as the literal string "FAIL", and executes the
// given args. Returns (stdout, stderr, err) — err is the RunE return value
// (e.g. the --fail-on=error trigger), unmodified by the root error wrapper.
func runDoctor(t *testing.T, args []string) (string, string, error) {
	t.Helper()
	origNoColor := noColor
	origHumanFriendly := humanFriendly
	noColor = true
	humanFriendly = false
	t.Cleanup(func() {
		noColor = origNoColor
		humanFriendly = origHumanFriendly
	})

	cmd := RootCmd()
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return stdout.String(), stderr.String(), err
}

// TestDoctorValueIsError pins the shared failure-classification keyword set.
// This is the single source of truth used by both the human renderer's red
// FAIL indicator and the --fail-on exit gate; keeping them in sync is the
// fix for the "not configured" divergence bug.
func TestDoctorValueIsError(t *testing.T) {
	tests := []struct {
		name string
		s    string
		want bool
	}{
		{name: "auth not configured", s: "not configured", want: true},
		{name: "api not configured with guidance", s: "not configured (set base_url in config file)", want: true},
		{name: "error prefix", s: "error: bad toml", want: true},
		{name: "embedded error", s: "client init error: boom", want: true},
		{name: "unreachable", s: "unreachable: dial tcp: connection refused", want: true},
		{name: "invalid", s: "invalid config: missing field", want: true},
		{name: "missing keyword", s: "ERROR missing required: STRADDLE_API_KEY", want: true},
		{name: "reachable does not contain unreachable", s: "reachable", want: false},
		{name: "reachable with status", s: "reachable (HTTP 200 at /)", want: false},
		{name: "configured", s: "configured", want: false},
		{name: "env vars ok", s: "OK 1/1 available", want: false},
		{name: "credentials not verified is not an error", s: "present, not verified. Run straddle accounts list to confirm the token works end-to-end.", want: false},
		{name: "verify normal operation", s: "normal operation", want: false},
		{name: "blocked interstitial is not error-classified", s: "blocked by Cloudflare interstitial — the configured transport reached the wall.", want: false},
		{name: "wrong environment credentials", s: "wrong environment: the key authenticates against https://production.straddle.com, not https://sandbox.straddle.com", want: true},
		{name: "verified credentials", s: "verified: authenticated GET /v1/accounts", want: false},
		{name: "empty string", s: "", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := doctorValueIsError(tt.s); got != tt.want {
				t.Fatalf("doctorValueIsError(%q) = %v, want %v", tt.s, got, tt.want)
			}
		})
	}
}

// TestDoctorExitForFailOn exercises the --fail-on exit gate directly. The
// "not configured" cases are the regression: before the fix the gate did not
// include "not configured" in its keyword set, so a report whose only
// failure-classified value was "not configured" left worstError=false and
// returned nil — violating the --fail-on=error contract while the renderer
// painted the same state red.
func TestDoctorExitForFailOn(t *testing.T) {
	tests := []struct {
		name    string
		failOn  string
		report  map[string]any
		wantErr bool
	}{
		{
			name:    "empty failOn never fails even with not configured",
			failOn:  "",
			report:  map[string]any{"api": "not configured (set base_url in config file)"},
			wantErr: false,
		},
		{
			name:    "error trips on api not configured — regression",
			failOn:  "error",
			report:  map[string]any{"api": "not configured (set base_url in config file)"},
			wantErr: true,
		},
		{
			name:    "error trips on unreachable — existing keyword guard",
			failOn:  "error",
			report:  map[string]any{"api": "unreachable: dial tcp: connection refused"},
			wantErr: true,
		},
		{
			name:    "error trips on client init error — existing keyword guard",
			failOn:  "error",
			report:  map[string]any{"api": "client init error: missing transport"},
			wantErr: true,
		},
		{
			name:    "error trips on env vars missing — existing keyword guard",
			failOn:  "error",
			report:  map[string]any{"env_vars": "ERROR missing required: STRADDLE_API_KEY"},
			wantErr: true,
		},
		{
			name:    "reachable does not trip error",
			failOn:  "error",
			report:  map[string]any{"api": "reachable"},
			wantErr: false,
		},
		{
			name:    "healthy report does not trip error",
			failOn:  "error",
			report:  map[string]any{"auth": "configured", "api": "reachable (HTTP 200 at /)", "env_vars": "OK 1/1 available"},
			wantErr: false,
		},
		{
			name:    "credentials not verified does not trip error",
			failOn:  "error",
			report:  map[string]any{"credentials": "present, not verified. Run straddle accounts list to confirm the token works end-to-end."},
			wantErr: false,
		},
		{
			name:    "stale error-level does not trip from a stale cache alone",
			failOn:  "error",
			report:  map[string]any{"cache": map[string]any{"status": "stale"}},
			wantErr: false,
		},
		{
			name:    "error trips on cache status error map",
			failOn:  "error",
			report:  map[string]any{"cache": map[string]any{"status": "error", "error": "boom"}},
			wantErr: true,
		},
		{
			name:    "stale trips on stale cache",
			failOn:  "stale",
			report:  map[string]any{"cache": map[string]any{"status": "stale"}},
			wantErr: true,
		},
		{
			name:    "stale does not trip on unknown cache",
			failOn:  "stale",
			report:  map[string]any{"cache": map[string]any{"status": "unknown"}},
			wantErr: false,
		},
		{
			name:    "stale also trips on error-level values",
			failOn:  "stale",
			report:  map[string]any{"api": "unreachable: dial tcp"},
			wantErr: true,
		},
		{
			name:    "warn trips on a check rendered WARN",
			failOn:  "warn",
			report:  map[string]any{"credentials": "skipped (--dry-run sends no requests)"},
			wantErr: true,
		},
		{
			name:    "error ignores a check rendered WARN",
			failOn:  "error",
			report:  map[string]any{"credentials": "skipped (--dry-run sends no requests)"},
			wantErr: false,
		},
		{
			name:    "warn trips on stale cache",
			failOn:  "warn",
			report:  map[string]any{"cache": map[string]any{"status": "stale"}},
			wantErr: true,
		},
		{
			name:    "warn trips on error-level values",
			failOn:  "warn",
			report:  map[string]any{"credentials": "invalid: GET /v1/accounts returned HTTP 401"},
			wantErr: true,
		},
		{
			name:    "warn ignores INFO checks and verified credentials",
			failOn:  "warn",
			report:  map[string]any{"verify_mode": "INFO ACTIVE — live HTTP opt-in (mutating verbs dial out)", "credentials": "verified: authenticated GET /v1/accounts", "cache": map[string]any{"status": "unknown"}},
			wantErr: false,
		},
		{
			name:    "warn ignores values that are not checks",
			failOn:  "warn",
			report:  map[string]any{"config_path": "/home/u/not synced/config.toml"},
			wantErr: false,
		},
		{
			name:    "error trips on wrong-environment credentials",
			failOn:  "error",
			report:  map[string]any{"credentials": "wrong environment: the key authenticates against https://production.straddle.com"},
			wantErr: true,
		},
		{
			name:    "error trips on an environment conflict",
			failOn:  "error",
			report:  map[string]any{"environment_conflict": doctorEnvironmentConflict{}},
			wantErr: true,
		},
		{
			name:    "stale trips on an environment conflict",
			failOn:  "stale",
			report:  map[string]any{"environment_conflict": doctorEnvironmentConflict{}},
			wantErr: true,
		},
		{
			name:    "warn trips on an environment conflict",
			failOn:  "warn",
			report:  map[string]any{"environment_conflict": doctorEnvironmentConflict{}},
			wantErr: true,
		},
		{
			name:    "unknown failOn value errors",
			failOn:  "bogus",
			report:  map[string]any{"api": "reachable"},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := doctorExitForFailOn(tt.failOn, tt.report)
			if tt.wantErr && err == nil {
				t.Fatalf("doctorExitForFailOn(%q, %v) = nil, want non-nil", tt.failOn, tt.report)
			}
			if !tt.wantErr && err != nil {
				t.Fatalf("doctorExitForFailOn(%q, %v) = %v, want nil", tt.failOn, tt.report, err)
			}
		})
	}
}

// TestDoctorFailOnErrorExitsNonZeroOnNotConfiguredAPI is the end-to-end
// regression for the bug: with credentials present and an explicit empty
// base_url in the config, the doctor prints "FAIL API: not configured ..."
// and --fail-on=error MUST exit non-zero. Before the shared classifier, the
// gate missed "not configured" and returned exit 0.
func TestDoctorFailOnErrorExitsNonZeroOnNotConfiguredAPI(t *testing.T) {
	doctorSetup(t, "base_url = \"\"\n")
	t.Setenv("STRADDLE_API_KEY", "fake-key")

	stdout, _, err := runDoctor(t, []string{"doctor", "--fail-on=error"})
	if err == nil {
		t.Fatal("doctor --fail-on=error exited nil for a not-configured API; expected non-zero")
	}
	if !strings.Contains(err.Error(), "--fail-on=error triggered") {
		t.Fatalf("error = %v, want --fail-on=error triggered", err)
	}

	// The renderer must paint the same state as FAIL: the human output's
	// API line must carry the FAIL indicator and the not-configured value.
	apiLine := ""
	for _, line := range strings.Split(stdout, "\n") {
		if strings.Contains(line, "not configured (set base_url in config file)") {
			apiLine = line
			break
		}
	}
	if apiLine == "" {
		t.Fatalf("stdout missing API not-configured line; output:\n%s", stdout)
	}
	if !strings.Contains(apiLine, "FAIL") {
		t.Fatalf("API not-configured line is not FAIL-classified (renderer/gate divergence); line: %q", apiLine)
	}
	if !strings.Contains(apiLine, "API:") {
		t.Fatalf("expected line labeled API:; got %q", apiLine)
	}
}

// TestDoctorFailOnErrorExitsZeroWhenReachable is the happy-path regression:
// a reachable API (httptest 200) with credentials present must NOT trip
// --fail-on=error and must NOT render a FAIL indicator.
func TestDoctorFailOnErrorExitsZeroWhenReachable(t *testing.T) {
	doctorSetup(t, "")
	t.Setenv("STRADDLE_API_KEY", "test_key")

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Fatalf("method = %s, want GET", r.Method)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("{}"))
	}))
	defer server.Close()
	t.Setenv("STRADDLE_BASE_URL", server.URL)

	stdout, _, err := runDoctor(t, []string{"doctor", "--fail-on=error"})
	if err != nil {
		t.Fatalf("doctor --fail-on=error on a reachable API returned error: %v", err)
	}
	if strings.Contains(stdout, "FAIL") {
		t.Fatalf("reachable doctor output unexpectedly contains FAIL; output:\n%s", stdout)
	}
	for _, line := range strings.Split(stdout, "\n") {
		if strings.Contains(line, "API:") && !strings.Contains(line, "reachable") {
			t.Fatalf("API line not reported reachable; line: %q", line)
		}
	}
}

// TestAuthSourceNamesSentCredential checks that auth status and doctor name
// the config file, not STRADDLE_API_KEY, when a file auth_header shadows the
// exported key: the label must match the credential on the wire.
func TestAuthSourceNamesSentCredential(t *testing.T) {
	doctorSetup(t, "base_url = \"\"\nauth_header = \"Bearer fixture-file-header\"\n")
	t.Setenv("STRADDLE_API_KEY", "fixture-env")

	for _, tc := range []struct {
		args []string
		key  string
	}{
		{args: []string{"auth", "status", "--json"}, key: "source"},
		{args: []string{"doctor", "--json"}, key: "auth_source"},
	} {
		stdout, stderr, err := runDoctor(t, tc.args)
		if err != nil {
			t.Fatalf("%v: %v\nstderr: %s", tc.args, err, stderr)
		}
		var out map[string]any
		if err := json.Unmarshal([]byte(stdout), &out); err != nil {
			t.Fatalf("%v: decode %v in:\n%s", tc.args, err, stdout)
		}
		if out[tc.key] != "config" {
			t.Errorf("%v %s = %v, want config", tc.args, tc.key, out[tc.key])
		}
	}
}

// runtimeContextOf runs a command and decodes the runtime_context it reports.
func runtimeContextOf(t *testing.T, args ...string) runtimeContext {
	t.Helper()
	stdout, stderr, err := runDoctor(t, args)
	if err != nil {
		t.Fatalf("%v: %v\nstderr: %s", args, err, stderr)
	}
	var out struct {
		RuntimeContext *runtimeContext `json:"runtime_context"`
	}
	if err := json.Unmarshal([]byte(stdout), &out); err != nil || out.RuntimeContext == nil {
		t.Fatalf("%v: no runtime_context (%v) in:\n%s", args, err, stdout)
	}
	return *out.RuntimeContext
}

// TestRuntimeContextReportsSelection checks that doctor and agent-context
// report the same environment, integration type and acting account a
// command would scope its local data to.
func TestRuntimeContextReportsSelection(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("{}"))
	}))
	defer server.Close()
	origin := server.URL
	str := func(s string) *string { return &s }

	tests := []struct {
		name      string
		config    string
		platform  string
		profile   string
		env       map[string]string
		args      []string
		offline   bool // agent-context only; doctor would dial the real host
		want      runtimeContext
		wantError string
	}{
		{
			name: "unset context is null, not guessed",
			env:  map[string]string{"STRADDLE_BASE_URL": origin},
			want: runtimeContext{Environment: str(origin)},
		},
		{
			name:    "STRADDLE_ENVIRONMENT selects the default host",
			env:     map[string]string{"STRADDLE_ENVIRONMENT": "production"},
			offline: true,
			want:    runtimeContext{Environment: str("https://production.straddle.com")},
		},
		{
			name:     "saas acts as use-account",
			platform: "integration_type = 'saas'\ncurrent_account = 'acct_sticky'\n",
			env:      map[string]string{"STRADDLE_BASE_URL": origin},
			want:     runtimeContext{Environment: str(origin), IntegrationType: str("saas"), ActingAccount: str("acct_sticky")},
		},
		{
			name:     "explicit --account overrides use-account",
			platform: "integration_type = 'saas'\ncurrent_account = 'acct_sticky'\n",
			env:      map[string]string{"STRADDLE_BASE_URL": origin},
			args:     []string{"--account", "acct_flag"},
			want:     runtimeContext{Environment: str(origin), IntegrationType: str("saas"), ActingAccount: str("acct_flag")},
		},
		{
			name:     "saved profile account overrides use-account",
			platform: "integration_type = 'saas'\ncurrent_account = 'acct_sticky'\n",
			profile:  "acct_profile",
			env:      map[string]string{"STRADDLE_BASE_URL": origin},
			args:     []string{"--profile", "p"},
			want:     runtimeContext{Environment: str(origin), IntegrationType: str("saas"), ActingAccount: str("acct_profile")},
		},
		{
			name:     "marketplace keeps its acting account",
			platform: "integration_type = 'marketplace'\ncurrent_account = 'acct_sticky'\n",
			env:      map[string]string{"STRADDLE_BASE_URL": origin},
			want:     runtimeContext{Environment: str(origin), IntegrationType: str("marketplace"), ActingAccount: str("acct_sticky")},
		},
		{
			name:     "direct account never acts as another account",
			platform: "integration_type = 'account'\ncurrent_account = 'acct_sticky'\n",
			env:      map[string]string{"STRADDLE_BASE_URL": origin},
			want:     runtimeContext{Environment: str(origin), IntegrationType: str("account")},
		},
		{
			name:      "direct account rejects --account",
			platform:  "integration_type = 'account'\n",
			env:       map[string]string{"STRADDLE_BASE_URL": origin},
			args:      []string{"--account", "acct_flag"},
			want:      runtimeContext{IntegrationType: str("account")},
			wantError: "remove --account",
		},
		{
			name:      "invalid integration type is reported, not dropped",
			platform:  "integration_type = 'reseller'\ncurrent_account = 'acct_sticky'\n",
			env:       map[string]string{"STRADDLE_BASE_URL": origin},
			want:      runtimeContext{Environment: str(origin), IntegrationType: str("reseller"), ActingAccount: str("acct_sticky")},
			wantError: `invalid integration type "reseller"`,
		},
		{
			name:   "STRADDLE_BASE_URL overrides saved base_url",
			config: "base_url = 'http://localhost:1'\n",
			env:    map[string]string{"STRADDLE_BASE_URL": origin},
			want:   runtimeContext{Environment: str(origin)},
		},
		{
			name:   "saved base_url is the target, not STRADDLE_ENVIRONMENT",
			config: "base_url = '" + origin + "'\n",
			env:    map[string]string{"STRADDLE_ENVIRONMENT": "production"},
			want:   runtimeContext{Environment: str(origin)},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			home := filepath.Dir(doctorSetup(t, tc.config))
			t.Setenv("STRADDLE_API_KEY", "test_key")
			t.Setenv("STRADDLE_ENVIRONMENT", "")
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			if tc.platform != "" {
				if err := os.WriteFile(filepath.Join(home, "platform.toml"), []byte(tc.platform), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.profile != "" {
				s := &profileStore{Profiles: map[string]Profile{"p": {Name: "p", Values: map[string]string{"account": tc.profile}}}}
				if err := saveProfileStore(s); err != nil {
					t.Fatal(err)
				}
			}
			surfaces := map[string]runtimeContext{"agent-context": runtimeContextOf(t, append([]string{"agent-context"}, tc.args...)...)}
			if !tc.offline {
				surfaces["doctor"] = runtimeContextOf(t, append([]string{"doctor", "--agent"}, tc.args...)...)
			}
			for surface, got := range surfaces {
				if !strings.Contains(got.Error, tc.wantError) || (tc.wantError == "") != (got.Error == "") {
					t.Errorf("%s error = %q, want containing %q", surface, got.Error, tc.wantError)
				}
				got.Error = ""
				gotJSON, _ := json.Marshal(got)
				wantJSON, _ := json.Marshal(tc.want)
				if string(gotJSON) != string(wantJSON) {
					t.Errorf("%s runtime_context = %s, want %s", surface, gotJSON, wantJSON)
				}
			}
		})
	}
}

// TestAgentContextDoesNotOpenStore keeps agent-context offline: reporting
// the runtime context must not create the local store.
func TestAgentContextDoesNotOpenStore(t *testing.T) {
	home := filepath.Dir(doctorSetup(t, ""))
	runtimeContextOf(t, "agent-context")
	if _, err := os.Stat(filepath.Join(home, ".local")); !os.IsNotExist(err) {
		t.Fatalf("agent-context created local store directory (stat err %v)", err)
	}
}

// TestDoctorFailOnErrorTripsOnInvalidRuntimeContext keeps the exit gate
// honest when the integration type cannot be applied.
func TestDoctorFailOnErrorTripsOnInvalidRuntimeContext(t *testing.T) {
	home := filepath.Dir(doctorSetup(t, ""))
	if err := os.WriteFile(filepath.Join(home, "platform.toml"), []byte("integration_type = 'reseller'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer server.Close()
	t.Setenv("STRADDLE_BASE_URL", server.URL)
	t.Setenv("STRADDLE_API_KEY", "test_key")
	stdout, _, err := runDoctor(t, []string{"doctor", "--fail-on=error"})
	if err == nil || !strings.Contains(err.Error(), "--fail-on=error triggered") {
		t.Fatalf("err = %v, want --fail-on=error triggered", err)
	}
	if !strings.Contains(stdout, "FAIL Runtime Context: error") {
		t.Fatalf("human output missing FAIL runtime context:\n%s", stdout)
	}
}

// TestDoctorReachabilityProbeBypassesCache is the core regression for the
// cached-probe bug: two consecutive doctor runs against a live counting
// server must each dial out. Before the fix, doctor's c.Get("/", nil) was
// served from the on-disk read-through response cache (5-minute TTL), so the
// second run reported "reachable" with zero additional server hits. With
// c.NoCache = true on the probe, both runs reach the server.
func TestDoctorReachabilityProbeBypassesCache(t *testing.T) {
	doctorSetup(t, "")
	t.Setenv("STRADDLE_API_KEY", "test_key")

	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("{}"))
	}))
	defer server.Close()
	t.Setenv("STRADDLE_BASE_URL", server.URL)

	// Run 1: doctor dials out and reports reachable.
	stdout1, _, err := runDoctor(t, []string{"doctor", "--json"})
	if err != nil {
		t.Fatalf("doctor run 1 error: %v", err)
	}
	var out1 map[string]any
	if err := json.Unmarshal([]byte(stdout1), &out1); err != nil {
		t.Fatalf("decode run 1: %v\n%s", err, stdout1)
	}
	if out1["api"] != "reachable" {
		t.Fatalf("run 1 api = %v, want reachable", out1["api"])
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("after run 1: server requests = %d, want 1", got)
	}

	// Run 2: doctor must dial out again, not replay the on-disk cache.
	stdout2, _, err := runDoctor(t, []string{"doctor", "--json"})
	if err != nil {
		t.Fatalf("doctor run 2 error: %v", err)
	}
	var out2 map[string]any
	if err := json.Unmarshal([]byte(stdout2), &out2); err != nil {
		t.Fatalf("decode run 2: %v\n%s", err, stdout2)
	}
	if out2["api"] != "reachable" {
		t.Fatalf("run 2 api = %v, want reachable", out2["api"])
	}
	if got := requests.Load(); got != 2 {
		t.Fatalf("after run 2: server requests = %d, want 2 (probe must bypass cache)", got)
	}
}

// TestDoctorReportsUnreachableWhenEndpointDownWithWarmCache is the
// false-positive regression: the on-disk response cache for "/" is warmed
// by the default client. The endpoint is then stopped, and doctor must
// report "unreachable" rather than reporting "reachable" from the
// cached body. Before the fix, doctor's probe was served from the cache and
// reported "reachable" while the endpoint refused connections.
func TestDoctorReportsUnreachableWhenEndpointDownWithWarmCache(t *testing.T) {
	doctorSetup(t, "")
	t.Setenv("STRADDLE_API_KEY", "test_key")

	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("{}"))
	}))
	defer server.Close()
	t.Setenv("STRADDLE_BASE_URL", server.URL)

	// Warm the on-disk response cache for "/" directly via the default
	// client because raw `api get` no longer writes to the HTTP disk cache.
	warmClient, err := (&rootFlags{timeout: 30 * time.Second}).newClient()
	if err != nil {
		t.Fatalf("newClient to warm cache: %v", err)
	}
	if _, err := warmClient.Get("/", nil); err != nil {
		t.Fatalf("warmClient.Get(/): %v", err)
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("cache warm: server requests = %d, want 1", got)
	}
	if files := httpCacheFiles(t); len(files) == 0 {
		t.Fatal("cache warm did not write HTTP cache file for /")
	}

	// Kill the server: the endpoint is now completely unreachable.
	server.Close()

	// doctor must dial out and report unreachable, not replay the cached body.
	stdout, _, err := runDoctor(t, []string{"doctor", "--json"})
	if err != nil {
		t.Fatalf("doctor error: %v", err)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(stdout), &out); err != nil {
		t.Fatalf("decode: %v\n%s", err, stdout)
	}
	api, _ := out["api"].(string)
	if !strings.Contains(api, "unreachable") {
		t.Fatalf("api = %q, want unreachable (probe must not replay cached body)", api)
	}
	// credentials must reflect the unreachable verdict, not a cached "present".
	if creds, _ := out["credentials"].(string); !strings.Contains(creds, "skipped") {
		t.Fatalf("credentials = %q, want skipped (API unreachable)", creds)
	}
}

// TestDoctorFailOnErrorTripsWhenEndpointDownWithWarmCache verifies the
// --fail-on=error exit gate is not defeated by a warm cache: when the
// endpoint is down but the "/" cache entry exists, doctor must exit
// non-zero, not exit 0 on a cached "reachable" verdict.
func TestDoctorFailOnErrorTripsWhenEndpointDownWithWarmCache(t *testing.T) {
	doctorSetup(t, "")
	t.Setenv("STRADDLE_API_KEY", "test_key")

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("{}"))
	}))
	defer server.Close()
	t.Setenv("STRADDLE_BASE_URL", server.URL)

	// Warm the cache for "/" directly via the default client.
	warmClient, err := (&rootFlags{timeout: 30 * time.Second}).newClient()
	if err != nil {
		t.Fatalf("newClient to warm cache: %v", err)
	}
	if _, err := warmClient.Get("/", nil); err != nil {
		t.Fatalf("warmClient.Get(/): %v", err)
	}
	if files := httpCacheFiles(t); len(files) == 0 {
		t.Fatal("cache warm did not write HTTP cache file for /")
	}

	// Kill the server.
	server.Close()

	// doctor --fail-on=error must exit non-zero: the endpoint is unreachable.
	_, _, err = runDoctor(t, []string{"doctor", "--fail-on=error"})
	if err == nil {
		t.Fatal("doctor --fail-on=error exited nil with a warm cache and a dead endpoint; expected non-zero")
	}
	if !strings.Contains(err.Error(), "--fail-on=error triggered") {
		t.Fatalf("error = %v, want --fail-on=error triggered", err)
	}
}

// fakeStraddleAPI answers doctor's reads the way the Straddle API does:
// GET / is open, every other path needs the accepted key, GET /v1/accounts
// answers accountsStatus (200 for an Embed platform key, 403 for a direct
// account key), and account settings carry the payment types unless
// settingsStatus overrides them. It records each request with any
// Straddle-Account-Id header it carried.
type fakeStraddleAPI struct {
	acceptedKey      string
	accountsStatus   int
	customersStatus  int
	interstitialPath string
	settingsStatus   int

	mu       sync.Mutex
	requests []string
}

func (f *fakeStraddleAPI) start(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		request := r.Method + " " + r.URL.Path
		if account := r.Header.Get("Straddle-Account-Id"); account != "" {
			request += " Straddle-Account-Id=" + account
		}
		f.mu.Lock()
		f.requests = append(f.requests, request)
		f.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		writeError := func(status int, title string) {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"response_type":"error","error":{"status":` + strconv.Itoa(status) + `,"type":"error","title":"` + title + `","detail":"Request refused."}}`))
		}
		switch {
		case r.URL.Path == "/":
			_, _ = w.Write([]byte(`{}`))
		case r.Header.Get("Authorization") != "Bearer "+f.acceptedKey:
			writeError(http.StatusUnauthorized, "Unauthorized")
		case r.URL.Path == f.interstitialPath:
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte("<title>Just a moment...</title>"))
		case r.URL.Path == "/v1/accounts" && f.accountsStatus != http.StatusOK:
			writeError(f.accountsStatus, http.StatusText(f.accountsStatus))
		case r.URL.Path == "/v1/accounts":
			_, _ = w.Write([]byte(`{"response_type":"array","data":[{"id":"acct_first"},{"id":"acct_second"}]}`))
		case r.URL.Path == "/v1/customers" && f.customersStatus != 0:
			writeError(f.customersStatus, http.StatusText(f.customersStatus))
		case r.URL.Path == "/v1/customers":
			_, _ = w.Write([]byte(`{"response_type":"array","data":[]}`))
		case strings.HasPrefix(r.URL.Path, "/v1/account_settings/") && f.settingsStatus == 0:
			_, _ = w.Write([]byte(`{"response_type":"object","data":{"payment_types":{"charges":"active","payouts":"inactive"}}}`))
		case strings.HasPrefix(r.URL.Path, "/v1/account_settings/"):
			writeError(f.settingsStatus, http.StatusText(f.settingsStatus))
		default:
			writeError(http.StatusNotFound, "Not Found")
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func (f *fakeStraddleAPI) takeRequests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	requests := f.requests
	f.requests = nil
	return requests
}

// decodeDoctorReport decodes doctor's JSON report.
func decodeDoctorReport(t *testing.T, stdout string) map[string]any {
	t.Helper()
	var report map[string]any
	if err := json.Unmarshal([]byte(stdout), &report); err != nil {
		t.Fatalf("decode doctor report: %v\n%s", err, stdout)
	}
	return report
}

func TestDoctorReportsLocalEnvironmentMismatch(t *testing.T) {
	doctorSetup(t, "")
	api := &fakeStraddleAPI{}
	origin := api.start(t).URL
	t.Setenv("STRADDLE_BASE_URL", origin)
	key := makeCLITestJWT(t, "sandbox")
	t.Setenv("STRADDLE_API_KEY", key)
	stdout, stderr, err := runDoctor(t, []string{"doctor", "--verify-auth", "--agent", "--env", "production"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stdout, key) || strings.Contains(stderr, key) {
		t.Fatal("doctor printed a credential")
	}
	report := decodeDoctorReport(t, stdout)
	v, _ := report["auth_verification"].(map[string]any)
	if v["status"] != "wrong_environment" || v["origin"] != origin || v["key_origin"] != "https://sandbox.straddle.com" {
		t.Errorf("unexpected verification: %v", v)
	}
	conflict, _ := report["environment_conflict"].(map[string]any)
	detail, _ := conflict["detail"].(string)
	if !strings.Contains(detail, "--env production") || strings.Contains(detail, "STRADDLE_ENVIRONMENT") {
		t.Errorf("conflict does not identify the active flag: %q", detail)
	}
	if requests := api.takeRequests(); len(requests) != 0 {
		t.Errorf("mismatched key reached the network: %v", requests)
	}
}

// TestDoctorWithoutVerifyAuthOnlyProbesReachability keeps the default
// doctor run to its unauthenticated GET / probe: authenticated capability
// reads happen only when --verify-auth asks for them.
func TestDoctorWithoutVerifyAuthOnlyProbesReachability(t *testing.T) {
	doctorSetup(t, "")
	t.Setenv("STRADDLE_API_KEY", "doctor-fixture-key")
	api := &fakeStraddleAPI{acceptedKey: "doctor-fixture-key", accountsStatus: http.StatusOK}
	t.Setenv("STRADDLE_BASE_URL", api.start(t).URL)

	stdout, _, err := runDoctor(t, []string{"doctor", "--json", "--fail-on=warn"})
	if err != nil {
		t.Fatalf("doctor: %v", err)
	}
	if got := api.takeRequests(); len(got) != 1 || got[0] != "GET /" {
		t.Fatalf("requests = %q, want only GET /", got)
	}
	report := decodeDoctorReport(t, stdout)
	for _, key := range []string{"auth_verification", "capabilities", "environment_conflict"} {
		if _, ok := report[key]; ok {
			t.Errorf("default doctor reported %s = %v", key, report[key])
		}
	}
	if creds, _ := report["credentials"].(string); !strings.HasPrefix(creds, "present, not verified") {
		t.Errorf("credentials = %q, want present, not verified", creds)
	}
}

// TestDoctorVerifyAuth checks that --verify-auth tells valid, invalid and
// wrong-environment keys apart, reports the capabilities the API exposes
// for platform and direct accounts without guessing, follows the
// Straddle-Account-Id policy, bypasses the response cache, never prints the
// key, and trips --fail-on when verification fails.
func TestDoctorVerifyAuth(t *testing.T) {
	const key = "doctor-doctor-doctor"
	type capabilities struct {
		Charges   *string `json:"charges"`
		Payouts   *string `json:"payouts"`
		Embed     *bool   `json:"embed"`
		AccountID *string `json:"account_id"`
	}
	str := func(s string) *string { return &s }
	yes, no := true, false

	tests := []struct {
		name         string
		platform     string
		args         []string
		target       *fakeStraddleAPI
		other        *fakeStraddleAPI // other official environment; nil when the target is not an official origin
		wantStatus   string
		wantKeyOther bool
		wantCaps     capabilities
		wantRequests []string
		wantOther    []string
		wantHuman    []string
	}{
		{
			name:         "Embed platform key reports the first account's payment types",
			target:       &fakeStraddleAPI{acceptedKey: key, accountsStatus: http.StatusOK},
			wantStatus:   "valid",
			wantCaps:     capabilities{Charges: str("active"), Payouts: str("inactive"), Embed: &yes, AccountID: str("acct_first")},
			wantRequests: []string{"GET /", "GET /v1/accounts", "GET /v1/account_settings/acct_first"},
			wantHuman:    []string{"OK Credentials: verified: authenticated GET /v1/accounts", "Capabilities: charges=active payouts=inactive embed=true", "account_id: acct_first"},
		},
		{
			name:         "acting account's payment types, with no account header on platform reads",
			platform:     "integration_type = 'saas'\ncurrent_account = 'acct_acting'\n",
			target:       &fakeStraddleAPI{acceptedKey: key, accountsStatus: http.StatusOK},
			wantStatus:   "valid",
			wantCaps:     capabilities{Charges: str("active"), Payouts: str("inactive"), Embed: &yes, AccountID: str("acct_acting")},
			wantRequests: []string{"GET /", "GET /v1/accounts", "GET /v1/account_settings/acct_acting"},
		},
		{
			name:         "unavailable account settings leave payment types unknown",
			target:       &fakeStraddleAPI{acceptedKey: key, accountsStatus: http.StatusOK, settingsStatus: http.StatusNotFound},
			wantStatus:   "valid",
			wantCaps:     capabilities{Embed: &yes, AccountID: str("acct_first")},
			wantRequests: []string{"GET /", "GET /v1/accounts", "GET /v1/account_settings/acct_first"},
		},
		{
			name:         "direct account key is verified through customers",
			platform:     "integration_type = 'account'\n",
			target:       &fakeStraddleAPI{acceptedKey: key, accountsStatus: http.StatusForbidden},
			wantStatus:   "valid",
			wantCaps:     capabilities{Embed: &no},
			wantRequests: []string{"GET /", "GET /v1/accounts", "GET /v1/customers"},
			wantHuman:    []string{"OK Credentials: verified: authenticated GET /v1/customers", "Capabilities: charges=unknown payouts=unknown embed=false"},
		},
		{
			name:         "customers read follows the acting account policy",
			platform:     "integration_type = 'saas'\ncurrent_account = 'acct_acting'\n",
			target:       &fakeStraddleAPI{acceptedKey: key, accountsStatus: http.StatusForbidden},
			wantStatus:   "valid",
			wantCaps:     capabilities{Embed: &no},
			wantRequests: []string{"GET /", "GET /v1/accounts", "GET /v1/customers Straddle-Account-Id=acct_acting"},
		},
		{
			name:         "invalid key at an origin outside the official environments",
			target:       &fakeStraddleAPI{acceptedKey: "another-key", accountsStatus: http.StatusOK},
			wantStatus:   "invalid",
			wantRequests: []string{"GET /", "GET /v1/accounts"},
			wantHuman:    []string{"FAIL Credentials: invalid: GET /v1/accounts returned HTTP 401 (Unauthorized: Request refused.)"},
		},
		{
			name:         "invalid key rejected by both environments",
			target:       &fakeStraddleAPI{acceptedKey: "another-key", accountsStatus: http.StatusOK},
			other:        &fakeStraddleAPI{acceptedKey: "third-key", accountsStatus: http.StatusOK},
			wantStatus:   "invalid",
			wantRequests: []string{"GET /", "GET /v1/accounts"},
			wantOther:    []string{"GET /v1/accounts"},
		},
		{
			name:         "alternate accounts interstitial is inconclusive",
			target:       &fakeStraddleAPI{acceptedKey: "another-key"},
			other:        &fakeStraddleAPI{acceptedKey: key, interstitialPath: "/v1/accounts"},
			wantStatus:   "invalid",
			wantRequests: []string{"GET /", "GET /v1/accounts"},
			wantOther:    []string{"GET /v1/accounts"},
			wantHuman:    []string{"could not ask", "Cloudflare interstitial"},
		},
		{
			name:         "alternate customers interstitial is inconclusive",
			target:       &fakeStraddleAPI{acceptedKey: "another-key"},
			other:        &fakeStraddleAPI{acceptedKey: key, accountsStatus: http.StatusForbidden, interstitialPath: "/v1/customers"},
			wantStatus:   "invalid",
			wantRequests: []string{"GET /", "GET /v1/accounts"},
			wantOther:    []string{"GET /v1/accounts", "GET /v1/customers"},
			wantHuman:    []string{"could not ask", "Cloudflare interstitial"},
		},
		{
			name:         "both alternate reads forbidden is inconclusive",
			target:       &fakeStraddleAPI{acceptedKey: "another-key"},
			other:        &fakeStraddleAPI{acceptedKey: key, accountsStatus: http.StatusForbidden, customersStatus: http.StatusForbidden},
			wantStatus:   "invalid",
			wantRequests: []string{"GET /", "GET /v1/accounts"},
			wantOther:    []string{"GET /v1/accounts", "GET /v1/customers"},
			wantHuman:    []string{"could not ask", "GET /v1/customers returned HTTP 403"},
		},
		{
			name:         "direct account key issued for the other environment",
			target:       &fakeStraddleAPI{acceptedKey: "another-key", accountsStatus: http.StatusOK},
			other:        &fakeStraddleAPI{acceptedKey: key, accountsStatus: http.StatusForbidden},
			wantStatus:   "wrong_environment",
			wantKeyOther: true,
			wantRequests: []string{"GET /", "GET /v1/accounts"},
			wantOther:    []string{"GET /v1/accounts", "GET /v1/customers"},
			wantHuman:    []string{"FAIL Credentials: wrong environment: the key authenticates against "},
		},
		{
			name:         "unexpected status is a probe failure",
			target:       &fakeStraddleAPI{acceptedKey: key, accountsStatus: http.StatusNotFound},
			wantStatus:   "error",
			wantRequests: []string{"GET /", "GET /v1/accounts"},
			wantHuman:    []string{"FAIL Credentials: error: GET /v1/accounts returned HTTP 404"},
		},
		{
			name:       "dry run sends no requests and verifies nothing",
			args:       []string{"--dry-run"},
			target:     &fakeStraddleAPI{acceptedKey: key, accountsStatus: http.StatusOK},
			wantStatus: "skipped",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			home := filepath.Dir(doctorSetup(t, ""))
			t.Setenv("STRADDLE_API_KEY", key)
			if tc.platform != "" {
				if err := os.WriteFile(filepath.Join(home, "platform.toml"), []byte(tc.platform), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			target := tc.target.start(t)
			t.Setenv("STRADDLE_BASE_URL", target.URL)
			original := otherStraddleEnvironment
			t.Cleanup(func() { otherStraddleEnvironment = original })
			otherStraddleEnvironment = map[string]straddleEnvironment{}
			otherOrigin := ""
			if tc.other != nil {
				otherOrigin = tc.other.start(t).URL
				otherStraddleEnvironment[target.URL] = straddleEnvironment{name: "production", origin: otherOrigin}
			}
			wantKeyOrigin := ""
			if tc.wantKeyOther {
				wantKeyOrigin = otherOrigin
			}
			healthy := tc.wantStatus == "valid"
			wantFail := !healthy && tc.wantStatus != "skipped"

			for run := range 2 {
				args := append([]string{"doctor", "--verify-auth", "--json", "--fail-on=error"}, tc.args...)
				stdout, stderr, err := runDoctor(t, args)
				if strings.Contains(stdout+stderr, key) {
					t.Fatalf("doctor printed the API key:\n%s\n%s", stdout, stderr)
				}
				if (err != nil) != wantFail {
					t.Fatalf("run %d: --fail-on=error err = %v, want failure %v", run, err, wantFail)
				}
				var got struct {
					Verification struct {
						Status    string `json:"status"`
						Origin    string `json:"origin"`
						KeyOrigin string `json:"key_origin"`
					} `json:"auth_verification"`
					Capabilities capabilities `json:"capabilities"`
				}
				if err := json.Unmarshal([]byte(stdout), &got); err != nil {
					t.Fatalf("decode doctor report: %v\n%s", err, stdout)
				}
				if got.Verification.Status != tc.wantStatus {
					t.Fatalf("run %d: auth_verification = %+v, want status %s", run, got.Verification, tc.wantStatus)
				}
				if got.Verification.Origin != target.URL {
					t.Errorf("auth_verification.origin = %q, want %q", got.Verification.Origin, target.URL)
				}
				if got.Verification.KeyOrigin != wantKeyOrigin {
					t.Errorf("auth_verification.key_origin = %q, want %q", got.Verification.KeyOrigin, wantKeyOrigin)
				}
				gotJSON, _ := json.Marshal(got.Capabilities)
				wantJSON, _ := json.Marshal(tc.wantCaps)
				if string(gotJSON) != string(wantJSON) {
					t.Errorf("capabilities = %s, want %s", gotJSON, wantJSON)
				}
				// Each run reaches the API: the probes never replay the response cache.
				if got := tc.target.takeRequests(); strings.Join(got, "\n") != strings.Join(tc.wantRequests, "\n") {
					t.Errorf("run %d: target requests = %q, want %q", run, got, tc.wantRequests)
				}
				if tc.other != nil {
					if got := tc.other.takeRequests(); strings.Join(got, "\n") != strings.Join(tc.wantOther, "\n") {
						t.Errorf("run %d: other environment requests = %q, want %q", run, got, tc.wantOther)
					}
				}
			}

			stdout, _, err := runDoctor(t, append([]string{"doctor", "--verify-auth", "--fail-on=warn"}, tc.args...))
			if healthy && err != nil {
				t.Errorf("healthy --verify-auth tripped --fail-on=warn: %v\n%s", err, stdout)
			}
			for _, line := range tc.wantHuman {
				if !strings.Contains(stdout, line) {
					t.Errorf("human output missing %q:\n%s", line, stdout)
				}
			}
		})
	}
}

// TestDoctorReportsEnvironmentConflict checks that doctor names the
// resolved origin when STRADDLE_BASE_URL overrides a STRADDLE_ENVIRONMENT
// that selects another origin, and that every --fail-on level trips on it.
func TestDoctorReportsEnvironmentConflict(t *testing.T) {
	tests := []struct {
		name         string
		environment  string
		wantConflict bool
	}{
		{name: "disagreeing STRADDLE_ENVIRONMENT", environment: "production", wantConflict: true},
		{name: "only STRADDLE_BASE_URL"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			doctorSetup(t, "")
			t.Setenv("STRADDLE_API_KEY", "doctor-fixture-key")
			api := &fakeStraddleAPI{acceptedKey: "doctor-fixture-key", accountsStatus: http.StatusOK}
			origin := api.start(t).URL
			t.Setenv("STRADDLE_BASE_URL", origin)
			t.Setenv("STRADDLE_ENVIRONMENT", tc.environment)

			stdout, _, err := runDoctor(t, []string{"doctor", "--json"})
			if err != nil {
				t.Fatalf("doctor --json: %v", err)
			}
			conflict, ok := decodeDoctorReport(t, stdout)["environment_conflict"].(map[string]any)
			if ok != tc.wantConflict {
				t.Fatalf("environment_conflict = %v, want present %v", conflict, tc.wantConflict)
			}
			if tc.wantConflict {
				want := map[string]any{"environment": "production", "environment_origin": "https://production.straddle.com", "resolved_origin": origin}
				for k, v := range want {
					if conflict[k] != v {
						t.Errorf("environment_conflict.%s = %v, want %v", k, conflict[k], v)
					}
				}
			}

			stdout, _, _ = runDoctor(t, []string{"doctor"})
			wantLine := "FAIL Environment Conflict: STRADDLE_BASE_URL overrides STRADDLE_ENVIRONMENT=production: requests go to " + origin + ", not https://production.straddle.com"
			if strings.Contains(stdout, wantLine) != tc.wantConflict {
				t.Errorf("human output conflict line present = %v, want %v:\n%s", !tc.wantConflict, tc.wantConflict, stdout)
			}
			for _, level := range []string{"error", "stale", "warn"} {
				_, _, err := runDoctor(t, []string{"doctor", "--fail-on=" + level})
				if (err != nil) != tc.wantConflict {
					t.Errorf("--fail-on=%s err = %v, want failure %v", level, err, tc.wantConflict)
				}
			}
		})
	}
}
