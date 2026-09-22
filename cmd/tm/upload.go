package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/urfave/cli/v3"

	"github.com/sblah/torrent-manager/internal/qbit"
	"github.com/sblah/torrent-manager/internal/upload"
)

func uploadCommand() *cli.Command {
	return &cli.Command{
		Name:  "upload",
		Usage: "prepare an upload to a tracker that is missing content you hold",
		Description: "Prepares; never submits. Nothing here logs into a tracker — " +
			"the output is a title, a description and a .torrent for you to paste " +
			"into the tracker's own upload form.",
		Commands: []*cli.Command{
			{
				Name:  "template",
				Usage: "per-tracker upload rules",
				Commands: []*cli.Command{
					{
						Name:      "show",
						Usage:     "print a tracker's upload rules",
						ArgsUsage: "<tracker>",
						Action:    withStore(showUploadTemplate),
					},
					{
						Name:      "set",
						Usage:     "set a tracker's upload rules",
						ArgsUsage: "<tracker>",
						Flags: []cli.Flag{
							&cli.StringFlag{Name: "source-flag", Usage: "info.source; changes the infohash"},
							&cli.StringFlag{Name: "title-file", Usage: "file holding the title template"},
							&cli.StringFlag{Name: "description-file", Usage: "file holding the BBCode template"},
							&cli.StringFlag{Name: "upload-url"},
							&cli.IntFlag{Name: "min-description"},
							&cli.BoolFlag{Name: "announce", Usage: "prompt for the announce URL"},
							&cli.BoolFlag{Name: "clear-announce"},
							&cli.BoolFlag{Name: "private", Value: true},
							&cli.BoolFlag{Name: "enabled", Value: true},
							&cli.StringFlag{Name: "rules", Usage: "free-text reminders"},
						},
						Action: withStore(setUploadTemplate),
					},
				},
			},
			{
				Name:      "prepare",
				Usage:     "build the title, description and .torrent for one tracker",
				ArgsUsage: "<group key|instance/hash>",
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "tracker", Required: true},
					&cli.StringFlag{Name: "out", Usage: "directory to write the .torrent into"},
					&cli.StringFlag{Name: "category"},
					&cli.StringFlag{Name: "mediainfo-file"},
					&cli.StringFlag{Name: "nfo-file"},
					&cli.StringFlag{Name: "screenshots"},
					&cli.StringFlag{Name: "notes"},
					&cli.BoolFlag{Name: "save-draft", Usage: "remember these fields for the next tracker"},
				},
				Action: withStore(prepareUpload),
			},
		},
	}
}

func showUploadTemplate(ctx context.Context, a *app) error {
	slug := a.cmd.Args().First()
	if slug == "" {
		return fail(exitConfig, "a tracker slug is required")
	}
	if _, err := a.store.GetTracker(ctx, slug); err != nil {
		return fail(exitConfig, "unknown tracker %q", slug)
	}
	t, err := a.store.UploadTemplate(ctx, slug)
	if err != nil {
		return err
	}
	if a.cmd.String("output") != "table" {
		return a.render(nil, nil, t)
	}

	announce := "not set"
	switch {
	case t.Undecryptable:
		announce = "stored, but cannot be decrypted"
	case t.AnnounceSet:
		announce = "stored (hidden — it carries your passkey)"
	}
	rows := [][]string{
		{"Enabled", boolText(t.Enabled)},
		{"Source flag", orDash(t.SourceFlag)},
		{"Set private", boolText(t.SetPrivate)},
		{"Announce", announce},
		{"Min description", fmt.Sprint(t.MinDescription)},
		{"Upload URL", orDash(t.UploadURL)},
		{"Title template", orDash(summarise(t.TitleFormat))},
		{"Description", orDash(summarise(t.Description))},
		{"Rules", orDash(summarise(t.Rules))},
	}
	if err := renderTable([]string{"FIELD", "VALUE"}, rows); err != nil {
		return err
	}
	if t.Description == "" {
		fmt.Fprintln(stderr(), "\nNo description template set; the built-in default is used.")
	}
	return nil
}

func setUploadTemplate(ctx context.Context, a *app) error {
	slug := a.cmd.Args().First()
	if slug == "" {
		return fail(exitConfig, "a tracker slug is required")
	}
	existing, err := a.store.UploadTemplate(ctx, slug)
	if err != nil {
		return err
	}
	if _, err := a.store.GetTracker(ctx, slug); err != nil {
		return fail(exitConfig, "unknown tracker %q", slug)
	}

	next := existing
	next.TrackerSlug = slug
	next.AnnounceURL = "" // empty keeps the stored one
	if a.cmd.IsSet("source-flag") {
		next.SourceFlag = a.cmd.String("source-flag")
	}
	if a.cmd.IsSet("upload-url") {
		next.UploadURL = a.cmd.String("upload-url")
	}
	if a.cmd.IsSet("min-description") {
		next.MinDescription = int(a.cmd.Int("min-description"))
	}
	if a.cmd.IsSet("private") {
		next.SetPrivate = a.cmd.Bool("private")
	}
	if a.cmd.IsSet("enabled") {
		next.Enabled = a.cmd.Bool("enabled")
	}
	if a.cmd.IsSet("rules") {
		next.Rules = a.cmd.String("rules")
	}
	for _, spec := range []struct {
		flag string
		dst  *string
	}{
		{"title-file", &next.TitleFormat},
		{"description-file", &next.Description},
	} {
		if path := a.cmd.String(spec.flag); path != "" {
			body, err := os.ReadFile(path)
			if err != nil {
				return fail(exitConfig, "reading %s: %v", path, err)
			}
			*spec.dst = string(body)
		}
	}
	if a.cmd.Bool("announce") {
		// Prompted, never a flag: an announce URL carries a passkey and
		// argv is visible in ps and lands in shell history.
		url, err := readPassword("Announce URL: ")
		if err != nil {
			return err
		}
		next.AnnounceURL = strings.TrimSpace(url)
	}

	if err := upload.Validate(next); err != nil {
		return fail(exitConfig, "%v", err)
	}
	if err := a.store.SetUploadTemplate(ctx, next); err != nil {
		return err
	}
	if a.cmd.Bool("clear-announce") {
		if err := a.store.ClearUploadAnnounce(ctx, slug); err != nil {
			return err
		}
	}
	fmt.Printf("upload rules saved for %s\n", slug)
	return nil
}

