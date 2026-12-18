-- 0001_init: core schema for lastmile-platform.
--
-- Client isolation is enforced twice:
--   1. In Go: client-facing code can only reach the database through
--      store.ForClient(id), which scopes every transaction to one client.
--   2. In Postgres: row-level security (RLS) on every table that holds a
--      client_id. A transaction sees a client's rows only when
--      lastmile.client_id is set to that client, or when lastmile.scope is
--      'system' (background workers and admin commands).
-- Client scopes get only the commands they need (mostly read-only), and
-- triggers stop them changing control fields such as status or plan.
--
-- The app connects as a separate runtime role that does not own these
-- tables, so it cannot switch row-level security off or change the schema.
-- Migrations run as the owner role and grant the runtime role only the
-- table privileges it needs. The server refuses to start as a superuser,
-- a BYPASSRLS role or a role that owns tables.
--
-- Row-level security protects against a query that forgets its client
-- filter. It is not a defence against SQL injection (an injected query
-- could set lastmile.scope itself); that is prevented by using only
-- parameterised queries, everywhere.

CREATE FUNCTION lastmile_is_system() RETURNS boolean
LANGUAGE sql STABLE SET search_path = pg_catalog, pg_temp AS $$
  SELECT coalesce(current_setting('lastmile.scope', true), '') = 'system'
$$;

CREATE FUNCTION lastmile_client_id() RETURNS uuid
LANGUAGE sql STABLE SET search_path = pg_catalog, pg_temp AS $$
  SELECT nullif(current_setting('lastmile.client_id', true), '')::uuid
$$;

-- Clients ---------------------------------------------------------------

CREATE TABLE clients (
  id                  uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  name                text NOT NULL CHECK (length(name) BETWEEN 1 AND 200),
  plan                text NOT NULL DEFAULT 'pilot' CHECK (length(plan) BETWEEN 1 AND 50),
  status              text NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'suspended')),
  internal            boolean NOT NULL DEFAULT false,
  alert_email         text CHECK (alert_email IS NULL OR length(alert_email) <= 320),
  webhook_url         text CHECK (webhook_url IS NULL OR length(webhook_url) <= 2048),
  webhook_secret_enc  bytea,
  terms_version       text,
  terms_accepted_at   timestamptz,
  terms_accepted_by   text CHECK (terms_accepted_by IS NULL OR length(terms_accepted_by) <= 200),
  created_at          timestamptz NOT NULL DEFAULT now()
);

-- Only one internal client: it owns the self-test plans.
CREATE UNIQUE INDEX clients_one_internal ON clients (internal) WHERE internal;

CREATE TABLE api_keys (
  id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  client_id     uuid NOT NULL REFERENCES clients (id) ON DELETE CASCADE,
  prefix        text NOT NULL UNIQUE,
  secret_hash   bytea NOT NULL,
  name          text NOT NULL CHECK (length(name) BETWEEN 1 AND 100),
  created_at    timestamptz NOT NULL DEFAULT now(),
  last_used_at  timestamptz,
  revoked_at    timestamptz
);
CREATE INDEX api_keys_client ON api_keys (client_id);

-- Probes and SIMs (internal fleet, not client data) ---------------------

CREATE TABLE probes (
  id                 uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  name               text NOT NULL UNIQUE CHECK (length(name) BETWEEN 1 AND 100),
  town               text NOT NULL CHECK (length(town) BETWEEN 1 AND 100),
  token_prefix       text NOT NULL UNIQUE,
  token_hash         bytea NOT NULL,
  status             text NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'revoked')),
  last_heartbeat_at  timestamptz,
  app_version        text,
  clock_offset_ms    bigint,
  battery_pct        smallint CHECK (battery_pct IS NULL OR battery_pct BETWEEN 0 AND 100),
  charging           boolean,
  signal_dbm         smallint,
  created_at         timestamptz NOT NULL DEFAULT now(),
  revoked_at         timestamptz
);

