// Package action is the only way state changes reach an instance. Every
// write is resolved against the mirror, validated, grouped per instance,
// dispatched, and audited — so validation and audit cannot be bypassed by
// a handler taking a shortcut.
package action

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"

	"github.com/sblah/torrent-manager/internal/config"
	"github.com/sblah/torrent-manager/internal/metrics"
	"github.com/sblah/torrent-manager/internal/model"
	"github.com/sblah/torrent-manager/internal/policy"
	"github.com/sblah/torrent-manager/internal/qbit"
	"github.com/sblah/torrent-manager/internal/sse"
	"github.com/sblah/torrent-manager/internal/store"
)

// Action names, as they arrive on the wire.
const (
	Start       = "start"
	Stop        = "stop"
	ForceStart  = "force_start"
	Recheck     = "recheck"
	Reannounce  = "reannounce"
	SetCategory = "set_category"
	AddTags     = "add_tags"
	RemoveTags  = "remove_tags"
	SetLocation = "set_location"
	SetLimits   = "set_limits"
	SetAutoTMM  = "set_auto_tmm"
	Delete      = "delete"
	CrossSeed   = "cross_seed"
)

// Errors the API maps onto specific response codes.
var (
	ErrValidation           = errors.New("validation")
	ErrConfirmationRequired = errors.New("confirmation required")
	ErrPathNotAllowed       = errors.New("path not allowed")
	ErrUnknownAction        = errors.New("unknown action")
)

// Params carries whatever an action needs. Unused fields are ignored.
type Params struct {
	Category     string   `json:"category"`
	Tags         []string `json:"tags"`
	Path         string   `json:"path"`
	Enabled      *bool    `json:"enabled"`
	DeleteFiles  bool     `json:"delete_files"`
	Confirm      bool     `json:"confirm"`
	Upload       *int64   `json:"upload"`
	Download     *int64   `json:"download"`
	Ratio        *float64 `json:"ratio"`
	SeedingTime  *int64   `json:"seeding_time"`
	ToInstance   int64    `json:"to_instance"`
	SavePath     string   `json:"save_path"`
	SkipChecking bool     `json:"skip_checking"`
}

// Request is one action over a set of targets.
type Request struct {
	Action  string             `json:"action"`
	Targets []model.TorrentRef `json:"targets"`
	Params  Params             `json:"params"`

	// Actor is "ui", "cli" or "system", recorded in the audit log.
	Actor string `json:"-"`
}

// InstanceResult is the per-instance outcome of a dispatch.
type InstanceResult struct {
	Instance int64  `json:"instance"`
	Name     string `json:"instance_name,omitempty"`
	Count    int    `json:"count"`
	Error    string `json:"error,omitempty"`
}

// Result is what the caller gets back. A partial failure is reported as
// both halves, because the user needs to know which happened.
type Result struct {
	OK     []InstanceResult `json:"ok"`
	Failed []InstanceResult `json:"failed"`
}

// Partial reports whether some instances succeeded and others did not.
func (r Result) Partial() bool { return len(r.OK) > 0 && len(r.Failed) > 0 }

// Outcome summarises the result for the audit log.
func (r Result) Outcome() string {
	switch {
	case r.Partial():
		return "partial"
	case len(r.Failed) > 0:
		return "error"
	default:
		return "ok"
	}
}

// Dispatcher performs actions.
type Dispatcher struct {
	store   *store.Store
	clients *qbit.Pool
	hub     *sse.Hub
	cfg     config.Actions
	poll    config.Poll
	log     zerolog.Logger
}

// New returns a dispatcher.
func New(st *store.Store, clients *qbit.Pool, hub *sse.Hub, cfg config.Actions, poll config.Poll, log zerolog.Logger) *Dispatcher {
	return &Dispatcher{
		store:   st,
		clients: clients,
		hub:     hub,
		cfg:     cfg,
		poll:    poll,
		log:     log.With().Str("component", "action").Logger(),
	}
}

