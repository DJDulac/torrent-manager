// Settings → Trackers: the list of trackers, and one page per tracker at
// /settings/trackers/<slug> holding everything that describes it — name,
// site and announce hosts, your announce URL, its policy, which library
// subcategories it takes, and its upload rules.
//
// The Trackers page itself only reports; every edit is made here.

import { $, el, fill, on } from './dom.js';
import * as router from './router.js';
import { api } from './api.js';
import * as fmt from './format.js';
import { openDialog, toast, reportError } from './actions.js';
import { policySummary } from './trackers.js';

// A tracker's answer for one subcategory, with what each means for the
// library's WITH / IGNORED / WITHOUT counts.
const STATES = [
  ['unset', 'Unset', 'Not counted, unless the content is already on this tracker'],
  ['allowed', 'Allowed', 'Counted: where the content is not on this tracker, it is WITHOUT'],
  ['ignored', 'Ignored', 'Counted as IGNORED where the content is not on this tracker'],
];

// The fields PUT /trackers/{slug}/upload accepts. The rules are replaced
// as a whole, so every save sends all of them — starting from what was
// loaded, so a form that shows only some of them keeps the rest.
const TEMPLATE_FIELDS = [
  'enabled', 'title_format', 'description', 'source_flag', 'set_private',
  'min_description', 'default_category', 'upload_url', 'rules',
];

let onChanged = () => {};
let trackers = [];
let unattributed = [];
// The slug of the page shown, or '' for the list.
let current = '';

export function bind(handler) {
  onChanged = handler || (() => {});
  on($('#tracker-add'), 'click', addTracker);
}

/** The list comes from the page's shared reference data. */
export function setTrackers(list) {
  trackers = list || [];
  renderList();
}

export function setUnattributed(list) {
  unattributed = list || [];
  renderUnattributed();
}

/** Show the list, or one tracker's page. ``rest`` is what follows
 *  /settings/trackers/ in the URL. */
export function show(rest) {
  current = rest || '';
  $('#tracker-settings-list').hidden = current !== '';
  $('#tracker-settings-page').hidden = current === '';
  if (current) loadPage(current);
}

function pageHref(slug) {
  return router.href('settings', { param: `trackers/${slug}` });
}

// ── The list ──────────────────────────────────────────────────────────────

function renderList() {
  const tbody = $('#tracker-settings-table tbody');
  if (!trackers.length) {
    fill(tbody, el('tr', {}, el('td', { colspan: '5', class: 'empty' },
      'No trackers yet. They appear after a Prowlarr sync, or add one here.')));
    return;
  }
  fill(tbody, trackers.map((k) => el('tr', {},
    el('td', {},
      el('a', { href: pageHref(k.slug), 'data-route': '' }, k.name),
      el('div', { class: 'hint mono' }, k.slug),
      k.prowlarr_synced ? el('span', { class: 'badge muted' }, 'prowlarr') : null),
    el('td', {}, k.hosts && k.hosts.length
      ? el('div', { class: 'cat-chips' }, k.hosts.map((h) => el('span', { class: 'cat-chip mono' }, h)))
      : el('span', { class: 'hint' }, 'none')),
    el('td', {}, policySummary(k.policy)),
    el('td', {}, librarySummary(k)),
    el('td', { class: 'num' }, String(k.torrents)))));
}

function librarySummary(k) {
  if (!k.allowed_subcategories && !k.ignored_subcategories) {
    return el('span', { class: 'hint' }, 'not set');
  }
  return `${k.allowed_subcategories} allowed · ${k.ignored_subcategories} ignored`;
}

function renderUnattributed() {
  const card = $('#unattributed-card');
  card.hidden = unattributed.length === 0;
  if (!unattributed.length) return;

  fill($('#unattributed-table tbody'), unattributed.map((h) => el('tr', {},
    el('td', { class: 'mono' }, h.host),
    el('td', { class: 'num' }, String(h.torrents)),
    el('td', {}, el('button', {
      class: 'small',
      disabled: !trackers.length,
      onClick: () => assignHost(h),
    }, 'Assign to tracker…')))));
}

