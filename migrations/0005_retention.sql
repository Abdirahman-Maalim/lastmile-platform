-- 0005: let retention delete an original message even if a later duplicate
-- of it is kept a little longer (the pair can straddle the cut-off).
ALTER TABLE messages DROP CONSTRAINT messages_duplicate_of_fkey;
ALTER TABLE messages ADD CONSTRAINT messages_duplicate_of_fkey
  FOREIGN KEY (duplicate_of) REFERENCES messages (id) ON DELETE SET NULL;

-- Retention scans by these times.
CREATE INDEX messages_received_server ON messages (received_server_at);
CREATE INDEX test_runs_scheduled ON test_runs (scheduled_at);

-- Foreign-key columns that deletes have to check; without these, each
-- deleted row scans the other table.
CREATE INDEX messages_matched_run ON messages (matched_run_id) WHERE matched_run_id IS NOT NULL;
CREATE INDEX messages_duplicate_of ON messages (duplicate_of) WHERE duplicate_of IS NOT NULL;
CREATE INDEX test_runs_message ON test_runs (message_id) WHERE message_id IS NOT NULL;
-- Messages whose text is still held, for clearing it.
CREATE INDEX messages_with_body ON messages (received_server_at) WHERE body IS NOT NULL;

-- Where the retention job's daily summaries start. Days from here on are
-- re-summarised on the next run, so days missed while the job was down are
-- caught up before their raw rows are deleted.
CREATE TABLE retention_state (
  id               boolean PRIMARY KEY DEFAULT true CHECK (id),
  summarised_from  timestamptz NOT NULL
);
ALTER TABLE retention_state ENABLE ROW LEVEL SECURITY;
ALTER TABLE retention_state FORCE ROW LEVEL SECURITY;
CREATE POLICY retention_state_system ON retention_state
  USING (lastmile_is_system()) WITH CHECK (lastmile_is_system());
