package ingest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Abdirahman-Maalim/lastmile-platform/internal/httpx"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/metrics"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/secure"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/store"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/store/storetest"
)

type fixture struct {
	db    *store.DB
	mux   *http.ServeMux
	token string
	probe string
	now   time.Time
	h     *Handler
}

func setup(t *testing.T, slots ...int) *fixture {
	t.Helper()
	db := storetest.New(t)
	keys, _ := secure.NewKeys(bytes.Repeat([]byte{1}, 32))
	ctx := context.Background()
	f := &fixture{db: db, now: time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)}
	err := db.System(ctx, func(tx *store.SystemTx) error {
		tok, p, err := tx.CreateProbe(ctx, "nairobi-1", "Nairobi")
		if err != nil {
			return err
		}
		f.token, f.probe = tok, p.ID
		nets := []string{"safaricom", "airtel"}
		for i, slot := range slots {
			if _, err := tx.AddSIM(ctx, keys, store.NewSIM{
				ProbeID: p.ID, Slot: slot, Network: nets[i], MSISDN: "+25470000000" + string(rune('1'+i)),
				Role: "shared", Owner: "personal",
			}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	f.h = New(db, keys, log, metrics.New(), httpx.IPResolver{}, 1000, 10000)
	f.h.Now = func() time.Time { return f.now }
	f.mux = http.NewServeMux()
	f.h.Routes(f.mux)
	return f
}

func (f *fixture) post(t *testing.T, path, token string, body any) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	b, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	f.mux.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec, out
}

func smsEvent(id string, slot *int, body string, at time.Time) map[string]any {
	e := map[string]any{"event_id": id, "type": "sms_received", "sender": "MPESA", "body": body, "received_at": at}
	if slot != nil {
		e["slot"] = *slot
	}
	return e
}

func intp(i int) *int { return &i }

func TestAuthRequired(t *testing.T) {
	f := setup(t, 0)
	for _, tok := range []string{"", "nonsense", "lmk_aaaaaaaa_" + string(bytes.Repeat([]byte("a"), 52))} {
		rec, _ := f.post(t, "/v1/probe/heartbeat", tok, map[string]any{"phone_time": f.now})
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("token %.12q: got %d", tok, rec.Code)
		}
	}
	// A revoked probe is locked out at once.
	_ = f.db.System(context.Background(), func(tx *store.SystemTx) error { return tx.RevokeProbe(context.Background(), f.probe) })
	rec, _ := f.post(t, "/v1/probe/heartbeat", f.token, map[string]any{"phone_time": f.now})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("revoked probe got %d", rec.Code)
	}
}

func TestHeartbeatClockOffset(t *testing.T) {
	f := setup(t, 0)
	// Phone clock 5 seconds slow.
	rec, out := f.post(t, "/v1/probe/heartbeat", f.token, map[string]any{
		"phone_time": f.now.Add(-5 * time.Second), "battery_pct": 80, "charging": true, "signal_dbm": -85, "app_version": "0.1.0",
	})
	if rec.Code != 200 || out["clock_offset_ms"].(float64) != 5000 {
		t.Fatalf("got %d %v", rec.Code, out)
	}
	// A bogus clock is refused.
	rec, _ = f.post(t, "/v1/probe/heartbeat", f.token, map[string]any{"phone_time": f.now.Add(-72 * time.Hour)})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bogus clock accepted: %d", rec.Code)
	}
	// Unknown fields are refused.
	rec, _ = f.post(t, "/v1/probe/heartbeat", f.token, map[string]any{"phone_time": f.now, "admin": true})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown field accepted: %d", rec.Code)
	}
}