async function assignHost(host) {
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

  try {
    await api.post(`trackers/${encodeURIComponent(result.slug)}/hosts`, { host: host.host });
    toast('ok', 'Host assigned', `${fmt.plural(host.torrents, 'torrent')} re-attributed.`);
    onChanged();
  } catch (err) {
    reportError(err, 'Could not assign host');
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
    const created = await api.post('trackers', result);
    toast('ok', 'Tracker added');
    onChanged();
    router.navigate('settings', { param: `trackers/${created.slug}` });
  } catch (err) {
    reportError(err, 'Could not add tracker');
  }
}

// ── One tracker ───────────────────────────────────────────────────────────

async function loadPage(slug) {
  const root = $('#tracker-settings-page');
  fill(root, backLink(), el('p', { class: 'hint' }, 'Loading…'));
  const enc = encodeURIComponent(slug);
  let tracker;
  let upload;
  let subs;
  try {
    [tracker, upload, subs] = await Promise.all([
      api.get(`trackers/${enc}`),
      api.get(`trackers/${enc}/upload`),
      api.get(`trackers/${enc}/subcategories`),
    ]);
  } catch (err) {
    if (current !== slug) return;
    fill(root, backLink(), el('div', { class: 'card' }, el('p', { class: 'error-text' },
      err.status === 404 ? `No tracker “${slug}”.` : `Could not load ${slug}: ${err.message}`)));
    return;
  }
  // Moved on while this loaded: the newer page owns the container.
  if (current !== slug) return;

  document.title = `${tracker.name} · Trackers · Settings · Torrent Manager`;
  fill(root,
    backLink(),
    el('div', { class: 'lib-head' },
      el('h1', {}, tracker.name),
      el('span', { class: 'hint mono' }, tracker.slug),
      tracker.prowlarr_synced ? el('span', { class: 'badge muted' }, 'prowlarr') : null),
    identityCard(tracker),
    announceCard(tracker, upload.template),
    policyCard(tracker),
    subcategoriesCard(tracker, subs.items || []),
    uploadCard(tracker, upload.template, upload.defaults));
}

function backLink() {
  return el('div', { class: 'breadcrumb' },
    el('a', { href: router.href('settings', { param: 'trackers' }), 'data-route': '' }, '← All trackers'));
}

function reload() {
  if (current) loadPage(current);
}

// ── Name, site and hosts ──────────────────────────────────────────────────

function identityCard(tracker) {
  const enc = encodeURIComponent(tracker.slug);
  const name = el('input', { type: 'text', value: tracker.name, required: true });
  const site = el('input', { type: 'url', value: tracker.site_url || '', placeholder: 'https://tracker.example' });
  const form = el('form', { class: 'tracker-identity' },
    el('div', { class: 'field-row' },
      el('label', {}, 'Name', name),
      el('label', {}, 'Site URL', site)),
    el('div', { class: 'card-actions' }, el('button', { class: 'primary small', type: 'submit' }, 'Save')));
  on(form, 'submit', async (e) => {
    e.preventDefault();
    try {
      await api.put(`trackers/${enc}`, { name: name.value.trim(), site_url: site.value.trim() });
      toast('ok', 'Tracker saved');
      onChanged();
      reload();
    } catch (err) {
      reportError(err, 'Could not save the tracker');
    }
  });

  const host = el('input', { type: 'text', placeholder: 'announce.tracker.example', 'aria-label': 'Announce host' });
  const addHost = el('form', { class: 'inline-form' }, host,
    el('button', { class: 'small', type: 'submit' }, 'Add host'));
  on(addHost, 'submit', async (e) => {
    e.preventDefault();
    if (!host.value.trim()) return;
    try {
      await api.post(`trackers/${enc}/hosts`, { host: host.value.trim() });
      toast('ok', 'Host added', 'Torrents announcing to it are re-attributed.');
      onChanged();
      reload();
    } catch (err) {
      reportError(err, 'Could not add the host');
    }
  });

  return el('div', { class: 'card' },
    el('h2', {}, 'Tracker'),
    form,
    el('h3', {}, 'Announce hosts'),
    el('p', { class: 'hint' },
      'How torrents are attributed to this tracker. A host belongs to one tracker: adding one '
      + 'here moves it, and every torrent announcing to it follows.'),
    tracker.hosts && tracker.hosts.length
      ? el('ul', { class: 'host-list' }, tracker.hosts.map((h) => el('li', {},
        el('span', { class: 'mono' }, h),
        el('button', {
          class: 'small ghost',
          'aria-label': `Remove ${h}`,
          onClick: () => removeHost(tracker, h),
        }, 'Remove'))))
      : el('p', { class: 'hint' }, 'No hosts: no torrent is attributed to this tracker.'),
    addHost,
    el('div', { class: 'card-actions danger-zone' },
      el('button', { class: 'small danger', onClick: () => deleteTracker(tracker) }, 'Delete tracker')));
}

