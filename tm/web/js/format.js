// Value formatting. Everything an operator reads is rendered here, so the
// units and rounding are consistent across the table, the drawer and the
// dialogs.

const KIB = 1024;
const UNITS = ['B', 'KiB', 'MiB', 'GiB', 'TiB', 'PiB'];

/** Format a byte count. */
/** A day, short ("12 Sep") or long (date and time), for chart axes and
 *  tooltips. */
export function day(t, long = false) {
  const date = new Date(t * 1000);
  return long
    ? date.toLocaleString(undefined, { dateStyle: 'medium', timeStyle: 'short' })
    : date.toLocaleDateString(undefined, { month: 'short', day: 'numeric' });
}

export function bytes(n, digits) {
  if (!Number.isFinite(n) || n <= 0) return '0 B';
  let i = 0;
  let v = n;
  while (v >= KIB && i < UNITS.length - 1) { v /= KIB; i += 1; }
  const d = digits !== undefined ? digits : (v < 10 && i > 0 ? 1 : 0);
  return `${v.toFixed(d)} ${UNITS[i]}`;
}

/** Format a transfer rate. Zero renders as an em dash, not "0 B/s": a
    stalled torrent should look quiet, not busy at zero. */
export function speed(n) {
  if (!Number.isFinite(n) || n <= 0) return '—';
  return `${bytes(n)}/s`;
}

/** Format a duration in seconds. */
export function duration(secs) {
  if (!Number.isFinite(secs) || secs <= 0) return '—';
  const s = Math.floor(secs);
  if (s < 60) return `${s}s`;
  if (s < 3600) return `${Math.floor(s / 60)}m`;
  if (s < 86400) return `${Math.floor(s / 3600)}h ${Math.floor((s % 3600) / 60)}m`;
  return `${Math.floor(s / 86400)}d ${Math.floor((s % 86400) / 3600)}h`;
}

// qBittorrent reports 8640000 (100 days) as "infinite".
const ETA_INFINITE = 8640000;

/** Format an ETA. */
export function eta(secs) {
  if (!Number.isFinite(secs) || secs <= 0 || secs >= ETA_INFINITE) return '∞';
  return duration(secs);
}

/** Format a ratio. */
export function ratio(r) {
  if (!Number.isFinite(r) || r < 0) return '0.00';
  if (r >= 1000) return '999+';
  return r.toFixed(2);
}

/** Format a progress fraction as a percentage. */
export function percent(p) {
  if (!Number.isFinite(p)) return '0%';
  return `${Math.round(p * 100)}%`;
}

/** Format a unix timestamp as a local date and time. */
export function datetime(ts) {
  if (!ts) return '—';
  return new Date(ts * 1000).toLocaleString();
}

/** Format a unix timestamp as "3d ago". */
export function ago(ts) {
  if (!ts) return '—';
  const secs = Math.floor(Date.now() / 1000) - ts;
  if (secs < 0) return 'just now';
  if (secs < 60) return 'just now';
  return `${duration(secs)} ago`;
}

/** Turn a raw qBittorrent state into something readable, keeping the
    distinctions that matter (stalled is not the same as seeding). */
export function stateLabel(state) {
  const labels = {
    downloading: 'downloading', metaDL: 'fetching metadata', forcedMetaDL: 'fetching metadata',
    forcedDL: 'downloading (forced)', allocating: 'allocating', queuedDL: 'queued',
    stalledDL: 'stalled', uploading: 'seeding', forcedUP: 'seeding (forced)',
    stalledUP: 'seeding (idle)', queuedUP: 'queued', pausedDL: 'paused',
    pausedUP: 'paused', stoppedDL: 'stopped', stoppedUP: 'stopped',
    checkingDL: 'checking', checkingUP: 'checking', checkingResumeData: 'checking',
    moving: 'moving', error: 'error', missingFiles: 'missing files', unknown: 'unknown',
  };
  return labels[state] || state || 'unknown';
}

/** Human label for a risk state. */
export function riskLabel(risk) {
  return { none: '', watch: 'watch', at_risk: 'at risk', breached: 'breached' }[risk] || risk;
}

/** Pluralise a count. */
export function plural(n, one, many) {
  return `${n} ${n === 1 ? one : (many || one + 's')}`;
}
