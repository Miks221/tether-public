package node

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket/wsjson"

	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/cursor/launch"
	"github.com/Miks221/tether-public/internal/protocol"
)

// sendRaw sends st as the window's next report, as the script writes it.
func (fb *fakeBridge) sendRaw(st map[string]any) {
	if err := wsjson.Write(context.Background(), fb.c, map[string]any{"op": "state", "data": st}); err != nil {
		fb.t.Logf("state write: %v", err)
	}
}

// glassState is an agent window's report with front in front, idle, and
// runs as its running list; nil runs leaves the list out, as a script that
// cannot read it (or is older than it) does.
func glassState(front string, runs []any) map[string]any {
	st := map[string]any{"active_conversation": front, "composer_status": "completed", "generating": false, "input_ready": true, "focused": true, "glass": true, "glass_ready": true}
	if runs != nil {
		st["running"] = runs
	}
	return st
}

// runOf is an entry of a running list: conv, and the tool call it is in
// when tool is not "".
func runOf(conv, tool string, args map[string]any) any {
	r := map[string]any{"conversation": conv}
	if tool != "" {
		r["tool"] = map[string]any{"name": tool, "args": args}
	}
	return r
}

// rowOf is conv's row of conversations.list.
func rowOf(t *testing.T, n *Node, conv string) db.Conversation {
	t.Helper()
	for _, c := range cursorList(t, n) {
		if c.ID == conv {
			return c
		}
	}
	t.Fatalf("no row %s", conv)
	return db.Conversation{}
}

const buildDescription = "Build abc1234 for three platforms"

var buildArgs = map[string]any{"description": buildDescription, "command": "go build ./... && scp tether relay-demo:"}

// Spec N3: a conversation an agent window runs out of sight counts with no
// hooks: its row, the host count, conversations.changed, and its activity,
// which is the tool call it is in, said with Cursor's description of it.
func TestCursorBackgroundConversationRunsWithoutHooks(t *testing.T) {
	n := startBridgeNode(t)
	n.SetHistory(&fakeHistory{list: []db.Conversation{
		{ID: "c1", Title: "Front", UpdatedAt: 3, Status: "completed"},
		{ID: "c2", Title: "Background", UpdatedAt: 2, Status: "completed"},
	}})
	l := collect(t, n, "c2")
	fb, err := dialBridge(t, n, bridgeKeyHex, BridgeHello{WindowID: 1, Version: "3.23.12"})
	if err != nil {
		t.Fatal(err)
	}
	build := actTool("run_terminal_command_v2", buildDescription)
	fb.sendRaw(glassState("c1", []any{runOf("c2", "run_terminal_command_v2", buildArgs)}))
	kiroWait(t, "the tool line", func() bool { return l.lastActivity("c2") == build })
	kiroWait(t, "the start told", func() bool {
		return l.changed(hostCursor, "c2") == 1 && l.hosts()[hostCursor] == hostCounts{Generating: 1}
	})
	if got := status(t, n).Hosts[hostCursor]; got != (hostCounts{Generating: 1}) {
		t.Fatalf("cursor.status hosts %+v", got)
	}
	if row := rowOf(t, n, "c2"); !row.Generating || row.Status != "generating" || rawActivity(row.Activity) != build {
		t.Fatalf("row %+v", row)
	}
	if got := cursorReadActivity(t, n, "c2"); got != build {
		t.Fatalf("read activity %s", got)
	}
	if !n.Generating("c2") || n.Generating("c1") {
		t.Fatal("c2 runs, c1 does not")
	}
	fb.sendRaw(glassState("c1", []any{runOf("c2", "", nil)})) // the call is over, the turn goes on
	kiroWait(t, "working", func() bool { return l.lastActivity("c2") == actWorking })
	fb.sendRaw(glassState("c1", []any{}))
	kiroWait(t, "null", func() bool { return l.lastActivity("c2") == actNull })
	kiroWait(t, "the end told", func() bool {
		return l.changed(hostCursor, "c2") == 2 && l.hosts()[hostCursor] == hostCounts{}
	})
	if row := rowOf(t, n, "c2"); row.Generating || row.Activity != nil || row.Status != "completed" {
		t.Fatalf("row after the turn %+v", row)
	}
}

