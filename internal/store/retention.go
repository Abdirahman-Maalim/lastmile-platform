package store

import (
	"context"
	"time"
)

// ReportTimeZone is the zone days are counted in for reports and summaries.
const ReportTimeZone = "Africa/Nairobi"

// AggregateRunStats (re)computes daily summaries for runs scheduled from
// `from` up to (but not including) `to`. Days are counted in Nairobi time.
// It is safe to run repeatedly: each day's row is replaced.
func (s *SystemTx) AggregateRunStats(ctx context.Context, from, to time.Time) (int, error) {
	res, err := s.q.ExecContext(ctx, `
		INSERT INTO run_stats_daily (client_id, plan_id, network, day, total, delivered, late, missing, failed,
		                             p50_delay_ms, p95_delay_ms)
		SELECT client_id, plan_id, network, (scheduled_at AT TIME ZONE $3)::date AS day,
		       count(*),
		       count(*) FILTER (WHERE status = 'delivered'),
		       count(*) FILTER (WHERE status = 'late'),
		       count(*) FILTER (WHERE status = 'missing' AND coalesce(classification, '') <> 'probe'),
		       count(*) FILTER (WHERE status = 'failed' AND coalesce(classification, '') <> 'probe'),
		       percentile_disc(0.5) WITHIN GROUP (ORDER BY delay_ms) FILTER (WHERE delay_ms IS NOT NULL),
		       percentile_disc(0.95) WITHIN GROUP (ORDER BY delay_ms) FILTER (WHERE delay_ms IS NOT NULL)
		FROM test_runs
		WHERE scheduled_at >= $1 AND scheduled_at < $2
		  AND status IN ('delivered', 'late', 'missing', 'failed')
		  -- runs our own phones spoiled are not counted at all
		  AND coalesce(classification, '') <> 'probe'
		GROUP BY client_id, plan_id, network, day
		ON CONFLICT (plan_id, network, day) DO UPDATE SET
		  total = EXCLUDED.total, delivered = EXCLUDED.delivered, late = EXCLUDED.late,
		  missing = EXCLUDED.missing, failed = EXCLUDED.failed,
		  p50_delay_ms = EXCLUDED.p50_delay_ms, p95_delay_ms = EXCLUDED.p95_delay_ms`,
		from, to, ReportTimeZone)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}

// PurgeResult counts what a retention pass removed.
type PurgeResult struct {
	BodiesCleared int64
	Messages      int64
	Runs          int64
	Deliveries    int64
	Emails        int64
}

// Purge removes data past its retention:
//   - text of messages that were never matched, after bodyTTL
//   - raw runs and messages older than rawBefore (summaries are kept)
//   - finished webhook deliveries and emails older than outboxBefore
//
// Callers aggregate the affected days first.
func (s *SystemTx) Purge(ctx context.Context, bodyBefore, rawBefore, outboxBefore time.Time) (PurgeResult, error) {
	var r PurgeResult
	steps := []struct {
		n *int64
		q string
		t time.Time
	}{
		{&r.BodiesCleared, `UPDATE messages SET body = NULL WHERE body IS NOT NULL AND received_server_at < $1`, bodyBefore},
		{&r.Runs, `DELETE FROM test_runs WHERE scheduled_at < $1 AND status IN ('delivered', 'late', 'missing', 'failed')`, rawBefore},
		{&r.Messages, `DELETE FROM messages WHERE received_server_at < $1 AND matched_run_id IS NULL`, rawBefore},
		{&r.Deliveries, `DELETE FROM webhook_deliveries WHERE status <> 'pending' AND created_at < $1`, outboxBefore},
		{&r.Emails, `DELETE FROM email_outbox WHERE status <> 'pending' AND created_at < $1`, outboxBefore},
	}
	for _, st := range steps {
		res, err := s.q.ExecContext(ctx, st.q, st.t)
		if err != nil {
			return r, err
		}
		if *st.n, err = res.RowsAffected(); err != nil {
			return r, err
		}
	}
	return r, nil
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
}

// ClientStats returns a client's daily summaries between two dates
// (inclusive), with plan names.
func (s *SystemTx) ClientStats(ctx context.Context, clientID string, from, to time.Time) ([]DayStats, error) {
	if !ValidID(clientID) {
		return nil, ErrNotFound
	}
	rows, err := s.q.QueryContext(ctx, `
		SELECT r.plan_id, p.name, r.network, r.day, r.total, r.delivered, r.late, r.missing, r.failed,
		       r.p50_delay_ms, r.p95_delay_ms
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
			&d.Missing, &d.Failed, &d.P50DelayMS, &d.P95DelayMS); err != nil {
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
