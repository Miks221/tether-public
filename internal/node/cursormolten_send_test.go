package node

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/capability"
	moltenspec "github.com/Miks221/tether-public/internal/cursor/adapters/v3_32_24/molten"
	"github.com/Miks221/tether-public/internal/cursor/db"
	core "github.com/Miks221/tether-public/internal/cursor/molten"
	"github.com/Miks221/tether-public/internal/cursor/molten/rpc"
	"github.com/Miks221/tether-public/internal/cursor/molten/rpc/rpctest"
	"github.com/Miks221/tether-public/internal/cursor/moltendb/moltentest"
	"github.com/Miks221/tether-public/internal/identity"
	"github.com/Miks221/tether-public/internal/protocol"
)

func moltenReady(t *testing.T) (*moltenFixture, *rpctest.Daemon) {
	t.Helper()
	f := moltenFix(t)
	d := f.daemon()
	f.cur.run(true)
	f.write(moltentest.Native("mol1"))
	onSessions(d, daemonRow("mol1", moltenspec.Spec().Enums.SessionIdle))
	f.step()
	if r, why := f.n.moltenRoute(context.Background(), "mol1"); r != routeMolten {
		t.Fatalf("route %v (%s)", r, why)
	}
	return f, d
}

func moltenLanded(turn, running string) rpctest.Reply {
	s := moltenspec.Spec()
	return rpctest.Reply{Body: map[string]any{
		s.Send.Turn: turn, s.Send.Delivered: s.Enums.DeliveryQueue, s.Send.Running: running,
	}}
}

func decodeBody(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("body: %v", err)
	}
	return m
}

func assertSendShape(t *testing.T, body map[string]any, conv, text string) {
	t.Helper()
	s := moltenspec.Spec().Send
	if len(body) != 4 || body[s.Session] != conv || body[s.Text] != text {
		t.Fatalf("send body %#v", body)
	}
	for _, k := range []string{"clientInstanceId", "modelId", "requestedModel", "sessionTree", "stopReason"} {
		if _, ok := body[k]; ok {
			t.Fatalf("send body has %s", k)
		}
	}
	opts, _ := body[s.Options].(map[string]any)
	if len(opts) != 2 || opts[s.OmitFiles] != true || opts[s.HostHooks] != true {
		t.Fatalf("turn options %#v", opts)
	}
	if _, ok := body[s.MessageID].(string); !ok || body[s.MessageID] == "" {
		t.Fatal("no message id")
	}
}

func TestMoltenSendIdleDirect(t *testing.T) {
	f, d := moltenReady(t)
	d.On(rpc.SendMessage(), func(rpctest.Call) rpctest.Reply { return moltenLanded("turn-1", "turn-1") })
	res, err := call(t, f.n, "conversation.send", `{"id":"mol1","text":"hello molten"}`)
	if err != nil {
		t.Fatal(err)
	}
	got := res.(map[string]any)
	if got["via"] != "molten-daemon" || got["turn_id"] != "turn-1" || got["sent"] != true {
		t.Fatalf("%v", got)
	}
	calls := d.CallsTo(rpc.SendMessage())
	if len(calls) != 1 {
		t.Fatalf("sends %d", len(calls))
	}
	assertSendShape(t, decodeBody(t, calls[0].Body), "mol1", "hello molten")
}

func TestMoltenSendQueuesWhileRunning(t *testing.T) {
	f, d := moltenReady(t)
	f.n.hq.settle = 20 * time.Millisecond
	s := moltenspec.Spec()
	onSessions(d, daemonRow("mol1", s.Enums.SessionRunning, s.List.RunningTurn, "turn-run"))
	f.step()
	res, err := call(t, f.n, "conversation.send", `{"id":"mol1","text":"while it runs"}`)
	if err != nil {
		t.Fatal(err)
	}
	got := res.(map[string]any)
	if got["queued"] != true || got["position"] != 1 {
		t.Fatalf("%v", got)
	}
	if len(d.CallsTo(rpc.SendMessage())) != 0 {
		t.Fatal("sent while the turn was running")
	}
	items := f.n.Queue.List("mol1")
	if len(items) != 1 || items[0].Host != hostCursorMolten || items[0].Text != "while it runs" || items[0].ID != got["item_id"] {
		t.Fatalf("%+v", items)
	}
	onSessions(d, daemonRow("mol1", s.Enums.SessionIdle, s.List.LastOutcome, s.Enums.OutcomeCompleted))
	d.On(rpc.SendMessage(), func(rpctest.Call) rpctest.Reply { return moltenLanded("turn-next", "turn-next") })
	f.step()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && len(d.CallsTo(rpc.SendMessage())) == 0 {
		time.Sleep(20 * time.Millisecond)
	}
	calls := d.CallsTo(rpc.SendMessage())
	if len(calls) != 1 {
		t.Fatalf("sends %d", len(calls))
	}
	assertSendShape(t, decodeBody(t, calls[0].Body), "mol1", "while it runs")
	if f.n.Queue.Len("mol1") != 0 || f.n.held("mol1") {
		t.Fatalf("after the idle reading: len %d held %v", f.n.Queue.Len("mol1"), f.n.held("mol1"))
	}
}

func TestMoltenSendQueuesWhenBusy(t *testing.T) {
	s := moltenspec.Spec()
	cases := []struct {
		name string
		row  map[string]any
	}{
		{"asking", daemonRow("mol1", s.Enums.SessionAwaitingInput, s.List.RunningTurn, "turn-ask")},
		{"daemon queue", daemonRow("mol1", s.Enums.SessionIdle, s.List.QueuedTurns, []string{"turnq"})},
		{"cursor queue, no turn", daemonRow("mol1", s.Enums.SessionRunning, s.List.QueuedTurns, []string{"turnq"})},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f, d := moltenReady(t)
			onSessions(d, c.row)
			f.step()
			res, err := call(t, f.n, "conversation.send", `{"id":"mol1","text":"later"}`)
			if err != nil {
				t.Fatal(err)
			}
			got := res.(map[string]any)
			if got["queued"] != true || got["position"] != 1 || len(d.CallsTo(rpc.SendMessage())) != 0 {
				t.Fatalf("%v sends %d", got, len(d.CallsTo(rpc.SendMessage())))
			}
		})
	}
}

// subagentGap is a parent turn that has ended while the daemon still
// reports the session running. No running turn, nothing queued.
func subagentGap(d *rpctest.Daemon, f *moltenFixture) {
	t := f.t
	t.Helper()
	s := moltenspec.Spec()
	onSessions(d, daemonRow("mol1", s.Enums.SessionRunning))
	f.step()
}

func TestMoltenSendWhileSubagents(t *testing.T) {
	f, d := moltenReady(t)
	writeQueueSettings(t, f.n, `{"cursor.composer.queueMessageDefaultBehavior":"steer","cursor.composer.queueManualSendBehavior2":"steer"}`)
	subagentGap(d, f)
	d.On(rpc.SendMessage(), func(rpctest.Call) rpctest.Reply { return moltenLanded("turn-now", "turn-now") })
	// The PWA composer sends this same conversation.send, with text and no steer.
	res, err := call(t, f.n, "conversation.send", `{"id":"mol1","text":"while subagents run"}`)
	if err != nil {
		t.Fatal(err)
	}
	got := res.(map[string]any)
	if got["sent"] != true || got["turn_id"] != "turn-now" || got["queued"] == true || got["how"] == "steer" {
		t.Fatalf("%v", got)
	}
	calls := d.CallsTo(rpc.SendMessage())
	if len(calls) != 1 {
		t.Fatalf("sends %d", len(calls))
	}
	assertSendShape(t, decodeBody(t, calls[0].Body), "mol1", "while subagents run")
	if len(d.CallsTo(rpc.SendAction())) != 0 || len(d.CallsTo(rpc.InterruptTurn())) != 0 {
		t.Fatal("a subagent wait was steered or stopped")
	}
	if f.n.Queue.Len("mol1") != 0 {
		t.Fatal("the message sat on the tether queue")
	}
}

func TestMoltenSteerWhileSubagents(t *testing.T) {
	sendInstead := func(t *testing.T, f *moltenFixture, d *rpctest.Daemon) string {
		t.Helper()
		it, _, err := f.n.Queue.EnqueueFor(hostCursorMolten, "mol1", "send this instead", "local", "", "", f.n.now())
		if err != nil {
			t.Fatal(err)
		}
		subagentGap(d, f)
		d.On(rpc.SendMessage(), func(rpctest.Call) rpctest.Reply { return moltenLanded("turn-steer", "turn-steer") })
		d.On(rpc.SendAction(), func(rpctest.Call) rpctest.Reply { return steerLanded("no-turn") })
		d.On(rpc.InterruptTurn(), func(rpctest.Call) rpctest.Reply {
			return rpctest.Reply{Body: map[string]any{"interrupted": true}}
		})
		return it.ID
	}
	assertSent := func(t *testing.T, got map[string]any, d *rpctest.Daemon) {
		t.Helper()
		if got["sent"] != true || got["turn_id"] != "turn-steer" || got["queued"] == true || got["how"] == "steer" || got["how"] == "stop" {
			t.Fatalf("%v", got)
		}
		calls := d.CallsTo(rpc.SendMessage())
		if len(calls) != 1 {
			t.Fatalf("sends %d", len(calls))
		}
		assertSendShape(t, decodeBody(t, calls[0].Body), "mol1", "send this instead")
		assertNoSteerCall(t, d)
	}
	t.Run("local", func(t *testing.T) {
		f, d := moltenReady(t)
		it := sendInstead(t, f, d)
		res, err := call(t, f.n, "conversation.send", `{"id":"mol1","item_id":"`+it+`","steer":true}`)
		if err != nil {
			t.Fatal(err)
		}
		assertSent(t, res.(map[string]any), d)
		if f.n.Queue.Len("mol1") != 0 {
			t.Fatal("the steered item stayed queued")
		}
	})
	// A phone without cursor.conversation.interrupt, and the PWA queue
	// button, send the same item_id plus steer. There is no turn to stop.
	t.Run("phone", func(t *testing.T) {
		f, d := moltenReady(t)
		it := sendInstead(t, f, d)
		cl, phone := moltenRemote(t, f.n)
		res := cl.do(signed(f.n, phone, "conversation.send", `{"id":"mol1","item_id":"`+it+`","steer":true}`))
		if !res.OK {
			t.Fatalf("%+v", res)
		}
		var got map[string]any
		if json.Unmarshal(res.Result, &got) != nil {
			t.Fatalf("%s", res.Result)
		}
		assertSent(t, got, d)
	})
}

func TestMoltenGuestSendWhileSubagents(t *testing.T) {
	f, d := moltenReady(t)
	writeQueueSettings(t, f.n, `{"cursor.composer.queueMessageDefaultBehavior":"steer"}`)
	subagentGap(d, f)
	d.On(rpc.SendMessage(), func(rpctest.Call) rpctest.Reply { return moltenLanded("turn-guest", "turn-guest") })
	d.On(rpc.SendAction(), func(rpctest.Call) rpctest.Reply { return steerLanded("no-turn") })
	stubShareRelay(f.n)
	sh := createShare(t, f.n, `{"host":"cursor","conversation":"mol1","history":"all","mode":"send"}`)
	res, err := f.n.Do(context.Background(), guestCaller(sh.ID), "share.send", json.RawMessage(`{"text":"from the guest"}`))
	if err != nil {
		t.Fatal(err)
	}
	got := res.(map[string]any)
	if got["sent"] != true || got["turn_id"] != "turn-guest" || got["queued"] == true || got["how"] == "steer" {
		t.Fatalf("%#v", got)
	}
	assertNoSteerCall(t, d)
	if len(d.CallsTo(rpc.SendMessage())) != 1 || f.n.Queue.Len("mol1") != 0 {
		t.Fatalf("sends %d len %d", len(d.CallsTo(rpc.SendMessage())), f.n.Queue.Len("mol1"))
	}
}

func TestMoltenQueueFaceWhileSubagents(t *testing.T) {
	f, d := moltenReady(t)
	s := moltenspec.Spec()
	onSessions(d, daemonRow("mol1", s.Enums.SessionRunning, s.List.RunningTurn, "turn-run"))
	f.step()
	if _, _, err := f.n.Queue.EnqueueAttached(hostCursorMolten, "mol1", "held for the parent", "local", "", "", "", nil, nil, f.n.now()); err != nil {
		t.Fatal(err)
	}
	subagentGap(d, f)
	face := listedFace(t, f.n, "mol1")
	if face.State == nil || face.State.Waiting != "subagents" || face.State.Held != "" || face.State.Since <= 0 {
		t.Fatalf("face %+v", face.State)
	}
	if face.CursorItems != nil && len(*face.CursorItems) != 0 {
		t.Fatalf("cursor items %+v", *face.CursorItems)
	}
	if len(d.CallsTo(rpc.SendMessage())) != 0 || f.n.Queue.Len("mol1") != 1 {
		t.Fatal("the queued item left during the subagent wait")
	}
}

func TestMoltenQueueDrainsAfterSubagentResume(t *testing.T) {
	f, d := moltenReady(t)
	f.n.hq.settle = 20 * time.Millisecond
	s := moltenspec.Spec()
	onSessions(d, daemonRow("mol1", s.Enums.SessionRunning, s.List.RunningTurn, "turn-run"))
	f.step()
	if _, _, err := f.n.Queue.EnqueueAttached(hostCursorMolten, "mol1", "after the parent", "local", "", "", "", nil, nil, f.n.now()); err != nil {
		t.Fatal(err)
	}
	subagentGap(d, f)
	if len(d.CallsTo(rpc.SendMessage())) != 0 || f.n.Queue.Len("mol1") != 1 {
		t.Fatal("drained while subagents were still running")
	}
	onSessions(d, daemonRow("mol1", s.Enums.SessionRunning, s.List.RunningTurn, "turn-wake"))
	f.step()
	if len(d.CallsTo(rpc.SendMessage())) != 0 || f.n.Queue.Len("mol1") != 1 {
		t.Fatal("drained when the parent resumed")
	}
	if face := listedFace(t, f.n, "mol1"); face.State == nil || face.State.Waiting != "turn" {
		t.Fatalf("resumed face %+v", face.State)
	}
	d.On(rpc.SendMessage(), func(rpctest.Call) rpctest.Reply { return moltenLanded("turn-out", "turn-out") })
	onSessions(d, daemonRow("mol1", s.Enums.SessionIdle, s.List.LastOutcome, s.Enums.OutcomeCompleted))
	f.step()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && len(d.CallsTo(rpc.SendMessage())) == 0 {
		time.Sleep(20 * time.Millisecond)
	}
	calls := d.CallsTo(rpc.SendMessage())
	if len(calls) != 1 {
		t.Fatalf("sends %d", len(calls))
	}
	assertSendShape(t, decodeBody(t, calls[0].Body), "mol1", "after the parent")
	if f.n.Queue.Len("mol1") != 0 || f.n.held("mol1") {
		t.Fatalf("after the parent ended: len %d held %v", f.n.Queue.Len("mol1"), f.n.held("mol1"))
	}
}

func TestMoltenSendFailureKeepsHold(t *testing.T) {
	f, d := moltenReady(t)
	f.n.setStopHold("mol1", "stopped", "", f.n.now())
	d.On(rpc.SendMessage(), func(rpctest.Call) rpctest.Reply {
		return rpctest.Reply{Code: "not_found", Status: 404}
	})
	_, err := call(t, f.n, "conversation.send", `{"id":"mol1","text":"missing"}`)
	if code(err) != protocol.CodeBadRequest {
		t.Fatalf("%v", err)
	}
	if !f.n.held("mol1") {
		t.Fatal("a send that did not land released the hold")
	}
	if len(d.CallsTo(rpc.SendMessage())) != 1 {
		t.Fatalf("sends %d", len(d.CallsTo(rpc.SendMessage())))
	}
}

