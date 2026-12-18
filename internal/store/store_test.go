package store_test

import (
	"context"
	"errors"
	"testing"

	"github.com/Abdirahman-Maalim/lastmile-platform/internal/store"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/store/storetest"
	"github.com/Abdirahman-Maalim/lastmile-platform/migrations"
)

func TestMigrateIsIdempotent(t *testing.T) {
	db := storetest.New(t)
	applied, err := db.Migrate(context.Background(), migrations.FS)
	if err != nil {
		t.Fatal(err)
	}
	if len(applied) != 0 {
		t.Fatalf("second run applied %v", applied)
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
