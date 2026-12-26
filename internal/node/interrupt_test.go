package node

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/protocol"
)

// clickingBridge is a fake script that accepts every op.
func clickingBridge(t *testing.T, n *Node) *fakeBridge {
	t.Helper()
	return clickingBridgeAs(t, n, BridgeHello{WindowID: 1, Version: "3.23.12"})
}

// clickingBridgeAs is clickingBridge naming its window with hello.
func clickingBridgeAs(t *testing.T, n *Node, hello BridgeHello) *fakeBridge {
	t.Helper()
	fb, err := dialBridge(t, n, bridgeKeyHex, hello)
	if err != nil {
		t.Fatal(err)
	}
	fb.mu.Lock()
	fb.reply = func(string, json.RawMessage) (any, string) { return map[string]bool{"done": true}, "" }
	fb.mu.Unlock()
	return fb
}

func (fb *fakeBridge) show(active string, cards ...Card) {
	fb.send(BridgeState{Active: active, Focused: true, InputReady: true, Cards: cards})
}

// nextInterrupt waits for the next interrupt or approval event.
func nextInterrupt(t *testing.T, s *Sub) (interruptEvent, protocol.Event) {
	t.Helper()
	deadline := time.After(underLoad)
	for {
		select {
		case ev, ok := <-s.Events():
			if !ok {
				t.Fatal("subscription closed")
			}
			var d interruptEvent
			if ev.Type == protocol.EventConversation && json.Unmarshal(ev.Data, &d) == nil && (d.Type == eventInterrupt || d.Type == eventApproval) {
				return d, ev
			}
		case <-deadline:
			t.Fatalf("no interrupt or approval event within %v", underLoad)
		}
	}
}

func clicks(fb *fakeBridge) []string {
	var out []string
	for _, op := range fb.opList() {
		if strings.HasPrefix(op, "click ") {
			out = append(out, strings.TrimPrefix(op, "click "))
		}
	}
	return out
}

var networkResumeCard = Card{ID: "n1", Conversation: "c1", Text: "Connection failed The connection failed 3 times. Please check your network connection and try again.", Buttons: []string{"Resume", "Reload Window"}}

// Spec: 网络错误自动恢复 — Resume is pressed and interrupt{network, resume}
// recorded, at most policy.network_resume_limit times per turn.
func TestNetworkCardIsResumedWithinTheTurnBudget(t *testing.T) {
	n, logs := startBridgeNodeLogs(t, func(c *config.Node) { c.Policy.NetworkResumeLimit = 2 })
	fb := clickingBridge(t, n)
	sub := n.Hub.Subscribe(64) // watches nothing: interrupts reach every subscriber
	defer sub.Close()
	for round := 1; round <= 2; round++ {
		fb.show("c1", networkResumeCard)
		ev, raw := nextInterrupt(t, sub)
		if ev.Class != "network" || ev.Action != "resume" || !ev.Auto || ev.CardID != "n1" || raw.Conversation != "c1" {
			t.Fatalf("round %d: %+v %s", round, ev, raw.Data)
		}
		fb.show("c1")
	}
	fb.show("c1", networkResumeCard)
	ev, _ := nextInterrupt(t, sub)
	if ev.Action != "notify" || ev.Reason != "limit" || ev.Text == "" || len(ev.Buttons) != 2 {
		t.Fatalf("over the limit the card goes to the clients: %+v", ev)
	}
	if got := strings.Join(clicks(fb), " "); got != `{"card_id":"n1","label":"Resume"} {"card_id":"n1","label":"Resume"}` {
		t.Fatalf("clicks %s", got)
	}
	// a completed turn restores the budget
	hook(t, n, "stop", `{"conversation_id":"c1","status":"completed","loop_count":0}`)
	fb.show("c1")
	fb.show("c1", networkResumeCard)
	if ev, _ := nextInterrupt(t, sub); ev.Action != "resume" {
		t.Fatalf("after a completed turn: %+v", ev)
	}
	if strings.Contains(logs.String(), "network connection") {
		t.Fatal("card text must not reach the log")
	}
	for _, op := range fb.opList() {
		if strings.Contains(op, "Reload Window") {
			t.Fatalf("Reload Window must never be pressed: %s", op)
		}
	}
}

