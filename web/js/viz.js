// Chart primitives: hand-written inline SVG, no charting library.
//
// The palette, mark specs and interaction rules these follow are recorded
// in web/css/viz.css. Two obligations from validating the palette against
// this app's surfaces shape the API here: every distribution bar returns a
// table-view twin alongside the bar, and status colours always travel with
// a glyph and a label.

import { el, fill } from './dom.js';

const SVG = 'http://www.w3.org/2000/svg';

let uid = 0;
const nextID = (prefix) => `${prefix}-${(uid += 1)}`;

/** Create an SVG element with attributes. */
export function svg(tag, attrs = {}, ...children) {
  const node = document.createElementNS(SVG, tag);
  for (const [key, value] of Object.entries(attrs)) {
    if (value === null || value === undefined || value === false) continue;
    node.setAttribute(key, String(value));
  }
  for (const child of children.flat()) {
    if (child === null || child === undefined || child === false) continue;
    node.appendChild(child instanceof Node ? child : document.createTextNode(String(child)));
  }
  return node;
}

/** Rough text width, for deciding whether a direct label fits at all.
    Deliberately conservative: a label that would not fit is dropped to the
    legend and the table view rather than clipped. */
export function approxTextWidth(text, fontSize) {
  return String(text).length * fontSize * 0.58;
}

// ── Axis ticks ────────────────────────────────────────────────────────────

const UNITS = [
  { div: 1024 ** 4, unit: 'TiB' },
  { div: 1024 ** 3, unit: 'GiB' },
  { div: 1024 ** 2, unit: 'MiB' },
  { div: 1024, unit: 'KiB' },
  { div: 1, unit: 'B' },
];
const STEPS = [1, 2, 5, 10, 20, 25, 50, 100, 200, 250, 500, 1000];

/** Byte-axis ticks rounded to clean numbers in a single unit, so the axis
    carries the values that are not directly labelled. */
export function byteAxis(max, targetLines = 4) {
  if (!Number.isFinite(max) || max <= 0) {
    return { ticks: [0, 1], unit: 'B', div: 1, top: 1, label: (v) => `${v} B` };
  }
  const chosen = UNITS.find((u) => max / u.div >= 1) || UNITS[UNITS.length - 1];
  const scaled = max / chosen.div;
  const step = STEPS.find((s) => scaled / s <= targetLines) || STEPS[STEPS.length - 1];

  const ticks = [];
  for (let v = 0; v <= scaled + step * 0.001; v += step) ticks.push(v);
  if (ticks[ticks.length - 1] < scaled) ticks.push(ticks[ticks.length - 1] + step);

  return {
    ticks,
    unit: chosen.unit,
    div: chosen.div,
    top: ticks[ticks.length - 1],
    label: (v) => `${Number.isInteger(v) ? v : v.toFixed(1)} ${chosen.unit}`,
  };
}

// ── Sparkline ─────────────────────────────────────────────────────────────

/** A 12-point sparkline for a stat tile: de-emphasis hue, current period
    in the accent. No axes, no labels — the tile's value is the number. */
export function sparkline(values, { width = 160, height = 28 } = {}) {
  const points = values.slice(-12);
  if (points.length < 2) return null;

  const max = Math.max(...points, 1);
  const stepX = width / (points.length - 1);
  const y = (v) => height - 3 - (v / max) * (height - 6);
  const coords = points.map((v, i) => [i * stepX, y(v)]);
  const d = coords.map(([x, yy], i) => `${i ? 'L' : 'M'}${x.toFixed(1)},${yy.toFixed(1)}`).join(' ');
  const [lastX, lastY] = coords[coords.length - 1];

  return svg('svg', {
    viewBox: `0 0 ${width} ${height}`, preserveAspectRatio: 'none',
    'aria-hidden': 'true', focusable: 'false',
  },
    svg('path', { d, fill: 'none', stroke: 'var(--viz-deemph)', 'stroke-width': 2, 'stroke-linecap': 'round' }),
    svg('circle', { cx: lastX, cy: lastY, r: 2.5, fill: 'var(--seq-450)' }));
}

