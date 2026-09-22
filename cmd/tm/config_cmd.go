package main

import (
	"context"
	"fmt"
	"os"

	"github.com/urfave/cli/v3"

	"github.com/sblah/torrent-manager/internal/config"
)

func configCommand() *cli.Command {
	return &cli.Command{
		Name:  "config",
		Usage: "inspect and validate configuration",
		Commands: []*cli.Command{
			{
				Name:  "init",
				Usage: "write a commented starter configuration to stdout",
				Action: func(ctx context.Context, cmd *cli.Command) error {
					_, err := fmt.Fprint(os.Stdout, config.Example())
					return err
				},
			},
			{
				Name:  "check",
				Usage: "validate the configuration and print the effective values",
				Action: func(ctx context.Context, cmd *cli.Command) error {
					a, err := newApp(cmd)
					if err != nil {
						return err
					}
					out, err := a.cfg.Redacted().YAML()
					if err != nil {
						return err
					}
					source := a.cfg.Path
					if source == "" {
						source = "(defaults; no file found)"
					}
					fmt.Fprintf(os.Stderr, "config: %s\n\n", source)
					fmt.Fprint(os.Stdout, out)
					return nil
				},
			},
			{
				Name:  "path",
				Usage: "print which configuration file would be loaded",
				Action: func(ctx context.Context, cmd *cli.Command) error {
					path := config.Locate(cmd.String("config"))
					if path == "" {
						fmt.Println("(none found; built-in defaults would be used)")
						return nil
					}
					fmt.Println(path)
					return nil
				},
			},
		},
	}
}

func migrateCommand() *cli.Command {
	return &cli.Command{
		Name:  "migrate",
		Usage: "apply pending schema migrations",
		Flags: []cli.Flag{
			&cli.BoolFlag{Name: "status", Usage: "print versions without applying anything"},
			&cli.BoolFlag{Name: "dry-run", Usage: "print the SQL that would run"},
		},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			a, err := newApp(cmd)
			if err != nil {
				return err
			}
			defer a.close()

			if cmd.Bool("status") {
				// Opening applies migrations, so status must not use the
				// normal path: report from a read-only inspection instead.
				if err := a.openStoreNoMigrate(ctx); err != nil {
					return err
				}
				applied, available, pending, err := a.store.SchemaStatus(ctx)
				if err != nil {
					return err
				}
				fmt.Printf("applied:   %d\navailable: %d\npending:   %d\n",
					applied, available, len(pending))
				for _, p := range pending {
					fmt.Printf("  - %s\n", p)
				}
				return nil
			}

			if cmd.Bool("dry-run") {
				if err := a.openStoreNoMigrate(ctx); err != nil {
					return err
				}
				sql, err := a.store.PendingSQL(ctx)
				if err != nil {
					return err
				}
				if sql == "" {
					fmt.Fprintln(os.Stderr, "no pending migrations")
					return nil
				}
				fmt.Fprint(os.Stdout, sql)
				return nil
			}

			if err := a.openStore(ctx); err != nil {
				return err
			}
			applied, available, _, err := a.store.SchemaStatus(ctx)
			if err != nil {
				return err
			}
			fmt.Printf("schema is at version %d of %d\n", applied, available)
			return nil
		},
	}
}
