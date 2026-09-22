// The URL is the state. Filters, sort, view and the open torrent all live
// in the query string, so a view is linkable, bookmarkable and survives a
// reload.

import { $, on } from './dom.js';
import { store } from './store.js';

const FIELDS = ['q', 'instance', 'tracker', 'group', 'risk', 'sort', 'view', 'open', 'content_key'];
const FLAGS = ['unregistered', 'cross_seed', 'stale'];

/** Read the current filter out of the URL. */
export function fromURL() {
  const params = new URLSearchParams(window.location.search);
  const filter = {};
  for (const field of FIELDS) {
    const value = params.get(field);
    if (value) filter[field] = value;
  }
  for (const flag of FLAGS) {
    if (params.get(flag) === 'true') filter[flag] = true;
  }
  if (!filter.sort) filter.sort = '-added_on';
  if (!filter.view) filter.view = 'torrents';
  return filter;
}

/** Write a filter back to the URL without adding a history entry. */
export function toURL(filter) {
  const params = new URLSearchParams();
  for (const field of FIELDS) {
    if (filter[field]) params.set(field, filter[field]);
  }
  for (const flag of FLAGS) {
    if (filter[flag]) params.set(flag, 'true');
  }
  const query = params.toString();
  const next = window.location.pathname + (query ? `?${query}` : '');
  window.history.replaceState(null, '', next);
}

/** Bind the filter bar to the store. onChange runs after every edit. */
export function bindFilterBar(onChange) {
  const inputs = {
    q: $('#f-q'),
    instance: $('#f-instance'),
    tracker: $('#f-tracker'),
    group: $('#f-group'),
    risk: $('#f-risk'),
    flag: $('#f-flag'),
  };

  // Debounced so typing does not fire a request per keystroke.
  let typingTimer = null;
  on(inputs.q, 'input', () => {
    clearTimeout(typingTimer);
    typingTimer = setTimeout(() => commit(), 250);
  });
  for (const key of ['instance', 'tracker', 'group', 'risk', 'flag']) {
    on(inputs[key], 'change', () => commit());
  }
  on($('#f-reset'), 'click', () => {
    inputs.q.value = '';
    for (const key of ['instance', 'tracker', 'group', 'risk', 'flag']) inputs[key].value = '';
    commit();
  });

  function commit() {
    const filter = { ...store.filter };
    filter.q = inputs.q.value.trim();
    filter.instance = inputs.instance.value;
    filter.tracker = inputs.tracker.value;
    filter.group = inputs.group.value;
    filter.risk = inputs.risk.value;
    for (const flag of FLAGS) delete filter[flag];
    if (inputs.flag.value) filter[inputs.flag.value] = true;
    onChange(filter);
  }

  /** Push a filter into the controls, for load from URL. */
  return function render(filter) {
    inputs.q.value = filter.q || '';
    inputs.instance.value = filter.instance || '';
    inputs.tracker.value = filter.tracker || '';
    inputs.group.value = filter.group || '';
    inputs.risk.value = filter.risk || '';
    inputs.flag.value = FLAGS.find((f) => filter[f]) || '';
  };
}

/** Fill the instance and tracker selects once their lists are known. */
export function populateOptions(select, items, { value, label, keep }) {
  const previous = keep === undefined ? select.value : keep;
  const first = select.querySelector('option');
  select.replaceChildren(first);
  for (const item of items) {
    const option = document.createElement('option');
    option.value = String(value(item));
    option.textContent = label(item);
    select.appendChild(option);
  }
  if (previous) select.value = previous;
}
