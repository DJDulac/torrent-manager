// The live update stream. EventSource reconnects on its own and replays
// Last-Event-ID after a dropped connection; the server's `retry:` field sets
// how long it waits. The one retry loop here is for a server that said it
// was stopping: the stream is closed rather than left reconnecting into a
// socket that is going away, and the server is polled every ten seconds
// until the next one answers. Beyond that, only what the client genuinely
// owns: reopening on a filter change, resyncing, and making the connection
// state visible.

import { api } from './api.js';
import { store } from './store.js';

const HIDDEN_GRACE_MS = 5 * 60 * 1000;
// Mirrors RECONNECT_MS in tm/sse.py; the server's shutdown event says it too.
const RECONNECT_MS = 10 * 1000;

class Stream {
  constructor() {
    this.source = null;
    this.state = 'offline';
    this.listeners = new Set();
    this.hiddenTimer = null;
    this.retryTimer = null;
    document.addEventListener('visibilitychange', () => this.onVisibility());
  }

  onState(fn) { this.listeners.add(fn); return () => this.listeners.delete(fn); }

  setState(state) {
    if (this.state === state) return;
    this.state = state;
    for (const fn of this.listeners) fn(state);
  }

  /** (Re)open the stream for the current filter. Callers must have
      resolved the matching fetch first: a delta arriving for a torrent the
      store has not yet heard of is a wasted round trip. */
  connect() {
    this.close();
    // Connecting for any reason ends a wait for a restarted server; a poll
    // left scheduled would reconnect a second time.
    clearTimeout(this.retryTimer);
    this.retryTimer = null;
    const params = { ...store.queryParams() };
    delete params.limit;
    if (store.revision) params.revision = store.revision;

    this.setState('connecting');
    const source = new EventSource(api.url('events', params), { withCredentials: true });
    this.source = source;

    source.addEventListener('open', () => this.setState('live'));

    source.addEventListener('torrents', (e) => {
      this.setState('live');
      const delta = parse(e.data);
      if (delta) store.applyDelta(delta);
      if (e.lastEventId) store.revision = Number(e.lastEventId) || store.revision;
    });

    source.addEventListener('resync', () => {
      // The server could not catch us up, so the only honest thing is a
      // full refetch rather than a silently incomplete view.
      store.refetch().catch(() => {});
    });

    source.addEventListener('instance', (e) => {
      const payload = parse(e.data);
      if (payload) for (const fn of this.instanceListeners) fn(payload);
    });

    source.addEventListener('tracker', () => {
      for (const fn of this.trackerListeners) fn();
    });

    source.addEventListener('content', (e) => {
      const payload = parse(e.data);
      for (const fn of this.contentListeners) fn(payload);
    });

    source.addEventListener('cross_seed', () => {
      for (const fn of this.crossSeedListeners) fn();
    });

    source.addEventListener('action', (e) => {
      const payload = parse(e.data);
      if (payload) for (const fn of this.actionListeners) fn(payload);
    });

    source.addEventListener('shutdown', (e) => {
      // The server is stopping. Close now — its shutdown waits for open
      // connections, so this is what lets it stop promptly — and come back
      // once the next one answers.
      const payload = parse(e.data) || {};
      this.waitForServer(payload.retry_ms || RECONNECT_MS);
    });

    source.addEventListener('error', () => {
      if (source.readyState === EventSource.CLOSED) {
        // The browser has given up on its own reconnects — a proxy's 502,
        // say. Keep trying, at the same pace.
        this.waitForServer(RECONNECT_MS);
        return;
      }
      // Still reconnecting by itself; reflect the gap rather than hiding it.
      this.setState('connecting');
    });
  }

  /** Poll until the server answers, then reconnect. Everything is refetched
   *  first, because the next process has none of this one's history. */
  waitForServer(ms) {
    this.close();
    this.setState('restarting');
    clearTimeout(this.retryTimer);
    const attempt = async () => {
      this.retryTimer = null;
      try {
        await api.get('healthz');
      } catch {
        this.retryTimer = setTimeout(attempt, ms);
        return;
      }
      for (const fn of this.reconnectListeners) fn();
      store.refetch().then(() => this.connect()).catch(() => this.connect());
    };
    this.retryTimer = setTimeout(attempt, ms);
  }

  close() {
    if (this.source) { this.source.close(); this.source = null; }
    this.setState('offline');
  }

  onVisibility() {
    if (document.hidden) {
      // Ten idle tabs should not each hold a connection and a delta feed.
      this.hiddenTimer = setTimeout(() => this.close(), HIDDEN_GRACE_MS);
      return;
    }
    clearTimeout(this.hiddenTimer);
    this.hiddenTimer = null;
    // Waiting for a restarted server: the poll reconnects when it answers.
    if (!this.source && !this.retryTimer) {
      store.refetch().then(() => this.connect()).catch(() => this.connect());
    }
  }

  instanceListeners = new Set();
  trackerListeners = new Set();
  actionListeners = new Set();
  contentListeners = new Set();
  crossSeedListeners = new Set();

  onInstance(fn) { this.instanceListeners.add(fn); return () => this.instanceListeners.delete(fn); }
  onTracker(fn) { this.trackerListeners.add(fn); return () => this.trackerListeners.delete(fn); }
  onContent(fn) { this.contentListeners.add(fn); return () => this.contentListeners.delete(fn); }
  onCrossSeed(fn) { this.crossSeedListeners.add(fn); return () => this.crossSeedListeners.delete(fn); }
  onAction(fn) { this.actionListeners.add(fn); return () => this.actionListeners.delete(fn); }

  reconnectListeners = new Set();

  /** Called when a server that had stopped answers again. */
  onReconnect(fn) { this.reconnectListeners.add(fn); return () => this.reconnectListeners.delete(fn); }
}

function parse(data) {
  try { return JSON.parse(data); } catch { return null; }
}

export const stream = new Stream();
