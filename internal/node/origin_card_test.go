package node

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/kiro"
	"github.com/Miks221/tether-public/internal/protocol"
	"github.com/Miks221/tether-public/internal/webpush"
)

const (
	childCursor = "c-child"
	childDSH    = "session-33333333-3333-4333-8333-333333333333" // what the fake DSH bridge's new answers
)

var fromCodex = &Origin{Host: hostCodex, ID: codexBusy}

func readGrants(t *testing.T, n *Node, action, conv string) map[string]any {
	t.Helper()
	res, err := n.Do(context.Background(), Caller{}, action, json.RawMessage(`{"id":"`+conv+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(res)
	var page struct {
		Delegation map[string]any `json:"delegation"`
	}
	_ = json.Unmarshal(raw, &page)
	return page.Delegation
}

func grantOf(t *testing.T, grants map[string]any, card string) (bool, string) {
	t.Helper()
	g, ok := grants[card].(map[string]any)
	if !ok {
		t.Fatalf("no delegation for %s in %v", card, grants)
	}
	tok, _ := g["token"].(string)
	return g["delegable"] == true, tok
}

func glassAsks(fb *fakeBridge, asks ...CursorAsk) {
	fb.send(BridgeState{Active: "c-front", InputReady: true, Focused: true, Glass: true, GlassReady: true, Asks: asks})
}

func cursorAgentAnswer(n *Node, conv, card, token string) (any, error) {
	raw, _ := json.Marshal(map[string]any{"id": conv, "tool_call_id": card, "answers": map[string][]string{"q1": {"o1"}}, "agent": "codex:" + codexBusy, "token": token})
	return n.Do(context.Background(), Caller{}, "cursor.ask.respond", raw)
}

func answeredOps(fb *fakeBridge) int {
	k := 0
	for _, op := range fb.opList() {
		if strings.HasPrefix(op, "answer_question ") {
			k++
		}
	}
	return k
}

// A form an older script cut reaches the read as not the agent's, with no
// token, and an agent's answer to it is refused.
func TestCursorAskTruncatedNotDelegable(t *testing.T) {
	n := startBridgeNode(t)
	n.SetHistory(&fakeHistory{})
	fb := glassBridge(t, n, nil)
	n.keepOrigin(hostCursor, childCursor, t.TempDir(), fromCodex)
	cut := testAsk(childCursor, "tc-cut")
	cut.Truncated = true
	glassAsks(fb, cut)
	waitFor(t, time.Second, func() bool { return len(n.cursorAsks(childCursor)) == 1 })
	if ok, tok := grantOf(t, readGrants(t, n, "conversation.read", childCursor), "tc-cut"); ok || tok != "" {
		t.Fatalf("a cut form: delegable %v token %q", ok, tok)
	}
	_, err := cursorAgentAnswer(n, childCursor, "tc-cut", "anything")
	wantCode(t, err, protocol.CodeUnsupported, "phone")
	if answeredOps(fb) != 0 {
		t.Fatalf("ops %v", fb.opList())
	}
}

// A card that goes and comes back with the same id and content gets a new
// token; the old one is refused, as is one past its life or another card's.
func TestAgentTokenLifecycle(t *testing.T) {
	n := startBridgeNode(t)
	n.SetHistory(&fakeHistory{})
	fb := glassBridge(t, n, nil)
	n.keepOrigin(hostCursor, childCursor, t.TempDir(), fromCodex)
	a, b := testAsk(childCursor, "tc-a"), testAsk(childCursor, "tc-b")
	glassAsks(fb, a, b)
	waitFor(t, time.Second, func() bool { return len(n.cursorAsks(childCursor)) == 2 })
	grants := readGrants(t, n, "conversation.read", childCursor)
	_, tokA := grantOf(t, grants, "tc-a")
	_, tokB := grantOf(t, grants, "tc-b")
	if tokA == "" || tokB == "" || tokA == tokB {
		t.Fatalf("tokens %q %q", tokA, tokB)
	}
	_, err := cursorAgentAnswer(n, childCursor, "tc-b", tokA)
	wantCode(t, err, protocol.CodeBadRequest, "token")

	glassAsks(fb, b)
	waitFor(t, time.Second, func() bool { return len(n.cursorAsks(childCursor)) == 1 })
	glassAsks(fb, a, b)
	waitFor(t, time.Second, func() bool { return len(n.cursorAsks(childCursor)) == 2 })
	_, err = cursorAgentAnswer(n, childCursor, "tc-a", tokA)
	wantCode(t, err, protocol.CodeBadRequest, "token")
	_, again := grantOf(t, readGrants(t, n, "conversation.read", childCursor), "tc-a")
	if again == "" || again == tokA {
		t.Fatalf("token after the card came back: %q (was %q)", again, tokA)
	}

	n.org.mu.Lock()
	k := originKey(hostCursor, childCursor) + ":tc-b"
	old := n.org.toks[k]
	old.at = old.at.Add(-cardTokenLife - time.Minute)
	n.org.toks[k] = old
	n.org.mu.Unlock()
	_, err = cursorAgentAnswer(n, childCursor, "tc-b", tokB)
	wantCode(t, err, protocol.CodeBadRequest, "token")
	if _, fresh := grantOf(t, readGrants(t, n, "conversation.read", childCursor), "tc-b"); fresh == tokB {
		t.Fatal("an expired token was handed out again")
	}
	if answeredOps(fb) != 0 {
		t.Fatalf("ops %v", fb.opList())
	}
}

// Kiro drops a question's token with the card.
func TestKiroTokenDroppedWithCard(t *testing.T) {
	n, srv, sub := kiroAskRig(t)
	n.keepOrigin(hostKiro, kiroSess, t.TempDir(), fromCodex)
	ask := map[string]any{"sessionId": kiroSess, "toolCallId": "tc-q", "question": "Which branch?"}
	srv.Ask("_kiro/userInput", "tc-q", ask)
	nextKiro(t, sub, kiroSess)
	_ = n.cardToken(hostKiro, kiroSess, "tc-q", "d")
	srv.Notify("_kiro/sessions/changed", map[string]any{"upserted": []map[string]any{{"sessionId": kiroSess, "status": "idle"}}, "deleted": []string{}})
	for {
		if d := nextKiro(t, sub, kiroSess); d["ask_cleared"] == "tc-q" {
			break
		}
	}
	n.org.mu.Lock()
	_, kept := n.org.toks[originKey(hostKiro, kiroSess)+":tc-q"]
	n.org.mu.Unlock()
	if kept {
		t.Fatal("the token outlived the card")
	}
}

// The bridge makes the chat and sends its first message in one call: a
// card the first turn raises before the call returns still belongs to the
// agent that asked, so an agent's answer to it meets the token check.
func TestBridgeNewOriginBeforeFirstCard(t *testing.T) {
	n := startBridgeNode(t)
	var answer struct {
		sync.Mutex
		err  error
		done bool
	}
	var fb *fakeBridge
	fb = glassBridge(t, n, func(op string, _ json.RawMessage) (any, string) {
		if op != "new_chat" {
			return map[string]bool{"done": true}, ""
		}
		glassAsks(fb, testAsk(childCursor, "tc-first"))
		for deadline := time.Now().Add(time.Second); len(n.cursorAsks(childCursor)) == 0 && time.Now().Before(deadline); {
			time.Sleep(5 * time.Millisecond)
		}
		go func() {
			_, err := cursorAgentAnswer(n, childCursor, "tc-first", "guess")
			answer.Lock()
			answer.err, answer.done = err, true
			answer.Unlock()
		}()
		time.Sleep(100 * time.Millisecond)
		return map[string]string{"conversation": childCursor}, ""
	})
	res, err := call(t, n, "conversation.new", `{"prompt":"start","from":"codex:`+codexBusy+`"}`)
	if err != nil || res.(map[string]any)["conversation"] != childCursor {
		t.Fatalf("new %v %v", res, err)
	}
	waitFor(t, 2*time.Second, func() bool { answer.Lock(); defer answer.Unlock(); return answer.done })
	wantCode(t, answer.err, protocol.CodeBadRequest, "token")
	if answeredOps(fb) != 0 {
		t.Fatalf("ops %v", fb.opList())
	}
}

// The same for DSH, whose cards no agent may answer.
func TestDSHNewOriginBeforeFirstCard(t *testing.T) {
	n, b := dshRig(t)
	ws := t.TempDir()
	var answer struct {
		sync.Mutex
		err  error
		done bool
	}
	b.mu.Lock()
	base := b.reply
	b.reply = func(op string, args json.RawMessage) (any, string) {
		if op != "new" {
			return base(op, args)
		}
		_ = b.emit(map[string]any{"kind": "created", "id": childDSH, "title": "", "workspace": ws, "updated_at": 1900, "generating": true})
		_ = b.emit(map[string]any{"kind": "ask", "id": childDSH, "ask": map[string]any{
			"tool_call_id": "q-first", "kind": "question", "title": "Pick a color?", "options": []any{map[string]any{"name": "Red"}},
		}})
		for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
			n.dsh.mu.Lock()
			_, ok := n.dsh.asks[childDSH]["q-first"]
			n.dsh.mu.Unlock()
			if ok {
				break
			}
		}
		go func() {
			_, err := doCodex(t, n, "dsh.interaction.respond", map[string]any{"id": childDSH, "tool_call_id": "q-first", "text": "Red", "agent": "codex:" + codexBusy})
			answer.Lock()
			answer.err, answer.done = err, true
			answer.Unlock()
		}()
		time.Sleep(100 * time.Millisecond)
		return base(op, args)
	}
	b.mu.Unlock()
	res, err := doCodex(t, n, "dsh.conversation.new", map[string]any{"workspace": ws, "prompt": "start", "from": "codex:" + codexBusy})
	if err != nil || !strings.Contains(string(res), childDSH) {
		t.Fatalf("new %s %v", res, err)
	}
	waitFor(t, 2*time.Second, func() bool { answer.Lock(); defer answer.Unlock(); return answer.done })
	wantCode(t, answer.err, protocol.CodeUnsupported, "phone")
	if strings.Contains(b.opsJoined(), "answer ") {
		t.Fatalf("the agent's answer reached DSH\n%s", b.opsJoined())
	}
}

// A push for a card that comes while a `new` with an origin is under way
// waits for its record.
func TestConvPushWaitsForPendingOrigin(t *testing.T) {
	home := codexTestHome(t)
	n, _ := newQueueNode(t, codexQueueConfig(t, home))
	inbox := newPushInbox(t)
	phone := pairConfirmDevice(t, n, capability.DefaultSet())
	pushTo(t, n, inbox, inbox.sub(phone.Device, "/p"))
	made := n.pendOrigin(hostDSH, fromCodex)
	n.convPush(webpush.KindAsk, hostDSH, "d1", "")
	time.Sleep(50 * time.Millisecond)
	made.keep("d1", "/w")
	made.end()
	got := inbox.waitPushes(t, 1)
	if m := got[0].msg; m.Origin != hostCodex {
		t.Fatalf("push %+v", m)
	}
}

// A push waits for a `new` under way only briefly, then goes out without
// an origin.
func TestConvPushWaitBounded(t *testing.T) {
	was := originPushWait
	originPushWait = 200 * time.Millisecond
	t.Cleanup(func() { originPushWait = was })
	n, _ := newQueueNode(t, codexQueueConfig(t, codexTestHome(t)))
	inbox := newPushInbox(t)
	phone := pairConfirmDevice(t, n, capability.DefaultSet())
	pushTo(t, n, inbox, inbox.sub(phone.Device, "/p"))
	made := n.pendOrigin(hostDSH, fromCodex)
	defer made.end()
	n.convPush(webpush.KindAsk, hostDSH, "d-other", "")
	waitFor(t, 2*time.Second, func() bool { return len(inbox.all()) == 1 })
	if m := inbox.all()[0].msg; m.Origin != "" {
		t.Fatalf("push %+v", m)
	}
}

// dshAsk shows a question card in DSH conversation conv.
func dshAsk(t *testing.T, n *Node, b *fakeDSH, conv, card string) {
	t.Helper()
	_ = b.emit(map[string]any{"kind": "created", "id": conv, "title": "", "workspace": t.TempDir(), "updated_at": 1900, "generating": true})
	_ = b.emit(map[string]any{"kind": "ask", "id": conv, "ask": map[string]any{
		"tool_call_id": card, "kind": "question", "title": "Pick a color?", "options": []any{map[string]any{"name": "Red"}},
	}})
	waitFor(t, time.Second, func() bool {
		n.dsh.mu.Lock()
		defer n.dsh.mu.Unlock()
		_, ok := n.dsh.asks[conv][card]
		return ok
	})
}

func dshAnswer(n *Node, ctx context.Context, conv, card, agent string) error {
	args := map[string]any{"id": conv, "tool_call_id": card, "text": "Red"}
	if agent != "" {
		args["agent"] = agent
	}
	raw, _ := json.Marshal(args)
	_, err := n.Do(ctx, Caller{}, "dsh.interaction.respond", raw)
	return err
}

// Of two `new` calls under way on one host, the one that records first
// wakes the answers of its conversation at once.
func TestOriginWaitWakesPerConversation(t *testing.T) {
	n, b := dshRig(t)
	dshAsk(t, n, b, childDSH, "q-a")
	a, other := n.pendOrigin(hostDSH, fromCodex), n.pendOrigin(hostDSH, fromCodex)
	defer other.end()
	got := make(chan error, 1)
	go func() { got <- dshAnswer(n, context.Background(), childDSH, "q-a", "codex:"+codexBusy) }()
	time.Sleep(50 * time.Millisecond)
	a.keep(childDSH, t.TempDir())
	a.end()
	select {
	case err := <-got:
		wantCode(t, err, protocol.CodeUnsupported, "phone")
	case <-time.After(2 * time.Second):
		t.Fatal("the answer still waits for the other `new`")
	}
}

// An agent's answer that outwaits a `new` under way, or whose request
// ends first, is refused for now and goes nowhere.
func TestOriginWaitTimeoutRefuses(t *testing.T) {
	n, b := dshRig(t)
	dshAsk(t, n, b, childDSH, "q-a")
	made := n.pendOrigin(hostDSH, fromCodex)
	defer made.end()
	was := originPendWait
	originPendWait = 200 * time.Millisecond
	err := dshAnswer(n, context.Background(), childDSH, "q-a", "codex:"+codexBusy)
	originPendWait = was
	wantCode(t, err, protocol.CodeUnavailable, "origin not settled")

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	got := make(chan error, 1)
	go func() { got <- dshAnswer(n, ctx, childDSH, "q-a", "codex:"+codexBusy) }()
	select {
	case err := <-got:
		wantCode(t, err, protocol.CodeUnavailable, "origin not settled")
	case <-time.After(2 * time.Second):
		t.Fatal("the wait outlived its request")
	}
	if strings.Contains(b.opsJoined(), "answer ") {
		t.Fatalf("the agent's answer reached DSH\n%s", b.opsJoined())
	}
}

// The owner's answer never waits on a `new` and is never refused for one.
func TestOwnerAnswerNeverWaits(t *testing.T) {
	n, b := dshRig(t)
	dshAsk(t, n, b, childDSH, "q-a")
	made := n.pendOrigin(hostDSH, fromCodex)
	defer made.end()
	start := time.Now()
	if err := dshAnswer(n, context.Background(), childDSH, "q-a", ""); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("the owner's answer waited %v", d)
	}
	if !strings.Contains(b.opsJoined(), "answer ") {
		t.Fatalf("the owner's answer did not reach DSH\n%s", b.opsJoined())
	}
}

