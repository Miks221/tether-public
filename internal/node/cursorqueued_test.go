package node

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Miks221/tether-public/internal/protocol"
)

func TestCursorQueuedOfBounds(t *testing.T) {
	if got := cursorQueuedOf(nil); got != nil {
		t.Fatalf("nil %v", got)
	}
	empty := cursorQueuedOf([]CursorQueued{})
	if empty == nil || len(empty) != 0 {
		t.Fatalf("empty %v", empty)
	}
	in := []CursorQueued{
		{Conversation: "../x", ID: "qi-1", Text: "no"},
		{Conversation: "c1", ID: "qi bad", Text: "no"},
		{Conversation: "c1", ID: "qi-1", Text: "queued\nlocally", Model: "gpt-5"},
		{Conversation: "c1", ID: "qi-2", Text: strings.Repeat("x", maxTerminalText+40), Model: "too long " + strings.Repeat("m", 80)},
		{Conversation: "c1", ID: "qi-3", Text: "obj", Model: "has space"},
	}
	out := cursorQueuedOf(in)
	if len(out) != 3 || out[0].ID != "qi-1" || out[0].Text != "queued locally" || out[0].Model != "gpt-5" {
		t.Fatalf("%+v", out)
	}
	if len([]rune(out[1].Text)) != maxTerminalText || out[1].Model != "" || out[2].Model != "" {
		t.Fatalf("cut %+v", out[1:])
	}
	many := make([]CursorQueued, maxCursorQueued+4)
	for i := range many {
		many[i] = CursorQueued{Conversation: "c1", ID: "qi-" + strings.Repeat("a", i%10) + strings.Repeat("b", i/10), Text: "x"}
	}
	// one conversation keeps at most eight, even when the window bound is higher
	if got := len(cursorQueuedOf(many)); got != maxCursorQueuedConv {
		t.Fatalf("per conversation %d", got)
	}
	var window []CursorQueued
	for c := 0; c < 6; c++ {
		for i := 0; i < maxCursorQueuedConv+2; i++ {
			window = append(window, CursorQueued{Conversation: "c" + string(rune('1'+c)), ID: "qi-" + string(rune('a'+i)), Text: "x"})
		}
	}
	if got := len(cursorQueuedOf(window)); got != maxCursorQueued {
		t.Fatalf("window %d", got)
	}
}

func waitQueued(t *testing.T, n *Node, conv string, want int) {
	t.Helper()
	waitFor(t, time.Second, func() bool { return len(n.cursorQueued(conv)) == want })
}

func mustArrayQueue(t *testing.T, res any) []queueEntry {
	t.Helper()
	raw, _ := json.Marshal(res)
	if len(raw) == 0 || raw[0] != '[' {
		t.Fatalf("want a JSON array: %s", raw)
	}
	var listed []queueEntry
	if json.Unmarshal(raw, &listed) != nil {
		t.Fatalf("array %s", raw)
	}
	return listed
}

func TestQueueListCarriesCursorItems(t *testing.T) {
	n := startBridgeNode(t)
	fb := glassBridge(t, n, nil)
	res, err := call(t, n, "queue.list", `{"id":"c1"}`)
	if err != nil {
		t.Fatal(err)
	}
	mustArrayQueue(t, res)
	res, err = call(t, n, "queue.list", `{"id":"c1","with_cursor":true}`)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(res)
	if strings.Contains(string(raw), "cursor_items") {
		t.Fatalf("omitted when no window has said: %s", raw)
	}
	fb.send(BridgeState{Active: "c-front", InputReady: true, Focused: true, Glass: true, GlassReady: true, Queued: []CursorQueued{
		{Conversation: "c1", ID: "qi-1", Text: "queued\nlocally", Model: "gpt-5"},
		{Conversation: "c1", ID: "qi-1", Text: "dup"},
		{Conversation: "c2", ID: "qi-other", Text: "other"},
	}})
	waitQueued(t, n, "c1", 1)
	res, err = call(t, n, "queue.list", `{"id":"c1"}`)
	if err != nil {
		t.Fatal(err)
	}
	rawDefault, _ := json.Marshal(res)
	if listed := mustArrayQueue(t, res); len(listed) != 0 || strings.Contains(string(rawDefault), "cursor_items") {
		t.Fatalf("default list %s", rawDefault)
	}
	res, err = call(t, n, "queue.list", `{"id":"c1","with_cursor":true}`)
	if err != nil {
		t.Fatal(err)
	}
	var listed queueView
	raw, _ = json.Marshal(res)
	if json.Unmarshal(raw, &listed) != nil || listed.CursorItems == nil || len(*listed.CursorItems) != 1 {
		t.Fatalf("list %s", raw)
	}
	got := (*listed.CursorItems)[0]
	if got.ID != "qi-1" || got.Preview != "queued locally" || got.Model != "gpt-5" || strings.Contains(string(raw), `"text"`) {
		t.Fatalf("row %+v %s", got, raw)
	}
	fb.send(BridgeState{Active: "c-front", InputReady: true, Focused: true, Glass: true, GlassReady: true, Queued: []CursorQueued{}})
	waitQueued(t, n, "c1", 0)
	res, err = call(t, n, "queue.list", `{"id":"c1","with_cursor":true}`)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ = json.Marshal(res)
	if json.Unmarshal(raw, &listed) != nil || listed.CursorItems == nil || len(*listed.CursorItems) != 0 || !strings.Contains(string(raw), `"cursor_items":[]`) {
		t.Fatalf("none %s", raw)
	}
}

