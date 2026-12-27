package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/protocol"
)

type fakeSender struct {
	mu        sync.Mutex
	connected bool
	sent      []string // "conv:text"
	models    []string // the model of each message sent, "" for none
	fail      error
}

func (f *fakeSender) Connected() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.connected
}

func (f *fakeSender) Send(_ context.Context, conv, text, model, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return f.fail
	}
	f.sent = append(f.sent, conv+":"+text)
	f.models = append(f.models, model)
	return nil
}

func (f *fakeSender) list() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.sent...)
}

type sendResult struct {
	Sent     bool   `json:"sent"`
	Queued   bool   `json:"queued"`
	ItemID   string `json:"item_id"`
	Position int    `json:"position"`
	How      string `json:"how"`
}

func send(t *testing.T, n *Node, args string) sendResult {
	t.Helper()
	res, err := call(t, n, "conversation.send", args)
	if err != nil {
		t.Fatalf("send %s: %v", args, err)
	}
	raw, _ := json.Marshal(res)
	var r sendResult
	_ = json.Unmarshal(raw, &r)
	return r
}

func queueTexts(t *testing.T, n *Node, conv string) string {
	t.Helper()
	var out []string
	for _, it := range n.Queue.List(conv) {
		out = append(out, it.Text)
	}
	return strings.Join(out, ",")
}

func nextOf(t *testing.T, s *Sub, typ string) protocol.Event {
	t.Helper()
	deadline := time.After(time.Second)
	for {
		select {
		case ev, ok := <-s.Events():
			if !ok {
				t.Fatal("subscription closed")
			}
			if ev.Type == typ {
				return ev
			}
		case <-deadline:
			t.Fatalf("no %s within 1s", typ)
		}
	}
}

// Spec: 生成中发两条并插队 / 插队不打断.
func TestQueueWhileGeneratingThenPrioritize(t *testing.T) {
	n, logs := newTestNode(t)
	fs := &fakeSender{connected: true}
	n.SetSender(fs)
	n.dispatchSettle = 0
	sub := n.Hub.Subscribe(64)
	defer sub.Close()
	sub.Watch("c1", true)
	hook(t, n, "afterAgentThought", `{"conversation_id":"c1","generation_id":"g1","text":"t"}`)

	a := send(t, n, `{"id":"c1","text":"message A"}`)
	b := send(t, n, `{"id":"c1","text":"message B"}`)
	if !a.Queued || a.Position != 1 || !b.Queued || b.Position != 2 || a.ItemID == b.ItemID {
		t.Fatalf("queued replies: %+v %+v", a, b)
	}
	nextOf(t, sub, protocol.EventQueueChanged)
	nextOf(t, sub, protocol.EventQueueChanged)
	if _, err := call(t, n, "queue.prioritize", `{"id":"c1","item_id":"`+b.ItemID+`"}`); err != nil {
		t.Fatal(err)
	}
	ev := nextOf(t, sub, protocol.EventQueueChanged)
	var changed struct {
		Items []struct {
			ItemID  string `json:"item_id"`
			Preview string `json:"preview"`
		} `json:"items"`
	}
	_ = json.Unmarshal(ev.Data, &changed)
	if len(changed.Items) != 2 || changed.Items[0].ItemID != b.ItemID || changed.Items[1].Preview != "message A" {
		t.Fatalf("queue.changed after prioritize: %s", ev.Data)
	}
	if queueTexts(t, n, "c1") != "message B,message A" {
		t.Fatalf("order: %s", queueTexts(t, n, "c1"))
	}
	if len(fs.list()) != 0 || !n.Generating("c1") {
		t.Fatal("prioritising must not send anything or stop the running turn")
	}
	// the turn ends: B goes first
	hook(t, n, "stop", `{"conversation_id":"c1","generation_id":"g1","status":"completed","loop_count":0}`)
	waitFor(t, time.Second, func() bool { return len(fs.list()) == 1 })
	if fs.list()[0] != "c1:message B" || queueTexts(t, n, "c1") != "message A" {
		t.Fatalf("after stop: sent %v queue %s", fs.list(), queueTexts(t, n, "c1"))
	}
	// B's turn runs and ends: A follows
	hook(t, n, "afterAgentResponse", `{"conversation_id":"c1","generation_id":"g2","text":"r"}`)
	hook(t, n, "stop", `{"conversation_id":"c1","generation_id":"g2","status":"completed","loop_count":0}`)
	waitFor(t, time.Second, func() bool { return len(fs.list()) == 2 })
	if fs.list()[1] != "c1:message A" || n.Queue.Len("c1") != 0 {
		t.Fatalf("second dispatch: %v", fs.list())
	}
	if strings.Contains(logs.String(), "message A") || strings.Contains(logs.String(), "message B") {
		t.Fatal("queued text leaked into the log")
	}
}

func TestStopFollowupWhenNoBridge(t *testing.T) {
	n, _ := newTestNode(t)
	hook(t, n, "afterAgentThought", `{"conversation_id":"c1","generation_id":"g1","text":"t"}`)
	send(t, n, `{"id":"c1","text":"first"}`)
	send(t, n, `{"id":"c1","text":"second \"quoted\""}`)
	out := hook(t, n, "stop", `{"conversation_id":"c1","generation_id":"g1","status":"completed","loop_count":0}`)
	var reply struct {
		Followup string `json:"followup_message"`
	}
	if err := json.Unmarshal([]byte(out), &reply); err != nil || reply.Followup != "first" {
		t.Fatalf("stop reply %s", out)
	}
	if queueTexts(t, n, "c1") != `second "quoted"` {
		t.Fatalf("queue after followup: %s", queueTexts(t, n, "c1"))
	}
	// a duplicate stop for the same generation does not release the next item
	if out := hook(t, n, "stop", `{"conversation_id":"c1","generation_id":"g1","status":"completed","loop_count":1}`); out != "{}" {
		t.Fatalf("duplicate stop: %s", out)
	}
	// the follow-up's own turn ends (new generation): next item
	out = hook(t, n, "stop", `{"conversation_id":"c1","generation_id":"g2","status":"completed","loop_count":1}`)
	_ = json.Unmarshal([]byte(out), &reply)
	if reply.Followup != `second "quoted"` || n.Queue.Len("c1") != 0 {
		t.Fatalf("second followup %s", out)
	}
}

func TestStopHoldsTheQueue(t *testing.T) {
	n, _ := newTestNode(t)
	hook(t, n, "afterAgentThought", `{"conversation_id":"c1","generation_id":"g1","text":"t"}`)
	send(t, n, `{"id":"c1","text":"wait"}`)
	for _, p := range []string{
		`{"conversation_id":"c1","generation_id":"g1","status":"error","loop_count":0}`,
		`{"conversation_id":"c1","generation_id":"g2","status":"aborted","loop_count":0}`,
		`{"conversation_id":"c1","generation_id":"g3","status":"completed","loop_count":5}`,
	} {
		if out := hook(t, n, "stop", p); out != "{}" {
			t.Fatalf("stop %s must not dispatch: %s", p, out)
		}
	}
	if n.Queue.Len("c1") != 1 {
		t.Fatal("item lost")
	}
}

const headSent = `send {"conversation":"c1","text":"queued head"}`

// queuedWhileGenerating has the window report c1 generating and queues one
// message for it.
func queuedWhileGenerating(t *testing.T, n *Node, fb *fakeBridge) {
	t.Helper()
	fb.send(BridgeState{Active: "c1", Generating: true, InputReady: true, Focused: true})
	waitFor(t, time.Second, func() bool { return n.Generating("c1") })
	if r := send(t, n, `{"id":"c1","text":"queued head"}`); !r.Queued || r.Position != 1 {
		t.Fatalf("queued: %+v", r)
	}
}

// Spec: 网络错误自动恢复 — while a network card is shown only the automatic
// Resume acts; the queue head waits until the card has gone and the resumed
// turn has ended.
func TestNetworkCardHoldsTheQueueForResume(t *testing.T) {
	n := startBridgeNode(t)
	fb := clickingBridge(t, n)
	sub := n.Hub.Subscribe(64)
	defer sub.Close()
	queuedWhileGenerating(t, n, fb)
	fb.show("c1", networkResumeCard) // the turn broke off: idle, with the card
	if ev, _ := nextInterrupt(t, sub); ev.Class != "network" || ev.Action != "resume" || !ev.Auto {
		t.Fatalf("%+v", ev)
	}
	fb.show("c1", networkResumeCard)
	time.Sleep(200 * time.Millisecond)
	if ops := fb.opList(); len(ops) != 1 || ops[0] != `click {"card_id":"n1","label":"Resume"}` {
		t.Fatalf("only Resume may act while the card is shown: %v", ops)
	}
	fb.show("c1") // the card has gone; the resumed turn has not ended
	time.Sleep(200 * time.Millisecond)
	if ops := fb.opList(); len(ops) != 1 {
		t.Fatalf("the head went out before the resumed turn ended: %v", ops)
	}
	hook(t, n, "stop", `{"conversation_id":"c1","generation_id":"g1","status":"completed","loop_count":0}`)
	waitFor(t, 2*time.Second, func() bool { return len(fb.opList()) == 2 })
	if ops := fb.opList(); ops[1] != headSent || n.Queue.Len("c1") != 0 {
		t.Fatalf("after the resumed turn: %v", ops)
	}
}

