// The workbench: building a recipe for a tracker on no known software, by
// trying each part of it on the site — see tm/sites/workbench.py.
//
//   Log in    load the login page, pick its form and fields, try the login
//   Pages     load each page, see its "label: value" pairs, use one as a
//             figure; capture a value (your id) for a later page's address
//   Figures   where each figure is; "Test the recipe" runs it all afresh
//
// Nothing is saved here: the Site account card's Save stores the recipe.

import { el, fill } from './dom.js';
import { api } from './api.js';
import * as fmt from './format.js';
import { reportError } from './actions.js';

export const FIGURE_NAMES = {
  uploaded: 'Uploaded',
  downloaded: 'Downloaded',
  ratio: 'Ratio',
  required_ratio: 'Required ratio',
  buffer: 'Buffer',
  bonus: 'Bonus',
  seeding: 'Seeding',
  leeching: 'Leeching',
  hit_and_runs: 'Hit and runs',
};

// Where each built-in engine logs in and reads, to start a recipe from
// when that engine could not find the figures.
export const ENGINE_HINTS = {
  gazelle: { login: '/login.php', pages: ['/index.php'] },
  unit3d: { login: '/login', pages: ['/'] },
  xbtit: { login: '/index.php?page=login', pages: ['/index.php', '/index.php?page=usercp'] },
};

function blank(hint) {
  return {
    login: { url: hint?.login || '/login.php', form: 0, username_field: '', password_field: '' },
    logged_in: 'logout',
    steps: (hint?.pages || ['/']).map((url) => ({ url, captures: {} })),
    fields: {},
  };
}

/** The workbench for a tracker. ``form()`` gives the account as the card's
 *  form holds it (site, way in, username, secret, FlareSolverr);
 *  ``recipe()`` on the result is the recipe to save. */
