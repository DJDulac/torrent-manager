// Cross-seed: find content already held on other trackers, and seed it
// there too. A run searches the trackers chosen when it starts; a match
// proven byte-identical is added on its own, the others wait here for a
// decision. See docs/cross-seed.md.

import { $, el, fill, on } from './dom.js';
import { api } from './api.js';
import * as fmt from './format.js';
import { reportError, toast } from './actions.js';

const KINDS = {
  proven: ['Proven', 'The same piece hashes: byte-identical, added without a recheck.'],
  exact: ['Exact', 'Every file it needs is held, at its size. A recheck decides before it starts.'],
  partial: ['Partial', 'Small files are missing: added through hardlinks, then rechecked.'],
  none: ['No match', ''],
};
const STATES = {
  pending: 'Waiting for you',
  approved: 'Approved',
  injecting: 'Adding',
  checking: 'Rechecking',
  seeding: 'Seeding',
  failed: 'Failed',
  rejected: 'Rejected',
  no_match: 'No match',
};
const DONE = ['approved', 'injecting', 'checking', 'seeding', 'failed', 'rejected'];

let loading = null;

/** The page: start a run, follow it, decide on what it found. */
export async function load() {
  const root = $('#cross-seed-root');
  if (!root) return;
  if (loading) return loading;
  loading = (async () => {
    try {
      const [overview, pending, recent, instances] = await Promise.all([
        api.get('cross-seed'),
        api.get('cross-seed/matches', { state: ['pending'], limit: 500 }),
        api.get('cross-seed/matches', { state: DONE, limit: 100 }),
        api.get('instances'),
      ]);
      fill(root,
        runCard(overview, instances.items || []),
        pendingCard(pending.items || []),
        recentCard(recent.items || []));
    } catch (err) {
      fill(root, el('div', { class: 'card' },
        el('p', { class: 'error-text' }, `Could not load cross-seed: ${err.message}`)));
    } finally {
      loading = null;
    }
  })();
  return loading;
}

/** A change from the server: redraw, unless a decision is being made. */
export function refresh() {
  const root = $('#cross-seed-root');
  if (!root || root.closest('[hidden]')) return;
  if (root.querySelector('input[type=checkbox][data-match]:checked')) return;
  load();
}

// ── The run ───────────────────────────────────────────────────────────────

function runCard(overview, instances) {
  const card = el('div', { class: 'card', id: 'cross-seed-run' }, el('h2', {}, 'Cross-seed'));
  card.append(el('p', { class: 'hint' },
    'Searches the trackers you choose for content you already hold, and adds what it finds '
    + 'pointed at your data: nothing is downloaded again. A match proven byte-identical is '
    + 'added on its own; the others wait below for you.'));
  const active = overview.active;
  if (active) {
    card.append(runProgress(active));
    return card;
  }
  if (!overview.trackers.length) {
    card.append(el('p', { class: 'hint' }, 'No tracker to search: connect Prowlarr in ',
      el('a', { href: 'settings/prowlarr', 'data-route': '' }, 'Settings → Prowlarr'), ' first.'));
    return card;
  }
  if (!overview.running) {
    card.append(el('p', { class: 'hint' }, 'Runs are worked by `tm serve` with polling on.'));
  }
  card.append(startForm(overview.trackers, instances, overview.ssh_instances || []));
  const last = overview.runs[0];
  if (last) card.append(el('p', { class: 'hint' }, 'Last run: ', runSummary(last)));
  return card;
}

function runSummary(run) {
  const bits = [`${run.state}`, `${run.position} of ${run.total} looked at`,
    `${run.searched} searched`, `${run.skipped} skipped`, `${run.found} found`,
    fmt.plural(run.trackers.length, 'tracker')];
  if (run.finished_at) bits.push(`ended ${fmt.ago(run.finished_at)}`);
  return bits.join(' · ') + (run.error ? ` — ${run.error}` : '');
}

