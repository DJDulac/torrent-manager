// Package policy turns tracker obligations into per-torrent risk states.
// Torrents belong to instances; obligations belong to trackers, and
// qBittorrent knows nothing about the latter. This is the half of the
// problem no single-instance UI can see.
package policy

import (
	"fmt"
	"time"

	"github.com/sblah/torrent-manager/internal/model"
)

// atRiskFraction is how little of the obligation window may remain before
// an unsatisfied torrent is called at risk.
const atRiskFraction = 0.25

// Verdict is the computed state of one torrent against one policy.
type Verdict struct {
	Risk   string
	Reason string
}

// Inputs are the facts an evaluation needs beyond the torrent itself.
type Inputs struct {
	// Now is the evaluation time, injected so tests do not sleep.
	Now time.Time
	// UploadRate is the recently observed upload rate in bytes/second,
	// from the torrent's samples. Zero means "no usable history", in which
	// case no projection is attempted.
	UploadRate float64
}

// Evaluate computes a torrent's risk under a tracker policy.
//
// Most trackers phrase the obligation as "seed to 1.0 or for 72 hours,
// whichever comes first", so min_ratio and min_seed_time are alternatives
// by default. RequireBoth exists for the rare tracker that really means
// both, rather than silently assuming one reading.
func Evaluate(t model.Torrent, p *model.Policy, in Inputs) Verdict {
	if !p.Tracked() {
		return Verdict{Risk: model.RiskNone}
	}
	if in.Now.IsZero() {
		in.Now = time.Now()
	}
	now := in.Now.Unix()

	ratioOK := p.MinRatio != nil && t.Ratio >= *p.MinRatio
	timeOK := p.MinSeedTime != nil && t.SeedingTime >= *p.MinSeedTime

	satisfied := ratioOK || timeOK
	if p.RequireBoth {
		// With RequireBoth, an unset half cannot hold the obligation open.
		satisfied = (p.MinRatio == nil || ratioOK) && (p.MinSeedTime == nil || timeOK)
	}
	if satisfied {
		return Verdict{Risk: model.RiskNone, Reason: satisfiedReason(ratioOK, timeOK, p)}
	}

	// Breached: the hit-and-run window expired with the obligation open.
	if p.HNRWindow != nil && t.AddedOn > 0 {
		deadline := t.AddedOn + *p.HNRWindow
		if now > deadline {
			return Verdict{
				Risk: model.RiskBreached,
				Reason: fmt.Sprintf("hit-and-run window expired %s ago, %s",
					humanDuration(now-deadline), shortfall(t, p)),
			}
		}
	}

	// Not seeding at all, with an obligation open, is the clearest risk
	// there is: the clock runs but nothing progresses.
	if !model.Active(t.State) {
		return Verdict{
			Risk:   model.RiskAtRisk,
			Reason: fmt.Sprintf("obligation open but torrent is %s (%s)", t.State, shortfall(t, p)),
		}
	}

	// Running out of window with no realistic path to the ratio.
	if p.HNRWindow != nil && t.AddedOn > 0 {
		window := float64(*p.HNRWindow)
		remaining := float64(t.AddedOn + *p.HNRWindow - now)
		if window > 0 && remaining/window < atRiskFraction && !projectedToMeet(t, p, in, int64(remaining)) {
			return Verdict{
				Risk: model.RiskAtRisk,
				Reason: fmt.Sprintf("%s of window left, %s at current upload rate",
					humanDuration(int64(remaining)), shortfall(t, p)),
			}
		}
	}
	if p.MinSeedTime != nil && *p.MinSeedTime > 0 {
		remaining := *p.MinSeedTime - t.SeedingTime
		if remaining > 0 {
			return Verdict{
				Risk:   model.RiskWatch,
				Reason: fmt.Sprintf("%s of seed time to go", humanDuration(remaining)),
			}
		}
	}
	return Verdict{Risk: model.RiskWatch, Reason: shortfall(t, p)}
}

// projectedToMeet extrapolates the observed upload rate over the remaining
// window to guess whether the ratio target is reachable. With no history
// it returns false: assuming a torrent will make it is the optimistic
// error, and this is a warning system.
func projectedToMeet(t model.Torrent, p *model.Policy, in Inputs, remaining int64) bool {
	if p.MinRatio == nil {
		return false
	}
	if in.UploadRate <= 0 || remaining <= 0 || t.Size <= 0 {
		return false
	}
	base := t.Downloaded
	if base <= 0 {
		base = t.Size // a cross-seeded torrent may show no download
	}
	projected := (float64(t.Uploaded) + in.UploadRate*float64(remaining)) / float64(base)
	return projected >= *p.MinRatio
}

func satisfiedReason(ratioOK, timeOK bool, p *model.Policy) string {
	switch {
	case ratioOK && p.MinRatio != nil:
		return fmt.Sprintf("ratio target %.2f met", *p.MinRatio)
	case timeOK && p.MinSeedTime != nil:
		return fmt.Sprintf("seed time %s met", humanDuration(*p.MinSeedTime))
	default:
		return ""
	}
}

// shortfall describes, in the tracker's own terms, what is still missing.
func shortfall(t model.Torrent, p *model.Policy) string {
	switch {
	case p.MinRatio != nil && p.MinSeedTime != nil:
		return fmt.Sprintf("ratio %.2f/%.2f, seeded %s/%s",
			t.Ratio, *p.MinRatio, humanDuration(t.SeedingTime), humanDuration(*p.MinSeedTime))
	case p.MinRatio != nil:
		return fmt.Sprintf("ratio %.2f/%.2f", t.Ratio, *p.MinRatio)
	case p.MinSeedTime != nil:
		return fmt.Sprintf("seeded %s/%s", humanDuration(t.SeedingTime), humanDuration(*p.MinSeedTime))
	default:
		return ""
	}
}

// humanDuration renders a second count the way an operator reads it.
func humanDuration(secs int64) string {
	if secs < 0 {
		secs = -secs
	}
	switch {
	case secs < 60:
		return fmt.Sprintf("%ds", secs)
	case secs < 3600:
		return fmt.Sprintf("%dm", secs/60)
	case secs < 86400:
		return fmt.Sprintf("%dh%dm", secs/3600, (secs%3600)/60)
	default:
		return fmt.Sprintf("%dd%dh", secs/86400, (secs%86400)/3600)
	}
}

// Obligation reports whether a torrent still owes its tracker anything,
// which is what the delete guard asks before erasing data.
func Obligation(t model.Torrent, p *model.Policy) (open bool, detail string) {
	if !p.Tracked() {
		return false, ""
	}
	v := Evaluate(t, p, Inputs{Now: time.Now()})
	switch v.Risk {
	case model.RiskWatch, model.RiskAtRisk:
		return true, v.Reason
	}
	return false, v.Reason
}
