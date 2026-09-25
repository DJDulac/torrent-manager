// Settings: instances, Prowlarr, trackers and policies. Everything here
// writes to the database, not to a config file, so a change takes effect
// without a restart.

import { $, $$, el, fill, on } from './dom.js';
import * as router from './router.js';
import { api } from './api.js';
import * as fmt from './format.js';
import { openDialog, toast, reportError } from './actions.js';
import { editTemplate } from './upload.js';

let onChanged = () => {};

// ── Tabs ──────────────────────────────────────────────────────────────────

/** The tab shown at /settings with no tab named. */
export const DEFAULT_TAB = 'instances';

/** Show one tab and hide the rest; returns the tab actually shown, since an
 *  unknown one falls back to the default rather than showing nothing. */
export function showTab(requested) {
  const tabs = $$('#view-settings [data-tab]').map((a) => a.dataset.tab);
  const tab = tabs.includes(requested) ? requested : DEFAULT_TAB;
  for (const panel of $$('#view-settings [data-tab-panel]')) {
    panel.hidden = panel.dataset.tabPanel !== tab;
  }
  let label = '';
  for (const link of $$('#view-settings [data-tab]')) {
    if (link.dataset.tab === tab) {
      link.setAttribute('aria-current', 'page');
      label = link.textContent;
      // On a phone the row scrolls within itself; keep the current tab on it.
      link.scrollIntoView({ block: 'nearest', inline: 'nearest' });
    } else {
      link.removeAttribute('aria-current');
    }
  }
  document.title = `${label} · Settings · Torrent Manager`;
  return tab;
}

/** Called after any change that other views depend on. */
export function bind(handler) {
  onChanged = handler || (() => {});
  // Only the router knows the application's base, as for the main nav.
  for (const link of $$('#view-settings [data-tab]')) {
    link.href = router.href('settings', { param: link.dataset.tab });
  }
  on($('#instance-add'), 'click', () => editInstance(null));
  on($('#tracker-add'), 'click', addTracker);
  on($('#prowlarr-form'), 'submit', saveProwlarr);
  on($('#p-sync'), 'click', syncProwlarr);
  on($('#p-remove'), 'click', removeProwlarr);
  on($('#password-form'), 'submit', changePassword);
}

// ── Instances ─────────────────────────────────────────────────────────────

export function renderInstances(list) {
  const tbody = $('#instance-table tbody');
  if (!list.length) {
    fill(tbody, el('tr', {}, el('td', { colspan: '7', class: 'empty' },
      'No instances yet. Add one to start seeing torrents.')));
    return;
  }
  fill(tbody, list.map((i) => el('tr', {},
    el('td', {}, el('div', {}, i.name),
      i.undecryptable
        ? el('span', { class: 'badge danger', title: 'the stored password cannot be decrypted' },
          'undecryptable')
        : null),
    el('td', { class: 'mono' }, i.base_url),
    el('td', {}, stateBadge(i)),
    el('td', {}, i.app_version ? `${i.app_version} (API ${i.api_version})` : '—'),
    el('td', { class: 'num' }, String(i.torrents)),
    el('td', { class: 'num' }, i.poll_interval ? `${i.poll_interval}s` : 'default'),
    el('td', {},
      el('button', { class: 'small', onClick: () => testInstance(i) }, 'Test'),
      ' ',
      el('button', { class: 'small', onClick: () => editInstance(i) }, 'Edit'),
      ' ',
      el('button', { class: 'small danger', onClick: () => deleteInstance(i) }, 'Remove')))));
}

function stateBadge(i) {
  if (!i.enabled) return el('span', { class: 'badge muted' }, 'disabled');
  const map = {
    ok: ['badge ok', 'ok'],
    unreachable: ['badge danger', 'unreachable'],
    unauthorised: ['badge danger', 'bad credentials'],
    unknown: ['badge muted', 'not polled yet'],
  };
  const [cls, text] = map[i.state] || map.unknown;
  return el('span', { class: cls, title: i.last_error || '' }, text);
}

