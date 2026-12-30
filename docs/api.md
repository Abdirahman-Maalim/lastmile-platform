# Client API

Base URL: your API address, for example `https://api.example.com`. All requests and responses are JSON. Every request needs your API key:

```
Authorization: Bearer lmk_xxxxxxxx_xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx
```

Keep the key secret. If it leaks, ask us to revoke it; a new one is issued at once. Requests are limited to 120 a minute per key (HTTP 429 with `Retry-After` beyond that). Errors look like `{"error": "what went wrong"}`.

## Getting started

1. `GET /v1/me` shows your account and whether you have accepted the current terms of use.
2. Read the terms of use, then accept them: `POST /v1/terms/accept` with `{"version": "<current_terms_version from /v1/me>", "accepted_by": "Your Name"}`. Test plans cannot be created or enabled until you do.
3. Set where alerts go: `PUT /v1/settings/alert-email` and/or `PUT /v1/settings/webhook`.
4. Create a test plan: `POST /v1/plans`.

## Test plans

A plan says how to trigger a test message to one of our phones, which networks to test, and how often.

```json
POST /v1/plans
{
  "name": "Login OTP",
  "trigger_kind": "http",
  "trigger": {
    "url": "https://api.yourcompany.com/otp/send",
    "method": "POST",
    "content_type": "application/json",
    "body_template": "{\"phone\": \"{{phone}}\", \"reference\": \"{{run_id}}\"}",
    "auth_header": "X-Api-Key",
    "message_id_field": "message_id"
  },
  "trigger_secret": "your-endpoint-api-key",
  "sender_pattern": "YOURBRAND",
  "code_pattern": "",
  "expected_text": "Your YOURBRAND code is {code}. Do not share it.",
  "networks": ["safaricom", "airtel", "telkom"],
  "interval_seconds": 600,
  "late_after_seconds": 30,
  "timeout_seconds": 300
}
```

| Field | Meaning |
|---|---|
| `trigger_kind` | `http`: we call your endpoint to send the message. `manual`: you send messages yourself; each run waits for one. |
| `trigger.url` | Public https address (port 443 or 8443). May contain `{{phone}}` and `{{run_id}}`. Private and internal addresses are refused. |
| `trigger.body_template` | Request body; `{{phone}}` becomes our test number in +254 form and `{{run_id}}` the test's ID. Values are escaped for JSON or form bodies automatically. |
| `trigger.auth_header` | Header that carries `trigger_secret` (for example `Authorization` or `X-Api-Key`). |
| `trigger.message_id_field` | Optional top-level JSON field in your response holding your own message ID; it is shown with each result. |
| `trigger_secret` | Sent in `auth_header`. Stored encrypted and never shown again. Leave it out on update to keep it; send `""` to remove it. |
| `sender_pattern` | The sender ID your message comes from, for example `YOURBRAND`. Empty accepts any sender, so any SMS with a code in it, even an advert, can count as yours; such plans come back with a warning. |
| `expected_text` | Optional. The exact text your message should arrive with, with `{code}` where the code goes, for example `Your YOURBRAND code is {code}. Do not share it.` Each delivered test then reports whether the text arrived unchanged. With a `sender_pattern` set, a message that matches this text exactly but comes from another sender ID still counts as delivered, flagged as `sender_changed`. Up to 500 characters; letter case counts, extra spaces and line breaks do not. `{code}` stands for one word, or two split by a space (`482 913`). |
| `code_pattern` | Optional regular expression for the code. Empty means any 4 to 8 digit code. Use a capture group if the code is part of a longer match. |
| `networks` | Any of `safaricom`, `airtel`, `telkom`. Each run tests one message per network. |
| `interval_seconds` | How often to test (60 to 86400, default 600). Each SIM runs one of your tests at a time, and a test holds it until `timeout_seconds` plus 2 minutes have passed, so a shorter interval doesn't test more often. Plans set that way come back with a `warnings` list saying how often they really run. |
| `late_after_seconds` | Delivered after this many seconds counts as late. Time is measured from the moment we call your endpoint, so it includes your endpoint's own response time: what your user waits after asking for a code. |
| `timeout_seconds` | Not delivered within this many seconds counts as missing (30 to 3600, default 300). |

