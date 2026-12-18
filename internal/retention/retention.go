// Package retention keeps only what is needed: it summarises test results
// per day, clears the text of messages that never matched a test, and
// deletes raw records past their retention period. Summaries, usage counts,
// incidents and the audit log are kept.
package retention

import (
	"context"
	"log/slog"
	"time"

	"github.com/Abdirahman-Maalim/lastmile-platform/internal/metrics"
	"github.com/Abdirahman-Maalim/lastmile-platform/internal/store"
)

// Settings for retention.
type Settings struct {
	// Raw runs and messages older than this are deleted (after summarising).
	RawDays int
	// Text of messages that never matched a test is cleared after this long.
	// It must exceed the longest test window plus the expiry grace.
	BodyTTL time.Duration
	// Finished webhook deliveries and emails are deleted after this long.
	OutboxTTL time.Duration
}

// Job runs retention.
type Job struct {
	DB       *store.DB
	Log      *slog.Logger
	Settings Settings
	Now      func() time.Time

	removed *metrics.Counter
}

// New builds the job and registers its metrics.
func New(db *store.DB, log *slog.Logger, reg *metrics.Registry, s Settings) *Job {
	if s.RawDays < 7 {
		s.RawDays = 90 // never below a week: see Run
	}
	if s.BodyTTL <= 0 {
		s.BodyTTL = 2 * time.Hour
	}
	if s.OutboxTTL <= 0 {
		s.OutboxTTL = 30 * 24 * time.Hour
	}
	return &Job{DB: db, Log: log, Settings: s, Now: time.Now,
		removed: reg.NewCounter("lastmile_retention_removed_total", "Records removed or cleared by retention.", "kind")}
}

// Run summarises recent days and removes expired data, in one transaction.
func (j *Job) Run(ctx context.Context) error {
	now := j.Now()
	// Raw data is deleted in whole days, and only days long finished: the
	// summaries of the last week are recomputed on every run, so a day is
	// summarised many times while complete and never after its rows start
	// being deleted (RawDays is at least 7).
	rawBefore := startOfDay(now.AddDate(0, 0, -j.Settings.RawDays))
	return j.DB.System(ctx, func(tx *store.SystemTx) error {
		if _, err := tx.AggregateRunStats(ctx, startOfDay(now.AddDate(0, 0, -summaryDays)), now); err != nil {
			return err
		}
		r, err := tx.Purge(ctx, now.Add(-j.Settings.BodyTTL), rawBefore, now.Add(-j.Settings.OutboxTTL))
		if err != nil {
			return err
		}
		j.removed.Add(float64(r.BodiesCleared), "message_text")
		j.removed.Add(float64(r.Messages), "messages")
		j.removed.Add(float64(r.Runs), "runs")
		j.removed.Add(float64(r.Deliveries), "webhook_deliveries")
		j.removed.Add(float64(r.Emails), "emails")
		if r.Runs+r.Messages+r.BodiesCleared > 0 {
			j.Log.InfoContext(ctx, "retention", "message_text_cleared", r.BodiesCleared, "messages", r.Messages, "runs", r.Runs)
		}
		return nil
	})
}

// summaryDays is how many recent days are re-summarised on every run.
const summaryDays = 6

var nairobi = func() *time.Location {
	loc, err := time.LoadLocation(store.ReportTimeZone)
	if err != nil {
		return time.FixedZone("EAT", 3*60*60) // Kenya has no daylight saving
	}
	return loc
}()

func startOfDay(t time.Time) time.Time {
	t = t.In(nairobi)
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, nairobi)
}