function runProgress(run) {
  const share = run.total ? run.position / run.total : 1;
  const box = el('div', { class: 'cs-progress' },
    el('div', { class: 'cs-bar', role: 'progressbar', 'aria-label': 'Run progress',
      'aria-valuemin': '0', 'aria-valuemax': String(run.total), 'aria-valuenow': String(run.position) },
    el('span', { style: `width: ${(share * 100).toFixed(1)}%` })),
    el('p', {}, el('b', {}, run.state === 'paused' ? 'Paused: ' : 'Running: '), runSummary(run)));
  const move = async (what) => {
    try {
      if (what === 'pause') await api.post(`cross-seed/runs/${run.id}/pause`);
      if (what === 'resume') await api.post(`cross-seed/runs/${run.id}/resume`);
      if (what === 'cancel') await api.post(`cross-seed/runs/${run.id}/cancel`);
      load();
    } catch (err) {
      reportError(err, 'Could not change the run');
    }
  };
  box.append(el('div', { class: 'card-actions' },
    run.state === 'paused'
      ? el('button', { class: 'small primary', type: 'button', onClick: () => move('resume') }, 'Resume')
      : el('button', { class: 'small', type: 'button', onClick: () => move('pause') }, 'Pause'),
    el('button', { class: 'small ghost', type: 'button', onClick: () => move('cancel') }, 'Cancel')));
  return box;
}

function startForm(trackers, instances, sshInstances) {
  const checks = trackers.map((k) => el('label', { class: 'checkbox' },
    el('input', { type: 'checkbox', value: k.slug, 'data-tracker': '' }), el('span', {}, k.name)));
  const instanceChecks = instances.map((i) => el('label', { class: 'checkbox' },
    el('input', { type: 'checkbox', value: String(i.id), 'data-instance': '' }), el('span', {}, i.name)));
  const categories = el('input', { type: 'text', placeholder: 'films, tv', 'aria-label': 'Categories' });
  const again = el('input', { type: 'checkbox' });
  const torrents = el('input', { type: 'checkbox', checked: true });
  const data = el('input', { type: 'checkbox', disabled: !sshInstances.length });
  const form = el('form', { class: 'cs-start' },
    el('fieldset', {}, el('legend', {}, 'Search these trackers'), el('div', { class: 'cs-choices' }, checks)),
    instances.length > 1
      ? el('fieldset', {}, el('legend', {}, 'Only these instances (none is every one)'),
        el('div', { class: 'cs-choices' }, instanceChecks))
      : null,
    el('fieldset', {}, el('legend', {}, 'Look for'), el('div', { class: 'cs-choices' },
      el('label', { class: 'checkbox' }, torrents, el('span', {}, 'The instances\' torrents')),
      el('label', { class: 'checkbox' }, data, el('span', {}, sshInstances.length
        ? 'Their data folders, over SSH'
        : 'Data folders — set up SSH on an instance first (Settings → Instances)')))),
    el('label', {}, 'Only these qBittorrent categories, comma-separated (empty is every one)', categories),
    el('label', { class: 'checkbox' }, again,
      el('span', {}, 'Search again what was searched lately (within the re-search window in Settings)')),
    el('div', { class: 'card-actions' }, el('button', { class: 'primary small', type: 'submit' }, 'Start a run')));
  on(form, 'submit', async (e) => {
    e.preventDefault();
    const chosen = [...form.querySelectorAll('[data-tracker]:checked')].map((c) => c.value);
    if (!chosen.length) {
      toast('error', 'Choose at least one tracker');
      return;
    }
    try {
      const run = await api.post('cross-seed/runs', {
        trackers: chosen,
        instances: [...form.querySelectorAll('[data-instance]:checked')].map((c) => Number(c.value)),
        categories: categories.value.split(',').map((c) => c.trim()).filter(Boolean),
        torrents: torrents.checked,
        data: data.checked,
        again: again.checked,
      });
      toast('ok', 'Run started', `${fmt.plural(run.total, 'content')} to look at.`);
      load();
    } catch (err) {
      reportError(err, 'Could not start the run');
    }
  });
  return form;
}

