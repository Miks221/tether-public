package node

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/kiro"
	"github.com/Miks221/tether-public/internal/kiro/kirotest"
	"github.com/Miks221/tether-public/internal/protocol"
)

const (
	kiroSess  = "sess_00000000-0000-4000-8000-00000000000a"
	kiroNewID = "sess_00000000-0000-4000-8000-0000000000ff"
	kiroToken = "0123456789abcdef-token"
)

// kiroTestHome is a Kiro session store with one conversation in ws.
func kiroTestHome(t *testing.T, ws string) string {
	t.Helper()
	home := t.TempDir()
	idx := filepath.Join(home, "sessions", "d596dd5e455b1d69", ".index")
	msgs := filepath.Join(home, "sessions", "d596dd5e455b1d69", kiroSess)
	for _, d := range []string{idx, msgs} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	raw, _ := json.Marshal(map[string]any{"schemaVersion": 2, "entries": []map[string]any{{
		"id": kiroSess, "title": "fix the build", "status": "idle", "workspacePaths": []string{ws}, "rootPaths": []string{ws},
		"createdAt": "2026-10-23T00:00:00.000Z", "lastModifiedAt": "2026-10-23T01:00:00.000Z",
	}}})
	if err := os.WriteFile(filepath.Join(idx, "index.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	line := `{"id":"m1","timestamp":"2026-10-23T00:00:01.000Z","payload":{"type":"user","content":"hello"}}` + "\n"
	if err := os.WriteFile(filepath.Join(msgs, "messages.jsonl"), []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	return home
}

func startKiroNode(t *testing.T, home string, also ...func(*config.Node)) (*Node, *syncBuffer) {
	t.Helper()
	return startBridgeNodeLogs(t, func(c *config.Node) {
		c.Kiro.Home = home
		c.Kiro.Executable = filepath.Join(home, "no-kiro")
		if err := os.MkdirAll(c.Paths.Config, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(c.KiroBridgeKeyPath(), []byte(bridgeKeyHex+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, f := range also {
			f(c)
		}
	})
}

// fakeKiroBridge plays tether's extension in Kiro.
type fakeKiroBridge struct {
	c     *websocket.Conn
	mu    sync.Mutex
	ops   []string
	reply func(op string, args json.RawMessage) (any, bool)
}

// kiroHandshake answers the node's challenge with key and protocol and
// returns the node's acknowledgement.
func kiroHandshake(ctx context.Context, c *websocket.Conn, key, nonce string, protocol int) (bool, error) {
	var ch struct {
		Challenge string `json:"challenge"`
	}
	if err := wsjson.Read(ctx, c, &ch); err != nil {
		return false, err
	}
	if err := wsjson.Write(ctx, c, map[string]any{"hmac": macHex(key, ch.Challenge), "nonce": nonce, "bridge": protocol, "hello": map[string]string{"version": "0.1.0"}}); err != nil {
		return false, err
	}
	var ack struct {
		OK    bool   `json:"ok"`
		Proof string `json:"proof"`
	}
	if err := wsjson.Read(ctx, c, &ack); err != nil {
		return false, err
	}
	return ack.OK && ack.Proof == proofHex(key, nonce, ch.Challenge), nil
}

func dialKiroBridge(t *testing.T, n *Node, folders []string, eps ...kiro.Endpoint) *fakeKiroBridge {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, "ws://"+n.LocalAddr().String()+"/kiro-bridge", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.CloseNow() })
	if ok, err := kiroHandshake(ctx, c, bridgeKeyHex, newNonce(t), kiro.BridgeProtocol); err != nil || !ok {
		t.Fatalf("handshake: %v %v", ok, err)
	}
	if err := wsjson.Write(ctx, c, map[string]any{"hello": map[string]any{"folders": folders, "version": "0.1.0"}}); err != nil {
		t.Fatal(err)
	}
	b := &fakeKiroBridge{c: c}
	b.report(t, eps...)
	go func() {
		for {
			var m struct {
				ID   string          `json:"id"`
				Op   string          `json:"op"`
				Args json.RawMessage `json:"args"`
			}
			if wsjson.Read(context.Background(), c, &m) != nil {
				return
			}
			b.mu.Lock()
			b.ops = append(b.ops, m.Op+" "+string(m.Args))
			reply := b.reply
			b.mu.Unlock()
			res, ok := any(map[string]any{}), true
			if reply != nil {
				res, ok = reply(m.Op, m.Args)
			}
			msg := map[string]any{"id": m.ID, "ok": ok, "result": res}
			if !ok {
				msg = map[string]any{"id": m.ID, "ok": false, "error": "failed"}
			}
			_ = wsjson.Write(context.Background(), c, msg)
		}
	}()
	return b
}

func (b *fakeKiroBridge) report(t *testing.T, eps ...kiro.Endpoint) {
	t.Helper()
	if eps == nil {
		eps = []kiro.Endpoint{}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := wsjson.Write(ctx, b.c, map[string]any{"op": "endpoints", "data": eps}); err != nil {
		t.Fatal(err)
	}
}

func (b *fakeKiroBridge) seen() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.ops...)
}

func kiroWait(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func kiroConnected(n *Node) int {
	n.kiro.mu.Lock()
	defer n.kiro.mu.Unlock()
	c := 0
	for _, w := range n.kiro.windows {
		if w.mux != nil {
			c++
		}
	}
	return c
}

// nextKiro returns the next conversation event of type kiro for conv.
func nextKiro(t *testing.T, s *Sub, conv string) map[string]any {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev, ok := <-s.Events():
			if !ok {
				t.Fatal("subscription closed")
			}
			var d map[string]any
			_ = json.Unmarshal(ev.Data, &d)
			if ev.Type == protocol.EventConversation && ev.Conversation == conv && d["type"] == "kiro" {
				return d
			}
		case <-deadline:
			t.Fatal("no kiro event within 5s")
		}
	}
}

func TestKiroBridgeRefusals(t *testing.T) {
	n, logs := startKiroNode(t, kiroTestHome(t, t.TempDir()))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	url := "ws://" + n.LocalAddr().String() + "/kiro-bridge"

	_, resp, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: http.Header{"Origin": []string{"https://evil.example"}}})
	if err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("a request with an Origin: %v %v", resp, err)
	}
	for name, tc := range map[string]struct {
		key   string
		proto int
	}{"wrong key": {strings.Repeat("cd", 32), kiro.BridgeProtocol}, "other protocol": {bridgeKeyHex, kiro.BridgeProtocol + 1}} {
		c, _, err := websocket.Dial(ctx, url, nil)
		if err != nil {
			t.Fatal(err)
		}
		if ok, _ := kiroHandshake(ctx, c, tc.key, newNonce(t), tc.proto); ok {
			t.Fatalf("%s: handshake accepted", name)
		}
		c.CloseNow()
	}
	kiroWait(t, "refusals logged", func() bool {
		return strings.Contains(logs.String(), `"reason":"auth"`) && strings.Contains(logs.String(), `"reason":"outdated-script"`)
	})
	if n.kiro.next != 0 {
		t.Fatal("a refused bridge was registered")
	}
	// a bridge that proves the key but names no absolute folders is refused
	c, _, err := websocket.Dial(ctx, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	if ok, err := kiroHandshake(ctx, c, bridgeKeyHex, newNonce(t), kiro.BridgeProtocol); !ok || err != nil {
		t.Fatalf("handshake: %v %v", ok, err)
	}
	_ = wsjson.Write(ctx, c, map[string]any{"hello": map[string]any{"folders": []string{"relative"}}})
	kiroWait(t, "unnamed refusal", func() bool { return strings.Contains(logs.String(), `"reason":"no-window-hello"`) })
}

