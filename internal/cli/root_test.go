// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
)

func TestExecuteUnknownCommandStderr(t *testing.T) {
	args := os.Args
	t.Cleanup(func() { os.Args = args })
	for _, tc := range []struct{ command, displayed string }{
		{"unknownsynthetic", "unknownsynthetic"},
		{"sk_test_" + "synthetic123", "[REDACTED]"},
	} {
		os.Args = []string{"straddle", tc.command}
		var err error
		stderr := captureStderr(t, func() { err = Execute() })
		want := fmt.Sprintf("Error: unknown command %q for \"straddle\"\nRun 'straddle --help' for usage.\n", tc.displayed)
		if stderr != want || ExitCode(err) != 2 {
			t.Errorf("Execute(%q): stderr %q, code %d; want %q, code 2", tc.command, stderr, ExitCode(err), want)
		}
	}
}

// TestIsCobraUsageError covers the six pre-RunE error shapes Cobra and
// pflag can produce before any user RunE runs. Each must be detected so
// the caller can wrap in usageErr() and yield exit code 2.
func TestIsCobraUsageError(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		errIn error
		want  bool
	}{
		{"nil", nil, false},
		{"unknown flag", errors.New("unknown flag: --foob"), true},
		{"unknown shorthand flag", errors.New("unknown shorthand flag: 'x' in -x"), true},
		{"unknown command", errors.New("unknown command \"foo\" for \"cli\""), true},
		{"required flag (singular)", errors.New("required flag \"query\" not set"), true},
		{"required flag(s) (plural)", errors.New("required flag(s) \"query\", \"vault\" not set"), true},
		{"flag needs argument", errors.New("flag needs an argument: --query"), true},
		{"invalid argument", errors.New("invalid argument \"abc\" for \"--limit\" flag: strconv.ParseInt: parsing \"abc\": invalid syntax"), true},
		// Non-usage errors must NOT be flagged — they should retain their
		// original (or wrapped *cliError) exit code.
		{"API error pass-through", errors.New("API returned 500"), false},
		{"network error pass-through", errors.New("dial tcp: connection refused"), false},
		// Pattern-tightness regressions: application RunE errors that
		// happen to mention "required flag" / "flag needs an argument" /
		// "invalid argument" as prose must NOT classify as usage errors.
		// The anchored prefixes guard against this; if the patterns are
		// ever loosened back to Contains() these tests catch the drift.
		{"app msg containing 'required flag' as prose", errors.New("the required flag config is missing from the manifest"), false},
		{"app msg containing 'flag needs an argument' as prose", errors.New("this flag needs an argument upstream before retry"), false},
		{"app msg containing 'invalid argument' as prose", errors.New("invalid argument provided to handler at /foo"), false},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := isCobraUsageError(tc.errIn); got != tc.want {
				t.Errorf("isCobraUsageError(%v) = %v, want %v", tc.errIn, got, tc.want)
			}
		})
	}
}

// TestIsCobraUsageError_SurvivesHintRewrap covers the hint-suggestion
// path in Execute(): after rewrapping an "unknown flag" error with
// fmt.Errorf("%w\nhint: ...", err, ...), the rewrapped error must still
// classify as a usage error so the exit code stays at 2 rather than
// silently falling through to 1.
func TestIsCobraUsageError_SurvivesHintRewrap(t *testing.T) {
	t.Parallel()
	original := errors.New("unknown flag: --foob")
	wrapped := fmt.Errorf("%w\nhint: did you mean --foo?", original)
	if !isCobraUsageError(wrapped) {
		t.Errorf("hint-rewrapped unknown-flag error must still classify as usage error, got: %v", wrapped)
	}
}

// TestExitCode_UsageError_WrappedAsCode2 covers the end-to-end contract:
// after Execute() wraps a Cobra usage error in usageErr(), ExitCode()
// must return 2, not 1. This is the user-visible promise — a bad flag
// exits 2 (POSIX usage convention), not the generic-error-1 fallback.
func TestExitCode_UsageError_WrappedAsCode2(t *testing.T) {
	t.Parallel()
	wrapped := usageErr(errors.New("unknown flag: --foob"))
	if got := ExitCode(wrapped); got != 2 {
		t.Errorf("ExitCode(usageErr(...)) = %d, want 2 (POSIX usage convention)", got)
	}
}

