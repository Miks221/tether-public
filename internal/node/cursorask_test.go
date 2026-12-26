package node

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/protocol"
)

// glassBridge is an agent window with c-front in front; open_conversation
// brings the conversation it names there, other ops answer by reply.
func glassBridge(t *testing.T, n *Node, reply func(op string, args json.RawMessage) (any, string)) *fakeBridge {
	t.Helper()
	fb, err := dialBridge(t, n, bridgeKeyHex, BridgeHello{WindowID: 1, Version: "3.23.12"})
	if err != nil {
		t.Fatal(err)
	}
	front := BridgeState{Active: "c-front", InputReady: true, Focused: true, Glass: true, GlassReady: true}
	fb.mu.Lock()
	fb.reply = func(op string, args json.RawMessage) (any, string) {
		if op == "open_conversation" {
			var a struct {
				ID string `json:"id"`
			}
			_ = json.Unmarshal(args, &a)
			st := front
			st.Active = a.ID
			go fb.send(st)
			return map[string]string{"opened": a.ID}, ""
		}
		if reply != nil {
			return reply(op, args)
		}
		return map[string]bool{"done": true}, ""
	}
	fb.mu.Unlock()
	fb.send(front)
	waitFor(t, time.Second, func() bool { return n.br.count() == 1 && n.br.list()[0].snapshot().Glass })
	return fb
}

// While a turn runs, a new message follows the desktop: steer inserts it,
// queue waits. 发出 takes a waiting item and sends it at once; a refusal puts
// that item back and does not repeat its text.
func TestGlassSendWhileGeneratingFollowsSteerOrQueue(t *testing.T) {
	n := startBridgeNode(t)
	mode := "steer"
	fail := false
	fb := glassBridge(t, n, func(op string, _ json.RawMessage) (any, string) {
		if op == "follow" {
			return map[string]any{"mode": mode, "steering": mode == "steer"}, ""
		}
		if op == "submit" {
			if fail {
				return nil, "busy"
			}
			return map[string]any{"sent": true, "how": mode}, ""
		}
		return map[string]bool{"done": true}, ""
	})
	running := []RunningConv{{Conversation: "c-target"}}
	fb.send(BridgeState{Active: "c-front", InputReady: true, Focused: true, Glass: true, GlassReady: true, Running: &running})
	waitFor(t, time.Second, func() bool { return n.Generating("c-target") })

	r := send(t, n, `{"id":"c-target","text":"hello"}`)
	if !r.Sent || r.Queued || r.How != "steer" || n.Queue.Len("c-target") != 0 {
		t.Fatalf("steer %+v queue %d", r, n.Queue.Len("c-target"))
	}
	if !slices.Contains(fb.opList(), `submit {"conversation":"c-target","now":true,"text":"hello"}`) {
		t.Fatalf("ops %v", fb.opList())
	}

	mode = "queue"
	waiting := send(t, n, `{"id":"c-target","text":"wait here"}`)
	if !waiting.Queued || waiting.Position != 1 || n.Queue.Len("c-target") != 1 {
		t.Fatalf("queued %+v len %d", waiting, n.Queue.Len("c-target"))
	}
	for _, op := range fb.opList() {
		if strings.Contains(op, "wait here") && strings.HasPrefix(op, "submit ") {
			t.Fatalf("a queued follow-up was submitted: %v", fb.opList())
		}
	}

	now := send(t, n, `{"id":"c-target","item_id":"`+waiting.ItemID+`","now":true}`)
	if !now.Sent || now.How != "queue" || n.Queue.Len("c-target") != 0 {
		t.Fatalf("send now %+v len %d ops %v", now, n.Queue.Len("c-target"), fb.opList())
	}
	if !slices.Contains(fb.opList(), `submit {"conversation":"c-target","now":true,"text":"wait here"}`) {
		t.Fatalf("ops %v", fb.opList())
	}

	fail = true
	again := send(t, n, `{"id":"c-target","text":"keep me"}`)
	if !again.Queued {
		t.Fatalf("not queued %+v", again)
	}
	_, err := call(t, n, "conversation.send", `{"id":"c-target","item_id":"`+again.ItemID+`","now":true}`)
	if err == nil || strings.Contains(err.Error(), "keep me") {
		t.Fatalf("refusal %v", err)
	}
	if queueTexts(t, n, "c-target") != "keep me" {
		t.Fatalf("queue %s", queueTexts(t, n, "c-target"))
	}
}