// A DSH `new` that fails after its first card came leaves the host
// unsettled: an agent's answer there is refused for now, the owner's goes.
func TestDSHFailedNewUnsettled(t *testing.T) {
	n, b := dshRig(t)
	b.mu.Lock()
	base := b.reply
	b.reply = func(op string, args json.RawMessage) (any, string) {
		if op != "new" {
			return base(op, args)
		}
		_ = b.emit(map[string]any{"kind": "created", "id": childDSH, "title": "", "workspace": "/w", "updated_at": 1900, "generating": true})
		_ = b.emit(map[string]any{"kind": "ask", "id": childDSH, "ask": map[string]any{
			"tool_call_id": "q-first", "kind": "question", "title": "Pick a color?", "options": []any{map[string]any{"name": "Red"}},
		}})
		time.Sleep(100 * time.Millisecond)
		return nil, "the window went away"
	}
	b.mu.Unlock()
	if _, err := doCodex(t, n, "dsh.conversation.new", map[string]any{"workspace": t.TempDir(), "prompt": "start", "from": "codex:" + codexBusy}); err == nil {
		t.Fatal("new did not fail")
	}
	waitFor(t, time.Second, func() bool {
		n.dsh.mu.Lock()
		defer n.dsh.mu.Unlock()
		_, ok := n.dsh.asks[childDSH]["q-first"]
		return ok
	})
	err := dshAnswer(n, context.Background(), childDSH, "q-first", "codex:"+codexBusy)
	wantCode(t, err, protocol.CodeUnavailable, "origin not settled")
	if strings.Contains(b.opsJoined(), "answer ") {
		t.Fatalf("the agent's answer reached DSH\n%s", b.opsJoined())
	}
	if err := dshAnswer(n, context.Background(), childDSH, "q-first", ""); err != nil {
		t.Fatal(err)
	}
}

