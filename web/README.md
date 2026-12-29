# lastmile website

The public landing page, built from the chosen "Signal + Story" design (page 6).
Plain HTML, CSS and JavaScript: no build step. Hosted on Cloudflare Pages.

| File | What it is |
|---|---|
| `public/index.html` | The page |
| `public/site.css`, `public/app.js` | Styles and the interactive parts (login story, network picker, sign-up forms) |
| `functions/api/signup.js` | `POST /api/signup`: saves free-week requests (email, company, time, country) in Cloudflare KV |
| `public/privacy.html` | Privacy page. Keep it in step with what the app and the sign-up form really store |
| `public/404.html` | Shown for unknown addresses |
| `public/thanks.html` | Shown after signing up when JavaScript is off |
| `public/_headers` | Security headers (CSP, HSTS, nosniff) |

## First-time setup on Cloudflare (dashboard)

1. **Workers & Pages → Create → Pages → Connect to Git**, pick `lastmile-platform`.
2. Build settings: framework preset **None**, build command **empty**, root directory **`web`**, build output directory **`public`**.
   The root directory matters: Cloudflare only finds the sign-up function if `functions/` is at the project's root, outside the output folder.
   Production branch: `main`. Turn off automatic preview deployments for other branches if you only want main live.
3. **Storage & Databases → KV → Create namespace** called `lastmile-signups`.
4. In the Pages project: **Settings → Bindings → Add → KV namespace**, variable name **`SIGNUPS`**, namespace `lastmile-signups`. Add it to Production. Redeploy once.
5. Open `https://<project>.pages.dev`, sign up with your own email, then check the entry under the KV namespace.

Until step 4 is done, the form answers "Sign-up is not open yet".

## Reading sign-ups

Dashboard: KV → `lastmile-signups` → each key is `signup:<email>`. Entries delete themselves after a year; delete one by hand if the person asks.
Command line: `npx wrangler kv key list --namespace-id <id>`.

## Run it locally

```sh
cd web
npx wrangler pages dev public --kv SIGNUPS
# open http://localhost:8788
```

## Later

- Connect a custom domain in the Pages project (Custom domains tab) once one is bought.
- Renaming the product: search the folder for "lastmile".
- Prices shown are example prices.
