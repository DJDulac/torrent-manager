package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/urfave/cli/v3"

	"github.com/sblah/torrent-manager/internal/action"
	"github.com/sblah/torrent-manager/internal/indexer"
	"github.com/sblah/torrent-manager/internal/model"
	"github.com/sblah/torrent-manager/internal/qbit"
	"github.com/sblah/torrent-manager/internal/sse"
	"github.com/sblah/torrent-manager/internal/store"
)

// filterFlags are shared by list and by the non-destructive actions.
func filterFlags() []cli.Flag {
	return []cli.Flag{
		&cli.StringFlag{Name: "query", Aliases: []string{"q"}},
		&cli.StringSliceFlag{Name: "instance"},
		&cli.StringSliceFlag{Name: "tracker"},
		&cli.StringSliceFlag{Name: "state"},
		&cli.StringSliceFlag{Name: "group"},
		&cli.StringSliceFlag{Name: "category"},
		&cli.StringSliceFlag{Name: "tag"},
		&cli.StringSliceFlag{Name: "risk"},
		&cli.BoolFlag{Name: "unregistered"},
		&cli.BoolFlag{Name: "cross-seed"},
		&cli.FloatFlag{Name: "ratio-lt"},
		&cli.FloatFlag{Name: "ratio-gt"},
		&cli.StringFlag{Name: "sort", Value: "-added_on"},
		&cli.IntFlag{Name: "limit", Value: 100},
	}
}

func torrentCommand() *cli.Command {
	act := func(name, usage string, params func(a *app) action.Params, destructive bool) *cli.Command {
		return &cli.Command{
			Name:      name,
			Usage:     usage,
			ArgsUsage: "[instance/hash ...]",
			Flags: append(filterFlags(),
				&cli.BoolFlag{Name: "from-stdin", Usage: "read instance/hash pairs from stdin"}),
			Action: withStore(func(ctx context.Context, a *app) error {
				return runAction(ctx, a, name, params, destructive)
			}),
		}
	}

	return &cli.Command{
		Name:    "torrent",
		Aliases: []string{"torrents"},
		Usage:   "list and act on torrents",
		Commands: []*cli.Command{
			{
				Name:   "list",
				Usage:  "list torrents across every instance",
				Flags:  filterFlags(),
				Action: withStore(listTorrents),
			},
			{
				Name:      "show",
				Usage:     "show one torrent in detail",
				ArgsUsage: "<instance/hash>",
				Action:    withStore(showTorrent),
			},
			{
				Name:      "add",
				Usage:     "add .torrent files or magnet links to an instance",
				ArgsUsage: "<file.torrent|magnet> ...",
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "instance", Required: true},
					&cli.StringFlag{Name: "category"},
					&cli.StringSliceFlag{Name: "tag"},
					&cli.StringFlag{Name: "save-path"},
					&cli.BoolFlag{Name: "paused"},
					&cli.BoolFlag{Name: "skip-checking"},
				},
				Action: withStore(addTorrents),
			},
			act("start", "start (resume) torrents", nil, false),
			act("stop", "stop (pause) torrents", nil, false),
			act("recheck", "re-verify torrent data", nil, false),
			act("reannounce", "force an announce to the trackers", nil, false),
			{
				Name:      "category",
				Usage:     "set a category",
				ArgsUsage: "set <category> [instance/hash ...]",
				Flags: append(filterFlags(),
					&cli.BoolFlag{Name: "from-stdin"}),
				Action: withStore(func(ctx context.Context, a *app) error {
					args := a.cmd.Args().Slice()
					if len(args) < 2 || args[0] != "set" {
						return fail(exitConfig, "usage: tm torrent category set <category> [targets]")
					}
					category := args[1]
					return runActionWith(ctx, a, action.SetCategory,
						action.Params{Category: category}, args[2:], false)
				}),
			},
			{
				Name:      "tag",
				Usage:     "add or remove tags",
				ArgsUsage: "add|remove <tags> [instance/hash ...]",
				Flags: append(filterFlags(),
					&cli.BoolFlag{Name: "from-stdin"}),
				Action: withStore(func(ctx context.Context, a *app) error {
					args := a.cmd.Args().Slice()
					if len(args) < 2 || (args[0] != "add" && args[0] != "remove") {
						return fail(exitConfig, "usage: tm torrent tag add|remove <tags> [targets]")
					}
					name := action.AddTags
					if args[0] == "remove" {
						name = action.RemoveTags
					}
					tags := strings.Split(args[1], ",")
					return runActionWith(ctx, a, name, action.Params{Tags: tags}, args[2:], false)
				}),
			},
			{
				Name:      "move",
				Usage:     "move torrent data to a new save path",
				ArgsUsage: "<path> <instance/hash ...>",
				Flags:     []cli.Flag{&cli.BoolFlag{Name: "from-stdin"}},
				Action: withStore(func(ctx context.Context, a *app) error {
					args := a.cmd.Args().Slice()
					if len(args) < 1 {
						return fail(exitConfig, "usage: tm torrent move <path> <targets>")
					}
					return runActionWith(ctx, a, action.SetLocation,
						action.Params{Path: args[0], Confirm: true}, args[1:], true)
				}),
			},
			{
				Name:      "delete",
				Usage:     "remove torrents, optionally with their data",
				ArgsUsage: "<instance/hash ...>",
				Flags: []cli.Flag{
					&cli.BoolFlag{Name: "delete-files", Usage: "also erase the data on disk"},
					&cli.BoolFlag{Name: "from-stdin"},
				},
				Action: withStore(func(ctx context.Context, a *app) error {
					return runActionWith(ctx, a, action.Delete,
						action.Params{DeleteFiles: a.cmd.Bool("delete-files"), Confirm: true},
						a.cmd.Args().Slice(), true)
				}),
			},
		},
	}
}