async function removeHost(tracker, host) {
  try {
    await api.del(`trackers/${encodeURIComponent(tracker.slug)}/hosts/${encodeURIComponent(host)}`);
    toast('ok', 'Host removed');
    onChanged();
    reload();
  } catch (err) {
    reportError(err, 'Could not remove the host');
  }
}

async function deleteTracker(tracker) {
  const ok = await openDialog({
    title: `Delete ${tracker.name}?`,
    confirmLabel: 'Delete',
    danger: true,
    build: (body) => {
      fill(body, el('p', {},
        `Its policy, upload rules and library answers go with it. The ${fmt.plural(tracker.torrents, 'torrent')} `
        + 'attributed to it stay, unattributed.'));
      return () => ({});
    },
  });
  if (!ok) return;
  try {
    await api.del(`trackers/${encodeURIComponent(tracker.slug)}`);
    toast('ok', 'Tracker deleted');
    onChanged();
    router.navigate('settings', { param: 'trackers' });
  } catch (err) {
    reportError(err, 'Could not delete the tracker');
  }
}

// ── Announce URL ──────────────────────────────────────────────────────────

function templateBody(template, changes) {
  const body = {};
  for (const key of TEMPLATE_FIELDS) {
    if (template[key] !== undefined) body[key] = template[key];
  }
  // Blank keeps the stored announce URL.
  return { ...body, announce_url: '', ...changes };
}

function announceCard(tracker, template) {
  const enc = encodeURIComponent(tracker.slug);
  const url = el('input', {
    type: 'password',
    autocomplete: 'off',
    placeholder: template.announce_set ? 'stored — type a new one to replace it' : 'https://tracker.example/PASSKEY/announce',
    'aria-label': 'Announce URL',
  });
  const form = el('form', {},
    el('label', {}, 'Your announce URL', url),
    el('div', { class: 'card-actions' },
      el('button', { class: 'primary small', type: 'submit' }, 'Save'),
      template.announce_set
        ? el('button', { class: 'small ghost', type: 'button', onClick: clear }, 'Clear stored URL')
        : null));
  on(form, 'submit', async (e) => {
    e.preventDefault();
    if (!url.value.trim()) return;
    try {
      await api.put(`trackers/${enc}/upload`, templateBody(template, { announce_url: url.value.trim() }));
      toast('ok', 'Announce URL saved');
      reload();
    } catch (err) {
      reportError(err, 'Could not save the announce URL');
    }
  });

  async function clear() {
    try {
      await api.del(`trackers/${enc}/upload/announce`);
      toast('ok', 'Announce URL cleared');
      reload();
    } catch (err) {
      reportError(err, 'Could not clear it');
    }
  }

  return el('div', { class: 'card' },
    el('h2', {}, 'Announce URL ',
      template.announce_set
        ? el('span', { class: 'badge ok' }, 'stored')
        : el('span', { class: 'badge muted' }, 'none')),
    template.undecryptable
      ? el('p', { class: 'error-text' }, 'The stored URL cannot be decrypted — enter it again.')
      : null,
    el('p', { class: 'hint' },
      'Written into the torrents prepared for this tracker. Optional: most trackers write their '
      + 'own in on upload. It carries your passkey, so it is encrypted at rest and never sent '
      + 'back to this page.'),
    form);
}

// ── Policy ────────────────────────────────────────────────────────────────

