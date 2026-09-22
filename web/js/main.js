// Entry point: wiring, routing and lifecycle. Everything stateful lives in
// store.js; this module connects it to the DOM and to the stream.

import { $, $$, el, fill, on, setText } from './dom.js';
import { api } from './api.js';
import { store } from './store.js';
import { stream } from './stream.js';
import { fromURL, toURL, bindFilterBar, populateOptions } from './filters.js';
import { TorrentTable, bindSorting, renderSortState } from './table.js';
import * as actions from './actions.js';
import * as detail from './detail.js';
import * as search from './search.js';
import * as settings from './settings.js';
import * as overview from './overview.js';
import * as content from './content.js';
import * as fmt from './format.js';

let table = null;
let renderFilterBar = () => {};
let instances = [];
let trackers = [];

init().catch((err) => {
  actions.reportError(err, 'Could not start');
});

async function init() {
  applyStoredTheme();

  table = new TorrentTable({
    wrap: $('#table-wrap'),
    body: $('#torrent-body'),
    onOpen: (key) => openDetail(key),
    onSelectionChange: () => renderSelection(),
  });

  renderFilterBar = bindFilterBar((filter) => applyFilter(filter));
  bindSorting((field) => toggleSort(field));
  detail.bind();
  search.bind();
  settings.bind(() => refreshReference());
  overview.bind({ onFilter: (patch) => jumpToTorrents(patch) });
  content.bind({ onShowInTable: (patch) => jumpToTorrents(patch) });
  bindChrome();
  bindKeyboard();

  store.subscribe(onStoreChange);
  stream.onState(renderConnection);
  stream.onInstance(() => refreshReference());
  stream.onTracker(() => refreshReference());
  stream.onContent(() => {
    // Only the scan banner needs to move; re-rendering the whole list
    // under the operator would be worse than a slightly stale count.
    if (!$('#view-content').hidden) content.loadScan();
  });

  store.filter = fromURL();
  renderFilterBar(store.filter);
  renderSortState(store.filter.sort || '-added_on');
  showView(store.filter.view || 'overview');

  await refreshReference();
  await store.load(store.filter);
  stream.connect();
  if ((store.filter.view || 'overview') === 'overview') overview.load();

  if (store.filter.open) openDetail(store.filter.open);
  setInterval(() => refreshStats(), 30000);
}

// ── Reference data shared by several views ────────────────────────────────

async function refreshReference() {
  try {
    const [instanceRes, trackerRes] = await Promise.all([
      api.get('instances'),
      api.get('trackers'),
    ]);
    instances = instanceRes.items || [];
    trackers = trackerRes.items || [];

    actions.setInstances(instances);
    search.setInstances(instances);
    search.setTrackers(trackers);
    settings.renderInstances(instances);
    settings.renderTrackers(trackers);
    overview.refresh(instances, trackers);
    content.setTrackers(trackers);

    populateOptions($('#f-instance'), instances, {
      value: (i) => i.id,
      label: (i) => i.name,
      keep: store.filter.instance,
    });
    populateOptions($('#f-tracker'), trackers, {
      value: (k) => k.slug,
      label: (k) => `${k.name} (${k.torrents})`,
      keep: store.filter.tracker,
    });

    await Promise.all([refreshStats(), refreshUnattributed(), refreshAudit()]);
  } catch (err) {
    actions.reportError(err, 'Could not load instances');
  }
}

async function refreshStats() {
  try {
    const res = await api.get('stats', { range: '24h' });
    renderSummary(res.stats);
  } catch {
    // The summary is decoration; a failure here must not break the table.
  }
}

async function refreshUnattributed() {
  try {
    const res = await api.get('trackers/unattributed');
    settings.renderUnattributed(res.items || [], trackers);
  } catch {
    // Non-fatal.
  }
}

async function refreshAudit() {
  try {
    const res = await api.get('audit', { limit: 40 });
    settings.renderAudit(res.items || []);
  } catch {
    // Non-fatal.
  }
}

async function refreshProwlarr() {
  try {
    settings.renderProwlarr(await api.get('prowlarr'));
  } catch {
    // Non-fatal.
  }
}

function renderSummary(stats) {
  if (!stats) return;
  const needsAttention = (stats.by_risk?.at_risk || 0) + (stats.by_risk?.breached || 0);
  fill($('#summary'),
    el('span', {}, el('b', {}, String(stats.torrents)), ' torrents'),
    el('span', {}, el('b', {}, fmt.bytes(stats.size_bytes)), ' on disk'),
    el('span', {}, '↑ ', el('b', {}, fmt.speed(stats.up_speed))),
    el('span', {}, `${stats.instances_up}/${stats.instances} instances up`),
    needsAttention
      ? el('span', {},
        el('a', {
          href: '#',
          onClick: (e) => { e.preventDefault(); jumpToRisk(); },
        }, el('b', { class: 'badge warn' }, `${needsAttention} need attention`)))
      : null);
}

