package action

import (
	"strings"
	"testing"

	"github.com/sblah/torrent-manager/internal/config"
	"github.com/sblah/torrent-manager/internal/model"
)

// Path validation is the guard between an operator's typo and a move that
// scatters data across the filesystem.
func TestAllowedPath(t *testing.T) {
	prefixes := []string{"/data/media", "/data/archive/"}
	cases := []struct {
		path string
		want bool
	}{
		{"/data/media", true},
		{"/data/media/movies", true},
		{"/data/archive/2024", true},
		{"/data/media2", false}, // must compare on path boundaries
		{"/data", false},
		{"/etc", false},
		{"/data/medias/x", false},
	}
	for _, tc := range cases {
		if got := allowedPath(tc.path, prefixes); got != tc.want {
			t.Errorf("allowedPath(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
}

func TestNoPrefixesAllowsAnything(t *testing.T) {
	if allowedPath("/anywhere", nil) {
		t.Fatal("allowedPath with no prefixes should be decided by the caller, not here")
	}
}

func TestValidateRejectsBadRequests(t *testing.T) {
	d := &Dispatcher{cfg: cfgWithBatch(500)}
	target := []ref{{1, "abc"}}

	cases := []struct {
		name string
		req  Request
		want error
	}{
		{"no targets", Request{Action: Start}, ErrValidation},
		{"unknown action", req("nope", target, Params{}), ErrUnknownAction},
		{"tags required", req(AddTags, target, Params{}), ErrValidation},
		{"comma in tag", req(AddTags, target, Params{Tags: []string{"a,b"}}), ErrValidation},
		{"force_start needs enabled", req(ForceStart, target, Params{}), ErrValidation},
		{"limits need a limit", req(SetLimits, target, Params{}), ErrValidation},
		{"move needs a path", req(SetLocation, target, Params{Confirm: true}), ErrValidation},
		{"move needs confirm", req(SetLocation, target, Params{Path: "/data"}), ErrConfirmationRequired},
		{"delete needs confirm", req(Delete, target, Params{}), ErrConfirmationRequired},
		{"cross_seed needs target", req(CrossSeed, target, Params{}), ErrValidation},
		{"target needs instance", req(Start, []ref{{0, "abc"}}, Params{}), ErrValidation},
		{"target needs hash", req(Start, []ref{{1, "  "}}, Params{}), ErrValidation},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := d.validate(tc.req)
			if err == nil {
				t.Fatal("expected an error")
			}
			if !strings.Contains(err.Error(), tc.want.Error()) {
				t.Fatalf("err = %v, want one wrapping %v", err, tc.want)
			}
		})
	}
}

func TestValidateAcceptsGoodRequests(t *testing.T) {
	d := &Dispatcher{cfg: cfgWithBatch(500)}
	target := []ref{{1, "abc"}}
	enabled := true

	ok := []Request{
		req(Start, target, Params{}),
		req(Stop, target, Params{}),
		req(Recheck, target, Params{}),
		req(SetCategory, target, Params{}), // an empty category clears it
		req(AddTags, target, Params{Tags: []string{"archive"}}),
		req(ForceStart, target, Params{Enabled: &enabled}),
		req(SetLocation, target, Params{Path: "/data", Confirm: true}),
		req(Delete, target, Params{Confirm: true}),
		req(CrossSeed, target, Params{ToInstance: 2}),
	}
	for _, r := range ok {
		if err := d.validate(r); err != nil {
			t.Errorf("validate(%s) = %v, want nil", r.Action, err)
		}
	}
}

func TestBatchLimitIsEnforced(t *testing.T) {
	d := &Dispatcher{cfg: cfgWithBatch(2)}
	r := req(Start, []ref{{1, "a"}, {1, "b"}, {1, "c"}}, Params{})
	if err := d.validate(r); err == nil || !strings.Contains(err.Error(), "exceeds the limit") {
		t.Fatalf("err = %v, want a batch-limit error", err)
	}
}

func TestResultOutcome(t *testing.T) {
	cases := []struct {
		name string
		res  Result
		want string
	}{
		{"all ok", Result{OK: []InstanceResult{{Instance: 1}}}, "ok"},
		{"all failed", Result{Failed: []InstanceResult{{Instance: 1}}}, "error"},
		{"partial", Result{
			OK:     []InstanceResult{{Instance: 1}},
			Failed: []InstanceResult{{Instance: 2}},
		}, "partial"},
	}
	for _, tc := range cases {
		if got := tc.res.Outcome(); got != tc.want {
			t.Errorf("%s: outcome = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestMagnetParsing(t *testing.T) {
	const hash = "3f2a1b4c5d6e7f8091a2b3c4d5e6f7a8b9c0d1e2"
	magnet := "magnet:?xt=urn:btih:" + strings.ToUpper(hash) + "&dn=Some.Release"

	if got := magnetHash(magnet); got != hash {
		t.Fatalf("magnetHash = %q, want %q", got, hash)
	}
	if got := magnetName(magnet); got != "Some.Release" {
		t.Fatalf("magnetName = %q", got)
	}
	// A base32 hash cannot be compared against the hex the mirror stores,
	// so it must not be reported as one.
	if got := magnetHash("magnet:?xt=urn:btih:MFRGGZDFMZTWQ2LKNNWG23TP"); got != "" {
		t.Fatalf("base32 magnet returned %q, want empty", got)
	}
}

func TestSanitiseFilename(t *testing.T) {
	got := sanitiseFilename("Some/Release: 2024 \"REMUX\"")
	if strings.ContainsAny(got, "/: \"") {
		t.Fatalf("sanitiseFilename left unsafe characters: %q", got)
	}
	if len(sanitiseFilename(strings.Repeat("a", 500))) > 120 {
		t.Fatal("sanitiseFilename did not bound the length")
	}
}

// Small helpers keeping the table-driven tests readable.

type ref struct {
	instance int64
	hash     string
}

func req(action string, refs []ref, p Params) Request {
	r := Request{Action: action, Params: p}
	for _, x := range refs {
		r.Targets = append(r.Targets, torrentRef(x))
	}
	return r
}

func cfgWithBatch(n int) config.Actions {
	return config.Actions{MaxBatch: n, RequireDeleteConfirmation: true}
}

func torrentRef(x ref) model.TorrentRef {
	return model.TorrentRef{Instance: x.instance, Hash: x.hash}
}
