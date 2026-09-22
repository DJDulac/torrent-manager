// Package poller keeps the local mirror in step with every instance. One
// goroutine per instance, supervised by a pool; failure is handled per
// instance, so one unreachable seedbox never breaks the page.
package poller

import (
	"context"
	"errors"
	"math/rand"
	"sync"
	"time"

	"github.com/rs/zerolog"

	"github.com/sblah/torrent-manager/internal/config"
	"github.com/sblah/torrent-manager/internal/metrics"
	"github.com/sblah/torrent-manager/internal/model"
	"github.com/sblah/torrent-manager/internal/qbit"
	"github.com/sblah/torrent-manager/internal/sse"
	"github.com/sblah/torrent-manager/internal/store"
)

// attributionBatch bounds how many per-torrent tracker lookups one slow
// cycle performs. Each needs its own request, so this is deliberately far
// smaller than a poll's torrent count.
const attributionBatch = 40

// Pool supervises one worker per enabled instance and reconciles that set
// with the database as instances are added, edited or removed.
type Pool struct {
	store *store.Store
	hub   *sse.Hub
	pool  *qbit.Pool
	cfg   config.Poll
	log   zerolog.Logger

	mu      sync.Mutex
	workers map[int64]*worker
	reload  chan struct{}
}

// New returns a pool. Nothing runs until Run is called.
func New(st *store.Store, hub *sse.Hub, clients *qbit.Pool, cfg config.Poll, log zerolog.Logger) *Pool {
	return &Pool{
		store:   st,
		hub:     hub,
		pool:    clients,
		cfg:     cfg,
		log:     log.With().Str("component", "poller").Logger(),
		workers: map[int64]*worker{},
		reload:  make(chan struct{}, 1),
	}
}

// Reload asks the pool to reconcile its workers with the database now,
// rather than waiting for the next tick. Called after an instance is
// added, edited or deleted.
func (p *Pool) Reload() {
	select {
	case p.reload <- struct{}{}:
	default: // a reconcile is already queued; one is enough
	}
}

// Run reconciles workers until the context is cancelled, then waits for
// every worker to stop.
func (p *Pool) Run(ctx context.Context) {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()

	p.reconcile(ctx)
	for {
		select {
		case <-ctx.Done():
			p.stopAll()
			return
		case <-ticker.C:
			p.reconcile(ctx)
		case <-p.reload:
			p.reconcile(ctx)
		}
	}
}

