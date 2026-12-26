package store

import (
	"context"
	"errors"
	"time"
)

// ReportTimeZone is the zone days are counted in for reports and summaries.
const ReportTimeZone = "Africa/Nairobi"

// Nairobi is ReportTimeZone as a Go location. Kenya has no daylight saving,
// so a fixed UTC+3 zone is exact and needs no time zone database.
var Nairobi = time.FixedZone("EAT", 3*60*60)

// AggregateRunStats (re)computes daily summaries for every Nairobi day from
// the day of `from` to the day of `to`, inclusive. Existing rows for those
// days are replaced, including rows whose plan or network no longer has
// counted runs. Callers must pass a `from` at the start of a day whose raw
// rows are all still present.
func (s *SystemTx) AggregateRunStats(ctx context.Context, from, to time.Time) (int, error) {
	if _, err := s.q.ExecContext(ctx, `
		DELETE FROM run_stats_daily
		WHERE day BETWEEN ($1::timestamptz AT TIME ZONE $3)::date AND ($2::timestamptz AT TIME ZONE $3)::date`,
		from, to, ReportTimeZone); err != nil {
		return 0, err
	}
	res, err := s.q.ExecContext(ctx, `
		INSERT INTO run_stats_daily (client_id, plan_id, network, day, total, delivered, late, missing, failed,
		                             p50_delay_ms, p95_delay_ms, sender_changed, text_changed,
		                             receipts, false_delivery, early_receipt, false_failure)
		SELECT client_id, plan_id, network, (scheduled_at AT TIME ZONE $3)::date AS day,
		       count(*),
		       count(*) FILTER (WHERE status = 'delivered'),
		       count(*) FILTER (WHERE status = 'late'),
		       count(*) FILTER (WHERE status = 'missing'),
		       count(*) FILTER (WHERE status = 'failed'),
		       percentile_disc(0.5) WITHIN GROUP (ORDER BY delay_ms) FILTER (WHERE delay_ms IS NOT NULL),
		       percentile_disc(0.95) WITHIN GROUP (ORDER BY delay_ms) FILTER (WHERE delay_ms IS NOT NULL),
		       count(*) FILTER (WHERE sender_changed),
		       count(*) FILTER (WHERE text_changed),
		       count(*) FILTER (WHERE `+receiptCheckSQL+` IS NOT NULL),
		       count(*) FILTER (WHERE `+receiptCheckSQL+` = 'false_delivery'),
		       count(*) FILTER (WHERE `+receiptCheckSQL+` = 'early_receipt'),
		       count(*) FILTER (WHERE `+receiptCheckSQL+` = 'false_failure')
		FROM test_runs
		LEFT JOIN LATERAL (
		  SELECT status AS receipt_status, reported_at AS receipt_at FROM run_receipts WHERE run_id = test_runs.id
		) rr ON true
		WHERE scheduled_at >= ($1::timestamptz AT TIME ZONE $3)::date AT TIME ZONE $3
		  AND scheduled_at < (($2::timestamptz AT TIME ZONE $3)::date + 1) AT TIME ZONE $3
		  AND status IN ('delivered', 'late', 'missing', 'failed')
		  -- runs our own phones spoiled are not counted at all
		  AND coalesce(classification, '') <> 'probe'
		GROUP BY client_id, plan_id, network, day`,
		from, to, ReportTimeZone)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}

// SummaryStart returns where the next summary run must start, if known.
func (s *SystemTx) SummaryStart(ctx context.Context) (time.Time, bool, error) {
	var t time.Time
	err := s.q.QueryRowContext(ctx, `SELECT summarised_from FROM retention_state`).Scan(&t)
	if errors.Is(mapErr(err), ErrNotFound) {
		return time.Time{}, false, nil
	}
	return t, err == nil, err
}

// SetSummaryStart records where the next summary run must start.
func (s *SystemTx) SetSummaryStart(ctx context.Context, t time.Time) error {
	_, err := s.q.ExecContext(ctx, `
		INSERT INTO retention_state (id, summarised_from) VALUES (true, $1)
		ON CONFLICT (id) DO UPDATE SET summarised_from = EXCLUDED.summarised_from`, t)
	return err
}

// OldestRun returns the scheduled time of the oldest run, if any.
func (s *SystemTx) OldestRun(ctx context.Context) (time.Time, bool, error) {
	var t *time.Time
	if err := s.q.QueryRowContext(ctx, `SELECT min(scheduled_at) FROM test_runs`).Scan(&t); err != nil {
		return time.Time{}, false, err
	}
	if t == nil {
		return time.Time{}, false, nil
	}
	return *t, true, nil
}

// Retention deletes run in batches, each in its own short transaction, so a
// large backlog never holds locks for long. Each returns how many rows it
// touched; callers repeat until it returns less than the limit.

