package store

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/lib/pq"
)

// Plan is a test plan: what to test, on which networks, how often.
type Plan struct {
	ID               string          `json:"id"`
	ClientID         string          `json:"-"`
	Name             string          `json:"name"`
	Kind             string          `json:"-"`
	TriggerKind      string          `json:"trigger_kind"`
	TriggerConfig    json.RawMessage `json:"trigger_config"`
	HasTriggerSecret bool            `json:"has_trigger_secret"`
	SenderPattern    string          `json:"sender_pattern,omitempty"`
	CodePattern      string          `json:"code_pattern,omitempty"`
	ExpectedText     string          `json:"expected_text,omitempty"`
	Networks         []string        `json:"networks"`
	IntervalSeconds  int             `json:"interval_seconds"`
	LateAfterSeconds int             `json:"late_after_seconds"`
	TimeoutSeconds   int             `json:"timeout_seconds"`
	Enabled          bool            `json:"enabled"`
	NextRunAt        time.Time       `json:"next_run_at"`
	CreatedAt        time.Time       `json:"created_at"`
	// Warnings are notes about settings that won't behave as a client may
	// expect. Filled in by the API; never stored.
	Warnings []string `json:"warnings,omitempty"`

	triggerSecretEnc []byte
}

// TriggerSecretEnc is the encrypted secret sent to the client's endpoint.
func (p Plan) TriggerSecretEnc() []byte { return p.triggerSecretEnc }

// PurposeTriggerSecret binds encrypted trigger secrets to their use.
const PurposeTriggerSecret = "plan.trigger_secret"

const planCols = `id, client_id, name, kind, trigger_kind, trigger_config, trigger_secret_enc,
	coalesce(sender_pattern, ''), coalesce(code_pattern, ''), coalesce(expected_text, ''), networks, interval_seconds,
	late_after_seconds, timeout_seconds, enabled, next_run_at, created_at`

func scanPlan(row interface{ Scan(...any) error }) (Plan, error) {
	var p Plan
	var cfg []byte
	err := row.Scan(&p.ID, &p.ClientID, &p.Name, &p.Kind, &p.TriggerKind, &cfg, &p.triggerSecretEnc,
		&p.SenderPattern, &p.CodePattern, &p.ExpectedText, pq.Array(&p.Networks), &p.IntervalSeconds,
		&p.LateAfterSeconds, &p.TimeoutSeconds, &p.Enabled, &p.NextRunAt, &p.CreatedAt)
	p.TriggerConfig = cfg
	p.HasTriggerSecret = len(p.triggerSecretEnc) > 0
	return p, mapErr(err)
}

// PlanInput holds the fields a plan is created or replaced with. Callers
// validate them first (see the api package); the database checks them again.
type PlanInput struct {
	Name             string
	TriggerKind      string
	TriggerConfig    json.RawMessage
	TriggerSecretEnc []byte // nil keeps the current secret on update
	ClearSecret      bool
	SenderPattern    string
	CodePattern      string
	ExpectedText     string
	Networks         []string
	IntervalSeconds  int
	LateAfterSeconds int
	TimeoutSeconds   int
	Enabled          bool
}

// ErrTermsNotAccepted is returned when a client that has not accepted the
// current terms tries to create or enable a test plan.
var ErrTermsNotAccepted = errors.New("the current terms of use have not been accepted")

func (c *ClientTx) requireTerms(ctx context.Context, currentTerms string) error {
	var ok bool
	err := c.q.QueryRowContext(ctx,
		`SELECT coalesce(terms_version = $2, false) FROM clients WHERE id = $1`, c.clientID, currentTerms).Scan(&ok)
	if err != nil {
		return mapErr(err)
	}
	if !ok {
		return ErrTermsNotAccepted
	}
	return nil
}

func cfgOrEmpty(c json.RawMessage) []byte {
	if len(c) == 0 {
		return []byte("{}")
	}
	return c
}

// CreatePlan adds a test plan. It is refused until the client has accepted
// currentTerms.
func (c *ClientTx) CreatePlan(ctx context.Context, currentTerms string, in PlanInput) (Plan, error) {
	if err := c.requireTerms(ctx, currentTerms); err != nil {
		return Plan{}, err
	}
	return scanPlan(c.q.QueryRowContext(ctx, `
		INSERT INTO test_plans (client_id, name, trigger_kind, trigger_config, trigger_secret_enc,
		  sender_pattern, code_pattern, networks, interval_seconds, late_after_seconds, timeout_seconds, enabled,
		  expected_text)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
		RETURNING `+planCols,
		c.clientID, in.Name, in.TriggerKind, cfgOrEmpty(in.TriggerConfig), in.TriggerSecretEnc,
		nullString(in.SenderPattern), nullString(in.CodePattern), pq.Array(in.Networks),
		in.IntervalSeconds, in.LateAfterSeconds, in.TimeoutSeconds, in.Enabled, nullString(in.ExpectedText)))
}