// Spec N3: once every window says what runs, a conversation none of them
// names does not run, whatever its record (unfinishedRunAt of a turn cut by
// a kill) or a hook state that never got its stop says; a dead turn's row
// shows it stopped. Until then (one window still cannot say) it is as
// before.
func TestCursorDeadTurnIsNotGeneratingOnceEveryWindowSaysWhatRuns(t *testing.T) {
	clock := &testClock{}
	n, _ := startBridgeNodeWith(t, Options{Now: clock.Now})
	now := clock.Now()
	n.SetHistory(&fakeHistory{list: []db.Conversation{
		{ID: "c-dead", Title: "Cut by a kill", UpdatedAt: now.Add(-29 * time.Hour).UnixMilli(), Status: "completed", Generating: true},
		{ID: "c-live", Title: "A long run", UpdatedAt: now.Add(-time.Hour).UnixMilli(), Status: "completed", Generating: true},
	}})
	l := collect(t, n, "c-hook")
	hook(t, n, "afterAgentResponse", `{"conversation_id":"c-hook","text":"x"}`) // its stop never came
	one, err := dialBridge(t, n, bridgeKeyHex, BridgeHello{WindowID: 1, Version: "3.23.12"})
	if err != nil {
		t.Fatal(err)
	}
	two, err := dialBridge(t, n, bridgeKeyHex, BridgeHello{WindowID: 2, Version: "3.23.12"})
	if err != nil {
		t.Fatal(err)
	}
	one.sendRaw(glassState("c1", []any{runOf("c-live", "", nil)}))
	two.sendRaw(glassState("c2", nil)) // cannot say yet
	kiroWait(t, "the windows' reports", func() bool {
		return n.Generating("c-live") && len(n.br.list()) == 2 && n.br.list()[0].snapshot().Glass && n.br.list()[1].snapshot().Glass
	})
	clock.Skip(time.Minute)
	if row := rowOf(t, n, "c-dead"); !row.Generating || !n.Generating("c-hook") {
		t.Fatalf("with a window that cannot say, the record and the hook still count: %+v", row)
	}
	two.sendRaw(glassState("c3", []any{}))
	kiroWait(t, "every window says", func() bool { return !n.Generating("c-hook") })
	one.sendRaw(glassState("c4", []any{runOf("c-live", "", nil)}))
	kiroWait(t, "the hook's turn over", func() bool {
		return l.lastActivity("c-hook") == actNull && l.hosts()[hostCursor] == hostCounts{Generating: 1}
	})
	if row := rowOf(t, n, "c-dead"); row.Generating || row.Status != "aborted" || row.Activity != nil {
		t.Fatalf("a dead turn's row %+v", row)
	}
	if row := rowOf(t, n, "c-live"); !row.Generating || row.Status != "generating" {
		t.Fatalf("a run a window names %+v", row)
	}
	if st := status(t, n); st.Hosts[hostCursor] != (hostCounts{Generating: 1}) || !st.Generating {
		t.Fatalf("cursor.status %+v", st)
	}
}

// Spec N3: with no window that says what runs, a record counts only once the
// Cursor running now has written it, its start known from the process probe
// or from an older window's hello, and none while Cursor is not running.
func TestCursorDeadTurnWithoutWindowsThatSay(t *testing.T) {
	start := time.Now().Add(-10 * time.Minute)
	rows := []db.Conversation{
		{ID: "c-before", Title: "Before the start", UpdatedAt: start.Add(-time.Hour).UnixMilli(), Status: "completed", Generating: true},
		{ID: "c-after", Title: "After the start", UpdatedAt: start.Add(time.Minute).UnixMilli(), Status: "completed", Generating: true},
	}
	want := func(t *testing.T, n *Node, before, after bool) {
		t.Helper()
		for conv, gen := range map[string]bool{"c-before": before, "c-after": after} {
			row := rowOf(t, n, conv)
			status := "aborted"
			if gen {
				status = "generating"
			}
			if row.Generating != gen || row.Status != status {
				t.Fatalf("%s: %+v, want generating %v", conv, row, gen)
			}
		}
	}
	t.Run("the probe", func(t *testing.T) {
		n, _ := newTestNode(t)
		n.SetHistory(&fakeHistory{list: rows})
		n.observeCursor(launch.Process{PID: 4242, Started: start}, true)
		want(t, n, false, true)
		n.observeCursor(launch.Process{}, false) // Cursor quit
		want(t, n, false, false)
	})
	t.Run("an older window", func(t *testing.T) {
		n := startBridgeNode(t)
		n.SetHistory(&fakeHistory{list: rows})
		fb, err := dialBridge(t, n, bridgeKeyHex, BridgeHello{WindowID: 1, Version: "3.23.12", MainPID: 4242, MainStart: start.UnixMilli()})
		if err != nil {
			t.Fatal(err)
		}
		fb.sendRaw(glassState("c1", nil))
		kiroWait(t, "the window", func() bool { return n.br.Connected() && n.br.list()[0].snapshot().Active == "c1" })
		want(t, n, false, true)
	})
}