// afterGrace waits until a head held back by the grace after the idle report
// that ends a turn would have gone out.
func afterGrace(n *Node) { time.Sleep(n.idleGrace + 300*time.Millisecond) }

// underLoad is the room a wait gives the node's timers and goroutines and
// a bridge round trip while the whole suite runs at once (go test ./... on
// a busy machine). A wait ends as soon as its condition holds, so only a
// failing test waits it out.
const underLoad = 10 * time.Second

// report sends st as the window's next report and waits until the node has
// taken it; st differs from the window's previous report.
func report(t *testing.T, n *Node, fb *fakeBridge, st BridgeState) {
	t.Helper()
	fb.send(st)
	waitFor(t, underLoad, func() bool {
		for _, c := range n.br.list() {
			s := c.snapshot()
			if s.Active == st.Active && s.Generating == st.Generating && s.ComposerStatus == st.ComposerStatus && s.InputReady == st.InputReady && len(s.Cards) == len(st.Cards) {
				return true
			}
		}
		return false
	})
	time.Sleep(50 * time.Millisecond) // the rest of the node's handling of it
}

const (
	abortedStop   = `{"conversation_id":"c1","generation_id":"g1","status":"aborted","loop_count":0}`
	completedStop = `{"conversation_id":"c1","generation_id":"g2","status":"completed","loop_count":0}`
)

// approvalShown is an approval card of c1: it holds the queue and nothing
// presses it by itself.
var approvalShown = Card{ID: "a1", Conversation: "c1", Text: "Waiting for approval go test ./...", Buttons: []string{"Run", "Skip"}}

// clientActs sends the next message, or continues, as a client.
func clientActs(t *testing.T, n *Node, act string) {
	t.Helper()
	if act == "send" {
		if r := send(t, n, `{"id":"c1","text":"next"}`); !r.Queued || r.Position != 2 {
			t.Fatalf("send: %+v", r)
		}
	} else if res, err := call(t, n, "agent.continue", `{"id":"c1"}`); err != nil || res.(map[string]any)["action"] != "continue" {
		t.Fatalf("continue: %v %v", res, err)
	}
}

// Spec: 手动停止后不自动续发 — a turn stopped by hand or with an error holds
// the queue, whether a stop hook or the window's own report says so: idle
// reports leave the head waiting until a client sends or continues.
func TestStoppedTurnHoldsTheQueueUntilAClientActs(t *testing.T) {
	stops := map[string]func(*testing.T, *Node, *fakeBridge){
		"aborted hook": func(t *testing.T, n *Node, fb *fakeBridge) {
			hook(t, n, "stop", abortedStop)
			fb.show("c1")
		},
		"error hook": func(t *testing.T, n *Node, fb *fakeBridge) {
			hook(t, n, "stop", `{"conversation_id":"c1","generation_id":"g1","status":"error","loop_count":0}`)
			fb.show("c1")
		},
		// no hooks: the report that ends the turn carries the composer status
		"cancelled report": func(t *testing.T, n *Node, fb *fakeBridge) {
			fb.send(BridgeState{Active: "c1", ComposerStatus: "cancelled", InputReady: true, Focused: true})
		},
	}
	for _, tc := range []struct{ stop, act string }{
		{"aborted hook", "send"}, {"aborted hook", "continue"}, {"error hook", "send"},
		{"cancelled report", "send"}, {"cancelled report", "continue"},
	} {
		t.Run(tc.stop+"/"+tc.act, func(t *testing.T) {
			n := startBridgeNode(t)
			fb := clickingBridge(t, n)
			queuedWhileGenerating(t, n, fb)
			stops[tc.stop](t, n, fb)
			afterGrace(n)
			fb.show("c1")
			time.Sleep(200 * time.Millisecond)
			if ops := fb.opList(); len(ops) != 0 {
				t.Fatalf("a stopped turn must hold the queue: %v", ops)
			}
			clientActs(t, n, tc.act)
			waitFor(t, 2*time.Second, func() bool { return len(fb.opList()) == 1 })
			if ops := fb.opList(); ops[0] != headSent {
				t.Fatalf("the head goes first: %v", ops)
			}
		})
	}
}

// Spec: 手动停止后不自动续发 — the window can report the turn idle before the
// stop hook of the manual stop arrives: the head waits out the grace, and the
// aborted hook that comes within it holds the queue.
func TestIdleReportBeforeTheAbortedHookHoldsTheQueue(t *testing.T) {
	n := startBridgeNode(t)
	fb := clickingBridge(t, n)
	queuedWhileGenerating(t, n, fb)
	fb.show("c1") // the report says nothing about why the turn ended
	time.Sleep(100 * time.Millisecond)
	hook(t, n, "stop", abortedStop)
	afterGrace(n)
	fb.show("c1")
	time.Sleep(200 * time.Millisecond)
	if ops := fb.opList(); len(ops) != 0 {
		t.Fatalf("the head went out before the aborted hook arrived: %v", ops)
	}
}

// Spec: 手动停止后不自动续发 — the grace after a turn ends is a deadline for its
// conversation: later idle reports within it (a status that tells nothing
// filled in, or only input_ready changing) leave the head alone, and an
// aborted stop hook that comes before the deadline holds the queue.
func TestIdleReportsWithinTheGraceWaitForTheStopHook(t *testing.T) {
	for name, second := range map[string]BridgeState{
		"status":      {Active: "c1", ComposerStatus: "none", InputReady: true, Focused: true},
		"input_ready": {Active: "c1", Focused: true},
	} {
		t.Run(name, func(t *testing.T) {
			n := startBridgeNode(t)
			fb := clickingBridge(t, n)
			queuedWhileGenerating(t, n, fb)
			report(t, n, fb, BridgeState{Active: "c1", InputReady: true, Focused: true}) // the turn ends, nothing says how
			report(t, n, fb, second)
			time.Sleep(200 * time.Millisecond)
			if ops := fb.opList(); len(ops) != 0 {
				t.Fatalf("a report within the grace sent the head: %v", ops)
			}
			hook(t, n, "stop", abortedStop)
			afterGrace(n)
			fb.show("c1")
			time.Sleep(200 * time.Millisecond)
			if ops := fb.opList(); len(ops) != 0 || !n.held("c1") {
				t.Fatalf("the aborted hook within the grace must hold the queue: held %v, ops %v", n.held("c1"), ops)
			}
		})
	}
}

// Spec: 手动停止后不自动续发 — the stopped status can show one report after the
// one that shows the turn idle: that later report still decides the turn.
func TestStoppedStatusOneReportLateHoldsTheQueue(t *testing.T) {
	n := startBridgeNode(t)
	fb := clickingBridge(t, n)
	queuedWhileGenerating(t, n, fb)
	report(t, n, fb, BridgeState{Active: "c1", InputReady: true, Focused: true})
	report(t, n, fb, BridgeState{Active: "c1", ComposerStatus: "cancelled", InputReady: true, Focused: true})
	afterGrace(n)
	fb.show("c1")
	time.Sleep(200 * time.Millisecond)
	if ops := fb.opList(); len(ops) != 0 || !n.held("c1") {
		t.Fatalf("a late cancelled must hold the queue: held %v, ops %v", n.held("c1"), ops)
	}
	clientActs(t, n, "send")
	waitFor(t, 2*time.Second, func() bool { return len(fb.opList()) == 1 })
	if ops := fb.opList(); ops[0] != headSent {
		t.Fatalf("after the client sent: %v", ops)
	}
}

// Spec: 手动停止后不自动续发 — the stop and a switch to another conversation can
// land in one report; the conversation still holds its queue once it is
// back in front with the stopped status.
func TestStoppedWhileSwitchingAwayHoldsOnReturn(t *testing.T) {
	n := startBridgeNode(t)
	fb := clickingBridge(t, n)
	queuedWhileGenerating(t, n, fb)
	report(t, n, fb, BridgeState{Active: "c2", ComposerStatus: "completed", InputReady: true, Focused: true})
	report(t, n, fb, BridgeState{Active: "c1", ComposerStatus: "cancelled", InputReady: true, Focused: true})
	afterGrace(n)
	fb.send(BridgeState{Active: "c1", ComposerStatus: "cancelled", InputReady: true, Focused: true})
	time.Sleep(200 * time.Millisecond)
	if ops := fb.opList(); len(ops) != 0 || !n.held("c1") {
		t.Fatalf("back in front with cancelled must hold the queue: held %v, ops %v", n.held("c1"), ops)
	}
	clientActs(t, n, "send")
	waitFor(t, 2*time.Second, func() bool { return len(fb.opList()) == 1 })
	if ops := fb.opList(); ops[0] != headSent {
		t.Fatalf("after the client sent: %v", ops)
	}
}

