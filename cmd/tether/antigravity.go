package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"
)

const antigravityUsage = `usage:
  tether antigravity status
  tether antigravity list [--limit N] [--workspace DIR]
  tether antigravity read --conversation ID [--after ROWID] [--limit N]
  tether antigravity send --conversation ID [--model ID] TEXT...|-
                       (options go before the message; after a lone -- every word is text; - reads stdin)
  tether antigravity new --workspace DIR --prompt TEXT|- [--model ID] [--from HOST:ID]
  tether antigravity models
  tether antigravity stop --conversation ID
  tether antigravity answer --conversation ID --request TOOL_CALL_ID (--option ID | --text TEXT|- | --dismiss) [--token T]

Antigravity conversations are read from the local language_server hub (or, when
it is not running, from conversation_summaries.db). Live actions need the hub.
To a conversation mid-turn (or waiting on an approval or a question) the message
is queued and goes out when the turn ends (tether queue list|prioritize|move|cancel|edit
--conversation ID); a stopped or failed turn holds the queue until the next send.
new starts a conversation in a project folder. --model picks that conversation's
model; an unknown model is refused and nothing is sent. answer replies to an
approval (one of its option ids) or a question (text, or --dismiss); read lists
the open ones; in a conversation an agent started (new --from, default: the one
this shell runs in) its cards are answered on a device only.
antigravity.conversation.new and antigravity.interaction.respond
are off by default: tether devices grant on the node's computer.
`

