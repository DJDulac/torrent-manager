// Preparing an upload to a tracker that is missing content you hold.
//
// The tool prepares and never submits: what comes out is a title, a
// category, a BBCode description and a .torrent rewritten for the target,
// which you paste into that tracker's own upload form. No tracker
// credentials are stored and no per-site code exists, which is what keeps
// the "no bespoke login flows" line intact.
//
// The description cannot include mediainfo or screenshots, because the tool
// never reads a file. Those are fields you paste, and they are remembered
// against the *content* rather than the tracker — so the second upload of
// the same release somewhere else starts already filled in.

import { $, el, fill } from './dom.js';
import { api } from './api.js';
import * as fmt from './format.js';
import { openDialog, reportError, toast } from './actions.js';

// ── Preparing one upload ──────────────────────────────────────────────────

/** Collect the description fields, then show what was produced. */
export async function prepare(group, tracker) {
  let draft = { title: '', mediainfo: '', nfo: '', screenshots: '', notes: '' };
  let categories = [];
  try {
    [draft, categories] = await Promise.all([
      api.get(`content/groups/${encodeURIComponent(group.key)}/draft`),
      api.get(`trackers/${encodeURIComponent(tracker.slug)}/categories`)
        .then((r) => r.items || []).catch(() => []),
    ]);
  } catch (err) {
    reportError(err, 'Could not load the saved fields');
    return;
  }

  const fields = await openDialog({
    title: `Prepare upload to ${tracker.name}`,
    confirmLabel: 'Prepare',
    hint: 'Nothing is submitted — you paste the result into the tracker.',
    build: (body) => {
      const title = el('input', { type: 'text', value: draft.title || '',
        placeholder: group.sample_name });
      const category = el('select', {},
        el('option', { value: '' }, 'No category'),
        categories.map((c) => el('option', { value: String(c.id) },
          `${c.id} — ${c.name}`)));
      const mediainfo = el('textarea', { rows: '6', placeholder: 'paste mediainfo output' });
      mediainfo.value = draft.mediainfo || '';
      const nfo = el('textarea', { rows: '4' });
      nfo.value = draft.nfo || '';
      const screenshots = el('textarea', { rows: '3', placeholder: '[img]https://…[/img]' });
      screenshots.value = draft.screenshots || '';
      const notes = el('textarea', { rows: '2' });
      notes.value = draft.notes || '';
      const saveDraft = el('input', { type: 'checkbox', checked: true });

      fill(body,
        el('p', { class: 'hint' },
          `${group.sample_name} — ${fmt.bytes(group.content_size)}, `
          + `${fmt.plural(group.file_count, 'file')}.`),

        el('div', { class: 'field-row' },
          el('label', {}, 'Title', title),
          el('label', {}, 'Category', category)),

        el('label', {}, 'MediaInfo', mediainfo),
        el('p', { class: 'hint' },
          'This tool never reads your files, so it cannot generate this — paste it from '
          + 'mediainfo on the box holding the data.'),
        el('label', {}, 'NFO', nfo),
        el('label', {}, 'Screenshots', screenshots),
        el('label', {}, 'Notes', notes),
        el('label', { class: 'checkbox' }, saveDraft,
          el('span', {}, 'Remember these for the next tracker')));

      if (draft.updated_at) {
        body.prepend(el('p', { class: 'hint' },
          `Filled in from what you entered ${fmt.ago(draft.updated_at)}.`));
      }

      return () => ({
        tracker: tracker.slug,
        title: title.value.trim(),
        category: category.value,
        mediainfo: mediainfo.value,
        nfo: nfo.value,
        screenshots: screenshots.value,
        notes: notes.value,
        save_draft: saveDraft.checked,
      });
    },
  });
  if (!fields) return;

  let result;
  try {
    result = await api.post(
      `content/groups/${encodeURIComponent(group.key)}/prepare`, fields);
  } catch (err) {
    reportError(err, 'Could not prepare the upload');
    return;
  }
  await showResult(group, tracker, fields, result);
}

function showResult(group, tracker, fields, result) {
  return openDialog({
    title: `Ready for ${tracker.name}`,
    confirmLabel: 'Done',
    hint: 'Copy these into the tracker, then add its own .torrent back here.',
    build: (body) => {
      const torrentURL = api.url(
        `content/groups/${encodeURIComponent(group.key)}/torrent`,
        { tracker: tracker.slug });

      fill(body,
        result.warnings && result.warnings.length
          ? el('div', { class: 'obligations' },
            el('b', {}, 'Before you submit'),
            el('ul', {}, result.warnings.map((warning) => el('li', {}, warning))))
          : null,

        copyable('Title', result.title),
        result.category ? copyable('Category', result.category) : null,
        copyable('Description (BBCode)', result.description, { block: true }),

        el('h3', {}, 'Torrent file'),
        el('dl', { class: 'kv' },
          el('dt', {}, 'File'), el('dd', { class: 'mono' }, result.torrent.filename),
          el('dt', {}, 'Infohash'), el('dd', { class: 'mono' }, result.torrent.infohash),
          el('dt', {}, 'Changed'), el('dd', {}, result.torrent.infohash_changed
            ? 'yes — the source flag makes it unique to this tracker'
            : 'no — same infohash as the copy you already hold')),
        el('div', { class: 'card-actions' },
          el('a', {
            class: 'button-link', href: torrentURL, download: result.torrent.filename,
          }, 'Download the .torrent'),
          result.upload_url
            ? el('a', {
              class: 'button-link', href: result.upload_url,
              target: '_blank', rel: 'noreferrer noopener',
            }, `Open ${tracker.name}'s upload form`)
            : null),

        result.rules
          ? el('div', {}, el('h3', {}, "This tracker's rules"),
            el('pre', { class: 'code-block' }, result.rules))
          : null,

        el('p', { class: 'hint' },
          'After the tracker accepts it, download its copy of the .torrent and add that '
          + 'to an instance — it carries your passkey. The file above is for uploading, '
          + 'not for seeding.'));

      return () => ({});
    },
  });
}

/** A labelled, copyable value. */
function copyable(label, value, { block = false } = {}) {
  const content = block
    ? el('pre', { class: 'code-block' }, value)
    : el('div', { class: 'code-block inline' }, value);

  return el('div', { class: 'copyable' },
    el('div', { class: 'copyable-head' },
      el('h3', {}, label),
      el('button', {
        class: 'small',
        onClick: (e) => copyText(value, e.currentTarget),
      }, 'Copy')),
    content);
}

/** Copy text, with a fallback for plain HTTP.
 *
 *  navigator.clipboard only exists in a secure context, and this app is
 *  commonly reached over http on a LAN address — where the modern API is
 *  simply absent. The selection fallback is what makes the button work
 *  there rather than silently doing nothing. */
async function copyText(text, button) {
  const done = () => {
    const original = button.textContent;
    button.textContent = 'Copied';
    setTimeout(() => { button.textContent = original; }, 1200);
  };

  if (navigator.clipboard && window.isSecureContext) {
    try {
      await navigator.clipboard.writeText(text);
      done();
      return;
    } catch {
      // Fall through to the selection method.
    }
  }

  const scratch = document.createElement('textarea');
  scratch.value = text;
  scratch.setAttribute('readonly', '');
  scratch.style.position = 'fixed';
  scratch.style.opacity = '0';
  document.body.appendChild(scratch);
  scratch.select();
  try {
    if (document.execCommand('copy')) done();
    else toast('warn', 'Could not copy', 'Select the text and copy it manually.');
  } catch {
    toast('warn', 'Could not copy', 'Select the text and copy it manually.');
  } finally {
    scratch.remove();
  }
}