CREATE TABLE sims (
  id                uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  probe_id          uuid NOT NULL REFERENCES probes (id),
  slot              smallint NOT NULL CHECK (slot BETWEEN 0 AND 3),
  network           text NOT NULL CHECK (network IN ('safaricom', 'airtel', 'telkom')),
  msisdn_enc        bytea NOT NULL,
  msisdn_hash       bytea NOT NULL UNIQUE,
  role              text NOT NULL DEFAULT 'shared' CHECK (role IN ('shared', 'dedicated', 'hosting', 'rotation')),
  owner             text NOT NULL DEFAULT 'personal' CHECK (owner IN ('personal', 'company')),
  registration_ref  text CHECK (registration_ref IS NULL OR length(registration_ref) <= 200),
  airtime_kes       numeric(10, 2),
  active            boolean NOT NULL DEFAULT true,
  created_at        timestamptz NOT NULL DEFAULT now(),
  retired_at        timestamptz
);
-- One active SIM per slot per phone.
CREATE UNIQUE INDEX sims_active_slot ON sims (probe_id, slot) WHERE active;

-- Test plans and runs ---------------------------------------------------

CREATE TABLE test_plans (
  id                  uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  client_id           uuid NOT NULL REFERENCES clients (id) ON DELETE CASCADE,
  name                text NOT NULL CHECK (length(name) BETWEEN 1 AND 200),
  kind                text NOT NULL DEFAULT 'client' CHECK (kind IN ('client', 'self')),
  -- How a run is started: 'http' calls the client's endpoint, 'manual' waits
  -- for an SMS sent by someone else, 'probe_sms' has one of our phones send it.
  trigger_kind        text NOT NULL CHECK (trigger_kind IN ('http', 'manual', 'probe_sms')),
  trigger_config      jsonb NOT NULL DEFAULT '{}'::jsonb,
  trigger_secret_enc  bytea,
  sender_pattern      text CHECK (sender_pattern IS NULL OR length(sender_pattern) <= 200),
  code_pattern        text CHECK (code_pattern IS NULL OR length(code_pattern) <= 200),
  networks            text[] NOT NULL CHECK (
                        cardinality(networks) BETWEEN 1 AND 3
                        AND networks <@ ARRAY['safaricom', 'airtel', 'telkom']),
  interval_seconds    integer NOT NULL CHECK (interval_seconds BETWEEN 60 AND 86400),
  late_after_seconds  integer NOT NULL DEFAULT 30 CHECK (late_after_seconds BETWEEN 1 AND 3600),
  timeout_seconds     integer NOT NULL DEFAULT 300 CHECK (timeout_seconds BETWEEN 30 AND 3600),
  enabled             boolean NOT NULL DEFAULT true,
  next_run_at         timestamptz NOT NULL DEFAULT now(),
  created_at          timestamptz NOT NULL DEFAULT now(),
  CHECK (late_after_seconds < timeout_seconds),
  -- Lets child tables reference (plan, client) together, so a row can never
  -- point at another client's plan. (Foreign-key checks ignore row-level
  -- security, so this has to be a constraint.)
  UNIQUE (id, client_id)
);
CREATE INDEX test_plans_client ON test_plans (client_id);
CREATE INDEX test_plans_due ON test_plans (next_run_at) WHERE enabled;

-- test_runs is also the scheduler's work queue.
CREATE TABLE test_runs (
  id                     uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  plan_id                uuid NOT NULL,
  client_id              uuid NOT NULL REFERENCES clients (id) ON DELETE CASCADE,
  network                text NOT NULL CHECK (network IN ('safaricom', 'airtel', 'telkom')),
  sim_id                 uuid NOT NULL REFERENCES sims (id),
  from_sim_id            uuid REFERENCES sims (id),
  status                 text NOT NULL DEFAULT 'queued' CHECK (
                           status IN ('queued', 'sending', 'sent', 'delivered', 'late', 'missing', 'failed')),
  scheduled_at           timestamptz NOT NULL DEFAULT now(),
  claimed_until          timestamptz,
  attempts               smallint NOT NULL DEFAULT 0,
  sent_at                timestamptz,
  gateway_message_id     text CHECK (gateway_message_id IS NULL OR length(gateway_message_id) <= 200),
  trigger_status         integer,
  delivered_at           timestamptz,
  delay_ms               bigint,
  message_id             uuid,
  classification         text CHECK (classification IS NULL OR classification IN (
                           'ok', 'client', 'network', 'probe', 'unknown')),
  classification_inputs  jsonb,
  error                  text CHECK (error IS NULL OR length(error) <= 500),
  created_at             timestamptz NOT NULL DEFAULT now(),
  FOREIGN KEY (plan_id, client_id) REFERENCES test_plans (id, client_id) ON DELETE CASCADE
);
CREATE INDEX test_runs_queue ON test_runs (scheduled_at) WHERE status = 'queued';
CREATE INDEX test_runs_waiting ON test_runs (sim_id, sent_at) WHERE status = 'sent';
CREATE INDEX test_runs_client_time ON test_runs (client_id, created_at DESC);
CREATE INDEX test_runs_plan_time ON test_runs (plan_id, created_at DESC);
CREATE INDEX test_runs_network_time ON test_runs (network, created_at DESC);

