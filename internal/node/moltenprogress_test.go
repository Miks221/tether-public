package node

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	moltenspec "github.com/Miks221/tether-public/internal/cursor/adapters/v3_32_24/molten"
	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/cursor/molten/rpc"
	"github.com/Miks221/tether-public/internal/cursor/molten/rpc/rpctest"
	"github.com/Miks221/tether-public/internal/protocol"
)

func TestDesktopActivityAdmission(t *testing.T) {
	f, d := moltenReady(t)
	n := f.n
	n.cfg.Cursor.MoltenDesktopActivity = true
	s := moltenspec.Spec()
	for _, row := range []map[string]any{
		daemonRow("mol1", s.Enums.SessionRunning, s.List.RunningTurn, "busy"),
		daemonRow("mol1", s.Enums.SessionAwaitingInput, s.List.RunningTurn, "ask"),
		daemonRow("mol1", s.Enums.SessionIdle, s.List.QueuedTurns, []string{"next"}),
		daemonRow("other", s.Enums.SessionIdle),
	} {
		onSessions(d, row)
		hook(t, n, "beforeSubmitPrompt", `{"conversation_id":"mol1","generation_id":"test"}`)
	}
	if len(d.CallsTo(rpc.AttachSession())) != 0 || len(d.CallsTo(rpc.SendMessage())) != 0 || n.Generating("mol1") {
		t.Fatal("observer acted on a missing, busy, queued or waiting session")
	}
}

