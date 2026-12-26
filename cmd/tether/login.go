package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/Miks221/tether-public/internal/loginsync"
)

const loginUsage = `usage:
  tether login status [--json] [--config FILE]
  tether login sync [--app cursor|kiro] [--dry-run] [--force] [--json] [--config FILE]
  These commands run on this computer only, without a running node.
`

func cmdLogin(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || (args[0] != "status" && args[0] != "sync") {
		fmt.Fprint(stderr, loginUsage)
		return 2
	}
	verb := args[0]
	c := newLocalCLIFlags("login "+verb, "login stores are managed on their own computer only, never remotely", stderr)
	var app string
	var dry, force bool
	if verb == "sync" {
		c.fs.StringVar(&app, "app", "", "cursor or kiro (default: both)")
		c.fs.BoolVar(&dry, "dry-run", false, "report the decision without changing files")
		c.fs.BoolVar(&force, "force", false, "allow replacing an unrecognized or different account's CLI login")
	}
	if err := c.fs.Parse(args[1:]); err != nil {
		return 2
	}
	if c.refuseRemote("login "+verb, stderr) {
		return 2
	}
	if len(c.fs.Args()) != 0 || (app != "" && app != "cursor" && app != "kiro") {
		fmt.Fprint(stderr, loginUsage)
		return 2
	}
	cfg, _, _, err := loadConfig(*c.cfg)
	if err != nil {
		fmt.Fprintln(stderr, "tether login:", err)
		return 1
	}
	logger := slog.New(slog.NewTextHandler(stderr, nil))
	m := loginsync.New(cfg, logger)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if verb == "status" {
		states := m.Status(ctx)
		if *c.asJSON {
			if json.NewEncoder(stdout).Encode(states) != nil {
				return 1
			}
		} else {
			loginsync.PrintStatus(stdout, states)
		}
		return 0
	}
	results := m.Sync(ctx, loginsync.Options{App: app, DryRun: dry, Force: force})
	if *c.asJSON {
		if json.NewEncoder(stdout).Encode(results) != nil {
			return 1
		}
	} else {
		for _, r := range results {
			fmt.Fprintf(stdout, "%s %s", r.App, r.Action)
			if r.Reason != "" {
				fmt.Fprintf(stdout, ": %s", r.Reason)
			}
			if r.DryRun {
				fmt.Fprint(stdout, " (dry-run)")
			}
			fmt.Fprintln(stdout)
			if r.Reason == loginsync.CLIStoreUninitialized {
				fmt.Fprintln(stdout, "  run kiro-cli once to initialize its database")
			}
			if r.Reason == loginsync.UnsupportedStore {
				fmt.Fprintln(stdout, "  see tether login status for the supported store configuration")
			}
		}
	}
	for _, r := range results {
		if r.Action == loginsync.Error {
			return 1
		}
	}
	return 0
}
