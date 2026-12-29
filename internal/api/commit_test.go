package api

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Abdirahman-Maalim/lastmile-platform/internal/httpx"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/store"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/store/storetest"
)

// The answer must only say "created" once the change is really saved.
func TestSuccessIsOnlyReportedAfterCommit(t *testing.T) {
	db := storetest.New(t)
	h := &Handler{DB: db, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	var id string
	if err := db.System(context.Background(), func(tx *store.SystemTx) error {
		c, err := tx.CreateClient(context.Background(), "A", "pilot", "")
		id = c.ID
		return err
	}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := httptest.NewRecorder()
	held := &heldResponse{ResponseWriter: out, status: http.StatusOK}
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/plans", nil)
	h.inClient(held, r, caller{clientID: id}, func(context.Context, *store.ClientTx) error {
		httpx.WriteJSON(held, http.StatusCreated, map[string]string{"id": "x"})
		cancel() // the commit that follows fails
		return nil
	})
	held.send()
	if out.Code != http.StatusInternalServerError || strings.Contains(out.Body.String(), `"id"`) {
		t.Fatalf("an unsaved change was answered with %d %s", out.Code, out.Body)
	}
}
