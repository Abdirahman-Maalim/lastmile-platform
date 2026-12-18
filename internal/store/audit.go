package store

import (
	"context"
	"encoding/json"
)

// Audit records an action in the audit log. clientID may be empty for
// actions that are not about one client.
func (s *SystemTx) Audit(ctx context.Context, actor, clientID, action string, detail map[string]any) error {
	return audit(ctx, s.q, actor, clientID, action, detail)
}

// Audit records an action taken through a client's API key.
func (c *ClientTx) Audit(ctx context.Context, actor, action string, detail map[string]any) error {
	return audit(ctx, c.q, actor, c.clientID, action, detail)
}

func audit(ctx context.Context, q querier, actor, clientID, action string, detail map[string]any) error {
	if detail == nil {
		detail = map[string]any{}
	}
	b, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	var cid any
	if clientID != "" {
		cid = clientID
	}
	// Row-level security lets a client transaction append entries for its
	// own client only, and never read or change the log.
	_, err = q.ExecContext(ctx,
		`INSERT INTO audit_log (actor, client_id, action, detail) VALUES ($1, $2, $3, $4)`,
		actor, cid, action, b)
	return err
}
