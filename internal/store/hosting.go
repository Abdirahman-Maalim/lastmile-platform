package store

import (
	"context"
	"errors"
	"time"

	"github.com/Abdirahman-Maalim/lastmile-platform/internal/secure"
)

// Allocation lends one of our SIMs to a testing platform, which receives
// every SMS that arrives on it through a signed webhook.
type Allocation struct {
	ID         string     `json:"id"`
	ClientID   string     `json:"client_id"`
	SIMID      string     `json:"-"`
	WebhookURL string     `json:"webhook_url"`
	StartsAt   time.Time  `json:"starts_at"`
	EndsAt     *time.Time `json:"ends_at,omitempty"`

	msisdnEnc []byte
}

// MSISDNEnc is the lent number, encrypted.
func (a Allocation) MSISDNEnc() []byte { return a.msisdnEnc }

const allocationCols = `id, client_id, sim_id, webhook_url, starts_at, ends_at, msisdn_enc`

func scanAllocation(row interface{ Scan(...any) error }) (Allocation, error) {
	var a Allocation
	err := row.Scan(&a.ID, &a.ClientID, &a.SIMID, &a.WebhookURL, &a.StartsAt, &a.EndsAt, &a.msisdnEnc)
	return a, mapErr(err)
}

// ErrSIMNotLendable is returned for SIMs that are inactive or not set aside
// for hosting.
var ErrSIMNotLendable = errors.New("the SIM must be active and have the hosting role")

// CreateAllocation lends a hosting SIM to a client and returns the webhook
// signing secret, shown once. The caller validates the webhook URL.
func (s *SystemTx) CreateAllocation(ctx context.Context, keys *secure.Keys, clientID, simID, webhookURL string, now time.Time) (string, Allocation, error) {
	if !ValidID(clientID) || !ValidID(simID) {
		return "", Allocation{}, ErrNotFound
	}
	var msisdnEnc []byte
	err := s.q.QueryRowContext(ctx,
		`SELECT msisdn_enc FROM sims WHERE id = $1 AND active AND role = 'hosting'`, simID).Scan(&msisdnEnc)
	if errors.Is(mapErr(err), ErrNotFound) {
		return "", Allocation{}, ErrSIMNotLendable
	}
	if err != nil {
		return "", Allocation{}, err
	}
	secret, err := secure.RandomSecret()
	if err != nil {
		return "", Allocation{}, err
	}
	enc, err := keys.Encrypt([]byte(secret), PurposeHostingWebhookSecret)
	if err != nil {
		return "", Allocation{}, err
	}
	a, err := scanAllocation(s.q.QueryRowContext(ctx, `
		INSERT INTO hosting_allocations (client_id, sim_id, msisdn_enc, webhook_url, webhook_secret_enc, starts_at)
		VALUES ($1, $2, $3, $4, $5, $6) RETURNING `+allocationCols,
		clientID, simID, msisdnEnc, webhookURL, enc, now))
	if err != nil {
		return "", Allocation{}, err
	}
	return secret, a, nil
}

// EndAllocation stops forwarding a SIM's messages.
func (s *SystemTx) EndAllocation(ctx context.Context, id string, now time.Time) error {
	if !ValidID(id) {
		return ErrNotFound
	}
	res, err := s.q.ExecContext(ctx,
		`UPDATE hosting_allocations SET ends_at = $2 WHERE id = $1 AND ends_at IS NULL`, id, now)
	return mustAffect(res, err)
}

