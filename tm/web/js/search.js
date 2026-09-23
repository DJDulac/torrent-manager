// Prowlarr search. The value this adds over Prowlarr's own page is the
// local annotation: already present, or a cross-seed candidate.

import { $, el, fill, on } from './dom.js';
import { api } from './api.js';
import * as fmt from './format.js';
import { add, reportError } from './actions.js';

let instanceNames = new Map();

export function setInstances(list) {
  instanceNames = new Map(list.map((i) => [i.id, i.name]));
}

export function bind() {
  on($('#search-form'), 'submit', async (e) => {
    e.preventDefault();
    await runSearch();
  });
}

/** Fill the tracker select from the tracker list. */
export function setTrackers(trackers) {
  const select = $('#s-tracker');
  const first = select.querySelector('option');
  select.replaceChildren(first);
  for (const k of trackers) {
    if (!k.prowlarr_synced) continue;
    select.appendChild(el('option', { value: k.slug }, k.name));
  }
}

async function runSearch() {
  const status = $('#search-status');
  const query = $('#s-q').value.trim();
  const tracker = $('#s-tracker').value;
  const cat = $('#s-cat').value;

  if (!query && !cat) {
    status.textContent = 'Enter a query or pick a category.';
    return;
  }
  status.textContent = 'Searching…';

  try {
    const res = await api.get('search', {
      q: query,
      tracker: tracker || undefined,
      cat: cat || undefined,
      limit: 100,
    });
    render(res);
    const failed = res.indexers_failed || [];
    status.textContent = failed.length
      ? `${res.items.length} results · ${failed.length} indexer(s) failed`
      : `${res.items.length} results from ${res.indexers_queried} indexer(s)`;
    for (const f of failed) {
      status.append(el('span', { class: 'error-text' }, ` ${f.tracker || 'indexer'}: ${f.error}`));
    }
  } catch (err) {
    status.textContent = '';
    if (err.code === 'prowlarr_not_configured') {
      status.textContent = 'Prowlarr is not configured — add it in Settings.';
      return;
    }
    reportError(err, 'Search failed');
  }
}

function render(res) {
  $('#search-results-card').hidden = false;
  const tbody = $('#search-table tbody');

  if (!res.items.length) {
    fill(tbody, el('tr', {}, el('td', { colspan: '8', class: 'empty' }, 'No results.')));
    return;
  }

  fill(tbody, res.items.map((item) => el('tr', {},
    el('td', {}, el('div', {},
      item.info_url
        ? el('a', { href: item.info_url, target: '_blank', rel: 'noreferrer noopener' }, item.title)
        : item.title,
      (item.flags || []).length
        ? el('div', { class: 'tag-list' },
          item.flags.map((f) => el('span', { class: 'badge ok' }, f)))
        : null)),
    el('td', {}, item.tracker ? item.tracker.name : '—'),
    el('td', { class: 'num' }, fmt.bytes(item.size)),
    el('td', { class: 'num' }, String(item.seeders)),
    el('td', { class: 'num' }, String(item.leechers)),
    el('td', {}, item.published_at ? fmt.ago(item.published_at) : '—'),
    el('td', {}, localBadge(item.local)),
    el('td', {},
      el('button', {
        class: 'small primary',
        disabled: !item.downloadable,
        onClick: () => add({ release: item }),
      }, 'Grab')))));
}

function localBadge(local) {
  if (!local) return '';
  if (local.present_on && local.present_on.length) {
    const names = local.present_on.map((id) => instanceNames.get(id) || `#${id}`);
    return el('span', {
      class: 'badge ok',
      title: 'this exact infohash is already seeding',
    }, `on ${names.join(', ')}`);
  }
  if (local.cross_seed_candidate) {
    const names = (local.candidate_on || []).map((id) => instanceNames.get(id) || `#${id}`);
    return el('span', {
      class: 'badge info',
      title: 'same size and normalised name as something you already have; verify before grabbing',
    }, `cross-seed candidate${names.length ? ` (${names.join(', ')})` : ''}`);
  }
  return el('span', { class: 'badge muted' }, 'new');
}