// An agent window takes a message for any of its agents without the screen:
// one submit op, nothing opened, the model of the turn passed along.
func TestGlassSendSubmitsWithoutTheScreen(t *testing.T) {
	n := startBridgeNode(t)
	fb := glassBridge(t, n, nil)
	if r := send(t, n, `{"id":"c-target","text":"hello","model":"gpt-5"}`); !r.Sent {
		t.Fatalf("send %+v", r)
	}
	ops := fb.opList()
	if len(ops) != 1 || ops[0] != `submit {"conversation":"c-target","model_id":"gpt-5","text":"hello"}` {
		t.Fatalf("ops %v", ops)
	}
	if _, err := call(t, n, "conversation.send", `{"id":"c-target","text":"x","model":"bad model"}`); code(err) != "bad_request" {
		t.Fatalf("a malformed model: %v", err)
	}
}

// A script without submit (an older one) gets the screen way: the
// conversation opened, the model set, the message typed, and the
// conversation that was in front opened again once the send has settled.
func TestGlassSendFallsBackAndGoesBack(t *testing.T) {
	n := startBridgeNode(t)
	fb := glassBridge(t, n, func(op string, _ json.RawMessage) (any, string) {
		if op == "submit" {
			return nil, "unsupported"
		}
		return map[string]bool{"done": true}, ""
	})
	if r := send(t, n, `{"id":"c-target","text":"hello","model":"gpt-5"}`); !r.Sent {
		t.Fatalf("send %+v", r)
	}
	want := []string{
		`submit {"conversation":"c-target","model_id":"gpt-5","text":"hello"}`,
		`open_conversation {"id":"c-target"}`,
		`set_model {"conversation":"c-target","model_id":"gpt-5"}`,
		`send {"conversation":"c-target","text":"hello"}`,
		`open_conversation {"id":"c-front"}`,
	}
	waitFor(t, 3*time.Second, func() bool { return len(fb.opList()) >= len(want) })
	if got := fb.opList(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("ops\n%s", strings.Join(got, "\n"))
	}
}

// Someone who opens another conversation meanwhile keeps it.
func TestGlassSendFallbackLeavesAnotherPickAlone(t *testing.T) {
	n := startBridgeNode(t)
	var fb *fakeBridge
	fb = glassBridge(t, n, func(op string, _ json.RawMessage) (any, string) {
		switch op {
		case "submit":
			return nil, "unsupported"
		case "send":
			go fb.send(BridgeState{Active: "c-mine", InputReady: true, Focused: true, Glass: true, GlassReady: true})
		}
		return map[string]bool{"done": true}, ""
	})
	if r := send(t, n, `{"id":"c-target","text":"hello"}`); !r.Sent {
		t.Fatalf("send %+v", r)
	}
	time.Sleep(goBackAfter + 300*time.Millisecond)
	for _, op := range fb.opList() {
		if op == `open_conversation {"id":"c-front"}` {
			t.Fatalf("went back over the user's pick: %v", fb.opList())
		}
	}
}

