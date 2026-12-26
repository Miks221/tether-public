//go:build uicheck

package node

import (
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/kiro"
)

// What the node cut from an approval was not seen whole, and a person does not
// approve from the phone what they have not seen whole: the card says so, and
// only rejecting is left. What came whole is approved as always, and only
// "allow once" is the strong button.
func TestPWAKiroAskCutIsNotApprovedFromHere(t *testing.T) {
	p := pairedHostsPage(t)
	p.grants([]capability.Action{capability.KiroInteractionRespond}, nil)
	p.open("#/kiro/" + hostKiroA)

	p.announce(hostKiroA, approval("tc-cut", "Run shell command", strings.Repeat("a", 500)))
	p.announce(hostKiroA, approval("tc-wide", "Run shell command", strings.Repeat("好", 166)))
	p.announce(hostKiroA, approval("tc-whole", "Run shell command", strings.Repeat("b", 400)))
	p.announce(hostKiroA, kiro.Ask{ToolCallID: "tc-always", Kind: kiro.AskPermission, Tool: "execute", Title: "Run shell command", Detail: "ls", Options: []kiro.Option{
		{ID: "allow_once", Name: "Allow once", Kind: "allow_once"},
		{ID: "allow_always", Name: "Always allow", Kind: "allow_always"},
		{ID: "reject_once", Name: "Reject", Kind: "reject_once"},
	}})
	// one the node says it cut (an event only: no read comes after it to take it away)
	p.emit(hostKiroA, map[string]any{"type": "kiro", "ask": map[string]any{
		"tool_call_id": "tc-said", "kind": "permission", "tool": "execute", "title": "Run shell command", "detail": "short", "shortened": true,
		"options": []map[string]string{{"id": "allow_once", "name": "Allow once", "kind": "allow_once"}, {"id": "reject_once", "name": "Reject", "kind": "reject_once"}},
	}})
	p.until("five cards", `document.querySelectorAll("#asks .card").length === 5`, uiWait)

	type card struct {
		Warn, AllowOff, RejectOn bool
		Strong                   int
	}
	state := func(id string) card {
		t.Helper()
		var c card
		p.evalInto(`((c) => ({ warn: !!c.querySelector(".ask-warn"), allowOff: [...c.querySelectorAll(".btn")].filter((b) => b.textContent !== "Reject").every((b) => b.disabled), rejectOn: [...c.querySelectorAll(".btn")].filter((b) => b.textContent === "Reject").every((b) => !b.disabled), strong: c.querySelectorAll(".btn.primary").length }))(document.querySelector('#asks [data-ask="`+id+`"]'))`, &c)
		return c
	}
	for _, id := range []string{"tc-cut", "tc-wide", "tc-said"} {
		if c := state(id); !c.Warn || !c.AllowOff || !c.RejectOn {
			t.Errorf("%s was not seen whole: %+v, want the warning, nothing to allow with, and Reject", id, c)
		}
	}
	if c := state("tc-whole"); c.Warn || c.AllowOff || !c.RejectOn || c.Strong != 1 {
		t.Errorf("a command seen whole: %+v, want no warning and one strong button", c)
	}
	if c := state("tc-always"); c.Warn || c.Strong != 1 {
		t.Errorf("an approval with a standing option: %+v, want one strong button (allow once)", c)
	}
	var strong string
	p.evalInto(`document.querySelector('#asks [data-ask="tc-always"] .btn.primary').textContent`, &strong)
	if strong != "Allow once" {
		t.Errorf("the strong button is %q, want Allow once", strong)
	}

	// a tap on what is disabled sends nothing; rejecting is possible; what came whole is approved
	p.eval(`(document.querySelector('#asks [data-ask="tc-wide"] .btn.primary').click(), true)`)
	p.noAction()
	p.click("reject the cut command", `#asks [data-ask="tc-cut"] .btn`, "Reject")
	a := p.wantAction("kiro.interaction.respond", "tool_call_id", "tc-cut")
	if a.args["option_id"] != "reject_once" {
		t.Fatalf("rejecting sent %+v", a)
	}
	p.until("the rejected card is gone", `!document.querySelector('#asks [data-ask="tc-cut"]')`, uiWait)
	p.click("allow the whole one", `#asks [data-ask="tc-whole"] .btn`, "Allow once")
	if a := p.wantAction("kiro.interaction.respond", "tool_call_id", "tc-whole"); a.args["option_id"] != "allow_once" {
		t.Fatalf("allowing sent %+v", a)
	}

	for _, width := range []int{320, 375} {
		p.viewport(width, 667)
		for _, issue := range p.layout(width) {
			t.Errorf("approvals with a warning at %d: %s", width, issue)
		}
		p.screenshot(filepath.Join(screenshotDir(t), fmt.Sprintf("ask-cut-%d.png", width)), width, 667)
	}
	p.viewport(390, 844)
	p.clean("an approval that was cut")
}