function jumpToRisk() {
  jumpToTorrents({ risk: 'at_risk,breached' });
}

// ── Filtering and sorting ─────────────────────────────────────────────────

async function applyFilter(filter) {
  store.filter = { ...store.filter, ...filter };
  toURL(store.filter);
  try {
    await store.load(store.filter);
    // The stream is reopened only after the matching fetch resolves: a
    // delta for a torrent the store has not heard of is wasted work.
    stream.connect();
  } catch (err) {
    actions.reportError(err, 'Could not load torrents');
  }
}

function toggleSort(field) {
  const current = store.filter.sort || '-added_on';
  const desc = current.startsWith('-');
  const active = desc ? current.slice(1) : current;
  // Speeds and sizes are most useful largest-first on the first click.
  const preferDesc = ['size', 'up_speed', 'dl_speed', 'ratio', 'added_on',
    'uploaded', 'downloaded', 'seeding_time', 'progress'];
  let next;
  if (active === field) next = desc ? field : `-${field}`;
  else next = preferDesc.includes(field) ? `-${field}` : field;

  renderSortState(next);
  applyFilter({ sort: next });
}

// ── Store and connection rendering ────────────────────────────────────────

function onStoreChange(change) {
  switch (change.type) {
    case 'loaded':
    case 'appended':
    case 'structural':
      table.refresh();
      renderSelection();
      renderCount();
      break;
    case 'changed':
      table.update(change.keys);
      break;
    case 'selection':
      table.decorate();
      renderSelection();
      break;
    case 'cursor':
      table.decorate();
      break;
    default:
      break;
  }
}

function renderConnection(state) {
  const node = $('#conn');
  node.dataset.state = state;
  setText(node.querySelector('.conn-label'), state);
  node.title = state === 'live'
    ? 'Receiving live updates'
    : state === 'connecting'
      ? 'Reconnecting to the update stream'
      : 'Not receiving updates — values may be stale';
}

function renderCount() {
  const shown = store.order.length;
  setText($('#table-count'),
    store.total ? `${shown} of ${store.total} shown` : 'No torrents match');
  $('#load-more').hidden = !store.nextCursor;
  $('#torrent-empty').hidden = store.total > 0;
  if (!store.total) {
    fill($('#torrent-empty'),
      instances.length
        ? el('p', {}, 'No torrents match this filter.')
        : el('p', {}, 'No instances configured yet. ',
          el('a', { href: '#', onClick: (e) => { e.preventDefault(); showView('settings'); } },
            'Add one in Settings'), '.'));
  }
}

function renderSelection() {
  const count = store.selection.size;
  const bar = $('#selection-bar');
  bar.hidden = count === 0;
  setText($('#selection-count'), `${fmt.plural(count, 'torrent')} selected`);

  // "All matching" must never quietly mean "the loaded page".
  const allBtn = $('#select-all-matching');
  if (store.total > store.order.length && count === store.order.length && count > 0) {
    allBtn.hidden = false;
    setText(allBtn, `Select all ${store.total} matching`);
  } else {
    allBtn.hidden = true;
  }
  $('#select-page').checked = count > 0 && count >= store.order.length;
  $('#select-page').indeterminate = count > 0 && count < store.order.length;
}

// ── Chrome ────────────────────────────────────────────────────────────────

function bindChrome() {
  for (const btn of $$('.topbar nav button')) {
    on(btn, 'click', () => {
      showView(btn.dataset.view);
      applyFilterQuiet({ view: btn.dataset.view });
    });
  }

  on($('#select-page'), 'change', (e) => store.selectLoaded(e.target.checked));
  on($('#selection-clear'), 'click', () => store.clearSelection());
  on($('#select-all-matching'), 'click', async () => {
    try {
      const targets = await store.allMatchingTargets();
      for (const t of targets) store.selection.add(`${t.instance}:${t.hash}`);
      store.emit({ type: 'selection' });
      actions.toast('ok', 'Selection expanded', `${fmt.plural(targets.length, 'torrent')} selected.`);
    } catch (err) {
      actions.reportError(err, 'Could not expand selection');
    }
  });

  for (const btn of $$('.selection-bar button[data-act]')) {
    on(btn, 'click', () => actions.run(btn.dataset.act, store.targets()));
  }

  on($('#add-btn'), 'click', () => actions.add({
    defaults: { instance: instances.length ? instances[0].id : null },
  }));
  on($('#load-more'), 'click', () => store.loadMore());
  on($('#logout-btn'), 'click', async () => {
    try { await api.post('auth/logout'); } finally { window.location.href = 'login.html'; }
  });
  on($('#theme-toggle'), 'click', toggleTheme);
  on($('#help-btn'), 'click', showHelp);
}