// A second send that starts before the first has gone back goes back where
// the first would have, once.
func TestGlassSendFallbackBackToBackGoesBackOnce(t *testing.T) {
	n := startBridgeNode(t)
	fb := glassBridge(t, n, func(op string, _ json.RawMessage) (any, string) {
		if op == "submit" {
			return nil, "unsupported"
		}
		return map[string]bool{"done": true}, ""
	})
	for _, id := range []string{"c-a", "c-b"} {
		if r := send(t, n, `{"id":"`+id+`","text":"hello"}`); !r.Sent {
			t.Fatalf("send %s %+v", id, r)
		}
	}
	time.Sleep(goBackAfter + 500*time.Millisecond)
	ops := fb.opList()
	i := slices.Index(ops, `send {"conversation":"c-b","text":"hello"}`)
	if i < 0 || !slices.Equal(ops[i+1:], []string{`open_conversation {"id":"c-front"}`}) {
		t.Fatalf("ops\n%s", strings.Join(ops, "\n"))
	}
}

// Choosing a model with a send takes cursor.model.select too; nothing is
// sent without it.
func TestSendModelNeedsModelSelect(t *testing.T) {
	n := startBridgeNode(t)
	fb := glassBridge(t, n, nil)
	grants := capability.DefaultSet()
	delete(grants, capability.CursorModelSelect)
	phone := pairConfirmDevice(t, n, grants)
	for _, c := range []struct{ action, args string }{
		{"conversation.send", `{"id":"c-target","text":"hello","model":"gpt-5"}`},
		{"conversation.send", `{"id":"c-target","text":"hello","model":"gpt-5","effort":"high"}`},
		{"agent.continue", `{"id":"c-target","model":"gpt-5"}`},
		{"agent.continue", `{"id":"c-target","model":"gpt-5","effort":"low"}`},
		{"conversation.new", `{"prompt":"hello","model":"gpt-5"}`},
		{"conversation.new", `{"prompt":"hello","model":"gpt-5","effort":"medium"}`},
	} {
		if _, err := n.Do(context.Background(), phone, c.action, json.RawMessage(c.args)); code(err) != protocol.CodeUnauthorized {
			t.Fatalf("%s: %v", c.action, err)
		}
	}
	if ops := fb.opList(); len(ops) != 0 {
		t.Fatalf("sent anyway: %v", ops)
	}
	if _, err := n.Do(context.Background(), phone, "conversation.send", json.RawMessage(`{"id":"c-target","text":"hello"}`)); err != nil {
		t.Fatalf("without a model: %v", err)
	}
	if _, err := n.Do(context.Background(), phone, "conversation.send", json.RawMessage(`{"id":"c-target","text":"hello","effort":"high"}`)); code(err) != protocol.CodeBadRequest {
		t.Fatalf("effort without a model: %v", err)
	}
}

// A message queued while a turn runs keeps its effort until the bridge sends it.
func TestQueuedSendKeepsEffort(t *testing.T) {
	n := startBridgeNode(t)
	n.dispatchSettle = 0
	fb := glassBridge(t, n, nil)
	hook(t, n, "afterAgentThought", `{"conversation_id":"c1","generation_id":"g1","text":"t"}`)
	if r := send(t, n, `{"id":"c1","text":"later","model":"grok-synth","effort":"high"}`); !r.Queued {
		t.Fatalf("queued: %+v", r)
	}
	if items := n.Queue.List("c1"); len(items) != 1 || items[0].Model != "grok-synth" || items[0].Effort != "high" {
		t.Fatalf("queue %+v", items)
	}
	hook(t, n, "stop", `{"conversation_id":"c1","generation_id":"g1","status":"completed","loop_count":0}`)
	waitFor(t, 3*time.Second, func() bool {
		return slices.Contains(fb.opList(), `submit {"conversation":"c1","effort":"high","model_id":"grok-synth","text":"later"}`)
	})
}

