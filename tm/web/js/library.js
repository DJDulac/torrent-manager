// The library: content organised the way a tracker organises it.
//
//   /library                         the categories, with what each holds
//   /library/<category>[/<sub>]      the works in them, one row per title
//   /library/work/<id>               one work: trackers, seasons, releases
//   /library/unsorted                held releases not filed yet
//
// Every row carries a PRESENT/IGNORED/MISSING count over the trackers that
// count — see docs/library.md. The three always add up to the same total,
// because each tracker is in exactly one of them.

import { $, el, fill } from './dom.js';
import { api } from './api.js';
import * as fmt from './format.js';
import * as router from './router.js';
import { openDialog, toast, reportError } from './actions.js';

const SORTS = [
  ['title', 'Title'],
  ['-size', 'Largest'],
  ['-releases', 'Most releases'],
  ['-recent', 'Recently changed'],
  ['-year', 'Newest year'],
  ['year', 'Oldest year'],
];

let trackers = [];
let instances = [];
let tree = [];
// Bumped by every load, so a slow response for a page the reader has
// already left does not paint over the page they are on.
let generation = 0;

export function setTrackers(list) { trackers = list || []; }
export function setInstances(list) { instances = list || []; }

const root = () => $('#library-root');

function link(param, text, attrs = {}) {
  return el('a', { href: router.href('library', { param }), 'data-route': true, ...attrs }, text);
}

function go(param, query = null, replace = false) {
  router.navigate('library', { param, query, replace });
}

/** Render whatever the URL says. */
export async function load(param, query) {
  const mine = ++generation;
  try {
    const cats = await api.get('library/categories');
    if (mine !== generation) return;
    tree = cats.items || [];
    if (!param) await renderHome(mine);
    else if (param === 'unsorted') await renderUnsorted(mine, query);
    else if (param.startsWith('work/')) await renderWork(mine, Number(param.slice(5)));
    else await renderList(mine, param, query);
  } catch (err) {
    if (mine === generation) reportError(err, 'Could not load the library');
  }
}

function findCategory(path) {
  for (const top of tree) {
    if (top.path === path) return { top, sub: null };
    for (const child of top.children) if (child.path === path) return { top, sub: child };
  }
  return null;
}

function subcategories(kind = '') {
  return tree.flatMap((top) => top.children
    .filter((c) => !kind || c.kind === kind)
    .map((c) => ({ ...c, label: `${top.name} › ${c.name}` })));
}

function breadcrumb(...parts) {
  const out = [link('', 'Library')];
  for (const [param, text] of parts) out.push(' › ', param === null ? text : link(param, text));
  return el('nav', { class: 'breadcrumb', 'aria-label': 'Breadcrumb' }, out);
}

// ── The PRESENT / IGNORED / MISSING badge ─────────────────────────────────

function counts(c, { label = true } = {}) {
  if (!c) return el('span', { class: 'hint' }, '—');
  const title = `${fmt.plural(c.present, 'tracker')} with it · ${c.ignored} ignored · `
    + `${c.missing} without it`;
  // The visually hidden text is what a screen reader announces; an
  // aria-label on a plain span is ignored by most of them.
  return el('span', { class: 'tcount', title },
    el('b', { class: 'present' }, String(c.present)), '/',
    el('span', { class: 'ignored' }, String(c.ignored)), '/',
    el('span', { class: c.missing ? 'missing' : 'none' }, String(c.missing)),
    label ? el('span', { class: 'visually-hidden' }, ` — ${title}`) : null);
}

// ── Home ──────────────────────────────────────────────────────────────────

async function renderHome(mine) {
  const unsorted = await api.get('library/unsorted', { limit: 1 });
  if (mine !== generation) return;

  const blocks = tree.map((top) => el('section', { class: 'card lib-category' },
    el('h2', {}, link(top.path, top.name), ' ', el('span', { class: 'hint' }, `${top.works}`)),
    top.children.length
      ? el('ul', { class: 'lib-subs' }, top.children.map((c) => el('li', {},
        link(c.path, c.name), ' ', el('span', { class: 'hint' }, String(c.works)))))
      : el('p', { class: 'hint' }, 'No subcategories yet.')));

  fill(root(),
    el('div', { class: 'lib-head' },
      el('h1', {}, 'Library'),
      el('span', { class: 'hint' }, 'Categories are managed in Settings.')),
    unsorted.total
      ? el('div', { class: 'card lib-unsorted' },
        el('p', {}, el('b', {}, fmt.plural(unsorted.total, 'release')),
          ' on your instances are not filed yet. '),
        link('unsorted', 'File them →', { class: 'button-link' }))
      : null,
    el('div', { class: 'lib-grid' }, blocks));
  document.title = 'Library · Torrent Manager';
}

