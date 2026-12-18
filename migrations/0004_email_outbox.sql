-- 0004: outgoing email, sent by the notify worker with retries. System
-- scope only: clients never read it.
CREATE TABLE email_outbox (
  id               uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  client_id        uuid REFERENCES clients (id) ON DELETE CASCADE,
  idempotency_key  text NOT NULL UNIQUE CHECK (length(idempotency_key) <= 200),
  to_addr          text NOT NULL CHECK (length(to_addr) <= 320),
  subject          text NOT NULL CHECK (length(subject) <= 200),
  body             text NOT NULL CHECK (length(body) <= 20000),
  status           text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'sent', 'failed')),
  attempts         smallint NOT NULL DEFAULT 0,
  next_attempt_at  timestamptz NOT NULL DEFAULT now(),
  claimed_until    timestamptz,
  last_error       text CHECK (last_error IS NULL OR length(last_error) <= 500),
  created_at       timestamptz NOT NULL DEFAULT now(),
  sent_at          timestamptz
);
CREATE INDEX email_outbox_due ON email_outbox (next_attempt_at) WHERE status = 'pending';

ALTER TABLE email_outbox ENABLE ROW LEVEL SECURITY;
ALTER TABLE email_outbox FORCE ROW LEVEL SECURITY;
CREATE POLICY email_outbox_system ON email_outbox
  USING (lastmile_is_system()) WITH CHECK (lastmile_is_system());

-- Incidents waiting to be announced.
CREATE INDEX incidents_to_notify ON incidents (started_at)
  WHERE notified_open_at IS NULL OR (ended_at IS NOT NULL AND notified_close_at IS NULL);