// The same for a bridge `new` that fails after its first card came.
func TestBridgeFailedNewUnsettled(t *testing.T) {
	n := startBridgeNode(t)
	var fb *fakeBridge
	fb = glassBridge(t, n, func(op string, _ json.RawMessage) (any, string) {
		if op != "new_chat" {
			return map[string]bool{"done": true}, ""
		}
		glassAsks(fb, testAsk(childCursor, "tc-first"))
		for deadline := time.Now().Add(time.Second); len(n.cursorAsks(childCursor)) == 0 && time.Now().Before(deadline); {
			time.Sleep(5 * time.Millisecond)
		}
		return nil, "failed: the prompt box is gone"
	})
	if _, err := call(t, n, "conversation.new", `{"prompt":"start","from":"codex:`+codexBusy+`"}`); err == nil {
		t.Fatal("new did not fail")
	}
	_, err := cursorAgentAnswer(n, childCursor, "tc-first", "guess")
	wantCode(t, err, protocol.CodeUnavailable, "origin not settled")
	if answeredOps(fb) != 0 {
		t.Fatalf("ops %v", fb.opList())
	}
	raw, _ := json.Marshal(map[string]any{"id": childCursor, "tool_call_id": "tc-first", "answers": map[string][]string{"q1": {"o1"}}})
	if _, err := n.Do(context.Background(), Caller{}, "cursor.ask.respond", raw); err != nil {
		t.Fatal(err)
	}
	if answeredOps(fb) != 1 {
		t.Fatalf("ops %v", fb.opList())
	}
}