// ── A list of works ───────────────────────────────────────────────────────

async function renderList(mine, path, query) {
  const found = findCategory(path);
  if (!found) {
    fill(root(), breadcrumb(), el('p', { class: 'empty' }, `No category "${path}".`));
    return;
  }
  const { top, sub } = found;
  const q = query.get('q') || '';
  const sort = query.get('sort') || 'title';

  const search = el('input', {
    class: 'search', type: 'search', placeholder: 'Search titles and release names…',
    'aria-label': 'Search', value: q, autocomplete: 'off',
  });
  let timer = null;
  search.addEventListener('input', () => {
    clearTimeout(timer);
    timer = setTimeout(() => go(path, queryOf({ q: search.value, sort }), true), 250);
  });
  const sortSelect = el('select', { 'aria-label': 'Sort' },
    SORTS.map(([value, label]) => el('option', { value, selected: value === sort }, label)));
  sortSelect.addEventListener('change', () => go(path, queryOf({ q, sort: sortSelect.value }), true));

  const tbody = el('tbody');
  const more = el('button', { class: 'small', hidden: true }, 'Load more');
  const total = el('span', { class: 'hint' });

  fill(root(),
    sub ? breadcrumb([top.path, top.name], [null, sub.name]) : breadcrumb([null, top.name]),
    el('div', { class: 'lib-head' },
      el('h1', {}, sub ? sub.name : top.name),
      sub ? el('span', { class: 'badge muted' }, sub.kind) : null),
    !sub && top.children.length
      ? el('div', { class: 'cat-chips lib-subnav' }, top.children.map((c) =>
        link(c.path, `${c.name} (${c.works})`, { class: 'cat-chip' })))
      : null,
    el('div', { class: 'card' },
      el('div', { class: 'viz-filters' }, search, sortSelect),
      el('div', { class: 'table-scroll' }, el('table', { class: 'grid lib-works' },
        el('thead', {}, el('tr', {},
          el('th', {}, 'Title'),
          el('th', { class: 'num' }, 'Size'),
          el('th', { class: 'num' }, 'Files'),
          el('th', { class: 'num' }, 'Releases'),
          el('th', { class: 'num', title: 'Trackers with it / ignored / without it' },
            'With / ign. / without'))),
        tbody)),
      el('div', { class: 'card-actions' }, more, total)));
  document.title = `${sub ? sub.name : top.name} · Library · Torrent Manager`;
  if (q) search.focus();

  let cursor = '';
  const page = async () => {
    const res = await api.get('library/works', { category: path, q, sort, cursor, limit: 100 });
    if (mine !== generation) return;
    const rows = (res.items || []).map((w) => workRow(w, !sub));
    if (!cursor && !rows.length) {
      fill(tbody, el('tr', {}, el('td', { colspan: '5', class: 'empty' },
        q ? 'Nothing matches.' : 'Nothing filed here yet.')));
    } else {
      tbody.append(...rows);
    }
    cursor = res.next_cursor || '';
    more.hidden = !cursor;
    total.textContent = fmt.plural(res.total, 'title');
  };
  more.addEventListener('click', () => page().catch((err) => reportError(err, 'Could not load more')));
  await page();
}

function queryOf(values) {
  const out = new URLSearchParams();
  for (const [k, v] of Object.entries(values)) if (v && !(k === 'sort' && v === 'title')) out.set(k, v);
  return out;
}