// Spec N3: what hooks said runs goes with the main process it came from:
// another one (a new process id, or the same id started anew) or none.
func TestCursorHookStateGoesWithItsMainProcess(t *testing.T) {
	start := time.Now().Add(-time.Hour)
	for name, next := range map[string]func(n *Node){
		"another process": func(n *Node) { n.observeCursor(launch.Process{PID: 200, Started: start.Add(time.Minute)}, true) },
		"the id reused":   func(n *Node) { n.observeCursor(launch.Process{PID: 100, Started: start.Add(time.Minute)}, true) },
		"Cursor quit":     func(n *Node) { n.observeCursor(launch.Process{}, false) },
	} {
		t.Run(name, func(t *testing.T) {
			n, _ := newTestNode(t)
			l := collect(t, n, "c1")
			n.observeCursor(launch.Process{PID: 100, Started: start}, true)
			hook(t, n, "preToolUse", `{"conversation_id":"c1","tool_name":"Shell","tool_input":{"command":"go test ./..."}}`)
			kiroWait(t, "the tool", func() bool { return l.lastActivity("c1") == actTool("Shell", "go test ./...") })
			n.observeCursor(launch.Process{PID: 100, Started: start}, true) // the same process: nothing changes
			if !n.Generating("c1") {
				t.Fatal("the same main process dropped its hook state")
			}
			next(n)
			if n.Generating("c1") {
				t.Fatal("hook state outlived its main process")
			}
			kiroWait(t, "null", func() bool { return l.lastActivity("c1") == actNull && l.hosts()[hostCursor] == hostCounts{} })
		})
	}
}

// Spec N3, the edges: a hook ahead of the window's next report counts (no
// gap before the window names the turn, whose tool then says the step); a
// record written a moment ago counts likewise, and no longer once the
// window has had its say. At the end the window's word wins: a hook of the
// ended turn coming late does not bring it back, and a record still marked
// unfinished shows the turn completed, never aborted, while it catches up.
func TestCursorRunStartAndEndEdges(t *testing.T) {
	clock := &testClock{}
	n, _ := startBridgeNodeWith(t, Options{Now: clock.Now})
	l := collect(t, n, "c5")
	fb, err := dialBridge(t, n, bridgeKeyHex, BridgeHello{WindowID: 1, Version: "3.23.12"})
	if err != nil {
		t.Fatal(err)
	}
	fb.sendRaw(glassState("c1", []any{}))
	kiroWait(t, "the window", func() bool { return n.br.Connected() && n.br.list()[0].snapshot().Glass })
	clock.Skip(time.Minute)

	// start: the hook first, then the window
	hook(t, n, "preToolUse", `{"conversation_id":"c5","tool_name":"Shell","tool_input":{"command":"go build ./..."}}`)
	if !n.Generating("c5") {
		t.Fatal("a hook ahead of the window's report does not count")
	}
	kiroWait(t, "the hook's tool", func() bool { return l.lastActivity("c5") == actTool("Shell", "go build ./...") })
	fb.sendRaw(glassState("c1", []any{runOf("c5", "run_terminal_command_v2", buildArgs)}))
	build := actTool("run_terminal_command_v2", buildDescription)
	kiroWait(t, "the window's tool", func() bool { return l.lastActivity("c5") == build })
	clock.Skip(3 * time.Second) // the hook is old now; the window still names the turn
	if !n.Generating("c5") || l.hosts()[hostCursor] != (hostCounts{Generating: 1}) {
		t.Fatalf("c5 while the window names it: generating %v, hosts %+v", n.Generating("c5"), l.hosts())
	}
	hook(t, n, "postToolUse", `{"conversation_id":"c5","tool_name":"Shell","tool_input":{"command":"go build ./..."}}`)
	time.Sleep(3 * activityGap)
	if l.lastActivity("c5") != build {
		t.Fatalf("a hook said over the window: %v", l.activities("c5"))
	}

	// a record written a moment ago, of a turn no window names yet
	n.SetHistory(&fakeHistory{list: []db.Conversation{{ID: "c6", Title: "Just sent", UpdatedAt: clock.Now().UnixMilli(), Status: "completed", Generating: true}}})
	if row := rowOf(t, n, "c6"); !row.Generating {
		t.Fatalf("a fresh record %+v", row)
	}
	clock.Skip(3 * time.Second)
	if row := rowOf(t, n, "c6"); row.Generating || row.Status != "aborted" {
		t.Fatalf("a record no window confirmed %+v", row)
	}

	// end: the window first; a late hook and a lagging record
	ended := clock.Now()
	fb.sendRaw(glassState("c1", []any{}))
	kiroWait(t, "the end", func() bool {
		return l.lastActivity("c5") == actNull && l.hosts()[hostCursor] == hostCounts{}
	})
	told := len(l.activities("c5"))
	hook(t, n, "afterAgentResponse", `{"conversation_id":"c5","text":"done"}`) // fired before the end, here after it
	time.Sleep(3 * activityGap)
	if n.Generating("c5") || len(l.activities("c5")) != told || l.hosts()[hostCursor] != (hostCounts{}) {
		t.Fatalf("a late hook brought the turn back: generating %v, activities %v, hosts %+v", n.Generating("c5"), l.activities("c5"), l.hosts())
	}
	n.SetHistory(&fakeHistory{list: []db.Conversation{{ID: "c5", Title: "Built", UpdatedAt: ended.Add(-time.Second).UnixMilli(), Status: "aborted", Generating: true}}})
	if row := rowOf(t, n, "c5"); row.Generating || row.Status != "completed" {
		t.Fatalf("a record a moment behind the end %+v", row)
	}
	hook(t, n, "stop", `{"conversation_id":"c5","status":"completed","loop_count":0}`)
	if n.Generating("c5") {
		t.Fatal("c5 after its stop")
	}
}