// An idle composer shows cancelled before it has ever sent anything (seen in
// a logged-in window), a restarted node has not seen any of its turns, and a
// turn already decided keeps showing how it ended: the status of a turn this
// node has not seen running does not hold the queue.
func TestCancelledStatusOfATurnNotSeenRunningDoesNotHold(t *testing.T) {
	t.Run("after a restart", func(t *testing.T) {
		paths := testConfig(t).Paths
		samePaths := func(c *config.Node) { c.Paths = paths }
		first, _ := startBridgeNodeWith(t, Options{}, samePaths)
		hook(t, first, "afterAgentThought", `{"conversation_id":"c3","generation_id":"g1","text":"t"}`)
		if r := send(t, first, `{"id":"c3","text":"queued head"}`); !r.Queued {
			t.Fatalf("queued: %+v", r)
		}
		first.Close()

		n, _ := startBridgeNodeWith(t, Options{}, samePaths)
		fb := clickingBridge(t, n)
		fb.send(BridgeState{Active: "c3", ComposerStatus: "cancelled", InputReady: true, Focused: true})
		waitFor(t, 2*time.Second, func() bool { return len(fb.opList()) == 1 })
		if ops := fb.opList(); ops[0] != `send {"conversation":"c3","text":"queued head"}` || n.held("c3") {
			t.Fatalf("held %v, ops %v", n.held("c3"), ops)
		}
	})
	t.Run("after the stop was decided", func(t *testing.T) {
		n := startBridgeNode(t)
		fb := clickingBridge(t, n)
		queuedWhileGenerating(t, n, fb)
		report(t, n, fb, BridgeState{Active: "c1", ComposerStatus: "cancelled", InputReady: true, Focused: true})
		if !n.held("c1") {
			t.Fatal("the stop must hold the queue")
		}
		clientActs(t, n, "send") // lets the head go
		waitFor(t, 2*time.Second, func() bool { return len(fb.opList()) == 1 })
		// the composer still shows how the stopped turn ended before the
		// head's own turn shows running
		report(t, n, fb, BridgeState{Active: "c1", ComposerStatus: "cancelled", Focused: true})
		if ops := fb.opList(); n.held("c1") || len(ops) != 1 || ops[0] != headSent {
			t.Fatalf("a decided turn was decided again: held %v, ops %v", n.held("c1"), ops)
		}
	})
}

// Spec: 往对话发消息与队列 — a stop hook and the window can disagree about one
// turn, and either one saying stopped holds the queue: a completed from the
// other source in the same turn leaves the hold in place; a later turn the
// window shows start lets it go once it completes, whichever source says so.
func TestStoppedBySourceOutlivesACompletedOfTheSameTurn(t *testing.T) {
	windowCompleted := func(t *testing.T, n *Node, fb *fakeBridge) {
		report(t, n, fb, BridgeState{Active: "c1", ComposerStatus: "completed", InputReady: true, Focused: true})
	}
	cases := map[string]struct {
		stop, complete, next func(*testing.T, *Node, *fakeBridge)
	}{
		"hook aborted, window completed": {
			stop:     func(t *testing.T, n *Node, _ *fakeBridge) { hook(t, n, "stop", abortedStop) },
			complete: windowCompleted,
			next: func(t *testing.T, n *Node, fb *fakeBridge) {
				report(t, n, fb, BridgeState{Active: "c1", Generating: true, InputReady: true, Focused: true})
				windowCompleted(t, n, fb)
			},
		},
		"window cancelled, hook completed": {
			stop: func(t *testing.T, n *Node, fb *fakeBridge) {
				report(t, n, fb, BridgeState{Active: "c1", ComposerStatus: "cancelled", InputReady: true, Focused: true})
			},
			complete: func(t *testing.T, n *Node, _ *fakeBridge) {
				hook(t, n, "stop", `{"conversation_id":"c1","generation_id":"g1","status":"completed","loop_count":0}`)
			},
			next: func(t *testing.T, n *Node, fb *fakeBridge) {
				// the window shows the later turn start: hooks alone cannot
				// tell it from the turn the window saw stopped
				report(t, n, fb, BridgeState{Active: "c1", Generating: true, InputReady: true, Focused: true})
				hook(t, n, "afterAgentResponse", `{"conversation_id":"c1","generation_id":"g2","text":"r"}`)
				report(t, n, fb, BridgeState{Active: "c1", InputReady: true, Focused: true})
				hook(t, n, "stop", completedStop)
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			n := startBridgeNode(t)
			fb := clickingBridge(t, n)
			queuedWhileGenerating(t, n, fb)
			hook(t, n, "afterAgentResponse", `{"conversation_id":"c1","generation_id":"g1","text":"r"}`)
			tc.stop(t, n, fb)
			tc.complete(t, n, fb)
			afterGrace(n)
			fb.show("c1")
			time.Sleep(200 * time.Millisecond)
			if ops := fb.opList(); len(ops) != 0 || !n.held("c1") {
				t.Fatalf("a completed of the same turn lifted the stop: held %v, ops %v", n.held("c1"), ops)
			}
			tc.next(t, n, fb)
			waitFor(t, n.idleGrace+underLoad, func() bool { return len(fb.opList()) == 1 })
			if ops := fb.opList(); ops[0] != headSent || n.held("c1") {
				t.Fatalf("after a later turn completed: held %v, ops %v", n.held("c1"), ops)
			}
		})
	}
}

// Spec: 手动停止后不自动续发 — the latest stop decides which generation holds
// the queue: a stop hook held it for g1, then the window saw the next turn run
// and stop by hand. The completed stop hook of that turn (g2) is the other
// source of the same turn and leaves the hold in place.
func TestLatestStopHoldDecidesTheGeneration(t *testing.T) {
	n := startBridgeNode(t)
	fb := clickingBridge(t, n)
	queuedWhileGenerating(t, n, fb)
	hook(t, n, "stop", abortedStop)
	report(t, n, fb, BridgeState{Active: "c1", InputReady: true, Focused: true})
	// the user goes on in Cursor: the next turn runs and is stopped by hand
	report(t, n, fb, BridgeState{Active: "c1", Generating: true, InputReady: true, Focused: true})
	report(t, n, fb, BridgeState{Active: "c1", ComposerStatus: "cancelled", InputReady: true, Focused: true})
	hook(t, n, "stop", completedStop)
	afterGrace(n)
	fb.show("c1")
	time.Sleep(200 * time.Millisecond)
	if ops := fb.opList(); len(ops) != 0 || !n.held("c1") {
		t.Fatalf("a completed of the turn the window saw stopped lifted the hold: held %v, ops %v", n.held("c1"), ops)
	}
}

// Spec: 手动停止后不自动续发 — only a window showing the conversation go from
// idle to running starts a turn. The first progress hook of a turn can come
// after the window reported that turn stopped; the completed stop hook of the
// same turn then leaves the hold in place.
func TestTurnStartsOnlyOnAWindowFlip(t *testing.T) {
	n := startBridgeNode(t)
	fb := clickingBridge(t, n)
	queuedWhileGenerating(t, n, fb)
	report(t, n, fb, BridgeState{Active: "c1", ComposerStatus: "cancelled", InputReady: true, Focused: true})
	// the turn's hooks are slower than the window's report
	hook(t, n, "afterAgentResponse", `{"conversation_id":"c1","generation_id":"g1","text":"r"}`)
	hook(t, n, "stop", `{"conversation_id":"c1","generation_id":"g1","status":"completed","loop_count":0}`)
	afterGrace(n)
	fb.show("c1")
	time.Sleep(200 * time.Millisecond)
	if ops := fb.opList(); len(ops) != 0 || !n.held("c1") {
		t.Fatalf("a late progress hook started another turn: held %v, ops %v", n.held("c1"), ops)
	}
}

// A turn a window reports ending completed lets the head go without any
// hook, once the grace for a late stop hook has passed.
func TestCompletedReportSendsTheHeadAfterTheGrace(t *testing.T) {
	n := startBridgeNode(t)
	fb := clickingBridge(t, n)
	queuedWhileGenerating(t, n, fb)
	ended := time.Now()
	fb.send(BridgeState{Active: "c1", ComposerStatus: "completed", InputReady: true, Focused: true})
	time.Sleep(n.idleGrace / 2)
	if ops := fb.opList(); len(ops) != 0 {
		t.Fatalf("the head went out within the grace: %v", ops)
	}
	waitFor(t, n.idleGrace+underLoad, func() bool { return len(fb.opList()) == 1 })
	if ops := fb.opList(); ops[0] != headSent || time.Since(ended) < n.idleGrace {
		t.Fatalf("after %v: %v", time.Since(ended), ops)
	}
}