async function editInstance(existing) {
  const result = await openDialog({
    title: existing ? `Edit ${existing.name}` : 'Add qBittorrent instance',
    confirmLabel: existing ? 'Save' : 'Add',
    hint: 'Connectivity is checked before saving.',
    build: (body, { setEnabled }) => {
      const name = el('input', { type: 'text', value: existing ? existing.name : '' });
      const url = el('input', {
        type: 'url', placeholder: 'https://seedbox.example:8080',
        value: existing ? existing.base_url : '',
      });
      const user = el('input', {
        type: 'text', autocomplete: 'off', value: existing ? existing.username : '',
      });
      const pass = el('input', {
        type: 'password', autocomplete: 'new-password',
        placeholder: existing ? 'leave blank to keep the stored password' : '',
      });
      const poll = el('input', {
        type: 'number', min: '1',
        value: existing && existing.poll_interval ? String(existing.poll_interval) : '',
        placeholder: 'use the global default',
      });
      const paths = el('textarea', {
        rows: '2',
        placeholder: '/data/media\n/data/archive  (blank = any path)',
      });
      if (existing && existing.allowed_paths) paths.value = existing.allowed_paths.join('\n');
      const enabled = el('input', { type: 'checkbox', checked: !existing || existing.enabled });
      const skipTLS = el('input', { type: 'checkbox', checked: existing ? existing.tls_skip_verify : false });

      fill(body,
        el('div', { class: 'field-row' },
          el('label', {}, 'Name', name),
          el('label', {}, 'Base URL', url)),
        el('div', { class: 'field-row' },
          el('label', {}, 'Username', user),
          el('label', {}, 'Password', pass)),
        el('label', {}, 'Poll interval (seconds)', poll),
        el('label', {}, 'Allowed save-path prefixes', paths),
        el('p', { class: 'hint' },
          'Moves and adds are refused outside these prefixes. Leave blank to allow any path.'),
        el('label', { class: 'checkbox' }, enabled, el('span', {}, 'Enabled (polled)')),
        el('label', { class: 'checkbox' }, skipTLS,
          el('span', {}, 'Skip TLS verification (self-signed certificates)')));

      const sync = () => setEnabled(name.value.trim() !== '' && url.value.trim() !== ''
        && (existing !== null || pass.value !== ''));
      for (const node of [name, url, pass]) node.addEventListener('input', sync);
      sync();

      return () => ({
        name: name.value.trim(),
        base_url: url.value.trim(),
        username: user.value,
        password: pass.value,
        enabled: enabled.checked,
        poll_interval: poll.value ? Number(poll.value) : 0,
        allowed_paths: paths.value.split('\n').map((p) => p.trim()).filter(Boolean),
        tls_skip_verify: skipTLS.checked,
      });
    },
  });
  if (!result) return;

  try {
    if (existing) await api.put(`instances/${existing.id}`, result);
    else await api.post('instances', result);
    toast('ok', existing ? 'Instance saved' : 'Instance added',
      'Connectivity verified; polling starts immediately.');
    onChanged();
  } catch (err) {
    reportError(err, 'Could not save instance');
  }
}

async function testInstance(i) {
  try {
    const res = await api.post(`instances/${i.id}/test`);
    if (res.ok) {
      toast('ok', `${i.name} reachable`,
        `qBittorrent ${res.app_version} (API ${res.api_version}), ${fmt.plural(res.torrents, 'torrent')}.`);
    } else {
      toast('error', `${i.name} unreachable`, res.error);
    }
  } catch (err) {
    reportError(err, `Could not test ${i.name}`);
  }
}

async function deleteInstance(i) {
  const result = await openDialog({
    title: `Remove ${i.name}?`,
    confirmLabel: 'Remove',
    danger: true,
    build: (body) => {
      const purge = el('input', { type: 'checkbox' });
      fill(body,
        el('p', {}, `This removes the instance and its ${fmt.plural(i.torrents, 'mirrored row')} from `
          + 'this tool. Nothing is deleted on the instance itself, and no torrent data is touched.'),
        el('label', { class: 'checkbox' }, purge,
          el('span', {}, 'Also discard its history and notes')));
      return () => ({ purge: purge.checked });
    },
  });
  if (!result) return;

  try {
    await api.del(`instances/${i.id}`, result.purge ? { purge: 'true' } : undefined);
    toast('ok', 'Instance removed');
    onChanged();
  } catch (err) {
    reportError(err, 'Could not remove instance');
  }
}

