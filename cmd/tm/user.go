package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/urfave/cli/v3"
	"golang.org/x/term"

	"github.com/sblah/torrent-manager/internal/auth"
	"github.com/sblah/torrent-manager/internal/store"
)

func userCommand() *cli.Command {
	return &cli.Command{
		Name:  "user",
		Usage: "manage the single built-in account",
		Commands: []*cli.Command{
			{
				Name:  "set-password",
				Usage: "create or replace the account password",
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "username", Value: "admin"},
				},
				Action: withStore(func(ctx context.Context, a *app) error {
					username := a.cmd.String("username")
					if existing, err := a.store.GetUser(ctx); err == nil && !a.cmd.IsSet("username") {
						username = existing.Username
					}

					// Never accepted as a flag: argv is visible in ps and
					// lands in shell history.
					password, err := readPassword("New password: ")
					if err != nil {
						return err
					}
					// Only ask twice interactively: a piped password is a
					// single line, and asking again would read EOF.
					if term.IsTerminal(int(os.Stdin.Fd())) {
						again, err := readPassword("Repeat password: ")
						if err != nil {
							return err
						}
						if password != again {
							return fail(exitFailure, "passwords do not match")
						}
					}

					manager := auth.New(a.store, a.cfg.Security, nil)
					if err := manager.SetPassword(ctx, username, password); err != nil {
						return err
					}
					fmt.Printf("password set for %q; all sessions revoked\n", username)
					return nil
				}),
			},
			{
				Name:  "show",
				Usage: "print the account and its live session count",
				Action: withStore(func(ctx context.Context, a *app) error {
					u, err := a.store.GetUser(ctx)
					if errors.Is(err, store.ErrNotFound) {
						fmt.Println("no account configured; run: tm user set-password")
						return nil
					}
					if err != nil {
						return err
					}
					sessions, err := a.store.CountSessions(ctx)
					if err != nil {
						return err
					}
					return a.render(
						[]string{"USERNAME", "UPDATED", "SESSIONS"},
						[][]string{{u.Username, formatTime(u.UpdatedAt), fmt.Sprint(sessions)}},
						map[string]any{
							"username": u.Username, "updated_at": u.UpdatedAt, "sessions": sessions,
						})
				}),
			},
			{
				Name:  "sessions",
				Usage: "manage live sessions",
				Commands: []*cli.Command{
					{
						Name:  "revoke",
						Usage: "end sessions",
						Flags: []cli.Flag{
							&cli.BoolFlag{Name: "all", Usage: "revoke every session"},
						},
						Action: withStore(func(ctx context.Context, a *app) error {
							if !a.cmd.Bool("all") {
								return fail(exitConfig, "pass --all to revoke every session")
							}
							n, err := a.store.DeleteAllSessions(ctx)
							if err != nil {
								return err
							}
							fmt.Printf("revoked %d session(s)\n", n)
							return nil
						}),
					},
				},
			},
		},
	}
}

// readPassword reads from the terminal with echo disabled, or from stdin
// when piped.
func readPassword(prompt string) (string, error) {
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil && line == "" {
			return "", fmt.Errorf("reading password from stdin: %w", err)
		}
		return strings.TrimRight(line, "\r\n"), nil
	}
	fmt.Fprint(os.Stderr, prompt)
	raw, err := term.ReadPassword(fd)
	fmt.Fprintln(os.Stderr)
	if err != nil {
		return "", fmt.Errorf("reading password: %w", err)
	}
	return string(raw), nil
}

// confirm asks for an explicit yes unless --yes was passed.
func confirm(a *app, question string) (bool, error) {
	if a.cmd.Bool("yes") {
		return true, nil
	}
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return false, fail(exitConfig,
			"refusing to continue without confirmation; pass --yes in a script")
	}
	fmt.Fprintf(os.Stderr, "%s [yes/N]: ", question)
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil {
		return false, err
	}
	return strings.EqualFold(strings.TrimSpace(line), "yes"), nil
}