func TestNetworkCardWithoutResumeSendsContinue(t *testing.T) {
	n := startBridgeNode(t)
	fb := clickingBridge(t, n)
	sub := n.Hub.Subscribe(64)
	defer sub.Close()
	fb.show("c1", Card{ID: "n2", Conversation: "c1", Text: "Connection failed The connection stalled. Please try again.", Buttons: []string{"Reload Window"}})
	ev, _ := nextInterrupt(t, sub)
	if ev.Class != "network" || ev.Action != "continue" || !ev.Auto {
		t.Fatalf("%+v", ev)
	}
	if ops := fb.opList(); len(ops) != 1 || ops[0] != `send {"conversation":"c1","text":"继续"}` {
		t.Fatalf("ops %v", ops)
	}
}

// Spec: 账单问题 — interrupt{billing} reaches every subscriber and nothing on
// a billing or quota card is pressed, automatically or on request. With
// auto-resume on, a billing stop of a conversation the node saw run gets
// 继续 instead, in the slow lane and at most three times; a quota card, and
// a billing card of a conversation the node did not see run, get nothing.
func TestBillingAndQuotaAreNeverPressed(t *testing.T) {
	n := startBridgeNode(t, func(c *config.Node) { c.Policy.AutoAcceptModelTerms = true })
	fb := clickingBridge(t, n)
	watcher, other := n.Hub.Subscribe(64), n.Hub.Subscribe(64)
	defer watcher.Close()
	defer other.Close()
	watcher.Watch("c2", true)
	billing, quota := billingCard, quotaCard
	billing.Conversation, quota.Conversation = "c1", "c1"
	fb.show("c1", billing, quota)
	for _, s := range []*Sub{watcher, other} {
		got := map[string]interruptEvent{}
		for i := 0; i < 2; i++ {
			ev, _ := nextInterrupt(t, s)
			got[ev.Class] = ev
		}
		if b := got["billing"]; b.Action != "notify" || b.Auto || !strings.Contains(b.Text, "Payment failed") || strings.Join(b.Buttons, ",") != "Manage Billing" {
			t.Fatalf("billing %+v", b)
		}
		if q := got["quota"]; q.Action != "notify" || q.CardID != "k4" {
			t.Fatalf("quota %+v", q)
		}
	}
	for _, args := range []string{`{"class":"billing","action":"dismiss"}`, `{"class":"quota","action":"accept"}`, `{"class":"billing","action":"resume"}`} {
		if _, err := call(t, n, "interrupt.handle", args); code(err) != protocol.CodeBadRequest {
			t.Fatalf("%s: %v", args, err)
		}
	}
	if _, err := call(t, n, "cursor.dismiss", `{"kind":"billing"}`); code(err) != protocol.CodeBadRequest {
		t.Fatalf("dismiss billing: %v", err)
	}
	time.Sleep(200 * time.Millisecond)
	if ops := fb.opList(); len(ops) != 0 {
		t.Fatalf("billing and quota cards must never be pressed: %v", ops)
	}

	rec := recordInterrupts(t, n)
	turnOn(t, n, time.Hour)
	setWaits(n, 40*time.Millisecond, time.Hour)
	time.Sleep(200 * time.Millisecond)
	if ops := fb.opList(); len(ops) != 0 {
		t.Fatalf("a billing card of a conversation the node did not see run: %v", ops)
	}
	fb.send(arGlass("c2", true, []RunningConv{{Conversation: "c2"}, {Conversation: "c3"}}, nil, map[string]string{"c2": "generating", "c3": "generating"}))
	waitFor(t, underLoad, func() bool { return n.ranRecently("c2") && n.ranRecently("c3") })
	b2, q3 := billingCard, quotaCard
	b2.ID, b2.Conversation, q3.ID, q3.Conversation = "k7", "c2", "k8", "c3"
	stopped := arGlass("c2", false, []RunningConv{}, []StoppedConv{}, map[string]string{"c2": "aborted", "c3": "aborted"})
	stopped.Cards = []Card{b2, q3}
	fb.send(stopped)
	limit := rec.wait(t, "c2", 1, atLimit)[0]
	auto := rec.of("c2", automatic)
	if limit.Class != "billing" || limit.CardID != "k7" || limit.Attempt != 3 || len(auto) != 3 {
		t.Fatalf("limit %+v after %+v", limit, auto)
	}
	for i, e := range auto {
		if e.Class != "billing" || e.Action != "continue" || e.CardID != "k7" || e.Attempt != i+1 || e.WaitMS != 40 {
			t.Fatalf("billing attempt %d: %+v", i+1, e)
		}
	}
	time.Sleep(200 * time.Millisecond)
	if opsWith(fb, "submit ", `"conversation":"c2"`, `"text":"继续"`) != 3 || opsWith(fb, "submit ", `"conversation":"c3"`) != 0 || len(clicks(fb)) != 0 || len(rec.of("c3", automatic)) != 0 {
		t.Fatalf("billing gets three 继续, quota nothing, no card is pressed: %v", fb.opList())
	}
	if _, err := call(t, n, "interrupt.handle", `{"class":"billing","action":"resume"}`); code(err) != protocol.CodeBadRequest {
		t.Fatalf("a client still cannot press a billing card: %v", err)
	}
}