func TestMoltenSendUncertainNoRetry(t *testing.T) {
	f, d := moltenReady(t)
	d.On(rpc.SendMessage(), func(rpctest.Call) rpctest.Reply { return rpctest.Reply{Drop: true} })
	_, err := call(t, f.n, "conversation.send", `{"id":"mol1","text":"maybe"}`)
	if code(err) != protocol.CodeUnavailable || !strings.Contains(err.Error(), "not sent again") {
		t.Fatalf("%v", err)
	}
	if len(d.CallsTo(rpc.SendMessage())) != 1 {
		t.Fatalf("retried: %d", len(d.CallsTo(rpc.SendMessage())))
	}
	if !f.n.held("mol1") {
		t.Fatal("an uncertain send did not hold the queue")
	}
}

func TestMoltenSendSameMessageIdNewTurn(t *testing.T) {
	f, d := moltenReady(t)
	prev := moltenNewMessageID
	moltenNewMessageID = func() string { return "11111111-2222-4333-8444-555555555555" }
	t.Cleanup(func() { moltenNewMessageID = prev })
	var n atomic.Int32
	d.On(rpc.SendMessage(), func(rpctest.Call) rpctest.Reply {
		i := n.Add(1)
		id := "turn-" + string(rune('a'+i-1))
		return moltenLanded(id, id)
	})
	for range 2 {
		if _, err := call(t, f.n, "conversation.send", `{"id":"mol1","text":"again"}`); err != nil {
			t.Fatal(err)
		}
	}
	calls := d.CallsTo(rpc.SendMessage())
	if len(calls) != 2 {
		t.Fatalf("sends %d", len(calls))
	}
	s := moltenspec.Spec().Send
	a, b := decodeBody(t, calls[0].Body), decodeBody(t, calls[1].Body)
	if a[s.MessageID] != b[s.MessageID] || a[s.MessageID] == "" {
		t.Fatalf("message ids %v %v", a[s.MessageID], b[s.MessageID])
	}
}

func TestMoltenSendUnknownSessionNotFound(t *testing.T) {
	f, d := moltenReady(t)
	d.On(rpc.SendMessage(), func(rpctest.Call) rpctest.Reply {
		return rpctest.Reply{Code: "not_found", Status: 404}
	})
	before, _ := os.ReadDir(filepath.Join(f.root, "sessions"))
	_, err := call(t, f.n, "conversation.send", `{"id":"mol1","text":"missing"}`)
	if code(err) != protocol.CodeBadRequest || !strings.Contains(err.Error(), "not_found") {
		t.Fatalf("%v", err)
	}
	if len(d.CallsTo(rpc.SendMessage())) != 1 {
		t.Fatalf("sends %d", len(d.CallsTo(rpc.SendMessage())))
	}
	after, _ := os.ReadDir(filepath.Join(f.root, "sessions"))
	if len(after) != len(before) {
		t.Fatalf("sessions %d to %d", len(before), len(after))
	}
}

func TestMoltenSendUnsupported(t *testing.T) {
	f, d := moltenReady(t)
	cases := []struct{ action, args string }{
		{"conversation.send", `{"id":"mol1","text":"hi","attachments":["pic"]}`},
		{"agent.continue", `{"id":"mol1"}`},
	}
	for _, c := range cases {
		_, err := call(t, f.n, c.action, c.args)
		if code(err) != protocol.CodeUnsupported {
			t.Fatalf("%s %s: %v", c.action, c.args, err)
		}
	}
	if len(d.CallsTo(rpc.SendMessage())) != 0 {
		t.Fatal("an unsupported send reached the daemon")
	}
}

func TestMoltenRetagsLegacyQueue(t *testing.T) {
	f, _ := moltenReady(t)
	a, _, err := f.n.Queue.Enqueue("mol1", "one", "local", f.n.now())
	if err != nil {
		t.Fatal(err)
	}
	b, _, err := f.n.Queue.Enqueue("mol1", "two", "local", f.n.now())
	if err != nil {
		t.Fatal(err)
	}
	f.step()
	items := f.n.Queue.List("mol1")
	if len(items) != 2 || items[0].ID != a.ID || items[0].Text != "one" || items[0].Host != hostCursorMolten ||
		items[1].ID != b.ID || items[1].Text != "two" || items[1].Host != hostCursorMolten {
		t.Fatalf("%+v", items)
	}
}

func TestMoltenRetagHoldsUnsupportedItems(t *testing.T) {
	f, _ := moltenReady(t)
	if _, _, err := f.n.Queue.Enqueue("mol1", "plain", "local", f.n.now()); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.n.Queue.EnqueueAttached("", "mol1", "with picture", "local", "", "", "", nil, []string{"pic"}, f.n.now()); err != nil {
		t.Fatal(err)
	}
	sub := f.n.Hub.Subscribe(8)
	defer sub.Close()
	sub.Watch("mol1", true)
	f.step()
	f.step()
	for _, it := range f.n.Queue.List("mol1") {
		if it.Host != "" || (it.Text == "with picture" && len(it.Attachments) != 1) {
			t.Fatalf("item changed: %+v", it)
		}
	}
	if !f.n.held("mol1") {
		t.Fatal("not held")
	}
	n := 0
	deadline := time.After(200 * time.Millisecond)
	for {
		select {
		case ev := <-sub.Events():
			if ev.Type == protocol.EventConversation && strings.Contains(string(ev.Data), `"molten_unsupported"`) {
				n++
			}
		case <-deadline:
			if n != 1 {
				t.Fatalf("unsupported events %d", n)
			}
			return
		}
	}
}

func TestMoltenStopHoldsQueue(t *testing.T) {
	f, d := moltenReady(t)
	if _, _, err := f.n.Queue.Enqueue("mol1", "wait", "local", f.n.now()); err != nil {
		t.Fatal(err)
	}
	s := moltenspec.Spec()
	onSessions(d, daemonRow("mol1", s.Enums.SessionRunning, s.List.RunningTurn, "turn-run"))
	f.step()
	if f.n.held("mol1") {
		t.Fatal("a running turn held the queue")
	}
	if out := stopHook(t, f.n, "mol1", "aborted", "g1"); out != "{}" || f.n.held("mol1") {
		t.Fatalf("stop hook held the queue: %s held %v", out, f.n.held("mol1"))
	}
	onSessions(d, daemonRow("mol1", s.Enums.SessionIdle, s.List.LastOutcome, s.Enums.OutcomeInterrupted))
	f.step()
	if !f.n.held("mol1") {
		t.Fatal("an interrupted turn did not hold the queue")
	}
	if len(d.CallsTo(rpc.SendMessage())) != 0 {
		t.Fatal("the held queue was sent")
	}
}

func TestMoltenQueueCancelCursorItem(t *testing.T) {
	f, d := moltenReady(t)
	s := moltenspec.Spec()
	onSessions(d, daemonRow("mol1", s.Enums.SessionIdle, s.List.QueuedTurns, []string{"turnq"}))
	f.step()
	clearQueue := func(rpctest.Call) rpctest.Reply {
		onSessions(d, daemonRow("mol1", s.Enums.SessionIdle))
		return rpctest.Reply{Body: map[string]any{}}
	}
	d.On(rpc.CancelQueuedTurn(), clearQueue)
	if _, err := call(t, f.n, "queue.cancel", `{"id":"mol1","item_id":"not-queued"}`); code(err) != protocol.CodeBadRequest {
		t.Fatalf("missing: %v", err)
	}
	if len(d.CallsTo(rpc.CancelQueuedTurn())) != 0 {
		t.Fatal("cancel of an id the list does not have")
	}
	for _, action := range []string{"queue.move", "queue.edit", "queue.prioritize"} {
		args := `{"id":"mol1","item_id":"turnq","position":1,"text":"no"}`
		if _, err := call(t, f.n, action, args); code(err) != protocol.CodeBadRequest {
			t.Fatalf("%s: %v", action, err)
		}
	}
	if len(d.CallsTo(rpc.CancelQueuedTurn())) != 0 {
		t.Fatal("an edit reached the daemon")
	}
	if _, err := call(t, f.n, "queue.cancel", `{"id":"mol1","item_id":"turnq"}`); err != nil {
		t.Fatal(err)
	}
	calls := d.CallsTo(rpc.CancelQueuedTurn())
	if len(calls) != 1 {
		t.Fatalf("cancels %d", len(calls))
	}
	body := decodeBody(t, calls[0].Body)
	if len(body) != 2 || body[s.Send.Session] != "mol1" || body[s.Send.Turn] != "turnq" {
		t.Fatalf("cancel body %#v", body)
	}
}

func TestMoltenLegacyConvReadOnly(t *testing.T) {
	f := moltenFix(t)
	d := f.daemon()
	f.cur.run(true)
	f.hist.list = []db.Conversation{{ID: "leg1", Title: "Legacy", UpdatedAt: 1}}
	onSessions(d, daemonRow("mol1", moltenspec.Spec().Enums.SessionIdle))
	f.step()
	_, err := call(t, f.n, "conversation.send", `{"id":"leg1","text":"no"}`)
	if code(err) != protocol.CodeUnavailable || !strings.Contains(err.Error(), "not-imported") {
		t.Fatalf("%v", err)
	}
	if len(d.CallsTo(rpc.SendMessage())) != 0 {
		t.Fatal("a legacy conversation was sent to the daemon")
	}
}

func TestMoltenStaleHintSendUnavailable(t *testing.T) {
	f := moltenFix(t)
	d := f.daemon()
	f.write(moltentest.Native("mol1"))
	f.cur.stop()
	f.mainLog(logOpensMolten)
	onSessions(d)
	f.step()
	if st := status(t, f.n); st.Molten.Reason != string(core.ReasonStaleLog) {
		t.Fatalf("molten %+v surface %s", st.Molten, st.Surface)
	}
	_, err := call(t, f.n, "conversation.send", `{"id":"mol1","text":"stale"}`)
	if code(err) != protocol.CodeUnavailable || !strings.Contains(err.Error(), "stale-log") {
		t.Fatalf("%v", err)
	}
	if len(d.CallsTo(rpc.SendMessage())) != 0 || d.Conns() != 0 {
		t.Fatal("a stale hint dialed the daemon")
	}
}

func TestMoltenSendRechecksSurface(t *testing.T) {
	f, d := moltenReady(t)
	d.Stop()
	f.step()
	actions := []struct{ action, args string }{
		{"conversation.send", `{"id":"mol1","text":"after"}`},
		{"queue.cancel", `{"id":"mol1","item_id":"turnq"}`},
		{"cursor.conversation.interrupt", `{"id":"mol1","turn":"t1"}`},
		{"cursor.interaction.respond", `{"id":"mol1"}`},
	}
	for _, c := range actions {
		_, err := call(t, f.n, c.action, c.args)
		if code(err) != protocol.CodeUnavailable {
			t.Fatalf("%s: %v", c.action, err)
		}
	}
	n := len(d.CallsTo(rpc.SendMessage())) + len(d.CallsTo(rpc.CancelQueuedTurn())) +
		len(d.CallsTo(rpc.InterruptTurn())) + len(d.CallsTo(rpc.RespondToInteraction()))
	if n != 0 {
		t.Fatalf("the daemon received %d writes after it was gone", n)
	}
}

func TestMoltenSurfaceSwitchHoldsQueue(t *testing.T) {
	f, d := moltenReady(t)
	f.n.hq.settle = 20 * time.Millisecond
	if _, _, err := f.n.Queue.Enqueue("mol1", "wait", "local", f.n.now()); err != nil {
		t.Fatal(err)
	}
	f.step()
	if items := f.n.Queue.List("mol1"); len(items) != 1 || items[0].Host != hostCursorMolten || f.n.held("mol1") {
		t.Fatalf("before the switch: held %v %+v", f.n.held("mol1"), items)
	}
	f.cur.run(false)
	f.mainLog(logOpensBuiltin)
	f.step()
	if !f.n.held("mol1") {
		t.Fatal("leaving Molten did not hold the queue")
	}
	f.cur.run(true)
	onSessions(d, daemonRow("mol1", moltenspec.Spec().Enums.SessionIdle))
	d.On(rpc.SendMessage(), func(rpctest.Call) rpctest.Reply { return moltenLanded("turn-back", "turn-back") })
	f.step()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && (f.n.held("mol1") || len(d.CallsTo(rpc.SendMessage())) == 0) {
		time.Sleep(20 * time.Millisecond)
	}
	if f.n.held("mol1") || len(d.CallsTo(rpc.SendMessage())) != 1 {
		t.Fatalf("held %v sends %d", f.n.held("mol1"), len(d.CallsTo(rpc.SendMessage())))
	}
}

func TestMoltenGlassDaemonExitsReadOnly(t *testing.T) {
	f, d := moltenReady(t)
	if _, _, err := f.n.Queue.Enqueue("mol1", "wait", "local", f.n.now()); err != nil {
		t.Fatal(err)
	}
	f.step()
	d.Stop()
	if _, err := os.Stat(filepath.Join(f.root, d.Profile.PIDFile)); err != nil {
		t.Fatalf("pid file: %v", err)
	}
	f.step()
	_, err := call(t, f.n, "conversation.send", `{"id":"mol1","text":"gone"}`)
	if code(err) != protocol.CodeUnavailable || !strings.Contains(err.Error(), "daemon-missing") {
		t.Fatalf("%v", err)
	}
	if !f.n.held("mol1") {
		t.Fatal("the queue was not held")
	}
	if p := readPage(t, f.n, "mol1"); p.Source != "molten" || !strings.Contains(pageText(p), "hello there") {
		t.Fatalf("read after the daemon left: %+v", p)
	}
	if len(d.CallsTo(rpc.SendMessage())) != 0 {
		t.Fatal("sent after the socket was gone")
	}
}

func TestMoltenLogsNoContent(t *testing.T) {
	logs := &syncBuffer{}
	home := shortHome(t)
	user, setUser := moltenUserData(t)
	n := newMoltenNode(t, home, Options{Logger: slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))}, setUser)
	f := moltenFixtureOf(t, n, home, user)
	d := f.daemon()
	f.cur.run(true)
	f.write(moltentest.Native("mol1"))
	onSessions(d, daemonRow("mol1", moltenspec.Spec().Enums.SessionIdle))
	f.step()
	const secret = "SECRET-molten-body-9f3c tok_SECRET_molten" // alloc
	d.On(rpc.SendMessage(), func(rpctest.Call) rpctest.Reply { return moltenLanded("turn-1", "turn-1") })
	if _, err := call(t, f.n, "conversation.send", `{"id":"mol1","text":"`+secret+`"}`); err != nil {
		t.Fatal(err)
	}
	if got := logs.String(); strings.Contains(got, secret) || strings.Contains(got, "SECRET-molten") || !strings.Contains(got, "mol1") {
		t.Fatalf("log:\n%s", got)
	}
}

