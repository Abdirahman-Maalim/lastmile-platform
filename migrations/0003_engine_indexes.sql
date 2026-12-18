-- 0003: what kind of trigger failure a run had, and indexes for the
-- engine's hot paths.

-- 'http': the client's endpoint answered with an error status.
-- 'config': the endpoint's address or settings are not allowed or invalid.
-- 'transport': no answer at all, which could be our own network; such runs
-- are never blamed on the client.
ALTER TABLE test_runs ADD COLUMN trigger_error_kind text
  CHECK (trigger_error_kind IS NULL OR trigger_error_kind IN ('http', 'config', 'transport'));

CREATE INDEX test_runs_unclassified ON test_runs (created_at) WHERE classification IS NULL;
CREATE INDEX test_runs_sending ON test_runs (claimed_until) WHERE status = 'sending';
CREATE INDEX test_runs_active_sim ON test_runs (sim_id) WHERE status IN ('queued', 'sending', 'sent');
CREATE INDEX test_runs_network_sent ON test_runs (network, sent_at);
CREATE INDEX test_runs_plan_scheduled ON test_runs (plan_id, network, scheduled_at DESC);
