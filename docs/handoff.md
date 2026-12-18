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
| `lastmile migrate` | Apply pending migrations, then exit. Run before each new version starts. Safe to run twice and safe if two run at once (advisory lock). |
| `lastmile serve` | Run the API and background workers. Stops gracefully on SIGTERM (up to 15 s). |
| `lastmile version` | Print the build version. |

## Ports

| Variable | Default | Expose to | Serves |
|---|---|---|---|
| `LASTMILE_LISTEN_ADDR` | `:8080` | The internet, through Cloudflare Tunnel only | Probe, client and platform API; `GET /healthz` |
| `LASTMILE_INTERNAL_ADDR` | `127.0.0.1:9090` | Prometheus and health checks only, never the internet | `GET /metrics`, `GET /readyz` (checks the database), `GET /healthz` |

In a container, set `LASTMILE_INTERNAL_ADDR=0.0.0.0:9090` and keep that port on an internal network.

## Settings

All settings are environment variables. Any secret can instead be read from a file by adding `_FILE` to its name (for example `LASTMILE_DATA_KEY_FILE=/run/secrets/data_key`).

| Variable | Required | Default | Notes |
|---|---|---|---|
| `LASTMILE_DATABASE_URL` | yes | | Secret. Postgres URL. The role must not be a superuser or have BYPASSRLS; the server refuses to start otherwise. |
| `LASTMILE_DATA_KEY` | yes | | Secret. 32 random bytes, base64: `openssl rand -base64 32`. Encrypts phone numbers and client secrets. **Back it up separately from the database: without it, encrypted fields cannot be read.** |
| `LASTMILE_ENV` | no | `production` | `development` allows outbound calls to private addresses and plain http. Never use it on the server. |
| `LASTMILE_TRUSTED_PROXIES` | no | none | Comma-separated CIDRs of your own proxies (for example the cloudflared container's network). Only requests from these may set `CF-Connecting-IP`; without it, rate limits see the proxy's address. |
| `LASTMILE_LOG_LEVEL` | no | `info` | `debug`, `info`, `warn`, `error`. Logs are JSON on stdout. |
| `LASTMILE_SMTP_HOST` | no | | Email alerts are off when empty. |
| `LASTMILE_SMTP_PORT` | no | `587` | STARTTLS is required. |
| `LASTMILE_SMTP_USERNAME` | no | | |
| `LASTMILE_SMTP_PASSWORD` | no | | Secret. |
| `LASTMILE_SMTP_FROM` | with SMTP | | Sender address. |
| `LASTMILE_API_RATE_PER_MINUTE` | no | `120` | Per client API key. |
| `LASTMILE_PROBE_RATE_PER_MINUTE` | no | `240` | Per probe. |
| `LASTMILE_RAW_RETENTION_DAYS` | no | `90` | Raw runs and messages older than this are deleted after daily aggregates are saved. |
| `LASTMILE_SCHEDULER_EVERY`, `LASTMILE_MATCHER_EVERY`, `LASTMILE_NOTIFY_EVERY` | no | `5s` | Worker intervals. |
| `LASTMILE_RETENTION_EVERY` | no | `1h` | Retention job interval. |

## Database

Postgres 14 or newer (16 recommended). Create two things once, as the Postgres superuser:

```sql
CREATE ROLE lastmile LOGIN PASSWORD '<strong password>' NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE;
CREATE DATABASE lastmile OWNER lastmile;
```

The app owns its schema and runs its own migrations. Row-level security is forced on every client table, so the owner role is still subject to it.

For point-in-time recovery, archive WAL continuously (for example WAL-G or pgBackRest to Cloudflare R2) and take a nightly base backup. Probes buffer events and resend them with the same IDs, so data between the last archived WAL segment and an outage is recovered from the phones without duplicates.

## Health and alerts to wire up

- Liveness: `GET /healthz` on either port.
- Readiness: `GET /readyz` on the internal port (fails when the database is unreachable).
- Metrics: `GET /metrics` on the internal port. `lastmile_worker_runs_total{result="error"}` rising means a background job is failing.

More metrics and suggested alert rules are added as features land; see the end of this file.