// A model and an effort go out together. Send and set_model do not depend on
// a new chat's preference write; the bridge sees the effort on the op.
func TestSendContinueAndNewChatCarryEffort(t *testing.T) {
	n := startBridgeNode(t)
	fb := glassBridge(t, n, nil)
	if r := send(t, n, `{"id":"c-target","text":"hello","model":"grok-synth","effort":"high"}`); !r.Sent {
		t.Fatalf("send %+v", r)
	}
	if _, err := call(t, n, "agent.continue", `{"id":"c-target","model":"grok-synth","effort":"low"}`); err != nil {
		t.Fatal(err)
	}
	if _, err := call(t, n, "conversation.new", `{"prompt":"start","model":"grok-synth","effort":"xhigh"}`); err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{
		`{"id":"c-target","text":"hello","effort":"high"}`,
		`{"id":"c-target","text":"hello","model":"grok-synth","effort":"HIGH"}`,
		`{"prompt":"start","effort":"low"}`,
	} {
		action := "conversation.send"
		if strings.Contains(body, "prompt") {
			action = "conversation.new"
		}
		if _, err := call(t, n, action, body); code(err) != protocol.CodeBadRequest {
			t.Fatalf("%s: %v", body, err)
		}
	}
	want := []string{
		`submit {"conversation":"c-target","effort":"high","model_id":"grok-synth","text":"hello"}`,
		`submit {"conversation":"c-target","effort":"low","model_id":"grok-synth","text":"继续"}`,
		`new_chat {"effort":"xhigh","model_id":"grok-synth","text":"start"}`,
	}
	if ops := fb.opList(); strings.Join(ops, "\n") != strings.Join(want, "\n") {
		t.Fatalf("ops\n%s", strings.Join(ops, "\n"))
	}
}

// Fast goes out only when the client names it, including false, and a queued
// message keeps that choice until the bridge sends it.
func TestSendCarriesFast(t *testing.T) {
	n := startBridgeNode(t)
	n.dispatchSettle = 0
	fb := glassBridge(t, n, nil)
	if r := send(t, n, `{"id":"c-target","text":"hello","model":"grok-synth","fast":true}`); !r.Sent {
		t.Fatalf("send %+v", r)
	}
	if r := send(t, n, `{"id":"c-target","text":"hello","model":"grok-synth","effort":"low","fast":false}`); !r.Sent {
		t.Fatalf("send %+v", r)
	}
	if _, err := call(t, n, "agent.continue", `{"id":"c-target","model":"grok-synth","fast":true}`); err != nil {
		t.Fatal(err)
	}
	if _, err := call(t, n, "conversation.new", `{"prompt":"start","model":"grok-synth","fast":false}`); err != nil {
		t.Fatal(err)
	}
	if _, err := call(t, n, "conversation.send", `{"id":"c-target","text":"hello","fast":true}`); code(err) != protocol.CodeBadRequest {
		t.Fatalf("fast without a model: %v", err)
	}
	want := []string{
		`submit {"conversation":"c-target","fast":"true","model_id":"grok-synth","text":"hello"}`,
		`submit {"conversation":"c-target","effort":"low","fast":"false","model_id":"grok-synth","text":"hello"}`,
		`submit {"conversation":"c-target","fast":"true","model_id":"grok-synth","text":"继续"}`,
		`new_chat {"fast":"false","model_id":"grok-synth","text":"start"}`,
	}
	if ops := fb.opList(); strings.Join(ops, "\n") != strings.Join(want, "\n") {
		t.Fatalf("ops\n%s", strings.Join(ops, "\n"))
	}

	hook(t, n, "afterAgentThought", `{"conversation_id":"c1","generation_id":"g1","text":"t"}`)
	if r := send(t, n, `{"id":"c1","text":"later","model":"grok-synth","fast":false}`); !r.Queued {
		t.Fatalf("queued: %+v", r)
	}
	items := n.Queue.List("c1")
	if len(items) != 1 || items[0].Fast == nil || *items[0].Fast {
		t.Fatalf("queue kept %+v", items)
	}
	hook(t, n, "stop", `{"conversation_id":"c1","generation_id":"g1","status":"completed","loop_count":0}`)
	waitFor(t, 3*time.Second, func() bool {
		return slices.Contains(fb.opList(), `submit {"conversation":"c1","fast":"false","model_id":"grok-synth","text":"later"}`)
	})
}

