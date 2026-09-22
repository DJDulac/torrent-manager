// The Content view: torrents grouped by the content they carry.
//
// Most groups come from cross-seeding one release to several trackers, so
// the useful question is not "what is here" but "which trackers hold this,
// and which are missing it".
//
// The three tiers the backend distinguishes are shown as three different
// statements, and the middle one matters most: a piece-hash match *proves*
// two torrents hold identical bytes, but a mismatch proves nothing at all —
// a different piece length hashes identical data differently. The UI
// therefore says "verified" or "unverified", never "different".
//
// This is a plain, non-virtualised table on purpose. The torrent table's
// virtualiser assumes every row is exactly --row-height tall; expandable
// group panels would break its scroll height, its transforms and its
// scroll-into-view at once. Groups number in the hundreds, so they do not
// need it.

import { $, el, fill, on } from './dom.js';
import { api } from './api.js';
import * as fmt from './format.js';
import * as detail from './detail.js';
import { openDialog, reportError, toast } from './actions.js';
import { prepare } from './upload.js';

// Which group is open. It comes from the URL — /content/<key> — so a
// group is linkable and Back closes it, rather than being local state the
// address knows nothing about.
let openKey = '';

let onShowInTable = () => {};
let onOpenGroup = () => {};
let filter = { missing: false, q: '', tracker: '' };
let trackers = [];
let nextCursor = '';
let loaded = [];
let lastTotal = 0;

export function bind(handlers = {}) {
  onShowInTable = handlers.onShowInTable || (() => {});
  onOpenGroup = handlers.onOpenGroup || (() => {});

  on($('#content-missing'), 'change', (e) => {
    filter.missing = e.target.checked;
    loadedQuery = null;
    load({ open: openKey });
  });
  on($('#content-tracker'), 'change', (e) => {
    filter.tracker = e.target.value;
    loadedQuery = null;
    load({ open: openKey });
  });

  let typing = null;
  on($('#content-q'), 'input', (e) => {
    clearTimeout(typing);
    const value = e.target.value.trim();
    typing = setTimeout(() => {
      filter.q = value;
      loadedQuery = null;
      load({ open: openKey });
    }, 250);
  });

  on($('#content-more'), 'click', () => load({ append: true, open: openKey }));
  on($('#content-pause'), 'click', togglePause);
}

/** Keep the tracker filter in step with the tracker list. */
export function setTrackers(list) {
  trackers = list || [];
  const select = $('#content-tracker');
  const first = select.querySelector('option');
  select.replaceChildren(first);
  for (const k of trackers) {
    select.appendChild(el('option', { value: k.slug }, k.name));
  }
  select.value = filter.tracker;
}

export async function load({ append = false, open = '' } = {}) {
  openKey = open;
  await Promise.all([loadScan(), loadGroups({ append })]);
}

// ── Scan banner ───────────────────────────────────────────────────────────

let scan = null;

/** Refresh the scan banner. Called on load and on the SSE content event. */
export async function loadScan() {
  try {
    scan = await api.get('content/scan');
    renderScan();
  } catch (err) {
    // The banner is informational; a failure must not blank the view.
    reportError(err, 'Could not read the scan status');
  }
}

function renderScan() {
  const banner = $('#content-scan');
  if (!scan) return;

  const pauseBtn = $('#content-pause');
  pauseBtn.textContent = scan.paused ? 'Resume scan' : 'Pause scan';
  pauseBtn.hidden = !scan.enabled;

  if (!scan.enabled) {
    fill($('#content-scan-text'),
      'The content scan is disabled, so groups will not appear. Set content.enabled in the config.');
    banner.dataset.state = 'off';
    return;
  }
  if (scan.pending === 0) {
    fill($('#content-scan-text'),
      `Every torrent identified — ${fmt.plural(scan.hashes, 'distinct release')} across `
      + `${fmt.plural(scan.torrents, 'torrent')}, ${fmt.plural(scan.groups, 'group')}.`
      + (scan.unsupported ? ` ${scan.unsupported} could not be read.` : ''));
    banner.dataset.state = 'done';
    return;
  }

  const pct = scan.hashes > 0 ? Math.round((scan.scanned / scan.hashes) * 100) : 0;
  const eta = scan.eta_seconds ? `, about ${fmt.duration(scan.eta_seconds)} left` : '';
  fill($('#content-scan-text'),
    el('strong', {}, scan.paused ? 'Scan paused. ' : 'Scanning. '),
    `${scan.scanned} of ${scan.hashes} releases identified (${pct}%)${scan.paused ? '' : eta}. `,
    'The list below is incomplete until this finishes.');
  banner.dataset.state = scan.paused ? 'paused' : 'running';
}

async function togglePause() {
  const next = scan && scan.paused ? 'resume' : 'pause';
  try {
    scan = await api.post(`content/scan/${next}`);
    renderScan();
    toast('ok', next === 'pause' ? 'Scan paused' : 'Scan resumed',
      next === 'pause'
        ? 'It stops within one batch and resumes where it left off.'
        : 'It continues from where it stopped.');
  } catch (err) {
    reportError(err, 'Could not change the scan');
  }
}