// ── Stat tile ─────────────────────────────────────────────────────────────

/** A stat tile: label, value, optional delta and trend. */
export function tile({ label, value, delta, deltaDirection, trend, meter }) {
  return el('div', { class: 'tile' },
    el('div', { class: 'tile-label' }, label),
    el('div', { class: 'tile-value' }, value),
    delta ? el('div', { class: `tile-delta ${deltaDirection || ''}` }, delta) : null,
    meter || null,
    trend && trend.length >= 2 ? sparkline(trend) : null);
}

/** A meter: one ratio against a limit. The fill carries severity and the
    track is a lighter step of the same ramp, so state reads across the
    whole bar rather than only where it is filled. */
export function meter(fraction, state) {
  const pct = Math.max(0, Math.min(1, fraction)) * 100;
  return el('div', { class: 'meter', dataset: { state: state || 'ok' } },
    el('div', { class: 'track' }, el('div', { class: 'fill', style: `width:${pct.toFixed(1)}%` })));
}

// ── Distribution bar ──────────────────────────────────────────────────────

/** One stacked bar for part-to-whole, plus the legend and the table view
    that make it readable without relying on colour.
    `slices` is [{ key, label, value, color, glyph }] in fixed order. */
export function distribution(slices, { total, valueLabel = (v) => String(v), width = 720, height = 24 } = {}) {
  const present = slices.filter((s) => s.value > 0);
  const sum = total !== undefined ? total : present.reduce((n, s) => n + s.value, 0);

  const bar = svg('svg', {
    viewBox: `0 0 ${width} ${height}`, preserveAspectRatio: 'none',
    role: 'img', 'aria-label': present.map((s) => `${s.label}: ${s.value}`).join(', ') || 'no data',
  });

  if (sum > 0) {
    // A rounded clip on the whole bar gives the outer data-ends their 4px
    // radius while internal joins stay square, without stroking anything.
    const clip = nextID('dist-clip');
    bar.appendChild(svg('defs', {},
      svg('clipPath', { id: clip }, svg('rect', { x: 0, y: 0, width, height, rx: 4 }))));

    const group = svg('g', { 'clip-path': `url(#${clip})` });
    let x = 0;
    present.forEach((slice, i) => {
      const w = (slice.value / sum) * width;
      // A 2px surface gap separates touching fills. The last segment keeps
      // its full width so the bar ends flush.
      const drawn = i === present.length - 1 ? w : Math.max(0, w - 2);
      group.appendChild(svg('rect', {
        x, y: 0, width: drawn, height, fill: slice.color,
      }));

      // Direct labels are mandatory relief for the sub-3:1 light slots, but
      // only where the text actually fits with padding: a clipped label is
      // worse than none, and the table view keeps every value reachable.
      const text = valueLabel(slice.value);
      if (drawn >= approxTextWidth(text, 11) + 16) {
        group.appendChild(svg('text', {
          x: x + drawn / 2, y: height / 2 + 4,
          'text-anchor': 'middle', 'font-size': 11, 'font-weight': 600,
          fill: readableInk(slice.color),
        }, text));
      }
      x += w;
    });
    bar.appendChild(group);
  }

  const legend = el('div', { class: 'dist-legend' },
    slices.map((slice) => el('div', { class: 'item' },
      // Status slices carry a glyph as well as the swatch, so colour is
      // never the only channel.
      slice.glyph ? el('span', { class: 'glyph', style: `color:${slice.color}`, 'aria-hidden': 'true' }, slice.glyph) : null,
      el('span', { class: 'swatch', style: `background:${slice.color}` }),
      el('span', {}, slice.label),
      el('span', { class: 'count' }, valueLabel(slice.value)))));

  return el('div', { class: 'dist' },
    bar,
    legend,
    tableView('Show as a table', ['Class', 'Count', 'Share'],
      slices.map((s) => [
        s.label,
        valueLabel(s.value),
        sum > 0 ? `${((s.value / sum) * 100).toFixed(1)}%` : '—',
      ])));
}