func TestMoltenInterruptRunningTurn(t *testing.T) {
	f, d := moltenReady(t)
	s := moltenspec.Spec()
	if _, _, err := f.n.Queue.Enqueue("mol1", "wait", "local", f.n.now()); err != nil {
		t.Fatal(err)
	}
	onSessions(d, daemonRow("mol1", s.Enums.SessionRunning, s.List.RunningTurn, "turn-run"))
	f.step()
	d.On(rpc.InterruptTurn(), func(rpctest.Call) rpctest.Reply {
		return rpctest.Reply{Body: map[string]any{"interrupted": true}}
	})
	res, err := call(t, f.n, "cursor.conversation.interrupt", `{"id":"mol1","turn":"turn-run"}`)
	if err != nil {
		t.Fatal(err)
	}
	if res.(map[string]any)["interrupted"] != true {
		t.Fatalf("%v", res)
	}
	calls := d.CallsTo(rpc.InterruptTurn())
	if len(calls) != 1 {
		t.Fatalf("interrupts %d", len(calls))
	}
	body := decodeBody(t, calls[0].Body)
	in := s.Profile.Interrupt
	if len(body) != 3 || body[in.Session] != "mol1" || body[in.Turn] != "turn-run" || body[in.InitiatedBy] != in.UserStop {
		t.Fatalf("interrupt body %#v", body)
	}
	if _, ok := body["stopReason"]; ok {
		t.Fatal("stopReason")
	}
	if _, ok := body["sessionTree"]; ok {
		t.Fatal("sessionTree")
	}
	if !f.n.held("mol1") {
		t.Fatal("the stop did not hold a waiting queue")
	}
	onSessions(d, daemonRow("mol1", s.Enums.SessionIdle, s.List.LastOutcome, s.Enums.OutcomeInterrupted))
	f.step()
	if !f.n.held("mol1") {
		t.Fatal("the interrupted end released the queue")
	}
}

func TestMoltenInterruptTurnChanged(t *testing.T) {
	f, d := moltenReady(t)
	s := moltenspec.Spec()
	onSessions(d, daemonRow("mol1", s.Enums.SessionRunning, s.List.RunningTurn, "turn-run"))
	f.step()
	_, err := call(t, f.n, "cursor.conversation.interrupt", `{"id":"mol1","turn":"turn-other"}`)
	if code(err) != protocol.CodeBadRequest || !strings.Contains(err.Error(), "changed") {
		t.Fatalf("%v", err)
	}
	if len(d.CallsTo(rpc.InterruptTurn())) != 0 {
		t.Fatal("interrupt of a turn that is not the running one")
	}
}

func TestMoltenInterruptNotRunning(t *testing.T) {
	f, d := moltenReady(t)
	_, err := call(t, f.n, "cursor.conversation.interrupt", `{"id":"mol1","turn":"turn-run"}`)
	if code(err) != protocol.CodeBadRequest || !strings.Contains(err.Error(), "not-running") {
		t.Fatalf("%v", err)
	}
	if len(d.CallsTo(rpc.InterruptTurn())) != 0 {
		t.Fatal("interrupt while idle")
	}
}

func TestMoltenInterruptUnauthorized(t *testing.T) {
	f, d := moltenReady(t)
	s := moltenspec.Spec()
	onSessions(d, daemonRow("mol1", s.Enums.SessionRunning, s.List.RunningTurn, "turn-run"))
	f.step()
	srv := httptest.NewServer(f.n.rem)
	t.Cleanup(srv.Close)
	phone := pairDevice(t, f.n, srv)
	cl := dialRemote(t, srv)
	res := cl.do(signed(f.n, phone, "cursor.conversation.interrupt", `{"id":"mol1","turn":"turn-run"}`))
	if res.OK || res.Error == nil || res.Error.Code != protocol.CodeUnauthorized {
		t.Fatalf("%+v", res)
	}
	if len(d.CallsTo(rpc.InterruptTurn())) != 0 {
		t.Fatal("an ungranted interrupt reached the daemon")
	}
}

func TestMoltenStopAndSendNeedsInterruptGrant(t *testing.T) {
	f, d := moltenReady(t)
	s := moltenspec.Spec()
	onSessions(d, daemonRow("mol1", s.Enums.SessionRunning, s.List.RunningTurn, "turn-run"))
	f.step()
	it, _, err := f.n.Queue.Enqueue("mol1", "queued line", "local", f.n.now())
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(f.n.rem)
	t.Cleanup(srv.Close)
	phone := pairDevice(t, f.n, srv)
	if _, err := f.n.rem.roster.SetGrants(phone.ID(), []capability.Action{capability.ConversationSend}, nil); err != nil {
		t.Fatal(err)
	}
	cl := dialRemote(t, srv)
	raw, err := json.Marshal(map[string]any{"id": "mol1", "item_id": it.ID, "now": true})
	if err != nil {
		t.Fatal(err)
	}
	res := cl.do(signed(f.n, phone, "conversation.send", string(raw)))
	if res.OK || res.Error == nil || res.Error.Code != protocol.CodeUnauthorized || !strings.Contains(res.Error.Message, "cannot stop a running turn") {
		t.Fatalf("%+v", res)
	}
	if len(d.CallsTo(rpc.InterruptTurn())) != 0 || len(d.CallsTo(rpc.SendMessage())) != 0 {
		t.Fatal("stop-and-send interrupted or sent without the grant")
	}
	if f.n.Queue.Len("mol1") != 1 {
		t.Fatalf("queue len %d", f.n.Queue.Len("mol1"))
	}
}

func TestMoltenFollowSweepDoesNotAttach(t *testing.T) {
	f, d := moltenReady(t)
	s := moltenspec.Spec()
	onSessions(d,
		daemonRow("mol1", s.Enums.SessionRunning, s.List.RunningTurn, "turn-1"),
		daemonRow("mol2", s.Enums.SessionRunning, s.List.RunningTurn, "turn-2"),
	)
	d.On(rpc.AttachSession(), func(rpctest.Call) rpctest.Reply {
		t.Error("sweep opened an attach")
		return rpctest.Reply{}
	})
	sub := f.n.Hub.Subscribe(8)
	defer sub.Close()
	sub.Watch("mol1", true)
	sub.Watch("mol2", true)
	f.step()
	f.step()
	if n := len(d.CallsTo(rpc.AttachSession())); n != 0 {
		t.Fatalf("sweep attaches %d", n)
	}
}

func TestMoltenFollowResetsAtSegment(t *testing.T) {
	f, d := moltenReady(t)
	const secret = "SECRET-TOOL-BODY" // alloc
	d.On(rpc.AttachSession(), func(rpctest.Call) rpctest.Reply {
		return rpctest.Reply{Frames: []any{
			map[string]any{"interactionUpdate": map[string]any{"textDelta": map[string]any{"text": "alpha"}}},
			map[string]any{"interactionUpdate": map[string]any{"toolCallStarted": map[string]any{"callId": "c1", "toolCall": map[string]any{"cmd": secret}}}},
			map[string]any{"interactionUpdate": map[string]any{"textDelta": map[string]any{"text": "beta"}}},
			map[string]any{"interactionUpdate": map[string]any{"partialToolCall": map[string]any{"callId": "c2", "toolCall": map[string]any{"cmd": secret}}}},
			map[string]any{"interactionUpdate": map[string]any{"textDelta": map[string]any{"text": "gamma"}}},
			map[string]any{"interactionUpdate": map[string]any{"turnEnded": map[string]any{}}},
		}}
	})
	d.On(rpc.SendMessage(), func(rpctest.Call) rpctest.Reply { return moltenLanded("turn-1", "turn-1") })
	sub := f.n.Hub.Subscribe(32)
	defer sub.Close()
	sub.Watch("mol1", true)
	if _, err := call(t, f.n, "conversation.send", `{"id":"mol1","text":"hello molten"}`); err != nil {
		t.Fatal(err)
	}
	var replies []string
	deadline := time.After(underLoad)
	for {
		select {
		case ev, ok := <-sub.Events():
			if !ok {
				t.Fatal("subscription closed")
			}
			if ev.Type != protocol.EventConversation || ev.Conversation != "mol1" {
				continue
			}
			if strings.Contains(string(ev.Data), secret) {
				t.Fatalf("tool body leaked %s", ev.Data)
			}
			var m map[string]any
			if json.Unmarshal(ev.Data, &m) != nil || m["type"] != "cursor_molten" {
				continue
			}
			text, ok := m["reply"].(string)
			if !ok {
				continue
			}
			replies = append(replies, text)
			if text == "gamma" {
				want := []string{"alpha", "", "beta", "", "gamma"}
				if strings.Join(replies, "|") != strings.Join(want, "|") {
					t.Fatalf("replies %q", replies)
				}
				return
			}
			if strings.Contains(text, "alpha") && text != "alpha" {
				t.Fatalf("segment kept %q", text)
			}
		case <-deadline:
			t.Fatalf("replies %q", replies)
		}
	}
}

func TestMoltenFollowOpensBeforeSend(t *testing.T) {
	f, d := moltenReady(t)
	var mu sync.Mutex
	var order []string
	d.On(rpc.AttachSession(), func(call rpctest.Call) rpctest.Reply {
		body := decodeBody(t, call.Body)
		if _, ok := body["clientInstanceId"]; ok {
			t.Error("client instance id was sent")
		}
		if body["sessionId"] != "mol1" || len(body) != 1 {
			t.Errorf("attach body %#v", body)
		}
		mu.Lock()
		order = append(order, "attach")
		mu.Unlock()
		return rpctest.Reply{Hold: true, Frames: []any{
			map[string]any{"interactionUpdate": map[string]any{"textDelta": map[string]any{"text": "live"}}},
		}}
	})
	d.On(rpc.SendMessage(), func(rpctest.Call) rpctest.Reply {
		mu.Lock()
		order = append(order, "send")
		mu.Unlock()
		return moltenLanded("turn-1", "turn-1")
	})
	sub := f.n.Hub.Subscribe(8)
	defer sub.Close()
	sub.Watch("mol1", true)
	res, err := call(t, f.n, "conversation.send", `{"id":"mol1","text":"hello molten"}`)
	if err != nil {
		t.Fatal(err)
	}
	if res.(map[string]any)["sent"] != true {
		t.Fatalf("%v", res)
	}
	mu.Lock()
	got := strings.Join(order, ",")
	mu.Unlock()
	if got != "attach,attach,send" {
		t.Fatalf("order %s", got)
	}
	ev := waitMoltenEvent(t, sub, "mol1", "live")
	if !strings.Contains(ev, `"reply":"live"`) && !strings.Contains(ev, `"reply": "live"`) {
		t.Fatalf("draft %s", ev)
	}
}

func TestMoltenFollowHoldsWhileUnwatched(t *testing.T) {
	f, d := moltenReady(t)
	ctxs := make(chan context.Context, 4)
	d.On(rpc.AttachSession(), func(c rpctest.Call) rpctest.Reply {
		body := decodeBody(t, c.Body)
		if body["sessionId"] != "mol1" || len(body) != 1 {
			t.Errorf("attach body %#v", body)
		}
		ctxs <- c.Ctx
		return rpctest.Reply{Hold: true, Frames: []any{
			map[string]any{"interactionUpdate": map[string]any{"textDelta": map[string]any{"text": "live"}}},
		}}
	})
	d.On(rpc.SendMessage(), func(rpctest.Call) rpctest.Reply { return moltenLanded("turn-1", "turn-1") })
	sub := f.n.Hub.Subscribe(8)
	defer sub.Close()
	if _, err := call(t, f.n, "conversation.send", `{"id":"mol1","text":"hello molten"}`); err != nil {
		t.Fatal(err)
	}
	if _, err := call(t, f.n, "conversation.send", `{"id":"mol1","text":"again"}`); err != nil {
		t.Fatal(err)
	}
	f.step()
	if n := len(d.CallsTo(rpc.AttachSession())); n != 2 {
		t.Fatalf("attaches %d", n)
	}
	drainMolten := func() {
		t.Helper()
		for {
			select {
			case ev := <-sub.Events():
				if strings.Contains(string(ev.Data), `"reply":"live"`) {
					t.Fatal("emitted while nobody was watching")
				}
			default:
				return
			}
		}
	}
	drainMolten()
	ctx := lastAttachCtx(t, ctxs)
	select {
	case <-ctx.Done():
		t.Fatal("stream closed while the turn was open")
	default:
	}
	if !followUp(f.n, "mol1") {
		t.Fatal("follow dropped")
	}
	sub.Watch("mol1", true)
	f.step()
	ev := waitMoltenEvent(t, sub, "mol1", "live")
	if !strings.Contains(ev, `"reply":"live"`) {
		t.Fatalf("draft %s", ev)
	}
	select {
	case <-ctx.Done():
		t.Fatal("watching closed the stream")
	default:
	}
}

func TestMoltenFollowCapDoesNotClose(t *testing.T) {
	f, d := moltenReady(t)
	ctxs := make(chan context.Context, 4)
	big := strings.Repeat("a", (64<<10)+24)
	d.On(rpc.AttachSession(), func(c rpctest.Call) rpctest.Reply {
		ctxs <- c.Ctx
		return rpctest.Reply{Hold: true, Frames: []any{
			map[string]any{"interactionUpdate": map[string]any{"textDelta": map[string]any{"text": big}}},
			map[string]any{"interactionUpdate": map[string]any{"textDelta": map[string]any{"text": "TAIL"}}},
		}}
	})
	d.On(rpc.SendMessage(), func(rpctest.Call) rpctest.Reply { return moltenLanded("turn-1", "turn-1") })
	sub := f.n.Hub.Subscribe(8)
	defer sub.Close()
	sub.Watch("mol1", true)
	if _, err := call(t, f.n, "conversation.send", `{"id":"mol1","text":"hello molten"}`); err != nil {
		t.Fatal(err)
	}
	ev := waitMoltenEvent(t, sub, "mol1", `"reply_truncated":true`)
	if strings.Contains(ev, "TAIL") {
		t.Fatal("kept text past the cap")
	}
	var m map[string]any
	if json.Unmarshal([]byte(ev), &m) != nil {
		t.Fatalf("event %s", ev)
	}
	reply, _ := m["reply"].(string)
	if len(reply) == 0 || len(reply) > 64<<10 {
		t.Fatalf("reply len %d", len(reply))
	}
	f.step()
	if n := len(d.CallsTo(rpc.AttachSession())); n != 2 {
		t.Fatalf("attaches %d", n)
	}
	ctx := lastAttachCtx(t, ctxs)
	select {
	case <-ctx.Done():
		t.Fatal("cap closed the stream")
	default:
	}
	if !followUp(f.n, "mol1") {
		t.Fatal("follow dropped at the cap")
	}
}

func TestMoltenFollowFailedSendCloses(t *testing.T) {
	f, d := moltenReady(t)
	ctxs := make(chan context.Context, 4)
	d.On(rpc.AttachSession(), func(c rpctest.Call) rpctest.Reply {
		ctxs <- c.Ctx
		return rpctest.Reply{Hold: true, Frames: []any{
			map[string]any{"interactionUpdate": map[string]any{"textDelta": map[string]any{"text": "x"}}},
		}}
	})
	d.On(rpc.SendMessage(), func(rpctest.Call) rpctest.Reply { return rpctest.Reply{Code: "invalid_argument"} })
	if _, err := call(t, f.n, "conversation.send", `{"id":"mol1","text":"hello molten"}`); err == nil {
		t.Fatal("send succeeded")
	}
	ctx := lastAttachCtx(t, ctxs)
	select {
	case <-ctx.Done():
	case <-time.After(underLoad):
		t.Fatal("failed send left the stream open")
	}
	deadline := time.Now().Add(underLoad)
	for followUp(f.n, "mol1") && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if followUp(f.n, "mol1") {
		t.Fatal("follow still registered")
	}
}

func TestMoltenFollowBoundExits(t *testing.T) {
	f, d := moltenReady(t)
	prev := moltenFollowBound
	moltenFollowBound = 200 * time.Millisecond
	t.Cleanup(func() { moltenFollowBound = prev })
	var logs bytes.Buffer
	f.n.log = slog.New(slog.NewJSONHandler(&logs, nil))
	ctxs := make(chan context.Context, 4)
	d.On(rpc.AttachSession(), func(c rpctest.Call) rpctest.Reply {
		ctxs <- c.Ctx
		return rpctest.Reply{Hold: true, Frames: []any{
			map[string]any{"interactionUpdate": map[string]any{"textDelta": map[string]any{"text": "x"}}},
		}}
	})
	d.On(rpc.SendMessage(), func(rpctest.Call) rpctest.Reply { return moltenLanded("turn-1", "turn-1") })
	if _, err := call(t, f.n, "conversation.send", `{"id":"mol1","text":"hello molten"}`); err != nil {
		t.Fatal(err)
	}
	ctx := lastAttachCtx(t, ctxs)
	select {
	case <-ctx.Done():
	case <-time.After(underLoad):
		t.Fatal("bound did not close the stream")
	}
	deadline := time.Now().Add(underLoad)
	for followUp(f.n, "mol1") && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if followUp(f.n, "mol1") {
		t.Fatal("goroutine still registered")
	}
	if !strings.Contains(logs.String(), "molten follow bound") {
		t.Fatalf("log %s", logs.String())
	}
}

