package policy

import (
	"testing"
	"time"

	"github.com/sblah/torrent-manager/internal/model"
)

func secs(d time.Duration) *int64 { v := int64(d.Seconds()); return &v }
func ratio(f float64) *float64    { return &f }

// The common tracker phrasing is "seed to 1.0 OR for 72 hours, whichever
// comes first". Satisfying either clears the obligation.
func TestRatioOrSeedTimeAreAlternatives(t *testing.T) {
	p := &model.Policy{MinRatio: ratio(1.0), MinSeedTime: secs(72 * time.Hour)}
	now := time.Now()

	ratioMet := model.Torrent{Ratio: 1.2, SeedingTime: 3600, State: "stalledUP",
		AddedOn: now.Unix() - 3600}
	if v := Evaluate(ratioMet, p, Inputs{Now: now}); v.Risk != model.RiskNone {
		t.Fatalf("ratio met but risk = %s (%s)", v.Risk, v.Reason)
	}

	timeMet := model.Torrent{Ratio: 0.1, SeedingTime: int64((80 * time.Hour).Seconds()),
		State: "stalledUP", AddedOn: now.Unix() - int64((80 * time.Hour).Seconds())}
	if v := Evaluate(timeMet, p, Inputs{Now: now}); v.Risk != model.RiskNone {
		t.Fatalf("seed time met but risk = %s (%s)", v.Risk, v.Reason)
	}
}

func TestRequireBothNeedsEverything(t *testing.T) {
	p := &model.Policy{MinRatio: ratio(1.0), MinSeedTime: secs(72 * time.Hour), RequireBoth: true}
	now := time.Now()

	onlyRatio := model.Torrent{Ratio: 1.2, SeedingTime: 3600, State: "stalledUP",
		AddedOn: now.Unix() - 3600}
	if v := Evaluate(onlyRatio, p, Inputs{Now: now}); v.Risk == model.RiskNone {
		t.Fatal("require_both should keep the obligation open with only the ratio met")
	}

	both := model.Torrent{Ratio: 1.2, SeedingTime: int64((80 * time.Hour).Seconds()),
		State: "stalledUP", AddedOn: now.Unix() - int64((80 * time.Hour).Seconds())}
	if v := Evaluate(both, p, Inputs{Now: now}); v.Risk != model.RiskNone {
		t.Fatalf("both met but risk = %s", v.Risk)
	}
}

func TestNoPolicyMeansNoRisk(t *testing.T) {
	now := time.Now()
	tor := model.Torrent{Ratio: 0, SeedingTime: 0, State: "pausedUP", AddedOn: now.Unix() - 1e6}
	for _, p := range []*model.Policy{nil, {}, {Notes: "just a note"}} {
		if v := Evaluate(tor, p, Inputs{Now: now}); v.Risk != model.RiskNone {
			t.Fatalf("untracked policy produced risk %s", v.Risk)
		}
	}
}

func TestBreachedAfterWindowExpires(t *testing.T) {
	now := time.Now()
	p := &model.Policy{MinRatio: ratio(1.0), HNRWindow: secs(24 * time.Hour)}
	tor := model.Torrent{
		Ratio: 0.2, State: "stalledUP",
		AddedOn: now.Unix() - int64((48 * time.Hour).Seconds()),
	}
	v := Evaluate(tor, p, Inputs{Now: now})
	if v.Risk != model.RiskBreached {
		t.Fatalf("risk = %s, want breached (%s)", v.Risk, v.Reason)
	}
}

// A paused torrent with an open obligation is the clearest risk there is:
// the clock runs but nothing progresses.
func TestInactiveWithOpenObligationIsAtRisk(t *testing.T) {
	now := time.Now()
	p := &model.Policy{MinSeedTime: secs(72 * time.Hour), HNRWindow: secs(14 * 24 * time.Hour)}
	tor := model.Torrent{
		SeedingTime: 3600, State: "pausedUP",
		AddedOn: now.Unix() - 7200,
	}
	v := Evaluate(tor, p, Inputs{Now: now})
	if v.Risk != model.RiskAtRisk {
		t.Fatalf("risk = %s, want at_risk (%s)", v.Risk, v.Reason)
	}
}