func TestDesktopActivityLiveOnly(t *testing.T) {
	f, d := moltenReady(t)
	s := moltenspec.Spec()
	n := f.n
	watched := n.Hub.Subscribe(64)
	defer watched.Close()
	watched.Watch("mol1", true)
	page, err := n.moltenReader().Read(n.ctx, "mol1", db.ReadOptions{Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	wantDraft, _ := moltenAssistant(page.Bubbles)
	if wantDraft == "" {
		t.Fatal("fixture needs an assistant draft")
	}
	const payload = `{"conversation_id":"mol1","generation_id":"desk1","prompt":"PRIVATE"}`
	submit := func() { hook(t, n, "beforeSubmitPrompt", payload) }
	submit()
	if len(d.CallsTo(rpc.AttachSession())) != 0 {
		t.Fatal("opt-in required")
	}
	n.cfg.Cursor.MoltenDesktopActivity = true
	d.On(rpc.AttachSession(), func(rpctest.Call) rpctest.Reply {
		return rpctest.Reply{Hold: true, Frames: []any{
			json.RawMessage(`{"turnSettled":{"turnId":"previous"}}`),
			json.RawMessage(`{"turnStarted":{"turnId":"live"}}`),
			json.RawMessage(`{"interactionUpdate":{"thinkingDelta":{"text":"PRIVATE"}}}`),
		}}
	})
	submit()
	submit()
	defer n.dropMoltenFollow("mol1")
	n.moltenFollowStreams(n.ctx)
	for _, e := range n.Events.Recent("mol1", 0) {
		if strings.Contains(string(e.Data), `"type":"cursor_molten"`) || strings.Contains(string(e.Data), "PRIVATE") {
			t.Fatal("phase reader published a draft or private data")
		}
	}
	if a := n.activityOf(hostCursor, "mol1"); a != nil {
		t.Fatal("unconfirmed phase", a)
	}
	onSessions(d, daemonRow("mol1", s.Enums.SessionRunning, s.List.RunningTurn, "live"))
	f.step()
	waitFor(t, underLoad, func() bool { return sameActivity(n.activityOf(hostCursor, "mol1"), &activityThinking) })
	// The store still owns the draft. Inspect the synchronous event ring
	// rather than racing a subscriber goroutine against the poll above.
	drafts := 0
	for _, e := range n.Events.Recent("mol1", 0) {
		if strings.Contains(string(e.Data), "PRIVATE") {
			t.Fatal("desktop activity leaked private data")
		}
		if e.Type != protocol.EventConversation {
			continue
		}
		event := decodeBody(t, e.Data)
		if reply, ok := event["reply"]; event["type"] == "cursor_molten" && ok {
			if reply != wantDraft {
				t.Fatal("phase-only reader overwrote the store draft")
			}
			drafts++
		}
	}
	if drafts != 1 {
		t.Fatalf("got %d drafts, want one from the session store", drafts)
	}
	submit()
	hook(t, n, "afterAgentThought", `{"conversation_id":"mol1","generation_id":"desk1"}`)
	if !sameActivity(n.activityOf(hostCursor, "mol1"), &activityThinking) {
		t.Fatal("hook overrode live stream")
	}
	if len(d.CallsTo(rpc.AttachSession())) != 1 || len(d.CallsTo(rpc.SendMessage())) != 0 || n.moltenHasFollow("mol1") {
		t.Fatal("duplicate reader, draft ownership or send")
	}
	onSessions(d, daemonRow("mol1", s.Enums.SessionIdle, s.List.LastOutcome, s.Enums.OutcomeCompleted))
	f.step()
	c := &n.mx.ctl
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.follows["mol1"] != nil {
		t.Fatal("reader leaked")
	}
}

func TestMoltenProgressFromFollow(t *testing.T) {
	f, d := moltenReady(t)
	s := moltenspec.Spec()
	const id = "mol1"
	log := collect(t, f.n, id)
	d.On(rpc.AttachSession(), func(c rpctest.Call) rpctest.Reply {
		if !strings.Contains(string(c.Body), "lastEventId") {
			return rpctest.Reply{Frames: []any{json.RawMessage(`{"eventId":"5","turnSettled":{}}`)}}
		}
		return rpctest.Reply{Hold: true, Frames: []any{
			json.RawMessage(`{"turnStarted":{"turnId":"t1"}}`),
			json.RawMessage(`{"interactionUpdate":{"thinkingDelta":{"text":"PRIVATE"}}}`),
			json.RawMessage(`{"interactionUpdate":{"toolCallStarted":{"callId":"c1","toolCall":{"shellToolCall":{"args":{"description":"run tests","command":"PRIVATE"}}}}}}`),
			json.RawMessage(`{"interactionUpdate":{"toolCallCompleted":{"callId":"c1","toolCall":{"shellToolCall":{"result":"PRIVATE"}}}}}`),
			json.RawMessage(`{"interactionUpdate":{"toolCallStarted":{"callId":"c2","toolCall":{"awaitToolCall":{"args":{"taskId":"123","blockUntilMs":240000,"regex":"PRIVATE"}}}}}}`),
			json.RawMessage(`{"interactionUpdate":{"textDelta":{"text":"new "}}}`),
			json.RawMessage(`{"turnSettled":{"turnId":"previous"}}`),
			json.RawMessage(`{"interactionUpdate":{"textDelta":{"text":"reply"}}}`),
		}}
	})
	d.On(rpc.SendMessage(), func(rpctest.Call) rpctest.Reply { return moltenLanded("t1", "t1") })
	if _, err := call(t, f.n, "conversation.send", `{"id":"mol1","text":"start"}`); err != nil {
		t.Fatal(err)
	}
	defer f.n.dropMoltenFollow(id)
	poll := func(status, turn string) {
		onSessions(d, daemonRow(id, status, s.List.RunningTurn, turn, s.List.LastOutcome, s.Enums.OutcomeCompleted))
		f.step()
	}
	poll(s.Enums.SessionRunning, "t1")
	want := protocol.Activity{Kind: protocol.ActivityTool, Name: "Await", Summary: "shell (up to 240s)"}
	waitFor(t, underLoad, func() bool { return log.lastActivity(id) == actTool(want.Name, want.Summary) })
	waitFor(t, underLoad, func() bool {
		for _, data := range log.data(id, "cursor_molten") {
			if data["reply"] == "new reply" {
				return true
			}
		}
		return false
	})
	check := func(want *protocol.Activity) {
		t.Helper()
		row := byID(cursorList(t, f.n))[id]
		if !sameActivity(row.Activity, want) || !sameActivity(readPage(t, f.n, id).Activity, want) {
			t.Fatalf("want %+v, list %+v, current %+v", want, row.Activity, f.n.activityOf(hostCursor, id))
		}
	}
	check(&want)
	if replay := f.n.activityReplay(id); len(replay) != 1 || !strings.Contains(string(replay[0].Data), want.Summary) {
		t.Fatal("missing progress on resubscribe")
	}
	poll(s.Enums.SessionAwaitingInput, "t1")
	check(nil)
	poll(s.Enums.SessionRunning, "t1")
	check(&want)
	poll(s.Enums.SessionRunning, "t2")
	check(&activityWorking)
	poll(s.Enums.SessionRunning, "")
	check(&activityBackground)
	poll(s.Enums.SessionIdle, "")
	check(nil)
	for _, event := range f.n.Events.Recent(id, 0) {
		if strings.Contains(string(event.Data), `"type":"activity"`) || strings.Contains(string(event.Data), "PRIVATE") {
			t.Fatal("live progress or private fields persisted")
		}
	}
	if len(d.CallsTo(rpc.AttachSession())) != 2 {
		t.Fatal("expected only the send's short and held streams")
	}
}

func TestMoltenProgressReusedFollowSkipsOnlyReplacedTurn(t *testing.T) {
	f, d := moltenReady(t)
	const id = "mol1"
	cl, why := f.n.moltenClient()
	if cl == nil {
		t.Fatal(why)
	}
	// A second send reuses the reader that is still processing t1.
	reader := &moltenFollow{seenTurn: true, draft: "old", progress: moltenProgress{turn: "t1"}}
	c := &f.n.mx.ctl
	c.mu.Lock()
	c.follows = map[string]*moltenFollow{id: reader}
	c.mu.Unlock()
	f.n.primeMoltenFollow(id)
	d.On(rpc.AttachSession(), func(rpctest.Call) rpctest.Reply {
		return rpctest.Reply{Frames: []any{
			json.RawMessage(`{"turnSettled":{"turnId":"t0"}}`),
			json.RawMessage(`{"turnSettled":{"turnId":"t1"}}`),
			json.RawMessage(`{"turnStarted":{"turnId":"t2"}}`),
			json.RawMessage(`{"interactionUpdate":{"toolCallStarted":{"callId":"c2","toolCall":{"awaitToolCall":{"args":{"taskId":"123"}}}}}}`),
			json.RawMessage(`{"interactionUpdate":{"textDelta":{"text":"new reply"}}}`),
		}}
	})
	f.n.runMoltenFollow(t.Context(), cl, id, reader)
	if reader.skipEnd || reader.draft != "new reply" || reader.progress.turn != "t2" || reader.progress.derived().Name != "Await" {
		t.Fatal("late t0 settlement consumed the t1 skip or lost t2 progress")
	}
	if len(d.CallsTo(rpc.AttachSession())) != 1 {
		t.Fatal("second send opened another reader")
	}
}

// Exercise the registered wire names, not only hand-built progress events.
func TestMoltenProgressPhases(t *testing.T) {
	f, d := moltenReady(t)
	const id = "mol1"
	s := moltenspec.Spec()
	onSessions(d, daemonRow(id, s.Enums.SessionRunning, s.List.RunningTurn, "t1"))
	f.step()
	if !sameActivity(f.n.activityOf(hostCursor, id), &activityWorking) || len(d.CallsTo(rpc.AttachSession())) != 0 {
		t.Fatal("a desktop turn without a stream should report only working")
	}
	cl, why := f.n.moltenClient()
	if cl == nil {
		t.Fatal(why)
	}
	d.On(rpc.AttachSession(), func(rpctest.Call) rpctest.Reply {
		return rpctest.Reply{Frames: []any{
			json.RawMessage(`{"turnStarted":{"turnId":"t1"}}`),
			json.RawMessage(`{"interactionUpdate":{"thinkingDelta":{"text":"PRIVATE"}}}`),
			json.RawMessage(`{"interactionUpdate":{"thinkingCompleted":{}}}`),
			json.RawMessage(`{"interactionUpdate":{"summaryStarted":{}}}`),
			json.RawMessage(`{"interactionUpdate":{"summaryCompleted":{"hookMessage":"PRIVATE"}}}`),
			json.RawMessage(`{"interactionUpdate":{"textDelta":{"text":"reply"}}}`),
			json.RawMessage(`{"interactionUpdate":{"stepCompleted":{"stepId":"1"}}}`),
			json.RawMessage(`{"interactionUpdate":{"toolCallStarted":{"callId":"a","toolCall":{"updateTodosToolCall":{"args":{"todos":["PRIVATE"]}}}}}}`),
			json.RawMessage(`{"interactionUpdate":{"toolCallCompleted":{"callId":"a"}}}`),
			json.RawMessage(`{"interactionUpdate":{"thinkingDelta":{}}}`),
			json.RawMessage(`{"interactionUpdate":{"textDelta":{"text":"reply"}}}`),
			json.RawMessage(`{"turnSettled":{"turnId":"t1"}}`),
		}}
	})
	n := f.n
	reader := &moltenFollow{}
	c := &n.mx.ctl
	c.mu.Lock()
	c.follows = map[string]*moltenFollow{id: reader}
	c.mu.Unlock()
	defer n.dropMoltenFollow(id)
	var got []string
	err := cl.Follow(t.Context(), id, func(ev rpc.TextEvent) bool {
		n.followProgress(id, reader, ev)
		got = append(got, rawActivity(n.activityOf(hostCursor, id)))
		return true
	})
	want := []string{actWorking, actThinking, actWorking, `{"kind":"summarizing"}`, actWorking, `{"kind":"replying"}`, actWorking, actTool("TodoWrite", ""), actWorking, actThinking, `{"kind":"replying"}`, actWorking}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("phases=%v, err=%v", got, err)
	}
}

func TestMoltenProgressOrdering(t *testing.T) {
	var p moltenProgress
	step := func(kind rpc.ProgressKind, id, name, summary string) {
		p.observe(rpc.TextEvent{Progress: &rpc.Progress{Kind: kind, CallID: id, Name: name, Summary: summary}})
	}
	check := func(want protocol.Activity) {
		t.Helper()
		if got := p.derived(); *got != want {
			t.Fatalf("got %+v, want %+v", got, want)
		}
	}
	step(rpc.ThinkingStarted, "", "", "")
	check(activityThinking)
	p.observe(rpc.TextEvent{Text: "reply"})
	check(protocol.Activity{Kind: protocol.ActivityReplying})
	step(rpc.SummaryCompleted, "", "", "")
	check(protocol.Activity{Kind: protocol.ActivityReplying})
	step(rpc.SummaryStarted, "", "", "")
	step(rpc.StepCompleted, "", "", "")
	check(protocol.Activity{Kind: protocol.ActivitySummarizing})
	step(rpc.ThinkingStarted, "", "", "")
	step(rpc.SummaryCompleted, "", "", "")
	check(activityThinking)
	step(rpc.ToolPartial, "a", "Read", "")
	step(rpc.ToolStarted, "b", "Edit", "b.go")
	step(rpc.ToolStarted, "a", "Read", "a.go")
	step(rpc.ToolPartial, "a", "Read", "")
	step(rpc.ToolCompleted, "unknown", "", "")
	check(protocol.Activity{Kind: protocol.ActivityTool, Name: "Edit", Summary: "b.go"})
	step(rpc.ToolCompleted, "b", "", "")
	step(rpc.ToolStarted, "b", "Edit", "late")
	check(protocol.Activity{Kind: protocol.ActivityTool, Name: "Read", Summary: "a.go"})
	step(rpc.ToolCompleted, "a", "", "")
	step(rpc.ThinkingStarted, "", "", "")
	step(rpc.ToolCompleted, "a", "", "")
	p.observe(rpc.TextEvent{Boundary: true, Progress: &rpc.Progress{Kind: rpc.ToolPartial, CallID: "a", Name: "Read"}})
	check(activityThinking)
	step(rpc.ThinkingCompleted, "", "", "")
	check(activityWorking)
	step(rpc.ToolStarted, "c", "Shell", "checking")
	p.observe(rpc.TextEvent{Ended: true})
	check(activityWorking)
	if len(p.closed) != 0 || p.turn != "" {
		t.Fatal("turn state survived the end")
	}
}

func TestMoltenProgressRetiredReader(t *testing.T) {
	f, d := moltenReady(t)
	s := moltenspec.Spec()
	onSessions(d, daemonRow("mol1", s.Enums.SessionRunning, s.List.RunningTurn, "t1"))
	f.step()
	n := f.n
	c := &n.mx.ctl
	old, current := &moltenFollow{}, &moltenFollow{}
	c.mu.Lock()
	c.follows = map[string]*moltenFollow{"mol1": current}
	c.mu.Unlock()
	ev := rpc.TextEvent{Progress: &rpc.Progress{Kind: rpc.ThinkingStarted}}
	if n.followProgress("mol1", current, ev) != followAccept || n.followProgress("mol1", old, rpc.TextEvent{Ended: true}) != followRetired {
		t.Fatal("accepted wrong reader")
	}
	n.endMoltenFollow("mol1", old)
	if !sameActivity(n.activityOf(hostCursor, "mol1"), &activityThinking) {
		t.Fatal("old reader cleared new activity")
	}
	n.dropMoltenFollow("mol1")
	if n.followProgress("mol1", current, ev) != followRetired || !sameActivity(n.activityOf(hostCursor, "mol1"), &activityWorking) {
		t.Fatal("disconnected reader left stale activity")
	}
}
