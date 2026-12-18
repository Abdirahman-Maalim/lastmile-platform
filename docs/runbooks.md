# Runbooks

What to do when something goes wrong. Commands run on the server, for example `docker exec -it lastmile lastmile admin ...`. Set `LASTMILE_ADMIN_ACTOR=<your name>` so the audit log shows who acted.

## A phone is lost or stolen

1. Revoke it at once: `lastmile admin probe revoke --id <PROBE_ID>`. The token stops working, the phone's SIMs are retired, and no tests are scheduled on them. Find the ID with `lastmile admin probe list`.
2. Ask each network to block the SIMs (Safaricom, Airtel, Telkom customer care). Bring the SIM registration details (`registration_ref` in `lastmile admin sim list`).
3. Replace the phone (see `probe/termux/README.md`): register a new probe and add the replacement SIMs.
4. Note it for the data protection file: the phone's buffer may hold a few minutes of messages; it is encrypted but the key is on the phone.

## A phone has gone quiet (probe incident)

1. `lastmile admin probe list`: look at `last_heartbeat_at`, battery and signal.
2. Common causes, in order: charger unplugged or power cut; Android killed Termux (battery optimisation turned back on after an update); no data bundle or airtime; phone rebooted and Termux:Boot did not start (open Termux once).
3. On the phone: `~/lastmile/lastmile-probe.sh doctor`, then check `~/.local/state/lastmile/probe.log`.
4. Its tests are classified `probe` while it is down, so clients are not blamed. The incident closes by itself when heartbeats return.

## A network incident (our self-tests fail)

1. Check whether it is one network or all: `lastmile_test_runs_total{kind="self"}` by network in Grafana.
2. All networks failing at once usually means our side: the server, its internet, or the phones' location (power, signal).
3. One network failing: check the network's status pages and social media; try a manual SMS from another phone.
4. Clients are not blamed for failures on that network while it lasts.

## A client's tests are failing (client incident)

1. The client has already been alerted by email or webhook.
2. Look at the runs: `GET /v1/runs` with their key is not available to you; instead check `classification_detail` in the database or ask for their runs view. The detail shows our self-tests succeeding while their message did not arrive, or their endpoint's HTTP status.
3. If their endpoint is returning errors, that is theirs to fix. If messages are missing while self-tests pass, their SMS route or provider is the likely cause.

## Many runs classified `unknown`

- "client endpoint gave no answer": our server may not reach the internet. Check outbound connectivity from the server.
- "only N self-tests on this network": self-tests are off, failing to send, or too infrequent. `lastmile admin selftest enable --interval 600`, and check the sending SIMs have an SMS bundle.

## Webhooks failing

`lastmile_webhook_deliveries_total{result="failed"}` rising. The client can see their recent deliveries and errors at `GET /v1/webhook-deliveries`. Deliveries are retried for about 5 hours, then dropped. Tell the client their endpoint is down.

## Email not arriving

`lastmile_emails_total{result="retry"}` or `"failed"`. Check the SMTP settings and that the mail server offers STARTTLS (required). The server logs the reason without the email's content.

## An API key or probe token has leaked

- API key: `lastmile admin key list --client <ID>`, then `lastmile admin key revoke --id <KEY_ID>`, then `lastmile admin key create` and send the new key to the client securely.
- Probe token: `lastmile admin probe rotate-token --id <PROBE_ID>` and put the new token in the phone's `config.env`.
- Check the audit log for what the key did: `SELECT * FROM audit_log WHERE actor = 'key:<KEY_ID>' ORDER BY at DESC` (system scope).

## The data key

`LASTMILE_DATA_KEY` encrypts phone numbers and client secrets. Without it, those fields cannot be read, and backups are useless for them. Keep a copy offline (for example in a password manager and on paper in a safe), separate from database backups.

There is no key rotation command yet. If the key is exposed, plan a rotation: a migration that decrypts with the old key and re-encrypts with a new one (ciphertexts carry a key version byte for this). Until then, restrict who can read the server's environment.

## Restore drill (do this before the first paid pilot, then every quarter)

1. Restore the latest base backup and WAL to a fresh Postgres (for example on your laptop or a temporary server).
2. Run `lastmile migrate` against it, then `lastmile serve` with the same `LASTMILE_DATA_KEY`.
3. Check: `lastmile admin client list`, `lastmile admin sim list` (numbers decrypt), and that `GET /v1/me` works with a client key.
4. Write down how long it took and anything that did not work.

## Adding SIMs, and moving to company lines

SIMs are registered to a person's ID, with a limit per ID. Before about 10 to 20 numbers, register the business and move to company lines. Record each SIM's registration with `--registration-ref` and `--owner company`.
