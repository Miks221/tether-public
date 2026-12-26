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

const codexUsage = `usage:
  tether codex status
  tether codex list [--limit N] [--workspace DIR]
  tether codex read --conversation ID [--after ROWID] [--limit N]
  tether codex send --conversation ID [--model SLUG] [--effort LEVEL] TEXT...|-
                       (options go before the message; after a lone -- every word is text; - reads stdin)
  tether codex new --workspace DIR --prompt TEXT|- [--model SLUG] [--effort LEVEL] [--from HOST:ID]
  tether codex answer --conversation ID --request ID --option accept|acceptForSession|decline [--token T]
  tether codex answer --conversation ID --request ID --answers '[{"option_ids":["1"]},{"text":"other"}]' [--token T]
  tether codex stop --conversation ID
  tether codex continue --conversation ID [--model SLUG] [--effort LEVEL]
  tether codex open [DIR]
  tether codex models [--conversation ID]

send uses desktop IPC when reachable. On recent versions without IPC,
it resumes the same idle thread through the app-server. If the desktop
owns it, plain text enters Codex's own queue; overrides and attachments
wait in tether until the desktop releases it. A mid-turn message is queued
and goes out when the turn ends (tether queue list|prioritize|move|cancel|edit
--conversation ID); a stopped turn holds the queue until the next send. --model and
--effort set the conversation's model and reasoning effort for this turn and
the ones after, as the app's picker does; if the app does not take them,
nothing is sent. new runs the first turn in a codex app-server of tether's
own, whose approval requests wait for an answer from a device (or answer),
and supports question forms in order (one option or allowed text per question);
--from names the agent
conversation asking for it (default: the one this shell runs in). answer
replies to one of those requests as read lists it; for a conversation an
agent started, --token is the card's token read printed, and a card read marks
"only on the phone" is answered on a device only. continue goes on with a conversation whose last turn stopped
midway (interrupted, or cut off by a passing server or network error), as
the app's Resume does: a new turn with no message. open starts the desktop
app if needed and shows a new conversation draft working in DIR (default:
[workspace] default in the node's node.toml); nothing is sent. models lists the models Codex offers
(read by a codex app-server of tether's own, kept 10 minutes) and, with
--conversation, live settings or the model and effort of the last recorded turn.
`