// ── Group list ────────────────────────────────────────────────────────────

let loadedQuery = null;

async function loadGroups({ append = false } = {}) {
  try {
    const params = { limit: 100 };
    if (filter.missing) params.missing = 'true';
    if (filter.q) params.q = filter.q;
    if (filter.tracker) params.tracker = filter.tracker;

    // Opening a group re-enters the route, but the list behind it has not
    // changed — re-render from what is already loaded rather than
    // refetching every expand.
    const signature = JSON.stringify(params);
    if (!append && signature === loadedQuery) {
      render(lastTotal);
      return;
    }
    loadedQuery = signature;
    if (append && nextCursor) params.cursor = nextCursor;

    const page = await api.get('content/groups', params);
    lastTotal = page.total;
    loaded = append ? loaded.concat(page.items) : page.items;
    nextCursor = page.next_cursor || '';
    render(page.total);
  } catch (err) {
    reportError(err, 'Could not load content groups');
  }
}

function render(total) {
  const tbody = $('#content-table tbody');
  $('#content-more').hidden = !nextCursor;
  $('#content-count').textContent = total
    ? `${loaded.length} of ${fmt.plural(total, 'group')} shown`
    : '';

  if (!loaded.length) {
    fill(tbody, el('tr', {}, el('td', { colspan: '8', class: 'empty' },
      filter.missing
        ? 'Nothing is missing from a tracker you use.'
        : 'No content is held by more than one torrent yet.')));
    return;
  }

  const rows = [];
  for (const group of loaded) {
    const isOpen = group.key === openKey;
    const panel = el('tr', { hidden: !isOpen },
      el('td', { colspan: '8' }, el('p', { class: 'hint' }, 'Loading…')));

    rows.push(el('tr', {},
      el('td', {}, el('button', {
        class: 'expand-btn',
        'aria-expanded': isOpen ? 'true' : 'false',
        'aria-label': `Members of ${group.sample_name}`,
        onClick: (e) => toggle(e.currentTarget, group),
      }, isOpen ? '▾' : '▸')),
      el('td', {}, el('div', {}, group.sample_name),
        el('div', { class: 'hint mono' }, group.key.slice(0, 12))),
      el('td', { class: 'num' }, fmt.bytes(group.content_size)),
      el('td', { class: 'num' }, String(group.file_count)),
      el('td', { class: 'num' }, `${group.hashes} / ${group.members}`),
      el('td', {}, proofBadge(group)),
      el('td', {}, trackerChips(group.on, true)),
      el('td', {}, group.attribution_pending
        ? el('span', { class: 'hint' }, 'attribution pending')
        : trackerChips(group.missing_from, false))));
    rows.push(panel);

    if (isOpen) loadPanel(group, panel);
  }
  fill(tbody, rows);
}

/** The honest three-way label. Never "different". */
function proofBadge(group) {
  if (group.verified) {
    return el('span', { class: 'chip', dataset: { status: 'good' }, title: 'every copy has the same piece hashes, so the content is provably identical' },
      el('span', { class: 'glyph', 'aria-hidden': 'true' }, '✓'),
      el('span', {}, 'verified'));
  }
  return el('span', {
    class: 'chip', dataset: { status: 'none' },
    title: `${group.variants} different piece-hash sets — usually a different piece length. `
      + 'The layout matches; identity cannot be proven from metadata alone.',
  },
    el('span', { class: 'glyph', 'aria-hidden': 'true' }, '~'),
    el('span', {}, 'layout only'));
}

function trackerChips(list, present) {
  if (!list || !list.length) return el('span', { class: 'hint' }, '—');
  return el('span', { class: 'tag-list' },
    list.map((t) => el('span', {
      class: present ? 'cat-chip present' : 'cat-chip missing',
      title: present ? `${t.name} holds this content` : `${t.name} does not have this content`,
    }, t.name)));
}

// Expanding a group is navigation: it gets its own URL, so it can be
// linked to and Back closes it. The router calls back into load() with
// the key, which is what actually opens the panel.
function toggle(button, group) {
  onOpenGroup(group.key === openKey ? '' : group.key);
}

async function loadPanel(group, panel) {
  const body = panel.querySelector('td');
  try {
    const full = await api.get(`content/groups/${encodeURIComponent(group.key)}`);
    fill(body, renderPanel(full));
  } catch (err) {
    fill(body, el('p', { class: 'error-text' }, `Could not load the group: ${err.message}`));
  }
}

