package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/fsutil"
	"github.com/Miks221/tether-public/internal/kiro"
)

const kiroUsage = `usage:
  tether kiro status
  tether kiro list [--limit N] [--workspace DIR]
  tether kiro read --conversation ID [--after ROWID] [--limit N]
  tether kiro send --conversation ID [--model ID] TEXT...|-
                       (options go before the message; after a lone -- every word is text; - reads stdin)
  tether kiro new --workspace DIR --prompt TEXT|- [--model ID] [--from HOST:ID]
  tether kiro models --conversation ID
  tether kiro stop --conversation ID
  tether kiro answer --conversation ID --request TOOL_CALL_ID (--option ID | --text TEXT|- | --dismiss) [--token T]
  tether kiro open [DIR]
  tether kiro bridge install|uninstall|status
  tether kiro account parse|status|undo [--json]
  tether kiro account switch [--file F] [--pick N] [--targets ide,cli,crew] [--json]
                       a one-off Kiro switch from an export on this computer;
                       the shared pool is tether account

History is read from Kiro's session store. Live actions go through the agent
server of the Kiro window that has the conversation's project open, the way
Agent Focus works, and need tether's bridge extension in Kiro: tether kiro
bridge install (on the node's computer), then reload the Kiro windows. To a
conversation mid-turn (or waiting on an approval or a question) the message is
queued and goes out when the turn ends (tether queue list|prioritize|move|cancel|edit
--conversation ID); a stopped or failed turn holds the queue until the next
send. new starts a conversation only in a project
a Kiro window has open. --model picks the conversation's model before the
message goes out, as Agent Focus's picker does, and it stays for the turns
after; models lists those the conversation offers. A model it does not offer
is refused and nothing is sent (with new, the conversation stays empty).
answer replies to an approval request (one of its option ids) or a question
(text, or --dismiss); read lists the open ones. new --from names the agent
conversation asking for it (default: the one this shell runs in); for a
conversation an agent started, answer takes the --token read printed, and a
card read marks "only on the phone" is answered on a device only. open starts Kiro if needed
and opens DIR in it (default: [workspace] default in the node's node.toml),
so that new can start a conversation there.
`