// Without the bridge a queued message that names a model does not ride on
// the stop hook, which cannot carry it: it waits for the bridge.
func TestStopFollowupKeepsAModelForTheBridge(t *testing.T) {
	n, _ := newTestNode(t)
	hook(t, n, "afterAgentThought", `{"conversation_id":"c1","generation_id":"g1","text":"t"}`)
	send(t, n, `{"id":"c1","text":"first","model":"gpt-5"}`)
	out := hook(t, n, "stop", `{"conversation_id":"c1","generation_id":"g1","status":"completed","loop_count":0}`)
	if strings.Contains(out, "followup_message") || n.Queue.Len("c1") != 1 {
		t.Fatalf("reply %s, queue %d", out, n.Queue.Len("c1"))
	}
}

// A queued message whose model Cursor will not pick is dropped, once, and
// the queue goes on behind it.
func TestQueuedRefusedModelIsDropped(t *testing.T) {
	n := startBridgeNode(t)
	n.dispatchSettle = 0
	fb := glassBridge(t, n, func(op string, args json.RawMessage) (any, string) {
		if op == "submit" && strings.Contains(string(args), `"model_id"`) {
			return nil, "refused: unknown model"
		}
		return map[string]bool{"sent": true}, ""
	})
	sub := n.Hub.Subscribe(64)
	defer sub.Close()
	sub.Watch("c1", true)
	hook(t, n, "afterAgentThought", `{"conversation_id":"c1","generation_id":"g1","text":"t"}`)
	for _, body := range []string{`{"id":"c1","text":"first","model":"nope"}`, `{"id":"c1","text":"second"}`} {
		if r := send(t, n, body); !r.Queued {
			t.Fatalf("%s: %+v", body, r)
		}
	}
	hook(t, n, "stop", `{"conversation_id":"c1","generation_id":"g1","status":"completed","loop_count":0}`)
	submits := func() []string {
		var out []string
		for _, op := range fb.opList() {
			if strings.HasPrefix(op, "submit ") {
				out = append(out, op)
			}
		}
		return out
	}
	waitFor(t, 3*time.Second, func() bool { return n.Queue.Len("c1") == 0 && len(submits()) == 2 })
	if ops := submits(); ops[1] != `submit {"conversation":"c1","text":"second"}` {
		t.Fatalf("ops %v", ops)
	}
	deadline := time.After(3 * time.Second)
	for {
		select {
		case e := <-sub.Events():
			if strings.Contains(string(e.Data), `"model_refused"`) {
				return
			}
		case <-deadline:
			t.Fatal("no model_refused event")
		}
	}
}

// A new chat with a model goes to the agent window with it; a model the
// window refuses is an error, never the deeplink (which carries none).
func TestNewChatWithAModel(t *testing.T) {
	n := startBridgeNode(t)
	fb := glassBridge(t, n, func(op string, args json.RawMessage) (any, string) {
		if op == "new_chat" && strings.Contains(string(args), "needs-ok") {
			return nil, "refused: needs confirmation"
		}
		return map[string]string{"conversation": "c-new"}, ""
	})
	res, err := call(t, n, "conversation.new", `{"prompt":"start","model":"gpt-5"}`)
	if err != nil || res.(map[string]any)["conversation"] != "c-new" {
		t.Fatalf("new: %v %v", res, err)
	}
	if _, err := call(t, n, "conversation.new", `{"prompt":"start","model":"needs-ok"}`); code(err) != "bad_request" {
		t.Fatalf("a model Cursor asks about: %v", err)
	}
	ops := fb.opList()
	if len(ops) != 2 || ops[0] != `new_chat {"model_id":"gpt-5","text":"start"}` {
		t.Fatalf("ops %v", ops)
	}
}

