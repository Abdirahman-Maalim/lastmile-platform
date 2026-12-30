package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// LateRun is a client run whose message is late and still not here.
type LateRun struct {
	RunID   string
	PlanID  string
	Network string
}

// LateRunsWithoutSelfTests returns waiting client runs that passed their
// late limit plus slack, and for which no self-tests were asked yet.
func (s *SystemTx) LateRunsWithoutSelfTests(ctx context.Context, now time.Time, slack time.Duration, limit int) ([]LateRun, error) {
	rows, err := s.q.QueryContext(ctx, `
		SELECT r.id, r.plan_id, r.network
		FROM test_runs r JOIN test_plans p ON p.id = r.plan_id
		WHERE r.status = 'sent' AND p.kind = 'client' AND r.self_tests_asked_at IS NULL
		  AND r.sent_at + make_interval(secs => p.late_after_seconds + $2) < $1
		ORDER BY r.sent_at
		LIMIT $3
		FOR UPDATE OF r SKIP LOCKED`, now, slack.Seconds(), limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []LateRun
	for rows.Next() {
		var l LateRun
		if err := rows.Scan(&l.RunID, &l.PlanID, &l.Network); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// MarkSelfTestsAsked records that fresh self-tests cover a run.
func (s *SystemTx) MarkSelfTestsAsked(ctx context.Context, runID string, at time.Time) error {
	res, err := s.q.ExecContext(ctx, `UPDATE test_runs SET self_tests_asked_at = $2 WHERE id = $1`, runID, at)
	return mustAffect(res, err)
}

// DeferClassification leaves a finished run unjudged until a later time.
func (s *SystemTx) DeferClassification(ctx context.Context, runID string, until time.Time) error {
	res, err := s.q.ExecContext(ctx, `UPDATE test_runs SET classify_after = $2 WHERE id = $1`, runID, until)
	return mustAffect(res, err)
}

// LockSelfTestPlan returns the enabled self-test plan of a network, or
// ErrNotFound. The lock keeps two workers from asking for the same
// self-tests at once.
func (s *SystemTx) LockSelfTestPlan(ctx context.Context, network string) (planID, clientID string, err error) {
	err = s.q.QueryRowContext(ctx, `
		SELECT id, client_id FROM test_plans
		WHERE kind = 'self' AND enabled AND $1 = ANY (networks)
		ORDER BY created_at LIMIT 1
		FOR UPDATE`, network).Scan(&planID, &clientID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", ErrNotFound
	}
	return planID, clientID, err
}

// CountSelfTests counts self-tests to a network scheduled since a time, and
// how many of them have no result yet.
func (s *SystemTx) CountSelfTests(ctx context.Context, network string, since time.Time) (total, pending int, err error) {
	err = s.q.QueryRowContext(ctx, `
		SELECT count(*), count(*) FILTER (WHERE r.classification IS NULL)
		FROM test_runs r JOIN test_plans p ON p.id = r.plan_id
		WHERE p.kind = 'self' AND r.network = $1 AND r.scheduled_at >= $2`, network, since).Scan(&total, &pending)
	return total, pending, err
}

// ProblemKnown reports whether an incident is already open for a plan on a
// network, or for the network itself.
func (s *SystemTx) ProblemKnown(ctx context.Context, planID, network string) (bool, error) {
	var known bool
	err := s.q.QueryRowContext(ctx, `
		SELECT EXISTS (SELECT 1 FROM incidents
		  WHERE ended_at IS NULL AND network = $2
		    AND ((scope = 'client' AND plan_id = $1) OR scope = 'network'))`, planID, network).Scan(&known)
	return known, err
}

// NetworksWithIncident lists networks with an open network incident.
func (s *SystemTx) NetworksWithIncident(ctx context.Context) ([]string, error) {
	rows, err := s.q.QueryContext(ctx, `
		SELECT DISTINCT network FROM incidents WHERE scope = 'network' AND ended_at IS NULL ORDER BY network`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}
