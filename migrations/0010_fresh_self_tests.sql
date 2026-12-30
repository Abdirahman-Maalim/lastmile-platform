-- 0010: fresh self-tests when a client's message is late. A run remembers
-- when we asked for them, and waits for their results before it is judged.
ALTER TABLE test_runs
  ADD COLUMN self_tests_asked_at timestamptz,
  ADD COLUMN classify_after      timestamptz;
