package store

import (
	"context"
	"encoding/json"
	"time"
)

// Incident is a sustained problem: a client's route failing on a network,
// a network failing our own self-tests, or a probe going quiet.
type Incident struct {
	ID               string          `json:"id"`
	ClientID         string          `json:"-"`
	PlanID           string          `json:"plan_id,omitempty"`
	Scope            string          `json:"scope"`
	Network          string          `json:"network,omitempty"`
	ProbeID          string          `json:"-"`
	Cause            string          `json:"cause"`
	ClassifierInputs json.RawMessage `json:"evidence"`
	StartedAt        time.Time       `json:"started_at"`
	EndedAt          *time.Time      `json:"ended_at,omitempty"`
}

const incidentCols = `id, coalesce(client_id::text, ''), coalesce(plan_id::text, ''), scope, coalesce(network, ''),
	coalesce(probe_id::text, ''), cause, classifier_inputs, started_at, ended_at`

func scanIncident(row interface{ Scan(...any) error }) (Incident, error) {
	var i Incident
	var in []byte
	err := row.Scan(&i.ID, &i.ClientID, &i.PlanID, &i.Scope, &i.Network, &i.ProbeID, &i.Cause, &in, &i.StartedAt, &i.EndedAt)
	i.ClassifierInputs = in
	return i, mapErr(err)
}

func truncateCause(c string) string {
	if len(c) > 500 {
		return c[:500]
	}
	return c
}

// OpenClientIncident opens an incident for a client's plan on a network,
// unless one is already open. It reports whether a new one was opened.
func (s *SystemTx) OpenClientIncident(ctx context.Context, clientID, planID, network, cause string, evidence any, now time.Time) (bool, error) {
	b, err := json.Marshal(evidence)
	if err != nil {
		return false, err
	}
	res, err := s.q.ExecContext(ctx, `
		INSERT INTO incidents (client_id, plan_id, scope, network, cause, classifier_inputs, started_at)
		VALUES ($1, $2, 'client', $3, $4, $5, $6)
		ON CONFLICT (plan_id, network) WHERE ended_at IS NULL AND scope = 'client' DO NOTHING`,
		clientID, planID, network, truncateCause(cause), b, now)
	return affected(res, err)
}

// CloseClientIncident closes the open incident for a plan on a network.
func (s *SystemTx) CloseClientIncident(ctx context.Context, planID, network string, now time.Time) (bool, error) {
	res, err := s.q.ExecContext(ctx, `
		UPDATE incidents SET ended_at = $3
		WHERE plan_id = $1 AND network = $2 AND scope = 'client' AND ended_at IS NULL`, planID, network, now)
	return affected(res, err)
}

// OpenNetworkIncident opens an incident for a network, unless one is open.
func (s *SystemTx) OpenNetworkIncident(ctx context.Context, network, cause string, evidence any, now time.Time) (bool, error) {
	b, err := json.Marshal(evidence)
	if err != nil {
		return false, err
	}
	res, err := s.q.ExecContext(ctx, `
		INSERT INTO incidents (scope, network, cause, classifier_inputs, started_at)
		VALUES ('network', $1, $2, $3, $4)
		ON CONFLICT (network) WHERE ended_at IS NULL AND scope = 'network' DO NOTHING`,
		network, truncateCause(cause), b, now)
	return affected(res, err)
}

// CloseNetworkIncident closes the open incident for a network.
func (s *SystemTx) CloseNetworkIncident(ctx context.Context, network string, now time.Time) (bool, error) {
	res, err := s.q.ExecContext(ctx, `
		UPDATE incidents SET ended_at = $2 WHERE network = $1 AND scope = 'network' AND ended_at IS NULL`, network, now)
	return affected(res, err)
}

// OpenProbeIncident opens an incident for a probe, unless one is open.
func (s *SystemTx) OpenProbeIncident(ctx context.Context, probeID, cause string, now time.Time) (bool, error) {
	res, err := s.q.ExecContext(ctx, `
		INSERT INTO incidents (scope, probe_id, cause, started_at)
		VALUES ('probe', $1, $2, $3)
		ON CONFLICT (probe_id) WHERE ended_at IS NULL AND scope = 'probe' DO NOTHING`,
		probeID, truncateCause(cause), now)
	return affected(res, err)
}

