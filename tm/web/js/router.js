// Routing: one URL per page, and real history navigation.
//
// The path says which page you are on; the query says what you are looking
// at within it. So /torrents?risk=breached is one page with a filter, not
// two pages — which is what makes back and forward behave the way a reader
// expects: moving between pages steps through history, adjusting a filter
// does not fill history with keystrokes.
//
// The base URL is derived from this module's own location rather than
// assumed to be "/". A reverse proxy serving the app under a subpath needs
// no configuration on this side, and nothing has to be templated into the
// HTML — which matters, because these files are served byte-for-byte as
// they are committed.

const ROUTES = ['overview', 'torrents', 'library', 'trackers', 'content', 'search', 'cross-seed', 'settings'];
const DEFAULT_ROUTE = 'overview';

// Pages that address something within them: /content/<group key>,
// /library/<category>/<subcategory>, /library/work/<id>, /library/unsorted,
// and /settings/<tab>.
const WITH_PARAM = new Set(['content', 'library', 'settings']);

// import.meta.url is this file at <base>/js/router.js, so its grandparent
// is the application root.
const BASE = new URL('../', import.meta.url);

const listeners = new Set();
let current = null;

/** The application's absolute base URL, always ending in a slash. */
export function base() { return BASE; }

/** Resolve a path against the application root. */
export function resolve(path) {
  return new URL(String(path).replace(/^\//, ''), BASE);
}

/** Every known page, for the nav and for validation. */
export function routes() { return ROUTES.slice(); }

/** Parse a location into a route. Unknown pages fall back to the default
 *  rather than rendering nothing. */
export function parse(location = window.location) {
  const basePath = BASE.pathname;
  let path = location.pathname;
  if (path.startsWith(basePath)) path = path.slice(basePath.length);
  path = path.replace(/^\/+|\/+$/g, '');

  const [first, ...rest] = path ? path.split('/') : [];
  const view = ROUTES.includes(first) ? first : DEFAULT_ROUTE;
  const param = WITH_PARAM.has(view) && rest.length
    ? decodeURIComponent(rest.join('/'))
    : '';

  return { view, param, query: new URLSearchParams(location.search) };
}

/** Build the URL for a page. */
export function href(view, { param = '', query = null } = {}) {
  let path = ROUTES.includes(view) ? view : DEFAULT_ROUTE;
  // Each segment is encoded on its own, so /library/video/movies stays a
  // readable path rather than becoming /library/video%2Fmovies.
  if (param && WITH_PARAM.has(path)) {
    path += `/${String(param).split('/').map(encodeURIComponent).join('/')}`;
  }

  const url = resolve(path);
  if (query) {
    const search = query instanceof URLSearchParams ? query.toString() : String(query);
    if (search) url.search = search;
  }
  return url.pathname + url.search;
}

/** Go to a page.
 *
 *  `replace` is for changes that are not navigation — adjusting a filter,
 *  say. Pushing those would make Back step backwards through someone's
 *  typing instead of returning them to the page they came from. */
export function navigate(view, { param = '', query = null, replace = false } = {}) {
  const target = href(view, { param, query });
  if (target === window.location.pathname + window.location.search) {
    // Nothing moved; still notify, because the caller may be reacting to
    // state that changed underneath an identical URL.
    return emit();
  }
  if (replace) window.history.replaceState(null, '', target);
  else window.history.pushState(null, '', target);
  return emit();
}

/** Rewrite only the query of the current page, without a history entry. */
export function setQuery(query) {
  const route = parse();
  return navigate(route.view, { param: route.param, query, replace: true });
}

/** Subscribe to route changes. */
export function onChange(fn) {
  listeners.add(fn);
  return () => listeners.delete(fn);
}

function emit() {
  current = parse();
  for (const fn of listeners) fn(current);
  return current;
}

/** The route as of the last change. */
export function route() { return current || parse(); }

/** Start routing: handle Back and Forward, and intercept in-app links.
 *
 *  Links are intercepted rather than handled by click handlers so that a
 *  page is a real anchor — middle-click, ctrl-click and "copy link" all
 *  work, and the status bar shows where it goes. */
export function start() {
  window.addEventListener('popstate', () => emit());

  document.addEventListener('click', (event) => {
    if (event.defaultPrevented || event.button !== 0) return;
    if (event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return;

    const link = event.target.closest('a[data-route]');
    if (!link) return;

    const url = new URL(link.href, window.location.href);
    if (url.origin !== window.location.origin) return;

    event.preventDefault();
    if (url.pathname + url.search === window.location.pathname + window.location.search) {
      return;
    }
    window.history.pushState(null, '', url.pathname + url.search);
    emit();
  });

  return emit();
}
