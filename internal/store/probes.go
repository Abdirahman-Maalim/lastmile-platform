package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/Abdirahman-Maalim/lastmile-platform/internal/secure"
)

// Probe is one phone in the fleet.
type Probe struct {
	ID              string     `json:"id"`
	Name            string     `json:"name"`
	Town            string     `json:"town"`
	Status          string     `json:"status"`
	LastHeartbeatAt *time.Time `json:"last_heartbeat_at,omitempty"`
	AppVersion      string     `json:"app_version,omitempty"`
	ClockOffsetMS   *int64     `json:"clock_offset_ms,omitempty"`
	BatteryPct      *int       `json:"battery_pct,omitempty"`
	Charging        *bool      `json:"charging,omitempty"`
	SignalDBM       *int       `json:"signal_dbm,omitempty"`
	CreatedAt       time.Time  `json:"created_at"`
}

const probeCols = `id, name, town, status, last_heartbeat_at, coalesce(app_version, ''), clock_offset_ms,
	battery_pct, charging, signal_dbm, created_at`

func scanProbe(row interface{ Scan(...any) error }) (Probe, error) {
	var p Probe
	err := row.Scan(&p.ID, &p.Name, &p.Town, &p.Status, &p.LastHeartbeatAt, &p.AppVersion, &p.ClockOffsetMS,
		&p.BatteryPct, &p.Charging, &p.SignalDBM, &p.CreatedAt)
	return p, mapErr(err)
}

// CreateProbe registers a phone and returns its token, shown once.
func (s *SystemTx) CreateProbe(ctx context.Context, name, town string) (string, Probe, error) {
	token, prefix, hash, err := secure.NewToken(secure.KindProbeToken)
	if err != nil {
		return "", Probe{}, err
	}
	p, err := scanProbe(s.q.QueryRowContext(ctx,
		`INSERT INTO probes (name, town, token_prefix, token_hash) VALUES ($1, $2, $3, $4) RETURNING `+probeCols,
		name, town, prefix, hash))
	if err != nil {
		return "", Probe{}, err
	}
	return token, p, nil
}

// RotateProbeToken replaces a probe's token; the old one stops working.
func (s *SystemTx) RotateProbeToken(ctx context.Context, probeID string) (string, error) {
	if !ValidID(probeID) {
		return "", ErrNotFound
	}
	token, prefix, hash, err := secure.NewToken(secure.KindProbeToken)
	if err != nil {
		return "", err
	}
	res, err := s.q.ExecContext(ctx,
		`UPDATE probes SET token_prefix = $2, token_hash = $3 WHERE id = $1 AND status = 'active'`, probeID, prefix, hash)
	if err := mustAffect(res, err); err != nil {
		return "", err
	}
	return token, nil
}

// RevokeProbe disables a lost or retired phone at once. Its SIMs are
// deactivated too, so no test is scheduled on them.
func (s *SystemTx) RevokeProbe(ctx context.Context, probeID string) error {
	if !ValidID(probeID) {
		return ErrNotFound
	}
	res, err := s.q.ExecContext(ctx,
		`UPDATE probes SET status = 'revoked', revoked_at = now() WHERE id = $1 AND status = 'active'`, probeID)
	if err := mustAffect(res, err); err != nil {
		return err
	}
	_, err = s.q.ExecContext(ctx, `UPDATE sims SET active = false, retired_at = now() WHERE probe_id = $1 AND active`, probeID)
	return err
}

