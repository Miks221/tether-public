package node

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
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
	"github.com/Miks221/tether-public/internal/protocol"
)

var bridgeKeyHex = strings.Repeat("ab", 32)

// startBridgeNode runs a node with a bridge key on a random loopback port.
func startBridgeNode(t *testing.T, mods ...func(*config.Node)) *Node {
	t.Helper()
	n, _ := startBridgeNodeLogs(t, mods...)
	return n
}

func startBridgeNodeLogs(t *testing.T, mods ...func(*config.Node)) (*Node, *syncBuffer) {
	t.Helper()
	return startBridgeNodeWith(t, Options{}, mods...)
}

// startBridgeNodeWith is startBridgeNodeLogs with process options (a clock).
func startBridgeNodeWith(t *testing.T, opt Options, mods ...func(*config.Node)) (*Node, *syncBuffer) {
	t.Helper()
	return startBridgeNodeLogging(t, slog.LevelInfo, opt, mods...)
}

// startBridgeNodeLogging is startBridgeNodeWith logging from level up.
func startBridgeNodeLogging(t *testing.T, level slog.Level, opt Options, mods ...func(*config.Node)) (*Node, *syncBuffer) {
	t.Helper()
	cfg := testConfig(t)
	for _, m := range mods {
		m(&cfg)
	}
	if err := os.MkdirAll(cfg.Paths.Config, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg.BridgeKeyPath(), []byte(bridgeKeyHex+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	logs := &syncBuffer{}
	opt.Logger = slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: level}))
	n, err := New(cfg, opt)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeNode(t, n) })
	n.dispatchSettle = 0
	if err := n.Start(); err != nil {
		t.Fatal(err)
	}
	return n, logs
}