// Spec N3: an older script without the list keeps today's ways: the
// conversation in front runs as its report says, hooks count, a record
// counts (no start known), and nothing is taken from what it does not say.
func TestCursorOlderScriptKeepsTodaysWays(t *testing.T) {
	n := startBridgeNode(t)
	n.SetHistory(&fakeHistory{list: []db.Conversation{
		{ID: "c1", Title: "Front", UpdatedAt: 3, Status: "completed"},
		{ID: "c2", Title: "Recorded", UpdatedAt: 2, Status: "completed", Generating: true},
		{ID: "c3", Title: "Hooked", UpdatedAt: 1, Status: "completed"},
	}})
	l := collect(t, n, "c1", "c3")
	fb, err := dialBridge(t, n, bridgeKeyHex, BridgeHello{WindowID: 1, Version: "3.23.12"})
	if err != nil {
		t.Fatal(err)
	}
	fb.send(BridgeState{Active: "c1", Generating: true, InputReady: true, Focused: true, Glass: true, GlassReady: true})
	kiroWait(t, "working", func() bool {
		return l.lastActivity("c1") == actWorking && l.hosts()[hostCursor] == hostCounts{Generating: 1}
	})
	if ui := l.data("c1", "ui"); len(ui) == 0 || ui[len(ui)-1]["generating"] != true {
		t.Fatalf("ui events %v", ui)
	}
	hook(t, n, "preToolUse", `{"conversation_id":"c3","tool_name":"Shell","tool_input":{"command":"go vet ./..."}}`)
	kiroWait(t, "the hook's tool", func() bool {
		return l.lastActivity("c3") == actTool("Shell", "go vet ./...") && l.hosts()[hostCursor] == hostCounts{Generating: 2}
	})
	for _, conv := range []string{"c1", "c2", "c3"} {
		if row := rowOf(t, n, conv); !row.Generating || row.Status != "generating" {
			t.Fatalf("%s %+v", conv, row)
		}
	}
	fb.send(BridgeState{Active: "c1", InputReady: true, Focused: true, Glass: true, GlassReady: true})
	kiroWait(t, "c1 idle", func() bool { return l.lastActivity("c1") == actNull && !n.Generating("c1") })
	if !n.Generating("c3") {
		t.Fatal("the hook's turn must still run")
	}
}

// A message for a conversation that runs out of sight waits in its queue,
// and goes out once the window says that turn is over.
func TestCursorBackgroundTurnEndLetsItsQueueGo(t *testing.T) {
	n := startBridgeNode(t)
	fb, err := dialBridge(t, n, bridgeKeyHex, BridgeHello{WindowID: 1, Version: "3.23.12"})
	if err != nil {
		t.Fatal(err)
	}
	fb.sendRaw(glassState("c1", []any{runOf("c2", "", nil)}))
	kiroWait(t, "c2 runs", func() bool { return n.Generating("c2") })
	if r := send(t, n, `{"id":"c2","text":"after the turn"}`); !r.Queued || r.Position != 1 {
		t.Fatalf("send while c2 runs: %+v", r)
	}
	// follow only asks whether Cursor would insert the message; it is not a send
	sent := func() []string {
		var out []string
		for _, op := range fb.opList() {
			if !strings.HasPrefix(op, "follow ") {
				out = append(out, op)
			}
		}
		return out
	}
	if ops := sent(); len(ops) != 0 {
		t.Fatalf("nothing may go to the window while c2 runs: %v", ops)
	}
	fb.sendRaw(glassState("c1", []any{}))
	waitFor(t, n.idleGrace+underLoad, func() bool { return len(sent()) == 1 })
	if ops := sent(); ops[0] != `submit {"conversation":"c2","text":"after the turn"}` || n.Queue.Len("c2") != 0 {
		t.Fatalf("ops %v", ops)
	}
}

