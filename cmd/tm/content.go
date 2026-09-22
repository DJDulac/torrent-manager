package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/urfave/cli/v3"

	"github.com/sblah/torrent-manager/internal/content"
	"github.com/sblah/torrent-manager/internal/model"
	"github.com/sblah/torrent-manager/internal/qbit"
	"github.com/sblah/torrent-manager/internal/sse"
	"github.com/sblah/torrent-manager/internal/store"
)

func contentCommand() *cli.Command {
	return &cli.Command{
		Name:  "content",
		Usage: "group torrents that carry the same content",
		Commands: []*cli.Command{
			{
				Name:   "status",
				Usage:  "scan progress",
				Action: withStore(contentStatus),
			},
			{
				Name:  "scan",
				Usage: "run the identity scan in the foreground",
				Flags: []cli.Flag{
					&cli.BoolFlag{Name: "once", Usage: "one batch, then stop"},
					&cli.IntFlag{Name: "batch", Usage: "override the configured batch size"},
					&cli.IntFlag{Name: "limit", Usage: "stop after this many torrents"},
					&cli.BoolFlag{Name: "force", Usage: "run even if a server looks to be scanning"},
				},
				Action: withStore(contentScan),
			},
			{
				Name:   "pause",
				Usage:  "stop the scan, including one running inside `tm serve`",
				Action: withStore(func(ctx context.Context, a *app) error { return setPause(ctx, a, true) }),
			},
			{
				Name:   "resume",
				Usage:  "let the scan continue",
				Action: withStore(func(ctx context.Context, a *app) error { return setPause(ctx, a, false) }),
			},
			{
				Name:  "groups",
				Usage: "list content held by more than one torrent",
				Flags: []cli.Flag{
					&cli.BoolFlag{Name: "missing", Usage: "only content absent from a tracker you use"},
					&cli.StringFlag{Name: "tracker", Usage: "only content present on this tracker"},
					&cli.IntFlag{Name: "min-hashes", Value: 2},
					&cli.StringFlag{Name: "query", Aliases: []string{"q"}},
					&cli.IntFlag{Name: "limit", Value: 50},
				},
				Action: withStore(contentGroups),
			},
			{
				Name:      "show",
				Usage:     "show one group, by key or by a torrent in it",
				ArgsUsage: "<key|instance/hash>",
				Action:    withStore(contentShow),
			},
			{
				Name:      "rescan",
				Usage:     "put torrents back in the scan queue",
				ArgsUsage: "<instance/hash ...>",
				Flags: []cli.Flag{
					&cli.BoolFlag{Name: "all", Usage: "re-arm every torrent"},
				},
				Action: withStore(contentRescan),
			},
		},
	}
}

func contentStatus(ctx context.Context, a *app) error {
	progress, err := a.store.ScanProgress(ctx)
	if err != nil {
		return err
	}

	rate := 0.0
	if secs := a.cfg.Content.Interval.Seconds(); secs > 0 {
		rate = float64(a.cfg.Content.Batch) / secs
	}
	eta := "—"
	if rate > 0 && progress.Pending > 0 {
		eta = formatDuration(int64(float64(progress.Pending) / rate))
	}

	state := "running"
	switch {
	case !a.cfg.Content.Enabled:
		state = "disabled"
	case progress.Paused:
		state = "paused"
	case progress.Done():
		state = "up to date"
	}

	rows := [][]string{
		{"State", state},
		{"Torrents", fmt.Sprint(progress.Torrents)},
		{"Distinct content", fmt.Sprint(progress.Hashes)},
		{"Identified", fmt.Sprint(progress.Scanned)},
		{"Pending", fmt.Sprint(progress.Pending)},
		{"Retrying", fmt.Sprint(progress.Retry)},
		{"Unsupported", fmt.Sprint(progress.Unsupported)},
		{"Groups", fmt.Sprint(progress.Groups)},
		{"Sweeps done", fmt.Sprint(progress.Sweep)},
		{"Remaining", eta},
	}
	if a.cmd.String("output") != "table" {
		return a.render(nil, nil, progress)
	}
	return renderTable([]string{"FIELD", "VALUE"}, rows)
}

func setPause(ctx context.Context, a *app, paused bool) error {
	if err := a.store.SetScanPaused(ctx, paused); err != nil {
		return err
	}
	if paused {
		fmt.Println("content scan paused; a running server stops within one batch")
	} else {
		fmt.Println("content scan resumed")
	}
	return nil
}

