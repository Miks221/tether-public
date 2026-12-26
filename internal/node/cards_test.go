package node

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/protocol"
)

// Card texts are UI strings of the 3.23.12 bundle (evidence
// 7.2-7.3-ui-surface-static) or made up; none come from a conversation.
var (
	networkCard  = Card{ID: "k1", Text: "Connection failed The connection stalled. Please try again.", Buttons: []string{"Try again"}}
	approvalCard = Card{ID: "k2", Text: "Waiting for approval go test ./...", Buttons: []string{"Run", "Skip"}}
	billingCard  = Card{ID: "k3", Text: "Payment failed Please update your payment method to keep using Cursor.", Buttons: []string{"Manage Billing"}}
	quotaCard    = Card{ID: "k4", Text: "You've hit your rate limit on your current plan", Buttons: []string{"Get More Usage"}}
	termsCard    = Card{ID: "k5", Text: "Review the model terms of use before you continue", Buttons: []string{"Accept"}}
	planCard     = Card{ID: "k6", Text: "Switch to Plan mode?", Buttons: []string{"Switch", "Skip"}}
)

func uiCards(t *testing.T, ev protocol.Event) []Card {
	t.Helper()
	var d struct {
		Type  string `json:"type"`
		Cards []Card `json:"cards"`
	}
	if err := json.Unmarshal(ev.Data, &d); err != nil || d.Type != "ui" {
		t.Fatalf("not a ui event: %s", ev.Data)
	}
	return d.Cards
}

func classes(cards []Card) string {
	out := make([]string, len(cards))
	for i, c := range cards {
		out[i] = c.ID + "=" + c.Class
	}
	return strings.Join(out, " ")
}

func hasAll(list []string, want ...string) bool {
	set := map[string]bool{}
	for _, l := range list {
		set[l] = true
	}
	for _, w := range want {
		if !set[w] {
			return false
		}
	}
	return true
}

// Spec: 进度与界面状态流 — the ui event carries each card with the class the
// node assigned, whatever the script claims.
func TestBridgeCardsAreClassified(t *testing.T) {
	n, logs := startBridgeNodeLogs(t)
	fb, err := dialBridge(t, n, bridgeKeyHex, BridgeHello{Workspace: "/C:/w/proj", WindowID: 1, Version: "3.23.12"})
	if err != nil {
		t.Fatal(err)
	}
	if !hasAll(fb.labels, "Resume", "Try again", "Run", "Skip", "Allow", "Deny", "Manage Billing", "Get More Usage", "Accept") || hasAll(fb.labels, "Keep") {
		t.Fatalf("labels to scan: %v", fb.labels)
	}
	sub := n.Hub.Subscribe(32)
	defer sub.Close()
	sub.Watch("c1", true)
	claimed := billingCard
	claimed.Class = "network" // the script's opinion does not count
	fb.send(BridgeState{Active: "c1", InputReady: true, Focused: true, Cards: []Card{networkCard, approvalCard, claimed, quotaCard, termsCard, planCard}})
	got := classes(uiCards(t, nextOf(t, sub, protocol.EventConversation)))
	if want := "k1=network k2=approval k3=billing k4=quota k5=unknown k6=approval"; got != want {
		t.Fatalf("classes %s, want %s", got, want)
	}
	if strings.Contains(logs.String(), "Payment failed") || strings.Contains(logs.String(), "go test") {
		t.Fatal("card text must not reach the log")
	}
}

// node.toml rules are checked before the adapter's table, and their labels
// are scanned without another patch apply.
func TestConfigCardRulesComeFirst(t *testing.T) {
	n := startBridgeNode(t, func(c *config.Node) {
		c.Cursor.Cards = []config.CardRule{
			{Class: "model-terms", Text: `(?i)model terms`, Buttons: []string{"Accept", "Use This Model"}, Accept: []string{"Accept", "Use This Model"}},
			{Class: "unknown", Text: `^Switch to Plan mode`, Buttons: []string{"Switch"}},
		}
	})
	fb, err := dialBridge(t, n, bridgeKeyHex, BridgeHello{WindowID: 1, Version: "3.23.12"})
	if err != nil {
		t.Fatal(err)
	}
	if !hasAll(fb.labels, "Use This Model", "Resume", "Run") {
		t.Fatalf("labels to scan: %v", fb.labels)
	}
	sub := n.Hub.Subscribe(32)
	defer sub.Close()
	sub.Watch("c1", true)
	terms := Card{ID: "k7", Text: "Fable 5 model terms", Buttons: []string{"Use This Model", "Cancel"}}
	fb.send(BridgeState{Active: "c1", Focused: true, Cards: []Card{termsCard, planCard, terms, approvalCard}})
	got := classes(uiCards(t, nextOf(t, sub, protocol.EventConversation)))
	if want := "k5=model-terms k6=unknown k7=model-terms k2=approval"; got != want {
		t.Fatalf("classes %s, want %s", got, want)
	}
}

