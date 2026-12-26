package node

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/dsh"
	"github.com/Miks221/tether-public/internal/protocol"
)

const dshSess = "session-11111111-1111-4111-8111-111111111111"

func startDSHNode(t *testing.T, disabled bool) (*Node, *syncBuffer) {
	t.Helper()
	return startBridgeNodeLogs(t, func(c *config.Node) {
		c.DSH.Disabled = disabled
		if err := os.MkdirAll(c.Paths.Config, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(c.DSHBridgeKeyPath(), []byte(bridgeKeyHex+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	})
}

type fakeDSH struct {
	c     *websocket.Conn
	mu    sync.Mutex
	ops   []string
	reply func(op string, args json.RawMessage) (any, string)
}

func dialDSH(t *testing.T, n *Node, protocolNum int) *fakeDSH {
	t.Helper()
	return dialDSHSaying(t, n, protocolNum, nil)
}

// dialDSHSaying is dialDSH whose hello also carries extra.
func dialDSHSaying(t *testing.T, n *Node, protocolNum int, extra map[string]any) *fakeDSH {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, "ws://"+n.LocalAddr().String()+"/dsh-bridge", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.CloseNow() })
	ok, err := kiroHandshake(ctx, c, bridgeKeyHex, newNonce(t), protocolNum)
	if protocolNum == dsh.BridgeProtocol {
		if err != nil || !ok {
			t.Fatalf("handshake: %v %v", ok, err)
		}
		// the home must be an absolute path on the OS the test runs on (validDSHHello)
		said := map[string]any{"version": "0.1.0", "profile": "desktop", "home": filepath.Join(t.TempDir(), "dsh-home"), "harness_version": "0.2.0-rc.2"}
		for k, v := range extra {
			said[k] = v
		}
		if err := wsjson.Write(ctx, c, map[string]any{"hello": said}); err != nil {
			t.Fatal(err)
		}
	}
	b := &fakeDSH{c: c, reply: func(op string, _ json.RawMessage) (any, string) {
		switch op {
		case "list":
			return []map[string]any{{"id": dshSess, "title": "Build", "workspace": `C:\work\app`, "updated_at": int64(1800), "generating": false}}, ""
		case "read":
			return map[string]any{"bubbles": []any{}, "next_after_rowid": 0, "generating": false, "asks": []any{}, "title": "Build"}, ""
		case "send", "interrupt":
			return map[string]any{"accepted": true}, ""
		case "new":
			return map[string]any{"conversation": "session-33333333-3333-4333-8333-333333333333"}, ""
		case "answer":
			return map[string]any{"answered": true}, ""
		case "models":
			return map[string]any{
				"models": []any{map[string]any{
					"id": "deepseek-official/deepseek-flash", "display": "Flash",
					"efforts": []string{"off", "low", "high", "max"}, "default_effort": "high",
				}},
				"current": map[string]any{"model_id": "deepseek-official/deepseek-flash", "effort": "high"},
			}, ""
		case "status":
			return map[string]any{"sessions": 1}, ""
		default:
			return nil, "unsupported"
		}
	}}
	go b.read()
	return b
}

func (b *fakeDSH) read() {
	for {
		var m struct {
			ID   string          `json:"id"`
			Op   string          `json:"op"`
			Args json.RawMessage `json:"args"`
		}
		if wsjson.Read(context.Background(), b.c, &m) != nil {
			return
		}
		if m.ID == "" {
			continue
		}
		b.mu.Lock()
		b.ops = append(b.ops, m.Op+" "+string(m.Args))
		reply := b.reply
		b.mu.Unlock()
		result, errText := reply(m.Op, m.Args)
		msg := map[string]any{"id": m.ID, "ok": errText == ""}
		if errText == "" {
			msg["result"] = result
		} else {
			msg["error"] = errText
		}
		b.mu.Lock()
		_ = wsjson.Write(context.Background(), b.c, msg)
		b.mu.Unlock()
	}
}

func (b *fakeDSH) opsJoined() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.Join(b.ops, "\n")
}

func (b *fakeDSH) event(t *testing.T, data any) {
	t.Helper()
	if err := b.emit(data); err != nil {
		t.Fatal(err)
	}
}

