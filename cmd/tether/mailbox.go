package main

// tether mailbox: the mailbox role (serve) and the commands run on the
// mailbox's computer to manage it. Every command but serve talks to the
// running mailbox through its admin socket; none opens the database, and
// none reaches another computer (--node, --relay and their variables are
// refused).

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/mail"
)

const mailboxUsage = `tether mailbox — the mailbox for bots and agent seats

  serve [--config FILE]           run the mailbox (mailbox.toml; unix sockets only)
  add NAME --kind cloud|seat [--host kiro|cursor|codex] --intro TEXT --key-sha256 HASH
  rekey NAME --key-sha256 HASH    replace a participant's key (its waits end)
  remove NAME                     revoke a participant
  list                            participants and grants
  grant FROM TO [--both]          open FROM→TO (and back with --both)
  ungrant FROM TO [--both]
  watch add MACHINE --token-sha256 HASH --seats a,b
  watch remove MACHINE
  watch list
  release ID...                   release held mail (the owner's hold included)
  pause | resume                  refuse send / take it again
  status                          counts, size, wakes
  log [--limit N]                 envelopes, newest first (no content)
  show ID                         one message in full

Every command takes --config FILE (default ` + config.DefaultMailboxPath + ` on Linux) and
--json. They run on this computer only: --node, --relay and --node-id are refused.
Keys are registered by their SHA-256 only (tether mail key new prints it).
`

// mailboxFlags are the flags every mailbox command takes.
type mailboxFlags struct {
	fs     *flag.FlagSet
	cfg    *string
	asJSON *bool
	remote []*string
}

func newMailboxFlags(verb string, stderr io.Writer) *mailboxFlags {
	fs := flag.NewFlagSet("mailbox "+verb, flag.ContinueOnError)
	fs.SetOutput(stderr)
	f := &mailboxFlags{fs: fs, cfg: fs.String("config", "", "path of mailbox.toml"), asJSON: fs.Bool("json", false, "print the answer as JSON")}
	for _, name := range []string{"node", "relay", "node-id"} {
		f.remote = append(f.remote, fs.String(name, "", "not accepted: the mailbox commands run on the mailbox's computer only"))
	}
	return f
}

// parse parses args allowing flags after the positional arguments, and
// refuses anything that would reach another computer.
func (f *mailboxFlags) parse(args []string, stderr io.Writer) ([]string, bool) {
	var pos []string
	for {
		if err := f.fs.Parse(args); err != nil {
			return nil, false
		}
		if f.fs.NArg() == 0 {
			break
		}
		pos = append(pos, f.fs.Arg(0))
		args = f.fs.Args()[1:]
	}
	for _, r := range f.remote {
		if *r != "" {
			fmt.Fprintf(stderr, "tether mailbox: --node, --relay and --node-id are not accepted: the mailbox commands run on the mailbox's computer only\n")
			return nil, false
		}
	}
	for _, env := range []string{nodeEnv, relayEnv, nodeIDEnv} {
		if os.Getenv(env) != "" {
			fmt.Fprintf(stderr, "tether mailbox: $%s is set; the mailbox commands run on the mailbox's computer only (unset it)\n", env)
			return nil, false
		}
	}
	return pos, true
}

func (f *mailboxFlags) config(stderr io.Writer) (config.Mailbox, bool) {
	path := *f.cfg
	if path == "" {
		if runtime.GOOS != "linux" {
			fmt.Fprintln(stderr, "tether mailbox: --config <mailbox.toml> is required on this platform")
			return config.Mailbox{}, false
		}
		path = config.DefaultMailboxPath
	}
	cfg, err := config.LoadMailbox(path)
	if err != nil {
		fmt.Fprintf(stderr, "tether mailbox: %v\n", err)
		return cfg, false
	}
	return cfg, true
}