// ── Trackers ──────────────────────────────────────────────────────────────

// Which trackers are expanded, kept across re-renders so a refresh does
// not collapse the panel the operator is reading.
const expanded = new Set();

export function renderTrackers(list) {
  const tbody = $('#tracker-table tbody');
  if (!list.length) {
    fill(tbody, el('tr', {}, el('td', { colspan: '9', class: 'empty' },
      'No trackers yet. They appear as torrents are attributed, or after a Prowlarr sync.')));
    return;
  }

  const rows = [];
  for (const k of list) {
    const isOpen = expanded.has(k.slug);
    const panel = el('tr', { hidden: !isOpen },
      el('td', { colspan: '9' }, el('div', { class: 'tracker-panel' },
        el('p', { class: 'hint' }, 'Loading…'))));

    rows.push(el('tr', {},
      el('td', {}, el('button', {
        class: 'expand-btn',
        'aria-expanded': isOpen ? 'true' : 'false',
        'aria-label': `Categories and tags for ${k.name}`,
        onClick: (e) => toggleTracker(e.currentTarget, k, panel),
      }, isOpen ? '▾' : '▸')),
      el('td', {}, el('div', {}, k.name),
        k.prowlarr_synced ? el('span', { class: 'badge muted' }, 'prowlarr') : null),
      el('td', { class: 'num' }, String(k.torrents)),
      el('td', { class: 'num' }, fmt.bytes(k.size_bytes)),
      el('td', { class: 'num' }, fmt.bytes(k.uploaded)),
      el('td', {}, policySummary(k.policy)),
      el('td', { class: 'num' }, k.at_risk ? el('span', { class: 'badge warn' }, String(k.at_risk)) : '0'),
      el('td', { class: 'num' }, k.breached ? el('span', { class: 'badge danger' }, String(k.breached)) : '0'),
      el('td', {},
        el('button', { class: 'small', onClick: () => editPolicy(k) }, 'Policy'),
        ' ',
        el('button', { class: 'small', onClick: () => editTemplate(k) }, 'Upload'))));
    rows.push(panel);

    if (isOpen) loadTrackerPanel(k, panel);
  }
  fill(tbody, rows);
}

function toggleTracker(button, tracker, panel) {
  const open = !expanded.has(tracker.slug);
  if (open) expanded.add(tracker.slug);
  else expanded.delete(tracker.slug);

  button.textContent = open ? '▾' : '▸';
  button.setAttribute('aria-expanded', open ? 'true' : 'false');
  panel.hidden = !open;
  if (open) loadTrackerPanel(tracker, panel);
}

// Newznab group names. The normalised ids are what make categories
// comparable across trackers; the native ids are what you search with.
const NEWZNAB_GROUPS = {
  1000: 'Console', 2000: 'Movies', 3000: 'Audio', 4000: 'PC',
  5000: 'TV', 6000: 'XXX', 7000: 'Books', 8000: 'Other',
};

async function loadTrackerPanel(tracker, panel) {
  const slug = encodeURIComponent(tracker.slug);
  const body = panel.querySelector('td');
  try {
    const [cats, usage] = await Promise.all([
      api.get(`trackers/${slug}/categories`),
      api.get(`trackers/${slug}/usage`),
    ]);
    fill(body, el('div', { class: 'tracker-panel' },
      categoryColumn(tracker, cats.items || []),
      usageColumn(usage.items || [])));
  } catch (err) {
    fill(body, el('p', { class: 'error-text' },
      `Could not load categories: ${err.message}`));
  }
}

/** What the tracker offers: its Prowlarr taxonomy, grouped by normalised
    Newznab group so the same shape reads the same across trackers. */
