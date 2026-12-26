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

func TestReportCountsChangedMessages(t *testing.T) {
	f := setup(t)
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	day := now.AddDate(0, 0, -2)
	f.run(t, day, "delivered", "ok", 2000)
	f.run(t, day.Add(time.Minute), "delivered", "ok", 3000)
	f.run(t, day.Add(2*time.Minute), "late", "client", 40000)
	f.raw.Exec(`UPDATE test_runs SET sender_changed = false, text_changed = false`)
	f.raw.Exec(`UPDATE test_runs SET sender_changed = true WHERE delay_ms = 3000`)
	f.raw.Exec(`UPDATE test_runs SET text_changed = true WHERE delay_ms = 40000`)

	j := retention.New(f.db, slog.New(slog.NewTextHandler(io.Discard, nil)), metrics.New(), retention.Settings{RawDays: 90})
	j.Now = func() time.Time { return now }
	if err := j.Run(f.ctx); err != nil {
		t.Fatal(err)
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
	if !strings.Contains(text.String(), "sender ID changed 1, text changed 1") {
		t.Errorf("text report lacks the content changes:\n%s", text.String())
	}
	if !strings.Contains(html.String(), "Messages that arrived changed") {
		t.Error("html report lacks the content changes")
	}
}

func TestReportComparesReceipts(t *testing.T) {
	f := setup(t)
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	day := now.AddDate(0, 0, -2)
	f.run(t, day, "delivered", "ok", 2000)
	f.run(t, day.Add(time.Minute), "delivered", "ok", 3000)
	f.run(t, day.Add(2*time.Minute), "missing", "client", 0)
	f.run(t, day.Add(3*time.Minute), "missing", "probe", 0)
	f.raw.Exec(`UPDATE test_runs SET delivered_at = sent_at + delay_ms * interval '1 millisecond' WHERE delay_ms IS NOT NULL`)
	// Agrees; claims delivery 5 minutes before the phone got it; claims
	// delivery of a message that never came; a run our phone spoiled.
	f.raw.Exec(`INSERT INTO run_receipts (run_id, client_id, status, reported_at)
		SELECT id, client_id, 'delivered',
		       CASE WHEN delay_ms = 2000 THEN delivered_at
		            WHEN delay_ms = 3000 THEN delivered_at - interval '5 minutes'
		            ELSE sent_at END
		FROM test_runs`)

	j := retention.New(f.db, slog.New(slog.NewTextHandler(io.Discard, nil)), metrics.New(), retention.Settings{RawDays: 90})
	j.Now = func() time.Time { return now }
	if err := j.Run(f.ctx); err != nil {
		t.Fatal(err)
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
	// The probe-spoiled run is not counted at all.
	want := "3 receipts; said delivered but never arrived 1, said delivered too early 1, said failed but arrived 0"
	if !strings.Contains(text.String(), want) {
		t.Errorf("text report lacks %q:\n%s", want, text.String())
	}
	if !strings.Contains(html.String(), "Delivery receipts compared with our phones") {
		t.Error("html report lacks the receipt section")
	}
}

func TestReportHidesContentSectionWithoutChanges(t *testing.T) {
	f := setup(t)
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	day := now.AddDate(0, 0, -2)
	f.run(t, day, "delivered", "ok", 2000)
	j := retention.New(f.db, slog.New(slog.NewTextHandler(io.Discard, nil)), metrics.New(), retention.Settings{RawDays: 90})
	j.Now = func() time.Time { return now }
	if err := j.Run(f.ctx); err != nil {
		t.Fatal(err)
	}
	r, err := report.Build(f.ctx, f.db, f.client, day.Format("2006-01"), now)
	if err != nil {
		t.Fatal(err)
	}
	var html bytes.Buffer
	if err := r.HTML(&html); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(html.String(), "Messages that arrived changed") {
		t.Error("content section shown with nothing changed")
	}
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
	for _, want := range []string{"Bank X", "4 tests", "delivered on time 75.0%", "missing 25.0%", "median daily delay 4.0 s"} {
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

func (f *fixture) job(now time.Time) *retention.Job {
	j := retention.New(f.db, slog.New(slog.NewTextHandler(io.Discard, nil)), metrics.New(), retention.Settings{RawDays: 90})
	j.Now = func() time.Time { return now }
	return j
}

func (f *fixture) summaryTotal(t *testing.T, day time.Time) int {
	t.Helper()
	return f.raw.Count(`SELECT coalesce(sum(total), 0)::int FROM run_stats_daily WHERE plan_id = $1 AND day = $2::date`,
		f.plan, day.In(time.FixedZone("EAT", 3*3600)).Format("2006-01-02"))
}

// Days missed while the job was down are summarised when it comes back, and
// existing data is summarised on the very first run.
func TestRetentionCatchesUpAfterAnOutage(t *testing.T) {
	f := setup(t)
	t0 := time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC)
	f.run(t, t0.AddDate(0, 0, -20), "delivered", "ok", 1000) // existed before the first run
	if err := f.job(t0).Run(f.ctx); err != nil {
		t.Fatal(err)
	}
	if f.summaryTotal(t, t0.AddDate(0, 0, -20)) != 1 {
		t.Fatal("existing data not summarised on the first run")
	}
	f.run(t, t0.AddDate(0, 0, 1), "delivered", "ok", 1000)
	f.run(t, t0.AddDate(0, 0, 1).Add(time.Hour), "missing", "client", 0)
	// The job is down for 10 days.
	if err := f.job(t0.AddDate(0, 0, 11)).Run(f.ctx); err != nil {
		t.Fatal(err)
	}
	if got := f.summaryTotal(t, t0.AddDate(0, 0, 1)); got != 2 {
		t.Fatalf("day missed during the outage summarised as %d, want 2", got)
	}
}

// A summary row disappears when its runs no longer count (all reclassified
// as our phone's fault).
func TestStaleSummaryRowsAreRemoved(t *testing.T) {
	f := setup(t)
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	f.run(t, now.Add(-time.Hour), "missing", "client", 0)
	if err := f.job(now).Run(f.ctx); err != nil {
		t.Fatal(err)
	}
	if f.summaryTotal(t, now) != 1 {
		t.Fatal("setup: no summary")
	}
	f.raw.Exec(`UPDATE test_runs SET classification = 'probe'`)
	if err := f.job(now.Add(time.Hour)).Run(f.ctx); err != nil {
		t.Fatal(err)
	}
	if f.raw.Count(`SELECT count(*) FROM run_stats_daily`) != 0 {
		t.Fatal("stale summary row kept")
	}
}

// Building a report never changes the stored summaries.
func TestReportDoesNotWriteSummaries(t *testing.T) {
	f := setup(t)
	now := time.Date(2026, 12, 18, 23, 10, 0, 0, time.FixedZone("EAT", 3*3600))
	for i := 0; i < 6; i++ {
		f.run(t, now.AddDate(0, 0, -6).Add(-20*time.Hour+time.Duration(i)*time.Hour), "delivered", "ok", 1000)
	}
	if err := f.job(now).Run(f.ctx); err != nil {
		t.Fatal(err)
	}
	before := f.raw.Count(`SELECT coalesce(sum(total), 0)::int FROM run_stats_daily`)
	if _, err := report.Build(f.ctx, f.db, f.client, now.Format("2006-01"), now.Add(20*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if after := f.raw.Count(`SELECT coalesce(sum(total), 0)::int FROM run_stats_daily`); after != before {
		t.Fatalf("report changed summaries: %d -> %d", before, after)
	}
}

// Two plans with the same name stay separate in the report.
func TestReportKeepsSameNamedPlansApart(t *testing.T) {
	f := setup(t)
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	var second string
	err := f.db.ForClient(f.ctx, f.client, func(tx *store.ClientTx) error {
		p, err := tx.CreatePlan(f.ctx, "v", store.PlanInput{Name: "Login OTP", TriggerKind: "manual", Networks: []string{"safaricom"},
			IntervalSeconds: 300, LateAfterSeconds: 30, TimeoutSeconds: 300, Enabled: true})
		second = p.ID
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	f.run(t, now.Add(-time.Hour), "delivered", "ok", 1000)
	first := f.plan
	f.plan = second
	f.run(t, now.Add(-time.Hour), "missing", "client", 0)
	f.plan = first
	if err := f.job(now).Run(f.ctx); err != nil {
		t.Fatal(err)
	}
	r, err := report.Build(f.ctx, f.db, f.client, "2026-12", now)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Rows) != 2 {
		t.Fatalf("got %d rows, want 2 (same name, different plans)", len(r.Rows))
	}
}