// A completed turn after a manual stop (the user went on in Cursor) lets
// the held queue go: a completed stop hook while the bridge is online, or
// the window's report of a turn that ended completed.
func TestCompletedTurnLetsAStopHoldGo(t *testing.T) {
	for name, complete := range map[string]func(*testing.T, *Node, *fakeBridge){
		"hook": func(t *testing.T, n *Node, _ *fakeBridge) { hook(t, n, "stop", completedStop) },
		"report": func(_ *testing.T, _ *Node, fb *fakeBridge) {
			fb.send(BridgeState{Active: "c1", Generating: true, InputReady: true, Focused: true})
			fb.send(BridgeState{Active: "c1", ComposerStatus: "completed", InputReady: true, Focused: true})
		},
	} {
		t.Run(name, func(t *testing.T) {
			n := startBridgeNode(t)
			fb := clickingBridge(t, n)
			queuedWhileGenerating(t, n, fb)
			hook(t, n, "stop", abortedStop)
			fb.show("c1")
			afterGrace(n)
			if ops := fb.opList(); len(ops) != 0 {
				t.Fatalf("held after the manual stop: %v", ops)
			}
			complete(t, n, fb)
			waitFor(t, n.idleGrace+underLoad, func() bool { return len(fb.opList()) == 1 })
			if ops := fb.opList(); ops[0] != headSent {
				t.Fatalf("after the completed turn: %v", ops)
			}
		})
	}
}

// A card and a manual stop hold the queue each on their own: the card going
// away leaves the stop's hold in place.
func TestStopHoldOutlivesItsCard(t *testing.T) {
	n := startBridgeNode(t)
	fb := clickingBridge(t, n)
	queuedWhileGenerating(t, n, fb)
	hook(t, n, "stop", abortedStop)
	fb.show("c1", approvalShown)
	fb.show("c1") // the card has gone
	afterGrace(n)
	fb.show("c1")
	time.Sleep(200 * time.Millisecond)
	if ops := fb.opList(); len(ops) != 0 || !n.held("c1") {
		t.Fatalf("the stop must still hold the queue: held %v, ops %v", n.held("c1"), ops)
	}
	clientActs(t, n, "send")
	waitFor(t, 2*time.Second, func() bool { return len(fb.opList()) == 1 })
	if ops := fb.opList(); ops[0] != headSent {
		t.Fatalf("after the client sent: %v", ops)
	}
}

// A window that disconnects no longer shows its cards: their hold goes with
// it, and the next window that shows the conversation idle sends the head.
func TestWindowDisconnectLetsTheCardHoldGo(t *testing.T) {
	n := startBridgeNode(t)
	fb := clickingBridge(t, n)
	queuedWhileGenerating(t, n, fb)
	fb.show("c1", approvalShown)
	waitFor(t, underLoad, func() bool { return n.held("c1") })
	fb.c.CloseNow()
	waitFor(t, underLoad, func() bool { return !n.br.Connected() })
	if n.held("c1") {
		t.Fatal("the card hold must go with the window")
	}
	next := clickingBridge(t, n)
	next.show("c1")
	waitFor(t, n.idleGrace+underLoad, func() bool { return len(next.opList()) == 1 })
	if ops := next.opList(); ops[0] != headSent || len(fb.opList()) != 0 {
		t.Fatalf("new window %v, old window %v", ops, fb.opList())
	}
}

// testClock runs with the wall clock plus what a test has skipped ahead.
type testClock struct {
	mu   sync.Mutex
	skip time.Duration
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return time.Now().Add(c.skip)
}

func (c *testClock) Skip(d time.Duration) {
	c.mu.Lock()
	c.skip += d
	c.mu.Unlock()
}

// Spec: 中断卡片出现时不发队头 — without hooks the head waits for the turn the
// automatic Resume brought back: it goes out once the window has shown that
// turn running and ending, or, when the window never shows it, once
// awaitTurn has passed.
func TestNetworkRecoveryWithoutHooksReleasesTheHead(t *testing.T) {
	for _, seen := range []bool{true, false} {
		t.Run(fmt.Sprintf("turn seen=%v", seen), func(t *testing.T) {
			clock := &testClock{}
			n, _ := startBridgeNodeWith(t, Options{Now: clock.Now})
			fb := clickingBridge(t, n)
			sub := n.Hub.Subscribe(64)
			defer sub.Close()
			queuedWhileGenerating(t, n, fb)
			fb.show("c1", networkResumeCard)
			if ev, _ := nextInterrupt(t, sub); ev.Action != "resume" || !ev.Auto {
				t.Fatalf("%+v", ev)
			}
			fb.show("c1") // the card has gone; the resumed turn has not shown yet
			afterGrace(n)
			if ops := fb.opList(); len(ops) != 1 {
				t.Fatalf("only Resume may act until the resumed turn is over: %v", ops)
			}
			if seen {
				fb.send(BridgeState{Active: "c1", Generating: true, InputReady: true, Focused: true})
				fb.show("c1")
			} else {
				clock.Skip(awaitTurn + time.Second)
				fb.show("c1")
			}
			waitFor(t, n.idleGrace+underLoad, func() bool { return len(fb.opList()) == 2 })
			if ops := fb.opList(); ops[1] != headSent || n.Queue.Len("c1") != 0 {
				t.Fatalf("after the resumed turn: %v", ops)
			}
		})
	}
}

// The card can stay in the conversation after Resume: once the node's own
// recovery has been seen running, the card no longer holds the queue.
func TestNetworkCardThatStaysLetsGoOnceTheRecoveryRuns(t *testing.T) {
	n := startBridgeNode(t)
	fb := clickingBridge(t, n)
	sub := n.Hub.Subscribe(64)
	defer sub.Close()
	queuedWhileGenerating(t, n, fb)
	fb.show("c1", networkResumeCard)
	if ev, _ := nextInterrupt(t, sub); ev.Action != "resume" {
		t.Fatalf("%+v", ev)
	}
	fb.send(BridgeState{Active: "c1", Generating: true, InputReady: true, Focused: true, Cards: []Card{networkResumeCard}})
	fb.show("c1", networkResumeCard) // the resumed turn has ended, the card is still there
	waitFor(t, n.idleGrace+underLoad, func() bool { return len(fb.opList()) == 2 })
	if ops := fb.opList(); ops[1] != headSent {
		t.Fatalf("after the resumed turn: %v", ops)
	}
}

// A network card can show while the turn still runs (The connection
// stalled, Try again): the reports after the automatic Try again may still
// be that turn. The card holds the queue until the conversation is seen going
// from idle to running after the press.
func TestNetworkCardWhileRunningHoldsUntilTheRecoveryStarts(t *testing.T) {
	n := startBridgeNode(t)
	fb := clickingBridge(t, n)
	sub := n.Hub.Subscribe(64)
	defer sub.Close()
	queuedWhileGenerating(t, n, fb)
	stalled := networkCard
	stalled.Conversation = "c1"
	fb.send(BridgeState{Active: "c1", Generating: true, InputReady: true, Focused: true, Cards: []Card{stalled}})
	if ev, _ := nextInterrupt(t, sub); ev.Action != "resume" || !ev.Auto {
		t.Fatalf("%+v", ev)
	}
	report(t, n, fb, BridgeState{Active: "c1", Generating: true, Focused: true, Cards: []Card{stalled}}) // still the old turn
	report(t, n, fb, BridgeState{Active: "c1", InputReady: true, Focused: true, Cards: []Card{stalled}}) // it breaks off, the card stays
	afterGrace(n)
	if ops := fb.opList(); len(ops) != 1 || !n.held("c1") {
		t.Fatalf("only Try again may act until the recovery shows: held %v, ops %v", n.held("c1"), ops)
	}
	report(t, n, fb, BridgeState{Active: "c1", Generating: true, InputReady: true, Focused: true, Cards: []Card{stalled}})
	fb.show("c1", stalled) // the resumed turn has ended, the card is still there
	waitFor(t, n.idleGrace+underLoad, func() bool { return len(fb.opList()) == 2 })
	if ops := fb.opList(); ops[1] != headSent {
		t.Fatalf("after the resumed turn: %v", ops)
	}
}