// A window that says a conversation runs in it, or can no longer say what
// runs, is not reloaded; one that says nothing runs is.
func TestWindowReloadWaitsForWhatTheWindowRuns(t *testing.T) {
	n := startBridgeNode(t)
	fb, err := dialBridge(t, n, bridgeKeyHex, BridgeHello{WindowID: 1, Version: "3.23.12"})
	if err != nil {
		t.Fatal(err)
	}
	reload := func() string {
		t.Helper()
		out, err := call(t, n, actionCursorReload, ``)
		if err != nil {
			t.Fatal(err)
		}
		return out.([]WindowResult)[0].Error
	}
	fb.sendRaw(glassState("c1", []any{runOf("c2", "", nil)}))
	kiroWait(t, "c2 runs", func() bool { return n.Generating("c2") })
	if why := reload(); !strings.Contains(why, "runs in this window") {
		t.Fatalf("reload while c2 runs: %q", why)
	}
	fb.sendRaw(glassState("c3", nil)) // the script cannot read what runs now
	kiroWait(t, "the report", func() bool { return n.br.list()[0].snapshot().Active == "c3" })
	if why := reload(); !strings.Contains(why, "cannot tell") || !n.Generating("c2") {
		t.Fatalf("reload while the window cannot say: %q, c2 generating %v", why, n.Generating("c2"))
	}
	fb.sendRaw(glassState("c4", []any{}))
	kiroWait(t, "nothing runs", func() bool { return n.br.list()[0].snapshot().Active == "c4" && !n.Generating("c2") })
	if why := reload(); why != "" {
		t.Fatalf("reload with nothing running: %q", why)
	}
	if ops := fb.opList(); !slices.Equal(ops, []string{"reload {}"}) {
		t.Fatalf("ops %v", ops)
	}
}

// The window's report carries no tool output: what the node keeps of a
// running list is the conversation and the tool's one-line summary, a
// shell call's description where the call has one (Cursor's stored
// parameters name it commandDescription).
func TestCursorRunningListKeepsOnlyTheSummary(t *testing.T) {
	n := startBridgeNode(t)
	l := collect(t, n, "c2", "c3")
	fb, err := dialBridge(t, n, bridgeKeyHex, BridgeHello{WindowID: 1, Version: "3.23.12"})
	if err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("x", 400)
	fb.sendRaw(glassState("c1", []any{
		runOf("c2", "edit_file_v2", map[string]any{"path": "/w/" + long, "contents": "SYNTHETIC-FILE-CONTENT"}),
		runOf("c3", "run_terminal_command_v2", map[string]any{"commandDescription": "Sleep for 8 seconds", "command": "Start-Sleep -Seconds 8"}),
		runOf("bad:id", "Shell", map[string]any{"command": "x"}),
	}))
	kiroWait(t, "the tool", func() bool { return strings.HasPrefix(l.lastActivity("c2"), `{"kind":"tool","name":"edit_file_v2"`) })
	var a protocol.Activity
	if err := json.Unmarshal([]byte(l.lastActivity("c2")), &a); err != nil || len([]rune(a.Summary)) != 160 || strings.Contains(l.lastActivity("c2"), "SYNTHETIC") {
		t.Fatalf("activity %s", l.lastActivity("c2"))
	}
	kiroWait(t, "the shell call's description", func() bool {
		var a protocol.Activity
		return json.Unmarshal([]byte(l.lastActivity("c3")), &a) == nil &&
			a == (protocol.Activity{Kind: protocol.ActivityTool, Name: "run_terminal_command_v2", Summary: "Sleep for 8 seconds"})
	})
	kiroWait(t, "the host count", func() bool { return l.hosts()[hostCursor] == (hostCounts{Generating: 2}) })
	if n.Generating("bad:id") || l.hosts()[hostCursor] != (hostCounts{Generating: 2}) {
		t.Fatalf("an invalid id was taken: hosts %+v", l.hosts())
	}
}