**Each test message must be different.** The same text from the same sender within 10 minutes is treated as one message delivered twice. Real one-time codes are different every time; for fixed texts, include `{{run_id}}` or a counter.

Other plan calls: `GET /v1/plans`, `GET /v1/plans/{id}`, `PUT /v1/plans/{id}` (full replacement, same body as create, plus `"enabled": false` to pause), `DELETE /v1/plans/{id}`.

## Results

`GET /v1/runs?plan_id=&before=&limit=` lists test runs, newest first (`limit` 1 to 500, default 100; page with `before` set to the oldest `created_at` you have).

| `status` | Meaning |
|---|---|
| `queued`, `sending`, `sent` | In progress |
| `delivered` | Arrived within `late_after_seconds`; `delay_ms` is the delivery time |
| `late` | Arrived, but slowly |
| `missing` | Did not arrive in time |
| `failed` | Your endpoint returned an error or its address is not allowed |

`classification` explains a failure:

| Value | Meaning |
|---|---|
| `ok` | Delivered on time |
| `client` | Your side: your endpoint failed, or your message did not arrive while our own test messages on the same network did |
| `network` | The mobile network: our own test messages failed too |
| `probe` | Our phone had a problem; the result is not counted against you |
| `unknown` | Not enough evidence to say; never alerts you |

`classification_detail` shows the evidence behind each decision. When a message is late or missing, our phones test the network right then, so `classification` can stay empty for a few minutes until those results are in.

Delivered and late runs also show what the phone received:

| Field | Meaning |
|---|---|
| `received_sender` | The sender ID shown on the phone |
| `sender_changed` | `true` if it differed from your `sender_pattern`. Left out when the plan has no `sender_pattern`. |
| `text_changed` | `true` if the text differed from your `expected_text` (a cut-off message, words changed, something added). Left out when the plan has no `expected_text`. |

We keep these results, never the message text itself. The monthly report counts changed senders and texts per plan and network.

### Delivery receipts

Forward the delivery receipts your SMS provider gives you for our test messages, and we compare each one with what our phone actually saw. This catches receipts that say "delivered" for messages that never arrived.

`POST /v1/receipts`:

```json
{"receipts": [
  {"message_id": "gw-1", "status": "delivered", "at": "2026-12-26T09:14:05+03:00"},
  {"run_id": "6f1c…", "status": "failed"}
]}
```

| Field | Meaning |
|---|---|
| `message_id` or `run_id` | Which test: your own message ID (the one your endpoint returned, shown as `gateway_message_id`), or our run ID. Give exactly one. |
| `status` | The final status: `delivered` or `failed`. `DELIVRD`, `UNDELIV`, `undelivered`, `rejected` and `expired` are understood too. Don't send interim statuses such as `sent`. |
| `at` | When the provider says it happened. Required for `delivered`. |

Up to 100 receipts per request. The answer gives how many were `accepted`, and the positions of any in `unknown` (no test of yours has that ID). A later receipt for the same test replaces the earlier one.

Each run then shows `receipt_status`, `receipt_at` and `receipt_check`:

| `receipt_check` | Meaning |
|---|---|
| `ok` | The receipt agrees with our phone |
| `false_delivery` | The receipt says delivered, but the message never reached our phone |
| `early_receipt` | The receipt says delivered more than 30 seconds before our phone got it |
| `false_failure` | The receipt says failed, but the message reached our phone |

`receipt_check` is left out while a test is still running, and for tests our own phone spoiled. The monthly report counts each kind per plan and network.

