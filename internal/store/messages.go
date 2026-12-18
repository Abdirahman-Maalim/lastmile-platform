package store

import (
	"context"
	"errors"
	"time"
)

// IncomingSMS is one SMS reported by a probe.
type IncomingSMS struct {
	EventID    string
	Slot       *int
	Sender     string // already normalised
	Body       string
	ReceivedAt time.Time // phone clock
	SMSCAt     *time.Time
	Parts      int
	BodyHash   []byte // keyed hash of the body
}

// IngestResult says what happened to one event.
type IngestResult struct {
	EventID    string
	MessageID  string
	SIMID      *string
	New        bool // false when the event was already stored
	Duplicate  bool // same SMS delivered twice
	Attributed bool // false when the receiving SIM is unknown
}

// duplicateWindow is how close two identical messages must be to count as
// one delivery made twice.
const duplicateWindow = 10 * time.Minute

// IngestSMS stores one SMS event. Re-sending the same event ID is safe: it is
// recognised and not stored twice, so phones can retry freely.
func (s *SystemTx) IngestSMS(ctx context.Context, probeID string, offsetMS int64, m IncomingSMS) (IngestResult, error) {
	res := IngestResult{EventID: m.EventID}

	simID, err := s.resolveSIM(ctx, probeID, m.Slot)
	if err != nil {
		return res, err
	}
	res.SIMID = simID
	res.Attributed = simID != nil

	// An earlier identical message on the same SIM marks this one as a
	// duplicate delivery.
	var dupOf *string
	if simID != nil {
		err = s.q.QueryRowContext(ctx, `
			SELECT id FROM messages
			WHERE sim_id = $1 AND body_hash = $2 AND sender = $3 AND duplicate_of IS NULL
			  AND received_phone_at BETWEEN $4::timestamptz - make_interval(secs => $5) AND $4::timestamptz
			  AND NOT (probe_id = $6 AND event_id = $7)
			ORDER BY received_phone_at LIMIT 1`,
			*simID, m.BodyHash, m.Sender, m.ReceivedAt, duplicateWindow.Seconds(), probeID, m.EventID).Scan(&dupOf)
		if err != nil && !errors.Is(mapErr(err), ErrNotFound) {
			return res, err
		}
	}

	parts := m.Parts
	if parts < 1 {
		parts = 1
	}
	var id string
	err = s.q.QueryRowContext(ctx, `
		INSERT INTO messages (probe_id, event_id, sim_id, slot, sender, received_phone_at, smsc_at,
		                      clock_offset_ms, body, body_hash, parts, duplicate_of)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
		ON CONFLICT (probe_id, event_id) DO NOTHING
		RETURNING id`,
		probeID, m.EventID, simID, m.Slot, m.Sender, m.ReceivedAt, m.SMSCAt,
		offsetMS, m.Body, m.BodyHash, parts, dupOf).Scan(&id)
	if errors.Is(mapErr(err), ErrNotFound) {
		// Already stored by an earlier attempt.
		err = s.q.QueryRowContext(ctx,
			`SELECT id, duplicate_of IS NOT NULL FROM messages WHERE probe_id = $1 AND event_id = $2`,
			probeID, m.EventID).Scan(&res.MessageID, &res.Duplicate)
		return res, mapErr(err)
	}
	if err != nil {
		return res, err
	}
	res.MessageID = id
	res.New = true
	res.Duplicate = dupOf != nil
	return res, nil
}

// CountMessages returns how many messages are stored and how many of them
// are duplicate deliveries. Used by tests and the admin status command.
func (s *SystemTx) CountMessages(ctx context.Context) (total, duplicates int, err error) {
	err = s.q.QueryRowContext(ctx,
		`SELECT count(*), count(*) FILTER (WHERE duplicate_of IS NOT NULL) FROM messages`).Scan(&total, &duplicates)
	return total, duplicates, err
}