// The unsettled window ends with its time, by the node's clock.
func TestOriginUnsettledExpires(t *testing.T) {
	n, _ := newCodexNodeLogs(t)
	now := time.Now()
	n.now = func() time.Time { return now }
	n.pendOrigin(hostDSH, fromCodex).end()
	check := func() error {
		return n.checkAgentAnswer(context.Background(), hostDSH, "d-x", "q", askInfo{host: hostDSH}, "", "codex:"+codexBusy, "", true)
	}
	wantCode(t, check(), protocol.CodeUnavailable, "origin not settled")
	n.now = func() time.Time { return now.Add(originUnsettled + time.Minute) }
	if err := check(); err != nil {
		t.Fatalf("after the window: %v", err)
	}
}

// An agent's late answer to a card already settled elsewhere is resolved,
// before any check of what the agent may answer.
func TestDSHLateAgentAnswerResolved(t *testing.T) {
	n, b := dshRig(t)
	n.keepOrigin(hostDSH, dshSess, t.TempDir(), fromCodex)
	res, err := doCodex(t, n, "dsh.interaction.respond", map[string]any{"id": dshSess, "tool_call_id": "gone-1", "text": "Red", "agent": "codex:" + codexBusy, "token": "T"})
	if err != nil || !strings.Contains(string(res), `"resolved":true`) {
		t.Fatalf("late answer: %s %v", res, err)
	}
	if strings.Contains(b.opsJoined(), "answer ") {
		t.Fatalf("the agent's answer reached DSH\n%s", b.opsJoined())
	}
}

