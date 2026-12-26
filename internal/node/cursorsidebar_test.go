package node

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/cursor/adapters"
	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/cursor/hooks"
	"github.com/Miks221/tether-public/internal/protocol"
)

// sideState is an agent window's idle report with front in front, focused
// or not, and side as its sidebar (nil leaves the field out); cut marks the
// sidebar incomplete.
func sideState(front string, focused bool, side map[string]string, cut bool) map[string]any {
	st := glassState(front, []any{})
	st["focused"] = focused
	if side != nil {
		st["sidebar"] = side
	}
	if cut {
		st["sidebar_incomplete"] = true
	}
	return st
}

// sideNow waits until the node's merged view of the sidebars is want.
func sideNow(t *testing.T, n *Node, want map[string]string) {
	t.Helper()
	kiroWait(t, fmt.Sprintf("sidebar %v", want), func() bool {
		n.mu.Lock()
		defer n.mu.Unlock()
		got, _, _ := n.sidebarLocked()
		return fmt.Sprint(got) == fmt.Sprint(want)
	})
}

// sideNode is a bridge node that pushes to inbox, with the conversations in
// its history so a done push counts them as the owner's.
func sideNode(t *testing.T, convs ...string) (*Node, *pushInbox, Caller) {
	t.Helper()
	n := startBridgeNode(t)
	var list []db.Conversation
	for i, id := range convs {
		list = append(list, db.Conversation{ID: id, Title: "T " + id, UpdatedAt: int64(100 - i), Status: "completed"})
	}
	n.SetHistory(&fakeHistory{list: list})
	inbox := newPushInbox(t)
	phone := pairConfirmDevice(t, n, capability.DefaultSet())
	pushTo(t, n, inbox, inbox.sub(phone.Device, "/p"))
	return n, inbox, phone
}

func sideWindow(t *testing.T, n *Node, id int) *fakeBridge {
	t.Helper()
	fb, err := dialBridge(t, n, bridgeKeyHex, BridgeHello{WindowID: id, Version: "3.32.24"})
	if err != nil {
		t.Fatal(err)
	}
	return fb
}

// noPush waits a little and checks that no more than want pushes came.
func noPush(t *testing.T, inbox *pushInbox, want int) {
	t.Helper()
	time.Sleep(200 * time.Millisecond)
	if got := len(inbox.all()); got != want {
		t.Fatalf("%d pushes, want %d:\n%s", got, want, inbox.summary())
	}
}

// Spec: the node takes valid ids with one of the four marks, at most 128
// (the smallest ids), and says the rest are cut; no field is no word.
func TestCursorSidebarOf(t *testing.T) {
	if side, cut := sidebarOf(BridgeState{}); side != nil || cut {
		t.Fatalf("no field: %v %v", side, cut)
	}
	side, cut := sidebarOf(BridgeState{Sidebar: map[string]string{
		"c1": "running", "c2": "attention", "c3": "error", "c4": "unread",
		"c5": "done", "c6": "UNREAD", "-bad": "unread", "a b": "running", strings.Repeat("x", 129): "unread",
	}})
	if cut || fmt.Sprint(side) != "map[c1:running c2:attention c3:error c4:unread]" {
		t.Fatalf("filtered %v %v", side, cut)
	}
	many := map[string]string{}
	for i := range 130 {
		many[fmt.Sprintf("c%03d", i)] = "unread"
	}
	side, cut = sidebarOf(BridgeState{Sidebar: many})
	if !cut || len(side) != maxSidebar || side["c127"] != "unread" || side["c128"] != "" {
		t.Fatalf("bounded: %d %v", len(side), cut)
	}
	if _, cut := sidebarOf(BridgeState{Sidebar: map[string]string{}, SidebarIncomplete: true}); !cut {
		t.Fatal("the script's cut stands")
	}
}

