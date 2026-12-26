package node

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/kiro"
	"github.com/Miks221/tether-public/internal/kiro/kirotest"
	"github.com/Miks221/tether-public/internal/protocol"
)

// evLog keeps every event a subscriber watching some conversations gets.
type evLog struct {
	mu  sync.Mutex
	evs []protocol.Event
}

func collect(t *testing.T, n *Node, convs ...string) *evLog {
	t.Helper()
	sub := n.Hub.Subscribe(1024)
	for _, c := range convs {
		sub.Watch(c, true)
	}
	l := &evLog{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ev := range sub.Events() {
			l.mu.Lock()
			l.evs = append(l.evs, ev)
			l.mu.Unlock()
		}
	}()
	t.Cleanup(func() { sub.Close(); <-done })
	return l
}

// data are the conversation events of conv whose type is typ, oldest first.
func (l *evLog) data(conv, typ string) []map[string]any {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []map[string]any
	for _, ev := range l.evs {
		var d map[string]any
		if ev.Type == protocol.EventConversation && ev.Conversation == conv && json.Unmarshal(ev.Data, &d) == nil && d["type"] == typ {
			out = append(out, d)
		}
	}
	return out
}

// activities are the activities told for conv, as they went on the wire.
func (l *evLog) activities(conv string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for _, ev := range l.evs {
		var d struct {
			Type     string          `json:"type"`
			Activity json.RawMessage `json:"activity"`
		}
		if ev.Type == protocol.EventConversation && ev.Conversation == conv && json.Unmarshal(ev.Data, &d) == nil && d.Type == eventActivity {
			out = append(out, string(d.Activity))
		}
	}
	return out
}

func (l *evLog) lastActivity(conv string) string {
	got := l.activities(conv)
	if len(got) == 0 {
		return ""
	}
	return got[len(got)-1]
}

// changed counts the conversations.changed that name conv for host (an
// event without a host is Cursor's).
func (l *evLog) changed(host, conv string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	c := 0
	for _, ev := range l.evs {
		var d struct {
			IDs  []string `json:"ids"`
			Host string   `json:"host"`
		}
		if ev.Type != protocol.EventConversationsChanged || json.Unmarshal(ev.Data, &d) != nil {
			continue
		}
		if (d.Host == host || d.Host == "" && host == hostCursor) && slices.Contains(d.IDs, conv) {
			c++
		}
	}
	return c
}

// hosts is what the last hosts.changed carried; nil before one came.
func (l *evLog) hosts() map[string]hostCounts {
	l.mu.Lock()
	defer l.mu.Unlock()
	for i := len(l.evs) - 1; i >= 0; i-- {
		var d struct {
			Hosts map[string]hostCounts `json:"hosts"`
		}
		if l.evs[i].Type == protocol.EventHostsChanged && json.Unmarshal(l.evs[i].Data, &d) == nil {
			return d.Hosts
		}
	}
	return nil
}

const (
	actWorking  = `{"kind":"working"}`
	actThinking = `{"kind":"thinking"}`
	actNull     = `null`
)

func actTool(name, summary string) string {
	raw, _ := json.Marshal(map[string]string{"kind": "tool", "name": name, "summary": summary})
	return string(raw)
}

func rawActivity(a *protocol.Activity) string {
	raw, _ := json.Marshal(a)
	return string(raw)
}