// reconcile starts workers for new instances, stops them for removed or
// disabled ones, and leaves the rest alone.
func (p *Pool) reconcile(ctx context.Context) {
	instances, err := p.store.ListInstances(ctx)
	if err != nil {
		p.log.Error().Err(err).Msg("listing instances")
		return
	}

	want := map[int64]model.Instance{}
	keep := map[int64]struct{}{}
	for _, in := range instances {
		if in.Enabled && !in.Undecryptable {
			want[in.ID] = in
			keep[in.ID] = struct{}{}
		}
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	for id, w := range p.workers {
		in, still := want[id]
		if !still {
			w.stop()
			delete(p.workers, id)
			metrics.ForgetInstance(w.name())
			continue
		}
		w.update(in)
	}
	for id, in := range want {
		if _, running := p.workers[id]; running {
			continue
		}
		w := &worker{
			pool:     p,
			instance: in,
			view:     qbit.NewView(),
			done:     make(chan struct{}),
			log: p.log.With().
				Int64("instance", in.ID).
				Str("instance_name", in.Name).Logger(),
		}
		p.workers[id] = w
		go w.run(ctx)
	}
	p.pool.Retain(keep)
}

func (p *Pool) stopAll() {
	p.mu.Lock()
	workers := make([]*worker, 0, len(p.workers))
	for _, w := range p.workers {
		workers = append(workers, w)
	}
	p.workers = map[int64]*worker{}
	p.mu.Unlock()

	for _, w := range workers {
		w.stop()
	}
	for _, w := range workers {
		<-w.done
	}
}

// worker polls one instance.
type worker struct {
	pool *Pool
	view *qbit.View
	log  zerolog.Logger
	done chan struct{}

	mu       sync.Mutex
	instance model.Instance
	cancel   context.CancelFunc

	backoff     time.Duration
	failures    int
	lastSample  time.Time
	lastTracker time.Time
	stale       bool
}

func (w *worker) snapshot() model.Instance {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.instance
}

func (w *worker) name() string { return w.snapshot().Name }

func (w *worker) update(in model.Instance) {
	w.mu.Lock()
	w.instance = in
	w.mu.Unlock()
}

func (w *worker) stop() {
	w.mu.Lock()
	if w.cancel != nil {
		w.cancel()
	}
	w.mu.Unlock()
}

func (w *worker) run(parent context.Context) {
	ctx, cancel := context.WithCancel(parent)
	w.mu.Lock()
	w.cancel = cancel
	w.mu.Unlock()
	defer cancel()
	defer close(w.done)

	w.log.Info().Msg("polling started")
	for {
		start := time.Now()
		err := w.poll(ctx)
		in := w.snapshot()
		metrics.PollDuration.WithLabelValues(in.Name).Observe(time.Since(start).Seconds())

		wait := in.PollEvery(w.pool.cfg.Interval)
		if err != nil {
			if ctx.Err() != nil {
				w.log.Info().Msg("polling stopped")
				return
			}
			wait = w.handleFailure(ctx, in, err)
		} else {
			w.handleSuccess(ctx, in)
		}

		select {
		case <-ctx.Done():
			w.log.Info().Msg("polling stopped")
			return
		case <-time.After(wait):
		}
	}
}

// handleFailure applies backoff and marks the instance, distinguishing bad
// credentials (which waiting will not fix) from a transport problem.
func (w *worker) handleFailure(ctx context.Context, in model.Instance, err error) time.Duration {
	w.failures++
	state := model.InstanceUnreachable
	result := "error"
	if errors.Is(err, qbit.ErrUnauthorised) || errors.Is(err, qbit.ErrBanned) {
		state = model.InstanceUnauthorised
		result = "auth_error"
	}

	metrics.PollTotal.WithLabelValues(in.Name, result).Inc()
	metrics.InstanceUp.WithLabelValues(in.Name).Set(0)

	// Log the transition loudly, then at most once a minute: a permanently
	// broken instance must not produce a gigabyte of identical lines.
	if w.failures == 1 || w.failures%20 == 0 {
		w.log.Warn().Err(err).Int("failures", w.failures).Msg("poll failed")
	}

	if !w.stale {
		if err := w.pool.store.MarkInstanceStale(ctx, in.ID, true); err != nil {
			w.log.Error().Err(err).Msg("marking torrents stale")
		}
		w.stale = true
	}
	if err := w.pool.store.SetInstanceStatus(ctx, in.ID, state, err.Error(), "", ""); err != nil {
		w.log.Error().Err(err).Msg("recording instance status")
	}
	w.pool.hub.Publish(sse.EventInstance, 0, map[string]any{
		"instance": in.ID, "state": state, "error": err.Error(),
	})

	// A failure may mean the instance restarted and its delta buffer moved
	// on, so the next success must be a full resync.
	w.view.Reset()

	if w.backoff == 0 {
		w.backoff = w.pool.cfg.BackoffMin
	} else {
		w.backoff *= 2
	}
	if w.backoff > w.pool.cfg.BackoffMax {
		w.backoff = w.pool.cfg.BackoffMax
	}
	jitter := time.Duration(rand.Int63n(int64(w.backoff/4) + 1))
	return w.backoff + jitter
}

func (w *worker) handleSuccess(ctx context.Context, in model.Instance) {
	metrics.PollTotal.WithLabelValues(in.Name, "ok").Inc()
	metrics.InstanceUp.WithLabelValues(in.Name).Set(1)
	metrics.InstanceLastSuccess.WithLabelValues(in.Name).Set(float64(time.Now().Unix()))

	if w.failures > 0 {
		w.log.Info().Int("failures", w.failures).Msg("instance recovered")
	}
	w.failures, w.backoff = 0, 0

	if w.stale {
		if err := w.pool.store.MarkInstanceStale(ctx, in.ID, false); err != nil {
			w.log.Error().Err(err).Msg("clearing stale flag")
		}
		w.stale = false
	}

	client, err := w.client(in)
	apiVer, appVer := "", ""
	if err == nil {
		apiVer, appVer = client.Versions()
		metrics.InstanceVersion.WithLabelValues(in.Name, apiVer, appVer).Set(1)
	}
	if err := w.pool.store.SetInstanceStatus(ctx, in.ID, model.InstanceOK, "", apiVer, appVer); err != nil {
		w.log.Error().Err(err).Msg("recording instance status")
	}
}

func (w *worker) client(in model.Instance) (*qbit.Client, error) {
	return w.pool.pool.Get(in.ID, qbit.Config{
		BaseURL:       in.BaseURL,
		Username:      in.Username,
		Password:      in.Password,
		TLSSkipVerify: in.TLSSkipVerify,
		Timeout:       w.pool.cfg.Timeout,
	})
}

// poll runs one cycle: sync, apply, publish, then the slow-cadence work.
func (w *worker) poll(ctx context.Context) error {
	in := w.snapshot()
	client, err := w.client(in)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(ctx, w.pool.cfg.Timeout)
	defer cancel()

	md, err := client.SyncMainData(ctx, w.view.RID())
	if err != nil {
		return err
	}
	if md.FullUpdate {
		metrics.PollFullResync.WithLabelValues(in.Name).Inc()
	}

	changed, removed := w.view.Apply(md)
	w.log.Trace().
		Int("changed", len(changed)).Int("removed", len(removed)).
		Int("total", w.view.Len()).Bool("full", md.FullUpdate).
		Msg("sync applied")

	if err := w.applyChanges(ctx, in, changed, removed); err != nil {
		return err
	}
	w.updateGauges(in)

	// Slow-cadence work, deliberately outside the hot path.
	if time.Since(w.lastTracker) >= w.pool.cfg.TrackerRefresh {
		w.lastTracker = time.Now()
		if err := w.refreshAttribution(ctx, in, client); err != nil {
			w.log.Warn().Err(err).Msg("refreshing tracker attribution")
		}
	}
	if time.Since(w.lastSample) >= 5*time.Minute {
		w.lastSample = time.Now()
		if err := w.writeSamples(ctx, in); err != nil {
			w.log.Warn().Err(err).Msg("writing history samples")
		}
	}
	return nil
}

// applyChanges writes a sync delta to the store and publishes it. The
// store is written first: the SSE hub only ever forwards what is already
// durable, so a reconnecting client and a live one see the same thing.
func (w *worker) applyChanges(ctx context.Context, in model.Instance, changed map[string]map[string]any, removed []string) error {
	if len(changed) == 0 && len(removed) == 0 {
		return nil
	}

	hashes := make([]string, 0, len(changed))
	rows := make([]model.Torrent, 0, len(changed))
	for hash := range changed {
		qt, ok := w.view.Torrent(hash)
		if !ok {
			continue
		}
		hashes = append(hashes, qt.Hash)
		rows = append(rows, toModel(qt))
	}

	if err := w.pool.store.UpsertTorrents(ctx, in.ID, rows); err != nil {
		return err
	}
	if len(removed) > 0 {
		if err := w.pool.store.DeleteTorrents(ctx, in.ID, removed); err != nil {
			return err
		}
	}

	// Read back the enriched rows: tracker attribution, risk and
	// cross-seed counts live only in the database, and subscribers filter
	// on them.
	enriched, err := w.pool.store.TorrentsByHashes(ctx, in.ID, hashes)
	if err != nil {
		return err
	}
	byHash := make(map[string]model.Torrent, len(enriched))
	for _, t := range enriched {
		byHash[t.Hash] = t
	}

	sseChanges := make([]sse.Change, 0, len(changed))
	for hash, raw := range changed {
		qt, ok := w.view.Torrent(hash)
		if !ok {
			continue
		}
		full, ok := byHash[qt.Hash]
		if !ok {
			continue
		}
		sseChanges = append(sseChanges, sse.Change{
			Fields: changedFields(raw, qt),
			Full:   full,
		})
	}

	refs := make([]model.TorrentRef, 0, len(removed))
	for _, h := range removed {
		refs = append(refs, model.TorrentRef{Instance: in.ID, Hash: h})
	}

	w.pool.hub.PublishTorrents(w.pool.store.Revision(), sseChanges, refs)
	metrics.SSEEvents.WithLabelValues(sse.EventTorrents).Inc()
	return nil
}

// changedFields translates the raw qBittorrent field names that moved into
// the API's names and values, so a delta carries only what actually
// changed.
func changedFields(raw map[string]any, qt qbit.Torrent) map[string]any {
	out := make(map[string]any, len(raw)+1)
	for qbField := range raw {
		apiField, ok := qbit.FieldMap[qbField]
		if !ok {
			continue
		}
		if v, ok := qt.APIValue(apiField); ok {
			out[apiField] = v
		}
	}
	if _, stateChanged := raw["state"]; stateChanged {
		out["state_group"] = model.StateGroup(qt.State)
	}
	return out
}

func toModel(qt qbit.Torrent) model.Torrent {
	return model.Torrent{
		Hash:         qt.Hash,
		HashV2:       qt.HashV2,
		Name:         qt.Name,
		Size:         qt.Size,
		Progress:     qt.Progress,
		State:        qt.State,
		StateGroup:   model.StateGroup(qt.State),
		DlSpeed:      qt.DlSpeed,
		UpSpeed:      qt.UpSpeed,
		Downloaded:   qt.Downloaded,
		Uploaded:     qt.Uploaded,
		Ratio:        qt.Ratio,
		ETA:          qt.ETA,
		AddedOn:      qt.AddedOn,
		CompletionOn: qt.CompletionOn,
		SeedingTime:  qt.SeedingTime,
		Category:     qt.Category,
		Tags:         qt.Tags,
		SavePath:     qt.SavePath,
	}
}

// refreshAttribution resolves announce hosts to trackers for torrents that
// have not been looked up recently. Each needs its own request, so this
// runs on the slow cadence and in bounded batches.
func (w *worker) refreshAttribution(ctx context.Context, in model.Instance, client *qbit.Client) error {
	cutoff := time.Now().Add(-w.pool.cfg.TrackerRefresh * 10).Unix()
	hashes, err := w.pool.store.StaleAttributions(ctx, in.ID, cutoff, attributionBatch)
	if err != nil {
		return err
	}
	for _, hash := range hashes {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		trackers, err := client.Trackers(ctx, hash)
		if err != nil {
			return err
		}
		list := make([]model.TorrentTracker, 0, len(trackers))
		for _, tr := range trackers {
			list = append(list, model.TorrentTracker{
				URL:     tr.URL,
				Host:    store.HostFromAnnounce(tr.URL),
				Status:  tr.Status,
				Message: tr.Msg,
			})
		}
		ref := model.TorrentRef{Instance: in.ID, Hash: hash}
		if err := w.pool.store.SetTorrentTrackers(ctx, ref, list); err != nil {
			return err
		}
	}
	if len(hashes) > 0 {
		w.log.Debug().Int("torrents", len(hashes)).Msg("refreshed tracker attribution")
	}
	return nil
}

func (w *worker) writeSamples(ctx context.Context, in model.Instance) error {
	all := w.view.All()
	rows := make([]model.Torrent, 0, len(all))
	for _, qt := range all {
		rows = append(rows, toModel(qt))
	}
	return w.pool.store.WriteSamples(ctx, in.ID, rows)
}

// updateGauges recomputes this instance's metric series from the view,
// which is already in memory and authoritative.
func (w *worker) updateGauges(in model.Instance) {
	var (
		size, up, down, upSpeed, dlSpeed int64
		byGroup                          = map[string]float64{}
	)
	for _, qt := range w.view.All() {
		size += qt.Size
		up += qt.Uploaded
		down += qt.Downloaded
		upSpeed += qt.UpSpeed
		dlSpeed += qt.DlSpeed
		byGroup[model.StateGroup(qt.State)]++
	}
	for _, g := range []string{"downloading", "seeding", "paused", "checking", "errored"} {
		metrics.Torrents.WithLabelValues(in.Name, g).Set(byGroup[g])
	}
	metrics.TorrentBytes.WithLabelValues(in.Name).Set(float64(size))
	metrics.Uploaded.WithLabelValues(in.Name).Set(float64(up))
	metrics.Downloaded.WithLabelValues(in.Name).Set(float64(down))
	metrics.Speed.WithLabelValues(in.Name, "up").Set(float64(upSpeed))
	metrics.Speed.WithLabelValues(in.Name, "down").Set(float64(dlSpeed))
}
