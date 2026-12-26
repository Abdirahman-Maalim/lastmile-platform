-- 0007: check that a client's message arrives with the sender ID and wording
-- it was sent with. A plan may give the text it expects, with {code} where
-- the one-time code goes. Each delivered run records the sender ID shown on
-- the phone and whether the sender or the text differed from what the plan
-- expects (NULL: that check is off for the plan). The text itself is never
-- kept: message bodies are still deleted once matched.
ALTER TABLE test_plans
  ADD COLUMN expected_text text CHECK (expected_text IS NULL OR length(expected_text) <= 500);

ALTER TABLE test_runs
  ADD COLUMN received_sender text CHECK (received_sender IS NULL OR length(received_sender) <= 64),
  ADD COLUMN sender_changed  boolean,
  ADD COLUMN text_changed    boolean;

ALTER TABLE run_stats_daily
  ADD COLUMN sender_changed integer NOT NULL DEFAULT 0,
  ADD COLUMN text_changed   integer NOT NULL DEFAULT 0;