func TestKiroLateAgentAnswerResolved(t *testing.T) {
	n, srv, sub := kiroAskRig(t)
	n.keepOrigin(hostKiro, kiroSess, t.TempDir(), fromCodex)
	agent := func(card string) {
		t.Helper()
		res, err := doCodex(t, n, "kiro.interaction.respond", map[string]any{"id": kiroSess, "tool_call_id": card, "answer": "main", "agent": "codex:" + codexBusy, "token": "T"})
		if err != nil || !strings.Contains(string(res), `"resolved":true`) {
			t.Fatalf("late answer to %s: %s %v", card, res, err)
		}
	}
	srv.Notify("_kiro/sessions/changed", map[string]any{"upserted": []map[string]any{{"sessionId": kiroSess, "status": "idle"}}, "deleted": []string{}})
	kiroWait(t, "the window reports the conversation", func() bool {
		n.kiro.mu.Lock()
		defer n.kiro.mu.Unlock()
		_, ok := n.kiro.live[kiroSess]
		return ok
	})
	agent("tc-never")
	srv.Ask("_kiro/userInput", "tc-old", map[string]any{"sessionId": kiroSess, "toolCallId": "tc-old", "question": "Which branch?"})
	nextKiro(t, sub, kiroSess)
	srv.Notify("_kiro/sessions/changed", map[string]any{"upserted": []map[string]any{{"sessionId": kiroSess, "status": "idle"}}, "deleted": []string{}})
	for {
		if d := nextKiro(t, sub, kiroSess); d["ask_cleared"] == "tc-old" {
			break
		}
	}
	agent("tc-old")
	for _, c := range srv.Calls() {
		if c.Method == "_kiro/userInput/respond" {
			t.Fatalf("Kiro was called: %s", c.Params)
		}
	}
}

