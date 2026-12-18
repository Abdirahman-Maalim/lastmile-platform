# Security

## Reporting a problem

Please do not open a public issue for security problems. Email abdirahmanmaalimk@gmail.com with the details and, if you can, steps to reproduce. You will get a reply within three working days.

## What this project protects

- Client data is isolated per client, in code and by Postgres row-level security.
- One-time codes are never stored: message bodies are deleted once matched or forwarded.
- Phone numbers, webhook secrets and client endpoint secrets are encrypted at rest.
- API keys and probe tokens are stored only as hashes and can be revoked at once.
- Calls to client-supplied URLs cannot reach internal networks or cloud metadata.

## Rules for contributors

- Never commit secrets. CI runs gitleaks on the full history.
- Never connect the app to Postgres as a superuser or a role with BYPASSRLS; the server refuses to start if you do.
- Every query that touches client data goes through `store.ForClient`.
- Error messages returned to callers must not include internal details.
