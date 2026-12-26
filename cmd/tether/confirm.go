package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/Miks221/tether-public/internal/webpush"
)

const confirmUsage = `usage:
  tether confirm submit -            (local) a request as JSON on stdin; prints it
  tether confirm get ID [--wait 30s] (local) the request; --wait blocks until it settles (max 55s)
  tether confirm withdraw ID         (local) take a pending request back
  tether confirm list                pending requests, then those settled in the last day
  tether confirm show ID             one request in full
  tether confirm answer ID approve|reject|choose [--choice C] [--text T]
`

const maxConfirmStdin = 40 << 10

// cmdConfirm drives confirmation requests. submit, get and withdraw are for
// programs on this computer (the node serves them locally only); list, show
// and answer also work against another node like the other verbs.
func cmdConfirm(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, confirmUsage)
		return 2
	}
	verb, rest := args[0], args[1:]
	const why = "a program submits and follows its requests on its own computer only"
	switch verb {
	case "submit":
		c := newLocalCLIFlags("confirm submit", why, stderr)
		build := func(rest []string) (string, any, error) {
			if len(rest) == 0 || rest[0] != "-" {
				return "", nil, errors.New("give - and the request as JSON on stdin")
			}
			if err := c.fs.Parse(rest[1:]); err != nil {
				return "", nil, err
			}
			if len(c.fs.Args()) > 0 {
				return "", nil, fmt.Errorf("unexpected argument %q", c.fs.Args()[0])
			}
			raw, err := io.ReadAll(io.LimitReader(stdin, maxConfirmStdin+1))
			if err != nil {
				return "", nil, err
			}
			if len(raw) > maxConfirmStdin {
				return "", nil, fmt.Errorf("request larger than %d bytes", maxConfirmStdin)
			}
			if !json.Valid(raw) {
				return "", nil, errors.New("stdin is not JSON")
			}
			return "confirm.submit", json.RawMessage(raw), nil
		}
		return cliRun("confirm submit", c, rest, stdout, stderr, build, printConfirm)
	case "get":
		c := newLocalCLIFlags("confirm get", why, stderr)
		wait := c.fs.Duration("wait", 0, "block until the request settles, at most this long (max 55s)")
		build := idThen(c, "confirm.get", func(id string) (any, error) {
			if *wait < 0 || *wait > 55*time.Second {
				return nil, errors.New("--wait must be between 0 and 55s")
			}
			return map[string]any{"id": id, "wait_ms": wait.Milliseconds()}, nil
		})
		return cliRun("confirm get", c, rest, stdout, stderr, build, printConfirm)
	case "withdraw":
		c := newLocalCLIFlags("confirm withdraw", why, stderr)
		build := idThen(c, "confirm.withdraw", func(id string) (any, error) { return map[string]any{"id": id}, nil })
		return cliRun("confirm withdraw", c, rest, stdout, stderr, build, printConfirm)
	case "list":
		c := newCLIFlags("confirm list", stderr)
		return cliRun("confirm list", c, rest, stdout, stderr, noArgs("confirm.list", nil), printConfirmList)
	case "show":
		c := newCLIFlags("confirm show", stderr)
		build := idThen(c, "confirm.read", func(id string) (any, error) { return map[string]any{"id": id}, nil })
		return cliRun("confirm show", c, rest, stdout, stderr, build, printConfirm)
	case "answer":
		c := newCLIFlags("confirm answer", stderr)
		choice := c.fs.String("choice", "", "the choice id (with choose)")
		text := c.fs.String("text", "", "edited text (with approve) or the text a choice needs")
		build := func(rest []string) (string, any, error) {
			if len(rest) < 2 {
				return "", nil, errors.New("request id and approve|reject|choose required")
			}
			id, result := rest[0], rest[1]
			if err := c.fs.Parse(rest[2:]); err != nil {
				return "", nil, err
			}
			if len(c.fs.Args()) > 0 {
				return "", nil, fmt.Errorf("unexpected argument %q", c.fs.Args()[0])
			}
			switch result {
			case "approve", "reject", "choose":
			default:
				return "", nil, fmt.Errorf("unknown answer %q", result)
			}
			return "confirm.answer", map[string]any{"id": id, "result": result, "choice": *choice, "text": *text}, nil
		}
		return cliRun("confirm answer", c, rest, stdout, stderr, build, func(w io.Writer, res json.RawMessage) {
			var a struct {
				Request struct {
					ID    string `json:"id"`
					State string `json:"state"`
				} `json:"request"`
				Already bool `json:"already"`
			}
			_ = json.Unmarshal(res, &a)
			if a.Already {
				fmt.Fprintf(w, "%s was already %s\n", a.Request.ID, a.Request.State)
				return
			}
			fmt.Fprintf(w, "%s: %s\n", a.Request.ID, a.Request.State)
		})
	}
	fmt.Fprint(stderr, confirmUsage)
	return 2
}