func TestEventsAreIdempotentAndDeduplicated(t *testing.T) {
	f := setup(t, 0)
	batch := map[string]any{"events": []any{
		smsEvent("evt-00000001", intp(0), "Your code is 123456", f.now),
		smsEvent("evt-00000002", intp(0), "Your code is 123456", f.now.Add(20*time.Second)), // same SMS delivered twice
		smsEvent("bad", intp(0), "x", f.now),
	}}
	rec, out := f.post(t, "/v1/probe/events", f.token, batch)
	if rec.Code != 200 {
		t.Fatalf("got %d %v", rec.Code, out)
	}
	if n := len(out["accepted"].([]any)); n != 2 {
		t.Fatalf("accepted %d, want 2: %v", n, out)
	}
	if n := len(out["rejected"].([]any)); n != 1 {
		t.Fatalf("rejected %d, want 1", n)
	}
	// Resending the same batch stores nothing new but still acknowledges.
	rec, out = f.post(t, "/v1/probe/events", f.token, batch)
	if rec.Code != 200 || len(out["accepted"].([]any)) != 2 {
		t.Fatalf("resend: %d %v", rec.Code, out)
	}
	ctx := context.Background()
	_ = f.db.System(ctx, func(tx *store.SystemTx) error {
		total, dups := countMessages(t, ctx, tx)
		if total != 2 || dups != 1 {
			t.Errorf("stored %d messages with %d duplicates, want 2 and 1", total, dups)
		}
		return nil
	})
}

func TestSlotAttribution(t *testing.T) {
	f := setup(t, 0, 1)
	var attributed, unattributed int
	f.h.OnSMS = append(f.h.OnSMS, func(_ context.Context, _ *store.SystemTx, r store.IngestResult, _ store.IncomingSMS) error {
		if r.Attributed {
			attributed++
		} else {
			unattributed++
		}
		return nil
	})
	rec, _ := f.post(t, "/v1/probe/events", f.token, map[string]any{"events": []any{
		smsEvent("evt-slot-0001", intp(1), "a", f.now),
		smsEvent("evt-slot-0002", nil, "b", f.now), // two SIMs, no slot: must not guess
		smsEvent("evt-slot-0003", intp(3), "c", f.now),
	}})
	if rec.Code != 200 {
		t.Fatal(rec.Code)
	}
	if attributed != 1 || unattributed != 2 {
		t.Fatalf("attributed %d, unattributed %d; want 1 and 2", attributed, unattributed)
	}
}

func TestBatchLimits(t *testing.T) {
	f := setup(t, 0)
	rec, _ := f.post(t, "/v1/probe/events", f.token, map[string]any{"events": []any{}})
	if rec.Code != http.StatusBadRequest {
		t.Fatal("empty batch accepted")
	}
	var many []any
	for i := 0; i <= MaxEventsPerBatch; i++ {
		many = append(many, smsEvent("evt-many-"+time.Duration(i).String(), intp(0), "x", f.now))
	}
	rec, _ = f.post(t, "/v1/probe/events", f.token, map[string]any{"events": many})
	if rec.Code != http.StatusBadRequest {
		t.Fatal("oversized batch accepted")
	}
}

func TestRepeatsOutsideWindowAreNotDuplicates(t *testing.T) {
	f := setup(t, 0)
	rec, _ := f.post(t, "/v1/probe/events", f.token, map[string]any{"events": []any{
		smsEvent("evt-win-0001", intp(0), "Your code is 123456", f.now.Add(-11*time.Minute)),
		smsEvent("evt-win-0002", intp(0), "Your code is 123456", f.now),
	}})
	if rec.Code != 200 {
		t.Fatal(rec.Code)
	}
	ctx := context.Background()
	_ = f.db.System(ctx, func(tx *store.SystemTx) error {
		if total, dups := countMessages(t, ctx, tx); total != 2 || dups != 0 {
			t.Errorf("got %d messages, %d duplicates; want 2 and 0", total, dups)
		}
		return nil
	})
}

func rejectedByID(t *testing.T, out map[string]any) map[string]map[string]any {
	t.Helper()
	m := map[string]map[string]any{}
	for _, r := range out["rejected"].([]any) {
		e := r.(map[string]any)
		m[e["event_id"].(string)] = e
	}
	return m
}

