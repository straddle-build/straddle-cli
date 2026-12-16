// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

// Package store provides local SQLite persistence for straddle.
// Uses modernc.org/sqlite (pure Go, no CGO) for zero-dependency cross-compilation.
// FTS5 full-text search indexes are created for searchable content.
package store

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/straddle-build/straddle-cli/internal/cliutil"
	_ "modernc.org/sqlite"
)

var uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// validIdentifierRE pins ListField's `field` argument to a safe SQL
// identifier shape before any Sprintf interpolation. Matches what
// pragma_table_info implicitly enforces on the primary path, so the
// fallback path inherits the same defense without depending on whether
// the parent's typed domain table exists at the moment of the lookup.
var validIdentifierRE = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// IsUUID returns true if the input looks like a UUID.
func IsUUID(s string) bool {
	return uuidPattern.MatchString(s)
}

// StoreSchemaVersion is the on-disk schema version this binary understands.
// It is stamped into SQLite's PRAGMA user_version on fresh databases and
// checked on every open. Bump this whenever a migration changes table
// shape — adding columns, dropping indexes, changing FTS5 tokenizers —
// so an older binary refuses to open a newer database rather than silently
// producing wrong results against a schema it cannot read.
const StoreSchemaVersion = 5

const resourcesFTSCreateSQL = `CREATE VIRTUAL TABLE IF NOT EXISTS resources_fts USING fts5(
	id, resource_type, content, tokenize='porter unicode61'
)`

// resourcesFTSScopedCreateSQL is the v3 index: scope columns are stored
// but not tokenized, so a MATCH is always paired with an exact scope filter.
const resourcesFTSScopedCreateSQL = `CREATE VIRTUAL TABLE IF NOT EXISTS resources_fts USING fts5(
	scope_environment UNINDEXED, scope_account UNINDEXED, id, resource_type, content, tokenize='porter unicode61'
)`

// Scope is the local data context every stored row belongs to: the API
// environment (the base URL origin) and the selected platform acting
// account. An empty Account is its own platform-level context, not a
// wildcard. Rows written before scoping carry an empty Environment and are
// never readable through a Store because OpenWithContext rejects it.
type Scope struct {
	Environment string
	Account     string
}

type Store struct {
	db *sql.DB
	// writeMu serializes all DB writes. Read paths bypass the lock and run
	// concurrently against WAL. Resource-level concurrency in sync.go.tmpl
	// is 1 (one goroutine per resource via len(resources)-sized work channel)
	// — read-then-write sequences (e.g., GetSyncState → SaveSyncState) are
	// race-free by construction within a resource.
	writeMu sync.Mutex
	// scope is fixed at open; every query and write in this file filters
	// or stamps it, and the raw *sql.DB is never exposed.
	scope Scope
}

func (s *Store) Scope() Scope { return s.scope }

func validateScope(scope Scope) error {
	if strings.TrimSpace(scope.Environment) == "" {
		return errors.New("local store scope requires an API environment")
	}
	return nil
}

// Open opens or creates the SQLite store at dbPath using the background
// context. Prefer OpenWithContext from a Cobra command so SIGINT during
// a slow migration interrupts the open instead of stranding the caller.
func Open(dbPath string, scope Scope) (*Store, error) {
	return OpenWithContext(context.Background(), dbPath, scope)
}

// OpenWithContext opens or creates the SQLite store at dbPath, bound to
// one scope for its lifetime. The context is honored by the migration
// path: cancellation interrupts the retry-on-SQLITE_BUSY loop and
// propagates ctx.Err() back to the caller instead of waiting out the full
// migrationLockTimeout.
func OpenWithContext(ctx context.Context, dbPath string, scope Scope) (*Store, error) {
	if err := validateScope(scope); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		return nil, fmt.Errorf("creating db directory: %w", err)
	}

	// modernc.org/sqlite applies connection pragmas only through _pragma;
	// underscore names such as _journal_mode are silently ignored, which
	// left the store in rollback-journal mode with no busy timeout.
	db, err := sql.Open("sqlite", dbPath+"?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=temp_store(MEMORY)&_pragma=mmap_size(268435456)")
	if err != nil {
		return nil, fmt.Errorf("opening database: %w", err)
	}

	// WAL mode + 2 connections allows one read cursor open while a second
	// query executes (e.g., analytics commands calling helpers during row
	// iteration). Writes are still serialized by SQLite's WAL lock.
	db.SetMaxOpenConns(2)

	s := &Store{db: db, scope: scope}
	if err := s.migrate(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("running migrations: %w", err)
	}

	// Synced rows include customer PII and payment metadata: keep the DB
	// and its WAL sidecars (when present) owner-only, even if the file was
	// created earlier under a looser umask.
	for _, p := range []string{dbPath, dbPath + "-wal", dbPath + "-shm"} {
		if err := os.Chmod(p, 0o600); err != nil && !os.IsNotExist(err) {
			_ = db.Close()
			return nil, fmt.Errorf("restricting db permissions: %w", err)
		}
	}

	return s, nil
}

func (s *Store) Close() error {
	return s.db.Close()
}

// SchemaVersion reads PRAGMA user_version, which is stamped by migrate().
// A zero value means the database predates the schema-version gate — not
// a bug, but the caller may want to warn.
func (s *Store) SchemaVersion() (int, error) {
	var v int
	if err := s.db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		return 0, fmt.Errorf("read user_version: %w", err)
	}
	return v, nil
}

// ensureColumn adds a column to an existing table if it isn't already
// present. It is the upgrade-path safety valve for schema additions:
// CREATE TABLE IF NOT EXISTS is a no-op when the table already exists, so
// columns added by newer binaries (e.g. parent_id from the dependent-
// resources work) never land on databases created by older binaries —
// which then trip "no such column" when a follow-on CREATE INDEX runs.
//
// Skips silently if the table doesn't yet exist (fresh install — the
// CREATE TABLE migration will create it with the column already declared)
// or if the column already exists. Runs on the pinned migration
// connection so it sees the writes performed by the in-flight BEGIN
// IMMEDIATE transaction; using s.db here would route through the pool
// and BUSY against the holding writer under concurrent migrators.
func (s *Store) ensureColumn(ctx context.Context, conn *sql.Conn, table, column, decl string) error {
	var name string
	err := conn.QueryRowContext(ctx,
		`SELECT name FROM sqlite_master WHERE type='table' AND name=?`, table,
	).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("checking table %s: %w", table, err)
	}

	rows, err := conn.QueryContext(ctx, fmt.Sprintf(`PRAGMA table_info("%s")`, table))
	if err != nil {
		return fmt.Errorf("table_info %s: %w", table, err)
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var n, typ string
		var notnull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &n, &typ, &notnull, &dflt, &pk); err != nil {
			return fmt.Errorf("scan table_info %s: %w", table, err)
		}
		if n == column {
			return nil
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterating table_info %s: %w", table, err)
	}

	if _, err := conn.ExecContext(ctx, fmt.Sprintf(`ALTER TABLE "%s" ADD COLUMN "%s" %s`, table, column, decl)); err != nil {
		// A concurrent Open() may have added the column between our
		// PRAGMA check and this ALTER. SQLite returns SQLITE_ERROR with
		// "duplicate column name", which busy_timeout does not retry.
		// The DB is now in the desired state regardless of who won.
		if strings.Contains(err.Error(), "duplicate column name") {
			return nil
		}
		return fmt.Errorf("add column %s.%s: %w", table, column, err)
	}
	return nil
}