func TestKiroSendRunsATurnInTheWindow(t *testing.T) {
	ws := t.TempDir()
	n, logs := startKiroNode(t, kiroTestHome(t, ws))
	srv := kirotest.Start(t, kiroToken)
	release := make(chan struct{})
	srv.Prompt = func(_, _ string, cancel <-chan struct{}) string {
		select {
		case <-release:
			return "end_turn"
		case <-cancel:
			return "cancelled"
		}
	}
	sub := n.Hub.Subscribe(64)
	sub.Watch(kiroSess, true)
	dialKiroBridge(t, n, []string{ws}, srv.Endpoint(1, ws))
	kiroWait(t, "the window connected", func() bool { return kiroConnected(n) == 1 })
	if srv.Clients()["observer"] != 1 {
		t.Fatalf("clients %v", srv.Clients())
	}

	res, err := doCodex(t, n, "kiro.conversation.send", map[string]any{"id": kiroSess, "text": "run the tests"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(res), `"sent":true`) || strings.Contains(string(res), "finished") {
		t.Fatalf("send %s", res)
	}
	if c := srv.WaitCall(t, "session/load"); !strings.Contains(string(c.Params), kiroSess) || c.Role != "observer" {
		t.Fatalf("load %s %s", c.Role, c.Params)
	}
	if c := srv.WaitCall(t, "session/prompt"); !strings.Contains(string(c.Params), "run the tests") {
		t.Fatalf("prompt %s", c.Params)
	}
	if d := nextKiro(t, sub, kiroSess); d["generating"] != true || d["status"] != "in_progress" {
		t.Fatalf("event %v", d)
	}
	res, _ = doCodex(t, n, "kiro.conversations.list", map[string]any{})
	var list []db.Conversation
	_ = json.Unmarshal(res, &list)
	if len(list) != 1 || !list[0].Generating || list[0].Workspace != ws || list[0].Title != "fix the build" {
		t.Fatalf("list %s", res)
	}
	res, _ = doCodex(t, n, "kiro.conversation.read", map[string]any{"id": kiroSess})
	if !strings.Contains(string(res), `"generating":true`) || !strings.Contains(string(res), "hello") {
		t.Fatalf("read %s", res)
	}
	res, err = doCodex(t, n, "kiro.conversation.send", map[string]any{"id": kiroSess, "text": "again"})
	if err != nil || !strings.Contains(string(res), `"queued":true`) {
		t.Fatalf("send while busy: %s %v", res, err)
	}

	res, err = doCodex(t, n, "kiro.conversation.interrupt", map[string]any{"id": kiroSess})
	if err != nil || !strings.Contains(string(res), `"stopped":true`) {
		t.Fatalf("interrupt %s %v", res, err)
	}
	srv.WaitCall(t, "session/cancel")
	if d := nextKiro(t, sub, kiroSess); d["generating"] != false {
		t.Fatalf("event after the stop %v", d)
	}
	if d := nextKiro(t, sub, kiroSess); d["action"] != "turn_ended" || d["stop_reason"] != "cancelled" {
		t.Fatalf("turn end %v", d)
	}
	kiroWait(t, "the stopped turn holds the queue", func() bool { return n.held(kiroSess) })
	if n.Queue.Len(kiroSess) != 1 {
		t.Fatalf("queue %+v", n.Queue.List(kiroSess))
	}
	close(release)
	res, _ = doCodex(t, n, "kiro.conversation.interrupt", map[string]any{"id": kiroSess})
	if !strings.Contains(string(res), `"stopped":false`) {
		t.Fatalf("interrupt when idle %s", res)
	}
	_, err = doCodex(t, n, "kiro.conversation.send", map[string]any{"id": "sess_nope", "text": "x"})
	wantCode(t, err, protocol.CodeBadRequest, "invalid Kiro conversation id")
	_, err = doCodex(t, n, "kiro.conversation.send", map[string]any{"id": kiroSess, "text": " "})
	wantCode(t, err, protocol.CodeBadRequest, "text")

	for _, secret := range []string{kiroToken, "run the tests", "hello"} {
		if strings.Contains(logs.String(), secret) {
			t.Fatalf("node.log holds %q", secret)
		}
	}
}

// kiroTurnRecord appends a turn_start or turn_end to the test conversation.
func kiroTurnRecord(t *testing.T, home, typ string) {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(home, "sessions", "d596dd5e455b1d69", kiroSess, "messages.jsonl"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(`{"id":"t-` + typ + `","timestamp":"2026-10-23T00:00:02.000Z","payload":{"type":"` + typ + `"}}` + "\n"); err != nil {
		t.Fatal(err)
	}
}

func TestKiroAsksAndAnswers(t *testing.T) {
	ws := t.TempDir()
	home := kiroTestHome(t, ws)
	n, logs := startKiroNode(t, home)
	srv := kirotest.Start(t, kiroToken)
	sub := n.Hub.Subscribe(64)
	sub.Watch(kiroSess, true)
	dialKiroBridge(t, n, []string{ws}, srv.Endpoint(1, ws))
	kiroWait(t, "the window connected", func() bool { return kiroConnected(n) == 1 })

	srv.Ask("session/request_permission", "tc-1", map[string]any{
		"sessionId": kiroSess,
		"toolCall":  map[string]any{"toolCallId": "tc-1", "title": "Run command", "kind": "execute", "rawInput": map[string]any{"command": "rm -rf build"}},
		"options":   []map[string]any{{"optionId": "allow-once", "name": "Allow", "kind": "allow_once"}, {"optionId": "reject-once", "name": "Reject", "kind": "reject_once"}},
	})
	d := nextKiro(t, sub, kiroSess)
	ask, _ := d["ask"].(map[string]any)
	if ask["tool_call_id"] != "tc-1" || ask["kind"] != "permission" || ask["detail"] != "rm -rf build" {
		t.Fatalf("ask event %v", d)
	}
	res, _ := doCodex(t, n, "kiro.conversation.read", map[string]any{"id": kiroSess})
	if !strings.Contains(string(res), `"tool_call_id":"tc-1"`) {
		t.Fatalf("read without the ask %s", res)
	}
	for _, bad := range []map[string]any{
		{"id": kiroSess, "tool_call_id": "tc-1", "option_id": "allow-always"},
		{"id": kiroSess, "tool_call_id": "tc-1", "answer": "yes"},
		{"id": "sess_00000000-0000-4000-8000-00000000000b", "tool_call_id": "tc-1", "option_id": "allow-once"},
	} {
		_, err := doCodex(t, n, "kiro.interaction.respond", bad)
		wantCode(t, err, protocol.CodeBadRequest, "")
	}
	if res, err := doCodex(t, n, "kiro.interaction.respond", map[string]any{"id": kiroSess, "tool_call_id": "tc-9", "option_id": "allow-once"}); err != nil || !strings.Contains(string(res), `"resolved":true`) {
		t.Fatalf("a request not open: %s %v", res, err)
	}
	res, err := doCodex(t, n, "kiro.interaction.respond", map[string]any{"id": kiroSess, "tool_call_id": "tc-1", "option_id": "reject-once"})
	if err != nil || !strings.Contains(string(res), `"answered":true`) {
		t.Fatalf("respond %s %v", res, err)
	}
	if c := srv.WaitCall(t, "_kiro/permission/respond"); !strings.Contains(string(c.Params), `"optionId":"reject-once"`) {
		t.Fatalf("respond call %s", c.Params)
	}
	if d := nextKiro(t, sub, kiroSess); d["ask_cleared"] != "tc-1" {
		t.Fatalf("clear event %v", d)
	}

	// a question answered in Agent Focus first
	srv.Ask("_kiro/userInput", "tc-2", map[string]any{"sessionId": kiroSess, "toolCallId": "tc-2", "question": "Which branch?", "options": []map[string]any{{"title": "main"}}})
	nextKiro(t, sub, kiroSess)
	_, err = doCodex(t, n, "kiro.interaction.respond", map[string]any{"id": kiroSess, "tool_call_id": "tc-2"})
	wantCode(t, err, protocol.CodeBadRequest, "answer")
	srv.Resolve("tc-2")
	res, err = doCodex(t, n, "kiro.interaction.respond", map[string]any{"id": kiroSess, "tool_call_id": "tc-2", "answer": "release/2"})
	if err != nil || !strings.Contains(string(res), `"resolved":true`) {
		t.Fatalf("respond to a resolved question %s %v", res, err)
	}

	// a status that ends the wait drops what is still open
	srv.Ask("_kiro/userInput", "tc-3", map[string]any{"sessionId": kiroSess, "toolCallId": "tc-3", "question": "Go on?"})
	nextKiro(t, sub, kiroSess)
	srv.Notify("_kiro/sessions/changed", map[string]any{"upserted": []map[string]any{{"sessionId": kiroSess, "status": "idle"}}, "deleted": []string{}})
	for {
		if d := nextKiro(t, sub, kiroSess); d["ask_cleared"] == "tc-3" {
			break
		}
	}

	// waiting on the user mid-turn: whether or not the node saw the request,
	// and after it answered one, until the turn has ended
	status := func(s string) {
		srv.Notify("_kiro/sessions/changed", map[string]any{"upserted": []map[string]any{{"sessionId": kiroSess, "status": s}}, "deleted": []string{}})
		for {
			if d := nextKiro(t, sub, kiroSess); d["status"] == s {
				if d["generating"] != kiro.Busy(s) {
					t.Fatalf("status %s: %v", s, d)
				}
				return
			}
		}
	}
	kiroTurnRecord(t, home, "turn_start")
	status("waiting_on_user")
	res, err = doCodex(t, n, "kiro.conversation.send", map[string]any{"id": kiroSess, "text": "meanwhile"})
	if err != nil || !strings.Contains(string(res), `"position":1`) {
		t.Fatalf("send while waiting mid-turn: %s %v", res, err)
	}
	srv.Ask("session/request_permission", "tc-4", map[string]any{
		"sessionId": kiroSess,
		"toolCall":  map[string]any{"toolCallId": "tc-4", "title": "Run command", "kind": "execute"},
		"options":   []map[string]any{{"optionId": "allow-once", "name": "Allow", "kind": "allow_once"}},
	})
	nextKiro(t, sub, kiroSess)
	if _, err := doCodex(t, n, "kiro.interaction.respond", map[string]any{"id": kiroSess, "tool_call_id": "tc-4", "option_id": "allow-once"}); err != nil {
		t.Fatal(err)
	}
	res, err = doCodex(t, n, "kiro.conversation.send", map[string]any{"id": kiroSess, "text": "meanwhile"})
	if err != nil || !strings.Contains(string(res), `"position":2`) {
		t.Fatalf("send after an answer, still mid-turn: %s %v", res, err)
	}
	for _, it := range n.Queue.List(kiroSess) { // the rest is about sending at once
		if _, err := doCodex(t, n, "queue.cancel", map[string]any{"id": kiroSess, "item_id": it.ID}); err != nil {
			t.Fatal(err)
		}
	}

	// a request answered in Kiro is dropped once the agent works again
	srv.Ask("session/request_permission", "tc-5", map[string]any{
		"sessionId": kiroSess,
		"toolCall":  map[string]any{"toolCallId": "tc-5", "title": "Run command", "kind": "execute"},
		"options":   []map[string]any{{"optionId": "allow-once", "name": "Allow", "kind": "allow_once"}},
	})
	nextKiro(t, sub, kiroSess)
	srv.Resolve("tc-5")
	srv.Notify("_kiro/sessions/changed", map[string]any{"upserted": []map[string]any{{"sessionId": kiroSess, "status": "in_progress"}}, "deleted": []string{}})
	for {
		if d := nextKiro(t, sub, kiroSess); d["ask_cleared"] == "tc-5" {
			break
		}
	}

	// the turn ended on a question in the chat: the reply is sent
	kiroTurnRecord(t, home, "turn_end")
	status("waiting_on_user")
	if res, _ := doCodex(t, n, "kiro.conversation.read", map[string]any{"id": kiroSess}); !strings.Contains(string(res), `"asks":[]`) {
		t.Fatalf("requests left open %s", res)
	}
	if res, err := doCodex(t, n, "kiro.conversation.interrupt", map[string]any{"id": kiroSess}); err != nil || !strings.Contains(string(res), `"stopped":false`) {
		t.Fatalf("stop with no turn: %s %v", res, err)
	}
	if res, err := doCodex(t, n, "kiro.conversation.send", map[string]any{"id": kiroSess, "text": "blue"}); err != nil || !strings.Contains(string(res), `"sent":true`) {
		t.Fatalf("a reply to a question in the chat: %s %v", res, err)
	}
	if c := srv.WaitCall(t, "session/prompt"); !strings.Contains(string(c.Params), "blue") {
		t.Fatalf("prompt %s", c.Params)
	}
	status("idle")

	// turn records that cannot be read count as a turn under way
	msgs := filepath.Join(home, "sessions", "d596dd5e455b1d69", kiroSess, "messages.jsonl")
	if err := os.Remove(msgs); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(msgs, 0o700); err != nil {
		t.Fatal(err)
	}
	status("waiting_on_user")
	res, err = doCodex(t, n, "kiro.conversation.send", map[string]any{"id": kiroSess, "text": "again"})
	if err != nil || !strings.Contains(string(res), `"queued":true`) {
		t.Fatalf("send with unreadable turn records: %s %v", res, err)
	}
	if strings.Contains(logs.String(), "rm -rf") || strings.Contains(logs.String(), "release/2") {
		t.Fatal("node.log holds a command or an answer")
	}
}

func TestKiroNewStartsInAnOpenProject(t *testing.T) {
	user := t.TempDir()
	t.Setenv("HOME", user)
	t.Setenv("USERPROFILE", user)
	ws, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := kiroTestHome(t, ws)
	n, _ := startKiroNode(t, home)
	srv := kirotest.Start(t, kiroToken)

	_, err = doCodex(t, n, "kiro.conversation.new", map[string]any{"workspace": ws, "prompt": "add a test"})
	wantCode(t, err, protocol.CodeUnavailable, "open this folder, and only it")
	_, err = doCodex(t, n, "kiro.conversation.new", map[string]any{"workspace": home, "prompt": "x"})
	wantCode(t, err, protocol.CodeBadRequest, "Kiro's own files")

	// a window with the folder and another one: the agent could work in the other
	multi := kirotest.Start(t, "multi-root-window-token")
	dialKiroBridge(t, n, []string{user, ws}, multi.Endpoint(3, user, ws))
	kiroWait(t, "the multi-root window connected", func() bool { return kiroConnected(n) == 1 })
	_, err = doCodex(t, n, "kiro.conversation.new", map[string]any{"workspace": ws, "prompt": "add a test"})
	wantCode(t, err, protocol.CodeUnavailable, "and only it")

	b := dialKiroBridge(t, n, []string{ws}, srv.Endpoint(1, ws))
	b.mu.Lock()
	b.reply = func(op string, _ json.RawMessage) (any, bool) {
		if op == "sessions.create" {
			return map[string]string{"session_id": kiroNewID}, true
		}
		return map[string]any{}, true
	}
	b.mu.Unlock()
	kiroWait(t, "the window connected", func() bool { return kiroConnected(n) == 2 })
	if multi.Calls()[len(multi.Calls())-1].Method != "session/list" {
		t.Fatalf("the multi-root window was used: %v", multi.Calls())
	}
	res, err := doCodex(t, n, "kiro.conversation.new", map[string]any{"workspace": ws, "prompt": "add a test"})
	if err != nil || !strings.Contains(string(res), `"conversation":"`+kiroNewID+`"`) {
		t.Fatalf("new %s %v", res, err)
	}
	if c := srv.WaitCall(t, "session/prompt"); !strings.Contains(string(c.Params), kiroNewID) || !strings.Contains(string(c.Params), "add a test") {
		t.Fatalf("prompt %s", c.Params)
	}
	kiroWait(t, "the conversation shown", func() bool {
		ops := b.seen()
		return len(ops) == 2 && ops[0] == "sessions.create {}" && strings.HasPrefix(ops[1], "sessions.show") && strings.Contains(ops[1], kiroNewID)
	})

	// a second window on the folder: which one a create lands in is unknown
	twin := kirotest.Start(t, "twin-window-token-000")
	dialKiroBridge(t, n, []string{ws}, twin.Endpoint(4, ws))
	kiroWait(t, "the twin window connected", func() bool { return kiroConnected(n) == 3 })
	_, err = doCodex(t, n, "kiro.conversation.new", map[string]any{"workspace": ws, "prompt": "again"})
	wantCode(t, err, protocol.CodeUnavailable, "more than one")
}

func TestKiroForgetsAWindowNoBridgeReports(t *testing.T) {
	ws := t.TempDir()
	n, logs := startKiroNode(t, kiroTestHome(t, ws))
	srv := kirotest.Start(t, kiroToken)
	srv.SetSessions(map[string]any{"sessionId": kiroSess, "title": "t", "updatedAt": "2026-10-23T01:00:00Z", "_meta": map[string]any{"kiro": map[string]any{"status": "in_progress"}}})
	b := dialKiroBridge(t, n, []string{ws}, srv.Endpoint(1, ws))
	kiroWait(t, "the window connected", func() bool { return kiroConnected(n) == 1 })
	if !kiro.Busy(n.kiro.status(kiroSess)) {
		t.Fatal("the status the window listed was not taken")
	}
	// a bad token is refused by the window and retried later, not logged
	other := kirotest.Start(t, "another-window-token")
	bad := other.Endpoint(2, ws)
	bad.Token = "wrong-token-0000000000" // alloc: made up
	b.report(t, srv.Endpoint(1, ws), bad)
	kiroWait(t, "the refused window logged", func() bool { return strings.Contains(logs.String(), "kiro window unreachable") })
	if strings.Contains(logs.String(), bad.Token) || strings.Contains(logs.String(), kiroToken) {
		t.Fatal("node.log holds a window token")
	}
	b.report(t)
	kiroWait(t, "the window dropped", func() bool { return srv.Clients()["observer"] == 0 && kiroConnected(n) == 0 })
	if n.kiro.status(kiroSess) != "" {
		t.Fatal("a dropped window's status stayed")
	}
	res, _ := doCodex(t, n, "kiro.status", map[string]any{})
	if !strings.Contains(string(res), `"bridges":1`) || !strings.Contains(string(res), `"windows":0`) || !strings.Contains(string(res), `"bridge_key":true`) {
		t.Fatalf("status %s", res)
	}
}

func TestShareSendKiroQueues(t *testing.T) {
	ws := t.TempDir()
	n, _ := startKiroNode(t, kiroTestHome(t, ws))
	stubShareRelay(n)
	srv := kirotest.Start(t, kiroToken)
	release := make(chan struct{})
	srv.Prompt = func(_, _ string, cancel <-chan struct{}) string {
		select {
		case <-release:
			return "end_turn"
		case <-cancel:
			return "cancelled"
		}
	}
	dialKiroBridge(t, n, []string{ws}, srv.Endpoint(1, ws))
	kiroWait(t, "the window connected", func() bool { return kiroConnected(n) == 1 })
	created := createShare(t, n, `{"host":"kiro","conversation":"`+kiroSess+`","history":"all","mode":"send"}`)
	joinGuest(t, n, created.ID, "k")
	if _, err := call(t, n, "kiro.conversation.send", `{"id":"`+kiroSess+`","text":"busy turn"}`); err != nil {
		t.Fatal(err)
	}
	_ = srv.WaitCall(t, "session/prompt")
	kiroWait(t, "the turn is running", func() bool { return kiro.Busy(n.kiro.status(kiroSess)) })
	res, err := n.Do(context.Background(), guestCaller(created.ID), "share.send", json.RawMessage(`{"text":"from guest"}`))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(res)
	if !strings.Contains(string(raw), `"queued":true`) {
		t.Fatalf("guest send while busy: %s", raw)
	}
	items := n.Queue.List(kiroSess)
	if len(items) != 1 || items[0].Share != created.ID || items[0].Host != hostKiro {
		t.Fatalf("queue %+v", items)
	}
	close(release)
}

// kiroAskRig is a node with one connected Kiro window on the test
// conversation.
func kiroAskRig(t *testing.T) (*Node, *kirotest.Server, *Sub) {
	t.Helper()
	ws := t.TempDir()
	n, _ := startKiroNode(t, kiroTestHome(t, ws))
	srv := kirotest.Start(t, kiroToken)
	sub := n.Hub.Subscribe(64)
	sub.Watch(kiroSess, true)
	dialKiroBridge(t, n, []string{ws}, srv.Endpoint(1, ws))
	kiroWait(t, "the window connected", func() bool { return kiroConnected(n) == 1 })
	return n, srv, sub
}

// A command cut to fit is never approved: only a refusal goes through,
// from any entry.
func TestKiroRespondShortRejectOnly(t *testing.T) {
	n, srv, sub := kiroAskRig(t)
	srv.Ask("session/request_permission", "tc-cut", map[string]any{
		"sessionId": kiroSess,
		"toolCall":  map[string]any{"toolCallId": "tc-cut", "title": "Run command", "kind": "execute", "rawInput": map[string]any{"command": strings.Repeat("x", 900)}},
		"options": []map[string]any{
			{"optionId": "o-allow", "name": "Allow", "kind": "allow_once"},
			{"optionId": "o-always", "name": "Always", "kind": "allow_always"},
			{"optionId": "o-reject", "name": "Reject", "kind": "reject_once"},
		},
	})
	if ask, _ := nextKiro(t, sub, kiroSess)["ask"].(map[string]any); ask["shortened"] != true {
		t.Fatalf("the cut ask does not say so: %v", ask)
	}
	for _, opt := range []string{"o-allow", "o-always"} {
		_, err := doCodex(t, n, "kiro.interaction.respond", map[string]any{"id": kiroSess, "tool_call_id": "tc-cut", "option_id": opt})
		wantCode(t, err, protocol.CodeBadRequest, "")
	}
	res, err := doCodex(t, n, "kiro.interaction.respond", map[string]any{"id": kiroSess, "tool_call_id": "tc-cut", "option_id": "o-reject"})
	if err != nil || !strings.Contains(string(res), `"answered":true`) {
		t.Fatalf("reject on a cut ask: %s %v", res, err)
	}
	if c := srv.WaitCall(t, "_kiro/permission/respond"); !strings.Contains(string(c.Params), `"optionId":"o-reject"`) {
		t.Fatalf("respond call %s", c.Params)
	}
}

// A request cleared here (answered, the wait over, or expired), or never
// seen, answers a late reply with resolved, without calling Kiro.
func TestKiroRespondTombstoneResolved(t *testing.T) {
	n, srv, sub := kiroAskRig(t)
	srv.Ask("_kiro/userInput", "tc-t1", map[string]any{"sessionId": kiroSess, "toolCallId": "tc-t1", "question": "Which branch?"})
	nextKiro(t, sub, kiroSess)
	srv.Notify("_kiro/sessions/changed", map[string]any{"upserted": []map[string]any{{"sessionId": kiroSess, "status": "idle"}}, "deleted": []string{}})
	for {
		if d := nextKiro(t, sub, kiroSess); d["ask_cleared"] == "tc-t1" {
			break
		}
	}
	res, err := doCodex(t, n, "kiro.interaction.respond", map[string]any{"id": kiroSess, "tool_call_id": "tc-t1", "answer": "main"})
	if err != nil || !strings.Contains(string(res), `"resolved":true`) || !strings.Contains(string(res), `"answered":false`) {
		t.Fatalf("late answer to a cleared question: %s %v", res, err)
	}
	srv.Ask("_kiro/userInput", "tc-t2", map[string]any{"sessionId": kiroSess, "toolCallId": "tc-t2", "question": "Go on?"})
	for {
		if ask, _ := nextKiro(t, sub, kiroSess)["ask"].(map[string]any); ask["tool_call_id"] == "tc-t2" {
			break
		}
	}
	n.kiro.mu.Lock()
	a := n.kiro.asks["tc-t2"]
	a.at = a.at.Add(-kiroAskLife)
	n.kiro.asks["tc-t2"] = a
	n.kiro.mu.Unlock()
	n.kiroExpire()
	res, err = doCodex(t, n, "kiro.interaction.respond", map[string]any{"id": kiroSess, "tool_call_id": "tc-t2", "dismiss": true})
	if err != nil || !strings.Contains(string(res), `"resolved":true`) {
		t.Fatalf("late answer to an expired question: %s %v", res, err)
	}
	for _, tc := range []string{"tc-t2", "tc-never"} {
		res, err = doCodex(t, n, "kiro.interaction.respond", map[string]any{"id": kiroSess, "tool_call_id": tc, "answer": "x"})
		if err != nil || !strings.Contains(string(res), `"resolved":true`) {
			t.Fatalf("answer to %s: %s %v", tc, res, err)
		}
	}
	for _, c := range srv.Calls() {
		if c.Method == "_kiro/userInput/respond" {
			t.Fatalf("Kiro was called for a cleared request: %s", c.Params)
		}
	}
}