`GET /v1/incidents?before=&limit=` lists incidents. An incident opens after 3 failures in a row that are classified `client` on one plan and network, and closes after 2 successes. It also closes when testing stops (the plan is paused, or the network is removed); its `evidence` then has `"closed_because": "tests_stopped"`, which does not mean the problem is fixed.

`GET /v1/alerts?before=&limit=` lists quality alerts, newest first. They flag problems a delivery rate alone does not show, and are sent by email and webhook like incidents:

| `kind` | When |
|---|---|
| `false_delivery` | Your provider's receipt said delivered (`POST /v1/receipts`), but the message never reached our phone. One alert covers the receipts found in one check, per plan and network. |
| `content_changed` | 3 or more messages within an hour arrived with a changed sender ID or text on one plan and network. A single odd message only shows in the monthly report. After an alert, that plan and network stay quiet for 6 hours. |

Each alert gives `runs` (how many test messages), `sender_changed` and `text_changed` (for `content_changed`), and `first_at` and `last_at`. The webhook body is `{"event": "alert.false_delivery", "alert": {…}}`.

`GET /v1/usage?month=2026-12` shows test runs (and hosted SMS, for testing platforms) per day, with totals.

## Alerts

- `PUT /v1/settings/alert-email` with `{"email": "noc@yourcompany.com"}` (or `""` to stop email alerts).
- `PUT /v1/settings/webhook` with `{"url": "https://hooks.yourcompany.com/lastmile"}` (a public https address on port 443 or 8443) returns a `signing_secret` **once**. Setting the webhook again issues a new secret. `DELETE /v1/settings/webhook` stops webhooks.
- `GET /v1/webhook-deliveries` shows recent deliveries and errors.

Webhooks are `POST` requests with a JSON body:

```json
{"event": "incident.opened",
 "incident": {"id": "…", "plan_id": "…", "plan_name": "Login OTP", "network": "safaricom",
              "cause": "3 tests in a row failed on safaricom: …", "started_at": "2026-12-18T10:04:00Z"}}
```

Events: `incident.opened`, `incident.closed`, `alert.false_delivery`, `alert.content_changed`, and for testing platforms `sms.received`. Failed deliveries are retried with growing gaps for about 3 hours. Answer with any 2xx status within 10 seconds.

Deliveries can arrive out of order (they are sent in parallel and retried independently). Use the times in the body, not arrival order: for example, an `incident.opened` that already has `ended_at` may arrive after its `incident.closed`.

### Verifying webhooks

Every webhook has a header `X-Lastmile-Signature: t=<unix seconds>,v1=<hex>`, where `v1` is HMAC-SHA256 of `<t>.<raw body>` using your signing secret. Check it before trusting the body, and reject timestamps more than 5 minutes old:

```python
import hmac, hashlib, time

def verify(secret: str, header: str, body: bytes) -> bool:
    try:
        parts = dict(p.split("=", 1) for p in header.split(","))
    except ValueError:
        return False
    t, sig = parts.get("t", ""), parts.get("v1", "")
    if not t.isdigit() or abs(time.time() - int(t)) > 300:
        return False
    expected = hmac.new(secret.encode(), f"{t}.".encode() + body, hashlib.sha256).hexdigest()
    return hmac.compare_digest(expected, sig)
```

Each delivery also carries `X-Lastmile-Event` and `X-Lastmile-Delivery` (unique ID: use it to ignore repeats).

## Number hosting (testing platforms)

If we lend you numbers, `GET /v1/hosting/numbers` lists them. Every SMS that arrives on a lent number is sent to the webhook set up for it:

```json
{"event": "sms.received", "message_id": "…", "number": "+254733000000",
 "sender": "YOURSENDER", "body": "Test 12345", "received_at": "2026-12-18T10:04:05+03:00",
 "duplicate": false}
```

`duplicate` is true when the same text from the same sender already arrived on that number within 10 minutes (often a network delivering twice). An SMS goes to the platform the number was lent to **when it arrived**, even if our phone uploads it later.

We do not keep the text once it is delivered.