// backfillColumns adds columns that newer binaries declare but that
// pre-existing databases (created before those columns were added) lack.
// Must run before the migrations slice so that subsequent CREATE INDEX
// statements referencing the column can succeed against the upgraded
// table. Idempotent: safe to call on fresh DBs (table-not-found short-
// circuit) and on already-current DBs (column-exists short-circuit).
//
// Table names are emitted bare (no safeName) — ensureColumn double-quotes
// them at SQL emit time and uses parameter binding for the sqlite_master
// lookup, so the values flow as Go string literals first and SQL
// identifiers second. Wrapping with safeName here would embed literal
// double-quote characters into the Go string and break compilation for
// any spec whose dependent-resource snake_cased name is a SQL reserved
// word.
func (s *Store) backfillColumns(ctx context.Context, conn *sql.Conn) error {
	for _, c := range []struct{ table, column, decl string }{
		{table: "accounts", column: "response_type", decl: "TEXT"},
		{table: "accounts", column: "access_level", decl: "TEXT"},
		{table: "accounts", column: "created_at", decl: "DATETIME"},
		{table: "accounts", column: "external_id", decl: "TEXT"},
		{table: "accounts", column: "organization_id", decl: "TEXT"},
		{table: "accounts", column: "status", decl: "TEXT"},
		{table: "accounts", column: "type", decl: "TEXT"},
		{table: "accounts", column: "updated_at", decl: "DATETIME"},
		{table: "capability_requests", column: "accounts_id", decl: "TEXT"},
		{table: "capability_requests", column: "parent_id", decl: "TEXT"},
		{table: "onboard", column: "accounts_id", decl: "TEXT"},
		{table: "simulate", column: "accounts_id", decl: "TEXT"},
		{table: "bridge", column: "response_type", decl: "TEXT"},
		{table: "charges", column: "response_type", decl: "TEXT"},
		{table: "charges_cancel", column: "charges_id", decl: "TEXT"},
		{table: "charges_hold", column: "charges_id", decl: "TEXT"},
		{table: "charges_release", column: "charges_id", decl: "TEXT"},
		{table: "charges_resubmit", column: "charges_id", decl: "TEXT"},
		{table: "charges_unmask", column: "charges_id", decl: "TEXT"},
		{table: "customers", column: "response_type", decl: "TEXT"},
		{table: "customers", column: "created_at", decl: "DATETIME"},
		{table: "customers", column: "email", decl: "TEXT"},
		{table: "customers", column: "external_id", decl: "TEXT"},
		{table: "customers", column: "name", decl: "TEXT"},
		{table: "customers", column: "phone", decl: "TEXT"},
		{table: "customers", column: "status", decl: "TEXT"},
		{table: "customers", column: "type", decl: "TEXT"},
		{table: "customers", column: "updated_at", decl: "DATETIME"},
		{table: "customers_refresh_review", column: "customers_id", decl: "TEXT"},
		{table: "customers_review", column: "customers_id", decl: "TEXT"},
		{table: "customers_unmasked", column: "customers_id", decl: "TEXT"},
		{table: "funding_event_payments", column: "currency", decl: "TEXT"},
		{table: "funding_event_payments", column: "external_id", decl: "TEXT"},
		{table: "funding_event_payments", column: "funding_amount", decl: "INTEGER"},
		{table: "funding_event_payments", column: "payment_amount", decl: "INTEGER"},
		{table: "funding_event_payments", column: "payment_date", decl: "DATETIME"},
		{table: "funding_event_payments", column: "payment_type", decl: "TEXT"},
		{table: "funding_event_payments", column: "reason", decl: "TEXT"},
		{table: "funding_event_payments", column: "status", decl: "TEXT"},
		{table: "funding_events", column: "response_type", decl: "TEXT"},
		{table: "funding_events", column: "amount", decl: "INTEGER"},
		{table: "funding_events", column: "created_at", decl: "DATETIME"},
		{table: "funding_events", column: "direction", decl: "TEXT"},
		{table: "funding_events", column: "event_type", decl: "TEXT"},
		{table: "funding_events", column: "payment_count", decl: "INTEGER"},
		{table: "funding_events", column: "status", decl: "TEXT"},
		{table: "funding_events", column: "trace_number", decl: "TEXT"},
		{table: "funding_events", column: "transfer_date", decl: "DATETIME"},
		{table: "funding_events", column: "updated_at", decl: "DATETIME"},
		{table: "linked_bank_accounts", column: "response_type", decl: "TEXT"},
		{table: "linked_bank_accounts", column: "account_id", decl: "TEXT"},
		{table: "linked_bank_accounts", column: "created_at", decl: "DATETIME"},
		{table: "linked_bank_accounts", column: "description", decl: "TEXT"},
		{table: "linked_bank_accounts", column: "platform_id", decl: "TEXT"},
		{table: "linked_bank_accounts", column: "status", decl: "TEXT"},
		{table: "linked_bank_accounts", column: "updated_at", decl: "DATETIME"},
		{table: "linked_bank_accounts_cancel", column: "linked_bank_accounts_id", decl: "TEXT"},
		{table: "linked_bank_accounts_unmask", column: "linked_bank_accounts_id", decl: "TEXT"},
		{table: "organizations", column: "response_type", decl: "TEXT"},
		{table: "organizations", column: "created_at", decl: "DATETIME"},
		{table: "organizations", column: "external_id", decl: "TEXT"},
		{table: "organizations", column: "name", decl: "TEXT"},
		{table: "organizations", column: "updated_at", decl: "DATETIME"},
		{table: "paykeys", column: "response_type", decl: "TEXT"},
		{table: "paykeys", column: "created_at", decl: "DATETIME"},
		{table: "paykeys", column: "customer_id", decl: "TEXT"},
		{table: "paykeys", column: "expires_at", decl: "DATETIME"},
		{table: "paykeys", column: "external_id", decl: "TEXT"},
		{table: "paykeys", column: "institution_name", decl: "TEXT"},
		{table: "paykeys", column: "label", decl: "TEXT"},
		{table: "paykeys", column: "paykey", decl: "TEXT"},
		{table: "paykeys", column: "source", decl: "TEXT"},
		{table: "paykeys", column: "status", decl: "TEXT"},
		{table: "paykeys", column: "unblock_eligible", decl: "INTEGER"},
		{table: "paykeys", column: "updated_at", decl: "DATETIME"},
		{table: "paykeys_cancel", column: "paykeys_id", decl: "TEXT"},
		{table: "refresh_balance", column: "paykeys_id", decl: "TEXT"},
		{table: "paykeys_refresh_review", column: "paykeys_id", decl: "TEXT"},
		{table: "reveal", column: "paykeys_id", decl: "TEXT"},
		{table: "paykeys_review", column: "paykeys_id", decl: "TEXT"},
		{table: "unblock", column: "paykeys_id", decl: "TEXT"},
		{table: "paykeys_unmasked", column: "paykeys_id", decl: "TEXT"},
		{table: "payments", column: "amount", decl: "INTEGER"},
		{table: "payments", column: "created_at", decl: "DATETIME"},
		{table: "payments", column: "currency", decl: "TEXT"},
		{table: "payments", column: "description", decl: "TEXT"},
		{table: "payments", column: "effective_at", decl: "DATETIME"},
		{table: "payments", column: "external_id", decl: "TEXT"},
		{table: "payments", column: "funding_id", decl: "TEXT"},
		{table: "payments", column: "paykey", decl: "TEXT"},
		{table: "payments", column: "payment_date", decl: "DATETIME"},
		{table: "payments", column: "payment_type", decl: "TEXT"},
		{table: "payments", column: "status", decl: "TEXT"},
		{table: "payments", column: "updated_at", decl: "DATETIME"},
		{table: "payouts", column: "response_type", decl: "TEXT"},
		{table: "payouts_cancel", column: "payouts_id", decl: "TEXT"},
		{table: "payouts_hold", column: "payouts_id", decl: "TEXT"},
		{table: "payouts_release", column: "payouts_id", decl: "TEXT"},
		{table: "payouts_resubmit", column: "payouts_id", decl: "TEXT"},
		{table: "payouts_unmask", column: "payouts_id", decl: "TEXT"},
		{table: "representatives", column: "response_type", decl: "TEXT"},
		{table: "representatives", column: "account_id", decl: "TEXT"},
		{table: "representatives", column: "created_at", decl: "DATETIME"},
		{table: "representatives", column: "dob", decl: "DATETIME"},
		{table: "representatives", column: "email", decl: "TEXT"},
		{table: "representatives", column: "external_id", decl: "TEXT"},
		{table: "representatives", column: "first_name", decl: "TEXT"},
		{table: "representatives", column: "last_name", decl: "TEXT"},
		{table: "representatives", column: "mobile_number", decl: "TEXT"},
		{table: "representatives", column: "name", decl: "TEXT"},
		{table: "representatives", column: "phone", decl: "TEXT"},
		{table: "representatives", column: "ssn_last4", decl: "TEXT"},
		{table: "representatives", column: "status", decl: "TEXT"},
		{table: "representatives", column: "updated_at", decl: "DATETIME"},
		{table: "representatives", column: "user_id", decl: "TEXT"},
		{table: "representatives_unmask", column: "representatives_id", decl: "TEXT"},
		{table: "sync_state", column: "last_cursor", decl: "TEXT"},
		{table: "sync_state", column: "last_synced_at", decl: "DATETIME"},
		{table: "sync_state", column: "total_count", decl: "INTEGER DEFAULT 0"},
		{table: "sync_state", column: "sync_status", decl: "TEXT NOT NULL DEFAULT ''"},
		{table: "sync_state", column: "status_reason", decl: "TEXT NOT NULL DEFAULT ''"},
		{table: "sync_state", column: "error_detail", decl: "TEXT NOT NULL DEFAULT ''"},
	} {
		if err := s.ensureColumn(ctx, conn, c.table, c.column, c.decl); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) migrate(ctx context.Context) error {
	// Share the lock's deadline across acquiring the connection, reading
	// user_version, and running the migration transaction so the total
	// Open budget stays bounded by migrationLockTimeout.
	deadline := time.Now().Add(migrationLockTimeout)

	var conn *sql.Conn
	if err := retryOnBusy(ctx, deadline, "acquiring migration connection", func() error {
		var err error
		conn, err = s.db.Conn(ctx)
		return err
	}); err != nil {
		return err
	}
	defer conn.Close()

	// Read user_version before the migration lock so an old binary
	// opening a newer-schema DB rejects immediately. WAL readers don't
	// normally block on writers, but the fresh-DB WAL-init race can BUSY
	// a SELECT — share the lock's deadline so total budget stays bounded.
	var current int
	if err := retryOnBusy(ctx, deadline, "reading schema version", func() error {
		return conn.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&current)
	}); err != nil {
		return err
	}
	if current > StoreSchemaVersion {
		return fmt.Errorf("database schema version %d is newer than supported version %d; upgrade the CLI binary or open an older database", current, StoreSchemaVersion)
	}

	migrations := []string{
		`CREATE TABLE IF NOT EXISTS resources (
			id TEXT NOT NULL,
			resource_type TEXT NOT NULL,
			data JSON NOT NULL,
			synced_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			updated_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			PRIMARY KEY (resource_type, id)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_resources_type ON resources(resource_type)`,
		`CREATE INDEX IF NOT EXISTS idx_resources_synced ON resources(synced_at)`,
		`CREATE TABLE IF NOT EXISTS sync_state (
			resource_type TEXT PRIMARY KEY,
			last_cursor TEXT,
			last_synced_at DATETIME,
			total_count INTEGER DEFAULT 0,
			sync_status TEXT NOT NULL DEFAULT '',
			status_reason TEXT NOT NULL DEFAULT '',
			error_detail TEXT NOT NULL DEFAULT ''
		)`,
		resourcesFTSCreateSQL,
		`CREATE TABLE IF NOT EXISTS "accounts" (
			"id" TEXT PRIMARY KEY,
			"data" JSON NOT NULL,
			"synced_at" DATETIME DEFAULT CURRENT_TIMESTAMP,
			"response_type" TEXT,
			"access_level" TEXT,
			"created_at" DATETIME,
			"external_id" TEXT,
			"organization_id" TEXT,
			"status" TEXT,
			"type" TEXT,
			"updated_at" DATETIME
		)`,
		`CREATE INDEX IF NOT EXISTS "idx_accounts_external_id" ON "accounts"("external_id")`,
		`CREATE INDEX IF NOT EXISTS "idx_accounts_organization_id" ON "accounts"("organization_id")`,
		`CREATE INDEX IF NOT EXISTS "idx_accounts_created_at" ON "accounts"("created_at")`,
		`CREATE INDEX IF NOT EXISTS "idx_accounts_updated_at" ON "accounts"("updated_at")`,
		`CREATE TABLE IF NOT EXISTS "capability_requests" (
			"id" TEXT PRIMARY KEY,
			"accounts_id" TEXT NOT NULL,
			"data" JSON NOT NULL,
			"synced_at" DATETIME DEFAULT CURRENT_TIMESTAMP,
			"parent_id" TEXT
		)`,
		`CREATE INDEX IF NOT EXISTS "idx_capability_requests_accounts_id" ON "capability_requests"("accounts_id")`,
		`CREATE INDEX IF NOT EXISTS "idx_capability_requests_parent_id" ON "capability_requests"("parent_id")`,
		`CREATE TABLE IF NOT EXISTS "onboard" (
			"id" TEXT PRIMARY KEY,
			"accounts_id" TEXT NOT NULL,
			"data" JSON NOT NULL,
			"synced_at" DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS "idx_onboard_accounts_id" ON "onboard"("accounts_id")`,
		`CREATE TABLE IF NOT EXISTS "simulate" (
			"id" TEXT PRIMARY KEY,
			"accounts_id" TEXT NOT NULL,
			"data" JSON NOT NULL,
			"synced_at" DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS "idx_simulate_accounts_id" ON "simulate"("accounts_id")`,
		`CREATE TABLE IF NOT EXISTS "bridge" (
			"id" TEXT PRIMARY KEY,
			"data" JSON NOT NULL,
			"synced_at" DATETIME DEFAULT CURRENT_TIMESTAMP,
			"response_type" TEXT
		)`,
		`CREATE TABLE IF NOT EXISTS "charges" (
			"id" TEXT PRIMARY KEY,
			"data" JSON NOT NULL,
			"synced_at" DATETIME DEFAULT CURRENT_TIMESTAMP,
			"response_type" TEXT
		)`,
		`CREATE TABLE IF NOT EXISTS "charges_cancel" (
			"id" TEXT PRIMARY KEY,
			"charges_id" TEXT NOT NULL,
			"data" JSON NOT NULL,
			"synced_at" DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS "idx_charges_cancel_charges_id" ON "charges_cancel"("charges_id")`,
		`CREATE TABLE IF NOT EXISTS "charges_hold" (
			"id" TEXT PRIMARY KEY,
			"charges_id" TEXT NOT NULL,
			"data" JSON NOT NULL,
			"synced_at" DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS "idx_charges_hold_charges_id" ON "charges_hold"("charges_id")`,
		`CREATE TABLE IF NOT EXISTS "charges_release" (
			"id" TEXT PRIMARY KEY,
			"charges_id" TEXT NOT NULL,
			"data" JSON NOT NULL,
			"synced_at" DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS "idx_charges_release_charges_id" ON "charges_release"("charges_id")`,
		`CREATE TABLE IF NOT EXISTS "charges_resubmit" (
			"id" TEXT PRIMARY KEY,
			"charges_id" TEXT NOT NULL,
			"data" JSON NOT NULL,
			"synced_at" DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS "idx_charges_resubmit_charges_id" ON "charges_resubmit"("charges_id")`,
		`CREATE TABLE IF NOT EXISTS "charges_unmask" (
			"id" TEXT PRIMARY KEY,
			"charges_id" TEXT NOT NULL,
			"data" JSON NOT NULL,
			"synced_at" DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS "idx_charges_unmask_charges_id" ON "charges_unmask"("charges_id")`,
		`CREATE TABLE IF NOT EXISTS "customers" (
			"id" TEXT PRIMARY KEY,
			"data" JSON NOT NULL,
			"synced_at" DATETIME DEFAULT CURRENT_TIMESTAMP,
			"response_type" TEXT,
			"created_at" DATETIME,
			"email" TEXT,
			"external_id" TEXT,
			"name" TEXT,
			"phone" TEXT,
			"status" TEXT,
			"type" TEXT,
			"updated_at" DATETIME
		)`,
		`CREATE INDEX IF NOT EXISTS "idx_customers_external_id" ON "customers"("external_id")`,
		`CREATE INDEX IF NOT EXISTS "idx_customers_created_at" ON "customers"("created_at")`,
		`CREATE INDEX IF NOT EXISTS "idx_customers_updated_at" ON "customers"("updated_at")`,
		`CREATE TABLE IF NOT EXISTS "customers_refresh_review" (
			"id" TEXT PRIMARY KEY,
			"customers_id" TEXT NOT NULL,
			"data" JSON NOT NULL,
			"synced_at" DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS "idx_customers_refresh_review_customers_id" ON "customers_refresh_review"("customers_id")`,
		`CREATE TABLE IF NOT EXISTS "customers_review" (
			"id" TEXT PRIMARY KEY,
			"customers_id" TEXT NOT NULL,
			"data" JSON NOT NULL,
			"synced_at" DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS "idx_customers_review_customers_id" ON "customers_review"("customers_id")`,
		`CREATE TABLE IF NOT EXISTS "customers_unmasked" (
			"id" TEXT PRIMARY KEY,
			"customers_id" TEXT NOT NULL,
			"data" JSON NOT NULL,
			"synced_at" DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS "idx_customers_unmasked_customers_id" ON "customers_unmasked"("customers_id")`,
		`CREATE TABLE IF NOT EXISTS "funding_event_payments" (
			"id" TEXT PRIMARY KEY,
			"data" JSON NOT NULL,
			"synced_at" DATETIME DEFAULT CURRENT_TIMESTAMP,
			"currency" TEXT,
			"external_id" TEXT,
			"funding_amount" INTEGER,
			"payment_amount" INTEGER,
			"payment_date" DATETIME,
			"payment_type" TEXT,
			"reason" TEXT,
			"status" TEXT
		)`,
		`CREATE INDEX IF NOT EXISTS "idx_funding_event_payments_external_id" ON "funding_event_payments"("external_id")`,
		`CREATE TABLE IF NOT EXISTS "funding_events" (
			"id" TEXT PRIMARY KEY,
			"data" JSON NOT NULL,
			"synced_at" DATETIME DEFAULT CURRENT_TIMESTAMP,
			"response_type" TEXT,
			"amount" INTEGER,
			"created_at" DATETIME,
			"direction" TEXT,
			"event_type" TEXT,
			"payment_count" INTEGER,
			"status" TEXT,
			"trace_number" TEXT,
			"transfer_date" DATETIME,
			"updated_at" DATETIME
		)`,
		`CREATE INDEX IF NOT EXISTS "idx_funding_events_created_at" ON "funding_events"("created_at")`,
		`CREATE INDEX IF NOT EXISTS "idx_funding_events_updated_at" ON "funding_events"("updated_at")`,
		`CREATE TABLE IF NOT EXISTS "linked_bank_accounts" (
			"id" TEXT PRIMARY KEY,
			"data" JSON NOT NULL,
			"synced_at" DATETIME DEFAULT CURRENT_TIMESTAMP,
			"response_type" TEXT,
			"account_id" TEXT,
			"created_at" DATETIME,
			"description" TEXT,
			"platform_id" TEXT,
			"status" TEXT,
			"updated_at" DATETIME
		)`,
		`CREATE INDEX IF NOT EXISTS "idx_linked_bank_accounts_account_id" ON "linked_bank_accounts"("account_id")`,
		`CREATE INDEX IF NOT EXISTS "idx_linked_bank_accounts_platform_id" ON "linked_bank_accounts"("platform_id")`,
		`CREATE INDEX IF NOT EXISTS "idx_linked_bank_accounts_created_at" ON "linked_bank_accounts"("created_at")`,
		`CREATE INDEX IF NOT EXISTS "idx_linked_bank_accounts_updated_at" ON "linked_bank_accounts"("updated_at")`,
		`CREATE TABLE IF NOT EXISTS "linked_bank_accounts_cancel" (
			"id" TEXT PRIMARY KEY,
			"linked_bank_accounts_id" TEXT NOT NULL,
			"data" JSON NOT NULL,
			"synced_at" DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS "idx_linked_bank_accounts_cancel_linked_bank_accounts_id" ON "linked_bank_accounts_cancel"("linked_bank_accounts_id")`,
		`CREATE TABLE IF NOT EXISTS "linked_bank_accounts_unmask" (
			"id" TEXT PRIMARY KEY,
			"linked_bank_accounts_id" TEXT NOT NULL,
			"data" JSON NOT NULL,
			"synced_at" DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS "idx_linked_bank_accounts_unmask_linked_bank_accounts_id" ON "linked_bank_accounts_unmask"("linked_bank_accounts_id")`,
		`CREATE TABLE IF NOT EXISTS "organizations" (
			"id" TEXT PRIMARY KEY,
			"data" JSON NOT NULL,
			"synced_at" DATETIME DEFAULT CURRENT_TIMESTAMP,
			"response_type" TEXT,
			"created_at" DATETIME,
			"external_id" TEXT,
			"name" TEXT,
			"updated_at" DATETIME
		)`,
		`CREATE INDEX IF NOT EXISTS "idx_organizations_external_id" ON "organizations"("external_id")`,
		`CREATE INDEX IF NOT EXISTS "idx_organizations_created_at" ON "organizations"("created_at")`,
		`CREATE INDEX IF NOT EXISTS "idx_organizations_updated_at" ON "organizations"("updated_at")`,
		`CREATE TABLE IF NOT EXISTS "paykeys" (
			"id" TEXT PRIMARY KEY,
			"data" JSON NOT NULL,
			"synced_at" DATETIME DEFAULT CURRENT_TIMESTAMP,
			"response_type" TEXT,
			"created_at" DATETIME,
			"customer_id" TEXT,
			"expires_at" DATETIME,
			"external_id" TEXT,
			"institution_name" TEXT,
			"label" TEXT,
			"paykey" TEXT,
			"source" TEXT,
			"status" TEXT,
			"unblock_eligible" INTEGER,
			"updated_at" DATETIME
		)`,
		`CREATE INDEX IF NOT EXISTS "idx_paykeys_customer_id" ON "paykeys"("customer_id")`,
		`CREATE INDEX IF NOT EXISTS "idx_paykeys_external_id" ON "paykeys"("external_id")`,
		`CREATE INDEX IF NOT EXISTS "idx_paykeys_created_at" ON "paykeys"("created_at")`,
		`CREATE INDEX IF NOT EXISTS "idx_paykeys_updated_at" ON "paykeys"("updated_at")`,
		`CREATE TABLE IF NOT EXISTS "paykeys_cancel" (
			"id" TEXT PRIMARY KEY,
			"paykeys_id" TEXT NOT NULL,
			"data" JSON NOT NULL,
			"synced_at" DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS "idx_paykeys_cancel_paykeys_id" ON "paykeys_cancel"("paykeys_id")`,
		`CREATE TABLE IF NOT EXISTS "refresh_balance" (
			"id" TEXT PRIMARY KEY,
			"paykeys_id" TEXT NOT NULL,
			"data" JSON NOT NULL,
			"synced_at" DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS "idx_refresh_balance_paykeys_id" ON "refresh_balance"("paykeys_id")`,
		`CREATE TABLE IF NOT EXISTS "paykeys_refresh_review" (
			"id" TEXT PRIMARY KEY,
			"paykeys_id" TEXT NOT NULL,
			"data" JSON NOT NULL,
			"synced_at" DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS "idx_paykeys_refresh_review_paykeys_id" ON "paykeys_refresh_review"("paykeys_id")`,
		`CREATE TABLE IF NOT EXISTS "reveal" (
			"id" TEXT PRIMARY KEY,
			"paykeys_id" TEXT NOT NULL,
			"data" JSON NOT NULL,
			"synced_at" DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS "idx_reveal_paykeys_id" ON "reveal"("paykeys_id")`,
		`CREATE TABLE IF NOT EXISTS "paykeys_review" (
			"id" TEXT PRIMARY KEY,
			"paykeys_id" TEXT NOT NULL,
			"data" JSON NOT NULL,
			"synced_at" DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS "idx_paykeys_review_paykeys_id" ON "paykeys_review"("paykeys_id")`,
		`CREATE TABLE IF NOT EXISTS "unblock" (
			"id" TEXT PRIMARY KEY,
			"paykeys_id" TEXT NOT NULL,
			"data" JSON NOT NULL,
			"synced_at" DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS "idx_unblock_paykeys_id" ON "unblock"("paykeys_id")`,
		`CREATE TABLE IF NOT EXISTS "paykeys_unmasked" (
			"id" TEXT PRIMARY KEY,
			"paykeys_id" TEXT NOT NULL,
			"data" JSON NOT NULL,
			"synced_at" DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS "idx_paykeys_unmasked_paykeys_id" ON "paykeys_unmasked"("paykeys_id")`,
		`CREATE TABLE IF NOT EXISTS "payments" (
			"id" TEXT PRIMARY KEY,
			"data" JSON NOT NULL,
			"synced_at" DATETIME DEFAULT CURRENT_TIMESTAMP,
			"amount" INTEGER,
			"created_at" DATETIME,
			"currency" TEXT,
			"description" TEXT,
			"effective_at" DATETIME,
			"external_id" TEXT,
			"funding_id" TEXT,
			"paykey" TEXT,
			"payment_date" DATETIME,
			"payment_type" TEXT,
			"status" TEXT,
			"updated_at" DATETIME
		)`,
		`CREATE INDEX IF NOT EXISTS "idx_payments_external_id" ON "payments"("external_id")`,
		`CREATE INDEX IF NOT EXISTS "idx_payments_funding_id" ON "payments"("funding_id")`,
		`CREATE INDEX IF NOT EXISTS "idx_payments_created_at" ON "payments"("created_at")`,
		`CREATE INDEX IF NOT EXISTS "idx_payments_updated_at" ON "payments"("updated_at")`,
		`CREATE TABLE IF NOT EXISTS "payouts" (
			"id" TEXT PRIMARY KEY,
			"data" JSON NOT NULL,
			"synced_at" DATETIME DEFAULT CURRENT_TIMESTAMP,
			"response_type" TEXT
		)`,
		`CREATE TABLE IF NOT EXISTS "payouts_cancel" (
			"id" TEXT PRIMARY KEY,
			"payouts_id" TEXT NOT NULL,
			"data" JSON NOT NULL,
			"synced_at" DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS "idx_payouts_cancel_payouts_id" ON "payouts_cancel"("payouts_id")`,
		`CREATE TABLE IF NOT EXISTS "payouts_hold" (
			"id" TEXT PRIMARY KEY,
			"payouts_id" TEXT NOT NULL,
			"data" JSON NOT NULL,
			"synced_at" DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS "idx_payouts_hold_payouts_id" ON "payouts_hold"("payouts_id")`,
		`CREATE TABLE IF NOT EXISTS "payouts_release" (
			"id" TEXT PRIMARY KEY,
			"payouts_id" TEXT NOT NULL,
			"data" JSON NOT NULL,
			"synced_at" DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS "idx_payouts_release_payouts_id" ON "payouts_release"("payouts_id")`,
		`CREATE TABLE IF NOT EXISTS "payouts_resubmit" (
			"id" TEXT PRIMARY KEY,
			"payouts_id" TEXT NOT NULL,
			"data" JSON NOT NULL,
			"synced_at" DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS "idx_payouts_resubmit_payouts_id" ON "payouts_resubmit"("payouts_id")`,
		`CREATE TABLE IF NOT EXISTS "payouts_unmask" (
			"id" TEXT PRIMARY KEY,
			"payouts_id" TEXT NOT NULL,
			"data" JSON NOT NULL,
			"synced_at" DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS "idx_payouts_unmask_payouts_id" ON "payouts_unmask"("payouts_id")`,
		`CREATE TABLE IF NOT EXISTS "representatives" (
			"id" TEXT PRIMARY KEY,
			"data" JSON NOT NULL,
			"synced_at" DATETIME DEFAULT CURRENT_TIMESTAMP,
			"response_type" TEXT,
			"account_id" TEXT,
			"created_at" DATETIME,
			"dob" DATETIME,
			"email" TEXT,
			"external_id" TEXT,
			"first_name" TEXT,
			"last_name" TEXT,
			"mobile_number" TEXT,
			"name" TEXT,
			"phone" TEXT,
			"ssn_last4" TEXT,
			"status" TEXT,
			"updated_at" DATETIME,
			"user_id" TEXT
		)`,
		`CREATE INDEX IF NOT EXISTS "idx_representatives_account_id" ON "representatives"("account_id")`,
		`CREATE INDEX IF NOT EXISTS "idx_representatives_external_id" ON "representatives"("external_id")`,
		`CREATE INDEX IF NOT EXISTS "idx_representatives_user_id" ON "representatives"("user_id")`,
		`CREATE INDEX IF NOT EXISTS "idx_representatives_created_at" ON "representatives"("created_at")`,
		`CREATE INDEX IF NOT EXISTS "idx_representatives_updated_at" ON "representatives"("updated_at")`,
		`CREATE TABLE IF NOT EXISTS "representatives_unmask" (
			"id" TEXT PRIMARY KEY,
			"representatives_id" TEXT NOT NULL,
			"data" JSON NOT NULL,
			"synced_at" DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS "idx_representatives_unmask_representatives_id" ON "representatives_unmask"("representatives_id")`,
	}

	// Run every migration — including the column backfill and the
	// schema-version stamp — inside a single BEGIN IMMEDIATE transaction
	// pinned to one connection. IMMEDIATE acquires SQLite's RESERVED lock
	// at BEGIN time so concurrent migrators serialize on it instead of
	// racing per-statement and tripping SQLITE_BUSY despite busy_timeout.
	// modernc.org/sqlite's busy_timeout does not always cover write-write
	// contention at BEGIN/COMMIT time, so we retry both explicitly on
	// SQLITE_BUSY for up to migrationLockTimeout.
	return withMigrationLock(ctx, conn, deadline, func() error {
		// Re-read user_version inside the lock. This is load-bearing,
		// not paranoid: between the pre-lock read above and our
		// successful BEGIN IMMEDIATE, a newer-binary peer may have
		// committed a higher version stamp. Without this re-read, an
		// older binary (smaller StoreSchemaVersion) would proceed to
		// stamp its own lower version at the end of the closure,
		// silently downgrading user_version on a schema that's already
		// at the newer level. Future maintainers: leave this read in.
		var current int
		if err := conn.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&current); err != nil {
			return fmt.Errorf("reading schema version: %w", err)
		}
		if current > StoreSchemaVersion {
			return fmt.Errorf("database schema version %d is newer than supported version %d; upgrade the CLI binary or open an older database", current, StoreSchemaVersion)
		}

		if current < 2 {
			if err := s.migrateResourcesCompositeKey(ctx, conn); err != nil {
				return fmt.Errorf("migrating resources composite key: %w", err)
			}
		}

		if err := s.backfillColumns(ctx, conn); err != nil {
			return fmt.Errorf("backfilling columns: %w", err)
		}
		for _, m := range migrations {
			if _, err := conn.ExecContext(ctx, m); err != nil {
				return fmt.Errorf("migration failed: %w", err)
			}
		}
		if err := migrateScopeColumns(ctx, conn); err != nil {
			return fmt.Errorf("migrating local store scope: %w", err)
		}
		if current < 4 {
			if err := migrateMisroutedCapabilityRequests(ctx, conn); err != nil {
				return fmt.Errorf("migrating misrouted capability requests: %w", err)
			}
		}
		// Stamp the schema version. On a fresh DB this writes the current
		// StoreSchemaVersion; on an already-stamped DB this is a no-op
		// write of the same value.
		// An older DB with user_version = 0 and pre-existing tables gets
		// stamped here after any version-gated rewrites and idempotent
		// CREATE TABLE IF NOT EXISTS statements have completed.
		if _, err := conn.ExecContext(ctx, fmt.Sprintf(`PRAGMA user_version = %d`, StoreSchemaVersion)); err != nil {
			return fmt.Errorf("stamp user_version: %w", err)
		}
		return nil
	})
}

func (s *Store) migrateResourcesCompositeKey(ctx context.Context, conn *sql.Conn) error {
	exists, err := tableExists(ctx, conn, "resources")
	if err != nil {
		return err
	}
	if !exists {
		return nil
	}

	composite, err := resourcesTableHasCompositeKey(ctx, conn)
	if err != nil {
		return err
	}
	if !composite {
		if _, err := conn.ExecContext(ctx, `CREATE TABLE resources_v2 (
			id TEXT NOT NULL,
			resource_type TEXT NOT NULL,
			data JSON NOT NULL,
			synced_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			updated_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			PRIMARY KEY (resource_type, id)
		)`); err != nil {
			return fmt.Errorf("creating resources_v2: %w", err)
		}
		if _, err := conn.ExecContext(ctx, `INSERT INTO resources_v2 (id, resource_type, data, synced_at, updated_at)
			SELECT id, resource_type, data, synced_at, updated_at FROM resources`); err != nil {
			return fmt.Errorf("copying resources rows: %w", err)
		}
		if _, err := conn.ExecContext(ctx, `DROP TABLE resources`); err != nil {
			return fmt.Errorf("dropping old resources table: %w", err)
		}
		if _, err := conn.ExecContext(ctx, `ALTER TABLE resources_v2 RENAME TO resources`); err != nil {
			return fmt.Errorf("renaming resources_v2: %w", err)
		}
	}

	// Always rebuild FTS during the v2 transition. The resources table may
	// already have the composite key, but v1 FTS rowids were scoped by id
	// alone and must be replaced with resource_type + id rowids.
	if _, err := conn.ExecContext(ctx, `DROP TABLE IF EXISTS resources_fts`); err != nil {
		return fmt.Errorf("dropping resources_fts: %w", err)
	}
	if _, err := conn.ExecContext(ctx, resourcesFTSCreateSQL); err != nil {
		return fmt.Errorf("creating resources_fts: %w", err)
	}
	if err := rebuildResourcesFTS(ctx, conn); err != nil {
		return fmt.Errorf("rebuilding resources_fts: %w", err)
	}
	return nil
}