// TestFilterFields covers --select projection against the four payload
// shapes printed CLIs see in practice: bare arrays, direct objects,
// list envelopes (Stripe/GitHub/Notion-style wrapper + array), and
// flat objects. The envelope cases guard against a regression where
// wrapper-key + array responses returned `{}` because the selector
// heads matched the inner record fields, not the wrapper key.
func TestFilterFields(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		input   string
		fields  string
		want    string
		wantErr string
	}{
		{
			name:   "bare array element-wise",
			input:  `[{"id":"a","name":"x","other":"y"},{"id":"b","name":"z","other":"w"}]`,
			fields: "id,name",
			want:   `[{"id":"a","name":"x"},{"id":"b","name":"z"}]`,
		},
		{
			name:   "direct object top-level match",
			input:  `{"id":"a","name":"b","other":"c"}`,
			fields: "id,name",
			want:   `{"id":"a","name":"b"}`,
		},
		{
			name:   "envelope single array sibling (orgo {projects:[...]})",
			input:  `{"projects":[{"id":"a","name":"x","other":"y"}]}`,
			fields: "id,name",
			want:   `{"projects":[{"id":"a","name":"x"}]}`,
		},
		{
			name:   "envelope with metadata sibling (github {total_count,items:[...]})",
			input:  `{"total_count":2,"items":[{"id":"a","name":"x","other":"y"},{"id":"b","name":"z","other":"w"}]}`,
			fields: "id,name",
			want:   `{"items":[{"id":"a","name":"x"},{"id":"b","name":"z"}],"total_count":2}`,
		},
		{
			name:   "envelope with metadata sibling (stripe {object,data:[...]})",
			input:  `{"object":"list","data":[{"id":"a","name":"x","other":"y"}]}`,
			fields: "id,name",
			want:   `{"data":[{"id":"a","name":"x"}],"object":"list"}`,
		},
		{
			name:   "selector matches envelope key (no descent into array)",
			input:  `{"projects":[{"id":"a","name":"x","other":"y"}]}`,
			fields: "projects",
			want:   `{"projects":[{"id":"a","name":"x","other":"y"}]}`,
		},
		{
			name:   "dotted-path through envelope key still descends",
			input:  `{"projects":[{"id":"a","name":"x","other":"y"}]}`,
			fields: "projects.id",
			want:   `{"projects":[{"id":"a"}]}`,
		},
		{
			name:    "flat object no match is a diagnostic listing available fields",
			input:   `{"a":1,"b":2}`,
			fields:  "c",
			wantErr: `--select "c" matched no fields in the response. Selectors name fields of each returned resource, for example --select id,status,amount; this response has: a, b. CLI envelope paths such as results.id or meta.source are not selectable`,
		},
		{
			// Null pagination cursors are common envelope metadata.
			// json.Unmarshal accepts JSON null into []json.RawMessage as
			// a nil slice without error, so the array check must reject
			// nil explicitly or null siblings would be coerced to `[]`.
			name:   "envelope preserves null sibling verbatim",
			input:  `{"items":[{"id":"a","name":"x"}],"next_cursor":null}`,
			fields: "id,name",
			want:   `{"items":[{"id":"a","name":"x"}],"next_cursor":null}`,
		},
		{
			name:    "null sibling is not an envelope, so no match is a diagnostic",
			input:   `{"a":1,"b":null}`,
			fields:  "c",
			wantErr: "matched no fields",
		},
		{
			// Multiple array siblings at the same level each receive the
			// selector independently. Documents that the projection fans
			// out across every array, not just the first one found.
			name:   "envelope with two array siblings filters both",
			input:  `{"events":[{"id":"e1","other":"x"}],"speakers":[{"id":"s1","other":"y"}]}`,
			fields: "id",
			want:   `{"events":[{"id":"e1"}],"speakers":[{"id":"s1"}]}`,
		},
		{
			// Without meta, a nested object envelope is an ordinary
			// object, so the fallback stays one level deep.
			name:    "nested object envelope without meta is a diagnostic",
			input:   `{"data":{"items":[{"id":"a","other":"y"}]}}`,
			fields:  "id",
			wantErr: "this response has: data.",
		},
		{
			name:   "straddle single-object envelope selects resource fields",
			input:  `{"meta":{"api_request_id":"r1"},"response_type":"object","data":{"id":"cus_1","status":"verified","name":"A"}}`,
			fields: "id,status",
			want:   `{"meta":{"api_request_id":"r1"},"response_type":"object","data":{"id":"cus_1","status":"verified"}}`,
		},
		{
			name:   "resource fields named data and meta stay selectable",
			input:  `{"meta":{"api_request_id":"r1"},"data":{"id":"x","data":{"k":1}}}`,
			fields: "data.data",
			want:   `{"data":{"data":{"k":1}}}`,
		},
		{
			name:    "straddle envelope unmatched selector names resource fields",
			input:   `{"meta":{"api_request_id":"r1"},"response_type":"object","data":{"id":"cus_1","status":"verified"}}`,
			fields:  "no_such_field",
			wantErr: "this response has: id, status.",
		},
		{
			name:    "provenance path results.id is not selectable",
			input:   `{"meta":{"api_request_id":"r1"},"data":[{"id":"a"}]}`,
			fields:  "results.id",
			wantErr: "matched no fields",
		},
		{
			name:    "provenance path meta.source does not match api meta",
			input:   `{"meta":{"api_request_id":"r1"},"data":{"id":"a"}}`,
			fields:  "meta.source",
			wantErr: "matched no fields",
		},
		{
			// Retained pagination metadata must not count as a match.
			name:    "list envelope with metadata and no matching item field",
			input:   `{"meta":{"page_number":1,"total_items":2},"response_type":"array","data":[{"id":"a"},{"id":"b"}]}`,
			fields:  "nope",
			wantErr: "this response has: id.",
		},
		{
			name:   "empty list is valid data, not a mismatch",
			input:  `{"meta":{"total_items":0},"response_type":"array","data":[]}`,
			fields: "nope",
			want:   `{"meta":{"total_items":0},"response_type":"array","data":[]}`,
		},
		{
			name:   "empty bare array is valid data",
			input:  `[]`,
			fields: "id",
			want:   `[]`,
		},
		{
			name:   "one matching item in a heterogeneous list is enough",
			input:  `[{"id":"a"},{"other":"b"}]`,
			fields: "id",
			want:   `[{"id":"a"},{}]`,
		},
		{
			name:   "partial selector match keeps matched fields",
			input:  `{"id":"a","status":"ok"}`,
			fields: "id,nope",
			want:   `{"id":"a"}`,
		},
		{
			name:   "dotted path into an empty nested list keeps the field",
			input:  `{"id":"a","events":[]}`,
			fields: "events.name",
			want:   `{"events":[]}`,
		},
		{
			name:    "dotted path whose leaf is missing everywhere is a diagnostic",
			input:   `{"id":"a","events":[{"name":"x"}]}`,
			fields:  "events.nope",
			wantErr: "matched no fields",
		},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := filterFields(json.RawMessage(tc.input), tc.fields)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("filterFields(%q, %q) error = %v, want containing %q", tc.input, tc.fields, err, tc.wantErr)
				}
				if ExitCode(err) != 2 {
					t.Fatalf("exit code = %d, want usage exit 2", ExitCode(err))
				}
				return
			}
			if err != nil {
				t.Fatalf("filterFields(%q, %q) unexpected error: %v", tc.input, tc.fields, err)
			}
			// Normalize both sides through json.Unmarshal+Marshal so
			// map-iteration order does not produce false negatives.
			var gotV, wantV interface{}
			if err := json.Unmarshal(got, &gotV); err != nil {
				t.Fatalf("got is invalid json: %v (raw=%s)", err, string(got))
			}
			if err := json.Unmarshal([]byte(tc.want), &wantV); err != nil {
				t.Fatalf("want is invalid json: %v (raw=%s)", err, tc.want)
			}
			gotBytes, _ := json.Marshal(gotV)
			wantBytes, _ := json.Marshal(wantV)
			if string(gotBytes) != string(wantBytes) {
				t.Errorf("filterFields(%q, %q) = %s, want %s",
					tc.input, tc.fields, string(gotBytes), string(wantBytes))
			}
		})
	}
}
