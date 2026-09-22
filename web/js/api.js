// Fetch wrapper: resolves the API base, attaches the CSRF token, and turns
// the error envelope into a real Error so callers can branch on the code.

import { cookie } from './dom.js';
import { resolve } from './router.js';

/** Error carrying the API's error code and details. */
export class ApiError extends Error {
  constructor(status, code, message, details) {
    super(message || `HTTP ${status}`);
    this.name = 'ApiError';
    this.status = status;
    this.code = code || 'unknown';
    this.details = details || {};
  }
}

// Resolved against the application root, never against the document. Once
// pages have real paths, a document at /content/<key> would resolve a
// document-relative base to /content/api/v1/… — so the base comes from the
// router, which derives it from its own module URL.
const BASE = 'api/v1/';

function url(path, params) {
  const u = resolve(BASE + path.replace(/^\//, ''));
  if (params) {
    for (const [key, value] of Object.entries(params)) {
      if (value === null || value === undefined || value === '') continue;
      if (Array.isArray(value)) {
        for (const v of value) u.searchParams.append(key, v);
      } else {
        u.searchParams.set(key, value);
      }
    }
  }
  return u;
}

async function request(method, path, { params, body, form, signal } = {}) {
  const headers = {};
  if (method !== 'GET') headers['X-CSRF-Token'] = cookie('tm_csrf');

  let payload;
  if (form) {
    payload = form;
  } else if (body !== undefined) {
    headers['Content-Type'] = 'application/json';
    payload = JSON.stringify(body);
  }

  const res = await fetch(url(path, params), { method, headers, body: payload, signal });

  if (res.status === 401) {
    // The session is gone; the app is unusable until sign-in. Carry the
    // page being read, so signing back in returns to it.
    const here = window.location.pathname + window.location.search;
    window.location.href = `${resolve('login.html')}?next=${encodeURIComponent(here)}`;
    throw new ApiError(401, 'unauthenticated', 'Session expired');
  }
  if (res.status === 204) return null;

  const text = await res.text();
  let parsed = null;
  if (text) {
    try { parsed = JSON.parse(text); } catch { parsed = null; }
  }

  if (!res.ok) {
    const e = parsed && parsed.error;
    throw new ApiError(res.status, e && e.code, e && e.message ? e.message : text, e && e.details);
  }
  // 207 is a real answer, not a failure: the body names both halves.
  return parsed;
}

export const api = {
  get: (path, params, signal) => request('GET', path, { params, signal }),
  post: (path, body, params) => request('POST', path, { body, params }),
  put: (path, body) => request('PUT', path, { body }),
  del: (path, params) => request('DELETE', path, { params }),
  upload: (path, formData) => request('POST', path, { form: formData }),
  /** Absolute URL for a path, used by EventSource. */
  url,
};