func TestQueueCancelRoutesToBridge(t *testing.T) {
	n, logs := startBridgeNodeLogs(t)
	reason := ""
	fb := glassBridge(t, n, func(op string, _ json.RawMessage) (any, string) {
		if op == "queue_remove" {
			if reason != "" {
				return nil, reason
			}
			return map[string]bool{"ok": true}, ""
		}
		return map[string]bool{"done": true}, ""
	})
	fb.send(BridgeState{Active: "c-front", InputReady: true, Focused: true, Glass: true, GlassReady: true, Queued: []CursorQueued{
		{Conversation: "c1", ID: "qi-1", Text: "synthetic desk queue"},
	}})
	waitQueued(t, n, "c1", 1)
	res, err := call(t, n, "queue.cancel", `{"id":"c1","item_id":"qi-1"}`)
	if err != nil {
		t.Fatal(err)
	}
	mustArrayQueue(t, res)
	res, err = call(t, n, "queue.list", `{"id":"c1","with_cursor":true}`)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(res)
	var listed queueView
	if json.Unmarshal(raw, &listed) != nil || listed.CursorItems == nil || len(*listed.CursorItems) != 0 {
		t.Fatalf("after cancel %s", raw)
	}
	if !strings.Contains(strings.Join(fb.opList(), "\n"), `queue_remove `) || !strings.Contains(strings.Join(fb.opList(), "\n"), `"item_id":"qi-1"`) {
		t.Fatalf("ops %v", fb.opList())
	}
	if strings.Contains(logs.String(), "synthetic desk") {
		t.Fatal("queued text leaked into the log")
	}

	fb.send(BridgeState{Active: "c-front", InputReady: true, Focused: true, Glass: true, GlassReady: true, Queued: []CursorQueued{
		{Conversation: "c1", ID: "qi-2", Text: "again"},
	}})
	waitQueued(t, n, "c1", 1)
	reason = "gone"
	if _, err := call(t, n, "queue.cancel", `{"id":"c1","item_id":"qi-2"}`); code(err) != protocol.CodeBadRequest || !strings.Contains(err.Error(), "no such queue item") {
		t.Fatalf("gone: %v", err)
	}
	reason = "unsupported"
	if _, err := call(t, n, "queue.cancel", `{"id":"c1","item_id":"qi-2"}`); code(err) != protocol.CodeUnsupported {
		t.Fatalf("unsupported: %v", err)
	}
	if _, err := call(t, n, "queue.cancel", `{"id":"c1","item_id":"qi-missing"}`); code(err) != protocol.CodeBadRequest {
		t.Fatalf("unknown: %v", err)
	}
}

func TestQueueMovePrioritizeRefuseCursorOwn(t *testing.T) {
	n := startBridgeNode(t)
	fb := glassBridge(t, n, nil)
	fb.send(BridgeState{Active: "c-front", InputReady: true, Focused: true, Glass: true, GlassReady: true, Queued: []CursorQueued{
		{Conversation: "c1", ID: "qi-1", Text: "desk"},
	}})
	waitQueued(t, n, "c1", 1)
	for _, action := range []string{"queue.move", "queue.prioritize"} {
		_, err := call(t, n, action, `{"id":"c1","item_id":"qi-1","position":1}`)
		if code(err) != protocol.CodeBadRequest || !strings.Contains(err.Error(), "queued in Cursor on the computer: only delete") {
			t.Fatalf("%s: %v", action, err)
		}
	}
	_, err := call(t, n, "queue.edit", `{"id":"c1","item_id":"qi-1","text":"edited on the phone"}`)
	if code(err) != protocol.CodeBadRequest || !strings.Contains(err.Error(), "queued in Cursor on the computer: only delete") {
		t.Fatalf("queue.edit: %v", err)
	}
}