// ClearOldBodies clears the text of up to limit messages received before t.
func (s *SystemTx) ClearOldBodies(ctx context.Context, before time.Time, limit int) (int, error) {
	return s.batch(ctx, `
		UPDATE messages SET body = NULL WHERE id IN (
		  SELECT id FROM messages WHERE body IS NOT NULL AND received_server_at < $1 LIMIT $2)`, before, limit)
}

// DeleteOldRuns deletes up to limit runs scheduled before t, whatever their
// status (a run that old can only be abandoned).
func (s *SystemTx) DeleteOldRuns(ctx context.Context, before time.Time, limit int) (int, error) {
	return s.batch(ctx, `
		DELETE FROM test_runs WHERE id IN (
		  SELECT id FROM test_runs WHERE scheduled_at < $1 LIMIT $2)`, before, limit)
}

// DeleteOldMessages deletes up to limit messages received before t that no
// remaining run refers to.
func (s *SystemTx) DeleteOldMessages(ctx context.Context, before time.Time, limit int) (int, error) {
	return s.batch(ctx, `
		DELETE FROM messages WHERE id IN (
		  SELECT id FROM messages WHERE received_server_at < $1 AND matched_run_id IS NULL LIMIT $2)`, before, limit)
}

// DeleteOldOutbox deletes up to limit finished webhook deliveries and emails
// created before t.
func (s *SystemTx) DeleteOldOutbox(ctx context.Context, before time.Time, limit int) (int, error) {
	a, err := s.batch(ctx, `
		DELETE FROM webhook_deliveries WHERE id IN (
		  SELECT id FROM webhook_deliveries WHERE status <> 'pending' AND created_at < $1 LIMIT $2)`, before, limit)
	if err != nil {
		return a, err
	}
	b, err := s.batch(ctx, `
		DELETE FROM email_outbox WHERE id IN (
		  SELECT id FROM email_outbox WHERE status <> 'pending' AND created_at < $1 LIMIT $2)`, before, limit)
	return a + b, err
}

func (s *SystemTx) batch(ctx context.Context, q string, before time.Time, limit int) (int, error) {
	res, err := s.q.ExecContext(ctx, q, before, limit)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}

// DayStats is one summary row, for reports.
type DayStats struct {
	PlanID     string
	PlanName   string
	Network    string
	Day        time.Time
	Total      int
	Delivered  int
	Late       int
	Missing    int
	Failed     int
	P50DelayMS *int64
	P95DelayMS *int64
	// Arrived messages whose sender ID or text differed from the plan's.
	SenderChanged int
	TextChanged   int
	// Delivery receipts the client forwarded, and those the phone contradicted.
	Receipts, FalseDelivery, EarlyReceipt, FalseFailure int
}

// ClientStats returns a client's daily summaries between two dates
// (inclusive), with plan names.
func (s *SystemTx) ClientStats(ctx context.Context, clientID string, from, to time.Time) ([]DayStats, error) {
	if !ValidID(clientID) {
		return nil, ErrNotFound
	}
	rows, err := s.q.QueryContext(ctx, `
		SELECT r.plan_id, p.name, r.network, r.day, r.total, r.delivered, r.late, r.missing, r.failed,
		       r.p50_delay_ms, r.p95_delay_ms, r.sender_changed, r.text_changed,
		       r.receipts, r.false_delivery, r.early_receipt, r.false_failure
		FROM run_stats_daily r JOIN test_plans p ON p.id = r.plan_id
		WHERE r.client_id = $1 AND r.day BETWEEN $2::date AND $3::date
		ORDER BY p.name, r.network, r.day`, clientID, from.Format("2006-01-02"), to.Format("2006-01-02"))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []DayStats
	for rows.Next() {
		var d DayStats
		if err := rows.Scan(&d.PlanID, &d.PlanName, &d.Network, &d.Day, &d.Total, &d.Delivered, &d.Late,
			&d.Missing, &d.Failed, &d.P50DelayMS, &d.P95DelayMS, &d.SenderChanged, &d.TextChanged,
			&d.Receipts, &d.FalseDelivery, &d.EarlyReceipt, &d.FalseFailure); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// ClientIncidents returns a client's incidents that overlap a period.
func (s *SystemTx) ClientIncidents(ctx context.Context, clientID string, from, to time.Time) ([]Incident, error) {
	if !ValidID(clientID) {
		return nil, ErrNotFound
	}
	rows, err := s.q.QueryContext(ctx, `
		SELECT `+incidentCols+` FROM incidents
		WHERE client_id = $1 AND started_at < $3 AND (ended_at IS NULL OR ended_at >= $2)
		ORDER BY started_at`, clientID, from, to)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Incident
	for rows.Next() {
		i, err := scanIncident(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, i)
	}
	return out, rows.Err()
}
