package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/lib/pq"
)

// Run statuses.
const (
	RunQueued    = "queued"
	RunSending   = "sending"
	RunSent      = "sent"
	RunDelivered = "delivered"
	RunLate      = "late"
	RunMissing   = "missing"
	RunFailed    = "failed"
)

// Run is one test: one message on one network.
type Run struct {
	ID                   string          `json:"id"`
	PlanID               string          `json:"plan_id"`
	ClientID             string          `json:"-"`
	Network              string          `json:"network"`
	SIMID                string          `json:"-"`
	Status               string          `json:"status"`
	ScheduledAt          time.Time       `json:"scheduled_at"`
	SentAt               *time.Time      `json:"sent_at,omitempty"`
	GatewayMessageID     string          `json:"gateway_message_id,omitempty"`
	TriggerStatus        *int            `json:"trigger_status,omitempty"`
	DeliveredAt          *time.Time      `json:"delivered_at,omitempty"`
	DelayMS              *int64          `json:"delay_ms,omitempty"`
	ReceivedSender       string          `json:"received_sender,omitempty"`
	SenderChanged        *bool           `json:"sender_changed,omitempty"`
	TextChanged          *bool           `json:"text_changed,omitempty"`
	ReceiptStatus        string          `json:"receipt_status,omitempty"`
	ReceiptAt            *time.Time      `json:"receipt_at,omitempty"`
	ReceiptCheck         string          `json:"receipt_check,omitempty"`
	Classification       string          `json:"classification,omitempty"`
	ClassificationInputs json.RawMessage `json:"classification_detail,omitempty"`
	Error                string          `json:"error,omitempty"`
	CreatedAt            time.Time       `json:"created_at"`
}

const runCols = `id, plan_id, client_id, network, sim_id, status, scheduled_at, sent_at,
	coalesce(gateway_message_id, ''), trigger_status, delivered_at, delay_ms,
	coalesce(received_sender, ''), sender_changed, text_changed,
	coalesce((SELECT rr.status FROM run_receipts rr WHERE rr.run_id = test_runs.id), ''),
	(SELECT rr.reported_at FROM run_receipts rr WHERE rr.run_id = test_runs.id),
	coalesce(classification, ''), classification_inputs, coalesce(error, ''), created_at`

func scanRun(row interface{ Scan(...any) error }) (Run, error) {
	var r Run
	var inputs []byte
	err := row.Scan(&r.ID, &r.PlanID, &r.ClientID, &r.Network, &r.SIMID, &r.Status, &r.ScheduledAt, &r.SentAt,
		&r.GatewayMessageID, &r.TriggerStatus, &r.DeliveredAt, &r.DelayMS,
		&r.ReceivedSender, &r.SenderChanged, &r.TextChanged, &r.ReceiptStatus, &r.ReceiptAt,
		&r.Classification, &inputs, &r.Error, &r.CreatedAt)
	r.ClassificationInputs = inputs
	r.ReceiptCheck = receiptCheck(r)
	return r, mapErr(err)
}

// Scheduling -----------------------------------------------------------------

// DuePlan is a plan whose next run time has come.
type DuePlan struct {
	Plan
	Internal bool
}