function workRow(w, showSub) {
  const detail = [];
  if (showSub) detail.push(w.subcategory_name);
  if (w.kind === 'series' && (w.seasons || w.episodes)) {
    detail.push([w.seasons ? fmt.plural(w.seasons, 'season') : '',
      w.episodes ? fmt.plural(w.episodes, 'episode') : ''].filter(Boolean).join(' · '));
  }
  if (w.kind === 'book' && w.episodes) detail.push(fmt.plural(w.episodes, 'volume'));
  if (!w.held) detail.push('not on your instances');
  return el('tr', {},
    el('td', {},
      link(`work/${w.id}`, w.year ? `${w.title} (${w.year})` : w.title),
      detail.length ? el('div', { class: 'hint' }, detail.join(' · ')) : null),
    el('td', { class: 'num' }, w.size ? fmt.bytes(w.size) : '—'),
    el('td', { class: 'num' }, w.file_count ? String(w.file_count) : '—'),
    el('td', { class: 'num' }, String(w.releases)),
    el('td', { class: 'num' }, counts(w.trackers)));
}

// ── One work ──────────────────────────────────────────────────────────────

async function renderWork(mine, id) {
  const detail = await api.get(`library/works/${id}`);
  if (mine !== generation) return;
  const w = detail.work;
  const found = findCategory(w.path);
  const crumbs = found
    ? [[found.top.path, found.top.name], [w.path, w.subcategory_name], [null, w.title]]
    : [[null, w.title]];

  const described = ['movie', 'series'].includes(w.kind);
  const poster = described && detail.tmdb_state === 'matched'
    ? el('img', {
      class: 'lib-poster',
      alt: '',
      src: router.resolve(`api/v1/library/works/${w.id}/poster`).pathname,
      onError: (e) => e.target.remove(),
    })
    : null;

  fill(root(),
    breadcrumb(...crumbs),
    el('div', { class: 'lib-hero' },
      poster,
      el('div', {},
        el('div', { class: 'lib-head' },
          el('h1', {}, w.year ? `${w.title} (${w.year})` : w.title),
          counts(w.trackers),
          w.locked ? el('span', { class: 'badge muted', title: 'Edited by hand: never re-derived from release names' }, 'edited') : null),
        detail.overview ? el('p', { class: 'lib-overview' }, detail.overview) : null)),
    described ? tmdbCard(w, detail) : null,
    el('div', { class: 'card-actions lib-actions' },
      el('button', { class: 'small', onClick: () => renameWork(w) }, 'Rename'),
      el('button', { class: 'small', onClick: () => moveWork(w) }, 'Move'),
      el('button', { class: 'small', onClick: () => mergeInto(w) }, 'Merge another title into this')),
    trackerCard(w, detail.trackers),
    detail.groups.length ? positionsCard(w, detail) : null,
    releasesCard(w, detail.releases));
  document.title = `${w.title} · Library · Torrent Manager`;
}

// What each state reads as, and why a tracker is in it.
const TRACKER_STATE = {
  present: ['ok', 'has it'],
  missing: ['warn', 'without it'],
  ignored: ['muted', 'ignored'],
  unset: ['muted', 'not counted'],
};
const TRACKER_VIA = {
  held: 'held',
  imported: 'imported',
  tracker: 'set on the tracker',
  work: 'set for this title',
};

function trackerCard(w, states) {
  return el('div', { class: 'card' },
    el('h2', {}, 'Trackers'),
    el('p', { class: 'hint' },
      'Held means one of your instances seeds it; imported presence comes from the Sharewood '
      + 'catalogue and is dated. Whether a tracker takes this subcategory is set on the tracker, '
      + 'in ', el('a', { href: router.href('settings', { param: 'trackers' }), 'data-route': '' }, 'Settings → Trackers'),
      '. A tracker with no answer is not counted. An override applies to this title only.'),
    states.length
      ? el('div', { class: 'table-scroll' }, el('table', { class: 'grid' },
        el('thead', {}, el('tr', {}, el('th', {}, 'Tracker'), el('th', {}, 'State'), el('th', {}, 'For this title'))),
        el('tbody', {}, states.map((t) => {
          const select = el('select', { 'aria-label': `Override for ${t.name}` },
            el('option', { value: '', selected: t.override === null }, 'As the tracker says'),
            el('option', { value: 'ignore', selected: t.override === true }, 'Ignore'),
            el('option', { value: 'count', selected: t.override === false }, 'Count it'));
          select.addEventListener('change', () => setOverride(w, t.slug, select.value));
          const [tone, label] = TRACKER_STATE[t.state] || ['muted', t.state];
          return el('tr', { 'data-state': t.state },
            el('td', {}, el('a', {
              href: router.href('settings', { param: `trackers/${t.slug}` }), 'data-route': '',
            }, t.name)),
            el('td', {},
              el('span', { class: `badge ${tone}` }, label),
              t.via ? el('span', { class: 'hint' }, ` ${TRACKER_VIA[t.via] || t.via}`) : null,
              t.seen_at ? el('span', { class: 'hint' }, `, as of ${fmt.datetime(t.seen_at)}`) : null,
              t.url ? [' ', el('a', { href: t.url, target: '_blank', rel: 'noreferrer noopener' }, 'page')] : null),
            el('td', {}, select));
        }))))
      : el('p', { class: 'hint' }, 'No trackers yet.'));
}

