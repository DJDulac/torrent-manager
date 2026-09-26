// BBCode, as the imported descriptions are written, turned into DOM nodes.
//
// Never HTML: every node is created here, text goes in as text, and a link
// or an image is only made from an http(s) URL. A tag this does not know —
// and release names are full of them, [BDX], [FR], [Philcap] — stays in
// as the text it is.

import { el } from './dom.js';

// Tags that wrap content, and the element each becomes.
const WRAP = {
  b: () => el('strong'),
  i: () => el('em'),
  u: () => el('u'),
  s: () => el('del'),
  center: () => el('div', { class: 'bb-center' }),
  left: () => el('div', { class: 'bb-left' }),
  right: () => el('div', { class: 'bb-right' }),
  justify: () => el('div', { class: 'bb-justify' }),
  quote: () => el('blockquote', { class: 'bb-quote' }),
  code: () => el('pre', { class: 'bb-code' }),
  table: () => el('div', { class: 'table-scroll' }, el('table', { class: 'bb-table' })),
  tr: () => el('tr'),
  td: () => el('td'),
  th: () => el('th'),
  list: () => el('ul'),
  color: (arg) => {
    const span = el('span');
    if (arg && CSS.supports('color', arg)) span.style.color = arg;
    return span;
  },
  size: (arg) => {
    const span = el('span');
    const n = Number(arg);
    if (Number.isFinite(n) && n > 0) {
      // 1–7 is the classic scale; anything larger is pixels, kept readable.
      span.style.fontSize = n <= 7 ? `${[0.7, 0.85, 1, 1.15, 1.35, 1.7, 2.1][Math.round(n) - 1] || 1}em`
        : `${Math.min(Math.max(n, 10), 32)}px`;
    }
    return span;
  },
  spoiler: (arg) => el('details', { class: 'bb-spoiler' }, el('summary', {}, arg || 'Spoiler')),
  url: () => null, // built from its content; see below
};
// Their content is taken as it is, never parsed.
const RAW = new Set(['img', 'code']);
// Tags that stand alone.
const VOID = new Set(['hr', '*']);

