package node

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/capability"
	moltenspec "github.com/Miks221/tether-public/internal/cursor/adapters/v3_32_24/molten"
	"github.com/Miks221/tether-public/internal/cursor/molten/rpc"
	"github.com/Miks221/tether-public/internal/cursor/molten/rpc/rpctest"
)

// listedFace is queue.list with Cursor's rows, which is what the page asks.
func listedFace(t *testing.T, n *Node, conv string) queueView {
	t.Helper()
	raw, err := call(t, n, "queue.list", `{"id":"`+conv+`","with_cursor":true}`)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	var v queueView
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatalf("queue.list: %v %s", err, b)
	}
	return v
}

// TestMoltenFailedHoldThenAskWaits is the phone's timeline: a failed end
// holds and does not send; a later completed end lets that hold go; a
// question that stays up keeps the head waiting; answering it delivers.
func TestMoltenFailedHoldThenAskWaits(t *testing.T) {
	f, d := moltenReady(t)
	f.n.hq.settle = 200 * time.Millisecond
	s := moltenspec.Spec()
	d.On(rpc.SendMessage(), func(rpctest.Call) rpctest.Reply { return moltenLanded("turn-out", "turn-out") })
	if _, _, err := f.n.Queue.EnqueueAttached(hostCursorMolten, "mol1", "check the phone", "local", "", "", "", nil, nil, f.n.now()); err != nil {
		t.Fatal(err)
	}
	onSessions(d, daemonRow("mol1", s.Enums.SessionRunning, s.List.RunningTurn, "turn-fail"))
	f.step()
	onSessions(d, daemonRow("mol1", s.Enums.SessionIdle, s.List.LastOutcome, s.Enums.OutcomeFailed))
	f.step()
	if !f.n.held("mol1") || len(d.CallsTo(rpc.SendMessage())) != 0 || f.n.Queue.Len("mol1") != 1 {
		t.Fatalf("after failed: held %v sends %d len %d", f.n.held("mol1"), len(d.CallsTo(rpc.SendMessage())), f.n.Queue.Len("mol1"))
	}
	face := listedFace(t, f.n, "mol1")
	if face.State == nil || face.State.Held != "failed" || face.State.Waiting != "" || face.State.Since <= 0 {
		t.Fatalf("failed face %+v", face.State)
	}
	bare, err := call(t, f.n, "queue.list", `{"id":"mol1"}`)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := bare.([]queueEntry); !ok {
		t.Fatalf("queue.list without with_cursor is %T", bare)
	}

	onSessions(d, daemonRow("mol1", s.Enums.SessionRunning, s.List.RunningTurn, "turn-ok"))
	f.step()
	f.n.mu.Lock()
	heldAt := f.n.holds["mol1"].stopAt
	f.n.mu.Unlock()
	f.n.hq.turnBegan("mol1", heldAt.Add(time.Millisecond))
	onSessions(d, daemonRow("mol1", s.Enums.SessionIdle, s.List.LastOutcome, s.Enums.OutcomeCompleted))
	f.step()
	if f.n.held("mol1") {
		t.Fatal("a completed end did not let the earlier hold go")
	}
	if got := listedFace(t, f.n, "mol1"); got.State != nil && got.State.Held != "" {
		t.Fatalf("released face %+v", got.State)
	}

	onSessions(d, daemonRow("mol1", s.Enums.SessionAwaitingInput, s.List.RunningTurn, "turn-ask"))
	f.step()
	time.Sleep(f.n.hq.settle + 150*time.Millisecond)
	if n := len(d.CallsTo(rpc.SendMessage())); n != 0 || f.n.Queue.Len("mol1") != 1 || f.n.held("mol1") {
		t.Fatalf("while asking: sends %d len %d held %v", n, f.n.Queue.Len("mol1"), f.n.held("mol1"))
	}
	ask := listedFace(t, f.n, "mol1")
	if ask.State == nil || ask.State.Waiting != "ask" || ask.State.Held != "" || ask.State.Since <= 0 {
		t.Fatalf("ask face %+v", ask.State)
	}

	onSessions(d, daemonRow("mol1", s.Enums.SessionIdle, s.List.LastOutcome, s.Enums.OutcomeCompleted))
	f.step()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && len(d.CallsTo(rpc.SendMessage())) == 0 {
		time.Sleep(20 * time.Millisecond)
	}
	if len(d.CallsTo(rpc.SendMessage())) != 1 || f.n.Queue.Len("mol1") != 0 {
		t.Fatalf("after the answer: sends %d len %d", len(d.CallsTo(rpc.SendMessage())), f.n.Queue.Len("mol1"))
	}
}