function policyCard(tracker) {
  const p = tracker.policy || {};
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

  const form = el('form', {},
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
      'Leave a field blank for "no obligation tracked". Guessing wrong is worse than not guessing. '
      + 'Most trackers mean "ratio OR seed time", which is the default.'),
    el('div', { class: 'card-actions' }, el('button', { class: 'primary small', type: 'submit' }, 'Save policy')));
  on(form, 'submit', async (e) => {
    e.preventDefault();
    try {
      await api.put(`trackers/${encodeURIComponent(tracker.slug)}/policy`, {
        min_ratio: numOrNull(ratio.value),
        min_seed_time: seedHours.value ? Math.round(Number(seedHours.value) * 3600) : null,
        hnr_window: hnrDays.value ? Math.round(Number(hnrDays.value) * 86400) : null,
        target_ratio: numOrNull(target.value),
        max_active: null,
        require_both: both.checked,
        notes: notes.value,
      });
      toast('ok', 'Policy saved', 'Risk states are being recomputed.');
      onChanged();
    } catch (err) {
      reportError(err, 'Could not save policy');
    }
  });

  return el('div', { class: 'card' },
    el('h2', {}, 'Policy'),
    el('p', { class: 'hint' }, 'Currently: ', policySummary(tracker.policy)),
    form);
}

function numOrNull(v) {
  if (v === '' || v === null || v === undefined) return null;
  const n = Number(v);
  return Number.isFinite(n) ? n : null;
}

// ── Library subcategories ─────────────────────────────────────────────────

function subcategoriesCard(tracker, subs) {
  const enc = encodeURIComponent(tracker.slug);
  const summary = el('p', { class: 'hint', 'aria-live': 'polite' });
  // Subcategory id → its radios, so a save can put every row right.
  const radios = new Map();

  const showSummary = () => {
    const n = { unset: 0, allowed: 0, ignored: 0 };
    for (const s of subs) n[s.state] = (n[s.state] || 0) + 1;
    summary.textContent = `${n.allowed} allowed · ${n.ignored} ignored · ${n.unset} unset`;
  };

  const apply = (updated) => {
    subs = updated;
    for (const s of subs) {
      for (const radio of radios.get(s.id) || []) radio.checked = radio.value === s.state;
    }
    showSummary();
  };

  const save = async (states) => {
    try {
      const res = await api.put(`trackers/${enc}/subcategories`, { states });
      apply(res.items || []);
      onChanged();
    } catch (err) {
      // Put the radios back to what the server holds.
      apply(subs);
      reportError(err, 'Could not save');
    }
  };

  const groups = new Map();
  for (const s of subs) {
    if (!groups.has(s.category)) groups.set(s.category, []);
    groups.get(s.category).push(s);
  }

  const sections = [...groups.entries()].map(([category, children]) => el('section', { class: 'ts-group' },
    el('div', { class: 'ts-group-head' },
      el('h3', {}, category),
      el('span', { class: 'ts-bulk' },
        el('span', { class: 'hint' }, 'All:'),
        STATES.map(([value, label]) => el('button', {
          class: 'small ghost',
          type: 'button',
          title: `Set every subcategory of ${category} to ${label.toLowerCase()}`,
          onClick: () => save(Object.fromEntries(children.map((c) => [c.id, value]))),
        }, label)))),
    el('div', { class: 'ts-rows' }, children.map((s) => {
      const inputs = STATES.map(([value]) => el('input', {
        type: 'radio',
        name: `ts-${s.id}`,
        value,
        checked: s.state === value,
      }));
      radios.set(s.id, inputs);
      const group = el('div', { class: 'segmented', role: 'radiogroup', 'aria-label': `${category} / ${s.name}` },
        STATES.map(([value, label, title], i) => el('label', { title, 'data-value': value },
          inputs[i], el('span', {}, label))));
      on(group, 'change', (e) => save({ [s.id]: e.target.value }));
      return el('div', { class: 'ts-row', 'data-path': s.path },
        el('span', {}, s.name, ' ', el('span', { class: 'hint mono' }, s.kind)),
        group);
    }))));

  showSummary();
  return el('div', { class: 'card', id: 'tracker-subcategories' },
    el('h2', {}, 'Library subcategories'),
    el('p', { class: 'hint' },
      'What this tracker takes, for the library\'s WITH / IGNORED / WITHOUT counts. '
      + 'Allowed: where content is not on this tracker, it counts as without it — somewhere to '
      + 'upload. Ignored: it counts as ignored. Unset: not counted at all, unless the content is '
      + 'already there. A title can override this, from its own page.'),
    summary,
    subs.length
      ? sections
      : el('p', { class: 'hint' }, 'No subcategories yet: add some in ',
        el('a', { href: router.href('settings', { param: 'library' }), 'data-route': '' }, 'Library categories'), '.'));
}