func listTorrents(ctx context.Context, a *app) error {
	page, err := a.store.QueryTorrents(ctx, filterFromFlags(a))
	if err != nil {
		return err
	}
	rows := make([][]string, 0, len(page.Items))
	for _, t := range page.Items {
		tracker := "—"
		if t.Tracker != nil && t.Tracker.Slug != "" {
			tracker = t.Tracker.Slug
		}
		risk := t.Risk
		if risk == model.RiskNone {
			risk = ""
		}
		rows = append(rows, []string{
			fmt.Sprintf("%s/%s", t.InstanceName, shortHash(t.Hash)),
			truncate(t.Name, 52),
			tracker,
			formatBytes(t.Size),
			fmt.Sprintf("%.0f%%", t.Progress*100),
			t.State,
			fmt.Sprintf("%.2f", t.Ratio),
			formatSpeed(t.UpSpeed),
			formatDuration(t.SeedingTime),
			risk,
		})
	}
	if err := a.render(
		[]string{"TARGET", "NAME", "TRACKER", "SIZE", "DONE", "STATE", "RATIO", "UP", "SEEDED", "RISK"},
		rows, page.Items); err != nil {
		return err
	}
	if a.cmd.String("output") == "table" && page.Total > int64(len(page.Items)) {
		fmt.Fprintf(stderr(), "\n%d of %d shown; raise --limit to see more\n",
			len(page.Items), page.Total)
	}
	return nil
}

func showTorrent(ctx context.Context, a *app) error {
	ref, err := parseTarget(ctx, a, a.cmd.Args().First())
	if err != nil {
		return err
	}
	t, err := a.store.GetTorrent(ctx, ref)
	if err != nil {
		return err
	}
	trackers, err := a.store.TorrentTrackers(ctx, ref)
	if err != nil {
		return err
	}

	if a.cmd.String("output") == "json" {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(map[string]any{"torrent": t, "trackers": trackers})
	}

	fmt.Printf("%s\n\n", t.Name)
	rows := [][]string{
		{"Instance", t.InstanceName},
		{"Infohash", t.Hash},
		{"State", t.State},
		{"Size", formatBytes(t.Size)},
		{"Progress", fmt.Sprintf("%.1f%%", t.Progress*100)},
		{"Ratio", fmt.Sprintf("%.3f", t.Ratio)},
		{"Uploaded", formatBytes(t.Uploaded)},
		{"Downloaded", formatBytes(t.Downloaded)},
		{"Seeded for", formatDuration(t.SeedingTime)},
		{"Added", formatTime(t.AddedOn)},
		{"Category", t.Category},
		{"Tags", strings.Join(t.Tags, ", ")},
		{"Save path", t.SavePath},
	}
	if t.Tracker != nil {
		rows = append(rows, []string{"Tracker", t.Tracker.Name})
		if t.Tracker.Message != "" {
			rows = append(rows, []string{"Tracker says", t.Tracker.Message})
		}
	}
	if t.Risk != model.RiskNone {
		rows = append(rows, []string{"Risk", fmt.Sprintf("%s — %s", t.Risk, t.RiskReason)})
	}
	if err := renderTable([]string{"FIELD", "VALUE"}, rows); err != nil {
		return err
	}
	// Announce URLs carry the passkey, so only hosts are printed.
	fmt.Fprintln(os.Stdout, "\nAnnounce hosts:")
	for _, tr := range trackers {
		fmt.Printf("  %-40s status=%d %s\n", tr.Host, tr.Status, tr.Message)
	}
	return nil
}