// ── Matches ───────────────────────────────────────────────────────────────

function kindBadge(m) {
  const [label, title] = KINDS[m.kind] || [m.kind, ''];
  return el('span', { class: `badge cs-kind cs-${m.kind}`, title },
    label + (m.renamed ? ' · renamed' : ''));
}

function evidenceDetails(m) {
  const ev = m.evidence || {};
  const renames = (ev.mapping || []).filter(([a, b]) => a !== b);
  const missing = ev.missing || [];
  if (!renames.length && !missing.length) return null;
  return el('details', { class: 'cs-evidence' },
    el('summary', {}, [
      renames.length ? fmt.plural(renames.length, 'file renamed', 'files renamed') : '',
      missing.length ? `${fmt.plural(missing.length, 'file')} missing` : '',
    ].filter(Boolean).join(', ')),
    renames.length
      ? el('ul', { class: 'mono' }, renames.slice(0, 50).map(([a, b]) => el('li', {}, `${a} → ${b}`)))
      : null,
    missing.length
      ? el('ul', { class: 'mono' }, missing.map(([p, s]) => el('li', {}, `${p} (${fmt.bytes(s)})`)))
      : null);
}

async function decide(ids, approve) {
  try {
    const result = approve
      ? await api.post('cross-seed/matches/approve', { ids })
      : await api.post('cross-seed/matches/reject', { ids });
    toast('ok', approve ? 'Approved' : 'Rejected',
      approve ? `${fmt.plural(result.changed.length, 'match', 'matches')}: tm adds and rechecks them.`
        : `${fmt.plural(result.changed.length, 'match', 'matches')}.`);
    load();
  } catch (err) {
    reportError(err, 'Could not record the decision');
  }
}

function pendingCard(matches) {
  const card = el('div', { class: 'card', id: 'cross-seed-pending' },
    el('h2', {}, 'Waiting for you ', matches.length ? el('span', { class: 'badge' }, String(matches.length)) : null));
  if (!matches.length) {
    card.append(el('p', { class: 'hint' }, 'Nothing waiting. Matches that need a recheck come here.'));
    return card;
  }
  card.append(el('p', { class: 'hint' }, 'Approving adds it stopped where your data is, renames '
    + 'its files to yours, and rechecks it. It starts only if the recheck finds all of it; '
    + 'otherwise it is removed, your data untouched.'));
  const all = el('input', { type: 'checkbox', 'aria-label': 'Select all' });
  const rows = matches.map((m) => {
    const box = el('input', { type: 'checkbox', 'data-match': String(m.id), 'aria-label': `Select ${m.title}` });
    return el('tr', {},
      el('td', {}, box),
      el('td', {}, el('div', {}, m.title), el('div', { class: 'hint' }, `holds: ${m.source_name}`
        + (m.instance_name ? ` on ${m.instance_name}` : '')), evidenceDetails(m)),
      el('td', {}, m.tracker ? m.tracker.name : '—'),
      el('td', {}, kindBadge(m)),
      el('td', { class: 'num' }, fmt.bytes(m.size)),
      el('td', { class: 'cs-row-actions' },
        el('button', { class: 'small primary', type: 'button', onClick: () => decide([m.id], true) }, 'Approve'),
        el('button', { class: 'small ghost', type: 'button', onClick: () => decide([m.id], false) }, 'Reject')));
  });
  on(all, 'change', () => {
    for (const box of card.querySelectorAll('[data-match]')) box.checked = all.checked;
  });
  const selected = () => [...card.querySelectorAll('[data-match]:checked')].map((b) => Number(b.dataset.match));
  card.append(
    el('div', { class: 'table-scroll' }, el('table', { class: 'grid' },
      el('thead', {}, el('tr', {}, el('th', {}, all), el('th', {}, 'Release'), el('th', {}, 'Tracker'),
        el('th', {}, 'Match'), el('th', { class: 'num' }, 'Size'), el('th', {}))),
      el('tbody', {}, rows))),
    el('div', { class: 'card-actions' },
      el('button', { class: 'small primary', type: 'button', onClick: () => {
        const ids = selected();
        if (ids.length) decide(ids, true);
      } }, 'Approve selected'),
      el('button', { class: 'small ghost', type: 'button', onClick: () => {
        const ids = selected();
        if (ids.length) decide(ids, false);
      } }, 'Reject selected')));
  return card;
}