func tableExists(ctx context.Context, conn *sql.Conn, name string) (bool, error) {
	var count int
	if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, name).Scan(&count); err != nil {
		return false, fmt.Errorf("checking table %s: %w", name, err)
	}
	return count > 0, nil
}

func resourcesTableHasCompositeKey(ctx context.Context, conn *sql.Conn) (bool, error) {
	rows, err := conn.QueryContext(ctx, `PRAGMA table_info(resources)`)
	if err != nil {
		return false, fmt.Errorf("reading resources table info: %w", err)
	}
	defer rows.Close()

	pk := map[string]int{}
	for rows.Next() {
		var cid int
		var name, typ string
		var notnull, pkOrder int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pkOrder); err != nil {
			return false, fmt.Errorf("scanning resources table info: %w", err)
		}
		pk[name] = pkOrder
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("reading resources table info rows: %w", err)
	}
	return pk["resource_type"] == 1 && pk["id"] == 2, nil
}

func rebuildResourcesFTS(ctx context.Context, conn *sql.Conn) error {
	rows, err := conn.QueryContext(ctx, `SELECT id, resource_type, data FROM resources`)
	if err != nil {
		return fmt.Errorf("querying resources: %w", err)
	}

	type resourceRow struct {
		id           string
		resourceType string
		data         string
	}
	var resources []resourceRow
	for rows.Next() {
		var r resourceRow
		if err := rows.Scan(&r.id, &r.resourceType, &r.data); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scanning resource: %w", err)
		}
		resources = append(resources, r)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("reading resource rows: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("closing resource rows: %w", err)
	}

	for _, r := range resources {
		if _, err := conn.ExecContext(ctx,
			`INSERT INTO resources_fts (rowid, id, resource_type, content) VALUES (?, ?, ?, ?)`,
			ftsRowID(r.resourceType, r.id), r.id, r.resourceType, r.data,
		); err != nil {
			return fmt.Errorf("indexing resource %s/%s: %w", r.resourceType, r.id, err)
		}
	}
	return nil
}

// scopeColumns lead every scoped table's primary key. Rows that existed
// before scoping keep empty values, which no Store can open, so they stay
// in the file but hidden until a resync writes them under a real scope.
var scopeColumns = []string{"scope_environment", "scope_account"}

// migrateScopeColumns rebuilds every data table that lacks scope columns
// with (scope_environment, scope_account, <original key>) as its primary
// key, copying rows in place, then rebuilds the FTS index with the scope.
// It is idempotent per table, so fresh databases (created in the legacy
// shape by the migrations slice) and upgraded ones take the same path.
func migrateScopeColumns(ctx context.Context, conn *sql.Conn) error {
	rows, err := conn.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' AND name NOT LIKE 'resources_fts%' ORDER BY name`)
	if err != nil {
		return fmt.Errorf("listing tables: %w", err)
	}
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			_ = rows.Close()
			return err
		}
		tables = append(tables, name)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("listing tables: %w", err)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, table := range tables {
		columns, err := tableColumns(ctx, conn, "main", table)
		if err != nil {
			return err
		}
		if hasScopeColumns(columns) {
			continue
		}
		if err := rebuildTableWithScope(ctx, conn, table, columns); err != nil {
			return fmt.Errorf("scoping %s: %w", table, err)
		}
	}

	ftsColumns, err := tableColumns(ctx, conn, "main", "resources_fts")
	if err != nil {
		return err
	}
	if hasScopeColumns(ftsColumns) {
		return nil
	}
	for _, stmt := range []string{`DROP TABLE IF EXISTS resources_fts`, resourcesFTSScopedCreateSQL} {
		if _, err := conn.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("recreating resources_fts: %w", err)
		}
	}
	resourceRows, err := conn.QueryContext(ctx, `SELECT scope_environment, scope_account, resource_type, id, data FROM resources`)
	if err != nil {
		return fmt.Errorf("reading resources for resources_fts: %w", err)
	}
	type indexedRow struct {
		scope                  Scope
		resourceType, id, data string
	}
	var indexed []indexedRow
	for resourceRows.Next() {
		var r indexedRow
		if err := resourceRows.Scan(&r.scope.Environment, &r.scope.Account, &r.resourceType, &r.id, &r.data); err != nil {
			_ = resourceRows.Close()
			return err
		}
		indexed = append(indexed, r)
	}
	if err := resourceRows.Err(); err != nil {
		_ = resourceRows.Close()
		return fmt.Errorf("reading resources for resources_fts: %w", err)
	}
	if err := resourceRows.Close(); err != nil {
		return err
	}
	for _, r := range indexed {
		if err := indexScopedResource(ctx, conn, r.scope, r.resourceType, r.id, r.data); err != nil {
			return fmt.Errorf("rebuilding resources_fts: %w", err)
		}
	}
	return nil
}

const (
	misroutedCapabilityHead = `CASE
		WHEN NOT json_valid(data) THEN 0
		ELSE (CASE WHEN json_type(data, '$.type') IS NULL THEN data ->> '$.Type' ELSE data ->> '$.type' END) = `
	misroutedCapabilityTail = `
			AND json_type(data, '$.paykey') IS NULL
			AND json_type(data, '$.amount') IS NULL
			AND json_type(data, '$.payment_date') IS NULL
	END`
	misroutedResourcesPredicate = misroutedCapabilityHead + `resource_type` + misroutedCapabilityTail
	misroutedChargesPredicate   = misroutedCapabilityHead + `'charges'` + misroutedCapabilityTail
	misroutedPayoutsPredicate   = misroutedCapabilityHead + `'payouts'` + misroutedCapabilityTail
)

func deleteFTSRows(ctx context.Context, q interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, scope Scope, resourceType, id string) error {
	_, err := q.ExecContext(ctx, `DELETE FROM resources_fts WHERE rowid IN (
		SELECT rowid FROM resources_fts WHERE scope_environment = ? AND scope_account = ? AND resource_type = ? AND id = ?
	)`, scope.Environment, scope.Account, resourceType, id)
	return err
}

// migrateMisroutedCapabilityRequests repairs pre-upgrade databases where sync's
// removed discriminator dispatcher wrote type=charges/payouts capability
// requests into the charges and payouts payment tables.
func migrateMisroutedCapabilityRequests(ctx context.Context, conn *sql.Conn) error {
	// Restore missing generic projections first so typed-only requests take
	// exactly the same winner selection and indexing path as other requests.
	const restore = `INSERT INTO resources
		(scope_environment, scope_account, resource_type, id, data, synced_at, updated_at)
		SELECT scope_environment, scope_account, ?, id, data, synced_at, synced_at FROM `
	const keepExisting = ` ON CONFLICT(scope_environment, scope_account, resource_type, id) DO NOTHING`
	for _, source := range []struct{ table, query string }{
		{"charges", restore + `charges WHERE ` + misroutedChargesPredicate + keepExisting},
		{"payouts", restore + `payouts WHERE ` + misroutedPayoutsPredicate + keepExisting},
	} {
		if _, err := conn.ExecContext(ctx, source.query, source.table); err != nil {
			return fmt.Errorf("restoring typed-only requests from %s: %w", source.table, err)
		}
	}

	rows, err := conn.QueryContext(ctx, `
		SELECT scope_environment, scope_account, resource_type, id, data, synced_at, updated_at
		FROM resources
		WHERE resource_type IN ('charges', 'payouts') AND `+misroutedResourcesPredicate+`
		ORDER BY scope_environment, scope_account, resource_type, id`)
	if err != nil {
		return fmt.Errorf("reading misrouted capability requests: %w", err)
	}
	type misroutedRow struct {
		scope        Scope
		resourceType string
		id           string
		data         string
		syncedAt     any
		updatedAt    any
	}
	var misrouted []misroutedRow
	for rows.Next() {
		var r misroutedRow
		if err := rows.Scan(&r.scope.Environment, &r.scope.Account, &r.resourceType, &r.id, &r.data, &r.syncedAt, &r.updatedAt); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scanning misrouted capability request: %w", err)
		}
		misrouted = append(misrouted, r)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterating misrouted capability requests: %w", err)
	}
	if err := rows.Close(); err != nil {
		return err
	}

	for _, r := range misrouted {
		misroutedTime := effectiveResourceTime(r.updatedAt, r.syncedAt)
		existing, err := conn.QueryContext(ctx, `SELECT updated_at, synced_at FROM resources
			WHERE scope_environment = ? AND scope_account = ? AND id = ?
			AND resource_type IN ('capability_requests', 'capability-requests') AND json_valid(data)`,
			r.scope.Environment, r.scope.Account, r.id)
		if err != nil {
			return err
		}
		shouldPromote := true
		for existing.Next() {
			var updated, synced any
			if err := existing.Scan(&updated, &synced); err != nil {
				_ = existing.Close()
				return err
			}
			t := effectiveResourceTime(updated, synced)
			if t.IsZero() || !misroutedTime.After(t) {
				shouldPromote = false
			}
		}
		if err := existing.Err(); err != nil {
			_ = existing.Close()
			return err
		}
		if err := existing.Close(); err != nil {
			return err
		}

		if shouldPromote {
			var obj map[string]any
			if err := json.Unmarshal([]byte(r.data), &obj); err != nil {
				return fmt.Errorf("unmarshaling misrouted capability request %s: %w", r.id, err)
			}
			normalized, err := normalizeCapabilityRequest(ctx, conn, obj, json.RawMessage(r.data))
			if err != nil {
				return fmt.Errorf("normalizing misrouted capability request %s: %w", r.id, err)
			}
			if _, err := conn.ExecContext(ctx, `
				INSERT INTO resources (scope_environment, scope_account, id, resource_type, data, synced_at, updated_at)
				VALUES (?, ?, ?, 'capability_requests', ?, ?, ?)
				ON CONFLICT(scope_environment, scope_account, resource_type, id) DO UPDATE SET
					data = excluded.data,
					synced_at = excluded.synced_at,
					updated_at = excluded.updated_at`,
				r.scope.Environment, r.scope.Account, r.id, string(normalized), r.syncedAt, r.updatedAt,
			); err != nil {
				return fmt.Errorf("upserting migrated capability request %s: %w", r.id, err)
			}
			if err := indexScopedResource(ctx, conn, r.scope, "capability_requests", r.id, string(normalized)); err != nil {
				return fmt.Errorf("indexing migrated capability request %s: %w", r.id, err)
			}
			if owner, _ := obj["accounts_id"].(string); owner != "" {
				if _, err := conn.ExecContext(ctx, `
					INSERT INTO "capability_requests" ("scope_environment", "scope_account", "id", "accounts_id", "data", "synced_at", "parent_id")
					VALUES (?, ?, ?, ?, ?, ?, ?)
					ON CONFLICT("scope_environment", "scope_account", "id") DO UPDATE SET
						"accounts_id" = excluded."accounts_id",
						"data" = excluded."data",
						"synced_at" = excluded."synced_at",
						"parent_id" = excluded."parent_id"`,
					r.scope.Environment, r.scope.Account, r.id, owner, string(normalized), r.syncedAt, lookupFieldValue(obj, "parent_id"),
				); err != nil {
					return fmt.Errorf("upserting typed capability request %s: %w", r.id, err)
				}
			} else if _, err := conn.ExecContext(ctx, `DELETE FROM capability_requests
				WHERE scope_environment = ? AND scope_account = ? AND id = ?`, r.scope.Environment, r.scope.Account, r.id); err != nil {
				return fmt.Errorf("removing superseded typed capability request %s: %w", r.id, err)
			}
		}

		if err := deleteFTSRows(ctx, conn, r.scope, r.resourceType, r.id); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx,
			`DELETE FROM resources WHERE scope_environment = ? AND scope_account = ? AND resource_type = ? AND id = ?`,
			r.scope.Environment, r.scope.Account, r.resourceType, r.id,
		); err != nil {
			return fmt.Errorf("deleting misrouted capability request %s/%s: %w", r.resourceType, r.id, err)
		}
	}

	for _, stmt := range []struct {
		table string
		query string
	}{
		{"charges", `DELETE FROM "charges" WHERE ` + misroutedChargesPredicate},
		{"payouts", `DELETE FROM "payouts" WHERE ` + misroutedPayoutsPredicate},
	} {
		if _, err := conn.ExecContext(ctx, stmt.query); err != nil {
			return fmt.Errorf("cleaning misrouted capability requests from %s: %w", stmt.table, err)
		}
	}
	return nil
}

// scopedFTSRowID is the preferred (not necessarily unique) index slot.
func scopedFTSRowID(scope Scope, resourceType, id string) int64 {
	return ftsRowID(scope.Environment+"\x00"+scope.Account+"\x00"+resourceType, id)
}

type tableColumn struct {
	name, declType, defaultValue string
	notNull                      bool
	pkOrder                      int
}

func tableColumns(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, schema, table string) ([]tableColumn, error) {
	rows, err := q.QueryContext(ctx, `SELECT name, type, "notnull", dflt_value, pk FROM pragma_table_info(?, ?) ORDER BY cid`, table, schema)
	if err != nil {
		return nil, fmt.Errorf("reading %s.%s columns: %w", schema, table, err)
	}
	defer rows.Close()
	var columns []tableColumn
	for rows.Next() {
		var c tableColumn
		var dflt sql.NullString
		if err := rows.Scan(&c.name, &c.declType, &c.notNull, &dflt, &c.pkOrder); err != nil {
			return nil, err
		}
		c.defaultValue = dflt.String
		columns = append(columns, c)
	}
	return columns, rows.Err()
}

func hasScopeColumns(columns []tableColumn) bool {
	for _, c := range columns {
		if c.name == scopeColumns[0] {
			return true
		}
	}
	return false
}

func quoteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

func rebuildTableWithScope(ctx context.Context, conn *sql.Conn, table string, columns []tableColumn) error {
	indexRows, err := conn.QueryContext(ctx, `SELECT sql FROM sqlite_master WHERE type = 'index' AND tbl_name = ? AND sql IS NOT NULL`, table)
	if err != nil {
		return err
	}
	var indexes []string
	for indexRows.Next() {
		var ddl string
		if err := indexRows.Scan(&ddl); err != nil {
			_ = indexRows.Close()
			return err
		}
		indexes = append(indexes, ddl)
	}
	if err := indexRows.Err(); err != nil {
		_ = indexRows.Close()
		return err
	}
	if err := indexRows.Close(); err != nil {
		return err
	}

	defs := []string{`"scope_environment" TEXT NOT NULL DEFAULT ''`, `"scope_account" TEXT NOT NULL DEFAULT ''`}
	names := make([]string, 0, len(columns))
	key := []string{quoteIdent(scopeColumns[0]), quoteIdent(scopeColumns[1])}
	pk := make([]string, len(columns)+1)
	for _, c := range columns {
		def := quoteIdent(c.name) + " " + c.declType
		if c.notNull {
			def += " NOT NULL"
		}
		if c.defaultValue != "" {
			def += " DEFAULT " + c.defaultValue
		}
		defs = append(defs, def)
		names = append(names, quoteIdent(c.name))
		if c.pkOrder > 0 {
			pk[c.pkOrder] = quoteIdent(c.name)
		}
	}
	for _, name := range pk {
		if name != "" {
			key = append(key, name)
		}
	}
	defs = append(defs, "PRIMARY KEY ("+strings.Join(key, ", ")+")")

	scoped := table + "__scoped"
	columnList := strings.Join(names, ", ")
	for _, stmt := range []string{
		fmt.Sprintf(`CREATE TABLE %s (%s)`, quoteIdent(scoped), strings.Join(defs, ", ")),
		fmt.Sprintf(`INSERT INTO %s (%s) SELECT %s FROM %s ORDER BY rowid`, quoteIdent(scoped), columnList, columnList, quoteIdent(table)),
		fmt.Sprintf(`DROP TABLE %s`, quoteIdent(table)),
		fmt.Sprintf(`ALTER TABLE %s RENAME TO %s`, quoteIdent(scoped), quoteIdent(table)),
	} {
		if _, err := conn.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	for _, ddl := range indexes {
		if _, err := conn.ExecContext(ctx, ddl); err != nil {
			return fmt.Errorf("recreating index: %w", err)
		}
	}
	return nil
}

const (
	migrationLockTimeout    = 30 * time.Second
	migrationLockBackoffMin = 5 * time.Millisecond
	migrationLockBackoffMax = 100 * time.Millisecond
)

// withMigrationLock runs fn inside a BEGIN IMMEDIATE / COMMIT pair on
// conn, retrying both BEGIN and COMMIT on SQLITE_BUSY against the
// caller-provided deadline. Sharing the deadline with the pre-lock
// version read keeps total Open() latency bounded by a single budget.
// The real upper bound is deadline + one trailing backoff interval
// (≤100ms) + the driver's busy_timeout for the in-flight Exec, since
// the deadline is checked after each failed attempt rather than as a
// hard wall-clock cutoff. fn must use conn (not s.db) so its writes
// participate in the held transaction.
func withMigrationLock(ctx context.Context, conn *sql.Conn, deadline time.Time, fn func() error) error {
	if err := execWithBusyRetry(ctx, conn, "BEGIN IMMEDIATE", "begin migration transaction", deadline); err != nil {
		return err
	}
	committed := false
	defer func() {
		if committed {
			return
		}
		// ROLLBACK uses context.Background() so caller-context cancellation
		// can't strand the connection in an open transaction. A failed
		// rollback is rare on local SQLite (broken file handle, fatal
		// driver error) but worth surfacing — silent swallow leaves a
		// pinned connection returned to the pool with state that will
		// confuse later queries.
		if _, rerr := conn.ExecContext(context.Background(), "ROLLBACK"); rerr != nil {
			fmt.Fprintf(os.Stderr, "warning: store migration rollback failed: %v\n", rerr)
		}
	}()

	if err := fn(); err != nil {
		return err
	}

	if err := execWithBusyRetry(ctx, conn, "COMMIT", "commit migration transaction", deadline); err != nil {
		return err
	}
	committed = true
	return nil
}

// execWithBusyRetry runs stmt on conn and retries on SQLITE_BUSY until
// deadline. It covers BEGIN IMMEDIATE and COMMIT contention;
// modernc.org/sqlite's busy_timeout does not reliably cover either when
// multiple connections race for the WAL write lock.
func execWithBusyRetry(ctx context.Context, conn *sql.Conn, stmt, label string, deadline time.Time) error {
	return retryOnBusy(ctx, deadline, label, func() error {
		_, err := conn.ExecContext(ctx, stmt)
		return err
	})
}

// retryOnBusy runs op and retries it on SQLITE_BUSY/LOCKED until
// deadline. The same retry shape covers Exec, Query, and any other
// SQLite call that can race the WAL writer lock — including the
// pre-lock user_version read, where the WAL initialization race on a
// fresh DB can BUSY a SELECT that should otherwise succeed under WAL
// reader/writer concurrency.
func retryOnBusy(ctx context.Context, deadline time.Time, label string, op func() error) error {
	backoff := migrationLockBackoffMin
	for {
		err := op()
		if err == nil {
			return nil
		}
		if !isSQLiteBusy(err) {
			return fmt.Errorf("%s: %w", label, err)
		}
		if time.Now().After(deadline) {
			// The label carries the operation context (e.g. "begin
			// migration transaction", "reading schema version") — we
			// don't hardcode "waiting for write lock" because pre-lock
			// reads also flow through this helper.
			return fmt.Errorf("%s: timed out after %s under SQLite contention: %w", label, migrationLockTimeout, err)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s: %w", label, ctx.Err())
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, migrationLockBackoffMax)
	}
}

// isSQLiteBusy reports whether err is a retryable SQLite lock condition.
// Covers both the file-level WAL writer race (SQLITE_BUSY / "database is
// locked") and the table-level shared-cache contention (SQLITE_LOCKED /
// "database table is locked"). The match is on the error string because
// modernc.org/sqlite does not export an error type the generated code
// can switch on without dragging the driver package into every store
// consumer.
func isSQLiteBusy(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "SQLITE_BUSY") ||
		strings.Contains(msg, "SQLITE_LOCKED") ||
		strings.Contains(msg, "database is locked") ||
		strings.Contains(msg, "database table is locked")
}

func (s *Store) upsertGenericResourceTx(tx *sql.Tx, resourceType, id string, data json.RawMessage) error {
	_, err := tx.Exec(
		`INSERT INTO resources (scope_environment, scope_account, id, resource_type, data, synced_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(scope_environment, scope_account, resource_type, id) DO UPDATE SET data = excluded.data, synced_at = excluded.synced_at, updated_at = excluded.updated_at`,
		s.scope.Environment, s.scope.Account, id, resourceType, string(data), time.Now(), time.Now(),
	)
	if err != nil {
		return err
	}

	if err := indexScopedResource(context.Background(), tx, s.scope, resourceType, id, string(data)); err != nil {
		fmt.Fprintf(os.Stderr, "warning: FTS index update failed: %v\n", err)
	}

	return nil
}