// cmdKiro runs the kiro.* actions and installs tether's bridge in Kiro.
func cmdKiro(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, kiroUsage)
		return 2
	}
	verb, args := args[0], args[1:]
	if verb == "bridge" {
		return kiroBridge(args, stdout, stderr)
	}
	if verb == "account" {
		return cmdKiroAccount(args, stdin, stdout, stderr)
	}
	c := newCLIFlags("kiro "+verb, stderr)
	noArgs := func(rest []string) error {
		if len(rest) > 0 {
			return fmt.Errorf("unexpected argument %q", rest[0])
		}
		return nil
	}
	yes := map[bool]string{true: "yes", false: "no"}
	switch verb {
	case "open":
		return openVerb("kiro open", "kiro.open", "Kiro", c, args, stdout, stderr)
	case "status":
		return cliRun("kiro status", c, args, stdout, stderr, func(rest []string) (string, any, error) {
			return "kiro.status", nil, noArgs(rest)
		}, func(w io.Writer, res json.RawMessage) {
			var s struct {
				Enabled    bool `json:"enabled"`
				Installed  bool `json:"installed"`
				BridgeKey  bool `json:"bridge_key"`
				Bridges    int  `json:"bridges"`
				Windows    int  `json:"windows"`
				Connected  int  `json:"connected"`
				Generating int  `json:"generating"`
				Requests   int  `json:"open_requests"`
			}
			_ = json.Unmarshal(res, &s)
			fmt.Fprintf(w, "enabled     %s\ninstalled   %s (Kiro has run for this user)\nbridge key  %s\n", yes[s.Enabled], yes[s.Installed], yes[s.BridgeKey])
			fmt.Fprintf(w, "bridges     %d connected\nwindows     %d reported, %d connected\ngenerating  %d\nrequests    %d open\n",
				s.Bridges, s.Windows, s.Connected, s.Generating, s.Requests)
		})
	case "list":
		limit := c.fs.Int("limit", 20, "number of conversations")
		workspace := c.fs.String("workspace", "", "only conversations working in this folder")
		return cliRun("kiro list", c, args, stdout, stderr, func(rest []string) (string, any, error) {
			a := map[string]any{"limit": *limit}
			if *workspace != "" {
				a["workspace"] = *workspace
			}
			return "kiro.conversations.list", a, noArgs(rest)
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
		conv := c.fs.String("conversation", "", "conversation id (see tether kiro list)")
		after := c.fs.Int64("after", 0, "only messages after this rowid (the next --after of an earlier read)")
		limit := c.fs.Int("limit", 0, "number of messages, at most 500 (default 50)")
		return cliRun("kiro read", c, args, stdout, stderr, func(rest []string) (string, any, error) {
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
			return "kiro.conversation.read", a, noArgs(rest)
		}, func(w io.Writer, res json.RawMessage) {
			printBubbles(w, res, *after > 0)
			printAsks(w, "kiro", *conv, res)
		})
	case "send":
		conv := c.fs.String("conversation", "", "conversation id (see tether kiro list)")
		model := c.fs.String("model", "", "the model of this turn and the ones after (see tether kiro models)")
		return cliRun("kiro send", c, args, stdout, stderr, func(rest []string) (string, any, error) {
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
			return "kiro.conversation.send", req, nil
		}, func(w io.Writer, res json.RawMessage) {
			if !printQueued(w, res) {
				fmt.Fprintln(w, "sent: Kiro is working on it (tether kiro read to follow)")
			}
		})
	case "models":
		conv := c.fs.String("conversation", "", "conversation id (see tether kiro list); Kiro offers models per conversation")
		return cliRun("kiro models", c, args, stdout, stderr, func(rest []string) (string, any, error) {
			if *conv == "" {
				return "", nil, errors.New("--conversation required")
			}
			return "kiro.models", map[string]any{"id": *conv}, noArgs(rest)
		}, printKiroModels)
	case "new":
		workspace := c.fs.String("workspace", "", "project folder a Kiro window has open (absolute path; with --node, on the node's computer)")
		prompt := c.fs.String("prompt", "", "first message; - reads stdin")
		model := c.fs.String("model", "", "the conversation's model, picked before the first message (default: Kiro's)")
		fromFlag := addFromFlag(c)
		var from string
		return cliRun("kiro new", c, args, stdout, stderr, func(rest []string) (string, any, error) {
			if err := noArgs(rest); err != nil {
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
			return "kiro.conversation.new", req, nil
		}, func(w io.Writer, res json.RawMessage) {
			var r struct {
				Conversation string `json:"conversation"`
			}
			_ = json.Unmarshal(res, &r)
			fmt.Fprintf(w, "ok: new conversation %s, shown in Kiro\n", printable(r.Conversation))
			printOriginHint(w, from, "kiro", r.Conversation)
		})
	case "stop":
		conv := c.fs.String("conversation", "", "conversation id (see tether kiro list)")
		return cliRun("kiro stop", c, args, stdout, stderr, func(rest []string) (string, any, error) {
			if *conv == "" {
				return "", nil, errors.New("--conversation required")
			}
			return "kiro.conversation.interrupt", map[string]any{"id": *conv}, noArgs(rest)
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
	case "answer":
		conv := c.fs.String("conversation", "", "conversation id")
		request := c.fs.String("request", "", "the request's tool call id (see tether kiro read)")
		option := c.fs.String("option", "", "for an approval request: the option id to pick")
		text := c.fs.String("text", "", "for a question: the answer; - reads stdin")
		dismiss := c.fs.Bool("dismiss", false, "for a question: dismiss it")
		token := addTokenFlag(c)
		return cliRun("kiro answer", c, args, stdout, stderr, func(rest []string) (string, any, error) {
			if err := noArgs(rest); err != nil {
				return "", nil, err
			}
			if *conv == "" || *request == "" {
				return "", nil, errors.New("--conversation and --request required")
			}
			n := 0
			for _, set := range []bool{*option != "", *text != "", *dismiss} {
				if set {
					n++
				}
			}
			if n != 1 {
				return "", nil, errors.New("give one of --option, --text or --dismiss")
			}
			a := map[string]any{"id": *conv, "tool_call_id": *request}
			switch {
			case *option != "":
				a["option_id"] = *option
			case *dismiss:
				a["dismiss"] = true
			default:
				answer, err := textArg([]string{*text}, stdin)
				if err != nil {
					return "", nil, err
				}
				a["answer"] = answer
			}
			tagAnswer(c, a, *token)
			return "kiro.interaction.respond", a, nil
		}, func(w io.Writer, res json.RawMessage) {
			var r struct {
				Answered bool `json:"answered"`
			}
			_ = json.Unmarshal(res, &r)
			if r.Answered {
				fmt.Fprintln(w, "answered")
			} else {
				fmt.Fprintln(w, "already answered (in Kiro, or it expired)")
			}
		})
	}
	fmt.Fprintf(stderr, "tether kiro: unknown verb %q\n\n%s", verb, kiroUsage)
	return 2
}

func printKiroModels(w io.Writer, res json.RawMessage) {
	var r struct {
		Models []struct {
			ID      string `json:"id"`
			Display string `json:"display"`
		} `json:"models"`
		Current *struct {
			ModelID string `json:"model_id"`
		} `json:"current"`
	}
	_ = json.Unmarshal(res, &r)
	if r.Current != nil {
		fmt.Fprintf(w, "this conversation: %s\n", printable(r.Current.ModelID))
	}
	if len(r.Models) == 0 {
		fmt.Fprintln(w, "no models: this Kiro offers no choice of model")
		return
	}
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "MODEL\tNAME")
	for _, m := range r.Models {
		fmt.Fprintf(tw, "%s\t%s\n", printable(m.ID), printable(clip(oneLine(m.Display), 40)))
	}
	tw.Flush()
}

// kiroBridge installs, removes or checks tether's bridge extension in Kiro
// on this computer, through Kiro's own command line.
func kiroBridge(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, kiroUsage)
		return 2
	}
	verb := args[0]
	fs := flag.NewFlagSet("kiro bridge "+verb, flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgFlag := fs.String("config", "", "path of node.toml")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "tether kiro bridge: unexpected argument %q\n", fs.Arg(0))
		return 2
	}
	cfg, path, missing, err := loadConfig(*cfgFlag)
	if err == nil && missing {
		err = fmt.Errorf("no node.toml at %s (tether init first)", path)
	}
	if err != nil {
		fmt.Fprintf(stderr, "tether kiro bridge: %v\n", err)
		return 1
	}
	p := kiro.Discover(cfg.Kiro.Home, cfg.Kiro.Executable)
	ctx := context.Background()
	keyPath := cfg.KiroBridgeKeyPath()
	switch verb {
	case "install":
		if err := installKiroBridge(ctx, p, cfg, keyPath); err != nil {
			fmt.Fprintf(stderr, "tether kiro bridge install: %v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "installed %s %s in Kiro; reload the Kiro windows (or restart Kiro) to start it\n", kiro.BridgeID, kiro.BridgeVersion())
		return 0
	case "uninstall":
		if err := p.UninstallBridge(ctx); err != nil {
			fmt.Fprintf(stderr, "tether kiro bridge uninstall: %v\n", err)
			return 1
		}
		_ = os.Remove(keyPath)
		fmt.Fprintln(stdout, "removed tether's bridge from Kiro; reload the Kiro windows to stop it")
		return 0
	case "status":
		installed, err := p.BridgeInstalled(ctx)
		if err != nil {
			fmt.Fprintf(stderr, "tether kiro bridge status: %v\n", err)
			return 1
		}
		_, kerr := config.ReadKeyFile(keyPath)
		yes := map[bool]string{true: "yes", false: "no"}
		fmt.Fprintf(stdout, "installed   %s\nkey         %s (%s)\n", yes[installed], yes[kerr == nil], keyPath)
		if !installed || kerr != nil {
			return 1
		}
		return 0
	}
	fmt.Fprintf(stderr, "tether kiro bridge: unknown verb %q\n\n%s", verb, kiroUsage)
	return 2
}

// installKiroBridge keeps the bridge key (making one when there is none),
// packages the bridge for this node's loopback entry and installs it. The
// package names the key file; the key stays out of it.
func installKiroBridge(ctx context.Context, p kiro.Paths, cfg config.Node, keyPath string) error {
	// the bridge connects only to these two hosts
	if host, _, err := net.SplitHostPort(cfg.Listen.Local); err != nil || (host != "127.0.0.1" && host != "::1") {
		return fmt.Errorf("listen.local %q must be 127.0.0.1 or [::1] with a port", cfg.Listen.Local)
	}
	if _, err := config.ReadKeyFile(keyPath); err == nil {
		if runtime.GOOS != "windows" {
			if err := os.Chmod(keyPath, 0o600); err != nil {
				return err
			}
		}
	} else {
		key := make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(keyPath), 0o700); err != nil {
			return err
		}
		if err := fsutil.WriteFileAtomic(keyPath, []byte(hex.EncodeToString(key)+"\n"), 0o600); err != nil {
			return fmt.Errorf("bridge key not written, nothing installed: %w", err)
		}
	}
	abs, err := filepath.Abs(keyPath)
	if err != nil {
		return err
	}
	vsix, err := kiro.BridgeVSIX(kiro.BridgeConfig{URL: "ws://" + cfg.Listen.Local + "/kiro-bridge", KeyFile: abs})
	if err != nil {
		return err
	}
	f, err := os.CreateTemp("", "tether-kiro-bridge-*.vsix")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, werr := f.Write(vsix)
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		return werr
	}
	return p.InstallBridge(ctx, f.Name())
}
