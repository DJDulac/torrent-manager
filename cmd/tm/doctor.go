package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/urfave/cli/v3"

	"github.com/sblah/torrent-manager/internal/indexer"
	"github.com/sblah/torrent-manager/internal/model"
	"github.com/sblah/torrent-manager/internal/qbit"
	"github.com/sblah/torrent-manager/internal/secret"
	"github.com/sblah/torrent-manager/internal/store"
)

// check is one diagnostic result.
type check struct {
	Name   string `json:"name"`
	Status string `json:"status"` // ok | warn | fail
	Detail string `json:"detail"`
}

func doctorCommand() *cli.Command {
	return &cli.Command{
		Name:  "doctor",
		Usage: "one command to answer \"why isn't this working\"",
		Action: func(ctx context.Context, cmd *cli.Command) error {
			a, err := newApp(cmd)
			if err != nil {
				return err
			}
			defer a.close()
			return runDoctor(ctx, a)
		},
	}
}

func runDoctor(ctx context.Context, a *app) error {
	var checks []check
	add := func(name, status, format string, args ...any) {
		checks = append(checks, check{Name: name, Status: status, Detail: fmt.Sprintf(format, args...)})
	}

	// Configuration.
	source := a.cfg.Path
	if source == "" {
		source = "built-in defaults"
	}
	add("config", "ok", "loaded from %s", source)

	// Encryption key.
	if _, err := a.secretBox(); err != nil {
		add("secret key", "fail", "%v", err)
	} else {
		add("secret key", "ok", "%d-byte key available", secret.KeySize)
	}

	// Database.
	if err := a.openStore(ctx); err != nil {
		add("database", "fail", "%v", err)
		return report(a, checks)
	}
	applied, available, pending, err := a.store.SchemaStatus(ctx)
	if err != nil {
		add("database", "fail", "%v", err)
		return report(a, checks)
	}
	if len(pending) > 0 {
		add("schema", "warn", "at %d of %d, %d pending", applied, available, len(pending))
	} else {
		add("schema", "ok", "version %d", applied)
	}
	if size, err := a.store.Size(ctx); err == nil {
		add("database", "ok", "%s at %s", formatBytes(size), a.cfg.Database.Path)
	}

	// Account.
	if has, err := a.store.HasUser(ctx); err == nil && !has {
		add("account", "warn", "no account configured; run `tm user set-password`")
	} else if err == nil {
		add("account", "ok", "configured")
	}

	// Instances: the check people actually run this for.
	instances, err := a.store.ListInstances(ctx)
	if err != nil {
		add("instances", "fail", "%v", err)
	} else if len(instances) == 0 {
		add("instances", "warn", "none configured")
	} else {
		for _, in := range instances {
			checkInstance(ctx, a, in, add)
		}
	}

	// Prowlarr.
	svc := indexer.New(a.store, a.log)
	cfg, err := a.store.GetProwlarr(ctx)
	switch {
	case errors.Is(err, store.ErrNotFound):
		add("prowlarr", "ok", "not configured (optional)")
	case err != nil:
		add("prowlarr", "fail", "%v", err)
	case cfg.Undecryptable:
		add("prowlarr", "fail", "stored API key cannot be decrypted")
	default:
		pingCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		count, err := svc.Test(pingCtx, cfg.BaseURL, cfg.APIKey)
		cancel()
		if err != nil {
			add("prowlarr", "fail", "%v", err)
		} else {
			add("prowlarr", "ok", "%d indexer(s), last sync %s", count, formatAgo(cfg.LastSyncAt))
		}
	}

	// Attribution gaps: torrents that cannot be grouped or governed.
	if hosts, err := a.store.UnattributedHosts(ctx); err == nil && len(hosts) > 0 {
		total := int64(0)
		for _, h := range hosts {
			total += h.Torrents
		}
		add("attribution", "warn",
			"%d announce host(s) unbound, covering %d torrent(s); see `tm tracker unattributed`",
			len(hosts), total)
	} else if err == nil {
		add("attribution", "ok", "every announce host is bound to a tracker")
	}

	// Mirror health.
	if stats, err := a.store.Stats(ctx); err == nil {
		add("torrents", "ok", "%d mirrored, %s on disk", stats.Torrents, formatBytes(stats.SizeBytes))
		if stats.Stale > 0 {
			add("staleness", "warn", "%d torrent(s) on unreachable instances", stats.Stale)
		}
		if stats.Unregistered > 0 {
			add("unregistered", "warn",
				"%d torrent(s) reported gone by their tracker", stats.Unregistered)
		}
		breached := stats.ByRisk[model.RiskBreached]
		atRisk := stats.ByRisk[model.RiskAtRisk]
		if breached > 0 {
			add("obligations", "warn", "%d breached, %d at risk", breached, atRisk)
		} else if atRisk > 0 {
			add("obligations", "warn", "%d at risk", atRisk)
		} else {
			add("obligations", "ok", "nothing overdue")
		}
	}

	return report(a, checks)
}