func TestMoltenFollowResumesAfterPriorSettlement(t *testing.T) {
	f, d := moltenReady(t)
	var mu sync.Mutex
	var bodies []map[string]any
	d.On(rpc.AttachSession(), func(call rpctest.Call) rpctest.Reply {
		body := decodeBody(t, call.Body)
		mu.Lock()
		bodies = append(bodies, body)
		mu.Unlock()
		switch body["lastEventId"] {
		case nil:
			return rpctest.Reply{Frames: []any{
				map[string]any{"eventId": "10", "conversationState": map[string]any{}},
				map[string]any{"eventId": "11", "turnSettled": map[string]any{}},
			}}
		case "11":
			return rpctest.Reply{Frames: []any{
				map[string]any{"eventId": "12", "turnStarted": map[string]any{}},
				map[string]any{"eventId": "13", "interactionUpdate": map[string]any{"textDelta": map[string]any{"text": "one"}}},
				map[string]any{"eventId": "14", "interactionUpdate": map[string]any{"turnEnded": map[string]any{}}},
			}}
		default:
			return rpctest.Reply{Frames: []any{
				map[string]any{"eventId": "15", "turnStarted": map[string]any{}},
				map[string]any{"eventId": "16", "interactionUpdate": map[string]any{"textDelta": map[string]any{"text": "two"}}},
				map[string]any{"eventId": "17", "interactionUpdate": map[string]any{"turnEnded": map[string]any{}}},
			}}
		}
	})
	d.On(rpc.SendMessage(), func(rpctest.Call) rpctest.Reply { return moltenLanded("turn-1", "turn-1") })
	sub := f.n.Hub.Subscribe(16)
	defer sub.Close()
	sub.Watch("mol1", true)
	if _, err := call(t, f.n, "conversation.send", `{"id":"mol1","text":"hello molten"}`); err != nil {
		t.Fatal(err)
	}
	waitMoltenEvent(t, sub, "mol1", `"reply":"one"`)
	deadline := time.Now().Add(underLoad)
	for followUp(f.n, "mol1") && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if followUp(f.n, "mol1") {
		t.Fatal("prior settlement left the follow open")
	}
	if _, err := call(t, f.n, "conversation.send", `{"id":"mol1","text":"again"}`); err != nil {
		t.Fatal(err)
	}
	waitMoltenEvent(t, sub, "mol1", `"reply":"two"`)
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 3 {
		t.Fatalf("attaches %d", len(bodies))
	}
	if len(bodies[0]) != 1 || bodies[0]["sessionId"] != "mol1" {
		t.Fatalf("learn %#v", bodies[0])
	}
	if len(bodies[1]) != 2 || bodies[1]["sessionId"] != "mol1" || bodies[1]["lastEventId"] != "11" {
		t.Fatalf("held %#v", bodies[1])
	}
	if len(bodies[2]) != 2 || bodies[2]["lastEventId"] != "14" {
		t.Fatalf("next %#v", bodies[2])
	}
	for _, body := range bodies {
		for _, k := range []string{"clientInstanceId", "turnId", "backgroundTaskCompletionsOnly"} {
			if _, ok := body[k]; ok {
				t.Fatalf("body has %s %#v", k, body)
			}
		}
	}
}

func TestMoltenFollowLearnMissStillSends(t *testing.T) {
	f, d := moltenReady(t)
	prev := moltenCursorLearn
	moltenCursorLearn = 200 * time.Millisecond
	t.Cleanup(func() { moltenCursorLearn = prev })
	var mu sync.Mutex
	var n int
	d.On(rpc.AttachSession(), func(call rpctest.Call) rpctest.Reply {
		mu.Lock()
		n++
		k := n
		mu.Unlock()
		if k == 1 {
			return rpctest.Reply{Hold: true}
		}
		body := decodeBody(t, call.Body)
		if _, ok := body["lastEventId"]; ok {
			t.Errorf("cursor from an empty learn %#v", body)
		}
		return rpctest.Reply{Hold: true, Frames: []any{
			map[string]any{"interactionUpdate": map[string]any{"textDelta": map[string]any{"text": "live"}}},
		}}
	})
	d.On(rpc.SendMessage(), func(rpctest.Call) rpctest.Reply { return moltenLanded("turn-1", "turn-1") })
	sub := f.n.Hub.Subscribe(8)
	defer sub.Close()
	sub.Watch("mol1", true)
	started := time.Now()
	if _, err := call(t, f.n, "conversation.send", `{"id":"mol1","text":"hello molten"}`); err != nil {
		t.Fatal(err)
	}
	if time.Since(started) > 2*time.Second {
		t.Fatalf("send waited %s", time.Since(started))
	}
	ev := waitMoltenEvent(t, sub, "mol1", `"reply":"live"`)
	if !strings.Contains(ev, `"reply":"live"`) {
		t.Fatalf("draft %s", ev)
	}
}

// A snapshot that is only a state frame stays open. The learn's own timeout
// closes it after the event id is stored. That cancel is not a transport error,
// and the held follow sends the id.
func TestMoltenLearnCancelAfterCursorIsQuiet(t *testing.T) {
	logs := &syncBuffer{}
	home := shortHome(t)
	user, setUser := moltenUserData(t)
	n := newMoltenNode(t, home, Options{Logger: slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))}, setUser)
	f := moltenFixtureOf(t, n, home, user)
	d := f.daemon()
	f.cur.run(true)
	f.write(moltentest.Native("mol1"))
	onSessions(d, daemonRow("mol1", moltenspec.Spec().Enums.SessionIdle))
	f.step()
	if r, why := f.n.moltenRoute(context.Background(), "mol1"); r != routeMolten {
		t.Fatalf("route %v (%s)", r, why)
	}
	prev := moltenCursorLearn
	moltenCursorLearn = 300 * time.Millisecond
	t.Cleanup(func() { moltenCursorLearn = prev })
	var mu sync.Mutex
	var bodies []map[string]any
	d.On(rpc.AttachSession(), func(call rpctest.Call) rpctest.Reply {
		body := decodeBody(t, call.Body)
		mu.Lock()
		bodies = append(bodies, body)
		k := len(bodies)
		mu.Unlock()
		if k == 1 {
			return rpctest.Reply{Hold: true, Frames: []any{
				map[string]any{"eventId": "41", "conversationState": map[string]any{}},
			}}
		}
		return rpctest.Reply{Hold: true, Frames: []any{
			map[string]any{"interactionUpdate": map[string]any{"textDelta": map[string]any{"text": "live"}}},
		}}
	})
	d.On(rpc.SendMessage(), func(rpctest.Call) rpctest.Reply { return moltenLanded("turn-1", "turn-1") })
	if _, err := call(t, f.n, "conversation.send", `{"id":"mol1","text":"hello molten"}`); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	got := append([]map[string]any(nil), bodies...)
	mu.Unlock()
	if len(got) < 2 || got[0]["lastEventId"] != nil || got[1]["lastEventId"] != "41" {
		t.Fatalf("attaches %#v", got)
	}
	text := logs.String()
	if strings.Contains(text, "molten daemon call failed") || strings.Contains(text, `"err":"transport"`) {
		t.Fatalf("learn logged a transport failure:\n%s", text)
	}
	if !strings.Contains(text, "molten follow open") {
		t.Fatalf("log:\n%s", text)
	}
}

func TestMoltenCursorLearnBudget(t *testing.T) {
	if moltenCursorLearnDefault+moltenFollowReadyDefault > 2*time.Second {
		t.Fatalf("learn %s ready %s", moltenCursorLearnDefault, moltenFollowReadyDefault)
	}
}

func TestMoltenFollowStoreSkipsShownSegment(t *testing.T) {
	f, d := moltenReady(t)
	s := moltenspec.Spec()
	f.write(moltentest.Session{ID: "draft1", Title: "d", CreatedAt: 100, Turns: []moltentest.Turn{{
		User: moltentest.User("q"), Steps: []moltentest.Step{moltentest.Say("alpha"), moltentest.Say("beta")},
	}}})
	onSessions(d, daemonRow("draft1", s.Enums.SessionRunning, s.List.RunningTurn, "t1"))
	sub := f.n.Hub.Subscribe(8)
	defer sub.Close()
	sub.Watch("draft1", true)
	f.step()
	ev := waitMoltenEvent(t, sub, "draft1", "beta")
	var m map[string]any
	if json.Unmarshal([]byte(ev), &m) != nil || m["reply"] != "beta" {
		t.Fatalf("draft %s", ev)
	}
	if strings.Contains(ev, "alpha") {
		t.Fatalf("earlier segment repeated %s", ev)
	}
	f.n.clearMoltenDraft("draft1")
	f.n.mx.ctl.mu.Lock()
	if f.n.mx.ctl.follows == nil {
		f.n.mx.ctl.follows = map[string]*moltenFollow{}
	}
	f.n.mx.ctl.follows["draft1"] = &moltenFollow{cancel: func() {}}
	f.n.mx.ctl.mu.Unlock()
	f.write(moltentest.Session{ID: "draft1", Title: "d", CreatedAt: 100, Turns: []moltentest.Turn{{
		User: moltentest.User("q"), Steps: []moltentest.Step{moltentest.Say("alpha"), moltentest.Say("gamma")},
	}}})
	f.step()
	for {
		select {
		case ev := <-sub.Events():
			if ev.Conversation == "draft1" && strings.Contains(string(ev.Data), "gamma") {
				t.Fatalf("store draft while a stream is open %s", ev.Data)
			}
		default:
			return
		}
	}
}

func lastAttachCtx(t *testing.T, ctxs <-chan context.Context) context.Context {
	t.Helper()
	var ctx context.Context
	got := false
	for {
		select {
		case ctx = <-ctxs:
			got = true
		default:
			if !got {
				t.Fatal("no attach")
			}
			return ctx
		}
	}
}

func followUp(n *Node, id string) bool {
	n.mx.ctl.mu.Lock()
	defer n.mx.ctl.mu.Unlock()
	return n.mx.ctl.follows[id] != nil
}

func TestMoltenMemorySurvivesRead(t *testing.T) {
	f, _ := moltenReady(t)
	ask := &CursorAsk{ToolCallID: "call-1", Title: "T", Questions: []AskQuestion{{ID: "q", Prompt: "Which?", Options: []AskOption{{ID: "a", Label: "Alpha"}}}}}
	f.n.rememberMoltenAnswer("mol1", "call-1", ask, moltenAnswerArgs{Answers: map[string][]string{"q": {"a"}}})
	f.n.noteMoltenStop("mol1", "turn-1", "interrupted")
	page := readPage(t, f.n, "mol1")
	if len(page.Answered) != 1 || page.Answered[0].Card != "call-1" || page.Answered[0].Ask == nil || page.Answered[0].Ask.Questions[0].Prompt != "Which?" || page.Answered[0].Args.Answers["q"][0] != "a" {
		t.Fatalf("answered %+v", page.Answered)
	}
	if len(page.Stops) != 1 || page.Stops[0].Reason != "interrupted" || page.Stops[0].Turn != "turn-1" {
		t.Fatalf("stops %+v", page.Stops)
	}
	if page.Answered[0].Row != page.Stops[0].Row {
		t.Fatalf("answer at row %d, stop at %d", page.Answered[0].Row, page.Stops[0].Row)
	}
	info, err := os.Stat(filepath.Join(f.n.cfg.Paths.State, moltenMemFileName))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("file %v %v", info, err)
	}
	f.n.rememberMoltenAnswer("mol2", "call-2", ask, moltenAnswerArgs{Skip: true})
	f.n.dropMoltenMemory("mol1")
	if a, s := f.n.moltenMemory("mol1"); len(a) != 0 || len(s) != 0 {
		t.Fatal("mol1 kept")
	}
	if a, _ := f.n.moltenMemory("mol2"); len(a) != 1 || !a[0].Args.Skip {
		t.Fatal("mol2 dropped")
	}
}

// TestMoltenFlagsBackground: a session the daemon calls running with no
// turn and nothing queued is one whose ended turn left subagents running.
func TestMoltenFlagsBackground(t *testing.T) {
	f, _ := moltenReady(t)
	c := &f.n.mx.ctl
	c.mu.Lock()
	c.sess = map[string]daemonSession{
		"bg":   {gen: true},
		"turn": {gen: true, turn: "t1"},
		"ask":  {gen: true, ask: true},
	}
	c.listed = true
	c.mu.Unlock()
	out := map[string]convFlags{}
	f.n.moltenFlags(out)
	if f := out["bg"]; !f.working() || !f.background {
		t.Fatalf("bg %+v", f)
	}
	if f := out["turn"]; !f.working() || f.background {
		t.Fatalf("turn %+v", f)
	}
	if f := out["ask"]; f.working() || f.background {
		t.Fatalf("ask %+v", f)
	}
}

func TestMoltenDropKeepsInterrupted(t *testing.T) {
	f, d := moltenReady(t)
	if _, _, err := f.n.Queue.Enqueue("mol1", "wait", "local", f.n.now()); err != nil {
		t.Fatal(err)
	}
	s := moltenspec.Spec()
	onSessions(d, daemonRow("mol1", s.Enums.SessionRunning, s.List.RunningTurn, "turn-run"))
	f.step()
	d.Stop()
	f.step()
	if !f.n.held("mol1") {
		t.Fatal("not held when the daemon left")
	}
	d.Restart()
	onSessions(d, daemonRow("mol1", s.Enums.SessionIdle, s.List.LastOutcome, s.Enums.OutcomeInterrupted))
	f.step()
	if !f.n.held("mol1") || len(d.CallsTo(rpc.SendMessage())) != 0 {
		t.Fatalf("held %v sends %d", f.n.held("mol1"), len(d.CallsTo(rpc.SendMessage())))
	}
}

func TestMoltenDropDeliversCompleted(t *testing.T) {
	f, d := moltenReady(t)
	f.n.hq.settle = 20 * time.Millisecond
	if _, _, err := f.n.Queue.Enqueue("mol1", "wait", "local", f.n.now()); err != nil {
		t.Fatal(err)
	}
	s := moltenspec.Spec()
	onSessions(d, daemonRow("mol1", s.Enums.SessionRunning, s.List.RunningTurn, "turn-run"))
	f.step()
	d.Stop()
	f.step()
	d.Restart()
	onSessions(d, daemonRow("mol1", s.Enums.SessionIdle, s.List.LastOutcome, s.Enums.OutcomeCompleted))
	d.On(rpc.SendMessage(), func(rpctest.Call) rpctest.Reply { return moltenLanded("turn-next", "turn-next") })
	f.step()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && len(d.CallsTo(rpc.SendMessage())) == 0 {
		time.Sleep(20 * time.Millisecond)
	}
	if len(d.CallsTo(rpc.SendMessage())) != 1 || f.n.held("mol1") || f.n.Queue.Len("mol1") != 0 {
		t.Fatalf("sends %d held %v len %d", len(d.CallsTo(rpc.SendMessage())), f.n.held("mol1"), f.n.Queue.Len("mol1"))
	}
}