// emit is event for any goroutine, the bridge's own reply included.
func (b *fakeDSH) emit(data any) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	return wsjson.Write(ctx, b.c, map[string]any{"op": "event", "data": data})
}

func TestDSHExecution(t *testing.T) {
	for _, supported := range []bool{false, true} {
		server, _ := startDSHNode(t, false)
		bridge := dialDSHSaying(t, server, dsh.BridgeProtocol, map[string]any{"execution": supported})
		waitFor(t, 2*time.Second, func() bool { return server.dshBridge() != nil })
		if _, err := call(t, server, "execution.set", `{"host":"dsh","mode":"workspace"}`); err != nil {
			t.Fatal(err)
		}
		_, err := doCodex(t, server, "dsh.conversation.new", map[string]any{"workspace": t.TempDir(), "prompt": "test", "execution": "full"})
		if !supported {
			if !isCode(err, protocol.CodeUnsupported) || strings.Contains(bridge.opsJoined(), "new ") {
				t.Fatal(err, bridge.opsJoined())
			}
		} else if err != nil || !strings.Contains(bridge.opsJoined(), `"execution":"workspace"`) {
			t.Fatal(err, bridge.opsJoined())
		}
	}
}

func TestDSHUnavailableWithoutBridge(t *testing.T) {
	n, _ := startDSHNode(t, false)
	_, err := doCodex(t, n, "dsh.conversations.list", map[string]any{})
	if !isCode(err, protocol.CodeUnavailable) || !strings.Contains(err.Error(), dshNotInstalled) {
		t.Fatalf("list: %v", err)
	}
	res, err := doCodex(t, n, "dsh.status", map[string]any{})
	if err != nil || !strings.Contains(string(res), `"connected":false`) || !strings.Contains(string(res), `"bridge_key":true`) {
		t.Fatalf("status %s %v", res, err)
	}
}

