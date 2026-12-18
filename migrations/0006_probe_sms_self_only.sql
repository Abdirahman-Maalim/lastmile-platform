-- 0006: only our own self-test plans may make our phones send an SMS.
-- The client API already refuses trigger_kind 'probe_sms', but a client
-- plan with it would make our phones text a client's number (an abuse and
-- cost risk), and its runs could never match (client runs refuse
-- self-test messages), so they would expire and be misclassified. A table
-- constraint holds for every scope, including the system scope.
ALTER TABLE test_plans ADD CONSTRAINT test_plans_probe_sms_self_only
  CHECK (trigger_kind <> 'probe_sms' OR kind = 'self');