func TestMoltenInterruptUsesLiveSurface(t *testing.T) {
	f := moltenFix(t)
	d := f.daemon()
	f.write(moltentest.Native("mol1"))
	f.cur.stop()
	f.mainLog(logOpensBuiltin)
	f.step()
	if s := f.n.moltenSurface(); s != core.SurfaceGlassHint && s != core.SurfaceGlass {
		t.Fatalf("cached surface %s", s)
	}
	f.cur.run(true)
	f.mainLog(logOpensMolten)
	s := moltenspec.Spec()
	onSessions(d, daemonRow("mol1", s.Enums.SessionRunning, s.List.RunningTurn, "turn-run"))
	d.On(rpc.InterruptTurn(), func(rpctest.Call) rpctest.Reply {
		return rpctest.Reply{Body: map[string]any{"interrupted": true}}
	})
	res, err := call(t, f.n, "cursor.conversation.interrupt", `{"id":"mol1","turn":"turn-run"}`)
	if err != nil {
		t.Fatal(err)
	}
	if res.(map[string]any)["interrupted"] != true || len(d.CallsTo(rpc.InterruptTurn())) != 1 {
		t.Fatalf("%v calls %d", res, len(d.CallsTo(rpc.InterruptTurn())))
	}
}

func TestMoltenInterruptGlassUnsupported(t *testing.T) {
	f := moltenFix(t)
	d := f.daemon()
	f.write(moltentest.Native("mol1"))
	f.cur.stop()
	f.mainLog(logOpensBuiltin)
	onSessions(d)
	f.step()
	if s := f.n.moltenSurface(); s != core.SurfaceGlassHint && s != core.SurfaceGlass {
		t.Fatalf("surface %s", s)
	}
	_, err := call(t, f.n, "cursor.conversation.interrupt", `{"id":"mol1","turn":"turn-run"}`)
	if code(err) != protocol.CodeUnsupported {
		t.Fatalf("%v", err)
	}
	if len(d.CallsTo(rpc.InterruptTurn())) != 0 || d.Conns() != 0 {
		t.Fatal("interrupt in the built-in window reached the daemon")
	}
}

func TestConvPushMoltenEnds(t *testing.T) {
	f, d := moltenReady(t)
	inbox := newPushInbox(t)
	phone := pairConfirmDevice(t, f.n, capability.DefaultSet())
	pushTo(t, f.n, inbox, inbox.sub(phone.Device, "/p"))
	s := moltenspec.Spec()
	onSessions(d, daemonRow("mol1", s.Enums.SessionRunning, s.List.RunningTurn, "t1"))
	f.step()
	onSessions(d, daemonRow("mol1", s.Enums.SessionIdle, s.List.LastOutcome, s.Enums.OutcomeCompleted))
	f.step()
	got := inbox.waitPushes(t, 1)
	if got[0].msg.Type != "done" || got[0].msg.Host != hostCursor || got[0].msg.Conv != "mol1" || got[0].msg.Title != "Native mol1" {
		t.Fatalf("done %+v", got[0].msg)
	}
	onSessions(d, daemonRow("mol1", s.Enums.SessionRunning, s.List.RunningTurn, "t2"))
	f.step()
	onSessions(d, daemonRow("mol1", s.Enums.SessionIdle, s.List.LastOutcome, s.Enums.OutcomeInterrupted))
	f.step()
	time.Sleep(80 * time.Millisecond)
	if n := len(inbox.all()); n != 1 {
		t.Fatalf("a manual stop pushed (%d):\n%s", n, inbox.summary())
	}
	onSessions(d, daemonRow("mol1", s.Enums.SessionRunning, s.List.RunningTurn, "t3"))
	f.step()
	onSessions(d, daemonRow("mol1", s.Enums.SessionIdle, s.List.LastOutcome, s.Enums.OutcomeFailed))
	f.step()
	inbox.waitPushes(t, 2)
	if sum := inbox.summary(); sum != "/p done cursor mol1\n/p error cursor mol1" || strings.Contains(sum, "hello there") {
		t.Fatalf("pushes:\n%s", sum)
	}
}

func TestMoltenSweepSkipsStaleIdle(t *testing.T) {
	f, d := moltenReady(t)
	s := moltenspec.Spec()
	if f.n.moltenReading(context.Background(), "mol1") != readingIdle {
		t.Fatal("the ready list is not an idle reading")
	}
	onSessions(d, daemonRow("mol1", s.Enums.SessionRunning, s.List.RunningTurn, "turn-run"))
	if _, _, err := f.n.Queue.EnqueueAttached(hostCursorMolten, "mol1", "head", "local", "", "", "", nil, nil, f.n.now()); err != nil {
		t.Fatal(err)
	}
	d.On(rpc.SendMessage(), func(rpctest.Call) rpctest.Reply { return moltenLanded("turn-next", "turn-next") })
	f.n.hostTry("mol1", "sweep", time.Time{})
	if n := len(d.CallsTo(rpc.SendMessage())); n != 0 || f.n.Queue.Len("mol1") != 1 {
		t.Fatalf("sends %d len %d", n, f.n.Queue.Len("mol1"))
	}
}

func TestMoltenSendStoresBusyList(t *testing.T) {
	f, d := moltenReady(t)
	s := moltenspec.Spec()
	onSessions(d, daemonRow("mol1", s.Enums.SessionRunning, s.List.RunningTurn, "turn-run"))
	d.On(rpc.SendMessage(), func(rpctest.Call) rpctest.Reply { return moltenLanded("turn-next", "turn-next") })
	res, err := call(t, f.n, "conversation.send", `{"id":"mol1","text":"while running"}`)
	if err != nil {
		t.Fatal(err)
	}
	if res.(map[string]any)["queued"] != true || len(d.CallsTo(rpc.SendMessage())) != 0 {
		t.Fatalf("%v sends %d", res, len(d.CallsTo(rpc.SendMessage())))
	}
	if f.n.moltenReading(context.Background(), "mol1") != readingBusy {
		t.Fatal("the live list was not stored")
	}
	f.n.hostTry("mol1", "sweep", time.Time{})
	if len(d.CallsTo(rpc.SendMessage())) != 0 {
		t.Fatal("sweep sent from a stored busy reading")
	}
}

func TestMoltenDirectFailureRestoresItem(t *testing.T) {
	f, d := moltenReady(t)
	it, _, err := f.n.Queue.Enqueue("mol1", "now please", "local", f.n.now())
	if err != nil {
		t.Fatal(err)
	}
	d.On(rpc.SendMessage(), func(rpctest.Call) rpctest.Reply {
		return rpctest.Reply{Code: "internal", Message: "no"}
	})
	_, err = call(t, f.n, "conversation.send", `{"id":"mol1","item_id":"`+it.ID+`"}`)
	if code(err) != protocol.CodeUnavailable {
		t.Fatalf("%v", err)
	}
	items := f.n.Queue.List("mol1")
	if len(items) != 1 || items[0].ID != it.ID || items[0].Text != "now please" {
		t.Fatalf("queue %+v", items)
	}
	if len(d.CallsTo(rpc.SendMessage())) != 1 {
		t.Fatalf("sends %d", len(d.CallsTo(rpc.SendMessage())))
	}
}

// A row queued on Molten carries its host. Send-now on it while the session
// is idle sends that row at once, ahead of the rows before it.
func TestMoltenSendNowIdleSkipsLine(t *testing.T) {
	f, d := moltenReady(t)
	if _, _, err := f.n.Queue.EnqueueFor(hostCursorMolten, "mol1", "first in line", "local", "", "", f.n.now()); err != nil {
		t.Fatal(err)
	}
	it, _, err := f.n.Queue.EnqueueFor(hostCursorMolten, "mol1", "send me now", "local", "", "", f.n.now())
	if err != nil {
		t.Fatal(err)
	}
	d.On(rpc.SendMessage(), func(rpctest.Call) rpctest.Reply { return moltenLanded("turn-1", "turn-1") })
	res, err := call(t, f.n, "conversation.send", `{"id":"mol1","item_id":"`+it.ID+`","now":true}`)
	if err != nil {
		t.Fatal(err)
	}
	if got := res.(map[string]any); got["sent"] != true || got["queued"] != nil {
		t.Fatalf("%v", got)
	}
	calls := d.CallsTo(rpc.SendMessage())
	if len(calls) != 1 {
		t.Fatalf("sends %d", len(calls))
	}
	assertSendShape(t, decodeBody(t, calls[0].Body), "mol1", "send me now")
	if items := f.n.Queue.List("mol1"); len(items) != 1 || items[0].Text != "first in line" {
		t.Fatalf("queue %+v", items)
	}
}

// Send-now while a turn runs stops that turn and sends the row when it ends.
func TestMoltenSendNowStopsRunningTurn(t *testing.T) {
	f, d := moltenReady(t)
	f.n.hq.settle = 20 * time.Millisecond
	s := moltenspec.Spec()
	if _, _, err := f.n.Queue.EnqueueFor(hostCursorMolten, "mol1", "waiting", "local", "", "", f.n.now()); err != nil {
		t.Fatal(err)
	}
	it, _, err := f.n.Queue.EnqueueFor(hostCursorMolten, "mol1", "force it out", "local", "", "", f.n.now())
	if err != nil {
		t.Fatal(err)
	}
	onSessions(d, daemonRow("mol1", s.Enums.SessionRunning, s.List.RunningTurn, "turn-run"))
	f.step()
	d.On(rpc.InterruptTurn(), func(rpctest.Call) rpctest.Reply {
		return rpctest.Reply{Body: map[string]any{"interrupted": true}}
	})
	res, err := call(t, f.n, "conversation.send", `{"id":"mol1","item_id":"`+it.ID+`","now":true}`)
	if err != nil {
		t.Fatal(err)
	}
	got := res.(map[string]any)
	if got["queued"] != true || got["how"] != "stop" || got["position"] != 1 || got["item_id"] != it.ID {
		t.Fatalf("%v", got)
	}
	calls := d.CallsTo(rpc.InterruptTurn())
	if len(calls) != 1 {
		t.Fatalf("interrupts %d", len(calls))
	}
	if body := decodeBody(t, calls[0].Body); body[s.Profile.Interrupt.Turn] != "turn-run" {
		t.Fatalf("interrupt body %#v", body)
	}
	if len(d.CallsTo(rpc.SendMessage())) != 0 {
		t.Fatal("sent into a running turn")
	}
	if items := f.n.Queue.List("mol1"); len(items) != 2 || items[0].ID != it.ID {
		t.Fatalf("queue %+v", items)
	}
	if f.n.held("mol1") {
		t.Fatal("the stop made for send-now held the queue")
	}
	onSessions(d, daemonRow("mol1", s.Enums.SessionIdle, s.List.LastOutcome, s.Enums.OutcomeInterrupted))
	d.On(rpc.SendMessage(), func(rpctest.Call) rpctest.Reply { return moltenLanded("turn-next", "turn-next") })
	f.step()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && len(d.CallsTo(rpc.SendMessage())) == 0 {
		time.Sleep(20 * time.Millisecond)
	}
	sends := d.CallsTo(rpc.SendMessage())
	if len(sends) != 1 {
		t.Fatalf("sends %d held %v", len(sends), f.n.held("mol1"))
	}
	assertSendShape(t, decodeBody(t, sends[0].Body), "mol1", "force it out")
	if items := f.n.Queue.List("mol1"); len(items) != 1 || items[0].Text != "waiting" {
		t.Fatalf("queue %+v", items)
	}
}

// A session busy only with its own queue has no turn to stop: the row goes
// first in line and nothing is interrupted.
func TestMoltenSendNowBehindDaemonQueue(t *testing.T) {
	f, d := moltenReady(t)
	s := moltenspec.Spec()
	if _, _, err := f.n.Queue.EnqueueFor(hostCursorMolten, "mol1", "waiting", "local", "", "", f.n.now()); err != nil {
		t.Fatal(err)
	}
	it, _, err := f.n.Queue.EnqueueFor(hostCursorMolten, "mol1", "next please", "local", "", "", f.n.now())
	if err != nil {
		t.Fatal(err)
	}
	onSessions(d, daemonRow("mol1", s.Enums.SessionIdle, s.List.QueuedTurns, []string{"turnq"}))
	f.step()
	res, err := call(t, f.n, "conversation.send", `{"id":"mol1","item_id":"`+it.ID+`","now":true}`)
	if err != nil {
		t.Fatal(err)
	}
	if got := res.(map[string]any); got["queued"] != true || got["how"] != nil || got["position"] != 1 {
		t.Fatalf("%v", got)
	}
	if len(d.CallsTo(rpc.InterruptTurn())) != 0 || len(d.CallsTo(rpc.SendMessage())) != 0 {
		t.Fatal("interrupted or sent while only the daemon queue waited")
	}
}

func TestMoltenDirectNotFoundDropsTaken(t *testing.T) {
	f, d := moltenReady(t)
	it, _, err := f.n.Queue.Enqueue("mol1", "gone", "local", f.n.now())
	if err != nil {
		t.Fatal(err)
	}
	d.On(rpc.SendMessage(), func(rpctest.Call) rpctest.Reply { return rpctest.Reply{Code: "not_found"} })
	_, err = call(t, f.n, "conversation.send", `{"id":"mol1","item_id":"`+it.ID+`"}`)
	if code(err) != protocol.CodeBadRequest || !strings.Contains(err.Error(), "not_found") {
		t.Fatalf("%v", err)
	}
	if f.n.Queue.Len("mol1") != 0 {
		t.Fatal("a missing session was put back on the queue")
	}
}

func TestMoltenDirectUncertainDropsTaken(t *testing.T) {
	f, d := moltenReady(t)
	it, _, err := f.n.Queue.Enqueue("mol1", "maybe", "local", f.n.now())
	if err != nil {
		t.Fatal(err)
	}
	d.On(rpc.SendMessage(), func(rpctest.Call) rpctest.Reply { return rpctest.Reply{Drop: true} })
	_, err = call(t, f.n, "conversation.send", `{"id":"mol1","item_id":"`+it.ID+`"}`)
	if code(err) != protocol.CodeUnavailable || !strings.Contains(err.Error(), "may have gone out") {
		t.Fatalf("%v", err)
	}
	if f.n.Queue.Len("mol1") != 0 || !f.n.held("mol1") {
		t.Fatalf("len %d held %v", f.n.Queue.Len("mol1"), f.n.held("mol1"))
	}
}

