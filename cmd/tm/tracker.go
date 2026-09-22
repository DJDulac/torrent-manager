package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/urfave/cli/v3"

	"github.com/sblah/torrent-manager/internal/indexer"
	"github.com/sblah/torrent-manager/internal/model"
	"github.com/sblah/torrent-manager/internal/store"
)

func trackerCommand() *cli.Command {
	return &cli.Command{
		Name:    "tracker",
		Aliases: []string{"trackers"},
		Usage:   "inspect trackers and their policies",
		Commands: []*cli.Command{
			{
				Name:   "list",
				Usage:  "list trackers with counts and risk rollups",
				Action: withStore(listTrackers),
			},
			{
				Name:      "show",
				Usage:     "show one tracker",
				ArgsUsage: "<slug>",
				Action:    withStore(showTracker),
			},
			{
				Name:  "policy",
				Usage: "manage tracker policies",
				Commands: []*cli.Command{
					{
						Name:      "set",
						Usage:     "set a tracker's obligations",
						ArgsUsage: "<slug>",
						Flags: []cli.Flag{
							&cli.DurationFlag{Name: "min-seed-time"},
							&cli.FloatFlag{Name: "min-ratio"},
							&cli.DurationFlag{Name: "hnr-window"},
							&cli.FloatFlag{Name: "target-ratio"},
							&cli.BoolFlag{Name: "require-both",
								Usage: "this tracker needs ratio AND seed time, not either"},
							&cli.StringFlag{Name: "notes"},
						},
						Action: withStore(setPolicy),
					},
				},
			},
			{
				Name:  "hosts",
				Usage: "manage announce host bindings",
				Commands: []*cli.Command{
					{
						Name:      "add",
						Usage:     "bind an announce host to a tracker",
						ArgsUsage: "<slug> <host>",
						Action:    withStore(addTrackerHost),
					},
				},
			},
			{
				Name:   "unattributed",
				Usage:  "announce hosts with no tracker, by torrent count",
				Action: withStore(listUnattributed),
			},
		},
	}
}

func listTrackers(ctx context.Context, a *app) error {
	list, err := a.store.ListTrackers(ctx)
	if err != nil {
		return err
	}
	rows := make([][]string, 0, len(list))
	for _, k := range list {
		rows = append(rows, []string{
			k.Slug, truncate(k.Name, 28), fmt.Sprint(k.Torrents),
			formatBytes(k.SizeBytes), formatBytes(k.Uploaded),
			policyText(k.Policy), fmt.Sprint(k.AtRisk), fmt.Sprint(k.Breached),
		})
	}
	return a.render(
		[]string{"SLUG", "NAME", "TORRENTS", "SIZE", "UPLOADED", "POLICY", "AT RISK", "BREACHED"},
		rows, list)
}

func policyText(p *model.Policy) string {
	if p == nil {
		return "—"
	}
	var parts []string
	if p.MinRatio != nil {
		parts = append(parts, fmt.Sprintf("ratio %.2f", *p.MinRatio))
	}
	if p.MinSeedTime != nil {
		parts = append(parts, fmt.Sprintf("seed %s", formatDuration(*p.MinSeedTime)))
	}
	if len(parts) == 0 {
		return "—"
	}
	joiner := " or "
	if p.RequireBoth {
		joiner = " and "
	}
	return strings.Join(parts, joiner)
}

func showTracker(ctx context.Context, a *app) error {
	slug := a.cmd.Args().First()
	if slug == "" {
		return fail(exitConfig, "slug is required")
	}
	k, err := a.store.GetTracker(ctx, slug)
	if err != nil {
		return fail(exitConfig, "unknown tracker %q", slug)
	}
	cats, err := a.store.Categories(ctx, k.ID)
	if err != nil {
		return err
	}

	if a.cmd.String("output") != "table" {
		return a.render(nil, nil, map[string]any{"tracker": k, "categories": cats})
	}
	fmt.Printf("%s (%s)\n\n", k.Name, k.Slug)
	rows := [][]string{
		{"Site", k.SiteURL},
		{"Prowlarr", boolText(k.ProwlarrSynced)},
		{"Torrents", fmt.Sprint(k.Torrents)},
		{"Size", formatBytes(k.SizeBytes)},
		{"Uploaded", formatBytes(k.Uploaded)},
		{"At risk", fmt.Sprint(k.AtRisk)},
		{"Breached", fmt.Sprint(k.Breached)},
		{"Policy", policyText(k.Policy)},
		{"Hosts", strings.Join(k.Hosts, ", ")},
		{"Categories", fmt.Sprintf("%d known", len(cats))},
	}
	if k.Policy != nil && k.Policy.Notes != "" {
		rows = append(rows, []string{"Notes", k.Policy.Notes})
	}
	return renderTable([]string{"FIELD", "VALUE"}, rows)
}