// Do runs one action end to end.
//
// It deliberately does not write torrent state into the store on success:
// the row flips when the next poll confirms it. That costs up to one poll
// interval of latency, which the UI hides with a pending marker, and
// removes an entire class of divergence bug.
func (d *Dispatcher) Do(ctx context.Context, req Request) (Result, error) {
	start := time.Now()

	if err := d.validate(req); err != nil {
		metrics.ActionTotal.WithLabelValues(req.Action, "error").Inc()
		return Result{}, err
	}

	// Resolve every target before anything is sent: an unknown pair fails
	// the whole request rather than half-applying it.
	found, missing, err := d.store.ExistingRefs(ctx, req.Targets)
	if err != nil {
		return Result{}, err
	}
	if len(missing) > 0 {
		return Result{}, fmt.Errorf("%w: %d target(s) not found, first is instance %d hash %s",
			ErrValidation, len(missing), missing[0].Instance, missing[0].Hash)
	}

	byInstance := map[int64][]string{}
	for _, ref := range found {
		byInstance[ref.Instance] = append(byInstance[ref.Instance], ref.Hash)
	}

	if req.Action == SetLocation {
		if err := d.checkPaths(ctx, byInstance, req.Params.Path); err != nil {
			return Result{}, err
		}
	}
	if req.Action == CrossSeed {
		res, err := d.crossSeed(ctx, req, byInstance)
		d.finish(ctx, req, res, start, err)
		return res, err
	}

	ctx, cancel := context.WithTimeout(ctx, d.cfg.Timeout)
	defer cancel()

	var (
		mu  sync.Mutex
		res Result
		wg  sync.WaitGroup
	)
	for id, hashes := range byInstance {
		wg.Add(1)
		go func(id int64, hashes []string) {
			defer wg.Done()
			name, err := d.applyToInstance(ctx, id, hashes, req)

			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				res.Failed = append(res.Failed, InstanceResult{
					Instance: id, Name: name, Count: len(hashes), Error: err.Error(),
				})
				return
			}
			res.OK = append(res.OK, InstanceResult{Instance: id, Name: name, Count: len(hashes)})
		}(id, hashes)
	}
	wg.Wait()

	// The mirror will catch up on the next poll, but a delete is worth
	// reflecting immediately: the row is gone, and leaving it visible
	// invites a second attempt.
	if req.Action == Delete {
		for _, ok := range res.OK {
			if err := d.store.DeleteTorrents(ctx, ok.Instance, byInstance[ok.Instance]); err != nil {
				d.log.Warn().Err(err).Int64("instance", ok.Instance).
					Msg("clearing deleted torrents from mirror")
			}
		}
	}

	d.finish(ctx, req, res, start, nil)
	return res, nil
}

// finish records metrics, writes the audit row and notifies other tabs.
func (d *Dispatcher) finish(ctx context.Context, req Request, res Result, start time.Time, failure error) {
	dur := time.Since(start)
	outcome := res.Outcome()
	if failure != nil {
		outcome = "error"
	}
	metrics.ActionTotal.WithLabelValues(req.Action, outcome).Inc()
	metrics.ActionDuration.WithLabelValues(req.Action).Observe(dur.Seconds())

	detail := ""
	if failure != nil {
		detail = failure.Error()
	} else if len(res.Failed) > 0 {
		parts := make([]string, 0, len(res.Failed))
		for _, f := range res.Failed {
			parts = append(parts, fmt.Sprintf("%s: %s", f.Name, f.Error))
		}
		detail = strings.Join(parts, "; ")
	}

	instance := int64(0)
	if len(req.Targets) > 0 {
		instance = req.Targets[0].Instance
	}
	params, _ := json.Marshal(req.Params)

	entry := model.AuditEntry{
		Actor:      actorOrDefault(req.Actor),
		Action:     req.Action,
		Instance:   instance,
		Targets:    req.Targets,
		Params:     string(params),
		Outcome:    outcome,
		Detail:     detail,
		DurationMS: dur.Milliseconds(),
	}
	if err := d.store.WriteAudit(ctx, entry); err != nil {
		d.log.Error().Err(err).Msg("writing audit entry")
	}

	ev := d.log.Info().
		Str("action", req.Action).
		Int("targets", len(req.Targets)).
		Str("outcome", outcome).
		Dur("duration", dur)
	if detail != "" {
		ev = ev.Str("detail", detail)
	}
	ev.Msg("action dispatched")

	d.hub.Publish(sse.EventAction, 0, map[string]any{
		"action": req.Action, "outcome": outcome, "targets": len(req.Targets),
	})
	metrics.SSEEvents.WithLabelValues(sse.EventAction).Inc()
}

