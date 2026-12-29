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

// batchSize is how many rows one deletion transaction touches.
const batchSize = 5000

// Run summarises results and removes expired data.
//
// Summaries: the last summaryDays days are re-summarised on every run, plus any
// older days missed while the job was not running (tracked in the
// database), so every day is summarised while all its raw rows exist.
//
// Deletion: raw rows go in whole Nairobi days only, and only for days older
// than RawDays (at least a week), so a summary is never computed from a
// partly deleted day. Deletes run in small batches, each its own
// transaction.
func (j *Job) Run(ctx context.Context) error {
	now := j.Now()
	rawBefore := startOfDay(now.AddDate(0, 0, -j.Settings.RawDays))
	recent := startOfDay(now.AddDate(0, 0, -summaryDays))

	err := j.DB.System(ctx, func(tx *store.SystemTx) error {
		from := recent
		if saved, ok, err := tx.SummaryStart(ctx); err != nil {
			return err
		} else if ok {
			from = minTime(from, saved)
		} else if oldest, ok, err := tx.OldestRun(ctx); err != nil {
			return err
		} else if ok {
			from = minTime(from, startOfDay(oldest)) // first run: summarise everything
		}
		// Days before rawBefore may already be partly deleted: never redo them.
		if from.Before(rawBefore) {
			from = rawBefore
		}
		if _, err := tx.AggregateRunStats(ctx, from, now); err != nil {
			return err
		}
		return tx.SetSummaryStart(ctx, recent)
	})
	if err != nil {
		return err
	}

	steps := []struct {
		kind string
		fn   func(*store.SystemTx) (int, error)
	}{
		{"message_text", func(tx *store.SystemTx) (int, error) {
			return tx.ClearOldBodies(ctx, now.Add(-j.Settings.BodyTTL), batchSize)
		}},
		{"runs", func(tx *store.SystemTx) (int, error) { return tx.DeleteOldRuns(ctx, rawBefore, batchSize) }},
		{"messages", func(tx *store.SystemTx) (int, error) { return tx.DeleteOldMessages(ctx, rawBefore, batchSize) }},
		{"outbox", func(tx *store.SystemTx) (int, error) {
			return tx.DeleteOldOutbox(ctx, now.Add(-j.Settings.OutboxTTL), batchSize)
		}},
	}
	for _, st := range steps {
		total := 0
		for {
			var n int
			err := j.DB.System(ctx, func(tx *store.SystemTx) error {
				var err error
				n, err = st.fn(tx)
				return err
			})
			if err != nil {
				return err
			}
			total += n
			if n < batchSize || ctx.Err() != nil {
				break
			}
		}
		j.removed.Add(float64(total), st.kind)
		if total > 0 {
			j.Log.InfoContext(ctx, "retention", "kind", st.kind, "count", total)
		}
	}
	return nil
}

func minTime(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

// summaryDays is how many recent days are re-summarised on every run. It
// covers the 30 days within which a client may still forward a receipt.
const summaryDays = 31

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
