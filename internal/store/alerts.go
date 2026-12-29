package store

import (
	"context"
	"time"
)

// Quality alert kinds.
const (
	AlertFalseDelivery  = "false_delivery"
	AlertContentChanged = "content_changed"
)

// QualityAlert is a problem a delivery rate alone does not show, on one
// plan and network.
type QualityAlert struct {
	ID            string    `json:"id"`
	ClientID      string    `json:"-"`
	PlanID        string    `json:"plan_id"`
	Network       string    `json:"network"`
	Kind          string    `json:"kind"`
	Runs          int       `json:"runs"`
	SenderChanged int       `json:"sender_changed,omitempty"`
	TextChanged   int       `json:"text_changed,omitempty"`
	FirstAt       time.Time `json:"first_at"`
	LastAt        time.Time `json:"last_at"`
	CreatedAt     time.Time `json:"created_at"`
}

// RaiseFalseDeliveryAlerts opens one alert per plan and network for
// receipts that said "delivered" for test messages that never reached our
// phone. Runs our own phone spoiled, and runs not yet classified, wait.
// Each receipt is reported once.
func (s *SystemTx) RaiseFalseDeliveryAlerts(ctx context.Context, now time.Time) (int, error) {
	var n int
	err := s.q.QueryRowContext(ctx, `
		WITH x AS (
		  SELECT rr.run_id, r.client_id, r.plan_id, r.network, r.sent_at
		  FROM run_receipts rr JOIN test_runs r ON r.id = rr.run_id
		  WHERE rr.alerted_at IS NULL AND rr.status = 'delivered'
		    AND r.status = 'missing' AND r.classification IS NOT NULL AND r.classification <> 'probe'
		  FOR UPDATE OF rr SKIP LOCKED),
		marked AS (
		  UPDATE run_receipts SET alerted_at = $1 FROM x WHERE run_receipts.run_id = x.run_id),
		raised AS (
		  INSERT INTO quality_alerts (client_id, plan_id, network, kind, runs, first_at, last_at, created_at)
		  SELECT client_id, plan_id, network, 'false_delivery', count(*), min(sent_at), max(sent_at), $1
		  FROM x GROUP BY client_id, plan_id, network
		  RETURNING 1)
		SELECT count(*) FROM raised`, now).Scan(&n)
	return n, err
}

// RaiseContentAlerts opens an alert for a plan and network when at least
// threshold messages in the last window arrived with a changed sender ID
// or text. Plans tested too rarely to reach the threshold within window get
// a longer one: the time threshold+1 of their tests take. A single odd
// message is left to the monthly report; once alerted, a plan and network
// stay quiet for cooldown, and messages already reported are not counted
// again.
func (s *SystemTx) RaiseContentAlerts(ctx context.Context, now time.Time, window time.Duration, threshold int, cooldown time.Duration) (int, error) {
	res, err := s.q.ExecContext(ctx, `
		INSERT INTO quality_alerts (client_id, plan_id, network, kind, runs, sender_changed, text_changed,
		                            first_at, last_at, created_at)
		SELECT r.client_id, r.plan_id, r.network, 'content_changed', count(*),
		       count(*) FILTER (WHERE r.sender_changed), count(*) FILTER (WHERE r.text_changed),
		       min(r.delivered_at), max(r.delivered_at), $1
		FROM test_runs r JOIN test_plans p ON p.id = r.plan_id
		WHERE p.kind = 'client' AND r.created_at >= $1::timestamptz
		    - make_interval(secs => greatest($2, ($3::int + 1) * greatest(p.interval_seconds, p.timeout_seconds + 120)))
		  AND r.status IN ('delivered', 'late') AND (r.sender_changed OR r.text_changed)
		  AND NOT EXISTS (
		    SELECT 1 FROM quality_alerts q
		    WHERE q.plan_id = r.plan_id AND q.network = r.network AND q.kind = 'content_changed'
		      AND (q.created_at > $1::timestamptz - make_interval(secs => $4) OR q.last_at >= r.delivered_at))
		GROUP BY r.client_id, r.plan_id, r.network
		HAVING count(*) >= $3::int`, now, window.Seconds(), threshold, cooldown.Seconds())
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}

// AlertNotice is a quality alert waiting to be announced, with where to.
type AlertNotice struct {
	QualityAlert
	PlanName   string
	AlertEmail string
	WebhookURL string
}

// LockAlertNotices locks quality alerts not yet announced.
func (s *SystemTx) LockAlertNotices(ctx context.Context, limit int) ([]AlertNotice, error) {
	rows, err := s.q.QueryContext(ctx, `
		SELECT a.id, a.client_id, a.plan_id, a.network, a.kind, a.runs, a.sender_changed, a.text_changed,
		       a.first_at, a.last_at, a.created_at,
		       p.name, coalesce(c.alert_email, ''), coalesce(c.webhook_url, '')
		FROM quality_alerts a
		JOIN clients c ON c.id = a.client_id
		JOIN test_plans p ON p.id = a.plan_id
		WHERE a.notified_at IS NULL
		ORDER BY a.created_at
		LIMIT $1
		FOR UPDATE OF a SKIP LOCKED`, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []AlertNotice
	for rows.Next() {
		var n AlertNotice
		if err := rows.Scan(&n.ID, &n.ClientID, &n.PlanID, &n.Network, &n.Kind, &n.Runs, &n.SenderChanged,
			&n.TextChanged, &n.FirstAt, &n.LastAt, &n.CreatedAt, &n.PlanName, &n.AlertEmail, &n.WebhookURL); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// MarkAlertNotified records that an alert has been queued for announcement.
func (s *SystemTx) MarkAlertNotified(ctx context.Context, id string, at time.Time) error {
	res, err := s.q.ExecContext(ctx, `UPDATE quality_alerts SET notified_at = $2 WHERE id = $1`, id, at)
	return mustAffect(res, err)
}

// ListQualityAlerts returns the client's quality alerts, newest first.
func (c *ClientTx) ListQualityAlerts(ctx context.Context, before time.Time, limit int) ([]QualityAlert, error) {
	rows, err := c.q.QueryContext(ctx, `
		SELECT id, client_id, plan_id, network, kind, runs, sender_changed, text_changed,
		       first_at, last_at, created_at
		FROM quality_alerts
		WHERE client_id = $1 AND created_at < $2
		ORDER BY created_at DESC LIMIT $3`, c.clientID, before, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []QualityAlert
	for rows.Next() {
		var a QualityAlert
		if err := rows.Scan(&a.ID, &a.ClientID, &a.PlanID, &a.Network, &a.Kind, &a.Runs, &a.SenderChanged,
			&a.TextChanged, &a.FirstAt, &a.LastAt, &a.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}