// Spec N2: an activity is told when it changes, at most one event per gap
// (the last one wins), and null when the conversation stops; nothing is
// stored.
func TestActivityIsToldOnChangeAtMostOncePerGap(t *testing.T) {
	n, _ := newTestNode(t)
	l := collect(t, n, "c1")
	tool := func(s string) *protocol.Activity {
		return &protocol.Activity{Kind: protocol.ActivityTool, Name: "Shell", Summary: s}
	}
	start := time.Now()
	n.setActivity(hostCursor, "c1", tool("a"))
	n.setActivity(hostCursor, "c1", tool("a")) // the same kind, name and summary: no change
	n.setActivity(hostCursor, "c1", tool("b"))
	n.setActivity(hostCursor, "c1", tool("c"))
	n.setActivity(hostCursor, "c1", &protocol.Activity{Kind: protocol.ActivityThinking})
	kiroWait(t, "the coalesced activity", func() bool { return len(l.activities("c1")) == 2 })
	if took := time.Since(start); took < activityGap-10*time.Millisecond {
		t.Fatalf("the second event came %v after the first: the gap is %v", took, activityGap)
	}
	if got := l.activities("c1"); !slices.Equal(got, []string{actTool("Shell", "a"), actThinking}) {
		t.Fatalf("activities %v", got)
	}
	time.Sleep(2 * activityGap) // nothing more is owed
	if got := l.activities("c1"); len(got) != 2 {
		t.Fatalf("activities %v", got)
	}
	n.setActivity(hostCursor, "c1", nil)
	kiroWait(t, "null", func() bool {
		return slices.Equal(l.activities("c1"), []string{actTool("Shell", "a"), actThinking, actNull})
	})
	n.setActivity(hostCursor, "c1", nil)
	n.setActivity(hostCursor, "c9", nil) // never told anything: nothing to take back
	time.Sleep(2 * activityGap)
	if got := l.activities("c1"); len(got) != 3 || len(l.activities("c9")) != 0 {
		t.Fatalf("activities %v / %v", got, l.activities("c9"))
	}
	for _, ev := range n.Events.Recent("c1", 0) {
		if strings.Contains(string(ev.Data), `"activity"`) {
			t.Fatalf("an activity event was stored: %s", ev.Data)
		}
	}
	n.act.mu.Lock()
	left := len(n.act.convs)
	n.act.mu.Unlock()
	if left != 0 {
		t.Fatalf("%d activity entries left for idle conversations", left)
	}
}

// Spec N2: a client that starts watching mid-turn gets what the
// conversation does at once, in the replay.
func TestActivityIsReplayedToANewWatcher(t *testing.T) {
	n, _ := newTestNode(t)
	n.setActivity(hostKiro, "c2", &protocol.Activity{Kind: protocol.ActivityTool, Name: "executePwsh", Summary: "go test ./..."})
	s := n.Hub.Subscribe(16)
	defer s.Close()
	if _, err := n.Do(context.Background(), Caller{Sub: func() *Sub { return s }}, "conversation.subscribe", json.RawMessage(`{"id":"c2"}`)); err != nil {
		t.Fatal(err)
	}
	ev := next(t, s)
	if ev.Type != protocol.EventConversation || ev.Conversation != "c2" || !strings.Contains(string(ev.Data), `"activity":`+actTool("executePwsh", "go test ./...")) {
		t.Fatalf("replay %s %s", ev.Type, ev.Data)
	}
}

