//go:build uicheck

package node

import (
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/protocol"
)

// TestPWASideChats: the subagents at work, the terminals left running and
// the side chats are Cursor's chips between the queue and the composer. A
// chip opens its list in a card in the queue's place (a terminal's with its
// run time going), × closes it, and a conversation row covers the one on
// show. 主对话 returns to the parent. 返回 still leaves for the list. A swipe to the left steps back one level: the side chat or the
// subagent returns to the conversation it belongs to, and that conversation
// returns to the list.
func TestPWASideChats(t *testing.T) {
	exe := findBrowser(t)
	n, _ := startBridgeNodeLogs(t)
	n.SetCursor(&fakeCursor{running: true, pid: 4242})
	hist := newUIHistory()
	const (
		sideText = "synthetic side bubble"
		taskText = "synthetic task bubble"
		sideName = "Synthetic side title that is long enough to need an ellipsis on a narrow phone"
	)
	now := time.Now().UnixMilli()
	hist.bubbles["c-side"] = []db.Bubble{{ID: "s1", RowID: 1, Role: "user", Text: sideText, CreatedAt: now}}
	hist.bubbles["c-task"] = []db.Bubble{{ID: "k1", RowID: 1, Role: "user", Text: taskText, CreatedAt: now}}
	for i := 0; i < 24; i++ {
		hist.bubbles[uiConv] = append(hist.bubbles[uiConv], db.Bubble{ID: "pad-" + string(rune('a'+i)), RowID: int64(10 + i), Role: "assistant", Text: "synthetic padding line", CreatedAt: now})
	}
	hist.related = map[string]db.Related{
		uiConv: {Items: []db.RelatedItem{
			{ID: "c-side", Title: sideName, Kind: "side"},
			{ID: "c-task", Title: "Synthetic task", Kind: "subagent", Generating: true},
			{ID: "c-done", Title: "Synthetic finished task", Kind: "subagent"},
		}},
		"c-side": {Title: "Synthetic side", Kind: "side", Parent: &db.RelatedItem{ID: uiConv, Title: "Synthetic alpha title"}},
		"c-task": {Title: "Synthetic task", Kind: "subagent", Parent: &db.RelatedItem{ID: uiConv, Title: "Synthetic alpha title"}},
	}
	n.SetHistory(hist)
	if _, _, err := n.Queue.EnqueueFor("", uiConv, "synthetic queued line", "local", "", "", time.Now()); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(n.rem)
	t.Cleanup(srv.Close)
	p := launchBrowser(t, exe).openPage(t)
	p.viewport(390, 844)
	p.navigate(srv.URL + "/")
	p.until("pairing page", `document.querySelector("#view h1")?.textContent === "配对这台设备"`, uiWait)
	res, err := call(t, n, "pair.issue", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	p.fill("code", "#code", res.(map[string]any)["code"].(string))
	p.click("pair", "#view button[type=submit]", "配对")
	p.until("list", `location.hash === "#/" && document.querySelector("#tabs a")`, uiWait)
	p.click("open", `#conv-list a.conv[href="#/c/c-alpha"]`, "")
	p.until("conversation", `location.hash === "#/c/c-alpha" && document.getElementById("thread")?.dataset.loaded === "true"`, uiWait)

	const chips = `[...document.querySelectorAll("#kin .dock-chip")].map((e) => e.textContent.trim()).join("|")`
	const panel = `document.querySelector("#kin .dock-panel")`
	const queueShown = `getComputedStyle(document.getElementById("queue")).display !== "none" && !document.getElementById("queue").hidden`
	p.until("folded chips", `!document.getElementById("kin").hidden && `+chips+` === "Working 1|1 Side Chat" && [...document.querySelectorAll("#kin .dock-chip")].every((e) => e.getAttribute("aria-pressed") === "false") && !`+panel+` && !document.querySelector("a.kin-main")`, uiWait)
	// only the subagent that runs counts, with the dot grid of Cursor's Working chip; the side chat has no mark
	p.until("the Working chip", `(() => {
	  const [work, side] = document.querySelectorAll("#kin .dock-chip");
	  const dots = [...work.querySelectorAll(":scope > svg.work-dots > circle")];
	  return dots.length === 9 && dots.map((d) => getComputedStyle(d).animationName).join() === "work-dot-1,work-dot-2,work-dot-3,work-dot-4,work-dot-5,work-dot-6,work-dot-7,work-dot-8,work-dot-9"
	    && getComputedStyle(dots[0]).animationDuration === "1.4s" && /^steps\(1(, end)?\)$/.test(getComputedStyle(dots[0]).animationTimingFunction)
	    && !side.querySelector(".work-dots, .work-mark, .ui-icon");
	})()`, uiWait)
	// stacked above the composer, each full width: the queue, then the chips right over the composer;
	// they stay there while the thread scrolls
	p.until("queue and chips stay pinned", `(() => {
	  const q = document.getElementById("queue"), k = document.getElementById("kin"), s = document.querySelector(".conversation-scroll"), c = document.querySelector(".composer");
	  if (!q || q.hidden || !k || k.hidden || !s || !c || q.closest(".conversation-scroll") || k.closest(".conversation-scroll")) return false;
	  const bq = q.getBoundingClientRect(), bk = k.getBoundingClientRect(), bc = c.getBoundingClientRect();
	  const stacked = bq.bottom <= bk.top + 0.5 && bk.bottom <= bc.top + 0.5 && Math.abs(bq.width - bk.width) < 1 && Math.abs(bk.width - bc.width) < 1;
	  s.scrollTop = s.scrollHeight;
	  const aq = q.getBoundingClientRect(), ak = k.getBoundingClientRect();
	  return stacked && s.scrollTop > 0 && Math.abs(aq.top - bq.top) < 1 && Math.abs(ak.top - bk.top) < 1;
	})()`, uiWait)
	if issues := p.layout(390); len(issues) > 0 {
		t.Fatalf("folded layout: %s", issues)
	}
	shots := screenshotDir(t)
	p.screenshot(filepath.Join(shots, "side-folded-390.png"), 390, 844)

	// a terminal the agent left running: the window reports it, the chip comes, and its list runs the clock
	fb, err := dialBridge(t, n, bridgeKeyHex, BridgeHello{WindowID: 1, Version: "3.23.12"})
	if err != nil {
		t.Fatal(err)
	}
	window := BridgeState{Glass: true, GlassReady: true, InputReady: true, Terminals: []CursorTerminal{{
		Conversation: uiConv, ID: "tc-serve", StartedAt: time.Now().Add(-(50*time.Minute + 44*time.Second)).UnixMilli(),
		Args: map[string]string{"commandDescription": "Run WeClone style distillation locally", "command": "python distill.py --local"},
	}}}
	fb.send(window)
	p.until("the Terminal chip", chips+` === "Working 1|1 Terminal|1 Side Chat" && document.querySelector('#kin .dock-chip[data-kind="terminal"] > .icon-terminal')`, uiWait)
	// the list floats over the thread and the queue: nothing under it moves
	p.eval(`window.__dock = [document.getElementById("queue").getBoundingClientRect().top, document.querySelector(".conversation-scroll").getBoundingClientRect().height, document.querySelector(".composer").getBoundingClientRect().top]`)
	p.click("open the terminals", "#kin .dock-chip", "1 Terminal")
	p.until("the terminal is listed over the queue", `(() => {
	  const box = `+panel+`, row = box?.querySelector(".terminal-row"), time = row?.querySelector("time");
	  const now = [document.getElementById("queue").getBoundingClientRect().top, document.querySelector(".conversation-scroll").getBoundingClientRect().height, document.querySelector(".composer").getBoundingClientRect().top];
	  return box?.dataset.kind === "terminal" && box.querySelector("h2")?.textContent === "1 Terminal Running" && row.querySelector(".icon-terminal")
	    && row.querySelector(".kin-label")?.textContent === "Run WeClone style distillation locally" && row.title === "python distill.py --local"
	    && /^50m 4\ds$/.test(time?.textContent || "") && document.querySelector('#kin .dock-chip[aria-pressed="true"]')?.textContent.trim() === "1 Terminal"
	    && `+queueShown+` && getComputedStyle(box).position === "absolute" && box.getAnimations().length === 0
	    && now.every((v, i) => Math.abs(v - window.__dock[i]) < 0.5)
	    && box.getBoundingClientRect().bottom <= document.querySelector(".dock-chips").getBoundingClientRect().top + 0.5;
	})()`, uiWait)
	// a tap on the thread closes it, and it goes out the way it came
	p.eval(`document.querySelector(".conversation-scroll").dispatchEvent(new PointerEvent("pointerdown", { bubbles: true }))`)
	p.until("a tap outside folds it", `(() => { const b = document.querySelector("#kin .dock-panel"); return !b || b.hasAttribute("data-leave"); })() && [...document.querySelectorAll("#kin .dock-chip")].every((e) => e.getAttribute("aria-pressed") === "false")`, uiWait)
	p.until("and it is gone", `!document.querySelector("#kin .dock-panel")`, uiWait)
	p.click("open the terminals again", "#kin .dock-chip", "1 Terminal")
	p.until("the terminal list is back", `document.querySelector("#kin .dock-panel[data-kind=terminal]:not([data-leave])")`, uiWait)
	var first string
	p.evalInto(`document.querySelector("#kin .terminal-row time").textContent`, &first)
	p.until("the clock runs", `document.querySelector("#kin .terminal-row time")?.textContent !== `+jsonString(first), 3*time.Second)
	// at most a third of the phone's height, the rest scrolls inside
	p.until("the card's height is capped", `(() => { const m = parseFloat(getComputedStyle(`+panel+`).maxHeight); return m > 0 && m <= innerHeight * 0.34 + 1 && getComputedStyle(document.querySelector("#kin .dock-list")).overflowY === "auto"; })()`, uiWait)
	if issues := p.layout(390); len(issues) > 0 {
		t.Fatalf("terminal layout: %s", issues)
	}
	p.screenshot(filepath.Join(shots, "terminal-open-390.png"), 390, 844)
	p.click("close the card", "#kin .dock-close", "收起")
	p.until("the queue is back", `!`+panel+` && `+queueShown+` && [...document.querySelectorAll("#kin .dock-chip")].every((e) => e.getAttribute("aria-pressed") === "false")`, uiWait)

	p.click("open the side chats", "#kin .dock-chip", "1 Side Chat")
	p.until("the side chat is listed", `(() => { const box = `+panel+`; return box?.dataset.kind === "side" && box.querySelector("h2")?.textContent === "1 Side Chat" && box.querySelector("a.dock-row")?.textContent.trim() === `+jsonString(sideName)+` && location.hash === "#/c/c-alpha"; })()`, uiWait)
	p.click("fold side chats", "#kin .dock-chip", "1 Side Chat")
	p.until("folded again", `!`+panel+` && location.hash === "#/c/c-alpha"`, uiWait)

	p.click("open the side chats again", "#kin .dock-chip", "1 Side Chat")
	p.until("the side chat is listed again", `document.querySelector("#kin a.dock-row")?.textContent.trim() === `+jsonString(sideName), uiWait)
	if issues := p.layout(390); len(issues) > 0 {
		t.Fatalf("open layout: %s", issues)
	}
	p.screenshot(filepath.Join(shots, "side-open-390.png"), 390, 844)
	p.viewport(320, 568)
	if issues := p.layout(320); len(issues) > 0 {
		t.Fatalf("narrow layout: %s", issues)
	}
	p.viewport(768, 1024)
	if issues := p.layout(768); len(issues) > 0 {
		t.Fatalf("wide layout: %s", issues)
	}
	p.viewport(390, 844)

	p.click("open the side chat", "#kin a.dock-row", sideName)
	p.until("the side chat covers this one", `location.hash === "#/c/c-side" && (document.querySelector("#thread .bubble.user")?.textContent || "").includes(`+jsonString(sideText)+`) && !(document.getElementById("thread")?.textContent || "").includes(`+jsonString(uiUser)+`) && document.querySelector("#view h1")?.textContent === "Synthetic side" && document.querySelector("a.kin-main")?.getAttribute("href") === "#/c/c-alpha" && document.querySelector("a.kin-main")?.getAttribute("aria-label") === "切换主对话" && document.querySelector("a.back")?.getAttribute("href") === "#/" && document.getElementById("kin").hidden`, uiWait)
	if issues := p.layout(390); len(issues) > 0 {
		t.Fatalf("side layout: %s", issues)
	}

	p.click("back to the main conversation", "a.kin-main", "主对话")
	p.until("the main conversation is back", `location.hash === "#/c/c-alpha" && (document.querySelector("#thread .bubble.user")?.textContent || "").includes(`+jsonString(uiUser)+`) && `+chips+` === "Working 1|1 Terminal|1 Side Chat" && !document.querySelector("a.kin-main")`, uiWait)
	// the terminal ends: its chip goes
	window.Terminals = []CursorTerminal{}
	fb.send(window)
	p.until("the terminal ended", chips+` === "Working 1|1 Side Chat"`, uiWait)

	p.click("open the subagents", "#kin .dock-chip", "Working 1")
	p.until("the running subagent is listed, the finished one is not", `(() => { const box = `+panel+`; return box?.querySelector("h2")?.textContent === "1 Working" && box.querySelector("a.dock-row")?.textContent.trim() === "Synthetic task" && box.querySelector("a.dock-row > .work-mark") && !(document.getElementById("kin").textContent || "").includes("Synthetic finished task"); })()`, uiWait)
	p.click("open the subagent", "#kin a.dock-row", "Synthetic task")
	p.until("the subagent covers this one", `location.hash === "#/c/c-task" && (document.querySelector("#thread .bubble.user")?.textContent || "").includes(`+jsonString(taskText)+`) && document.querySelector("a.kin-main") && document.querySelector("a.back")?.getAttribute("href") === "#/"`, uiWait)

	p.touchScreen()
	swipeLeft := func(sel string) {
		t.Helper()
		var xy struct{ X, Y float64 }
		p.evalInto(`((r) => ({ x: r.left + Math.min(r.width / 2, 180), y: r.top + Math.min(48, r.height / 2) }))(document.querySelector(`+jsonString(sel)+`).getBoundingClientRect())`, &xy)
		f := p.down(xy.X, xy.Y)
		f.to(xy.X-170, xy.Y+2, 160*time.Millisecond, 8)
		f.up(180 * time.Millisecond)
	}
	p.eval(`(document.querySelector("#thread .bubble:last-of-type").scrollIntoView({ block: "center" }), true)`)
	swipeLeft("#thread .bubble:last-of-type")
	p.until("a left swipe returns to the main conversation", `location.hash === "#/c/c-alpha" && (document.querySelector("#thread .bubble.user")?.textContent || "").includes(`+jsonString(uiUser)+`) && !document.querySelector("a.kin-main")`, uiWait)
	p.eval(`(document.querySelector("#thread .bubble:last-of-type").scrollIntoView({ block: "center" }), true)`)
	swipeLeft("#thread .bubble:last-of-type")
	p.until("a left swipe returns to the list", `location.hash === "#/" && document.querySelector('#conv-list a.conv[href="#/c/c-alpha"]') && !document.getElementById("kin")`, uiWait)

	// the open side chat is kept with the thread, so it is there before the read; a finished subagent is not
	p.until("the side chat is cached", `(() => {
	  const raw = localStorage.getItem("tether.cache.v1") || "";
	  return raw.includes('"related":{"items":[{"id":"c-side","title":'+JSON.stringify(`+jsonString(sideName)+`)+',"kind":"side"}]}') && !raw.includes("c-done");
	})()`, uiWait)

	// closed in Cursor while the conversation is on show: the chip goes without a turn of this conversation
	p.click("open again", `#conv-list a.conv[href="#/c/c-alpha"]`, "")
	p.until("the chips are back", chips+` === "Working 1|1 Side Chat"`, uiWait)
	open := hist.related[uiConv]
	hist.setRelated(uiConv, db.Related{Items: open.Items[1:]})
	changed := func() {
		n.EmitData(protocol.EventConversationsChanged, "", map[string]any{"ids": []string{"c-side"}})
	}
	changed()
	p.until("the closed side chat goes", chips+` === "Working 1"`, uiWait)
	hist.setRelated(uiConv, db.Related{Items: []db.RelatedItem{open.Items[0]}})
	changed()
	p.until("an open side chat stays when nothing runs", chips+` === "1 Side Chat"`, uiWait)

	// the queue folds into one more chip on the chips' line, and opens again from it
	p.until("the queue is open", `document.querySelectorAll("#queue li").length === 1`, uiWait)
	p.click("fold the queue", "#queue .queue-fold", "1 条排队")
	p.until("folded to a chip beside the others", `(() => {
	  const q = document.querySelector("#queue[data-folded] .queue-chip"), k = document.querySelector("#kin .dock-chip");
	  if (!q || !k || document.querySelector("#queue li")) return false;
	  const a = q.getBoundingClientRect(), b = k.getBoundingClientRect();
	  const d = document.querySelector(".thread-dock");
	  return q.textContent.trim() === "1 条排队" && Math.abs(a.top - b.top) < 1 && Math.abs(a.height - b.height) < 1 && a.right <= b.left + 0.5
	    && d && d.getBoundingClientRect().height <= 40
	    && localStorage.getItem("tether.ui.queue-folded") === "1";
	})()`, uiWait)
	if issues := p.layout(390); len(issues) > 0 {
		t.Fatalf("folded queue: %s", issues)
	}
	p.screenshot(filepath.Join(shots, "queue-folded-390.png"), 390, 844)
	p.click("the side chats over a folded queue", "#kin .dock-chip", "1 Side Chat")
	p.until("the list spans the dock", `(() => { const b = document.querySelector("#kin .dock-panel"), d = document.querySelector(".thread-dock"); return b && Math.abs(b.getBoundingClientRect().width - d.getBoundingClientRect().width) < 1; })()`, uiWait)
	p.click("fold the side chats", "#kin .dock-chip", "1 Side Chat")
	p.click("open the queue", "#queue .queue-chip", "1 条排队")
	p.until("open again", `document.querySelectorAll("#queue li").length === 1 && !document.querySelector("#queue[data-folded]") && localStorage.getItem("tether.ui.queue-folded") === null`, uiWait)
}
