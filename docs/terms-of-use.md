# Terms of use

**Version 2026-12-18.** This is the version clients accept through `POST /v1/terms/accept`; the server records who accepted which version and when. If this text changes in substance, the version changes too (in `internal/terms`), and clients must accept again before creating or enabling plans.

> Draft for review by a Kenyan lawyer before first use. It is written to match what the software actually does.

## 1. The service

lastmile measures how SMS and one-time codes reach real phones on Kenyan mobile networks. On a schedule you choose, we trigger a test message to one of our phone numbers (by calling your endpoint, or by waiting for a message you send), record whether and when it arrives, judge whether a failure is yours, the network's or ours, and alert you. For testing platforms, we also lend phone numbers and forward the messages they receive.

## 2. Your responsibilities

You agree that:

1. You own, or have permission to test, every endpoint, sender ID and service you point us at.
2. Where your service requires it, you register our test numbers as test users, so that testing does not create real customer accounts or transactions.
3. You will not use the service to send unsolicited messages, to receive real customers' codes or data, or for anything unlawful.
4. You keep your API keys, webhook secrets and endpoint secrets confidential, and tell us at once if one may have leaked.
5. Test messages you trigger are not used for anything other than testing.

## 3. Our right to decline or end service

We may decline to provide the service, or suspend or end it, at any time, with or without giving a reason. When we end it without a breach on your part, we will give you 7 days' notice where we reasonably can and refund fees paid for service not yet provided. We may suspend at once if we believe the service is being misused, or to protect our phones, numbers or other clients.

## 4. Data

- **What we hold:** your account details and contacts; your test plans (endpoint addresses, sender IDs, patterns); the results of each test (times, delays, classifications); incidents; usage counts; and an audit log of changes.
- **Codes and message text:** the text of a test message is kept only until it is matched to its test, then deleted; only a keyed fingerprint remains. Text that never matches a test is deleted within about 3 hours. For lent numbers, message text is removed from our records as soon as it is queued for you, and from the delivery queue once delivered (or after about 3 hours of failed attempts).
- **Secrets** (endpoint secrets, webhook secrets) and our phone numbers are stored encrypted. API keys are stored only as hashes.
- **Retention:** individual test results are kept for 90 days. Daily summaries and incidents are kept while the plan they belong to exists; usage counts while your account exists. Invoices are kept separately for as long as the law requires.
- **Isolation:** your data is visible only to you and to us. It is separated from other clients' data both in the software and in the database.
- We process your test data on your behalf to provide the service, and we do not sell it or use it for anything else. Anonymous, aggregated measurements of network performance (never naming you or your messages) may be published, for example on a public delivery status page.

## 5. Measurements and liability

Results are measured from our phones in the places they are located. Mobile networks vary by place and time, so results show what our phones experienced, not a guarantee of what every customer experiences. We work to keep the service running and accurate, but do not promise it will be uninterrupted or error-free. To the extent the law allows, our total liability for any claim is limited to the fees you paid in the month before the claim arose.

> For the lawyer: confirm how this cap interacts with obligations under the Data Protection Act, 2019 and with liability that cannot be limited by contract.

## 6. Fees

Fees are set out in your order or invoice and are based on usage (test runs, and SMS received on lent numbers), which you can see at `GET /v1/usage`.

## 7. Changes

We may update these terms. A new version takes effect for you when you accept it; until then, your existing plans keep running under the version you accepted, but new or re-enabled plans need the new version.

## 8. Law

These terms are governed by the laws of Kenya.
