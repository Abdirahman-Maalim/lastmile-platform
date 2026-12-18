package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/Abdirahman-Maalim/lastmile-platform/internal/secure"
)

// Client is a customer account.
type Client struct {
	ID              string     `json:"id"`
	Name            string     `json:"name"`
	Plan            string     `json:"plan"`
	Status          string     `json:"status"`
	Internal        bool       `json:"-"`
	AlertEmail      string     `json:"alert_email,omitempty"`
	WebhookURL      string     `json:"webhook_url,omitempty"`
	TermsVersion    string     `json:"terms_version,omitempty"`
	TermsAcceptedAt *time.Time `json:"terms_accepted_at,omitempty"`
	CreatedAt       time.Time  `json:"created_at"`

	webhookSecretEnc []byte
}

// WebhookSecretEnc is the encrypted webhook signing secret, if any.
func (c Client) WebhookSecretEnc() []byte { return c.webhookSecretEnc }

const clientCols = `id, name, plan, status, internal, coalesce(alert_email, ''), coalesce(webhook_url, ''),
	webhook_secret_enc, coalesce(terms_version, ''), terms_accepted_at, created_at`

func scanClient(row interface{ Scan(...any) error }) (Client, error) {
	var c Client
	err := row.Scan(&c.ID, &c.Name, &c.Plan, &c.Status, &c.Internal, &c.AlertEmail, &c.WebhookURL,
		&c.webhookSecretEnc, &c.TermsVersion, &c.TermsAcceptedAt, &c.CreatedAt)
	return c, mapErr(err)
}

// CreateClient adds a client account.
func (s *SystemTx) CreateClient(ctx context.Context, name, plan, alertEmail string) (Client, error) {
	var email any
	if alertEmail != "" {
		email = alertEmail
	}
	return scanClient(s.q.QueryRowContext(ctx,
		`INSERT INTO clients (name, plan, alert_email) VALUES ($1, $2, $3) RETURNING `+clientCols,
		name, plan, email))
}

// GetClient returns any client by ID.
func (s *SystemTx) GetClient(ctx context.Context, id string) (Client, error) {
	if !ValidID(id) {
		return Client{}, ErrNotFound
	}
	return scanClient(s.q.QueryRowContext(ctx, `SELECT `+clientCols+` FROM clients WHERE id = $1`, id))
}