func TestDSHDownReasons(t *testing.T) {
	n, _ := startDSHNode(t, false)
	if _, err := doCodex(t, n, "dsh.conversations.list", map[string]any{}); !strings.Contains(err.Error(), dshNotInstalled) {
		t.Fatalf("not installed: %v", err)
	}
	installDSHBundle(t, n)
	prev := dshAppUp
	t.Cleanup(func() { dshAppUp = prev })
	dshAppUp = func(string) bool { return false }
	if _, err := doCodex(t, n, "dsh.conversations.list", map[string]any{}); err == nil || !strings.Contains(err.Error(), dshNotRunning) {
		t.Fatalf("not running: %v", err)
	}
	dshAppUp = func(string) bool { return true }
	if _, err := doCodex(t, n, "dsh.conversations.list", map[string]any{}); err == nil || !strings.Contains(err.Error(), dshBridgeStale) {
		t.Fatalf("current bundle, process up, bridge down: %v", err)
	}
	if err := os.WriteFile(filepath.Join(n.cfg.Paths.Config, "dsh-bridge", "index.js"), []byte("old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := doCodex(t, n, "dsh.conversations.list", map[string]any{}); err == nil || !strings.Contains(err.Error(), dshBridgeStale) {
		t.Fatalf("out of date: %v", err)
	}
}

func installDSHBundle(t *testing.T, n *Node) {
	t.Helper()
	home := t.TempDir()
	const profile = "desk"
	dir := filepath.Join(home, "profiles", profile)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	body := []byte("{\n  \"name\": \"dsh-profile-desk\",\n  \"dependencies\": {\"dsh-purge\": \"file:./keep\"},\n  \"dsh\": {\"profile\": {\"bundles\": [\"dsh-purge\"]}, \"desktopNextPlugins\": 1}\n}\n")
	if err := os.WriteFile(filepath.Join(dir, "package.json"), body, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := dsh.Install(n.cfg, home, profile); err != nil {
		t.Fatal(err)
	}
}

func TestDSHDisabled(t *testing.T) {
	n, _ := startDSHNode(t, true)
	_, err := doCodex(t, n, "dsh.conversations.list", map[string]any{})
	if !isCode(err, protocol.CodeUnsupported) {
		t.Fatalf("disabled list: %v", err)
	}
}

func TestDSHBridgeRefusesOriginAndBadProtocol(t *testing.T) {
	n, logs := startDSHNode(t, false)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, _, err := websocket.Dial(ctx, "ws://"+n.LocalAddr().String()+"/dsh-bridge", &websocket.DialOptions{
		HTTPHeader: http.Header{"Origin": {"https://evil.example"}},
	})
	if err == nil {
		t.Fatal("origin was accepted")
	}
	if !strings.Contains(logs.String(), `"reason":"origin"`) {
		t.Fatalf("log %s", logs.String())
	}
	c, _, err := websocket.Dial(ctx, "ws://"+n.LocalAddr().String()+"/dsh-bridge", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	if _, err := kiroHandshake(ctx, c, bridgeKeyHex, newNonce(t), dsh.BridgeProtocol+1); err == nil {
		t.Fatal("wrong protocol stayed open")
	}
	res, err := doCodex(t, n, "dsh.status", map[string]any{})
	if err != nil || !strings.Contains(string(res), `"problem":"outdated-bridge"`) {
		t.Fatalf("status %s %v", res, err)
	}
}

func TestDSHOpsEventsAndModelRefusal(t *testing.T) {
	n, logs := startDSHNode(t, false)
	b := dialDSH(t, n, dsh.BridgeProtocol)
	waitFor(t, 2*time.Second, func() bool {
		res, err := doCodex(t, n, "dsh.status", map[string]any{})
		return err == nil && strings.Contains(string(res), `"connected":true`) && strings.Contains(string(res), `"profile":"desktop"`)
	})
	sub := n.Hub.Subscribe(32)
	defer sub.Close()
	sub.Watch(dshSess, true)

	res, err := doCodex(t, n, "dsh.models", map[string]any{})
	if err != nil || !strings.Contains(string(res), `"default_effort":"high"`) || !strings.Contains(string(res), "deepseek-official/deepseek-flash") {
		t.Fatalf("models %s %v", res, err)
	}
	res, err = doCodex(t, n, "dsh.conversation.send", map[string]any{
		"id": dshSess, "text": "zebra-prompt-token", "model": "deepseek-official/deepseek-flash", "effort": "high",
	})
	if err != nil || !strings.Contains(string(res), `"sent":true`) {
		t.Fatalf("send %s %v", res, err)
	}
	if !strings.Contains(b.opsJoined(), `"model":"deepseek-official/deepseek-flash"`) || !strings.Contains(b.opsJoined(), `"effort":"high"`) {
		t.Fatalf("send op %s", b.opsJoined())
	}
	if strings.Contains(logs.String(), "zebra-prompt-token") {
		t.Fatal("the prompt was written to the log")
	}
	_, err = doCodex(t, n, "dsh.conversation.send", map[string]any{"id": dshSess, "text": "nope", "model": "other/nope"})
	if !isCode(err, protocol.CodeBadRequest) || !strings.Contains(err.Error(), "nothing was sent") {
		t.Fatalf("unknown model: %v", err)
	}
	_, err = doCodex(t, n, "dsh.conversation.send", map[string]any{"id": dshSess, "text": "nope", "effort": "medium"})
	if !isCode(err, protocol.CodeBadRequest) || !strings.Contains(err.Error(), "nothing was sent") {
		t.Fatalf("unknown effort: %v", err)
	}
	sends := 0
	for _, line := range strings.Split(b.opsJoined(), "\n") {
		if strings.HasPrefix(line, "send ") {
			sends++
		}
	}
	if sends != 1 {
		t.Fatalf("send calls %d\n%s", sends, b.opsJoined())
	}

	if d := nextDSH(t, sub); d["generating"] != true || d["action"] != "sent" {
		t.Fatalf("send event %v", d)
	}
	b.event(t, map[string]any{"kind": "generating", "id": dshSess, "generating": true})
	if d := nextDSH(t, sub); d["generating"] != true {
		t.Fatalf("generating event %v", d)
	}
	res, err = doCodex(t, n, "dsh.conversation.send", map[string]any{"id": dshSess, "text": "while busy"})
	if err != nil || !strings.Contains(string(res), `"queued":true`) {
		t.Fatalf("busy send: %s %v", res, err)
	}
	if sends = 0; true {
		for _, line := range strings.Split(b.opsJoined(), "\n") {
			if strings.HasPrefix(line, "send ") {
				sends++
			}
		}
		if sends != 1 {
			t.Fatalf("busy send called the bridge\n%s", b.opsJoined())
		}
	}

	b.event(t, map[string]any{"kind": "ask", "id": dshSess, "ask": map[string]any{
		"tool_call_id": "qcall", "kind": "question", "title": "Pick a color?", "options": []any{map[string]any{"name": "Red"}},
	}})
	if d := nextDSH(t, sub); d["ask"] == nil {
		t.Fatalf("ask event %v", d)
	}
	b.event(t, map[string]any{"kind": "title", "id": dshSess, "title": "Renamed"})
	sawTitle, sawChanged := false, false
	deadline := time.After(2 * time.Second)
	for !sawTitle || !sawChanged {
		select {
		case ev := <-sub.Events():
			if ev.Type == protocol.EventConversation && strings.Contains(string(ev.Data), `"title":"Renamed"`) {
				sawTitle = true
			}
			if ev.Type == protocol.EventConversationsChanged && strings.Contains(string(ev.Data), `"host":"dsh"`) {
				sawChanged = true
			}
		case <-deadline:
			t.Fatalf("title events title %v changed %v", sawTitle, sawChanged)
		}
	}

	ws := t.TempDir()
	if _, err := doCodex(t, n, "dsh.conversation.new", map[string]any{"workspace": ws, "prompt": "start", "model": "other/nope"}); err == nil || !strings.Contains(err.Error(), "nothing was sent") {
		t.Fatalf("new unknown model: %v", err)
	}
	if strings.Contains(b.opsJoined(), "\nnew ") || strings.HasPrefix(b.opsJoined(), "new ") {
		t.Fatalf("refused new called the bridge\n%s", b.opsJoined())
	}
	res, err = doCodex(t, n, "dsh.conversation.new", map[string]any{"workspace": ws, "prompt": "start"})
	if err != nil || !strings.Contains(string(res), "session-33333333-3333-4333-8333-333333333333") {
		t.Fatalf("new %s %v", res, err)
	}
	if _, err := doCodex(t, n, "dsh.conversation.interrupt", map[string]any{"id": dshSess}); err != nil {
		t.Fatal(err)
	}
	if _, err := doCodex(t, n, "dsh.interaction.respond", map[string]any{"id": dshSess, "tool_call_id": "qcall", "text": "Red"}); err != nil {
		t.Fatal(err)
	}
	if _, err := doCodex(t, n, "dsh.interaction.respond", map[string]any{"id": dshSess, "tool_call_id": "qcall", "dismiss": true}); !isCode(err, protocol.CodeBadRequest) {
		t.Fatalf("dismiss: %v", err)
	}
}

func TestDSHColdRowMissingReadAndUncontinuedQuestion(t *testing.T) {
	n, _ := startDSHNode(t, false)
	b := dialDSH(t, n, dsh.BridgeProtocol)
	waitFor(t, 2*time.Second, func() bool {
		res, err := doCodex(t, n, "dsh.status", map[string]any{})
		return err == nil && strings.Contains(string(res), `"connected":true`)
	})
	const cold = "session-77777777-7777-4777-8777-777777777777"
	const missing = "session-16161616-1616-4616-8616-161616161616"
	b.mu.Lock()
	b.reply = func(op string, _ json.RawMessage) (any, string) {
		switch op {
		case "list":
			return []map[string]any{{
				"id": cold, "title": "Past", "workspace": `C:\work\past`, "updated_at": int64(9), "generating": false,
			}}, ""
		case "read", "send":
			return nil, "not_found"
		case "answer":
			return nil, "not_continued"
		default:
			return map[string]any{}, ""
		}
	}
	b.mu.Unlock()
	list, err := doCodex(t, n, "dsh.conversations.list", map[string]any{"limit": 20})
	if err != nil || !strings.Contains(string(list), cold) || !strings.Contains(string(list), "Past") {
		t.Fatalf("cold list %s %v", list, err)
	}
	if _, err := doCodex(t, n, "dsh.conversation.read", map[string]any{"id": missing, "limit": 5}); err == nil || !strings.Contains(err.Error(), "no such") {
		t.Fatalf("missing read: %v", err)
	}
	if _, err := doCodex(t, n, "dsh.conversation.send", map[string]any{"id": missing, "text": "go"}); err == nil || !strings.Contains(err.Error(), "no such") {
		t.Fatalf("missing send: %v", err)
	}
	b.event(t, map[string]any{"kind": "ask", "id": dshSess, "ask": map[string]any{
		"tool_call_id": "qcall", "kind": "question", "title": "Pick a color?", "options": []any{map[string]any{"name": "Red"}},
	}})
	waitFor(t, 2*time.Second, func() bool {
		res, err := doCodex(t, n, "dsh.status", map[string]any{})
		return err == nil && strings.Contains(string(res), `"questions":1`)
	})
	if _, err := doCodex(t, n, "dsh.interaction.respond", map[string]any{"id": dshSess, "tool_call_id": "qcall", "text": "Red"}); err == nil || !strings.Contains(err.Error(), "not continued") {
		t.Fatalf("uncontinued: %v", err)
	}
	res, err := doCodex(t, n, "dsh.status", map[string]any{})
	if err != nil || !strings.Contains(string(res), `"questions":1`) {
		t.Fatalf("the card was cleared: %s %v", res, err)
	}
}

func TestDSHNotContinuedIsNotResolved(t *testing.T) {
	n, _ := startDSHNode(t, false)
	err := n.dshErr("dsh answer", dshSess, &errBridge{reason: "not_continued"})
	if !isCode(err, protocol.CodeBadRequest) || !strings.Contains(err.Error(), "not continued") {
		t.Fatal(err)
	}
}

func nextDSH(t *testing.T, sub *Sub) map[string]any {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		select {
		case ev := <-sub.Events():
			if ev.Type != protocol.EventConversation {
				continue
			}
			var d map[string]any
			if json.Unmarshal(ev.Data, &d) != nil || d["type"] != "dsh" {
				continue
			}
			return d
		case <-deadline:
			t.Fatal("no dsh event")
			return nil
		}
	}
}

// turnOver is how the bridge tells a turn of conversation id that started
// and ended with reason.
func turnOver(id, reason string) []map[string]any {
	return []map[string]any{
		{"kind": "generating", "id": id, "generating": true},
		{"kind": "generating", "id": id, "generating": false, "reason": reason},
	}
}

// beforeReply makes the fake bridge push events at the first call of op,
// before it answers that call, as the real one does for a turn DSH starts
// and ends before the call returns. The node applies them before it reads
// the reply.
func beforeReply(t *testing.T, b *fakeDSH, op string, events ...map[string]any) {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	base, done := b.reply, false
	b.reply = func(o string, args json.RawMessage) (any, string) {
		if o == op && !done {
			done = true
			for _, ev := range events {
				if err := b.emit(ev); err != nil {
					t.Error(err)
				}
			}
		}
		return base(o, args)
	}
}

// dshSentEvents are the events that told the sends to conv, oldest first.
func dshSentEvents(l *evLog, conv string) []map[string]any {
	var out []map[string]any
	for _, d := range l.data(conv, "dsh") {
		if d["action"] == "sent" {
			out = append(out, d)
		}
	}
	return out
}

// dshIdleAfterTurn checks that conversation id reads idle once the node has
// the reply to a send whose turn the bridge told over before it: the send's
// event, the queue's reading, the activity (now and in a subscribe's
// replay), and the host counts (cursor.status and hosts.changed).
func dshIdleAfterTurn(t *testing.T, n *Node, l *evLog, id string) {
	t.Helper()
	if gen, _ := n.dsh.busy(id); gen {
		t.Fatal("generating after a turn that ended before the send's reply")
	}
	if r := n.dshReading(context.Background(), id); r != readingIdle {
		t.Fatalf("the queue reads %v, want idle", r)
	}
	if got := n.hostSummary()[hostDSH]; got != (hostCounts{}) {
		t.Fatalf("cursor.status hosts.dsh %+v", got)
	}
	if a := n.activityOf(hostDSH, id); a != nil {
		t.Fatalf("activity %+v", *a)
	}
	if evs := n.activityReplay(id); len(evs) != 0 {
		t.Fatalf("a subscribe replays %d activity events", len(evs))
	}
	kiroWait(t, "the send's event", func() bool { return len(dshSentEvents(l, id)) > 0 })
	if sent := dshSentEvents(l, id); sent[len(sent)-1]["generating"] != false {
		t.Fatalf("the send's event %v", sent[len(sent)-1])
	}
	kiroWait(t, "the counts and the activity told", func() bool {
		hosts := l.hosts()
		return hosts != nil && hosts[hostDSH] == hostCounts{} && l.lastActivity(id) == actNull
	})
}

// A turn that starts and ends before the node has the bridge's reply to a
// send (a turn that fails at once can) leaves the conversation idle: the
// node's own mark must not land after that end. The next send goes straight
// out.
func TestDSHSendTurnOverBeforeTheReply(t *testing.T) {
	n, b := dshRig(t)
	l := collect(t, n, dshSess)
	beforeReply(t, b, "send", turnOver(dshSess, "error")...)
	res, err := doCodex(t, n, "dsh.conversation.send", map[string]any{"id": dshSess, "text": "fails at once"})
	if err != nil || !strings.Contains(string(res), `"sent":true`) {
		t.Fatalf("send %s %v", res, err)
	}
	dshIdleAfterTurn(t, n, l, dshSess)
	res, err = doCodex(t, n, "dsh.conversation.send", map[string]any{"id": dshSess, "text": "then this"})
	if err != nil || !strings.Contains(string(res), `"sent":true`) {
		t.Fatalf("the next send %s %v", res, err)
	}
	if got := dshSent(b); !slices.Equal(got, []string{"fails at once", "then this"}) {
		t.Fatalf("sent %v", got)
	}
}

// The same for a queued item's delivery: the conversation reads idle after
// it, so the queue goes on. After a normal end the next item goes by
// itself; a failed turn holds the queue, and the next item goes once a
// client's send lets it go.
func TestDSHQueueTurnOverBeforeTheReply(t *testing.T) {
	for _, reason := range []string{"completed", "error"} {
		t.Run(reason, func(t *testing.T) {
			n, b := dshRig(t)
			l := collect(t, n, dshSess)
			dshTurn(t, n, b, true, "")
			for i, text := range []string{"q-a", "q-b"} {
				res, err := doCodex(t, n, "dsh.conversation.send", map[string]any{"id": dshSess, "text": text})
				wantQueued(t, res, err, i+1)
			}
			beforeReply(t, b, "send", turnOver(dshSess, reason)...)
			dshTurn(t, n, b, false, "completed")
			kiroWait(t, "q-a delivered", func() bool { return len(dshSentEvents(l, dshSess)) > 0 })
			if reason == "error" {
				if !n.held(dshSess) {
					t.Fatal("a failed turn did not hold the queue")
				}
				dshIdleAfterTurn(t, n, l, dshSess)
				time.Sleep(10 * testSettle)
				if got := dshSent(b); !slices.Equal(got, []string{"q-a"}) {
					t.Fatalf("a held queue went on: %v", got)
				}
				res, err := doCodex(t, n, "dsh.conversation.send", map[string]any{"id": dshSess, "text": "q-c"})
				wantQueued(t, res, err, 0)
			}
			kiroWait(t, "q-b to go out", func() bool { return slices.Equal(dshSent(b), []string{"q-a", "q-b"}) })
			// q-a's turn was over before its reply; q-b's reply came before any turn of it: busy at once
			kiroWait(t, "q-b's event", func() bool { return len(dshSentEvents(l, dshSess)) == 2 })
			if sent := dshSentEvents(l, dshSess); sent[0]["generating"] != false || sent[1]["generating"] != true {
				t.Fatalf("the sends' events %v", sent)
			}
			if gen, _ := n.dsh.busy(dshSess); !gen {
				t.Fatal("idle right after q-b went out")
			}
			want := []string{}
			if reason == "error" {
				want = []string{"q-c"}
			}
			if got := texts(n.Queue.List(dshSess)); !slices.Equal(got, want) {
				t.Fatalf("queue %v", got)
			}
		})
	}
}

// The same for a new conversation: DSH tells it created, then its first
// turn starting and ending, before the bridge's reply names it.
func TestDSHNewTurnOverBeforeTheReply(t *testing.T) {
	n, b := dshRig(t)
	const fresh = "session-33333333-3333-4333-8333-333333333333" // what the fake bridge's new answers
	ws := t.TempDir()
	l := collect(t, n, fresh)
	created := map[string]any{"kind": "created", "id": fresh, "title": "", "workspace": ws, "updated_at": 1900, "generating": false}
	beforeReply(t, b, "new", append([]map[string]any{created}, turnOver(fresh, "error")...)...)
	res, err := doCodex(t, n, "dsh.conversation.new", map[string]any{"workspace": ws, "prompt": "fails at once"})
	if err != nil || !strings.Contains(string(res), fresh) {
		t.Fatalf("new %s %v", res, err)
	}
	dshIdleAfterTurn(t, n, l, fresh)
}

// The usual order: the bridge answers a send before it tells the turn. The
// conversation reads busy at once, so a send right after it queues; then the
// turn's own start and end decide, and the queued one goes.
func TestDSHSendReadsBusyBeforeTheTurnShows(t *testing.T) {
	n, b := dshRig(t)
	l := collect(t, n, dshSess)
	res, err := doCodex(t, n, "dsh.conversation.send", map[string]any{"id": dshSess, "text": "first"})
	if err != nil || !strings.Contains(string(res), `"sent":true`) {
		t.Fatalf("send %s %v", res, err)
	}
	if r := n.dshReading(context.Background(), dshSess); r != readingBusy {
		t.Fatalf("the queue reads %v right after a send, want busy", r)
	}
	if got := n.hostSummary()[hostDSH]; got != (hostCounts{Generating: 1}) {
		t.Fatalf("cursor.status hosts.dsh %+v", got)
	}
	if a := n.activityOf(hostDSH, dshSess); a == nil || *a != activityWorking {
		t.Fatalf("activity %v", a)
	}
	res, err = doCodex(t, n, "dsh.conversation.send", map[string]any{"id": dshSess, "text": "second"})
	wantQueued(t, res, err, 1)
	kiroWait(t, "the send's event", func() bool { return len(dshSentEvents(l, dshSess)) > 0 })
	if d := dshSentEvents(l, dshSess)[0]; d["generating"] != true {
		t.Fatalf("the send's event %v", d)
	}
	dshTurn(t, n, b, true, "")
	time.Sleep(10 * testSettle)
	if got := dshSent(b); !slices.Equal(got, []string{"first"}) {
		t.Fatalf("sent while the turn runs: %v", got)
	}
	dshTurn(t, n, b, false, "completed")
	waitFor(t, 2*time.Second, func() bool { return slices.Equal(dshSent(b), []string{"first", "second"}) })
}

// A DSH question is shown whole or, past the form budget, not at all: it is
// never cut, so there is nothing to approve from a part of it.
func TestDSHAskNeverCut(t *testing.T) {
	long := strings.Repeat("问", 3000)
	a := boundDSHAsk(dsh.Ask{ToolCallID: "q1", Kind: "question", Title: long, Detail: long, Options: []dsh.Option{{Name: long}}})
	if a.Oversize || a.Title != long || a.Detail != long || a.Options[0].Name != long {
		t.Fatalf("a long question was changed: oversize %v title %d", a.Oversize, len(a.Title))
	}
	huge := strings.Repeat("x", maxAskForm+1)
	b := boundDSHAsk(dsh.Ask{ToolCallID: "q2", Kind: "question", Title: huge, Options: []dsh.Option{{Name: "secret"}}})
	raw, _ := json.Marshal(b)
	if !b.Oversize || b.Title != "" || len(b.Options) != 0 || strings.Contains(string(raw), "secret") {
		t.Fatalf("oversize %s", raw)
	}
}