func cmdAntigravity(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, antigravityUsage)
		return 2
	}
	verb, rest := args[0], args[1:]
	c := newCLIFlags("antigravity "+verb, stderr)
	noArgs := func(left []string) error {
		if len(left) > 0 {
			return fmt.Errorf("unexpected argument %q", left[0])
		}
		return nil
	}
	yes := map[bool]string{true: "yes", false: "no"}
	switch verb {
	case "status":
		return cliRun("antigravity status", c, rest, stdout, stderr, func(left []string) (string, any, error) {
			return "antigravity.status", nil, noArgs(left)
		}, func(w io.Writer, res json.RawMessage) {
			var s struct {
				Enabled    bool   `json:"enabled"`
				Connected  bool   `json:"connected"`
				Version    string `json:"version"`
				Generating int    `json:"generating"`
				Questions  int    `json:"questions"`
			}
			_ = json.Unmarshal(res, &s)
			fmt.Fprintf(w, "enabled     %s\nconnected   %s\n", yes[s.Enabled], yes[s.Connected])
			if s.Version != "" {
				fmt.Fprintf(w, "version     %s\n", printable(s.Version))
			}
			fmt.Fprintf(w, "generating  %d\nquestions   %d\n", s.Generating, s.Questions)
		})
	case "list":
		limit := c.fs.Int("limit", 20, "number of conversations")
		workspace := c.fs.String("workspace", "", "only conversations working in this folder")
		return cliRun("antigravity list", c, rest, stdout, stderr, func(left []string) (string, any, error) {
			a := map[string]any{"limit": *limit}
			if *workspace != "" {
				a["workspace"] = *workspace
			}
			return "antigravity.conversations.list", a, noArgs(left)
		}, func(w io.Writer, res json.RawMessage) {
			var list []struct {
				ID         string `json:"id"`
				Title      string `json:"title"`
				Workspace  string `json:"workspace"`
				UpdatedAt  int64  `json:"updated_at"`
				Generating bool   `json:"generating"`
			}
			_ = json.Unmarshal(res, &list)
			if len(list) == 0 {
				fmt.Fprintln(w, "no conversations")
				return
			}
			tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
			fmt.Fprintln(tw, "UPDATED\tSTATUS\tID\tTITLE\tWORKSPACE")
			for _, cv := range list {
				status := "idle"
				if cv.Generating {
					status = "generating"
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", time.UnixMilli(cv.UpdatedAt).Format("2006-01-02 15:04"), status, printable(cv.ID),
					printable(clip(oneLine(cv.Title), 60)), printable(pathBase(cv.Workspace)))
			}
			tw.Flush()
		})
	case "read":
		conv := c.fs.String("conversation", "", "conversation id (see tether antigravity list)")
		after := c.fs.Int64("after", 0, "only messages after this rowid (the next --after of an earlier read)")
		limit := c.fs.Int("limit", 0, "number of messages, at most 500 (default 50)")
		return cliRun("antigravity read", c, rest, stdout, stderr, func(left []string) (string, any, error) {
			if *conv == "" {
				return "", nil, errors.New("--conversation required")
			}
			a := map[string]any{"id": *conv}
			if *after > 0 {
				a["after_rowid"] = *after
			}
			if *limit > 0 {
				a["limit"] = *limit
			}
			return "antigravity.conversation.read", a, noArgs(left)
		}, func(w io.Writer, res json.RawMessage) {
			printBubbles(w, res, *after > 0)
			printAsks(w, "antigravity", *conv, res)
		})
	case "send":
		conv := c.fs.String("conversation", "", "conversation id (see tether antigravity list)")
		model := c.fs.String("model", "", "model id for this turn and the ones after (see tether antigravity models)")
		return cliRun("antigravity send", c, rest, stdout, stderr, func(left []string) (string, any, error) {
			if *conv == "" {
				return "", nil, errors.New("--conversation required")
			}
			text, err := messageArg(c, left, stdin)
			if err != nil {
				return "", nil, err
			}
			req := map[string]any{"id": *conv, "text": text}
			if m := strings.TrimSpace(*model); m != "" {
				req["model"] = m
			}
			return "antigravity.conversation.send", req, nil
		}, func(w io.Writer, res json.RawMessage) {
			if !printQueued(w, res) {
				fmt.Fprintln(w, "sent: Antigravity is working on it (tether antigravity read to follow)")
			}
		})
	case "models":
		return cliRun("antigravity models", c, rest, stdout, stderr, func(left []string) (string, any, error) {
			return "antigravity.models", nil, noArgs(left)
		}, printCodexModels)
	case "new":
		workspace := c.fs.String("workspace", "", "folder the new conversation works in (absolute path; with --node, on the node's computer)")
		prompt := c.fs.String("prompt", "", "first message; - reads stdin")
		model := c.fs.String("model", "", "model id, chosen before the first message")
		fromFlag := addFromFlag(c)
		var from string
		return cliRun("antigravity new", c, rest, stdout, stderr, func(left []string) (string, any, error) {
			if err := noArgs(left); err != nil {
				return "", nil, err
			}
			if *workspace == "" {
				return "", nil, errors.New("--workspace required")
			}
			text, err := textArg([]string{*prompt}, stdin)
			if err != nil {
				return "", nil, err
			}
			if from, err = originArg(c, *fromFlag); err != nil {
				return "", nil, err
			}
			ws := *workspace
			if !c.target().remote() {
				if ws, err = filepath.Abs(ws); err != nil {
					return "", nil, err
				}
			}
			req := map[string]any{"workspace": ws, "prompt": text}
			if m := strings.TrimSpace(*model); m != "" {
				req["model"] = m
			}
			if from != "" {
				req["from"] = from
			}
			return "antigravity.conversation.new", req, nil
		}, func(w io.Writer, res json.RawMessage) {
			var r struct {
				Conversation string `json:"conversation"`
			}
			_ = json.Unmarshal(res, &r)
			fmt.Fprintf(w, "started %s\n", printable(r.Conversation))
			printOriginHint(w, from, "antigravity", r.Conversation)
		})
	case "stop":
		conv := c.fs.String("conversation", "", "conversation id")
		return cliRun("antigravity stop", c, rest, stdout, stderr, func(left []string) (string, any, error) {
			if *conv == "" {
				return "", nil, errors.New("--conversation required")
			}
			return "antigravity.conversation.interrupt", map[string]any{"id": *conv}, noArgs(left)
		}, func(w io.Writer, _ json.RawMessage) {
			fmt.Fprintln(w, "stopped")
		})
	case "answer":
		conv := c.fs.String("conversation", "", "conversation id")
		request := c.fs.String("request", "", "tool call id (see tether antigravity read)")
		text := c.fs.String("text", "", "the answer; - reads stdin")
		option := c.fs.String("option", "", "an option id")
		dismiss := c.fs.Bool("dismiss", false, "skip the question")
		token := addTokenFlag(c)
		return cliRun("antigravity answer", c, rest, stdout, stderr, func(left []string) (string, any, error) {
			if err := noArgs(left); err != nil {
				return "", nil, err
			}
			if *conv == "" || *request == "" {
				return "", nil, errors.New("--conversation and --request required")
			}
			req := map[string]any{"id": *conv, "tool_call_id": *request}
			switch {
			case *dismiss:
				req["dismiss"] = true
			case *option != "" && *text != "":
				return "", nil, errors.New("give --text or --option, not both")
			case *option != "":
				req["option_id"] = *option
			default:
				body, err := textArg([]string{*text}, stdin)
				if err != nil {
					return "", nil, err
				}
				req["text"] = body
			}
			tagAnswer(c, req, *token)
			return "antigravity.interaction.respond", req, nil
		}, func(w io.Writer, res json.RawMessage) {
			var r struct {
				Resolved bool `json:"resolved"`
			}
			_ = json.Unmarshal(res, &r)
			if r.Resolved {
				fmt.Fprintln(w, "already answered")
				return
			}
			fmt.Fprintln(w, "answered")
		})
	default:
		fmt.Fprintf(stderr, "tether antigravity: unknown command %q\n\n%s", verb, antigravityUsage)
		return 2
	}
}