/** White or ink, by the fill's luminance, for a label set inside a fill. */
function readableInk(color) {
  const probe = document.createElement('span');
  probe.style.color = color;
  document.body.appendChild(probe);
  const rgb = getComputedStyle(probe).color.match(/\d+/g) || [0, 0, 0];
  probe.remove();
  const [r, g, b] = rgb.map(Number).map((c) => {
    const s = c / 255;
    return s <= 0.04045 ? s / 12.92 : ((s + 0.055) / 1.055) ** 2.4;
  });
  return 0.2126 * r + 0.7152 * g + 0.0722 * b > 0.45 ? '#0b0b0b' : '#ffffff';
}

/** The table-view twin every chart ships, so no value is gated behind a
    hover. */
export function tableView(summary, headers, rows) {
  return el('details', { class: 'table-view' },
    el('summary', {}, summary),
    el('table', { class: 'grid' },
      el('thead', {}, el('tr', {}, headers.map((h, i) =>
        el('th', { class: i ? 'num' : null }, h)))),
      el('tbody', {}, rows.map((row) => el('tr', {}, row.map((cell, i) =>
        el('td', { class: i ? 'num' : null }, cell)))))));
}

// ── Time-series chart ─────────────────────────────────────────────────────

const M = { top: 12, right: 60, bottom: 22, left: 52 };

/** A single-series area+line chart with a crosshair, a tooltip, an
    endpoint label and a table view.
    No legend: one series, so the title already says what is plotted.
    `points` is [{ t, value }] with t in unix seconds. */
