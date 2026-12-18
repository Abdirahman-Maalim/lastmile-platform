package store_test

import (
	"context"
	"errors"
	"testing"

	"github.com/Abdirahman-Maalim/lastmile-platform/internal/store"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/store/storetest"
)

func twoClients(t *testing.T, db *store.DB) (a, b store.Client) {
	t.Helper()
	ctx := context.Background()
	err := db.System(ctx, func(tx *store.SystemTx) error {
		var err error
		if a, err = tx.CreateClient(ctx, "Client A", "pilot", ""); err != nil {
			return err
		}
		if b, err = tx.CreateClient(ctx, "Client B", "pilot", ""); err != nil {
			return err
		}
		if _, _, err = tx.CreateAPIKey(ctx, a.ID, "a"); err != nil {
			return err
		}
		_, _, err = tx.CreateAPIKey(ctx, b.ID, "b")
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return a, b
}

// Row-level security must hide other clients' rows even from queries that
// forget to filter, and must block writes into another client's data.
func TestRowLevelSecurityIsolatesClients(t *testing.T) {
	db := storetest.New(t)
	ctx := context.Background()
	a, b := twoClients(t, db)

	err := db.ForClient(ctx, a.ID, func(tx *store.ClientTx) error {
		if n, err := tx.CountForTest(ctx, `SELECT count(*) FROM clients`); err != nil || n != 1 {
			t.Errorf("client A sees %d clients (err %v), want 1", n, err)
		}
		if n, err := tx.CountForTest(ctx, `SELECT count(*) FROM api_keys`); err != nil || n != 1 {
			t.Errorf("client A sees %d API keys (err %v), want 1", n, err)
		}
		if n, err := tx.CountForTest(ctx, `SELECT count(*) FROM api_keys WHERE client_id = $1`, b.ID); err != nil || n != 0 {
			t.Errorf("client A sees client B's keys: %d (err %v)", n, err)
		}
		for _, table := range []string{"probes", "sims", "messages", "audit_log"} {
			if n, err := tx.CountForTest(ctx, `SELECT count(*) FROM `+table); err != nil || n != 0 {
				t.Errorf("client scope can read %s: %d rows (err %v)", table, n, err)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	// Writing a row for client B from client A's scope must fail.
	err = db.ForClient(ctx, a.ID, func(tx *store.ClientTx) error {
		return tx.ExecForTest(ctx,
			`INSERT INTO test_plans (client_id, name, trigger_kind, networks, interval_seconds)
			 VALUES ($1, 'sneaky', 'manual', ARRAY['safaricom'], 300)`, b.ID)
	})
	if err == nil {
		t.Fatal("client A wrote a test plan for client B")
	}

	// Updating client B from client A's scope must touch nothing.
	err = db.ForClient(ctx, a.ID, func(tx *store.ClientTx) error {
		return tx.ExecForTest(ctx, `UPDATE clients SET name = 'pwned' WHERE id = $1`, b.ID)
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = db.System(ctx, func(tx *store.SystemTx) error {
		got, err := tx.GetClient(ctx, b.ID)
		if err != nil || got.Name != "Client B" {
			t.Errorf("client B was changed from client A's scope: %q %v", got.Name, err)
		}
		return nil
	})

	// With no scope at all, nothing is visible.
	if n, err := db.CountUnscopedForTest(ctx, `SELECT count(*) FROM clients`); err != nil || n != 0 {
		t.Errorf("unscoped connection sees %d clients (err %v)", n, err)
	}
}

func TestAuditLogIsAppendOnly(t *testing.T) {
	db := storetest.New(t)
	ctx := context.Background()
	a, b := twoClients(t, db)

	err := db.ForClient(ctx, a.ID, func(tx *store.ClientTx) error {
		return tx.Audit(ctx, "key:test", "plan.create", nil)
	})
	if err != nil {
		t.Fatalf("client could not append its own audit entry: %v", err)
	}
	err = db.ForClient(ctx, a.ID, func(tx *store.ClientTx) error {
		return tx.ExecForTest(ctx, `INSERT INTO audit_log (actor, client_id, action) VALUES ('x', $1, 'forged')`, b.ID)
	})
	if err == nil {
		t.Fatal("client A wrote an audit entry for client B")
	}
	err = db.System(ctx, func(tx *store.SystemTx) error {
		return tx.Audit(ctx, "admin", "", "test", map[string]any{"k": "v"})
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestAPIKeyAuthentication(t *testing.T) {
	db := storetest.New(t)
	ctx := context.Background()
	var token, keyID, clientID string
	err := db.System(ctx, func(tx *store.SystemTx) error {
		c, err := tx.CreateClient(ctx, "Acme", "pilot", "ops@acme.example")
		if err != nil {
			return err
		}
		clientID = c.ID
		var k store.APIKey
		token, k, err = tx.CreateAPIKey(ctx, c.ID, "primary")
		keyID = k.ID
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	auth := func(tok string) (string, error) {
		var cid string
		err := db.System(ctx, func(tx *store.SystemTx) error {
			var err error
			cid, _, err = tx.AuthenticateAPIKey(ctx, tok)
			return err
		})
		return cid, err
	}
	if cid, err := auth(token); err != nil || cid != clientID {
		t.Fatalf("valid key rejected: %v", err)
	}
	// Same prefix, wrong secret.
	forged := token[:len(token)-4] + "aaaa"
	if forged == token {
		forged = token[:len(token)-4] + "bbbb"
	}
	if _, err := auth(forged); !errors.Is(err, store.ErrUnauthorized) {
		t.Fatalf("forged key accepted: %v", err)
	}
	// Suspended client.
	if err := db.System(ctx, func(tx *store.SystemTx) error { return tx.SetClientStatus(ctx, clientID, "suspended") }); err != nil {
		t.Fatal(err)
	}
	if _, err := auth(token); !errors.Is(err, store.ErrUnauthorized) {
		t.Fatal("suspended client's key accepted")
	}
	_ = db.System(ctx, func(tx *store.SystemTx) error { return tx.SetClientStatus(ctx, clientID, "active") })
	// Revoked key.
	_ = db.System(ctx, func(tx *store.SystemTx) error { return tx.RevokeAPIKey(ctx, keyID) })
	if _, err := auth(token); !errors.Is(err, store.ErrUnauthorized) {
		t.Fatal("revoked key accepted")
	}
}

// Attacks reported by the independent review must now fail.
func TestClientScopeCannotEscalate(t *testing.T) {
	db := storetest.New(t)
	ctx := context.Background()
	a, b := twoClients(t, db)

	attempt := func(name, query string, args ...any) {
		t.Helper()
		err := db.ForClient(ctx, a.ID, func(tx *store.ClientTx) error {
			return tx.ExecForTest(ctx, query, args...)
		})
		if err == nil {
			t.Errorf("%s: succeeded, want failure", name)
		}
	}
	attempt("disable row-level security", `ALTER TABLE clients NO FORCE ROW LEVEL SECURITY`)
	attempt("create a table", `CREATE TABLE evil (x int)`)
	attempt("reactivate or upgrade itself", `UPDATE clients SET status = 'active', plan = 'enterprise' WHERE id = $1`, a.ID)
	attempt("create a self-test plan",
		`INSERT INTO test_plans (client_id, name, kind, trigger_kind, networks, interval_seconds)
		 VALUES ($1, 'x', 'self', 'manual', ARRAY['safaricom'], 300)`, a.ID)
	attempt("make our phones send its SMS",
		`INSERT INTO test_plans (client_id, name, trigger_kind, networks, interval_seconds)
		 VALUES ($1, 'x', 'probe_sms', ARRAY['safaricom'], 300)`, a.ID)
	attempt("mint an API key",
		`INSERT INTO api_keys (client_id, prefix, secret_hash, name) VALUES ($1, 'zzzzzzzz', '\x00', 'x')`, a.ID)
	attempt("forge usage",
		`INSERT INTO usage_daily (client_id, day, metric, count) VALUES ($1, current_date, 'test_runs', 0)`, a.ID)
	attempt("rewrite the audit log", `DELETE FROM audit_log`)

	// Updates that row-level security filters out change nothing.
	err := db.ForClient(ctx, a.ID, func(tx *store.ClientTx) error {
		if err := tx.ExecForTest(ctx, `UPDATE api_keys SET revoked_at = NULL`); err != nil {
			return err
		}
		n, err := tx.CountForTest(ctx, `SELECT count(*) FROM api_keys WHERE client_id = $1`, a.ID)
		if err != nil || n != 1 {
			t.Errorf("client A key count changed: %d %v", n, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	// Allowed: a client changing its own alert email and creating its own plan.
	err = db.ForClient(ctx, a.ID, func(tx *store.ClientTx) error {
		if err := tx.SetAlertEmail(ctx, "noc@a.example"); err != nil {
			return err
		}
		return tx.ExecForTest(ctx,
			`INSERT INTO test_plans (client_id, name, trigger_kind, networks, interval_seconds)
			 VALUES ($1, 'ok', 'manual', ARRAY['safaricom'], 300)`, a.ID)
	})
	if err != nil {
		t.Fatalf("allowed client write failed: %v", err)
	}

	// Even the system scope cannot link a run to another client's plan.
	err = db.System(ctx, func(tx *store.SystemTx) error {
		return tx.ExecForTest(ctx, `
			INSERT INTO incidents (client_id, plan_id, scope, network, cause)
			SELECT $2, p.id, 'client', 'safaricom', 'x' FROM test_plans p WHERE p.client_id = $1`, a.ID, b.ID)
	})
	if err == nil {
		t.Fatal("incident linked to another client's plan")
	}
	// Nor can the system scope give a client plan a phone-sent trigger.
	err = db.System(ctx, func(tx *store.SystemTx) error {
		return tx.ExecForTest(ctx,
			`INSERT INTO test_plans (client_id, name, trigger_kind, networks, interval_seconds)
			 VALUES ($1, 'x', 'probe_sms', ARRAY['safaricom'], 300)`, a.ID)
	})
	if err == nil {
		t.Fatal("client plan created with trigger_kind probe_sms")
	}
	// The same insert with matching client and plan works.
	err = db.System(ctx, func(tx *store.SystemTx) error {
		return tx.ExecForTest(ctx, `
			INSERT INTO incidents (client_id, plan_id, scope, network, cause)
			SELECT $1, p.id, 'client', 'safaricom', 'x' FROM test_plans p WHERE p.client_id = $1`, a.ID)
	})
	if err != nil {
		t.Fatalf("valid incident rejected: %v", err)
	}
}