const TAG = /\[(\/?)([a-z*]+)(?:=("[^"\]]*"|[^\]]*))?(?:\s[^\]]*)?\]/gi;

/** A URL safe to put in an href or src, or ''. */
export function safeURL(text) {
  const value = String(text || '').trim().replace(/^"|"$/g, '');
  try {
    const url = new URL(value);
    return url.protocol === 'http:' || url.protocol === 'https:' ? url.href : '';
  } catch {
    return '';
  }
}

/** Parse into a tree of { tag, arg, children } and strings. */
export function parse(text) {
  const root = { tag: '', arg: '', children: [] };
  const stack = [root];
  const top = () => stack[stack.length - 1];
  const source = String(text || '').replace(/\r\n?/g, '\n');
  let last = 0;
  TAG.lastIndex = 0;
  for (let m = TAG.exec(source); m; m = TAG.exec(source)) {
    const [whole, closing, rawName, rawArg = ''] = m;
    const name = rawName.toLowerCase();
    const known = name in WRAP || RAW.has(name) || VOID.has(name);
    if (!known) continue;
    if (m.index > last) top().children.push(source.slice(last, m.index));
    last = m.index + whole.length;
    const arg = rawArg.replace(/^"|"$/g, '');

    if (closing) {
      const at = stack.findLastIndex((n) => n.tag === name);
      if (at <= 0) { top().children.push(whole); continue; }
      stack.length = at;
      continue;
    }
    if (RAW.has(name)) {
      const end = source.toLowerCase().indexOf(`[/${name}]`, last);
      if (end < 0) { top().children.push(whole); continue; }
      top().children.push({ tag: name, arg, children: [source.slice(last, end)] });
      last = end + name.length + 3;
      TAG.lastIndex = last;
      continue;
    }
    if (name === '*') {
      // A list item runs to the next one, or to the end of the list.
      if (top().tag === '*') stack.pop();
      const item = { tag: '*', arg: '', children: [] };
      top().children.push(item);
      stack.push(item);
      continue;
    }
    if (VOID.has(name)) { top().children.push({ tag: name, arg, children: [] }); continue; }
    const node = { tag: name, arg, children: [] };
    top().children.push(node);
    stack.push(node);
  }
  if (last < source.length) top().children.push(source.slice(last));
  return root;
}

// How an image is treated: shown, left out, or held back with a note.
// Set for the length of one render().
let policy = { decide: () => 'allowed', onHeld: () => {} };

/** Render BBCode into a fragment of DOM nodes.
 *
 *  ``decide(url)`` says what to do with each image — ``allowed`` loads it,
 *  ``blocked`` leaves it out, anything else holds it back, unrequested, and
 *  reports its host to ``onHeld``. By default every image is allowed. */
export function render(text, { decide, onHeld } = {}) {
  const fragment = document.createDocumentFragment();
  policy = { decide: decide || (() => 'allowed'), onHeld: onHeld || (() => {}) };
  try {
    append(fragment, parse(text).children, '');
  } finally {
    policy = { decide: () => 'allowed', onHeld: () => {} };
  }
  return fragment;
}

// Inside these, line breaks between cells are layout, not content.
const STRUCTURAL = new Set(['table', 'tr', 'list']);

function append(parent, children, within) {
  for (const child of children) {
    if (typeof child === 'string') {
      if (STRUCTURAL.has(within) && !child.trim()) continue;
      child.split('\n').forEach((line, i) => {
        if (i) parent.append(el('br'));
        if (line) parent.append(line);
      });
      continue;
    }
    const node = build(child);
    if (node) parent.append(node);
  }
}

function build(node) {
  const { tag, arg, children } = node;
  if (tag === 'hr') return el('hr');
  if (tag === 'img') {
    const src = safeURL(children[0]);
    if (!src) return null;
    const decision = policy.decide(src);
    if (decision === 'allowed') return image(src);
    if (decision === 'blocked') return null;
    const host = new URL(src).hostname;
    policy.onHeld(host);
    // Nothing is requested from the site: a note in the image's place.
    return el('span', { class: 'bb-img-held', title: src }, `image from ${host} not loaded`);
  }
  if (tag === 'code') return el('pre', { class: 'bb-code' }, children[0] || '');
  if (tag === '*') {
    const li = el('li');
    append(li, children, '*');
    return li;
  }
  if (tag === 'url') {
    const plain = children.length === 1 && typeof children[0] === 'string' ? children[0] : '';
    const href = safeURL(arg || plain);
    const holder = href ? el('a', { href, target: '_blank', rel: 'noreferrer noopener' }) : el('span');
    append(holder, children, tag);
    return holder;
  }
  const made = WRAP[tag](arg);
  // A table is wrapped for scrolling; its rows go in the table itself.
  append(tag === 'table' ? made.querySelector('table') : made, children, tag);
  return made;
}

function image(src) {
  return el('img', {
    src,
    alt: '',
    loading: 'lazy',
    // The image host learns nothing about which page asked for it.
    referrerpolicy: 'no-referrer',
    class: 'bb-img',
    onError: (e) => e.target.replaceWith(el('a', {
      href: src, target: '_blank', rel: 'noreferrer noopener', class: 'hint',
    }, '[image unavailable]')),
  });
}

/** Every image in a text, in order: { src, href } where href is the link
 *  wrapped around it, if any — often the full-size version of a thumbnail.
 *  Bare image URLs on a line of their own count too: pasted screenshot
 *  lists are often just that. */
export function images(text) {
  const out = [];
  const walk = (node, link) => {
    for (const child of node.children) {
      if (typeof child === 'string') {
        if (node.tag === '' || node.tag === 'center') {
          for (const line of child.split('\n')) {
            const bare = line.trim();
            if (/^https?:\/\/\S+\.(?:png|jpe?g|gif|webp)(?:\?\S*)?$/i.test(bare)) {
              const src = safeURL(bare);
              if (src) out.push({ src, href: link || '' });
            }
          }
        }
        continue;
      }
      if (child.tag === 'img') {
        const src = safeURL(child.children[0]);
        if (src) out.push({ src, href: link || '' });
      } else if (child.tag === 'url') {
        walk(child, safeURL(child.arg) || link);
      } else {
        walk(child, link);
      }
    }
  };
  walk(parse(text), '');
  return out;
}