function positionsCard(w, detail) {
  const byId = new Map(detail.releases.map((r) => [r.id, r]));
  return el('div', { class: 'card' },
    el('h2', {}, w.kind === 'series' ? 'Seasons and episodes' : 'Volumes'),
    detail.groups.map((g) => el('section', { class: 'lib-season' },
      el('h3', {}, g.label, ' ', counts(g.trackers)),
      el('div', { class: 'table-scroll' }, el('table', { class: 'grid' }, el('tbody', {}, g.entries.map((e) => el('tr', {},
        el('td', { class: 'mono' }, e.label),
        el('td', {}, e.releases.map((rid) => el('div', { class: 'hint' }, byId.get(rid)?.name || `#${rid}`))),
        el('td', { class: 'num' }, counts(e.trackers))))))))));
}

function releasesCard(w, releases) {
  return el('div', { class: 'card' },
    el('h2', {}, 'Releases'),
    el('div', { class: 'table-scroll' }, el('table', { class: 'grid' },
      el('thead', {}, el('tr', {},
        el('th', {}, 'Release'), el('th', { class: 'num' }, 'Size'), el('th', { class: 'num' }, 'Files'),
        el('th', {}, 'On your instances'), el('th', { class: 'num' }, 'Trackers'), el('th', {}))),
      el('tbody', {}, releases.map((r) => el('tr', {},
        el('td', {},
          el('div', { class: 'mono' }, r.name),
          el('div', { class: 'hint' },
            placement(r),
            r.texts.map((kind) => [' · ', el('a', {
              href: '#', onClick: (e) => { e.preventDefault(); showText(r, kind); },
            }, TEXT_LABELS[kind] || kind)]))),
        el('td', { class: 'num' }, r.size ? fmt.bytes(r.size) : '—'),
        el('td', { class: 'num' }, r.file_count ? String(r.file_count) : '—'),
        el('td', {}, heldCopies(r)),
        el('td', { class: 'num' }, counts(r.trackers)),
        el('td', { class: 'actions' },
          el('button', { class: 'small', onClick: () => moveRelease(w, r) }, 'Move'),
          ' ',
          el('button', { class: 'small', onClick: () => unsort([r.id], w) }, 'Unsort'))))))));
}

const TEXT_LABELS = { sharewood: 'Sharewood description', lacale: 'La Cale description', nfo: 'NFO' };

function placement(r) {
  const labels = { manual: 'filed by hand', legacy: 'filed by the import', qbit: 'filed by its qBittorrent category' };
  return labels[r.placed_by] || '';
}

function heldCopies(r) {
  if (!r.held.length) return el('span', { class: 'hint' }, 'not held');
  return el('div', {},
    r.held.map((c) => el('div', { class: 'hint' },
      `${c.instance_name} · ${trackerName(c.tracker)} · `,
      el('span', { class: 'mono' }, c.category || 'no category'))),
    r.qbit_mismatch
      ? el('div', {}, el('span', {
        class: 'badge warn',
        title: 'A copy\'s qBittorrent category is not one of this subcategory\'s names',
      }, 'category differs'))
      : null);
}

function trackerName(slug) {
  if (!slug) return 'unattributed';
  return trackers.find((t) => t.slug === slug)?.name || slug;
}

async function showText(release, kind) {
  try {
    const { body } = await api.get(`library/releases/${release.id}/texts/${kind}`);
    await openDialog({
      title: `${TEXT_LABELS[kind] || kind} — ${release.name}`,
      confirmLabel: 'Close',
      build: (dialogBody) => {
        fill(dialogBody, el('pre', { class: 'lib-text' }, body));
        return () => ({});
      },
    });
  } catch (err) {
    reportError(err, 'Could not load the text');
  }
}