function recentCard(matches) {
  const card = el('div', { class: 'card', id: 'cross-seed-recent' }, el('h2', {}, 'Added, and what became of it'));
  if (!matches.length) {
    card.append(el('p', { class: 'hint' }, 'Nothing added yet.'));
    return card;
  }
  card.append(el('div', { class: 'table-scroll' }, el('table', { class: 'grid' },
    el('thead', {}, el('tr', {}, el('th', {}, 'Release'), el('th', {}, 'Tracker'), el('th', {}, 'Match'),
      el('th', {}, 'State'), el('th', {}, 'When'), el('th', {}))),
    el('tbody', {}, matches.map((m) => el('tr', {},
      el('td', {}, el('div', {}, m.title), m.error ? el('div', { class: 'error-text' }, m.error) : null),
      el('td', {}, m.tracker ? m.tracker.name : '—'),
      el('td', {}, kindBadge(m)),
      el('td', {}, el('span', { class: `cs-state cs-state-${m.state}` }, STATES[m.state] || m.state)),
      el('td', { title: fmt.datetime(m.updated_at) }, fmt.ago(m.updated_at)),
      el('td', {}, m.state === 'failed' || m.state === 'rejected'
        ? el('button', { class: 'small', type: 'button', onClick: () => decide([m.id], true) }, 'Try again')
        : null)))))));
  return card;
}

// ── Settings → Cross-seed ─────────────────────────────────────────────────

