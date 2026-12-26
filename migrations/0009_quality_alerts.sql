-- 0009: alert clients about problems that a delivery rate alone does not show.
--   false_delivery  - the client's provider said "delivered" for test
--                     messages that never reached our phone
--   content_changed - messages keep arriving with a changed sender ID or
--                     text on one plan and network (a route was swapped)
-- Each alert covers one plan and network and is announced once, by webhook
-- and email, like an incident.
CREATE TABLE quality_alerts (
  id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  client_id       uuid NOT NULL REFERENCES clients (id) ON DELETE CASCADE,
  plan_id         uuid NOT NULL,
  network         text NOT NULL CHECK (network IN ('safaricom', 'airtel', 'telkom')),
  kind            text NOT NULL CHECK (kind IN ('false_delivery', 'content_changed')),
  runs            integer NOT NULL CHECK (runs > 0),
  sender_changed  integer NOT NULL DEFAULT 0,
  text_changed    integer NOT NULL DEFAULT 0,
  first_at        timestamptz NOT NULL,
  last_at         timestamptz NOT NULL,
  created_at      timestamptz NOT NULL DEFAULT now(),
  notified_at     timestamptz,
  FOREIGN KEY (plan_id, client_id) REFERENCES test_plans (id, client_id) ON DELETE CASCADE
);
CREATE INDEX quality_alerts_pending ON quality_alerts (created_at) WHERE notified_at IS NULL;
CREATE INDEX quality_alerts_client_time ON quality_alerts (client_id, created_at DESC);
CREATE INDEX quality_alerts_recent ON quality_alerts (plan_id, network, kind, created_at DESC);

ALTER TABLE quality_alerts ENABLE ROW LEVEL SECURITY;
ALTER TABLE quality_alerts FORCE ROW LEVEL SECURITY;
CREATE POLICY quality_alerts_system ON quality_alerts
  USING (lastmile_is_system()) WITH CHECK (lastmile_is_system());
CREATE POLICY quality_alerts_client_read ON quality_alerts FOR SELECT
  USING (client_id = lastmile_client_id());

-- A receipt is reported in at most one false-delivery alert.
ALTER TABLE run_receipts ADD COLUMN alerted_at timestamptz;

-- Quality alerts are delivered by webhook too.
ALTER TABLE webhook_deliveries DROP CONSTRAINT webhook_deliveries_event_type_check;
ALTER TABLE webhook_deliveries ADD CONSTRAINT webhook_deliveries_event_type_check
  CHECK (event_type IN ('incident.opened', 'incident.closed', 'sms.received',
                        'alert.false_delivery', 'alert.content_changed'));