function renderPanel(group) {
  // Members partition by piece digest. Those sharing one are proven
  // identical to each other; one alone in its variant is unproven.
  const variants = new Map();
  for (const m of group.torrents) {
    const key = m.verified ? `v${m.variant}` : `u${m.hash}`;
    if (!variants.has(key)) variants.set(key, { verified: m.verified, members: [] });
    variants.get(key).members.push(m);
  }
  const verified = [...variants.values()].filter((v) => v.verified);
  const unproven = [...variants.values()].filter((v) => !v.verified);

  return el('div', { class: 'group-panel' },
    el('div', {},
      verified.map((v) => el('div', { class: 'variant' },
        el('h4', {}, el('span', { class: 'chip', dataset: { status: 'good' } },
          el('span', { class: 'glyph', 'aria-hidden': 'true' }, '✓'),
          el('span', {}, `Verified identical — ${fmt.plural(v.members.length, 'copy', 'copies')}`))),
        memberTable(v.members))),

      unproven.length
        ? el('div', { class: 'variant' },
          el('h4', {}, el('span', { class: 'chip', dataset: { status: 'none' } },
            el('span', { class: 'glyph', 'aria-hidden': 'true' }, '~'),
            el('span', {}, 'Same layout, not proven identical'))),
          el('p', { class: 'hint' },
            'The file sizes match exactly, but the piece hashes cannot be compared — '
            + 'a different piece length hashes identical data differently. This does '
            + 'not mean the content differs.'),
          memberTable(unproven.flatMap((v) => v.members)))
        : null,

      group.related && group.related.length
        ? el('div', { class: 'variant' },
          el('h4', {}, el('span', { class: 'chip', dataset: { status: 'warning' } },
            el('span', { class: 'glyph', 'aria-hidden': 'true' }, '▲'),
            el('span', {}, 'Related, but not the same content'))),
          el('p', { class: 'hint' },
            'The same overall shape with a different file layout — an extra file, a '
            + 'resized one, a renamed single file. That difference is exactly what '
            + 'gets an upload rejected, so check before treating these as the same.'),
          memberTable(group.related))
        : null),

    el('div', {},
      el('h4', {}, 'Trackers'),
      group.attribution_pending
        ? el('p', { class: 'hint' },
          `${fmt.plural(group.unattributed, 'copy', 'copies')} have not had their announce `
          + 'list fetched yet, so this list is incomplete. It fills in as the poller '
          + 'works through them.')
        : null,
      el('div', { class: 'tracker-lists' },
        el('div', {},
          el('div', { class: 'group-name' }, 'Holds this content'),
          trackerChips(group.on, true)),
        el('div', {},
          el('div', { class: 'group-name' }, 'Missing it'),
          group.missing_from && group.missing_from.length
            ? el('div', { class: 'tag-list' },
              group.missing_from.map((t) => el('button', {
                class: 'small missing-action',
                title: `Prepare an upload of this release to ${t.name}`,
                onClick: () => prepare(group, t),
              }, `Prepare for ${t.name}`)))
            : el('span', { class: 'hint' }, '—'))),

      el('div', { class: 'card-actions' },
        el('button', {
          class: 'small',
          onClick: () => onShowInTable({ content_key: group.key }),
        }, 'Show these in the torrent table'),
        el('button', {
          class: 'small ghost',
          onClick: () => showKeyDetail(group),
        }, 'Why these are grouped'))));
}

function memberTable(members) {
  return el('div', { class: 'table-scroll' },
    el('table', { class: 'grid' },
      el('thead', {}, el('tr', {},
        el('th', {}, 'Instance'), el('th', {}, 'Name'), el('th', {}, 'Tracker'),
        el('th', {}, 'State'), el('th', { class: 'num' }, 'Ratio'), el('th', {}, ''))),
      el('tbody', {}, members.map((m) => el('tr', {},
        el('td', {}, m.instance_name),
        el('td', { class: 'ellipsis', title: m.name }, m.name),
        el('td', {}, m.tracker ? (m.tracker.name || m.tracker.slug) : '—'),
        el('td', {}, fmt.stateLabel(m.state)),
        el('td', { class: 'num' }, fmt.ratio(m.ratio)),
        el('td', {}, el('button', {
          class: 'small ghost',
          onClick: () => detail.open(`${m.instance}:${m.hash}`),
        }, 'Detail')))))));
}

function showKeyDetail(group) {
  openDialog({
    title: 'Why these are grouped',
    confirmLabel: 'Close',
    build: (body) => {
      fill(body,
        el('p', {}, 'Two torrents are grouped when their content files have the same '
          + 'sizes, in any order, whatever the folder above them is called. That is '
          + 'what makes a renamed cross-seed match.'),
        el('p', {}, 'Padding and zero-length files are ignored, because whether a '
          + 'torrent was padded is a choice of whoever made it, not a property of '
          + 'the content.'),
        el('p', {}, 'A group is ', el('b', {}, 'verified'), ' when its copies share '
          + 'piece hashes, which proves the bytes are identical. No file is ever read '
          + 'to establish that — the hashes are already in the .torrent.'),
        el('p', { class: 'hint' },
          'A piece-hash mismatch is not evidence of a difference: piece length and '
          + 'file boundaries have to match too, and across trackers they often do not.'),
        el('dl', { class: 'kv' },
          el('dt', {}, 'Group key'), el('dd', { class: 'mono' }, group.key),
          el('dt', {}, 'Content size'), el('dd', {}, fmt.bytes(group.content_size)),
          el('dt', {}, 'Files'), el('dd', {}, String(group.file_count)),
          el('dt', {}, 'Piece-hash sets'), el('dd', {}, String(group.variants))));
      return () => ({});
    },
  });
}
