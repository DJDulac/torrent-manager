// Package sse broadcasts store changes to browsers over server-sent
// events. The data flow is one-directional, so SSE beats WebSockets here:
// it is plain HTTP, reconnects on its own with Last-Event-ID, and needs no
// framing library. Commands travel over ordinary POSTs, where their status
// codes are useful.
package sse

import (
	"encoding/json"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"

	"github.com/sblah/torrent-manager/internal/model"
	"github.com/sblah/torrent-manager/internal/store"
)

// Event names, mirrored in the frontend.
const (
	EventTorrents = "torrents"
	EventInstance = "instance"
	EventTracker  = "tracker"
	EventAction   = "action"
	EventResync   = "resync"
	EventContent  = "content"
)

// Change is one torrent update: the fields that actually moved, plus the
// full row so each subscriber can evaluate its own filter without a
// database round trip.
type Change struct {
	Fields map[string]any
	Full   model.Torrent
}

// bufferedDelta is a published change set, kept for Last-Event-ID resume.
type bufferedDelta struct {
	revision int64
	changes  []Change
	removed  []model.TorrentRef
}

// Hub fans changes out to clients. It only forwards: it never queries the
// store.
type Hub struct {
	log      zerolog.Logger
	interval time.Duration // minimum gap between flushes to one client

	mu      sync.RWMutex
	clients map[*Client]struct{}
	ring    []bufferedDelta
	ringCap int
}

// Options configures a Hub.
type Options struct {
	Log zerolog.Logger
	// CoalesceInterval bounds how often one client is written to, so a
	// burst on a busy instance cannot flood a slow browser.
	CoalesceInterval time.Duration
	// Backlog is how many published deltas are retained for reconnects.
	Backlog int
}

// NewHub returns a running hub.
func NewHub(opt Options) *Hub {
	if opt.CoalesceInterval <= 0 {
		opt.CoalesceInterval = 500 * time.Millisecond
	}
	if opt.Backlog <= 0 {
		opt.Backlog = 512
	}
	return &Hub{
		log:      opt.Log.With().Str("component", "sse").Logger(),
		interval: opt.CoalesceInterval,
		clients:  map[*Client]struct{}{},
		ringCap:  opt.Backlog,
	}
}

// Client is one browser connection.
type Client struct {
	hub    *Hub
	filter store.Filter
	out    chan []byte

	mu      sync.Mutex
	pending map[model.TorrentRef]map[string]any
	removed map[model.TorrentRef]struct{}
	rev     int64
	closed  bool
}

// Subscribe registers a client for changes matching filter. lastID is the
// revision the browser last saw, from Last-Event-ID; a gap it cannot be
// caught up on yields a resync event instead of a silently incomplete
// stream.
func (h *Hub) Subscribe(filter store.Filter, lastID int64) *Client {
	c := &Client{
		hub:     h,
		filter:  filter,
		out:     make(chan []byte, 64),
		pending: map[model.TorrentRef]map[string]any{},
		removed: map[model.TorrentRef]struct{}{},
	}

	h.mu.Lock()
	h.clients[c] = struct{}{}
	backlog := append([]bufferedDelta(nil), h.ring...)
	h.mu.Unlock()

	go c.run()

	if lastID > 0 {
		if !replayable(backlog, lastID) {
			c.send(frame(EventResync, 0, map[string]string{"reason": "revision_gap"}))
		} else {
			for _, d := range backlog {
				if d.revision > lastID {
					c.enqueue(d)
				}
			}
		}
	}
	return c
}

func replayable(backlog []bufferedDelta, lastID int64) bool {
	if len(backlog) == 0 {
		return true
	}
	return backlog[0].revision <= lastID+1
}

// Events is the channel of ready-to-write SSE frames.
func (c *Client) Events() <-chan []byte { return c.out }

// Close deregisters the client.
func (c *Client) Close() {
	c.hub.mu.Lock()
	delete(c.hub.clients, c)
	c.hub.mu.Unlock()

	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.closed {
		c.closed = true
		close(c.out)
	}
}

// Clients reports the current subscriber count, for metrics.
func (h *Hub) Clients() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.clients)
}