func cursorList(t *testing.T, n *Node) []db.Conversation {
	t.Helper()
	res, err := call(t, n, "conversations.list", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	return res.([]db.Conversation)
}

func cursorReadActivity(t *testing.T, n *Node, conv string) string {
	t.Helper()
	res, err := call(t, n, "conversation.read", `{"id":"`+conv+`"}`)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(res)
	var page map[string]json.RawMessage
	_ = json.Unmarshal(raw, &page)
	a, ok := page["activity"]
	if !ok {
		t.Fatalf("a read must carry activity, null included: %s", raw)
	}
	return string(a)
}

// Spec N2 (Cursor): preToolUse, postToolUse, stop give tool, working, null;
// a shell call's description is what shows; the turn's start and end reach
// the lists and the host summary.
func TestCursorHooksTellWhatRuns(t *testing.T) {
	n, _ := newTestNode(t)
	n.SetHistory(&fakeHistory{list: []db.Conversation{{ID: "c1", Title: "One", UpdatedAt: 2, Status: "completed"}}})
	l := collect(t, n, "c1")
	build := actTool("Shell", "Build abc1234 for three platforms; check relay-demo")
	pre := `{"conversation_id":"c1","hook_event_name":"preToolUse","tool_name":"Shell","tool_use_id":"t1",` +
		`"tool_input":{"command":"go build ./... && scp tether relay-demo:","description":"Build abc1234 for three platforms; check relay-demo"}}`
	if out := hook(t, n, "preToolUse", pre); out != "{}" {
		t.Fatalf("preToolUse reply %s", out)
	}
	kiroWait(t, "the tool", func() bool { return slices.Equal(l.activities("c1"), []string{build}) })
	kiroWait(t, "the start told", func() bool {
		return l.changed(hostCursor, "c1") == 1 && l.hosts()[hostCursor] == hostCounts{Generating: 1}
	})
	if got := cursorReadActivity(t, n, "c1"); got != build {
		t.Fatalf("read activity %s", got)
	}
	if row := cursorList(t, n)[0]; !row.Generating || row.Asking || rawActivity(row.Activity) != build {
		t.Fatalf("row %+v", row)
	}
	if got := status(t, n).Hosts[hostCursor]; got != (hostCounts{Generating: 1}) {
		t.Fatalf("cursor.status hosts %+v", got)
	}
	hook(t, n, "postToolUse", strings.Replace(pre, "preToolUse", "postToolUse", 1))
	kiroWait(t, "working", func() bool { return l.lastActivity("c1") == actWorking })
	hook(t, n, "preToolUse", `{"conversation_id":"c1","tool_name":"Shell","tool_input":{"command":"go   test\n ./..."}}`)
	kiroWait(t, "the next tool", func() bool { return l.lastActivity("c1") == actTool("Shell", "go test ./...") })
	hook(t, n, "postToolUseFailure", `{"conversation_id":"c1","tool_name":"Shell","failure_type":"error","error_message":"exit 1"}`)
	kiroWait(t, "working after a failed tool", func() bool { return l.lastActivity("c1") == actWorking })
	hook(t, n, "stop", `{"conversation_id":"c1","status":"completed","loop_count":0}`)
	kiroWait(t, "null", func() bool { return l.lastActivity("c1") == actNull })
	kiroWait(t, "the end told", func() bool {
		return l.changed(hostCursor, "c1") == 2 && l.hosts()[hostCursor] == hostCounts{}
	})
	if got := cursorReadActivity(t, n, "c1"); got != actNull {
		t.Fatalf("read activity after the stop %s", got)
	}
	if row := cursorList(t, n)[0]; row.Generating || row.Activity != nil {
		t.Fatalf("row after the stop %+v", row)
	}
}

// Spec N2 (Cursor without hooks): a window's report is how the node knows a
// turn runs; it is working, its row and the host summary say so, and the
// end of the turn clears it.
func TestCursorWithoutHooksWorksFromTheWindow(t *testing.T) {
	n := startBridgeNode(t)
	n.SetHistory(&fakeHistory{list: []db.Conversation{{ID: "c1", Title: "One", UpdatedAt: 2, Status: "completed"}}})
	l := collect(t, n, "c1")
	fb, err := dialBridge(t, n, bridgeKeyHex, BridgeHello{Workspace: "/C:/w/proj", WindowID: 1, Version: "3.23.12"})
	if err != nil {
		t.Fatal(err)
	}
	fb.send(BridgeState{Active: "c1", Generating: true, InputReady: true, Focused: true})
	kiroWait(t, "working", func() bool { return slices.Equal(l.activities("c1"), []string{actWorking}) })
	kiroWait(t, "the start told", func() bool {
		return l.changed(hostCursor, "c1") == 1 && l.hosts()[hostCursor] == hostCounts{Generating: 1}
	})
	if got := status(t, n).Hosts; got[hostCursor] != (hostCounts{Generating: 1}) || len(got) != len(hostIDs) {
		t.Fatalf("cursor.status hosts %+v", got)
	}
	if row := cursorList(t, n)[0]; !row.Generating || rawActivity(row.Activity) != actWorking {
		t.Fatalf("row %+v", row)
	}
	if got := cursorReadActivity(t, n, "c1"); got != actWorking {
		t.Fatalf("read activity %s", got)
	}
	fb.send(BridgeState{Active: "c1", Generating: false, InputReady: true, Focused: true})
	kiroWait(t, "null", func() bool { return slices.Equal(l.activities("c1"), []string{actWorking, actNull}) })
	kiroWait(t, "the end told", func() bool {
		return l.changed(hostCursor, "c1") == 2 && l.hosts()[hostCursor] == hostCounts{}
	})
}

func codexItem(payload string) string {
	return `{"timestamp":"2026-10-23T06:32:00.000Z","type":"response_item","payload":` + payload + `}`
}

func codexReadActivity(t *testing.T, n *Node, conv string) string {
	t.Helper()
	res, err := doCodex(t, n, "codex.conversation.read", map[string]any{"id": conv})
	if err != nil {
		t.Fatal(err)
	}
	var page map[string]json.RawMessage
	_ = json.Unmarshal(res, &page)
	a, ok := page["activity"]
	if !ok {
		t.Fatalf("a read must carry activity, null included: %s", res)
	}
	return string(a)
}

// Spec N2 (Codex): a call with no output line yet is the tool; its output
// makes it working; a trailing reasoning line is thinking; an unknown line
// is working; the end line is null. The tick tells a change of activity
// with the generating flag unchanged.
func TestCodexActivityFollowsTheRollout(t *testing.T) {
	home := codexTestHome(t)
	n := newCodexNode(t, home)
	l := collect(t, n, codexBusy)
	ctx := context.Background()
	n.codexTick(ctx)
	kiroWait(t, "working", func() bool { return slices.Equal(l.activities(codexBusy), []string{actWorking}) })
	step := func(want string, lines ...string) {
		t.Helper()
		codexAppend(t, home, "busy.jsonl", codexBusy, lines...)
		n.codexTick(ctx)
		kiroWait(t, want, func() bool { return l.lastActivity(codexBusy) == want })
	}
	reasoning := codexItem(`{"type":"reasoning","summary":[]}`)
	step(actTool("shell", "bash -lc go test ./..."), codexItem(`{"type":"function_call","name":"shell","arguments":"{\"command\":[\"bash\",\"-lc\",\"go test ./...\"]}","call_id":"call_1"}`))
	if got := codexReadActivity(t, n, codexBusy); got != actTool("shell", "bash -lc go test ./...") {
		t.Fatalf("read activity %s", got)
	}
	step(actWorking, codexItem(`{"type":"function_call_output","call_id":"call_1","output":"ok"}`))
	step(actThinking, reasoning)
	patch := `*** Begin Patch\n*** Update File: internal/node/codex.go\n@@\n-old\n+new\n*** End Patch`
	step(actTool("apply_patch", "codex.go"), codexItem(`{"type":"custom_tool_call","name":"apply_patch","input":"`+patch+`","call_id":"call_2","status":"completed"}`))
	res, err := doCodex(t, n, "codex.conversations.list", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	var rows []db.Conversation
	_ = json.Unmarshal(res, &rows)
	if len(rows) != 2 || rows[0].ID != codexBusy || rawActivity(rows[0].Activity) != actTool("apply_patch", "codex.go") || rows[1].Activity != nil || rows[0].Asking {
		t.Fatalf("rows %s", res)
	}
	step(actWorking, codexItem(`{"type":"custom_tool_call_output","call_id":"call_2","output":"done"}`))
	step(actThinking, reasoning)
	step(actWorking, `{"timestamp":"2026-10-23T06:32:01.000Z","type":"something_new","payload":{}}`)
	if gens := l.data(codexBusy, "codex"); len(gens) != 1 || gens[0]["generating"] != true {
		t.Fatalf("the generating flag must not have moved: %v", gens)
	}
	step(actNull, codexEvent("task_complete", `,"turn_id":"t9"`))
	if got := codexReadActivity(t, n, codexBusy); got != actNull {
		t.Fatalf("read activity after the end %s", got)
	}
	if strings.Contains(strings.Join(l.activities(codexBusy), ""), "old") {
		t.Fatal("the patch's text must not be copied")
	}
}

// kiroLine appends one record to the test conversation's messages.jsonl.
func kiroLine(t *testing.T, home string, payload map[string]any) {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"id": "x", "timestamp": "2026-10-23T00:00:05.000Z", "payload": payload})
	f, err := os.OpenFile(filepath.Join(home, "sessions", "d596dd5e455b1d69", kiroSess, "messages.jsonl"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.Write(append(raw, '\n')); err != nil {
		t.Fatal(err)
	}
}

func kiroRow(t *testing.T, n *Node) db.Conversation {
	t.Helper()
	res, err := doCodex(t, n, "kiro.conversations.list", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	var rows []db.Conversation
	if json.Unmarshal(res, &rows) != nil || len(rows) != 1 || !strings.Contains(string(res), `"asking":`) {
		t.Fatalf("rows %s", res)
	}
	return rows[0]
}

// Spec N2 (Kiro): while a conversation works its messages are read on the
// tick: a tool_call with no result is the tool, its result makes it
// working; an idle conversation is not read; an open approval is asking.
func TestKiroActivityFromItsMessages(t *testing.T) {
	var mu sync.Mutex
	reads := 0
	prev := kiroActivityOf
	kiroActivityOf = func(r *kiro.Reader, id string) (protocol.Activity, error) {
		mu.Lock()
		reads++
		mu.Unlock()
		return prev(r, id)
	}
	t.Cleanup(func() { kiroActivityOf = prev })
	readCount := func() int {
		mu.Lock()
		defer mu.Unlock()
		return reads
	}
	ws := t.TempDir()
	home := kiroTestHome(t, ws)
	n, _ := startKiroNode(t, home)
	srv := kirotest.Start(t, kiroToken)
	l := collect(t, n, kiroSess)
	dialKiroBridge(t, n, []string{ws}, srv.Endpoint(1, ws))
	kiroWait(t, "the window connected", func() bool { return kiroConnected(n) == 1 })
	status := func(s string) {
		t.Helper()
		srv.Notify("_kiro/sessions/changed", map[string]any{"upserted": []map[string]any{{"sessionId": kiroSess, "status": s}}, "deleted": []string{}})
		kiroWait(t, "status "+s, func() bool { return n.kiro.status(kiroSess) == s })
	}
	status("idle")
	n.kiroActivities()
	if readCount() != 0 {
		t.Fatal("an idle conversation's messages were read")
	}
	kiroLine(t, home, map[string]any{"type": "turn_start", "turnId": "u1"})
	kiroLine(t, home, map[string]any{"type": "tool_call", "toolCallId": "tc1", "toolName": "executePwsh", "kind": "execute", "title": "Run tests", "status": "in_progress",
		"args": map[string]any{"command": "go test ./..."}})
	status("in_progress")
	kiroWait(t, "working", func() bool { return slices.Equal(l.activities(kiroSess), []string{actWorking}) })
	kiroWait(t, "the start told", func() bool {
		return l.changed(hostKiro, kiroSess) >= 1 && l.hosts()[hostKiro] == hostCounts{Generating: 1}
	})
	n.kiroActivities()
	tool := actTool("executePwsh", "go test ./...")
	kiroWait(t, "the tool", func() bool { return l.lastActivity(kiroSess) == tool })
	if readCount() == 0 {
		t.Fatal("a working conversation's messages were not read")
	}
	if row := kiroRow(t, n); !row.Generating || row.Asking || rawActivity(row.Activity) != tool {
		t.Fatalf("row %+v", row)
	}
	res, err := doCodex(t, n, "kiro.conversation.read", map[string]any{"id": kiroSess})
	if err != nil || !strings.Contains(string(res), `"activity":`+tool) {
		t.Fatalf("read %s %v", res, err)
	}
	kiroLine(t, home, map[string]any{"type": "tool_result", "toolCallId": "tc1", "success": true})
	n.kiroActivities()
	kiroWait(t, "working after the result", func() bool { return l.lastActivity(kiroSess) == actWorking })

	// an approval waits for the owner: asking, not working
	told := l.changed(hostKiro, kiroSess)
	srv.Ask("session/request_permission", "tc-q", map[string]any{
		"sessionId": kiroSess,
		"toolCall":  map[string]any{"toolCallId": "tc-q", "title": "Run command", "kind": "execute"},
		"options":   []map[string]any{{"optionId": "allow-once", "name": "Allow", "kind": "allow_once"}},
	})
	kiroWait(t, "asking", func() bool {
		return l.lastActivity(kiroSess) == actNull && l.hosts()[hostKiro] == hostCounts{Asking: 1} && l.changed(hostKiro, kiroSess) > told
	})
	if row := kiroRow(t, n); !row.Asking || row.Activity != nil {
		t.Fatalf("an asking row %+v", row)
	}
	n.kiroActivities() // it asks: the messages say nothing over that
	if l.lastActivity(kiroSess) != actNull {
		t.Fatalf("activities %v", l.activities(kiroSess))
	}
	if _, err := doCodex(t, n, "kiro.interaction.respond", map[string]any{"id": kiroSess, "tool_call_id": "tc-q", "option_id": "allow-once"}); err != nil {
		t.Fatal(err)
	}
	kiroWait(t, "working again", func() bool {
		return l.lastActivity(kiroSess) == actWorking && l.hosts()[hostKiro] == hostCounts{Generating: 1}
	})
	told = l.changed(hostKiro, kiroSess)
	status("idle")
	kiroWait(t, "null, and the end told", func() bool {
		return l.lastActivity(kiroSess) == actNull && l.hosts()[hostKiro] == hostCounts{} && l.changed(hostKiro, kiroSess) > told
	})
}

func dshRead(t *testing.T, n *Node) map[string]json.RawMessage {
	t.Helper()
	res, err := doCodex(t, n, "dsh.conversation.read", map[string]any{"id": dshSess})
	if err != nil {
		t.Fatal(err)
	}
	var page map[string]json.RawMessage
	_ = json.Unmarshal(res, &page)
	return page
}

// dshReplies makes the fake bridge's list and read say the conversation
// generates, as the real one does mid-turn.
func dshReplies(b *fakeDSH, generating bool, asks []any) {
	b.mu.Lock()
	defer b.mu.Unlock()
	base := b.reply
	b.reply = func(op string, args json.RawMessage) (any, string) {
		switch op {
		case "list":
			return []map[string]any{{"id": dshSess, "title": "Build", "workspace": `C:\work\app`, "updated_at": int64(1800), "generating": generating}}, ""
		case "read":
			return map[string]any{"bubbles": []any{}, "next_after_rowid": 0, "generating": generating, "asks": asks, "title": "Build"}, ""
		}
		return base(op, args)
	}
}

// Spec N2 (DSH): the bridge's tool and tool_result give tool and working,
// its phase gives thinking; an open question is asking; an older bridge,
// which says only that a turn runs, gives working; the end gives null.
func TestDSHActivityFromTheBridge(t *testing.T) {
	n, b := dshRig(t)
	l := collect(t, n, dshSess)
	dshTurn(t, n, b, true, "") // all an older bridge says
	kiroWait(t, "working", func() bool { return slices.Equal(l.activities(dshSess), []string{actWorking}) })
	kiroWait(t, "the start told", func() bool {
		return l.changed(hostDSH, dshSess) == 1 && l.hosts()[hostDSH] == hostCounts{Generating: 1}
	})
	ev := func(m map[string]any) {
		t.Helper()
		m["id"] = dshSess
		b.event(t, m)
	}
	tool := actTool("execute", "Run the tests")
	ev(map[string]any{"kind": "tool", "call_id": "t1", "name": "execute", "summary": "Run the tests"})
	kiroWait(t, "the tool", func() bool { return l.lastActivity(dshSess) == tool })
	ev(map[string]any{"kind": "phase", "phase": "thinking"})
	time.Sleep(3 * activityGap) // a tool still runs: what the model does between tools does not show
	if l.lastActivity(dshSess) != tool {
		t.Fatalf("activities %v", l.activities(dshSess))
	}
	ev(map[string]any{"kind": "tool_result", "call_id": "t1"})
	kiroWait(t, "working after the result", func() bool { return l.lastActivity(dshSess) == actWorking })
	ev(map[string]any{"kind": "phase", "phase": "thinking"})
	kiroWait(t, "thinking", func() bool { return l.lastActivity(dshSess) == actThinking })
	ev(map[string]any{"kind": "phase", "phase": "working"})
	kiroWait(t, "working", func() bool { return l.lastActivity(dshSess) == actWorking })
	dshReplies(b, true, []any{})
	if a := dshRead(t, n)["activity"]; string(a) != actWorking {
		t.Fatalf("read activity %s", a)
	}
	res, err := doCodex(t, n, "dsh.conversations.list", map[string]any{})
	if err != nil || !strings.Contains(string(res), `"activity":`+actWorking) || !strings.Contains(string(res), `"asking":false`) {
		t.Fatalf("list %s %v", res, err)
	}

	// a question waits for the owner: asking, not working
	told := l.changed(hostDSH, dshSess)
	ask := map[string]any{"tool_call_id": "q1", "kind": "question", "tool": "ask_user_question", "title": "Pick a colour?", "options": []any{map[string]any{"name": "Red"}}}
	ev(map[string]any{"kind": "ask", "ask": ask})
	kiroWait(t, "asking", func() bool {
		return l.lastActivity(dshSess) == actNull && l.hosts()[hostDSH] == hostCounts{Asking: 1} && l.changed(hostDSH, dshSess) > told
	})
	ev(map[string]any{"kind": "tool", "call_id": "t2", "name": "read", "summary": "main.go"})
	dshReplies(b, true, []any{ask})
	res, err = doCodex(t, n, "dsh.conversations.list", map[string]any{})
	if err != nil || !strings.Contains(string(res), `"asking":true`) || strings.Contains(string(res), `"activity"`) {
		t.Fatalf("an asking row %s %v", res, err)
	}
	if l.lastActivity(dshSess) != actNull {
		t.Fatalf("a tool while it asks must not show: %v", l.activities(dshSess))
	}
	ev(map[string]any{"kind": "ask_cleared", "tool_call_id": "q1"})
	kiroWait(t, "working after the answer", func() bool { return l.lastActivity(dshSess) == actWorking })
	dshReplies(b, true, []any{})
	dshTurn(t, n, b, false, "completed")
	kiroWait(t, "null", func() bool { return l.lastActivity(dshSess) == actNull })
	// told: the start, the question, its answer and the end; never a tool
	kiroWait(t, "the end told", func() bool { return l.hosts()[hostDSH] == hostCounts{} && l.changed(hostDSH, dshSess) == 4 })
	dshReplies(b, false, []any{})
	if a := dshRead(t, n)["activity"]; string(a) != actNull {
		t.Fatalf("read activity after the end %s", a)
	}
	// a tool of a conversation that does not work is not told
	ev(map[string]any{"kind": "tool", "call_id": "t3", "name": "execute", "summary": "late"})
	time.Sleep(3 * activityGap)
	if l.lastActivity(dshSess) != actNull {
		t.Fatalf("activities %v", l.activities(dshSess))
	}
}

func TestDesktopHookTurnAndParallelCalls(t *testing.T) {
	n, _ := newTestNode(t)
	send := func(event, gen, id string) {
		hook(t, n, event, `{"conversation_id":"desk","generation_id":"`+gen+`","tool_use_id":"`+id+`","tool_name":"`+id+`"}`)
	}
	check := func(name string) {
		t.Helper()
		a := n.activityOf(hostCursor, "desk")
		if a == nil || a.Name != name || a.Kind == "thinking" {
			t.Fatalf("want %q got %+v", name, a)
		}
	}
	send("beforeSubmitPrompt", "g1", "")
	if n.Generating("desk") || n.activityOf(hostCursor, "desk") != nil {
		t.Fatal("submission is not a started turn")
	}
	send("preToolUse", "g1", "Read")
	send("preToolUse", "g1", "Shell")
	send("preToolUse", "g1", "Read")
	check("Shell")
	send("postToolUseFailure", "g1", "Shell")
	send("afterAgentThought", "g1", "")
	send("preToolUse", "g1", "Shell")
	check("Read")
	send("preToolUse", "g2", "Write")
	send("stop", "g1", "")
	check("Write")
	send("postToolUse", "g2", "Write")
	check("")
	send("stop", "g2", "")
	send("preToolUse", "g2", "Write")
	if n.Generating("desk") {
		t.Fatal("late hook reopened a settled turn")
	}
}
