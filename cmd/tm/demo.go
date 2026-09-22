package main

import (
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/rand"
	"time"

	"github.com/urfave/cli/v3"

	"github.com/sblah/torrent-manager/internal/content"
	"github.com/sblah/torrent-manager/internal/model"
	"github.com/sblah/torrent-manager/internal/store"
)

// demoCommand fills a database with plausible data. The table renderer is
// verified by hand against this rather than by a browser test suite, which
// would be a build dependency the frontend deliberately does not have.
func demoCommand() *cli.Command {
	return &cli.Command{
		Name:  "demo",
		Usage: "development helpers",
		Commands: []*cli.Command{
			{
				Name:  "seed",
				Usage: "fill the database with fake instances, trackers and torrents",
				Flags: []cli.Flag{
					&cli.IntFlag{Name: "instances", Value: 3},
					&cli.IntFlag{Name: "torrents", Value: 40, Usage: "per instance"},
				},
				Action: withStore(seedDemo),
			},
		},
	}
}

const day = int64(86400)

// randomHash builds a full 40-character infohash. Padding a single int63
// would leave the leading half zeroed, which makes short-hash display
// useless for telling rows apart.
func randomHash(rng *rand.Rand) string {
	raw := make([]byte, 20)
	for i := range raw {
		raw[i] = byte(rng.Intn(256))
	}
	return hex.EncodeToString(raw)
}