func cmdMailbox(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		fmt.Fprint(stderr, mailboxUsage)
		return 2
	}
	verb, rest := args[0], args[1:]
	if verb == "watch" {
		if len(rest) == 0 {
			fmt.Fprint(stderr, mailboxUsage)
			return 2
		}
		verb, rest = "watch."+rest[0], rest[1:]
	}
	f := newMailboxFlags(verb, stderr)
	var kind, host, intro, keyHash, tokenHash, seats *string
	var both *bool
	var limit *int
	switch verb {
	case "add":
		kind = f.fs.String("kind", "", "cloud or seat")
		host = f.fs.String("host", "", "a seat's host: kiro, cursor or codex")
		intro = f.fs.String("intro", "", "a line about the participant, shown in peers")
		keyHash = f.fs.String("key-sha256", "", "the key's SHA-256 (tether mail key new prints it)")
	case "rekey":
		keyHash = f.fs.String("key-sha256", "", "the new key's SHA-256")
	case "grant", "ungrant":
		both = f.fs.Bool("both", false, "both directions")
	case "watch.add":
		tokenHash = f.fs.String("token-sha256", "", "the watch token's SHA-256 (tether mail key new --watch prints it)")
		seats = f.fs.String("seats", "", "the machine's seats, comma-separated")
	case "log":
		limit = f.fs.Int("limit", 100, "how many")
	case "serve", "remove", "list", "watch.remove", "watch.list", "release", "pause", "resume", "status", "show":
	default:
		fmt.Fprintf(stderr, "tether mailbox: unknown command %q\n\n%s", strings.TrimPrefix(verb, "watch."), mailboxUsage)
		return 2
	}
	pos, ok := f.parse(rest, stderr)
	if !ok {
		return 2
	}
	want := map[string]int{"add": 1, "rekey": 1, "remove": 1, "grant": 2, "ungrant": 2, "watch.add": 1, "watch.remove": 1, "show": 1}
	if n, ok := want[verb]; ok && len(pos) != n || verb == "release" && len(pos) == 0 ||
		(verb == "serve" || verb == "list" || verb == "watch.list" || verb == "pause" || verb == "resume" || verb == "status" || verb == "log") && len(pos) != 0 {
		fmt.Fprintf(stderr, "tether mailbox %s: wrong arguments\n\n%s", strings.ReplaceAll(verb, ".", " "), mailboxUsage)
		return 2
	}
	cfg, ok := f.config(stderr)
	if !ok {
		return 1
	}
	if verb == "serve" {
		return mailboxServe(cfg, stderr)
	}
	var arg any
	op := verb
	switch verb {
	case "add":
		arg = mail.AddInput{Name: pos[0], Kind: *kind, Host: *host, Intro: *intro, KeySHA256: *keyHash}
	case "rekey":
		arg = map[string]string{"name": pos[0], "key_sha256": *keyHash}
	case "remove":
		arg = map[string]string{"name": pos[0]}
	case "grant", "ungrant":
		arg = map[string]any{"from": pos[0], "to": pos[1], "both": *both}
	case "watch.add":
		var list []string
		for _, s := range strings.Split(*seats, ",") {
			if s = strings.TrimSpace(s); s != "" {
				list = append(list, s)
			}
		}
		arg = map[string]any{"machine": pos[0], "token_sha256": *tokenHash, "seats": list}
	case "watch.remove":
		arg = map[string]string{"machine": pos[0]}
	case "release":
		arg = map[string]any{"ids": pos}
	case "log":
		arg = map[string]int{"limit": *limit}
	case "show":
		arg = map[string]string{"id": pos[0]}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	var out json.RawMessage
	if err := mail.AdminCall(ctx, cfg.Listen.AdminSocket, op, arg, &out); err != nil {
		fmt.Fprintf(stderr, "tether mailbox %s: %v\n", strings.ReplaceAll(verb, ".", " "), err)
		return 1
	}
	if *f.asJSON {
		fmt.Fprintln(stdout, string(out))
		return 0
	}
	printMailbox(stdout, verb, out)
	return 0
}

func mailboxServe(cfg config.Mailbox, stderr io.Writer) int {
	logger := slog.New(slog.NewJSONHandler(stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := mail.Serve(ctx, cfg, version, logger); err != nil {
		fmt.Fprintf(stderr, "tether mailbox serve: %v\n", err)
		return 1
	}
	return 0
}

func printMailbox(w io.Writer, verb string, raw json.RawMessage) {
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	defer tw.Flush()
	switch verb {
	case "list":
		var l struct {
			Participants []mail.Participant `json:"participants"`
			Grants       [][2]string        `json:"grants"`
		}
		json.Unmarshal(raw, &l)
		for _, p := range l.Participants {
			state := ""
			if p.Removed != 0 {
				state = "removed"
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", p.Name, p.Kind, p.Host, p.Intro, state)
		}
		for _, g := range l.Grants {
			fmt.Fprintf(tw, "grant\t%s → %s\n", g[0], g[1])
		}
	case "watch.list":
		var ms []mail.Machine
		json.Unmarshal(raw, &ms)
		for _, m := range ms {
			seen := "never"
			if m.LastSeen != 0 {
				seen = time.UnixMilli(m.LastSeen).Format(time.DateTime)
			}
			fmt.Fprintf(tw, "%s\t%s\tlast poll %s\n", m.Machine, strings.Join(m.Seats, ","), seen)
		}
	case "release":
		var res map[string]string
		json.Unmarshal(raw, &res)
		for id, r := range res {
			fmt.Fprintf(tw, "%s\t%s\n", id, r)
		}
	case "status":
		var st mail.Status
		json.Unmarshal(raw, &st)
		fmt.Fprintf(tw, "participants\t%d\n", st.Participants)
		for k, v := range st.Messages {
			fmt.Fprintf(tw, "messages %s\t%d\n", k, v)
		}
		fmt.Fprintf(tw, "held\t%d (held by the owner: %d)\n", st.Held, st.OwnerHeld)
		fmt.Fprintf(tw, "size\t%d of %d bytes\n", st.UsedBytes, st.MaxBytes)
		fmt.Fprintf(tw, "paused\t%v\n", st.Paused)
		for _, wk := range st.Wakes {
			full := ""
			if wk.QuotaFull {
				full = " (today's wakes used up)"
			}
			fmt.Fprintf(tw, "wake %s\t%s, %d today%s, last %s\n", wk.Participant, wk.State, wk.WakesToday, full, wk.LastStatus)
		}
	case "log":
		var recs []mail.Record
		json.Unmarshal(raw, &recs)
		for _, r := range recs {
			fmt.Fprintf(tw, "%s\t%s → %s\t%s\t%s\thop %d\t%s\n", r.ID, r.From, r.To, r.Origin, r.State, r.Hop, time.UnixMilli(r.Created).Format(time.DateTime))
		}
	case "show":
		var r mail.Record
		json.Unmarshal(raw, &r)
		fmt.Fprintf(tw, "id\t%s\nthread\t%s\nfrom\t%s\nto\t%s\norigin\t%s\nstate\t%s\nheld\t%v (owner %d)\n", r.ID, r.Thread, r.From, r.To, r.Origin, r.State, r.Held, r.OwnerHold)
		tw.Flush()
		if r.Purged {
			fmt.Fprintln(w, "\n(subject and body purged)")
		} else {
			fmt.Fprintf(w, "\nsubject: %s\n\n%s\n", r.Subject, r.Body)
		}
	default:
		fmt.Fprintln(tw, "ok")
	}
}