// ListClients returns all clients, newest first.
func (s *SystemTx) ListClients(ctx context.Context) ([]Client, error) {
	rows, err := s.q.QueryContext(ctx, `SELECT `+clientCols+` FROM clients ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Client
	for rows.Next() {
		c, err := scanClient(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// InternalClientID returns the client that owns self-test plans.
func (s *SystemTx) InternalClientID(ctx context.Context) (string, error) {
	var id string
	err := s.q.QueryRowContext(ctx, `SELECT id FROM clients WHERE internal`).Scan(&id)
	return id, mapErr(err)
}

// SetClientStatus suspends or reactivates a client. Suspended clients'
// keys stop working and their plans stop running.
func (s *SystemTx) SetClientStatus(ctx context.Context, id, status string) error {
	if !ValidID(id) {
		return ErrNotFound
	}
	res, err := s.q.ExecContext(ctx, `UPDATE clients SET status = $2 WHERE id = $1 AND NOT internal`, id, status)
	return mustAffect(res, err)
}

// Client returns the transaction's own client.
func (c *ClientTx) Client(ctx context.Context) (Client, error) {
	return scanClient(c.q.QueryRowContext(ctx, `SELECT `+clientCols+` FROM clients WHERE id = $1`, c.clientID))
}

// AcceptTerms records which version of the terms the client accepted, when,
// and by whom.
func (c *ClientTx) AcceptTerms(ctx context.Context, version, by string) error {
	res, err := c.q.ExecContext(ctx,
		`UPDATE clients SET terms_version = $2, terms_accepted_at = now(), terms_accepted_by = $3 WHERE id = $1`,
		c.clientID, version, by)
	return mustAffect(res, err)
}

// SetAlertEmail sets or clears the alert email address.
func (c *ClientTx) SetAlertEmail(ctx context.Context, email string) error {
	var v any
	if email != "" {
		v = email
	}
	res, err := c.q.ExecContext(ctx, `UPDATE clients SET alert_email = $2 WHERE id = $1`, c.clientID, v)
	return mustAffect(res, err)
}

// SetWebhook sets the alert webhook URL and its encrypted signing secret.
// An empty URL removes the webhook.
func (c *ClientTx) SetWebhook(ctx context.Context, url string, secretEnc []byte) error {
	var u any
	if url != "" {
		u = url
	} else {
		secretEnc = nil
	}
	res, err := c.q.ExecContext(ctx,
		`UPDATE clients SET webhook_url = $2, webhook_secret_enc = $3 WHERE id = $1`, c.clientID, u, secretEnc)
	return mustAffect(res, err)
}

// API keys ------------------------------------------------------------------

// APIKey describes a key without its secret.
type APIKey struct {
	ID         string     `json:"id"`
	ClientID   string     `json:"client_id"`
	Prefix     string     `json:"prefix"`
	Name       string     `json:"name"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	RevokedAt  *time.Time `json:"revoked_at,omitempty"`
}

// CreateAPIKey makes a key for a client and returns the full token. The
// token is shown once; only its hash is stored.
func (s *SystemTx) CreateAPIKey(ctx context.Context, clientID, name string) (string, APIKey, error) {
	if !ValidID(clientID) {
		return "", APIKey{}, ErrNotFound
	}
	token, prefix, hash, err := secure.NewToken(secure.KindAPIKey)
	if err != nil {
		return "", APIKey{}, err
	}
	var k APIKey
	err = s.q.QueryRowContext(ctx,
		`INSERT INTO api_keys (client_id, prefix, secret_hash, name) VALUES ($1, $2, $3, $4)
		 RETURNING id, client_id, prefix, name, created_at`,
		clientID, prefix, hash, name).Scan(&k.ID, &k.ClientID, &k.Prefix, &k.Name, &k.CreatedAt)
	if err != nil {
		return "", APIKey{}, mapErr(err)
	}
	return token, k, nil
}

// ListAPIKeys lists a client's keys.
func (s *SystemTx) ListAPIKeys(ctx context.Context, clientID string) ([]APIKey, error) {
	if !ValidID(clientID) {
		return nil, ErrNotFound
	}
	rows, err := s.q.QueryContext(ctx,
		`SELECT id, client_id, prefix, name, created_at, last_used_at, revoked_at
		 FROM api_keys WHERE client_id = $1 ORDER BY created_at`, clientID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []APIKey
	for rows.Next() {
		var k APIKey
		if err := rows.Scan(&k.ID, &k.ClientID, &k.Prefix, &k.Name, &k.CreatedAt, &k.LastUsedAt, &k.RevokedAt); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// RevokeAPIKey revokes a key at once.
func (s *SystemTx) RevokeAPIKey(ctx context.Context, keyID string) error {
	if !ValidID(keyID) {
		return ErrNotFound
	}
	res, err := s.q.ExecContext(ctx,
		`UPDATE api_keys SET revoked_at = now() WHERE id = $1 AND revoked_at IS NULL`, keyID)
	return mustAffect(res, err)
}

// ErrUnauthorized is returned for any credential that does not check out.
// It never says why, so callers cannot probe for valid prefixes.
var ErrUnauthorized = errors.New("unauthorized")

// AuthenticateAPIKey checks a token and returns its client and key IDs.
// Revoked keys and suspended clients are refused.
func (s *SystemTx) AuthenticateAPIKey(ctx context.Context, token string) (clientID, keyID string, err error) {
	prefix, hash, err := secure.ParseToken(secure.KindAPIKey, token)
	if err != nil {
		return "", "", ErrUnauthorized
	}
	var stored []byte
	var revoked *time.Time
	var status string
	var lastUsed *time.Time
	err = s.q.QueryRowContext(ctx,
		`SELECT k.id, k.client_id, k.secret_hash, k.revoked_at, k.last_used_at, c.status
		 FROM api_keys k JOIN clients c ON c.id = k.client_id
		 WHERE k.prefix = $1`, prefix).Scan(&keyID, &clientID, &stored, &revoked, &lastUsed, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", ErrUnauthorized
	}
	if err != nil {
		return "", "", err
	}
	if !secure.HashesEqual(stored, hash) || revoked != nil || status != "active" {
		return "", "", ErrUnauthorized
	}
	// Record use at most once a minute, to avoid a write on every request.
	if lastUsed == nil || time.Since(*lastUsed) > time.Minute {
		if _, err := s.q.ExecContext(ctx, `UPDATE api_keys SET last_used_at = now() WHERE id = $1`, keyID); err != nil {
			return "", "", err
		}
	}
	return clientID, keyID, nil
}

func mustAffect(res sql.Result, err error) error {
	if err != nil {
		return mapErr(err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}
