package node

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/codex"
	"github.com/Miks221/tether-public/internal/protocol"
)

const originCursor = "11111111-2222-4333-8444-555555555501"

func newCodexNodeLogs(t *testing.T) (*Node, *syncBuffer) {
	t.Helper()
	cfg := testConfig(t)
	cfg.Codex.Home = codexTestHome(t)
	cfg.Codex.Executable = filepath.Join(t.TempDir(), "no-codex")
	logs := &syncBuffer{}
	n, err := New(cfg, Options{Version: "test", Logger: slog.New(slog.NewJSONHandler(logs, nil))})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(n.Close)
	return n, logs
}

// fakeCodexStart makes codex.conversation.new create id; seen runs right
// after the created callback, before the first turn would start.
func fakeCodexStart(t *testing.T, id string, seen func()) *int {
	t.Helper()
	calls := 0
	var turns []*fakeFirstTurn
	restoreStart, restoreOpen := startFirstTurn, codex.OpenThread
	codex.OpenThread = func(string) error { return nil }
	startFirstTurn = func(_ context.Context, _ codex.Paths, _, _ string, _ codex.TurnOptions, created func(string)) (firstTurn, error) {
		calls++
		created(id)
		if seen != nil {
			seen()
		}
		ft := &fakeFirstTurn{id: id, done: make(chan struct{})}
		turns = append(turns, ft)
		return ft, nil
	}
	t.Cleanup(func() {
		for _, ft := range turns {
			close(ft.done)
		}
		startFirstTurn, codex.OpenThread = restoreStart, restoreOpen
	})
	return &calls
}

func codexNewAs(t *testing.T, n *Node, c Caller, ws, from string) (any, error) {
	t.Helper()
	args := map[string]any{"workspace": ws, "prompt": "do the thing"}
	if from != "" {
		args["from"] = from
	}
	raw, _ := json.Marshal(args)
	return n.codexNew(context.Background(), c, raw)
}

func TestOriginRejectsBadID(t *testing.T) {
	n, _ := newCodexNodeLogs(t)
	calls := fakeCodexStart(t, codexNew, nil)
	for _, from := range []string{"cursor", "cursor:", ":" + originCursor, "slack:" + originCursor, "codex:not-a-uuid",
		"cursor:$(touch x)", "kiro:" + originCursor, "dsh:abc", "cursor:" + originCursor + " ", "antigravity:a;b"} {
		_, err := codexNewAs(t, n, Caller{}, t.TempDir(), from)
		wantCode(t, err, protocol.CodeBadRequest, "from")
	}
	if *calls != 0 {
		t.Fatalf("a refused origin started %d conversations", *calls)
	}
	n.keepOrigin(hostCodex, codexNew, "/w", &Origin{Host: hostCodex, ID: codexNew})
	if _, ok := n.originOf(hostCodex, codexNew); ok {
		t.Fatal("a conversation was recorded as its own origin")
	}
}

func TestOriginDroppedRemoteAndShare(t *testing.T) {
	n, logs := newCodexNodeLogs(t)
	fakeCodexStart(t, codexNew, nil)
	for _, c := range []Caller{{Remote: true, Device: "dev_1"}, {Share: "sh_1"}} {
		if _, err := codexNewAs(t, n, c, t.TempDir(), "cursor:"+originCursor); err != nil {
			t.Fatal(err)
		}
		if _, ok := n.originOf(hostCodex, codexNew); ok {
			t.Fatalf("%+v recorded an origin", c)
		}
	}
	if !strings.Contains(logs.String(), `"reason":"remote"`) || !strings.Contains(logs.String(), `"reason":"share"`) {
		t.Fatalf("no reason logged: %s", logs.String())
	}
	if strings.Contains(logs.String(), originCursor) {
		t.Fatal("the dropped origin's id was logged")
	}
}

func TestOriginNoneFromDevice(t *testing.T) {
	n, _ := newCodexNodeLogs(t)
	fakeCodexStart(t, codexNew, nil)
	if _, err := codexNewAs(t, n, Caller{Remote: true, Device: "dev_1"}, t.TempDir(), ""); err != nil {
		t.Fatal(err)
	}
	if o, ok := n.originOf(hostCodex, codexNew); ok {
		t.Fatalf("a phone's new conversation has origin %+v", o)
	}
}

