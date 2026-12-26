package main

// CLI verbs: status, list, new, send, continue, queue, read, pair, devices.
// They call the local node over POST /local/rpc with the loopback token, the
// same entry hooks use; no signature, every slice-1 action plus the
// local-only ones (pair.issue, pair.wait, devices.list, devices.revoke).
// With --node URL or $TETHER_NODE, or through a relay with --relay /
// --node-id ($TETHER_RELAY, $TETHER_NODE_ID), the verbs that are not
// local-only run on the node of another computer instead (remote.go,
// internal/client).

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"
	"time"
	"unicode/utf8"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/client"
	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/identity"
	"github.com/Miks221/tether-public/internal/plugin"
	"github.com/Miks221/tether-public/internal/protocol"
	"github.com/Miks221/tether-public/internal/shortcode"
)

// cliTimeout covers the slowest action: a new chat that first opens the
// workspace in Cursor and waits for its window.
const cliTimeout = 90 * time.Second

const maxCLIText = 64 << 10

// maxAnswer bounds one answer from a node, local or remote.
const maxAnswer = client.MaxAnswer

var cliTransport = &http.Transport{Proxy: nil}

var errNodeDown = errors.New("node is not running (start it with `tether daemon` or `tether node`)")

// callNode runs one action on the local node.
func callNode(cfg config.Node, action string, args any) (json.RawMessage, error) {
	return callNodeWithin(cfg, action, args, cliTimeout)
}

