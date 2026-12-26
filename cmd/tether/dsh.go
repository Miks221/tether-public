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

	"github.com/Miks221/tether-public/internal/dsh"
)

const dshUsage = `usage:
  tether dsh status
  tether dsh list [--limit N] [--workspace DIR]
  tether dsh read --conversation ID [--after SEQ] [--limit N]
  tether dsh send --conversation ID [--model PROVIDER/MODEL] [--effort EFFORT] TEXT...|-
                       (options go before the message; after a lone -- every word is text; - reads stdin)
  tether dsh new --workspace DIR --prompt TEXT|- [--model PROVIDER/MODEL] [--effort EFFORT] [--from HOST:ID]
  tether dsh models [--conversation ID]
  tether dsh stop --conversation ID
  tether dsh answer --conversation ID --request CALL_ID (--text TEXT|- | --option LABEL) [--token T]
  tether dsh bridge install|uninstall [--profile NAME]
  tether dsh bridge status     whether the installed bundle is this build's

DSH is DeepSeek Harness in the stable, beta and next desktop shells. List,
read and send need DSH running with tether's bridge loaded: tether dsh bridge
install (on the node's computer), then restart DSH. Past sessions stay listable after a restart.
To a conversation that is generating, or waiting on a question, the message is
queued and goes out when the turn ends (tether queue list|prioritize|move|cancel|edit
--conversation ID); a stopped or failed turn holds the queue until the next send.
--model is provider/model and --effort is one of the efforts DSH lists for
that model; either one also becomes the profile's default model. An unknown
model or effort is refused and nothing is sent. answer replies to a question
DSH is still waiting on; in a conversation an agent started (new --from, default:
the one this shell runs in) its questions are answered on a device only.
bridge install and uninstall only run on this computer.
`

const dshBridgeLocal = "the DSH bridge is installed on the node's own computer only (run tether dsh bridge there)"