// ── Upload rules ──────────────────────────────────────────────────────────

function uploadCard(tracker, template, defaults) {
  const enabled = el('input', { type: 'checkbox', checked: template.enabled });
  const sourceFlag = el('input', { type: 'text', value: template.source_flag || '', placeholder: 'e.g. EXAMPLE' });
  const setPrivate = el('input', { type: 'checkbox', checked: template.set_private });
  const uploadURL = el('input', { type: 'url', value: template.upload_url || '' });
  const minDescription = el('input', { type: 'number', min: '0', value: String(template.min_description || 0) });
  const titleFormat = el('textarea', { rows: '2', placeholder: defaults.title_format });
  titleFormat.value = template.title_format || '';
  const description = el('textarea', { rows: '10', placeholder: 'leave blank for the built-in default' });
  description.value = template.description || '';
  const rules = el('textarea', { rows: '3',
    placeholder: "the tracker's own wording, so it is in front of you at upload time" });
  rules.value = template.rules || '';

  const form = el('form', {},
    el('label', { class: 'checkbox' }, enabled, el('span', {}, 'Offer uploads to this tracker')),
    el('div', { class: 'field-row' },
      el('label', {}, 'Source flag', sourceFlag),
      el('label', {}, 'Minimum description length', minDescription)),
    el('p', { class: 'hint' },
      'The source flag goes inside the torrent, so setting it changes the infohash — '
      + 'which is exactly what trackers that require a unique hash want.'),
    el('label', { class: 'checkbox' }, setPrivate, el('span', {}, 'Mark the torrent private')),
    el('label', {}, 'Upload form URL', uploadURL),
    el('label', {}, 'Title template', titleFormat),
    el('label', {}, 'Description template (BBCode)', description),
    el('p', { class: 'hint' },
      'Jinja syntax. Variables: ',
      el('code', {}, '{{ name }} {{ title }} {{ size_human }} {{ file_count }} {{ more_files }} '
        + '{{ mediainfo }} {{ nfo }} {{ screenshots }} {{ notes }} {{ category }} '
        + '{{ tracker.name }} {{ source }} {{ private }} {{ piece_length }}'),
      ', and ', el('code', {}, '{% for f in files %}{{ f.name }} {{ f.size_human }}{% endfor %}'),
      '. Filters: ', el('code', {}, 'bytes upper lower trim'), ', and Jinja\'s own such as ',
      el('code', {}, 'join'), '.'),
    el('label', {}, 'Tracker rules, for your own reference', rules),
    el('div', { class: 'card-actions' }, el('button', { class: 'primary small', type: 'submit' }, 'Save rules')));
  on(form, 'submit', async (e) => {
    e.preventDefault();
    try {
      await api.put(`trackers/${encodeURIComponent(tracker.slug)}/upload`, templateBody(template, {
        enabled: enabled.checked,
        source_flag: sourceFlag.value.trim(),
        set_private: setPrivate.checked,
        upload_url: uploadURL.value.trim(),
        min_description: Number(minDescription.value) || 0,
        title_format: titleFormat.value,
        description: description.value,
        rules: rules.value,
      }));
      toast('ok', 'Upload rules saved');
      reload();
    } catch (err) {
      reportError(err, 'Could not save the rules');
    }
  });

  return el('div', { class: 'card' },
    el('h2', {}, 'Upload rules'),
    el('p', { class: 'hint' }, 'These describe the tracker, not an account on it.'),
    form);
}