// Spec: while a window says what its sidebar shows, done follows the blue
// dot: the first report only records, a turn that ends while a background
// subagent still works (running) pushes nothing even with its stop hook,
// and the turn that lights the dot (a wake-up turn has no stop hook)
// pushes once. A cut report raises nothing, and the complete one after it
// only records.
func TestCursorSidebarPushesWhenItTurnsUnread(t *testing.T) {
	n, inbox, _ := sideNode(t, "sa", "sb", "sc", "sd")
	fb := sideWindow(t, n, 1)
	fb.sendRaw(sideState("sa", true, map[string]string{"sa": "unread"}, false))
	sideNow(t, n, map[string]string{"sa": "unread"})
	fb.sendRaw(sideState("sa", true, map[string]string{"sa": "unread", "sb": "running"}, false))
	sideNow(t, n, map[string]string{"sa": "unread", "sb": "running"})
	n.afterStop(hooks.Result{Hook: "stop", Known: true, Conversation: "sb", StopStatus: "completed"})
	n.afterStop(hooks.Result{Hook: "stop", Known: true, Conversation: "sa", StopStatus: "completed"}) // a stop hook no longer says done
	noPush(t, inbox, 0)
	fb.sendRaw(sideState("sa", true, map[string]string{"sa": "unread", "sb": "unread"}, false))
	inbox.waitPushes(t, 1)
	fb.sendRaw(sideState("sa", true, map[string]string{"sa": "unread", "sb": "unread"}, false))
	fb.sendRaw(sideState("sa", true, map[string]string{"sa": "unread", "sb": "unread", "sc": "unread"}, true))
	sideNow(t, n, map[string]string{"sa": "unread", "sb": "unread", "sc": "unread"})
	fb.sendRaw(sideState("sa", true, map[string]string{"sa": "unread", "sb": "unread", "sc": "unread"}, false))
	noPush(t, inbox, 1)
	fb.sendRaw(sideState("sa", true, map[string]string{"sa": "unread", "sb": "unread", "sc": "unread", "sd": "unread"}, false))
	inbox.waitPushes(t, 2)
	if s := inbox.summary(); s != "/p done cursor sb\n/p done cursor sd" {
		t.Fatalf("pushes:\n%s", s)
	}
}

// Spec: the conversation a window shows gets no blue dot; when it stops
// running there it is pushed, with or without the window's focus, unless
// the same report says it was stopped by hand.
func TestCursorSidebarShownConversation(t *testing.T) {
	n, inbox, _ := sideNode(t, "se", "sf", "sg")
	fb := sideWindow(t, n, 1)
	fb.sendRaw(sideState("sg", true, map[string]string{"sg": "running"}, false))
	sideNow(t, n, map[string]string{"sg": "running"})
	stopped := sideState("sg", true, map[string]string{}, false)
	stopped["composer_status"] = "aborted"
	fb.sendRaw(stopped)
	sideNow(t, n, map[string]string{})
	noPush(t, inbox, 0)
	fb.sendRaw(sideState("sf", true, map[string]string{"sf": "running"}, false))
	sideNow(t, n, map[string]string{"sf": "running"})
	fb.sendRaw(sideState("sf", true, map[string]string{}, false))
	got := inbox.waitPushes(t, 1)
	if m := got[0].msg; m.Type != "done" || m.Conv != "sf" || m.Title != "T sf" {
		t.Fatalf("push with focus %+v", m)
	}
	fb.sendRaw(sideState("se", false, map[string]string{"se": "running"}, false))
	sideNow(t, n, map[string]string{"se": "running"})
	fb.sendRaw(sideState("se", false, map[string]string{}, false))
	got = inbox.waitPushes(t, 2)
	if m := got[1].msg; m.Type != "done" || m.Conv != "se" {
		t.Fatalf("push without focus %+v", m)
	}
}

// Spec: a window that connects again starts over: its first report only
// records what it shows, so a reload does not push every blue dot again.
func TestCursorSidebarReconnectRecords(t *testing.T) {
	n, inbox, _ := sideNode(t, "sa", "sb")
	fb := sideWindow(t, n, 1)
	fb.sendRaw(sideState("sa", true, map[string]string{"sa": "running"}, false))
	sideNow(t, n, map[string]string{"sa": "running"})
	fb.c.CloseNow()
	kiroWait(t, "the window gone", func() bool { return n.br.count() == 0 && !n.sidebarLive() })
	fb = sideWindow(t, n, 1)
	fb.sendRaw(sideState("sa", true, map[string]string{"sa": "unread"}, false))
	sideNow(t, n, map[string]string{"sa": "unread"})
	noPush(t, inbox, 0)
	fb.sendRaw(sideState("sa", true, map[string]string{"sa": "unread", "sb": "unread"}, false))
	inbox.waitPushes(t, 1)
	if s := inbox.summary(); s != "/p done cursor sb" {
		t.Fatalf("pushes:\n%s", s)
	}
}