/** The settings tab: what is added unasked, how runs search, labels. */
export async function renderSettings() {
  const root = $('#cross-seed-settings');
  if (!root) return;
  let s;
  try {
    s = await api.get('cross-seed/settings');
  } catch (err) {
    fill(root, el('p', { class: 'error-text' }, `Could not load it: ${err.message}`));
    return;
  }
  const MIB = 1024 * 1024;
  const check = (value) => el('input', { type: 'checkbox', checked: value });
  const number = (value, attrs = {}) => el('input', { type: 'number', value: String(value), ...attrs });
  const auto = check(s.auto_proven);
  const partial = check(s.partial);
  const threshold = number(Math.round(s.partial_threshold * 1000) / 10, { min: '50', max: '100', step: '0.1' });
  const small = number(Math.round(s.small_file_bytes / 1024), { min: '0' });
  const tolerance = number(Math.round(s.size_tolerance * 1000) / 10, { min: '0', max: '20', step: '0.1' });
  const delay = number(s.delay_s, { min: '1' });
  const research = number(s.research_days, { min: '0' });
  const minSize = number(Math.round(s.min_size_bytes / MIB), { min: '0' });
  const label = el('select', {}, [
    ['none', 'Nothing'], ['tag', 'A tag'], ['category', 'A category'], ['both', 'A category and a tag'],
  ].map(([v, t]) => el('option', { value: v, selected: s.label === v }, t)));
  const tag = el('input', { type: 'text', value: s.tag });
  const category = el('input', { type: 'text', value: s.category });
  const tagField = el('label', {}, 'Tag', tag);
  const categoryField = el('label', {}, 'Category', category);
  const sync = () => {
    tagField.hidden = !['tag', 'both'].includes(label.value);
    categoryField.hidden = !['category', 'both'].includes(label.value);
  };
  on(label, 'change', sync);
  sync();
  const form = el('form', {},
    el('h3', {}, 'What is added'),
    el('label', { class: 'checkbox' }, auto, el('span', {}, 'Add proven matches without asking — the same '
      + 'piece hashes as what you hold: byte-identical, nothing to check')),
    el('label', { class: 'checkbox' }, partial, el('span', {}, 'Look for partial matches too — small files '
      + 'missing (an .nfo, a sample). They are added through hardlinks in a link folder, over SSH, so '
      + 'only for an instance with SSH set up')),
    el('div', { class: 'form-grid' },
      el('label', {}, 'A partial match holds at least (%)', threshold),
      el('label', {}, 'A missing file is at most (KiB)', small),
      el('label', {}, 'Size tolerance when searching for partial matches (%)', tolerance)),
    el('h3', {}, 'How runs search'),
    el('div', { class: 'form-grid' },
      el('label', {}, 'Seconds between searches', delay),
      el('label', {}, 'Search a content again after (days)', research),
      el('label', {}, 'Leave out torrents smaller than (MiB)', minSize)),
    el('h3', {}, 'How what is added is labelled in qBittorrent'),
    el('label', {}, 'Label', label), tagField, categoryField,
    el('p', { class: 'hint' }, 'A category never moves anything: what is added keeps the save path of '
      + 'the data it points at.'),
    el('div', { class: 'card-actions' }, el('button', { class: 'primary small', type: 'submit' }, 'Save')));
  on(form, 'submit', async (e) => {
    e.preventDefault();
    try {
      await api.put('cross-seed/settings', {
        auto_proven: auto.checked,
        partial: partial.checked,
        partial_threshold: Number(threshold.value) / 100,
        small_file_bytes: Math.round(Number(small.value) * 1024),
        size_tolerance: Number(tolerance.value) / 100,
        delay_s: Number(delay.value),
        research_days: Number(research.value),
        min_size_bytes: Math.round(Number(minSize.value) * MIB),
        label: label.value,
        tag: tag.value.trim(),
        category: category.value.trim(),
      });
      toast('ok', 'Cross-seed settings saved');
    } catch (err) {
      reportError(err, 'Could not save them');
    }
  });
  fill(root, form);
}

// ── Settings → Instances: storage over SSH ────────────────────────────────

/** tm's key, and each instance's SSH: where its storage is, how
 *  qBittorrent's paths map to the host's, its data folders and link folder. */
export async function renderSsh(instances) {
  const root = $('#instance-ssh-body');
  if (!root) return;
  if (!instances.length) {
    fill(root, el('p', { class: 'hint' }, 'Add an instance first.'));
    return;
  }
  const keyBox = el('pre', { class: 'lib-text mono', 'aria-label': 'tm public key' }, '…');
  api.get('ssh/key').then((r) => { keyBox.textContent = r.public_key; })
    .catch((err) => { keyBox.textContent = `Could not make it: ${err.message}`; });
  const pick = el('select', { 'aria-label': 'Instance' },
    instances.map((i) => el('option', { value: String(i.id) }, i.name)));
  const box = el('div', {});
  const show = async () => {
    const id = Number(pick.value);
    try {
      fill(box, sshForm(id, await api.get(`instances/${id}/ssh`)));
    } catch (err) {
      fill(box, el('p', { class: 'error-text' }, `Could not load it: ${err.message}`));
    }
  };
  on(pick, 'change', show);
  fill(root,
    el('p', { class: 'hint' }, 'tm\'s public key — add it to the SSH user\'s ',
      el('span', { class: 'mono' }, '~/.ssh/authorized_keys'), ' on each host:'),
    keyBox,
    el('div', { class: 'card-actions' }, el('button', { class: 'small', type: 'button', onClick: () => {
      navigator.clipboard?.writeText(keyBox.textContent).then(() => toast('ok', 'Key copied'));
    } }, 'Copy the key')),
    el('label', {}, 'Instance', pick),
    box);
  await show();
}

