package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/urfave/cli/v3"

	"github.com/sblah/torrent-manager/internal/model"
	"github.com/sblah/torrent-manager/internal/qbit"
)

func instanceCommand() *cli.Command {
	return &cli.Command{
		Name:    "instance",
		Aliases: []string{"instances"},
		Usage:   "manage qBittorrent instances",
		Commands: []*cli.Command{
			{
				Name:   "list",
				Usage:  "list configured instances",
				Action: withStore(listInstances),
			},
			{
				Name:  "add",
				Usage: "add an instance (prompts for the password)",
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "name", Required: true},
					&cli.StringFlag{Name: "url", Required: true},
					&cli.StringFlag{Name: "username", Value: "admin"},
					&cli.DurationFlag{Name: "poll-interval"},
					&cli.StringSliceFlag{Name: "allowed-path"},
					&cli.BoolFlag{Name: "skip-tls-verify"},
				},
				Action: withStore(addInstance),
			},
			{
				Name:      "edit",
				Usage:     "edit an instance",
				ArgsUsage: "<name|id>",
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "name"},
					&cli.StringFlag{Name: "url"},
					&cli.StringFlag{Name: "username"},
					&cli.BoolFlag{Name: "password", Usage: "prompt for a new password"},
					&cli.DurationFlag{Name: "poll-interval"},
					&cli.StringSliceFlag{Name: "allowed-path"},
					&cli.BoolFlag{Name: "enabled", Value: true},
				},
				Action: withStore(editInstance),
			},
			{
				Name:      "test",
				Usage:     "check connectivity; exits non-zero on failure",
				ArgsUsage: "<name|id>",
				Action:    withStore(testInstance),
			},
			{
				Name:      "remove",
				Usage:     "remove an instance and its mirrored rows",
				ArgsUsage: "<name|id>",
				Flags: []cli.Flag{
					&cli.BoolFlag{Name: "purge", Usage: "also discard its history and notes"},
				},
				Action: withStore(removeInstance),
			},
		},
	}
}

func listInstances(ctx context.Context, a *app) error {
	list, err := a.store.ListInstances(ctx)
	if err != nil {
		return err
	}
	rows := make([][]string, 0, len(list))
	for _, i := range list {
		state := i.State
		if !i.Enabled {
			state = "disabled"
		}
		if i.Undecryptable {
			state = "undecryptable"
		}
		rows = append(rows, []string{
			fmt.Sprint(i.ID), i.Name, truncate(i.BaseURL, 40), state,
			i.AppVersion, fmt.Sprint(i.Torrents), formatBytes(i.SizeBytes),
			formatSpeed(i.UpSpeed), formatAgo(i.LastOKAt),
		})
	}
	return a.render(
		[]string{"ID", "NAME", "URL", "STATE", "VERSION", "TORRENTS", "SIZE", "UP", "LAST OK"},
		rows, list)
}

func addInstance(ctx context.Context, a *app) error {
	password, err := readPassword("Password: ")
	if err != nil {
		return err
	}
	in := model.Instance{
		Name:          a.cmd.String("name"),
		BaseURL:       strings.TrimRight(a.cmd.String("url"), "/"),
		Username:      a.cmd.String("username"),
		Password:      password,
		Enabled:       true,
		PollInterval:  a.cmd.Duration("poll-interval"),
		AllowedPaths:  a.cmd.StringSlice("allowed-path"),
		TLSSkipVerify: a.cmd.Bool("skip-tls-verify"),
	}

	// Same check the UI runs: prove the credentials work for reads before
	// saving something that only fails later.
	if err := probe(ctx, a, in); err != nil {
		return err
	}
	created, err := a.store.CreateInstance(ctx, in)
	if err != nil {
		return err
	}
	fmt.Printf("added instance %q (id %d)\n", created.Name, created.ID)
	return nil
}

func editInstance(ctx context.Context, a *app) error {
	in, err := resolveInstanceArg(ctx, a)
	if err != nil {
		return err
	}
	if v := a.cmd.String("name"); v != "" {
		in.Name = v
	}
	if v := a.cmd.String("url"); v != "" {
		in.BaseURL = strings.TrimRight(v, "/")
	}
	if v := a.cmd.String("username"); v != "" {
		in.Username = v
	}
	if a.cmd.IsSet("poll-interval") {
		in.PollInterval = a.cmd.Duration("poll-interval")
	}
	if a.cmd.IsSet("allowed-path") {
		in.AllowedPaths = a.cmd.StringSlice("allowed-path")
	}
	if a.cmd.IsSet("enabled") {
		in.Enabled = a.cmd.Bool("enabled")
	}
	if a.cmd.Bool("password") {
		password, err := readPassword("New password: ")
		if err != nil {
			return err
		}
		in.Password = password
	} else {
		in.Password = "" // keep the stored one
	}

	if err := a.store.UpdateInstance(ctx, in); err != nil {
		return err
	}
	fmt.Printf("updated instance %q\n", in.Name)
	return nil
}

func testInstance(ctx context.Context, a *app) error {
	in, err := resolveInstanceArg(ctx, a)
	if err != nil {
		return err
	}
	if in.Undecryptable {
		return fail(exitConfig, "%s: stored password cannot be decrypted; re-enter it", in.Name)
	}
	if err := probe(ctx, a, in); err != nil {
		return err
	}
	fmt.Printf("%s: ok\n", in.Name)
	return nil
}

// probe performs the connectivity check and maps its failure onto the
// exit code that describes it, so a health script can branch.
func probe(ctx context.Context, a *app, in model.Instance) error {
	client, err := qbit.New(qbit.Config{
		BaseURL:       in.BaseURL,
		Username:      in.Username,
		Password:      in.Password,
		TLSSkipVerify: in.TLSSkipVerify,
		Timeout:       a.cfg.Poll.Timeout,
	})
	if err != nil {
		return fail(exitConfig, "%v", err)
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	if err := client.Login(ctx); err != nil {
		switch {
		case isAuthError(err):
			return fail(exitAuth, "%s: %v", in.Name, err)
		default:
			return fail(exitUnreachable, "%s: %v", in.Name, err)
		}
	}
	api, app := client.Versions()
	count, err := client.TorrentCount(ctx)
	if err != nil {
		return fail(exitUnreachable, "%s: %v", in.Name, err)
	}
	fmt.Fprintf(stderr(), "%s: qBittorrent %s (API %s), %d torrents\n", in.Name, app, api, count)
	return nil
}

func removeInstance(ctx context.Context, a *app) error {
	in, err := resolveInstanceArg(ctx, a)
	if err != nil {
		return err
	}
	ok, err := confirm(a, fmt.Sprintf(
		"Remove %q and its %d mirrored rows? Nothing is deleted on the instance itself.",
		in.Name, in.Torrents))
	if err != nil {
		return err
	}
	if !ok {
		return fail(exitFailure, "cancelled")
	}
	if err := a.store.DeleteInstance(ctx, in.ID, a.cmd.Bool("purge")); err != nil {
		return err
	}
	fmt.Printf("removed instance %q\n", in.Name)
	return nil
}

func resolveInstanceArg(ctx context.Context, a *app) (model.Instance, error) {
	ref := a.cmd.Args().First()
	if ref == "" {
		return model.Instance{}, fail(exitConfig, "name or id is required")
	}
	in, err := a.store.ResolveInstance(ctx, ref)
	if err != nil {
		return in, fail(exitConfig, "unknown instance %q", ref)
	}
	return in, nil
}

func isAuthError(err error) bool {
	return err == qbit.ErrUnauthorised || err == qbit.ErrBanned ||
		strings.Contains(err.Error(), "credentials")
}