// Spec: with no window that says (an older script), done comes from the
// stop hook as before.
func TestCursorSidebarOldBridgeKeepsStopHook(t *testing.T) {
	n, inbox, _ := sideNode(t, "sa")
	fb := sideWindow(t, n, 1)
	fb.sendRaw(sideState("sa", true, nil, false))
	kiroWait(t, "the report", func() bool {
		for _, c := range n.br.list() {
			if c.snapshot().Glass {
				return true
			}
		}
		return false
	})
	if n.sidebarLive() {
		t.Fatal("no window said")
	}
	n.afterStop(hooks.Result{Hook: "stop", Known: true, Conversation: "sa", StopStatus: "completed"})
	got := inbox.waitPushes(t, 1)
	if got[0].msg.Conv != "sa" || got[0].msg.Type != "done" {
		t.Fatalf("push %+v", got[0].msg)
	}
	if row := rowOf(t, n, "sa"); row.Unread != nil {
		t.Fatalf("unread without a sidebar: %+v", row)
	}
}

// Spec: list rows follow the sidebar: running works (also with no composer
// generating: a background subagent), attention waits for an answer,
// unread is said; the host counts and conversations.changed follow. A
// conversation a cut sidebar may have left out says nothing of unread.
func TestCursorSidebarRows(t *testing.T) {
	n, _, _ := sideNode(t, "sa", "sb", "sc", "sd")
	n.mu.Lock()
	n.generating["sd"] = true // a stale hook: the complete sidebar does not name sd
	n.mu.Unlock()
	l := collect(t, n)
	if row := rowOf(t, n, "sa"); row.Unread != nil {
		t.Fatalf("no window yet: %+v", row)
	}
	fb := sideWindow(t, n, 1)
	fb.sendRaw(sideState("sd", true, map[string]string{"sa": "running", "sb": "attention", "sc": "unread"}, false))
	sideNow(t, n, map[string]string{"sa": "running", "sb": "attention", "sc": "unread"})
	want := map[string]string{
		"sa": "gen=true ask=false unread=false status=generating",
		"sb": "gen=false ask=true unread=false status=completed",
		"sc": "gen=false ask=false unread=true status=completed",
		"sd": "gen=false ask=false unread=false status=completed",
	}
	for id, w := range want {
		row := rowOf(t, n, id)
		if got := fmt.Sprintf("gen=%v ask=%v unread=%v status=%s", row.Generating, row.Asking, row.Unread != nil && *row.Unread, row.Status); row.Unread == nil || got != w {
			t.Fatalf("%s: %s, want %s", id, got, w)
		}
	}
	kiroWait(t, "the counts", func() bool { return l.hosts()[hostCursor] == hostCounts{Generating: 1, Asking: 1} })
	kiroWait(t, "unread told", func() bool { return l.changed(hostCursor, "sc") == 1 })
	fb.sendRaw(sideState("sd", true, map[string]string{"sa": "running"}, true))
	sideNow(t, n, map[string]string{"sa": "running"})
	kiroWait(t, "read told", func() bool { return l.changed(hostCursor, "sc") == 2 })
	if row := rowOf(t, n, "sc"); row.Unread != nil {
		t.Fatalf("a cut sidebar says nothing of what it leaves out: %+v", row)
	}
	if row := rowOf(t, n, "sa"); row.Unread == nil || *row.Unread {
		t.Fatalf("named in a cut sidebar: %+v", row)
	}
}