func contentScan(ctx context.Context, a *app) error {
	state, err := a.store.ScanState(ctx)
	if err != nil {
		return err
	}
	// Two scanners on one database is safe — the writes are idempotent
	// upserts — but it is wasted work, so say so rather than racing.
	if !a.cmd.Bool("force") && state.LastRunAt > 0 {
		if age := time.Now().Unix() - state.LastRunAt; age < int64(3*a.cfg.Content.Interval.Seconds())+5 {
			return fail(exitConfig,
				"a scanner appears to be running (last batch %s ago); pass --force to run anyway",
				formatDuration(age))
		}
	}
	if state.Paused {
		fmt.Fprintln(stderr(), "the scan is paused; `tm content resume` first")
		return codedError{code: exitWarnings, err: fmt.Errorf("paused")}
	}

	cfg := a.cfg.Content
	cfg.Enabled = true
	if n := int(a.cmd.Int("batch")); n > 0 {
		cfg.Batch = n
	}

	// The same Scanner the server runs, so there is one implementation of
	// the work. Its hub has no subscribers here, which is correct: nothing
	// is listening.
	scanner := content.NewScanner(a.store, sse.NewHub(sse.Options{Log: a.log}),
		qbit.NewPool(), cfg, a.cfg.Poll.Timeout, a.log)

	limit := int(a.cmd.Int("limit"))
	total := 0
	for {
		done, err := scanner.Batch(ctx)
		if err != nil {
			return err
		}
		total += done

		progress, perr := a.store.ScanProgress(ctx)
		if perr == nil {
			fmt.Fprintf(stderr(), "scanned %d, %d pending, %d groups\n",
				total, progress.Pending, progress.Groups)
		}
		switch {
		case a.cmd.Bool("once"):
			return nil
		case done == 0:
			fmt.Printf("scan complete: %d torrent(s) identified this run\n", total)
			return nil
		case limit > 0 && total >= limit:
			fmt.Printf("stopping at %d torrent(s) as asked\n", total)
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(cfg.Interval):
		}
	}
}

func contentGroups(ctx context.Context, a *app) error {
	page, err := a.store.ContentGroups(ctx, store.GroupFilter{
		MinHashes:   int(a.cmd.Int("min-hashes")),
		MissingOnly: a.cmd.Bool("missing"),
		Query:       a.cmd.String("query"),
		Tracker:     a.cmd.String("tracker"),
		Limit:       int(a.cmd.Int("limit")),
	})
	if err != nil {
		return err
	}

	rows := make([][]string, 0, len(page.Items))
	missingAny := false
	for _, g := range page.Items {
		missing := "—"
		if len(g.MissingFrom) > 0 {
			missingAny = true
			missing = strings.Join(trackerSlugs(g.MissingFrom), ",")
		}
		proof := "layout only"
		switch {
		case g.AttributionPending():
			proof = "attribution pending"
		case g.Verified:
			proof = "verified"
		}
		rows = append(rows, []string{
			shortHash(g.Key),
			truncate(g.SampleName, 44),
			formatBytes(g.ContentSize),
			fmt.Sprint(g.FileCount),
			fmt.Sprintf("%d/%d", g.Hashes, g.Members),
			strings.Join(trackerSlugs(g.On), ","),
			truncate(missing, 28),
			proof,
		})
	}
	err = a.render(
		[]string{"KEY", "NAME", "SIZE", "FILES", "HASH/COPIES", "ON", "MISSING", "PROOF"},
		rows, page.Items)
	if err != nil {
		return err
	}
	if a.cmd.String("output") == "table" && page.Total > int64(len(page.Items)) {
		fmt.Fprintf(stderr(), "\n%d of %d shown; raise --limit to see more\n",
			len(page.Items), page.Total)
	}
	// Usable in a cron check: something is missing somewhere.
	if a.cmd.Bool("missing") && missingAny {
		return codedError{code: exitWarnings,
			err: fmt.Errorf("%d group(s) missing from a tracker you use", len(page.Items))}
	}
	return nil
}