function categoryColumn(tracker, cats) {
  if (!cats.length) {
    return el('div', {},
      el('h4', {}, 'Categories the tracker offers'),
      el('p', { class: 'hint' }, tracker.prowlarr_synced
        ? 'Prowlarr reports no categories for this indexer.'
        : 'Not synced from Prowlarr, so no taxonomy is known. Prowlarr provides this.'));
  }

  const groups = new Map();
  for (const c of cats) {
    const key = c.newznab || 0;
    if (!groups.has(key)) groups.set(key, []);
    groups.get(key).push(c);
  }
  const ordered = [...groups.entries()].sort((a, b) => a[0] - b[0]);

  return el('div', {},
    el('h4', {}, 'Categories the tracker offers'),
    el('p', { class: 'hint panel-hint' },
      `${fmt.plural(cats.length, 'category', 'categories')} from Prowlarr. `
      + 'The number is the tracker-native id you search with.'),
    ordered.map(([group, entries]) => el('div', { class: 'cat-group' },
      el('div', { class: 'group-name' }, NEWZNAB_GROUPS[group] || 'Uncategorised'),
      el('div', { class: 'cat-chips' },
        entries
          .slice()
          .sort((a, b) => a.id - b.id)
          .map((c) => el('span', { class: 'cat-chip', title: `Newznab group ${group || 'none'}` },
            el('span', { class: 'id' }, String(c.id)),
            el('span', {}, c.name)))))));
}

/** What you actually hold: the qBittorrent categories this tracker's
    torrents sit in, and the tags in use within each. */
function usageColumn(usage) {
  if (!usage.length) {
    return el('div', {},
      el('h4', {}, 'Tags in use on your instances'),
      el('p', { class: 'hint' }, 'No torrents are attributed to this tracker yet.'));
  }
  const total = usage.reduce((n, u) => n + u.torrents, 0);

  return el('div', {},
    el('h4', {}, 'Tags in use on your instances'),
    el('p', { class: 'hint panel-hint' },
      `${fmt.plural(total, 'torrent')} across `
      + `${fmt.plural(usage.length, 'qBittorrent category', 'qBittorrent categories')}.`),
    usage.map((u) => el('div', { class: 'usage-row' },
      el('div', { class: 'usage-head' },
        el('span', { class: 'name' }, u.category || '(no category)'),
        el('span', { class: 'meta' },
          el('b', {}, String(u.torrents)), ' · ', fmt.bytes(u.size_bytes))),
      u.tags.length
        ? el('div', { class: 'cat-chips' },
          u.tags.map((t) => el('span', { class: 'cat-chip' },
            el('span', {}, t.tag),
            el('span', { class: 'id' }, String(t.torrents)))))
        : el('div', { class: 'hint' }, 'no tags'))));
}

function policySummary(p) {
  if (!p) return el('span', { class: 'hint' }, 'none');
  const parts = [];
  if (p.min_ratio) parts.push(`ratio ${p.min_ratio}`);
  if (p.min_seed_time) parts.push(`seed ${fmt.duration(p.min_seed_time)}`);
  if (!parts.length) return el('span', { class: 'hint' }, 'none');
  return `${parts.join(p.require_both ? ' and ' : ' or ')}`;
}

async function editPolicy(k) {
  const result = await openDialog({
    title: `Policy for ${k.name}`,
    confirmLabel: 'Save policy',
    hint: 'Most trackers mean "ratio OR seed time", which is the default.',
    build: (body) => {
      const p = k.policy || {};
      const ratio = el('input', { type: 'number', step: '0.01', min: '0', value: p.min_ratio ?? '' });
      const seedHours = el('input', {
        type: 'number', min: '0', step: '1',
        value: p.min_seed_time ? String(Math.round(p.min_seed_time / 3600)) : '',
      });
      const hnrDays = el('input', {
        type: 'number', min: '0', step: '1',
        value: p.hnr_window ? String(Math.round(p.hnr_window / 86400)) : '',
      });
      const target = el('input', { type: 'number', step: '0.01', min: '0', value: p.target_ratio ?? '' });
      const both = el('input', { type: 'checkbox', checked: !!p.require_both });
      const notes = el('textarea', { rows: '3', placeholder: "the tracker's own wording, and a link" });
      notes.value = p.notes || '';

      fill(body,
        el('div', { class: 'field-row' },
          el('label', {}, 'Minimum ratio', ratio),
          el('label', {}, 'Minimum seed time (hours)', seedHours)),
        el('div', { class: 'field-row' },
          el('label', {}, 'Hit-and-run window (days)', hnrDays),
          el('label', {}, 'Target ratio (reporting only)', target)),
        el('label', { class: 'checkbox' }, both,
          el('span', {}, 'This tracker requires BOTH ratio and seed time')),
        el('label', {}, 'Notes', notes),
        el('p', { class: 'hint' },
          'Leave a field blank for "no obligation tracked". Guessing wrong is worse than not guessing.'));

      return () => ({
        min_ratio: numOrNull(ratio.value),
        min_seed_time: seedHours.value ? Math.round(Number(seedHours.value) * 3600) : null,
        hnr_window: hnrDays.value ? Math.round(Number(hnrDays.value) * 86400) : null,
        target_ratio: numOrNull(target.value),
        max_active: null,
        require_both: both.checked,
        notes: notes.value,
      });
    },
  });
  if (!result) return;

  try {
    await api.put(`trackers/${encodeURIComponent(k.slug)}/policy`, result);
    toast('ok', 'Policy saved', 'Risk states are being recomputed.');
    onChanged();
  } catch (err) {
    reportError(err, 'Could not save policy');
  }
}

