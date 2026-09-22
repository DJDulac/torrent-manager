package main

import (
	"context"
	"encoding/hex"
	"fmt"
	"math/rand"
	"time"

	"github.com/urfave/cli/v3"

	"github.com/sblah/torrent-manager/internal/model"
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
		if err := a.store.UpsertTorrents(ctx, in.ID, rows); err != nil {
			return err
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
	}

	if err := a.store.WriteRollups(ctx); err != nil {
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
