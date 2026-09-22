package qbit

import "testing"

func TestFullUpdateReplacesTheView(t *testing.T) {
	v := NewView()
	v.Apply(&MainData{
		RID: 1, FullUpdate: true,
		Torrents: map[string]map[string]any{
			"a": {"name": "A", "size": float64(100), "state": "uploading"},
			"b": {"name": "B", "size": float64(200), "state": "uploading"},
		},
	})
	if v.Len() != 2 {
		t.Fatalf("view holds %d torrents, want 2", v.Len())
	}

	// A second full update is authoritative: what it omits is gone.
	changed, removed := v.Apply(&MainData{
		RID: 2, FullUpdate: true,
		Torrents: map[string]map[string]any{
			"a": {"name": "A", "size": float64(100), "state": "pausedUP"},
		},
	})
	if v.Len() != 1 {
		t.Fatalf("view holds %d torrents, want 1", v.Len())
	}
	if len(removed) != 1 || removed[0] != "b" {
		t.Fatalf("removed = %v, want [b]", removed)
	}
	if _, ok := changed["a"]; !ok {
		t.Fatal("a full update should report every torrent as changed")
	}
}

func TestPartialUpdateMergesAndReportsOnlyRealChanges(t *testing.T) {
	v := NewView()
	v.Apply(&MainData{
		RID: 1, FullUpdate: true,
		Torrents: map[string]map[string]any{
			"a": {"name": "A", "size": float64(100), "upspeed": float64(0), "state": "stalledUP"},
		},
	})

	changed, _ := v.Apply(&MainData{
		RID:      2,
		Torrents: map[string]map[string]any{"a": {"upspeed": float64(2048)}},
	})
	if len(changed["a"]) != 1 {
		t.Fatalf("changed fields = %v, want just upspeed", changed["a"])
	}
	tor, _ := v.Torrent("a")
	if tor.UpSpeed != 2048 {
		t.Fatalf("upspeed = %d, want 2048", tor.UpSpeed)
	}
	// The merge must keep the fields the partial did not mention.
	if tor.Name != "A" || tor.Size != 100 {
		t.Fatalf("merge lost fields: %+v", tor)
	}

	// Re-sending the same value is not a change.
	changed, _ = v.Apply(&MainData{
		RID:      3,
		Torrents: map[string]map[string]any{"a": {"upspeed": float64(2048)}},
	})
	if len(changed["a"]) != 0 {
		t.Fatalf("unchanged field reported as changed: %v", changed["a"])
	}
}

func TestRemovalIsReportedOnce(t *testing.T) {
	v := NewView()
	v.Apply(&MainData{RID: 1, FullUpdate: true,
		Torrents: map[string]map[string]any{"a": {"name": "A"}}})

	_, removed := v.Apply(&MainData{RID: 2, TorrentsRemoved: []string{"a"}})
	if len(removed) != 1 {
		t.Fatalf("removed = %v, want [a]", removed)
	}
	_, removed = v.Apply(&MainData{RID: 3, TorrentsRemoved: []string{"a"}})
	if len(removed) != 0 {
		t.Fatalf("a second removal of the same hash was reported: %v", removed)
	}
}

func TestResetForcesFullResync(t *testing.T) {
	v := NewView()
	v.Apply(&MainData{RID: 42, FullUpdate: true,
		Torrents: map[string]map[string]any{"a": {"name": "A"}}})
	if v.RID() != 42 {
		t.Fatalf("rid = %d, want 42", v.RID())
	}
	v.Reset()
	if v.RID() != 0 || v.Len() != 0 {
		t.Fatalf("reset left rid=%d len=%d", v.RID(), v.Len())
	}
}

func TestTorrentUsesInfohashV1AndTotalSizeFallback(t *testing.T) {
	v := NewView()
	v.Apply(&MainData{RID: 1, FullUpdate: true, Torrents: map[string]map[string]any{
		"KEYONLY": {
			"infohash_v1": "abc123", "infohash_v2": "def456",
			"total_size": float64(4096), "tags": "one, two",
		},
	}})
	tor, ok := v.Torrent("KEYONLY")
	if !ok {
		t.Fatal("torrent missing from view")
	}
	if tor.Hash != "abc123" || tor.HashV2 != "def456" {
		t.Fatalf("hashes = %q/%q", tor.Hash, tor.HashV2)
	}
	if tor.Size != 4096 {
		t.Fatalf("size = %d, want the total_size fallback", tor.Size)
	}
	if len(tor.Tags) != 2 || tor.Tags[0] != "one" || tor.Tags[1] != "two" {
		t.Fatalf("tags = %v", tor.Tags)
	}
}

func TestCompareVersions(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"2.11.0", "2.11", 0},
		{"2.10.4", "2.11", -1},
		{"2.11.2", "2.11", 1},
		{"", "2.11", -1},
		{"v2.12", "2.11", 1},
	}
	for _, tc := range cases {
		if got := compareVersions(tc.a, tc.b); got != tc.want {
			t.Errorf("compareVersions(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}