func termsRule(c *config.Node) {
	c.Policy.ModelTermsGrace = config.Duration(30 * time.Millisecond)
	c.Cursor.Cards = []config.CardRule{{Class: "model-terms", Text: `(?i)model terms`, Buttons: []string{"Accept"}, Accept: []string{"Accept"}, Reject: []string{"Decline"}}}
}

var termsPrompt = Card{ID: "t1", Conversation: "c1", Text: "Review the model terms of use before you continue", Buttons: []string{"Accept", "Decline"}}

func TestModelTermsWaitForAClientUnlessAutoAccepted(t *testing.T) {
	n := startBridgeNode(t, termsRule)
	fb := clickingBridge(t, n)
	sub := n.Hub.Subscribe(64)
	defer sub.Close()
	fb.show("c1", termsPrompt)
	if ev, _ := nextInterrupt(t, sub); ev.Class != "model-terms" || ev.Action != "notify" || ev.Reason != "" || ev.Text == "" {
		t.Fatalf("%+v", ev)
	}
	time.Sleep(100 * time.Millisecond)
	if len(clicks(fb)) != 0 {
		t.Fatal("with auto_accept_model_terms off nothing is pressed by itself")
	}
	res, err := call(t, n, "interrupt.handle", `{"id":"c1","class":"model-terms","action":"accept"}`)
	if err != nil || res.(map[string]bool)["done"] != true {
		t.Fatalf("accept: %v %v", res, err)
	}
	if ev, _ := nextInterrupt(t, sub); ev.Action != "accept" || ev.Auto {
		t.Fatalf("%+v", ev)
	}
	declined := termsPrompt
	declined.ID = "t2"
	fb.show("c1", declined)
	nextInterrupt(t, sub)
	if _, err := call(t, n, "cursor.dismiss", `{"kind":"model-terms"}`); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(clicks(fb), " "); got != `{"card_id":"t1","label":"Accept"} {"card_id":"t2","label":"Decline"}` {
		t.Fatalf("clicks %s", got)
	}
	if _, err := call(t, n, "interrupt.handle", `{"id":"c-none","class":"model-terms","action":"accept"}`); code(err) != protocol.CodeBadRequest {
		t.Fatalf("no card for that conversation: %v", err)
	}

	auto := startBridgeNode(t, termsRule, func(c *config.Node) { c.Policy.AutoAcceptModelTerms = true })
	fa := clickingBridge(t, auto)
	asub := auto.Hub.Subscribe(64)
	defer asub.Close()
	fa.show("c1", termsPrompt)
	if ev, _ := nextInterrupt(t, asub); ev.Action != "accept" || !ev.Auto {
		t.Fatalf("auto accept: %+v", ev)
	}
	if got := strings.Join(clicks(fa), " "); got != `{"card_id":"t1","label":"Accept"}` {
		t.Fatalf("clicks %s", got)
	}
}