// ListProbes returns the fleet.
func (s *SystemTx) ListProbes(ctx context.Context) ([]Probe, error) {
	rows, err := s.q.QueryContext(ctx, `SELECT `+probeCols+` FROM probes ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Probe
	for rows.Next() {
		p, err := scanProbe(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// GetProbe returns one probe.
func (s *SystemTx) GetProbe(ctx context.Context, id string) (Probe, error) {
	if !ValidID(id) {
		return Probe{}, ErrNotFound
	}
	return scanProbe(s.q.QueryRowContext(ctx, `SELECT `+probeCols+` FROM probes WHERE id = $1`, id))
}

// AuthenticateProbe checks a probe token and returns the probe ID.
func (s *SystemTx) AuthenticateProbe(ctx context.Context, token string) (string, error) {
	prefix, hash, err := secure.ParseToken(secure.KindProbeToken, token)
	if err != nil {
		return "", ErrUnauthorized
	}
	var id, status string
	var stored []byte
	err = s.q.QueryRowContext(ctx, `SELECT id, status, token_hash FROM probes WHERE token_prefix = $1`, prefix).
		Scan(&id, &status, &stored)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrUnauthorized
	}
	if err != nil {
		return "", err
	}
	if !secure.HashesEqual(stored, hash) || status != "active" {
		return "", ErrUnauthorized
	}
	return id, nil
}

// Heartbeat is what a probe reports about itself.
type Heartbeat struct {
	PhoneTime  time.Time
	AppVersion string
	BatteryPct *int
	Charging   *bool
	SignalDBM  *int
}

// RecordHeartbeat stores the probe's health and updates its clock offset.
// The offset (server time minus phone time) is smoothed, but reset when it
// jumps by more than a minute (the phone's clock was changed).
func (s *SystemTx) RecordHeartbeat(ctx context.Context, probeID string, hb Heartbeat, serverTime time.Time) (int64, error) {
	sample := serverTime.Sub(hb.PhoneTime).Milliseconds()
	var offset int64
	err := s.q.QueryRowContext(ctx, `
		UPDATE probes SET
		  last_heartbeat_at = $2,
		  app_version = $3,
		  battery_pct = $4,
		  charging = $5,
		  signal_dbm = $6,
		  clock_offset_ms = CASE
		    WHEN clock_offset_ms IS NULL OR abs(clock_offset_ms - $7) > 60000 THEN $7
		    ELSE round(clock_offset_ms * 0.7 + $7 * 0.3)::bigint
		  END
		WHERE id = $1 AND status = 'active'
		RETURNING clock_offset_ms`,
		probeID, serverTime, nullString(hb.AppVersion), hb.BatteryPct, hb.Charging, hb.SignalDBM, sample).Scan(&offset)
	return offset, mapErr(err)
}

// SIMs ------------------------------------------------------------------------

// SIM is one SIM card in a probe.
type SIM struct {
	ID              string     `json:"id"`
	ProbeID         string     `json:"probe_id"`
	Slot            int        `json:"slot"`
	Network         string     `json:"network"`
	Role            string     `json:"role"`
	Owner           string     `json:"owner"`
	RegistrationRef string     `json:"registration_ref,omitempty"`
	Active          bool       `json:"active"`
	CreatedAt       time.Time  `json:"created_at"`
	RetiredAt       *time.Time `json:"retired_at,omitempty"`

	msisdnEnc []byte
}

// MSISDNEnc is the encrypted phone number.
func (s SIM) MSISDNEnc() []byte { return s.msisdnEnc }

const simCols = `id, probe_id, slot, network, role, owner, coalesce(registration_ref, ''), active, created_at, retired_at, msisdn_enc`

func scanSIM(row interface{ Scan(...any) error }) (SIM, error) {
	var m SIM
	err := row.Scan(&m.ID, &m.ProbeID, &m.Slot, &m.Network, &m.Role, &m.Owner, &m.RegistrationRef,
		&m.Active, &m.CreatedAt, &m.RetiredAt, &m.msisdnEnc)
	return m, mapErr(err)
}

// NewSIM describes a SIM to add. MSISDN must already be normalised.
type NewSIM struct {
	ProbeID         string
	Slot            int
	Network         string
	MSISDN          string
	Role            string
	Owner           string
	RegistrationRef string
}

// AddSIM adds a SIM, storing the number encrypted and as a keyed hash.
func (s *SystemTx) AddSIM(ctx context.Context, keys *secure.Keys, n NewSIM) (SIM, error) {
	if !ValidID(n.ProbeID) {
		return SIM{}, ErrNotFound
	}
	enc, err := keys.Encrypt([]byte(n.MSISDN), PurposeMSISDN)
	if err != nil {
		return SIM{}, err
	}
	return scanSIM(s.q.QueryRowContext(ctx, `
		INSERT INTO sims (probe_id, slot, network, msisdn_enc, msisdn_hash, role, owner, registration_ref)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8) RETURNING `+simCols,
		n.ProbeID, n.Slot, n.Network, enc, keys.LookupHash(n.MSISDN), n.Role, n.Owner, nullString(n.RegistrationRef)))
}

// PurposeMSISDN binds encrypted phone numbers to their use.
const PurposeMSISDN = "sim.msisdn"

// RetireSIM takes a SIM out of service.
func (s *SystemTx) RetireSIM(ctx context.Context, simID string) error {
	if !ValidID(simID) {
		return ErrNotFound
	}
	res, err := s.q.ExecContext(ctx, `UPDATE sims SET active = false, retired_at = now() WHERE id = $1 AND active`, simID)
	return mustAffect(res, err)
}

// GetSIM returns one SIM.
func (s *SystemTx) GetSIM(ctx context.Context, id string) (SIM, error) {
	if !ValidID(id) {
		return SIM{}, ErrNotFound
	}
	return scanSIM(s.q.QueryRowContext(ctx, `SELECT `+simCols+` FROM sims WHERE id = $1`, id))
}

// ListSIMs returns SIMs, optionally for one probe ("" for all).
func (s *SystemTx) ListSIMs(ctx context.Context, probeID string) ([]SIM, error) {
	var rows *sql.Rows
	var err error
	if probeID == "" {
		rows, err = s.q.QueryContext(ctx, `SELECT `+simCols+` FROM sims ORDER BY probe_id, slot, created_at`)
	} else {
		if !ValidID(probeID) {
			return nil, ErrNotFound
		}
		rows, err = s.q.QueryContext(ctx, `SELECT `+simCols+` FROM sims WHERE probe_id = $1 ORDER BY slot, created_at`, probeID)
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []SIM
	for rows.Next() {
		m, err := scanSIM(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// resolveSIM finds the active SIM that received a message. With a slot it
// is that slot's SIM; without one it is the probe's only active SIM. When
// the phone has several SIMs and did not say which slot, the message is
// stored unattributed rather than guessed.
func (s *SystemTx) resolveSIM(ctx context.Context, probeID string, slot *int) (*string, error) {
	var id string
	var err error
	if slot != nil {
		err = s.q.QueryRowContext(ctx,
			`SELECT id FROM sims WHERE probe_id = $1 AND slot = $2 AND active`, probeID, *slot).Scan(&id)
	} else {
		err = s.q.QueryRowContext(ctx, `
			SELECT min(id::text)::uuid FROM sims WHERE probe_id = $1 AND active
			HAVING count(*) = 1`, probeID).Scan(&id)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &id, nil
}

func nullString(s string) any {
	if s == "" {
		return nil
	}
	return s
}