func checkInstance(ctx context.Context, a *app, in model.Instance, add func(string, string, string, ...any)) {
	name := "instance/" + in.Name
	if !in.Enabled {
		add(name, "ok", "disabled")
		return
	}
	if in.Undecryptable {
		add(name, "fail", "stored password cannot be decrypted; re-enter it")
		return
	}

	client, err := qbit.New(qbit.Config{
		BaseURL:       in.BaseURL,
		Username:      in.Username,
		Password:      in.Password,
		TLSSkipVerify: in.TLSSkipVerify,
		Timeout:       15 * time.Second,
	})
	if err != nil {
		add(name, "fail", "%v", err)
		return
	}
	probeCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	if err := client.Login(probeCtx); err != nil {
		add(name, "fail", "%v", err)
		return
	}
	count, err := client.TorrentCount(probeCtx)
	if err != nil {
		add(name, "fail", "%v", err)
		return
	}
	api, app := client.Versions()

	detail := fmt.Sprintf("qBittorrent %s (API %s), %d torrents", app, api, count)
	if in.LastOKAt > 0 {
		detail += fmt.Sprintf(", last polled %s", formatAgo(in.LastOKAt))
	} else {
		detail += ", never polled"
	}
	// A large gap between what the instance reports and what is mirrored
	// usually means polling is not running at all.
	if in.LastOKAt > 0 && time.Now().Unix()-in.LastOKAt > 300 {
		add(name, "warn", "%s — polling looks stalled", detail)
		return
	}
	if in.TLSSkipVerify {
		add(name, "warn", "%s — TLS verification disabled", detail)
		return
	}
	add(name, "ok", "%s", detail)
}

func report(a *app, checks []check) error {
	rows := make([][]string, 0, len(checks))
	warnings, failures := 0, 0
	for _, c := range checks {
		switch c.Status {
		case "warn":
			warnings++
		case "fail":
			failures++
		}
		rows = append(rows, []string{statusMark(c.Status), c.Name, c.Detail})
	}
	if err := a.render([]string{"", "CHECK", "DETAIL"}, rows, checks); err != nil {
		return err
	}
	if a.cmd.String("output") == "table" {
		fmt.Fprintf(os.Stdout, "\n%d ok, %d warning(s), %d failure(s)\n",
			len(checks)-warnings-failures, warnings, failures)
	}
	switch {
	case failures > 0:
		return codedError{code: exitFailure, err: fmt.Errorf("%d check(s) failed", failures)}
	case warnings > 0:
		return codedError{code: exitWarnings, err: fmt.Errorf("%d warning(s)", warnings)}
	}
	return nil
}

func statusMark(status string) string {
	switch status {
	case "ok":
		return "ok  "
	case "warn":
		return "WARN"
	default:
		return "FAIL"
	}
}

func secretCommand() *cli.Command {
	return &cli.Command{
		Name:  "secret",
		Usage: "manage the credential encryption key",
		Commands: []*cli.Command{
			{
				Name:  "rotate",
				Usage: "re-encrypt every stored credential under a new key",
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "new-key-file", Required: true},
				},
				Action: withStore(rotateSecret),
			},
		},
	}
}

// rotateSecret re-encrypts every stored credential in one pass. It reads
// them under the old key and writes them under the new one, so a failure
// part-way leaves the untouched rows readable by the old key.
func rotateSecret(ctx context.Context, a *app) error {
	path := a.cmd.String("new-key-file")

	newKey := secret.GenerateKey()
	if _, err := os.Stat(path); err == nil {
		return fail(exitConfig, "%s already exists; refusing to overwrite a key file", path)
	}
	if err := os.WriteFile(path, []byte(secret.Encode(newKey)+"\n"), 0o600); err != nil {
		return fail(exitFailure, "writing %s: %v", path, err)
	}
	newBox, err := secret.New(newKey)
	if err != nil {
		return err
	}

	instances, err := a.store.ListInstances(ctx)
	if err != nil {
		return err
	}
	for _, in := range instances {
		if in.Undecryptable {
			return fail(exitFailure,
				"instance %q cannot be decrypted under the current key; fix it before rotating", in.Name)
		}
	}
	prowlarr, prowlarrErr := a.store.GetProwlarr(ctx)

	if err := a.store.RotateSecrets(ctx, newBox, instances, prowlarr, prowlarrErr == nil); err != nil {
		return err
	}
	fmt.Printf("re-encrypted %d instance credential(s)", len(instances))
	if prowlarrErr == nil {
		fmt.Print(" and the Prowlarr API key")
	}
	fmt.Printf("\nnew key written to %s\n", path)
	fmt.Fprintln(stderr(), "update security.secret_key_file (or TM_SECURITY_SECRET_KEY) before restarting")
	return nil
}
