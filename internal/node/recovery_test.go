package node

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/cursor/adapters"
	"github.com/Miks221/tether-public/internal/protocol"
)

func TestImplicitMutationsRequireFocusedWindow(t *testing.T) {
	n := startBridgeNode(t)
	fb := clickingBridge(t, n)
	fb.send(BridgeState{Active: "c1", InputReady: true})
	waitFor(t, time.Second, func() bool { return n.br.count() == 1 && n.br.list()[0].snapshot().Active == "c1" })
	for action, args := range map[string]string{"cursor.model.select": `{"model_id":"default"}`, "conversation.send": `{"text":"hello"}`, "agent.continue": `{}`} {
		if _, err := call(t, n, action, args); code(err) != protocol.CodeUnavailable {
			t.Fatalf("%s: %v", action, err)
		}
	}
	if len(fb.opList()) != 0 || n.Queue.Len("c1") != 0 {
		t.Fatal("unfocused implicit action reached the bridge or queue")
	}
	if _, err := call(t, n, "conversation.send", `{"id":"c1","text":"explicit"}`); err != nil {
		t.Fatal(err)
	}
}

func TestIdleSendReconnectDoesNotQueue(t *testing.T) {
	n, _ := newTestNode(t)
	_, err := call(t, n, "conversation.send", `{"id":"c1","text":"hello"}`)
	var pe *protocol.Error
	if !errors.As(err, &pe) || pe.Code != protocol.CodeUnavailable || pe.Message != protocol.SendBridgeReconnecting || n.Queue.Len("c1") != 0 {
		t.Fatalf("%v", err)
	}
}

func TestQueueFailureWarnsOncePerReason(t *testing.T) {
	n, logs := newTestNode(t)
	s := &fakeSender{connected: true, fail: &errBridge{reason: "busy"}}
	n.SetSender(s)
	if _, _, err := n.Queue.Enqueue("c1", "queued", "local", n.now()); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4; i++ {
		n.tryDispatch("c1", "idle")
	}
	if got := strings.Count(logs.String(), `"msg":"queue dispatch failed"`); got != 1 {
		t.Fatalf("warnings %d: %s", got, logs.String())
	}
	if n.Queue.Len("c1") != 1 {
		t.Fatal("queue lost its head")
	}
	s.mu.Lock()
	s.fail = &errBridge{reason: "creating"}
	s.mu.Unlock()
	n.tryDispatch("c1", "idle")
	if got := strings.Count(logs.String(), `"msg":"queue dispatch failed"`); got != 2 {
		t.Fatalf("new reason warnings %d", got)
	}
	s.mu.Lock()
	s.fail = nil
	s.mu.Unlock()
	n.tryDispatch("c1", "idle")
	if n.Queue.Len("c1") != 0 {
		t.Fatal("queue did not recover")
	}
}