// A read that went out before the first one landed (a live event came first)
// is answered with the latest page, which the first read has shown: what was
// shown is not shown again.
func TestPWAHostsAnEarlyPullDoesNotRepeatMessages(t *testing.T) {
	p := pairedHostsPage(t)
	// the conversation went to work a moment ago: the node replays that event to a page that subscribes
	p.emit(hostKiroA, map[string]any{"type": "kiro", "generating": true, "status": "in_progress"})
	// both reads are held at the node: the page's first read, and the pull the replayed event makes before it lands
	first, pulls := make(chan struct{}), make(chan struct{})
	releaseFirst, releasePulls := sync.OnceFunc(func() { close(first) }), sync.OnceFunc(func() { close(pulls) })
	defer releaseFirst()
	defer releasePulls()
	p.rig.mu.Lock()
	p.rig.holdFirst, p.rig.holdPulls = first, pulls
	p.rig.mu.Unlock()

	p.eval(`(location.hash = "#/kiro/` + hostKiroA + `", true)`)
	for _, seen := range []chan struct{}{p.rig.firstSeen, p.rig.pulled} {
		select {
		case <-seen:
		case <-time.After(uiWait):
			t.Fatalf("the node did not see both the first read and the pull; %s", p.state())
		}
	}
	releaseFirst() // the first read lands, then the pull answers with the latest page: the two it already shows
	p.until("the first read is shown", `document.querySelectorAll("#thread .bubble").length === 2`, uiWait)
	releasePulls()
	time.Sleep(600 * time.Millisecond)
	var n int
	p.evalInto(`document.querySelectorAll("#thread .bubble").length`, &n)
	if n != 2 {
		t.Fatalf("the thread shows %d messages, want 2: what the first read showed was shown again", n)
	}
	p.clean("an early pull")
}

// toolHistory is a made-up conversation of 60 messages where the tool calls
// at rows from..to are the ones to look at.
func toolHistory(tools ...int64) []db.Bubble {
	now := time.Now().UnixMilli()
	isTool := map[int64]bool{}
	for _, row := range tools {
		isTool[row] = true
	}
	var out []db.Bubble
	for id := int64(1); id <= 60; id++ {
		b := db.Bubble{ID: fmt.Sprintf("b%d", id), RowID: id, CreatedAt: now - (61-id)*1000}
		switch {
		case isTool[id]:
			b.Role, b.Tool = "tool", &db.ToolCall{Name: "shell", Summary: fmt.Sprintf("synthetic step %d", id), Status: "completed"}
		case id%2 == 1:
			b.Role, b.Text = "user", fmt.Sprintf("synthetic question %d", id)
		default:
			b.Role, b.Text = "assistant", fmt.Sprintf("synthetic answer %d", id)
		}
		out = append(out, b)
	}
	return out
}