export function timeSeries(points, { height = 190, valueLabel, timeLabel, tableLabel = 'Show as a table' } = {}) {
  const root = el('div', { class: 'chart' });
  const tooltip = el('div', { class: 'chart-tooltip', hidden: true });

  if (points.length < 2) {
    return el('div', {},
      el('p', { class: 'hint' },
        'Not enough history yet. The hourly rollup runs on the hour, so this fills in as the instance keeps polling.'));
  }

  const draw = (width) => {
    const plotW = Math.max(120, width - M.left - M.right);
    const plotH = height - M.top - M.bottom;
    const max = Math.max(...points.map((p) => p.value));
    const axis = byteAxis(max);
    const top = axis.top * axis.div;

    const x = (i) => M.left + (points.length === 1 ? 0 : (i / (points.length - 1)) * plotW);
    const y = (v) => M.top + plotH - (top > 0 ? (v / top) * plotH : 0);

    const coords = points.map((p, i) => [x(i), y(p.value)]);
    const line = coords.map(([px, py], i) => `${i ? 'L' : 'M'}${px.toFixed(1)},${py.toFixed(1)}`).join(' ');
    const base = M.top + plotH;
    const area = `M${coords[0][0].toFixed(1)},${base} ${line.slice(1)} L${coords[coords.length - 1][0].toFixed(1)},${base} Z`;

    const grid = svg('g', { class: 'grid' },
      axis.ticks.map((t) => svg('line', {
        x1: M.left, x2: M.left + plotW,
        y1: y(t * axis.div), y2: y(t * axis.div),
      })));
    const yTicks = svg('g', {},
      axis.ticks.map((t) => svg('text', {
        class: 'tick', x: M.left - 6, y: y(t * axis.div) + 3, 'text-anchor': 'end',
      }, axis.label(t))));

    // First, middle and last only: an x label per hour would collide.
    const xIndexes = [0, Math.floor((points.length - 1) / 2), points.length - 1];
    const xTicks = svg('g', {},
      xIndexes.map((i, n) => svg('text', {
        class: 'tick', x: x(i), y: height - 6,
        'text-anchor': n === 0 ? 'start' : n === 2 ? 'end' : 'middle',
      }, timeLabel(points[i].t))));

    const [endX, endY] = coords[coords.length - 1];
    const endValue = valueLabel(points[points.length - 1].value);
    const crosshair = svg('line', { class: 'crosshair', y1: M.top, y2: base, x1: 0, x2: 0, opacity: 0 });
    const cursor = svg('circle', { class: 'end-dot', r: 4, cx: 0, cy: 0, opacity: 0 });

    const chart = svg('svg', {
      viewBox: `0 0 ${width} ${height}`, width: '100%', height,
      role: 'img',
      'aria-label': `Upload per hour. Peak ${valueLabel(max)}, latest ${endValue}.`,
    },
      grid, yTicks, xTicks,
      svg('g', { class: 'axis' }, svg('line', { x1: M.left, x2: M.left + plotW, y1: base, y2: base })),
      svg('path', { class: 'area', d: area }),
      svg('path', { class: 'line', d: line }),
      crosshair,
      // The endpoint is the one direct label; the axis carries the rest.
      svg('circle', { class: 'end-dot', cx: endX, cy: endY, r: 4 }),
      svg('text', { class: 'end-label', x: endX + 8, y: endY + 4 }, endValue),
      cursor,
      svg('rect', {
        class: 'hit', x: M.left, y: M.top, width: plotW, height: plotH,
      }));

    // The crosshair finds the X: readers aim at an hour, never at a 2px
    // line, so the pointer only has to be closest.
    const nearest = (clientX) => {
      const box = chart.getBoundingClientRect();
      const ratio = (clientX - box.left) / box.width;
      const px = ratio * width;
      let best = 0;
      let bestDist = Infinity;
      coords.forEach(([cx], i) => {
        const d = Math.abs(cx - px);
        if (d < bestDist) { bestDist = d; best = i; }
      });
      return best;
    };

    const show = (i) => {
      const [cx, cy] = coords[i];
      crosshair.setAttribute('x1', cx);
      crosshair.setAttribute('x2', cx);
      crosshair.setAttribute('opacity', 1);
      cursor.setAttribute('cx', cx);
      cursor.setAttribute('cy', cy);
      cursor.setAttribute('opacity', 1);

      fill(tooltip,
        el('div', { class: 'value' }, valueLabel(points[i].value)),
        el('div', { class: 'when' },
          el('span', { class: 'key', 'aria-hidden': 'true' }), timeLabel(points[i].t, true)));
      tooltip.hidden = false;

      const box = chart.getBoundingClientRect();
      const left = (cx / width) * box.width;
      tooltip.style.left = `${Math.min(Math.max(left + 12, 0), box.width - 140)}px`;
      tooltip.style.top = `${Math.max((cy / height) * box.height - 12, 0)}px`;
      root.dataset.index = String(i);
    };
    const hide = () => {
      crosshair.setAttribute('opacity', 0);
      cursor.setAttribute('opacity', 0);
      tooltip.hidden = true;
    };

    chart.addEventListener('pointermove', (e) => show(nearest(e.clientX)));
    chart.addEventListener('pointerleave', hide);
    // Keyboard focus shows the same detail as hover.
    root.addEventListener('focus', () => show(points.length - 1));
    root.addEventListener('blur', hide);
    root.addEventListener('keydown', (e) => {
      if (e.key !== 'ArrowLeft' && e.key !== 'ArrowRight') return;
      e.preventDefault();
      const current = Number(root.dataset.index || points.length - 1);
      show(Math.max(0, Math.min(points.length - 1, current + (e.key === 'ArrowRight' ? 1 : -1))));
    });

    return chart;
  };

  root.tabIndex = 0;
  root.appendChild(draw(720));
  root.appendChild(tooltip);

  // Re-render at the real width rather than stretching text with a
  // non-uniform viewBox.
  const observer = new ResizeObserver((entries) => {
    const width = Math.round(entries[0].contentRect.width);
    if (width < 80 || width === root.dataset.width) return;
    root.dataset.width = String(width);
    const next = draw(width);
    root.replaceChildren(next, tooltip);
  });
  observer.observe(root);

  return el('div', {}, root,
    tableView(tableLabel, ['Hour', 'Uploaded'],
      points.slice().reverse().map((p) => [timeLabel(p.t, true), valueLabel(p.value)])));
}