func TestCodexNewRecordsOrigin(t *testing.T) {
	n, _ := newCodexNodeLogs(t)
	fakeCodexStart(t, codexNew, nil)
	ws, _ := filepath.EvalSymlinks(t.TempDir())
	if _, err := codexNewAs(t, n, Caller{}, ws, "cursor:"+originCursor); err != nil {
		t.Fatal(err)
	}
	o, ok := n.originOf(hostCodex, codexNew)
	if !ok || o.Host != hostCursor || o.ID != originCursor || o.Workspace != ws || o.At.IsZero() {
		t.Fatalf("origin %+v %v", o, ok)
	}
	fi, err := os.Stat(n.cfg.OriginsPath())
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("origins file %v %v", fi, err)
	}
	// read back from the file, as after a restart
	n.org = origins{}
	if o, ok := n.originOf(hostCodex, codexNew); !ok || o.ID != originCursor {
		t.Fatalf("after reload %+v %v", o, ok)
	}
	n.org.mu.Lock()
	r := n.org.recs[originKey(hostCodex, codexNew)]
	r.At = r.At.Add(-originLife - time.Hour)
	n.org.recs[originKey(hostCodex, codexNew)] = r
	n.org.mu.Unlock()
	if _, ok := n.originOf(hostCodex, codexNew); ok {
		t.Fatal("a record past its life still counts")
	}
}

func TestCodexOriginBeforeFirstDecide(t *testing.T) {
	n, _ := newCodexNodeLogs(t)
	var had bool
	fakeCodexStart(t, codexNew, func() { _, had = n.originOf(hostCodex, codexNew) })
	if _, err := codexNewAs(t, n, Caller{}, t.TempDir(), "kiro:sess_00000000-0000-4000-8000-00000000000a"); err != nil {
		t.Fatal(err)
	}
	if !had {
		t.Fatal("the origin was not recorded before the first turn could ask")
	}
}

const childConv = "11111111-2222-4333-8444-5555555555c1"

// addCodexCard puts one open first-turn approval in conv, as codexDecide does.
func addCodexCard(t *testing.T, n *Node, conv, method string, params map[string]any) codexAskCard {
	t.Helper()
	raw, _ := json.Marshal(params)
	p := newCodexPending(conv, method, raw, codexAskFrom(method, raw))
	if !n.codex.addAsk(p) {
		t.Fatal("card was not stored")
	}
	return p.card
}

func codexCardToken(n *Node, conv string, card codexAskCard) string {
	return n.cardToken(hostCodex, conv, card.ToolCallID, cardDigest(card))
}

func codexAnswer(t *testing.T, n *Node, conv, call, option string, extra map[string]any) (map[string]any, error) {
	t.Helper()
	args := map[string]any{"id": conv, "tool_call_id": call, "option_id": option}
	for k, v := range extra {
		args[k] = v
	}
	raw, err := doCodex(t, n, "codex.interaction.respond", args)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return out, nil
}

var mcpCall = map[string]any{"serverName": "docs", "itemId": "mcp-1", "message": "Search the docs?",
	"_meta": map[string]any{"codex_approval_kind": "mcp_tool_call", "tool_name": "search"}}

func TestAgentAnswerNotDelegable(t *testing.T) {
	n, _ := newDelegateNode(t, "docs/search")
	ws := t.TempDir()
	n.keepOrigin(hostCodex, childConv, ws, &Origin{Host: hostCursor, ID: originCursor})
	card := addCodexCard(t, n, childConv, "item/commandExecution/requestApproval", map[string]any{"command": "rm -rf build", "itemId": "cmd-1"})
	for _, extra := range []map[string]any{
		{"agent": "cursor:" + originCursor, "token": codexCardToken(n, childConv, card)},
		{"agent": "cursor:" + originCursor},
		{"token": "anything"},
	} {
		_, err := codexAnswer(t, n, childConv, card.ToolCallID, "accept", extra)
		wantCode(t, err, protocol.CodeUnsupported, "phone")
	}
	if !n.codex.asking(childConv) {
		t.Fatal("a refused agent answer cleared the card")
	}
}