// Spec: a paired device's read with seen marks the conversation read in
// the windows that show it unread; a read without seen, from this
// computer, or from a share's guest does not, nor one already read.
func TestCursorSidebarSeenMarksRead(t *testing.T) {
	n, _, phone := sideNode(t, "sa", "sb")
	fb := sideWindow(t, n, 1)
	fb.mu.Lock()
	fb.reply = func(op string, _ json.RawMessage) (any, string) {
		if op == "mark_read" {
			return map[string]bool{"ok": true, "read": true}, ""
		}
		return map[string]bool{"done": true}, ""
	}
	fb.mu.Unlock()
	fb.sendRaw(sideState("sb", true, map[string]string{"sa": "unread"}, false))
	sideNow(t, n, map[string]string{"sa": "unread"})
	ctx := context.Background()
	reads := []struct {
		caller Caller
		args   string
	}{
		{phone, `{"id":"sa"}`},
		{Caller{}, `{"id":"sa","seen":true}`},
		{Caller{Remote: true, Device: phone.Device, Share: "sh1"}, `{"id":"sa","seen":true}`},
		{phone, `{"id":"sb","seen":true}`},
	}
	for _, r := range reads {
		if _, err := n.readConversation(ctx, r.caller, json.RawMessage(r.args)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := n.Do(ctx, guestCaller("sh1"), "conversation.read", json.RawMessage(`{"id":"sa","seen":true}`)); code(err) != protocol.CodeUnauthorized {
		t.Fatalf("guest Do: %v", err)
	}
	time.Sleep(150 * time.Millisecond)
	if ops := fb.opList(); slices.ContainsFunc(ops, func(op string) bool { return strings.HasPrefix(op, "mark_read") }) {
		t.Fatalf("marked: %v", ops)
	}
	if _, err := n.Do(ctx, phone, "conversation.read", json.RawMessage(`{"id":"sa","seen":true}`)); err != nil {
		t.Fatal(err)
	}
	kiroWait(t, "mark_read", func() bool { return slices.Contains(fb.opList(), `mark_read {"conversation":"sa"}`) })
}

// Spec: several windows merge running over unread; only the merged rising
// edge to unread pushes.
func TestCursorSidebarMergeWindows(t *testing.T) {
	n, inbox, _ := sideNode(t, "sa")
	a := sideWindow(t, n, 1)
	b := sideWindow(t, n, 2)
	a.sendRaw(sideState("sa", true, map[string]string{"sa": "running"}, false))
	sideNow(t, n, map[string]string{"sa": "running"})
	b.sendRaw(sideState("sa", true, map[string]string{"sa": "unread"}, false))
	sideNow(t, n, map[string]string{"sa": "running"})
	noPush(t, inbox, 0)
	a.sendRaw(sideState("sa", true, map[string]string{"sa": "unread"}, false))
	got := inbox.waitPushes(t, 1)
	if m := got[0].msg; m.Type != "done" || m.Conv != "sa" {
		t.Fatalf("push %+v", m)
	}
}

// Spec: while a window says, a completed front report does not push done.
func TestCursorSidebarObserveTurnNoDone(t *testing.T) {
	n, inbox, _ := sideNode(t, "sa")
	fb := sideWindow(t, n, 1)
	fb.sendRaw(sideState("sa", true, map[string]string{"sa": "running"}, false))
	sideNow(t, n, map[string]string{"sa": "running"})
	n.observeTurn("sa", true, "")
	n.observeTurn("sa", false, adapters.TurnCompleted)
	noPush(t, inbox, 0)
}

// Spec: generating/asking follow the sidebar: a stale hook that still says
// generating does not keep an unread row generating, and the done push
// still goes (convQuiet looks at the overlay).
func TestCursorSidebarUnreadClearsGenerating(t *testing.T) {
	n, inbox, _ := sideNode(t, "sa")
	n.mu.Lock()
	n.generating["sa"] = true
	n.mu.Unlock()
	fb := sideWindow(t, n, 1)
	fb.sendRaw(sideState("sa", true, map[string]string{"sa": "running"}, false))
	sideNow(t, n, map[string]string{"sa": "running"})
	fb.sendRaw(sideState("sa", true, map[string]string{"sa": "unread"}, false))
	inbox.waitPushes(t, 1)
	row := rowOf(t, n, "sa")
	if row.Generating || row.Unread == nil || !*row.Unread {
		t.Fatalf("unread row still generating: %+v", row)
	}
}

// Spec: overlaySidebar is the list's sidebarRow on every conversation in
// the host flags and in the sidebar, so a complete sidebar that does not
// name a conversation clears generating/asking; a cut one leaves it.
func TestOverlaySidebarMatchesRow(t *testing.T) {
	flags := map[string]convFlags{"sd": {generating: true}, "se": {asking: true}}
	overlaySidebar(flags, nil, false, false)
	if !flags["sd"].generating || !flags["se"].asking {
		t.Fatalf("unknown sidebar: %+v", flags)
	}
	side := map[string]string{"sa": sideRunning, "sc": sideUnread}
	flags = map[string]convFlags{"sa": {generating: true}, "sd": {generating: true}, "sc": {}}
	overlaySidebar(flags, side, true, false)
	if flags["sa"] != (convFlags{generating: true}) || flags["sc"] != (convFlags{unread: true}) {
		t.Fatalf("named: %+v", flags)
	}
	if _, ok := flags["sd"]; ok {
		t.Fatalf("unnamed complete: %+v", flags["sd"])
	}
	flags = map[string]convFlags{"sd": {generating: true}}
	overlaySidebar(flags, map[string]string{"sa": sideRunning}, true, true)
	if !flags["sd"].generating {
		t.Fatal("unnamed cut dropped generating")
	}
}
