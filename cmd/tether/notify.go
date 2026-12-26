package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
)

const notifyUsage = `tether notify — hand this computer's node a read-only notice

usage:
  tether notify --source S --title T [--body B | --body -] [--id ID] [--ttl D] [--json]

A program on this computer submits a notice. Nobody has to answer it.
--node, --relay and --node-id are refused; the node must be this computer's.

  --source S   where it comes from (required; lowercase, at most 32 bytes)
  --title T    title (required; at most 360 bytes)
  --body B     text; --body - reads stdin, which must be at most 40 KiB
  --id ID      idempotency id (at most 128 bytes); the node makes one when omitted
  --ttl D      how long it stays: a Go duration (72h, 30m) or a number of days (3d).
               default 72h, at least 1 minute, at most 7 days
  --json       print one JSON line {"id":"...","created":true|false} instead of the id
  --config F   path of node.toml

Exit 0 prints the notice id on stdout. A missing --title or --source, a bad
argument, a node that is not running, or a node that refuses the notice exits
non-zero and prints one line on stderr. The same id again prints that id and
does not add or push another notice.
`

// cmdNotify submits one read-only notice to the node on this computer.
func cmdNotify(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	const why = "a program submits notices on its own computer only"
	c := newLocalCLIFlags("notify", why, stderr)
	source := c.fs.String("source", "", "where it comes from")
	title := c.fs.String("title", "", "title")
	body := c.fs.String("body", "", "text; - reads stdin")
	id := c.fs.String("id", "", "idempotency id")
	ttl := c.fs.String("ttl", "", "how long it stays")
	// a bad flag is one line on stderr (flag prints it); only --help shows the usage
	c.fs.Usage = func() {}
	if err := c.fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(stdout, notifyUsage)
			return 0
		}
		return 2
	}
	if *source == "" {
		fmt.Fprintln(stderr, "tether notify: --source is required")
		return 2
	}
	if *title == "" {
		fmt.Fprintln(stderr, "tether notify: --title is required")
		return 2
	}
	if c.refuseRemote("notify", stderr) {
		return 2
	}
	if len(c.fs.Args()) > 0 {
		fmt.Fprintf(stderr, "tether notify: unexpected argument %q\n", c.fs.Args()[0])
		return 2
	}
	text := *body
	if text == "-" {
		raw, err := io.ReadAll(io.LimitReader(stdin, maxConfirmStdin+1))
		if err != nil {
			fmt.Fprintf(stderr, "tether notify: %v\n", err)
			return 2
		}
		if len(raw) > maxConfirmStdin {
			fmt.Fprintln(stderr, "tether notify: stdin larger than 40 KiB")
			return 2
		}
		text = string(raw)
	}
	secs, err := parseNotifyTTL(*ttl)
	if err != nil {
		fmt.Fprintf(stderr, "tether notify: %v\n", err)
		return 2
	}
	cfg, _, _, err := loadConfig(*c.cfg)
	if err != nil {
		fmt.Fprintf(stderr, "tether notify: %v\n", err)
		return 1
	}
	call := map[string]any{"source": *source, "title": *title, "body": text, "ttl": secs}
	if *id != "" {
		call["id"] = *id
	}
	res, err := localNode(cfg, "notice.submit", call)
	if err != nil {
		fmt.Fprintf(stderr, "tether notify: %v\n", err)
		return 1
	}
	var got struct {
		ID      string `json:"id"`
		Created bool   `json:"created"`
	}
	if err := json.Unmarshal(res, &got); err != nil || got.ID == "" {
		fmt.Fprintln(stderr, "tether notify: unreadable answer from node")
		return 1
	}
	if *c.asJSON {
		raw, err := json.Marshal(got)
		if err != nil {
			fmt.Fprintf(stderr, "tether notify: %v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "%s\n", raw)
		return 0
	}
	fmt.Fprintln(stdout, got.ID)
	return 0
}

// parseNotifyTTL reads a Go duration or a whole number of days ("3d").
// An empty string is the node's default. The result is seconds.
func parseNotifyTTL(s string) (int64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, nil
	}
	var d time.Duration
	if strings.HasSuffix(s, "d") {
		n, err := strconv.Atoi(strings.TrimSuffix(s, "d"))
		if err != nil || n <= 0 {
			return 0, fmt.Errorf("--ttl %q is not a duration (try 72h or 3d)", s)
		}
		if n > 7 {
			return 0, fmt.Errorf("--ttl must be between 1 minute and 7 days")
		}
		d = time.Duration(n) * 24 * time.Hour
	} else {
		var err error
		d, err = time.ParseDuration(s)
		if err != nil || d <= 0 {
			return 0, fmt.Errorf("--ttl %q is not a duration (try 72h or 3d)", s)
		}
	}
	if d < time.Minute || d > 7*24*time.Hour || d%time.Second != 0 {
		return 0, fmt.Errorf("--ttl must be between 1 minute and 7 days")
	}
	return int64(d / time.Second), nil
}