// closeNode closes n, then waits until none of its window connections and
// dispatches is still at work: Close does not wait for them, and they
// append to the events and queue files, which must be closed before the
// test's directory is removed (Windows refuses to delete an open file).
func closeNode(t *testing.T, n *Node) {
	t.Helper()
	n.Close()
	deadline := time.Now().Add(underLoad)
	for {
		n.mu.Lock()
		lines := len(n.sendLines)
		n.mu.Unlock()
		if lines == 0 && n.br.count() == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Logf("node closed with %d sends and %d windows still at work", lines, n.br.count())
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// workspaceURIPath is how the renderer reports a folder: the file URI path
// ("/C:/Users/me/proj" on Windows).
func workspaceURIPath(p string) string {
	s := filepath.ToSlash(p)
	if !strings.HasPrefix(s, "/") {
		s = "/" + s
	}
	return s
}

// fakeBridge plays the injected script: answers the challenge, reports state
// and answers ops from a handler (one at a time, or side by side like the
// real script once concurrent is set).
type fakeBridge struct {
	t          *testing.T
	c          *websocket.Conn
	labels     []string // button labels the node told the script to scan
	mu         sync.Mutex
	ops        []string
	state      BridgeState
	reply      func(op string, args json.RawMessage) (any, string)
	concurrent bool
}

// macHex is hex HMAC-SHA256 of msg under a hex key, computed here rather
// than with the node's helper.
func macHex(keyHex, msg string) string {
	k, _ := hex.DecodeString(keyHex)
	mac := hmac.New(sha256.New, k)
	mac.Write([]byte(msg))
	return hex.EncodeToString(mac.Sum(nil))
}

// proofHex is the proof a node holding keyHex owes a script.
func proofHex(keyHex, nonce, challenge string) string {
	return macHex(keyHex, "tether-node|"+nonce+"|"+challenge)
}

func newNonce(t *testing.T) string {
	t.Helper()
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

// bridgeAck is the node's acknowledgement of a script's answer.
type bridgeAck struct {
	OK     bool     `json:"ok"`
	Proof  string   `json:"proof"`
	Labels []string `json:"labels"`
}

// answerChallenge plays the script's half of the handshake: it answers the
// challenge with the key's HMAC, a nonce and the script version only, and
// reads the acknowledgement. dialBridge then names the window.
func answerChallenge(ctx context.Context, c *websocket.Conn, key, nonce string, hello BridgeHello) (string, bridgeAck, error) {
	var ch struct {
		Challenge string `json:"challenge"`
	}
	if err := wsjson.Read(ctx, c, &ch); err != nil {
		return "", bridgeAck{}, err
	}
	first := map[string]any{"hmac": macHex(key, ch.Challenge), "nonce": nonce, "bridge": bridgeProtocol, "hello": map[string]string{"version": hello.Version}}
	if err := wsjson.Write(ctx, c, first); err != nil {
		return ch.Challenge, bridgeAck{}, err
	}
	var ack bridgeAck
	err := wsjson.Read(ctx, c, &ack)
	return ch.Challenge, ack, err
}

func dialBridge(t *testing.T, n *Node, key string, hello BridgeHello) (*fakeBridge, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, "ws://"+n.LocalAddr().String()+"/bridge", &websocket.DialOptions{HTTPHeader: http.Header{"Origin": []string{"vscode-file://vscode-app"}}})
	if err != nil {
		return nil, err
	}
	nonce := newNonce(t)
	challenge, ack, err := answerChallenge(ctx, c, key, nonce, hello)
	if err != nil {
		c.CloseNow()
		return nil, err
	}
	// the real script trusts nothing before this proof checks out
	if !ack.OK || ack.Proof != proofHex(key, nonce, challenge) {
		c.CloseNow()
		return nil, fmt.Errorf("node acknowledgement without a valid proof (ok=%v)", ack.OK)
	}
	if err := wsjson.Write(ctx, c, map[string]any{"hello": hello}); err != nil {
		c.CloseNow()
		return nil, err
	}
	fb := &fakeBridge{t: t, c: c, labels: ack.Labels}
	go fb.loop()
	t.Cleanup(func() { c.CloseNow() })
	return fb, nil
}

func (fb *fakeBridge) loop() {
	for {
		var req struct {
			ID   string          `json:"id"`
			Op   string          `json:"op"`
			Args json.RawMessage `json:"args"`
		}
		if err := wsjson.Read(context.Background(), fb.c, &req); err != nil {
			return
		}
		fb.mu.Lock()
		fb.ops = append(fb.ops, req.Op+" "+string(req.Args))
		reply, concurrent := fb.reply, fb.concurrent
		fb.mu.Unlock()
		answer := func() {
			var result any = map[string]bool{"done": true}
			errText := ""
			if reply != nil {
				result, errText = reply(req.Op, req.Args)
			}
			msg := map[string]any{"id": req.ID, "ok": errText == ""}
			if errText != "" {
				msg["error"] = errText
			} else {
				msg["result"] = result
			}
			_ = wsjson.Write(context.Background(), fb.c, msg)
		}
		if concurrent {
			go answer()
		} else {
			answer()
		}
	}
}

func (fb *fakeBridge) send(st BridgeState) {
	fb.mu.Lock()
	fb.state = st
	fb.mu.Unlock()
	if err := wsjson.Write(context.Background(), fb.c, map[string]any{"op": "state", "data": st}); err != nil {
		fb.t.Logf("state write: %v", err)
	}
}

func (fb *fakeBridge) opList() []string {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	return append([]string(nil), fb.ops...)
}

// Spec: 无密钥连接 — no answer or a wrong answer is cut off within 2 s.
func TestBridgeRejectsWithoutTheKey(t *testing.T) {
	n := startBridgeNode(t)
	for name, answer := range map[string]func(context.Context, *websocket.Conn, string) error{
		"silent": func(context.Context, *websocket.Conn, string) error { return nil },
		// well-formed nonces: the hmac alone must get these refused
		"wrong hmac": func(ctx context.Context, c *websocket.Conn, ch string) error {
			return wsjson.Write(ctx, c, map[string]string{"hmac": strings.Repeat("00", 32), "nonce": strings.Repeat("cd", 32)})
		},
		"wrong key": func(ctx context.Context, c *websocket.Conn, ch string) error {
			mac := hmac.New(sha256.New, []byte("not the key"))
			mac.Write([]byte(ch))
			return wsjson.Write(ctx, c, map[string]string{"hmac": hex.EncodeToString(mac.Sum(nil)), "nonce": strings.Repeat("cd", 32)})
		},
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		c, _, err := websocket.Dial(ctx, "ws://"+n.LocalAddr().String()+"/bridge", nil)
		if err != nil {
			cancel()
			t.Fatalf("%s: dial: %v", name, err)
		}
		var ch struct {
			Challenge string `json:"challenge"`
		}
		if err := wsjson.Read(ctx, c, &ch); err != nil || len(ch.Challenge) != 64 {
			t.Fatalf("%s: challenge %q %v", name, ch.Challenge, err)
		}
		start := time.Now()
		_ = answer(ctx, c, ch.Challenge)
		// a command sent now must not be accepted; the read must end in a close
		_ = wsjson.Write(ctx, c, map[string]any{"op": "state", "data": map[string]any{"active_conversation": "c1", "generating": true}})
		var any json.RawMessage
		err = wsjson.Read(ctx, c, &any)
		if err == nil || time.Since(start) > 2500*time.Millisecond {
			t.Fatalf("%s: connection still open after %v (%s, %v)", name, time.Since(start), any, err)
		}
		cancel()
		c.CloseNow()
		if n.Generating("c1") || n.br.Connected() {
			t.Fatalf("%s: unauthenticated input was accepted", name)
		}
	}
}

// A script that holds the key but speaks another bridge protocol (one
// installed by an earlier tether build) gets no proof, and the log says to
// apply the patch again.
func TestBridgeRefusesAnOutdatedScript(t *testing.T) {
	n, logs := startBridgeNodeLogs(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, "ws://"+n.LocalAddr().String()+"/bridge", &websocket.DialOptions{HTTPHeader: http.Header{"Origin": []string{"vscode-file://vscode-app"}}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	var ch struct {
		Challenge string `json:"challenge"`
	}
	if err := wsjson.Read(ctx, c, &ch); err != nil {
		t.Fatal(err)
	}
	// the earlier answer: right key, no bridge protocol number
	if err := wsjson.Write(ctx, c, map[string]any{"hmac": macHex(bridgeKeyHex, ch.Challenge), "nonce": newNonce(t), "hello": BridgeHello{WindowID: 1, Version: "3.23.12"}}); err != nil {
		t.Fatal(err)
	}
	var frame json.RawMessage
	if err := wsjson.Read(ctx, c, &frame); err == nil {
		t.Fatalf("an outdated script got an answer: %s", frame)
	}
	// the key is checked first: without it the same old answer is only "auth"
	c2, _, err := websocket.Dial(ctx, "ws://"+n.LocalAddr().String()+"/bridge", &websocket.DialOptions{HTTPHeader: http.Header{"Origin": []string{"vscode-file://vscode-app"}}})
	if err != nil {
		t.Fatal(err)
	}
	defer c2.CloseNow()
	if err := wsjson.Read(ctx, c2, &ch); err != nil {
		t.Fatal(err)
	}
	if err := wsjson.Write(ctx, c2, map[string]any{"hmac": macHex(strings.Repeat("cd", 32), ch.Challenge), "nonce": newNonce(t), "hello": BridgeHello{WindowID: 2}}); err != nil {
		t.Fatal(err)
	}
	if err := wsjson.Read(ctx, c2, &frame); err == nil {
		t.Fatalf("a wrong key got an answer: %s", frame)
	}
	waitFor(t, time.Second, func() bool { return strings.Count(logs.String(), `"msg":"bridge refused"`) >= 2 })
	if got := strings.Count(logs.String(), `"reason":"outdated-script"`); got != 1 {
		t.Fatalf("outdated-script logged %d times; the wrong key must be logged as auth: %s", got, logs.String())
	}
	if !strings.Contains(logs.String(), `"reason":"auth"`) {
		t.Fatalf("the wrong key must be logged as auth: %s", logs.String())
	}
	if n.br.Connected() {
		t.Fatal("an outdated script was registered")
	}
	waitFor(t, time.Second, func() bool { return strings.Contains(logs.String(), `"reason":"outdated-script"`) })
	if !strings.Contains(logs.String(), "tether cursor patch apply") {
		t.Fatalf("the log must say how to fix it: %s", logs.String())
	}
}

// The node registers a window only once the script, having checked the
// node's proof, names it; a script that never does is dropped.
func TestBridgeWindowIsRegisteredOnlyOnceNamed(t *testing.T) {
	n, logs := startBridgeNodeLogs(t)
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, "ws://"+n.LocalAddr().String()+"/bridge", &websocket.DialOptions{HTTPHeader: http.Header{"Origin": []string{"vscode-file://vscode-app"}}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	nonce := newNonce(t)
	challenge, ack, err := answerChallenge(ctx, c, bridgeKeyHex, nonce, BridgeHello{Version: "3.23.12"})
	if err != nil || !ack.OK || ack.Proof != proofHex(bridgeKeyHex, nonce, challenge) {
		t.Fatalf("handshake: %+v %v", ack, err)
	}
	time.Sleep(200 * time.Millisecond)
	if n.br.Connected() {
		t.Fatal("a window that has not named itself must not be registered")
	}
	start := time.Now()
	var frame json.RawMessage
	if err := wsjson.Read(ctx, c, &frame); err == nil {
		t.Fatalf("connection still open: %s", frame)
	}
	if took := time.Since(start); took > bridgeNameTimeout+time.Second {
		t.Fatalf("closed after %v", took)
	}
	if n.br.Connected() {
		t.Fatal("a window that never named itself was registered")
	}
	waitFor(t, time.Second, func() bool { return strings.Contains(logs.String(), `"reason":"no-window-hello"`) })
}

// A script answer whose nonce is not 64 lowercase hex digits is refused
// like a wrong hmac: no proof, no window, the connection closed.
func TestBridgeRefusesAMalformedNonce(t *testing.T) {
	n := startBridgeNode(t)
	for _, nonce := range []string{
		"",
		"abc",
		strings.Repeat("AB", 32),
		strings.Repeat("ab", 31) + "a",
		strings.Repeat("ab", 33),
		strings.Repeat("zz", 32),
		strings.Repeat("a", 31) + "|" + strings.Repeat("b", 32),
		strings.Repeat("ab", 32) + "\n",
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		c, _, err := websocket.Dial(ctx, "ws://"+n.LocalAddr().String()+"/bridge", nil)
		if err != nil {
			cancel()
			t.Fatalf("nonce %q: dial: %v", nonce, err)
		}
		_, ack, err := answerChallenge(ctx, c, bridgeKeyHex, nonce, BridgeHello{WindowID: 1})
		cancel()
		c.CloseNow()
		if err == nil || ack.OK || ack.Proof != "" || websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
			t.Fatalf("nonce %q: want a refusal, got %+v %v", nonce, ack, err)
		}
	}
	if n.br.Connected() {
		t.Fatal("no window may be registered")
	}
}

// The node's proof is HMAC(key, "tether-node|" + nonce + "|" + challenge): it
// changes with either input and never equals a script's answer.
func TestBridgeProofBindsNonceAndChallenge(t *testing.T) {
	n := startBridgeNode(t)
	handshake := func(nonce string) (challenge, proof string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		c, _, err := websocket.Dial(ctx, "ws://"+n.LocalAddr().String()+"/bridge", nil)
		if err != nil {
			t.Fatal(err)
		}
		defer c.CloseNow()
		challenge, ack, err := answerChallenge(ctx, c, bridgeKeyHex, nonce, BridgeHello{WindowID: 1})
		if err != nil || !ack.OK {
			t.Fatalf("handshake: %+v %v", ack, err)
		}
		return challenge, ack.Proof
	}
	n1, n2 := newNonce(t), newNonce(t)
	c1, p1 := handshake(n1)
	c2, p2 := handshake(n1) // same nonce, fresh challenge
	c3, p3 := handshake(n2)
	if p1 != proofHex(bridgeKeyHex, n1, c1) || p2 != proofHex(bridgeKeyHex, n1, c2) || p3 != proofHex(bridgeKeyHex, n2, c3) {
		t.Fatal(`the proof must be HMAC(key, "tether-node|" + nonce + "|" + challenge)`)
	}
	if c1 == c2 || p1 == p2 {
		t.Fatal("the proof must change with the challenge")
	}
	if p3 == proofHex(bridgeKeyHex, n1, c3) {
		t.Fatal("the proof must change with the nonce")
	}
	for _, p := range []string{p1, p2, p3} {
		for _, c := range []string{c1, c2, c3} {
			if p == macHex(bridgeKeyHex, c) {
				t.Fatal("a proof must never equal a script's answer to a challenge")
			}
		}
	}
}

func TestBridgeRefusesForeignOrigins(t *testing.T) {
	n := startBridgeNode(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, resp, err := websocket.Dial(ctx, "ws://"+n.LocalAddr().String()+"/bridge", &websocket.DialOptions{HTTPHeader: http.Header{"Origin": []string{"https://evil.example"}}})
	if err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("foreign origin: %v %v", resp, err)
	}
}

func TestBridgeStateDrivesUIAndStatus(t *testing.T) {
	n := startBridgeNode(t)
	fb, err := dialBridge(t, n, bridgeKeyHex, BridgeHello{Workspace: "/C:/w/proj", WindowID: 1, Version: "3.23.12"})
	if err != nil {
		t.Fatal(err)
	}
	sub := n.Hub.Subscribe(32)
	defer sub.Close()
	sub.Watch("c1", true)
	fb.send(BridgeState{Active: "c1", Generating: true, InputReady: true, Focused: true})
	waitFor(t, time.Second, func() bool { return n.Generating("c1") && n.br.Connected() })
	ev := nextOf(t, sub, protocol.EventConversation)
	if !strings.Contains(string(ev.Data), `"type":"ui"`) || !strings.Contains(string(ev.Data), `"generating":true`) {
		t.Fatalf("ui event %s", ev.Data)
	}
	st := status(t, n)
	if !st.BridgeConnected || st.ActiveConversation != "c1" || st.ActiveConversationSource != "bridge" || !st.Generating {
		t.Fatalf("status %+v", st)
	}
	if !n.Health().BridgeConnected {
		t.Fatal("healthz must show the bridge")
	}
	fb.c.CloseNow()
	waitFor(t, 2*time.Second, func() bool { return !n.br.Connected() })
	if n.Generating("c1") {
		t.Fatal("a gone window must not leave its conversation marked generating")
	}
}

func TestBridgeSendOpensTheConversationFirst(t *testing.T) {
	n := startBridgeNode(t)
	fb, err := dialBridge(t, n, bridgeKeyHex, BridgeHello{Workspace: "/C:/w/proj", WindowID: 1})
	if err != nil {
		t.Fatal(err)
	}
	fb.reply = func(op string, args json.RawMessage) (any, string) {
		if op == "open_conversation" {
			var a struct {
				ID string `json:"id"`
			}
			_ = json.Unmarshal(args, &a)
			go fb.send(BridgeState{Active: a.ID, InputReady: true, Focused: true})
		}
		return map[string]bool{"done": true}, ""
	}
	fb.send(BridgeState{Active: "c-other", InputReady: true, Focused: true})
	waitFor(t, time.Second, func() bool { return n.br.Connected() })
	r := send(t, n, `{"id":"c-target","text":"hello"}`)
	if !r.Sent {
		t.Fatalf("send %+v", r)
	}
	ops := fb.opList()
	if len(ops) != 2 || !strings.HasPrefix(ops[0], `open_conversation {"id":"c-target"}`) || !strings.HasPrefix(ops[1], `send {"conversation":"c-target","text":"hello"}`) {
		t.Fatalf("ops %v", ops)
	}
	// already in front: one op
	r = send(t, n, `{"id":"c-target","text":"again"}`)
	if ops := fb.opList(); !r.Sent || len(ops) != 3 || !strings.HasPrefix(ops[2], "send") {
		t.Fatalf("ops %v", ops)
	}
	// the script finds the conversation generating (busy): the message is
	// queued, not refused
	fb.mu.Lock()
	fb.reply = func(string, json.RawMessage) (any, string) { return nil, "busy" }
	fb.mu.Unlock()
	if r := send(t, n, `{"id":"c-target","text":"x"}`); !r.Queued || r.Position != 1 || n.Queue.Len("c-target") != 1 {
		t.Fatalf("busy bridge: %+v", r)
	}
}

// A send op without an answer in time may have been carried out: Send says
// errSendUnanswered. A timeout while the conversation was still being opened
// typed nothing and stays a plain timeout.
func TestBridgeSendTellsAnUnansweredSendFromAnUnopenedConversation(t *testing.T) {
	n := startBridgeNode(t)
	fb, err := dialBridge(t, n, bridgeKeyHex, BridgeHello{WindowID: 1, Version: "3.23.12"})
	if err != nil {
		t.Fatal(err)
	}
	gone := make(chan struct{})
	t.Cleanup(func() { close(gone) })
	fb.mu.Lock()
	fb.concurrent = true
	fb.reply = func(string, json.RawMessage) (any, string) { <-gone; return nil, "gone" } // never in time
	fb.mu.Unlock()
	fb.send(BridgeState{Active: "c1", InputReady: true, Focused: true})
	waitFor(t, time.Second, func() bool { return n.br.count() == 1 && n.br.list()[0].snapshot().Active == "c1" })
	for _, tc := range []struct {
		conv       string
		unanswered bool
	}{{"c1", true}, {"c2", false}} {
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		err := n.br.Send(ctx, tc.conv, "hello", "", "")
		cancel()
		if !errors.Is(err, errBridgeTimeout) || errors.Is(err, errSendUnanswered) != tc.unanswered {
			t.Fatalf("%s: %v", tc.conv, err)
		}
	}
	ops := fb.opList()
	if len(ops) != 2 || ops[0] != `send {"conversation":"c1","text":"hello"}` || ops[1] != `open_conversation {"id":"c2"}` {
		t.Fatalf("ops %v", ops)
	}
}

// Spec: 生成中发两条 — the node had no sign that the conversation is
// generating (no hooks, another one in front). Once the window has it in
// front the script answers busy: the message joins the queue and goes out
// when the turn ends.
func TestBusyBridgeQueuesTheMessage(t *testing.T) {
	n := startBridgeNode(t)
	fb, err := dialBridge(t, n, bridgeKeyHex, BridgeHello{Workspace: "/C:/w/proj", WindowID: 1})
	if err != nil {
		t.Fatal(err)
	}
	fb.mu.Lock()
	fb.reply = func(op string, _ json.RawMessage) (any, string) {
		fb.mu.Lock()
		generating := fb.state.Generating
		fb.mu.Unlock()
		switch {
		case op == "open_conversation":
			go fb.send(BridgeState{Active: "c2", Generating: true, InputReady: true, Focused: true})
		case op == "send" && generating:
			return nil, "busy"
		}
		return map[string]bool{"done": true}, ""
	}
	fb.mu.Unlock()
	fb.send(BridgeState{Active: "c1", InputReady: true, Focused: true})
	waitFor(t, time.Second, func() bool { return n.br.Connected() })
	if r := send(t, n, `{"id":"c2","text":"after the turn"}`); !r.Queued || r.Position != 1 {
		t.Fatalf("busy: %+v", r)
	}
	fb.send(BridgeState{Active: "c2", InputReady: true, Focused: true}) // the turn ended
	waitFor(t, n.idleGrace+underLoad, func() bool { return len(fb.opList()) == 3 })
	want := `send {"conversation":"c2","text":"after the turn"}`
	if ops := fb.opList(); !strings.HasPrefix(ops[0], `open_conversation {"id":"c2"}`) || ops[1] != want || ops[2] != want || n.Queue.Len("c2") != 0 {
		t.Fatalf("ops %v", ops)
	}
}

func TestOpenAndContinueGoThroughTheBridge(t *testing.T) {
	n := startBridgeNode(t)
	fb, err := dialBridge(t, n, bridgeKeyHex, BridgeHello{Workspace: "/C:/w/proj", WindowID: 1})
	if err != nil {
		t.Fatal(err)
	}
	fb.reply = func(op string, args json.RawMessage) (any, string) {
		if op == "open_conversation" {
			go fb.send(BridgeState{Active: "c9", InputReady: true, Focused: true})
		}
		return map[string]bool{"done": true}, ""
	}
	fb.send(BridgeState{Active: "c1", InputReady: true, Focused: true})
	waitFor(t, time.Second, func() bool { return n.br.Connected() })
	if _, err := call(t, n, "conversation.open", `{"id":"c9"}`); err != nil {
		t.Fatal(err)
	}
	res, err := call(t, n, "agent.continue", `{"id":"c9"}`)
	if err != nil {
		t.Fatal(err)
	}
	if m := res.(map[string]any); m["action"] != "continue" {
		t.Fatalf("continue result %v", res)
	}
	ops := fb.opList()
	if !strings.HasPrefix(ops[len(ops)-1], `send {"conversation":"c9","text":"继续"}`) {
		t.Fatalf("continue must send 继续: %v", ops)
	}
	if _, err := call(t, n, "conversation.open", `{"id":"bad:id"}`); code(err) != protocol.CodeBadRequest {
		t.Fatalf("bad id: %v", err)
	}
}

func TestNewChatUsesTheBridgeWindowForTheWorkspace(t *testing.T) {
	n := startBridgeNode(t)
	fc := &fakeCursor{running: true}
	n.SetCursor(fc)
	n.newChatDelay = 0
	ws := t.TempDir()
	one, err := dialBridge(t, n, bridgeKeyHex, BridgeHello{Workspace: "/C:/elsewhere", WindowID: 1})
	if err != nil {
		t.Fatal(err)
	}
	two, err := dialBridge(t, n, bridgeKeyHex, BridgeHello{Workspace: workspaceURIPath(ws), WindowID: 2})
	if err != nil {
		t.Fatal(err)
	}
	two.reply = func(op string, _ json.RawMessage) (any, string) {
		return map[string]string{"conversation": "c-new"}, ""
	}
	one.send(BridgeState{Active: "c1", InputReady: true, Focused: true})
	two.send(BridgeState{Active: "c2", InputReady: true})
	waitFor(t, time.Second, func() bool { return n.br.count() == 2 })
	res, err := call(t, n, "conversation.new", `{"workspace":`+jsonString(ws)+`,"prompt":"draft the README"}`)
	if err != nil {
		t.Fatal(err)
	}
	m := res.(map[string]any)
	if m["opened"] != true || m["conversation"] != "c-new" || m["needs_confirmation"] == true {
		t.Fatalf("result %v", m)
	}
	if ops := two.opList(); len(ops) != 1 || !strings.HasPrefix(ops[0], `new_chat {"text":"draft the README"}`) {
		t.Fatalf("window 2 ops %v", ops)
	}
	if len(one.opList()) != 0 || len(fc.urls) != 0 {
		t.Fatal("the other window and the deeplink must stay untouched")
	}
	// bridge says not-found -> deeplink fallback with Cursor's confirmation
	two.reply = func(string, json.RawMessage) (any, string) { return nil, "not-found" }
	res, err = call(t, n, "conversation.new", `{"workspace":`+jsonString(ws)+`,"prompt":"second"}`)
	if err != nil || res.(map[string]any)["needs_confirmation"] != true || len(fc.urls) != 1 {
		t.Fatalf("fallback: %v %v %v", res, err, fc.urls)
	}
}