func TestMoltenDropKeepsUnknownOutcome(t *testing.T) {
	f, d := moltenReady(t)
	f.n.hq.settle = 20 * time.Millisecond
	if _, _, err := f.n.Queue.Enqueue("mol1", "wait", "local", f.n.now()); err != nil {
		t.Fatal(err)
	}
	s := moltenspec.Spec()
	onSessions(d, daemonRow("mol1", s.Enums.SessionRunning, s.List.RunningTurn, "turn-run"))
	f.step()
	d.Stop()
	f.step()
	if !f.n.held("mol1") {
		t.Fatal("not held when the daemon left")
	}
	d.Restart()
	onSessions(d, daemonRow("mol1", s.Enums.SessionIdle))
	d.On(rpc.SendMessage(), func(rpctest.Call) rpctest.Reply { return moltenLanded("turn-next", "turn-next") })
	f.step()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if !f.n.held("mol1") || len(d.CallsTo(rpc.SendMessage())) != 0 {
			t.Fatalf("held %v sends %d", f.n.held("mol1"), len(d.CallsTo(rpc.SendMessage())))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestMoltenConfirmRequiresThisTurn(t *testing.T) {
	f, d := moltenReady(t)
	s := moltenspec.Spec()
	var lists atomic.Int32
	idle := daemonRow("mol1", s.Enums.SessionIdle)
	other := daemonRow("mol1", s.Enums.SessionRunning, s.List.RunningTurn, "turn-other", s.List.QueuedTurns, []string{"turn-new"})
	d.On(rpc.ListSessions(), func(rpctest.Call) rpctest.Reply {
		row := idle
		if lists.Add(1) > 1 {
			row = other
		}
		return rpctest.Reply{Body: map[string]any{s.List.Sessions: []map[string]any{row}}}
	})
	d.On(rpc.SendMessage(), func(rpctest.Call) rpctest.Reply { return moltenLanded("turn-new", "turn-other") })
	_, err := call(t, f.n, "conversation.send", `{"id":"mol1","text":"hello molten"}`)
	if code(err) != protocol.CodeUnavailable || !strings.Contains(err.Error(), "unconfirmed") {
		t.Fatalf("%v", err)
	}
	if len(d.CallsTo(rpc.SendMessage())) != 1 || !f.n.held("mol1") {
		t.Fatalf("sends %d held %v", len(d.CallsTo(rpc.SendMessage())), f.n.held("mol1"))
	}
}

func TestMoltenNewChatUsesLiveSurface(t *testing.T) {
	t.Run("live molten", func(t *testing.T) {
		f := moltenFix(t)
		f.write(moltentest.Native("mol1"))
		f.cur.stop()
		f.mainLog(logOpensBuiltin)
		f.step()
		f.cur.run(true)
		f.mainLog(logOpensMolten)
		_, err := call(t, f.n, "conversation.new", `{"prompt":"hi"}`)
		if code(err) != protocol.CodeBadRequest || !strings.Contains(err.Error(), "workspace") {
			t.Fatalf("%v", err)
		}
	})
	t.Run("live glass", func(t *testing.T) {
		f := moltenFix(t)
		f.write(moltentest.Native("mol1"))
		f.cur.run(true)
		f.mainLog(logOpensMolten)
		f.step()
		f.cur.stop()
		f.mainLog(logOpensBuiltin)
		_, err := call(t, f.n, "conversation.new", `{"prompt":"hi"}`)
		if err != nil && strings.Contains(err.Error(), "not available while Molten") {
			t.Fatalf("cached molten blocked a glass window: %v", err)
		}
	})
}

func TestMoltenInterruptDottedTurn(t *testing.T) {
	f, d := moltenReady(t)
	s := moltenspec.Spec()
	onSessions(d, daemonRow("mol1", s.Enums.SessionRunning, s.List.RunningTurn, "t.1:a"))
	f.step()
	d.On(rpc.InterruptTurn(), func(rpctest.Call) rpctest.Reply {
		return rpctest.Reply{Body: map[string]any{"interrupted": true}}
	})
	res, err := call(t, f.n, "cursor.conversation.interrupt", `{"id":"mol1","turn":"t.1:a"}`)
	if err != nil {
		t.Fatal(err)
	}
	if res.(map[string]any)["interrupted"] != true || len(d.CallsTo(rpc.InterruptTurn())) != 1 {
		t.Fatalf("%v calls %d", res, len(d.CallsTo(rpc.InterruptTurn())))
	}
	body := decodeBody(t, d.CallsTo(rpc.InterruptTurn())[0].Body)
	if body[s.Profile.Interrupt.Turn] != "t.1:a" {
		t.Fatalf("interrupt body %#v", body)
	}
}

func TestMoltenUnknownOutcomeAfterLaterTurn(t *testing.T) {
	f, d := moltenReady(t)
	f.n.hq.settle = 20 * time.Millisecond
	if _, _, err := f.n.Queue.Enqueue("mol1", "wait", "local", f.n.now()); err != nil {
		t.Fatal(err)
	}
	s := moltenspec.Spec()
	f.step()
	d.Stop()
	f.step()
	if !f.n.held("mol1") {
		t.Fatal("not held when the daemon left while idle")
	}
	d.Restart()
	onSessions(d, daemonRow("mol1", s.Enums.SessionRunning, s.List.RunningTurn, "turn-later"))
	f.step()
	onSessions(d, daemonRow("mol1", s.Enums.SessionIdle))
	d.On(rpc.SendMessage(), func(rpctest.Call) rpctest.Reply { return moltenLanded("turn-next", "turn-next") })
	f.step()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if !f.n.held("mol1") || len(d.CallsTo(rpc.SendMessage())) != 0 {
			t.Fatalf("held %v sends %d", f.n.held("mol1"), len(d.CallsTo(rpc.SendMessage())))
		}
		time.Sleep(20 * time.Millisecond)
	}
	onSessions(d, daemonRow("mol1", s.Enums.SessionRunning, s.List.RunningTurn, "turn-done"))
	f.step()
	onSessions(d, daemonRow("mol1", s.Enums.SessionIdle, s.List.LastOutcome, s.Enums.OutcomeCompleted))
	f.step()
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && (f.n.held("mol1") || len(d.CallsTo(rpc.SendMessage())) == 0) {
		time.Sleep(20 * time.Millisecond)
	}
	if f.n.held("mol1") || len(d.CallsTo(rpc.SendMessage())) != 1 || f.n.Queue.Len("mol1") != 0 {
		t.Fatalf("held %v sends %d len %d", f.n.held("mol1"), len(d.CallsTo(rpc.SendMessage())), f.n.Queue.Len("mol1"))
	}
}

func TestMoltenFreshKeepsGeneratingEdge(t *testing.T) {
	f, d := moltenReady(t)
	s := moltenspec.Spec()
	onSessions(d, daemonRow("mol1", s.Enums.SessionRunning, s.List.RunningTurn, "turn-run"))
	f.step()
	if _, _, err := f.n.Queue.EnqueueAttached(hostCursorMolten, "mol1", "head", "local", "", "", "", nil, nil, f.n.now()); err != nil {
		t.Fatal(err)
	}
	onSessions(d, daemonRow("mol1", s.Enums.SessionIdle, s.List.LastOutcome, s.Enums.OutcomeInterrupted))
	d.On(rpc.SendMessage(), func(rpctest.Call) rpctest.Reply { return moltenLanded("turn-next", "turn-next") })
	_, err := call(t, f.n, "cursor.conversation.interrupt", `{"id":"mol1","turn":"turn-run"}`)
	if code(err) != protocol.CodeBadRequest || !strings.Contains(err.Error(), "not-running") {
		t.Fatalf("%v", err)
	}
	if f.n.moltenReading(context.Background(), "mol1") != readingBusy {
		t.Fatal("an idle list replaced a generating reading")
	}
	f.n.hostTry("mol1", "sweep", time.Time{})
	if len(d.CallsTo(rpc.SendMessage())) != 0 || f.n.Queue.Len("mol1") != 1 {
		t.Fatalf("sends %d len %d", len(d.CallsTo(rpc.SendMessage())), f.n.Queue.Len("mol1"))
	}
	f.step()
	if !f.n.held("mol1") || len(d.CallsTo(rpc.SendMessage())) != 0 || f.n.Queue.Len("mol1") != 1 {
		t.Fatalf("held %v sends %d len %d", f.n.held("mol1"), len(d.CallsTo(rpc.SendMessage())), f.n.Queue.Len("mol1"))
	}
}

func TestMoltenDirectDecodeDoesNotRestore(t *testing.T) {
	f, d := moltenReady(t)
	it, _, err := f.n.Queue.Enqueue("mol1", "maybe", "local", f.n.now())
	if err != nil {
		t.Fatal(err)
	}
	d.On(rpc.SendMessage(), func(rpctest.Call) rpctest.Reply {
		return rpctest.Reply{ContentType: "text/plain", Body: []byte("nope")}
	})
	_, err = call(t, f.n, "conversation.send", `{"id":"mol1","item_id":"`+it.ID+`"}`)
	if code(err) != protocol.CodeUnavailable || !strings.Contains(err.Error(), "may have gone out") {
		t.Fatalf("%v", err)
	}
	if f.n.Queue.Len("mol1") != 0 || !f.n.held("mol1") || len(d.CallsTo(rpc.SendMessage())) != 1 {
		t.Fatalf("len %d held %v sends %d", f.n.Queue.Len("mol1"), f.n.held("mol1"), len(d.CallsTo(rpc.SendMessage())))
	}
}

func TestMoltenConfirmAwaitingInput(t *testing.T) {
	f, d := moltenReady(t)
	s := moltenspec.Spec()
	var lists atomic.Int32
	idle := daemonRow("mol1", s.Enums.SessionIdle)
	waiting := daemonRow("mol1", s.Enums.SessionAwaitingInput, s.List.RunningTurn, "turn-new")
	d.On(rpc.ListSessions(), func(rpctest.Call) rpctest.Reply {
		row := idle
		if lists.Add(1) > 1 {
			row = waiting
		}
		return rpctest.Reply{Body: map[string]any{s.List.Sessions: []map[string]any{row}}}
	})
	d.On(rpc.SendMessage(), func(rpctest.Call) rpctest.Reply { return moltenLanded("turn-new", "") })
	res, err := call(t, f.n, "conversation.send", `{"id":"mol1","text":"hello molten"}`)
	if err != nil {
		t.Fatal(err)
	}
	if res.(map[string]any)["sent"] != true || len(d.CallsTo(rpc.SendMessage())) != 1 {
		t.Fatalf("%v sends %d", res, len(d.CallsTo(rpc.SendMessage())))
	}
}

func queueCursor(t *testing.T, n *Node, id string) queueView {
	t.Helper()
	res, err := call(t, n, "queue.list", `{"id":"`+id+`","with_cursor":true}`)
	if err != nil {
		t.Fatal(err)
	}
	view, ok := res.(queueView)
	if !ok {
		t.Fatalf("queue.list %#v", res)
	}
	return view
}

// Held turns the daemon has not dispatched are cursor_items, in the list's
// order, and a read does not show them as user bubbles.
func TestMoltenQueueListsHeldTurns(t *testing.T) {
	f, d := moltenReady(t)
	l := moltentest.Layout()
	const extra = "SECRET-HELD-BODY"
	moltentest.PutBlock(t, f.root, "mol1", l, moltentest.HeldKey(l, "z-turn"), moltentest.HeldBlob(l, "held-preview-ok2", extra))
	moltentest.PutBlock(t, f.root, "mol1", l, moltentest.HeldKey(l, "a-turn"), moltentest.HeldBlob(l, "held-preview-ok1", extra))
	moltentest.PutBlock(t, f.root, "mol1", l, moltentest.HeldKey(l, "bad-turn"), []byte("not-a-held-turn "+extra))
	s := moltenspec.Spec()
	onSessions(d, daemonRow("mol1", s.Enums.SessionRunning, s.List.RunningTurn, "turn-run",
		s.List.QueuedTurns, []string{"z-turn", "a-turn", "gone-turn", "bad-turn"}))
	f.step()
	enqueueText(t, f.n, "mol1", "tether-stays")
	logs := &syncBuffer{}
	f.n.log = slog.New(slog.NewJSONHandler(logs, nil))

	view := queueCursor(t, f.n, "mol1")
	if view.CursorItems == nil {
		t.Fatal("cursor_items missing")
	}
	// gone-turn has no record: a daemon wake-up, not a message.
	want := []cursorQueueRow{
		{ID: "z-turn", Preview: "held-preview-ok2"},
		{ID: "a-turn", Preview: "held-preview-ok1"},
		{ID: "bad-turn"},
	}
	got := *view.CursorItems
	if len(got) != len(want) {
		t.Fatalf("cursor_items %+v", got)
	}
	for i := range want {
		if got[i] != want[i] || strings.Contains(got[i].Preview, extra) {
			t.Fatalf("row %d %+v", i, got[i])
		}
	}
	if len(view.Items) != 1 || !strings.Contains(view.Items[0].Preview, "tether-stays") {
		t.Fatalf("tether items %+v", view.Items)
	}
	for _, row := range got {
		if row.ID == view.Items[0].ItemID || strings.Contains(row.Preview, "tether-stays") {
			t.Fatalf("tether item landed in cursor_items %+v", got)
		}
	}
	logText := logs.String()
	if strings.Contains(logText, "held-preview-ok1") || strings.Contains(logText, "held-preview-ok2") || strings.Contains(logText, extra) {
		t.Fatalf("preview text in the log: %s", logText)
	}
	page := readPage(t, f.n, "mol1")
	if text := pageText(page); strings.Contains(text, "held-preview") || strings.Contains(text, extra) {
		t.Fatalf("held turn was a bubble: %s", text)
	}

	for _, action := range []string{"queue.move", "queue.edit", "queue.prioritize"} {
		_, err := call(t, f.n, action, `{"id":"mol1","item_id":"z-turn","position":1,"text":"no"}`)
		if code(err) != protocol.CodeBadRequest || !strings.Contains(err.Error(), "reorder and edit it on the computer") {
			t.Fatalf("%s: %v", action, err)
		}
	}
	if len(d.CallsTo(rpc.CancelQueuedTurn())) != 0 {
		t.Fatal("an edit reached the daemon")
	}
	d.On(rpc.CancelQueuedTurn(), func(rpctest.Call) rpctest.Reply {
		onSessions(d, daemonRow("mol1", s.Enums.SessionRunning, s.List.RunningTurn, "turn-run",
			s.List.QueuedTurns, []string{"a-turn", "gone-turn", "bad-turn"}))
		return rpctest.Reply{Body: map[string]any{}}
	})
	if _, err := call(t, f.n, "queue.cancel", `{"id":"mol1","item_id":"z-turn"}`); err != nil {
		t.Fatal(err)
	}
	calls := d.CallsTo(rpc.CancelQueuedTurn())
	if len(calls) != 1 {
		t.Fatalf("cancels %d", len(calls))
	}
	body := decodeBody(t, calls[0].Body)
	if body[s.Send.Session] != "mol1" || body[s.Send.Turn] != "z-turn" {
		t.Fatalf("cancel body %#v", body)
	}

	glass := queueCursor(t, f.n, "leg1")
	if glass.CursorItems != nil {
		t.Fatalf("a conversation that is not owned gained cursor_items %+v", glass)
	}
}

func TestMoltenQueueHeldTurnSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink")
	}
	f, d := moltenReady(t)
	l := moltentest.Layout()
	const text = "held-preview-ok1"
	moltentest.PutBlock(t, f.root, "mol1", l, moltentest.HeldKey(l, "z-turn"), moltentest.HeldBlob(l, text, "SECRET-HELD-BODY"))
	store := filepath.Join(f.root, "sessions", "mol1", "session.sqlite")
	real := store + ".real"
	if err := os.Rename(store, real); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, store); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(real)
	if err != nil || !strings.Contains(string(raw), text) {
		t.Fatal("the store behind the link has no preview")
	}
	s := moltenspec.Spec()
	onSessions(d, daemonRow("mol1", s.Enums.SessionRunning, s.List.RunningTurn, "turn-run", s.List.QueuedTurns, []string{"z-turn"}))
	f.step()
	view := queueCursor(t, f.n, "mol1")
	if view.CursorItems == nil || len(*view.CursorItems) != 1 || (*view.CursorItems)[0].ID != "z-turn" || (*view.CursorItems)[0].Preview != "" {
		t.Fatalf("cursor_items %+v", view.CursorItems)
	}
	if fi, err := os.Lstat(store); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("store link: %v", err)
	}
}