func setPolicy(ctx context.Context, a *app) error {
	slug := a.cmd.Args().First()
	if slug == "" {
		return fail(exitConfig, "slug is required")
	}
	k, err := a.store.GetTracker(ctx, slug)
	if err != nil {
		return fail(exitConfig, "unknown tracker %q", slug)
	}

	p := model.Policy{RequireBoth: a.cmd.Bool("require-both")}
	if k.Policy != nil {
		p = *k.Policy
		p.RequireBoth = a.cmd.Bool("require-both") || (!a.cmd.IsSet("require-both") && p.RequireBoth)
	}
	if a.cmd.IsSet("min-seed-time") {
		v := int64(a.cmd.Duration("min-seed-time").Seconds())
		p.MinSeedTime = &v
	}
	if a.cmd.IsSet("min-ratio") {
		v := a.cmd.Float("min-ratio")
		p.MinRatio = &v
	}
	if a.cmd.IsSet("hnr-window") {
		v := int64(a.cmd.Duration("hnr-window").Seconds())
		p.HNRWindow = &v
	}
	if a.cmd.IsSet("target-ratio") {
		v := a.cmd.Float("target-ratio")
		p.TargetRatio = &v
	}
	if a.cmd.IsSet("notes") {
		p.Notes = a.cmd.String("notes")
	}

	if err := a.store.SetPolicy(ctx, k.ID, p); err != nil {
		return err
	}
	fmt.Printf("policy for %s: %s\n", k.Name, policyText(&p))
	fmt.Fprintln(stderr(), "risk states are recomputed on the running server's next pass")
	return nil
}

func addTrackerHost(ctx context.Context, a *app) error {
	args := a.cmd.Args().Slice()
	if len(args) < 2 {
		return fail(exitConfig, "usage: tm tracker hosts add <slug> <host>")
	}
	k, err := a.store.GetTracker(ctx, args[0])
	if err != nil {
		return fail(exitConfig, "unknown tracker %q", args[0])
	}
	if err := a.store.AddTrackerHost(ctx, k.ID, args[1]); err != nil {
		return err
	}
	fmt.Printf("bound %s to %s\n", args[1], k.Name)
	return nil
}

func listUnattributed(ctx context.Context, a *app) error {
	hosts, err := a.store.UnattributedHosts(ctx)
	if err != nil {
		return err
	}
	rows := make([][]string, 0, len(hosts))
	for _, h := range hosts {
		rows = append(rows, []string{h.Host, fmt.Sprint(h.Torrents)})
	}
	if err := a.render([]string{"HOST", "TORRENTS"}, rows, hosts); err != nil {
		return err
	}
	if len(hosts) > 0 && a.cmd.String("output") == "table" {
		fmt.Fprintln(stderr(), "\nbind one with: tm tracker hosts add <slug> <host>")
	}
	return nil
}

func prowlarrCommand() *cli.Command {
	return &cli.Command{
		Name:  "prowlarr",
		Usage: "configure and query Prowlarr",
		Commands: []*cli.Command{
			{
				Name:  "set",
				Usage: "configure the Prowlarr server (prompts for the API key)",
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "url", Required: true},
				},
				Action: withStore(setProwlarr),
			},
			{
				Name:   "sync",
				Usage:  "pull indexers, announce hosts and categories",
				Action: withStore(syncProwlarr),
			},
			{
				Name:   "indexers",
				Usage:  "list synced indexers",
				Action: withStore(listIndexers),
			},
			{
				Name:      "search",
				Usage:     "search across indexers",
				ArgsUsage: "<query>",
				Flags: []cli.Flag{
					&cli.StringSliceFlag{Name: "indexer", Usage: "tracker slug; repeatable"},
					&cli.IntSliceFlag{Name: "cat"},
					&cli.IntFlag{Name: "limit", Value: 25},
				},
				Action: withStore(searchProwlarr),
			},
		},
	}
}

