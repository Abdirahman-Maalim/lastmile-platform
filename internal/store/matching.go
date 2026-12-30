package store

import (
	"context"
	"encoding/json"
	"time"
)

// WaitingRun is a sent run waiting for its message.
type WaitingRun struct {
	RunID            string
	SIMID            string
	Network          string
	Kind             string // "client" or "self"
	SenderPattern    string
	CodePattern      string
	ExpectedText     string
	FromMSISDNEnc    []byte // self-tests: the sending SIM's number
	SentAt           time.Time
	LateAfterSeconds int
	TimeoutSeconds   int
}

// LockWaitingRuns locks sent runs that are still waiting for a message.
func (s *SystemTx) LockWaitingRuns(ctx context.Context, limit int) ([]WaitingRun, error) {
	rows, err := s.q.QueryContext(ctx, `
		SELECT r.id, r.sim_id, r.network, p.kind, coalesce(p.sender_pattern, ''), coalesce(p.code_pattern, ''),
		       coalesce(p.expected_text, ''),
		       fs.msisdn_enc, r.sent_at, p.late_after_seconds, p.timeout_seconds
		FROM test_runs r
		JOIN test_plans p ON p.id = r.plan_id
		LEFT JOIN sims fs ON fs.id = r.from_sim_id
		WHERE r.status = 'sent'
		ORDER BY r.sent_at
		LIMIT $1
		FOR UPDATE OF r SKIP LOCKED`, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []WaitingRun
	for rows.Next() {
		var w WaitingRun
		if err := rows.Scan(&w.RunID, &w.SIMID, &w.Network, &w.Kind, &w.SenderPattern, &w.CodePattern, &w.ExpectedText,
			&w.FromMSISDNEnc, &w.SentAt, &w.LateAfterSeconds, &w.TimeoutSeconds); err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// Candidate is an unmatched message that could belong to a run.
type Candidate struct {
	MessageID  string
	Sender     string
	Body       string
	ReceivedAt time.Time // corrected for the phone's clock offset
}

// LockCandidates locks unmatched, non-duplicate messages on a SIM whose
// corrected receive time falls in [from, to], oldest first.
func (s *SystemTx) LockCandidates(ctx context.Context, simID string, from, to time.Time) ([]Candidate, error) {
	rows, err := s.q.QueryContext(ctx, `
		SELECT id, sender, coalesce(body, ''), received_phone_at + clock_offset_ms * interval '1 millisecond'
		FROM messages
		WHERE sim_id = $1 AND matched_run_id IS NULL AND duplicate_of IS NULL AND body IS NOT NULL
		  -- a plain range first, so the index on (sim_id, received_phone_at) is used
		  AND received_phone_at BETWEEN $2::timestamptz - interval '1 day' AND $3::timestamptz + interval '1 day'
		  AND received_phone_at + clock_offset_ms * interval '1 millisecond' BETWEEN $2 AND $3
		ORDER BY 4
		FOR UPDATE SKIP LOCKED`, simID, from, to)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Candidate
	for rows.Next() {
		var c Candidate
		if err := rows.Scan(&c.MessageID, &c.Sender, &c.Body, &c.ReceivedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ContentCheck is what the phone showed, compared with what the plan
// expects. A nil flag means the check is off for the plan.
type ContentCheck struct {
	ReceivedSender string
	SenderChanged  *bool
	TextChanged    *bool
}

// MatchRun pairs a run with its message, records the delay and the content
// check, and deletes the message body: from now on only its keyed hash
// remains.
func (s *SystemTx) MatchRun(ctx context.Context, runID, messageID, status string, deliveredAt time.Time, delayMS int64, cc ContentCheck) error {
	res, err := s.q.ExecContext(ctx, `
		UPDATE test_runs SET status = $3, message_id = $2, delivered_at = $4, delay_ms = $5,
		  received_sender = $6, sender_changed = $7, text_changed = $8
		WHERE id = $1 AND status = 'sent'`, runID, messageID, status, deliveredAt, delayMS,
		nullString(cc.ReceivedSender), cc.SenderChanged, cc.TextChanged)
	if err := mustAffect(res, err); err != nil {
		return err
	}
	res, err = s.q.ExecContext(ctx, `
		UPDATE messages SET matched_run_id = $2, body = NULL
		WHERE id = $1 AND matched_run_id IS NULL`, messageID, runID)
	return mustAffect(res, err)
}

// ExpireRuns marks sent runs as missing once their window has closed and a
// grace period has passed. The grace covers phones that received the SMS in
// time but upload it a little later (polling, a short loss of data).
func (s *SystemTx) ExpireRuns(ctx context.Context, now time.Time, grace time.Duration) (int, error) {
	res, err := s.q.ExecContext(ctx, `
		WITH x AS (
		  SELECT r.id FROM test_runs r JOIN test_plans p ON p.id = r.plan_id
		  WHERE r.status = 'sent'
		    AND r.sent_at + make_interval(secs => p.timeout_seconds + $2) < $1
		  FOR UPDATE OF r SKIP LOCKED)
		UPDATE test_runs r SET status = 'missing' FROM x WHERE r.id = x.id`, now, grace.Seconds())
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}

// Classification -------------------------------------------------------------

// FinishedRun is a run that has an outcome but no classification yet.
type FinishedRun struct {
	RunID            string
	PlanID           string
	ClientID         string
	Kind             string
	Network          string
	Status           string
	TriggerStatus    int
	TriggerErrorKind string
	SentAt           *time.Time
	ScheduledAt      time.Time
	TimeoutSeconds   int
	IntervalSeconds  int
	// SelfTestsAsked is true once fresh self-tests were asked for this run.
	SelfTestsAsked  bool
	ProbeID         string
	ProbeActive     bool
	ProbeLastSeenAt *time.Time
	// The sending phone, for self-tests.
	HasFromProbe        bool
	FromProbeActive     bool
	FromProbeLastSeenAt *time.Time
}

// LockUnclassifiedRuns locks finished runs that still need a classification
// and are not waiting for self-tests.
func (s *SystemTx) LockUnclassifiedRuns(ctx context.Context, now time.Time, limit int) ([]FinishedRun, error) {
	rows, err := s.q.QueryContext(ctx, `
		SELECT r.id, r.plan_id, r.client_id, p.kind, r.network, r.status, coalesce(r.trigger_status, 0),
		       coalesce(r.trigger_error_kind, ''), r.sent_at, r.scheduled_at, p.timeout_seconds, p.interval_seconds,
		       r.self_tests_asked_at IS NOT NULL, pr.id, pr.status = 'active', pr.last_heartbeat_at,
		       fpr.id IS NOT NULL, coalesce(fpr.status = 'active', false), fpr.last_heartbeat_at
		FROM test_runs r
		JOIN test_plans p ON p.id = r.plan_id
		JOIN sims s ON s.id = r.sim_id
		JOIN probes pr ON pr.id = s.probe_id
		LEFT JOIN sims fs ON fs.id = r.from_sim_id
		LEFT JOIN probes fpr ON fpr.id = fs.probe_id
		WHERE r.classification IS NULL AND r.status IN ('delivered', 'late', 'missing', 'failed')
		  AND (r.classify_after IS NULL OR r.classify_after <= $2)
		-- Self-tests first: client results in the same batch use them as evidence.
		ORDER BY (p.kind = 'self') DESC, r.created_at
		LIMIT $1
		FOR UPDATE OF r SKIP LOCKED`, limit, now)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []FinishedRun
	for rows.Next() {
		var f FinishedRun
		if err := rows.Scan(&f.RunID, &f.PlanID, &f.ClientID, &f.Kind, &f.Network, &f.Status, &f.TriggerStatus,
			&f.TriggerErrorKind, &f.SentAt, &f.ScheduledAt, &f.TimeoutSeconds, &f.IntervalSeconds,
			&f.SelfTestsAsked, &f.ProbeID, &f.ProbeActive, &f.ProbeLastSeenAt,
			&f.HasFromProbe, &f.FromProbeActive, &f.FromProbeLastSeenAt); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// SelfTestStats counts our own self-tests to a network that finished in a
// window, and how many of them failed. Only self-tests already judged ok or
// network count: ones blamed on our own phones, or not yet judged, say
// nothing about the network.
func (s *SystemTx) SelfTestStats(ctx context.Context, network string, from, to time.Time) (total, failed int, err error) {
	err = s.q.QueryRowContext(ctx, `
		SELECT count(*), count(*) FILTER (WHERE r.status IN ('late', 'missing'))
		FROM test_runs r JOIN test_plans p ON p.id = r.plan_id
		WHERE p.kind = 'self' AND r.network = $1
		  AND r.classification IN ('ok', 'network')
		  AND r.sent_at BETWEEN $2 AND $3`, network, from, to).Scan(&total, &failed)
	return total, failed, err
}

// SetClassification stores a run's classification and the inputs behind it.
func (s *SystemTx) SetClassification(ctx context.Context, runID, class string, inputs any) error {
	b, err := json.Marshal(inputs)
	if err != nil {
		return err
	}
	res, err := s.q.ExecContext(ctx,
		`UPDATE test_runs SET classification = $2, classification_inputs = $3 WHERE id = $1`, runID, class, b)
	return mustAffect(res, err)
}

// RecentClasses returns the classifications of the latest n classified runs
// of a plan on a network created since a time, newest first. Runs blamed on
// our own phones and runs without enough evidence are skipped: they decide
// nothing. The time limit stops old results counting towards a new incident.
func (s *SystemTx) RecentClasses(ctx context.Context, planID, network string, n int, since time.Time) ([]string, error) {
	rows, err := s.q.QueryContext(ctx, `
		SELECT classification FROM test_runs
		WHERE plan_id = $1 AND network = $2 AND classification IN ('ok', 'client', 'network')
		  AND scheduled_at >= $4
		ORDER BY scheduled_at DESC
		LIMIT $3`, planID, network, n, since)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// FleetNumberHashes returns the lookup hashes of every number we have ever
// used, so client tests never count an SMS sent by one of our own phones.
func (s *SystemTx) FleetNumberHashes(ctx context.Context) (map[string]bool, error) {
	rows, err := s.q.QueryContext(ctx, `SELECT msisdn_hash FROM sims`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[string]bool{}
	for rows.Next() {
		var h []byte
		if err := rows.Scan(&h); err != nil {
			return nil, err
		}
		out[string(h)] = true
	}
	return out, rows.Err()
}