func TestMoltenReadPendingSend(t *testing.T) {
	var mu sync.Mutex
	at := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	now := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return at
	}
	advance := func(d time.Duration) {
		mu.Lock()
		at = at.Add(d)
		mu.Unlock()
	}
	home := shortHome(t)
	user, setUser := moltenUserData(t)
	n := newMoltenNode(t, home, Options{Now: now}, setUser)
	f := moltenFixtureOf(t, n, home, user)
	d := f.daemon()
	f.cur.run(true)
	f.write(moltentest.Native("mol1"))
	s := moltenspec.Spec()
	onSessions(d, daemonRow("mol1", s.Enums.SessionIdle))
	f.step()
	if readPage(t, f.n, "mol1").Pending {
		t.Fatal("pending before a send")
	}

	sentAt := func() (int64, bool) {
		t.Helper()
		f.n.mx.ctl.mu.Lock()
		defer f.n.mx.ctl.mu.Unlock()
		m, ok := f.n.mx.ctl.sent["mol1"]
		return m.at, ok
	}
	d.On(rpc.SendMessage(), func(rpctest.Call) rpctest.Reply {
		advance(5 * time.Second)
		return moltenLanded("turn-new", "turn-new")
	})
	send := func() int64 {
		t.Helper()
		t0 := now().UnixMilli()
		if _, err := call(t, f.n, "conversation.send", `{"id":"mol1","text":"not-yet-in-the-record"}`); err != nil {
			t.Fatal(err)
		}
		if at, ok := sentAt(); !ok || at != t0 {
			t.Fatalf("mark %d ok %v, t0 %d", at, ok, t0)
		}
		return t0
	}
	rewriteUser := func(text string, at int64) {
		t.Helper()
		if err := os.RemoveAll(filepath.Join(f.root, "sessions", "mol1")); err != nil {
			t.Fatal(err)
		}
		sess := moltentest.Native("mol1")
		sess.Turns[0].User.Text = text
		sess.Turns[0].User.At = at
		f.write(sess)
	}

	t0 := send()
	rewriteUser("at t0", t0)
	if p := readPage(t, f.n, "mol1"); p.Pending || !strings.Contains(pageText(p), "at t0") {
		t.Fatalf("time equal to t0: pending %v %s", p.Pending, pageText(p))
	}
	if _, ok := sentAt(); ok {
		t.Fatal("a landed user time left the record")
	}

	t1 := send()
	rewriteUser("one ms early", t1-1)
	if p := readPage(t, f.n, "mol1"); !p.Pending || !strings.Contains(pageText(p), "one ms early") || strings.Contains(pageText(p), "not-yet-in-the-record") {
		t.Fatalf("t0-1ms: pending %v %s", p.Pending, pageText(p))
	}
	rewriteUser("half a second early", t1-500)
	if p := readPage(t, f.n, "mol1"); !p.Pending || !strings.Contains(pageText(p), "half a second early") {
		t.Fatalf("t0-500ms: pending %v %s", p.Pending, pageText(p))
	}
	onSessions(d, daemonRow("mol1", s.Enums.SessionRunning, s.List.RunningTurn, "turn-new"))
	f.step()
	if p := readPage(t, f.n, "mol1"); !p.Pending || p.RunningTurnID != "turn-new" || !strings.Contains(pageText(p), "half a second early") {
		t.Fatalf("running turn, previous body: pending %v turn %q %s", p.Pending, p.RunningTurnID, pageText(p))
	}
	if at, ok := sentAt(); !ok || at != t1 {
		t.Fatalf("running turn cleared the record: %d ok %v", at, ok)
	}

	res, err := call(t, f.n, "conversation.read", `{"id":"mol1","before_rowid":9007199254740991}`)
	if err != nil {
		t.Fatal(err)
	}
	if old := res.(cursorPage); old.Pending {
		t.Fatalf("before page pending %s", pageText(old))
	}
	res, err = call(t, f.n, "conversation.read", `{"id":"mol1","after_rowid":1}`)
	if err != nil {
		t.Fatal(err)
	}
	if nxt := res.(cursorPage); nxt.Pending {
		t.Fatalf("after page pending %s", pageText(nxt))
	}
	if p := readPage(t, f.n, "mol1"); !p.Pending || !strings.Contains(pageText(p), "half a second early") {
		t.Fatalf("latest page after cursors: pending %v %s", p.Pending, pageText(p))
	}
	if at, ok := sentAt(); !ok || at != t1 {
		t.Fatalf("cursor page cleared the record: %d ok %v", at, ok)
	}

	if err := os.RemoveAll(filepath.Join(f.root, "sessions", "mol1")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(f.root, "projects")); err != nil {
		t.Fatal(err)
	}
	f.write(moltentest.Undecodable("mol1"))
	moltentest.WriteTranscript(t, f.root, "proj", "mol1", [2]string{"user", "from the transcript"})
	tr := readPage(t, f.n, "mol1")
	if tr.Source != "molten" || !tr.Partial || tr.Pending || !strings.Contains(pageText(tr), "from the transcript") {
		t.Fatalf("transcript %+v %s", tr, pageText(tr))
	}
	if at, ok := sentAt(); !ok || at != t1 {
		t.Fatalf("transcript cleared the record: %d ok %v", at, ok)
	}

	if err := os.RemoveAll(filepath.Join(f.root, "sessions", "mol1")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(f.root, "projects")); err != nil {
		t.Fatal(err)
	}
	f.write(moltentest.Undecodable("mol1"))
	f.hist.page = db.Page{Bubbles: []db.Bubble{{Role: "assistant", Text: "no user line"}}}
	none := readPage(t, f.n, "mol1")
	if none.Source != "glass" || !none.Partial || none.Pending || !strings.Contains(pageText(none), "no user line") {
		t.Fatalf("no user line %+v %s", none, pageText(none))
	}
	if at, ok := sentAt(); !ok || at != t1 {
		t.Fatalf("no user line cleared the record: %d ok %v", at, ok)
	}

	rewriteUser("still early", t1-1)
	advance(moltenSentKeep + time.Millisecond)
	if p := readPage(t, f.n, "mol1"); p.Pending || !strings.Contains(pageText(p), "still early") {
		t.Fatalf("after 15 minutes: pending %v %s", p.Pending, pageText(p))
	}
	if _, ok := sentAt(); ok {
		t.Fatal("a record older than 15 minutes stayed")
	}

	onSessions(d, daemonRow("mol1", s.Enums.SessionIdle))
	f.step()
	tA := send()
	tB := send()
	if tA == tB {
		t.Fatalf("two sends share t0 %d", tA)
	}
	f.n.clearMoltenSent("mol1", tA)
	if at, ok := sentAt(); !ok || at != tB {
		t.Fatalf("clearing %d left %d ok %v", tA, at, ok)
	}
	rewriteUser("this send", tB)
	if p := readPage(t, f.n, "mol1"); p.Pending || !strings.Contains(pageText(p), "this send") {
		t.Fatalf("this send: pending %v %s", p.Pending, pageText(p))
	}
	if _, ok := sentAt(); ok {
		t.Fatal("clearing this send left the record")
	}
}

func TestMoltenQueueChangedOnPoll(t *testing.T) {
	f, d := moltenReady(t)
	s := moltenspec.Spec()
	sub := f.n.Hub.Subscribe(16)
	defer sub.Close()
	sub.Watch("mol1", true)
	f.step()
	if ev, ok := takeQueueChanged(sub); ok {
		t.Fatalf("unchanged list sent %s", ev.Data)
	}
	f.n.mx.ctl.mu.Lock()
	opened := f.n.mx.ctl.reader != nil
	f.n.mx.ctl.mu.Unlock()
	if opened {
		t.Fatal("an unchanged poll opened the session library")
	}

	l := moltentest.Layout()
	for _, id := range []string{"z-turn", "a-turn"} {
		moltentest.PutBlock(t, f.root, "mol1", l, moltentest.HeldKey(l, id), moltentest.HeldBlob(l, "held "+id, ""))
	}
	onSessions(d, daemonRow("mol1", s.Enums.SessionIdle, s.List.QueuedTurns, []string{"z-turn", "a-turn"}))
	f.step()
	ev, ok := takeQueueChanged(sub)
	if !ok || !strings.Contains(string(ev.Data), `"z-turn"`) || !strings.Contains(string(ev.Data), `"a-turn"`) || !strings.Contains(string(ev.Data), `"cursor_items"`) {
		t.Fatalf("queue.changed %v %s", ok, ev.Data)
	}
	if _, ok := takeQueueChanged(sub); ok {
		t.Fatal("one change sent two events")
	}
	f.n.mx.ctl.mu.Lock()
	if f.n.mx.ctl.reader != nil {
		_ = f.n.mx.ctl.reader.Close()
		f.n.mx.ctl.reader = nil
	}
	f.n.mx.ctl.mu.Unlock()
	f.step()
	if ev, ok := takeQueueChanged(sub); ok {
		t.Fatalf("same queue sent %s", ev.Data)
	}
	f.n.mx.ctl.mu.Lock()
	opened = f.n.mx.ctl.reader != nil
	f.n.mx.ctl.mu.Unlock()
	if opened {
		t.Fatal("an unchanged poll opened the session library")
	}
}

func takeQueueChanged(sub *Sub) (protocol.Event, bool) {
	for {
		select {
		case ev := <-sub.Events():
			if ev.Type == protocol.EventQueueChanged {
				return ev, true
			}
		default:
			return protocol.Event{}, false
		}
	}
}

func writeQueueSettings(t *testing.T, n *Node, body string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "settings.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	n.cursorSettingsPath = path
}

func steerLanded(turn string) rpctest.Reply {
	s := moltenspec.Spec()
	return rpctest.Reply{Body: map[string]any{
		s.Send.Turn: turn, s.Send.Delivered: s.Profile.Action.Steered, s.Send.Running: turn,
	}}
}

func assertSteerShape(t *testing.T, body map[string]any, conv, text, replace string) {
	t.Helper()
	s := moltenspec.Spec()
	a := s.Profile.Action
	if body[a.Session] != conv || body[a.Delivery] != a.Now {
		t.Fatalf("steer body %#v", body)
	}
	if replace == "" {
		if _, ok := body[a.Replace]; ok {
			t.Fatalf("unexpected replace %#v", body[a.Replace])
		}
	} else if body[a.Replace] != replace {
		t.Fatalf("replace %#v", body[a.Replace])
	}
	act, _ := body[a.Action].(map[string]any)
	if len(act) != 1 {
		t.Fatalf("action %#v", act)
	}
	user, _ := act[a.User].(map[string]any)
	msg, _ := user[a.Message].(map[string]any)
	if text == "" {
		if _, ok := msg[a.Text]; ok {
			t.Fatalf("text %#v", msg[a.Text])
		}
	} else if msg[a.Text] != text {
		t.Fatalf("text %#v", msg[a.Text])
	}
	if msg[a.MessageID] == "" {
		t.Fatal("no message id")
	}
	raw, _ := json.Marshal(body)
	for _, word := range []string{"resumeAction", "cancelAction", "executePlanAction", "injectContextAction", "shellCommandAction"} {
		if strings.Contains(string(raw), word) {
			t.Fatalf("body contains %s", word)
		}
	}
	opts, _ := body[a.Options].(map[string]any)
	if opts[a.OmitFiles] != true || opts[a.HostHooks] != true {
		t.Fatalf("options %#v", opts)
	}
}

func TestMoltenSteerQueuedItem(t *testing.T) {
	f, d := moltenReady(t)
	s := moltenspec.Spec()
	it, _, err := f.n.Queue.EnqueueFor(hostCursorMolten, "mol1", "insert this", "local", "", "", f.n.now())
	if err != nil {
		t.Fatal(err)
	}
	onSessions(d, daemonRow("mol1", s.Enums.SessionRunning, s.List.RunningTurn, "turn-run"))
	f.step()
	d.On(rpc.SendAction(), func(rpctest.Call) rpctest.Reply { return steerLanded("turn-run") })
	res, err := call(t, f.n, "conversation.send", `{"id":"mol1","item_id":"`+it.ID+`","steer":true}`)
	if err != nil {
		t.Fatal(err)
	}
	got := res.(map[string]any)
	if got["how"] != "steer" || got["sent"] != true || got["turn_id"] != "turn-run" {
		t.Fatalf("%v", got)
	}
	calls := d.CallsTo(rpc.SendAction())
	if len(calls) != 1 {
		t.Fatalf("steers %d", len(calls))
	}
	assertSteerShape(t, decodeBody(t, calls[0].Body), "mol1", "insert this", "")
	if len(d.CallsTo(rpc.InterruptTurn())) != 0 || len(d.CallsTo(rpc.SendMessage())) != 0 {
		t.Fatal("steer also stopped or sent")
	}
	if items := f.n.Queue.List("mol1"); len(items) != 0 {
		t.Fatalf("queue %+v", items)
	}
}

func TestMoltenSteerReplacesQueuedTurn(t *testing.T) {
	f, d := moltenReady(t)
	s := moltenspec.Spec()
	onSessions(d, daemonRow("mol1", s.Enums.SessionRunning, s.List.RunningTurn, "turn-run", s.List.QueuedTurns, []string{"z-turn"}))
	f.step()
	d.On(rpc.SendAction(), func(rpctest.Call) rpctest.Reply { return steerLanded("turn-run") })
	res, err := call(t, f.n, "conversation.send", `{"id":"mol1","item_id":"z-turn","steer":true}`)
	if err != nil {
		t.Fatal(err)
	}
	if got := res.(map[string]any); got["how"] != "steer" || got["sent"] != true {
		t.Fatalf("%v", got)
	}
	calls := d.CallsTo(rpc.SendAction())
	if len(calls) != 1 {
		t.Fatalf("steers %d", len(calls))
	}
	assertSteerShape(t, decodeBody(t, calls[0].Body), "mol1", "", "z-turn")
}

func TestMoltenSteerUnknownTurnRefused(t *testing.T) {
	f, d := moltenReady(t)
	s := moltenspec.Spec()
	onSessions(d, daemonRow("mol1", s.Enums.SessionRunning, s.List.RunningTurn, "turn-run", s.List.QueuedTurns, []string{"z-turn"}))
	f.step()
	d.On(rpc.SendAction(), func(rpctest.Call) rpctest.Reply { return steerLanded("turn-run") })
	_, err := call(t, f.n, "conversation.send", `{"id":"mol1","item_id":"no-such-turn","steer":true}`)
	if code(err) != protocol.CodeBadRequest {
		t.Fatalf("%v", err)
	}
	if len(d.CallsTo(rpc.SendAction())) != 0 {
		t.Fatal("an unknown turn was sent")
	}
}

func TestMoltenSteerFallsBackWhenRefused(t *testing.T) {
	f, d := moltenReady(t)
	s := moltenspec.Spec()
	it, _, err := f.n.Queue.EnqueueFor(hostCursorMolten, "mol1", "could not steer", "local", "", "", f.n.now())
	if err != nil {
		t.Fatal(err)
	}
	onSessions(d, daemonRow("mol1", s.Enums.SessionRunning, s.List.RunningTurn, "turn-run"))
	f.step()
	d.On(rpc.SendAction(), func(rpctest.Call) rpctest.Reply {
		return rpctest.Reply{Code: "failed_precondition", Message: "no"}
	})
	d.On(rpc.InterruptTurn(), func(rpctest.Call) rpctest.Reply {
		return rpctest.Reply{Body: map[string]any{"interrupted": true}}
	})
	res, err := call(t, f.n, "conversation.send", `{"id":"mol1","item_id":"`+it.ID+`","steer":true}`)
	if err != nil {
		t.Fatal(err)
	}
	got := res.(map[string]any)
	if got["how"] != "stop" || got["fallback"] != "steer" || got["queued"] != true || got["item_id"] != it.ID {
		t.Fatalf("%v", got)
	}
	if len(d.CallsTo(rpc.SendAction())) != 1 || len(d.CallsTo(rpc.InterruptTurn())) != 1 {
		t.Fatalf("steer %d interrupt %d", len(d.CallsTo(rpc.SendAction())), len(d.CallsTo(rpc.InterruptTurn())))
	}
	if items := f.n.Queue.List("mol1"); len(items) != 1 || items[0].ID != it.ID {
		t.Fatalf("queue %+v", items)
	}
}