// Spec: 中断卡片出现时不发队头 — after the automatic Try again on a card shown
// while the turn runs, the next report can still be that turn; it can break
// off and take the card with it, and the resumed turn can show only after
// the grace. Until the conversation goes from idle to running after the
// press the head waits; it goes out once that turn has ended.
func TestRecoveryStartsOnlyOnAFlipAfterTheMark(t *testing.T) {
	n := startBridgeNode(t)
	fb := clickingBridge(t, n)
	sub := n.Hub.Subscribe(64)
	defer sub.Close()
	queuedWhileGenerating(t, n, fb)
	stalled := networkCard
	stalled.Conversation = "c1"
	fb.send(BridgeState{Active: "c1", Generating: true, InputReady: true, Focused: true, Cards: []Card{stalled}})
	if ev, _ := nextInterrupt(t, sub); ev.Action != "resume" || !ev.Auto {
		t.Fatalf("%+v", ev)
	}
	report(t, n, fb, BridgeState{Active: "c1", Generating: true, Focused: true, Cards: []Card{stalled}}) // still the old turn
	report(t, n, fb, BridgeState{Active: "c1", InputReady: true, Focused: true})                         // it breaks off, the card goes with it
	afterGrace(n)
	if ops := fb.opList(); len(ops) != 1 {
		t.Fatalf("the head went out before the recovery showed: %v", ops)
	}
	report(t, n, fb, BridgeState{Active: "c1", Generating: true, InputReady: true, Focused: true}) // the resumed turn
	if ops := fb.opList(); len(ops) != 1 {
		t.Fatalf("the head went out while the resumed turn runs: %v", ops)
	}
	fb.show("c1") // the resumed turn has ended
	waitFor(t, n.idleGrace+underLoad, func() bool { return len(fb.opList()) == 2 })
	if ops := fb.opList(); ops[1] != headSent {
		t.Fatalf("after the resumed turn: %v", ops)
	}
}

// A dispatch the bridge did not answer in time may have gone out: it is not
// put back for a second send, the clients hear of it and the queue waits for
// a person. Any other failure puts the head back.
func TestUnansweredDispatchIsNotSentTwice(t *testing.T) {
	n, logs := newTestNode(t)
	fs := &fakeSender{connected: true}
	n.SetSender(fs)
	n.dispatchSettle = 0
	sub := n.Hub.Subscribe(64)
	defer sub.Close()
	sub.Watch("c1", true)
	hook(t, n, "afterAgentThought", `{"conversation_id":"c1","generation_id":"g1","text":"t"}`)
	send(t, n, `{"id":"c1","text":"maybe sent"}`)
	send(t, n, `{"id":"c1","text":"waiting"}`)
	setFail := func(err error) {
		fs.mu.Lock()
		fs.fail = err
		fs.mu.Unlock()
	}
	setFail(&errBridge{reason: "not-found"})
	hook(t, n, "stop", `{"conversation_id":"c1","generation_id":"g1","status":"completed","loop_count":0}`)
	waitFor(t, time.Second, func() bool { return strings.Contains(logs.String(), `"msg":"queue dispatch failed"`) })
	if got := queueTexts(t, n, "c1"); got != "maybe sent,waiting" {
		t.Fatalf("a refused dispatch goes back to the head: %s", got)
	}
	setFail(errSendUnanswered)
	hook(t, n, "stop", completedStop)
	var failed struct {
		Type, Action, Reason, Via string
		ItemID                    string `json:"item_id"`
	}
	for failed.Action != "failed" {
		ev := nextOf(t, sub, protocol.EventConversation)
		failed.Action = ""
		_ = json.Unmarshal(ev.Data, &failed)
	}
	if failed.Type != "queue" || failed.Reason != "uncertain" || failed.Via != "bridge" || failed.ItemID == "" {
		t.Fatalf("event %+v", failed)
	}
	if got := queueTexts(t, n, "c1"); got != "waiting" || !n.held("c1") {
		t.Fatalf("queue %q held %v", got, n.held("c1"))
	}
	setFail(nil)
	n.ObserveUI("c1", false)
	time.Sleep(200 * time.Millisecond)
	if got := fs.list(); len(got) != 0 {
		t.Fatalf("nothing goes out until a person acts: %v", got)
	}
	send(t, n, `{"id":"c1","text":"next"}`)
	waitFor(t, time.Second, func() bool { return len(fs.list()) == 1 })
	if got := fs.list(); got[0] != "c1:waiting" {
		t.Fatalf("the unanswered message must not go out again: %v", got)
	}
	if out := logs.String(); !strings.Contains(out, `"msg":"queue dispatch unanswered`) || strings.Contains(out, "maybe sent") {
		t.Fatalf("log:\n%s", out)
	}
}

// A direct send the bridge did not answer in time may have gone out, like an
// unanswered dispatch: the client is told so rather than given a plain
// timeout, the clients get the uncertain event, the conversation is held and
// nothing is sent again by itself.
func TestUnansweredDirectSendIsReportedAsUncertain(t *testing.T) {
	n, logs := newTestNode(t)
	fs := &fakeSender{connected: true, fail: errSendUnanswered}
	n.SetSender(fs)
	n.dispatchSettle = 0
	sub := n.Hub.Subscribe(64)
	defer sub.Close()
	sub.Watch("c1", true)
	_, err := call(t, n, "conversation.send", `{"id":"c1","text":"maybe sent"}`)
	var pe *protocol.Error
	if !errors.As(err, &pe) || pe.Code != protocol.CodeUnavailable || !strings.Contains(pe.Message, "may have gone out") {
		t.Fatalf("error %v", err)
	}
	var failed struct {
		Type, Action, Reason, Via string
	}
	_ = json.Unmarshal(nextOf(t, sub, protocol.EventConversation).Data, &failed)
	if failed.Type != "queue" || failed.Action != "failed" || failed.Reason != "uncertain" || failed.Via != "bridge" {
		t.Fatalf("event %+v", failed)
	}
	if !n.held("c1") || n.Queue.Len("c1") != 0 {
		t.Fatalf("held %v, queue %d", n.held("c1"), n.Queue.Len("c1"))
	}
	if out := logs.String(); !strings.Contains(out, `"msg":"send unanswered: not sent again"`) || strings.Contains(out, "maybe sent") {
		t.Fatalf("log:\n%s", out)
	}
	fs.mu.Lock()
	fs.fail = nil
	fs.mu.Unlock()
	n.ObserveUI("c1", false)
	time.Sleep(100 * time.Millisecond)
	if got := fs.list(); len(got) != 0 {
		t.Fatalf("nothing goes out by itself: %v", got)
	}
	if r := send(t, n, `{"id":"c1","text":"next"}`); !r.Sent {
		t.Fatalf("next: %+v", r)
	}
	if got := fs.list(); len(got) != 1 || got[0] != "c1:next" {
		t.Fatalf("the unanswered message must not go out again: %v", got)
	}
}