// A script of a version this node has no table for still connects; only
// node.toml's rules classify its cards.
func TestUnknownBridgeVersionLeavesCardsUnknown(t *testing.T) {
	n, logs := startBridgeNodeLogs(t, func(c *config.Node) {
		c.Cursor.Cards = []config.CardRule{{Class: "billing", Buttons: []string{"Manage Billing"}}}
	})
	fb, err := dialBridge(t, n, bridgeKeyHex, BridgeHello{WindowID: 1, Version: "9.9.9"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(fb.labels, "|") != "Manage Billing" {
		t.Fatalf("labels to scan: %v", fb.labels)
	}
	sub := n.Hub.Subscribe(32)
	defer sub.Close()
	sub.Watch("c1", true)
	fb.send(BridgeState{Active: "c1", Focused: true, Cards: []Card{networkCard, billingCard}})
	if got := classes(uiCards(t, nextOf(t, sub, protocol.EventConversation))); got != "k1=unknown k3=billing" {
		t.Fatalf("classes %s", got)
	}
	if !strings.Contains(logs.String(), "no card table") || !strings.Contains(logs.String(), `"version":"9.9.9"`) {
		t.Fatalf("log must name the version without a table: %s", logs.String())
	}
}

func TestBadCardRulesStopTheNode(t *testing.T) {
	cases := map[string]config.CardRule{
		"bad pattern":   {Class: "network", Text: `(unclosed`},
		"bad class":     {Class: "outage", Text: `x`},
		"billing click": {Class: "billing", Text: `x`, Accept: []string{"Manage Billing"}},
		"matches all":   {Class: "approval"},
		"long pattern":  {Class: "network", Text: strings.Repeat("a", maxCardPattern+1)},
	}
	for name, rule := range cases {
		cfg := testConfig(t)
		cfg.Cursor.Cards = []config.CardRule{{Class: "quota", Text: `ok`}, rule}
		n, err := New(cfg, Options{Logger: slog.New(slog.NewJSONHandler(&syncBuffer{}, nil))})
		if err == nil {
			n.Close()
			t.Fatalf("%s: node started with %+v", name, rule)
		}
		if !strings.Contains(err.Error(), "cursor.cards[1]") {
			t.Fatalf("%s: error must name the entry: %v", name, err)
		}
	}
}

// Spec: 审核卡片 — the automatic 继续 for a network card without Resume waits in
// its conversation's line, and no other card waits with it: while a client's
// send holds c1's line, an approval card of c2 in another window reaches the
// clients within 1 s, and the 继续 follows once the send has settled.
func TestApprovalArrivesWithin1sWhileTheLineIsHeld(t *testing.T) {
	n := startBridgeNode(t)
	one := clickingBridge(t, n)
	ic := countInputs(one, "direct")
	two, err := dialBridge(t, n, bridgeKeyHex, BridgeHello{WindowID: 2, Version: "3.23.12"})
	if err != nil {
		t.Fatal(err)
	}
	sub := n.Hub.Subscribe(64)
	defer sub.Close()
	report(t, n, one, BridgeState{Active: "c1", InputReady: true, Focused: true})
	report(t, n, two, BridgeState{Active: "c2", InputReady: true})
	direct := sendAsync(n, `{"id":"c1","text":"direct"}`)
	waitFor(t, underLoad, func() bool { return len(one.opList()) == 1 })
	one.show("c1", Card{ID: "n2", Conversation: "c1", Text: "Connection failed The connection stalled. Please try again.", Buttons: []string{"Reload Window"}})
	inLine := func() int {
		n.mu.Lock()
		defer n.mu.Unlock()
		if l := n.sendLines["c1"]; l != nil {
			return l.refs
		}
		return 0
	}
	waitFor(t, underLoad, func() bool { return inLine() == 2 }) // the 继续 waits behind the send
	approval := func() (interruptEvent, string, bool) {
		deadline := time.After(time.Second)
		for {
			select {
			case ev := <-sub.Events():
				var d interruptEvent
				if ev.Type == protocol.EventConversation && json.Unmarshal(ev.Data, &d) == nil && d.Type == eventApproval {
					return d, ev.Conversation, true
				}
			case <-deadline:
				return interruptEvent{}, "", false
			}
		}
	}
	start := time.Now()
	two.send(BridgeState{Active: "c2", InputReady: true, Cards: []Card{{ID: "a2", Conversation: "c2", Text: approvalCard.Text, Buttons: approvalCard.Buttons}}})
	ev, owner, ok := approval()
	took := time.Since(start)
	ic.let() // the send settles whether or not the card came in time
	if r := settle(t, direct); r.err != nil || !r.Sent {
		t.Fatalf("direct: %+v", r)
	}
	if !ok || ev.CardID != "a2" || owner != "c2" || took > time.Second {
		t.Fatalf("c2's approval card took %v while c1's line was held: %+v %q", took, ev, owner)
	}
	if ev, _ := nextInterrupt(t, sub); ev.Action != "continue" || !ev.Auto {
		t.Fatalf("%+v", ev)
	}
	if ops := one.opList(); len(ops) != 2 || ops[1] != `send {"conversation":"c1","text":"继续"}` || ic.mostAtOnce() != 1 || len(two.opList()) != 0 {
		t.Fatalf("window one %v (at once %d), window two %v", ops, ic.mostAtOnce(), two.opList())
	}
}

// noResumeCard is a network card of c1 without Resume or Try again: its
// automatic recovery is 继续.
var noResumeCard = Card{ID: "n2", Conversation: "c1", Text: "Connection failed The connection stalled. Please try again.", Buttons: []string{"Reload Window"}}

// lineRefs is the number of sends holding or waiting for conv's line.
func lineRefs(n *Node, conv string) int {
	n.mu.Lock()
	defer n.mu.Unlock()
	if l := n.sendLines[conv]; l != nil {
		return l.refs
	}
	return 0
}

// resumesUsed is the number of automatic network recoveries conv's turn has
// used.
func resumesUsed(n *Node, conv string) int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.resumes[conv]
}

// noInterrupt fails on an interrupt or approval event within d.
func noInterrupt(t *testing.T, s *Sub, d time.Duration) {
	t.Helper()
	deadline := time.After(d)
	for {
		select {
		case ev, ok := <-s.Events():
			if !ok {
				t.Fatal("subscription closed")
			}
			var e interruptEvent
			if ev.Type == protocol.EventConversation && json.Unmarshal(ev.Data, &e) == nil && (e.Type == eventInterrupt || e.Type == eventApproval) {
				t.Fatalf("unexpected %s event for %q: %+v", e.Type, ev.Conversation, e)
			}
		case <-deadline:
			return
		}
	}
}

// Spec: 中断判定与处理 — the automatic 继续 that waited in line behind a
// client's send looks again once it is its turn. When the card has gone, or
// the send has started a turn, nothing is typed: the recovery goes back to
// the turn's budget and the clients are not told, as nothing needs them.
func TestContinueThatWaitedInLineIsDropped(t *testing.T) {
	for name, meanwhile := range map[string]BridgeState{
		"card gone":           {Active: "c1", InputReady: true, Focused: true},
		"send started a turn": {Active: "c1", Generating: true, InputReady: true, Focused: true, Cards: []Card{noResumeCard}},
	} {
		t.Run(name, func(t *testing.T) {
			n, logs := startBridgeNodeLogs(t)
			fb := clickingBridge(t, n)
			ic := countInputs(fb, "direct")
			sub := n.Hub.Subscribe(64)
			defer sub.Close()
			report(t, n, fb, BridgeState{Active: "c1", InputReady: true, Focused: true})
			direct := sendAsync(n, `{"id":"c1","text":"direct"}`)
			waitFor(t, underLoad, func() bool { return len(fb.opList()) == 1 })
			fb.show("c1", noResumeCard)
			waitFor(t, underLoad, func() bool { return lineRefs(n, "c1") == 2 }) // the 继续 waits behind the send
			if got := resumesUsed(n, "c1"); got != 1 {
				t.Fatalf("the 继续 in line used %d recoveries, want 1", got)
			}
			report(t, n, fb, meanwhile)
			ic.let()
			if r := settle(t, direct); r.err != nil || !r.Sent {
				t.Fatalf("direct: %+v", r)
			}
			waitFor(t, underLoad, func() bool { return lineRefs(n, "c1") == 0 })
			noInterrupt(t, sub, 200*time.Millisecond)
			if ops := fb.opList(); len(ops) != 1 || ops[0] != `send {"conversation":"c1","text":"direct"}` {
				t.Fatalf("only the client's send may be typed: %v", ops)
			}
			if got := resumesUsed(n, "c1"); got != 0 {
				t.Fatalf("the dropped 继续 kept %d recoveries of the turn", got)
			}
			if strings.Contains(logs.String(), "connection stalled") {
				t.Fatal("card text must not reach the log")
			}
		})
	}
}

// Spec: 中断判定与处理 — a network card without Resume or Try again can show
// while its turn still runs, with nothing else in the conversation's line.
// 继续 would only be refused, so nothing is typed: the clients are told the
// automatic handling did not work, and the recovery goes back to the turn's
// budget.
func TestNetworkCardWithoutResumeWhileRunningGoesToTheClients(t *testing.T) {
	n, logs := startBridgeNodeLogs(t)
	fb := clickingBridge(t, n)
	sub := n.Hub.Subscribe(64) // watches nothing: the notice reaches every subscriber
	defer sub.Close()
	report(t, n, fb, BridgeState{Active: "c1", Generating: true, InputReady: true, Focused: true})
	fb.send(BridgeState{Active: "c1", Generating: true, InputReady: true, Focused: true, Cards: []Card{noResumeCard}})
	ev, raw := nextInterrupt(t, sub)
	if ev.Class != "network" || ev.Action != "notify" || ev.Reason != "failed" || ev.Auto || ev.CardID != noResumeCard.ID || ev.Text != noResumeCard.Text || strings.Join(ev.Buttons, ",") != "Reload Window" || raw.Conversation != "c1" {
		t.Fatalf("%+v for %q", ev, raw.Conversation)
	}
	waitFor(t, underLoad, func() bool { return lineRefs(n, "c1") == 0 })
	noInterrupt(t, sub, 200*time.Millisecond)
	if ops := fb.opList(); len(ops) != 0 {
		t.Fatalf("继续 must not be typed into a running turn: %v", ops)
	}
	if got := resumesUsed(n, "c1"); got != 0 {
		t.Fatalf("the 继续 not typed kept %d recoveries of the turn", got)
	}
	if strings.Contains(logs.String(), "connection stalled") {
		t.Fatal("card text must not reach the log")
	}
}

// Spec: 中断判定与处理 — a network card in no composer is, in each window that
// shows it, the card of the conversation in front. Shown in two windows with
// different conversations in front, it gets a 继续 in each: the other window
// showing it for its own conversation drops neither.
func TestNetworkCardInTwoWindowsContinuesBothConversations(t *testing.T) {
	const rounds = 20 // the node looks at its windows in no fixed order
	n := startBridgeNode(t, func(c *config.Node) { c.Policy.NetworkResumeLimit = rounds })
	one := clickingBridge(t, n)
	two, err := dialBridge(t, n, bridgeKeyHex, BridgeHello{WindowID: 2, Version: "3.23.12"})
	if err != nil {
		t.Fatal(err)
	}
	sub := n.Hub.Subscribe(64)
	defer sub.Close()
	report(t, n, one, BridgeState{Active: "c1", InputReady: true, Focused: true})
	report(t, n, two, BridgeState{Active: "c2", InputReady: true})
	for i := 1; i <= rounds; i++ {
		banner := Card{ID: fmt.Sprintf("w%d", i), Text: noResumeCard.Text, Buttons: noResumeCard.Buttons}
		one.send(BridgeState{Active: "c1", InputReady: true, Focused: true, Cards: []Card{banner}})
		two.send(BridgeState{Active: "c2", InputReady: true, Cards: []Card{banner}})
		continued := map[string]bool{}
		deadline := time.After(2 * time.Second)
		for len(continued) < 2 {
			select {
			case ev, ok := <-sub.Events():
				if !ok {
					t.Fatal("subscription closed")
				}
				var d interruptEvent
				if ev.Type != protocol.EventConversation || json.Unmarshal(ev.Data, &d) != nil || d.Type != eventInterrupt {
					continue
				}
				if d.Action != "continue" || !d.Auto || d.CardID != banner.ID || continued[ev.Conversation] {
					t.Fatalf("round %d: %+v for %q", i, d, ev.Conversation)
				}
				continued[ev.Conversation] = true
			case <-deadline:
				t.Fatalf("round %d: 继续 went out for %v only", i, continued)
			}
		}
	}
	for fb, conv := range map[*fakeBridge]string{one: "c1", two: "c2"} {
		ops := fb.opList()
		if len(ops) != rounds {
			t.Fatalf("window of %s: %v", conv, ops)
		}
		for _, op := range ops {
			if op != `send {"conversation":"`+conv+`","text":"继续"}` {
				t.Fatalf("window of %s: %v", conv, ops)
			}
		}
	}
}

// Switch off, a stop by hand is told once by tellStops (quiet, card
// stop:<conv>); the Resume box Cursor shows for it, a new card id each time
// its words change, adds no notice of its own and so no push.
func TestHandStopBoxAddsNoNotice(t *testing.T) {
	n := startBridgeNode(t)
	fb := clickingBridge(t, n)
	sub := n.Hub.Subscribe(64)
	defer sub.Close()
	sawRunning(t, n, fb, "c1")
	stop := StoppedConv{Conversation: "c1", Status: "aborted", AbortReason: "user", Shape: stopHand, Steps: 35, LastAt: time.Now().UnixMilli()}
	reportStop(fb, "c1", stop)
	ev, _ := nextInterrupt(t, sub)
	if ev.Action != "notify" || ev.CardID != arStopPrefix+"c1" || ev.Reason != reasonHand {
		t.Fatalf("hand stop notice %+v", ev)
	}
	for i, box := range []Card{
		{ID: "6db87bd0", Conversation: "c1", Text: strings.Repeat("x", 55), Buttons: []string{"Resume"}, Private: true},
		{ID: "e814fd45", Conversation: "c1", Text: strings.Repeat("y", 51), Buttons: []string{"Resume"}, Private: true},
	} {
		mark := quotaCard
		mark.ID = fmt.Sprintf("mark%d", i)
		st := arGlass("c1", false, []RunningConv{}, []StoppedConv{stop}, map[string]string{"c1": stop.Status})
		st.Cards = []Card{box, mark}
		fb.send(st)
		// one goroutine takes the box first, so a notice of it would come before the mark's
		if ev, _ := nextInterrupt(t, sub); ev.CardID != mark.ID {
			t.Fatalf("box %s told the clients: %+v", box.ID, ev)
		}
	}
}

// Switch off, a stop by hand the node has not seen run is not said by
// tellStops. The Resume box is told. The quota card after it in the same
// report is the barrier: one goroutine takes the box first, so its notice
// comes before the mark's.
func TestHandStopUnseenRunNotifiesResume(t *testing.T) {
	n := startBridgeNode(t)
	fb := clickingBridge(t, n)
	sub := n.Hub.Subscribe(64)
	defer sub.Close()
	stop := StoppedConv{Conversation: "c1", Status: "aborted", AbortReason: "user", Shape: stopHand, Steps: 35, LastAt: time.Now().UnixMilli()}
	box := Card{ID: "6db87bd0", Conversation: "c1", Text: strings.Repeat("x", 55), Buttons: []string{"Resume"}, Private: true}
	mark := quotaCard
	mark.ID = "mark0"
	st := arGlass("c1", false, []RunningConv{}, []StoppedConv{stop}, map[string]string{"c1": stop.Status})
	st.Cards = []Card{box, mark}
	fb.send(st)
	ev, raw := nextInterrupt(t, sub)
	if ev.Action != "notify" || ev.Class != "stopped" || ev.CardID != box.ID || ev.Reason != "" || ev.Text != "" || strings.Join(ev.Buttons, ",") != "Resume" || raw.Conversation != "c1" {
		t.Fatalf("unseen hand stop's Resume box %+v for %q", ev, raw.Conversation)
	}
	if ev, _ := nextInterrupt(t, sub); ev.CardID != mark.ID {
		t.Fatalf("barrier %+v", ev)
	}
}