// cmdDSH runs the dsh.* actions and installs tether's bridge into a profile.
func cmdDSH(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, dshUsage)
		return 2
	}
	verb, rest := args[0], args[1:]
	if verb == "bridge" {
		return dshBridge(rest, stdout, stderr)
	}
	c := newCLIFlags("dsh "+verb, stderr)
	noArgs := func(left []string) error {
		if len(left) > 0 {
			return fmt.Errorf("unexpected argument %q", left[0])
		}
		return nil
	}
	yes := map[bool]string{true: "yes", false: "no"}
	switch verb {
	case "status":
		return cliRun("dsh status", c, rest, stdout, stderr, func(left []string) (string, any, error) {
			return "dsh.status", nil, noArgs(left)
		}, func(w io.Writer, res json.RawMessage) {
			var s struct {
				Enabled    bool   `json:"enabled"`
				BridgeKey  bool   `json:"bridge_key"`
				Connected  bool   `json:"connected"`
				Problem    string `json:"problem"`
				Profile    string `json:"profile"`
				Home       string `json:"home"`
				Version    string `json:"version"`
				Harness    string `json:"harness_version"`
				Generating int    `json:"generating"`
				Questions  int    `json:"questions"`
			}
			_ = json.Unmarshal(res, &s)
			fmt.Fprintf(w, "enabled     %s\nbridge key  %s\n", yes[s.Enabled], yes[s.BridgeKey])
			state := "not connected"
			if s.Connected {
				state = "connected"
			} else if s.Problem != "" {
				state = s.Problem
			}
			fmt.Fprintf(w, "bridge      %s\nprofile     %s\nhome        %s\n", state, printable(s.Profile), printable(s.Home))
			if s.Version != "" {
				fmt.Fprintf(w, "version     %s\n", printable(s.Version))
			}
			if s.Harness != "" {
				fmt.Fprintf(w, "harness     %s\n", printable(s.Harness))
			}
			fmt.Fprintf(w, "generating  %d\nquestions   %d\n", s.Generating, s.Questions)
		})
	case "list":
		limit := c.fs.Int("limit", 20, "number of conversations")
		workspace := c.fs.String("workspace", "", "only conversations working in this folder")
		return cliRun("dsh list", c, rest, stdout, stderr, func(left []string) (string, any, error) {
			a := map[string]any{"limit": *limit}
			if *workspace != "" {
				a["workspace"] = *workspace
			}
			return "dsh.conversations.list", a, noArgs(left)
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
		conv := c.fs.String("conversation", "", "conversation id (see tether dsh list)")
		after := c.fs.Int64("after", 0, "only messages after this event seq")
		limit := c.fs.Int("limit", 0, "number of messages, at most 500 (default 50)")
		return cliRun("dsh read", c, rest, stdout, stderr, func(left []string) (string, any, error) {
			if *conv == "" {
				return "", nil, errors.New("--conversation required")
			}
			a := map[string]any{"id": *conv}
			if *after > 0 {
				a["after_seq"] = *after
			}
			if *limit > 0 {
				a["limit"] = *limit
			}
			return "dsh.conversation.read", a, noArgs(left)
		}, func(w io.Writer, res json.RawMessage) {
			printBubbles(w, res, *after > 0)
			printAsks(w, "dsh", *conv, res)
		})
	case "send":
		conv := c.fs.String("conversation", "", "conversation id (see tether dsh list)")
		model := c.fs.String("model", "", "provider/model for this turn and the ones after (see tether dsh models)")
		effort := c.fs.String("effort", "", "reasoning effort for that model")
		return cliRun("dsh send", c, rest, stdout, stderr, func(left []string) (string, any, error) {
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
			if e := strings.TrimSpace(*effort); e != "" {
				req["effort"] = e
			}
			return "dsh.conversation.send", req, nil
		}, func(w io.Writer, res json.RawMessage) {
			if !printQueued(w, res) {
				fmt.Fprintln(w, "sent: DSH is working on it (tether dsh read to follow)")
			}
		})
	case "models":
		conv := c.fs.String("conversation", "", "conversation id; omit for the profile default")
		return cliRun("dsh models", c, rest, stdout, stderr, func(left []string) (string, any, error) {
			a := map[string]any{}
			if *conv != "" {
				a["id"] = *conv
			}
			return "dsh.models", a, noArgs(left)
		}, printCodexModels)
	case "new":
		workspace := c.fs.String("workspace", "", "folder the new session works in (absolute path; with --node, on the node's computer)")
		prompt := c.fs.String("prompt", "", "first message; - reads stdin")
		model := c.fs.String("model", "", "provider/model, chosen before the first message")
		effort := c.fs.String("effort", "", "reasoning effort for that model")
		fromFlag := addFromFlag(c)
		var from string
		return cliRun("dsh new", c, rest, stdout, stderr, func(left []string) (string, any, error) {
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
			if e := strings.TrimSpace(*effort); e != "" {
				req["effort"] = e
			}
			if from != "" {
				req["from"] = from
			}
			return "dsh.conversation.new", req, nil
		}, func(w io.Writer, res json.RawMessage) {
			var r struct {
				Conversation string `json:"conversation"`
			}
			_ = json.Unmarshal(res, &r)
			fmt.Fprintf(w, "started %s\n", printable(r.Conversation))
			printOriginHint(w, from, "dsh", r.Conversation)
		})
	case "stop":
		conv := c.fs.String("conversation", "", "conversation id")
		return cliRun("dsh stop", c, rest, stdout, stderr, func(left []string) (string, any, error) {
			if *conv == "" {
				return "", nil, errors.New("--conversation required")
			}
			return "dsh.conversation.interrupt", map[string]any{"id": *conv}, noArgs(left)
		}, func(w io.Writer, _ json.RawMessage) {
			fmt.Fprintln(w, "stopped")
		})
	case "answer":
		conv := c.fs.String("conversation", "", "conversation id")
		request := c.fs.String("request", "", "question call id (see tether dsh read)")
		text := c.fs.String("text", "", "the answer; - reads stdin")
		option := c.fs.String("option", "", "an option label")
		token := addTokenFlag(c)
		return cliRun("dsh answer", c, rest, stdout, stderr, func(left []string) (string, any, error) {
			if err := noArgs(left); err != nil {
				return "", nil, err
			}
			if *conv == "" || *request == "" {
				return "", nil, errors.New("--conversation and --request required")
			}
			req := map[string]any{"id": *conv, "tool_call_id": *request}
			switch {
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
			return "dsh.interaction.respond", req, nil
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
		fmt.Fprintf(stderr, "tether dsh: unknown command %q\n\n%s", verb, dshUsage)
		return 2
	}
}

func dshBridge(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, dshUsage)
		return 2
	}
	verb := args[0]
	c := newLocalCLIFlags("dsh bridge "+verb, dshBridgeLocal, stderr)
	profile := c.fs.String("profile", "", "DSH profile (default: [dsh] profile, or desktop)")
	if err := c.fs.Parse(args[1:]); err != nil {
		return 2
	}
	if c.refuseRemote("dsh bridge "+verb, stderr) {
		return 2
	}
	if c.fs.NArg() > 0 {
		fmt.Fprintf(stderr, "tether dsh bridge: unexpected argument %q\n", c.fs.Arg(0))
		return 2
	}
	cfg, path, missing, err := loadConfig(*c.cfg)
	if err == nil && missing {
		err = fmt.Errorf("no node.toml at %s (tether init first)", path)
	}
	if err != nil {
		fmt.Fprintf(stderr, "tether dsh bridge: %v\n", err)
		return 1
	}
	name := *profile
	if name == "" {
		name = cfg.DSH.Profile
	}
	paths := dsh.Discover(cfg.DSH.Home, name, cfg.DSH.Executable)
	switch verb {
	case "install":
		if err := dsh.Install(cfg, paths.Home, paths.Profile); err != nil {
			fmt.Fprintf(stderr, "tether dsh bridge install: %v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "installed %s %s into profile %s; restart DSH to load it\n", dsh.PackageName, dsh.BridgeVersion(), paths.Profile)
		return 0
	case "uninstall":
		res, err := dsh.Uninstall(cfg, paths.Home, paths.Profile)
		if err != nil {
			fmt.Fprintf(stderr, "tether dsh bridge uninstall: %v\n", err)
			return 1
		}
		fmt.Fprintln(stdout, dsh.UninstallNote(paths.Profile, res.BackupKept))
		return 0
	case "status":
		st := dsh.CheckBundle(cfg)
		fmt.Fprintf(stdout, "bundle      %s\n", printable(st.Dir))
		switch st.State {
		case "not-installed":
			fmt.Fprintln(stdout, "installed   no (tether dsh bridge install, then restart DSH)")
			return 1
		case "out-of-date":
			fmt.Fprintf(stdout, "installed   %s, this build has %s: out of date (tether dsh bridge install, then restart DSH)\n", printable(st.Installed), st.Current)
			return 1
		}
		fmt.Fprintf(stdout, "installed   %s (this build's)\n", printable(st.Installed))
		return 0
	default:
		fmt.Fprintf(stderr, "tether dsh bridge: unknown verb %q\n\n%s", verb, dshUsage)
		return 2
	}
}