// Start at the legacy rowid for compatibility; probe past other identities
// rather than replacing a different resource whose hash happens to match.
func indexScopedResource(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, scope Scope, resourceType, id, data string) error {
	if err := deleteFTSRows(ctx, q, scope, resourceType, id); err != nil {
		return err
	}
	for rid := scopedFTSRowID(scope, resourceType, id); ; rid++ {
		var same bool
		err := q.QueryRowContext(ctx, `SELECT scope_environment = ? AND scope_account = ? AND resource_type = ? AND id = ?
			FROM resources_fts WHERE rowid = ?`, scope.Environment, scope.Account, resourceType, id, rid).Scan(&same)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil && !same {
			continue
		}
		_, err = q.ExecContext(ctx, `INSERT OR REPLACE INTO resources_fts
			(rowid, scope_environment, scope_account, id, resource_type, content) VALUES (?, ?, ?, ?, ?, ?)`,
			rid, scope.Environment, scope.Account, id, resourceType, data)
		return err
	}
}

func (s *Store) Upsert(resourceType, id string, data json.RawMessage) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := s.upsertGenericResourceTx(tx, resourceType, id, data); err != nil {
		return err
	}

	return tx.Commit()
}

// Propagates sql.ErrNoRows on a miss so callers can distinguish absence from
// other scan errors via errors.Is.
func (s *Store) Get(resourceType, id string) (json.RawMessage, error) {
	var data string
	err := s.db.QueryRow(
		`SELECT data FROM resources WHERE scope_environment = ? AND scope_account = ? AND resource_type = ? AND id = ?`,
		s.scope.Environment, s.scope.Account, resourceType, id,
	).Scan(&data)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(data), nil
}

func (s *Store) List(resourceType string, limit int) ([]json.RawMessage, error) {
	// limit <= 0 means "no limit": return every synced row for the resource
	// type. SQLite treats a negative LIMIT expression as no upper bound, so
	// binding -1 keeps the parameterized query shape while honoring the
	// documented contract of resolveLocal/runGroupBy's List(rt, 0) calls.
	// The previous `limit = 200` default here silently truncated local/offline
	// reads (and auto-mode API-unreachable fallbacks) to the 200 newest rows.
	if limit <= 0 {
		limit = -1
	}
	return collectResourceRows(s.db.Query(
		`SELECT data FROM resources WHERE scope_environment = ? AND scope_account = ? AND resource_type = ? ORDER BY updated_at DESC LIMIT ?`,
		s.scope.Environment, s.scope.Account, resourceType, limit,
	))
}

// ListAccountCapabilityRequests returns every stored capability request owned
// by accountID, including legacy capability-requests writes. Pick the latest
// stored copy before applying ownership so a superseded row cannot make the
// same request visible under two accounts.
func (s *Store) ListAccountCapabilityRequests(accountID string) ([]json.RawMessage, error) {
	rows, err := s.db.Query(`
		SELECT id, updated_at, synced_at,
			CASE resource_type WHEN 'capability_requests' THEN 0 ELSE 1 END,
			CASE WHEN NOT json_valid(data) THEN NULL
				WHEN coalesce(nullif(data ->> '$.accounts_id', ''), nullif(data ->> '$.account_id', ''), data ->> '$.parent_id') = ?
				THEN data END
		FROM resources WHERE scope_environment = ? AND scope_account = ?
		  AND resource_type IN ('capability_requests', 'capability-requests')
		  AND json_valid(data)`, accountID, s.scope.Environment, s.scope.Account)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	type version struct {
		id        string
		updatedAt time.Time
		priority  int
		data      []byte // nil when this copy belongs to another account
	}
	var versions []version
	for rows.Next() {
		var v version
		var updatedAt, syncedAt any
		if err := rows.Scan(&v.id, &updatedAt, &syncedAt, &v.priority, &v.data); err != nil {
			return nil, err
		}
		v.updatedAt = effectiveResourceTime(updatedAt, syncedAt)
		versions = append(versions, v)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// The DATETIME column retains the writer's local offset. Sort the
	// decoded instants, not SQLite's text, before picking one copy per ID.
	slices.SortFunc(versions, func(a, b version) int {
		return cmp.Or(b.updatedAt.Compare(a.updatedAt), cmp.Compare(a.id, b.id), cmp.Compare(a.priority, b.priority))
	})
	seen := make(map[string]bool)
	var results []json.RawMessage
	for _, v := range versions {
		if seen[v.id] {
			continue
		}
		seen[v.id] = true
		if v.data != nil {
			results = append(results, v.data)
		}
	}
	return results, nil
}

func effectiveResourceTime(updated, synced any) time.Time {
	if t, err := resourceUpdateTime(updated); err == nil && !t.IsZero() {
		return t
	}
	t, _ := resourceUpdateTime(synced)
	return t
}

func resourceUpdateTime(value any) (time.Time, error) {
	switch v := value.(type) {
	case time.Time:
		return v, nil
	case string:
		// The driver returns the raw Go timestamp for zone names it can't
		// parse (e.g. Kathmandu's "+0545"). The numeric offset is sufficient.
		if fields := strings.Fields(v); len(fields) >= 3 {
			return time.Parse("2006-01-02 15:04:05 -0700", strings.Join(fields[:3], " "))
		}
	}
	return time.Time{}, fmt.Errorf("invalid resources.updated_at: %v", value)
}

func collectResourceRows(rows *sql.Rows, err error) ([]json.RawMessage, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var results []json.RawMessage
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		results = append(results, json.RawMessage(data))
	}
	return results, rows.Err()
}

func (s *Store) Search(query string, limit int) ([]json.RawMessage, error) {
	return s.search(query, "", limit)
}

// SearchTyped performs full-text search restricted to one stored resource type.
// The type is bound as a query parameter so arbitrary input cannot alter SQL.
func (s *Store) SearchTyped(resourceType, query string, limit int) ([]json.RawMessage, error) {
	return s.search(query, resourceType, limit)
}

// escapeFTSQuery renders q as a safe FTS5 MATCH expression so natural-language
// input containing unbalanced double quotes, parentheses, or other FTS5
// metacharacters can never abort the search with a parse error. Each
// whitespace-separated token is wrapped as a double-quoted phrase with
// internal double quotes doubled (the only legal escape inside an FTS5
// phrase), and phrases are joined with whitespace so multi-token queries
// keep their implicit-AND semantics. FTS5 query operators (AND/OR/NOT/*/())
// are intentionally treated as literal terms rather than passed through: the
// search command is agent-driven, its docs only show plain-term usage, and a
// stray quote or paren in an agent-generated query must not be able to fail
// the command — the previous raw passthrough did exactly that.
func escapeFTSQuery(q string) string {
	tokens := strings.Fields(q)
	parts := make([]string, len(tokens))
	for i, tok := range tokens {
		parts[i] = `"` + strings.ReplaceAll(tok, `"`, `""`) + `"`
	}
	return strings.Join(parts, " ")
}

