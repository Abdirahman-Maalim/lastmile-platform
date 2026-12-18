-- 0002: index for the duplicate-delivery check at ingest, which looks for
-- an earlier identical message on the same SIM within a time window.
-- (messages_unmatched cannot serve it: that index also requires
-- matched_run_id IS NULL.)
CREATE INDEX messages_dedupe ON messages (sim_id, received_phone_at)
  WHERE duplicate_of IS NULL;
