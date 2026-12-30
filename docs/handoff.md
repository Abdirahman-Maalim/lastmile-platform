# Deployment handoff

Everything the application needs from its environment. Containers, Compose, hosting, Cloudflare Tunnel, Grafana, Prometheus and backups are built separately; this page is the contract between the two.

## The binary

One static Go binary, `lastmile`, built from `./cmd/lastmile`:

```sh
CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X github.com/Abdirahman-Maalim/lastmile-platform/internal/app.Version=$(git rev-parse --short HEAD)" -o lastmile ./cmd/lastmile
```

Build with the newest supported Go release so standard-library security fixes are included. The binary needs no shell, no C library and no files at runtime (migrations are embedded), so a distroless or `scratch` image with CA certificates works. Run it as a non-root user.

| Command | Purpose |
|---|---|
| `lastmile migrate` | Apply pending migrations as the owner role and grant the runtime role its privileges, then exit. Run before each new version starts. Safe to run twice and safe if two run at once (advisory lock, gives up after 60 s). Apply migrations only this way, never with `psql -f`: each file must run inside one transaction with the system scope set, which this command does. |
| `lastmile serve` | Run the API and background workers as the runtime role. Refuses to start if a migration is pending. Stops gracefully on SIGTERM (up to 15 s). |
| `lastmile admin ...` | Operator commands (clients, API keys, probes, SIMs). Run inside the container, for example `docker exec -it lastmile lastmile admin probe list`. Set `LASTMILE_ADMIN_ACTOR` to your name so the audit log shows who acted. |
| `lastmile report --client ID [--month 2026-12] [--format text\|html]` | A client's monthly delivery report, from the daily summaries. HTML is self-contained, for email or print to PDF. |
| `lastmile version` | Print the build version. |

## Ports

| Variable | Default | Expose to | Serves |
|---|---|---|---|
| `LASTMILE_LISTEN_ADDR` | `:8080` | The internet, through Cloudflare Tunnel only | Probe, client and platform API; `GET /healthz` |
| `LASTMILE_INTERNAL_ADDR` | `127.0.0.1:9090` | Prometheus and health checks only, never the internet | `GET /metrics`, `GET /readyz` (checks the database), `GET /healthz`. Must differ from the public address. |

In a container, set `LASTMILE_INTERNAL_ADDR=0.0.0.0:9090` and keep that port on an internal network.

## Settings

All settings are environment variables. Any secret can instead be read from a file by adding `_FILE` to its name (for example `LASTMILE_DATA_KEY_FILE=/run/secrets/data_key`).