func addTorrents(ctx context.Context, a *app) error {
	in, err := a.store.ResolveInstance(ctx, a.cmd.String("instance"))
	if err != nil {
		return fail(exitConfig, "unknown instance %q", a.cmd.String("instance"))
	}

	req := action.AddRequest{
		Instance:     in.ID,
		Category:     a.cmd.String("category"),
		Tags:         a.cmd.StringSlice("tag"),
		SavePath:     a.cmd.String("save-path"),
		Paused:       a.cmd.Bool("paused"),
		SkipChecking: a.cmd.Bool("skip-checking"),
		Actor:        "cli",
	}
	for _, arg := range a.cmd.Args().Slice() {
		if strings.HasPrefix(arg, "magnet:") {
			req.Magnets = append(req.Magnets, arg)
			continue
		}
		data, err := os.ReadFile(arg)
		if err != nil {
			return fail(exitConfig, "reading %s: %v", arg, err)
		}
		req.Files = append(req.Files, qbit.NamedFile{Name: arg, Data: data})
	}
	if len(req.Files) == 0 && len(req.Magnets) == 0 {
		return fail(exitConfig, "nothing to add: pass .torrent files or magnet links")
	}

	dispatcher := newDispatcher(a)
	res, err := dispatcher.Add(ctx, indexer.New(a.store, a.log), req)
	if err != nil {
		return err
	}
	for _, added := range res.Added {
		fmt.Printf("added: %s\n", added.Name)
	}
	for _, dup := range res.Duplicates {
		fmt.Printf("already present: %s\n", dup.Name)
	}
	for _, f := range res.Failed {
		fmt.Fprintf(stderr(), "failed: %s: %s\n", f.Name, f.Error)
	}
	if len(res.Failed) > 0 {
		if len(res.Added) > 0 {
			return codedError{code: exitWarnings, err: fmt.Errorf("%d of %d failed",
				len(res.Failed), len(res.Failed)+len(res.Added))}
		}
		return fail(exitFailure, "nothing was added")
	}
	return nil
}

// runAction resolves targets and dispatches a parameterless action.
func runAction(ctx context.Context, a *app, name string, params func(a *app) action.Params, destructive bool) error {
	p := action.Params{}
	if params != nil {
		p = params(a)
	}
	return runActionWith(ctx, a, name, p, a.cmd.Args().Slice(), destructive)
}

// runActionWith dispatches with explicit targets, falling back to stdin or
// to the filter flags.
//
// Filters may only stand in for targets on non-destructive actions: a
// filter that matches one set when it is read and another when it runs is
// exactly how the wrong terabyte gets erased.
func runActionWith(ctx context.Context, a *app, name string, params action.Params, args []string, destructive bool) error {
	targets, err := collectTargets(ctx, a, args, destructive)
	if err != nil {
		return err
	}
	if len(targets) == 0 {
		return fail(exitConfig, "no targets: pass instance/hash pairs, --from-stdin, or filters")
	}

	if destructive {
		dispatcher := newDispatcher(a)
		pf, err := dispatcher.Inspect(ctx, targets)
		if err != nil {
			return err
		}
		printBlastRadius(pf, params)
		ok, err := confirm(a, fmt.Sprintf("Proceed with %s on %d torrent(s)?", name, pf.Torrents))
		if err != nil {
			return err
		}
		if !ok {
			return fail(exitFailure, "cancelled")
		}
	}

	dispatcher := newDispatcher(a)
	res, err := dispatcher.Do(ctx, action.Request{
		Action: name, Targets: targets, Params: params, Actor: "cli",
	})
	if err != nil {
		return err
	}
	for _, ok := range res.OK {
		fmt.Printf("%s: %d torrent(s) accepted\n", ok.Name, ok.Count)
	}
	for _, f := range res.Failed {
		fmt.Fprintf(stderr(), "%s: %s\n", f.Name, f.Error)
	}
	switch {
	case res.Partial():
		return codedError{code: exitWarnings, err: fmt.Errorf("partially applied")}
	case len(res.Failed) > 0:
		return fail(exitUnreachable, "no instance accepted the action")
	}
	return nil
}

func printBlastRadius(pf action.Preflight, params action.Params) {
	fmt.Fprintf(stderr(), "\n%d torrent(s), %s total\n", pf.Torrents, formatBytes(pf.SizeBytes))
	for _, i := range pf.Instances {
		fmt.Fprintf(stderr(), "  %s: %d\n", i.Name, i.Count)
	}
	if params.DeleteFiles {
		fmt.Fprintf(stderr(), "\n  THE DOWNLOADED FILES WILL BE ERASED FROM DISK.\n")
	}
	if len(pf.Obligations) > 0 {
		fmt.Fprintf(stderr(), "\n%d torrent(s) still owe their tracker:\n", len(pf.Obligations))
		for i, o := range pf.Obligations {
			if i >= 10 {
				fmt.Fprintf(stderr(), "  …and %d more\n", len(pf.Obligations)-10)
				break
			}
			fmt.Fprintf(stderr(), "  %s: %s\n", o.Tracker, o.Detail)
		}
	}
	fmt.Fprintln(stderr())
}