// ── TMDB ──────────────────────────────────────────────────────────────────

function tmdbCard(w, detail) {
  const kindPath = detail.tmdb_type === 'tv' ? 'tv' : 'movie';
  const body = el('div', {});
  const card = el('div', { class: 'card lib-tmdb' }, el('h2', {}, 'TMDB'), body);

  if (detail.tmdb_state === 'matched') {
    fill(body, el('p', {},
      'Matched to ',
      el('a', { href: `https://www.themoviedb.org/${kindPath}/${detail.tmdb_id}`, target: '_blank', rel: 'noreferrer noopener' },
        `${kindPath} ${detail.tmdb_id}`),
      '. ',
      el('button', { class: 'small', onClick: () => resetTmdb(w) }, 'Wrong? Look it up again')));
    return card;
  }

  const results = el('div', { class: 'lib-candidates' });
  const query = el('input', { type: 'search', value: w.title, 'aria-label': 'Search TMDB' });
  const year = el('input', { type: 'number', min: '0', step: '1', value: w.year || '', 'aria-label': 'Year', class: 'lib-year' });
  const search = async () => {
    try {
      const res = await api.post(`library/works/${w.id}/tmdb/search`, { query: query.value, year: Number(year.value) || 0 });
      showCandidates(w, results, res.items || []);
    } catch (err) {
      reportError(err, 'Could not search TMDB');
    }
  };
  const form = el('form', { class: 'viz-filters', onSubmit: (e) => { e.preventDefault(); search(); } },
    query, year, el('button', { class: 'small', type: 'submit' }, 'Search'));

  const lead = {
    ambiguous: 'The automatic lookup found possible matches but none it was sure of. Pick the right one, or search.',
    none: 'The automatic lookup found nothing. Search under another title, perhaps the original one.',
  }[detail.tmdb_state] || 'Not looked up yet. It happens in the background once a TMDB key is set in Settings; you can also search now.';
  fill(body, el('p', { class: 'hint' }, lead), form, results);
  if (detail.tmdb_state === 'ambiguous') {
    api.get(`library/works/${w.id}/tmdb`)
      .then((res) => showCandidates(w, results, res.items || []))
      .catch((err) => reportError(err, 'Could not load the candidates'));
  }
  return card;
}

function showCandidates(w, box, candidates) {
  if (!candidates.length) {
    fill(box, el('p', { class: 'hint' }, 'Nothing found.'));
    return;
  }
  fill(box, candidates.map((c) => el('div', { class: 'lib-candidate' },
    el('div', {},
      el('b', {}, c.year ? `${c.title} (${c.year})` : c.title),
      el('span', { class: 'hint' }, ` · ${c.tmdb_type} ${c.tmdb_id}`),
      c.overview ? el('p', { class: 'hint' }, c.overview.length > 240 ? `${c.overview.slice(0, 240)}…` : c.overview) : null),
    el('button', { class: 'small primary', onClick: () => pickTmdb(w, c) }, 'This one'))));
}

async function pickTmdb(w, c) {
  try {
    await api.post(`library/works/${w.id}/tmdb`, { tmdb_id: c.tmdb_id, tmdb_type: c.tmdb_type });
    toast('ok', `Matched to ${c.title}`);
    await refreshWork(w.id);
  } catch (err) {
    reportError(err, 'Could not apply the match');
  }
}

async function resetTmdb(w) {
  try {
    await api.del(`library/works/${w.id}/tmdb`);
    toast('ok', 'It will be looked up again');
    await refreshWork(w.id);
  } catch (err) {
    reportError(err, 'Could not reset the match');
  }
}

// ── Editing a work ────────────────────────────────────────────────────────

async function refreshWork(id) { await load(`work/${id}`, new URLSearchParams()); }