// CloseProbeIncident closes the open incident for a probe.
func (s *SystemTx) CloseProbeIncident(ctx context.Context, probeID string, now time.Time) (bool, error) {
	res, err := s.q.ExecContext(ctx, `
		UPDATE incidents SET ended_at = $2 WHERE probe_id = $1 AND scope = 'probe' AND ended_at IS NULL`, probeID, now)
	return affected(res, err)
}

// ClosedTestsStopped is stored in an incident's evidence, as closed_because,
// when it was closed because testing stopped, not because tests passed.
const ClosedTestsStopped = "tests_stopped"

// CloseStaleIncidents closes incidents whose subject went away: the plan
// was disabled or no longer tests that network, nothing has been tested on
// it for six intervals (at least an hour), or the probe was revoked. It
// returns how many were closed.
func (s *SystemTx) CloseStaleIncidents(ctx context.Context, now time.Time) (int, error) {
	var total int64
	for _, q := range []string{`
		UPDATE incidents i SET ended_at = $1,
		  -- so nobody is told that a problem is fixed when we only lost sight of it
		  classifier_inputs = CASE WHEN jsonb_typeof(i.classifier_inputs) = 'object' THEN i.classifier_inputs ELSE '{}'::jsonb END
		    || jsonb_build_object('closed_because', '` + ClosedTestsStopped + `')
		FROM test_plans p
		WHERE i.scope = 'client' AND i.ended_at IS NULL AND p.id = i.plan_id
		  AND (NOT p.enabled OR NOT (i.network = ANY (p.networks)) OR NOT EXISTS (
		    SELECT 1 FROM test_runs r WHERE r.plan_id = p.id AND r.network = i.network
		      -- a test holds its SIM for its timeout plus grace, so plans with a
		      -- long timeout run less often than their interval says
		      AND r.scheduled_at > $1::timestamptz
		        - make_interval(secs => greatest(p.interval_seconds * 6, (p.timeout_seconds + 120) * 6, 3600))))`, `
		UPDATE incidents i SET ended_at = $1
		WHERE i.scope = 'network' AND i.ended_at IS NULL AND NOT EXISTS (
		  SELECT 1 FROM test_runs r JOIN test_plans p ON p.id = r.plan_id
		  WHERE p.kind = 'self' AND p.enabled AND r.network = i.network
		    AND r.scheduled_at > $1::timestamptz - make_interval(secs => greatest(p.interval_seconds * 6, 3600)))`, `
		UPDATE incidents i SET ended_at = $1
		FROM probes pr
		WHERE i.scope = 'probe' AND i.ended_at IS NULL AND pr.id = i.probe_id AND pr.status <> 'active'`,
	} {
		res, err := s.q.ExecContext(ctx, q, now)
		if err != nil {
			return 0, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return 0, err
		}
		total += n
	}
	return int(total), nil
}

// ProbeHealth is a probe's latest heartbeat.
type ProbeHealth struct {
	ProbeID    string
	Name       string
	LastSeenAt *time.Time
	BatteryPct *int
	Charging   *bool
	SignalDBM  *int
}

// ActiveProbeHealth returns every active probe's latest health.
func (s *SystemTx) ActiveProbeHealth(ctx context.Context) ([]ProbeHealth, error) {
	rows, err := s.q.QueryContext(ctx, `
		SELECT id, name, last_heartbeat_at, battery_pct, charging, signal_dbm
		FROM probes WHERE status = 'active' ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []ProbeHealth
	for rows.Next() {
		var p ProbeHealth
		if err := rows.Scan(&p.ProbeID, &p.Name, &p.LastSeenAt, &p.BatteryPct, &p.Charging, &p.SignalDBM); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ListIncidents returns the client's incidents, newest first, started
// before the cursor time.
func (c *ClientTx) ListIncidents(ctx context.Context, before time.Time, limit int) ([]Incident, error) {
	rows, err := c.q.QueryContext(ctx, `
		SELECT `+incidentCols+` FROM incidents
		WHERE client_id = $1 AND started_at < $2
		ORDER BY started_at DESC LIMIT $3`, c.clientID, before, limit)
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

// OpenIncidents returns all open incidents, for metrics and admin.
func (s *SystemTx) OpenIncidents(ctx context.Context) ([]Incident, error) {
	rows, err := s.q.QueryContext(ctx, `SELECT `+incidentCols+` FROM incidents WHERE ended_at IS NULL ORDER BY started_at`)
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

func affected(res interface{ RowsAffected() (int64, error) }, err error) (bool, error) {
	if err != nil {
		return false, mapErr(err)
	}
	n, err := res.RowsAffected()
	return n > 0, err
}
