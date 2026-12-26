package store

import (
	"context"
	"errors"
	"time"
)

// Receipt statuses a client can report for a test message.
const (
	ReceiptDelivered = "delivered"
	ReceiptFailed    = "failed"
)

// ReceiptEarlySlack is how much earlier than the phone a "delivered"
// receipt may be before it counts as early. It covers small clock
// differences between the provider and our phones.
const ReceiptEarlySlack = 30 * time.Second

// Receipt checks: how a client's delivery receipt compares with what our
// phone saw.
const (
	ReceiptOK            = "ok"             // the receipt agrees with the phone
	ReceiptFalseDelivery = "false_delivery" // "delivered", but the phone never got it
	ReceiptEarly         = "early_receipt"  // "delivered" well before the phone got it
	ReceiptFalseFailure  = "false_failure"  // "failed", but the phone got it
)

// receiptCheckSQL is ReceiptCheck as SQL, for the daily summaries. Keep the
// two in step.
const receiptCheckSQL = `CASE
	WHEN receipt_status IS NULL THEN NULL
	WHEN status IN ('delivered', 'late') AND receipt_status = 'failed' THEN 'false_failure'
	WHEN status IN ('delivered', 'late') AND receipt_at < delivered_at - interval '30 seconds' THEN 'early_receipt'
	WHEN status IN ('delivered', 'late') THEN 'ok'
	WHEN status = 'missing' AND coalesce(classification, '') <> 'probe' AND receipt_status = 'delivered' THEN 'false_delivery'
	WHEN status = 'missing' AND coalesce(classification, '') <> 'probe' THEN 'ok'
	END`

// receiptCheck compares a run's receipt with its result. It returns "" when
// there is no receipt or the run has no result to compare with yet (or our
// own phone was at fault).
func receiptCheck(r Run) string {
	if r.ReceiptStatus == "" {
		return ""
	}
	switch r.Status {
	case RunDelivered, RunLate:
		switch {
		case r.ReceiptStatus == ReceiptFailed:
			return ReceiptFalseFailure
		case r.ReceiptAt != nil && r.DeliveredAt != nil && r.ReceiptAt.Before(r.DeliveredAt.Add(-ReceiptEarlySlack)):
			return ReceiptEarly
		default:
			return ReceiptOK
		}
	case RunMissing:
		if r.Classification == "probe" {
			return ""
		}
		if r.ReceiptStatus == ReceiptDelivered {
			return ReceiptFalseDelivery
		}
		return ReceiptOK
	}
	return ""
}

// ReceiptInput is one delivery receipt forwarded by a client. It names the
// test either by our run ID or by the client's own message ID (the one
// returned by their endpoint, gateway_message_id).
type ReceiptInput struct {
	RunID     string
	MessageID string
	Status    string    // ReceiptDelivered or ReceiptFailed
	At        time.Time // when the provider says it happened
}

// RecordReceipt stores a receipt for one of the client's runs. A later
// receipt for the same run replaces an earlier one. found is false when the
// client has no run with that ID.
func (c *ClientTx) RecordReceipt(ctx context.Context, in ReceiptInput, now time.Time) (found bool, err error) {
	var runID any
	if in.RunID != "" {
		if !ValidID(in.RunID) {
			return false, nil
		}
		runID = in.RunID
	}
	var id string
	err = c.q.QueryRowContext(ctx, `
		SELECT id FROM test_runs
		WHERE client_id = $1
		  AND (($2::uuid IS NOT NULL AND id = $2::uuid)
		    OR ($2::uuid IS NULL AND gateway_message_id = $3))
		ORDER BY created_at DESC LIMIT 1`, c.clientID, runID, in.MessageID).Scan(&id)
	if err = mapErr(err); errors.Is(err, ErrNotFound) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	_, err = c.q.ExecContext(ctx, `
		INSERT INTO run_receipts (run_id, client_id, status, reported_at, received_at)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (run_id) DO UPDATE
		  SET status = excluded.status, reported_at = excluded.reported_at, received_at = excluded.received_at`,
		id, c.clientID, in.Status, in.At, now)
	return err == nil, err
}
