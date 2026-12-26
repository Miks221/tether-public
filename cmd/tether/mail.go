package main

// tether mail: this computer's side of the mailbox. Keys are made here and
// only their SHA-256 goes to the mailbox's computer.

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/Miks221/tether-public/internal/mail"
)

const mailUsage = `tether mail — this computer's seats in the mailbox

  key new [--watch] --out FILE    make a participant key (or, with --watch, this
                                  computer's watch token) in FILE (0600); prints only
                                  its SHA-256, which tether mailbox add / watch add take
  seat add NAME --host kiro|cursor|codex [--key-file FILE] [--conversation ID]
  seat bind NAME --conversation ID   the conversation a wake goes to (Kiro seats)
  seat list | seat remove NAME
  status                          seats, counts, wakes, the connection (no content)
  pause [--for 24h] | resume      no wakes and no confirmations meanwhile
  mcp --seat NAME                 the stdio MCP server a host runs for the seat
  mcp --seat NAME --print-config kiro|cursor|codex
                                  print the entry to add to the host's MCP settings

Every command takes --config <node.toml>. The node polls the mailbox set in
[mail] (url); the watch token and seats.json live in <config>/mail/.
`

func cmdMail(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		fmt.Fprint(stderr, mailUsage)
		return 2
	}
	switch args[0] {
	case "key":
		if len(args) < 2 || args[1] != "new" {
			fmt.Fprint(stderr, mailUsage)
			return 2
		}
		return cmdMailKeyNew(args[2:], stdout, stderr)
	case "seat":
		if len(args) < 2 {
			fmt.Fprint(stderr, mailUsage)
			return 2
		}
		return cmdMailSeat(args[1], args[2:], stdout, stderr)
	case "status":
		c := newLocalCLIFlags("mail status", "the node's mailbox state is on its own computer only", stderr)
		return cliRun("mail status", c, args[1:], stdout, stderr, noArgs("mail.status", nil), printMailStatus)
	case "pause":
		c := newLocalCLIFlags("mail pause", "pausing is for this computer's node only", stderr)
		d := c.fs.String("for", "24h", "how long (up to 168h)")
		build := func(rest []string) (string, any, error) {
			if len(rest) > 0 {
				return "", nil, fmt.Errorf("unexpected argument %q", rest[0])
			}
			return "mail.pause", map[string]string{"for": *d}, nil
		}
		return cliRun("mail pause", c, args[1:], stdout, stderr, build, printMailPause)
	case "resume":
		c := newLocalCLIFlags("mail resume", "resuming is for this computer's node only", stderr)
		return cliRun("mail resume", c, args[1:], stdout, stderr, noArgs("mail.resume", nil), printMailPause)
	case "mcp":
		return cmdMailMCP(args[1:], stdin, stdout, stderr)
	}
	fmt.Fprintf(stderr, "tether mail: unknown command %q\n\n%s", args[0], mailUsage)
	return 2
}

func cmdMailSeat(verb string, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("mail seat "+verb, flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgFlag := fs.String("config", "", "path of node.toml")
	host := fs.String("host", "", "kiro, cursor or codex")
	keyFile := fs.String("key-file", "", "the seat's key (default <config>/mail/NAME.key)")
	conv := fs.String("conversation", "", "the conversation a wake goes to (Kiro)")
	asJSON := fs.Bool("json", false, "print as JSON")
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return 2
		}
		if fs.NArg() == 0 {
			break
		}
		pos = append(pos, fs.Arg(0))
		args = fs.Args()[1:]
	}
	cfg, _, _, err := loadConfig(*cfgFlag)
	if err != nil {
		fmt.Fprintf(stderr, "tether mail seat: %v\n", err)
		return 1
	}
	path := cfg.MailSeatsPath()
	seats, err := mail.LoadSeats(path)
	if err != nil {
		fmt.Fprintf(stderr, "tether mail seat: %v\n", err)
		return 1
	}
	need := map[string]int{"add": 1, "bind": 1, "remove": 1, "list": 0}
	n, ok := need[verb]
	if !ok || len(pos) != n {
		fmt.Fprint(stderr, mailUsage)
		return 2
	}
	switch verb {
	case "list":
		if *asJSON {
			json.NewEncoder(stdout).Encode(seats)
			return 0
		}
		for _, s := range seats.Seats {
			fmt.Fprintf(stdout, "%s\t%s\t%s\t%s\n", s.Name, s.Host, s.Conversation, s.KeyFile)
		}
		return 0
	case "add":
		name := pos[0]
		if !mail.ValidName(name) {
			fmt.Fprintln(stderr, "tether mail seat add: a name is 2-32 lower-case letters, digits and hyphens, starting with a letter")
			return 2
		}
		if *host != "kiro" && *host != "cursor" && *host != "codex" {
			fmt.Fprintln(stderr, "tether mail seat add: --host kiro, cursor or codex")
			return 2
		}
		kf := expandHome(*keyFile)
		if kf == "" {
			kf = filepath.Join(cfg.MailDir(), name+".key")
		}
		if _, err := readSeatKey(kf); err != nil {
			fmt.Fprintf(stderr, "tether mail seat add: %v (make one with tether mail key new --out %s)\n", err, kf)
			return 1
		}
		seats.Put(mail.Seat{Name: name, Host: *host, KeyFile: kf, Conversation: *conv})
	case "bind":
		s, ok := seats.Find(pos[0])
		if !ok {
			fmt.Fprintf(stderr, "tether mail seat bind: no seat %q\n", pos[0])
			return 1
		}
		if *conv == "" {
			fmt.Fprintln(stderr, "tether mail seat bind: --conversation ID")
			return 2
		}
		s.Conversation = *conv
		seats.Put(s)
	case "remove":
		if !seats.Remove(pos[0]) {
			fmt.Fprintf(stderr, "tether mail seat remove: no seat %q\n", pos[0])
			return 1
		}
	}
	if err := seats.Save(path); err != nil {
		fmt.Fprintf(stderr, "tether mail seat: %v\n", err)
		return 1
	}
	fmt.Fprintln(stdout, "ok")
	return 0
}