// UpdatePlan replaces a plan's settings. Enabling a plan requires the
// current terms too.
func (c *ClientTx) UpdatePlan(ctx context.Context, currentTerms, id string, in PlanInput) (Plan, error) {
	if !ValidID(id) {
		return Plan{}, ErrNotFound
	}
	if in.Enabled {
		if err := c.requireTerms(ctx, currentTerms); err != nil {
			return Plan{}, err
		}
	}
	return scanPlan(c.q.QueryRowContext(ctx, `
		UPDATE test_plans SET
		  name = $3, trigger_kind = $4, trigger_config = $5,
		  trigger_secret_enc = CASE WHEN $13 THEN NULL WHEN $6::bytea IS NULL THEN trigger_secret_enc ELSE $6 END,
		  sender_pattern = $7, code_pattern = $8, networks = $9, interval_seconds = $10,
		  late_after_seconds = $11, timeout_seconds = $12, enabled = $14, expected_text = $15
		WHERE id = $1 AND client_id = $2 AND kind = 'client'
		RETURNING `+planCols,
		id, c.clientID, in.Name, in.TriggerKind, cfgOrEmpty(in.TriggerConfig), in.TriggerSecretEnc,
		nullString(in.SenderPattern), nullString(in.CodePattern), pq.Array(in.Networks),
		in.IntervalSeconds, in.LateAfterSeconds, in.TimeoutSeconds, in.ClearSecret, in.Enabled, nullString(in.ExpectedText)))
}

// GetPlan returns one of the client's plans.
func (c *ClientTx) GetPlan(ctx context.Context, id string) (Plan, error) {
	if !ValidID(id) {
		return Plan{}, ErrNotFound
	}
	return scanPlan(c.q.QueryRowContext(ctx,
		`SELECT `+planCols+` FROM test_plans WHERE id = $1 AND client_id = $2`, id, c.clientID))
}

// ListPlans returns the client's plans.
func (c *ClientTx) ListPlans(ctx context.Context) ([]Plan, error) {
	rows, err := c.q.QueryContext(ctx,
		`SELECT `+planCols+` FROM test_plans WHERE client_id = $1 ORDER BY created_at`, c.clientID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Plan
	for rows.Next() {
		p, err := scanPlan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// DeletePlan removes a plan and its history.
func (c *ClientTx) DeletePlan(ctx context.Context, id string) error {
	if !ValidID(id) {
		return ErrNotFound
	}
	res, err := c.q.ExecContext(ctx, `DELETE FROM test_plans WHERE id = $1 AND client_id = $2 AND kind = 'client'`, id, c.clientID)
	return mustAffect(res, err)
}

// GetPlan returns any plan.
func (s *SystemTx) GetPlan(ctx context.Context, id string) (Plan, error) {
	if !ValidID(id) {
		return Plan{}, ErrNotFound
	}
	return scanPlan(s.q.QueryRowContext(ctx, `SELECT `+planCols+` FROM test_plans WHERE id = $1`, id))
}

// EnsureSelfTestPlans creates or updates one self-test plan per network for
// the internal client: our own phones send an SMS to a SIM on that network.
func (s *SystemTx) EnsureSelfTestPlans(ctx context.Context, networks []string, intervalSeconds int, enabled bool) ([]Plan, error) {
	internalID, err := s.InternalClientID(ctx)
	if err != nil {
		return nil, err
	}
	var out []Plan
	for _, n := range networks {
		name := "self-test " + n
		p, err := scanPlan(s.q.QueryRowContext(ctx, `
			UPDATE test_plans SET interval_seconds = $3, enabled = $4
			WHERE client_id = $1 AND kind = 'self' AND name = $2
			RETURNING `+planCols, internalID, name, intervalSeconds, enabled))
		if errors.Is(err, ErrNotFound) {
			p, err = scanPlan(s.q.QueryRowContext(ctx, `
				INSERT INTO test_plans (client_id, name, kind, trigger_kind, networks, interval_seconds,
				  late_after_seconds, timeout_seconds, enabled)
				VALUES ($1, $2, 'self', 'probe_sms', $3, $4, 30, 300, $5)
				RETURNING `+planCols, internalID, name, pq.Array([]string{n}), intervalSeconds, enabled))
		}
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, nil
}