// validate checks the request shape before anything is resolved.
func (d *Dispatcher) validate(req Request) error {
	if len(req.Targets) == 0 {
		return fmt.Errorf("%w: no targets", ErrValidation)
	}
	if len(req.Targets) > d.cfg.MaxBatch {
		return fmt.Errorf("%w: %d targets exceeds the limit of %d",
			ErrValidation, len(req.Targets), d.cfg.MaxBatch)
	}
	for _, ref := range req.Targets {
		if ref.Instance == 0 || strings.TrimSpace(ref.Hash) == "" {
			return fmt.Errorf("%w: every target needs an instance and a hash", ErrValidation)
		}
	}

	switch req.Action {
	case Start, Stop, Recheck, Reannounce:
	case ForceStart, SetAutoTMM:
		if req.Params.Enabled == nil {
			return fmt.Errorf("%w: %s needs params.enabled", ErrValidation, req.Action)
		}
	case SetCategory:
		// An empty category is legal: it clears the category.
	case AddTags, RemoveTags:
		if len(req.Params.Tags) == 0 {
			return fmt.Errorf("%w: %s needs params.tags", ErrValidation, req.Action)
		}
		for _, t := range req.Params.Tags {
			if strings.ContainsAny(t, ",") {
				return fmt.Errorf("%w: tag %q must not contain a comma", ErrValidation, t)
			}
		}
	case SetLimits:
		if req.Params.Upload == nil && req.Params.Download == nil &&
			req.Params.Ratio == nil && req.Params.SeedingTime == nil {
			return fmt.Errorf("%w: set_limits needs at least one limit", ErrValidation)
		}
	case SetLocation:
		if strings.TrimSpace(req.Params.Path) == "" {
			return fmt.Errorf("%w: set_location needs params.path", ErrValidation)
		}
		if !req.Params.Confirm {
			return fmt.Errorf("%w: set_location moves data and needs params.confirm", ErrConfirmationRequired)
		}
	case Delete:
		if d.cfg.RequireDeleteConfirmation && !req.Params.Confirm {
			return fmt.Errorf("%w: delete needs params.confirm", ErrConfirmationRequired)
		}
	case CrossSeed:
		if req.Params.ToInstance == 0 {
			return fmt.Errorf("%w: cross_seed needs params.to_instance", ErrValidation)
		}
	default:
		return fmt.Errorf("%w: %q", ErrUnknownAction, req.Action)
	}
	return nil
}

// checkPaths validates a move target against each instance's allowed
// prefixes, and against traversal.
func (d *Dispatcher) checkPaths(ctx context.Context, byInstance map[int64][]string, target string) error {
	clean := path.Clean(target)
	if clean != target && clean+"/" != target {
		// Reject anything that normalises differently: "/data/../etc" is
		// not the path the operator thinks they typed.
		return fmt.Errorf("%w: %q is not a normalised path (did you mean %q?)",
			ErrPathNotAllowed, target, clean)
	}
	if strings.Contains(target, "..") {
		return fmt.Errorf("%w: %q contains a parent traversal", ErrPathNotAllowed, target)
	}

	for id := range byInstance {
		in, err := d.store.GetInstance(ctx, id)
		if err != nil {
			return err
		}
		if len(in.AllowedPaths) == 0 {
			continue // no prefixes configured means any path is allowed
		}
		if !allowedPath(clean, in.AllowedPaths) {
			return fmt.Errorf("%w: %s does not allow %q (allowed: %s)",
				ErrPathNotAllowed, in.Name, target, strings.Join(in.AllowedPaths, ", "))
		}
	}
	return nil
}

