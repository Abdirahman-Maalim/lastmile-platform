// Cloudflare Pages Function: POST /api/signup
// Saves a free-week request in the SIGNUPS KV namespace. Nothing else is stored.
// Read them with: npx wrangler kv key list --namespace-id <id>   (or in the Cloudflare dashboard)

const EMAIL = /^[^\s@<>"]{1,64}@[^\s@<>"]{1,190}\.[A-Za-z]{2,24}$/;

// Cloudflare deletes each entry by itself after a year, as the privacy page says.
const KEEP_SECONDS = 365 * 24 * 60 * 60;

function reply(request, status, body) {
  const wantsJSON = (request.headers.get('Accept') || '').includes('application/json');
  if (wantsJSON) {
    return new Response(JSON.stringify(body), {
      status,
      headers: { 'Content-Type': 'application/json', 'Cache-Control': 'no-store' },
    });
  }
  // Plain form post (no JavaScript): send the visitor to a simple page.
  return Response.redirect(new URL(status < 400 ? '/thanks' : '/#trial', request.url), 303);
}

function clean(v, max) {
  return String(v || '').replace(/[\u0000-\u001f\u007f]/g, ' ').trim().slice(0, max);
}

export async function onRequestPost({ request, env }) {
  const type = request.headers.get('Content-Type') || '';
  if (!type.includes('multipart/form-data') && !type.includes('application/x-www-form-urlencoded')) {
    return reply(request, 415, { error: 'Please use the form on the page.' });
  }
  if (Number(request.headers.get('Content-Length') || 0) > 8192) {
    return reply(request, 413, { error: 'That form was too large.' });
  }

  let form;
  try {
    form = await request.formData();
  } catch {
    return reply(request, 400, { error: 'Please use the form on the page.' });
  }

  // Bots fill the hidden "website" field; real visitors never see it. Pretend it worked.
  if (clean(form.get('website'), 200)) return reply(request, 200, { ok: true });

  const email = clean(form.get('email'), 200).toLowerCase();
  const company = clean(form.get('company'), 120);
  const source = clean(form.get('source'), 20) === 'trial' ? 'trial' : 'hero';
  if (!EMAIL.test(email)) {
    return reply(request, 400, { error: 'Please enter a valid work email.' });
  }
  if (!env.SIGNUPS) {
    return reply(request, 503, { error: 'Sign-up is not open yet. Please try again later.' });
  }

  // One entry per email: a repeat sign-up just updates it.
  const key = 'signup:' + email;
  const record = {
    email,
    company,
    source,
    at: new Date().toISOString(),
    country: request.cf && request.cf.country ? String(request.cf.country) : '',
  };
  try {
    await env.SIGNUPS.put(key, JSON.stringify(record), { expirationTtl: KEEP_SECONDS, metadata: { at: record.at, company } });
  } catch (err) {
    console.error('saving a sign-up failed', err); // for example, the daily write limit
    return reply(request, 503, { error: 'We could not save that just now. Please try again later.' });
  }
  return reply(request, 200, { ok: true });
}

export function onRequest({ request }) {
  return new Response('Method not allowed', { status: 405, headers: { Allow: 'POST' } });
}