function sshForm(id, ssh) {
  const input = (value, attrs = {}) => el('input', { type: 'text', value: String(value ?? ''), ...attrs });
  const host = input(ssh.host, { placeholder: 'seedbox.example', 'aria-label': 'SSH host' });
  const port = el('input', { type: 'number', value: String(ssh.port || 22), min: '1', max: '65535', 'aria-label': 'SSH port' });
  const user = input(ssh.user, { 'aria-label': 'SSH user' });
  const mappings = el('textarea', { rows: '3', class: 'mono', 'aria-label': 'Path mappings',
    placeholder: '/downloads => /mnt/pool/downloads' });
  mappings.value = ssh.mappings || '';
  const roots = el('textarea', { rows: '3', class: 'mono', 'aria-label': 'Data folders',
    placeholder: '/downloads/library' });
  roots.value = ssh.data_roots || '';
  const linkDir = input(ssh.link_dir, { class: 'mono', placeholder: '/downloads/cross-seed', 'aria-label': 'Link folder' });
  const report = el('div', { class: 'ssh-report' });
  const showReport = (r) => fill(report,
    el('ul', { class: 'ssh-checks' }, r.checks.map((c) => el('li', { class: c.ok ? 'ok' : 'bad' },
      el('b', {}, c.ok ? '✓ ' : '✕ '), `${c.name}: `, el('span', { class: 'mono' }, c.detail)))));
  const keyLine = el('p', { class: 'hint' }, ssh.host_key
    ? ['Host key recorded: ', el('span', { class: 'mono' }, ssh.host_key)]
    : 'No host key recorded yet: Test records it.');
  const form = el('form', {},
    el('div', { class: 'form-grid' },
      el('label', {}, 'Host', host), el('label', {}, 'Port', port), el('label', {}, 'User', user)),
    keyLine,
    el('label', {}, 'Path mappings, one "qBittorrent path => host path" per line', mappings),
    el('p', { class: 'hint' }, 'Every path here is written as qBittorrent sees it. A line with no arrow '
      + 'means the same path on both sides.'),
    el('label', {}, 'Data folders: their entries are looked for on other trackers', roots),
    el('label', {}, 'Link folder: hardlinks go here, so it must be on the data\'s disk', linkDir),
    el('p', { class: 'hint' }, 'Over SSH tm only lists folders, makes hardlinks in the link folder, and '
      + 'removes the links it made. It never writes to, moves or deletes your files.'),
    el('div', { class: 'card-actions' },
      el('button', { class: 'primary small', type: 'submit' }, 'Save'),
      el('button', { class: 'small', type: 'button', onClick: test }, 'Test')),
    report);
  async function test() {
    fill(report, el('p', { class: 'hint' }, 'Testing…'));
    try {
      const r = await api.post(`instances/${id}/ssh/test`);
      showReport(r);
      if (r.host_key) fill(keyLine, 'Host key recorded: ', el('span', { class: 'mono' }, r.host_key));
      toast(r.ok ? 'ok' : 'error', r.ok ? 'SSH works' : 'SSH test failed');
    } catch (err) {
      reportError(err, 'Could not test it');
    }
  }
  on(form, 'submit', async (e) => {
    e.preventDefault();
    try {
      const saved = await api.put(`instances/${id}/ssh`, {
        host: host.value.trim(),
        port: Number(port.value) || 22,
        user: user.value.trim(),
        mappings: mappings.value,
        data_roots: roots.value,
        link_dir: linkDir.value.trim(),
      });
      fill(keyLine, saved.host_key
        ? ['Host key recorded: ', el('span', { class: 'mono' }, saved.host_key)]
        : 'No host key recorded yet: Test records it.');
      toast('ok', saved.host ? 'SSH saved' : 'SSH forgotten', saved.host ? 'Test it next.' : '');
    } catch (err) {
      reportError(err, 'Could not save it');
    }
  });
  return form;
}
