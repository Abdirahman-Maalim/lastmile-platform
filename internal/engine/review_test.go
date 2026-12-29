package engine_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Abdirahman-Maalim/lastmile-platform/internal/store"
)

// Two clients on one SIM, due at the same moment every time: the one that
// loses the SIM must get its turn soon, not wait a whole interval and lose
// again, forever.
func TestClientsSharingOneSIMAllGetTested(t *testing.T) {
	w := newWorld(t)
	var y string
	w.must(w.db.System(w.ctx, func(tx *store.SystemTx) error {
		c, err := tx.CreateClient(w.ctx, "Client Y", "pilot", "")
		y = c.ID
		return err
	}))
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer other.Close()
	w.addPlan(y, other.URL, "CLIENTY")
	w.raw.Exec(`UPDATE test_plans SET interval_seconds = 600, timeout_seconds = 60, next_run_at = $1`, w.clock())
	for i := 0; i < 360; i++ { // one hour in 10-second ticks
		w.advance(10 * time.Second)
		w.heartbeats("safaricom", "airtel")
		w.must(w.eng.Schedule(w.ctx))
		w.must(w.eng.Trigger(w.ctx))
		w.must(w.eng.Match(w.ctx))
		w.must(w.eng.Classify(w.ctx))
	}
	x := w.raw.Count(`SELECT count(*) FROM test_runs WHERE client_id = $1`, w.client)
	n := w.raw.Count(`SELECT count(*) FROM test_runs WHERE client_id = $1`, y)
	if x < 4 || n < 4 || x > 7 || n > 7 {
		t.Fatalf("in an hour of 10-minute tests, client X ran %d and client Y ran %d; want about 6 each", x, n)
	}
}

// A plan tested once an hour can never have three results within an hour;
// it must still be alerted when every message arrives changed, and only
// once for the same messages.
func TestSlowPlansStillGetContentAlerts(t *testing.T) {
	w := newWorld(t)
	w.expectText("Your login code is {code}")
	w.raw.Exec(`UPDATE test_plans SET interval_seconds = 3600`)
	w.setMode("new_sender")
	for i := 0; i < 4; i++ {
		w.advance(55 * time.Minute)
		w.cycle(true, "safaricom", "airtel")
	}
	if as := w.qualityAlerts(); len(as) != 1 {
		t.Fatalf("got %d alerts after 4 hourly changed messages, want 1", len(as))
	}
	// The route is fixed; the old messages must not raise a second alert
	// when the quiet period ends.
	w.setMode("deliver")
	w.raw.Exec(`UPDATE quality_alerts SET created_at = created_at - interval '7 hours'`)
	w.must(w.eng.Classify(w.ctx))
	if as := w.qualityAlerts(); len(as) != 1 {
		t.Fatalf("the same messages raised %d alerts", len(as))
	}
}

// A run we could never start because of our own trouble (crashes, database
// errors) must not be blamed on the client.
func TestOurOwnTriggerTroubleIsNotTheClients(t *testing.T) {
	w := newWorld(t)
	w.advance(61 * time.Second)
	w.heartbeats("safaricom", "airtel")
	w.must(w.eng.Schedule(w.ctx))
	w.raw.Exec(`UPDATE test_runs SET status = 'sending', attempts = 3, claimed_until = $1`, w.clock().Add(-time.Second))
	w.must(w.eng.Trigger(w.ctx))
	w.must(w.eng.Classify(w.ctx))
	rs := w.clientRuns()
	if len(rs) != 1 || rs[0].Status != store.RunFailed || rs[0].Classification != "unknown" {
		t.Fatalf("runs: %+v", rs)
	}
}

// After our server was down, phones need a moment to upload what they
// received meanwhile. A run must not be called missing before that.
func TestRunsAreNotMissingRightAfterARestart(t *testing.T) {
	w := newWorld(t)
	w.eng.Settings.StartupGrace = 2 * time.Minute
	w.setMode("silent")
	w.advance(61 * time.Second)
	w.heartbeats("safaricom", "airtel")
	w.must(w.eng.Schedule(w.ctx))
	w.advance(31 * time.Second)
	w.must(w.eng.Trigger(w.ctx))
	sent := w.clock()
	w.advance(20 * time.Minute) // server down
	w.must(w.eng.Match(w.ctx))  // first pass after the restart
	if s := w.clientRuns()[0].Status; s != store.RunSent {
		t.Fatalf("run is %s before the phone could upload", s)
	}
	w.receive(w.phones["safaricom"], "BANKX", "Your login code is "+otp(), sent.Add(3*time.Second))
	w.must(w.eng.Match(w.ctx))
	if s := w.clientRuns()[0].Status; s != store.RunDelivered {
		t.Fatalf("run is %s, want delivered", s)
	}
}

// One client's plan with a long timeout runs less than once an hour even
// at a short interval; its open incident must not close between runs.
func TestIncidentStaysOpenBetweenLongRuns(t *testing.T) {
	w := newWorld(t)
	w.raw.Exec(`UPDATE test_plans SET timeout_seconds = 3600 WHERE kind = 'client'`)
	w.must(w.db.System(w.ctx, func(tx *store.SystemTx) error {
		if _, err := tx.QueueRun(w.ctx, store.NewRun{PlanID: w.plan, ClientID: w.client, Network: "safaricom",
			SIMID: w.sim(), ScheduledAt: w.clock().Add(-61 * time.Minute)}); err != nil {
			return err
		}
		_, err := tx.OpenClientIncident(w.ctx, w.client, w.plan, "safaricom", "x", nil, w.clock())
		return err
	}))
	w.must(w.eng.Classify(w.ctx))
	if n := len(w.openIncidents()); n != 1 {
		t.Fatalf("%d open incidents, want 1", n)
	}
}

func (w *world) sim() string {
	w.t.Helper()
	var id string
	w.must(w.db.System(context.Background(), func(tx *store.SystemTx) error {
		ss, err := tx.ListSIMs(w.ctx, w.phones["safaricom"].id)
		id = ss[0].ID
		return err
	}))
	return id
}