func TestMoltenComposerFollowsQueueSetting(t *testing.T) {
	s := moltenspec.Spec()
	t.Run("steer", func(t *testing.T) {
		f, d := moltenReady(t)
		writeQueueSettings(t, f.n, `{"cursor.composer.queueMessageDefaultBehavior":"steer"}`)
		onSessions(d, daemonRow("mol1", s.Enums.SessionRunning, s.List.RunningTurn, "turn-run"))
		f.step()
		d.On(rpc.SendAction(), func(rpctest.Call) rpctest.Reply { return steerLanded("turn-run") })
		res, err := call(t, f.n, "conversation.send", `{"id":"mol1","text":"insert from the composer"}`)
		if err != nil {
			t.Fatal(err)
		}
		if got := res.(map[string]any); got["how"] != "steer" || got["sent"] != true {
			t.Fatalf("%v", got)
		}
		calls := d.CallsTo(rpc.SendAction())
		if len(calls) != 1 {
			t.Fatalf("steers %d", len(calls))
		}
		assertSteerShape(t, decodeBody(t, calls[0].Body), "mol1", "insert from the composer", "")
		if len(f.n.Queue.List("mol1")) != 0 || len(d.CallsTo(rpc.InterruptTurn())) != 0 {
			t.Fatal("composer steer queued or stopped")
		}
	})
	t.Run("stop-and-send", func(t *testing.T) {
		f, d := moltenReady(t)
		writeQueueSettings(t, f.n, `{"cursor.composer.queueMessageDefaultBehavior":"stop-and-send"}`)
		onSessions(d, daemonRow("mol1", s.Enums.SessionRunning, s.List.RunningTurn, "turn-run"))
		f.step()
		d.On(rpc.InterruptTurn(), func(rpctest.Call) rpctest.Reply {
			return rpctest.Reply{Body: map[string]any{"interrupted": true}}
		})
		res, err := call(t, f.n, "conversation.send", `{"id":"mol1","text":"stop then this"}`)
		if err != nil {
			t.Fatal(err)
		}
		got := res.(map[string]any)
		if got["how"] != "stop" || got["queued"] != true || got["position"] != float64(1) && got["position"] != 1 {
			t.Fatalf("%v", got)
		}
		if len(d.CallsTo(rpc.InterruptTurn())) != 1 || len(d.CallsTo(rpc.SendAction())) != 0 {
			t.Fatal("stop-and-send did not stop, or it steered")
		}
		items := f.n.Queue.List("mol1")
		if len(items) != 1 || items[0].Text != "stop then this" {
			t.Fatalf("queue %+v", items)
		}
	})
	t.Run("send means queue", func(t *testing.T) {
		f, d := moltenReady(t)
		writeQueueSettings(t, f.n, `{"cursor.composer.queueMessageDefaultBehavior":"send"}`)
		onSessions(d, daemonRow("mol1", s.Enums.SessionRunning, s.List.RunningTurn, "turn-run"))
		f.step()
		res, err := call(t, f.n, "conversation.send", `{"id":"mol1","text":"just queue"}`)
		if err != nil {
			t.Fatal(err)
		}
		if got := res.(map[string]any); got["queued"] != true || got["how"] != nil {
			t.Fatalf("%v", got)
		}
		if len(d.CallsTo(rpc.SendAction())) != 0 || len(d.CallsTo(rpc.InterruptTurn())) != 0 {
			t.Fatal("send setting steered or stopped")
		}
	})
	t.Run("steer refused queues", func(t *testing.T) {
		f, d := moltenReady(t)
		writeQueueSettings(t, f.n, `{"cursor.composer.queueMessageDefaultBehavior":"steer"}`)
		onSessions(d, daemonRow("mol1", s.Enums.SessionRunning, s.List.RunningTurn, "turn-run"))
		f.step()
		d.On(rpc.SendAction(), func(rpctest.Call) rpctest.Reply {
			return rpctest.Reply{Code: "failed_precondition"}
		})
		res, err := call(t, f.n, "conversation.send", `{"id":"mol1","text":"could not insert"}`)
		if err != nil {
			t.Fatal(err)
		}
		got := res.(map[string]any)
		if got["queued"] != true || got["fallback"] != "steer" || got["how"] != "queue" {
			t.Fatalf("%v", got)
		}
		if len(d.CallsTo(rpc.InterruptTurn())) != 0 {
			t.Fatal("composer steer fell back to a stop")
		}
		if items := f.n.Queue.List("mol1"); len(items) != 1 || items[0].Text != "could not insert" {
			t.Fatalf("queue %+v", items)
		}
	})
}

// moltenRemote is a paired phone on f.n. extra grants are added; interrupt
// is not among the defaults.
func moltenRemote(t *testing.T, n *Node, extra ...capability.Action) (*client, *identity.Identity) {
	t.Helper()
	srv := httptest.NewServer(n.rem)
	t.Cleanup(srv.Close)
	phone := pairDevice(t, n, srv)
	if len(extra) > 0 {
		if _, err := n.rem.roster.SetGrants(phone.ID(), extra, nil); err != nil {
			t.Fatal(err)
		}
	}
	return dialRemote(t, srv), phone
}

func assertNoSteerCall(t *testing.T, d *rpctest.Daemon) {
	t.Helper()
	if len(d.CallsTo(rpc.SendAction())) != 0 || len(d.CallsTo(rpc.InterruptTurn())) != 0 {
		t.Fatalf("steer %d interrupt %d", len(d.CallsTo(rpc.SendAction())), len(d.CallsTo(rpc.InterruptTurn())))
	}
}

func TestMoltenSteerNeedsInterruptGrant(t *testing.T) {
	s := moltenspec.Spec()
	streaming := func(d *rpctest.Daemon, f *moltenFixture) {
		t.Helper()
		onSessions(d, daemonRow("mol1", s.Enums.SessionRunning, s.List.RunningTurn, "turn-run"))
		f.step()
	}
	t.Run("queued row", func(t *testing.T) {
		f, d := moltenReady(t)
		it, _, err := f.n.Queue.EnqueueFor(hostCursorMolten, "mol1", "queued line", "local", "", "", f.n.now())
		if err != nil {
			t.Fatal(err)
		}
		streaming(d, f)
		d.On(rpc.SendAction(), func(rpctest.Call) rpctest.Reply { return steerLanded("turn-run") })
		d.On(rpc.InterruptTurn(), func(rpctest.Call) rpctest.Reply {
			return rpctest.Reply{Body: map[string]any{"interrupted": true}}
		})
		cl, phone := moltenRemote(t, f.n)
		res := cl.do(signed(f.n, phone, "conversation.send", `{"id":"mol1","item_id":"`+it.ID+`","steer":true}`))
		if res.OK || res.Error == nil || res.Error.Code != protocol.CodeUnauthorized || !strings.Contains(res.Error.Message, "cannot stop a running turn") {
			t.Fatalf("%+v", res)
		}
		assertNoSteerCall(t, d)
		if items := f.n.Queue.List("mol1"); len(items) != 1 || items[0].ID != it.ID {
			t.Fatalf("queue %+v", items)
		}
	})
	t.Run("composer", func(t *testing.T) {
		f, d := moltenReady(t)
		writeQueueSettings(t, f.n, `{"cursor.composer.queueMessageDefaultBehavior":"steer"}`)
		streaming(d, f)
		d.On(rpc.SendAction(), func(rpctest.Call) rpctest.Reply { return steerLanded("turn-run") })
		cl, phone := moltenRemote(t, f.n)
		res := cl.do(signed(f.n, phone, "conversation.send", `{"id":"mol1","text":"from the phone"}`))
		if !res.OK {
			t.Fatalf("%+v", res)
		}
		var got map[string]any
		if json.Unmarshal(res.Result, &got) != nil || got["queued"] != true {
			t.Fatalf("%s", res.Result)
		}
		assertNoSteerCall(t, d)
		if items := f.n.Queue.List("mol1"); len(items) != 1 || items[0].Text != "from the phone" {
			t.Fatalf("queue %+v", items)
		}
	})
	t.Run("daemon queued turn", func(t *testing.T) {
		f, d := moltenReady(t)
		onSessions(d, daemonRow("mol1", s.Enums.SessionRunning, s.List.RunningTurn, "turn-run", s.List.QueuedTurns, []string{"z-turn"}))
		f.step()
		d.On(rpc.SendAction(), func(rpctest.Call) rpctest.Reply {
			return rpctest.Reply{Code: "failed_precondition", Message: "no"}
		})
		d.On(rpc.InterruptTurn(), func(rpctest.Call) rpctest.Reply {
			return rpctest.Reply{Body: map[string]any{"interrupted": true}}
		})
		cl, phone := moltenRemote(t, f.n)
		res := cl.do(signed(f.n, phone, "conversation.send", `{"id":"mol1","item_id":"z-turn","steer":true}`))
		if res.OK || res.Error == nil || res.Error.Code != protocol.CodeUnauthorized || !strings.Contains(res.Error.Message, "cannot stop a running turn") {
			t.Fatalf("%+v", res)
		}
		assertNoSteerCall(t, d)
	})
}

func TestMoltenSteerGuestOnlyQueues(t *testing.T) {
	f, d := moltenReady(t)
	writeQueueSettings(t, f.n, `{"cursor.composer.queueMessageDefaultBehavior":"steer"}`)
	s := moltenspec.Spec()
	onSessions(d, daemonRow("mol1", s.Enums.SessionRunning, s.List.RunningTurn, "turn-run"))
	f.step()
	d.On(rpc.SendAction(), func(rpctest.Call) rpctest.Reply { return steerLanded("turn-run") })
	stubShareRelay(f.n)
	sh := createShare(t, f.n, `{"host":"cursor","conversation":"mol1","history":"all","mode":"send"}`)
	res, err := f.n.Do(context.Background(), guestCaller(sh.ID), "share.send", json.RawMessage(`{"text":"from the guest"}`))
	if err != nil {
		t.Fatal(err)
	}
	got := res.(map[string]any)
	if got["queued"] != true || got["sent"] == true || got["how"] == "steer" || got["how"] == "stop" {
		t.Fatalf("%#v", got)
	}
	assertNoSteerCall(t, d)
	items := f.n.Queue.List("mol1")
	if len(items) != 1 || items[0].Text != "from the guest" || items[0].Share != sh.ID {
		t.Fatalf("%+v", items)
	}
}

func TestMoltenSteerWithGrantStillSteers(t *testing.T) {
	s := moltenspec.Spec()
	t.Run("composer", func(t *testing.T) {
		f, d := moltenReady(t)
		writeQueueSettings(t, f.n, `{"cursor.composer.queueMessageDefaultBehavior":"steer"}`)
		onSessions(d, daemonRow("mol1", s.Enums.SessionRunning, s.List.RunningTurn, "turn-run"))
		f.step()
		d.On(rpc.SendAction(), func(rpctest.Call) rpctest.Reply { return steerLanded("turn-run") })
		cl, phone := moltenRemote(t, f.n, capability.CursorInterrupt)
		res := cl.do(signed(f.n, phone, "conversation.send", `{"id":"mol1","text":"insert from the phone"}`))
		if !res.OK {
			t.Fatalf("%+v", res)
		}
		var got map[string]any
		if json.Unmarshal(res.Result, &got) != nil || got["how"] != "steer" || got["sent"] != true {
			t.Fatalf("%s", res.Result)
		}
		if len(d.CallsTo(rpc.SendAction())) != 1 || len(d.CallsTo(rpc.InterruptTurn())) != 0 {
			t.Fatal("grant did not steer")
		}
		if len(f.n.Queue.List("mol1")) != 0 {
			t.Fatal("steered text was also queued")
		}
	})
	t.Run("queued row", func(t *testing.T) {
		f, d := moltenReady(t)
		it, _, err := f.n.Queue.EnqueueFor(hostCursorMolten, "mol1", "insert this", "local", "", "", f.n.now())
		if err != nil {
			t.Fatal(err)
		}
		onSessions(d, daemonRow("mol1", s.Enums.SessionRunning, s.List.RunningTurn, "turn-run"))
		f.step()
		d.On(rpc.SendAction(), func(rpctest.Call) rpctest.Reply { return steerLanded("turn-run") })
		cl, phone := moltenRemote(t, f.n, capability.CursorInterrupt)
		res := cl.do(signed(f.n, phone, "conversation.send", `{"id":"mol1","item_id":"`+it.ID+`","steer":true}`))
		if !res.OK {
			t.Fatalf("%+v", res)
		}
		var got map[string]any
		if json.Unmarshal(res.Result, &got) != nil || got["how"] != "steer" || got["sent"] != true {
			t.Fatalf("%s", res.Result)
		}
		if len(d.CallsTo(rpc.SendAction())) != 1 || len(d.CallsTo(rpc.InterruptTurn())) != 0 {
			t.Fatal("grant did not steer the row")
		}
	})
	t.Run("daemon queued turn", func(t *testing.T) {
		f, d := moltenReady(t)
		onSessions(d, daemonRow("mol1", s.Enums.SessionRunning, s.List.RunningTurn, "turn-run", s.List.QueuedTurns, []string{"z-turn"}))
		f.step()
		d.On(rpc.SendAction(), func(rpctest.Call) rpctest.Reply { return steerLanded("turn-run") })
		cl, phone := moltenRemote(t, f.n, capability.CursorInterrupt)
		res := cl.do(signed(f.n, phone, "conversation.send", `{"id":"mol1","item_id":"z-turn","steer":true}`))
		if !res.OK {
			t.Fatalf("%+v", res)
		}
		var got map[string]any
		if json.Unmarshal(res.Result, &got) != nil || got["how"] != "steer" || got["sent"] != true {
			t.Fatalf("%s", res.Result)
		}
		calls := d.CallsTo(rpc.SendAction())
		if len(calls) != 1 || len(d.CallsTo(rpc.InterruptTurn())) != 0 {
			t.Fatal("grant did not steer the daemon turn")
		}
		assertSteerShape(t, decodeBody(t, calls[0].Body), "mol1", "", "z-turn")
	})
}

func TestMoltenComposerSteerHeldReportsStop(t *testing.T) {
	f, d := moltenReady(t)
	writeQueueSettings(t, f.n, `{"cursor.composer.queueMessageDefaultBehavior":"steer"}`)
	s := moltenspec.Spec()
	onSessions(d, daemonRow("mol1", s.Enums.SessionRunning, s.List.RunningTurn, "turn-run"))
	f.step()
	d.On(rpc.SendAction(), func(rpctest.Call) rpctest.Reply {
		return rpctest.Reply{Body: map[string]any{
			s.Send.Turn: "turn-run", s.Send.Delivered: "AGENT_HOST_SEND_DELIVERY_INTERRUPTED",
		}}
	})
	res, err := call(t, f.n, "conversation.send", `{"id":"mol1","text":"this stopped the turn"}`)
	if err != nil {
		t.Fatal(err)
	}
	got := res.(map[string]any)
	if got["how"] != "stop" || got["queued"] == true || got["fallback"] != "steer" || got["sent"] != true {
		t.Fatalf("%v", got)
	}
	if len(f.n.Queue.List("mol1")) != 0 {
		t.Fatal("the interrupted steer was put on the tether queue")
	}
	f.n.hq.mu.Lock()
	mark := f.n.hq.stopMarks["mol1"]
	f.n.hq.mu.Unlock()
	if mark != stopSent {
		t.Fatalf("stop mark %v", mark)
	}
	f.n.moltenMem.mu.Lock()
	defer f.n.moltenMem.mu.Unlock()
	found := false
	for _, st := range f.n.moltenMem.rec.Stops {
		if st.Conversation == "mol1" && st.Turn == "turn-run" && st.Reason == "interrupted" {
			found = true
		}
	}
	if !found {
		t.Fatalf("stops %+v", f.n.moltenMem.rec.Stops)
	}
}
