package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"

	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/relay"
)

// cmdRelay runs the public relay until interrupted (tether relay --config
// relay.toml), prints this computer's line for a relay's roster (tether
// relay node-line), or edits that roster (tether relay allow|deny).
// relay.toml is validated first: a listen address other than loopback or a
// unix socket refuses to start.
func cmdRelay(args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 {
		switch args[0] {
		case "node-line":
			return cmdRelayNodeLine(args[1:], stdout, stderr)
		case "allow":
			return cmdRelayAllow(args[1:], stdout, stderr)
		case "deny":
			return cmdRelayDeny(args[1:], stdout, stderr)
		}
	}
	fs := flag.NewFlagSet("relay", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgFlag := fs.String("config", "", "path of relay.toml (default "+config.DefaultRelayPath+" on Linux, required elsewhere)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "tether relay: unexpected argument %q\n", fs.Arg(0))
		return 2
	}
	path := *cfgFlag
	if path == "" {
		if runtime.GOOS != "linux" {
			fmt.Fprintln(stderr, "tether relay: --config <relay.toml> is required on this platform")
			return 2
		}
		path = config.DefaultRelayPath
	}
	cfg, err := config.LoadRelay(path)
	if err != nil {
		fmt.Fprintf(stderr, "tether relay: %v\n", err)
		return 1
	}
	// the relay writes no file: its log goes to stderr (the journal)
	logger := slog.New(slog.NewJSONHandler(stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	r, err := relay.New(cfg, relay.Options{Logger: logger})
	if err != nil {
		fmt.Fprintf(stderr, "tether relay: %v\n", err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := r.Run(ctx); err != nil {
		fmt.Fprintf(stderr, "tether relay: %v\n", err)
		return 1
	}
	return 0
}

// cmdRelayNodeLine prints this node's line for a relay's roster: its id,
// its public key and the host name as a note, for the owner to add to the
// relay's roster file. The identity is the one tether init made; none is
// made here.
func cmdRelayNodeLine(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("relay node-line", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgFlag := fs.String("config", "", "path of node.toml (default $TETHER_CONFIG or ~/.config/tether/node.toml)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	cfg, _, _, err := loadConfig(*cfgFlag)
	if err != nil {
		fmt.Fprintf(stderr, "tether relay node-line: %v\n", err)
		return 1
	}
	id, err := deviceIdentity(cfg)
	if err != nil {
		fmt.Fprintf(stderr, "tether relay node-line: %v\n", err)
		return 1
	}
	fmt.Fprintln(stdout, relay.RosterLine(id.ID(), id.Public(), hostName()))
	return 0
}

// cmdRelayAllow adds one computer's roster line (the arguments joined with
// spaces, so the note may contain spaces) to the nodes file named by
// relay.toml. --config defaults to the system relay.toml.
func cmdRelayAllow(args []string, stdout, stderr io.Writer) int {
	path, rest, code := parseRelayRosterCmd("relay allow", args, stderr)
	if code != 0 {
		return code
	}
	if len(rest) == 0 {
		fmt.Fprintln(stderr, "tether relay allow: give the roster line from tether relay node-line")
		return 2
	}
	nodes, code := relayNodesFile(path, stderr)
	if code != 0 {
		return code
	}
	if err := relay.Allow(nodes, strings.Join(rest, " ")); err != nil {
		return rosterEditErr("allow", err, stderr)
	}
	fmt.Fprintln(stdout, "roster updated")
	return 0
}

// cmdRelayDeny removes one node id from the roster named by relay.toml.
func cmdRelayDeny(args []string, stdout, stderr io.Writer) int {
	path, rest, code := parseRelayRosterCmd("relay deny", args, stderr)
	if code != 0 {
		return code
	}
	if len(rest) != 1 {
		fmt.Fprintln(stderr, "tether relay deny: give one node id")
		return 2
	}
	nodes, code := relayNodesFile(path, stderr)
	if code != 0 {
		return code
	}
	if err := relay.Deny(nodes, rest[0]); err != nil {
		return rosterEditErr("deny", err, stderr)
	}
	fmt.Fprintln(stdout, "roster updated")
	return 0
}

func parseRelayRosterCmd(name string, args []string, stderr io.Writer) (string, []string, int) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgFlag := fs.String("config", config.DefaultRelayPath, "path of relay.toml")
	if err := fs.Parse(args); err != nil {
		return "", nil, 2
	}
	return *cfgFlag, fs.Args(), 0
}

func relayNodesFile(path string, stderr io.Writer) (string, int) {
	cfg, err := config.LoadRelay(path)
	if err != nil {
		fmt.Fprintf(stderr, "tether relay: %v\n", err)
		if errors.Is(err, os.ErrPermission) {
			fmt.Fprintln(stderr, "run it again with sudo")
		}
		return "", 1
	}
	return cfg.Nodes, 0
}

func rosterEditErr(verb string, err error, stderr io.Writer) int {
	fmt.Fprintf(stderr, "tether relay %s: %v\n", verb, err)
	if errors.Is(err, os.ErrPermission) {
		fmt.Fprintln(stderr, "run it again with sudo")
	}
	return 1
}