// allowedPath reports whether target sits under one of the prefixes. The
// comparison is on path boundaries, so "/data2" does not pass a "/data"
// prefix.
func allowedPath(target string, prefixes []string) bool {
	for _, p := range prefixes {
		p = path.Clean(strings.TrimSpace(p))
		if p == "" || p == "." {
			continue
		}
		if target == p || strings.HasPrefix(target, strings.TrimSuffix(p, "/")+"/") {
			return true
		}
	}
	return false
}

// applyToInstance sends one batched call per instance: qBittorrent accepts
// pipe-separated hash lists, so a 500-torrent action is one request.
func (d *Dispatcher) applyToInstance(ctx context.Context, id int64, hashes []string, req Request) (string, error) {
	in, err := d.store.GetInstance(ctx, id)
	if err != nil {
		return "", err
	}
	if in.Undecryptable {
		return in.Name, errors.New("stored password cannot be decrypted")
	}
	client, err := d.client(in)
	if err != nil {
		return in.Name, err
	}

	switch req.Action {
	case Start:
		return in.Name, client.Start(ctx, hashes)
	case Stop:
		return in.Name, client.Stop(ctx, hashes)
	case ForceStart:
		return in.Name, client.SetForceStart(ctx, hashes, *req.Params.Enabled)
	case SetAutoTMM:
		return in.Name, client.SetAutoManagement(ctx, hashes, *req.Params.Enabled)
	case Recheck:
		return in.Name, client.Recheck(ctx, hashes)
	case Reannounce:
		return in.Name, client.Reannounce(ctx, hashes)
	case SetCategory:
		return in.Name, client.SetCategory(ctx, hashes, req.Params.Category)
	case AddTags:
		return in.Name, client.AddTags(ctx, hashes, req.Params.Tags)
	case RemoveTags:
		return in.Name, client.RemoveTags(ctx, hashes, req.Params.Tags)
	case SetLocation:
		return in.Name, client.SetLocation(ctx, hashes, req.Params.Path)
	case SetLimits:
		return in.Name, client.SetLimits(ctx, hashes, qbit.Limits{
			UploadBytes:   req.Params.Upload,
			DownloadBytes: req.Params.Download,
			Ratio:         req.Params.Ratio,
			SeedingTime:   req.Params.SeedingTime,
		})
	case Delete:
		return in.Name, client.Delete(ctx, hashes, req.Params.DeleteFiles)
	default:
		return in.Name, fmt.Errorf("%w: %q", ErrUnknownAction, req.Action)
	}
}

func (d *Dispatcher) client(in model.Instance) (*qbit.Client, error) {
	return d.clients.Get(in.ID, qbit.Config{
		BaseURL:       in.BaseURL,
		Username:      in.Username,
		Password:      in.Password,
		TLSSkipVerify: in.TLSSkipVerify,
		Timeout:       d.poll.Timeout,
	})
}