-- Messages received by probes (internal). Bodies are kept only until they
-- are matched or forwarded; afterwards only hashes remain.
CREATE TABLE messages (
  id                  uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  probe_id            uuid NOT NULL REFERENCES probes (id),
  event_id            text NOT NULL CHECK (length(event_id) BETWEEN 8 AND 128),
  sim_id              uuid REFERENCES sims (id),
  slot                smallint,
  sender              text NOT NULL CHECK (length(sender) <= 64),
  received_phone_at   timestamptz NOT NULL,
  received_server_at  timestamptz NOT NULL DEFAULT now(),
  smsc_at             timestamptz,
  clock_offset_ms     bigint NOT NULL DEFAULT 0,
  body                text CHECK (body IS NULL OR length(body) <= 2000),
  body_hash           bytea NOT NULL,
  parts               smallint NOT NULL DEFAULT 1 CHECK (parts BETWEEN 1 AND 20),
  duplicate_of        uuid REFERENCES messages (id),
  matched_run_id      uuid,
  forwarded           boolean NOT NULL DEFAULT false,
  created_at          timestamptz NOT NULL DEFAULT now(),
  UNIQUE (probe_id, event_id)
);
CREATE INDEX messages_unmatched ON messages (sim_id, received_phone_at)
  WHERE matched_run_id IS NULL AND duplicate_of IS NULL;
CREATE INDEX messages_created ON messages (created_at);

ALTER TABLE test_runs ADD CONSTRAINT test_runs_message_fk
  FOREIGN KEY (message_id) REFERENCES messages (id) ON DELETE SET NULL;
ALTER TABLE messages ADD CONSTRAINT messages_run_fk
  FOREIGN KEY (matched_run_id) REFERENCES test_runs (id) ON DELETE SET NULL;

-- Number hosting --------------------------------------------------------

CREATE TABLE hosting_allocations (
  id                  uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  client_id           uuid NOT NULL REFERENCES clients (id) ON DELETE CASCADE,
  sim_id              uuid NOT NULL REFERENCES sims (id),
  -- Copy of sims.msisdn_enc, so a platform can list its numbers from its
  -- own client scope without reading the system-only sims table.
  msisdn_enc          bytea NOT NULL,
  webhook_url         text NOT NULL CHECK (length(webhook_url) <= 2048),
  webhook_secret_enc  bytea NOT NULL,
  starts_at           timestamptz NOT NULL DEFAULT now(),
  ends_at             timestamptz,
  created_at          timestamptz NOT NULL DEFAULT now(),
  CHECK (ends_at IS NULL OR ends_at > starts_at),
  UNIQUE (id, client_id)
);
-- A SIM is lent to at most one platform at a time.
CREATE UNIQUE INDEX hosting_one_open ON hosting_allocations (sim_id) WHERE ends_at IS NULL;
CREATE INDEX hosting_client ON hosting_allocations (client_id);

-- Outgoing webhooks, shared by client alerts and number hosting.
CREATE TABLE webhook_deliveries (
  id               uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  client_id        uuid NOT NULL REFERENCES clients (id) ON DELETE CASCADE,
  allocation_id    uuid,
  event_type       text NOT NULL CHECK (event_type IN ('incident.opened', 'incident.closed', 'sms.received')),
  idempotency_key  text NOT NULL UNIQUE CHECK (length(idempotency_key) <= 200),
  payload          jsonb,
  status           text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'delivered', 'failed')),
  attempts         smallint NOT NULL DEFAULT 0,
  next_attempt_at  timestamptz NOT NULL DEFAULT now(),
  claimed_until    timestamptz,
  last_error       text CHECK (last_error IS NULL OR length(last_error) <= 500),
  created_at       timestamptz NOT NULL DEFAULT now(),
  delivered_at     timestamptz,
  FOREIGN KEY (allocation_id, client_id) REFERENCES hosting_allocations (id, client_id) ON DELETE CASCADE
);
CREATE INDEX webhook_deliveries_due ON webhook_deliveries (next_attempt_at) WHERE status = 'pending';
CREATE INDEX webhook_deliveries_client ON webhook_deliveries (client_id, created_at DESC);