// idThen builds an action taking one id, with flags allowed after it.
func idThen(c cliCommon, action string, args func(id string) (any, error)) func([]string) (string, any, error) {
	return func(rest []string) (string, any, error) {
		if len(rest) == 0 {
			return "", nil, errors.New("request id required")
		}
		id := rest[0]
		if err := c.fs.Parse(rest[1:]); err != nil {
			return "", nil, err
		}
		if len(c.fs.Args()) > 0 {
			return "", nil, fmt.Errorf("unexpected argument %q", c.fs.Args()[0])
		}
		a, err := args(id)
		if err != nil {
			return "", nil, err
		}
		return action, a, nil
	}
}

type confirmView struct {
	ID       string `json:"id"`
	Source   string `json:"source"`
	Title    string `json:"title"`
	Summary  string `json:"summary"`
	Body     string `json:"body"`
	Draft    string `json:"draft"`
	Editable bool   `json:"editable"`
	Choices  []struct {
		ID    string `json:"id"`
		Label string `json:"label"`
		Input string `json:"input"`
	} `json:"choices"`
	Expires int64  `json:"expires"`
	State   string `json:"state"`
	Answer  *struct {
		Result string `json:"result"`
		Choice string `json:"choice"`
		Text   string `json:"text"`
		Device string `json:"device"`
	} `json:"answer"`
}

func printConfirm(w io.Writer, res json.RawMessage) {
	var r confirmView
	_ = json.Unmarshal(res, &r)
	fmt.Fprintf(w, "%s  %s  (%s, from %s)\n", r.ID, r.Title, r.State, r.Source)
	if r.Summary != "" {
		fmt.Fprintln(w, r.Summary)
	}
	if r.Body != "" {
		fmt.Fprintln(w, "\n"+r.Body)
	}
	if r.Draft != "" {
		fmt.Fprintln(w, "\napprove sends: "+r.Draft)
	}
	for _, c := range r.Choices {
		extra := ""
		if c.Input == "text" {
			extra = " (needs --text)"
		}
		fmt.Fprintf(w, "choose %s: %s%s\n", c.ID, c.Label, extra)
	}
	if r.Answer != nil {
		fmt.Fprintf(w, "answered %s %s by %s\n", r.Answer.Result, r.Answer.Choice, r.Answer.Device)
	} else if r.State == "pending" {
		fmt.Fprintf(w, "expires %s\n", time.UnixMilli(r.Expires).Local().Format("01-02 15:04"))
	}
}

func printConfirmList(w io.Writer, res json.RawMessage) {
	var l struct {
		Requests []struct {
			ID      string `json:"id"`
			Source  string `json:"source"`
			State   string `json:"state"`
			Title   string `json:"title"`
			Summary string `json:"summary"`
			Created int64  `json:"created"`
		} `json:"requests"`
	}
	_ = json.Unmarshal(res, &l)
	if len(l.Requests) == 0 {
		fmt.Fprintln(w, "no confirmation requests")
		return
	}
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "WHEN\tSTATE\tSOURCE\tID\tTITLE")
	for _, r := range l.Requests {
		title := r.Title
		if r.Summary != "" {
			title += " — " + r.Summary
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", time.UnixMilli(r.Created).Local().Format("01-02 15:04"), r.State, r.Source, r.ID, strings.TrimSpace(title))
	}
	tw.Flush()
}

const pushUsage = `usage:
  tether push init    create the VAPID key pair this node signs Web Push with (kept if it exists); prints the public key
`

// cmdPush manages the node's Web Push key pair. It works on the files of
// this computer directly: the private key never travels.
func cmdPush(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "init" {
		fmt.Fprint(stderr, pushUsage)
		return 2
	}
	c := newLocalCLIFlags("push init", "the key pair stays on the node's computer", stderr)
	if err := c.fs.Parse(args[1:]); err != nil {
		return 2
	}
	if len(c.fs.Args()) > 0 {
		fmt.Fprintf(stderr, "tether push init: unexpected argument %q\n", c.fs.Args()[0])
		return 2
	}
	if c.refuseRemote("push init", stderr) {
		return 2
	}
	cfg, _, _, err := loadConfig(*c.cfg)
	if err != nil {
		fmt.Fprintf(stderr, "tether push init: %v\n", err)
		return 1
	}
	keys, created, err := webpush.Init(cfg.VAPIDPath())
	if err != nil {
		fmt.Fprintf(stderr, "tether push init: %v\n", err)
		return 1
	}
	if *c.asJSON {
		_ = json.NewEncoder(stdout).Encode(map[string]any{"public_key": keys.Public, "created": created, "path": cfg.VAPIDPath()})
		return 0
	}
	if created {
		fmt.Fprintf(stdout, "created %s\n", cfg.VAPIDPath())
	} else {
		fmt.Fprintf(stdout, "kept %s\n", cfg.VAPIDPath())
	}
	fmt.Fprintf(stdout, "public key: %s\nset [push] enabled = true in node.toml and restart the node\n", keys.Public)
	return 0
}