// A submit the script could not confirm may have gone out: not sent again,
// the clients are told.
func TestGlassSubmitUnconfirmedIsUncertain(t *testing.T) {
	n := startBridgeNode(t)
	glassBridge(t, n, func(op string, _ json.RawMessage) (any, string) {
		if op == "submit" {
			return nil, "failed: unconfirmed"
		}
		return map[string]bool{"done": true}, ""
	})
	_, err := call(t, n, "conversation.send", `{"id":"c-target","text":"hello"}`)
	if err == nil || !strings.Contains(err.Error(), "may have gone out") {
		t.Fatalf("send: %v", err)
	}
}

func testAsk(conv, tc string) CursorAsk {
	return CursorAsk{Conversation: conv, ToolCallID: tc, Title: "Pick a plan", Questions: []AskQuestion{
		{ID: "q1", Prompt: "Which way?", Options: []AskOption{{ID: "o1", Label: "Left"}, {ID: "o2", Label: "Right"}}},
	}}
}

// A question an agent waits on reaches every client as attention, holds
// the conversation (a send queues), is answered through the window that
// reported it, and once gone lets the queue go on.
func TestCursorAskHoldsTheConversationUntilAnswered(t *testing.T) {
	n := startBridgeNode(t)
	sub := n.Hub.Subscribe(64)
	defer sub.Close()
	fb := glassBridge(t, n, nil)
	asking := BridgeState{Active: "c-front", InputReady: true, Focused: true, Glass: true, GlassReady: true, Asks: []CursorAsk{testAsk("c2", "tc1")}}
	fb.send(asking)
	if ev, raw := nextInterrupt(t, sub); ev.Class != "question" || ev.Action != "notify" || ev.CardID != "ask:tc1" || ev.Text != "Pick a plan" || raw.Conversation != "c2" {
		t.Fatalf("%+v", ev)
	}
	if !n.cursorAsking("c2") || n.cursorAsking("c-front") {
		t.Fatal("asking")
	}
	if r := send(t, n, `{"id":"c2","text":"later","model":"gpt-5"}`); !r.Queued {
		t.Fatalf("a send while asking: %+v", r)
	}
	if res, err := call(t, n, "cursor.ask.respond", `{"id":"c2","tool_call_id":"tc9","skip":true}`); err != nil || res.(map[string]any)["resolved"] != true {
		t.Fatalf("an unknown question: %#v %v", res, err)
	}
	if _, err := call(t, n, "cursor.ask.respond", `{"id":"c2","tool_call_id":"tc1","answers":{"q1":["o2"]}}`); err != nil {
		t.Fatal(err)
	}
	var answered string
	for _, op := range fb.opList() {
		if strings.HasPrefix(op, "answer_question ") {
			answered = op
		}
	}
	if answered != `answer_question {"answers":{"q1":["o2"]},"conversation":"c2","tool_call_id":"tc1"}` {
		t.Fatalf("ops %v", fb.opList())
	}
	asking.Asks = nil
	fb.send(asking)
	if ev, _ := nextInterrupt(t, sub); ev.Action != "answered" || ev.CardID != "ask:tc1" {
		t.Fatalf("%+v", ev)
	}
	waitFor(t, 2*time.Second, func() bool {
		for _, op := range fb.opList() {
			if op == `submit {"conversation":"c2","model_id":"gpt-5","text":"later"}` {
				return true
			}
		}
		return false
	})
}

// Answers are checked before they go to the window.
func TestCursorAskRespondRefusesOddArgs(t *testing.T) {
	n := startBridgeNode(t)
	for _, args := range []string{
		`{"id":"c2"}`,
		`{"id":"c2","tool_call_id":"tc1"}`,
		`{"id":"c2","tool_call_id":"tc1","skip":true,"answers":{"q1":["o1"]}}`,
		`{"id":"c2","tool_call_id":"tc1","answers":{"q1":["o\u0001"]}}`,
		`{"id":"c2","tool_call_id":"tc1","other":{"q1":"` + strings.Repeat("x", maxAskAnswer+1) + `"}}`,
		`{"id":"../x","tool_call_id":"tc1","skip":true}`,
	} {
		if _, err := call(t, n, "cursor.ask.respond", args); code(err) != "bad_request" {
			t.Fatalf("%.80s: %v", args, err)
		}
	}
}