func seedDemo(ctx context.Context, a *app) error {
	// Seeded deterministically so two runs produce comparable databases.
	rng := rand.New(rand.NewSource(1))
	totals := map[int64]instanceTotals{}

	trackers := []struct{ slug, name, host string }{
		{"example-hd", "Example HD", "announce.example-hd.org"},
		{"retro-tracker", "Retro Tracker", "tracker.retro.example"},
		{"open-public", "Open Public", "open.public.example"},
	}
	ids := map[string]int64{}
	for _, tr := range trackers {
		id, err := a.store.UpsertTracker(ctx, model.Tracker{
			Slug: tr.slug, Name: tr.name, SiteURL: "https://" + tr.host,
			ProwlarrSynced: tr.slug != "open-public",
		})
		if err != nil {
			return err
		}
		if err := a.store.AddTrackerHost(ctx, id, tr.host); err != nil {
			return err
		}
		ids[tr.slug] = id

		// A taxonomy for the Prowlarr-synced trackers, so the category
		// half of the tracker panel has something to show. The public one
		// is left bare, which is what an unsynced tracker looks like.
		if tr.slug != "open-public" {
			if err := a.store.ReplaceCategories(ctx, id, demoCategories()); err != nil {
				return err
			}
		}
	}

	// One tracker gets a real policy, so risk states have something to say.
	ratio, seedTime, window := 1.0, 3*day, 14*day
	if err := a.store.SetPolicy(ctx, ids["example-hd"], model.Policy{
		MinRatio: &ratio, MinSeedTime: &seedTime, HNRWindow: &window,
		Notes: "Seed to 1.0 or 72h, whichever comes first.",
	}); err != nil {
		return err
	}

	names := []string{
		"Ubuntu.24.04.LTS.desktop.amd64.iso", "Some.Release.2024.2160p.REMUX-GRP",
		"Another.Thing.S03E07.1080p.WEB-DL", "Old.Documentary.1998.DVDRip",
		"Live.Album.2019.FLAC.24bit", "Big.Dataset.2024.tar",
		"Indie.Game.Soundtrack.FLAC", "Conference.Talks.2023.1080p",
	}
	states := []string{"stalledUP", "uploading", "downloading", "pausedUP", "checkingUP", "missingFiles"}
	categories := []string{"movies", "tv", "music", ""}
	instanceNames := []string{"seedbox-nl", "seedbox-de", "home-nas", "backup-box", "old-server"}

	count := int(a.cmd.Int("instances"))
	if count > len(instanceNames) {
		count = len(instanceNames)
	}
	perInstance := int(a.cmd.Int("torrents"))

	for i := range count {
		name := instanceNames[i]
		// Disabled: nothing here should try to reach a seedbox that does
		// not exist.
		in, err := a.store.CreateInstance(ctx, model.Instance{
			Name: name, BaseURL: fmt.Sprintf("http://%s.example:8080", name),
			Username: "admin", Password: "not-a-real-password",
			Enabled: false, AllowedPaths: []string{"/data"},
		})
		if err != nil {
			return err
		}
		if err := a.store.SetInstanceStatus(ctx, in.ID, model.InstanceOK, "", "2.11.0", "v5.0.0"); err != nil {
			return err
		}

		var uploaded, downloaded, size int64
		rows := make([]model.Torrent, 0, perInstance)
		for j := range perInstance {
			added := time.Now().Unix() - int64(rng.Intn(60))*day
			rows = append(rows, model.Torrent{
				Hash:         randomHash(rng),
				Name:         fmt.Sprintf("%s.part%02d", names[(i*7+j)%len(names)], j),
				Size:         int64(rng.Intn(60)+1) << 30,
				Progress:     1,
				State:        states[(i+j)%len(states)],
				UpSpeed:      int64(rng.Intn(4)) << 20,
				Uploaded:     int64(rng.Intn(200)) << 30,
				Downloaded:   int64(rng.Intn(60)+1) << 30,
				Ratio:        float64(rng.Intn(300)) / 100,
				AddedOn:      added,
				CompletionOn: added + 3600,
				SeedingTime:  int64(rng.Intn(20)) * day,
				Category:     categories[j%len(categories)],
				Tags:         []string{"archive"}[:j%2],
				SavePath:     "/data/" + []string{"movies", "tv", "music", "misc"}[j%4],
			})
		}
		for _, row := range rows {
			uploaded += row.Uploaded
			downloaded += row.Downloaded
			size += row.Size
		}
		totals[in.ID] = instanceTotals{uploaded: uploaded, downloaded: downloaded, size: size}

		if err := a.store.UpsertTorrents(ctx, in.ID, rows); err != nil {
			return err
		}

		for _, row := range rows {
			// A unique layout per torrent: these form no group, which is
			// what most of a real pool looks like. The deliberate groups
			// are added afterwards.
			err := a.store.SaveContent(ctx, model.Content{
				InfoHash: row.Hash, Status: model.ContentOK, Algo: content.Algo,
				LayoutKey: demoKey("solo-" + row.Hash), LooseKey: demoKey("solo-loose-" + row.Hash),
				PieceDigest: demoKey("solo-digest-" + row.Hash), PieceLength: 1 << 24,
				FileCount: 1, ContentSize: row.Size, BaseName: row.Name,
				ScannedAt: time.Now().Unix(),
			})
			if err != nil {
				return err
			}
		}

		for j, row := range rows {
			tr := trackers[(i+j)%len(trackers)]
			msg, status := "", 2
			if j%17 == 0 {
				msg, status = "Unregistered torrent", 4
			}
			err := a.store.SetTorrentTrackers(ctx,
				model.TorrentRef{Instance: in.ID, Hash: row.Hash},
				[]model.TorrentTracker{{
					URL:  fmt.Sprintf("https://%s/PASSKEY%d/announce", tr.host, j),
					Host: tr.host, Status: status, Message: msg,
				}})
			if err != nil {
				return err
			}
		}
	}

	// A deliberate cross-seed: the same infohash on two instances.
	instances, err := a.store.ListInstances(ctx)
	if err != nil {
		return err
	}
	if len(instances) >= 2 {
		shared := model.Torrent{
			Hash: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			Name: "Shared.Release.2024.1080p.BluRay-GRP",
			Size: 8 << 30, Progress: 1, State: "stalledUP", Ratio: 2.5,
			Uploaded: 20 << 30, Downloaded: 8 << 30,
			AddedOn: time.Now().Unix() - 5*day, SeedingTime: 5 * day,
			SavePath: "/data/movies",
		}
		for _, in := range instances[:2] {
			if err := a.store.UpsertTorrents(ctx, in.ID, []model.Torrent{shared}); err != nil {
				return err
			}
		}
		err = a.store.SaveContent(ctx, model.Content{
			InfoHash: shared.Hash, Status: model.ContentOK, Algo: content.Algo,
			LayoutKey: demoKey("shared"), LooseKey: demoKey("shared-loose"),
			PieceDigest: demoKey("shared-digest"), PieceLength: 1 << 24,
			FileCount: 1, ContentSize: shared.Size, BaseName: shared.Name,
			ScannedAt: time.Now().Unix(),
		})
		if err != nil {
			return err
		}
	}

	if err := seedContentGroups(ctx, a, trackers, ids, instances); err != nil {
		return err
	}
	if err := a.store.WriteRollups(ctx); err != nil {
		return err
	}
	if err := backfillRollups(ctx, a, rng, instances, totals); err != nil {
		return err
	}
	stats, err := a.store.Stats(ctx)
	if err != nil {
		return err
	}
	fmt.Printf("seeded %d torrents across %d instances and %d trackers\n",
		stats.Torrents, stats.Instances, stats.Trackers)
	fmt.Fprintln(stderr(), "instances are created disabled; nothing will be polled")
	return nil
}

