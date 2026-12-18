package store_test

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Abdirahman-Maalim/lastmile-platform/internal/secure"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/store"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/store/storetest"
	"github.com/Abdirahman-Maalim/lastmile-platform/migrations"
)

func TestMigrateIsIdempotentAndChecked(t *testing.T) {
	s := storetest.NewSchema(t)
	ctx := context.Background()
	owner, err := store.OpenOwner(ctx, s.OwnerURL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = owner.Close() }()
	if err := owner.CheckMigrated(ctx, migrations.FS); err == nil {
		t.Fatal("empty schema reported as migrated")
	}
	if _, err := owner.Migrate(ctx, migrations.FS, s.AppRole); err != nil {
		t.Fatal(err)
	}
	applied, err := owner.Migrate(ctx, migrations.FS, s.AppRole)
	if err != nil || len(applied) != 0 {
		t.Fatalf("second run applied %v (err %v)", applied, err)
	}
	if err := owner.CheckMigrated(ctx, migrations.FS); err != nil {
		t.Fatal(err)
	}
}

func TestRuntimeRefusesOwnerRole(t *testing.T) {
	s := storetest.NewSchema(t)
	ctx := context.Background()
	owner, err := store.OpenOwner(ctx, s.OwnerURL)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Migrate(ctx, migrations.FS, s.AppRole); err != nil {
		t.Fatal(err)
	}
	_ = owner.Close()
	if db, err := store.Open(ctx, s.OwnerURL); err == nil {
		_ = db.Close()
		t.Fatal("runtime store accepted the table owner role")
	}
}

func TestValidID(t *testing.T) {
	if !store.ValidID("123e4567-e89b-12d3-a456-426614174000") {
		t.Fatal("valid UUID rejected")
	}
	for _, s := range []string{"", "x", "123E4567-E89B-12D3-A456-426614174000", "123e4567e89b12d3a456426614174000", "123e4567-e89b-12d3-a456-42661417400'"} {
		if store.ValidID(s) {
			t.Errorf("%q accepted", s)
		}
	}
}

func TestForClientRejectsBadID(t *testing.T) {
	db := storetest.New(t)
	err := db.ForClient(context.Background(), "' OR 1=1 --", func(*store.ClientTx) error { return nil })
	if !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("got %v", err)
	}
}

// Usage is counted per Nairobi day, like reports and retention: 22:30 UTC on
// 31 December is already 1 January in Nairobi.
func TestUsageUsesNairobiDays(t *testing.T) {
	db := storetest.New(t)
	ctx := context.Background()
	at := time.Date(2026, 12, 31, 22, 30, 0, 0, time.UTC)
	var days []store.UsageDay
	err := db.System(ctx, func(tx *store.SystemTx) error {
		c, err := tx.CreateClient(ctx, "Usage Co", "pilot", "")
		if err != nil {
			return err
		}
		if err := tx.AddUsage(ctx, c.ID, at, "test_runs", 3); err != nil {
			return err
		}
		days, err = tx.UsageForClient(ctx, c.ID, at.AddDate(0, 0, -1), at.AddDate(0, 0, 2))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(days) != 1 || days[0].Day != "2027-01-01" || days[0].Count != 3 {
		t.Fatalf("usage = %+v, want 3 test runs on 2027-01-01", days)
	}
}

// Two uploads of the same network duplicate at the same moment must store one
// original and one duplicate: ingest is serialised per SIM until commit.
func TestConcurrentDuplicateIngest(t *testing.T) {
	db := storetest.New(t)
	ctx := context.Background()
	keys, _ := secure.NewKeys(bytes.Repeat([]byte{5}, 32))
	var probeID string
	err := db.System(ctx, func(tx *store.SystemTx) error {
		_, p, err := tx.CreateProbe(ctx, "p1", "Nairobi")
		if err != nil {
			return err
		}
		probeID = p.ID
		_, err = tx.AddSIM(ctx, keys, store.NewSIM{ProbeID: p.ID, Slot: 0, Network: "safaricom",
			MSISDN: "+254700000001", Role: "shared", Owner: "company"})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	slot := 0
	at := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	msg := func(id string) store.IncomingSMS {
		return store.IncomingSMS{EventID: id, Slot: &slot, Sender: "BANK", Body: "code 1234",
			ReceivedAt: at, Parts: 1, BodyHash: keys.LookupHash("code 1234")}
	}

	firstIn, release := make(chan struct{}), make(chan struct{})
	firstDone := make(chan error, 1)
	go func() {
		firstDone <- db.System(ctx, func(tx *store.SystemTx) error {
			if _, err := tx.IngestSMS(ctx, probeID, 0, msg("event-0001")); err != nil {
				return err
			}
			close(firstIn)
			<-release // hold the transaction open
			return nil
		})
	}()
	select {
	case <-firstIn:
	case err := <-firstDone:
		t.Fatalf("first upload: %v", err)
	}
	var second store.IngestResult
	secondDone := make(chan error, 1)
	go func() {
		secondDone <- db.System(ctx, func(tx *store.SystemTx) error {
			var err error
			second, err = tx.IngestSMS(ctx, probeID, 0, msg("event-0002"))
			return err
		})
	}()
	// Release the first upload only once the second is waiting on the lock,
	// so the test always exercises it.
	for i := 0; ; i++ {
		n, err := db.CountUnscopedForTest(ctx,
			`SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted`)
		if err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			break
		}
		if i == 500 {
			t.Fatal("second upload never waited on the per-SIM lock")
		}
		time.Sleep(10 * time.Millisecond)
	}
	close(release)
	if err := <-firstDone; err != nil {
		t.Fatal(err)
	}
	if err := <-secondDone; err != nil {
		t.Fatal(err)
	}
	if !second.New || !second.Duplicate {
		t.Fatalf("second upload = %+v, want a new duplicate", second)
	}
}
