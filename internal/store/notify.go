package store

import (
	"context"
	"encoding/json"
	"time"

	"github.com/lib/pq"
)

// Incidents to announce -------------------------------------------------------

// IncidentNotice is an incident that has opened or closed and has not been
// announced yet, with what is needed to announce it.
type IncidentNotice struct {
	Incident
	Event            string // "incident.opened" or "incident.closed"
	ClientName       string
	PlanName         string
	AlertEmail       string
	WebhookURL       string
	WebhookSecretEnc []byte
}

// LockIncidentNotices locks incidents whose opening or closing has not been
// announced yet. Openings come before closings of the same incident.
func (s *SystemTx) LockIncidentNotices(ctx context.Context, limit int) ([]IncidentNotice, error) {
	rows, err := s.q.QueryContext(ctx, `
		SELECT i.id, coalesce(i.client_id::text, ''), coalesce(i.plan_id::text, ''), i.scope,
		       coalesce(i.network, ''), coalesce(i.probe_id::text, ''), i.cause, i.classifier_inputs,
		       i.started_at, i.ended_at,
		       CASE WHEN i.notified_open_at IS NULL THEN 'incident.opened' ELSE 'incident.closed' END,
		       coalesce(c.name, ''), coalesce(p.name, ''), coalesce(c.alert_email, ''), coalesce(c.webhook_url, ''),
		       c.webhook_secret_enc
		FROM incidents i
		LEFT JOIN clients c ON c.id = i.client_id
		LEFT JOIN test_plans p ON p.id = i.plan_id
		WHERE i.notified_open_at IS NULL OR (i.ended_at IS NOT NULL AND i.notified_close_at IS NULL)
		ORDER BY i.started_at
		LIMIT $1
		FOR UPDATE OF i SKIP LOCKED`, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []IncidentNotice
	for rows.Next() {
		var n IncidentNotice
		var in []byte
		if err := rows.Scan(&n.ID, &n.ClientID, &n.PlanID, &n.Scope, &n.Network, &n.ProbeID, &n.Cause, &in,
			&n.StartedAt, &n.EndedAt, &n.Event, &n.ClientName, &n.PlanName, &n.AlertEmail, &n.WebhookURL,
			&n.WebhookSecretEnc); err != nil {
			return nil, err
		}
		n.ClassifierInputs = in
		out = append(out, n)
	}
	return out, rows.Err()
}

// MarkIncidentNotified records that an incident's opening or closing has
// been queued for announcement.
func (s *SystemTx) MarkIncidentNotified(ctx context.Context, incidentID, event string, at time.Time) error {
	col := "notified_open_at"
	if event == "incident.closed" {
		col = "notified_close_at"
	}
	// col is one of two fixed names, never caller text.
	res, err := s.q.ExecContext(ctx, `UPDATE incidents SET `+col+` = $2 WHERE id = $1`, incidentID, at)
	return mustAffect(res, err)
}

// Webhooks ---------------------------------------------------------------------

// QueueWebhook adds a webhook delivery. The idempotency key makes queueing
// the same event twice harmless.
func (s *SystemTx) QueueWebhook(ctx context.Context, clientID, allocationID, eventType, key string, payload any, at time.Time) error {
	b, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	var alloc any
	if allocationID != "" {
		alloc = allocationID
	}
	_, err = s.q.ExecContext(ctx, `
		INSERT INTO webhook_deliveries (client_id, allocation_id, event_type, idempotency_key, payload, next_attempt_at)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (idempotency_key) DO NOTHING`, clientID, alloc, eventType, key, b, at)
	return err
}

// WebhookJob is a claimed webhook delivery with its target and secret.
type WebhookJob struct {
	ID        string
	EventType string
	Payload   json.RawMessage
	Attempts  int
	URL       string
	SecretEnc []byte
	// SecretPurpose says which key purpose the secret was encrypted with.
	SecretPurpose string
}

// ClaimWebhooks claims due webhook deliveries. The target URL and secret
// are read at delivery time, so a client that changes or removes its
// webhook stops receiving at once.
func (s *SystemTx) ClaimWebhooks(ctx context.Context, now time.Time, claimFor time.Duration, limit int) ([]WebhookJob, error) {
	rows, err := s.q.QueryContext(ctx, `
		WITH c AS (
		  SELECT id FROM webhook_deliveries
		  WHERE status = 'pending' AND next_attempt_at <= $1 AND (claimed_until IS NULL OR claimed_until < $1)
		  ORDER BY next_attempt_at
		  LIMIT $3
		  FOR UPDATE SKIP LOCKED)
		UPDATE webhook_deliveries d SET claimed_until = $1::timestamptz + make_interval(secs => $2),
		  attempts = d.attempts + 1
		FROM c WHERE d.id = c.id
		RETURNING d.id`, now, claimFor.Seconds(), limit)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, nil
	}

	rows, err = s.q.QueryContext(ctx, `
		SELECT d.id, d.event_type, d.payload, d.attempts,
		  coalesce(CASE WHEN d.allocation_id IS NULL THEN cl.webhook_url ELSE h.webhook_url END, ''),
		  CASE WHEN d.allocation_id IS NULL THEN cl.webhook_secret_enc ELSE h.webhook_secret_enc END,
		  CASE WHEN d.allocation_id IS NULL THEN $2 ELSE $3 END
		FROM webhook_deliveries d
		LEFT JOIN clients cl ON cl.id = d.client_id
		LEFT JOIN hosting_allocations h ON h.id = d.allocation_id
		WHERE d.id = ANY ($1::uuid[])`, pq.Array(ids), PurposeClientWebhookSecret, PurposeHostingWebhookSecret)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []WebhookJob
	for rows.Next() {
		var j WebhookJob
		var p []byte
		if err := rows.Scan(&j.ID, &j.EventType, &p, &j.Attempts, &j.URL, &j.SecretEnc, &j.SecretPurpose); err != nil {
			return nil, err
		}
		j.Payload = p
		out = append(out, j)
	}
	return out, rows.Err()
}