async function addTracker() {
  const result = await openDialog({
    title: 'Add tracker',
    confirmLabel: 'Add',
    hint: 'For a private tracker Prowlarr does not index.',
    build: (body, { setEnabled }) => {
      const name = el('input', { type: 'text' });
      const site = el('input', { type: 'url', placeholder: 'https://tracker.example' });
      const hosts = el('textarea', { rows: '2', placeholder: 'announce.tracker.example' });
      fill(body,
        el('label', {}, 'Name', name),
        el('label', {}, 'Site URL', site),
        el('label', {}, 'Announce hosts (one per line)', hosts));
      name.addEventListener('input', () => setEnabled(name.value.trim() !== ''));
      setEnabled(false);
      return () => ({
        name: name.value.trim(),
        site_url: site.value.trim(),
        hosts: hosts.value.split('\n').map((h) => h.trim()).filter(Boolean),
      });
    },
  });
  if (!result) return;

  try {
    await api.post('trackers', result);
    toast('ok', 'Tracker added');
    onChanged();
  } catch (err) {
    reportError(err, 'Could not add tracker');
  }
}

export function renderUnattributed(hosts, trackers) {
  const card = $('#unattributed-card');
  card.hidden = hosts.length === 0;
  if (!hosts.length) return;

  fill($('#unattributed-table tbody'), hosts.map((h) => el('tr', {},
    el('td', { class: 'mono' }, h.host),
    el('td', { class: 'num' }, String(h.torrents)),
    el('td', {}, el('button', {
      class: 'small',
      onClick: () => assignHost(h, trackers),
    }, 'Assign to tracker…')))));
}

async function assignHost(host, trackers) {
  const result = await openDialog({
    title: `Assign ${host.host}`,
    confirmLabel: 'Assign',
    hint: `${fmt.plural(host.torrents, 'torrent')} will be re-attributed.`,
    build: (body) => {
      const select = el('select', {}, trackers.map((k) => el('option', { value: k.slug }, k.name)));
      fill(body, el('label', {}, 'Tracker', select));
      return () => ({ slug: select.value });
    },
  });
  if (!result) return;

  const tracker = trackers.find((k) => k.slug === result.slug);
  if (!tracker) return;

  try {
    await api.put(`trackers/${encodeURIComponent(tracker.slug)}`, {
      hosts: [...(tracker.hosts || []), host.host],
    });
    toast('ok', 'Host assigned', `${fmt.plural(host.torrents, 'torrent')} re-attributed.`);
    onChanged();
  } catch (err) {
    reportError(err, 'Could not assign host');
  }
}

// ── Prowlarr ──────────────────────────────────────────────────────────────

