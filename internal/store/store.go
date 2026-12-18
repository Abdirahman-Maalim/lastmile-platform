// Package store is the only code that talks to Postgres. Every query lives
// here, behind two kinds of transaction:
//
//   - ClientTx, opened with ForClient(clientID). It can only see that one
//     client's rows, both because its methods always filter by the client
//     and because Postgres row-level security enforces the same rule.
//   - SystemTx, opened with System(). It is for background workers and admin
//     commands, which work across clients and the internal probe fleet.
//
// Client-facing HTTP handlers only ever receive a ClientTx.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	_ "github.com/lib/pq" // Postgres driver
)

// ErrNotFound is returned when a row does not exist (or is not visible to
// the current client, which callers must treat the same way).
var ErrNotFound = errors.New("not found")

// ErrConflict is returned when a unique constraint is violated.
var ErrConflict = errors.New("already exists")

// DB is the connection pool.
type DB struct {
	sql *sql.DB
}

// Open connects as the runtime role. It refuses roles that would weaken
// row-level security: superusers, BYPASSRLS roles, and roles that own
// tables (an owner could switch row-level security off).
func Open(ctx context.Context, url string) (*DB, error) {
	pool, err := connect(ctx, url)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var bypass bool
	var owned int
	err = pool.QueryRowContext(ctx, `
		SELECT r.rolsuper OR r.rolbypassrls,
		       (SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		        WHERE n.nspname = current_schema() AND c.relowner = r.oid)
		FROM pg_roles r WHERE r.rolname = current_user`).Scan(&bypass, &owned)
	if err != nil {
		_ = pool.Close()
		return nil, fmt.Errorf("check database role: %w", err)
	}
	if bypass {
		_ = pool.Close()
		return nil, errors.New("refusing to run as a superuser or BYPASSRLS role: row-level security would not apply")
	}
	if owned > 0 {
		_ = pool.Close()
		return nil, errors.New("refusing to run as a role that owns tables or other relations: use the separate runtime role, and the owner role only for migrations")
	}
	return &DB{sql: pool}, nil
}

// OpenOwner connects as the schema owner, for migrations only.
func OpenOwner(ctx context.Context, url string) (*DB, error) {
	pool, err := connect(ctx, url)
	if err != nil {
		return nil, err
	}
	return &DB{sql: pool}, nil
}

func connect(ctx context.Context, url string) (*sql.DB, error) {
	pool, err := sql.Open("postgres", url)
	if err != nil {
		return nil, err
	}
	pool.SetMaxOpenConns(20)
	pool.SetMaxIdleConns(10)
	pool.SetConnMaxLifetime(30 * time.Minute)
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := pool.PingContext(ctx); err != nil {
		_ = pool.Close()
		return nil, fmt.Errorf("connect to database: %w", err)
	}
	return pool, nil
}

// Close closes the pool.
func (db *DB) Close() error { return db.sql.Close() }

// Ping checks the database is reachable, for readiness probes.
func (db *DB) Ping(ctx context.Context) error { return db.sql.PingContext(ctx) }

// querier is satisfied by *sql.Tx; kept small so helpers stay generic.
type querier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// SystemTx is a transaction with access to every client and the fleet.
type SystemTx struct{ q querier }

// ClientTx is a transaction limited to one client.
type ClientTx struct {
	q        querier
	clientID string
}

// ClientID is the client this transaction is limited to.
func (c *ClientTx) ClientID() string { return c.clientID }

// System runs fn in a system-scoped transaction, committing if fn returns nil.
func (db *DB) System(ctx context.Context, fn func(*SystemTx) error) error {
	return db.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `SELECT set_config('lastmile.scope', 'system', true)`); err != nil {
			return err
		}
		return fn(&SystemTx{q: tx})
	})
}

// ForClient runs fn in a transaction that can only see clientID's rows.
func (db *DB) ForClient(ctx context.Context, clientID string, fn func(*ClientTx) error) error {
	if !ValidID(clientID) {
		return ErrNotFound
	}
	return db.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `SELECT set_config('lastmile.client_id', $1, true)`, clientID); err != nil {
			return err
		}
		return fn(&ClientTx{q: tx, clientID: clientID})
	})
}

func (db *DB) inTx(ctx context.Context, fn func(*sql.Tx) error) (err error) {
	tx, err := db.sql.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() {
		if p := recover(); p != nil {
			_ = tx.Rollback()
			panic(p)
		}
		if err != nil {
			_ = tx.Rollback()
			return
		}
		err = tx.Commit()
	}()
	return fn(tx)
}

// ValidID reports whether s is a canonical lowercase UUID. IDs from URLs and
// request bodies are checked before they reach SQL, so a bad ID is a clean
// "not found" rather than a database error.
func ValidID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, r := range s {
		switch i {
		case 8, 13, 18, 23:
			if r != '-' {
				return false
			}
		default:
			if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
				return false
			}
		}
	}
	return true
}

// mapErr turns driver errors into the package's sentinel errors.
func mapErr(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if isUniqueViolation(err) {
		return ErrConflict
	}
	return err
}