| Variable | Required | Default | Notes |
|---|---|---|---|
| `LASTMILE_DATABASE_URL` | for `serve` and admin | | Secret. Postgres URL for the **runtime** role. It must not be a superuser, have BYPASSRLS or own any table; the server refuses to start otherwise. |
| `LASTMILE_MIGRATION_DATABASE_URL` | for `migrate` | | Secret. Postgres URL for the **owner** role. Give it only to the migrate step, never to the running server. |
| `LASTMILE_APP_ROLE` | no | `lastmile_app` | Name of the runtime role that `migrate` grants privileges to. |
| `LASTMILE_DATA_KEY` | yes | | Secret. 32 random bytes, base64: `openssl rand -base64 32`. Encrypts phone numbers and client secrets. **Back it up separately from the database: without it, encrypted fields cannot be read.** |
| `LASTMILE_ENV` | no | `production` | `development` allows outbound calls to private addresses and plain http. Never use it on the server. |
| `LASTMILE_TRUSTED_PROXIES` | no | none | Comma-separated CIDRs of your own proxies (for example the cloudflared container's network). Only requests from these may set `CF-Connecting-IP`; without it, rate limits see the proxy's address. |
| `LASTMILE_LOG_LEVEL` | no | `info` | `debug`, `info`, `warn`, `error`. Logs are JSON on stdout. |
| `LASTMILE_SMTP_HOST` | no | | Email alerts are off when empty. |
| `LASTMILE_SMTP_PORT` | no | `587` | STARTTLS is required; direct-TLS port 465 is not supported. |
| `LASTMILE_SMTP_USERNAME` | no | | |
| `LASTMILE_SMTP_PASSWORD` | no | | Secret. |
| `LASTMILE_SMTP_FROM` | with SMTP | | Sender address. |
| `LASTMILE_OWNER_EMAIL` | no | | Receives network and probe incident emails (needs SMTP). |
| `LASTMILE_API_RATE_PER_MINUTE` | no | `120` | Per client API key. |
| `LASTMILE_PROBE_RATE_PER_MINUTE` | no | `240` | Requests per probe. |
| `LASTMILE_PROBE_EVENTS_PER_MINUTE` | no | `600` | SMS events per probe, so a stolen token cannot flood storage. Over-budget batches get HTTP 429 and the phone keeps them. |
| `LASTMILE_RAW_RETENTION_DAYS` | no | `90` | Raw runs and messages older than this are deleted after daily aggregates are saved. |
| `LASTMILE_SCHEDULER_EVERY`, `LASTMILE_MATCHER_EVERY`, `LASTMILE_NOTIFY_EVERY` | no | `5s` | Worker intervals. |
| `LASTMILE_RETENTION_EVERY` | no | `1h` | Retention job interval. |

## Database

Postgres 14 or newer (16 recommended). Two roles, created once as the Postgres superuser:

```sql
-- Owns the schema; used only by `lastmile migrate`.
CREATE ROLE lastmile_owner LOGIN PASSWORD '<strong password 1>' NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE;
-- Used by `lastmile serve` and admin commands; owns nothing.
CREATE ROLE lastmile_app LOGIN PASSWORD '<strong password 2>' NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE;
CREATE DATABASE lastmile OWNER lastmile_owner;
```

The runtime role gets only row access (select, insert, update, delete) to the tables, read-only access to the migration history and append-only access to the audit log. It cannot change the schema or switch row-level security off, and row-level security is forced on every table.

For point-in-time recovery, archive WAL continuously (for example WAL-G or pgBackRest to Cloudflare R2) and take a nightly base backup. Probes buffer events and resend them with the same IDs, so data between the last archived WAL segment and an outage is recovered from the phones without duplicates.

## Health and alerts to wire up

- Liveness: `GET /healthz` on either port.
- Readiness: `GET /readyz` on the internal port (fails when the database is unreachable). `lastmile healthcheck` calls it and exits 0 or 1, so the distroless image needs no curl: `deploy/compose.yaml` uses it as the container's health check, and `deploy/deploy.sh` waits for it after every update (see [runbooks](runbooks.md#deploying-an-update)).
- Metrics: `GET /metrics` on the internal port. `lastmile_worker_runs_total{result="error"}` rising means a background job is failing.
- Dead-man alerts, from outside the server, because a dead server sends no alerts of its own:
    - In Grafana Cloud, alert when metrics from the server stop arriving (`absent(lastmile_probe_heartbeats_total)` for 5 minutes), and per worker when `lastmile_worker_runs_total{result="ok"}` has not increased for 10 minutes.
    - A cron job on the server that pings a Healthchecks.io check only when `GET /readyz` on the internal port succeeds. If the server, its network or the database stops, the pings stop and Healthchecks alerts.

More metrics and suggested alert rules are added as features land; see the end of this file.

## Public endpoints (so far)

| Route | Caller | Auth |
|---|---|---|
| `GET /healthz` | Anyone (tunnel health checks) | none |
| `POST /v1/probe/heartbeat` | Probe phones | probe token |
| `POST /v1/probe/events` | Probe phones | probe token |
| `GET /v1/probe/tasks` | Probe phones (self-tests to send) | probe token |
| `/v1/me`, `/v1/terms/accept`, `/v1/settings/*`, `/v1/plans*`, `/v1/runs`, `/v1/incidents`, `/v1/usage`, `/v1/webhook-deliveries`, `/v1/hosting/numbers` | Clients and testing platforms | API key. See [api.md](api.md) |

Phones reach the server from mobile networks, so the probe routes must be reachable from the internet. Cloudflare in front can add WAF rules, but must not cache `/v1/*`.

## Metrics (so far)

| Metric | Meaning | Suggested alert |
|---|---|---|
| `lastmile_worker_runs_total{worker,result}` | Background job runs | `result="error"` increasing for 10 minutes |
| `lastmile_probe_heartbeats_total` | Heartbeats received | No increase for 5 minutes: no phone is reporting |
| `lastmile_probe_events_total{result}` | SMS events: `stored`, `duplicate`, `unattributed`, `repeat`, `rejected`, `error`, `over_budget` | `rejected` or `unattributed` increasing: a phone is misconfigured. `over_budget` above zero: a probe is sending far more than normal (stolen token?) |

| `lastmile_test_runs_total{status,network,kind}` | Finished test runs | `kind="self"` with `status="missing"` rising: a network or our phones have a problem |
| `lastmile_classifications_total{class,kind}` | Fault decisions: `ok`, `client`, `network`, `probe`, `unknown` | `probe` rising: check the phones. `unknown` high: too few self-tests for evidence |
| `lastmile_delivery_delay_seconds{network,kind}` | Delivery delay histogram | p95 above 30 s for 15 minutes |
| `lastmile_schedule_no_sim_total{network}` | Tests skipped: no healthy SIM on that network | Any increase |
| `lastmile_incidents_total{scope,event}` | Incidents opened and closed | Any `event="opened"`: someone should look |
| `lastmile_probes_healthy` | Phones with a heartbeat in the last 2 minutes | Below the number of phones you run |
| `lastmile_probe_last_heartbeat_seconds{probe}` | Seconds since each phone's last heartbeat | Above 300 |
| `lastmile_probe_battery_percent{probe}`, `lastmile_probe_signal_dbm{probe}` | Latest battery and signal per phone | Battery below 30 (charger unplugged?) |
| `lastmile_webhook_deliveries_total{event,result}` | Webhook attempts: `delivered`, `retry`, `failed`, `no_target` | `failed` increasing: a client's webhook is down |
| `lastmile_emails_total{result}` | Email attempts | `failed` above zero: check SMTP |
| `lastmile_hosted_sms_total` | SMS forwarded to testing platforms | |
| `lastmile_api_requests_total{route,status}` | Client API requests | `5xx` above zero |
| `lastmile_retention_removed_total{kind}` | Records removed or cleared by retention | `lastmile_worker_runs_total{worker="retention",result="error"}` above zero |

## Background workers

All run inside `lastmile serve`. Each step uses short transactions with `SKIP LOCKED`, so a second server would share the work instead of repeating it.

| Worker | Every | Does |
|---|---|---|
| `schedule` | `LASTMILE_SCHEDULER_EVERY` | Turns due plans into queued runs on healthy SIMs. If no healthy SIM is available, that slot is skipped (counted in `lastmile_schedule_no_sim_total`). |
| `trigger` | `LASTMILE_SCHEDULER_EVERY` | Calls client endpoints (through the SSRF guard), retries runs left by a crash, fails self-tests no phone picked up within 2 minutes. |
| `match` | `LASTMILE_MATCHER_EVERY` | Pairs runs with received SMS, deletes matched bodies, marks runs missing 2 minutes after their window closes (time for a phone that was briefly offline to upload). |
| `classify` | `LASTMILE_MATCHER_EVERY` | Decides client, network, probe or unknown; opens incidents after 3 client failures in a row and closes them after 2 successes. |
| `probe_health` | 30 s | Opens a probe incident when a phone has been quiet for 2 minutes, closes it when it returns, updates phone metrics. |
| `announce` | `LASTMILE_NOTIFY_EVERY` | Queues a webhook and an email for each incident that opened or closed. Client incidents go to the client; network and probe incidents to `LASTMILE_OWNER_EMAIL`. |
| `webhooks` | `LASTMILE_NOTIFY_EVERY` | Sends signed webhooks (alerts and hosted SMS), retrying for about 3 hours; payloads are deleted once delivered or given up. |
| `emails` | `LASTMILE_NOTIFY_EVERY` | Sends queued email through SMTP with STARTTLS (required), with the same retries. |
| `retention` | `LASTMILE_RETENTION_EVERY` | Re-summarises the last 6 days per plan and network (plus any days missed while it was not running), clears the text of messages that never matched a test once it is 2 hours old, deletes raw runs and messages after `LASTMILE_RAW_RETENTION_DAYS` (whole days, in batches of 5,000), and finished outbox rows after 30 days. Summaries, usage, incidents and the audit log are kept. Reports read the summaries, so they are at most one interval behind. |

## Self-tests cost airtime

Turn self-tests on with `lastmile admin selftest enable --networks safaricom,airtel,telkom --interval 7200`. Each network then gets one regular SMS every 2 hours, which shows that the phones and networks work. Put the sending SIMs on a daily or monthly SMS bundle. Without self-tests, failures are classified `unknown` and no client is ever alerted.

The proof for blaming anyone comes from fresh self-tests. When a client's message is 30 seconds past its late limit and still not here, 2 self-tests go to that network at once, and the run is judged only when their results are in (at most 12 minutes after it would otherwise be). A self-test counts for a run if it is no more than 5 minutes older. While an incident is open the network is tested again only every 20 minutes, so a long outage does not make the phones send without end.

## Other documents

- [api.md](api.md): the client API, for clients.
- [terms-of-use.md](terms-of-use.md): the terms clients accept (draft for legal review).
- [runbooks.md](runbooks.md): what to do when things go wrong, and the restore drill.
- [dpia.md](dpia.md): data protection impact assessment template for the ODPC.

## Known limits

- Self-tests are SMS between our own SIMs, so they show whether a network delivers SMS to its subscribers. They do not use the bulk (A2P) routes that client OTPs travel, and no SIM abroad sends international test traffic yet. A `network` verdict means the network itself was failing, not a particular sender route.
- A network is blamed only when at least 2 self-tests in the window failed and they are at least half of all self-tests there. One failed self-test on its own makes the run `unknown`, so a single flaky self-test neither excuses nor blames a client.
- Oracle can reclaim Always Free compute it considers idle. This server is never idle, but keep backups restorable on another host (see the restore drill in [runbooks.md](runbooks.md)).
- Admin commands run inside the container, so the operator needs a shell on the server: SSH through Cloudflare Access/Tunnel or the Oracle Cloud console. There is no admin web API by design.
- Usage counts, reports and retention all use Nairobi days (UTC+3).
- Phones report receive times to the second, so delays are measured to about one second.
- Each client test has its SIM to itself while it waits, so one client's SMS can never be counted for another's test. With few SIMs per network, tests that find every SIM busy are skipped (`lastmile_schedule_no_sim_total`); add SIMs as clients grow.
- When a client endpoint gives no answer at all, the run is classified `unknown`, because the cause could be our own network. Watch `lastmile_classifications_total{class="unknown"}`.
- Identical text from the same sender on the same SIM within 10 minutes counts as one delivery made twice. Client test messages must differ each time (a fresh OTP, or the `{{run_id}}` placeholder in the text).

- Clock correction uses the phone's clock offset at upload time. A message buffered while offline across a change of the phone's clock gets the new offset. Phones use network time, so this is rare.