// PublishTorrents fans a change set out to every matching client.
func (h *Hub) PublishTorrents(revision int64, changes []Change, removed []model.TorrentRef) {
	if len(changes) == 0 && len(removed) == 0 {
		return
	}
	d := bufferedDelta{revision: revision, changes: changes, removed: removed}

	h.mu.Lock()
	h.ring = append(h.ring, d)
	if len(h.ring) > h.ringCap {
		h.ring = h.ring[len(h.ring)-h.ringCap:]
	}
	clients := make([]*Client, 0, len(h.clients))
	for c := range h.clients {
		clients = append(clients, c)
	}
	h.mu.Unlock()

	for _, c := range clients {
		c.enqueue(d)
	}
}

// Publish sends a non-torrent event (instance state, tracker change, a
// completed action) to everyone, unfiltered and immediately.
func (h *Hub) Publish(event string, revision int64, payload any) {
	h.mu.RLock()
	clients := make([]*Client, 0, len(h.clients))
	for c := range h.clients {
		clients = append(clients, c)
	}
	h.mu.RUnlock()

	f := frame(event, revision, payload)
	for _, c := range clients {
		c.send(f)
	}
}

// enqueue folds a delta into the client's pending set, keeping only the
// newest value per field per torrent.
func (c *Client) enqueue(d bufferedDelta) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	if d.revision > c.rev {
		c.rev = d.revision
	}
	for _, ch := range d.changes {
		if !c.filter.Matches(ch.Full) {
			continue
		}
		ref := ch.Full.Ref()
		cur, ok := c.pending[ref]
		if !ok {
			cur = map[string]any{}
			c.pending[ref] = cur
		}
		for k, v := range ch.Fields {
			cur[k] = v
		}
		delete(c.removed, ref)
	}
	for _, ref := range d.removed {
		c.removed[ref] = struct{}{}
		delete(c.pending, ref)
	}
}

// run flushes the pending set on a fixed cadence and keeps the connection
// alive through idle proxies.
func (c *Client) run() {
	flush := time.NewTicker(c.hub.interval)
	defer flush.Stop()
	ping := time.NewTicker(20 * time.Second)
	defer ping.Stop()

	for {
		select {
		case <-flush.C:
			if !c.flush() {
				return
			}
		case <-ping.C:
			// A comment-only frame: legal SSE, ignored by EventSource,
			// enough to stop a proxy from reaping an idle connection.
			if !c.send([]byte(": ping\n\n")) {
				return
			}
		}
	}
}

func (c *Client) flush() bool {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return false
	}
	if len(c.pending) == 0 && len(c.removed) == 0 {
		c.mu.Unlock()
		return true
	}
	changed := make([]map[string]any, 0, len(c.pending))
	for ref, fields := range c.pending {
		entry := make(map[string]any, len(fields)+2)
		for k, v := range fields {
			entry[k] = v
		}
		entry["instance"] = ref.Instance
		entry["hash"] = ref.Hash
		changed = append(changed, entry)
	}
	removed := make([]model.TorrentRef, 0, len(c.removed))
	for ref := range c.removed {
		removed = append(removed, ref)
	}
	rev := c.rev
	c.pending = map[model.TorrentRef]map[string]any{}
	c.removed = map[model.TorrentRef]struct{}{}
	c.mu.Unlock()

	return c.send(frame(EventTorrents, rev, model.Delta{Changed: changed, Removed: removed}))
}

// send writes a frame, dropping the client if its buffer is full: a slow
// consumer must not stall the hub. The client gets a resync when it
// reconnects, because the revision it reports will predate the ring.
func (c *Client) send(f []byte) bool {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return false
	}
	c.mu.Unlock()

	select {
	case c.out <- f:
		return true
	default:
		c.hub.log.Warn().Msg("dropping slow sse client")
		Dropped.Add(1)
		c.Close()
		return false
	}
}

// frame renders one SSE message. The id carries the store revision, which
// is what makes the browser's automatic reconnect resumable.
func frame(event string, revision int64, payload any) []byte {
	data, err := json.Marshal(payload)
	if err != nil {
		data = []byte(`{"error":"encode failed"}`)
	}
	var b strings.Builder
	b.WriteString("event: ")
	b.WriteString(event)
	b.WriteString("\n")
	if revision > 0 {
		b.WriteString("id: ")
		b.WriteString(strconv.FormatInt(revision, 10))
		b.WriteString("\n")
	}
	// Data must never contain a bare newline; JSON encoding guarantees that.
	b.WriteString("data: ")
	b.Write(data)
	b.WriteString("\n\n")
	return []byte(b.String())
}

// ParseLastEventID reads a Last-Event-ID header value.
func ParseLastEventID(s string) int64 {
	n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	if err != nil || n < 0 {
		return 0
	}
	return n
}
