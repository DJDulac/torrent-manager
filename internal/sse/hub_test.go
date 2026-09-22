package sse

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/sblah/torrent-manager/internal/model"
	"github.com/sblah/torrent-manager/internal/store"
)

func newTestHub() *Hub {
	return NewHub(Options{Log: zerolog.Nop(), CoalesceInterval: 5 * time.Millisecond, Backlog: 4})
}

func change(instance int64, hash string, fields map[string]any, full model.Torrent) Change {
	full.Instance, full.Hash = instance, hash
	return Change{Fields: fields, Full: full}
}

// readEvent returns the first frame of the given event type, skipping
// keepalives.
func readEvent(t *testing.T, c *Client, event string) string {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		select {
		case frame, ok := <-c.Events():
			if !ok {
				t.Fatal("stream closed")
			}
			text := string(frame)
			if strings.HasPrefix(text, "event: "+event) {
				return text
			}
		case <-deadline:
			t.Fatalf("timed out waiting for event %q", event)
		}
	}
}

func decodeDelta(t *testing.T, frame string) model.Delta {
	t.Helper()
	_, data, _ := strings.Cut(frame, "data: ")
	var d model.Delta
	if err := json.Unmarshal([]byte(strings.TrimSpace(data)), &d); err != nil {
		t.Fatalf("decoding %q: %v", data, err)
	}
	return d
}

func TestSubscriberOnlyReceivesMatchingTorrents(t *testing.T) {
	hub := newTestHub()
	c := hub.Subscribe(store.Filter{Instances: []int64{1}}, 0)
	defer c.Close()

	hub.PublishTorrents(10, []Change{
		change(1, "aaa", map[string]any{"up_speed": 100}, model.Torrent{}),
		change(2, "bbb", map[string]any{"up_speed": 200}, model.Torrent{}),
	}, nil)

	delta := decodeDelta(t, readEvent(t, c, EventTorrents))
	if len(delta.Changed) != 1 {
		t.Fatalf("received %d changes, want only the subscribed instance: %+v", len(delta.Changed), delta)
	}
	if delta.Changed[0]["hash"] != "aaa" {
		t.Fatalf("received the wrong torrent: %+v", delta.Changed[0])
	}
}

// A burst must not become a frame per change: the per-client coalescer
// folds them into one, keeping the newest value per field.
func TestBurstsAreCoalesced(t *testing.T) {
	hub := newTestHub()
	c := hub.Subscribe(store.Filter{}, 0)
	defer c.Close()

	for i := range 20 {
		hub.PublishTorrents(int64(i+1), []Change{
			change(1, "aaa", map[string]any{"up_speed": i}, model.Torrent{}),
		}, nil)
	}

	delta := decodeDelta(t, readEvent(t, c, EventTorrents))
	if len(delta.Changed) != 1 {
		t.Fatalf("coalescing produced %d entries, want 1", len(delta.Changed))
	}
	if got := delta.Changed[0]["up_speed"]; got != float64(19) {
		t.Fatalf("up_speed = %v, want the newest value", got)
	}
}

func TestRemovalSupersedesPendingChange(t *testing.T) {
	hub := newTestHub()
	c := hub.Subscribe(store.Filter{}, 0)
	defer c.Close()

	ref := model.TorrentRef{Instance: 1, Hash: "aaa"}
	hub.PublishTorrents(1, []Change{
		change(1, "aaa", map[string]any{"up_speed": 5}, model.Torrent{}),
	}, nil)
	hub.PublishTorrents(2, nil, []model.TorrentRef{ref})

	delta := decodeDelta(t, readEvent(t, c, EventTorrents))
	if len(delta.Removed) != 1 {
		t.Fatalf("expected the removal, got %+v", delta)
	}
	if len(delta.Changed) != 0 {
		t.Fatalf("a removed torrent still carried changes: %+v", delta.Changed)
	}
}

// A client reconnecting from beyond the ring buffer must be told to
// resync rather than handed a silently incomplete stream.
func TestReconnectBeyondTheBacklogGetsResync(t *testing.T) {
	hub := newTestHub()
	for i := range 10 {
		hub.PublishTorrents(int64(i+100), []Change{
			change(1, "aaa", map[string]any{"up_speed": i}, model.Torrent{}),
		}, nil)
	}

	c := hub.Subscribe(store.Filter{}, 1) // far behind the ring
	defer c.Close()

	frame := readEvent(t, c, EventResync)
	if !strings.Contains(frame, "revision_gap") {
		t.Fatalf("resync frame = %q", frame)
	}
}

func TestReconnectWithinTheBacklogIsReplayed(t *testing.T) {
	hub := newTestHub()
	hub.PublishTorrents(100, []Change{
		change(1, "aaa", map[string]any{"up_speed": 1}, model.Torrent{}),
	}, nil)
	hub.PublishTorrents(101, []Change{
		change(1, "bbb", map[string]any{"up_speed": 2}, model.Torrent{}),
	}, nil)

	// Last seen 100, so only the newer delta should arrive.
	c := hub.Subscribe(store.Filter{}, 100)
	defer c.Close()

	delta := decodeDelta(t, readEvent(t, c, EventTorrents))
	if len(delta.Changed) != 1 || delta.Changed[0]["hash"] != "bbb" {
		t.Fatalf("replay = %+v, want only the newer change", delta.Changed)
	}
}

func TestFramesCarryTheRevisionAsEventID(t *testing.T) {
	hub := newTestHub()
	c := hub.Subscribe(store.Filter{}, 0)
	defer c.Close()

	hub.PublishTorrents(4242, []Change{
		change(1, "aaa", map[string]any{"up_speed": 1}, model.Torrent{}),
	}, nil)

	frame := readEvent(t, c, EventTorrents)
	if !strings.Contains(frame, "id: 4242") {
		t.Fatalf("frame is missing the revision id: %q", frame)
	}
}

func TestNonTorrentEventsGoToEveryone(t *testing.T) {
	hub := newTestHub()
	// Even a filter that matches no torrent still needs instance news.
	c := hub.Subscribe(store.Filter{Instances: []int64{99}}, 0)
	defer c.Close()

	hub.Publish(EventInstance, 0, map[string]any{"instance": 3, "state": "unreachable"})

	frame := readEvent(t, c, EventInstance)
	if !strings.Contains(frame, "unreachable") {
		t.Fatalf("frame = %q", frame)
	}
}

func TestCloseRemovesTheClient(t *testing.T) {
	hub := newTestHub()
	c := hub.Subscribe(store.Filter{}, 0)
	if hub.Clients() != 1 {
		t.Fatalf("clients = %d, want 1", hub.Clients())
	}
	c.Close()
	if hub.Clients() != 0 {
		t.Fatalf("clients = %d after close, want 0", hub.Clients())
	}
	// Closing twice must not panic on a closed channel.
	c.Close()
}

func TestParseLastEventID(t *testing.T) {
	cases := map[string]int64{"": 0, "42": 42, " 42 ": 42, "-1": 0, "abc": 0}
	for in, want := range cases {
		if got := ParseLastEventID(in); got != want {
			t.Errorf("ParseLastEventID(%q) = %d, want %d", in, got, want)
		}
	}
}