// Purposes for encrypted webhook secrets. These are labels bound into the
// encryption, not secrets themselves.
const (
	PurposeClientWebhookSecret  = "client.webhook_secret"  //nolint:gosec // a label, not a credential
	PurposeHostingWebhookSecret = "hosting.webhook_secret" //nolint:gosec // a label, not a credential
)

// FinishWebhook records a delivery result. On success, or when giving up,
// the payload is cleared: forwarded SMS text is not kept.
func (s *SystemTx) FinishWebhook(ctx context.Context, id string, delivered bool, giveUp bool, retryAt time.Time, errMsg string, now time.Time) error {
	if len(errMsg) > 500 {
		errMsg = errMsg[:500]
	}
	var err error
	switch {
	case delivered:
		_, err = s.q.ExecContext(ctx, `
			UPDATE webhook_deliveries SET status = 'delivered', delivered_at = $2, payload = NULL,
			  claimed_until = NULL, last_error = NULL WHERE id = $1`, id, now)
	case giveUp:
		_, err = s.q.ExecContext(ctx, `
			UPDATE webhook_deliveries SET status = 'failed', payload = NULL, claimed_until = NULL, last_error = $2
			WHERE id = $1`, id, nullString(errMsg))
	default:
		_, err = s.q.ExecContext(ctx, `
			UPDATE webhook_deliveries SET next_attempt_at = $2, claimed_until = NULL, last_error = $3
			WHERE id = $1`, id, retryAt, nullString(errMsg))
	}
	return err
}

// Email ------------------------------------------------------------------------

// QueueEmail adds an email to the outbox. The idempotency key makes queueing
// the same email twice harmless.
func (s *SystemTx) QueueEmail(ctx context.Context, clientID, key, to, subject, body string, at time.Time) error {
	var cid any
	if clientID != "" {
		cid = clientID
	}
	_, err := s.q.ExecContext(ctx, `
		INSERT INTO email_outbox (client_id, idempotency_key, to_addr, subject, body, next_attempt_at)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (idempotency_key) DO NOTHING`, cid, key, to, subject, body, at)
	return err
}

// EmailJob is a claimed email.
type EmailJob struct {
	ID       string
	To       string
	Subject  string
	Body     string
	Attempts int
}

// ClaimEmails claims due emails.
func (s *SystemTx) ClaimEmails(ctx context.Context, now time.Time, claimFor time.Duration, limit int) ([]EmailJob, error) {
	rows, err := s.q.QueryContext(ctx, `
		WITH c AS (
		  SELECT id FROM email_outbox
		  WHERE status = 'pending' AND next_attempt_at <= $1 AND (claimed_until IS NULL OR claimed_until < $1)
		  ORDER BY next_attempt_at
		  LIMIT $3
		  FOR UPDATE SKIP LOCKED)
		UPDATE email_outbox e SET claimed_until = $1::timestamptz + make_interval(secs => $2), attempts = e.attempts + 1
		FROM c WHERE e.id = c.id
		RETURNING e.id, e.to_addr, e.subject, e.body, e.attempts`, now, claimFor.Seconds(), limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []EmailJob
	for rows.Next() {
		var j EmailJob
		if err := rows.Scan(&j.ID, &j.To, &j.Subject, &j.Body, &j.Attempts); err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// FinishEmail records an email result.
func (s *SystemTx) FinishEmail(ctx context.Context, id string, sent, giveUp bool, retryAt time.Time, errMsg string, now time.Time) error {
	if len(errMsg) > 500 {
		errMsg = errMsg[:500]
	}
	var err error
	switch {
	case sent:
		_, err = s.q.ExecContext(ctx, `
			UPDATE email_outbox SET status = 'sent', sent_at = $2, claimed_until = NULL, last_error = NULL WHERE id = $1`, id, now)
	case giveUp:
		_, err = s.q.ExecContext(ctx, `
			UPDATE email_outbox SET status = 'failed', claimed_until = NULL, last_error = $2 WHERE id = $1`, id, nullString(errMsg))
	default:
		_, err = s.q.ExecContext(ctx, `
			UPDATE email_outbox SET next_attempt_at = $2, claimed_until = NULL, last_error = $3 WHERE id = $1`,
			id, retryAt, nullString(errMsg))
	}
	return err
}

// ListWebhookDeliveries shows a client its recent webhook deliveries
// (without payloads), newest first.
func (c *ClientTx) ListWebhookDeliveries(ctx context.Context, limit int) ([]WebhookDelivery, error) {
	rows, err := c.q.QueryContext(ctx, `
		SELECT id, event_type, status, attempts, coalesce(last_error, ''), created_at, delivered_at
		FROM webhook_deliveries WHERE client_id = $1
		ORDER BY created_at DESC LIMIT $2`, c.clientID, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []WebhookDelivery
	for rows.Next() {
		var d WebhookDelivery
		if err := rows.Scan(&d.ID, &d.EventType, &d.Status, &d.Attempts, &d.LastError, &d.CreatedAt, &d.DeliveredAt); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// WebhookDelivery is one delivery as shown to the client.
type WebhookDelivery struct {
	ID          string     `json:"id"`
	EventType   string     `json:"event_type"`
	Status      string     `json:"status"`
	Attempts    int        `json:"attempts"`
	LastError   string     `json:"last_error,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
	DeliveredAt *time.Time `json:"delivered_at,omitempty"`
}
