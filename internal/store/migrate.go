package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"strings"

	"github.com/lib/pq"
)

// migrationLock is an arbitrary constant key for pg_advisory_lock, so two
// servers starting together never apply migrations at the same time.
const migrationLock = 7410420191

// Migrate applies every migration in fsys that has not been applied yet,
// each in its own transaction, in file-name order, then (re)grants the
// runtime role exactly the privileges it needs. Run it as the owner role.
// Migrations are forward-only: fix mistakes with a new migration.
func (db *DB) Migrate(ctx context.Context, fsys fs.FS, runtimeRole string) (applied []string, err error) {
	conn, err := db.sql.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()

	// Give up instead of waiting forever if another migrator holds the lock.
	if _, err := conn.ExecContext(ctx, `SET lock_timeout = '60s'`); err != nil {
		return nil, err
	}
	if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_lock($1)`, migrationLock); err != nil {
		return nil, fmt.Errorf("take migration lock: %w", err)
	}
	defer func() {
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock($1)`, migrationLock)
	}()

	if _, err := conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version    text PRIMARY KEY,
		applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
		return nil, fmt.Errorf("create schema_migrations: %w", err)
	}

	done, err := appliedVersions(ctx, conn)
	if err != nil {
		return nil, err
	}

	names, err := fs.Glob(fsys, "*.sql")
	if err != nil {
		return nil, err
	}
	sort.Strings(names)
	for _, name := range names {
		version := strings.TrimSuffix(name, ".sql")
		if done[version] {
			continue
		}
		body, err := fs.ReadFile(fsys, name)
		if err != nil {
			return applied, err
		}
		if err := applyOne(ctx, conn, version, string(body)); err != nil {
			return applied, fmt.Errorf("migration %s: %w", name, err)
		}
		applied = append(applied, version)
	}
	if err := grantRuntime(ctx, conn, runtimeRole); err != nil {
		return applied, fmt.Errorf("grant runtime role: %w", err)
	}
	return applied, nil
}

// grantRuntime resets the runtime role's privileges to the minimum: row
// access to the tables (no schema changes), read-only migration history,
// an append-only audit log, and the helper functions.
func grantRuntime(ctx context.Context, conn *sql.Conn, role string) error {
	if role == "" {
		return errors.New("runtime role name is required")
	}
	var exists, same bool
	if err := conn.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = $1), $1 = current_user`, role).Scan(&exists, &same); err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("role %q does not exist; create it first (see docs/handoff.md)", role)
	}
	if same {
		return errors.New("the runtime role must be different from the owner role running migrations")
	}
	var schema string
	if err := conn.QueryRowContext(ctx, `SELECT current_schema()`).Scan(&schema); err != nil {
		return err
	}
	r, sch := pq.QuoteIdentifier(role), pq.QuoteIdentifier(schema)
	stmts := []string{
		`REVOKE CREATE ON SCHEMA ` + sch + ` FROM PUBLIC`,
		`GRANT USAGE ON SCHEMA ` + sch + ` TO ` + r,
		`REVOKE ALL ON ALL TABLES IN SCHEMA ` + sch + ` FROM ` + r,
		`GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA ` + sch + ` TO ` + r,
		`REVOKE INSERT, UPDATE, DELETE ON schema_migrations FROM ` + r,
		`REVOKE UPDATE, DELETE ON audit_log FROM ` + r,
		`GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA ` + sch + ` TO ` + r,
		`REVOKE ALL ON ALL FUNCTIONS IN SCHEMA ` + sch + ` FROM PUBLIC`,
		`GRANT EXECUTE ON ALL FUNCTIONS IN SCHEMA ` + sch + ` TO ` + r,
	}
	for _, q := range stmts {
		if _, err := conn.ExecContext(ctx, q); err != nil {
			return fmt.Errorf("%s: %w", q, err)
		}
	}
	return nil
}

// CheckMigrated returns an error if any migration in fsys has not been
// applied, so the server never runs against an old schema.
func (db *DB) CheckMigrated(ctx context.Context, fsys fs.FS) error {
	conn, err := db.sql.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	done, err := appliedVersions(ctx, conn)
	if err != nil {
		return fmt.Errorf("read migration history (run lastmile migrate first): %w", err)
	}
	names, err := fs.Glob(fsys, "*.sql")
	if err != nil {
		return err
	}
	for _, name := range names {
		if v := strings.TrimSuffix(name, ".sql"); !done[v] {
			return fmt.Errorf("migration %s has not been applied; run lastmile migrate", v)
		}
	}
	return nil
}

func applyOne(ctx context.Context, conn *sql.Conn, version, body string) (err error) {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()
	if _, err = tx.ExecContext(ctx, `SELECT set_config('lastmile.scope', 'system', true)`); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, body); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO schema_migrations (version) VALUES ($1)`, version); err != nil {
		return err
	}
	return tx.Commit()
}

func appliedVersions(ctx context.Context, conn *sql.Conn) (map[string]bool, error) {
	rows, err := conn.QueryContext(ctx, `SELECT version FROM schema_migrations`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	done := map[string]bool{}
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		done[v] = true
	}
	return done, rows.Err()
}