// What the node takes from a report is well formed. Text is never shortened.
// A form past the count or the byte budget is oversize and carries no text.
func TestCursorAsksOfBoundsTheReport(t *testing.T) {
	long := strings.Repeat("p", 20000)
	one := testAsk("c1", "tc-long")
	one.Questions[0].Prompt = long
	one.Questions[0].Options = nil
	for i := 0; i < 40; i++ {
		one.Questions[0].Options = append(one.Questions[0].Options, AskOption{ID: "o" + strconv.Itoa(i), Label: strings.Repeat("L", 200)})
	}
	out := cursorAsksOf([]CursorAsk{one})
	if len(out) != 1 || out[0].Oversize || out[0].Truncated || out[0].Questions[0].Prompt != long || len(out[0].Questions[0].Options) != 40 || out[0].Questions[0].Options[39].Label != strings.Repeat("L", 200) {
		t.Fatalf("long form oversize %v opts %d", out[0].Oversize, len(out[0].Questions[0].Options))
	}
	manyQ := testAsk("c1", "tc-qs")
	manyQ.Questions = nil
	for i := 0; i < 30; i++ {
		manyQ.Questions = append(manyQ.Questions, AskQuestion{ID: "q" + strconv.Itoa(i), Prompt: "question " + strconv.Itoa(i), Options: []AskOption{{ID: "a", Label: "A"}}})
	}
	out = cursorAsksOf([]CursorAsk{manyQ})
	if len(out) != 1 || out[0].Oversize || len(out[0].Questions) != 30 || out[0].Questions[29].Prompt != "question 29" {
		t.Fatalf("questions %d oversize %v", len(out[0].Questions), out[0].Oversize)
	}

	huge := testAsk("c1", "tc-big")
	huge.Title = "secret-title"
	huge.Questions[0].Prompt = strings.Repeat("p", maxAskForm+10)
	out = cursorAsksOf([]CursorAsk{
		{Conversation: "../bad", ToolCallID: "tc", Questions: huge.Questions},
		{Conversation: "c1", ToolCallID: "", Questions: huge.Questions},
		{Conversation: "c1", ToolCallID: "tc0"},
		huge,
	})
	if len(out) != 1 || out[0].ToolCallID != "tc-big" || !out[0].Oversize || out[0].Title != "" || len(out[0].Questions) != 0 {
		t.Fatalf("oversize %+v", out)
	}
	raw, _ := json.Marshal(out[0])
	if strings.Contains(string(raw), "secret-title") || strings.Contains(string(raw), strings.Repeat("p", 8)) {
		t.Fatalf("oversize leaked text: %s", raw)
	}

	tooMany := testAsk("c1", "tc-count")
	tooMany.Title = "also-secret"
	tooMany.Questions = nil
	for i := 0; i < maxAskQuestions+1; i++ {
		tooMany.Questions = append(tooMany.Questions, AskQuestion{ID: "q" + strconv.Itoa(i), Prompt: "Q", Options: []AskOption{{ID: "a", Label: "A"}}})
	}
	out = cursorAsksOf([]CursorAsk{tooMany})
	if len(out) != 1 || !out[0].Oversize || out[0].Title != "" || len(out[0].Questions) != 0 {
		t.Fatalf("count %+v", out)
	}

	many := make([]CursorAsk, maxCursorAsks+4)
	for i := range many {
		many[i] = testAsk("c1", "tc"+strings.Repeat("a", i+1))
	}
	if got := len(cursorAsksOf(many)); got != maxCursorAsks {
		t.Fatalf("asks %d", got)
	}
}