func TestSeedingWithTimeLeftIsWatch(t *testing.T) {
	now := time.Now()
	p := &model.Policy{MinSeedTime: secs(72 * time.Hour), HNRWindow: secs(14 * 24 * time.Hour)}
	tor := model.Torrent{
		SeedingTime: int64((10 * time.Hour).Seconds()), State: "stalledUP",
		AddedOn: now.Unix() - int64((10 * time.Hour).Seconds()),
	}
	v := Evaluate(tor, p, Inputs{Now: now})
	if v.Risk != model.RiskWatch {
		t.Fatalf("risk = %s, want watch (%s)", v.Risk, v.Reason)
	}
}

// Inside the tail of the window, the verdict turns on the projected
// upload rate. With no history, the pessimistic answer is the right one.
func TestProjectionDecidesTheTailOfTheWindow(t *testing.T) {
	now := time.Now()
	window := 100 * time.Hour
	p := &model.Policy{MinRatio: ratio(1.0), HNRWindow: secs(window)}
	tor := model.Torrent{
		Ratio: 0.5, Uploaded: 5 << 30, Downloaded: 10 << 30, Size: 10 << 30,
		State: "uploading", SeedingTime: int64((90 * time.Hour).Seconds()),
		AddedOn: now.Unix() - int64((90 * time.Hour).Seconds()),
	}

	slow := Evaluate(tor, p, Inputs{Now: now, UploadRate: 1})
	if slow.Risk != model.RiskAtRisk {
		t.Fatalf("slow upload: risk = %s, want at_risk (%s)", slow.Risk, slow.Reason)
	}

	// Fast enough to add the missing 5 GiB within the remaining 10 hours.
	fast := Evaluate(tor, p, Inputs{Now: now, UploadRate: float64(5<<30) / (5 * 3600)})
	if fast.Risk == model.RiskAtRisk {
		t.Fatalf("fast upload should not be at risk (%s)", fast.Reason)
	}

	none := Evaluate(tor, p, Inputs{Now: now})
	if none.Risk != model.RiskAtRisk {
		t.Fatal("with no history the verdict should stay pessimistic")
	}
}

// A cross-seeded torrent can show zero downloaded bytes; the projection
// must not divide by it.
func TestProjectionHandlesZeroDownloaded(t *testing.T) {
	now := time.Now()
	p := &model.Policy{MinRatio: ratio(1.0), HNRWindow: secs(10 * time.Hour)}
	tor := model.Torrent{
		Ratio: 0, Uploaded: 0, Downloaded: 0, Size: 1 << 30,
		State: "uploading", AddedOn: now.Unix() - int64((9 * time.Hour).Seconds()),
	}
	v := Evaluate(tor, p, Inputs{Now: now, UploadRate: float64(1<<30) / 3600})
	if v.Risk == model.RiskBreached {
		t.Fatalf("unexpected breach: %s", v.Reason)
	}
}

func TestObligationReportsOpenState(t *testing.T) {
	p := &model.Policy{MinSeedTime: secs(72 * time.Hour), HNRWindow: secs(14 * 24 * time.Hour)}
	open, detail := Obligation(model.Torrent{
		SeedingTime: 60, State: "stalledUP", AddedOn: time.Now().Unix() - 120,
	}, p)
	if !open || detail == "" {
		t.Fatalf("expected an open obligation with a reason, got open=%v detail=%q", open, detail)
	}

	done, _ := Obligation(model.Torrent{
		SeedingTime: int64((80 * time.Hour).Seconds()), State: "stalledUP",
	}, p)
	if done {
		t.Fatal("a satisfied obligation should not be reported as open")
	}
}

func TestHumanDuration(t *testing.T) {
	cases := map[int64]string{
		30: "30s", 90: "1m", 3700: "1h1m", 90000: "1d1h",
	}
	for secs, want := range cases {
		if got := humanDuration(secs); got != want {
			t.Errorf("humanDuration(%d) = %q, want %q", secs, got, want)
		}
	}
}