// Older messages are loaded a page at a time; tool calls at the end of the
// older page continue into the ones the thread starts with, as one run (which
// then sits where the two pages meet).
func TestPWAHostsOlderMessagesJoinTheRun(t *testing.T) {
	p := pairedHostsPage(t)
	p.rig.mu.Lock()
	// the latest page starts at row 21: A has two plain rows at its start, B a run of three
	p.rig.history[hostCodexA] = toolHistory(19, 20, 21, 22)
	p.rig.history[hostCodexB] = toolHistory(19, 20, 21, 22, 23)
	p.rig.mu.Unlock()
	p.pickHost("codex")
	p.until("the list", `document.querySelectorAll("#conv-list a.conv").length === 2`, uiWait)

	for _, tc := range []struct {
		id, wantStart string
		plainBefore   int
	}{
		{hostCodexA, "已运行4 条命令", 2},
		{hostCodexB, "已运行5 条命令", 0},
	} {
		p.eval(`(location.hash = "#/codex/` + tc.id + `", true)`)
		p.until("the latest page", `document.querySelectorAll("#thread .bubble").length === 40`, uiWait)
		var plain int
		p.evalInto(`document.querySelectorAll("#thread > .bubble.tool").length`, &plain)
		if tc.id == hostCodexA && plain != tc.plainBefore {
			t.Fatalf("the latest page starts with %d plain tool rows, want %d", plain, tc.plainBefore)
		}
		// the page scrolls to the newest line once its own read lands; there is no button for older messages,
		// scrolling up to the top loads them
		p.until("settled at the newest", `document.querySelector(".conversation-scroll").scrollTop > 0 && !document.querySelector(".conversation-scroll > button")`, uiWait)
		p.eval(scrollThreadUp)
		p.until("all sixty", `document.querySelectorAll("#thread .bubble").length === 60`, uiWait)
		// the one run, in the middle of the thread now, holds the calls of both pages
		p.until("one run holds them all", `document.querySelectorAll("#thread > details.tool-run").length === 1 && document.querySelector("#thread > details.tool-run > summary").textContent === `+jsonString(tc.wantStart), uiWait)
		// loading earlier stays with the message that was on screen: the run, where the two pages meet, is near the top, and the view is not back at the start
		p.until("the join stays on screen", `(() => { const s = document.querySelector(".conversation-scroll"), r = document.querySelector("#thread > details.tool-run"); const top = r.getBoundingClientRect().top - s.getBoundingClientRect().top; return s.scrollTop > 80 && top > -48 && top < 200; })()`, uiWait)
		p.evalInto(`document.querySelectorAll("#thread > .bubble.tool").length`, &plain)
		if plain != 0 {
			t.Errorf("%s: %d tool rows stayed plain at the page boundary", tc.id, plain)
		}
		p.eval(`(location.hash = "#/", true)`)
		p.until("back on the list", `location.hash === "#/"`, uiWait)
	}
	p.clean("older messages join the run")
}

// scrollThreadUp takes the thread to its top the way a reader's scroll does,
// upward: that loads the earlier page (there is no button for it).
const scrollThreadUp = `((s) => { s.scrollTop = 0; return true; })(document.querySelector(".conversation-scroll"))`

// A device that may read a host's list but not its conversations is refused
// once, not five times; what the page says on opening one is what to run.
func TestPWAHostsReadRefusedSaysWhatToRun(t *testing.T) {
	p := pairedHostsPage(t)
	p.grants(nil, []capability.Action{capability.CodexConversationRead})
	p.rig.mu.Lock()
	p.rig.lists["codex"] = manyConversations("codex", 9)
	p.rig.mu.Unlock()
	p.pickHost("codex")
	p.until("the list", `document.querySelectorAll("#conv-list a.conv").length === 9`, uiWait)
	p.until("the first read was refused", `window.__tetherActions.filter((a) => a === "codex.conversation.read").length === 1`, uiWait)
	time.Sleep(500 * time.Millisecond)
	if got := p.asked("codex.conversation.read"); got != 1 {
		t.Fatalf("the prefetch asked for %d reads of a host that refuses them, want 1", got)
	}
	p.click("open one", `#conv-list a.conv`, "")
	p.until("what to run, on the page", `document.getElementById("thread").textContent.includes("tether devices grant `+p.device+` codex.conversation.read")`, uiWait)
	if got := p.asked("codex.conversation.read"); got != 1 {
		t.Fatalf("opening a conversation asked again: %d reads", got)
	}
	p.clean("a read that was refused")
}

// A stop that finds nothing running says so, and takes the bar down.
func TestPWAHostsStopFindsNothingRunning(t *testing.T) {
	p := pairedHostsPage(t)
	p.open("#/codex/" + hostCodexA)
	p.emit(hostCodexA, map[string]any{"type": "codex", "generating": true, "last_rowid": 3})
	p.until("generating", `!document.getElementById("gen-bar").hidden && !document.getElementById("stop").hidden`, uiWait)
	p.rig.idle.Store(true)
	p.click("stop", "#stop", "停止")
	p.wantAction("codex.conversation.interrupt", "id", hostCodexA)
	p.until("said, and the bar is down", toastHas("现在没有在生成")+` && document.getElementById("gen-bar").hidden && document.getElementById("stop").hidden`, uiWait)
	p.clean("stop with nothing running")
}