func TestQueueResumeAfterFailed(t *testing.T) {
	f, d := moltenReady(t)
	f.n.hq.settle = 20 * time.Millisecond
	s := moltenspec.Spec()
	d.On(rpc.SendMessage(), func(rpctest.Call) rpctest.Reply { return moltenLanded("turn-go", "turn-go") })
	if _, _, err := f.n.Queue.EnqueueAttached(hostCursorMolten, "mol1", "send it", "local", "", "", "", nil, nil, f.n.now()); err != nil {
		t.Fatal(err)
	}
	onSessions(d, daemonRow("mol1", s.Enums.SessionRunning, s.List.RunningTurn, "turn-fail"))
	f.step()
	onSessions(d, daemonRow("mol1", s.Enums.SessionIdle, s.List.LastOutcome, s.Enums.OutcomeFailed))
	f.step()
	if !f.n.held("mol1") {
		t.Fatal("not held")
	}
	res, err := call(t, f.n, "queue.resume", `{"id":"mol1","with_cursor":true}`)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(res)
	var replied queueView
	if err := json.Unmarshal(b, &replied); err != nil {
		t.Fatal(err)
	}
	if replied.State != nil && replied.State.Held == "failed" {
		t.Fatalf("resume left the hold %+v", replied.State)
	}
	if f.n.held("mol1") {
		t.Fatal("resume did not release")
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && len(d.CallsTo(rpc.SendMessage())) == 0 {
		time.Sleep(20 * time.Millisecond)
	}
	if len(d.CallsTo(rpc.SendMessage())) != 1 {
		t.Fatalf("sends %d", len(d.CallsTo(rpc.SendMessage())))
	}
}

func TestStuckEndingBecomesVisibleHold(t *testing.T) {
	n, _ := newTestNode(t)
	if _, _, err := n.Queue.EnqueueAttached(hostCursorMolten, "mol1", "waiting", "local", "", "", "", nil, nil, n.now()); err != nil {
		t.Fatal(err)
	}
	n.hq.endSeen("mol1")
	n.unstickEnding("mol1")
	if !n.hq.judging("mol1") || n.held("mol1") {
		t.Fatal("a fresh end was turned into a hold")
	}
	n.hq.mu.Lock()
	n.hq.ending["mol1"].at = time.Now().Add(-3 * time.Minute)
	n.hq.mu.Unlock()
	n.unstickEnding("mol1")
	if n.hq.judging("mol1") || !n.held("mol1") {
		t.Fatal("a stuck end stayed silent")
	}
	face := listedFace(t, n, "mol1")
	if face.State == nil || face.State.Held != "uncertain" || face.State.Since <= 0 {
		t.Fatalf("face %+v", face.State)
	}
}

func TestQueueHoldNudgeOnce(t *testing.T) {
	f, d := moltenReady(t)
	inbox := newPushInbox(t)
	phone := pairConfirmDevice(t, f.n, capability.DefaultSet())
	pushTo(t, f.n, inbox, inbox.sub(phone.Device, "/p"))
	s := moltenspec.Spec()
	if _, _, err := f.n.Queue.EnqueueAttached(hostCursorMolten, "mol1", "still queued", "local", "", "", "", nil, nil, f.n.now()); err != nil {
		t.Fatal(err)
	}
	onSessions(d, daemonRow("mol1", s.Enums.SessionRunning, s.List.RunningTurn, "t1"))
	f.step()
	onSessions(d, daemonRow("mol1", s.Enums.SessionIdle, s.List.LastOutcome, s.Enums.OutcomeFailed))
	f.step()
	first := inbox.waitPushes(t, 1)
	if first[0].msg.Type != "error" || first[0].msg.Reason != "" || first[0].msg.Conv != "mol1" {
		t.Fatalf("immediate %+v", first[0].msg)
	}
	f.n.mu.Lock()
	h := f.n.holds["mol1"]
	h.since = f.n.now().Add(-3 * time.Minute)
	f.n.holds["mol1"] = h
	f.n.mu.Unlock()
	f.n.nudgeQueue("mol1")
	f.n.nudgeQueue("mol1")
	got := inbox.waitPushes(t, 2)
	nFailed := 0
	for _, g := range got {
		if g.msg.Reason == "failed" {
			nFailed++
			if g.msg.Type != "error" || !strings.HasPrefix(g.msg.Conv, "mol1") {
				t.Fatalf("nudge %+v", g.msg)
			}
		}
	}
	if nFailed != 1 {
		t.Fatalf("nudges %d\n%s", nFailed, inbox.summary())
	}
}