-- Incidents -------------------------------------------------------------

CREATE TABLE incidents (
  id                 uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  client_id          uuid REFERENCES clients (id) ON DELETE CASCADE,
  plan_id            uuid,
  scope              text NOT NULL CHECK (scope IN ('client', 'network', 'probe')),
  network            text CHECK (network IS NULL OR network IN ('safaricom', 'airtel', 'telkom')),
  probe_id           uuid REFERENCES probes (id),
  cause              text NOT NULL CHECK (length(cause) <= 500),
  classifier_inputs  jsonb NOT NULL DEFAULT '{}'::jsonb,
  started_at         timestamptz NOT NULL DEFAULT now(),
  ended_at           timestamptz,
  notified_open_at   timestamptz,
  notified_close_at  timestamptz,
  CHECK (scope <> 'client' OR (client_id IS NOT NULL AND plan_id IS NOT NULL)),
  CHECK (scope <> 'probe' OR probe_id IS NOT NULL),
  CHECK (scope <> 'network' OR network IS NOT NULL),
  FOREIGN KEY (plan_id, client_id) REFERENCES test_plans (id, client_id) ON DELETE CASCADE
);
-- At most one open incident per subject.
CREATE UNIQUE INDEX incidents_open_client ON incidents (plan_id, network)
  WHERE ended_at IS NULL AND scope = 'client';
CREATE UNIQUE INDEX incidents_open_network ON incidents (network)
  WHERE ended_at IS NULL AND scope = 'network';
CREATE UNIQUE INDEX incidents_open_probe ON incidents (probe_id)
  WHERE ended_at IS NULL AND scope = 'probe';
CREATE INDEX incidents_client_time ON incidents (client_id, started_at DESC);

-- Usage metering and daily aggregates ------------------------------------

CREATE TABLE usage_daily (
  client_id  uuid NOT NULL REFERENCES clients (id) ON DELETE CASCADE,
  day        date NOT NULL,
  metric     text NOT NULL CHECK (metric IN ('test_runs', 'hosted_sms')),
  count      bigint NOT NULL DEFAULT 0 CHECK (count >= 0),
  PRIMARY KEY (client_id, day, metric)
);

-- Kept after raw rows are deleted by the retention job.
CREATE TABLE run_stats_daily (
  client_id     uuid NOT NULL REFERENCES clients (id) ON DELETE CASCADE,
  plan_id       uuid NOT NULL,
  network       text NOT NULL,
  day           date NOT NULL,
  total         integer NOT NULL,
  delivered     integer NOT NULL,
  late          integer NOT NULL,
  missing       integer NOT NULL,
  failed        integer NOT NULL,
  p50_delay_ms  bigint,
  p95_delay_ms  bigint,
  PRIMARY KEY (plan_id, network, day),
  FOREIGN KEY (plan_id, client_id) REFERENCES test_plans (id, client_id) ON DELETE CASCADE
);
CREATE INDEX run_stats_daily_client ON run_stats_daily (client_id, day);

-- Audit log -------------------------------------------------------------

CREATE TABLE audit_log (
  id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  at         timestamptz NOT NULL DEFAULT now(),
  actor      text NOT NULL CHECK (length(actor) <= 200),
  client_id  uuid,
  action     text NOT NULL CHECK (length(action) <= 100),
  detail     jsonb NOT NULL DEFAULT '{}'::jsonb
);
CREATE INDEX audit_log_client_time ON audit_log (client_id, at DESC);

-- Row-level security ----------------------------------------------------
--
-- Every table: the system scope may do anything.
-- Client scope, per table:
--   clients              read own row; update own row (control fields guarded)
--   test_plans           read, create, change and delete own plans
--   audit_log            append own entries only
--   everything else with a client_id: read own rows only
--   probes, sims, messages: nothing

