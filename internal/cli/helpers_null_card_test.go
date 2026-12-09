// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

package cli

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/straddle-build/straddle-cli/internal/store"
)

func TestPrintAutoCardsAndTableEdgeCases(t *testing.T) {
	origTerminal := isTerminalOverride
	origHuman := humanFriendly
	origNoColor := noColor
	terminal := false
	isTerminalOverride = &terminal
	humanFriendly = false
	noColor = true
	t.Cleanup(func() {
		isTerminalOverride = origTerminal
		humanFriendly = origHuman
		noColor = origNoColor
	})

	allNullNine := map[string]any{
		"c1": nil, "c2": nil, "c3": nil,
		"c4": nil, "c5": nil, "c6": nil,
		"c7": nil, "c8": nil, "c9": nil,
	}
	allEmptyNine := map[string]any{
		"c1": "", "c2": "", "c3": "",
		"c4": "", "c5": "", "c6": "",
		"c7": "", "c8": "", "c9": "",
	}
	onePopulatedNine := map[string]any{
		"c1": "only_one", "c2": nil, "c3": nil,
		"c4": nil, "c5": nil, "c6": nil,
		"c7": nil, "c8": nil, "c9": nil,
	}
	populatedNine := map[string]any{
		"id": "pay_123", "name": "Alice", "status": "paid",
		"amount": float64(2500), "currency": "USD", "c6": nil,
		"c7": nil, "c8": nil, "c9": nil,
	}
	heterogeneousRow1 := map[string]any{
		"c1": "val1", "c2": "val2", "c3": "val3",
		"c4": nil, "c5": nil, "c6": nil,
		"c7": nil, "c8": nil, "c9": nil,
	}

	cases := []struct {
		name      string
		fn        func(w *bytes.Buffer, items []map[string]any) error
		items     []map[string]any
		wantExact string
		wantHas   []string
	}{
		{
			name: "cards empty slice",
			fn: func(w *bytes.Buffer, items []map[string]any) error {
				return printAutoCards(w, items)
			},
			items:     nil,
			wantExact: "",
		},
		{
			name: "table empty slice",
			fn: func(w *bytes.Buffer, items []map[string]any) error {
				return printAutoTable(w, items)
			},
			items:     []map[string]any{},
			wantExact: "",
		},
		{
			name: "cards empty map row",
			fn: func(w *bytes.Buffer, items []map[string]any) error {
				return printAutoCards(w, items)
			},
			items:     []map[string]any{{}},
			wantExact: "(no displayable fields)\n",
		},
		{
			name: "table empty map row",
			fn: func(w *bytes.Buffer, items []map[string]any) error {
				return printAutoTable(w, items)
			},
			items:     []map[string]any{{}},
			wantExact: "(no displayable fields)\n",
		},
		{
			name: "cards all-NULL nine columns",
			fn: func(w *bytes.Buffer, items []map[string]any) error {
				return printAutoCards(w, items)
			},
			items:     []map[string]any{allNullNine},
			wantExact: "(no displayable fields)\n",
		},
		{
			name: "table routes nine all-NULL columns to cards safely",
			fn: func(w *bytes.Buffer, items []map[string]any) error {
				return printAutoTable(w, items)
			},
			items:     []map[string]any{allNullNine},
			wantExact: "(no displayable fields)\n",
		},
		{
			name: "cards all-empty-string nine columns",
			fn: func(w *bytes.Buffer, items []map[string]any) error {
				return printAutoCards(w, items)
			},
			items:     []map[string]any{allEmptyNine},
			wantExact: "(no displayable fields)\n",
		},
		{
			name: "cards single populated field among nine columns",
			fn: func(w *bytes.Buffer, items []map[string]any) error {
				return printAutoCards(w, items)
			},
			items:     []map[string]any{onePopulatedNine},
			wantExact: "C1 only_one\n",
		},
		{
			name: "table routes single populated field among nine columns to cards safely",
			fn: func(w *bytes.Buffer, items []map[string]any) error {
				return printAutoTable(w, items)
			},
			items:     []map[string]any{onePopulatedNine},
			wantExact: "C1 only_one\n",
		},
		{
			name: "cards heterogeneous row 0 all NULL and row 1 populated",
			fn: func(w *bytes.Buffer, items []map[string]any) error {
				return printAutoCards(w, items)
			},
			items:     []map[string]any{allNullNine, heterogeneousRow1},
			wantExact: "(no displayable fields)\n\nC1 val1 — val2\n  c3:  val3\n",
		},
		{
			name: "table heterogeneous row 0 all NULL and row 1 populated across nine columns",
			fn: func(w *bytes.Buffer, items []map[string]any) error {
				return printAutoTable(w, items)
			},
			items:     []map[string]any{allNullNine, heterogeneousRow1},
			wantExact: "(no displayable fields)\n\nC1 val1 — val2\n  c3:  val3\n",
		},
		{
			name: "cards heterogeneous row 0 single field and row 1 populated",
			fn: func(w *bytes.Buffer, items []map[string]any) error {
				return printAutoCards(w, items)
			},
			items:     []map[string]any{onePopulatedNine, heterogeneousRow1},
			wantExact: "C1 only_one\n\nC1 val1 — val2\n  c3:  val3\n",
		},
		{
			name: "sparse table includes later columns",
			fn: func(w *bytes.Buffer, items []map[string]any) error {
				return printAutoTable(w, items)
			},
			items:   []map[string]any{{"id": "1"}, {"id": "2", "name": "Alice", "status": "paid"}},
			wantHas: []string{"ID", "NAME", "STATUS", "Alice", "paid"},
		},
		{
			name: "table empty row 0 followed by populated scalar row 1",
			fn: func(w *bytes.Buffer, items []map[string]any) error {
				return printAutoTable(w, items)
			},
			items:   []map[string]any{{}, {"id": "cus_1", "name": "Alice"}},
			wantHas: []string{"ID", "NAME", "cus_1", "Alice"},
		},
		{
			name: "table two complex fields renders via cards",
			fn: func(w *bytes.Buffer, items []map[string]any) error {
				return printAutoTable(w, items)
			},
			items:     []map[string]any{{"meta": map[string]any{"name": "Summary"}, "tags": []any{"a", "b"}}},
			wantExact: "META Summary — a, b\n",
		},
		{
			name: "table two NULL scalar columns preserves table output",
			fn: func(w *bytes.Buffer, items []map[string]any) error {
				return printAutoTable(w, items)
			},
			items:   []map[string]any{{"c1": nil, "c2": nil}},
			wantHas: []string{"C1", "C2"},
		},
		{
			name: "cards normal nine-column row preserves existing formatting",
			fn: func(w *bytes.Buffer, items []map[string]any) error {
				return printAutoCards(w, items)
			},
			items: []map[string]any{populatedNine},
			wantExact: "ID pay_123 — Alice\n" +
				"  status:   paid\n" +
				"  amount:   2500\n" +
				"  currency:  USD\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			if err := tc.fn(&buf, tc.items); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			got := buf.String()
			if tc.wantHas != nil {
				for _, sub := range tc.wantHas {
					if !strings.Contains(got, sub) {
						t.Fatalf("output %q missing %q", got, sub)
					}
				}
				return
			}
			if got != tc.wantExact {
				t.Fatalf("output = %q, want %q", got, tc.wantExact)
			}
		})
	}
}