export function workbench(tracker, existing, form, hint = null) {
  const enc = encodeURIComponent(tracker.slug);
  const recipe = existing ? structuredClone(existing) : blank(hint);
  recipe.login = recipe.login || blank(hint).login;
  // The last page loaded for each step, for its pairs and live captures.
  const loaded = [];
  let tested = null;

  const body = (extra) => ({ ...form(), logged_in: recipe.logged_in, ...extra });
  // Spelled out: the API contract test reads these paths.
  const post = {
    page: (extra) => api.post(`trackers/${enc}/workbench/page`, body(extra)),
    login: (extra) => api.post(`trackers/${enc}/workbench/login`, body(extra)),
    explain: (extra) => api.post(`trackers/${enc}/workbench/explain`, body(extra)),
  };

  const root = el('div', { class: 'workbench', id: 'workbench' });
  const loginBox = el('div');
  const stepsBox = el('div');
  const figuresBox = el('div');
  const report = el('div', { class: 'wb-report', 'aria-live': 'polite' });

  // ── Log in ──────────────────────────────────────────────────────────────

  function renderLogin() {
    const cookie = form().auth === 'cookie';
    const marker = el('input', { type: 'text', value: recipe.logged_in, 'aria-label': 'Logged-in text' });
    marker.addEventListener('input', () => { recipe.logged_in = marker.value.trim() || 'logout'; });
    const result = el('div', { class: 'wb-result' });
    const markerRow = el('label', {}, 'Text only a logged-in page has', marker);
    if (cookie) {
      recipe.login = null;
      fill(loginBox, el('h3', {}, '1. Log in'), markerRow,
        el('p', { class: 'hint' }, 'With a pasted cookie there is no login: load a page below to check it is still logged in.'));
      return;
    }
    recipe.login = recipe.login || blank(hint).login;
    const url = el('input', { type: 'text', value: recipe.login.url, 'aria-label': 'Login page' });
    url.addEventListener('input', () => { recipe.login.url = url.value.trim(); });
    const load = async () => {
      fill(result, el('p', { class: 'hint' }, 'Loading…'));
      try {
        const page = await post.page({ url: recipe.login.url, session: false });
        showForms(page, result);
      } catch (err) {
        fill(result, el('p', { class: 'error-text' }, err.message));
      }
    };
    fill(loginBox,
      el('h3', {}, '1. Log in'),
      el('label', {}, 'Login page', el('div', { class: 'inline-form' }, url,
        el('button', { class: 'small', type: 'button', onClick: load }, 'Load'))),
      markerRow,
      result);
    if (recipe.login.username_field) showChosen(result);
  }

  function showForms(page, result) {
    const usable = page.forms.filter((f) => f.passwords.length);
    if (!page.forms.length) {
      fill(result, el('p', { class: 'error-text' }, `No form on ${page.final_url} (HTTP ${page.status}).`));
      return;
    }
    // The form with a password field, unless one was chosen already.
    if (!page.forms[recipe.login.form]?.passwords.length && usable.length) recipe.login.form = usable[0].index;
    const chosen = page.forms[recipe.login.form] || page.forms[0];
    recipe.login.password_field = chosen.passwords.includes(recipe.login.password_field)
      ? recipe.login.password_field : (chosen.passwords[0] || '');
    recipe.login.username_field = chosen.fields.some((f) => f.name === recipe.login.username_field)
      ? recipe.login.username_field : (chosen.texts[0] || '');
    const pick = el('select', { 'aria-label': 'Login form' }, page.forms.map((f) => el('option', {
      value: String(f.index), selected: f.index === recipe.login.form,
    }, `Form ${f.index + 1} → ${f.action || '(this page)'} · ${f.fields.map((x) => x.name).join(', ')}`)));
    pick.addEventListener('change', () => { recipe.login.form = Number(pick.value); showForms(page, result); });
    const fieldSelect = (label, key, names) => {
      const select = el('select', { 'aria-label': label },
        names.map((n) => el('option', { value: n, selected: n === recipe.login[key] }, n)));
      select.addEventListener('change', () => { recipe.login[key] = select.value; });
      return el('label', {}, label, select);
    };
    const names = chosen.fields.map((f) => f.name);
    fill(result,
      page.captcha ? el('p', { class: 'error-text' }, 'This page has a captcha: log in with a cookie instead.') : null,
      el('label', {}, 'Form', pick),
      el('div', { class: 'field-row' },
        fieldSelect('Username field', 'username_field', names),
        fieldSelect('Password field', 'password_field', chosen.passwords.length ? chosen.passwords : names)),
      el('p', { class: 'hint' }, `Its other fields (${names.filter((n) => n !== recipe.login.username_field && n !== recipe.login.password_field).join(', ') || 'none'}) are sent as the page has them.`),
      tryButton());
  }

  function showChosen(result) {
    fill(result,
      el('p', { class: 'hint' },
        `Form ${recipe.login.form + 1}: username in “${recipe.login.username_field}”, password in “${recipe.login.password_field}”. Load the page to change it.`),
      tryButton());
  }

  function tryButton() {
    const status = el('span', { class: 'hint', 'aria-live': 'polite' });
    const button = el('button', { class: 'small', type: 'button' }, 'Try login');
    button.addEventListener('click', async () => {
      status.textContent = 'Logging in…';
      try {
        const res = await post.login({ login: recipe.login });
        fill(status, res.logged_in
          ? el('span', { class: 'badge ok' }, `✓ logged in — cookies ${res.cookies.join(', ') || 'none'}`)
          : el('span', { class: 'badge danger' }, `✗ ${res.error}`));
      } catch (err) {
        fill(status, el('span', { class: 'badge danger' }, `✗ ${err.message}`));
      }
    });
    return el('div', { class: 'card-actions' }, button, status);
  }

  // ── Pages ───────────────────────────────────────────────────────────────

  function variables(before) {
    const names = ['username'];
    recipe.steps.slice(0, before).forEach((s) => names.push(...Object.keys(s.captures)));
    return names;
  }

  function renderSteps() {
    fill(stepsBox, el('h3', {}, '2. Pages'),
      recipe.steps.map((step, i) => stepCard(step, i)),
      el('button', {
        class: 'small', type: 'button',
        onClick: () => { recipe.steps.push({ url: '', captures: {} }); renderSteps(); renderFigures(); },
      }, 'Add a page'));
  }

  function stepCard(step, i) {
    const url = el('input', { type: 'text', value: step.url, 'aria-label': `Page ${i + 1} address` });
    url.addEventListener('input', () => { step.url = url.value.trim(); });
    const result = el('div', { class: 'wb-result' });
    const load = async () => {
      fill(result, el('p', { class: 'hint' }, 'Loading…'));
      // The page's address with what is known filled in: {username}, and
      // earlier captures as the last load found them.
      const known = { username: form().username };
      loaded.slice(0, i).forEach((p) => Object.assign(known, p?.captured || {}));
      const address = step.url.replace(/\{([a-z_][a-z0-9_]*)\}/g, (m, name) => known[name] ?? m);
      try {
        const page = await post.page({ url: address, session: true });
        page.captured = {};
        loaded[i] = page;
        showPage(step, i, page, result);
      } catch (err) {
        fill(result, el('p', { class: 'error-text' }, err.message));
      }
    };
    const remove = el('button', {
      class: 'small ghost', type: 'button', disabled: recipe.steps.length === 1,
      onClick: () => {
        recipe.steps.splice(i, 1);
        loaded.splice(i, 1);
        for (const rule of Object.values(recipe.fields)) if (rule.step >= i) rule.step = Math.max(0, rule.step - 1);
        renderSteps();
        renderFigures();
      },
    }, 'Remove');
    if (loaded[i]) queueMicrotask(() => showPage(step, i, loaded[i], result));
    return el('section', { class: 'wb-step', 'data-step': String(i) },
      el('div', { class: 'wb-step-head' }, el('b', {}, `Page ${i + 1}`), remove),
      el('div', { class: 'inline-form' }, url,
        el('button', { class: 'small', type: 'button', onClick: load }, 'Load')),
      el('p', { class: 'hint' }, `It may use ${variables(i).map((v) => `{${v}}`).join(', ')}.`),
      result);
  }

  function showPage(step, i, page, result) {
    const head = el('p', { class: 'hint' },
      `HTTP ${page.status} · ${page.final_url} · `,
      page.logged_in
        ? el('span', { class: 'badge ok' }, 'logged in')
        : el('span', { class: 'badge warn' }, `no “${recipe.logged_in}”: not logged in?`),
      page.title ? ` · ${page.title}` : '');
    const pairs = page.candidates.length
      ? el('div', { class: 'table-scroll' }, el('table', { class: 'grid wb-pairs' },
        el('thead', {}, el('tr', {}, el('th', {}, 'Label'), el('th', {}, 'Value'), el('th', {}, 'Use as'))),
        el('tbody', {}, page.candidates.map((c) => {
          const use = el('select', { 'aria-label': `Use “${c.label}” as` },
            el('option', { value: '' }, '—'),
            Object.entries(FIGURE_NAMES).map(([key, name]) => el('option', {
              value: key,
              selected: recipe.fields[key]?.step === i && recipe.fields[key]?.pattern === c.label,
            }, name)));
          use.addEventListener('change', () => {
            for (const [key, rule] of Object.entries(recipe.fields)) {
              if (rule.step === i && rule.pattern === c.label && rule.kind === 'label') delete recipe.fields[key];
            }
            if (use.value) recipe.fields[use.value] = { step: i, kind: 'label', pattern: c.label };
            renderFigures();
          });
          return el('tr', { 'data-label': c.label },
            el('td', {}, c.label, c.guess && !Object.keys(recipe.fields).includes(c.guess)
              ? el('span', { class: 'hint' }, ` (${FIGURE_NAMES[c.guess]}?)`) : null),
            el('td', { class: 'mono' }, c.value),
            el('td', {}, use));
        }))))
      : el('p', { class: 'hint' }, 'No label/value pair found on this page: use a regex rule below.');
    fill(result, head, page.error ? el('p', { class: 'error-text' }, page.error) : null,
      pairs, capturesEditor(step, i, page),
      el('details', {}, el('summary', {}, 'The page\'s text'), el('pre', { class: 'lib-text' }, page.text)));
  }

  function capturesEditor(step, i, page) {
    const rows = el('div', { class: 'wb-captures' });
    const draw = () => {
      page.captured = {};
      fill(rows, Object.entries(step.captures).map(([name, pattern]) => {
        let found = '';
        try {
          const match = new RegExp(pattern, 'i').exec(page.raw || '');
          found = match && match[1] !== undefined ? match[1] : '';
        } catch {
          found = '';
        }
        if (found) page.captured[name] = found;
        return el('div', { class: 'inline-form', 'data-capture': name },
          el('span', { class: 'mono' }, `{${name}}`),
          el('span', { class: 'mono wb-pattern' }, pattern),
          found ? el('span', { class: 'badge ok' }, `= ${found}`) : el('span', { class: 'badge warn' }, 'nothing'),
          el('button', {
            class: 'small ghost', type: 'button',
            onClick: () => { delete step.captures[name]; draw(); },
          }, 'Remove'));
      }));
    };
    const name = el('input', { type: 'text', placeholder: 'user_id', 'aria-label': 'Capture name' });
    const pattern = el('input', { type: 'text', placeholder: 'userdetails\\.php\\?id=(\\d+)', 'aria-label': 'Capture regex' });
    const add = el('button', { class: 'small', type: 'button' }, 'Add capture');
    add.addEventListener('click', () => {
      const key = name.value.trim();
      if (!/^[a-z_][a-z0-9_]*$/.test(key) || !pattern.value.trim()) {
        reportError(new Error('a name (lowercase, _, digits) and a regex with a (group)'), 'Cannot add it');
        return;
      }
      step.captures[key] = pattern.value.trim();
      name.value = '';
      pattern.value = '';
      draw();
      renderSteps();
    });
    draw();
    return el('div', {},
      el('p', { class: 'hint' }, 'Capture a value on this page — its first (group), over the page\'s HTML — for a later page\'s address.'),
      rows,
      el('div', { class: 'inline-form' }, name, pattern, add));
  }

  // ── Figures ─────────────────────────────────────────────────────────────

  function renderFigures() {
    const found = new Map((tested?.fields || []).map((f) => [f.figure, f]));
    fill(figuresBox, el('h3', {}, '3. Figures'),
      el('div', { class: 'table-scroll' }, el('table', { class: 'grid wb-figures' },
        el('thead', {}, el('tr', {},
          el('th', {}, 'Figure'), el('th', {}, 'Page'), el('th', {}, 'By'), el('th', {}, 'Label or regex'),
          el('th', {}, 'Found'))),
        el('tbody', {}, Object.entries(FIGURE_NAMES).map(([key, name]) => {
          const rule = recipe.fields[key];
          const page = el('select', { 'aria-label': `${name} page` },
            recipe.steps.map((s, i) => el('option', { value: String(i), selected: rule?.step === i }, String(i + 1))));
          const kind = el('select', { 'aria-label': `${name} rule` },
            el('option', { value: 'label', selected: !rule || rule.kind === 'label' }, 'label'),
            el('option', { value: 'regex', selected: rule?.kind === 'regex' }, 'regex'));
          const pattern = el('input', { type: 'text', value: rule?.pattern || '', 'aria-label': `${name} pattern`,
            placeholder: kind.value === 'regex' ? 'Ratio:\\s*([\\d.]+)' : 'the label, as the page writes it' });
          const sync = () => {
            if (!pattern.value.trim()) delete recipe.fields[key];
            else recipe.fields[key] = { step: Number(page.value), kind: kind.value, pattern: pattern.value.trim() };
          };
          for (const input of [page, kind, pattern]) input.addEventListener('change', sync);
          pattern.addEventListener('input', sync);
          const result = found.get(key);
          return el('tr', { 'data-figure': key },
            el('td', {}, name), el('td', {}, page), el('td', {}, kind), el('td', {}, pattern),
            el('td', {}, !result ? el('span', { class: 'hint' }, rule ? 'not tested' : '—')
              : result.error ? el('span', { class: 'badge warn', title: result.error }, 'missed')
                : el('span', { class: 'mono' }, formatValue(key, result.value))));
        })))),
      el('div', { class: 'card-actions' },
        el('button', { class: 'small primary', type: 'button', onClick: test }, 'Test the recipe')),
      report);
  }

  function formatValue(key, value) {
    if (value === null || value === undefined) return '∞';
    return ['uploaded', 'downloaded', 'buffer'].includes(key) ? fmt.bytes(value) : String(value);
  }

  async function test() {
    fill(report, el('p', { class: 'hint' }, 'Running it afresh: logging in, reading each page…'));
    try {
      tested = await post.explain({ recipe: toSave() });
    } catch (err) {
      fill(report, el('p', { class: 'error-text' }, err.message));
      return;
    }
    renderFigures();
    fill(report,
      tested.login ? el('p', {}, el('span', { class: 'badge ok' }, '✓ logged in')) : null,
      el('ol', { class: 'wb-steps' }, tested.steps.map((s) => el('li', {},
        el('span', { class: 'mono' }, s.url), ` → HTTP ${s.status || '—'} `,
        s.logged_in ? el('span', { class: 'badge ok' }, 'logged in') : el('span', { class: 'badge warn' }, 'not logged in'),
        Object.keys(s.captures).length
          ? ` · ${Object.entries(s.captures).map(([k, v]) => `{${k}} = ${v}`).join(', ')}` : '',
        s.error ? el('div', { class: 'error-text' }, s.error) : null))),
      tested.error ? el('p', { class: 'error-text', role: 'status' }, tested.error)
        : el('p', { class: 'hint' }, 'Save to keep it; the daily reading runs it from then on.'));
  }

  function toSave() {
    const out = structuredClone(recipe);
    if (form().auth === 'cookie') out.login = null;
    return out;
  }

  root.append(
    el('p', { class: 'hint' },
      'Build how tm reads this site: its login, the pages with your figures, and where each figure is. '
      + 'Try each part as you go; nothing is kept until you Save.'),
    loginBox, stepsBox, figuresBox);
  renderLogin();
  renderSteps();
  renderFigures();

  return {
    node: root,
    recipe: toSave,
    /** The way in changed: the login step follows. */
    refresh: renderLogin,
  };
}