func TestCursorOwnQueueHoldsDispatch(t *testing.T) {
	n, logs := startBridgeNodeLogs(t)
	fs := &fakeSender{connected: true}
	n.SetSender(fs)
	fb := glassBridge(t, n, nil)
	if _, _, err := n.Queue.EnqueueFor("", "c1", "synthetic tether head", "local", "", "", time.Now()); err != nil {
		t.Fatal(err)
	}
	fb.send(BridgeState{Active: "c-front", InputReady: true, Focused: true, Glass: true, GlassReady: true, Queued: []CursorQueued{
		{Conversation: "c1", ID: "qi-1", Text: "synthetic desk queue"},
	}})
	waitQueued(t, n, "c1", 1)
	n.tryDispatch("c1", "idle")
	if got := fs.list(); len(got) != 0 {
		t.Fatalf("dispatched while Cursor still queued: %v", got)
	}
	r := send(t, n, `{"id":"c1","text":"synthetic phone"}`)
	if !r.Queued || r.Position != 2 || n.Queue.Len("c1") != 2 {
		t.Fatalf("phone send %+v queue %d", r, n.Queue.Len("c1"))
	}
	fb.send(BridgeState{Active: "c-front", InputReady: true, Focused: true, Glass: true, GlassReady: true, Queued: []CursorQueued{}})
	waitFor(t, time.Second, func() bool { return len(fs.list()) == 1 })
	if fs.list()[0] != "c1:synthetic tether head" || n.Queue.Len("c1") != 1 {
		t.Fatalf("after Cursor emptied: sent %v queue %s", fs.list(), queueTexts(t, n, "c1"))
	}
	if strings.Contains(logs.String(), "synthetic desk") || strings.Contains(logs.String(), "synthetic tether") || strings.Contains(logs.String(), "synthetic phone") {
		t.Fatal("queued text leaked into the log")
	}
}

func TestOmittedQueuedDoesNotHoldDispatch(t *testing.T) {
	n := startBridgeNode(t)
	fs := &fakeSender{connected: true}
	n.SetSender(fs)
	fb := glassBridge(t, n, nil)
	if _, _, err := n.Queue.EnqueueFor("", "c1", "synthetic tether head", "local", "", "", time.Now()); err != nil {
		t.Fatal(err)
	}
	fb.send(BridgeState{Active: "c-front", InputReady: true, Focused: true, Glass: true, GlassReady: true})
	waitFor(t, time.Second, func() bool { return n.br.count() == 1 })
	if n.cursorHasQueued("c1") {
		t.Fatal("an omitted queued held the conversation")
	}
	n.tryDispatch("c1", "idle")
	waitFor(t, time.Second, func() bool { return len(fs.list()) == 1 })
}

func TestCursorQueuedClearedOnDisconnect(t *testing.T) {
	n := startBridgeNode(t)
	sub := n.Hub.Subscribe(64)
	defer sub.Close()
	sub.Watch("c1", true)
	fb := glassBridge(t, n, nil)
	serving := BridgeState{Active: "c-front", InputReady: true, Focused: true, Glass: true, GlassReady: true, Queued: []CursorQueued{
		{Conversation: "c1", ID: "qi-1", Text: "desk"},
	}}
	fb.send(serving)
	waitQueued(t, n, "c1", 1)
	ev := nextOf(t, sub, protocol.EventQueueChanged)
	var changed queueView
	if json.Unmarshal(ev.Data, &changed) != nil || changed.CursorItems == nil || len(*changed.CursorItems) != 1 {
		t.Fatalf("changed %s", ev.Data)
	}
	serving.Queued = nil
	serving.InputReady = false
	fb.send(serving)
	waitFor(t, time.Second, func() bool { w := n.br.list(); return len(w) == 1 && !w[0].snapshot().InputReady })
	if got := n.cursorQueued("c1"); len(got) != 1 {
		t.Fatalf("a report that did not say dropped them: %+v", got)
	}
	fb.c.Close(websocket.StatusNormalClosure, "")
	waitFor(t, time.Second, func() bool { return n.br.count() == 0 })
	if got := n.cursorQueued("c1"); len(got) != 0 {
		t.Fatalf("window gone: %+v", got)
	}
	res, err := call(t, n, "queue.list", `{"id":"c1"}`)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(res)
	if strings.Contains(string(raw), "cursor_items") {
		t.Fatalf("cleared list %s", raw)
	}
	for _, e := range n.Events.Recent("c1", 30) {
		if strings.Contains(string(e.Data), "cursor_terminals") {
			t.Fatalf("stored: %s", e.Data)
		}
	}
}