func contentShow(ctx context.Context, a *app) error {
	arg := a.cmd.Args().First()
	if arg == "" {
		return fail(exitConfig, "a group key or an instance/hash is required")
	}

	key := arg
	// The ergonomic case: you have a torrent in front of you, not a digest.
	if strings.Contains(arg, "/") {
		ref, err := parseTarget(ctx, a, arg)
		if err != nil {
			return err
		}
		identity, err := a.store.ContentFor(ctx, ref.Hash)
		if err != nil {
			return fail(exitConfig, "%s has not been scanned yet", shortHash(ref.Hash))
		}
		if identity.LayoutKey == "" {
			return fail(exitConfig, "%s has no content identity (%s)",
				shortHash(ref.Hash), identity.Status)
		}
		key = identity.LayoutKey
	}

	group, err := a.store.ContentGroup(ctx, key)
	if err != nil {
		return fail(exitConfig, "no group with key %s", shortHash(key))
	}
	if a.cmd.String("output") != "table" {
		return a.render(nil, nil, group)
	}

	fmt.Printf("%s\n\n", group.SampleName)
	summary := [][]string{
		{"Key", group.Key},
		{"Size", formatBytes(group.ContentSize)},
		{"Files", fmt.Sprint(group.FileCount)},
		{"Copies", fmt.Sprintf("%d across %d distinct torrent(s)", group.Members, group.Hashes)},
		{"Variants", fmt.Sprint(group.Variants)},
		{"On", strings.Join(trackerSlugs(group.On), ", ")},
		{"Missing from", strings.Join(trackerSlugs(group.MissingFrom), ", ")},
	}
	if group.AttributionPending() {
		summary = append(summary, []string{"Note",
			fmt.Sprintf("%d member(s) not attributed yet — the tracker lists are incomplete",
				group.Unattributed)})
	}
	if err := renderTable([]string{"FIELD", "VALUE"}, summary); err != nil {
		return err
	}

	fmt.Fprintln(stderr(), "\nMembers:")
	rows := make([][]string, 0, len(group.Torrents))
	for _, m := range group.Torrents {
		rows = append(rows, []string{
			fmt.Sprintf("%s/%s", m.InstanceName, shortHash(m.Hash)),
			truncate(m.Name, 44),
			trackerName(m),
			proofLabel(m),
			m.State,
		})
	}
	if err := renderTable([]string{"TARGET", "NAME", "TRACKER", "PROOF", "STATE"}, rows); err != nil {
		return err
	}

	if len(group.Related) > 0 {
		fmt.Fprintln(stderr(), "\nRelated but not identical — same shape, different layout:")
		related := make([][]string, 0, len(group.Related))
		for _, m := range group.Related {
			related = append(related, []string{
				fmt.Sprintf("%s/%s", m.InstanceName, shortHash(m.Hash)),
				truncate(m.Name, 44),
				trackerName(m),
			})
		}
		if err := renderTable([]string{"TARGET", "NAME", "TRACKER"}, related); err != nil {
			return err
		}
		fmt.Fprintln(stderr(),
			"\nThese differ somewhere — an extra file, a resized one, a renamed single file.\n"+
				"That difference is what gets an upload rejected, so check before reusing one.")
	}
	return nil
}

func contentRescan(ctx context.Context, a *app) error {
	var hashes []string
	if !a.cmd.Bool("all") {
		for _, arg := range a.cmd.Args().Slice() {
			ref, err := parseTarget(ctx, a, arg)
			if err != nil {
				return err
			}
			hashes = append(hashes, ref.Hash)
		}
		if len(hashes) == 0 {
			return fail(exitConfig, "pass instance/hash pairs or --all")
		}
	}
	n, err := a.store.RearmContent(ctx, hashes)
	if err != nil {
		return err
	}
	fmt.Printf("re-armed %d torrent(s) for scanning\n", n)
	return nil
}

func trackerSlugs(refs []model.TrackerRef) []string {
	out := make([]string, 0, len(refs))
	for _, r := range refs {
		out = append(out, r.Slug)
	}
	return out
}

func trackerName(m model.ContentMember) string {
	if m.Tracker == nil || m.Tracker.Slug == "" {
		return "—"
	}
	return m.Tracker.Slug
}

// proofLabel says what is actually known, never "different": a piece
// digest that does not match proves nothing on its own.
func proofLabel(m model.ContentMember) string {
	switch {
	case m.Verified:
		return "verified"
	case m.PieceDigest == "":
		return "no digest"
	default:
		return "unverified"
	}
}