func setProwlarr(ctx context.Context, a *app) error {
	key, err := readPassword("Prowlarr API key: ")
	if err != nil {
		return err
	}
	svc := indexer.New(a.store, a.log)

	testCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	count, err := svc.Test(testCtx, a.cmd.String("url"), key)
	if err != nil {
		return fail(exitUnreachable, "%v", err)
	}
	if err := a.store.SetProwlarr(ctx, prowlarrConfig(a.cmd.String("url"), key)); err != nil {
		return err
	}
	fmt.Printf("prowlarr configured: %d indexer(s) available\n", count)
	fmt.Fprintln(stderr(), "run `tm prowlarr sync` to import trackers and categories")
	return nil
}

func syncProwlarr(ctx context.Context, a *app) error {
	res, err := indexer.New(a.store, a.log).Sync(ctx)
	if err != nil {
		return fail(exitUnreachable, "%v", err)
	}
	fmt.Printf("synced %d of %d indexer(s): %d tracker(s), %d host(s), %d categories (%d usenet skipped)\n",
		res.Trackers, res.Indexers, res.Trackers, res.Hosts, res.Categories, res.Skipped)

	for _, w := range res.Warnings {
		fmt.Fprintf(stderr(), "warning: %s\n", w)
	}
	for _, f := range res.Failed {
		fmt.Fprintf(stderr(), "failed:  %s: %s\n", f.Tracker, f.Error)
	}
	if !res.Ok() {
		return codedError{code: exitWarnings, err: fmt.Errorf(
			"%d indexer(s) did not sync", len(res.Failed))}
	}
	return nil
}

func listIndexers(ctx context.Context, a *app) error {
	list, err := a.store.ListTrackers(ctx)
	if err != nil {
		return err
	}
	rows := make([][]string, 0, len(list))
	synced := make([]model.Tracker, 0, len(list))
	for _, k := range list {
		if !k.ProwlarrSynced {
			continue
		}
		synced = append(synced, k)
		rows = append(rows, []string{
			k.Slug, truncate(k.Name, 30), fmt.Sprint(k.ProwlarrID),
			truncate(k.SiteURL, 36), fmt.Sprint(len(k.Hosts)),
		})
	}
	return a.render([]string{"SLUG", "NAME", "PROWLARR ID", "SITE", "HOSTS"}, rows, synced)
}

func searchProwlarr(ctx context.Context, a *app) error {
	query := strings.Join(a.cmd.Args().Slice(), " ")
	cats := make([]int64, 0)
	for _, c := range a.cmd.IntSlice("cat") {
		cats = append(cats, int64(c))
	}

	res, err := indexer.New(a.store, a.log).Search(ctx, indexer.SearchRequest{
		Query:      query,
		Trackers:   a.cmd.StringSlice("indexer"),
		Categories: cats,
		Limit:      int(a.cmd.Int("limit")),
	})
	if err != nil {
		return fail(exitUnreachable, "%v", err)
	}
	rows := make([][]string, 0, len(res.Items))
	for _, item := range res.Items {
		local := "new"
		if len(item.Local.PresentOn) > 0 {
			local = fmt.Sprintf("on %d instance(s)", len(item.Local.PresentOn))
		} else if item.Local.CrossSeedCandidate {
			local = "cross-seed candidate"
		}
		rows = append(rows, []string{
			truncate(item.Title, 58), item.Tracker.Slug, formatBytes(item.Size),
			fmt.Sprint(item.Seeders), fmt.Sprint(item.Leechers), local,
		})
	}
	if err := a.render(
		[]string{"TITLE", "TRACKER", "SIZE", "SEED", "LEECH", "LOCAL"}, rows, res); err != nil {
		return err
	}
	for _, f := range res.IndexersFailed {
		fmt.Fprintf(stderr(), "indexer %s failed: %s\n", f.Tracker, f.Error)
	}
	return nil
}

func boolText(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

// prowlarrConfig builds the stored configuration shape.
func prowlarrConfig(url, key string) store.ProwlarrConfig {
	return store.ProwlarrConfig{BaseURL: strings.TrimRight(url, "/"), APIKey: key, Enabled: true}
}