function applyFilterQuiet(patch) {
  store.filter = { ...store.filter, ...patch };
  toURL(store.filter);
}

function showView(view) {
  const views = ['overview', 'torrents', 'trackers', 'content', 'search', 'settings'];
  if (!views.includes(view)) view = 'overview';
  for (const name of views) {
    $(`#view-${name}`).hidden = name !== view;
  }
  for (const btn of $$('.topbar nav button')) {
    if (btn.dataset.view === view) btn.setAttribute('aria-current', 'page');
    else btn.removeAttribute('aria-current');
  }
  // The filter and selection bars belong to the torrent table only.
  $('#filterbar').hidden = view !== 'torrents';
  if (view !== 'torrents') $('#selection-bar').hidden = true;
  if (view === 'settings') refreshProwlarr();
  if (view === 'overview') overview.load();
  if (view === 'content') content.load();
}

/** Jump to the torrent table under a filter, from a dashboard link. */
function jumpToTorrents(patch) {
  const filter = { ...store.filter, view: 'torrents' };
  for (const key of ['risk', 'unregistered', 'cross_seed', 'stale', 'content_key']) delete filter[key];
  Object.assign(filter, patch);
  renderFilterBar(filter);
  showView('torrents');
  applyFilter(filter);
}

function openDetail(key) {
  applyFilterQuiet({ open: key });
  detail.open(key);
}

// ── Keyboard ──────────────────────────────────────────────────────────────

function bindKeyboard() {
  on(document, 'keydown', (e) => {
    const typing = /^(INPUT|TEXTAREA|SELECT)$/.test(document.activeElement?.tagName || '')
      || document.activeElement?.isContentEditable;

    if (e.key === 'Escape') {
      if (detail.isOpen()) { detail.close(); applyFilterQuiet({ open: '' }); }
      return;
    }
    if (typing) return;

    switch (e.key) {
      case '/':
        e.preventDefault();
        $('#f-q').focus();
        $('#f-q').select();
        break;
      case 'j':
      case 'k': {
        e.preventDefault();
        const key = store.moveCursor(e.key === 'j' ? 1 : -1);
        if (key) table.scrollTo(key);
        break;
      }
      case 'x':
        if (store.cursorKey) { e.preventDefault(); store.toggle(store.cursorKey); }
        break;
      case 'Enter':
        if (store.cursorKey) { e.preventDefault(); openDetail(store.cursorKey); }
        break;
      case 'a':
        e.preventDefault();
        actions.add({ defaults: { instance: instances.length ? instances[0].id : null } });
        break;
      case '?':
        e.preventDefault();
        showHelp();
        break;
      default:
        break;
    }
  });
}

function showHelp() {
  actions.openDialog({
    title: 'Keyboard shortcuts',
    confirmLabel: 'Close',
    build: (body) => {
      const rows = [
        ['/', 'Focus search'],
        ['j / k', 'Move the row cursor'],
        ['x', 'Toggle selection of the cursor row'],
        ['Enter', 'Open the detail drawer'],
        ['a', 'Add torrents'],
        ['Esc', 'Close the drawer or a dialog'],
        ['?', 'This list'],
      ];
      fill(body, el('table', { class: 'grid' },
        el('tbody', {}, rows.map(([k, what]) => el('tr', {},
          el('td', {}, el('kbd', {}, k)), el('td', {}, what))))));
      return () => ({});
    },
  });
}

// ── Theme ─────────────────────────────────────────────────────────────────

function applyStoredTheme() {
  try {
    const stored = localStorage.getItem('tm-theme');
    if (stored) document.documentElement.dataset.theme = stored;
  } catch {
    // Private browsing can throw on access; the media query still applies.
  }
}

function toggleTheme() {
  const root = document.documentElement;
  const current = root.dataset.theme
    || (window.matchMedia('(prefers-color-scheme: dark)').matches ? 'dark' : 'light');
  const next = current === 'dark' ? 'light' : 'dark';
  root.dataset.theme = next;
  try { localStorage.setItem('tm-theme', next); } catch { /* ignore */ }
}