// callNodeWithin is callNode for an action that may take up to timeout.
func callNodeWithin(cfg config.Node, action string, args any, timeout time.Duration) (json.RawMessage, error) {
	cliHTTP := &http.Client{Timeout: timeout, Transport: cliTransport}
	tok, err := os.ReadFile(cfg.LocalTokenPath())
	if err != nil || strings.TrimSpace(string(tok)) == "" {
		return nil, errNodeDown
	}
	if args == nil {
		args = map[string]any{}
	}
	body, err := json.Marshal(map[string]any{"action": action, "args": args})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequest(http.MethodPost, "http://"+cfg.Listen.Local+"/local/rpc", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(tok)))
	req.Header.Set("Content-Type", "application/json")
	resp, err := cliHTTP.Do(req)
	if err != nil {
		var ue interface{ Timeout() bool }
		if errors.As(err, &ue) && ue.Timeout() {
			return nil, fmt.Errorf("node did not answer within %s", timeout)
		}
		return nil, errNodeDown
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, errors.New("node refused the local token (is another node running with this config?)")
	}
	var out struct {
		OK     bool            `json:"ok"`
		Result json.RawMessage `json:"result"`
		Error  *protocol.Error `json:"error"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxAnswer)).Decode(&out); err != nil {
		return nil, fmt.Errorf("unreadable answer from node (HTTP %d)", resp.StatusCode)
	}
	if !out.OK {
		if out.Error == nil {
			out.Error = &protocol.Error{Code: protocol.CodeInternal}
		}
		return nil, out.Error
	}
	return out.Result, nil
}

// localNode and localNodeWithin are the local-node calls the CLI makes.
// Tests of `tether setup` replace them so a run never dials a real node.
var localNode = callNode
var localNodeWithin = callNodeWithin

// cliCommon holds the flags every verb takes.
type cliCommon struct {
	fs        *flag.FlagSet
	cfg       *string
	asJSON    *bool
	node      *string
	relay     *string
	nodeID    *string
	localOnly string    // why --node, --relay and --node-id are refused; "" when the verb can run remotely
	noWait    *bool     // pairing and a managed action that needs the owner's approval
	args      *[]string // what cliRun parsed, for messageArg
	// before may replace the action once the node call exists. A cliUsage
	// error is a usage problem (exit 2). Any other error exits 1.
	before func(call func(string, any) (json.RawMessage, error), action string, args any) (string, any, error)
}

// cliUsage is a problem with the arguments, printed as its text.
type cliUsage string

func (e cliUsage) Error() string { return string(e) }

const (
	relayEnv  = "TETHER_RELAY"
	nodeIDEnv = "TETHER_NODE_ID"
)

const nodeFlagHelp = "run on the node of another computer at this URL (https://host:port, or http://host:port to a tailnet address), " +
	"over its tailnet entry with this device's identity; default $TETHER_NODE"

func newCLIFlags(verb string, stderr io.Writer) cliCommon {
	return cliFlags(verb, nodeFlagHelp, stderr)
}

// newLocalCLIFlags is newCLIFlags for a verb the node serves to its own
// computer only: --node and $TETHER_NODE are refused, saying why.
func newLocalCLIFlags(verb, why string, stderr io.Writer) cliCommon {
	c := cliFlags(verb, "not accepted: "+why, stderr)
	c.localOnly = why
	return c
}

func cliFlags(verb, nodeHelp string, stderr io.Writer) cliCommon {
	fs := flag.NewFlagSet(verb, flag.ContinueOnError)
	fs.SetOutput(stderr)
	c := cliCommon{
		fs:     fs,
		cfg:    fs.String("config", "", "path of node.toml"),
		asJSON: fs.Bool("json", false, "print the node's answer as JSON"),
		node:   fs.String("node", "", nodeHelp),
		relay: fs.String("relay", "", "run on a node through this relay (https://<relay host>), end to end with the node's key "+
			"that tether pair --link recorded; default $TETHER_RELAY"),
		nodeID: fs.String("node-id", "", "the node to reach through its relay, by id (needed when several are paired there); default $TETHER_NODE_ID"),
	}
	c.noWait = fs.Bool("no-wait", false, "return as soon as the node answers: do not wait for a pairing or for the owner to approve a sensitive change")
	c.args = new([]string)
	return c
}

// remoteTarget is the node a verb runs on: the node on this computer when
// it names none. The flags win over the environment as a whole.
type remoteTarget struct {
	node    string // --node / $TETHER_NODE: a tailnet entry
	relay   string // --relay / $TETHER_RELAY
	nodeID  string // --node-id / $TETHER_NODE_ID
	fromEnv bool
}

func (t remoteTarget) remote() bool { return t.node != "" || t.viaRelay() }

func (t remoteTarget) viaRelay() bool { return t.relay != "" || t.nodeID != "" }

// name is how the flag or variable for which ("node", "relay" or
// "node-id") reads in messages.
func (t remoteTarget) name(which string) string {
	if !t.fromEnv {
		return "--" + which
	}
	return map[string]string{"node": nodeEnv, "relay": relayEnv, "node-id": nodeIDEnv}[which]
}

// first is the first of node, relay and node-id that is set.
func (t remoteTarget) first() string {
	switch {
	case t.node != "":
		return "node"
	case t.relay != "":
		return "relay"
	}
	return "node-id"
}

func (c cliCommon) target() remoteTarget {
	t := remoteTarget{node: strings.TrimSpace(*c.node), relay: strings.TrimSpace(*c.relay), nodeID: strings.TrimSpace(*c.nodeID)}
	if t.remote() {
		return t
	}
	return remoteTarget{node: strings.TrimSpace(os.Getenv(nodeEnv)), relay: strings.TrimSpace(os.Getenv(relayEnv)),
		nodeID: strings.TrimSpace(os.Getenv(nodeIDEnv)), fromEnv: true}
}

// nodeURL parses the target's tailnet entry; nil means none.
func (c cliCommon) nodeURL() (*url.URL, error) {
	t := c.target()
	if t.node == "" {
		return nil, nil
	}
	u, err := client.ParseNodeURL(t.node)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", t.name("node"), err)
	}
	return u, nil
}

// relayTarget checks the target's relay and node id: the relay's host
// ("" for any) and the id ("" for the only node paired there).
func (c cliCommon) relayTarget() (host, id string, err error) {
	t := c.target()
	if t.node != "" && t.viaRelay() {
		return "", "", fmt.Errorf("give either %s (a tailnet entry) or %s / %s (through a relay), not both", t.name("node"), t.name("relay"), t.name("node-id"))
	}
	if t.relay != "" {
		if host, err = client.ParseRelayURL(t.relay); err != nil {
			return "", "", fmt.Errorf("%s: %w", t.name("relay"), err)
		}
	}
	if t.nodeID != "" && !client.ValidNodeID(t.nodeID) {
		return "", "", fmt.Errorf("%s must be a node id (dev_ and 24 characters)", t.name("node-id"))
	}
	return host, t.nodeID, nil
}

// refuseRemote reports a local-only verb that was given a remote node.
func (c cliCommon) refuseRemote(verb string, stderr io.Writer) bool {
	if c.localOnly == "" {
		return false
	}
	t := c.target()
	switch name := t.name(t.first()); {
	case !t.remote():
		return false
	case t.fromEnv:
		fmt.Fprintf(stderr, "tether %s: %s is set, but %s; unset %s to run it here\n", verb, name, c.localOnly, name)
	default:
		fmt.Fprintf(stderr, "tether %s: %s is not accepted: %s\n", verb, name, c.localOnly)
	}
	return true
}

// cliRun parses args, runs action and prints either the raw JSON or text.
func cliRun(verb string, c cliCommon, args []string, stdout, stderr io.Writer, build func(rest []string) (string, any, error), text func(io.Writer, json.RawMessage)) int {
	if c.args != nil {
		*c.args = args
	}
	if err := c.fs.Parse(args); err != nil {
		return 2
	}
	return cliExec(verb, c, stdout, stderr, build, text)
}

// cliExec is cliRun once the flags are parsed: the action runs on the node
// of this computer, or on the one --node / $TETHER_NODE names.
func cliExec(verb string, c cliCommon, stdout, stderr io.Writer, build func(rest []string) (string, any, error), text func(io.Writer, json.RawMessage)) int {
	if c.refuseRemote(verb, stderr) {
		return 2
	}
	action, actionArgs, err := build(c.fs.Args())
	if err != nil {
		fmt.Fprintf(stderr, "tether %s: %v\n", verb, err)
		return 2
	}
	if c.refuseRemote(verb, stderr) { // flags after an argument: devices revoke ID --node URL
		return 2
	}
	writeAgentHostNotice(stderr, action, actionArgs)
	relayHost, nodeID, err := c.relayTarget()
	if err != nil {
		fmt.Fprintf(stderr, "tether %s: %v\n", verb, err)
		return 2
	}
	base, err := c.nodeURL()
	if err != nil {
		fmt.Fprintf(stderr, "tether %s: %v\n", verb, err)
		return 2
	}
	cfg, _, _, err := loadConfig(*c.cfg)
	if err != nil {
		fmt.Fprintf(stderr, "tether %s: %v\n", verb, err)
		return 1
	}
	call := func(action string, args any) (json.RawMessage, error) {
		switch {
		case base != nil:
			return callRemote(cfg, base, action, args)
		case c.target().viaRelay():
			return callRelay(cfg, relayHost, nodeID, action, args)
		default:
			return localNode(cfg, action, args)
		}
	}
	if c.before != nil {
		action, actionArgs, err = c.before(call, action, actionArgs)
		if err != nil {
			fmt.Fprintf(stderr, "tether %s: %v\n", verb, err)
			var use cliUsage
			if errors.As(err, &use) {
				return 2
			}
			return 1
		}
	}
	res, err := callWithBridgeWait(action, func() (json.RawMessage, error) {
		return call(action, actionArgs)
	})
	if err != nil {
		writeApprovalNotice(stderr, err)
		fmt.Fprintf(stderr, "tether %s: %v\n", verb, err)
		return 1
	}
	res, err = waitApproval(c, cfg, stdout, stderr, res, func(id string, wait time.Duration) (json.RawMessage, error) {
		args := map[string]any{"id": id, "wait_ms": wait.Milliseconds()}
		if base != nil || c.target().viaRelay() {
			return call(actionApprovalGet, args)
		}
		return localNodeWithin(cfg, actionApprovalGet, args, wait+5*time.Second)
	})
	if err != nil {
		writeApprovalNotice(stderr, err)
		fmt.Fprintf(stderr, "tether %s: %v\n", verb, err)
		return 1
	}
	if p, ok := parsePending(res); ok {
		if *c.asJSON {
			printAnswer(stdout, res, true, text)
		} else {
			fmt.Fprintf(stdout, "pending_approval %s until %s\n", p.ID, time.UnixMilli(p.Expires).Format("15:04:05"))
		}
		return 0
	}
	printAnswer(stdout, res, *c.asJSON, text)
	if action == "cursor.reload" || action == "cursor.inspect" {
		return windowExitCode(res)
	}
	return 0
}

// callWithBridgeWait retries only a definitive pre-send rejection, up to 2 s.
// An unanswered request may already have sent and must never be retried here.
func callWithBridgeWait(action string, call func() (json.RawMessage, error)) (json.RawMessage, error) {
	deadline := time.Now().Add(2 * time.Second)
	for {
		res, err := call()
		var pe *protocol.Error
		if action != "conversation.send" || !errors.As(err, &pe) || pe.Code != protocol.CodeUnavailable || pe.Message != protocol.SendBridgeReconnecting || !time.Now().Before(deadline) {
			return res, err
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// printAnswer prints a node's answer: indented JSON with --json, else text.
func printAnswer(stdout io.Writer, res json.RawMessage, asJSON bool, text func(io.Writer, json.RawMessage)) {
	if asJSON {
		var pretty bytes.Buffer
		if json.Indent(&pretty, res, "", "  ") != nil {
			pretty.Reset()
			pretty.Write(res)
		}
		fmt.Fprintln(stdout, pretty.String())
		return
	}
	text(stdout, res)
}

func noArgs(action string, args any) func([]string) (string, any, error) {
	return func(rest []string) (string, any, error) {
		if len(rest) > 0 {
			return "", nil, fmt.Errorf("unexpected argument %q", rest[0])
		}
		return action, args, nil
	}
}

// textArg is the message: the remaining arguments joined by spaces, or
// stdin when the only argument is "-".
func textArg(rest []string, stdin io.Reader) (string, error) {
	var text string
	switch {
	case len(rest) == 1 && rest[0] == "-":
		raw, err := io.ReadAll(io.LimitReader(stdin, maxCLIText+1))
		if err != nil {
			return "", err
		}
		text = strings.TrimRight(string(raw), "\r\n")
	default:
		text = strings.Join(rest, " ")
	}
	return messageText(text)
}

func messageText(text string) (string, error) {
	if strings.TrimSpace(text) == "" {
		return "", errors.New("message text required (as arguments, or - to read stdin)")
	}
	if len(text) > maxCLIText || !utf8.ValidString(text) {
		return "", errors.New("message must be UTF-8 text of at most 64 KiB")
	}
	return text, nil
}

// messageArg is textArg for a verb whose message is the arguments left
// after its flags. flag stops at the first argument that is not an option,
// so one of the verb's own options written after the message would become
// text while the verb ran with that option's default (another config,
// another node); such an argument is refused. After a lone "--" every
// argument is text, "-" and option names included.
func messageArg(c cliCommon, rest []string, stdin io.Reader) (string, error) {
	head, tail := rest, []string(nil)
	dashed := c.endedByDashes(len(rest))
	if dashed {
		head, tail = nil, rest
	} else if i := slices.Index(rest, "--"); i >= 0 {
		head, tail, dashed = rest[:i], rest[i+1:], true
	}
	for _, a := range head {
		if name, ok := verbOption(c.fs, a); ok {
			return "", fmt.Errorf("option %s must come before the message (or read the message from stdin with -; after a lone -- every word is message text)", name)
		}
	}
	if !dashed {
		return textArg(rest, stdin)
	}
	return messageText(strings.Join(append(slices.Clone(head), tail...), " "))
}

// verbOption is the option of fs that a reads as (-name, --name, -name=v,
// --name=v).
func verbOption(fs *flag.FlagSet, a string) (string, bool) {
	if len(a) < 2 || a[0] != '-' || a == "--" {
		return "", false
	}
	name := a[1:]
	if name[0] == '-' {
		name = name[1:]
	}
	name, _, _ = strings.Cut(name, "=")
	if name == "" || fs.Lookup(name) == nil {
		return "", false
	}
	return "--" + name, true
}

// endedByDashes reports whether parsing the verb's arguments stopped at a
// lone "--" just before the last n of them; flag drops that "--" from
// Args. It replays flag's own scan, so it is only meaningful after a
// successful Parse of the arguments cliRun recorded.
func (c cliCommon) endedByDashes(n int) bool {
	if c.args == nil {
		return false
	}
	raw := *c.args
	for i := 0; i < len(raw); {
		a := raw[i]
		if a == "--" {
			return len(raw)-i-1 == n
		}
		if len(a) < 2 || a[0] != '-' {
			return false
		}
		name := a[1:]
		if name[0] == '-' {
			name = name[1:]
		}
		if strings.Contains(name, "=") {
			i++
			continue
		}
		f := c.fs.Lookup(name)
		if f == nil {
			return false
		}
		if b, ok := f.Value.(interface{ IsBoolFlag() bool }); ok && b.IsBoolFlag() {
			i++
		} else {
			i += 2
		}
	}
	return false
}

func cmdStatus(args []string, stdout, stderr io.Writer) int {
	c := newCLIFlags("status", stderr)
	return cliRun("status", c, args, stdout, stderr, noArgs("cursor.status", nil), func(w io.Writer, res json.RawMessage) {
		var st struct {
			Running            bool   `json:"running"`
			PID                int    `json:"pid"`
			Version            string `json:"version"`
			DebugPort          int    `json:"debug_port"`
			BridgeConnected    bool   `json:"bridge_connected"`
			Generating         bool   `json:"generating"`
			ActiveConversation string `json:"active_conversation"`
			ActiveSource       string `json:"active_conversation_source"`
			Adapter            struct {
				Version string `json:"version"`
			} `json:"adapter"`
			Relay relayStatus `json:"relay"`
			Hold  *struct {
				Held   bool      `json:"held"`
				Until  time.Time `json:"until"`
				Reason string    `json:"reason"`
			} `json:"hold"`
		}
		_ = json.Unmarshal(res, &st)
		tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
		cursor := "not running"
		if st.Running {
			cursor = fmt.Sprintf("running, pid %d", st.PID)
		}
		if st.Version != "" {
			cursor += ", version " + st.Version
		}
		fmt.Fprintf(tw, "cursor\t%s\n", cursor)
		if st.Hold != nil && st.Hold.Held {
			fmt.Fprintf(tw, "hold\t%s until %s (the node starts no Cursor and reads no state.vscdb)\n", st.Hold.Reason, st.Hold.Until.Local().Format("15:04:05"))
		}
		fmt.Fprintf(tw, "bridge\t%s\n", map[bool]string{true: "connected", false: "not connected"}[st.BridgeConnected])
		if st.Relay.Configured {
			fmt.Fprintf(tw, "relay\t%s\n", st.Relay)
		}
		if st.Adapter.Version != "" {
			fmt.Fprintf(tw, "adapter\t%s\n", st.Adapter.Version)
		}
		active := "none"
		if st.ActiveConversation != "" {
			active = st.ActiveConversation + " (" + st.ActiveSource + ")"
		}
		fmt.Fprintf(tw, "active\t%s\n", active)
		fmt.Fprintf(tw, "generating\t%s\n", map[bool]string{true: "yes", false: "no"}[st.Generating])
		tw.Flush()
	})
}

// relayStatus is cursor.status's relay, for `tether status`.
type relayStatus struct {
	Configured bool   `json:"configured"`
	Connected  bool   `json:"connected"`
	LastError  string `json:"last_error"`
}

func (r relayStatus) String() string {
	switch {
	case r.Connected:
		return "connected"
	case r.LastError != "":
		return "not connected: " + r.LastError
	}
	return "not connected"
}

func cmdList(args []string, stdout, stderr io.Writer) int {
	c := newCLIFlags("list", stderr)
	limit := c.fs.Int("limit", 20, "number of conversations")
	workspace := c.fs.String("workspace", "", "only conversations of this workspace")
	build := func(rest []string) (string, any, error) {
		if len(rest) > 0 {
			return "", nil, fmt.Errorf("unexpected argument %q", rest[0])
		}
		a := map[string]any{"limit": *limit}
		if *workspace != "" {
			a["workspace"] = *workspace
		}
		return "conversations.list", a, nil
	}
	return cliRun("list", c, args, stdout, stderr, build, printListText)
}

// printListText prints conversations.list. A workspace walk that hits the
// page cap is an object with the rows already read and truncated set; a
// list that finished is a bare array. --json prints the body as returned.
func printListText(w io.Writer, res json.RawMessage) {
	type row struct {
		ID         string `json:"id"`
		Title      string `json:"title"`
		Workspace  string `json:"workspace"`
		UpdatedAt  int64  `json:"updated_at"`
		Status     string `json:"status"`
		Generating bool   `json:"generating"`
	}
	var list []row
	truncated := false
	if json.Unmarshal(res, &list) != nil {
		var wrapped struct {
			Conversations []row `json:"conversations"`
			Truncated     bool  `json:"truncated"`
		}
		if json.Unmarshal(res, &wrapped) != nil {
			fmt.Fprintln(w, "no conversations")
			return
		}
		list, truncated = wrapped.Conversations, wrapped.Truncated
	}
	if len(list) == 0 && !truncated {
		fmt.Fprintln(w, "no conversations")
		return
	}
	if len(list) > 0 {
		tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "UPDATED\tSTATUS\tID\tTITLE\tWORKSPACE")
		for _, cv := range list {
			status := cv.Status
			if cv.Generating {
				status = "generating"
			}
			ws := ""
			if cv.Workspace != "" {
				ws = printable(pathBase(cv.Workspace))
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", time.UnixMilli(cv.UpdatedAt).Format("2006-01-02 15:04"), status, cv.ID, printable(clip(oneLine(cv.Title), 60)), ws)
		}
		tw.Flush()
	}
	if truncated {
		fmt.Fprintln(w, "stopped before the old library was fully read")
	}
}

// openVerb runs cursor.open, codex.open or kiro.open with the folder in
// rest: made absolute on this computer, passed as typed to a remote node;
// none = that node's [workspace] default.
func openVerb(verb, action, app string, c cliCommon, args []string, stdout, stderr io.Writer) int {
	return cliRun(verb, c, args, stdout, stderr, func(rest []string) (string, any, error) {
		if len(rest) > 1 {
			return "", nil, fmt.Errorf("unexpected argument %q (one folder at most)", rest[1])
		}
		a := map[string]any{}
		if len(rest) == 1 {
			dir := rest[0]
			if !c.target().remote() {
				var err error
				if dir, err = filepath.Abs(dir); err != nil {
					return "", nil, err
				}
			}
			a["path"] = dir
		}
		return action, a, nil
	}, func(w io.Writer, res json.RawMessage) {
		var r struct {
			Path string `json:"path"`
		}
		_ = json.Unmarshal(res, &r)
		fmt.Fprintf(w, "ok: opened %s in %s\n", printable(r.Path), app)
	})
}

func cmdOpen(args []string, stdout, stderr io.Writer) int {
	return openVerb("open", "cursor.open", "Cursor (a new agent there)", newCLIFlags("open", stderr), args, stdout, stderr)
}

func cmdNew(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	c := newCLIFlags("new", stderr)
	workspace := c.fs.String("workspace", "", "folder to open the chat in (absolute path; with --node, on the node's computer)")
	prompt := c.fs.String("prompt", "", "first message; - reads stdin")
	model := c.fs.String("model", "", "model of the new chat, an id from `tether models` (needs a Cursor agent window)")
	effort := c.fs.String("effort", "", "the new chat's reasoning effort, a value that model lists (needs --model)")
	fromFlag := addFromFlag(c)
	var from string
	build := func(rest []string) (string, any, error) {
		if len(rest) > 0 {
			return "", nil, fmt.Errorf("unexpected argument %q (put the text in --prompt)", rest[0])
		}
		text, err := textArg([]string{*prompt}, stdin)
		if err != nil {
			return "", nil, err
		}
		if from, err = originArg(c, *fromFlag); err != nil {
			return "", nil, err
		}
		a := map[string]any{"prompt": text}
		if from != "" {
			a["from"] = from
		}
		if *model != "" {
			a["model"] = *model
		}
		if e := strings.TrimSpace(*effort); e != "" {
			if *model == "" {
				return "", nil, fmt.Errorf("--effort needs --model")
			}
			a["effort"] = e
		}
		if *workspace != "" {
			ws := *workspace
			if !c.target().remote() {
				// a path on this computer; a remote node gets the path as typed
				if ws, err = filepath.Abs(ws); err != nil {
					return "", nil, err
				}
			}
			a["workspace"] = ws
		}
		return "conversation.new", a, nil
	}
	return cliRun("new", c, args, stdout, stderr, build, func(w io.Writer, res json.RawMessage) {
		var r struct {
			Conversation      string `json:"conversation"`
			NeedsConfirmation bool   `json:"needs_confirmation"`
		}
		_ = json.Unmarshal(res, &r)
		switch {
		case r.Conversation != "":
			fmt.Fprintf(w, "ok: new conversation %s, prompt sent\n", r.Conversation)
			printOriginHint(w, from, "cursor", r.Conversation)
		case r.NeedsConfirmation:
			fmt.Fprintln(w, "ok: Cursor shows its new-chat confirmation with the prompt filled in")
		default:
			fmt.Fprintln(w, "ok: new conversation opened")
		}
	})
}

// printQueued describes a send answer that queued the message (Codex, Kiro,
// DSH); false when it went out instead.
func printQueued(w io.Writer, res json.RawMessage) bool {
	var r struct {
		Queued   bool   `json:"queued"`
		Native   bool   `json:"codex_queue"`
		Writer   bool   `json:"waiting_for_writer"`
		ItemID   string `json:"item_id"`
		Position int    `json:"position"`
	}
	if json.Unmarshal(res, &r) != nil || !r.Queued {
		return false
	}
	if r.Native {
		fmt.Fprintf(w, "queued by Codex (item %s); turn not confirmed yet\n", printable(r.ItemID))
		return true
	}
	if r.Writer {
		fmt.Fprintf(w, "queued in tether at position %d (item %s); waiting for the desktop to release this conversation\n", r.Position, printable(r.ItemID))
		return true
	}
	fmt.Fprintf(w, "queued at position %d (item %s); it is sent when the current turn ends (tether queue list --conversation ID)\n", r.Position, printable(r.ItemID))
	return true
}

// printSend describes a conversation.send / agent.continue answer.
func printSend(w io.Writer, res json.RawMessage) {
	var r struct {
		Action   string `json:"action"`
		How      string `json:"how"`
		Fallback string `json:"fallback"`
		Sent     bool   `json:"sent"`
		Queued   bool   `json:"queued"`
		ItemID   string `json:"item_id"`
		Position int    `json:"position"`
	}
	_ = json.Unmarshal(res, &r)
	switch {
	case r.Action == "resume":
		fmt.Fprintln(w, "resumed: pressed Resume on the error card")
	case r.Fallback == "steer" && r.How == "stop":
		fmt.Fprintf(w, "steer unavailable; stopped the turn, item %s goes next\n", r.ItemID)
	case r.Fallback == "steer" && r.Queued:
		fmt.Fprintf(w, "steer unavailable; queued at position %d (item %s)\n", r.Position, r.ItemID)
	case r.How == "steer":
		fmt.Fprintln(w, "steered")
	case r.How == "stop" && r.Queued:
		fmt.Fprintf(w, "stopped the turn; item %s goes next\n", r.ItemID)
	case r.Queued:
		fmt.Fprintf(w, "queued at position %d (item %s); it is sent when the current turn ends\n", r.Position, r.ItemID)
	case r.Sent:
		fmt.Fprintln(w, "sent")
	default:
		fmt.Fprintln(w, "done")
	}
}

func cmdSend(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	c := newCLIFlags("send", stderr)
	conv := c.fs.String("conversation", "", "conversation id (default: the one in front)")
	model := c.fs.String("model", "", "model of this turn and the ones after, an id from `tether models`")
	effort := c.fs.String("effort", "", "the reasoning effort of this turn and the ones after, a value that model lists (needs --model)")
	noShort := c.fs.Bool("no-shortcode", false, "send the text as typed, even when it starts with a model shortcode")
	item := c.fs.String("item", "", "send this queued item now")
	steer := c.fs.Bool("steer", false, "insert that queued item into the running Molten turn")
	var body string
	build := func(rest []string) (string, any, error) {
		if *item != "" {
			if len(rest) > 0 || *model != "" || strings.TrimSpace(*effort) != "" {
				return "", nil, errors.New("--item sends a queued row; it does not take text, --model or --effort")
			}
			a := map[string]any{"id": *conv, "item_id": *item, "now": true}
			if *steer {
				a["steer"] = true
			}
			return "conversation.send", a, nil
		}
		if *steer {
			return "", nil, errors.New("--steer needs --item")
		}
		text, err := messageArg(c, rest, stdin)
		if err != nil {
			return "", nil, err
		}
		body = text
		a := map[string]any{"id": *conv, "text": text}
		if *model != "" {
			a["model"] = *model
		}
		if e := strings.TrimSpace(*effort); e != "" {
			if *model == "" {
				return "", nil, fmt.Errorf("--effort needs --model")
			}
			a["effort"] = e
		}
		return "conversation.send", a, nil
	}
	c.before = func(call func(string, any) (json.RawMessage, error), action string, args any) (string, any, error) {
		return applySendShortcode(call, action, args, body, *conv, *model, *effort, *noShort)
	}
	return cliRun("send", c, args, stdout, stderr, build, printSend)
}

// applySendShortcode strips a leading shortcode and names its model, once
// cursor.models on that node has the family and version. A word that is
// not a code, or a code the catalog does not offer, is sent unchanged and
// does not ask for the catalog. --no-shortcode sends the text as typed.
// --model already names the choice, so a code in the text is refused
// rather than sent as one and resolved as the other.
func applySendShortcode(call func(string, any) (json.RawMessage, error), action string, args any, text, conv, model, effort string, noShort bool) (string, any, error) {
	if noShort {
		return action, args, nil
	}
	if _, ok := shortcode.Parse(text); !ok {
		return action, args, nil
	}
	if model != "" || strings.TrimSpace(effort) != "" {
		return "", nil, cliUsage("a shortcode and --model both name a model; pass one, or --no-shortcode to send the text as typed")
	}
	raw, err := call("cursor.models", map[string]any{"id": conv})
	if err != nil {
		return "", nil, err
	}
	var listed struct {
		Models []shortcode.Model `json:"models"`
	}
	if err := json.Unmarshal(raw, &listed); err != nil {
		return "", nil, fmt.Errorf("cursor.models: %w", err)
	}
	res := shortcode.Resolve(text, listed.Models)
	if !res.Applies {
		return action, args, nil
	}
	m, ok := args.(map[string]any)
	if !ok {
		return action, args, nil
	}
	m["text"] = res.Text
	ch, _ := res.Choice()
	if ch.Model != "" {
		m["model"] = ch.Model
	}
	if ch.Effort != "" {
		m["effort"] = ch.Effort
	}
	if ch.Fast != nil {
		m["fast"] = *ch.Fast
	}
	return action, m, nil
}

func cmdContinue(args []string, stdout, stderr io.Writer) int {
	c := newCLIFlags("continue", stderr)
	conv := c.fs.String("conversation", "", "conversation id (default: the one in front)")
	model := c.fs.String("model", "", "model of this turn and the ones after, an id from `tether models`")
	effort := c.fs.String("effort", "", "the reasoning effort of this turn and the ones after, a value that model lists (needs --model)")
	build := func(rest []string) (string, any, error) {
		if len(rest) > 0 {
			return "", nil, fmt.Errorf("unexpected argument %q", rest[0])
		}
		a := map[string]any{"id": *conv}
		if *model != "" {
			a["model"] = *model
		}
		if e := strings.TrimSpace(*effort); e != "" {
			if *model == "" {
				return "", nil, fmt.Errorf("--effort needs --model")
			}
			a["effort"] = e
		}
		return "agent.continue", a, nil
	}
	return cliRun("continue", c, args, stdout, stderr, build, printSend)
}

// cmdAsk shows the questions a Cursor agent waits on in a conversation
// (Plan mode's form), or answers or skips one.
func cmdAsk(args []string, stdout, stderr io.Writer) int {
	c := newCLIFlags("ask", stderr)
	conv := c.fs.String("conversation", "", "conversation id (required)")
	call := c.fs.String("tool-call", "", "the question's tool call id, as listed; with --pick/--other/--skip it answers")
	skip := c.fs.Bool("skip", false, "skip the question")
	token := addTokenFlag(c)
	answers := map[string][]string{}
	other := map[string]string{}
	c.fs.Func("pick", "QUESTION=OPTION[,OPTION] picks options (repeat per question)", func(v string) error {
		q, opts, ok := strings.Cut(v, "=")
		if !ok || q == "" || opts == "" {
			return fmt.Errorf("want QUESTION=OPTION[,OPTION]")
		}
		answers[q] = append(answers[q], strings.Split(opts, ",")...)
		return nil
	})
	c.fs.Func("other", "QUESTION=TEXT answers with your own text (Other)", func(v string) error {
		q, text, ok := strings.Cut(v, "=")
		if !ok || q == "" || strings.TrimSpace(text) == "" {
			return fmt.Errorf("want QUESTION=TEXT")
		}
		other[q] = text
		return nil
	})
	answering := func() bool { return *skip || len(answers) > 0 || len(other) > 0 }
	build := func(rest []string) (string, any, error) {
		if len(rest) > 0 {
			return "", nil, fmt.Errorf("unexpected argument %q", rest[0])
		}
		if *conv == "" {
			return "", nil, fmt.Errorf("--conversation required")
		}
		if !answering() {
			return "conversation.read", map[string]any{"id": *conv, "limit": 1}, nil
		}
		if *call == "" {
			return "", nil, fmt.Errorf("--tool-call required to answer (see tether ask --conversation %s)", *conv)
		}
		a := map[string]any{"id": *conv, "tool_call_id": *call, "answers": answers, "other": other}
		if *skip {
			a = map[string]any{"id": *conv, "tool_call_id": *call, "skip": true}
		}
		tagAnswer(c, a, *token)
		return "cursor.ask.respond", a, nil
	}
	return cliRun("ask", c, args, stdout, stderr, build, func(w io.Writer, res json.RawMessage) {
		if answering() {
			if *skip {
				fmt.Fprintln(w, "skipped")
			} else {
				fmt.Fprintln(w, "answered")
			}
			return
		}
		var page struct {
			Asks []struct {
				ToolCallID string `json:"tool_call_id"`
				Title      string `json:"title"`
				Truncated  bool   `json:"truncated"`
				Questions  []struct {
					ID            string `json:"id"`
					Prompt        string `json:"prompt"`
					AllowMultiple bool   `json:"allow_multiple"`
					Options       []struct {
						ID    string `json:"id"`
						Label string `json:"label"`
					} `json:"options"`
				} `json:"questions"`
			} `json:"asks"`
		}
		_ = json.Unmarshal(res, &page)
		if len(page.Asks) == 0 {
			fmt.Fprintln(w, "no question waiting")
			return
		}
		for _, a := range page.Asks {
			fmt.Fprintf(w, "tool call %s", printable(a.ToolCallID))
			if a.Title != "" {
				fmt.Fprintf(w, ": %s", printable(a.Title))
			}
			fmt.Fprintln(w)
			for _, q := range a.Questions {
				kind := "one of"
				if q.AllowMultiple {
					kind = "any of"
				}
				fmt.Fprintf(w, "  %s (%s) %s\n", printable(q.ID), kind, printable(q.Prompt))
				for _, o := range q.Options {
					fmt.Fprintf(w, "    %s  %s\n", printable(o.ID), printable(o.Label))
				}
			}
			if a.Truncated {
				fmt.Fprintln(w, "  (cut short; see the rest in Cursor)")
			}
		}
	})
}

// cmdModels lists the models of a conversation's picker (cursor.models) or,
// with --set, picks one (cursor.model.select).
func cmdModels(args []string, stdout, stderr io.Writer) int {
	c := newCLIFlags("models", stderr)
	conv := c.fs.String("conversation", "", "conversation id (default: the one in front)")
	set := c.fs.String("set", "", "pick this model, an id from the list (--set default picks Auto); a classic Cursor window also makes it the default for new chats")
	effort := c.fs.String("effort", "", "with --set, that model's reasoning effort, a value it lists (a classic window has none)")
	build := func(rest []string) (string, any, error) {
		if len(rest) > 0 {
			return "", nil, fmt.Errorf("unexpected argument %q", rest[0])
		}
		if e := strings.TrimSpace(*effort); e != "" && *set == "" {
			return "", nil, fmt.Errorf("--effort needs --set")
		}
		if *set != "" {
			a := map[string]any{"id": *conv, "model_id": *set}
			if e := strings.TrimSpace(*effort); e != "" {
				a["effort"] = e
			}
			return "cursor.model.select", a, nil
		}
		return "cursor.models", map[string]any{"id": *conv}, nil
	}
	return cliRun("models", c, args, stdout, stderr, build, func(w io.Writer, res json.RawMessage) {
		if *set != "" {
			var r struct {
				Conversation string `json:"conversation"`
				ModelID      string `json:"model_id"`
			}
			_ = json.Unmarshal(res, &r)
			if r.Conversation == "" {
				r.Conversation = "前台对话"
			}
			fmt.Fprintf(w, "%s now uses %s\n", printable(r.Conversation), printable(r.ModelID))
			return
		}
		var l struct {
			Conversation string `json:"conversation"`
			Current      struct {
				ModelID string `json:"model_id"`
				MaxMode bool   `json:"max_mode"`
				Effort  string `json:"effort"`
			} `json:"current"`
			Models []struct {
				ID                string   `json:"id"`
				Display           string   `json:"display"`
				MaxOnly           bool     `json:"max_only"`
				NeedsConfirmation bool     `json:"needs_confirmation"`
				Efforts           []string `json:"efforts"`
				DefaultEffort     string   `json:"default_effort"`
			} `json:"models"`
		}
		_ = json.Unmarshal(res, &l)
		fmt.Fprintf(w, "conversation %s\n", printable(l.Conversation))
		tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
		auto := " "
		if l.Current.ModelID == "default" {
			auto = "*"
		}
		fmt.Fprintf(tw, "%s\tdefault\tAuto\t\n", auto)
		for _, m := range l.Models {
			if m.ID == "default" {
				continue
			}
			mark, note := " ", ""
			if m.ID == l.Current.ModelID {
				mark = "*"
			}
			switch {
			case m.MaxOnly:
				note = "Max only (pick it in Cursor)"
			case m.NeedsConfirmation:
				note = "asks for a confirmation (pick it in Cursor)"
			}
			if note == "" && len(m.Efforts) > 0 {
				shown := make([]string, len(m.Efforts))
				for i, e := range m.Efforts {
					if e == m.DefaultEffort {
						e += "*"
					}
					shown[i] = e
				}
				note = strings.Join(shown, " ")
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", mark, printable(m.ID), printable(m.Display), note)
		}
		tw.Flush()
		if l.Current.Effort != "" {
			fmt.Fprintf(w, "effort %s\n", printable(l.Current.Effort))
		}
		if l.Current.MaxMode {
			fmt.Fprintln(w, "Max Mode is on")
		}
	})
}

const queueUsage = `usage:
  tether queue list       --conversation ID
  tether queue prioritize --conversation ID --item ITEM
  tether queue move       --conversation ID --item ITEM --position N   (1 = next)
  tether queue cancel     --conversation ID --item ITEM
  tether queue edit       --conversation ID --item ITEM TEXT|-
                       options go before the message (after a lone -- every word is text; - reads stdin)
`

func cmdQueue(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, queueUsage)
		return 2
	}
	verb := args[0]
	action := map[string]string{"list": "queue.list", "prioritize": "queue.prioritize", "move": "queue.move", "cancel": "queue.cancel", "edit": "queue.edit"}[verb]
	if action == "" {
		fmt.Fprint(stderr, queueUsage)
		return 2
	}
	c := newCLIFlags("queue "+verb, stderr)
	conv := c.fs.String("conversation", "", "conversation id")
	item := c.fs.String("item", "", "queue item id")
	position := c.fs.Int("position", 0, "new position, 1 = next")
	build := func(rest []string) (string, any, error) {
		if verb != "edit" && len(rest) > 0 {
			return "", nil, fmt.Errorf("unexpected argument %q", rest[0])
		}
		if *conv == "" {
			return "", nil, errors.New("--conversation required")
		}
		a := map[string]any{"id": *conv, "with_cursor": true}
		if verb != "list" {
			if *item == "" {
				return "", nil, errors.New("--item required")
			}
			a["item_id"] = *item
		}
		if verb == "move" {
			if *position < 1 {
				return "", nil, errors.New("--position must be 1 or more")
			}
			a["position"] = *position
		}
		if verb == "edit" {
			text, err := messageArg(c, rest, stdin)
			if err != nil {
				return "", nil, err
			}
			a["text"] = text
		}
		return action, a, nil
	}
	return cliRun("queue "+verb, c, args[1:], stdout, stderr, build, func(w io.Writer, res json.RawMessage) {
		var view struct {
			Items []struct {
				ItemID     string `json:"item_id"`
				Preview    string `json:"preview"`
				EnqueuedAt int64  `json:"enqueued_at"`
			} `json:"items"`
			CursorItems []struct {
				ID      string `json:"id"`
				Preview string `json:"preview"`
			} `json:"cursor_items"`
		}
		_ = json.Unmarshal(res, &view)
		items := view.Items
		if items == nil {
			_ = json.Unmarshal(res, &items)
		}
		if len(items) == 0 && len(view.CursorItems) == 0 {
			fmt.Fprintln(w, "queue empty")
			return
		}
		tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "#\tITEM\tQUEUED\tTEXT")
		n := 0
		for _, it := range view.CursorItems {
			n++
			fmt.Fprintf(tw, "%d\t%s\t%s\t%s\n", n, it.ID, "电脑上", printable(clip(oneLine(it.Preview), 70)))
		}
		for _, it := range items {
			n++
			fmt.Fprintf(tw, "%d\t%s\t%s\t%s\n", n, it.ItemID, time.UnixMilli(it.EnqueuedAt).Format("15:04:05"), printable(clip(oneLine(it.Preview), 70)))
		}
		tw.Flush()
	})
}

// maxPairLink bounds a pairing link read from stdin.
const maxPairLink = 8 << 10

// pairIssued is pair.issue's answer.
type pairIssued struct {
	Code          string `json:"code"`
	ExpiresAt     int64  `json:"expires_at"`
	IssuedAt      int64  `json:"issued_at"`
	Link          string `json:"link"`
	LinkExpiresAt int64  `json:"link_expires_at"`
	Fingerprint   string `json:"fingerprint"`
	LinkError     string `json:"link_error"`
}

// cmdPair issues a pairing code on this computer's node, and with a relay
// a pairing link too, shown as a QR code, then waits for a device to pair
// with the link (pair.wait). With --code it pairs this device with the node
// of another computer over its tailnet entry, with --link through a relay.
func cmdPair(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	c := cliFlags("pair", "with --code: the node to pair this device with (https://host:port, or http://host:port to a tailnet address); default $TETHER_NODE", stderr)
	code := c.fs.String("code", "", "pairing code from tether pair on the node's computer: pairs this device with that node")
	link := c.fs.String("link", "", "- to read a pairing link from tether pair on the node's computer from stdin (never on the command line, where shell history keeps it): pairs this device with that node through its relay")
	name := c.fs.String("name", "", "with --code or --link: the name the node lists this device under (default: this computer's host name)")
	if err := c.fs.Parse(args); err != nil {
		return 2
	}
	switch {
	case *link != "":
		return pairWithLink(c, strings.TrimSpace(*link), *code, *name, stdin, stdout, stderr)
	case *code != "" || *name != "":
		return pairWithNode(c, strings.TrimSpace(*code), *name, stdout, stderr)
	}
	c.localOnly = "pairing codes and links are issued on the node's own computer only (run tether pair there); " +
		"add --code CODE or --link - to pair this device with that node"
	var tailnet string
	build := func(rest []string) (string, any, error) {
		if len(rest) > 0 {
			return "", nil, fmt.Errorf("unexpected argument %q", rest[0])
		}
		if cfg, _, _, err := loadConfig(*c.cfg); err == nil {
			tailnet = cfg.Listen.Tailnet
		}
		return "pair.issue", nil, nil
	}
	var r pairIssued
	rc := cliExec("pair", c, stdout, stderr, build, func(w io.Writer, res json.RawMessage) {
		_ = json.Unmarshal(res, &r)
		fmt.Fprintf(w, "pairing code %s (single use, valid until %s)\n", r.Code, time.UnixMilli(r.ExpiresAt).Format("15:04:05"))
		if tailnet == "" {
			fmt.Fprintln(w, "listen.tailnet is not set in node.toml: devices cannot reach this node over the tailnet until it is")
		} else {
			fmt.Fprintf(w, "enter it on the device that connects to %s\n", tailnet)
		}
		switch {
		case r.Link != "":
			fmt.Fprintln(w)
			if q, err := qrText(r.Link); err == nil {
				fmt.Fprint(w, q)
			}
			fmt.Fprintf(w, "pairing link (single use, valid until %s): scan it, or open it on the device, or pass it to tether pair --link -\n%s\n",
				time.UnixMilli(r.LinkExpiresAt).Format("15:04:05"), printable(r.Link))
			fmt.Fprintf(w, "this node's key fingerprint is %s: the device must show the same before it pairs\n", printable(r.Fingerprint))
		case r.LinkError != "":
			fmt.Fprintf(w, "no pairing link through the relay: %s\n", printable(r.LinkError))
		}
	})
	if rc != 0 || r.Link == "" || *c.noWait {
		return rc
	}
	return waitForPairing(c, r, stdout, stderr)
}

// waitForPairing waits, up to the link's expiry, for a device to pair with
// the link r holds, and reports it.
func waitForPairing(c cliCommon, r pairIssued, stdout, stderr io.Writer) int {
	wait := min(time.Until(time.UnixMilli(r.LinkExpiresAt)), 5*time.Minute)
	if wait <= 0 {
		return 0
	}
	cfg, _, _, err := loadConfig(*c.cfg)
	if err != nil {
		fmt.Fprintf(stderr, "tether pair: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "waiting for a device to pair (until %s; Ctrl-C stops waiting, the code and link stay valid)\n",
		time.Now().Add(wait).Format("15:04:05"))
	res, err := localNodeWithin(cfg, "pair.wait", map[string]any{"after": r.IssuedAt, "timeout_ms": wait.Milliseconds()}, wait+30*time.Second)
	if err != nil {
		fmt.Fprintf(stderr, "tether pair: %v\n", err)
		return 1
	}
	var d struct {
		Device     string `json:"device"`
		Name       string `json:"name"`
		KeyStorage string `json:"key_storage"`
		Entry      string `json:"entry"`
	}
	_ = json.Unmarshal(res, &d)
	how := "with the link through the relay"
	if d.Entry != "relay" {
		how = "with the code over the tailnet"
	}
	fmt.Fprintf(stdout, "paired %s %q %s (key %s)\n", d.Device, printable(clip(oneLine(d.Name), 64)), how, printable(d.KeyStorage))
	return 0
}

// pairWithLink pairs this device with the node a pairing link names,
// through the link's relay, and records the node in nodes.json.
func pairWithLink(c cliCommon, link, code, name string, stdin io.Reader, stdout, stderr io.Writer) int {
	usage := func(msg string) int {
		fmt.Fprintf(stderr, "tether pair: %s\n", msg)
		return 2
	}
	switch {
	case len(c.fs.Args()) > 0:
		return usage(fmt.Sprintf("unexpected argument %q", c.fs.Args()[0]))
	case code != "":
		return usage("--link and --code are two ways to pair: give one")
	case strings.TrimSpace(*c.node+*c.relay+*c.nodeID) != "":
		return usage("the link names the node and its relay: drop --node, --relay and --node-id")
	case link != "-":
		return usage("give the link on stdin, as --link -: a link on the command line stays in shell history and is seen by other processes")
	case !validDeviceName(name):
		return usage("--name must be at most 64 characters, without control characters")
	}
	if f, ok := stdin.(*os.File); ok {
		if st, err := f.Stat(); err == nil && st.Mode()&os.ModeCharDevice != 0 {
			fmt.Fprint(stderr, "paste the pairing link, then press Enter: ")
		}
	}
	// the first line that is not blank: an Enter before the paste is not it
	in := bufio.NewReader(io.LimitReader(stdin, maxPairLink))
	for link = ""; link == ""; {
		line, err := in.ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			fmt.Fprintf(stderr, "tether pair: %v\n", err)
			return 1
		}
		link = strings.TrimSpace(line)
		if err != nil {
			break
		}
	}
	cfg, _, _, err := loadConfig(*c.cfg)
	if err != nil {
		fmt.Fprintf(stderr, "tether pair: %v\n", err)
		return 1
	}
	id, err := deviceIdentity(cfg)
	if err != nil {
		fmt.Fprintf(stderr, "tether pair: %v\n", err)
		return 1
	}
	if strings.TrimSpace(name) == "" {
		name = hostName()
	}
	node, err := client.PairRelay(link, name, remoteOptions(id, nil))
	if err != nil {
		fmt.Fprintf(stderr, "tether pair: %v\n", err)
		return 1
	}
	if err := recordRelayNode(cfg.NodesPath(), node); err != nil {
		fmt.Fprintf(stderr, "tether pair: paired, but the node was not recorded: %v\n", err)
		return 1
	}
	fp := identity.Fingerprint(node.Key)
	res, _ := json.Marshal(map[string]any{"device_id": id.ID(), "node_id": node.ID, "node_name": node.Name,
		"relay": "https://" + node.Relay, "fingerprint": fp, "key_storage": capability.KeyExportable})
	printAnswer(stdout, res, *c.asJSON, func(w io.Writer, _ json.RawMessage) {
		fmt.Fprintf(w, "paired with %s (node %s, key fingerprint %s) through https://%s as %s\n", printable(node.Name), node.ID, fp, node.Relay, id.ID())
		fmt.Fprintf(w, "the other verbs reach it with --node-id %s (or TETHER_NODE_ID)\n", node.ID)
	})
	return 0
}

// pairWithNode enrols this device with the node --node / $TETHER_NODE
// names: POST /pair with the code, this device's public key and its name.
func pairWithNode(c cliCommon, code, name string, stdout, stderr io.Writer) int {
	usage := func(msg string) int {
		fmt.Fprintf(stderr, "tether pair: %s\n", msg)
		return 2
	}
	t := c.target()
	switch {
	case len(c.fs.Args()) > 0:
		return usage(fmt.Sprintf("unexpected argument %q", c.fs.Args()[0]))
	case code == "":
		return usage("--name needs --code or --link")
	case t.viaRelay():
		return usage("--code pairs over a node's tailnet entry (--node URL); through a relay, pair with --link -")
	case t.node == "":
		return usage("--code pairs this device with the node of another computer: add --node URL (or set TETHER_NODE)")
	case !pairCodePattern.MatchString(code):
		return usage("the pairing code is the 8 digits tether pair shows on the node's computer")
	case !validDeviceName(name):
		return usage("--name must be at most 64 characters, without control characters")
	}
	base, err := c.nodeURL()
	if err != nil {
		return usage(err.Error())
	}
	cfg, _, _, err := loadConfig(*c.cfg)
	if err != nil {
		fmt.Fprintf(stderr, "tether pair: %v\n", err)
		return 1
	}
	id, err := deviceIdentity(cfg)
	if err != nil {
		fmt.Fprintf(stderr, "tether pair: %v\n", err)
		return 1
	}
	if strings.TrimSpace(name) == "" {
		name = hostName()
	}
	res, node, err := pairRemote(base, code, id, name)
	if err != nil {
		fmt.Fprintf(stderr, "tether pair: %v\n", err)
		return 1
	}
	if err := recordNode(cfg.NodesPath(), base, node); err != nil {
		fmt.Fprintf(stderr, "tether pair: paired, but the node's id was not recorded: %v\n", err)
		return 1
	}
	printAnswer(stdout, res, *c.asJSON, func(w io.Writer, _ json.RawMessage) {
		fmt.Fprintf(w, "paired with %s as %s\n", base, id.ID())
		fmt.Fprintf(w, "the other verbs reach it with --node %s (or TETHER_NODE)\n", base)
	})
	return 0
}

const devicesUsage = `usage:
  tether devices list   [--json]
  tether devices revoke  DEVICE [--here]     in an account pool every computer drops it;
                                            --here: this computer only, and the pool does not add it back here
  tether devices inherit DEVICE              hold the account grants (tether grants) from now on
  tether devices share   DEVICE...           put devices paired here into the account roster, so every
                                            computer of the pool accepts them
  tether devices grant   DEVICE ACTION...   e.g. cursor.patch (see tether capabilities);
                                            "*" stands for every action (quote it in a shell)
                                            except those granted by name only:
                                            @by-name-only@
  tether devices ungrant DEVICE ACTION...   on a device that inherits: deny it this one

DEVICE is the device id (dev_ and 24 characters) or the unique short number
from tether devices list. A short number matches exactly, ignoring case.
One that is unknown or ambiguous lists the devices and changes nothing.
`

const grantsUsage = `usage:
  tether grants [show] [--json]     the account grants every inheriting device holds
  tether grants grant   ACTION...   e.g. fs.find; "*" stands for every action (quote it in a shell)
                                    except those granted by name only:
                                    @by-name-only@
  tether grants ungrant ACTION...   with "*" granted, the action becomes an exception
`

// cmdGrants shows or changes the account grants. Local-only node actions,
// like tether devices: no device can change what devices hold.
func cmdGrants(args []string, stdout, stderr io.Writer) int {
	verb := "show"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		verb, args = args[0], args[1:]
	}
	switch verb {
	case "show", "grant", "ungrant":
	default:
		fmt.Fprint(stderr, withByName(grantsUsage))
		return 2
	}
	c := newLocalCLIFlags("grants "+verb, "the node manages its grants on its own computer only, never remotely", stderr)
	if verb == "show" {
		return cliRun("grants show", c, args, stdout, stderr, noArgs("grants.get", nil), printAccountGrants)
	}
	build := func(rest []string) (string, any, error) {
		var actions []string
		i := 0
		for ; i < len(rest) && !strings.HasPrefix(rest[i], "-"); i++ {
			actions = append(actions, rest[i])
		}
		if err := c.fs.Parse(rest[i:]); err != nil {
			return "", nil, err
		}
		if len(c.fs.Args()) > 0 {
			return "", nil, fmt.Errorf("unexpected argument %q", c.fs.Args()[0])
		}
		if len(actions) == 0 {
			return "", nil, errors.New("name at least one action (see tether capabilities)")
		}
		if err := checkGrantable(*c.cfg, actions); err != nil {
			return "", nil, err
		}
		key := "add"
		if verb == "ungrant" {
			key = "remove"
		}
		return "grants.set", map[string]any{key: actions}, nil
	}
	return cliRun("grants "+verb, c, args, stdout, stderr, build, printAccountGrants)
}

func printAccountGrants(w io.Writer, res json.RawMessage) {
	var g struct {
		Grants     []string `json:"grants"`
		Except     []string `json:"except"`
		DeviceOnly []string `json:"device_only"`
	}
	_ = json.Unmarshal(res, &g)
	named, grants := splitByName(g.Grants)
	every := slices.Contains(grants, string(capability.Any))
	switch {
	case every:
		fmt.Fprintf(w, "account grants: every action (%q) except those granted by name only, plugin actions and later ones included\n", capability.Any)
	case len(grants) == 0 && len(named) > 0:
		fmt.Fprintln(w, "account grants: only those granted by name")
	case len(grants) == 0:
		fmt.Fprintln(w, "account grants: none")
	default:
		fmt.Fprintf(w, "account grants: %s\n", strings.Join(grants, " "))
	}
	if len(named) > 0 {
		fmt.Fprintf(w, "granted by name: %s\n", strings.Join(named, " "))
	}
	if len(g.Except) > 0 {
		fmt.Fprintf(w, "except: %s\n", strings.Join(g.Except, " "))
	}
	if len(g.DeviceOnly) > 0 {
		fmt.Fprintf(w, "never through the account, only tether devices grant: %s\n", strings.Join(g.DeviceOnly, " "))
	}
	if missing := byNameMissing(named); every && len(missing) > 0 {
		fmt.Fprintf(w, "%q does not cover %s: they are granted by name only (tether grants grant ACTION..., or for one device tether devices grant DEVICE-ID ACTION...)\n", capability.Any, strings.Join(missing, " "))
	}
	fmt.Fprintln(w, "devices that inherit them: tether devices list (inherit); others keep their own grants")
}

// splitByName separates the actions of capability.ByNameOnly, which "*"
// never covers, from the rest of a grant list.
func splitByName(list []string) (named, rest []string) {
	for _, a := range list {
		if slices.Contains(capability.ByNameOnly, capability.Action(a)) {
			named = append(named, a)
		} else {
			rest = append(rest, a)
		}
	}
	return named, rest
}

// withByName fills the help text's @by-name-only@ with the actions of
// capability.ByNameOnly.
func withByName(help string) string {
	names := make([]string, 0, len(capability.ByNameOnly))
	for _, a := range capability.ByNameOnly {
		names = append(names, string(a))
	}
	return strings.ReplaceAll(help, "@by-name-only@", strings.Join(names, ", "))
}

// byNameViaAccount is the actions of capability.ByNameOnly the account
// grants of the local node name, less those in own; nil when they cannot
// be read.
func byNameViaAccount(cfgPath string, own []string) []string {
	cfg, _, _, err := loadConfig(cfgPath)
	if err != nil {
		return nil
	}
	res, err := callNode(cfg, "grants.get", nil)
	if err != nil {
		return nil
	}
	var g struct {
		Grants []string `json:"grants"`
	}
	if json.Unmarshal(res, &g) != nil {
		return nil
	}
	named, _ := splitByName(g.Grants)
	var out []string
	for _, a := range named {
		if !slices.Contains(own, a) {
			out = append(out, a)
		}
	}
	return out
}

// byNameMissing is the actions of capability.ByNameOnly not in named.
func byNameMissing(named []string) []string {
	var out []string
	for _, a := range capability.ByNameOnly {
		if !slices.Contains(named, string(a)) {
			out = append(out, string(a))
		}
	}
	return out
}

// checkGrantable refuses an action no grant could name, plugin actions of
// enabled plugins included.
func checkGrantable(cfgPath string, actions []string) error {
	cfg, _, _, err := loadConfig(cfgPath)
	if err != nil {
		return err
	}
	if err := plugin.RegisterEnabled(cfg); err != nil {
		return err
	}
	for _, a := range actions {
		if !capability.Grantable(capability.Action(a)) {
			return fmt.Errorf("unknown action %q (see tether capabilities)", a)
		}
	}
	return nil
}

// cmdDevices lists the paired devices, revokes one or changes its grants.
// All are local-only node actions: no device can change the roster.
func cmdDevices(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, withByName(devicesUsage))
		return 2
	}
	verb := args[0]
	switch verb {
	case "list", "revoke", "inherit", "grant", "ungrant", "share":
	default:
		fmt.Fprint(stderr, withByName(devicesUsage))
		return 2
	}
	c := newLocalCLIFlags("devices "+verb, "the node manages its devices on its own computer only, never remotely", stderr)
	if verb == "list" {
		return cliRun("devices list", c, args[1:], stdout, stderr, noArgs("devices.list", nil), printDevices)
	}
	if verb == "grant" || verb == "ungrant" {
		return cmdDevicesGrant(verb, c, args[1:], stdout, stderr)
	}
	if verb == "share" {
		return cmdDevicesShare(c, args[1:], stdout, stderr)
	}
	here := false
	if verb == "revoke" {
		c.fs.BoolVar(&here, "here", false, "revoke on this computer only; the account pool does not add it back here")
	}
	var id string
	build := func(rest []string) (string, any, error) {
		if len(rest) == 0 {
			return "", nil, errors.New("device id required (see tether devices list)")
		}
		if strings.HasPrefix(rest[0], "-") {
			// flags before the id: tether devices revoke --here dev_...
			if err := c.fs.Parse(rest); err != nil {
				return "", nil, err
			}
			rest = c.fs.Args()
			if len(rest) == 0 {
				return "", nil, errors.New("device id required (see tether devices list)")
			}
		}
		id = rest[0]
		// flags may follow the id: tether devices revoke dev_... --config node.toml
		if err := c.fs.Parse(rest[1:]); err != nil {
			return "", nil, err
		}
		if len(c.fs.Args()) > 0 {
			return "", nil, fmt.Errorf("unexpected argument %q", c.fs.Args()[0])
		}
		args := map[string]any{"id": id}
		if here {
			args["here"] = true
		}
		return "devices." + verb, args, nil
	}
	bindDeviceRefs(&c, func(got string) { id = got })
	if verb == "inherit" {
		return cliRun("devices inherit", c, args[1:], stdout, stderr, build, func(w io.Writer, res json.RawMessage) {
			printDeviceGrants(w, id, "inherit", nil, res)
			var d struct {
				Grants []string `json:"grants"`
			}
			_ = json.Unmarshal(res, &d)
			if via := byNameViaAccount(*c.cfg, d.Grants); len(via) > 0 {
				fmt.Fprintf(w, "held through the account grants, which name them (a denial %s had is gone): %s\n", id, strings.Join(via, " "))
			}
		})
	}
	return cliRun("devices revoke", c, args[1:], stdout, stderr, build, func(w io.Writer, res json.RawMessage) {
		var r struct {
			Account bool `json:"account"`
			Online  bool `json:"online"`
			Others  int  `json:"others"`
		}
		_ = json.Unmarshal(res, &r)
		switch {
		case here:
			fmt.Fprintf(w, "revoked %s on this computer only: its next request is refused; the account pool no longer adds it here\n", id)
		case r.Account && r.Online && r.Others == 0:
			fmt.Fprintf(w, "revoked %s in the account roster; no other computer of the account trusts this one yet\n", id)
		case r.Account && r.Online:
			fmt.Fprintf(w, "revoked %s on every computer of the account: this one refuses it now, the other %d at their next sync (within a minute);\ntether account computers shows which have taken it in\n", id, r.Others)
		case r.Account:
			fmt.Fprintf(w, "revoked %s here; the account pool is out of reach, the other computers learn it once this one syncs again\n", id)
		default:
			fmt.Fprintf(w, "revoked %s: its next request is refused\n", id)
		}
	})
}

// cmdDevicesShare puts devices paired on this computer into the account
// roster.
func cmdDevicesShare(c cliCommon, rest []string, stdout, stderr io.Writer) int {
	var ids []string
	build := func(rest []string) (string, any, error) {
		i := 0
		for ; i < len(rest) && !strings.HasPrefix(rest[i], "-"); i++ {
			ids = append(ids, rest[i])
		}
		if err := c.fs.Parse(rest[i:]); err != nil {
			return "", nil, err
		}
		if len(c.fs.Args()) > 0 {
			return "", nil, fmt.Errorf("unexpected argument %q", c.fs.Args()[0])
		}
		if len(ids) == 0 {
			return "", nil, errors.New("device id required (see tether devices list)")
		}
		return "devices.share", map[string]any{"ids": ids}, nil
	}
	bindDeviceRefs(&c, nil)
	return cliRun("devices share", c, rest, stdout, stderr, build, func(w io.Writer, res json.RawMessage) {
		var r struct {
			Shared int  `json:"shared"`
			Online bool `json:"online"`
		}
		_ = json.Unmarshal(res, &r)
		if r.Online {
			fmt.Fprintf(w, "%d device(s) in the account roster: every computer of the pool accepts them within a minute\n", r.Shared)
		} else {
			fmt.Fprintf(w, "%d device(s) kept for the account roster; the pool is out of reach, they go there at the next sync\n", r.Shared)
		}
	})
}

// printDeviceGrants says what a device holds after devices.grant (verb
// grant or ungrant, removed the actions taken away) or devices.inherit
// (verb inherit).
func printDeviceGrants(w io.Writer, id, verb string, removed []string, res json.RawMessage) {
	var d struct {
		Grants  []string `json:"grants"`
		Inherit bool     `json:"inherit"`
		Denied  []string `json:"denied"`
	}
	_ = json.Unmarshal(res, &d)
	named, grants := splitByName(d.Grants)
	every := slices.Contains(grants, string(capability.Any))
	switch {
	case every:
		// the grant that stands for all of them but the by-name ones: the others it holds add nothing while it is there
		fmt.Fprintf(w, "%s now has every action except those granted by name only: it holds %q, which stands for all the others, plugin actions and later ones included\n", id, capability.Any)
		if byName, _ := splitByName(removed); verb == "ungrant" && len(byName) < len(removed) {
			fmt.Fprintf(w, "what was removed is still allowed through %q; to take that away too: tether devices ungrant %s \"*\"\n", capability.Any, id)
		}
	case !d.Inherit && len(grants) == 0 && len(named) > 0:
		fmt.Fprintf(w, "%s now has only actions granted by name\n", id)
	case !d.Inherit:
		fmt.Fprintf(w, "%s now has %d actions: %s\n", id, len(grants), strings.Join(grants, " "))
	default:
		fmt.Fprintf(w, "%s holds the account grants (tether grants)", id)
		if len(grants) > 0 {
			fmt.Fprintf(w, ", plus %s", strings.Join(grants, " "))
		}
		if len(d.Denied) > 0 {
			fmt.Fprintf(w, ", except %s", strings.Join(d.Denied, " "))
		}
		fmt.Fprintln(w)
	}
	if len(named) > 0 {
		label := "granted by name"
		if verb == "inherit" {
			label = "kept by name (the account's \"*\" never gives them)"
		}
		fmt.Fprintf(w, "%s: %s\n", label, strings.Join(named, " "))
	}
	if missing := byNameMissing(named); every && len(missing) > 0 {
		fmt.Fprintf(w, "%q does not cover %s: they are granted by name only: tether devices grant %s %s\n", capability.Any, strings.Join(missing, " "), id, strings.Join(missing, " "))
	}
}

// cmdDevicesGrant adds (grant) or removes (ungrant) actions of one device;
// flags may follow the actions.
func cmdDevicesGrant(verb string, c cliCommon, rest []string, stdout, stderr io.Writer) int {
	var id string
	var actions []string
	build := func(rest []string) (string, any, error) {
		if len(rest) == 0 {
			return "", nil, errors.New("device id required (see tether devices list)")
		}
		id, actions = rest[0], nil
		i := 1
		for ; i < len(rest) && !strings.HasPrefix(rest[i], "-"); i++ {
			actions = append(actions, rest[i])
		}
		if err := c.fs.Parse(rest[i:]); err != nil {
			return "", nil, err
		}
		if len(c.fs.Args()) > 0 {
			return "", nil, fmt.Errorf("unexpected argument %q", c.fs.Args()[0])
		}
		if len(actions) == 0 {
			return "", nil, errors.New("name at least one action (see tether capabilities)")
		}
		if err := checkGrantable(*c.cfg, actions); err != nil {
			return "", nil, err
		}
		key := "add"
		if verb == "ungrant" {
			key = "remove"
		}
		return "devices.grant", map[string]any{"id": id, key: actions}, nil
	}
	bindDeviceRefs(&c, func(got string) { id = got })
	return cliRun("devices "+verb, c, rest, stdout, stderr, build, func(w io.Writer, res json.RawMessage) {
		var removed []string
		if verb == "ungrant" {
			removed = actions
		}
		printDeviceGrants(w, id, verb, removed, res)
	})
}

// cmdRead prints a conversation's messages, oldest first (conversation.read).
func cmdRead(args []string, stdout, stderr io.Writer) int {
	c := newCLIFlags("read", stderr)
	conv := c.fs.String("conversation", "", "conversation id (see tether list)")
	after := c.fs.Int64("after", 0, "only messages after this rowid (the next --after of an earlier read)")
	limit := c.fs.Int("limit", 0, "number of messages, at most 500 (default 50)")
	build := func(rest []string) (string, any, error) {
		switch {
		case len(rest) > 0:
			return "", nil, fmt.Errorf("unexpected argument %q", rest[0])
		case *conv == "":
			return "", nil, errors.New("--conversation required")
		case *after < 0:
			return "", nil, errors.New("--after must be 0 or more")
		case *limit < 0:
			return "", nil, errors.New("--limit must be 0 or more")
		}
		a := map[string]any{"id": *conv}
		if *after > 0 {
			a["after_rowid"] = *after
		}
		if *limit > 0 {
			a["limit"] = *limit
		}
		return "conversation.read", a, nil
	}
	return cliRun("read", c, args, stdout, stderr, build, func(w io.Writer, res json.RawMessage) {
		printBubbles(w, res, *after > 0)
		printAsks(w, "cursor", *conv, res)
	})
}

// printBubbles writes one block per message: role and time, then the text.
func printBubbles(w io.Writer, res json.RawMessage, after bool) {
	var page struct {
		Bubbles []struct {
			RowID     int64  `json:"rowid"`
			Role      string `json:"role"`
			Text      string `json:"text"`
			Truncated bool   `json:"truncated"`
			CreatedAt int64  `json:"created_at"`
			Tool      *struct {
				Name    string `json:"name"`
				Summary string `json:"summary"`
				Status  string `json:"status"`
			} `json:"tool"`
		} `json:"bubbles"`
		NextAfterRowID int64 `json:"next_after_rowid"`
	}
	_ = json.Unmarshal(res, &page)
	if len(page.Bubbles) == 0 {
		if after {
			fmt.Fprintln(w, "no new messages")
		} else {
			fmt.Fprintln(w, "no messages")
		}
		return
	}
	for i, b := range page.Bubbles {
		if i > 0 {
			fmt.Fprintln(w)
		}
		head := "[" + printable(oneLine(b.Role)) + "]"
		if b.CreatedAt > 0 {
			head += " " + time.UnixMilli(b.CreatedAt).Format("2006-01-02 15:04:05")
		}
		fmt.Fprintf(w, "%s  rowid %d\n", head, b.RowID)
		text := b.Text
		if b.Tool != nil {
			text = b.Tool.Name
			if b.Tool.Summary != "" {
				text += " · " + b.Tool.Summary
			}
			if b.Tool.Status != "" {
				text += " (" + b.Tool.Status + ")"
			}
		}
		if b.Truncated {
			text += " …"
		}
		fmt.Fprintln(w, printable(text))
	}
	fmt.Fprintf(w, "\nnewer messages: --after %d\n", page.NextAfterRowID)
}

// printable is client.Printable: text from a node, local or remote, cannot
// drive the terminal.
func printable(s string) string { return client.Printable(s) }

func printDevices(w io.Writer, res json.RawMessage) {
	var list []struct {
		ID         string   `json:"id"`
		Name       string   `json:"name"`
		Short      string   `json:"short"`
		PairedAt   int64    `json:"paired_at"`
		Grants     []string `json:"grants"`
		Inherit    bool     `json:"inherit"`
		Denied     []string `json:"denied"`
		KeyStorage string   `json:"key_storage"`
		Source     string   `json:"source"`
	}
	_ = json.Unmarshal(res, &list)
	if len(list) == 0 {
		fmt.Fprintln(w, "no paired devices")
		return
	}
	defer func() {
		for _, d := range list {
			if d.Source == capability.SourceAccount {
				fmt.Fprintln(w, "\n(roster): paired on another computer of the account; tether devices revoke drops it everywhere")
				return
			}
		}
	}()
	def := capability.DefaultSet()
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tSHORT\tNAME\tPAIRED\tKEY\tGRANTS")
	for _, d := range list {
		named, own := splitByName(d.Grants)
		grants := "default"
		same := len(own) == len(def)
		for _, g := range own {
			same = same && def[capability.Action(g)]
		}
		if !same {
			grants = strings.Join(own, ",")
		}
		if len(own) == 0 {
			grants = "none"
		}
		if d.Inherit {
			grants = "account"
			if len(own) > 0 {
				grants += " +" + strings.Join(own, ",+")
			}
			if len(d.Denied) > 0 {
				grants += " -" + strings.Join(d.Denied, ",-")
			}
		}
		if slices.Contains(own, string(capability.Any)) {
			grants = "every action (*) except by-name ones"
		}
		switch {
		case len(named) > 0 && len(own) == 0 && !d.Inherit:
			grants = "by name: " + strings.Join(named, ",")
		case len(named) > 0:
			grants += "; by name: " + strings.Join(named, ",")
		}
		if d.Source == capability.SourceAccount {
			grants += " (roster)"
		}
		key := d.KeyStorage
		if key == "" {
			key = "-"
		}
		short := d.Short
		if short == "" {
			short = "-"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", d.ID, short, printable(clip(oneLine(d.Name), 40)), time.UnixMilli(d.PairedAt).Format("2006-01-02 15:04"), printable(key), grants)
	}
	tw.Flush()
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

func clip(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n-1]) + "…"
}

// pathBase is the last element of a path written with / or \: through
// --node a Mac lists the Windows paths of a node on Windows, and the other
// way round, so the local filepath.Base would not split them.
func pathBase(p string) string {
	p = strings.TrimRight(p, `/\`)
	if i := strings.LastIndexAny(p, `/\`); i >= 0 {
		return p[i+1:]
	}
	return p
}