func TestOwnerAnswerUnchanged(t *testing.T) {
	n, _ := newDelegateNode(t)
	n.keepOrigin(hostCodex, childConv, t.TempDir(), &Origin{Host: hostCursor, ID: originCursor})
	card := addCodexCard(t, n, childConv, "item/commandExecution/requestApproval", map[string]any{"command": "make", "itemId": "cmd-2"})
	if res, err := codexAnswer(t, n, childConv, card.ToolCallID, "acceptForSession", nil); err != nil || res["answered"] != true {
		t.Fatalf("the owner's answer: %v %v", res, err)
	}
	const plain = "11111111-2222-4333-8444-5555555555c2"
	card = addCodexCard(t, n, plain, "item/commandExecution/requestApproval", map[string]any{"command": "make", "itemId": "cmd-3"})
	if res, err := codexAnswer(t, n, plain, card.ToolCallID, "accept", map[string]any{"agent": "cursor:" + originCursor}); err != nil || res["answered"] != true {
		t.Fatalf("an agent tag in a conversation no agent started: %v %v", res, err)
	}
}

func TestAgentAnswerOnceOnly(t *testing.T) {
	n, _ := newDelegateNode(t, "docs/search")
	n.keepOrigin(hostCodex, childConv, t.TempDir(), &Origin{Host: hostCursor, ID: originCursor})
	card := addCodexCard(t, n, childConv, "mcpServer/elicitation/request", mcpCall)
	tok := codexCardToken(n, childConv, card)
	agent := map[string]any{"agent": "cursor:" + originCursor, "token": tok}
	_, err := codexAnswer(t, n, childConv, card.ToolCallID, "acceptForSession", agent)
	wantCode(t, err, protocol.CodeBadRequest, "one-time")
	if res, err := codexAnswer(t, n, childConv, card.ToolCallID, "accept", agent); err != nil || res["answered"] != true {
		t.Fatalf("a one-time answer with the token: %v %v", res, err)
	}
}

// The card's token does not let another agent answer: not the agent of the
// conversation itself, which can read the token here, and not a third one.
func TestAgentAnswerOnlyFromOrigin(t *testing.T) {
	n, _ := newDelegateNode(t, "docs/search")
	n.keepOrigin(hostCodex, childConv, t.TempDir(), &Origin{Host: hostCursor, ID: originCursor})
	card := addCodexCard(t, n, childConv, "mcpServer/elicitation/request", mcpCall)
	tok := codexCardToken(n, childConv, card)
	for _, agent := range []string{"codex:" + childConv, "cursor:11111111-2222-4333-8444-5555555555c9", "codex:" + originCursor} {
		_, err := codexAnswer(t, n, childConv, card.ToolCallID, "accept", map[string]any{"agent": agent, "token": tok})
		wantCode(t, err, protocol.CodeUnsupported, "started this one")
	}
	if !n.codex.asking(childConv) {
		t.Fatal("a refused agent answer cleared the card")
	}
	if res, err := codexAnswer(t, n, childConv, card.ToolCallID, "accept", map[string]any{"agent": "cursor:" + originCursor, "token": tok}); err != nil || res["answered"] != true {
		t.Fatalf("the origin's answer with the same token: %v %v", res, err)
	}
}

func TestRespondResolvedBeforeToken(t *testing.T) {
	n, _ := newDelegateNode(t, "docs/search")
	n.keepOrigin(hostCodex, childConv, t.TempDir(), &Origin{Host: hostCursor, ID: originCursor})
	card := addCodexCard(t, n, childConv, "mcpServer/elicitation/request", mcpCall)
	tok := codexCardToken(n, childConv, card)
	if res, err := codexAnswer(t, n, childConv, card.ToolCallID, "decline", nil); err != nil || res["answered"] != true {
		t.Fatalf("the phone's answer: %v %v", res, err)
	}
	for _, extra := range []map[string]any{{"agent": "cursor:" + originCursor, "token": tok}, {"token": "stale"}} {
		res, err := codexAnswer(t, n, childConv, card.ToolCallID, "accept", extra)
		if err != nil || res["resolved"] != true || res["answered"] != false {
			t.Fatalf("a late agent answer: %v %v", res, err)
		}
	}
}

func kiroCardToken(t *testing.T, n *Node, call string) string {
	t.Helper()
	n.kiro.mu.Lock()
	ask, ok := n.kiro.asks[call]
	n.kiro.mu.Unlock()
	if !ok {
		t.Fatalf("no ask %s", call)
	}
	return n.cardToken(hostKiro, ask.Session, call, cardDigest(ask.Ask))
}