async function renameWork(w) {
  const result = await openDialog({
    title: `Rename ${w.title}`,
    confirmLabel: 'Rename',
    hint: 'Releases still parsed to the old title keep landing here.',
    build: (body, { setEnabled }) => {
      const title = el('input', { type: 'text', value: w.title });
      const year = el('input', { type: 'number', min: '0', step: '1', value: w.year || '' });
      fill(body, el('label', {}, 'Title', title), el('label', {}, 'Year', year));
      title.addEventListener('input', () => setEnabled(title.value.trim() !== ''));
      return () => ({ title: title.value.trim(), year: year.value ? Number(year.value) : 0 });
    },
  });
  if (!result) return;
  try {
    await api.put(`library/works/${w.id}`, result);
    toast('ok', 'Renamed');
    await refreshWork(w.id);
  } catch (err) {
    reportError(err, 'Could not rename');
  }
}

async function moveWork(w) {
  const targets = subcategories(w.kind).filter((s) => s.id !== w.subcategory);
  if (!targets.length) {
    toast('warn', `No other ${w.kind} subcategory`, 'A title moves only between subcategories that recognise titles the same way.');
    return;
  }
  const result = await openDialog({
    title: `Move ${w.title}`,
    confirmLabel: 'Move',
    hint: `Only ${w.kind} subcategories are offered. If the title already exists there, the two are merged.`,
    build: (body) => {
      const select = el('select', {}, targets.map((s) => el('option', { value: String(s.id) }, s.label)));
      fill(body, el('label', {}, 'Subcategory', select));
      return () => ({ subcategory: Number(select.value) });
    },
  });
  if (!result) return;
  try {
    const { id } = await api.put(`library/works/${w.id}`, result);
    toast('ok', id === w.id ? 'Moved' : 'Moved and merged');
    go(`work/${id}`);
  } catch (err) {
    reportError(err, 'Could not move');
  }
}

/** A dialog to pick one work, searching within a subcategory. */
async function pickWork({ title, hint, confirmLabel, subcategory, exclude }) {
  const path = subcategories().find((s) => s.id === subcategory)?.path;
  return openDialog({
    title,
    confirmLabel,
    hint,
    build: (body, { setEnabled }) => {
      const input = el('input', { type: 'search', placeholder: 'Search titles…', autocomplete: 'off' });
      const list = el('div', { class: 'lib-pick', role: 'listbox' });
      let chosen = null;
      let timer = null;
      const search = async () => {
        const res = await api.get('library/works', { category: path, q: input.value, limit: 20 });
        fill(list, (res.items || []).filter((x) => x.id !== exclude).map((x) => {
          const option = el('label', { class: 'checkbox' },
            el('input', { type: 'radio', name: 'pick', value: String(x.id) }),
            el('span', {}, x.year ? `${x.title} (${x.year})` : x.title,
              el('span', { class: 'hint' }, ` · ${fmt.plural(x.releases, 'release')}`)));
          option.querySelector('input').addEventListener('change', () => { chosen = x.id; setEnabled(true); });
          return option;
        }));
      };
      input.addEventListener('input', () => { clearTimeout(timer); timer = setTimeout(search, 200); });
      fill(body, input, list);
      setEnabled(false);
      search();
      return () => (chosen ? { id: chosen } : null);
    },
  });
}

async function mergeInto(w) {
  const picked = await pickWork({
    title: `Merge into ${w.title}`,
    confirmLabel: 'Merge',
    hint: 'The other title\'s releases move here, and releases parsed to its name keep landing here.',
    subcategory: w.subcategory,
    exclude: w.id,
  });
  if (!picked) return;
  try {
    await api.post('library/works/merge', { into: w.id, works: [picked.id] });
    toast('ok', 'Merged');
    await refreshWork(w.id);
  } catch (err) {
    reportError(err, 'Could not merge');
  }
}

async function moveRelease(w, r) {
  const picked = await pickWork({
    title: 'Move this release to another title',
    confirmLabel: 'Move',
    hint: 'For a release the name parser put under the wrong title.',
    subcategory: w.subcategory,
    exclude: w.id,
  });
  if (!picked) return;
  try {
    await api.put(`library/releases/${r.id}`, { work: picked.id });
    toast('ok', 'Release moved');
    await refreshWork(w.id);
  } catch (err) {
    reportError(err, 'Could not move the release');
  }
}

async function unsort(ids, w) {
  try {
    await api.post('library/releases/assign', { releases: ids, subcategory: 0 });
    toast('ok', 'Back in Unsorted');
    if (w.releases > ids.length) await refreshWork(w.id);
    else go(w.path);
  } catch (err) {
    reportError(err, 'Could not unsort');
  }
}

