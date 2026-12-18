package ingest

import (
	"context"
	"testing"

	"github.com/Abdirahman-Maalim/lastmile-platform/internal/store"
)

func countMessages(t *testing.T, ctx context.Context, tx *store.SystemTx) (total, duplicates int) {
	t.Helper()
	total, duplicates, err := tx.CountMessages(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return total, duplicates
}