func TestAgentAnswerStaleToken(t *testing.T) {
	n, srv, sub := kiroAskRig(t)
	n.keepOrigin(hostKiro, kiroSess, t.TempDir(), &Origin{Host: hostCursor, ID: originCursor})
	ask := func(q string) {
		srv.Ask("_kiro/userInput", "tc-q", map[string]any{"sessionId": kiroSess, "toolCallId": "tc-q", "question": q})
		for {
			if d := nextKiro(t, sub, kiroSess); d["ask"] != nil {
				if a, _ := d["ask"].(map[string]any); a["title"] == q {
					return
				}
			}
		}
	}
	ask("Which branch?")
	first := kiroCardToken(t, n, "tc-q")
	ask("Which branch?")
	if kiroCardToken(t, n, "tc-q") != first {
		t.Fatal("an unchanged replay changed the token")
	}
	ask("Which tag?")
	_, err := doCodex(t, n, "kiro.interaction.respond", map[string]any{"id": kiroSess, "tool_call_id": "tc-q", "answer": "main", "agent": "cursor:" + originCursor, "token": first})
	wantCode(t, err, protocol.CodeBadRequest, "token")
	res, err := doCodex(t, n, "kiro.interaction.respond", map[string]any{"id": kiroSess, "tool_call_id": "tc-q", "answer": "v1", "agent": "cursor:" + originCursor, "token": kiroCardToken(t, n, "tc-q")})
	if err != nil || !strings.Contains(string(res), `"answered":true`) {
		t.Fatalf("the current token: %s %v", res, err)
	}
	_, err = doCodex(t, n, "kiro.interaction.respond", map[string]any{"id": kiroSess, "tool_call_id": "tc-q", "answer": "v1", "token": first})
	if err != nil {
		t.Fatalf("a late answer after the card cleared: %v", err)
	}
}

func TestReadTokenLocalOnly(t *testing.T) {
	home := codexTestHome(t)
	t.Setenv("HOME", t.TempDir())
	cfg := codexQueueConfig(t, home)
	cfg.Origin.MCPAllow = []string{"docs/search"}
	writeFile(t, filepath.Join(home, "config.toml"), "[mcp_servers.docs]\ncommand = \"docs-mcp\"\n")
	n, err := New(cfg, Options{Version: "test", Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(n.Close)
	n.keepOrigin(hostCodex, codexBusy, t.TempDir(), &Origin{Host: hostCursor, ID: originCursor})
	mcp := addCodexCard(t, n, codexBusy, "mcpServer/elicitation/request", mcpCall)
	cmd := addCodexCard(t, n, codexBusy, "item/commandExecution/requestApproval", map[string]any{"command": "make", "itemId": "cmd-9"})
	phone := pairConfirmDevice(t, n, capability.DefaultSet())
	read := func(c Caller) map[string]any {
		t.Helper()
		res, err := n.Do(context.Background(), c, "codex.conversation.read", json.RawMessage(`{"id":"`+codexBusy+`"}`))
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(res)
		var page map[string]any
		_ = json.Unmarshal(raw, &page)
		return page
	}
	page := read(Caller{})
	if o, _ := page["origin"].(map[string]any); o["host"] != hostCursor {
		t.Fatalf("origin %v", page["origin"])
	}
	grants, _ := page["delegation"].(map[string]any)
	g, _ := grants[mcp.ToolCallID].(map[string]any)
	if g["delegable"] != true || g["token"] != codexCardToken(n, codexBusy, mcp) {
		t.Fatalf("local read of a delegable card: %v", grants)
	}
	if g, _ := grants[cmd.ToolCallID].(map[string]any); g["delegable"] != false || g["token"] != nil {
		t.Fatalf("a command card: %v", g)
	}
	if _, ok := page["asks"]; !ok {
		t.Fatal("the page lost its cards")
	}
	page = read(Caller{Remote: true, Device: phone.Device})
	grants, _ = page["delegation"].(map[string]any)
	if g, _ := grants[mcp.ToolCallID].(map[string]any); g["delegable"] != true || g["token"] != nil {
		t.Fatalf("a phone's read: %v", grants)
	}
	if raw, _ := json.Marshal(page); strings.Contains(string(raw), codexCardToken(n, codexBusy, mcp)) {
		t.Fatal("a token reached the phone")
	}
	page = read(Caller{})
	n.org.mu.Lock()
	n.org.recs = map[string]Origin{}
	n.org.mu.Unlock()
	if page = read(Caller{}); page["origin"] != nil || page["delegation"] != nil {
		t.Fatalf("a conversation no agent started: %v", page)
	}
}