func TestCreatingRetryBoundsAndCancellation(t *testing.T) {
	for _, succeed := range []bool{false, true} {
		calls := 0
		err := retryCreating(context.Background(), func() error {
			calls++
			if succeed && calls == 3 {
				return nil
			}
			return &errBridge{reason: "creating"}
		}, 3, time.Millisecond)
		if succeed && (err != nil || calls != 3) || !succeed && (!bridgeCreating(err) || calls != 4) {
			t.Fatalf("calls %d err %v", calls, err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	err := retryCreating(ctx, func() error { calls++; cancel(); return &errBridge{reason: "creating"} }, 10, time.Hour)
	if !errors.Is(err, context.Canceled) || calls != 1 {
		t.Fatalf("%d %v", calls, err)
	}
	for _, failure := range []error{errSendUnanswered, &errBridge{reason: "failed: send did not take"}, &errBridge{reason: "busy"}} {
		calls = 0
		err = retryCreating(context.Background(), func() error { calls++; return failure }, 10, time.Millisecond)
		if err != failure || calls != 1 {
			t.Fatalf("unsafe retry %v %d", err, calls)
		}
	}
}

func TestAutomaticContinueRetriesCreating(t *testing.T) {
	n := startBridgeNode(t)
	fb := clickingBridge(t, n)
	attempts := 0
	fb.mu.Lock()
	fb.reply = func(op string, args json.RawMessage) (any, string) {
		if op == "send" {
			attempts++
			if attempts == 1 {
				return nil, "creating"
			}
		}
		return map[string]bool{"sent": true}, ""
	}
	fb.mu.Unlock()
	sub := n.Hub.Subscribe(64)
	defer sub.Close()
	fb.show("c1", Card{ID: "retry", Conversation: "c1", Text: "Connection failed The connection stalled. Please try again.", Buttons: []string{"Reload Window"}})
	deadline := time.After(4 * time.Second)
	for {
		select {
		case ev := <-sub.Events():
			var d interruptEvent
			_ = json.Unmarshal(ev.Data, &d)
			if d.Type != eventInterrupt {
				continue
			}
			if d.Action != "continue" || !d.Auto {
				t.Fatalf("%+v", d)
			}
			if len(fb.opList()) != 2 {
				t.Fatalf("ops %v", fb.opList())
			}
			return
		case <-deadline:
			t.Fatal("continue did not recover")
		}
	}
}

func TestModelTermsExternalHandlingDuringGrace(t *testing.T) {
	for _, auto := range []bool{false, true} {
		t.Run(map[bool]string{false: "manual", true: "auto"}[auto], func(t *testing.T) {
			n, logs := startBridgeNodeLogs(t, termsRule, func(c *config.Node) {
				c.Policy.AutoAcceptModelTerms = auto
				c.Policy.ModelTermsGrace = config.Duration(200 * time.Millisecond)
			})
			fb := clickingBridge(t, n)
			sub := n.Hub.Subscribe(64)
			defer sub.Close()
			fb.show("c1", termsPrompt)
			waitFor(t, time.Second, func() bool {
				conns := n.br.list()
				if len(conns) != 1 {
					return false
				}
				c := conns[0]
				c.mu.Lock()
				defer c.mu.Unlock()
				return len(c.terms) == 1
			})
			if len(clicks(fb)) != 0 {
				t.Fatal("clicked during grace")
			}
			fb.show("c1")
			ev, _ := nextInterrupt(t, sub)
			if ev.Action != "externally-handled" || ev.Reason != "已由外部处理" || ev.Auto {
				t.Fatalf("%+v", ev)
			}
			time.Sleep(250 * time.Millisecond)
			if len(clicks(fb)) != 0 {
				t.Fatal("clicked vanished card")
			}
			for {
				select {
				case e := <-sub.Events():
					var d interruptEvent
					_ = json.Unmarshal(e.Data, &d)
					if d.Type == eventInterrupt {
						t.Fatalf("extra event %+v", d)
					}
				default:
					goto drained
				}
			}
		drained:
			if _, err := call(t, n, "interrupt.handle", `{"id":"c1","class":"model-terms","action":"accept"}`); code(err) != protocol.CodeBadRequest {
				t.Fatalf("stale accept: %v", err)
			}
			if strings.Contains(logs.String(), termsPrompt.Text) {
				t.Fatal("card text leaked to logs")
			}
		})
	}
}

func TestModelTermsGraceKeepsOtherCardsResponsive(t *testing.T) {
	n := startBridgeNode(t, termsRule, func(c *config.Node) { c.Policy.ModelTermsGrace = config.Duration(500 * time.Millisecond) })
	fb := clickingBridge(t, n)
	sub := n.Hub.Subscribe(64)
	defer sub.Close()
	start := time.Now()
	fb.show("c1", termsPrompt, approvalCard)
	ev, _ := nextInterrupt(t, sub)
	if ev.Type != eventApproval || time.Since(start) >= 400*time.Millisecond {
		t.Fatalf("approval delayed: %+v", ev)
	}
}

func TestModelTermsClickIsReservedOnce(t *testing.T) {
	n := startBridgeNode(t, termsRule, func(c *config.Node) {
		c.Policy.AutoAcceptModelTerms = true
		c.Policy.ModelTermsGrace = config.Duration(150 * time.Millisecond)
	})
	fb := clickingBridge(t, n)
	fb.show("c1", termsPrompt)
	waitFor(t, time.Second, func() bool {
		conns := n.br.list()
		if len(conns) != 1 {
			return false
		}
		c := conns[0]
		c.mu.Lock()
		defer c.mu.Unlock()
		return len(c.terms) == 1
	})
	if _, err := call(t, n, "interrupt.handle", `{"id":"c1","class":"model-terms","action":"accept"}`); err != nil {
		t.Fatal(err)
	}
	if _, err := call(t, n, "interrupt.handle", `{"id":"c1","class":"model-terms","action":"accept"}`); code(err) != protocol.CodeBadRequest {
		t.Fatalf("repeated accept: %v", err)
	}
	fb.show("c1", termsPrompt)
	time.Sleep(220 * time.Millisecond)
	if len(clicks(fb)) != 1 {
		t.Fatalf("clicks %v", clicks(fb))
	}
}

func TestUnknownTermsSampleKeepsFullText(t *testing.T) {
	n, logs := startBridgeNodeLogs(t)
	fb := clickingBridge(t, n)
	sub := n.Hub.Subscribe(64)
	defer sub.Close()
	sub.Watch("c1", true)
	text := strings.Repeat("Synthetic agreement. ", 100) + "END OF TERMS"
	fb.show("c1", Card{ID: "sample", Text: text, Buttons: []string{"Use This Model"}})
	cards := uiCards(t, nextOf(t, sub, protocol.EventConversation))
	if len(cards) != 1 || cards[0].Class != adapters.ClassUnknown || cards[0].Text != text {
		t.Fatalf("incomplete sample: %+v", cards)
	}
	if !hasAll(fb.labels, "Accept", "Agree", "Continue", "Use This Model") {
		t.Fatalf("labels %v", fb.labels)
	}
	if len(clicks(fb)) != 0 || strings.Contains(logs.String(), "Synthetic agreement") {
		t.Fatal("unknown card clicked or text logged")
	}
}

func TestImplicitActionsStayOnFocusedDuplicateConversation(t *testing.T) {
	for _, action := range []string{"conversation.send", "agent.continue", "resume"} {
		t.Run(action, func(t *testing.T) {
			n := startBridgeNode(t, func(c *config.Node) { c.Policy.NetworkResumeLimit = 0 })
			back := clickingBridge(t, n)
			front, err := dialBridge(t, n, bridgeKeyHex, BridgeHello{WindowID: 2, Version: "3.23.12"})
			if err != nil {
				t.Fatal(err)
			}
			st := BridgeState{Active: "c1", InputReady: true}
			if action == "resume" {
				st.Cards = []Card{networkResumeCard}
			}
			back.send(st)
			st.Focused = true
			front.send(st)
			waitFor(t, time.Second, func() bool {
				c := n.br.focused()
				return n.br.count() == 2 && c != nil && c.hello.WindowID == 2 && c.snapshot().Active == "c1"
			})
			args := "{}"
			verb := action
			if action == "conversation.send" {
				args = `{"text":"hello"}`
			}
			if action == "resume" {
				verb = "agent.continue"
			}
			if _, err := call(t, n, verb, args); err != nil {
				t.Fatal(err)
			}
			if len(back.opList()) != 0 || len(front.opList()) != 1 {
				t.Fatalf("back %v front %v", back.opList(), front.opList())
			}
			if !strings.Contains(front.opList()[0], `"require_focus":true`) {
				t.Fatalf("focus guard missing: %v", front.opList())
			}
		})
	}
}

func TestModelTermsAcceptedEventSurvivesDisappearance(t *testing.T) {
	n := startBridgeNode(t, termsRule, func(c *config.Node) { c.Policy.AutoAcceptModelTerms = true })
	fb := clickingBridge(t, n)
	sub := n.Hub.Subscribe(64)
	defer sub.Close()
	fb.mu.Lock()
	fb.reply = func(op string, _ json.RawMessage) (any, string) {
		if op == "click" {
			fb.show("c1")
			time.Sleep(40 * time.Millisecond)
		}
		return map[string]bool{"done": true}, ""
	}
	fb.mu.Unlock()
	fb.show("c1", termsPrompt)
	ev, _ := nextInterrupt(t, sub)
	if ev.Action != "accept" || !ev.Auto {
		t.Fatalf("%+v", ev)
	}
	if len(clicks(fb)) != 1 {
		t.Fatalf("clicks %v", clicks(fb))
	}
}

func TestModelTermsFailureDoesNotRetryAndDisconnectIsNotExternal(t *testing.T) {
	for _, disconnect := range []bool{false, true} {
		t.Run(map[bool]string{false: "failed-click", true: "disconnect"}[disconnect], func(t *testing.T) {
			n := startBridgeNode(t, termsRule, func(c *config.Node) {
				c.Policy.AutoAcceptModelTerms = true
				c.Policy.ModelTermsGrace = config.Duration(80 * time.Millisecond)
			})
			fb := clickingBridge(t, n)
			sub := n.Hub.Subscribe(64)
			defer sub.Close()
			sub.Watch("c1", true)
			fb.mu.Lock()
			fb.reply = func(string, json.RawMessage) (any, string) { return nil, "failed: synthetic" }
			fb.mu.Unlock()
			fb.show("c1", termsPrompt)
			nextOf(t, sub, protocol.EventConversation)
			if disconnect {
				_ = fb.c.CloseNow()
				waitFor(t, time.Second, func() bool { return n.br.count() == 0 })
			} else {
				ev, _ := nextInterrupt(t, sub)
				if ev.Action != "notify" || ev.Reason != "failed" {
					t.Fatalf("%+v", ev)
				}
				fb.show("c1", termsPrompt)
			}
			time.Sleep(130 * time.Millisecond)
			want := 1
			if disconnect {
				want = 0
			}
			if len(clicks(fb)) != want {
				t.Fatalf("clicks %v", clicks(fb))
			}
			for {
				select {
				case e := <-sub.Events():
					var d interruptEvent
					_ = json.Unmarshal(e.Data, &d)
					if d.Type == eventInterrupt {
						t.Fatalf("extra event %+v", d)
					}
				default:
					return
				}
			}
		})
	}
}

func TestModelTermsManualAcceptanceAndGraceEventOrder(t *testing.T) {
	for i := 0; i < 12; i++ {
		func() {
			n := startBridgeNode(t, termsRule, func(c *config.Node) { c.Policy.ModelTermsGrace = config.Duration(2 * time.Millisecond) })
			fb := clickingBridge(t, n)
			sub := n.Hub.Subscribe(64)
			defer sub.Close()
			sub.Watch("c1", true)
			fb.show("c1", termsPrompt)
			// A published UI event already has an actionable pending card.
			nextOf(t, sub, protocol.EventConversation)
			c := n.br.focused()
			c.mu.Lock()
			p := c.terms[termsPrompt.ID]
			c.mu.Unlock()
			if p == nil {
				t.Fatal("UI was published before pending card")
			}
			if _, err := call(t, n, "interrupt.handle", `{"id":"c1","class":"model-terms","action":"accept"}`); err != nil {
				t.Fatal(err)
			}
			time.Sleep(10 * time.Millisecond)
			accepted := false
			for {
				select {
				case e := <-sub.Events():
					var d interruptEvent
					_ = json.Unmarshal(e.Data, &d)
					if d.Type != eventInterrupt {
						continue
					}
					if d.Action == "accept" {
						accepted = true
					}
					if accepted && d.Action == "notify" {
						t.Fatalf("notify after accept: %+v", d)
					}
				default:
					if !accepted {
						t.Fatal("accept event missing")
					}
					return
				}
			}
		}()
	}
}

func TestModelTermsOneClickSurvivesBridgeReconnect(t *testing.T) {
	n := startBridgeNode(t, termsRule, func(c *config.Node) { c.Policy.AutoAcceptModelTerms = true })
	first := clickingBridge(t, n)
	sub := n.Hub.Subscribe(64)
	defer sub.Close()
	first.show("c1", termsPrompt)
	if ev, _ := nextInterrupt(t, sub); ev.Action != "accept" {
		t.Fatalf("%+v", ev)
	}
	_ = first.c.CloseNow()
	waitFor(t, time.Second, func() bool { return n.br.count() == 0 })
	second := clickingBridge(t, n)
	second.show("c1", termsPrompt)
	time.Sleep(150 * time.Millisecond)
	if len(clicks(second)) != 0 {
		t.Fatalf("reconnected card clicked again: %v", clicks(second))
	}
	if _, err := call(t, n, "interrupt.handle", `{"id":"c1","class":"model-terms","action":"accept"}`); code(err) != protocol.CodeBadRequest {
		t.Fatalf("repeated manual click: %v", err)
	}
	second.show("c1")
	waitFor(t, time.Second, func() bool { return len(n.br.list()[0].snapshot().Cards) == 0 })
	second.show("c1", termsPrompt)
	if ev, _ := nextInterrupt(t, sub); ev.Action != "accept" {
		t.Fatalf("new appearance: %+v", ev)
	}
	if len(clicks(second)) != 1 {
		t.Fatalf("new appearance clicks: %v", clicks(second))
	}
}

func TestAutomaticContinueCreatingExhaustionNotifies(t *testing.T) {
	n := startBridgeNode(t)
	fb := clickingBridge(t, n)
	fb.mu.Lock()
	fb.reply = func(string, json.RawMessage) (any, string) { return nil, "creating" }
	fb.mu.Unlock()
	sub := n.Hub.Subscribe(64)
	defer sub.Close()
	fb.show("c1", Card{ID: "bounded", Conversation: "c1", Text: "Connection failed The connection stalled. Please try again.", Buttons: []string{"Reload Window"}})
	deadline := time.After(25 * time.Second)
	for {
		select {
		case e := <-sub.Events():
			var d interruptEvent
			_ = json.Unmarshal(e.Data, &d)
			if d.Type != eventInterrupt {
				continue
			}
			if d.Action != "notify" || d.Reason != "failed" || len(fb.opList()) != 11 {
				t.Fatalf("event %+v ops %d", d, len(fb.opList()))
			}
			return
		case <-deadline:
			t.Fatal("creating retry did not reach its limit")
		}
	}
}

func TestModelTermsOldTimerCannotReserveANewAppearance(t *testing.T) {
	n := startBridgeNode(t, termsRule, func(c *config.Node) {
		c.Policy.AutoAcceptModelTerms = true
		c.Policy.ModelTermsGrace = config.Duration(time.Minute)
	})
	fb := clickingBridge(t, n)
	fb.show("c1", termsPrompt)
	waitFor(t, time.Second, func() bool { return n.br.focused() != nil && len(n.br.focused().snapshot().Cards) == 1 })
	c := n.br.focused()
	c.mu.Lock()
	old := c.terms[termsPrompt.ID]
	c.mu.Unlock()
	fb.show("c1")
	waitFor(t, time.Second, func() bool { return len(c.snapshot().Cards) == 0 })
	fb.show("c1", termsPrompt)
	waitFor(t, time.Second, func() bool { return len(c.snapshot().Cards) == 1 })
	if err := n.clickCardExpected(n.ctx, c, termsPrompt.ID, "Accept", false, old); !errors.Is(err, errCardHandled) {
		t.Fatalf("old timer: %v", err)
	}
	if len(clicks(fb)) != 0 {
		t.Fatal("old timer clicked new appearance")
	}
	c.mu.Lock()
	attempted := c.terms[termsPrompt.ID].attempted
	c.mu.Unlock()
	if attempted {
		t.Fatal("old timer reserved new appearance")
	}
}

// A box next to an editor or messages is still reported; when no rule claims
// it, clients and the event log get its buttons without the text. Known
// cards there (an approval in the message list) keep their text.
func TestPrivateUnknownCardTextIsWithheld(t *testing.T) {
	n, logs := startBridgeNodeLogs(t)
	fb := clickingBridge(t, n)
	sub := n.Hub.Subscribe(64)
	defer sub.Close()
	sub.Watch("c1", true)
	fb.show("c1",
		Card{ID: "near", Text: "FICTIONAL words of a message next to the button", Buttons: []string{"Got it"}, Private: true, Truncated: true},
		Card{ID: "ask", Conversation: "c1", Text: approvalCard.Text, Buttons: approvalCard.Buttons, Private: true})
	byID := map[string]Card{}
	for _, k := range uiCards(t, nextOf(t, sub, protocol.EventConversation)) {
		byID[k.ID] = k
	}
	if k := byID["near"]; k.Class != adapters.ClassUnknown || k.Text != "" || !k.Private || !k.Truncated || len(k.Buttons) != 1 {
		t.Fatalf("unknown private card: %+v", k)
	}
	if k := byID["ask"]; k.Class != adapters.ClassApproval || k.Text != approvalCard.Text {
		t.Fatalf("approval in the message list: %+v", k)
	}
	if ev, _ := nextInterrupt(t, sub); ev.Type != eventApproval || ev.Text != approvalCard.Text {
		t.Fatalf("approval event: %+v", ev)
	}
	if strings.Contains(logs.String(), "FICTIONAL words") {
		t.Fatal("withheld text reached the log")
	}
}

// Without a conversation id the list and the pick name the same window: the
// focused one, even when another window would rank first for reading.
func TestModelListFollowsTheFocusedWindow(t *testing.T) {
	n := startBridgeNode(t)
	front := modelBridge(t, n, func(json.RawMessage) (any, string) {
		return map[string]any{"conversation": "c2", "model_id": "gpt-5"}, ""
	})
	back, err := dialBridge(t, n, bridgeKeyHex, BridgeHello{Workspace: "/C:/w/other", WindowID: 2})
	if err != nil {
		t.Fatal(err)
	}
	back.send(BridgeState{Active: "c9", InputReady: true, Glass: true})
	waitFor(t, time.Second, func() bool {
		for _, c := range n.br.list() {
			if st := c.snapshot(); c.hello.WindowID == 2 && st.Glass && st.Active == "c9" {
				return n.br.count() == 2
			}
		}
		return false
	})
	if c := n.br.pick(""); c == nil || c.hello.WindowID != 2 {
		t.Fatal("the unfocused Glass window should rank first for an unfocused read")
	}
	if _, err := call(t, n, "cursor.models", `{}`); err != nil {
		t.Fatal(err)
	}
	if len(back.opList()) != 0 || len(front.opList()) == 0 {
		t.Fatalf("models read from the unfocused window: back %v front %v", back.opList(), front.opList())
	}
}

// A click on a model-terms card is remembered across reconnects however long
// the card stays. Windows are named with their Cursor main process, so the
// same window and card of a restarted Cursor are a new appearance.
func TestModelTermsAttemptEndsWithAnotherCursorProcess(t *testing.T) {
	n := startBridgeNode(t, termsRule, func(c *config.Node) { c.Policy.AutoAcceptModelTerms = true })
	sub := n.Hub.Subscribe(64)
	defer sub.Close()
	window := func(mainPID int) BridgeHello { return BridgeHello{WindowID: 1, Version: "3.23.12", MainPID: mainPID} }
	first := clickingBridgeAs(t, n, window(100))
	first.show("c1", termsPrompt)
	if ev, _ := nextInterrupt(t, sub); ev.Action != "accept" {
		t.Fatalf("%+v", ev)
	}
	reconnect := func(prev *fakeBridge, hello BridgeHello) *fakeBridge {
		_ = prev.c.CloseNow()
		waitFor(t, time.Second, func() bool { return n.br.count() == 0 })
		next := clickingBridgeAs(t, n, hello)
		next.show("c1", termsPrompt)
		return next
	}
	same := reconnect(first, window(100)) // the same Cursor process: never clicked again
	time.Sleep(150 * time.Millisecond)
	if len(clicks(same)) != 0 {
		t.Fatalf("reconnect in the same Cursor clicked again: %v", clicks(same))
	}
	restarted := reconnect(same, window(200))
	if ev, _ := nextInterrupt(t, sub); ev.Action != "accept" {
		t.Fatalf("appearance in another Cursor process: %+v", ev)
	}
	if len(clicks(restarted)) != 1 {
		t.Fatalf("clicks after Cursor started again: %v", clicks(restarted))
	}
	// the same process id again, for a run that started later
	reused := window(200)
	reused.MainStart = 2_000
	again := reconnect(restarted, reused)
	if ev, _ := nextInterrupt(t, sub); ev.Action != "accept" {
		t.Fatalf("appearance in a later run with a reused process id: %+v", ev)
	}
	if len(clicks(again)) != 1 {
		t.Fatalf("clicks after the process id came back: %v", clicks(again))
	}
}

// Clicks recorded for a run of Cursor none of whose windows is connected go
// when a window registers, whichever window made them; the clicks of a run
// with a window connected stay, and reports never drop another window's.
func TestModelTermsRecordsOfAnEarlierProcessGo(t *testing.T) {
	n := startBridgeNode(t, termsRule, func(c *config.Node) { c.Policy.AutoAcceptModelTerms = true })
	gone := BridgeHello{WindowID: 7, Version: "3.23.12", MainPID: 50}
	n.termsMu.Lock()
	n.termsAttempts = map[BridgeHello]map[string]bool{gone: {"t1": true}}
	n.termsMu.Unlock()
	sub := n.Hub.Subscribe(64)
	defer sub.Close()
	running := BridgeHello{WindowID: 1, Version: "3.23.12", MainPID: 200}
	old := clickingBridgeAs(t, n, BridgeHello{WindowID: 1, Version: "3.23.12", MainPID: 100})
	waitFor(t, time.Second, func() bool { // a registering window drops them
		n.termsMu.Lock()
		defer n.termsMu.Unlock()
		_, stale := n.termsAttempts[gone]
		return !stale
	})
	cur := clickingBridgeAs(t, n, running)
	cur.show("c1", termsPrompt)
	if ev, _ := nextInterrupt(t, sub); ev.Action != "accept" {
		t.Fatalf("%+v", ev)
	}
	old.show("c9")
	clickingBridgeAs(t, n, BridgeHello{WindowID: 2, Version: "3.23.12", MainPID: 200})
	time.Sleep(100 * time.Millisecond)
	n.termsMu.Lock()
	defer n.termsMu.Unlock()
	if !n.termsAttempts[running]["t1"] {
		t.Fatal("the click of the run now connected was dropped")
	}
}

// A report the script cut short says so. A model-terms card it left out is
// still on screen: its appearance does not end, and when it is reported again
// it is not accepted a second time.
func TestIncompleteReportKeepsUnreportedCards(t *testing.T) {
	n := startBridgeNode(t, termsRule, func(c *config.Node) { c.Policy.AutoAcceptModelTerms = true })
	fb := clickingBridge(t, n)
	sub := n.Hub.Subscribe(64)
	defer sub.Close()
	fb.show("c1", termsPrompt)
	if ev, _ := nextInterrupt(t, sub); ev.Action != "accept" {
		t.Fatalf("%+v", ev)
	}
	fb.send(BridgeState{Active: "c1", Focused: true, InputReady: true, CardsIncomplete: true})
	waitFor(t, time.Second, func() bool {
		for _, c := range n.br.list() {
			if st := c.snapshot(); st.CardsIncomplete {
				return len(st.Cards) == 1 && st.Cards[0].ID == termsPrompt.ID
			}
		}
		return false
	})
	fb.show("c1", termsPrompt)
	time.Sleep(150 * time.Millisecond)
	if len(clicks(fb)) != 1 {
		t.Fatalf("a card left out of an incomplete report was accepted again: %v", clicks(fb))
	}
}

// The first report of a window that connects again may be cut short and
// leave out a model-terms card already clicked; the click stays recorded.
func TestIncompleteFirstReportAfterReconnectKeepsTheAttempt(t *testing.T) {
	n := startBridgeNode(t, termsRule, func(c *config.Node) { c.Policy.AutoAcceptModelTerms = true })
	first := clickingBridge(t, n)
	sub := n.Hub.Subscribe(64)
	defer sub.Close()
	first.show("c1", termsPrompt)
	if ev, _ := nextInterrupt(t, sub); ev.Action != "accept" {
		t.Fatalf("%+v", ev)
	}
	_ = first.c.CloseNow()
	waitFor(t, time.Second, func() bool { return n.br.count() == 0 })
	again := clickingBridge(t, n)
	again.send(BridgeState{Active: "c1", Focused: true, InputReady: true, CardsIncomplete: true})
	again.show("c1", termsPrompt)
	time.Sleep(150 * time.Millisecond)
	if len(clicks(again)) != 0 {
		t.Fatalf("a cut first report let the card be accepted again: %v", clicks(again))
	}
}

// A card that holds the queue keeps holding it through a report the script
// cut short, even one from another conversation in front; the next complete
// report without it lets the queue go.
func TestIncompleteReportDoesNotReleaseACardHold(t *testing.T) {
	n := startBridgeNode(t)
	fb := clickingBridge(t, n)
	fb.show("c1", approvalShown)
	waitFor(t, time.Second, func() bool { return n.held("c1") })
	fb.send(BridgeState{Active: "c9", Focused: true, InputReady: true, CardsIncomplete: true})
	time.Sleep(100 * time.Millisecond)
	if !n.held("c1") {
		t.Fatal("a cut report let the queue go")
	}
	fb.show("c9")
	waitFor(t, time.Second, func() bool { return !n.held("c1") })
}

// A cut report keeps from before every card a rule claims, however many, and
// no unknown card.
func TestWithUnreportedKeepsEveryClaimedCard(t *testing.T) {
	before := []Card{{ID: "u", Class: adapters.ClassUnknown}}
	for i := 0; i < 200; i++ {
		before = append(before, Card{ID: "a" + strings.Repeat("x", i), Class: adapters.ClassApproval})
	}
	before = append(before, Card{ID: "q", Class: adapters.ClassQuota})
	got := withUnreported(before, []Card{{ID: "a", Class: adapters.ClassApproval}})
	if len(got) != 201 || got[0].ID != "a" || got[200].ID != "q" {
		t.Fatalf("%d cards, first %q, last %q", len(got), got[0].ID, got[len(got)-1].ID)
	}
	for _, k := range got {
		if k.ID == "u" {
			t.Fatal("an unknown card was carried")
		}
	}
}

// A model-terms click the script refused before pressing anything (the card
// was not on the page) leaves this appearance's one click to come: the client
// hears of the failure and can still accept.
func TestModelTermsClickNotFoundLeavesTheClickToCome(t *testing.T) {
	n := startBridgeNode(t, termsRule, func(c *config.Node) { c.Policy.AutoAcceptModelTerms = true })
	fb := clickingBridge(t, n)
	var refused bool
	fb.mu.Lock()
	fb.reply = func(op string, _ json.RawMessage) (any, string) {
		if op == "click" && !refused {
			refused = true
			return nil, "not-found"
		}
		return map[string]bool{"done": true}, ""
	}
	fb.mu.Unlock()
	sub := n.Hub.Subscribe(64)
	defer sub.Close()
	fb.show("c1", termsPrompt)
	if ev, _ := nextInterrupt(t, sub); ev.Action != "notify" || ev.Reason != "failed" {
		t.Fatalf("%+v", ev)
	}
	if _, err := call(t, n, "interrupt.handle", `{"id":"c1","class":"model-terms","action":"accept"}`); err != nil {
		t.Fatalf("accept after a refused click: %v", err)
	}
	if got := clicks(fb); len(got) != 2 {
		t.Fatalf("clicks: %v", got)
	}
}

// A private card that a configured rule keeps unknown stays unknown for every
// decision: its text is withheld from clients, yet the rule still matches, so
// the built-in approval rule (buttons only) never takes it over.
func TestPrivateCardUnderAnUnknownRuleIsNotAnApproval(t *testing.T) {
	n := startBridgeNode(t, func(c *config.Node) {
		c.Cursor.Cards = []config.CardRule{{Class: "unknown", Text: `^Switch to Plan mode`, Buttons: []string{"Switch", "Skip"}}}
	})
	fb := clickingBridge(t, n)
	sub := n.Hub.Subscribe(64)
	defer sub.Close()
	sub.Watch("c1", true)
	plan := Card{ID: "plan", Conversation: "c1", Text: "Switch to Plan mode? FICTIONAL plan text", Buttons: []string{"Switch", "Skip"}, Private: true}
	fb.show("c1", plan)
	cards := uiCards(t, nextOf(t, sub, protocol.EventConversation))
	if len(cards) != 1 || cards[0].Class != adapters.ClassUnknown || cards[0].Text != "" {
		t.Fatalf("ui card: %+v", cards)
	}
	select {
	case e := <-sub.Events():
		var d interruptEvent
		if json.Unmarshal(e.Data, &d) == nil && d.Type == eventApproval {
			t.Fatalf("private unknown card was broadcast as an approval: %+v", d)
		}
	case <-time.After(200 * time.Millisecond):
	}
	if _, err := call(t, n, "approval.answer", `{"id":"c1","card_id":"plan","allow":true}`); err == nil || len(clicks(fb)) != 0 {
		t.Fatalf("approval answer reached the private unknown card: err=%v clicks=%v", err, clicks(fb))
	}
}

// With Cursor seen not running, an idle send says so instead of asking the
// CLI to wait for a bridge reconnect.
func TestIdleSendWithCursorDownIsNotAReconnect(t *testing.T) {
	n, _ := newTestNode(t)
	n.mu.Lock()
	n.cursorKnown, n.cursorRunning = true, false
	n.mu.Unlock()
	_, err := call(t, n, "conversation.send", `{"id":"c1","text":"hello"}`)
	var pe *protocol.Error
	if !errors.As(err, &pe) || pe.Code != protocol.CodeUnavailable || pe.Message == protocol.SendBridgeReconnecting || !strings.Contains(pe.Message, "not running") || n.Queue.Len("c1") != 0 {
		t.Fatalf("%v", err)
	}
}