// collectTargets resolves explicit arguments, stdin, or filter flags.
func collectTargets(ctx context.Context, a *app, args []string, destructive bool) ([]model.TorrentRef, error) {
	var targets []model.TorrentRef

	for _, arg := range args {
		ref, err := parseTarget(ctx, a, arg)
		if err != nil {
			return nil, err
		}
		targets = append(targets, ref)
	}
	if a.cmd.Bool("from-stdin") {
		scanner := bufio.NewScanner(os.Stdin)
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" {
				continue
			}
			ref, err := parseTarget(ctx, a, line)
			if err != nil {
				return nil, err
			}
			targets = append(targets, ref)
		}
		if err := scanner.Err(); err != nil {
			return nil, err
		}
	}
	if len(targets) > 0 {
		return targets, nil
	}
	if destructive {
		return nil, fail(exitConfig,
			"destructive actions need explicit targets or --from-stdin, never a filter")
	}
	if !hasFilterFlags(a) {
		return nil, nil
	}
	page, err := a.store.QueryTorrents(ctx, filterFromFlags(a))
	if err != nil {
		return nil, err
	}
	for _, t := range page.Items {
		targets = append(targets, t.Ref())
	}
	return targets, nil
}

// parseTarget accepts "name/hash", "id/hash", or a bare hash when exactly
// one instance holds it.
func parseTarget(ctx context.Context, a *app, arg string) (model.TorrentRef, error) {
	var ref model.TorrentRef
	arg = strings.TrimSpace(arg)
	if arg == "" {
		return ref, fail(exitConfig, "empty target")
	}

	instanceRef, hash, ok := strings.Cut(arg, "/")
	if !ok {
		hash = strings.ToLower(arg)
		instances, err := a.store.CrossSeedInstances(ctx, hash)
		if err != nil {
			return ref, err
		}
		switch len(instances) {
		case 0:
			return ref, fail(exitConfig, "no torrent with hash %s", shortHash(hash))
		case 1:
			return model.TorrentRef{Instance: instances[0], Hash: hash}, nil
		default:
			return ref, fail(exitConfig,
				"hash %s exists on %d instances; qualify it as instance/hash",
				shortHash(hash), len(instances))
		}
	}

	in, err := a.store.ResolveInstance(ctx, instanceRef)
	if err != nil {
		return ref, fail(exitConfig, "unknown instance %q", instanceRef)
	}
	return model.TorrentRef{Instance: in.ID, Hash: strings.ToLower(hash)}, nil
}

func hasFilterFlags(a *app) bool {
	for _, name := range []string{"query", "instance", "tracker", "state", "group",
		"category", "tag", "risk", "unregistered", "cross-seed", "ratio-lt", "ratio-gt"} {
		if a.cmd.IsSet(name) {
			return true
		}
	}
	return false
}

func filterFromFlags(a *app) store.Filter {
	f := store.Filter{
		Query:      a.cmd.String("query"),
		Trackers:   a.cmd.StringSlice("tracker"),
		States:     a.cmd.StringSlice("state"),
		Groups:     a.cmd.StringSlice("group"),
		Categories: a.cmd.StringSlice("category"),
		Tags:       a.cmd.StringSlice("tag"),
		Risks:      a.cmd.StringSlice("risk"),
		Sort:       a.cmd.String("sort"),
		Limit:      int(a.cmd.Int("limit")),
	}
	for _, raw := range a.cmd.StringSlice("instance") {
		if id, err := strconv.ParseInt(raw, 10, 64); err == nil {
			f.Instances = append(f.Instances, id)
		}
	}
	if a.cmd.Bool("unregistered") {
		v := true
		f.Unregistered = &v
	}
	if a.cmd.Bool("cross-seed") {
		v := true
		f.CrossSeed = &v
	}
	if a.cmd.IsSet("ratio-lt") {
		v := a.cmd.Float("ratio-lt")
		f.RatioLT = &v
	}
	if a.cmd.IsSet("ratio-gt") {
		v := a.cmd.Float("ratio-gt")
		f.RatioGT = &v
	}
	return f
}

// newDispatcher builds an action dispatcher for one-shot CLI use. Its SSE
// hub has no subscribers, which is exactly right: nothing is listening.
func newDispatcher(a *app) *action.Dispatcher {
	hub := sse.NewHub(sse.Options{Log: a.log})
	return action.New(a.store, qbit.NewPool(), hub, a.cfg.Actions, a.cfg.Poll, a.log)
}