// crossSeed adds torrents that already exist on one instance to another,
// pointed at the existing data. The .torrent is exported from the source
// instance rather than re-fetched from the tracker.
func (d *Dispatcher) crossSeed(ctx context.Context, req Request, byInstance map[int64][]string) (Result, error) {
	var res Result

	target, err := d.store.GetInstance(ctx, req.Params.ToInstance)
	if err != nil {
		return res, fmt.Errorf("%w: target instance: %w", ErrValidation, err)
	}
	targetClient, err := d.client(target)
	if err != nil {
		return res, err
	}

	ctx, cancel := context.WithTimeout(ctx, d.cfg.Timeout)
	defer cancel()

	for sourceID, hashes := range byInstance {
		if sourceID == target.ID {
			res.Failed = append(res.Failed, InstanceResult{
				Instance: sourceID, Name: target.Name, Count: len(hashes),
				Error: "source and target instance are the same",
			})
			continue
		}
		source, err := d.store.GetInstance(ctx, sourceID)
		if err != nil {
			res.Failed = append(res.Failed, InstanceResult{
				Instance: sourceID, Count: len(hashes), Error: err.Error()})
			continue
		}
		sourceClient, err := d.client(source)
		if err != nil {
			res.Failed = append(res.Failed, InstanceResult{
				Instance: sourceID, Name: source.Name, Count: len(hashes), Error: err.Error()})
			continue
		}

		done := 0
		var firstErr error
		for _, hash := range hashes {
			data, err := sourceClient.Export(ctx, hash)
			if err != nil {
				if firstErr == nil {
					firstErr = fmt.Errorf("exporting %s: %w", short(hash), err)
				}
				continue
			}
			savePath := req.Params.SavePath
			if savePath == "" {
				if t, err := d.store.GetTorrent(ctx, model.TorrentRef{Instance: sourceID, Hash: hash}); err == nil {
					savePath = t.SavePath
				}
			}
			err = targetClient.Add(ctx, qbit.AddOptions{
				Files:        []qbit.NamedFile{{Name: short(hash) + ".torrent", Data: data}},
				SavePath:     savePath,
				Category:     req.Params.Category,
				Tags:         req.Params.Tags,
				SkipChecking: req.Params.SkipChecking,
			})
			if err != nil {
				if firstErr == nil {
					firstErr = fmt.Errorf("adding %s to %s: %w", short(hash), target.Name, err)
				}
				continue
			}
			done++
		}

		if firstErr != nil {
			res.Failed = append(res.Failed, InstanceResult{
				Instance: sourceID, Name: source.Name,
				Count: len(hashes) - done, Error: firstErr.Error()})
		}
		if done > 0 {
			res.OK = append(res.OK, InstanceResult{
				Instance: sourceID, Name: source.Name, Count: done})
		}
	}
	return res, nil
}

// Obligation is an open tracker obligation on a torrent about to be
// deleted or moved.
type Obligation struct {
	Ref     model.TorrentRef `json:"ref"`
	Name    string           `json:"name"`
	Tracker string           `json:"tracker"`
	Risk    string           `json:"risk"`
	Detail  string           `json:"detail"`
}

// Preflight describes what an action is about to affect, so the UI can
// name the blast radius: how many torrents, on which instances, how large,
// and which still owe their tracker something.
type Preflight struct {
	Torrents     int              `json:"torrents"`
	SizeBytes    int64            `json:"size_bytes"`
	Instances    []InstanceResult `json:"instances"`
	Obligations  []Obligation     `json:"obligations"`
	Unregistered int              `json:"unregistered"`
}

// Inspect gathers the facts a confirmation dialog needs. The delete guard
// does not block the action — sometimes you really do need the disk — but
// it will not let it happen by accident.
func (d *Dispatcher) Inspect(ctx context.Context, refs []model.TorrentRef) (Preflight, error) {
	var pf Preflight

	counts := map[int64]*InstanceResult{}
	trackers, err := d.store.ListTrackers(ctx)
	if err != nil {
		return pf, err
	}
	policies := map[string]*model.Policy{}
	for _, k := range trackers {
		policies[k.Slug] = k.Policy
	}

	for _, ref := range refs {
		t, err := d.store.GetTorrent(ctx, ref)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return pf, err
		}
		pf.Torrents++
		pf.SizeBytes += t.Size
		if t.Unregistered {
			pf.Unregistered++
		}
		if counts[ref.Instance] == nil {
			counts[ref.Instance] = &InstanceResult{Instance: ref.Instance, Name: t.InstanceName}
		}
		counts[ref.Instance].Count++

		if t.Tracker == nil {
			continue
		}
		if open, detail := policy.Obligation(t, policies[t.Tracker.Slug]); open {
			pf.Obligations = append(pf.Obligations, Obligation{
				Ref: ref, Name: t.Name, Tracker: t.Tracker.Name, Risk: t.Risk, Detail: detail,
			})
		}
	}
	for _, v := range counts {
		pf.Instances = append(pf.Instances, *v)
	}
	return pf, nil
}

func actorOrDefault(actor string) string {
	if actor == "" {
		return "system"
	}
	return actor
}

func short(hash string) string {
	if len(hash) > 8 {
		return hash[:8]
	}
	return hash
}