// Expired records leave the file when it is loaded.
func TestOriginPrunedOnLoad(t *testing.T) {
	n, _ := newCodexNodeLogs(t)
	old := Origin{Host: hostCodex, ID: codexBusy, At: time.Now().Add(-originLife - time.Hour)}
	fresh := Origin{Host: hostCodex, ID: codexBusy, At: time.Now()}
	raw, _ := json.Marshal(map[string]Origin{"kiro:old": old, "kiro:fresh": fresh})
	if err := os.WriteFile(n.cfg.OriginsPath(), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := n.originOf(hostKiro, "fresh"); !ok {
		t.Fatal("fresh record lost")
	}
	got, _ := os.ReadFile(n.cfg.OriginsPath())
	if strings.Contains(string(got), "kiro:old") || !strings.Contains(string(got), "kiro:fresh") {
		t.Fatalf("file after load: %s", got)
	}
}

// Molten drops a card's token when the card is answered or leaves the table.
func TestMoltenTokenDroppedWithCard(t *testing.T) {
	n, _ := newCodexNodeLogs(t)
	tb := n.moltenCards()
	if !tb.use() {
		t.Fatal("no card table")
	}
	tb.mu.Lock()
	for _, id := range []string{"m-answered", "m-unlisted"} {
		tb.by[id] = &moltenCard{id: id, conv: childCursor}
		tb.order = append(tb.order, id)
	}
	tb.mu.Unlock()
	kept := func(id string) bool {
		n.org.mu.Lock()
		defer n.org.mu.Unlock()
		_, ok := n.org.toks[originKey(hostCursor, childCursor)+":"+id]
		return ok
	}
	_ = n.cardToken(hostCursor, childCursor, "m-answered", "d")
	_ = n.cardToken(hostCursor, childCursor, "m-unlisted", "d")
	n.moltenTombstone("m-answered")
	if kept("m-answered") || !kept("m-unlisted") {
		t.Fatalf("after an answer: answered %v unlisted %v", kept("m-answered"), kept("m-unlisted"))
	}
	n.moltenDropUnlisted(map[string]bool{})
	if kept("m-unlisted") {
		t.Fatal("the token outlived its card")
	}
}

// Losing the control plane clears the whole table: a card restored with
// the same id and content gets a new token, and the old one is refused.
func TestMoltenTableClearRevokesTokens(t *testing.T) {
	n, _ := newCodexNodeLogs(t)
	tb := n.moltenCards()
	if !tb.use() {
		t.Fatal("no card table")
	}
	n.keepOrigin(hostCursor, childCursor, t.TempDir(), fromCodex)
	put := func() {
		tb.mu.Lock()
		tb.by["m-q"] = &moltenCard{id: "m-q", conv: childCursor, digest: "d", ask: &CursorAsk{}}
		tb.order = append(tb.order, "m-q")
		tb.mu.Unlock()
	}
	put()
	old := n.cardToken(hostCursor, childCursor, "m-q", "d")
	n.moltenDropCards()
	put()
	if fresh := n.cardToken(hostCursor, childCursor, "m-q", "d"); fresh == old {
		t.Fatal("the restored card kept its token")
	}
	err := n.checkAgentAnswer(context.Background(), hostCursor, childCursor, "m-q", askInfo{host: hostCursor, question: true}, "d", "codex:"+codexBusy, old, true)
	wantCode(t, err, protocol.CodeBadRequest, "token")
}

// An answer while the conversation's Kiro window is away is refused for
// now: the window may still wait on the request. Back, the window is not
// told the request again, so while the conversation still waits the answer
// is refused; once it waits on nothing the request is resolved.
func TestKiroAnswerWhileWindowAway(t *testing.T) {
	n, srv, _ := kiroAskRig(t)
	srv.SetSessions(map[string]any{"sessionId": kiroSess, "title": "t", "updatedAt": "2026-10-23T01:00:00Z", "_meta": map[string]any{"kiro": map[string]any{"status": "waiting_on_user"}}})
	srv.Notify("_kiro/sessions/changed", map[string]any{"upserted": []map[string]any{{"sessionId": kiroSess, "status": "waiting_on_user"}}, "deleted": []string{}})
	srv.Ask("_kiro/userInput", "tc-q", map[string]any{"sessionId": kiroSess, "toolCallId": "tc-q", "question": "Which branch?"})
	waitFor(t, time.Second, func() bool {
		n.kiro.mu.Lock()
		defer n.kiro.mu.Unlock()
		_, ok := n.kiro.asks["tc-q"]
		return ok
	})
	n.kiro.mu.Lock()
	m := n.kiro.windows[srv.Port].mux
	n.kiro.mu.Unlock()
	m.Close()
	kiroWait(t, "the window went away", func() bool { return kiroConnected(n) == 0 })
	answer := func() (json.RawMessage, error) {
		return doCodex(t, n, "kiro.interaction.respond", map[string]any{"id": kiroSess, "tool_call_id": "tc-q", "answer": "main"})
	}
	_, err := answer()
	wantCode(t, err, protocol.CodeUnavailable, "not connected")

	n.kiro.mu.Lock()
	n.kiro.windows[srv.Port].retryAt = time.Time{}
	n.kiro.mu.Unlock()
	n.kiroDialDue()
	kiroWait(t, "the window connected again", func() bool { return kiroConnected(n) == 1 })
	_, err = answer()
	wantCode(t, err, protocol.CodeUnavailable, "waits on a request")

	srv.Resolve("tc-q")
	srv.Notify("_kiro/sessions/changed", map[string]any{"upserted": []map[string]any{{"sessionId": kiroSess, "status": "in_progress"}}, "deleted": []string{}})
	kiroWait(t, "the conversation runs again", func() bool { return kiro.Busy(n.kiro.status(kiroSess)) })
	res, err := answer()
	if err != nil || !strings.Contains(string(res), `"resolved":true`) {
		t.Fatalf("after the window came back: %s %v", res, err)
	}
	for _, c := range srv.Calls() {
		if c.Method == "_kiro/userInput/respond" {
			t.Fatalf("Kiro was called: %s", c.Params)
		}
	}
}

// A tomb pushed out by newer ones leaves a late answer refused while the
// window is away, never resolved by default; one kept is resolved.
func TestKiroTombPushedOut(t *testing.T) {
	n, srv, _ := kiroAskRig(t)
	srv.Notify("_kiro/sessions/changed", map[string]any{"upserted": []map[string]any{{"sessionId": kiroSess, "status": "waiting_on_user"}}, "deleted": []string{}})
	kiroWait(t, "the conversation waits", func() bool { return kiro.Waiting(n.kiro.status(kiroSess)) })
	now := time.Now()
	n.kiro.mu.Lock()
	m := n.kiro.windows[srv.Port].mux
	n.kiro.tombs["tc-old"] = kiroTomb{conv: kiroSess, until: now.Add(time.Minute)}
	for i := len(n.kiro.tombs); i < maxKiroAsks; i++ {
		n.kiro.tombs[fmt.Sprintf("tc-%d", i)] = kiroTomb{conv: "other", until: now.Add(kiroAskLife)}
	}
	n.kiro.buryLocked(kiroAsk{Ask: kiro.Ask{ToolCallID: "tc-new", Session: kiroSess}, at: now})
	_, kept := n.kiro.tombs["tc-old"]
	n.kiro.mu.Unlock()
	if kept {
		t.Fatal("the tomb ending first was kept")
	}
	m.Close()
	kiroWait(t, "the window went away", func() bool { return kiroConnected(n) == 0 })
	_, err := doCodex(t, n, "kiro.interaction.respond", map[string]any{"id": kiroSess, "tool_call_id": "tc-old", "answer": "x"})
	wantCode(t, err, protocol.CodeUnavailable, "not connected")
	res, err := doCodex(t, n, "kiro.interaction.respond", map[string]any{"id": kiroSess, "tool_call_id": "tc-new", "answer": "x"})
	if err != nil || !strings.Contains(string(res), `"resolved":true`) {
		t.Fatalf("answer to the tomb just made: %s %v", res, err)
	}
}

// A request that does not fit leaves its conversation's requests unknown:
// an answer to one the node does not have is refused, not resolved, until
// the conversation waits on nothing.
func TestKiroAskTableFull(t *testing.T) {
	n, srv, _ := kiroAskRig(t)
	srv.Notify("_kiro/sessions/changed", map[string]any{"upserted": []map[string]any{{"sessionId": kiroSess, "status": "in_progress"}}, "deleted": []string{}})
	kiroWait(t, "the conversation runs", func() bool { return kiro.Busy(n.kiro.status(kiroSess)) })
	n.kiro.mu.Lock()
	for i := len(n.kiro.asks); i < maxKiroAsks; i++ {
		id := fmt.Sprintf("tc-full-%d", i)
		n.kiro.asks[id] = kiroAsk{Ask: kiro.Ask{ToolCallID: id, Session: "other"}, at: time.Now()}
	}
	n.kiro.mu.Unlock()
	srv.Ask("_kiro/userInput", "tc-lost", map[string]any{"sessionId": kiroSess, "toolCallId": "tc-lost", "question": "Which branch?"})
	srv.Notify("_kiro/sessions/changed", map[string]any{"upserted": []map[string]any{{"sessionId": kiroSess, "status": "waiting_on_user"}}, "deleted": []string{}})
	kiroWait(t, "the conversation waits", func() bool { return kiro.Waiting(n.kiro.status(kiroSess)) })
	answer := func() (json.RawMessage, error) {
		return doCodex(t, n, "kiro.interaction.respond", map[string]any{"id": kiroSess, "tool_call_id": "tc-lost", "answer": "main"})
	}
	_, err := answer()
	wantCode(t, err, protocol.CodeUnavailable, "waits on a request")
	srv.Resolve("tc-lost")
	srv.Notify("_kiro/sessions/changed", map[string]any{"upserted": []map[string]any{{"sessionId": kiroSess, "status": "idle"}}, "deleted": []string{}})
	kiroWait(t, "the wait is over", func() bool { return !kiro.Waiting(n.kiro.status(kiroSess)) })
	if res, err := answer(); err != nil || !strings.Contains(string(res), `"resolved":true`) {
		t.Fatalf("after the wait: %s %v", res, err)
	}
}

// A window that connects: a conversation its list or what came meanwhile
// shows waiting has unknown requests, in either order; one neither shows
// waiting does not, unless something was dropped.
func TestKiroConnectedMarksWaiting(t *testing.T) {
	cases := []struct {
		name         string
		list, merged string
		dropped      bool
		unknown      bool
	}{
		{"list waits, newer status idle", "waiting_on_user", "idle", false, true},
		{"list idle, newer status waits", "idle", "waiting_on_user", false, true},
		{"both wait", "waiting_on_user", "waiting_on_user", false, true},
		{"neither waits", "in_progress", "idle", false, false},
		{"neither waits, something dropped", "idle", "idle", true, true},
	}
	for _, c := range cases {
		h := &kiroHost{live: map[string]kiroLive{kiroSess: {status: c.merged, port: 7}}, away: map[string]int{}}
		h.connectedLocked(7, []kiro.LiveSession{{ID: kiroSess, Status: c.list}, {ID: "not-live", Status: "waiting_on_user"}}, c.dropped)
		if _, got := h.away[kiroSess]; got != c.unknown {
			t.Errorf("%s: unknown %v, want %v", c.name, got, c.unknown)
		}
		if _, got := h.away["not-live"]; got {
			t.Errorf("%s: a conversation the node does not keep was marked", c.name)
		}
	}
}

// The node's sweep drops expired records and tokens, by its clock, with no
// read or save to set it off.
func TestOriginSwept(t *testing.T) {
	n, _ := newCodexNodeLogs(t)
	now := time.Now()
	n.now = func() time.Time { return now }
	n.keepOrigin(hostKiro, "k-old", "/w", fromCodex)
	_ = n.cardToken(hostKiro, "k-old", "tc", "d")
	n.now = func() time.Time { return now.Add(originLife + time.Hour) }
	n.sweepOrigins()
	got, _ := os.ReadFile(n.cfg.OriginsPath())
	if strings.Contains(string(got), "k-old") {
		t.Fatalf("file after the sweep: %s", got)
	}
	n.org.mu.Lock()
	left := len(n.org.toks)
	n.org.mu.Unlock()
	if left != 0 {
		t.Fatalf("%d tokens left", left)
	}
}