export function renderProwlarr(cfg) {
  const status = $('#p-status');
  if (!cfg.configured) {
    status.textContent = 'Not configured.';
    return;
  }
  $('#p-url').value = cfg.base_url || '';
  if (cfg.undecryptable) {
    status.textContent = 'Stored API key cannot be decrypted — re-enter it.';
    return;
  }
  status.textContent = cfg.last_error
    ? `Last sync failed: ${cfg.last_error}`
    : (cfg.last_sync_at ? `Last synced ${fmt.ago(cfg.last_sync_at)}.` : 'Never synced.');
}

async function saveProwlarr(e) {
  e.preventDefault();
  const status = $('#p-status');
  status.textContent = 'Testing…';
  try {
    const res = await api.put('prowlarr', {
      base_url: $('#p-url').value.trim(),
      api_key: $('#p-key').value,
    });
    $('#p-key').value = '';
    status.textContent = `Connected. ${fmt.plural(res.indexers, 'indexer')} available.`;
    toast('ok', 'Prowlarr saved');
    onChanged();
  } catch (err) {
    status.textContent = '';
    reportError(err, 'Could not save Prowlarr');
  }
}

async function syncProwlarr() {
  const status = $('#p-status');
  status.textContent = 'Syncing…';
  try {
    const res = await api.post('prowlarr/sync');
    const failed = res.failed || [];
    const warnings = res.warnings || [];

    status.textContent = failed.length
      ? `Synced ${res.trackers} of ${fmt.plural(res.indexers, 'indexer')} — `
        + `${fmt.plural(failed.length, 'failure')}.`
      : `Synced ${fmt.plural(res.indexers, 'indexer')}, `
        + `${fmt.plural(res.categories, 'category', 'categories')}.`;

    // Name the trackers that did not make it: a count alone leaves the
    // operator guessing which of forty indexers is missing.
    const lines = [
      ...failed.map((f) => `${f.tracker}: ${f.error}`),
      ...warnings,
    ];
    toast(failed.length ? 'warn' : 'ok',
      failed.length ? 'Prowlarr synced with failures' : 'Prowlarr synced',
      `${fmt.plural(res.trackers, 'tracker')} updated, `
      + `${fmt.plural(res.hosts, 'announce host')} recorded.`,
      lines);
    onChanged();
  } catch (err) {
    status.textContent = '';
    reportError(err, 'Sync failed');
  }
}

async function removeProwlarr() {
  const ok = await openDialog({
    title: 'Remove Prowlarr?',
    confirmLabel: 'Remove',
    danger: true,
    build: (body) => {
      fill(body, el('p', {}, 'Trackers keep their policies, hosts and categories. '
        + 'Search becomes unavailable until Prowlarr is configured again.'));
      return () => ({});
    },
  });
  if (!ok) return;
  try {
    await api.del('prowlarr');
    $('#p-url').value = '';
    toast('ok', 'Prowlarr removed');
    onChanged();
  } catch (err) {
    reportError(err, 'Could not remove Prowlarr');
  }
}

// ── Account and audit ─────────────────────────────────────────────────────

async function changePassword(e) {
  e.preventDefault();
  const status = $('#pw-status');
  status.textContent = '';
  try {
    await api.post('auth/password', {
      current: $('#pw-current').value,
      new: $('#pw-new').value,
    });
    status.textContent = 'Changed. Signing out…';
    setTimeout(() => { window.location.href = 'login.html'; }, 1200);
  } catch (err) {
    status.textContent = err.message;
  }
}

export function renderAudit(entries) {
  const tbody = $('#audit-table tbody');
  if (!entries.length) {
    fill(tbody, el('tr', {}, el('td', { colspan: '5', class: 'empty' }, 'Nothing yet.')));
    return;
  }
  fill(tbody, entries.slice(0, 40).map((e) => el('tr', {},
    el('td', { title: fmt.datetime(e.at) }, fmt.ago(e.at)),
    el('td', {}, e.action),
    el('td', { class: 'num' }, String((e.targets || []).length)),
    el('td', {}, el('span', {
      class: `badge ${e.outcome === 'ok' ? 'ok' : e.outcome === 'partial' ? 'warn' : 'danger'}`,
    }, e.outcome)),
    el('td', {}, e.detail || '—'))));
}

function numOrNull(v) {
  if (v === '' || v === null || v === undefined) return null;
  const n = Number(v);
  return Number.isFinite(n) ? n : null;
}