// What a device was refused may have been granted since: tapping again after
// granting works without opening the page again, whatever the page had
// learned; and what the page asks for by itself is asked again once it comes
// back into view.
func TestPWAKiroGrantThenTapAgain(t *testing.T) {
	p := pairedHostsPage(t)
	p.grants(nil, []capability.Action{capability.KiroInteractionRespond, capability.KiroConversationsList})
	p.open("#/kiro/" + hostKiroA)
	p.announce(hostKiroA, approval("tc-1", "Run shell command", ""))
	p.until("a card", `!!document.querySelector('#asks [data-ask="tc-1"]')`, uiWait)

	// refused: it says what to run; granted on the computer; the same tap now goes through
	p.click("allow", `#asks [data-ask="tc-1"] .btn`, "Allow once")
	p.until("what to run", toastHas("tether devices grant "+p.device+" kiro.interaction.respond"), uiWait)
	p.grants([]capability.Action{capability.KiroInteractionRespond}, nil)
	p.click("allow again", `#asks [data-ask="tc-1"] .btn`, "Allow once")
	p.wantAction("kiro.interaction.respond", "tool_call_id", "tc-1")
	p.until("answered", `!document.querySelector('#asks [data-ask="tc-1"]')`, uiWait)

	// the list of the host was refused too: the page's own refresh does not ask again, until the page is seen again
	p.click("back", "#view .head a", "返回")
	p.pickHost("kiro")
	command := "tether devices grant " + p.device + " kiro.conversations.list"
	p.until("the list says what to run", `document.getElementById("conv-list").textContent.includes(`+jsonString(command)+`)`, uiWait)
	listed := p.asked("kiro.conversations.list")
	p.grants([]capability.Action{capability.KiroConversationsList}, nil)
	p.click("refresh", "#view .list-head > .btn[aria-label='刷新']", "")
	time.Sleep(300 * time.Millisecond)
	if got := p.asked("kiro.conversations.list"); got != listed {
		t.Fatalf("the list was asked for again by the page (%d requests, %d before) although it was refused", got, listed)
	}
	p.eval(`(document.dispatchEvent(new Event("visibilitychange")), true)`)
	p.click("refresh after coming back", "#view .list-head > .btn[aria-label='刷新']", "")
	p.until("the list", `document.querySelectorAll("#conv-list a.conv").length === 2`, uiWait)
	p.clean("grant, then tap again")
}

// One conversation id can name a conversation of Cursor and one of Codex: the
// two routes show their own messages and titles, in whichever order they are
// opened.
func TestPWAHostsOneIdInTwoHostsStaysApart(t *testing.T) {
	p := pairedHostsPage(t)
	now := time.Now().UnixMilli()
	p.rig.mu.Lock()
	p.rig.lists["codex"] = []db.Conversation{{ID: uiConv, Title: "Synthetic codex twin", Workspace: "/synthetic/twin", UpdatedAt: now, Status: "completed"}}
	p.rig.history[uiConv] = []db.Bubble{
		{ID: "u1", RowID: 1, Role: "user", Text: "synthetic codex twin question", CreatedAt: now - 60_000},
		{ID: "a1", RowID: 2, Role: "assistant", Text: "synthetic codex twin answer", CreatedAt: now - 50_000},
	}
	p.rig.mu.Unlock()
	const cursorTitle, codexTitle = "Synthetic alpha title", "Synthetic codex twin"
	thread := `document.getElementById("thread").textContent`
	title := `document.querySelector("#view h1").textContent`

	for round := 0; round < 2; round++ {
		// Cursor's
		p.pickHost("cursor")
		p.click("open Cursor's", `#conv-list a.conv[href="#/c/`+uiConv+`"]`, "")
		p.until("Cursor's messages and title", `location.hash === "#/c/`+uiConv+`" && `+thread+`.includes(`+jsonString(uiUser)+`) && !`+thread+`.includes("codex twin") && `+title+` === `+jsonString(cursorTitle), uiWait)
		p.click("back", "#view .head a", "返回")
		p.until("the list", `location.hash === "#/"`, uiWait)
		// Codex's
		p.pickHost("codex")
		p.click("open Codex's", `#conv-list a.conv[href="#/codex/`+uiConv+`"]`, "")
		p.until("Codex's messages and title", `location.hash === "#/codex/`+uiConv+`" && `+thread+`.includes("synthetic codex twin question") && !`+thread+`.includes(`+jsonString(uiUser)+`) && `+title+` === `+jsonString(codexTitle), uiWait)
		p.click("back", "#view .head a", "返回")
		p.until("the list", `location.hash === "#/"`, uiWait)
	}
	p.clean("one id in two hosts")
}