// instanceTotals is what an instance's torrents actually add up to.
type instanceTotals struct{ uploaded, downloaded, size int64 }

// backfillRollups invents 72 hours of hourly history so the dashboard's
// charts have a shape to draw.
//
// It works *backwards* from each instance's real totals, so the newest
// backfilled hour equals what the torrents actually say. Inventing an
// unrelated ramp instead leaves a cliff at the current hour the moment
// the server's maintenance loop folds in the real figures — which looks
// like a charting bug and is not one.
//
// The per-hour amounts carry a daily rhythm rather than being flat: a
// straight ramp would hide a chart that is not really plotting deltas.
func backfillRollups(ctx context.Context, a *app, rng *rand.Rand, instances []model.Instance, totals map[int64]instanceTotals) error {
	const hours = 72
	nowHour := (time.Now().Unix() / 3600) * 3600

	for _, in := range instances {
		total := totals[in.ID]

		// Draw an hourly shape first, then scale it so the hours sum to
		// at most the real total and the last hour lands exactly on it.
		shape := make([]float64, hours+1)
		var sum float64
		for h := range shape {
			hour := nowHour - int64(hours-h)*3600
			local := time.Unix(hour, 0).Hour()
			busy := 1.0
			switch {
			case local >= 19 || local <= 1:
				busy = 3.0 // evening
			case local >= 2 && local <= 7:
				busy = 0.25 // overnight
			}
			shape[h] = busy * float64(rng.Intn(6)+1)
			sum += shape[h]
		}

		// Two thirds of the lifetime total accrued in the window; the
		// rest predates it, which is what a real instance looks like.
		window := float64(total.uploaded) * 2 / 3
		cumulative := total.uploaded - int64(window)

		for h := range shape {
			hour := nowHour - int64(hours-h)*3600
			if sum > 0 {
				cumulative += int64(window * shape[h] / sum)
			}
			if h == len(shape)-1 {
				cumulative = total.uploaded // land exactly on the real figure
			}
			err := a.store.WriteRollupAt(ctx, "instance", in.ID, hour, store.RollupPoint{
				Torrents:   int64(in.Torrents),
				Size:       total.size,
				Uploaded:   cumulative,
				Downloaded: total.downloaded,
			})
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// demoCategories is a plausible tracker taxonomy: native ids under the
// normalised Newznab groups, the shape Prowlarr reports.
func demoCategories() []model.Category {
	groups := []struct {
		newznab int64
		name    string
		subs    []string
	}{
		{2000, "Movies", []string{"Movies/HD", "Movies/UHD", "Movies/Remux", "Movies/Foreign"}},
		{5000, "TV", []string{"TV/SD", "TV/HD", "TV/UHD", "TV/Documentary"}},
		{3000, "Audio", []string{"Audio/MP3", "Audio/Lossless", "Audio/Video"}},
		{7000, "Books", []string{"Books/EBook", "Books/Comics"}},
	}

	var out []model.Category
	for _, g := range groups {
		out = append(out, model.Category{ID: g.newznab, Newznab: g.newznab, Name: g.name})
		for i, sub := range g.subs {
			out = append(out, model.Category{
				// Tracker-native ids that normalise back to the group.
				ID:      g.newznab + int64(10*(i+1)),
				Newznab: g.newznab,
				Name:    sub,
				Parent:  g.newznab,
			})
		}
	}
	return out
}

// seedContentGroups builds three deliberate content groups so the Content
// view can be checked by hand, covering the three things it has to say
// differently:
//
//   - proven identical, and missing from a tracker you use
//   - the same file layout that cannot be *proven* identical, because the
//     piece length differs
//   - related but not identical, which is the case that gets an upload
//     rejected
//
// The identities are written straight to the store because the demo's
// instances are disabled: there is no qBittorrent to export from.
func seedContentGroups(ctx context.Context, a *app, trackers []struct{ slug, name, host string },
	trackerIDs map[string]int64, instances []model.Instance) error {

	if len(instances) < 2 || len(trackers) < 3 {
		return nil
	}

	// A torrent on a named tracker, with its identity.
	place := func(instance int64, hash, name, trackerSlug string, identity model.Content) error {
		err := a.store.UpsertTorrents(ctx, instance, []model.Torrent{{
			Hash: hash, Name: name, Size: identity.ContentSize, Progress: 1,
			State: "stalledUP", Ratio: 2.1, Uploaded: identity.ContentSize * 2,
			Downloaded: identity.ContentSize, AddedOn: time.Now().Unix() - 12*day,
			SeedingTime: 12 * day, Category: "movies", SavePath: "/data/movies",
		}})
		if err != nil {
			return err
		}
		host := ""
		for _, tr := range trackers {
			if tr.slug == trackerSlug {
				host = tr.host
			}
		}
		if host != "" {
			err = a.store.SetTorrentTrackers(ctx,
				model.TorrentRef{Instance: instance, Hash: hash},
				[]model.TorrentTracker{{
					URL:  "https://" + host + "/PASSKEY/announce",
					Host: host, Status: 2,
				}})
			if err != nil {
				return err
			}
		}
		identity.InfoHash = hash
		identity.Status = model.ContentOK
		identity.Algo = content.Algo
		identity.ScannedAt = time.Now().Unix()
		return a.store.SaveContent(ctx, identity)
	}

	const gib = int64(1) << 30

	// 1. Proven identical on two trackers, absent from the third.
	verified := model.Content{
		LayoutKey: demoKey("layout-verified"), LooseKey: demoKey("loose-verified"),
		PieceDigest: demoKey("digest-a"), PieceLength: 1 << 24,
		FileCount: 3, ContentSize: 24 * gib, BaseName: "Verified.Release.2024.2160p.REMUX-GRP",
	}
	if err := place(instances[0].ID, demoHash("verified", 0),
		"Verified.Release.2024.2160p.REMUX-GRP", trackers[0].slug, verified); err != nil {
		return err
	}
	if err := place(instances[1].ID, demoHash("verified", 1),
		"Verified Release 2024 2160p REMUX GRP", trackers[1].slug, verified); err != nil {
		return err
	}

	// 2. The same layout, a different piece length — so it cannot be
	//    proven identical, which is not the same as being different.
	layoutOnly := model.Content{
		LayoutKey: demoKey("layout-unverified"), LooseKey: demoKey("loose-unverified"),
		PieceDigest: demoKey("digest-b"), PieceLength: 1 << 24,
		FileCount: 1, ContentSize: 9 * gib, BaseName: "Unproven.Release.2023.1080p-GRP",
	}
	if err := place(instances[0].ID, demoHash("unproven", 0),
		"Unproven.Release.2023.1080p-GRP", trackers[0].slug, layoutOnly); err != nil {
		return err
	}
	other := layoutOnly
	other.PieceDigest = demoKey("digest-c")
	other.PieceLength = 1 << 23
	if err := place(instances[1].ID, demoHash("unproven", 1),
		"Unproven.Release.2023.1080p-GRP", trackers[2].slug, other); err != nil {
		return err
	}

	// 3. Related but not identical: the same shape, one extra file.
	related := model.Content{
		LayoutKey: demoKey("layout-related"), LooseKey: demoKey("loose-unverified"),
		PieceDigest: demoKey("digest-d"), PieceLength: 1 << 24,
		FileCount: 2, ContentSize: 9 * gib, BaseName: "Unproven.Release.2023.1080p-GRP.PROPER",
	}
	if err := place(instances[0].ID, demoHash("related", 0),
		"Unproven.Release.2023.1080p-GRP.PROPER", trackers[1].slug, related); err != nil {
		return err
	}
	if err := place(instances[1].ID, demoHash("related", 1),
		"Unproven.Release.2023.1080p-GRP.PROPER", trackers[2].slug, related); err != nil {
		return err
	}

	return nil
}

// demoKey makes a stable 64-character key, the shape a real content key
// has, so the abbreviated display distinguishes the demo's groups.
func demoKey(label string) string {
	sum := sha256.Sum256([]byte("torrent-manager-demo/key/" + label))
	return hex.EncodeToString(sum[:])
}

// demoHash makes a stable, obviously-fake 40-character infohash.
func demoHash(label string, n int) string {
	sum := sha1.Sum([]byte(fmt.Sprintf("torrent-manager-demo/%s/%d", label, n)))
	return hex.EncodeToString(sum[:])
}
