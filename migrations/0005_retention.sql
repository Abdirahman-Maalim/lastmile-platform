-- 0005: let retention delete an original message even if a later duplicate
-- of it is kept a little longer (the pair can straddle the cut-off).
ALTER TABLE messages DROP CONSTRAINT messages_duplicate_of_fkey;
ALTER TABLE messages ADD CONSTRAINT messages_duplicate_of_fkey
  FOREIGN KEY (duplicate_of) REFERENCES messages (id) ON DELETE SET NULL;

-- Retention scans by these times.
CREATE INDEX messages_received_server ON messages (received_server_at);
CREATE INDEX test_runs_scheduled ON test_runs (scheduled_at);