// A stop hold whose queue is empty holds nothing back: a restarted node drops
// its mark; one with messages waiting stays held.
func TestRestartDropsTheStopHoldOfAnEmptyQueue(t *testing.T) {
	cfg := testConfig(t)
	start := func() *Node {
		t.Helper()
		n, err := New(cfg, Options{Logger: slog.New(slog.NewJSONHandler(&syncBuffer{}, nil))})
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	first := start()
	for _, conv := range []string{"c1", "c2"} {
		hook(t, first, "afterAgentThought", `{"conversation_id":"`+conv+`","generation_id":"g1","text":"t"}`)
		if conv == "c2" {
			send(t, first, `{"id":"c2","text":"waiting"}`)
		}
		hook(t, first, "stop", `{"conversation_id":"`+conv+`","generation_id":"g1","status":"aborted","loop_count":0}`)
	}
	first.Close()
	if held, err := first.Queue.Held(); err != nil || strings.Join(held, ",") != "c1,c2" {
		t.Fatalf("marks before the restart: %v %v", held, err)
	}
	second := start()
	defer second.Close()
	if second.held("c1") || !second.held("c2") {
		t.Fatalf("after the restart: c1 held %v, c2 held %v", second.held("c1"), second.held("c2"))
	}
	if held, err := second.Queue.Held(); err != nil || strings.Join(held, ",") != "c2" {
		t.Fatalf("marks after the restart: %v %v", held, err)
	}
}

// Spec: 往对话发消息与队列 — a manual stop's hold is kept next to the queue: a
// restarted node does not send the head until a client acts, and the client's
// send lets it go for good.
func TestStopHoldSurvivesANodeRestart(t *testing.T) {
	cfg := testConfig(t)
	start := func() (*Node, *fakeSender) {
		t.Helper()
		n, err := New(cfg, Options{Logger: slog.New(slog.NewJSONHandler(&syncBuffer{}, nil))})
		if err != nil {
			t.Fatal(err)
		}
		fs := &fakeSender{connected: true}
		n.SetSender(fs)
		n.dispatchSettle = 0
		return n, fs
	}
	first, _ := start()
	hook(t, first, "afterAgentThought", `{"conversation_id":"c1","generation_id":"g1","text":"t"}`)
	send(t, first, `{"id":"c1","text":"survives"}`)
	hook(t, first, "stop", abortedStop)
	first.Close()

	second, fs := start()
	second.ObserveUI("c1", false)
	time.Sleep(200 * time.Millisecond)
	if got := fs.list(); len(got) != 0 {
		t.Fatalf("a restarted node sent the head after a manual stop: %v", got)
	}
	send(t, second, `{"id":"c1","text":"next"}`)
	waitFor(t, time.Second, func() bool { return len(fs.list()) == 1 })
	if got := fs.list(); got[0] != "c1:survives" {
		t.Fatalf("after the client's send: %v", got)
	}
	second.Close()

	third, fs := start()
	defer third.Close()
	third.ObserveUI("c1", false)
	waitFor(t, time.Second, func() bool { return len(fs.list()) == 1 })
	if got := fs.list(); got[0] != "c1:next" {
		t.Fatalf("the client's send let the hold go for good: %v", got)
	}
}

// Spec: 生成中发两条 — two clients send to an idle conversation at once. The
// second waits for the first one's direct send; the script finds the turn
// running, so the first is queued at the head and the second behind it, and
// they go out in that order.
func TestConcurrentSendsKeepTheirOrder(t *testing.T) {
	n := startBridgeNode(t)
	fb := clickingBridge(t, n)
	release := make(chan struct{})
	var releaseOnce sync.Once
	let := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(let) // a failed wait must not leave A's send held while the node closes
	holdA := true
	took := 0 // sends the script answered done; fb.mu
	fb.mu.Lock()
	fb.concurrent = true
	fb.reply = func(op string, args json.RawMessage) (any, string) {
		var a struct {
			Text string `json:"text"`
		}
		_ = json.Unmarshal(args, &a)
		fb.mu.Lock()
		generating, first := fb.state.Generating, holdA && a.Text == "A"
		if first {
			holdA = false
		}
		fb.mu.Unlock()
		switch {
		case op != "send":
		case first:
			// A's turn started in the meantime (typed in Cursor): busy
			<-release
			fb.send(BridgeState{Active: "c1", Generating: true, InputReady: true, Focused: true})
			return nil, "busy"
		case generating:
			return nil, "busy"
		default:
			fb.mu.Lock()
			took++
			fb.mu.Unlock()
		}
		return map[string]bool{"done": true}, ""
	}
	fb.mu.Unlock()
	fb.show("c1")
	// c1 in front, so A's send goes straight to the send op
	waitFor(t, underLoad, func() bool { return n.br.count() == 1 && n.br.list()[0].snapshot().Active == "c1" })
	a := sendAsync(n, `{"id":"c1","text":"A"}`)
	waitFor(t, underLoad, func() bool { return len(fb.opList()) == 1 })
	b := sendAsync(n, `{"id":"c1","text":"B"}`)
	time.Sleep(200 * time.Millisecond)
	if ops := fb.opList(); len(ops) != 1 {
		t.Fatalf("B reached the script while A's send was in flight: %v", ops)
	}
	let()
	ra, rb := settle(t, a), settle(t, b)
	if ra.err != nil || rb.err != nil || !ra.Queued || ra.Position != 1 || !rb.Queued || rb.Position != 2 || queueTexts(t, n, "c1") != "A,B" {
		t.Fatalf("A %+v, B %+v, queue %s", ra, rb, queueTexts(t, n, "c1"))
	}
	fb.show("c1") // the running turn ends: A goes out
	waitFor(t, n.idleGrace+underLoad, func() bool { return len(fb.opList()) == 2 })
	// the script answers after it lists the op; a turn reported running before
	// that answer would make A's send busy
	waitFor(t, underLoad, func() bool { fb.mu.Lock(); defer fb.mu.Unlock(); return took == 1 })
	fb.send(BridgeState{Active: "c1", Generating: true, InputReady: true, Focused: true})
	fb.show("c1") // A's turn ends: B goes out
	waitFor(t, n.idleGrace+underLoad, func() bool { return len(fb.opList()) == 3 })
	ops := fb.opList()
	if ops[1] != `send {"conversation":"c1","text":"A"}` || ops[2] != `send {"conversation":"c1","text":"B"}` {
		t.Fatalf("A must go out before B: %v", ops)
	}
}

// inputCounter is a fake script's send handler that counts the sends it is
// typing at once; hold names a text whose send waits until release closes.
type inputCounter struct {
	fb      *fakeBridge
	hold    string
	release chan struct{}
	started func() // called once the held send has been let go, before it answers
	once    sync.Once
	mu      sync.Mutex
	now     int
	most    int
}

// let closes release; safe to call again, so a test also leaves it to
// t.Cleanup in case it fails before letting the held send go.
func (ic *inputCounter) let() { ic.once.Do(func() { close(ic.release) }) }

func (ic *inputCounter) reply(op string, args json.RawMessage) (any, string) {
	if op != "send" {
		return map[string]bool{"done": true}, ""
	}
	var a struct {
		Text string `json:"text"`
	}
	_ = json.Unmarshal(args, &a)
	ic.mu.Lock()
	ic.now++
	if ic.now > ic.most {
		ic.most = ic.now
	}
	ic.mu.Unlock()
	defer func() {
		ic.mu.Lock()
		ic.now--
		ic.mu.Unlock()
	}()
	if a.Text == ic.hold {
		<-ic.release
		if ic.started != nil {
			ic.started()
		}
		return map[string]bool{"done": true}, ""
	}
	ic.fb.mu.Lock()
	generating := ic.fb.state.Generating
	ic.fb.mu.Unlock()
	if generating {
		return nil, "busy"
	}
	return map[string]bool{"done": true}, ""
}

func (ic *inputCounter) mostAtOnce() int {
	ic.mu.Lock()
	defer ic.mu.Unlock()
	return ic.most
}

// countInputs makes fb answer side by side like the real script, holding the
// send of text until the returned counter's release is closed.
func countInputs(fb *fakeBridge, text string) *inputCounter {
	ic := &inputCounter{fb: fb, hold: text, release: make(chan struct{})}
	fb.mu.Lock()
	fb.concurrent = true
	fb.reply = ic.reply
	fb.mu.Unlock()
	return ic
}

type asyncSendResult struct {
	sendResult
	err error
}

// sendAsync calls conversation.send on its own goroutine. The goroutine
// never touches a *testing.T: it can outlive a test that already failed.
func sendAsync(n *Node, args string) <-chan asyncSendResult {
	out := make(chan asyncSendResult, 1)
	go func() {
		res, err := n.Do(context.Background(), Caller{}, "conversation.send", json.RawMessage(args))
		var r sendResult
		if res != nil {
			raw, _ := json.Marshal(res)
			_ = json.Unmarshal(raw, &r)
		}
		out <- asyncSendResult{r, err}
	}()
	return out
}

// settle is a sendAsync's answer, waiting at most underLoad for it.
func settle(t *testing.T, ch <-chan asyncSendResult) asyncSendResult {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(underLoad):
		t.Fatalf("the send did not answer within %v", underLoad)
		return asyncSendResult{}
	}
}

// Spec: 往对话发消息与队列 — a client's send that arrives while a queue dispatch
// is still typing into the conversation waits for it: the two never type at
// once, and the client's message goes out after the head, here queued
// behind it because the head's turn has started meanwhile.
func TestSendWaitsForADispatchInFlight(t *testing.T) {
	n := startBridgeNode(t)
	fb := clickingBridge(t, n)
	ic := countInputs(fb, "queued head")
	t.Cleanup(ic.let)
	ic.started = func() { fb.send(BridgeState{Active: "c1", Generating: true, InputReady: true, Focused: true}) }
	queuedWhileGenerating(t, n, fb)
	fb.show("c1") // the turn ends: the head goes out after the grace
	waitFor(t, n.idleGrace+underLoad, func() bool { return len(fb.opList()) == 1 })
	direct := sendAsync(n, `{"id":"c1","text":"direct"}`)
	time.Sleep(200 * time.Millisecond)
	if ops := fb.opList(); len(ops) != 1 {
		t.Fatalf("the client's send reached the script while the head was typed: %v", ops)
	}
	ic.let()
	if r := settle(t, direct); r.err != nil || !r.Queued || r.Position != 1 {
		t.Fatalf("direct: %+v", r)
	}
	fb.show("c1") // the head's turn ends: the client's message follows
	waitFor(t, n.idleGrace+underLoad, func() bool { return len(fb.opList()) == 2 })
	if ops := fb.opList(); ops[0] != headSent || ops[1] != `send {"conversation":"c1","text":"direct"}` || ic.mostAtOnce() != 1 {
		t.Fatalf("ops %v, at once %d", ops, ic.mostAtOnce())
	}
}

// The automatic 继续 for a network card without Resume waits like any send:
// it is not typed while a client's send into the conversation is in flight.
func TestAutomaticContinueWaitsForASendInFlight(t *testing.T) {
	n := startBridgeNode(t)
	fb := clickingBridge(t, n)
	ic := countInputs(fb, "direct")
	t.Cleanup(ic.let)
	sub := n.Hub.Subscribe(64)
	defer sub.Close()
	report(t, n, fb, BridgeState{Active: "c1", InputReady: true, Focused: true})
	direct := sendAsync(n, `{"id":"c1","text":"direct"}`)
	waitFor(t, underLoad, func() bool { return len(fb.opList()) == 1 })
	noResume := Card{ID: "n2", Conversation: "c1", Text: "Connection failed The connection stalled. Please try again.", Buttons: []string{"Reload Window"}}
	fb.show("c1", noResume)
	time.Sleep(300 * time.Millisecond)
	if ops := fb.opList(); len(ops) != 1 {
		t.Fatalf("继续 was typed while the client's send was in flight: %v", ops)
	}
	ic.let()
	if r := settle(t, direct); r.err != nil || !r.Sent {
		t.Fatalf("direct: %+v", r)
	}
	if ev, _ := nextInterrupt(t, sub); ev.Action != "continue" || !ev.Auto {
		t.Fatalf("%+v", ev)
	}
	waitFor(t, underLoad, func() bool { return len(fb.opList()) >= 2 })
	if ops := fb.opList(); len(ops) != 2 || ops[1] != `send {"conversation":"c1","text":"继续"}` || ic.mostAtOnce() != 1 {
		t.Fatalf("ops %v, at once %d", ops, ic.mostAtOnce())
	}
}

