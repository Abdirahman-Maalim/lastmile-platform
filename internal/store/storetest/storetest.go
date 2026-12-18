// Package storetest gives each test its own freshly migrated Postgres
// schema, so tests can run in parallel without seeing each other's data.
//
// Like production, it uses two roles: the owner role creates and migrates
// the schema, and the store under test connects as the runtime role.
package storetest

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"os"
	"strings"
	"testing"

	"github.com/Abdirahman-Maalim/lastmile-platform/internal/store"
	"github.com/Abdirahman-Maalim/lastmile-platform/migrations"
)

// Environment variables for the test database.
const (
	EnvOwnerURL = "LASTMILE_TEST_DATABASE_URL"     // owner role
	EnvAppURL   = "LASTMILE_TEST_APP_DATABASE_URL" // runtime role
	EnvAppRole  = "LASTMILE_TEST_APP_ROLE"         // runtime role name, default lastmile_app
)

// Schema is one test's database schema.
type Schema struct {
	OwnerURL string
	AppURL   string
	AppRole  string
}

// NewSchema creates an empty schema and drops it when the test ends. It
// skips the test when no database is configured, except in CI, where a
// missing database is a failure.
func NewSchema(t testing.TB) Schema {
	t.Helper()
	owner, app := os.Getenv(EnvOwnerURL), os.Getenv(EnvAppURL)
	if owner == "" || app == "" {
		if os.Getenv("CI") != "" {
			t.Fatalf("%s and %s must be set in CI", EnvOwnerURL, EnvAppURL)
		}
		t.Skipf("%s / %s not set; skipping database test", EnvOwnerURL, EnvAppURL)
	}
	role := os.Getenv(EnvAppRole)
	if role == "" {
		role = "lastmile_app"
	}
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	schema := "t_" + hex.EncodeToString(b)

	admin, err := sql.Open("postgres", owner)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(context.Background(), `CREATE SCHEMA `+schema); err != nil {
		t.Fatalf("create test schema: %v", err)
	}
	t.Cleanup(func() {
		_, _ = admin.ExecContext(context.Background(), `DROP SCHEMA `+schema+` CASCADE`)
		_ = admin.Close()
	})
	return Schema{OwnerURL: withSearchPath(owner, schema), AppURL: withSearchPath(app, schema), AppRole: role}
}

func withSearchPath(url, schema string) string {
	sep := "?"
	if strings.Contains(url, "?") {
		sep = "&"
	}
	return url + sep + "search_path=" + schema
}

// New returns a store connected as the runtime role to a migrated schema.
func New(t testing.TB) *store.DB {
	db, _ := NewWithRaw(t)
	return db
}

// Raw runs assertion queries in system scope on a test schema, for checks
// the store has no method for.
type Raw struct {
	t  testing.TB
	db *sql.DB
}

// Count runs a query returning one integer.
func (r Raw) Count(query string, args ...any) int {
	r.t.Helper()
	tx, err := r.db.BeginTx(context.Background(), nil)
	if err != nil {
		r.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(context.Background(), `SELECT set_config('lastmile.scope', 'system', true)`); err != nil {
		r.t.Fatal(err)
	}
	var n int
	if err := tx.QueryRowContext(context.Background(), query, args...).Scan(&n); err != nil {
		r.t.Fatalf("%s: %v", query, err)
	}
	return n
}

// Exec runs a statement in system scope.
func (r Raw) Exec(query string, args ...any) {
	r.t.Helper()
	ctx := context.Background()
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		r.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SELECT set_config('lastmile.scope', 'system', true)`); err != nil {
		r.t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, query, args...); err != nil {
		r.t.Fatalf("%s: %v", query, err)
	}
	if err := tx.Commit(); err != nil {
		r.t.Fatal(err)
	}
}

// NewWithRaw is New plus a Raw helper on the same schema.
func NewWithRaw(t testing.TB) (*store.DB, Raw) {
	t.Helper()
	s := NewSchema(t)
	ctx := context.Background()
	owner, err := store.OpenOwner(ctx, s.OwnerURL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = owner.Close() }()
	if _, err := owner.Migrate(ctx, migrations.FS, s.AppRole); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(ctx, s.AppURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	raw, err := sql.Open("postgres", s.AppURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	return db, Raw{t: t, db: raw}
}