DO $$
DECLARE t text;
BEGIN
  FOREACH t IN ARRAY ARRAY[
    'clients', 'api_keys', 'test_plans', 'test_runs', 'hosting_allocations',
    'webhook_deliveries', 'incidents', 'usage_daily', 'run_stats_daily',
    'probes', 'sims', 'messages'
  ] LOOP
    EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
    EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', t);
    EXECUTE format('CREATE POLICY %I ON %I USING (lastmile_is_system()) WITH CHECK (lastmile_is_system())',
      t || '_system', t);
  END LOOP;

  FOREACH t IN ARRAY ARRAY[
    'api_keys', 'test_plans', 'test_runs', 'hosting_allocations',
    'webhook_deliveries', 'incidents', 'usage_daily', 'run_stats_daily'
  ] LOOP
    EXECUTE format('CREATE POLICY %I ON %I FOR SELECT USING (client_id = lastmile_client_id())',
      t || '_client_read', t);
  END LOOP;
END $$;

CREATE POLICY clients_client_read ON clients FOR SELECT USING (id = lastmile_client_id());
CREATE POLICY clients_client_update ON clients FOR UPDATE
  USING (id = lastmile_client_id()) WITH CHECK (id = lastmile_client_id());

CREATE POLICY test_plans_client_insert ON test_plans FOR INSERT
  WITH CHECK (client_id = lastmile_client_id());
CREATE POLICY test_plans_client_update ON test_plans FOR UPDATE
  USING (client_id = lastmile_client_id()) WITH CHECK (client_id = lastmile_client_id());
CREATE POLICY test_plans_client_delete ON test_plans FOR DELETE
  USING (client_id = lastmile_client_id());

-- The audit log is append-only: anyone may add their own entries, only the
-- system scope may read them, and nobody may change or delete them. (A
-- client-scope INSERT ... RETURNING would fail, as it needs read access.)
ALTER TABLE audit_log ENABLE ROW LEVEL SECURITY;
ALTER TABLE audit_log FORCE ROW LEVEL SECURITY;
CREATE POLICY audit_log_read ON audit_log FOR SELECT USING (lastmile_is_system());
CREATE POLICY audit_log_append ON audit_log FOR INSERT
  WITH CHECK (lastmile_is_system() OR client_id = lastmile_client_id());

-- Guards on what a client scope may change -------------------------------

CREATE FUNCTION lastmile_guard_client_update() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, pg_temp AS $$
BEGIN
  -- Same test as lastmile_is_system(), inlined because this function's
  -- search_path is locked to pg_catalog.
  IF coalesce(current_setting('lastmile.scope', true), '') = 'system' THEN
    RETURN NEW;
  END IF;
  IF (NEW.id, NEW.name, NEW.plan, NEW.status, NEW.internal, NEW.created_at)
     IS DISTINCT FROM (OLD.id, OLD.name, OLD.plan, OLD.status, OLD.internal, OLD.created_at) THEN
    RAISE EXCEPTION 'clients may not change id, name, plan, status or internal'
      USING ERRCODE = 'insufficient_privilege';
  END IF;
  RETURN NEW;
END $$;

CREATE TRIGGER clients_guard BEFORE UPDATE ON clients
  FOR EACH ROW EXECUTE FUNCTION lastmile_guard_client_update();

CREATE FUNCTION lastmile_guard_plan_write() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, pg_temp AS $$
BEGIN
  -- Same test as lastmile_is_system(), inlined because this function's
  -- search_path is locked to pg_catalog.
  IF coalesce(current_setting('lastmile.scope', true), '') = 'system' THEN
    RETURN NEW;
  END IF;
  IF NEW.kind <> 'client' THEN
    RAISE EXCEPTION 'clients may only create client test plans'
      USING ERRCODE = 'insufficient_privilege';
  END IF;
  IF TG_OP = 'UPDATE' AND (NEW.id, NEW.next_run_at, NEW.created_at)
     IS DISTINCT FROM (OLD.id, OLD.next_run_at, OLD.created_at) THEN
    RAISE EXCEPTION 'clients may not change id, next_run_at or created_at'
      USING ERRCODE = 'insufficient_privilege';
  END IF;
  IF TG_OP = 'INSERT' THEN
    NEW.next_run_at := now();
    NEW.created_at := now();
  END IF;
  RETURN NEW;
END $$;

CREATE TRIGGER test_plans_guard BEFORE INSERT OR UPDATE ON test_plans
  FOR EACH ROW EXECUTE FUNCTION lastmile_guard_plan_write();

-- The internal client that owns self-test plans.
SET LOCAL lastmile.scope = 'system';
INSERT INTO clients (name, plan, internal, terms_version, terms_accepted_at, terms_accepted_by)
VALUES ('lastmile-internal', 'internal', true, 'internal', now(), 'migration');
