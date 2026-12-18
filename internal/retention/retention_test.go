package retention_test

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/Abdirahman-Maalim/lastmile-platform/internal/metrics"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/report"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/retention"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/secure"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/store"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/store/storetest"
)

type fixture struct {
	db     *store.DB
	raw    storetest.Raw
	ctx    context.Context
	client string
	plan   string
	sim    string
	probe  string
}

func setup(t *testing.T) *fixture {
	t.Helper()
	db, raw := storetest.NewWithRaw(t)
	keys, _ := secure.NewKeys(bytes.Repeat([]byte{4}, 32))
	f := &fixture{db: db, raw: raw, ctx: context.Background()}
	err := db.System(f.ctx, func(tx *store.SystemTx) error {
		c, err := tx.CreateClient(f.ctx, "Bank X", "pilot", "")
		if err != nil {
			return err
		}
		f.client = c.ID
		_, p, err := tx.CreateProbe(f.ctx, "p1", "Nairobi")
		if err != nil {
			return err
		}
		f.probe = p.ID
		s, err := tx.AddSIM(f.ctx, keys, store.NewSIM{ProbeID: p.ID, Slot: 0, Network: "safaricom", MSISDN: "+254711000009", Role: "shared", Owner: "company"})
		f.sim = s.ID
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	err = db.ForClient(f.ctx, f.client, func(tx *store.ClientTx) error {
		if err := tx.AcceptTerms(f.ctx, "v", "x"); err != nil {
			return err
		}
		p, err := tx.CreatePlan(f.ctx, "v", store.PlanInput{Name: "Login OTP", TriggerKind: "manual", Networks: []string{"safaricom"},
			IntervalSeconds: 300, LateAfterSeconds: 30, TimeoutSeconds: 300, Enabled: true})
		f.plan = p.ID
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// run inserts a finished run at a time, directly, as the engine would leave it.
func (f *fixture) run(t *testing.T, at time.Time, status, class string, delayMS int) {
	t.Helper()
	var id string
	err := f.db.System(f.ctx, func(tx *store.SystemTx) error {
		var err error
		id, err = tx.QueueRun(f.ctx, store.NewRun{PlanID: f.plan, ClientID: f.client, Network: "safaricom", SIMID: f.sim, ScheduledAt: at})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	var delay any
	if delayMS > 0 {
		delay = delayMS
	}
	f.raw.Exec(`UPDATE test_runs SET status = $2, classification = $3, delay_ms = $4,
		sent_at = scheduled_at, classification_inputs = '{}' WHERE id = $1`, id, status, class, delay)
}

func TestRetentionSummarisesThenDeletes(t *testing.T) {
	f := setup(t)
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	// Two days ago: 3 delivered, 1 missing, 1 spoiled by our phone.
	day := now.AddDate(0, 0, -2)
	f.run(t, day, "delivered", "ok", 2000)
	f.run(t, day.Add(time.Minute), "delivered", "ok", 4000)
	f.run(t, day.Add(2*time.Minute), "delivered", "ok", 6000)
	f.run(t, day.Add(3*time.Minute), "missing", "client", 0)
	f.run(t, day.Add(4*time.Minute), "missing", "probe", 0)
	// Long ago: past retention.
	f.run(t, now.AddDate(0, 0, -100), "delivered", "ok", 1000)
	// An unmatched message with text, received 3 hours ago.
	f.raw.Exec(`INSERT INTO messages (probe_id, event_id, sim_id, sender, received_phone_at, received_server_at, body, body_hash)
		VALUES ($1, 'evt-test-0001', $2, 'X', $3, $3, 'some text', '\x00')`, f.probe, f.sim, now.Add(-3*time.Hour))

	j := retention.New(f.db, slog.New(slog.NewTextHandler(io.Discard, nil)), metrics.New(), retention.Settings{RawDays: 90})
	j.Now = func() time.Time { return now }
	if err := j.Run(f.ctx); err != nil {
		t.Fatal(err)
	}
	if err := j.Run(f.ctx); err != nil { // running twice changes nothing
		t.Fatal(err)
	}

	got := f.raw.Count(`SELECT total * 1000000 + delivered * 10000 + missing * 100 + coalesce(p50_delay_ms, 0) / 1000
		FROM run_stats_daily WHERE plan_id = $1 AND day = $2::date`, f.plan, day.Format("2006-01-02"))
	// total 4 (the probe-spoiled run is not counted), delivered 3, missing 1, median 4 s
	if got != 4*1000000+3*10000+1*100+4 {
		t.Fatalf("summary encoded as %d", got)
	}
	if n := f.raw.Count(`SELECT count(*) FROM test_runs WHERE scheduled_at < $1`, now.AddDate(0, 0, -90)); n != 0 {
		t.Fatalf("%d runs past retention kept", n)
	}
	if n := f.raw.Count(`SELECT count(*) FROM test_runs`); n != 5 {
		t.Fatalf("recent runs deleted: %d left, want 5", n)
	}
	if n := f.raw.Count(`SELECT count(*) FROM messages WHERE body IS NOT NULL`); n != 0 {
		t.Fatal("unmatched message text kept past its time")
	}

	r, err := report.Build(f.ctx, f.db, f.client, day.Format("2006-01"), now)
	if err != nil {
		t.Fatal(err)
	}
	var text, html bytes.Buffer
	if err := r.Text(&text); err != nil {
		t.Fatal(err)
	}
	if err := r.HTML(&html); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Bank X", "4 tests", "delivered on time 75.0%", "missing 25.0%", "typical delay 4.0 s"} {
		if !strings.Contains(text.String(), want) {
			t.Errorf("text report lacks %q:\n%s", want, text.String())
		}
	}
	if !strings.Contains(html.String(), "<td class=\"num\">75.0%</td>") {
		t.Errorf("html report lacks the delivery rate")
	}
}

// Report content is escaped in HTML.
func TestReportEscapesHTML(t *testing.T) {
	r := report.Report{ClientName: `<script>alert(1)</script>`, Month: "December 2026", GeneratedAt: time.Now()}
	var b bytes.Buffer
	if err := r.HTML(&b); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(b.String(), "<script>alert") {
		t.Fatal("client name not escaped")
	}
}