// ListAllocations returns every allocation, open ones first.
func (s *SystemTx) ListAllocations(ctx context.Context) ([]Allocation, error) {
	rows, err := s.q.QueryContext(ctx,
		`SELECT `+allocationCols+` FROM hosting_allocations ORDER BY ends_at IS NOT NULL, starts_at DESC`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Allocation
	for rows.Next() {
		a, err := scanAllocation(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// AllocationAt returns the allocation of a SIM that covered time at, if
// any. Choosing by time (not "open now") matters when a phone uploads late:
// an SMS that arrived while the SIM was lent to one platform must never go
// to the next one.
func (s *SystemTx) AllocationAt(ctx context.Context, simID string, at time.Time) (Allocation, bool, error) {
	a, err := scanAllocation(s.q.QueryRowContext(ctx, `
		SELECT `+allocationCols+` FROM hosting_allocations
		WHERE sim_id = $1 AND starts_at <= $2 AND (ends_at IS NULL OR ends_at > $2)
		ORDER BY starts_at DESC LIMIT 1`, simID, at))
	if errors.Is(err, ErrNotFound) {
		return Allocation{}, false, nil
	}
	return a, err == nil, err
}

// IsHostingSIM reports whether a SIM is set aside for number hosting.
func (s *SystemTx) IsHostingSIM(ctx context.Context, simID string) (bool, error) {
	var ok bool
	err := s.q.QueryRowContext(ctx, `SELECT role = 'hosting' FROM sims WHERE id = $1`, simID).Scan(&ok)
	return ok, mapErr(err)
}

// ClearMessageBody deletes a message's text.
func (s *SystemTx) ClearMessageBody(ctx context.Context, messageID string) error {
	_, err := s.q.ExecContext(ctx, `UPDATE messages SET body = NULL WHERE id = $1`, messageID)
	return err
}

// MarkForwarded records that a message was queued for its platform, and
// deletes its body from the messages table (the webhook payload holds it
// until delivery, then is cleared too).
func (s *SystemTx) MarkForwarded(ctx context.Context, messageID string) error {
	res, err := s.q.ExecContext(ctx,
		`UPDATE messages SET forwarded = true, body = NULL WHERE id = $1`, messageID)
	return mustAffect(res, err)
}

// ListHostedNumbers returns the client's allocations.
func (c *ClientTx) ListHostedNumbers(ctx context.Context) ([]Allocation, error) {
	rows, err := c.q.QueryContext(ctx,
		`SELECT `+allocationCols+` FROM hosting_allocations WHERE client_id = $1
		 ORDER BY ends_at IS NOT NULL, starts_at DESC`, c.clientID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Allocation
	for rows.Next() {
		a, err := scanAllocation(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// Usage ------------------------------------------------------------------------

// UsageDay is one day's count of one metric.
type UsageDay struct {
	Day    string `json:"day"`
	Metric string `json:"metric"`
	Count  int64  `json:"count"`
}

// Usage returns the client's daily usage between two dates (inclusive).
func (c *ClientTx) Usage(ctx context.Context, from, to time.Time) ([]UsageDay, error) {
	rows, err := c.q.QueryContext(ctx, `
		SELECT to_char(day, 'YYYY-MM-DD'), metric, count FROM usage_daily
		WHERE client_id = $1 AND day BETWEEN $2::date AND $3::date
		ORDER BY day, metric`, c.clientID, from.Format("2006-01-02"), to.Format("2006-01-02"))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []UsageDay
	for rows.Next() {
		var u UsageDay
		if err := rows.Scan(&u.Day, &u.Metric, &u.Count); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// UsageForClient is Usage for any client, for admin reports and invoices.
func (s *SystemTx) UsageForClient(ctx context.Context, clientID string, from, to time.Time) ([]UsageDay, error) {
	if !ValidID(clientID) {
		return nil, ErrNotFound
	}
	rows, err := s.q.QueryContext(ctx, `
		SELECT to_char(day, 'YYYY-MM-DD'), metric, count FROM usage_daily
		WHERE client_id = $1 AND day BETWEEN $2::date AND $3::date
		ORDER BY day, metric`, clientID, from.Format("2006-01-02"), to.Format("2006-01-02"))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []UsageDay
	for rows.Next() {
		var u UsageDay
		if err := rows.Scan(&u.Day, &u.Metric, &u.Count); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}
