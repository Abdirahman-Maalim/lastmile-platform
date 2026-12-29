# lastmile-platform

[![CI](https://github.com/Abdirahman-Maalim/lastmile-platform/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/Abdirahman-Maalim/lastmile-platform/actions/workflows/ci.yml?query=branch%3Amain)

Independent monitoring of how customers actually experience digital services, starting with SMS, OTP and USSD delivery from real phones on Kenyan mobile networks.

Real Android phones ("probes") with SIMs on Safaricom, Airtel and Telkom receive test messages. The backend triggers tests, matches each message to its test, works out whether a failure is the client's, the network's or our own phone's, and alerts clients. It also lends numbers to SMS testing platforms and forwards what arrives.

## How it fits together

```
 client endpoint ◄── trigger ── scheduler ◄── test plans (client API)
        │
        ▼  SMS over the mobile network
  probe phone (Termux script) ── events, heartbeats ──► ingest API
                                                           │
                                     matcher ◄─────────────┘
                                        │
                                   classifier ──► incidents ──► email / signed webhooks
```

One Go binary runs the API and the background workers. Postgres holds all state, including the work queue.

## Repository layout

| Path | What it is |
|---|---|
| `cmd/lastmile/` | The server binary: `serve`, `migrate`, `admin` and `report` |
| `cmd/probe-sim/` | A fake phone for demos and end-to-end tests |
| `internal/` | Application code, one package per job (see each package's doc comment) |
| `migrations/` | SQL migrations, applied in order by `lastmile migrate` |
| `probe/termux/` | The script that runs on each probe phone, and its setup checklist |
| `docs/` | [Deployment handoff](docs/handoff.md), [client API](docs/api.md), [terms of use](docs/terms-of-use.md), [runbooks](docs/runbooks.md), [DPIA template](docs/dpia.md) |

## Security model, in short

- **Client isolation twice over:** client-facing code can only open client-scoped database transactions, and Postgres row-level security enforces the same rule underneath, with clients limited to the few writes they need.
- **Least-privilege database roles:** the running server connects as a role that owns nothing and cannot change the schema; only the migrate step uses the owner role.
- **Credentials:** API keys and probe tokens are random 256-bit secrets; only their SHA-256 hashes are stored. Phone numbers and client secrets are encrypted with AES-256-GCM.
- **No OTP values kept:** message bodies are deleted as soon as they are matched or forwarded; only keyed hashes remain.
- **Outbound calls are guarded:** client endpoints and webhooks cannot reach private, loopback or cloud-metadata addresses.
- **Signed webhooks** with timestamps against replay.

See [SECURITY.md](SECURITY.md) for reporting issues.

## Development

Requirements: Go (see `go.mod`) and a local Postgres 16.

```sh
# Tests use two roles, like production: an owner that migrates each test's
# schema, and a runtime role (not a superuser, owns nothing) that the code
# under test connects as, so row-level security is enforced.
export LASTMILE_TEST_DATABASE_URL='postgres://lastmile:lastmile@localhost:5432/lastmile_test?sslmode=disable'
export LASTMILE_TEST_APP_DATABASE_URL='postgres://lastmile_app:lastmile_app@localhost:5432/lastmile_test?sslmode=disable'
go test -race ./...
golangci-lint run ./...
```

Every change goes through a pull request. CI runs linting with security checks, race-enabled tests against real Postgres, `govulncheck`, a gitleaks secret scan and shellcheck.

Deployment (container image, Compose, hosting, monitoring stack) is kept separate from this codebase. Everything the app needs at runtime is listed in [docs/handoff.md](docs/handoff.md).