// One bad event must never block the rest of the batch.
func TestBadEventsDoNotBlockTheBatch(t *testing.T) {
	f := setup(t, 0)
	smsc := f.now.AddDate(-50, 0, 0)
	bogusSMSC := smsEvent("evt-bad-smsc", intp(0), "x", f.now)
	bogusSMSC["smsc_at"] = smsc
	blankSender := smsEvent("evt-bad-sndr", intp(0), "x", f.now)
	blankSender["sender"] = "   "
	rec, out := f.post(t, "/v1/probe/events", f.token, map[string]any{"events": []any{
		smsEvent("evt-bad-nul1", intp(0), "code \u0000 123456", f.now),
		smsEvent("evt-bad-clk1", intp(0), "late", f.now.Add(-72*time.Hour)),
		bogusSMSC, blankSender,
		smsEvent("evt-good-001", intp(0), "Your code is 123456", f.now),
		smsEvent("evt-good-arb", intp(0), strings.Repeat("ر", 1500), f.now), // 3000 bytes, 1500 characters
	}})
	if rec.Code != 200 {
		t.Fatalf("got %d %v", rec.Code, out)
	}
	if n := len(out["accepted"].([]any)); n != 2 {
		t.Fatalf("accepted %d, want 2: %v", n, out)
	}
	rej := rejectedByID(t, out)
	want := map[string]bool{"evt-bad-nul1": false, "evt-bad-clk1": true, "evt-bad-smsc": true, "evt-bad-sndr": false}
	for id, retry := range want {
		r, ok := rej[id]
		if !ok {
			t.Errorf("%s not rejected", id)
			continue
		}
		if r["retryable"].(bool) != retry {
			t.Errorf("%s retryable=%v, want %v", id, r["retryable"], retry)
		}
	}
}

// A failure while storing one event rolls back only that event.
func TestStorageFailureIsPerEvent(t *testing.T) {
	f := setup(t, 0)
	f.h.OnSMS = append(f.h.OnSMS, func(_ context.Context, _ *store.SystemTx, _ store.IngestResult, m store.IncomingSMS) error {
		if m.EventID == "evt-fail-0001" {
			return errors.New("simulated failure")
		}
		return nil
	})
	rec, out := f.post(t, "/v1/probe/events", f.token, map[string]any{"events": []any{
		smsEvent("evt-fail-0001", intp(0), "a", f.now),
		smsEvent("evt-fail-0002", intp(0), "b", f.now),
	}})
	if rec.Code != 200 {
		t.Fatalf("got %d", rec.Code)
	}
	rej := rejectedByID(t, out)
	if r, ok := rej["evt-fail-0001"]; !ok || !r["retryable"].(bool) {
		t.Fatalf("failed event should be a retryable rejection: %v", out)
	}
	ctx := context.Background()
	_ = f.db.System(ctx, func(tx *store.SystemTx) error {
		if total, _ := countMessages(t, ctx, tx); total != 1 {
			t.Errorf("stored %d messages, want 1 (the failed one rolled back)", total)
		}
		return nil
	})
}

// The duplicate check must not depend on upload order.
func TestOutOfOrderDuplicates(t *testing.T) {
	f := setup(t, 0)
	f.post(t, "/v1/probe/events", f.token, map[string]any{"events": []any{
		smsEvent("evt-ooo-later", intp(0), "Your code is 777777", f.now),
	}})
	f.post(t, "/v1/probe/events", f.token, map[string]any{"events": []any{
		smsEvent("evt-ooo-early", intp(0), "Your code is 777777", f.now.Add(-30*time.Second)),
	}})
	ctx := context.Background()
	_ = f.db.System(ctx, func(tx *store.SystemTx) error {
		if total, dups := countMessages(t, ctx, tx); total != 2 || dups != 1 {
			t.Errorf("got %d messages, %d duplicates; want 2 and 1", total, dups)
		}
		return nil
	})
}

func TestEventBudget(t *testing.T) {
	f := setup(t, 0)
	f.h.Events = httpx.NewLimiterBurst(10, 3)
	rec, _ := f.post(t, "/v1/probe/events", f.token, map[string]any{"events": []any{
		smsEvent("evt-bdg-0001", intp(0), "a", f.now), smsEvent("evt-bdg-0002", intp(0), "b", f.now),
		smsEvent("evt-bdg-0003", intp(0), "c", f.now), smsEvent("evt-bdg-0004", intp(0), "d", f.now),
	}})
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("over-budget batch got %d", rec.Code)
	}
}

// Android reports 2147483647 when a phone does not know its signal. That
// must not cost the heartbeat: without one the phone counts as dead.
func TestHeartbeatWithUnknownSignalIsAccepted(t *testing.T) {
	f := setup(t, 0)
	rec, _ := f.post(t, "/v1/probe/heartbeat", f.token, map[string]any{"phone_time": f.now, "signal_dbm": 2147483647, "battery_pct": 80})
	if rec.Code != 200 {
		t.Fatalf("got %d", rec.Code)
	}
}