// ClaimDuePlans locks plans that are due, moves their next run time forward
// and returns them. Only active clients that have accepted currentTerms are
// scheduled (self-test plans need neither). SKIP LOCKED lets several
// schedulers run without running a plan twice.
func (s *SystemTx) ClaimDuePlans(ctx context.Context, now time.Time, currentTerms string, limit int) ([]DuePlan, error) {
	rows, err := s.q.QueryContext(ctx, `
		WITH due AS (
		  SELECT p.id FROM test_plans p JOIN clients c ON c.id = p.client_id
		  WHERE p.enabled AND p.next_run_at <= $1 AND c.status = 'active'
		    AND (p.kind = 'self' OR c.terms_version = $2)
		  ORDER BY p.next_run_at
		  LIMIT $3
		  FOR UPDATE OF p SKIP LOCKED)
		UPDATE test_plans p SET next_run_at = $1::timestamptz + make_interval(secs => p.interval_seconds)
		FROM due WHERE p.id = due.id
		RETURNING p.id, p.client_id, p.name, p.kind, p.trigger_kind, p.trigger_config, p.trigger_secret_enc,
		  coalesce(p.sender_pattern, ''), coalesce(p.code_pattern, ''), p.networks, p.interval_seconds,
		  p.late_after_seconds, p.timeout_seconds, p.enabled, p.next_run_at, p.created_at, (p.kind = 'self')`,
		now, currentTerms, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []DuePlan
	for rows.Next() {
		var d DuePlan
		var cfg []byte
		err := rows.Scan(&d.ID, &d.ClientID, &d.Name, &d.Kind, &d.TriggerKind, &cfg, &d.triggerSecretEnc,
			&d.SenderPattern, &d.CodePattern, pq.Array(&d.Networks), &d.IntervalSeconds,
			&d.LateAfterSeconds, &d.TimeoutSeconds, &d.Enabled, &d.NextRunAt, &d.CreatedAt, &d.Internal)
		if err != nil {
			return nil, err
		}
		d.TriggerConfig = cfg
		out = append(out, d)
	}
	return out, rows.Err()
}

// SetNextRun moves a plan's next run time.
func (s *SystemTx) SetNextRun(ctx context.Context, planID string, at time.Time) error {
	res, err := s.q.ExecContext(ctx, `UPDATE test_plans SET next_run_at = $2 WHERE id = $1`, planID, at)
	return mustAffect(res, err)
}

// SIMPick says what kind of SIM to choose.
type SIMPick struct {
	Network      string
	HealthySince time.Time
	// ExcludeSIM keeps the sender and receiver of a self-test apart.
	ExcludeSIM string
	// PreferOther prefers a SIM on a network other than Network (the
	// sending side of a self-test, so self-tests cross networks).
	PreferOther bool
	// Exclusive skips SIMs that already wait for a client test. Every
	// client test then has its SIM to itself, so one client's message can
	// never be counted for another client's test.
	Exclusive bool
}

// PickSIM chooses a healthy shared SIM: active, on an active probe that sent
// a heartbeat since HealthySince, and lent to nobody. It returns "" when no
// SIM is available.
func (s *SystemTx) PickSIM(ctx context.Context, pick SIMPick) (string, error) {
	network, healthySince, excludeSIM, preferOther := pick.Network, pick.HealthySince, pick.ExcludeSIM, pick.PreferOther
	var id string
	var excl any
	if excludeSIM != "" {
		excl = excludeSIM
	}
	err := s.q.QueryRowContext(ctx, `
		SELECT s.id FROM sims s JOIN probes pr ON pr.id = s.probe_id
		WHERE s.active AND s.role = 'shared'
		  AND pr.status = 'active' AND pr.last_heartbeat_at >= $2
		  AND ($3::uuid IS NULL OR s.id <> $3::uuid)
		  AND ($4 OR s.network = $1)
		  AND NOT EXISTS (SELECT 1 FROM hosting_allocations h WHERE h.sim_id = s.id AND h.ends_at IS NULL)
		  AND (NOT $5 OR NOT EXISTS (
		    SELECT 1 FROM test_runs r JOIN test_plans p ON p.id = r.plan_id
		    WHERE r.sim_id = s.id AND r.status IN ('queued', 'sending', 'sent') AND p.kind = 'client'))
		ORDER BY CASE WHEN $4 THEN (s.network = $1)::int ELSE 0 END, random()
		LIMIT 1`, network, healthySince, excl, preferOther, pick.Exclusive).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// NewRun describes a run to queue.
type NewRun struct {
	PlanID      string
	ClientID    string
	Network     string
	SIMID       string
	FromSIMID   string // self-tests only
	ScheduledAt time.Time
}

// QueueRun adds a run to the queue.
func (s *SystemTx) QueueRun(ctx context.Context, n NewRun) (string, error) {
	var from any
	if n.FromSIMID != "" {
		from = n.FromSIMID
	}
	var id string
	err := s.q.QueryRowContext(ctx, `
		INSERT INTO test_runs (plan_id, client_id, network, sim_id, from_sim_id, scheduled_at)
		VALUES ($1, $2, $3, $4, $5, $6) RETURNING id`,
		n.PlanID, n.ClientID, n.Network, n.SIMID, from, n.ScheduledAt).Scan(&id)
	return id, mapErr(err)
}

// AddUsage adds to a client's usage counter for the Nairobi day that at
// falls in, the same day boundaries as reports and retention.
func (s *SystemTx) AddUsage(ctx context.Context, clientID string, at time.Time, metric string, n int) error {
	_, err := s.q.ExecContext(ctx, `
		INSERT INTO usage_daily (client_id, day, metric, count)
		VALUES ($1, ($2::timestamptz AT TIME ZONE '`+ReportTimeZone+`')::date, $3, $4)
		ON CONFLICT (client_id, day, metric) DO UPDATE SET count = usage_daily.count + EXCLUDED.count`,
		clientID, at, metric, n)
	return err
}

// Triggering -----------------------------------------------------------------

// TriggerTask is a claimed run with what is needed to start it.
type TriggerTask struct {
	RunID            string
	PlanID           string
	ClientID         string
	TriggerKind      string
	TriggerConfig    json.RawMessage
	TriggerSecretEnc []byte
	TargetMSISDNEnc  []byte
}

// ClaimTriggerTasks claims queued http and manual runs that are due. The
// claim expires after claimFor, so a crashed worker's runs are retried.
// probe_sms runs are claimed by the probe itself (ClaimProbeTasks).
func (s *SystemTx) ClaimTriggerTasks(ctx context.Context, now time.Time, claimFor time.Duration, limit int) ([]TriggerTask, error) {
	rows, err := s.q.QueryContext(ctx, `
		WITH c AS (
		  SELECT r.id FROM test_runs r JOIN test_plans p ON p.id = r.plan_id
		  WHERE r.status = 'queued' AND r.scheduled_at <= $1 AND p.trigger_kind IN ('http', 'manual')
		  ORDER BY r.scheduled_at
		  LIMIT $3
		  FOR UPDATE OF r SKIP LOCKED)
		UPDATE test_runs r SET status = 'sending', attempts = r.attempts + 1,
		  claimed_until = $1::timestamptz + make_interval(secs => $2)
		FROM c, test_plans p, sims s
		WHERE r.id = c.id AND p.id = r.plan_id AND s.id = r.sim_id
		RETURNING r.id, r.plan_id, r.client_id, p.trigger_kind, p.trigger_config, p.trigger_secret_enc, s.msisdn_enc`,
		now, claimFor.Seconds(), limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []TriggerTask
	for rows.Next() {
		var t TriggerTask
		var cfg []byte
		if err := rows.Scan(&t.RunID, &t.PlanID, &t.ClientID, &t.TriggerKind, &cfg, &t.TriggerSecretEnc, &t.TargetMSISDNEnc); err != nil {
			return nil, err
		}
		t.TriggerConfig = cfg
		out = append(out, t)
	}
	return out, rows.Err()
}

// MarkSent records that a run's message was sent at sentAt.
func (s *SystemTx) MarkSent(ctx context.Context, runID string, sentAt time.Time, gatewayID string, triggerStatus int) error {
	var status any
	if triggerStatus != 0 {
		status = triggerStatus
	}
	res, err := s.q.ExecContext(ctx, `
		UPDATE test_runs SET status = 'sent', sent_at = $2, gateway_message_id = $3, trigger_status = $4,
		  claimed_until = NULL
		WHERE id = $1 AND status = 'sending'`, runID, sentAt, nullString(gatewayID), status)
	return mustAffect(res, err)
}

// Trigger error kinds.
const (
	TriggerErrHTTP      = "http"      // the endpoint answered with an error status
	TriggerErrConfig    = "config"    // the endpoint address or settings are not allowed or invalid
	TriggerErrTransport = "transport" // no answer at all; could be our own network
)

// MarkTriggerFailed records that a run could not be started.
func (s *SystemTx) MarkTriggerFailed(ctx context.Context, runID, kind string, triggerStatus int, msg string) error {
	var status any
	if triggerStatus != 0 {
		status = triggerStatus
	}
	if len(msg) > 500 {
		msg = msg[:500]
	}
	res, err := s.q.ExecContext(ctx, `
		UPDATE test_runs SET status = 'failed', trigger_status = $2, error = $3, trigger_error_kind = $4,
		  claimed_until = NULL
		WHERE id = $1 AND status IN ('queued', 'sending')`, runID, status, msg, nullString(kind))
	return mustAffect(res, err)
}

// RecoverStuckRuns handles runs whose claim ran out without a result: HTTP
// and manual runs go back to the queue up to maxAttempts, and then fail.
// Probe self-tests that no phone picked up, or never confirmed, fail too.
// It returns how many runs were failed.
func (s *SystemTx) RecoverStuckRuns(ctx context.Context, now time.Time, maxAttempts int, probePickupWithin time.Duration) (int, error) {
	if _, err := s.q.ExecContext(ctx, `
		UPDATE test_runs r SET status = 'queued', claimed_until = NULL
		FROM test_plans p
		WHERE p.id = r.plan_id AND r.status = 'sending' AND r.claimed_until < $1
		  AND p.trigger_kind <> 'probe_sms' AND r.attempts < $2`, now, maxAttempts); err != nil {
		return 0, err
	}
	res, err := s.q.ExecContext(ctx, `
		UPDATE test_runs r SET status = 'failed', claimed_until = NULL,
		  error = CASE WHEN r.status = 'queued' THEN 'no phone picked up the self-test'
		               ELSE 'no confirmation that the message was sent' END
		FROM test_plans p
		WHERE p.id = r.plan_id
		  AND ((r.status = 'sending' AND r.claimed_until < $1)
		    OR (r.status = 'queued' AND p.trigger_kind = 'probe_sms'
		        AND r.scheduled_at < $1::timestamptz - make_interval(secs => $2)))`,
		now, probePickupWithin.Seconds())
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}

// Probe self-test tasks ------------------------------------------------------

// ProbeTask is a self-test SMS a probe must send.
type ProbeTask struct {
	RunID           string
	FromSlot        int
	TargetMSISDNEnc []byte
}

// ClaimProbeTasks gives a probe the due self-tests it must send from its own
// SIMs, and marks them as sending.
func (s *SystemTx) ClaimProbeTasks(ctx context.Context, probeID string, now time.Time, claimFor time.Duration, limit int) ([]ProbeTask, error) {
	rows, err := s.q.QueryContext(ctx, `
		WITH c AS (
		  SELECT r.id FROM test_runs r
		  JOIN test_plans p ON p.id = r.plan_id
		  JOIN sims fs ON fs.id = r.from_sim_id
		  WHERE r.status = 'queued' AND r.scheduled_at <= $2 AND p.trigger_kind = 'probe_sms'
		    AND fs.probe_id = $1 AND fs.active
		  ORDER BY r.scheduled_at
		  LIMIT $4
		  FOR UPDATE OF r SKIP LOCKED)
		UPDATE test_runs r SET status = 'sending', attempts = r.attempts + 1,
		  claimed_until = $2::timestamptz + make_interval(secs => $3)
		FROM c, sims fs, sims ts
		WHERE r.id = c.id AND fs.id = r.from_sim_id AND ts.id = r.sim_id
		RETURNING r.id, fs.slot, ts.msisdn_enc`,
		probeID, now, claimFor.Seconds(), limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []ProbeTask
	for rows.Next() {
		var t ProbeTask
		if err := rows.Scan(&t.RunID, &t.FromSlot, &t.TargetMSISDNEnc); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// ProbeReportedSend records a probe's report on a self-test it was given.
// Only the probe that owns the sending SIM can report, and only once.
func (s *SystemTx) ProbeReportedSend(ctx context.Context, probeID, runID string, sentAt time.Time, ok bool, msg string) error {
	if !ValidID(runID) {
		return ErrNotFound
	}
	if len(msg) > 500 {
		msg = msg[:500]
	}
	var res sql.Result
	var err error
	if ok {
		res, err = s.q.ExecContext(ctx, `
			UPDATE test_runs r SET status = 'sent', sent_at = $3, claimed_until = NULL
			FROM sims fs
			WHERE r.id = $2 AND fs.id = r.from_sim_id AND fs.probe_id = $1 AND r.status = 'sending'`,
			probeID, runID, sentAt)
	} else {
		res, err = s.q.ExecContext(ctx, `
			UPDATE test_runs r SET status = 'failed', error = $3, claimed_until = NULL
			FROM sims fs
			WHERE r.id = $2 AND fs.id = r.from_sim_id AND fs.probe_id = $1 AND r.status = 'sending'`,
			probeID, runID, nullString(msg))
	}
	return mustAffect(res, err)
}

// Reading runs ---------------------------------------------------------------

// ListRuns returns a client's runs, newest first, optionally for one plan,
// created before the cursor time.
func (c *ClientTx) ListRuns(ctx context.Context, planID string, before time.Time, limit int) ([]Run, error) {
	var plan any
	if planID != "" {
		if !ValidID(planID) {
			return nil, ErrNotFound
		}
		plan = planID
	}
	rows, err := c.q.QueryContext(ctx, `
		SELECT `+runCols+` FROM test_runs
		WHERE client_id = $1 AND ($2::uuid IS NULL OR plan_id = $2::uuid) AND created_at < $3
		ORDER BY created_at DESC LIMIT $4`, c.clientID, plan, before, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// GetRun returns any run.
func (s *SystemTx) GetRun(ctx context.Context, id string) (Run, error) {
	if !ValidID(id) {
		return Run{}, ErrNotFound
	}
	return scanRun(s.q.QueryRowContext(ctx, `SELECT `+runCols+` FROM test_runs WHERE id = $1`, id))
}
