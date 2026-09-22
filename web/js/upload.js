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

// ── The per-tracker rules editor ──────────────────────────────────────────

export async function editTemplate(tracker) {
  let loaded;
  try {
    loaded = await api.get(`trackers/${encodeURIComponent(tracker.slug)}/upload`);
  } catch (err) {
    reportError(err, 'Could not load the upload rules');
    return;
  }
  const current = loaded.template;
  const defaults = loaded.defaults;

  const result = await openDialog({
    title: `Upload rules for ${tracker.name}`,
    confirmLabel: 'Save rules',
    hint: 'These describe the tracker, not an account on it.',
    build: (body) => {
      const enabled = el('input', { type: 'checkbox', checked: current.enabled });
      const sourceFlag = el('input', { type: 'text', value: current.source_flag || '',
        placeholder: 'e.g. EXAMPLE' });
      const setPrivate = el('input', { type: 'checkbox', checked: current.set_private });
      const announce = el('input', {
        type: 'password', autocomplete: 'off',
        placeholder: current.announce_set ? 'stored — leave blank to keep' : 'https://tracker/PASSKEY/announce',
      });
      const uploadURL = el('input', { type: 'url', value: current.upload_url || '' });
      const minDescription = el('input', { type: 'number', min: '0',
        value: String(current.min_description || 0) });
      const titleFormat = el('textarea', { rows: '2', placeholder: defaults.title_format });
      titleFormat.value = current.title_format || '';
      const description = el('textarea', { rows: '10', placeholder: 'leave blank for the built-in default' });
      description.value = current.description || '';
      const rules = el('textarea', { rows: '3',
        placeholder: "the tracker's own wording, so it is in front of you at upload time" });
      rules.value = current.rules || '';

      fill(body,
        el('label', { class: 'checkbox' }, enabled,
          el('span', {}, 'Offer uploads to this tracker')),

        el('div', { class: 'field-row' },
          el('label', {}, 'Source flag', sourceFlag),
          el('label', {}, 'Minimum description length', minDescription)),
        el('p', { class: 'hint' },
          'The source flag goes inside the torrent, so setting it changes the infohash — '
          + 'which is exactly what trackers that require a unique hash want.'),

        el('label', { class: 'checkbox' }, setPrivate, el('span', {}, 'Mark the torrent private')),

        el('label', {}, 'Your announce URL for this tracker', announce),
        el('p', { class: 'hint' },
          'Optional: most trackers write their own in on upload. It carries your passkey, '
          + 'so it is encrypted at rest and never sent back to this page.',
          current.announce_set
            ? el('button', {
              class: 'small ghost',
              onClick: async (e) => {
                e.preventDefault();
                try {
                  await api.del(`trackers/${encodeURIComponent(tracker.slug)}/upload/announce`);
                  announce.placeholder = 'https://tracker/PASSKEY/announce';
                  toast('ok', 'Announce URL cleared');
                } catch (err) { reportError(err, 'Could not clear it'); }
              },
            }, 'Clear stored URL')
            : null),

        el('label', {}, 'Upload form URL', uploadURL),
        el('label', {}, 'Title template', titleFormat),
        el('label', {}, 'Description template (BBCode)', description),
        el('p', { class: 'hint' },
          'Go template syntax. Available: .Name .Title .SizeHuman .FileCount .Files '
          + '(.Name .SizeHuman) .MoreFiles .MediaInfo .NFO .Screenshots .Notes .Category '
          + '.Tracker.Name .From. Functions: bytes upper lower join trim.'),
        el('label', {}, 'Tracker rules, for your own reference', rules));

      return () => ({
        enabled: enabled.checked,
        source_flag: sourceFlag.value.trim(),
        set_private: setPrivate.checked,
        announce_url: announce.value.trim(),
        upload_url: uploadURL.value.trim(),
        min_description: Number(minDescription.value) || 0,
        title_format: titleFormat.value,
        description: description.value,
        rules: rules.value,
      });
    },
  });
  if (!result) return;

  try {
    await api.put(`trackers/${encodeURIComponent(tracker.slug)}/upload`, result);
    toast('ok', 'Upload rules saved');
  } catch (err) {
    reportError(err, 'Could not save the rules');
  }
}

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
