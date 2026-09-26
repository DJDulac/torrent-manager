// Which sites a presentation may load images from.
//
// A description embeds images hosted elsewhere, and loading one tells that
// site who is looking. So an image is only requested from a site decided
// "allowed". A site not decided yet has its images held back, with a
// notice to allow or block it; a blocked site is not shown and not asked
// about again. Settings → Images lists every decision.
//
// A decision is about a site — imgbox.com, covering images2.imgbox.com —
// unless made for an exact host in Settings; the most specific entry wins.

import { $, el, fill, on } from './dom.js';
import * as router from './router.js';
import { api } from './api.js';
import * as fmt from './format.js';
import { toast, reportError } from './actions.js';

export const ALLOWED = 'allowed';
export const BLOCKED = 'blocked';
export const UNKNOWN = 'unknown';

let entries = [];

/** Fetch the decisions. Called before a presentation is drawn. */
export async function load() {
  entries = (await api.get('image-domains')).items || [];
  return entries;
}

export function hostOf(url) {
  try {
    return new URL(url).hostname.toLowerCase();
  } catch {
    return '';
  }
}

/** allowed, blocked, or unknown for an image URL. */
export function decide(url) {
  const host = hostOf(url);
  if (!host) return BLOCKED;
  let best = null;
  for (const e of entries) {
    if ((host === e.domain || host.endsWith(`.${e.domain}`))
      && (!best || e.domain.length > best.domain.length)) best = e;
  }
  return best ? best.state : UNKNOWN;
}

async function set(host, state, exact = false) {
  const saved = await api.put('image-domains', { host, state, exact });
  await load();
  return saved;
}

/** The notice over a presentation whose images were held back: one row
 *  per site, to allow or block it. ``onDecided`` redraws what it covers. */
export function notice(hosts, onDecided) {
  if (!hosts.length) return null;
  const decide1 = async (host, state) => {
    try {
      const saved = await set(host, state);
      toast('ok', state === ALLOWED ? `Images from ${saved.domain} allowed` : `${saved.domain} blocked`);
      onDecided();
    } catch (err) {
      reportError(err, 'Could not save the decision');
    }
  };
  return el('div', { class: 'img-notice', role: 'status' },
    el('p', {},
      `Images from ${fmt.plural(hosts.length, 'site')} not approved yet were not loaded.`),
    el('ul', {}, [...hosts].sort().map((host) => el('li', {},
      el('span', { class: 'mono' }, host),
      el('span', { class: 'img-notice-actions' },
        el('button', { class: 'small', onClick: () => decide1(host, ALLOWED) }, 'Allow'),
        el('button', { class: 'small ghost', onClick: () => decide1(host, BLOCKED) }, 'Block'))))),
    el('p', { class: 'hint' },
      'Allowing a site shows its images from now on; blocking hides them and stops asking. '
      + 'Either covers the whole site. See ',
      el('a', { href: router.href('settings', { param: 'images' }), 'data-route': '' }, 'Settings → Images'),
      '.'));
}

// ── Settings → Images ─────────────────────────────────────────────────────

export async function renderSettings() {
  const root = $('#image-domains');
  try {
    await load();
  } catch (err) {
    reportError(err, 'Could not load the image sites');
    return;
  }

  const host = el('input', { type: 'text', placeholder: 'imgbox.com', 'aria-label': 'Site or host' });
  const state = el('select', { 'aria-label': 'Decision' },
    el('option', { value: ALLOWED }, 'Allow'),
    el('option', { value: BLOCKED }, 'Block'));
  const exact = el('input', { type: 'checkbox' });
  const form = el('form', { class: 'inline-form' },
    host, state,
    el('label', { class: 'checkbox' }, exact, el('span', {}, 'this host only')),
    el('button', { class: 'small primary', type: 'submit' }, 'Add'));
  on(form, 'submit', async (e) => {
    e.preventDefault();
    if (!host.value.trim()) return;
    try {
      const saved = await set(host.value.trim(), state.value, exact.checked);
      toast('ok', `${saved.domain}: ${saved.state}`);
      renderSettings();
    } catch (err) {
      reportError(err, 'Could not save');
    }
  });

  const rows = entries.map((d) => {
    const select = el('select', { 'aria-label': `Decision for ${d.domain}` },
      el('option', { value: ALLOWED, selected: d.state === ALLOWED }, 'Allowed'),
      el('option', { value: BLOCKED, selected: d.state === BLOCKED }, 'Blocked'));
    select.addEventListener('change', async () => {
      try {
        // The entry is already the domain it should be: keep it exact.
        await set(d.domain, select.value, true);
        renderSettings();
      } catch (err) {
        reportError(err, 'Could not save');
      }
    });
    return el('tr', { 'data-domain': d.domain },
      el('td', { class: 'mono' }, d.domain),
      el('td', {}, select),
      el('td', { title: fmt.datetime(d.decided_at) }, fmt.ago(d.decided_at)),
      el('td', { class: 'actions' }, el('button', {
        class: 'small ghost',
        'aria-label': `Forget ${d.domain}`,
        onClick: async () => {
          try {
            await api.del(`image-domains/${encodeURIComponent(d.domain)}`);
            renderSettings();
          } catch (err) {
            reportError(err, 'Could not forget it');
          }
        },
      }, 'Forget')));
  });

  fill(root,
    el('div', { class: 'table-scroll' }, el('table', { class: 'grid', id: 'image-domain-table' },
      el('thead', {}, el('tr', {},
        el('th', {}, 'Site'), el('th', {}, 'Decision'), el('th', {}, 'Decided'), el('th', {}))),
      el('tbody', {}, rows.length
        ? rows
        : el('tr', {}, el('td', { colspan: '4', class: 'empty' },
          'Nothing decided yet: every image from another site is held back until you allow it.'))))),
    el('h3', {}, 'Add a site'),
    form);
}
