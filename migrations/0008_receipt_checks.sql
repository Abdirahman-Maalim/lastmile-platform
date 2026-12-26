-- 0008: compare a client's delivery receipts with what our phones saw.
-- A client forwards the final receipt its SMS provider gave for a test
-- message (by our run ID or by its own message ID). Comparing it with the
-- run's own result shows receipts that claim a delivery that never reached
-- the phone, report it well before the phone got it, or report a failure
-- for a message that arrived.
--
-- Receipts live in their own table: a client may write receipts for its
-- own runs, but never change a run itself (clients only read test_runs).
-- The composite foreign key ties each receipt to a run of the same client;
-- foreign-key checks ignore row-level security, so this is what stops a
-- client from attaching a receipt to another client's run.
ALTER TABLE test_runs ADD CONSTRAINT test_runs_id_client UNIQUE (id, client_id);

CREATE INDEX test_runs_client_gateway ON test_runs (client_id, gateway_message_id, created_at DESC)
  WHERE gateway_message_id IS NOT NULL;

CREATE TABLE run_receipts (
  run_id       uuid PRIMARY KEY,
  client_id    uuid NOT NULL,
  status       text NOT NULL CHECK (status IN ('delivered', 'failed')),
  reported_at  timestamptz NOT NULL, -- when the provider says it happened
  received_at  timestamptz NOT NULL DEFAULT now(),
  FOREIGN KEY (run_id, client_id) REFERENCES test_runs (id, client_id) ON DELETE CASCADE
);
CREATE INDEX run_receipts_client ON run_receipts (client_id);

ALTER TABLE run_receipts ENABLE ROW LEVEL SECURITY;
ALTER TABLE run_receipts FORCE ROW LEVEL SECURITY;
CREATE POLICY run_receipts_system ON run_receipts
  USING (lastmile_is_system()) WITH CHECK (lastmile_is_system());
CREATE POLICY run_receipts_client_read ON run_receipts FOR SELECT
  USING (client_id = lastmile_client_id());
CREATE POLICY run_receipts_client_insert ON run_receipts FOR INSERT
  WITH CHECK (client_id = lastmile_client_id());
CREATE POLICY run_receipts_client_update ON run_receipts FOR UPDATE
  USING (client_id = lastmile_client_id()) WITH CHECK (client_id = lastmile_client_id());

ALTER TABLE run_stats_daily
  ADD COLUMN receipts       integer NOT NULL DEFAULT 0,
  ADD COLUMN false_delivery integer NOT NULL DEFAULT 0,
  ADD COLUMN early_receipt  integer NOT NULL DEFAULT 0,
  ADD COLUMN false_failure  integer NOT NULL DEFAULT 0;