func prepareUpload(ctx context.Context, a *app) error {
	arg := a.cmd.Args().First()
	if arg == "" {
		return fail(exitConfig, "a group key or an instance/hash is required")
	}
	key, err := resolveGroupKey(ctx, a, arg)
	if err != nil {
		return err
	}

	draft, err := a.store.ContentDraft(ctx, key)
	if err != nil {
		return err
	}
	for _, spec := range []struct {
		flag string
		dst  *string
	}{
		{"mediainfo-file", &draft.MediaInfo},
		{"nfo-file", &draft.NFO},
	} {
		if path := a.cmd.String(spec.flag); path != "" {
			body, err := os.ReadFile(path)
			if err != nil {
				return fail(exitConfig, "reading %s: %v", path, err)
			}
			*spec.dst = string(body)
		}
	}
	if a.cmd.IsSet("screenshots") {
		draft.Screenshots = a.cmd.String("screenshots")
	}
	if a.cmd.IsSet("notes") {
		draft.Notes = a.cmd.String("notes")
	}

	service := upload.New(a.store, qbit.NewPool(), a.cfg.Poll.Timeout, version, a.log)
	req := upload.Request{
		LayoutKey: key,
		Tracker:   a.cmd.String("tracker"),
		Category:  a.cmd.String("category"),
		Draft:     draft,
		SaveDraft: a.cmd.Bool("save-draft"),
	}

	result, err := service.Prepare(ctx, req)
	if err != nil {
		return fail(exitUnreachable, "%v", err)
	}
	if a.cmd.String("output") != "table" {
		return a.render(nil, nil, result)
	}

	fmt.Printf("── title ──────────────────────────────\n%s\n\n", result.Title)
	if result.Category != "" {
		fmt.Printf("── category ───────────────────────────\n%s\n\n", result.Category)
	}
	fmt.Printf("── description ────────────────────────\n%s\n\n", result.Description)

	if out := a.cmd.String("out"); out != "" {
		data, filename, err := service.Torrent(ctx, req)
		if err != nil {
			return fail(exitUnreachable, "%v", err)
		}
		if err := os.MkdirAll(out, 0o755); err != nil {
			return err
		}
		path := filepath.Join(out, filename)
		if err := os.WriteFile(path, data, 0o644); err != nil {
			return err
		}
		fmt.Fprintf(stderr(), "wrote %s (%s, infohash %s)\n",
			path, formatBytes(int64(len(data))), shortHash(result.Torrent.InfoHash))
	} else {
		fmt.Fprintf(stderr(), "torrent: %s, infohash %s%s\n",
			result.Torrent.Filename, shortHash(result.Torrent.InfoHash),
			map[bool]string{true: " (changed by the source flag)"}[result.Torrent.InfoChanged])
		fmt.Fprintln(stderr(), "pass --out <dir> to write it")
	}

	if result.UploadURL != "" {
		fmt.Fprintf(stderr(), "upload form: %s\n", result.UploadURL)
	}
	if result.Rules != "" {
		fmt.Fprintf(stderr(), "\ntracker rules:\n%s\n", result.Rules)
	}
	if len(result.Warnings) > 0 {
		fmt.Fprintln(stderr(), "\nBefore you submit:")
		for _, warning := range result.Warnings {
			fmt.Fprintf(stderr(), "  - %s\n", warning)
		}
		return codedError{code: exitWarnings,
			err: fmt.Errorf("%d thing(s) worth checking", len(result.Warnings))}
	}
	return nil
}

// resolveGroupKey accepts a group key or a torrent, because in practice
// you have a torrent in front of you rather than a digest.
func resolveGroupKey(ctx context.Context, a *app, arg string) (string, error) {
	if !strings.Contains(arg, "/") {
		return arg, nil
	}
	ref, err := parseTarget(ctx, a, arg)
	if err != nil {
		return "", err
	}
	identity, err := a.store.ContentFor(ctx, ref.Hash)
	if err != nil {
		return "", fail(exitConfig, "%s has not been scanned yet", shortHash(ref.Hash))
	}
	if identity.LayoutKey == "" {
		return "", fail(exitConfig, "%s has no content identity (%s)",
			shortHash(ref.Hash), identity.Status)
	}
	return identity.LayoutKey, nil
}

func orDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "—"
	}
	return s
}

// summarise collapses a multi-line template to one line for a table.
func summarise(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	line, _, multi := strings.Cut(s, "\n")
	line = truncate(line, 48)
	if multi {
		return line + " …"
	}
	return line
}