// readSeatKey reads a seat's key after checking its file (owner, 0600).
func readSeatKey(path string) (string, error) {
	if err := checkKeyFile(path); err != nil {
		return "", err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	key := strings.TrimSpace(string(raw))
	if !mail.ValidKey(mail.KeyPrefix, key) {
		return "", fmt.Errorf("%s does not hold a participant key", path)
	}
	return key, nil
}

func cmdMailMCP(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("mail mcp", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgFlag := fs.String("config", "", "path of node.toml")
	seatName := fs.String("seat", "", "the seat to speak for")
	printFor := fs.String("print-config", "", "print the entry for kiro, cursor or codex and exit")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *seatName == "" || fs.NArg() > 0 {
		fmt.Fprintln(stderr, "tether mail mcp: --seat NAME is required")
		return 2
	}
	if *printFor != "" {
		return printMailMCPConfig(*printFor, *seatName, *cfgFlag, stdout, stderr)
	}
	cfg, _, _, err := loadConfig(*cfgFlag)
	if err != nil {
		fmt.Fprintf(stderr, "tether mail mcp: %v\n", err)
		return 1
	}
	if !cfg.Mail.Enabled() {
		fmt.Fprintln(stderr, "tether mail mcp: no mailbox is set ([mail] url in node.toml)")
		return 1
	}
	seats, err := mail.LoadSeats(cfg.MailSeatsPath())
	if err != nil {
		fmt.Fprintf(stderr, "tether mail mcp: %v\n", err)
		return 1
	}
	seat, ok := seats.Find(*seatName)
	if !ok {
		fmt.Fprintf(stderr, "tether mail mcp: no seat %q (tether mail seat add)\n", *seatName)
		return 1
	}
	key, err := readSeatKey(seat.KeyFile)
	if err != nil {
		fmt.Fprintf(stderr, "tether mail mcp: %v\n", err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	p := &mail.Proxy{URL: cfg.Mail.MailBase(), Key: key, Version: version,
		Logf: func(msg string, _ ...any) { fmt.Fprintln(stderr, msg) }}
	if err := p.Run(ctx, stdin, stdout); err != nil {
		fmt.Fprintf(stderr, "tether mail mcp: %v\n", err)
		return 1
	}
	return 0
}

// mailAutoApprove: the tools a host may run without asking; send is left
// out so each send is the owner's (it only guards against sending by
// mistake).
var mailAutoApprove = []string{"whoami", "peers", "inbox", "ack", "thread"}

func printMailMCPConfig(host, seat, cfgFlag string, stdout, stderr io.Writer) int {
	exe, err := os.Executable()
	if err != nil {
		exe = "tether"
	}
	args := []string{"mail", "mcp", "--seat", seat}
	if cfgFlag != "" {
		args = append(args, "--config", cfgFlag)
	}
	switch host {
	case "kiro":
		out := map[string]any{"mcpServers": map[string]any{"tether-mail": map[string]any{"command": exe, "args": args, "autoApprove": mailAutoApprove}}}
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		enc.Encode(out)
	case "cursor":
		out := map[string]any{"mcpServers": map[string]any{"tether-mail": map[string]any{"command": exe, "args": args}}}
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		enc.Encode(out)
	case "codex":
		quoted := make([]string, len(args))
		for i, a := range args {
			quoted[i] = fmt.Sprintf("%q", a)
		}
		fmt.Fprintf(stdout, "[mcp_servers.tether-mail]\ncommand = %q\nargs = [%s]\n", exe, strings.Join(quoted, ", "))
	default:
		fmt.Fprintln(stderr, "tether mail mcp: --print-config kiro, cursor or codex")
		return 2
	}
	return 0
}

func printMailPause(w io.Writer, raw json.RawMessage) {
	var st struct {
		PausedUntil int64 `json:"paused_until"`
	}
	json.Unmarshal(raw, &st)
	if st.PausedUntil == 0 {
		fmt.Fprintln(w, "wakes and confirmations resumed")
		return
	}
	fmt.Fprintf(w, "no wakes and no confirmations until %s\n", time.UnixMilli(st.PausedUntil).Format(time.DateTime))
}

func printMailStatus(w io.Writer, raw json.RawMessage) {
	var st struct {
		Configured  bool     `json:"configured"`
		Connection  string   `json:"connection"`
		CloudWake   string   `json:"cloud_wake"`
		LastPoll    int64    `json:"last_poll"`
		PausedUntil int64    `json:"paused_until"`
		Warnings    []string `json:"warnings"`
		Seats       []struct {
			Seat         string `json:"seat"`
			Host         string `json:"host"`
			Conversation string `json:"conversation"`
			Pending      int    `json:"pending"`
			Held         int    `json:"held"`
			LastWake     int64  `json:"last_wake"`
			Waking       string `json:"waking"`
			ConfirmWait  int64  `json:"confirm_wait"`
		} `json:"seats"`
	}
	json.Unmarshal(raw, &st)
	if !st.Configured {
		fmt.Fprintln(w, "no mailbox is set ([mail] url in node.toml)")
		return
	}
	fmt.Fprintf(w, "connection  %s\ncloud mail  %s\n", st.Connection, st.CloudWake)
	if st.PausedUntil != 0 {
		fmt.Fprintf(w, "paused      until %s\n", time.UnixMilli(st.PausedUntil).Format(time.DateTime))
	}
	for _, wn := range st.Warnings {
		switch wn {
		case "no_qualified_device":
			fmt.Fprintln(w, "warning     no phone paired over the relay with confirm.answer and confirm.read: held cloud mail is not asked about")
		case "no_push_subscription":
			fmt.Fprintln(w, "warning     no device takes push notifications: confirmations show only when a page is open")
		case "confirm_store_full":
			fmt.Fprintln(w, "warning     50 confirmations are waiting: held cloud mail is asked about once some are answered")
		case "confirm_invalid":
			fmt.Fprintln(w, "warning     a confirmation for held mail was refused as invalid: that mail is not asked about again (tether mailbox release on the mailbox's computer lets it through)")
		default:
			fmt.Fprintf(w, "warning     %s\n", wn)
		}
	}
	for _, s := range st.Seats {
		last := "never"
		if s.LastWake != 0 {
			last = time.UnixMilli(s.LastWake).Format(time.DateTime)
		}
		fmt.Fprintf(w, "seat %-12s %-6s pending %d  held %d  woken %s  (%s)\n", s.Seat, s.Host, s.Pending, s.Held, last, s.Waking)
		if s.ConfirmWait != 0 {
			fmt.Fprintf(w, "     %-12s a confirmation could not be made; the next is tried after %s\n", "", time.UnixMilli(s.ConfirmWait).Format(time.DateTime))
		}
	}
}

func cmdMailKeyNew(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("mail key new", flag.ContinueOnError)
	fs.SetOutput(stderr)
	watch := fs.Bool("watch", false, "make this computer's watch token instead of a participant key")
	out := fs.String("out", "", "the file to write (must not exist)")
	asJSON := fs.Bool("json", false, "print the answer as JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *out == "" || fs.NArg() > 0 {
		fmt.Fprintln(stderr, "tether mail key new: --out FILE is required")
		return 2
	}
	prefix := mail.KeyPrefix
	if *watch {
		prefix = mail.WatchPrefix
	}
	key, err := mail.NewKey(prefix)
	if err != nil {
		fmt.Fprintf(stderr, "tether mail key new: %v\n", err)
		return 1
	}
	path := expandHome(*out)
	if err := writeKeyFile(path, key); err != nil {
		fmt.Fprintf(stderr, "tether mail key new: %v\n", err)
		return 1
	}
	sum := mail.KeyHash(key)
	if *asJSON {
		json.NewEncoder(stdout).Encode(map[string]string{"sha256": sum, "file": path})
		return 0
	}
	fmt.Fprintf(stdout, "sha256 %s\nfile   %s\n", sum, path)
	return 0
}

// writeKeyFile writes key to a new file readable by this user only.
func writeKeyFile(path, key string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return fmt.Errorf("%s exists already; not overwriting it", path)
		}
		return err
	}
	if _, err := io.WriteString(f, key+"\n"); err != nil {
		f.Close()
		os.Remove(path)
		return err
	}
	return f.Close()
}

// expandHome turns a leading ~/ into the home directory.
func expandHome(p string) string {
	if len(p) >= 2 && p[:2] == "~/" {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, p[2:])
		}
	}
	return p
}