// cachedThread is a condition: the page has the conversation's thread in its cache.
func cachedThread(host, id string) string {
	return `(() => { const c = JSON.parse(localStorage.getItem("tether.cache.v1") || "{}"); return Object.values(c).some((n) => !!n.hosts?.` + host + `?.threads?.[` + jsonString(id) + `]); })()`
}

// A conversation is painted from the cache first, and the page read a moment
// later says the same: what the person did meanwhile stays. A run they opened
// stays open; older messages they loaded stay, and are not asked for again.
func TestPWAHostsTheFreshPageDoesNotUndoWhatThePersonDid(t *testing.T) {
	p := pairedHostsPage(t)
	p.rig.mu.Lock()
	p.rig.history[hostCodexA] = codexLongThread()
	p.rig.history[hostCodexB] = toolHistory(19, 20, 21, 22)
	// the page reads ahead the conversations that are not running
	p.rig.lists["codex"][1].Generating, p.rig.lists["codex"][1].Status = false, "completed"
	p.rig.mu.Unlock()
	p.pickHost("codex")
	p.until("the list", `document.querySelectorAll("#conv-list a.conv").length === 2`, uiWait)
	p.until("the first conversation is cached", cachedThread("codex", hostCodexA), uiWait)

	hold := func() (release func()) {
		first := make(chan struct{})
		release = sync.OnceFunc(func() { close(first) })
		p.rig.mu.Lock()
		p.rig.holdFirst = first
		p.rig.mu.Unlock()
		t.Cleanup(release)
		return release
	}
	seen := func() {
		select {
		case <-p.rig.firstSeen:
		case <-time.After(uiWait):
			t.Fatalf("the page did not read the conversation; %s", p.state())
		}
	}

	// a run the person opened while the page reads the conversation again
	release := hold()
	p.eval(`(location.hash = "#/codex/` + hostCodexA + `", true)`)
	p.until("painted from the cache", `document.querySelectorAll("#thread .bubble").length === 10`, uiWait)
	seen()
	p.click("open the run", "#thread details.tool-run > summary", "")
	p.until("opened", `document.querySelector("#thread details.tool-run").open`, uiWait)
	release()
	time.Sleep(700 * time.Millisecond)
	p.until("still open after the page read", `document.querySelector("#thread details.tool-run").open && document.querySelectorAll("#thread .bubble").length === 10`, uiWait)
	p.eval(`(location.hash = "#/", true)`)
	p.until("the list", `location.hash === "#/"`, uiWait)

	// older messages the person loaded while it reads
	p.until("the second conversation is cached", cachedThread("codex", hostCodexB), uiWait)
	p.rig.mu.Lock()
	p.rig.holdFirst = nil
	p.rig.mu.Unlock()
	release = hold()
	p.eval(`(location.hash = "#/codex/` + hostCodexB + `", true)`)
	p.until("painted from the cache", `document.querySelectorAll("#thread .bubble").length === 40`, uiWait)
	seen()
	p.until("at the newest", `document.querySelector(".conversation-scroll").scrollTop > 0`, uiWait)
	p.eval(scrollThreadUp)
	p.until("all sixty", `document.querySelectorAll("#thread .bubble").length === 60`, uiWait)
	release()
	time.Sleep(700 * time.Millisecond)
	p.until("still sixty, and nothing older to ask for", `document.querySelectorAll("#thread .bubble").length === 60 && document.querySelector(".conversation-scroll > .older").hidden`, uiWait)
	p.clean("the fresh page")
}