// Spec: 额度或账单卡在屏时每次只放行一条 — while a billing card is on screen only
// a client's send lets a message go, one per send: idle reports send nothing,
// not even after the turn that message started has ended on the same card.
func TestBillingCardLetsOneMessageGoPerClientSend(t *testing.T) {
	n := startBridgeNode(t)
	fb := clickingBridge(t, n)
	queuedWhileGenerating(t, n, fb)
	if r := send(t, n, `{"id":"c1","text":"second"}`); !r.Queued || r.Position != 2 {
		t.Fatalf("second: %+v", r)
	}
	billing := billingCard
	billing.Conversation = "c1"
	fb.show("c1", billing) // the turn ended on a billing error
	afterGrace(n)
	if ops := fb.opList(); len(ops) != 0 {
		t.Fatalf("nothing goes out by itself while the card is shown: %v", ops)
	}
	if r := send(t, n, `{"id":"c1","text":"third"}`); !r.Queued || r.Position != 3 {
		t.Fatalf("third: %+v", r)
	}
	waitFor(t, 2*time.Second, func() bool { return len(fb.opList()) == 1 })
	if ops := fb.opList(); ops[0] != headSent {
		t.Fatalf("the client's send lets the head go: %v", ops)
	}
	// that message's turn runs into the same error; the card never leaves
	fb.send(BridgeState{Active: "c1", Generating: true, InputReady: true, Focused: true, Cards: []Card{billing}})
	fb.show("c1", billing)
	afterGrace(n)
	fb.show("c1", billing)
	time.Sleep(200 * time.Millisecond)
	if ops := fb.opList(); len(ops) != 1 || queueTexts(t, n, "c1") != "second,third" {
		t.Fatalf("one message per client send while the card is shown: %v, queue %s", ops, queueTexts(t, n, "c1"))
	}
	fb.show("c1") // the card has gone
	waitFor(t, 2*time.Second, func() bool { return len(fb.opList()) == 2 })
	if ops := fb.opList(); ops[1] != `send {"conversation":"c1","text":"second"}` {
		t.Fatalf("after the card went: %v", ops)
	}
}

// Spec: 额度或账单卡在屏时每次只放行一条 — billing and quota are about the
// account: a billing banner (in no composer) of the window that shows c1
// keeps c2's completed stop from sending c2's head, and a client's send to
// c2 lets one message go until the banner has gone.
func TestBillingBannerHoldsEveryConversation(t *testing.T) {
	n := startBridgeNode(t)
	fb := clickingBridge(t, n)
	fb.mu.Lock()
	fb.reply = func(op string, args json.RawMessage) (any, string) {
		if op == "open_conversation" {
			var a struct {
				ID string `json:"id"`
			}
			_ = json.Unmarshal(args, &a)
			go fb.send(BridgeState{Active: a.ID, InputReady: true, Focused: true, Cards: []Card{billingCard}})
		}
		return map[string]bool{"done": true}, ""
	}
	fb.mu.Unlock()
	hook(t, n, "afterAgentThought", `{"conversation_id":"c2","generation_id":"g1","text":"t"}`)
	for i, text := range []string{"first", "second"} {
		if r := send(t, n, `{"id":"c2","text":"`+text+`"}`); !r.Queued || r.Position != i+1 {
			t.Fatalf("%s: %+v", text, r)
		}
	}
	report(t, n, fb, BridgeState{Active: "c1", InputReady: true, Focused: true, Cards: []Card{billingCard}})
	hook(t, n, "stop", `{"conversation_id":"c2","generation_id":"g1","status":"completed","loop_count":0}`)
	time.Sleep(300 * time.Millisecond)
	if ops := fb.opList(); len(ops) != 0 {
		t.Fatalf("c2's stop sent its head while a billing banner is shown: %v", ops)
	}
	if r := send(t, n, `{"id":"c2","text":"third"}`); !r.Queued || r.Position != 3 {
		t.Fatalf("third: %+v", r)
	}
	waitFor(t, 2*time.Second, func() bool { return len(fb.opList()) == 2 })
	if ops := fb.opList(); ops[0] != `open_conversation {"id":"c2"}` || ops[1] != `send {"conversation":"c2","text":"first"}` {
		t.Fatalf("the client's send lets c2's head go: %v", ops)
	}
	// that message's turn runs into the same banner
	report(t, n, fb, BridgeState{Active: "c2", Generating: true, InputReady: true, Focused: true, Cards: []Card{billingCard}})
	fb.show("c2", billingCard)
	afterGrace(n)
	fb.show("c2", billingCard)
	time.Sleep(200 * time.Millisecond)
	// c1, in front before the send, may come back in between: count sends
	if sends := sendOps(fb.opList()); len(sends) != 1 || queueTexts(t, n, "c2") != "second,third" {
		t.Fatalf("one message per client send while the banner is shown: %v, queue %s", fb.opList(), queueTexts(t, n, "c2"))
	}
	fb.show("c2") // the banner has gone
	waitFor(t, 4*time.Second, func() bool { return len(sendOps(fb.opList())) == 2 })
	if sends := sendOps(fb.opList()); sends[1] != `send {"conversation":"c2","text":"second"}` {
		t.Fatalf("after the banner went: %v", fb.opList())
	}
}

func sendOps(ops []string) []string {
	var out []string
	for _, op := range ops {
		if strings.HasPrefix(op, "send ") {
			out = append(out, op)
		}
	}
	return out
}

// Spec: 账单问题 — a billing card holds the queue: nothing is pressed or sent
// while it is shown; once the window stops showing it the head goes out.
func TestBillingCardHoldsTheQueue(t *testing.T) {
	n := startBridgeNode(t)
	fb := clickingBridge(t, n)
	sub := n.Hub.Subscribe(64)
	defer sub.Close()
	queuedWhileGenerating(t, n, fb)
	billing := billingCard
	billing.Conversation = "c1"
	fb.show("c1", billing)
	if ev, _ := nextInterrupt(t, sub); ev.Class != "billing" || ev.Action != "notify" {
		t.Fatalf("%+v", ev)
	}
	fb.show("c1", billing)
	time.Sleep(200 * time.Millisecond)
	if ops := fb.opList(); len(ops) != 0 {
		t.Fatalf("nothing may be pressed or sent while a billing card is shown: %v", ops)
	}
	fb.show("c1")
	waitFor(t, 2*time.Second, func() bool { return len(fb.opList()) == 1 })
	if ops := fb.opList(); ops[0] != headSent {
		t.Fatalf("after the card went: %v", ops)
	}
}

func TestSendWhenIdle(t *testing.T) {
	n, _ := newTestNode(t)
	if _, err := call(t, n, "conversation.send", `{"id":"c1","text":"hi"}`); code(err) != protocol.CodeUnavailable {
		t.Fatalf("idle without bridge: %v", err)
	}
	fs := &fakeSender{connected: true}
	n.SetSender(fs)
	if r := send(t, n, `{"id":"c1","text":"hi"}`); !r.Sent || r.Queued || fs.list()[0] != "c1:hi" {
		t.Fatalf("idle send: %+v %v", r, fs.list())
	}
	fs.fail = errors.New("not-found")
	if _, err := call(t, n, "conversation.send", `{"id":"c1","text":"again"}`); code(err) != protocol.CodeUnavailable {
		t.Fatalf("bridge failure: %v", err)
	}
	for _, bad := range []string{`{"id":"c1","text":""}`, `{"id":"c1","text":"   "}`, `{"id":"../x","text":"t"}`, `{"text":"no conversation anywhere"}`} {
		if _, err := call(t, n, "conversation.send", bad); code(err) != protocol.CodeBadRequest {
			t.Fatalf("%s: %v", bad, err)
		}
	}
}