// Spec: 审核卡片 — the card text reaches clients within 1 s and
// approval.answer{allow} presses the allow button.
func TestApprovalGoesToClientsAndIsAnswered(t *testing.T) {
	n := startBridgeNode(t)
	fb := clickingBridge(t, n)
	sub := n.Hub.Subscribe(64)
	defer sub.Close()
	run := Card{ID: "a1", Conversation: "c1", Text: "Waiting for approval go test ./...", Buttons: []string{"Run", "Skip"}}
	start := time.Now()
	fb.show("c1", run)
	ev, raw := nextInterrupt(t, sub)
	if ev.Type != "approval" || ev.CardID != "a1" || ev.Text != run.Text || strings.Join(ev.Buttons, ",") != "Run,Skip" || raw.Conversation != "c1" {
		t.Fatalf("%+v", ev)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("approval took %v", time.Since(start))
	}
	for _, bad := range []string{`{"card_id":"a1"}`, `{"allow":true}`, `{"card_id":"a-1","allow":true}`, `{"card_id":"zz","allow":true}`, `{"id":"c2","card_id":"a1","allow":true}`} {
		if _, err := call(t, n, "approval.answer", bad); code(err) != protocol.CodeBadRequest {
			t.Fatalf("%s: %v", bad, err)
		}
	}
	if _, err := call(t, n, "approval.answer", `{"id":"c1","card_id":"a1","allow":true}`); err != nil {
		t.Fatal(err)
	}
	if ev, _ := nextInterrupt(t, sub); ev.Class != "approval" || ev.Action != "allow" || ev.CardID != "a1" {
		t.Fatalf("%+v", ev)
	}
	mcp := Card{ID: "a2", Conversation: "c1", Text: "Waiting for approval to use linear", Buttons: []string{"Allow", "Deny"}}
	billing := billingCard
	billing.Conversation = "c1"
	fb.show("c1", mcp, billing)
	nextInterrupt(t, sub)
	nextInterrupt(t, sub)
	if _, err := call(t, n, "approval.answer", `{"card_id":"a2","allow":false}`); err != nil {
		t.Fatal(err)
	}
	if _, err := call(t, n, "approval.answer", `{"card_id":"k3","allow":true}`); code(err) != protocol.CodeBadRequest {
		t.Fatalf("a billing card is not an approval: %v", err)
	}
	if got := strings.Join(clicks(fb), " "); got != `{"card_id":"a1","label":"Run"} {"card_id":"a2","label":"Deny"}` {
		t.Fatalf("clicks %s", got)
	}
	fb.mu.Lock()
	fb.reply = func(string, json.RawMessage) (any, string) { return nil, "not-found" }
	fb.mu.Unlock()
	if _, err := call(t, n, "approval.answer", `{"card_id":"a2","allow":true}`); code(err) != protocol.CodeUnavailable {
		t.Fatalf("script refused: %v", err)
	}
}

func TestAgentContinuePressesResumeFirst(t *testing.T) {
	n := startBridgeNode(t, func(c *config.Node) { c.Policy.NetworkResumeLimit = 0 })
	fb := clickingBridge(t, n)
	sub := n.Hub.Subscribe(64)
	defer sub.Close()
	fb.show("c1", networkResumeCard)
	if ev, _ := nextInterrupt(t, sub); ev.Action != "notify" || ev.Reason != "limit" {
		t.Fatalf("limit 0 leaves the card to the clients: %+v", ev)
	}
	res, err := call(t, n, "agent.continue", `{"id":"c1"}`)
	if err != nil || res.(map[string]any)["action"] != "resume" {
		t.Fatalf("continue with a card: %v %v", res, err)
	}
	if ev, _ := nextInterrupt(t, sub); ev.Action != "resume" || ev.Auto {
		t.Fatalf("%+v", ev)
	}
	fb.show("c1")
	waitFor(t, time.Second, func() bool { return len(n.br.list()) == 1 && len(n.br.list()[0].snapshot().Cards) == 0 })
	res, err = call(t, n, "agent.continue", `{"id":"c1"}`)
	if err != nil || res.(map[string]any)["action"] != "continue" {
		t.Fatalf("continue without a card: %v %v", res, err)
	}
	res, err = call(t, n, "interrupt.handle", `{"id":"c1","class":"network","action":"continue"}`)
	if err != nil || res.(map[string]any)["done"] != true {
		t.Fatalf("interrupt.handle continue: %v %v", res, err)
	}
	ops := fb.opList()
	if len(ops) != 3 || !strings.HasPrefix(ops[0], "click ") || ops[1] != `send {"conversation":"c1","text":"继续"}` || ops[2] != `send {"conversation":"c1","text":"继续"}` {
		t.Fatalf("ops %v", ops)
	}
	if _, err := call(t, n, "interrupt.handle", `{"class":"network","action":"resume"}`); code(err) != protocol.CodeBadRequest {
		t.Fatalf("resume without a card: %v", err)
	}
	if _, err := call(t, n, "interrupt.handle", `{"class":"outage","action":"resume"}`); code(err) != protocol.CodeBadRequest {
		t.Fatalf("unknown class: %v", err)
	}
}

func TestInterruptsReachEverySubscriberUIEventsOnlyWatchers(t *testing.T) {
	h := NewHub()
	watcher, other := h.Subscribe(8), h.Subscribe(8)
	defer watcher.Close()
	defer other.Close()
	watcher.Watch("c1", true)
	for _, typ := range []string{"ui", "interrupt", "approval"} {
		ev, err := protocol.NewEvent(protocol.EventConversation, "c1", 1, map[string]string{"type": typ})
		if err != nil {
			t.Fatal(err)
		}
		h.Publish(ev)
	}
	if got := len(watcher.Events()); got != 3 {
		t.Fatalf("watcher got %d events", got)
	}
	if got := len(other.Events()); got != 2 {
		t.Fatalf("other subscriber got %d events, want interrupt and approval only", got)
	}
}