async function setOverride(w, slug, value) {
  const override = value === 'ignore' ? true : value === 'count' ? false : null;
  try {
    await api.put(`library/works/${w.id}/ignores`, { trackers: { [slug]: override } });
    await refreshWork(w.id);
  } catch (err) {
    reportError(err, 'Could not save the override');
  }
}

// ── Unsorted ──────────────────────────────────────────────────────────────

async function renderUnsorted(mine, query) {
  const filter = {
    q: query.get('q') || '',
    qbit: query.get('qbit') || '',
    tracker: query.get('tracker') || '',
    instance: query.get('instance') || '',
  };
  const inUse = await api.get('library/qbit-categories');
  if (mine !== generation) return;

  const apply = (patch) => go('unsorted', queryOf({ ...filter, ...patch }), true);
  const search = el('input', {
    class: 'search', type: 'search', placeholder: 'Search release names…',
    'aria-label': 'Search', value: filter.q, autocomplete: 'off',
  });
  let timer = null;
  search.addEventListener('input', () => { clearTimeout(timer); timer = setTimeout(() => apply({ q: search.value }), 250); });

  const select = (label, value, options, key) => {
    const node = el('select', { 'aria-label': label },
      options.map(([v, text]) => el('option', { value: v, selected: v === value }, text)));
    node.addEventListener('change', () => apply({ [key]: node.value }));
    return node;
  };
  const qbitSelect = select('qBittorrent category', filter.qbit, [
    ['', 'Any qBittorrent category'], ['-', 'No category'],
    ...(inUse.items || []).map((q) => [q.name, `${q.name} (${q.torrents})`]),
  ], 'qbit');
  const trackerSelect = select('Tracker', filter.tracker, [
    ['', 'Any tracker'], ['-', 'Unattributed'], ...trackers.map((t) => [t.slug, t.name]),
  ], 'tracker');
  const instanceSelect = select('Instance', filter.instance, [
    ['', 'Any instance'], ...instances.map((i) => [String(i.id), i.name]),
  ], 'instance');

  const target = el('select', { 'aria-label': 'Subcategory to file into' },
    el('option', { value: '' }, 'File into…'),
    tree.map((top) => el('optgroup', { label: top.name },
      top.children.map((c) => el('option', { value: String(c.id) }, `${c.name}${c.qbit.some((q) => q.primary) ? '' : ' (no qBittorrent name)'}`)))));
  const writeBack = el('input', { type: 'checkbox', checked: true });
  const fileSelected = el('button', { class: 'primary small', disabled: true }, 'File selected');
  const fileAll = el('button', { class: 'small', disabled: true }, 'File all matching');
  const selected = new Set();
  const tbody = el('tbody');
  const more = el('button', { class: 'small', hidden: true }, 'Load more');
  const total = el('span', { class: 'hint' });
  const all = el('input', { type: 'checkbox', 'aria-label': 'Select every row shown' });

  const refreshButtons = () => {
    fileSelected.disabled = !target.value || !selected.size;
    fileSelected.textContent = selected.size ? `File ${selected.size} selected` : 'File selected';
    fileAll.disabled = !target.value;
  };
  target.addEventListener('change', refreshButtons);

  fill(root(),
    breadcrumb([null, 'Unsorted']),
    el('div', { class: 'lib-head' }, el('h1', {}, 'Unsorted')),
    el('p', { class: 'hint' },
      'Releases on your instances that are not filed yet. Narrow the list with the filters, then '
      + 'file a selection — or everything matching — into a subcategory. Each release lands in '
      + 'the title its name parses to. A qBittorrent category mapped in Settings files its '
      + 'releases on its own.'),
    el('div', { class: 'card' },
      el('div', { class: 'viz-filters' }, search, qbitSelect, trackerSelect, instanceSelect),
      el('div', { class: 'viz-filters lib-file-bar' },
        target,
        el('label', { class: 'checkbox', title: 'Where the subcategory has a primary qBittorrent name' },
          writeBack, el('span', {}, 'Also set the qBittorrent category')),
        fileSelected, fileAll),
      el('div', { class: 'table-scroll' }, el('table', { class: 'grid' },
        el('thead', {}, el('tr', {},
          el('th', {}, all), el('th', {}, 'Release'), el('th', { class: 'num' }, 'Size'),
          el('th', {}, 'qBittorrent'), el('th', {}, 'Tracker'), el('th', {}, 'Instances'))),
        tbody)),
      el('div', { class: 'card-actions' }, more, total)));
  document.title = 'Unsorted · Library · Torrent Manager';

  let cursor = '';
  let shown = 0;
  let matching = 0;
  const page = async () => {
    const res = await api.get('library/unsorted', { ...filter, cursor, limit: 200 });
    if (mine !== generation) return;
    matching = res.total;
    const rows = (res.items || []).map((r) => {
      const box = el('input', { type: 'checkbox', 'aria-label': `Select ${r.name}` });
      box.addEventListener('change', () => {
        if (box.checked) selected.add(r.id); else selected.delete(r.id);
        refreshButtons();
      });
      const unique = (values) => [...new Set(values)].join(', ');
      return el('tr', {},
        el('td', {}, box),
        el('td', { class: 'mono' }, r.name),
        el('td', { class: 'num' }, fmt.bytes(r.size)),
        el('td', { class: 'mono' }, unique(r.held.map((c) => c.category || '—'))),
        el('td', {}, unique(r.held.map((c) => trackerName(c.tracker)))),
        el('td', {}, unique(r.held.map((c) => c.instance_name))));
    });
    if (!cursor && !rows.length) {
      fill(tbody, el('tr', {}, el('td', { colspan: '6', class: 'empty' },
        Object.values(filter).some(Boolean) ? 'Nothing unsorted matches.' : 'Everything is filed.')));
    } else {
      tbody.append(...rows);
    }
    shown += rows.length;
    cursor = res.next_cursor || '';
    more.hidden = !cursor;
    total.textContent = `${shown} of ${fmt.plural(matching, 'release')}`;
    fileAll.textContent = `File all ${matching} matching`;
  };

  all.addEventListener('change', () => {
    for (const box of tbody.querySelectorAll('input[type=checkbox]')) {
      if (box.checked !== all.checked) { box.checked = all.checked; box.dispatchEvent(new Event('change')); }
    }
  });

  const file = async (body, count) => {
    const sub = subcategories().find((s) => String(s.id) === target.value);
    try {
      const res = await api.post('library/releases/assign', {
        ...body, subcategory: Number(target.value), write_back: writeBack.checked,
      });
      toast('ok', `Filed ${fmt.plural(res.assigned, 'release')} into ${sub.label}`,
        `${fmt.plural(res.works_created, 'new title')}${writeBackSummary(res)}`);
      await load('unsorted', router.route().query);
    } catch (err) {
      reportError(err, `Could not file ${fmt.plural(count, 'release')}`);
    }
  };
  fileSelected.addEventListener('click', () => file({ releases: [...selected] }, selected.size));
  fileAll.addEventListener('click', async () => {
    const ok = await openDialog({
      title: `File all ${matching} matching releases?`,
      confirmLabel: 'File them',
      hint: 'Every Unsorted release the filters select, not only the rows loaded on screen.',
      build: () => () => ({}),
    });
    if (ok) {
      await file({
        filter: {
          q: filter.q, qbit: filter.qbit, tracker: filter.tracker, instance: Number(filter.instance) || 0,
        },
      }, matching);
    }
  });
  more.addEventListener('click', () => page().catch((err) => reportError(err, 'Could not load more')));
  await page();
}

function writeBackSummary(res) {
  const wb = res.write_back;
  if (!wb) {
    return res.mismatched
      ? `. ${fmt.plural(res.mismatched, 'torrent')} keep a different qBittorrent category.`
      : '.';
  }
  const set = wb.ok.reduce((n, r) => n + r.count, 0);
  const skipped = wb.ok.reduce((n, r) => n + (r.skipped || 0), 0);
  const parts = [`qBittorrent category set on ${fmt.plural(set, 'torrent')}`];
  if (skipped) parts.push(`${skipped} left alone (automatic management would move their files)`);
  if (wb.failed.length) parts.push(`failed on ${wb.failed.map((f) => f.instance_name || f.instance).join(', ')}`);
  return `; ${parts.join('; ')}.`;
}