func TestOneDispatchPerTurnEnd(t *testing.T) {
	n, _ := newTestNode(t)
	fs := &fakeSender{connected: true}
	n.SetSender(fs)
	n.dispatchSettle = 0
	hook(t, n, "afterAgentThought", `{"conversation_id":"c1","generation_id":"g1","text":"t"}`)
	send(t, n, `{"id":"c1","text":"A"}`)
	send(t, n, `{"id":"c1","text":"B"}`)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		hook(t, n, "stop", `{"conversation_id":"c1","generation_id":"g1","status":"completed"}`)
	}()
	go func() { defer wg.Done(); n.ObserveUI("c1", false) }()
	wg.Wait()
	time.Sleep(100 * time.Millisecond)
	if got := fs.list(); len(got) != 1 || got[0] != "c1:A" {
		t.Fatalf("stop and idle together must send exactly the head once: %v", got)
	}
	n.ObserveUI("c1", false) // still idle, the dispatched turn has not started
	time.Sleep(50 * time.Millisecond)
	if len(fs.list()) != 1 {
		t.Fatal("dispatched again before the turn started")
	}
	n.ObserveUI("c1", true)
	n.ObserveUI("c1", false) // ends the turn: the next one follows the grace
	waitFor(t, n.idleGrace+underLoad, func() bool { return len(fs.list()) == 2 })
}

func TestQueuedMessagesSurviveANodeRestart(t *testing.T) {
	cfg := testConfig(t)
	first, err := New(cfg, Options{})
	if err != nil {
		t.Fatal(err)
	}
	hook(t, first, "afterAgentThought", `{"conversation_id":"c1","generation_id":"g1","text":"t"}`)
	send(t, first, `{"id":"c1","text":"survives"}`)
	first.Close()

	second, err := New(cfg, Options{Logger: slog.New(slog.NewJSONHandler(&syncBuffer{}, nil))})
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	fs := &fakeSender{connected: true}
	second.SetSender(fs)
	second.dispatchSettle = 0
	if queueTexts(t, second, "c1") != "survives" {
		t.Fatalf("queue after restart: %q", queueTexts(t, second, "c1"))
	}
	second.ObserveUI("c1", false)
	waitFor(t, time.Second, func() bool { return len(fs.list()) == 1 })
}

func TestQueueRPCs(t *testing.T) {
	n, _ := newTestNode(t)
	hook(t, n, "afterAgentThought", `{"conversation_id":"c1","text":"t"}`)
	a := send(t, n, `{"id":"c1","text":"A"}`)
	send(t, n, `{"id":"c1","text":"B"}`)
	c := send(t, n, `{"id":"c1","text":"C"}`)
	res, err := call(t, n, "queue.list", `{"id":"c1"}`)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(res)
	if !strings.Contains(string(raw), `"preview":"A"`) || strings.Contains(string(raw), `"text":`) {
		t.Fatalf("queue.list exposes previews only: %s", raw)
	}
	if _, err := call(t, n, "queue.move", `{"id":"c1","item_id":"`+c.ItemID+`","position":2}`); err != nil || queueTexts(t, n, "c1") != "A,C,B" {
		t.Fatalf("move: %v %s", err, queueTexts(t, n, "c1"))
	}
	if _, err := call(t, n, "queue.cancel", `{"id":"c1","item_id":"`+a.ItemID+`"}`); err != nil || queueTexts(t, n, "c1") != "C,B" {
		t.Fatalf("cancel: %v %s", err, queueTexts(t, n, "c1"))
	}
	if _, err := call(t, n, "queue.cancel", `{"id":"c1","item_id":"q_missing"}`); code(err) != protocol.CodeBadRequest {
		t.Fatalf("unknown item: %v", err)
	}
	if _, err := call(t, n, "queue.list", `{}`); code(err) != protocol.CodeBadRequest {
		t.Fatalf("missing id: %v", err)
	}
}

func TestQueueEdit(t *testing.T) {
	n, logs := newTestNode(t)
	sub := n.Hub.Subscribe(64)
	defer sub.Close()
	sub.Watch("c1", true)
	hook(t, n, "afterAgentThought", `{"conversation_id":"c1","text":"t"}`)
	const secret = "secret-queue-edit-body-xyz" // alloc: fake test fixture
	a := send(t, n, `{"id":"c1","text":"`+secret+`"}`)
	nextOf(t, sub, protocol.EventQueueChanged)
	shared, _, err := n.Queue.EnqueueShared("", "c1", "from a guest", "guest", "gpt-5", "", "share-1", nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	n.emitQueue("c1")
	nextOf(t, sub, protocol.EventQueueChanged)

	res, err := call(t, n, "queue.edit", `{"id":"c1","item_id":"`+a.ItemID+`","text":"edited locally","expected_text":"`+secret+`"}`)
	if err != nil {
		t.Fatal(err)
	}
	_, conflict := call(t, n, "queue.edit", `{"id":"c1","item_id":"`+a.ItemID+`","text":"stale update","expected_text":"`+secret+`"}`)
	wantCode(t, conflict, protocol.CodeBadRequest, "queue message changed during edit")
	raw, _ := json.Marshal(res)
	if strings.Contains(string(raw), `"text":`) || !strings.Contains(string(raw), `"preview":"edited locally"`) || queueTexts(t, n, "c1") != "edited locally,from a guest" {
		t.Fatalf("edit: %s queue %s", raw, queueTexts(t, n, "c1"))
	}
	ev := nextOf(t, sub, protocol.EventQueueChanged)
	if strings.Contains(string(ev.Data), `"text":`) || !strings.Contains(string(ev.Data), `"preview":"edited locally"`) {
		t.Fatalf("queue.changed: %s", ev.Data)
	}
	full, err := call(t, n, "queue.list", `{"id":"c1","full_item":"`+a.ItemID+`"}`)
	if err != nil {
		t.Fatal(err)
	}
	var listed []queueEntry
	fullRaw, _ := json.Marshal(full)
	if json.Unmarshal(fullRaw, &listed) != nil {
		t.Fatalf("full_item: %s", fullRaw)
	}
	var saw bool
	for _, e := range listed {
		if e.ItemID == a.ItemID {
			saw = true
			if e.Text != "edited locally" {
				t.Fatalf("full_item text %q", e.Text)
			}
		} else if e.Text != "" {
			t.Fatalf("full_item leaked onto %s: %s", e.ItemID, fullRaw)
		}
	}
	if !saw {
		t.Fatalf("full_item missing the row: %s", fullRaw)
	}

	if _, err := call(t, n, "queue.edit", `{"conversation":"c1","item_id":"`+shared.ID+`","text":"guest still"}`); err != nil {
		t.Fatal(err)
	}
	got := n.Queue.List("c1")
	if len(got) != 2 || got[1].Text != "guest still" || got[1].Share != "share-1" || got[1].Model != "gpt-5" {
		t.Fatalf("share item: %+v", got)
	}
	nextOf(t, sub, protocol.EventQueueChanged)

	if _, err := call(t, n, "queue.edit", `{"id":"c1","item_id":"q_missing","text":"nope"}`); code(err) != protocol.CodeBadRequest || !strings.Contains(err.Error(), "no such queue item") {
		t.Fatalf("gone: %v", err)
	}
	if _, err := call(t, n, "queue.edit", `{"id":"c1","item_id":"`+a.ItemID+`","text":""}`); code(err) != protocol.CodeBadRequest || !strings.Contains(err.Error(), "text must be non-empty, at most 64 KiB") {
		t.Fatalf("empty: %v", err)
	}
	if _, err := call(t, n, "queue.edit", `{"id":"c1","item_id":"`+a.ItemID+`","text":"`+strings.Repeat("x", 64<<10+1)+`"}`); code(err) != protocol.CodeBadRequest {
		t.Fatalf("too long: %v", err)
	}
	if _, err := call(t, n, "queue.edit", `{"id":"c1","item_id":"`+a.ItemID+`","text":"a\u0000b"}`); code(err) != protocol.CodeBadRequest {
		t.Fatalf("nul: %v", err)
	}
	if _, err := call(t, n, "queue.edit", `{"id":"../c1","item_id":"`+a.ItemID+`","text":"nope"}`); code(err) != protocol.CodeBadRequest || !strings.Contains(err.Error(), "invalid conversation id") {
		t.Fatalf("bad conv: %v", err)
	}
	if _, err := call(t, n, "queue.edit", `{"id":"c1","item_id":"not valid","text":"nope"}`); code(err) != protocol.CodeBadRequest || !strings.Contains(err.Error(), "no such queue item") {
		t.Fatalf("bad item: %v", err)
	}
	if _, _, err := n.Queue.Enqueue("c2", "other conv", "local", time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := call(t, n, "queue.edit", `{"id":"c2","item_id":"`+a.ItemID+`","text":"hijack"}`); code(err) != protocol.CodeBadRequest || !strings.Contains(err.Error(), "no such queue item") {
		t.Fatalf("cross-conv: %v", err)
	}
	if queueTexts(t, n, "c1") != "edited locally,guest still" || queueTexts(t, n, "c2") != "other conv" {
		t.Fatalf("rejected edit wrote: c1=%s c2=%s", queueTexts(t, n, "c1"), queueTexts(t, n, "c2"))
	}
	if strings.Contains(logs.String(), secret) || strings.Contains(logs.String(), "edited locally") || strings.Contains(logs.String(), "guest still") {
		t.Fatal("queued text leaked into the log")
	}
}