func TestSQLCommandNullColumnsTerminalAndJSON(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dbPath := filepath.Join(t.TempDir(), "data.db")
	seed, err := store.Open(dbPath, testStoreScope(t))
	if err != nil {
		t.Fatalf("open seed store: %v", err)
	}
	if _, _, err := seed.UpsertBatch("payments", []json.RawMessage{
		json.RawMessage(`{"id":"pay_null"}`),
		json.RawMessage(`{"id":"pay_full","status":"paid","amount":1250,"currency":"USD"}`),
	}); err != nil {
		t.Fatalf("seed payments: %v", err)
	}
	seed.Close()

	origTerminal := isTerminalOverride
	origHuman := humanFriendly
	origNoColor := noColor
	terminal := true
	isTerminalOverride = &terminal
	humanFriendly = false
	noColor = true
	t.Cleanup(func() {
		isTerminalOverride = origTerminal
		humanFriendly = origHuman
		noColor = origNoColor
	})

	t.Run("nine columns with only a zero amount in the first row", func(t *testing.T) {
		root := RootCmd()
		var stdout bytes.Buffer
		root.SetOut(&stdout)
		root.SetArgs([]string{"sql", `SELECT NULL AS id, NULL AS name, NULL AS status, 0 AS amount,
			NULL AS currency, NULL AS c6, NULL AS c7, NULL AS c8, NULL AS c9
			UNION ALL SELECT 'pay_123', 'Alice', 'paid', 2500, 'USD', NULL, NULL, NULL, NULL
			ORDER BY id`, "--db", dbPath})
		if err := root.Execute(); err != nil {
			t.Fatal(err)
		}
		const want = "AMOUNT 0\n\nID pay_123 — Alice\n  status:   paid\n  amount:   2500\n  currency:  USD\n"
		if got := stdout.String(); got != want {
			t.Fatalf("stdout = %q, want %q", got, want)
		}
	})

	t.Run("nine all-NULL columns in terminal mode", func(t *testing.T) {
		root := RootCmd()
		var stdout, stderr bytes.Buffer
		root.SetOut(&stdout)
		root.SetErr(&stderr)
		root.SetArgs([]string{
			"sql",
			"SELECT NULL AS c1, NULL AS c2, NULL AS c3, NULL AS c4, NULL AS c5, NULL AS c6, NULL AS c7, NULL AS c8, NULL AS c9",
			"--db", dbPath,
		})
		if err := root.Execute(); err != nil {
			t.Fatalf("sql command failed: %v (stderr: %s)", err, stderr.String())
		}
		if got, want := stdout.String(), "(no displayable fields)\n"; got != want {
			t.Fatalf("stdout = %q, want %q", got, want)
		}
	})

	t.Run("json_extract missing fields row 0 NULL row 1 populated in terminal mode", func(t *testing.T) {
		root := RootCmd()
		var stdout, stderr bytes.Buffer
		root.SetOut(&stdout)
		root.SetErr(&stderr)
		root.SetArgs([]string{
			"sql",
			"SELECT " +
				"json_extract(data, '$.status') AS status, " +
				"json_extract(data, '$.amount') AS amount, " +
				"json_extract(data, '$.currency') AS currency, " +
				"json_extract(data, '$.missing1') AS m1, " +
				"json_extract(data, '$.missing2') AS m2, " +
				"json_extract(data, '$.missing3') AS m3, " +
				"json_extract(data, '$.missing4') AS m4, " +
				"json_extract(data, '$.missing5') AS m5, " +
				"json_extract(data, '$.missing6') AS m6 " +
				"FROM payments ORDER BY id DESC",
			"--db", dbPath,
		})
		if err := root.Execute(); err != nil {
			t.Fatalf("sql command failed: %v (stderr: %s)", err, stderr.String())
		}
		got := stdout.String()
		if !strings.Contains(got, "(no displayable fields)") {
			t.Fatalf("expected row 0 placeholder in %q", got)
		}
		if !strings.Contains(got, "paid") || !strings.Contains(got, "1250") || !strings.Contains(got, "USD") {
			t.Fatalf("expected row 1 values in %q", got)
		}
	})

	t.Run("nine all-NULL columns with --json stays unchanged", func(t *testing.T) {
		root := RootCmd()
		var stdout, stderr bytes.Buffer
		root.SetOut(&stdout)
		root.SetErr(&stderr)
		root.SetArgs([]string{
			"--json",
			"sql",
			"SELECT NULL AS c1, NULL AS c2, NULL AS c3, NULL AS c4, NULL AS c5, NULL AS c6, NULL AS c7, NULL AS c8, NULL AS c9",
			"--db", dbPath,
		})
		if err := root.Execute(); err != nil {
			t.Fatalf("sql --json failed: %v (stderr: %s)", err, stderr.String())
		}
		var rows []map[string]any
		if err := json.Unmarshal(stdout.Bytes(), &rows); err != nil {
			t.Fatalf("invalid json %q: %v", stdout.String(), err)
		}
		if len(rows) != 1 || len(rows[0]) != 9 {
			t.Fatalf("rows = %#v, want 1 row with 9 keys", rows)
		}
		for k, v := range rows[0] {
			if v != nil {
				t.Fatalf("column %s = %#v, want nil", k, v)
			}
		}
	})
}