// cmdCodex runs the codex.* actions: the Codex desktop app's conversations.
func cmdCodex(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, codexUsage)
		return 2
	}
	verb, args := args[0], args[1:]
	c := newCLIFlags("codex "+verb, stderr)
	noArgs := func(rest []string) error {
		if len(rest) > 0 {
			return fmt.Errorf("unexpected argument %q", rest[0])
		}
		return nil
	}
	switch verb {
	case "open":
		return openVerb("codex open", "codex.open", "the Codex app (a new conversation draft there)", c, args, stdout, stderr)
	case "status":
		return cliRun("codex status", c, args, stdout, stderr, func(rest []string) (string, any, error) {
			return "codex.status", nil, noArgs(rest)
		}, func(w io.Writer, res json.RawMessage) {
			var s struct {
				Enabled    bool `json:"enabled"`
				Installed  bool `json:"installed"`
				Desktop    bool `json:"desktop"`
				AppServer  bool `json:"app_server"`
				CLI        bool `json:"cli"`
				FirstTurns int  `json:"first_turns"`
				Generating int  `json:"generating"`
			}
			_ = json.Unmarshal(res, &s)
			yes := map[bool]string{true: "yes", false: "no"}
			fmt.Fprintf(w, "enabled     %s\ninstalled   %s\ndesktop     %s (running and reachable)\ncli         %s (for new conversations)\n",
				yes[s.Enabled], yes[s.Installed], yes[s.Desktop], yes[s.CLI])
			fmt.Fprintf(w, "app-server  %s (resume fallback)\ngenerating  %d\nmanaged     %d (running in tether)\n", yes[s.AppServer], s.Generating, s.FirstTurns)
		})
	case "list":
		limit := c.fs.Int("limit", 20, "number of conversations")
		workspace := c.fs.String("workspace", "", "only conversations whose working directory is this folder")
		return cliRun("codex list", c, args, stdout, stderr, func(rest []string) (string, any, error) {
			a := map[string]any{"limit": *limit}
			if *workspace != "" {
				a["workspace"] = *workspace
			}
			return "codex.conversations.list", a, noArgs(rest)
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
		conv := c.fs.String("conversation", "", "conversation id (see tether codex list)")
		after := c.fs.Int64("after", 0, "only messages after this rowid (the next --after of an earlier read)")
		limit := c.fs.Int("limit", 0, "number of messages, at most 500 (default 50)")
		return cliRun("codex read", c, args, stdout, stderr, func(rest []string) (string, any, error) {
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
			return "codex.conversation.read", a, noArgs(rest)
		}, func(w io.Writer, res json.RawMessage) {
			printBubbles(w, res, *after > 0)
			printAsks(w, "codex", *conv, res)
		})
	case "send":
		conv := c.fs.String("conversation", "", "conversation id (see tether codex list)")
		model := c.fs.String("model", "", "the model of this turn and the ones after, e.g. gpt-6-astra (see tether codex models)")
		effort := c.fs.String("effort", "", "reasoning effort listed by tether codex models (including max and ultra where offered)")
		return cliRun("codex send", c, args, stdout, stderr, func(rest []string) (string, any, error) {
			if *conv == "" {
				return "", nil, errors.New("--conversation required")
			}
			text, err := messageArg(c, rest, stdin)
			if err != nil {
				return "", nil, err
			}
			req := map[string]any{"id": *conv, "text": text}
			if m := strings.TrimSpace(*model); m != "" {
				req["model"] = m
			}
			if e := strings.TrimSpace(*effort); e != "" {
				req["effort"] = e
			}
			return "codex.conversation.send", req, nil
		}, func(w io.Writer, res json.RawMessage) {
			if printQueued(w, res) {
				return
			}
			var r struct {
				TurnID string `json:"turn_id"`
			}
			_ = json.Unmarshal(res, &r)
			fmt.Fprintf(w, "sent: the Codex app started turn %s\n", printable(r.TurnID))
		})
	case "new":
		workspace := c.fs.String("workspace", "", "folder the conversation works in (absolute path; with --node, on the node's computer)")
		prompt := c.fs.String("prompt", "", "first message; - reads stdin")
		model := c.fs.String("model", "", "the conversation's model, e.g. gpt-6-astra (default: config.toml's)")
		effort := c.fs.String("effort", "", "reasoning effort listed by tether codex models (default: config.toml's)")
		fromFlag := addFromFlag(c)
		var from string
		return cliRun("codex new", c, args, stdout, stderr, func(rest []string) (string, any, error) {
			if err := noArgs(rest); err != nil {
				return "", nil, err
			}
			if *workspace == "" {
				return "", nil, errors.New("--workspace required")
			}
			var err error
			if from, err = originArg(c, *fromFlag); err != nil {
				return "", nil, err
			}
			text, err := textArg([]string{*prompt}, stdin)
			if err != nil {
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
			if e := strings.TrimSpace(*effort); e != "" {
				req["effort"] = e
			}
			if from != "" {
				req["from"] = from
			}
			return "codex.conversation.new", req, nil
		}, func(w io.Writer, res json.RawMessage) {
			var r struct {
				Conversation string `json:"conversation"`
			}
			_ = json.Unmarshal(res, &r)
			fmt.Fprintf(w, "ok: new conversation %s; its first turn runs in tether and then opens in the Codex app\n", printable(r.Conversation))
			printOriginHint(w, from, "codex", r.Conversation)
		})
	case "answer":
		conv := c.fs.String("conversation", "", "conversation id")
		request := c.fs.String("request", "", "the approval's request id (see tether codex read)")
		option := c.fs.String("option", "", "the option id to pick: accept, acceptForSession or decline, as the card lists")
		answers := c.fs.String("answers", "", "ordered JSON array of question answers, one option_ids entry or text per question")
		token := addTokenFlag(c)
		return cliRun("codex answer", c, args, stdout, stderr, func(rest []string) (string, any, error) {
			if err := noArgs(rest); err != nil {
				return "", nil, err
			}
			if *conv == "" || *request == "" || (*option == "") == (*answers == "") {
				return "", nil, errors.New("--conversation, --request and exactly one of --option or --answers required")
			}
			a := map[string]any{"id": *conv, "tool_call_id": *request}
			if *answers != "" {
				var form []json.RawMessage
				if json.Unmarshal([]byte(*answers), &form) != nil || len(form) == 0 {
					return "", nil, errors.New("--answers takes a non-empty JSON array")
				}
				a["answers"] = form
			} else {
				a["option_id"] = *option
			}
			tagAnswer(c, a, *token)
			return "codex.interaction.respond", a, nil
		}, printAnswered)
	case "stop":
		conv := c.fs.String("conversation", "", "conversation id (see tether codex list)")
		return cliRun("codex stop", c, args, stdout, stderr, func(rest []string) (string, any, error) {
			if *conv == "" {
				return "", nil, errors.New("--conversation required")
			}
			return "codex.conversation.interrupt", map[string]any{"id": *conv}, noArgs(rest)
		}, func(w io.Writer, res json.RawMessage) {
			var r struct {
				Stopped bool `json:"stopped"`
			}
			_ = json.Unmarshal(res, &r)
			if r.Stopped {
				fmt.Fprintln(w, "stopped")
			} else {
				fmt.Fprintln(w, "nothing to stop: the conversation is not generating")
			}
		})
	case "continue":
		conv := c.fs.String("conversation", "", "conversation id (see tether codex list)")
		model := c.fs.String("model", "", "the model of this turn and the ones after (see tether codex models)")
		effort := c.fs.String("effort", "", "reasoning effort listed by tether codex models")
		return cliRun("codex continue", c, args, stdout, stderr, func(rest []string) (string, any, error) {
			if *conv == "" {
				return "", nil, errors.New("--conversation required")
			}
			req := map[string]any{"id": *conv}
			if m := strings.TrimSpace(*model); m != "" {
				req["model"] = m
			}
			if e := strings.TrimSpace(*effort); e != "" {
				req["effort"] = e
			}
			return "codex.conversation.continue", req, noArgs(rest)
		}, func(w io.Writer, res json.RawMessage) {
			var r struct {
				TurnID string `json:"turn_id"`
			}
			_ = json.Unmarshal(res, &r)
			fmt.Fprintf(w, "continued: the Codex app started turn %s\n", printable(r.TurnID))
		})
	case "models":
		conv := c.fs.String("conversation", "", "also the model and effort of this conversation's next turn (see tether codex list)")
		return cliRun("codex models", c, args, stdout, stderr, func(rest []string) (string, any, error) {
			a := map[string]any{}
			if *conv != "" {
				a["id"] = *conv
			}
			return "codex.models", a, noArgs(rest)
		}, printCodexModels)
	}
	fmt.Fprintf(stderr, "tether codex: unknown verb %q\n\n%s", verb, codexUsage)
	return 2
}

func printCodexModels(w io.Writer, res json.RawMessage) {
	var r struct {
		Models []struct {
			ID            string   `json:"id"`
			Display       string   `json:"display"`
			Efforts       []string `json:"efforts"`
			DefaultEffort string   `json:"default_effort"`
			Hidden        bool     `json:"hidden"`
		} `json:"models"`
		Current *struct {
			ModelID string `json:"model_id"`
			Effort  string `json:"effort"`
		} `json:"current"`
	}
	_ = json.Unmarshal(res, &r)
	if c := r.Current; c != nil {
		var parts []string
		if c.ModelID != "" {
			parts = append(parts, "model "+c.ModelID)
		}
		if c.Effort != "" {
			parts = append(parts, "effort "+c.Effort)
		}
		fmt.Fprintf(w, "next turn: %s\n", printable(strings.Join(parts, ", ")))
	}
	if len(r.Models) == 0 {
		fmt.Fprintln(w, "no models")
		return
	}
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "MODEL\tNAME\tEFFORTS (* default)")
	for _, m := range r.Models {
		efforts := make([]string, 0, len(m.Efforts))
		for _, e := range m.Efforts {
			if e == m.DefaultEffort {
				e += "*"
			}
			efforts = append(efforts, e)
		}
		name := clip(oneLine(m.Display), 40)
		if m.Hidden {
			name += " (hidden)"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\n", printable(m.ID), printable(name), printable(strings.Join(efforts, " ")))
	}
	tw.Flush()
}