func (s *Store) search(query, resourceType string, limit int) ([]json.RawMessage, error) {
	if limit <= 0 {
		limit = 50
	}
	escaped := escapeFTSQuery(query)
	if escaped == "" {
		// An empty query has no terms to match and FTS5 rejects an empty
		// MATCH expression as a syntax error, so return empty results
		// rather than aborting the command on a blank/whitespace query.
		return nil, nil
	}
	statement := `SELECT r.data FROM resources r
		JOIN resources_fts f ON r.id = f.id AND r.resource_type = f.resource_type
			AND r.scope_environment = f.scope_environment AND r.scope_account = f.scope_account
		WHERE resources_fts MATCH ? AND f.scope_environment = ? AND f.scope_account = ?`
	args := []any{escaped, s.scope.Environment, s.scope.Account}
	if resourceType != "" {
		statement += ` AND r.resource_type = ?`
		args = append(args, resourceType)
	}
	statement += ` ORDER BY rank LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.Query(statement, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var results []json.RawMessage
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		results = append(results, json.RawMessage(data))
	}
	return results, rows.Err()
}

func extractObjectID(obj map[string]any) string {
	for _, key := range []string{"id", "Id", "ID", "uuid", "slug", "name"} {
		if v, ok := obj[key]; ok {
			return fmt.Sprintf("%v", v)
		}
	}
	return ""
}

// ftsRowID derives a deterministic rowid from a string ID for use with FTS5.
// modernc.org/sqlite's FTS5 implementation may not support DELETE WHERE column=?
// on virtual tables, so we use explicit rowids and DELETE WHERE rowid=? instead.
func ftsRowID(scope, id string) int64 {
	var h uint64
	for _, c := range scope {
		h = h*31 + uint64(c) //nolint:gosec // ranged runes are 0..0x10FFFF, never negative; non-crypto rowid hash
	}
	h *= 31
	for _, c := range id {
		h = h*31 + uint64(c) //nolint:gosec // ranged runes are 0..0x10FFFF, never negative
	}
	return int64(h & 0x7FFFFFFFFFFFFFFF) // ensure positive
}

// LookupFieldValue resolves a field value from a JSON object map, trying the
// snake_case key first, then the camelCase rendering, then the PascalCase
// rendering. Exported so the sync command's extractID and the upsert path
// resolve fields the same way — a divergence here produces silent drops on
// heterogeneous payloads. The PascalCase pass handles .NET-shaped responses
// (`Id`, `Name`, `OrderId`) without forcing each spec to declare casing.
func LookupFieldValue(obj map[string]any, snakeKey string) any {
	if v, ok := obj[snakeKey]; ok {
		return sqliteFieldValue(v)
	}
	parts := strings.Split(snakeKey, "_")
	for i := 1; i < len(parts); i++ {
		if parts[i] == "" {
			continue
		}
		parts[i] = strings.ToUpper(parts[i][:1]) + parts[i][1:]
	}
	camel := strings.Join(parts, "")
	if v, ok := obj[camel]; ok {
		return sqliteFieldValue(v)
	}
	if parts[0] != "" {
		pascal := strings.ToUpper(parts[0][:1]) + parts[0][1:] + strings.Join(parts[1:], "")
		if v, ok := obj[pascal]; ok {
			return sqliteFieldValue(v)
		}
	}
	return nil
}

func sqliteFieldValue(v any) any {
	switch v.(type) {
	case nil, string, bool, int, int64, float64, []byte:
		return v
	default:
		data, err := json.Marshal(v)
		if err != nil {
			return fmt.Sprint(v)
		}
		return string(data)
	}
}

// lookupFieldValue is kept as an unexported alias for in-package callers so
// the existing UpsertBatch code reads naturally without prefixing every call
// with the package name.
func lookupFieldValue(obj map[string]any, snakeKey string) any {
	return LookupFieldValue(obj, snakeKey)
}

// upsertAccountsTx writes the typed-table portion of a accounts upsert
// inside an existing transaction. The caller is responsible for the generic
// resources insert (via upsertGenericResourceTx) and for committing the tx.
// Splitting this out lets UpsertBatch dispatch typed inserts per item without
// opening a per-item transaction.
func (s *Store) upsertAccountsTx(tx *sql.Tx, id string, obj map[string]any, data json.RawMessage) error {
	if _, err := tx.Exec(
		`INSERT INTO "accounts" ("scope_environment", "scope_account", "id", "data", "synced_at", "response_type", "access_level", "created_at", "external_id", "organization_id", "status", "type", "updated_at")
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT("scope_environment", "scope_account", "id") DO UPDATE SET "data" = excluded."data", "synced_at" = excluded."synced_at", "response_type" = excluded."response_type", "access_level" = excluded."access_level", "created_at" = excluded."created_at", "external_id" = excluded."external_id", "organization_id" = excluded."organization_id", "status" = excluded."status", "type" = excluded."type", "updated_at" = excluded."updated_at"`,
		s.scope.Environment,
		s.scope.Account,
		id,
		string(data),
		time.Now(),
		lookupFieldValue(obj, "response_type"),
		lookupFieldValue(obj, "access_level"),
		lookupFieldValue(obj, "created_at"),
		lookupFieldValue(obj, "external_id"),
		lookupFieldValue(obj, "organization_id"),
		lookupFieldValue(obj, "status"),
		lookupFieldValue(obj, "type"),
		lookupFieldValue(obj, "updated_at"),
	); err != nil {
		return fmt.Errorf("insert into accounts: %w", err)
	}

	return nil
}

// UpsertAccounts inserts or updates a accounts record with domain-specific columns.
func (s *Store) UpsertAccounts(data json.RawMessage) error {
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil {
		return fmt.Errorf("unmarshaling accounts: %w", err)
	}

	id := extractObjectID(obj)
	if id == "" {
		return fmt.Errorf("missing id for accounts")
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := s.upsertGenericResourceTx(tx, "accounts", id, data); err != nil {
		return err
	}
	if err := s.upsertAccountsTx(tx, id, obj, data); err != nil {
		return err
	}

	return tx.Commit()
}

// Sync supplies parent_id, while live responses identify the same owner as
// account_id. Normalize before writing either projection (including FTS).
func normalizeCapabilityRequest(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, obj map[string]any, data json.RawMessage) (json.RawMessage, error) {
	var owner string
	for _, key := range []string{"accounts_id", "account_id", "parent_id"} {
		if id, ok := lookupFieldValue(obj, key).(string); ok && id != "" {
			owner = id
			break
		}
	}
	if owner == "" {
		obj["accounts_id"] = nil // An unknown owner cannot satisfy the typed table's NOT NULL constraint.
		return data, nil
	}
	obj["accounts_id"] = owner
	if parent, _ := obj["parent_id"].(string); parent != "" {
		return data, nil
	}
	obj["parent_id"] = owner
	// Patch only parent_id; re-encoding obj would round large JSON numbers.
	var normalized []byte
	err := q.QueryRowContext(ctx, `SELECT json_set(?, '$.parent_id', ?)`, string(data), owner).Scan(&normalized)
	return normalized, err
}

// upsertCapabilityRequestsTx writes the typed-table portion of a capability_requests upsert
// inside an existing transaction. The caller is responsible for the generic
// resources insert (via upsertGenericResourceTx) and for committing the tx.
// Splitting this out lets UpsertBatch dispatch typed inserts per item without
// opening a per-item transaction.
func (s *Store) upsertCapabilityRequestsTx(tx *sql.Tx, id string, obj map[string]any, data json.RawMessage) error {
	if _, err := tx.Exec(
		`INSERT INTO "capability_requests" ("scope_environment", "scope_account", "id", "accounts_id", "data", "synced_at", "parent_id")
		 VALUES (?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT("scope_environment", "scope_account", "id") DO UPDATE SET "accounts_id" = excluded."accounts_id", "data" = excluded."data", "synced_at" = excluded."synced_at", "parent_id" = excluded."parent_id"`,
		s.scope.Environment,
		s.scope.Account,
		id,
		obj["accounts_id"],
		string(data),
		time.Now(),
		lookupFieldValue(obj, "parent_id"),
	); err != nil {
		return fmt.Errorf("insert into capability_requests: %w", err)
	}

	return nil
}

// UpsertCapabilityRequests inserts or updates a capability_requests record with domain-specific columns.
func (s *Store) UpsertCapabilityRequests(data json.RawMessage) error {
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil {
		return fmt.Errorf("unmarshaling capability_requests: %w", err)
	}

	id := extractObjectID(obj)
	if id == "" {
		return fmt.Errorf("missing id for capability_requests")
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	data, err = normalizeCapabilityRequest(context.Background(), tx, obj, data)
	if err != nil {
		return err
	}
	if err := s.upsertGenericResourceTx(tx, "capability_requests", id, data); err != nil {
		return err
	}
	if err := s.upsertCapabilityRequestsTx(tx, id, obj, data); err != nil {
		return err
	}

	return tx.Commit()
}

// upsertOnboardTx writes the typed-table portion of a onboard upsert
// inside an existing transaction. The caller is responsible for the generic
// resources insert (via upsertGenericResourceTx) and for committing the tx.
// Splitting this out lets UpsertBatch dispatch typed inserts per item without
// opening a per-item transaction.
func (s *Store) upsertOnboardTx(tx *sql.Tx, id string, obj map[string]any, data json.RawMessage) error {
	if _, err := tx.Exec(
		`INSERT INTO "onboard" ("scope_environment", "scope_account", "id", "accounts_id", "data", "synced_at")
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT("scope_environment", "scope_account", "id") DO UPDATE SET "accounts_id" = excluded."accounts_id", "data" = excluded."data", "synced_at" = excluded."synced_at"`,
		s.scope.Environment,
		s.scope.Account,
		id,
		lookupFieldValue(obj, "accounts_id"),
		string(data),
		time.Now(),
	); err != nil {
		return fmt.Errorf("insert into onboard: %w", err)
	}

	return nil
}

// UpsertOnboard inserts or updates a onboard record with domain-specific columns.
func (s *Store) UpsertOnboard(data json.RawMessage) error {
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil {
		return fmt.Errorf("unmarshaling onboard: %w", err)
	}

	id := extractObjectID(obj)
	if id == "" {
		return fmt.Errorf("missing id for onboard")
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := s.upsertGenericResourceTx(tx, "onboard", id, data); err != nil {
		return err
	}
	if err := s.upsertOnboardTx(tx, id, obj, data); err != nil {
		return err
	}

	return tx.Commit()
}

// upsertSimulateTx writes the typed-table portion of a simulate upsert
// inside an existing transaction. The caller is responsible for the generic
// resources insert (via upsertGenericResourceTx) and for committing the tx.
// Splitting this out lets UpsertBatch dispatch typed inserts per item without
// opening a per-item transaction.
func (s *Store) upsertSimulateTx(tx *sql.Tx, id string, obj map[string]any, data json.RawMessage) error {
	if _, err := tx.Exec(
		`INSERT INTO "simulate" ("scope_environment", "scope_account", "id", "accounts_id", "data", "synced_at")
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT("scope_environment", "scope_account", "id") DO UPDATE SET "accounts_id" = excluded."accounts_id", "data" = excluded."data", "synced_at" = excluded."synced_at"`,
		s.scope.Environment,
		s.scope.Account,
		id,
		lookupFieldValue(obj, "accounts_id"),
		string(data),
		time.Now(),
	); err != nil {
		return fmt.Errorf("insert into simulate: %w", err)
	}

	return nil
}

// UpsertSimulate inserts or updates a simulate record with domain-specific columns.
func (s *Store) UpsertSimulate(data json.RawMessage) error {
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil {
		return fmt.Errorf("unmarshaling simulate: %w", err)
	}

	id := extractObjectID(obj)
	if id == "" {
		return fmt.Errorf("missing id for simulate")
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := s.upsertGenericResourceTx(tx, "simulate", id, data); err != nil {
		return err
	}
	if err := s.upsertSimulateTx(tx, id, obj, data); err != nil {
		return err
	}

	return tx.Commit()
}

// upsertBridgeTx writes the typed-table portion of a bridge upsert
// inside an existing transaction. The caller is responsible for the generic
// resources insert (via upsertGenericResourceTx) and for committing the tx.
// Splitting this out lets UpsertBatch dispatch typed inserts per item without
// opening a per-item transaction.
func (s *Store) upsertBridgeTx(tx *sql.Tx, id string, obj map[string]any, data json.RawMessage) error {
	if _, err := tx.Exec(
		`INSERT INTO "bridge" ("scope_environment", "scope_account", "id", "data", "synced_at", "response_type")
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT("scope_environment", "scope_account", "id") DO UPDATE SET "data" = excluded."data", "synced_at" = excluded."synced_at", "response_type" = excluded."response_type"`,
		s.scope.Environment,
		s.scope.Account,
		id,
		string(data),
		time.Now(),
		lookupFieldValue(obj, "response_type"),
	); err != nil {
		return fmt.Errorf("insert into bridge: %w", err)
	}

	return nil
}

// UpsertBridge inserts or updates a bridge record with domain-specific columns.
func (s *Store) UpsertBridge(data json.RawMessage) error {
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil {
		return fmt.Errorf("unmarshaling bridge: %w", err)
	}

	id := extractObjectID(obj)
	if id == "" {
		return fmt.Errorf("missing id for bridge")
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := s.upsertGenericResourceTx(tx, "bridge", id, data); err != nil {
		return err
	}
	if err := s.upsertBridgeTx(tx, id, obj, data); err != nil {
		return err
	}

	return tx.Commit()
}

// upsertChargesTx writes the typed-table portion of a charges upsert
// inside an existing transaction. The caller is responsible for the generic
// resources insert (via upsertGenericResourceTx) and for committing the tx.
// Splitting this out lets UpsertBatch dispatch typed inserts per item without
// opening a per-item transaction.
func (s *Store) upsertChargesTx(tx *sql.Tx, id string, obj map[string]any, data json.RawMessage) error {
	if _, err := tx.Exec(
		`INSERT INTO "charges" ("scope_environment", "scope_account", "id", "data", "synced_at", "response_type")
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT("scope_environment", "scope_account", "id") DO UPDATE SET "data" = excluded."data", "synced_at" = excluded."synced_at", "response_type" = excluded."response_type"`,
		s.scope.Environment,
		s.scope.Account,
		id,
		string(data),
		time.Now(),
		lookupFieldValue(obj, "response_type"),
	); err != nil {
		return fmt.Errorf("insert into charges: %w", err)
	}

	return nil
}

// UpsertCharges inserts or updates a charges record with domain-specific columns.
func (s *Store) UpsertCharges(data json.RawMessage) error {
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil {
		return fmt.Errorf("unmarshaling charges: %w", err)
	}

	id := extractObjectID(obj)
	if id == "" {
		return fmt.Errorf("missing id for charges")
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := s.upsertGenericResourceTx(tx, "charges", id, data); err != nil {
		return err
	}
	if err := s.upsertChargesTx(tx, id, obj, data); err != nil {
		return err
	}

	return tx.Commit()
}

// upsertChargesCancelTx writes the typed-table portion of a charges_cancel upsert
// inside an existing transaction. The caller is responsible for the generic
// resources insert (via upsertGenericResourceTx) and for committing the tx.
// Splitting this out lets UpsertBatch dispatch typed inserts per item without
// opening a per-item transaction.
func (s *Store) upsertChargesCancelTx(tx *sql.Tx, id string, obj map[string]any, data json.RawMessage) error {
	if _, err := tx.Exec(
		`INSERT INTO "charges_cancel" ("scope_environment", "scope_account", "id", "charges_id", "data", "synced_at")
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT("scope_environment", "scope_account", "id") DO UPDATE SET "charges_id" = excluded."charges_id", "data" = excluded."data", "synced_at" = excluded."synced_at"`,
		s.scope.Environment,
		s.scope.Account,
		id,
		lookupFieldValue(obj, "charges_id"),
		string(data),
		time.Now(),
	); err != nil {
		return fmt.Errorf("insert into charges_cancel: %w", err)
	}

	return nil
}

// UpsertChargesCancel inserts or updates a charges_cancel record with domain-specific columns.
func (s *Store) UpsertChargesCancel(data json.RawMessage) error {
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil {
		return fmt.Errorf("unmarshaling charges_cancel: %w", err)
	}

	id := extractObjectID(obj)
	if id == "" {
		return fmt.Errorf("missing id for charges_cancel")
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := s.upsertGenericResourceTx(tx, "charges_cancel", id, data); err != nil {
		return err
	}
	if err := s.upsertChargesCancelTx(tx, id, obj, data); err != nil {
		return err
	}

	return tx.Commit()
}

// upsertChargesHoldTx writes the typed-table portion of a charges_hold upsert
// inside an existing transaction. The caller is responsible for the generic
// resources insert (via upsertGenericResourceTx) and for committing the tx.
// Splitting this out lets UpsertBatch dispatch typed inserts per item without
// opening a per-item transaction.
func (s *Store) upsertChargesHoldTx(tx *sql.Tx, id string, obj map[string]any, data json.RawMessage) error {
	if _, err := tx.Exec(
		`INSERT INTO "charges_hold" ("scope_environment", "scope_account", "id", "charges_id", "data", "synced_at")
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT("scope_environment", "scope_account", "id") DO UPDATE SET "charges_id" = excluded."charges_id", "data" = excluded."data", "synced_at" = excluded."synced_at"`,
		s.scope.Environment,
		s.scope.Account,
		id,
		lookupFieldValue(obj, "charges_id"),
		string(data),
		time.Now(),
	); err != nil {
		return fmt.Errorf("insert into charges_hold: %w", err)
	}

	return nil
}

// UpsertChargesHold inserts or updates a charges_hold record with domain-specific columns.
func (s *Store) UpsertChargesHold(data json.RawMessage) error {
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil {
		return fmt.Errorf("unmarshaling charges_hold: %w", err)
	}

	id := extractObjectID(obj)
	if id == "" {
		return fmt.Errorf("missing id for charges_hold")
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := s.upsertGenericResourceTx(tx, "charges_hold", id, data); err != nil {
		return err
	}
	if err := s.upsertChargesHoldTx(tx, id, obj, data); err != nil {
		return err
	}

	return tx.Commit()
}

// upsertChargesReleaseTx writes the typed-table portion of a charges_release upsert
// inside an existing transaction. The caller is responsible for the generic
// resources insert (via upsertGenericResourceTx) and for committing the tx.
// Splitting this out lets UpsertBatch dispatch typed inserts per item without
// opening a per-item transaction.
func (s *Store) upsertChargesReleaseTx(tx *sql.Tx, id string, obj map[string]any, data json.RawMessage) error {
	if _, err := tx.Exec(
		`INSERT INTO "charges_release" ("scope_environment", "scope_account", "id", "charges_id", "data", "synced_at")
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT("scope_environment", "scope_account", "id") DO UPDATE SET "charges_id" = excluded."charges_id", "data" = excluded."data", "synced_at" = excluded."synced_at"`,
		s.scope.Environment,
		s.scope.Account,
		id,
		lookupFieldValue(obj, "charges_id"),
		string(data),
		time.Now(),
	); err != nil {
		return fmt.Errorf("insert into charges_release: %w", err)
	}

	return nil
}

// UpsertChargesRelease inserts or updates a charges_release record with domain-specific columns.
func (s *Store) UpsertChargesRelease(data json.RawMessage) error {
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil {
		return fmt.Errorf("unmarshaling charges_release: %w", err)
	}

	id := extractObjectID(obj)
	if id == "" {
		return fmt.Errorf("missing id for charges_release")
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := s.upsertGenericResourceTx(tx, "charges_release", id, data); err != nil {
		return err
	}
	if err := s.upsertChargesReleaseTx(tx, id, obj, data); err != nil {
		return err
	}

	return tx.Commit()
}

// upsertChargesResubmitTx writes the typed-table portion of a charges_resubmit upsert
// inside an existing transaction. The caller is responsible for the generic
// resources insert (via upsertGenericResourceTx) and for committing the tx.
// Splitting this out lets UpsertBatch dispatch typed inserts per item without
// opening a per-item transaction.
func (s *Store) upsertChargesResubmitTx(tx *sql.Tx, id string, obj map[string]any, data json.RawMessage) error {
	if _, err := tx.Exec(
		`INSERT INTO "charges_resubmit" ("scope_environment", "scope_account", "id", "charges_id", "data", "synced_at")
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT("scope_environment", "scope_account", "id") DO UPDATE SET "charges_id" = excluded."charges_id", "data" = excluded."data", "synced_at" = excluded."synced_at"`,
		s.scope.Environment,
		s.scope.Account,
		id,
		lookupFieldValue(obj, "charges_id"),
		string(data),
		time.Now(),
	); err != nil {
		return fmt.Errorf("insert into charges_resubmit: %w", err)
	}

	return nil
}

// UpsertChargesResubmit inserts or updates a charges_resubmit record with domain-specific columns.
func (s *Store) UpsertChargesResubmit(data json.RawMessage) error {
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil {
		return fmt.Errorf("unmarshaling charges_resubmit: %w", err)
	}

	id := extractObjectID(obj)
	if id == "" {
		return fmt.Errorf("missing id for charges_resubmit")
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := s.upsertGenericResourceTx(tx, "charges_resubmit", id, data); err != nil {
		return err
	}
	if err := s.upsertChargesResubmitTx(tx, id, obj, data); err != nil {
		return err
	}

	return tx.Commit()
}

// upsertChargesUnmaskTx writes the typed-table portion of a charges_unmask upsert
// inside an existing transaction. The caller is responsible for the generic
// resources insert (via upsertGenericResourceTx) and for committing the tx.
// Splitting this out lets UpsertBatch dispatch typed inserts per item without
// opening a per-item transaction.
func (s *Store) upsertChargesUnmaskTx(tx *sql.Tx, id string, obj map[string]any, data json.RawMessage) error {
	if _, err := tx.Exec(
		`INSERT INTO "charges_unmask" ("scope_environment", "scope_account", "id", "charges_id", "data", "synced_at")
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT("scope_environment", "scope_account", "id") DO UPDATE SET "charges_id" = excluded."charges_id", "data" = excluded."data", "synced_at" = excluded."synced_at"`,
		s.scope.Environment,
		s.scope.Account,
		id,
		lookupFieldValue(obj, "charges_id"),
		string(data),
		time.Now(),
	); err != nil {
		return fmt.Errorf("insert into charges_unmask: %w", err)
	}

	return nil
}

// UpsertChargesUnmask inserts or updates a charges_unmask record with domain-specific columns.
func (s *Store) UpsertChargesUnmask(data json.RawMessage) error {
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil {
		return fmt.Errorf("unmarshaling charges_unmask: %w", err)
	}

	id := extractObjectID(obj)
	if id == "" {
		return fmt.Errorf("missing id for charges_unmask")
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := s.upsertGenericResourceTx(tx, "charges_unmask", id, data); err != nil {
		return err
	}
	if err := s.upsertChargesUnmaskTx(tx, id, obj, data); err != nil {
		return err
	}

	return tx.Commit()
}

// upsertCustomersTx writes the typed-table portion of a customers upsert
// inside an existing transaction. The caller is responsible for the generic
// resources insert (via upsertGenericResourceTx) and for committing the tx.
// Splitting this out lets UpsertBatch dispatch typed inserts per item without
// opening a per-item transaction.
func (s *Store) upsertCustomersTx(tx *sql.Tx, id string, obj map[string]any, data json.RawMessage) error {
	if _, err := tx.Exec(
		`INSERT INTO "customers" ("scope_environment", "scope_account", "id", "data", "synced_at", "response_type", "created_at", "email", "external_id", "name", "phone", "status", "type", "updated_at")
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT("scope_environment", "scope_account", "id") DO UPDATE SET "data" = excluded."data", "synced_at" = excluded."synced_at", "response_type" = excluded."response_type", "created_at" = excluded."created_at", "email" = excluded."email", "external_id" = excluded."external_id", "name" = excluded."name", "phone" = excluded."phone", "status" = excluded."status", "type" = excluded."type", "updated_at" = excluded."updated_at"`,
		s.scope.Environment,
		s.scope.Account,
		id,
		string(data),
		time.Now(),
		lookupFieldValue(obj, "response_type"),
		lookupFieldValue(obj, "created_at"),
		lookupFieldValue(obj, "email"),
		lookupFieldValue(obj, "external_id"),
		lookupFieldValue(obj, "name"),
		lookupFieldValue(obj, "phone"),
		lookupFieldValue(obj, "status"),
		lookupFieldValue(obj, "type"),
		lookupFieldValue(obj, "updated_at"),
	); err != nil {
		return fmt.Errorf("insert into customers: %w", err)
	}

	return nil
}

// UpsertCustomers inserts or updates a customers record with domain-specific columns.
func (s *Store) UpsertCustomers(data json.RawMessage) error {
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil {
		return fmt.Errorf("unmarshaling customers: %w", err)
	}

	id := extractObjectID(obj)
	if id == "" {
		return fmt.Errorf("missing id for customers")
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := s.upsertGenericResourceTx(tx, "customers", id, data); err != nil {
		return err
	}
	if err := s.upsertCustomersTx(tx, id, obj, data); err != nil {
		return err
	}

	return tx.Commit()
}

// upsertCustomersRefreshReviewTx writes the typed-table portion of a customers_refresh_review upsert
// inside an existing transaction. The caller is responsible for the generic
// resources insert (via upsertGenericResourceTx) and for committing the tx.
// Splitting this out lets UpsertBatch dispatch typed inserts per item without
// opening a per-item transaction.
func (s *Store) upsertCustomersRefreshReviewTx(tx *sql.Tx, id string, obj map[string]any, data json.RawMessage) error {
	if _, err := tx.Exec(
		`INSERT INTO "customers_refresh_review" ("scope_environment", "scope_account", "id", "customers_id", "data", "synced_at")
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT("scope_environment", "scope_account", "id") DO UPDATE SET "customers_id" = excluded."customers_id", "data" = excluded."data", "synced_at" = excluded."synced_at"`,
		s.scope.Environment,
		s.scope.Account,
		id,
		lookupFieldValue(obj, "customers_id"),
		string(data),
		time.Now(),
	); err != nil {
		return fmt.Errorf("insert into customers_refresh_review: %w", err)
	}

	return nil
}

// UpsertCustomersRefreshReview inserts or updates a customers_refresh_review record with domain-specific columns.
func (s *Store) UpsertCustomersRefreshReview(data json.RawMessage) error {
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil {
		return fmt.Errorf("unmarshaling customers_refresh_review: %w", err)
	}

	id := extractObjectID(obj)
	if id == "" {
		return fmt.Errorf("missing id for customers_refresh_review")
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := s.upsertGenericResourceTx(tx, "customers_refresh_review", id, data); err != nil {
		return err
	}
	if err := s.upsertCustomersRefreshReviewTx(tx, id, obj, data); err != nil {
		return err
	}

	return tx.Commit()
}

// upsertCustomersReviewTx writes the typed-table portion of a customers_review upsert
// inside an existing transaction. The caller is responsible for the generic
// resources insert (via upsertGenericResourceTx) and for committing the tx.
// Splitting this out lets UpsertBatch dispatch typed inserts per item without
// opening a per-item transaction.
func (s *Store) upsertCustomersReviewTx(tx *sql.Tx, id string, obj map[string]any, data json.RawMessage) error {
	if _, err := tx.Exec(
		`INSERT INTO "customers_review" ("scope_environment", "scope_account", "id", "customers_id", "data", "synced_at")
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT("scope_environment", "scope_account", "id") DO UPDATE SET "customers_id" = excluded."customers_id", "data" = excluded."data", "synced_at" = excluded."synced_at"`,
		s.scope.Environment,
		s.scope.Account,
		id,
		lookupFieldValue(obj, "customers_id"),
		string(data),
		time.Now(),
	); err != nil {
		return fmt.Errorf("insert into customers_review: %w", err)
	}

	return nil
}

// UpsertCustomersReview inserts or updates a customers_review record with domain-specific columns.
func (s *Store) UpsertCustomersReview(data json.RawMessage) error {
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil {
		return fmt.Errorf("unmarshaling customers_review: %w", err)
	}

	id := extractObjectID(obj)
	if id == "" {
		return fmt.Errorf("missing id for customers_review")
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := s.upsertGenericResourceTx(tx, "customers_review", id, data); err != nil {
		return err
	}
	if err := s.upsertCustomersReviewTx(tx, id, obj, data); err != nil {
		return err
	}

	return tx.Commit()
}

// upsertCustomersUnmaskedTx writes the typed-table portion of a customers_unmasked upsert
// inside an existing transaction. The caller is responsible for the generic
// resources insert (via upsertGenericResourceTx) and for committing the tx.
// Splitting this out lets UpsertBatch dispatch typed inserts per item without
// opening a per-item transaction.
func (s *Store) upsertCustomersUnmaskedTx(tx *sql.Tx, id string, obj map[string]any, data json.RawMessage) error {
	if _, err := tx.Exec(
		`INSERT INTO "customers_unmasked" ("scope_environment", "scope_account", "id", "customers_id", "data", "synced_at")
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT("scope_environment", "scope_account", "id") DO UPDATE SET "customers_id" = excluded."customers_id", "data" = excluded."data", "synced_at" = excluded."synced_at"`,
		s.scope.Environment,
		s.scope.Account,
		id,
		lookupFieldValue(obj, "customers_id"),
		string(data),
		time.Now(),
	); err != nil {
		return fmt.Errorf("insert into customers_unmasked: %w", err)
	}

	return nil
}

// UpsertCustomersUnmasked inserts or updates a customers_unmasked record with domain-specific columns.
func (s *Store) UpsertCustomersUnmasked(data json.RawMessage) error {
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil {
		return fmt.Errorf("unmarshaling customers_unmasked: %w", err)
	}

	id := extractObjectID(obj)
	if id == "" {
		return fmt.Errorf("missing id for customers_unmasked")
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := s.upsertGenericResourceTx(tx, "customers_unmasked", id, data); err != nil {
		return err
	}
	if err := s.upsertCustomersUnmaskedTx(tx, id, obj, data); err != nil {
		return err
	}

	return tx.Commit()
}

// upsertFundingEventPaymentsTx writes the typed-table portion of a funding_event_payments upsert
// inside an existing transaction. The caller is responsible for the generic
// resources insert (via upsertGenericResourceTx) and for committing the tx.
// Splitting this out lets UpsertBatch dispatch typed inserts per item without
// opening a per-item transaction.
func (s *Store) upsertFundingEventPaymentsTx(tx *sql.Tx, id string, obj map[string]any, data json.RawMessage) error {
	if _, err := tx.Exec(
		`INSERT INTO "funding_event_payments" ("scope_environment", "scope_account", "id", "data", "synced_at", "currency", "external_id", "funding_amount", "payment_amount", "payment_date", "payment_type", "reason", "status")
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT("scope_environment", "scope_account", "id") DO UPDATE SET "data" = excluded."data", "synced_at" = excluded."synced_at", "currency" = excluded."currency", "external_id" = excluded."external_id", "funding_amount" = excluded."funding_amount", "payment_amount" = excluded."payment_amount", "payment_date" = excluded."payment_date", "payment_type" = excluded."payment_type", "reason" = excluded."reason", "status" = excluded."status"`,
		s.scope.Environment,
		s.scope.Account,
		id,
		string(data),
		time.Now(),
		lookupFieldValue(obj, "currency"),
		lookupFieldValue(obj, "external_id"),
		lookupFieldValue(obj, "funding_amount"),
		lookupFieldValue(obj, "payment_amount"),
		lookupFieldValue(obj, "payment_date"),
		lookupFieldValue(obj, "payment_type"),
		lookupFieldValue(obj, "reason"),
		lookupFieldValue(obj, "status"),
	); err != nil {
		return fmt.Errorf("insert into funding_event_payments: %w", err)
	}

	return nil
}

// UpsertFundingEventPayments inserts or updates a funding_event_payments record with domain-specific columns.
func (s *Store) UpsertFundingEventPayments(data json.RawMessage) error {
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil {
		return fmt.Errorf("unmarshaling funding_event_payments: %w", err)
	}

	id := extractObjectID(obj)
	if id == "" {
		return fmt.Errorf("missing id for funding_event_payments")
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := s.upsertGenericResourceTx(tx, "funding-event-payments", id, data); err != nil {
		return err
	}
	if err := s.upsertFundingEventPaymentsTx(tx, id, obj, data); err != nil {
		return err
	}

	return tx.Commit()
}

// upsertFundingEventsTx writes the typed-table portion of a funding_events upsert
// inside an existing transaction. The caller is responsible for the generic
// resources insert (via upsertGenericResourceTx) and for committing the tx.
// Splitting this out lets UpsertBatch dispatch typed inserts per item without
// opening a per-item transaction.
func (s *Store) upsertFundingEventsTx(tx *sql.Tx, id string, obj map[string]any, data json.RawMessage) error {
	if _, err := tx.Exec(
		`INSERT INTO "funding_events" ("scope_environment", "scope_account", "id", "data", "synced_at", "response_type", "amount", "created_at", "direction", "event_type", "payment_count", "status", "trace_number", "transfer_date", "updated_at")
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT("scope_environment", "scope_account", "id") DO UPDATE SET "data" = excluded."data", "synced_at" = excluded."synced_at", "response_type" = excluded."response_type", "amount" = excluded."amount", "created_at" = excluded."created_at", "direction" = excluded."direction", "event_type" = excluded."event_type", "payment_count" = excluded."payment_count", "status" = excluded."status", "trace_number" = excluded."trace_number", "transfer_date" = excluded."transfer_date", "updated_at" = excluded."updated_at"`,
		s.scope.Environment,
		s.scope.Account,
		id,
		string(data),
		time.Now(),
		lookupFieldValue(obj, "response_type"),
		lookupFieldValue(obj, "amount"),
		lookupFieldValue(obj, "created_at"),
		lookupFieldValue(obj, "direction"),
		lookupFieldValue(obj, "event_type"),
		lookupFieldValue(obj, "payment_count"),
		lookupFieldValue(obj, "status"),
		lookupFieldValue(obj, "trace_number"),
		lookupFieldValue(obj, "transfer_date"),
		lookupFieldValue(obj, "updated_at"),
	); err != nil {
		return fmt.Errorf("insert into funding_events: %w", err)
	}

	return nil
}

// UpsertFundingEvents inserts or updates a funding_events record with domain-specific columns.
func (s *Store) UpsertFundingEvents(data json.RawMessage) error {
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil {
		return fmt.Errorf("unmarshaling funding_events: %w", err)
	}

	id := extractObjectID(obj)
	if id == "" {
		return fmt.Errorf("missing id for funding_events")
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := s.upsertGenericResourceTx(tx, "funding-events", id, data); err != nil {
		return err
	}
	if err := s.upsertFundingEventsTx(tx, id, obj, data); err != nil {
		return err
	}

	return tx.Commit()
}

// upsertLinkedBankAccountsTx writes the typed-table portion of a linked_bank_accounts upsert
// inside an existing transaction. The caller is responsible for the generic
// resources insert (via upsertGenericResourceTx) and for committing the tx.
// Splitting this out lets UpsertBatch dispatch typed inserts per item without
// opening a per-item transaction.
func (s *Store) upsertLinkedBankAccountsTx(tx *sql.Tx, id string, obj map[string]any, data json.RawMessage) error {
	if _, err := tx.Exec(
		`INSERT INTO "linked_bank_accounts" ("scope_environment", "scope_account", "id", "data", "synced_at", "response_type", "account_id", "created_at", "description", "platform_id", "status", "updated_at")
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT("scope_environment", "scope_account", "id") DO UPDATE SET "data" = excluded."data", "synced_at" = excluded."synced_at", "response_type" = excluded."response_type", "account_id" = excluded."account_id", "created_at" = excluded."created_at", "description" = excluded."description", "platform_id" = excluded."platform_id", "status" = excluded."status", "updated_at" = excluded."updated_at"`,
		s.scope.Environment,
		s.scope.Account,
		id,
		string(data),
		time.Now(),
		lookupFieldValue(obj, "response_type"),
		lookupFieldValue(obj, "account_id"),
		lookupFieldValue(obj, "created_at"),
		lookupFieldValue(obj, "description"),
		lookupFieldValue(obj, "platform_id"),
		lookupFieldValue(obj, "status"),
		lookupFieldValue(obj, "updated_at"),
	); err != nil {
		return fmt.Errorf("insert into linked_bank_accounts: %w", err)
	}

	return nil
}

// UpsertLinkedBankAccounts inserts or updates a linked_bank_accounts record with domain-specific columns.
func (s *Store) UpsertLinkedBankAccounts(data json.RawMessage) error {
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil {
		return fmt.Errorf("unmarshaling linked_bank_accounts: %w", err)
	}

	id := extractObjectID(obj)
	if id == "" {
		return fmt.Errorf("missing id for linked_bank_accounts")
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := s.upsertGenericResourceTx(tx, "linked-bank-accounts", id, data); err != nil {
		return err
	}
	if err := s.upsertLinkedBankAccountsTx(tx, id, obj, data); err != nil {
		return err
	}

	return tx.Commit()
}

// upsertLinkedBankAccountsCancelTx writes the typed-table portion of a linked_bank_accounts_cancel upsert
// inside an existing transaction. The caller is responsible for the generic
// resources insert (via upsertGenericResourceTx) and for committing the tx.
// Splitting this out lets UpsertBatch dispatch typed inserts per item without
// opening a per-item transaction.
func (s *Store) upsertLinkedBankAccountsCancelTx(tx *sql.Tx, id string, obj map[string]any, data json.RawMessage) error {
	if _, err := tx.Exec(
		`INSERT INTO "linked_bank_accounts_cancel" ("scope_environment", "scope_account", "id", "linked_bank_accounts_id", "data", "synced_at")
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT("scope_environment", "scope_account", "id") DO UPDATE SET "linked_bank_accounts_id" = excluded."linked_bank_accounts_id", "data" = excluded."data", "synced_at" = excluded."synced_at"`,
		s.scope.Environment,
		s.scope.Account,
		id,
		lookupFieldValue(obj, "linked_bank_accounts_id"),
		string(data),
		time.Now(),
	); err != nil {
		return fmt.Errorf("insert into linked_bank_accounts_cancel: %w", err)
	}

	return nil
}

// UpsertLinkedBankAccountsCancel inserts or updates a linked_bank_accounts_cancel record with domain-specific columns.
func (s *Store) UpsertLinkedBankAccountsCancel(data json.RawMessage) error {
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil {
		return fmt.Errorf("unmarshaling linked_bank_accounts_cancel: %w", err)
	}

	id := extractObjectID(obj)
	if id == "" {
		return fmt.Errorf("missing id for linked_bank_accounts_cancel")
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := s.upsertGenericResourceTx(tx, "linked_bank_accounts_cancel", id, data); err != nil {
		return err
	}
	if err := s.upsertLinkedBankAccountsCancelTx(tx, id, obj, data); err != nil {
		return err
	}

	return tx.Commit()
}

// upsertLinkedBankAccountsUnmaskTx writes the typed-table portion of a linked_bank_accounts_unmask upsert
// inside an existing transaction. The caller is responsible for the generic
// resources insert (via upsertGenericResourceTx) and for committing the tx.
// Splitting this out lets UpsertBatch dispatch typed inserts per item without
// opening a per-item transaction.
func (s *Store) upsertLinkedBankAccountsUnmaskTx(tx *sql.Tx, id string, obj map[string]any, data json.RawMessage) error {
	if _, err := tx.Exec(
		`INSERT INTO "linked_bank_accounts_unmask" ("scope_environment", "scope_account", "id", "linked_bank_accounts_id", "data", "synced_at")
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT("scope_environment", "scope_account", "id") DO UPDATE SET "linked_bank_accounts_id" = excluded."linked_bank_accounts_id", "data" = excluded."data", "synced_at" = excluded."synced_at"`,
		s.scope.Environment,
		s.scope.Account,
		id,
		lookupFieldValue(obj, "linked_bank_accounts_id"),
		string(data),
		time.Now(),
	); err != nil {
		return fmt.Errorf("insert into linked_bank_accounts_unmask: %w", err)
	}

	return nil
}

// UpsertLinkedBankAccountsUnmask inserts or updates a linked_bank_accounts_unmask record with domain-specific columns.
func (s *Store) UpsertLinkedBankAccountsUnmask(data json.RawMessage) error {
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil {
		return fmt.Errorf("unmarshaling linked_bank_accounts_unmask: %w", err)
	}

	id := extractObjectID(obj)
	if id == "" {
		return fmt.Errorf("missing id for linked_bank_accounts_unmask")
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := s.upsertGenericResourceTx(tx, "linked_bank_accounts_unmask", id, data); err != nil {
		return err
	}
	if err := s.upsertLinkedBankAccountsUnmaskTx(tx, id, obj, data); err != nil {
		return err
	}

	return tx.Commit()
}

// upsertOrganizationsTx writes the typed-table portion of a organizations upsert
// inside an existing transaction. The caller is responsible for the generic
// resources insert (via upsertGenericResourceTx) and for committing the tx.
// Splitting this out lets UpsertBatch dispatch typed inserts per item without
// opening a per-item transaction.
func (s *Store) upsertOrganizationsTx(tx *sql.Tx, id string, obj map[string]any, data json.RawMessage) error {
	if _, err := tx.Exec(
		`INSERT INTO "organizations" ("scope_environment", "scope_account", "id", "data", "synced_at", "response_type", "created_at", "external_id", "name", "updated_at")
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT("scope_environment", "scope_account", "id") DO UPDATE SET "data" = excluded."data", "synced_at" = excluded."synced_at", "response_type" = excluded."response_type", "created_at" = excluded."created_at", "external_id" = excluded."external_id", "name" = excluded."name", "updated_at" = excluded."updated_at"`,
		s.scope.Environment,
		s.scope.Account,
		id,
		string(data),
		time.Now(),
		lookupFieldValue(obj, "response_type"),
		lookupFieldValue(obj, "created_at"),
		lookupFieldValue(obj, "external_id"),
		lookupFieldValue(obj, "name"),
		lookupFieldValue(obj, "updated_at"),
	); err != nil {
		return fmt.Errorf("insert into organizations: %w", err)
	}

	return nil
}

// UpsertOrganizations inserts or updates a organizations record with domain-specific columns.
func (s *Store) UpsertOrganizations(data json.RawMessage) error {
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil {
		return fmt.Errorf("unmarshaling organizations: %w", err)
	}

	id := extractObjectID(obj)
	if id == "" {
		return fmt.Errorf("missing id for organizations")
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := s.upsertGenericResourceTx(tx, "organizations", id, data); err != nil {
		return err
	}
	if err := s.upsertOrganizationsTx(tx, id, obj, data); err != nil {
		return err
	}

	return tx.Commit()
}

// upsertPaykeysTx writes the typed-table portion of a paykeys upsert
// inside an existing transaction. The caller is responsible for the generic
// resources insert (via upsertGenericResourceTx) and for committing the tx.
// Splitting this out lets UpsertBatch dispatch typed inserts per item without
// opening a per-item transaction.
func (s *Store) upsertPaykeysTx(tx *sql.Tx, id string, obj map[string]any, data json.RawMessage) error {
	if _, err := tx.Exec(
		`INSERT INTO "paykeys" ("scope_environment", "scope_account", "id", "data", "synced_at", "response_type", "created_at", "customer_id", "expires_at", "external_id", "institution_name", "label", "paykey", "source", "status", "unblock_eligible", "updated_at")
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT("scope_environment", "scope_account", "id") DO UPDATE SET "data" = excluded."data", "synced_at" = excluded."synced_at", "response_type" = excluded."response_type", "created_at" = excluded."created_at", "customer_id" = excluded."customer_id", "expires_at" = excluded."expires_at", "external_id" = excluded."external_id", "institution_name" = excluded."institution_name", "label" = excluded."label", "paykey" = excluded."paykey", "source" = excluded."source", "status" = excluded."status", "unblock_eligible" = excluded."unblock_eligible", "updated_at" = excluded."updated_at"`,
		s.scope.Environment,
		s.scope.Account,
		id,
		string(data),
		time.Now(),
		lookupFieldValue(obj, "response_type"),
		lookupFieldValue(obj, "created_at"),
		lookupFieldValue(obj, "customer_id"),
		lookupFieldValue(obj, "expires_at"),
		lookupFieldValue(obj, "external_id"),
		lookupFieldValue(obj, "institution_name"),
		lookupFieldValue(obj, "label"),
		lookupFieldValue(obj, "paykey"),
		lookupFieldValue(obj, "source"),
		lookupFieldValue(obj, "status"),
		lookupFieldValue(obj, "unblock_eligible"),
		lookupFieldValue(obj, "updated_at"),
	); err != nil {
		return fmt.Errorf("insert into paykeys: %w", err)
	}

	return nil
}

// UpsertPaykeys inserts or updates a paykeys record with domain-specific columns.
func (s *Store) UpsertPaykeys(data json.RawMessage) error {
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil {
		return fmt.Errorf("unmarshaling paykeys: %w", err)
	}

	id := extractObjectID(obj)
	if id == "" {
		return fmt.Errorf("missing id for paykeys")
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := s.upsertGenericResourceTx(tx, "paykeys", id, data); err != nil {
		return err
	}
	if err := s.upsertPaykeysTx(tx, id, obj, data); err != nil {
		return err
	}

	return tx.Commit()
}

// upsertPaykeysCancelTx writes the typed-table portion of a paykeys_cancel upsert
// inside an existing transaction. The caller is responsible for the generic
// resources insert (via upsertGenericResourceTx) and for committing the tx.
// Splitting this out lets UpsertBatch dispatch typed inserts per item without
// opening a per-item transaction.
func (s *Store) upsertPaykeysCancelTx(tx *sql.Tx, id string, obj map[string]any, data json.RawMessage) error {
	if _, err := tx.Exec(
		`INSERT INTO "paykeys_cancel" ("scope_environment", "scope_account", "id", "paykeys_id", "data", "synced_at")
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT("scope_environment", "scope_account", "id") DO UPDATE SET "paykeys_id" = excluded."paykeys_id", "data" = excluded."data", "synced_at" = excluded."synced_at"`,
		s.scope.Environment,
		s.scope.Account,
		id,
		lookupFieldValue(obj, "paykeys_id"),
		string(data),
		time.Now(),
	); err != nil {
		return fmt.Errorf("insert into paykeys_cancel: %w", err)
	}

	return nil
}

// UpsertPaykeysCancel inserts or updates a paykeys_cancel record with domain-specific columns.
func (s *Store) UpsertPaykeysCancel(data json.RawMessage) error {
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil {
		return fmt.Errorf("unmarshaling paykeys_cancel: %w", err)
	}

	id := extractObjectID(obj)
	if id == "" {
		return fmt.Errorf("missing id for paykeys_cancel")
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := s.upsertGenericResourceTx(tx, "paykeys_cancel", id, data); err != nil {
		return err
	}
	if err := s.upsertPaykeysCancelTx(tx, id, obj, data); err != nil {
		return err
	}

	return tx.Commit()
}

// upsertRefreshBalanceTx writes the typed-table portion of a refresh_balance upsert
// inside an existing transaction. The caller is responsible for the generic
// resources insert (via upsertGenericResourceTx) and for committing the tx.
// Splitting this out lets UpsertBatch dispatch typed inserts per item without
// opening a per-item transaction.
func (s *Store) upsertRefreshBalanceTx(tx *sql.Tx, id string, obj map[string]any, data json.RawMessage) error {
	if _, err := tx.Exec(
		`INSERT INTO "refresh_balance" ("scope_environment", "scope_account", "id", "paykeys_id", "data", "synced_at")
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT("scope_environment", "scope_account", "id") DO UPDATE SET "paykeys_id" = excluded."paykeys_id", "data" = excluded."data", "synced_at" = excluded."synced_at"`,
		s.scope.Environment,
		s.scope.Account,
		id,
		lookupFieldValue(obj, "paykeys_id"),
		string(data),
		time.Now(),
	); err != nil {
		return fmt.Errorf("insert into refresh_balance: %w", err)
	}

	return nil
}

// UpsertRefreshBalance inserts or updates a refresh_balance record with domain-specific columns.
func (s *Store) UpsertRefreshBalance(data json.RawMessage) error {
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil {
		return fmt.Errorf("unmarshaling refresh_balance: %w", err)
	}

	id := extractObjectID(obj)
	if id == "" {
		return fmt.Errorf("missing id for refresh_balance")
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := s.upsertGenericResourceTx(tx, "refresh_balance", id, data); err != nil {
		return err
	}
	if err := s.upsertRefreshBalanceTx(tx, id, obj, data); err != nil {
		return err
	}

	return tx.Commit()
}

// upsertPaykeysRefreshReviewTx writes the typed-table portion of a paykeys_refresh_review upsert
// inside an existing transaction. The caller is responsible for the generic
// resources insert (via upsertGenericResourceTx) and for committing the tx.
// Splitting this out lets UpsertBatch dispatch typed inserts per item without
// opening a per-item transaction.
func (s *Store) upsertPaykeysRefreshReviewTx(tx *sql.Tx, id string, obj map[string]any, data json.RawMessage) error {
	if _, err := tx.Exec(
		`INSERT INTO "paykeys_refresh_review" ("scope_environment", "scope_account", "id", "paykeys_id", "data", "synced_at")
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT("scope_environment", "scope_account", "id") DO UPDATE SET "paykeys_id" = excluded."paykeys_id", "data" = excluded."data", "synced_at" = excluded."synced_at"`,
		s.scope.Environment,
		s.scope.Account,
		id,
		lookupFieldValue(obj, "paykeys_id"),
		string(data),
		time.Now(),
	); err != nil {
		return fmt.Errorf("insert into paykeys_refresh_review: %w", err)
	}

	return nil
}

// UpsertPaykeysRefreshReview inserts or updates a paykeys_refresh_review record with domain-specific columns.
func (s *Store) UpsertPaykeysRefreshReview(data json.RawMessage) error {
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil {
		return fmt.Errorf("unmarshaling paykeys_refresh_review: %w", err)
	}

	id := extractObjectID(obj)
	if id == "" {
		return fmt.Errorf("missing id for paykeys_refresh_review")
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := s.upsertGenericResourceTx(tx, "paykeys_refresh_review", id, data); err != nil {
		return err
	}
	if err := s.upsertPaykeysRefreshReviewTx(tx, id, obj, data); err != nil {
		return err
	}

	return tx.Commit()
}

// upsertRevealTx writes the typed-table portion of a reveal upsert
// inside an existing transaction. The caller is responsible for the generic
// resources insert (via upsertGenericResourceTx) and for committing the tx.
// Splitting this out lets UpsertBatch dispatch typed inserts per item without
// opening a per-item transaction.
func (s *Store) upsertRevealTx(tx *sql.Tx, id string, obj map[string]any, data json.RawMessage) error {
	if _, err := tx.Exec(
		`INSERT INTO "reveal" ("scope_environment", "scope_account", "id", "paykeys_id", "data", "synced_at")
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT("scope_environment", "scope_account", "id") DO UPDATE SET "paykeys_id" = excluded."paykeys_id", "data" = excluded."data", "synced_at" = excluded."synced_at"`,
		s.scope.Environment,
		s.scope.Account,
		id,
		lookupFieldValue(obj, "paykeys_id"),
		string(data),
		time.Now(),
	); err != nil {
		return fmt.Errorf("insert into reveal: %w", err)
	}

	return nil
}

// UpsertReveal inserts or updates a reveal record with domain-specific columns.
func (s *Store) UpsertReveal(data json.RawMessage) error {
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil {
		return fmt.Errorf("unmarshaling reveal: %w", err)
	}

	id := extractObjectID(obj)
	if id == "" {
		return fmt.Errorf("missing id for reveal")
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := s.upsertGenericResourceTx(tx, "reveal", id, data); err != nil {
		return err
	}
	if err := s.upsertRevealTx(tx, id, obj, data); err != nil {
		return err
	}

	return tx.Commit()
}

// upsertPaykeysReviewTx writes the typed-table portion of a paykeys_review upsert
// inside an existing transaction. The caller is responsible for the generic
// resources insert (via upsertGenericResourceTx) and for committing the tx.
// Splitting this out lets UpsertBatch dispatch typed inserts per item without
// opening a per-item transaction.
func (s *Store) upsertPaykeysReviewTx(tx *sql.Tx, id string, obj map[string]any, data json.RawMessage) error {
	if _, err := tx.Exec(
		`INSERT INTO "paykeys_review" ("scope_environment", "scope_account", "id", "paykeys_id", "data", "synced_at")
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT("scope_environment", "scope_account", "id") DO UPDATE SET "paykeys_id" = excluded."paykeys_id", "data" = excluded."data", "synced_at" = excluded."synced_at"`,
		s.scope.Environment,
		s.scope.Account,
		id,
		lookupFieldValue(obj, "paykeys_id"),
		string(data),
		time.Now(),
	); err != nil {
		return fmt.Errorf("insert into paykeys_review: %w", err)
	}

	return nil
}

// UpsertPaykeysReview inserts or updates a paykeys_review record with domain-specific columns.
func (s *Store) UpsertPaykeysReview(data json.RawMessage) error {
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil {
		return fmt.Errorf("unmarshaling paykeys_review: %w", err)
	}

	id := extractObjectID(obj)
	if id == "" {
		return fmt.Errorf("missing id for paykeys_review")
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := s.upsertGenericResourceTx(tx, "paykeys_review", id, data); err != nil {
		return err
	}
	if err := s.upsertPaykeysReviewTx(tx, id, obj, data); err != nil {
		return err
	}

	return tx.Commit()
}

// upsertUnblockTx writes the typed-table portion of a unblock upsert
// inside an existing transaction. The caller is responsible for the generic
// resources insert (via upsertGenericResourceTx) and for committing the tx.
// Splitting this out lets UpsertBatch dispatch typed inserts per item without
// opening a per-item transaction.
func (s *Store) upsertUnblockTx(tx *sql.Tx, id string, obj map[string]any, data json.RawMessage) error {
	if _, err := tx.Exec(
		`INSERT INTO "unblock" ("scope_environment", "scope_account", "id", "paykeys_id", "data", "synced_at")
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT("scope_environment", "scope_account", "id") DO UPDATE SET "paykeys_id" = excluded."paykeys_id", "data" = excluded."data", "synced_at" = excluded."synced_at"`,
		s.scope.Environment,
		s.scope.Account,
		id,
		lookupFieldValue(obj, "paykeys_id"),
		string(data),
		time.Now(),
	); err != nil {
		return fmt.Errorf("insert into unblock: %w", err)
	}

	return nil
}

// UpsertUnblock inserts or updates a unblock record with domain-specific columns.
func (s *Store) UpsertUnblock(data json.RawMessage) error {
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil {
		return fmt.Errorf("unmarshaling unblock: %w", err)
	}

	id := extractObjectID(obj)
	if id == "" {
		return fmt.Errorf("missing id for unblock")
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := s.upsertGenericResourceTx(tx, "unblock", id, data); err != nil {
		return err
	}
	if err := s.upsertUnblockTx(tx, id, obj, data); err != nil {
		return err
	}

	return tx.Commit()
}

// upsertPaykeysUnmaskedTx writes the typed-table portion of a paykeys_unmasked upsert
// inside an existing transaction. The caller is responsible for the generic
// resources insert (via upsertGenericResourceTx) and for committing the tx.
// Splitting this out lets UpsertBatch dispatch typed inserts per item without
// opening a per-item transaction.
func (s *Store) upsertPaykeysUnmaskedTx(tx *sql.Tx, id string, obj map[string]any, data json.RawMessage) error {
	if _, err := tx.Exec(
		`INSERT INTO "paykeys_unmasked" ("scope_environment", "scope_account", "id", "paykeys_id", "data", "synced_at")
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT("scope_environment", "scope_account", "id") DO UPDATE SET "paykeys_id" = excluded."paykeys_id", "data" = excluded."data", "synced_at" = excluded."synced_at"`,
		s.scope.Environment,
		s.scope.Account,
		id,
		lookupFieldValue(obj, "paykeys_id"),
		string(data),
		time.Now(),
	); err != nil {
		return fmt.Errorf("insert into paykeys_unmasked: %w", err)
	}

	return nil
}

// UpsertPaykeysUnmasked inserts or updates a paykeys_unmasked record with domain-specific columns.
func (s *Store) UpsertPaykeysUnmasked(data json.RawMessage) error {
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil {
		return fmt.Errorf("unmarshaling paykeys_unmasked: %w", err)
	}

	id := extractObjectID(obj)
	if id == "" {
		return fmt.Errorf("missing id for paykeys_unmasked")
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := s.upsertGenericResourceTx(tx, "paykeys_unmasked", id, data); err != nil {
		return err
	}
	if err := s.upsertPaykeysUnmaskedTx(tx, id, obj, data); err != nil {
		return err
	}

	return tx.Commit()
}

// upsertPaymentsTx writes the typed-table portion of a payments upsert
// inside an existing transaction. The caller is responsible for the generic
// resources insert (via upsertGenericResourceTx) and for committing the tx.
// Splitting this out lets UpsertBatch dispatch typed inserts per item without
// opening a per-item transaction.
func (s *Store) upsertPaymentsTx(tx *sql.Tx, id string, obj map[string]any, data json.RawMessage) error {
	if _, err := tx.Exec(
		`INSERT INTO "payments" ("scope_environment", "scope_account", "id", "data", "synced_at", "amount", "created_at", "currency", "description", "effective_at", "external_id", "funding_id", "paykey", "payment_date", "payment_type", "status", "updated_at")
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT("scope_environment", "scope_account", "id") DO UPDATE SET "data" = excluded."data", "synced_at" = excluded."synced_at", "amount" = excluded."amount", "created_at" = excluded."created_at", "currency" = excluded."currency", "description" = excluded."description", "effective_at" = excluded."effective_at", "external_id" = excluded."external_id", "funding_id" = excluded."funding_id", "paykey" = excluded."paykey", "payment_date" = excluded."payment_date", "payment_type" = excluded."payment_type", "status" = excluded."status", "updated_at" = excluded."updated_at"`,
		s.scope.Environment,
		s.scope.Account,
		id,
		string(data),
		time.Now(),
		lookupFieldValue(obj, "amount"),
		lookupFieldValue(obj, "created_at"),
		lookupFieldValue(obj, "currency"),
		lookupFieldValue(obj, "description"),
		lookupFieldValue(obj, "effective_at"),
		lookupFieldValue(obj, "external_id"),
		lookupFieldValue(obj, "funding_id"),
		lookupFieldValue(obj, "paykey"),
		lookupFieldValue(obj, "payment_date"),
		lookupFieldValue(obj, "payment_type"),
		lookupFieldValue(obj, "status"),
		lookupFieldValue(obj, "updated_at"),
	); err != nil {
		return fmt.Errorf("insert into payments: %w", err)
	}

	return nil
}

// UpsertPayments inserts or updates a payments record with domain-specific columns.
func (s *Store) UpsertPayments(data json.RawMessage) error {
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil {
		return fmt.Errorf("unmarshaling payments: %w", err)
	}

	id := extractObjectID(obj)
	if id == "" {
		return fmt.Errorf("missing id for payments")
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := s.upsertGenericResourceTx(tx, "payments", id, data); err != nil {
		return err
	}
	if err := s.upsertPaymentsTx(tx, id, obj, data); err != nil {
		return err
	}

	return tx.Commit()
}

// upsertPayoutsTx writes the typed-table portion of a payouts upsert
// inside an existing transaction. The caller is responsible for the generic
// resources insert (via upsertGenericResourceTx) and for committing the tx.
// Splitting this out lets UpsertBatch dispatch typed inserts per item without
// opening a per-item transaction.
func (s *Store) upsertPayoutsTx(tx *sql.Tx, id string, obj map[string]any, data json.RawMessage) error {
	if _, err := tx.Exec(
		`INSERT INTO "payouts" ("scope_environment", "scope_account", "id", "data", "synced_at", "response_type")
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT("scope_environment", "scope_account", "id") DO UPDATE SET "data" = excluded."data", "synced_at" = excluded."synced_at", "response_type" = excluded."response_type"`,
		s.scope.Environment,
		s.scope.Account,
		id,
		string(data),
		time.Now(),
		lookupFieldValue(obj, "response_type"),
	); err != nil {
		return fmt.Errorf("insert into payouts: %w", err)
	}

	return nil
}

// UpsertPayouts inserts or updates a payouts record with domain-specific columns.
func (s *Store) UpsertPayouts(data json.RawMessage) error {
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil {
		return fmt.Errorf("unmarshaling payouts: %w", err)
	}

	id := extractObjectID(obj)
	if id == "" {
		return fmt.Errorf("missing id for payouts")
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := s.upsertGenericResourceTx(tx, "payouts", id, data); err != nil {
		return err
	}
	if err := s.upsertPayoutsTx(tx, id, obj, data); err != nil {
		return err
	}

	return tx.Commit()
}

// upsertPayoutsCancelTx writes the typed-table portion of a payouts_cancel upsert
// inside an existing transaction. The caller is responsible for the generic
// resources insert (via upsertGenericResourceTx) and for committing the tx.
// Splitting this out lets UpsertBatch dispatch typed inserts per item without
// opening a per-item transaction.
func (s *Store) upsertPayoutsCancelTx(tx *sql.Tx, id string, obj map[string]any, data json.RawMessage) error {
	if _, err := tx.Exec(
		`INSERT INTO "payouts_cancel" ("scope_environment", "scope_account", "id", "payouts_id", "data", "synced_at")
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT("scope_environment", "scope_account", "id") DO UPDATE SET "payouts_id" = excluded."payouts_id", "data" = excluded."data", "synced_at" = excluded."synced_at"`,
		s.scope.Environment,
		s.scope.Account,
		id,
		lookupFieldValue(obj, "payouts_id"),
		string(data),
		time.Now(),
	); err != nil {
		return fmt.Errorf("insert into payouts_cancel: %w", err)
	}

	return nil
}

// UpsertPayoutsCancel inserts or updates a payouts_cancel record with domain-specific columns.
func (s *Store) UpsertPayoutsCancel(data json.RawMessage) error {
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil {
		return fmt.Errorf("unmarshaling payouts_cancel: %w", err)
	}

	id := extractObjectID(obj)
	if id == "" {
		return fmt.Errorf("missing id for payouts_cancel")
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := s.upsertGenericResourceTx(tx, "payouts_cancel", id, data); err != nil {
		return err
	}
	if err := s.upsertPayoutsCancelTx(tx, id, obj, data); err != nil {
		return err
	}

	return tx.Commit()
}

// upsertPayoutsHoldTx writes the typed-table portion of a payouts_hold upsert
// inside an existing transaction. The caller is responsible for the generic
// resources insert (via upsertGenericResourceTx) and for committing the tx.
// Splitting this out lets UpsertBatch dispatch typed inserts per item without
// opening a per-item transaction.
func (s *Store) upsertPayoutsHoldTx(tx *sql.Tx, id string, obj map[string]any, data json.RawMessage) error {
	if _, err := tx.Exec(
		`INSERT INTO "payouts_hold" ("scope_environment", "scope_account", "id", "payouts_id", "data", "synced_at")
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT("scope_environment", "scope_account", "id") DO UPDATE SET "payouts_id" = excluded."payouts_id", "data" = excluded."data", "synced_at" = excluded."synced_at"`,
		s.scope.Environment,
		s.scope.Account,
		id,
		lookupFieldValue(obj, "payouts_id"),
		string(data),
		time.Now(),
	); err != nil {
		return fmt.Errorf("insert into payouts_hold: %w", err)
	}

	return nil
}

// UpsertPayoutsHold inserts or updates a payouts_hold record with domain-specific columns.
func (s *Store) UpsertPayoutsHold(data json.RawMessage) error {
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil {
		return fmt.Errorf("unmarshaling payouts_hold: %w", err)
	}

	id := extractObjectID(obj)
	if id == "" {
		return fmt.Errorf("missing id for payouts_hold")
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := s.upsertGenericResourceTx(tx, "payouts_hold", id, data); err != nil {
		return err
	}
	if err := s.upsertPayoutsHoldTx(tx, id, obj, data); err != nil {
		return err
	}

	return tx.Commit()
}

// upsertPayoutsReleaseTx writes the typed-table portion of a payouts_release upsert
// inside an existing transaction. The caller is responsible for the generic
// resources insert (via upsertGenericResourceTx) and for committing the tx.
// Splitting this out lets UpsertBatch dispatch typed inserts per item without
// opening a per-item transaction.
func (s *Store) upsertPayoutsReleaseTx(tx *sql.Tx, id string, obj map[string]any, data json.RawMessage) error {
	if _, err := tx.Exec(
		`INSERT INTO "payouts_release" ("scope_environment", "scope_account", "id", "payouts_id", "data", "synced_at")
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT("scope_environment", "scope_account", "id") DO UPDATE SET "payouts_id" = excluded."payouts_id", "data" = excluded."data", "synced_at" = excluded."synced_at"`,
		s.scope.Environment,
		s.scope.Account,
		id,
		lookupFieldValue(obj, "payouts_id"),
		string(data),
		time.Now(),
	); err != nil {
		return fmt.Errorf("insert into payouts_release: %w", err)
	}

	return nil
}

// UpsertPayoutsRelease inserts or updates a payouts_release record with domain-specific columns.
func (s *Store) UpsertPayoutsRelease(data json.RawMessage) error {
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil {
		return fmt.Errorf("unmarshaling payouts_release: %w", err)
	}

	id := extractObjectID(obj)
	if id == "" {
		return fmt.Errorf("missing id for payouts_release")
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := s.upsertGenericResourceTx(tx, "payouts_release", id, data); err != nil {
		return err
	}
	if err := s.upsertPayoutsReleaseTx(tx, id, obj, data); err != nil {
		return err
	}

	return tx.Commit()
}

// upsertPayoutsResubmitTx writes the typed-table portion of a payouts_resubmit upsert
// inside an existing transaction. The caller is responsible for the generic
// resources insert (via upsertGenericResourceTx) and for committing the tx.
// Splitting this out lets UpsertBatch dispatch typed inserts per item without
// opening a per-item transaction.
func (s *Store) upsertPayoutsResubmitTx(tx *sql.Tx, id string, obj map[string]any, data json.RawMessage) error {
	if _, err := tx.Exec(
		`INSERT INTO "payouts_resubmit" ("scope_environment", "scope_account", "id", "payouts_id", "data", "synced_at")
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT("scope_environment", "scope_account", "id") DO UPDATE SET "payouts_id" = excluded."payouts_id", "data" = excluded."data", "synced_at" = excluded."synced_at"`,
		s.scope.Environment,
		s.scope.Account,
		id,
		lookupFieldValue(obj, "payouts_id"),
		string(data),
		time.Now(),
	); err != nil {
		return fmt.Errorf("insert into payouts_resubmit: %w", err)
	}

	return nil
}

// UpsertPayoutsResubmit inserts or updates a payouts_resubmit record with domain-specific columns.
func (s *Store) UpsertPayoutsResubmit(data json.RawMessage) error {
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil {
		return fmt.Errorf("unmarshaling payouts_resubmit: %w", err)
	}

	id := extractObjectID(obj)
	if id == "" {
		return fmt.Errorf("missing id for payouts_resubmit")
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := s.upsertGenericResourceTx(tx, "payouts_resubmit", id, data); err != nil {
		return err
	}
	if err := s.upsertPayoutsResubmitTx(tx, id, obj, data); err != nil {
		return err
	}

	return tx.Commit()
}

// upsertPayoutsUnmaskTx writes the typed-table portion of a payouts_unmask upsert
// inside an existing transaction. The caller is responsible for the generic
// resources insert (via upsertGenericResourceTx) and for committing the tx.
// Splitting this out lets UpsertBatch dispatch typed inserts per item without
// opening a per-item transaction.
func (s *Store) upsertPayoutsUnmaskTx(tx *sql.Tx, id string, obj map[string]any, data json.RawMessage) error {
	if _, err := tx.Exec(
		`INSERT INTO "payouts_unmask" ("scope_environment", "scope_account", "id", "payouts_id", "data", "synced_at")
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT("scope_environment", "scope_account", "id") DO UPDATE SET "payouts_id" = excluded."payouts_id", "data" = excluded."data", "synced_at" = excluded."synced_at"`,
		s.scope.Environment,
		s.scope.Account,
		id,
		lookupFieldValue(obj, "payouts_id"),
		string(data),
		time.Now(),
	); err != nil {
		return fmt.Errorf("insert into payouts_unmask: %w", err)
	}

	return nil
}

// UpsertPayoutsUnmask inserts or updates a payouts_unmask record with domain-specific columns.
func (s *Store) UpsertPayoutsUnmask(data json.RawMessage) error {
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil {
		return fmt.Errorf("unmarshaling payouts_unmask: %w", err)
	}

	id := extractObjectID(obj)
	if id == "" {
		return fmt.Errorf("missing id for payouts_unmask")
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := s.upsertGenericResourceTx(tx, "payouts_unmask", id, data); err != nil {
		return err
	}
	if err := s.upsertPayoutsUnmaskTx(tx, id, obj, data); err != nil {
		return err
	}

	return tx.Commit()
}

// upsertRepresentativesTx writes the typed-table portion of a representatives upsert
// inside an existing transaction. The caller is responsible for the generic
// resources insert (via upsertGenericResourceTx) and for committing the tx.
// Splitting this out lets UpsertBatch dispatch typed inserts per item without
// opening a per-item transaction.
func (s *Store) upsertRepresentativesTx(tx *sql.Tx, id string, obj map[string]any, data json.RawMessage) error {
	if _, err := tx.Exec(
		`INSERT INTO "representatives" ("scope_environment", "scope_account", "id", "data", "synced_at", "response_type", "account_id", "created_at", "dob", "email", "external_id", "first_name", "last_name", "mobile_number", "name", "phone", "ssn_last4", "status", "updated_at", "user_id")
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT("scope_environment", "scope_account", "id") DO UPDATE SET "data" = excluded."data", "synced_at" = excluded."synced_at", "response_type" = excluded."response_type", "account_id" = excluded."account_id", "created_at" = excluded."created_at", "dob" = excluded."dob", "email" = excluded."email", "external_id" = excluded."external_id", "first_name" = excluded."first_name", "last_name" = excluded."last_name", "mobile_number" = excluded."mobile_number", "name" = excluded."name", "phone" = excluded."phone", "ssn_last4" = excluded."ssn_last4", "status" = excluded."status", "updated_at" = excluded."updated_at", "user_id" = excluded."user_id"`,
		s.scope.Environment,
		s.scope.Account,
		id,
		string(data),
		time.Now(),
		lookupFieldValue(obj, "response_type"),
		lookupFieldValue(obj, "account_id"),
		lookupFieldValue(obj, "created_at"),
		lookupFieldValue(obj, "dob"),
		lookupFieldValue(obj, "email"),
		lookupFieldValue(obj, "external_id"),
		lookupFieldValue(obj, "first_name"),
		lookupFieldValue(obj, "last_name"),
		lookupFieldValue(obj, "mobile_number"),
		lookupFieldValue(obj, "name"),
		lookupFieldValue(obj, "phone"),
		lookupFieldValue(obj, "ssn_last4"),
		lookupFieldValue(obj, "status"),
		lookupFieldValue(obj, "updated_at"),
		lookupFieldValue(obj, "user_id"),
	); err != nil {
		return fmt.Errorf("insert into representatives: %w", err)
	}

	return nil
}

// UpsertRepresentatives inserts or updates a representatives record with domain-specific columns.
func (s *Store) UpsertRepresentatives(data json.RawMessage) error {
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil {
		return fmt.Errorf("unmarshaling representatives: %w", err)
	}

	id := extractObjectID(obj)
	if id == "" {
		return fmt.Errorf("missing id for representatives")
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := s.upsertGenericResourceTx(tx, "representatives", id, data); err != nil {
		return err
	}
	if err := s.upsertRepresentativesTx(tx, id, obj, data); err != nil {
		return err
	}

	return tx.Commit()
}

// upsertRepresentativesUnmaskTx writes the typed-table portion of a representatives_unmask upsert
// inside an existing transaction. The caller is responsible for the generic
// resources insert (via upsertGenericResourceTx) and for committing the tx.
// Splitting this out lets UpsertBatch dispatch typed inserts per item without
// opening a per-item transaction.
func (s *Store) upsertRepresentativesUnmaskTx(tx *sql.Tx, id string, obj map[string]any, data json.RawMessage) error {
	if _, err := tx.Exec(
		`INSERT INTO "representatives_unmask" ("scope_environment", "scope_account", "id", "representatives_id", "data", "synced_at")
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT("scope_environment", "scope_account", "id") DO UPDATE SET "representatives_id" = excluded."representatives_id", "data" = excluded."data", "synced_at" = excluded."synced_at"`,
		s.scope.Environment,
		s.scope.Account,
		id,
		lookupFieldValue(obj, "representatives_id"),
		string(data),
		time.Now(),
	); err != nil {
		return fmt.Errorf("insert into representatives_unmask: %w", err)
	}

	return nil
}

// UpsertRepresentativesUnmask inserts or updates a representatives_unmask record with domain-specific columns.
func (s *Store) UpsertRepresentativesUnmask(data json.RawMessage) error {
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil {
		return fmt.Errorf("unmarshaling representatives_unmask: %w", err)
	}

	id := extractObjectID(obj)
	if id == "" {
		return fmt.Errorf("missing id for representatives_unmask")
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := s.upsertGenericResourceTx(tx, "representatives_unmask", id, data); err != nil {
		return err
	}
	if err := s.upsertRepresentativesUnmaskTx(tx, id, obj, data); err != nil {
		return err
	}

	return tx.Commit()
}

// resourceIDFieldOverrides projects per-resource IDField (set by the profiler
// from x-resource-id or response-schema fallback) into a runtime lookup map.
// UpsertBatch consults this first so the templated path wins over the
// generic fallback list. Empty when no resource declared an override; the
// runtime fallback list still applies.
//
// Includes both flat resources and dependent (parent-child) resources so a
// child path-item annotated with x-resource-id resolves the same as a flat
// path-item.
var resourceIDFieldOverrides = map[string]string{
	"accounts":             "id",
	"capability_requests":  "id",
	"customers":            "id",
	"funding-events":       "id",
	"linked-bank-accounts": "id",
	"organizations":        "id",
	"paykeys":              "id",
	"payments":             "id",
	"representatives":      "id",
}

// genericIDFieldFallbacks is the runtime safety net for resources that did
// NOT receive a templated IDField. API-specific names belong in spec
// annotations (x-resource-id), not this list. Order matters: vendor
// identifier names (gid, sid, uid, uuid, guid) take precedence over `name`
// so APIs like Asana (gid) and Twilio (sid) don't fall through to a display
// field and upsert on names — see #1394.
var genericIDFieldFallbacks = []string{"id", "ID", "gid", "sid", "uid", "uuid", "guid", "name", "slug", "key", "code"}

func extractBatchItemID(resourceType string, obj map[string]any) string {
	if override, ok := resourceIDFieldOverrides[resourceType]; ok && override != "" {
		if v := lookupFieldValue(obj, override); v != nil {
			s := fmt.Sprintf("%v", v)
			if s != "" && s != "<nil>" {
				return s
			}
		}
	}
	for _, key := range genericIDFieldFallbacks {
		if v := lookupFieldValue(obj, key); v != nil {
			s := fmt.Sprintf("%v", v)
			if s != "" && s != "<nil>" {
				return s
			}
		}
	}
	return ""
}

// HasExtractableID reports whether item is a JSON object with a primary key
// field recognized by UpsertBatch for resourceType.
func HasExtractableID(resourceType string, item json.RawMessage) bool {
	var obj map[string]any
	if err := json.Unmarshal(item, &obj); err != nil {
		return false
	}
	return extractBatchItemID(resourceType, obj) != ""
}

// UpsertBatchResult counts what one UpsertBatchWithStats call did with its items.
type UpsertBatchResult struct {
	// Stored counts rows landed in the generic resources table.
	Stored int
	// ExtractFailures counts JSON objects with no extractable primary key.
	ExtractFailures int
	// TypedFailures counts stored rows whose typed-table insert failed, so
	// readers of the typed table (analytics, dependent sync) cannot see them.
	TypedFailures int
}

// UpsertBatch is UpsertBatchWithStats for callers that only need
// (stored, extractFailures, err).
func (s *Store) UpsertBatch(resourceType string, items []json.RawMessage) (int, int, error) {
	result, err := s.UpsertBatchWithStats(resourceType, items)
	return result.Stored, result.ExtractFailures, err
}

// UpsertBatchWithStats inserts or replaces multiple records in a single
// transaction. callers (sync.go.tmpl) compare the result against len(items)
// to emit the per-item primary_key_unresolved warning and the F4b
// stored_count_zero_after_extraction probe, and refuse to certify a sync as
// complete when a typed-table insert failed.
//
// For resource types that have a domain-specific typed table, the per-item
// generic insert is followed by a dispatch to the matching upsert<Pascal>Tx
// inside the same transaction. Without that dispatch, paginated syncs would
// only populate the generic resources table — typed tables (and indexed
// columns like parent_id added by dependent-resource sync) would stay empty.
//
// Each typed-table dispatch runs inside a per-item SAVEPOINT so a constraint
// failure in the typed insert (e.g. NOT NULL parent FK when the generator
// didn't populate the parent path placeholder) rolls back only that typed
// upsert. The generic resources row inserted just above it survives the
// rollback, so successful API fetches never strand in memory because one
// downstream typed table is misconfigured. Failures are counted in the
// result and surfaced via a trailing stderr warning rather than aborting
// the batch.
func (s *Store) UpsertBatchWithStats(resourceType string, items []json.RawMessage) (UpsertBatchResult, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	var result UpsertBatchResult
	tx, err := s.db.Begin()
	if err != nil {
		return result, fmt.Errorf("starting batch transaction: %w", err)
	}
	defer tx.Rollback()

	var skippedCount int
	for i, item := range items {
		var obj map[string]any
		if err := json.Unmarshal(item, &obj); err != nil {
			skippedCount++
			continue
		}
		// Templated IDField wins; generic fallback list runs second when
		// the override is empty OR the override field is absent on this
		// particular item (response shape mismatches happen even when the
		// spec declares x-resource-id).
		id := extractBatchItemID(resourceType, obj)
		if id == "" {
			skippedCount++
			result.ExtractFailures++
			continue
		}

		if resourceType == "capability_requests" {
			item, err = normalizeCapabilityRequest(context.Background(), tx, obj, item)
			if err != nil {
				return result, fmt.Errorf("normalizing capability request %s: %w", id, err)
			}
		}
		if err := s.upsertGenericResourceTx(tx, resourceType, id, item); err != nil {
			// Return the running stored count rather than zero so callers
			// inspecting partial progress on failure see what already
			// landed in earlier loop iterations.
			return result, fmt.Errorf("upserting %s/%s: %w", resourceType, id, err)
		}
		result.Stored++

		savepoint := fmt.Sprintf("pp_typed_%d", i)
		if _, err := tx.Exec("SAVEPOINT " + savepoint); err != nil {
			return result, fmt.Errorf("savepoint begin for %s/%s: %w", resourceType, id, err)
		}

		var typedErr error
		switch resourceType {
		case "accounts":
			typedErr = s.upsertAccountsTx(tx, id, obj, item)
		case "capability_requests":
			typedErr = s.upsertCapabilityRequestsTx(tx, id, obj, item)
		case "onboard":
			typedErr = s.upsertOnboardTx(tx, id, obj, item)
		case "simulate":
			typedErr = s.upsertSimulateTx(tx, id, obj, item)
		case "bridge":
			typedErr = s.upsertBridgeTx(tx, id, obj, item)
		case "charges":
			typedErr = s.upsertChargesTx(tx, id, obj, item)
		case "charges_cancel":
			typedErr = s.upsertChargesCancelTx(tx, id, obj, item)
		case "charges_hold":
			typedErr = s.upsertChargesHoldTx(tx, id, obj, item)
		case "charges_release":
			typedErr = s.upsertChargesReleaseTx(tx, id, obj, item)
		case "charges_resubmit":
			typedErr = s.upsertChargesResubmitTx(tx, id, obj, item)
		case "charges_unmask":
			typedErr = s.upsertChargesUnmaskTx(tx, id, obj, item)
		case "customers":
			typedErr = s.upsertCustomersTx(tx, id, obj, item)
		case "customers_refresh_review":
			typedErr = s.upsertCustomersRefreshReviewTx(tx, id, obj, item)
		case "customers_review":
			typedErr = s.upsertCustomersReviewTx(tx, id, obj, item)
		case "customers_unmasked":
			typedErr = s.upsertCustomersUnmaskedTx(tx, id, obj, item)
		case "funding-event-payments":
			typedErr = s.upsertFundingEventPaymentsTx(tx, id, obj, item)
		case "funding-events":
			typedErr = s.upsertFundingEventsTx(tx, id, obj, item)
		case "linked-bank-accounts":
			typedErr = s.upsertLinkedBankAccountsTx(tx, id, obj, item)
		case "linked_bank_accounts_cancel":
			typedErr = s.upsertLinkedBankAccountsCancelTx(tx, id, obj, item)
		case "linked_bank_accounts_unmask":
			typedErr = s.upsertLinkedBankAccountsUnmaskTx(tx, id, obj, item)
		case "organizations":
			typedErr = s.upsertOrganizationsTx(tx, id, obj, item)
		case "paykeys":
			typedErr = s.upsertPaykeysTx(tx, id, obj, item)
		case "paykeys_cancel":
			typedErr = s.upsertPaykeysCancelTx(tx, id, obj, item)
		case "refresh_balance":
			typedErr = s.upsertRefreshBalanceTx(tx, id, obj, item)
		case "paykeys_refresh_review":
			typedErr = s.upsertPaykeysRefreshReviewTx(tx, id, obj, item)
		case "reveal":
			typedErr = s.upsertRevealTx(tx, id, obj, item)
		case "paykeys_review":
			typedErr = s.upsertPaykeysReviewTx(tx, id, obj, item)
		case "unblock":
			typedErr = s.upsertUnblockTx(tx, id, obj, item)
		case "paykeys_unmasked":
			typedErr = s.upsertPaykeysUnmaskedTx(tx, id, obj, item)
		case "payments":
			typedErr = s.upsertPaymentsTx(tx, id, obj, item)
		case "payouts":
			typedErr = s.upsertPayoutsTx(tx, id, obj, item)
		case "payouts_cancel":
			typedErr = s.upsertPayoutsCancelTx(tx, id, obj, item)
		case "payouts_hold":
			typedErr = s.upsertPayoutsHoldTx(tx, id, obj, item)
		case "payouts_release":
			typedErr = s.upsertPayoutsReleaseTx(tx, id, obj, item)
		case "payouts_resubmit":
			typedErr = s.upsertPayoutsResubmitTx(tx, id, obj, item)
		case "payouts_unmask":
			typedErr = s.upsertPayoutsUnmaskTx(tx, id, obj, item)
		case "representatives":
			typedErr = s.upsertRepresentativesTx(tx, id, obj, item)
		case "representatives_unmask":
			typedErr = s.upsertRepresentativesUnmaskTx(tx, id, obj, item)
		}

		if typedErr != nil {
			if _, rbErr := tx.Exec("ROLLBACK TO SAVEPOINT " + savepoint); rbErr != nil {
				return result, fmt.Errorf("rollback to savepoint for %s/%s (typed err: %w): %w", resourceType, id, typedErr, rbErr)
			}
			if _, relErr := tx.Exec("RELEASE SAVEPOINT " + savepoint); relErr != nil {
				return result, fmt.Errorf("release savepoint after rollback for %s/%s: %w", resourceType, id, relErr)
			}
			result.TypedFailures++
			continue
		}
		if _, err := tx.Exec("RELEASE SAVEPOINT " + savepoint); err != nil {
			return result, fmt.Errorf("release savepoint for %s/%s: %w", resourceType, id, err)
		}
	}

	// Warn when most items in a batch lack an extractable ID — this likely
	// means the API uses a primary key field we don't recognize yet.
	if skippedCount > 0 && len(items) > 0 && skippedCount*2 > len(items) {
		fmt.Fprintf(os.Stderr, "warning: %d/%d %s items skipped (no extractable ID field found)\n", skippedCount, len(items), resourceType)
	}
	// Surface typed-table failures without aborting the batch. Generic rows
	// already committed; only the typed projection failed.
	if result.TypedFailures > 0 {
		fmt.Fprintf(os.Stderr, "warning: %d/%d %s items: typed-table upsert failed; generic resources rows preserved\n", result.TypedFailures, len(items), resourceType)
	}

	if err := tx.Commit(); err != nil {
		return UpsertBatchResult{ExtractFailures: result.ExtractFailures}, err
	}
	return result, nil
}

type SyncStatus string

const (
	SyncStatusComplete    SyncStatus = "complete"
	SyncStatusIncomplete  SyncStatus = "incomplete"
	SyncStatusCapped      SyncStatus = "capped"
	SyncStatusDenied      SyncStatus = "denied"
	SyncStatusError       SyncStatus = "error"
	SyncStatusUnknown     SyncStatus = "unknown"
	SyncStatusNeverSynced SyncStatus = "never_synced"
)

func syncDetail(detail string) string {
	if detail == "" {
		return ""
	}
	text, _ := cliutil.TruncateUTF8(cliutil.RedactCredentials(detail), 512)
	return text
}

func (s *Store) SaveSyncState(resourceType, cursor string, count int) error {
	if cursor != "" {
		return s.SaveSyncResult(resourceType, cursor, count, SyncStatusIncomplete, "resumable_cursor", "")
	}
	return s.SaveSyncResult(resourceType, cursor, count, SyncStatusComplete, "", "")
}

func (s *Store) SaveSyncResult(resourceType, cursor string, count int, status SyncStatus, reason, detail string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err := s.db.Exec(
		`INSERT INTO sync_state (scope_environment, scope_account, resource_type, last_cursor, last_synced_at, total_count, sync_status, status_reason, error_detail)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(scope_environment, scope_account, resource_type) DO UPDATE SET last_cursor = excluded.last_cursor,
		 last_synced_at = excluded.last_synced_at, total_count = excluded.total_count,
		 sync_status = excluded.sync_status, status_reason = excluded.status_reason, error_detail = excluded.error_detail`,
		s.scope.Environment, s.scope.Account, resourceType, cursor, time.Now().UTC(), count, status, reason, syncDetail(detail),
	)
	return err
}

func (s *Store) RecordSyncFailure(resourceType string, status SyncStatus, reason, detail string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err := s.db.Exec(
		`INSERT INTO sync_state (scope_environment, scope_account, resource_type, last_cursor, sync_status, status_reason, error_detail)
		 VALUES (?, ?, ?, '', ?, ?, ?)
		 ON CONFLICT(scope_environment, scope_account, resource_type) DO UPDATE SET
		 sync_status = excluded.sync_status, status_reason = excluded.status_reason, error_detail = excluded.error_detail`,
		s.scope.Environment, s.scope.Account, resourceType, status, reason, syncDetail(detail))
	return err
}

func (s *Store) ClearSyncCursor(resourceType string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err := s.db.Exec(
		`UPDATE sync_state SET last_cursor = '', sync_status = ?, status_reason = 'in_progress', error_detail = ''
		 WHERE scope_environment = ? AND scope_account = ? AND resource_type = ?`,
		SyncStatusIncomplete, s.scope.Environment, s.scope.Account, resourceType)
	return err
}

func (s *Store) GetSyncState(resourceType string) (cursor string, lastSynced time.Time, count int, err error) {
	state, err := s.GetSyncStateRecord(resourceType)
	return state.LastCursor, state.LastSyncedAt.Time, state.TotalCount, err
}

// ListIDs returns all IDs from a resource's domain table, or from the generic
// resources table if no domain table exists. Used by dependent sync to iterate parents.
//
// resourceType is never interpolated into SQL directly. We resolve it to a real
// table name via a parameterized sqlite_master lookup; only that trusted name is
// substituted (double-quoted) into the SELECT. Callers may pass any string.
func (s *Store) ListIDs(resourceType string) ([]string, error) {
	var table string
	err := s.db.QueryRow(
		`SELECT name FROM sqlite_master WHERE type='table' AND name=?`,
		resourceType,
	).Scan(&table)
	var rows *sql.Rows
	if err == nil && table != "" {
		rows, err = s.db.Query(fmt.Sprintf(`SELECT id FROM "%s" WHERE scope_environment = ? AND scope_account = ?`, strings.ReplaceAll(table, `"`, `""`)), s.scope.Environment, s.scope.Account)
	}
	if err != nil || table == "" {
		// Fall back to generic resources table
		rows, err = s.db.Query("SELECT id FROM resources WHERE scope_environment = ? AND scope_account = ? AND resource_type = ?", s.scope.Environment, s.scope.Account, resourceType)
		if err != nil {
			return nil, err
		}
	}
	defer rows.Close()

	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			continue
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// ListField returns values of a named field from a resource's domain table,
// or from the generic resources table via json_extract when no typed column
// exists. Used by dependent sync to iterate parents when an endpoint
// walker extracts a non-PK field for the child path's placeholder.
//
// Defense in depth: field is validated against validIdentifierRE at entry
// — the regex pins it to SQL-safe identifier shape covering both the
// typed-column primary path AND the json_extract fallback (where
// pragma_table_info validation would never run if the parent's domain
// table doesn't exist yet). resourceType is never interpolated into SQL
// directly; we resolve it to a real table name via a parameterized
// sqlite_master lookup. Only validated names are substituted
// (double-quoted) into the SELECT. Mirrors ListIDs's defense pattern so
// callers may pass any string.
func (s *Store) ListField(resourceType, field string) ([]string, error) {
	if !validIdentifierRE.MatchString(field) {
		return nil, fmt.Errorf("ListField: invalid field name %q (must match %s)", field, validIdentifierRE.String())
	}
	var table string
	err := s.db.QueryRow(
		`SELECT name FROM sqlite_master WHERE type='table' AND name=?`,
		resourceType,
	).Scan(&table)
	var rows *sql.Rows
	if err == nil && table != "" {
		// Validate the column exists on the resolved table before splicing
		// it into the SELECT. pragma_table_info is parameterizable.
		var colName string
		colErr := s.db.QueryRow(
			`SELECT name FROM pragma_table_info(?) WHERE name=?`,
			table, field,
		).Scan(&colName)
		if colErr == nil && colName != "" {
			qTable := strings.ReplaceAll(table, `"`, `""`)
			qCol := strings.ReplaceAll(colName, `"`, `""`)
			// DISTINCT: callers iterate the returned values as parent keys
			// for child-resource fan-out. Multiple parent rows sharing a
			// key_field value (legal for non-PK fields) would otherwise
			// cause the child endpoint to be fetched once per duplicate row.
			rows, err = s.db.Query(fmt.Sprintf(
				`SELECT DISTINCT "%s" FROM "%s" WHERE scope_environment = ? AND scope_account = ? AND "%s" IS NOT NULL AND "%s" != ''`,
				qCol, qTable, qCol, qCol,
			), s.scope.Environment, s.scope.Account)
		} else {
			err = colErr
		}
	}
	if err != nil || rows == nil {
		// Fall back to generic resources table via json_extract. Path is
		// Sprintf'd into the SQL string.
		// DISTINCT for the same reason as the typed-column path above.
		fallback := fmt.Sprintf( //nolint:gosec // field is pinned to identifier shape by validIdentifierRE at entry
			`SELECT DISTINCT json_extract(data, '$.%s') FROM resources WHERE scope_environment = ? AND scope_account = ? AND resource_type = ? AND json_extract(data, '$.%s') IS NOT NULL`,
			field, field,
		)
		rows, err = s.db.Query(fallback, s.scope.Environment, s.scope.Account, resourceType)
		if err != nil {
			return nil, err
		}
	}
	defer rows.Close()

	var values []string
	for rows.Next() {
		var v sql.NullString
		if err := rows.Scan(&v); err == nil && v.Valid && v.String != "" {
			values = append(values, v.String)
		}
	}
	return values, rows.Err()
}

func (s *Store) Count(resourceType string) (int, error) {
	var count int
	err := s.db.QueryRow(
		`SELECT COUNT(*) FROM resources WHERE scope_environment = ? AND scope_account = ? AND resource_type = ?`,
		s.scope.Environment, s.scope.Account, resourceType,
	).Scan(&count)
	return count, err
}

func (s *Store) Status() (map[string]int, error) {
	rows, err := s.db.Query(
		`SELECT resource_type, COUNT(*) FROM resources WHERE scope_environment = ? AND scope_account = ? GROUP BY resource_type ORDER BY resource_type`,
		s.scope.Environment, s.scope.Account,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	status := make(map[string]int)
	for rows.Next() {
		var rt string
		var count int
		if err := rows.Scan(&rt, &count); err != nil {
			return nil, err
		}
		status[rt] = count
	}
	return status, rows.Err()
}

// HiddenLegacyCount reports resources stored before local scoping. They
// stay in the file but belong to no scope, so no read can return them.
func (s *Store) HiddenLegacyCount() (int, error) {
	var count int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM resources WHERE scope_environment = ''`).Scan(&count)
	return count, err
}

// SyncState is one resource's sync checkpoint in the store's scope.
type SyncState struct {
	ResourceType string
	TotalCount   int
	LastSyncedAt sql.NullTime
	LastCursor   string
	Status       SyncStatus
	Reason       string
	ErrorDetail  string
}

const selectSyncState = `SELECT resource_type, COALESCE(total_count, 0), last_synced_at,
	COALESCE(last_cursor, ''), sync_status, status_reason, error_detail
	FROM sync_state WHERE scope_environment = ? AND scope_account = ?`

func scanSyncState(row interface{ Scan(...any) error }) (SyncState, error) {
	var state SyncState
	err := row.Scan(&state.ResourceType, &state.TotalCount, &state.LastSyncedAt, &state.LastCursor, &state.Status, &state.Reason, &state.ErrorDetail)
	if err != nil || state.Status != "" {
		return state, err
	}
	// Before v5 even capped syncs cleared the cursor.
	switch {
	case state.LastCursor != "":
		state.Status, state.Reason = SyncStatusIncomplete, "resumable_cursor"
	case state.LastSyncedAt.Valid:
		state.Status, state.Reason = SyncStatusUnknown, "legacy_sync_state_unknown"
	default:
		state.Status, state.Reason = SyncStatusNeverSynced, "never_synced"
	}
	return state, nil
}

func (s *Store) GetSyncStateRecord(resourceType string) (SyncState, error) {
	state, err := scanSyncState(s.db.QueryRow(selectSyncState+` AND resource_type = ?`, s.scope.Environment, s.scope.Account, resourceType))
	if errors.Is(err, sql.ErrNoRows) {
		return SyncState{ResourceType: resourceType, Status: SyncStatusNeverSynced, Reason: "never_synced"}, nil
	}
	return state, err
}

// SyncStates lists the sync checkpoints recorded in the store's scope.
func (s *Store) SyncStates() ([]SyncState, error) {
	rows, err := s.db.Query(
		selectSyncState+` ORDER BY resource_type`,
		s.scope.Environment, s.scope.Account,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var states []SyncState
	for rows.Next() {
		state, err := scanSyncState(rows)
		if err != nil {
			return nil, err
		}
		states = append(states, state)
	}
	return states, rows.Err()
}

// ScanTable streams the id and data of every row in a typed table within
// the store's scope. table must name an existing scoped table; it is
// resolved through sqlite_master before being quoted into the query.
func (s *Store) ScanTable(ctx context.Context, table string, fn func(id string, data []byte)) error {
	var name string
	if err := s.db.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table' AND name = ? AND name NOT LIKE 'resources_fts%'`, table).Scan(&name); err != nil {
		return fmt.Errorf("unknown local table %q: %w", table, err)
	}
	rows, err := s.db.QueryContext(ctx,
		fmt.Sprintf(`SELECT id, data FROM %s WHERE scope_environment = ? AND scope_account = ?`, quoteIdent(name)),
		s.scope.Environment, s.scope.Account,
	)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var data []byte
		if err := rows.Scan(&id, &data); err != nil {
			continue
		}
		fn(id, data)
	}
	return rows.Err()
}
