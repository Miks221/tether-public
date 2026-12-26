//go:build uicheck

package node

// Moving around the page the way a native app does (web/app/nav.js,
// web/app/gesture.js): going back pops the history, the list stays alive
// beneath a conversation, a swipe from the left edge follows the finger, and
// the other gestures a phone user expects. The finger is CDP's
// Input.dispatchTouchEvent on a touch screen the browser emulates. Every
// text is made up; only the in-process test node is talked to.

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/protocol"
)

// navThread is a made-up Codex conversation long enough to scroll on a
// phone: n messages, the sixth an answer with a table far wider than the
// screen (a thread's code blocks wrap their lines; its tables scroll
// sideways).
func navThread(conv string, n int) []db.Bubble {
	now := time.Now().UnixMilli()
	out := make([]db.Bubble, 0, n)
	var head, rule, cells []string
	for c := range 24 {
		head, rule, cells = append(head, fmt.Sprintf("h%02d", c)), append(rule, "---"), append(cells, fmt.Sprintf("v%02d", c))
	}
	table := "| " + strings.Join(head, " | ") + " |\n|" + strings.Join(rule, "|") + "|\n| " + strings.Join(cells, " | ") + " |"
	for i := range n {
		role, text := "user", fmt.Sprintf("synthetic question %02d of %s: does the step after this one still hold when the input grows?", i, conv)
		if i%2 == 1 {
			role, text = "assistant", fmt.Sprintf("synthetic answer %02d: it holds while the cache key carries the version, and it does not when the key is the path alone, so the second run reads what the first one left.", i)
		}
		if i == 5 {
			text = "synthetic answer with a table:\n\n" + table + "\n\nsynthetic text after the table."
		}
		out = append(out, db.Bubble{ID: fmt.Sprintf("b%02d", i), RowID: int64(i + 1), Role: role, Text: text, CreatedAt: now - int64(n-i)*60_000})
	}
	return out
}

// navPage is a paired page on a 375 x 667 touch screen, loaded again with
// connShim (pwa_conn_test.go) and as the iOS shell shows it (the shell's web
// view leaves the left edge to the page), on the Codex list of fourteen
// conversations, each with something to read.
func navPage(t *testing.T) *hostsPage {
	t.Helper()
	p := pairedHostsPage(t)
	p.rig.mu.Lock()
	p.rig.lists["codex"] = manyConversations("codex", 14)
	for i := range 14 {
		id := fmt.Sprintf("codex-%02d", i)
		p.rig.history[id] = navThread(id, 24)
	}
	p.rig.mu.Unlock()
	p.call("Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": connShim})
	p.call("Network.enable", nil)
	p.viewport(375, 667)
	p.touchScreen()
	p.shellAt("#/")
	p.pickHost("codex")
	p.until("fourteen rows", `document.querySelectorAll("#conv-list a.conv").length === 14 && `+still, uiWait)
	return p
}

// shellAt loads the page afresh at hash as the iOS shell shows it: <html
// data-tether-shell>, which says the page has the left edge to itself. The
// query is new every time, so the load is a new document and not a step
// within the one on show.
func (p *hostsPage) shellAt(hash string) {
	p.t.Helper()
	p.navigate(p.url + "?nav=" + strconv.FormatInt(time.Now().UnixNano(), 36) + hash)
	p.until("online, with the shim", `!!window.__uiNet && `+connIs("online"), uiWait)
	p.eval(`(document.documentElement.setAttribute("data-tether-shell", "{}"), true)`)
}

// still is a condition: nothing of the page's views moves (nav.js marks
// #stack while a view slides or follows a finger).
const still = `!document.getElementById("stack").dataset.nav`

// watchNavJS keeps, from now on, what nav.js did: in window.__navs every
// move #stack showed (data-nav: push, pop, swipe), in window.__anims what
// each element.animate in the stack or the tab bar moved, and in
// window.__clicks the clicks that reached the document.
const watchNavJS = `(() => {
  const stack = document.getElementById("stack");
  window.__navs = [];
  new MutationObserver(() => { if (stack.dataset.nav) window.__navs.push(stack.dataset.nav); }).observe(stack, { attributes: true, attributeFilter: ["data-nav"] });
  window.__anims = [];
  const animate = Element.prototype.animate;
  Element.prototype.animate = function (frames, o) {
    if (this.closest("#stack, #tabs")) window.__anims.push(Object.keys(Array.isArray(frames) ? frames[0] : frames).filter((k) => k !== "offset" && k !== "easing").sort().join("+"));
    return animate.call(this, frames, o);
  };
  window.__clicks = 0;
  window.__clickOn = [];
  document.addEventListener("click", (e) => { window.__clicks++; window.__clickOn.push(e.target.tagName.toLowerCase() + (e.target.className && typeof e.target.className === "string" ? "." + e.target.className.trim().split(/\s+/).join(".") : "")); }, true);
  return true;
})()`

// holds fails the test when a condition of the page does not hold now.
func (p *hostsPage) holds(what, cond string) {
	p.t.Helper()
	var ok bool
	p.evalInto(`(() => { try { return !!(`+cond+`); } catch (e) { return false; } })()`, &ok)
	if !ok {
		p.t.Fatalf("%s: %s does not hold; %s", what, cond, p.state())
	}
}

// centre is the middle of the first element sel matches, in the viewport.
func (p *hostsPage) centre(sel string) (float64, float64) {
	p.t.Helper()
	var r struct{ X, Y float64 }
	p.evalInto(`((e) => { const r = e.getBoundingClientRect(); return { x: r.left + r.width / 2, y: r.top + r.height / 2 }; })(document.querySelector(`+jsonString(sel)+`))`, &r)
	return r.X, r.Y
}

// tapOn taps the middle of the first element sel matches with a finger,
// where it is now: nothing scrolls it into view first.
func (p *hostsPage) tapOn(sel string) {
	p.t.Helper()
	p.until("to tap "+sel, still+` && !!document.querySelector(`+jsonString(sel)+`)?.getClientRects().length`, uiWait)
	x, y := p.centre(sel)
	p.down(x, y).up(50 * time.Millisecond)
}

// tapped taps sel and waits for the click it makes to reach the document:
// whatever a gesture before it would have clicked has come by then.
func (p *hostsPage) tapped(sel string) {
	p.t.Helper()
	var n int
	p.evalInto(`window.__clicks`, &n)
	p.tapOn(sel)
	p.until("the tap on "+sel+" clicked", fmt.Sprintf(`window.__clicks > %d`, n), uiWait)
	var on []string
	p.evalInto(fmt.Sprintf(`window.__clickOn.slice(%d)`, n), &on)
	if len(on) != 1 {
		p.t.Fatalf("the tap on %s: the clicks since were on %q; want the tap's alone", sel, on)
	}
}

// openRow opens a conversation of the list by a tap on its row, brought to
// the middle of the screen first, and waits for its thread to be read and
// to stand still.
func (p *hostsPage) openRow(id string) {
	p.t.Helper()
	sel := `#conv-list a[href="#/codex/` + id + `"]`
	p.until("the row of "+id, still+` && !!document.querySelector(`+jsonString(sel)+`)`, uiWait)
	p.eval(`(document.querySelector(` + jsonString(sel) + `).scrollIntoView({ block: "center" }), true)`)
	p.tapOn(sel)
	p.until("conversation "+id, `location.hash === "#/codex/`+id+`" && document.getElementById("thread")?.dataset.loaded === "true" && `+still, uiWait)
}

// scrollEnds makes window.__scrollEnded say when the element the expression
// el names next stops scrolling, its fling included: a drag that scrolled
// is done only then.
func (p *hostsPage) scrollEnds(el string) {
	p.t.Helper()
	p.eval(`((e) => { window.__scrollEnded = false; e.addEventListener("scrollend", () => { window.__scrollEnded = true; }, { once: true }); return true; })(` + el + `)`)
}

// shiftOf is the sideways shift of an element's transform, in px.
func shiftOf(sel string) string {
	return `new DOMMatrix(getComputedStyle(` + sel + `).transform).m41`
}

// the list's layer, remembered by the page as window.__layer
const keptLayer = `window.__layer`

// atEndJS is a condition: the open conversation shows its newest line.
const atEndJS = `((s) => s.scrollHeight - s.scrollTop - s.clientHeight < 48)(document.querySelector("#view .conversation-scroll"))`

// TestPWANavBackPopsTheHistory: a page entered from the list is one entry
// above it, and every way back (the back control, the system's back, a page
// reached with nothing behind it) pops it or takes its place; the list is
// the same element where it was left, read again in place. The header's mark
// is never rebuilt, and the kept list is at rest with the rest of the page
// while the node is away.
func TestPWANavBackPopsTheHistory(t *testing.T) {
	p := navPage(t)
	p.eval(watchNavJS)
	p.rememberMark()
	var top0 float64
	p.evalInto(`((v) => { v.scrollTop = 180; window.__layer = v; window.__list = document.getElementById("conv-list"); return v.scrollTop; })(document.getElementById("view"))`, &top0)
	if top0 < 100 {
		t.Fatalf("the list does not scroll: scrollTop %v", top0)
	}
	var h0 int
	p.evalInto(`history.length`, &h0)
	lists := p.asked("codex.conversations.list")
	var row string
	p.evalInto(`(() => { const v = document.getElementById("view").getBoundingClientRect(); const a = [...document.querySelectorAll("#conv-list a.conv")].find((a) => { const r = a.getBoundingClientRect(); return r.top > v.top + 60 && r.bottom < innerHeight - 120; }); return a ? a.getAttribute("href") : ""; })()`, &row)
	if row == "" {
		t.Fatal("no row in the middle of the screen")
	}

	// in by a tap on a row: one entry more, the page slid in over the list, which waits beneath
	p.tapOn(`#conv-list a[href="` + row + `"]`)
	p.until("the conversation", `location.hash === `+jsonString(row)+` && document.querySelectorAll("#thread .bubble").length > 0 && `+still, uiWait)
	p.holds("one entry above the list", fmt.Sprintf(`history.length === %d && history.state.d === 1`, h0+1))
	p.holds("it slid in", `window.__navs.includes("push") && window.__anims.includes("transform")`)
	p.holds("only transform and opacity move", `window.__anims.every((k) => ["transform", "opacity"].includes(k))`)
	p.holds("the list waits beneath, hidden", keptLayer+`.hidden && `+keptLayer+`.inert && !`+keptLayer+`.id && document.getElementById("view") !== `+keptLayer)

	// the back control pops it: the same list, where it was, read again in place
	p.tapOn("#view .head a.back")
	p.until("back on the list", `location.hash === "#/" && document.getElementById("view") === `+keptLayer+` && `+still, uiWait)
	p.holds("the list was kept", `document.getElementById("conv-list") === window.__list && !`+keptLayer+`.hidden && document.querySelectorAll("#stack > .view").length === 1`)
	p.holds("where it was", fmt.Sprintf(`Math.abs(document.getElementById("view").scrollTop - %v) < 1`, top0))
	p.holds("the entry was popped", fmt.Sprintf(`history.length === %d && history.state.d === 0`, h0+1))
	p.holds("it slid out", `window.__navs.includes("pop")`)
	p.until("the list was read again in place", fmt.Sprintf(`window.__tetherActions.filter((a) => a === "codex.conversations.list").length === %d`, lists+1), uiWait)
	p.holds("still the same rows", `document.getElementById("conv-list") === window.__list && document.querySelectorAll("#conv-list a.conv").length === 14`)

	// the system's back does the same
	p.tapOn(`#conv-list a[href="` + row + `"]`)
	p.until("the conversation again", `location.hash === `+jsonString(row)+` && `+still, uiWait)
	p.holds("one entry above the list, not two", fmt.Sprintf(`history.length === %d && history.state.d === 1`, h0+1))
	p.eval(`(window.__navs = [], history.back(), true)`)
	p.until("back on the list by the system's back", `location.hash === "#/" && document.getElementById("view") === `+keptLayer+` && document.getElementById("conv-list") === window.__list && `+still, uiWait)
	p.holds("the history did not grow", fmt.Sprintf(`history.length === %d && history.state.d === 0 && window.__navs.includes("pop")`, h0+1))

	// while the node is away the kept list beneath a conversation rests with the rest of the page (one rule,
	// [data-live]); back online it is read again only when it shows, by the list's own way
	p.tapOn(`#conv-list a[href="` + row + `"]`)
	p.until("the conversation, a third time", `location.hash === `+jsonString(row)+` && `+still, uiWait)
	lists = p.asked("codex.conversations.list")
	p.net("block", true)
	p.closeSocket()
	p.until("away", connIs("connecting"), uiWait)
	p.holds("the kept list's working mark is at rest", `((m) => !!m && getComputedStyle(m).animationName === "none" && Math.abs(parseFloat(getComputedStyle(m).opacity) - 0.5) < 0.02)(window.__list.querySelector(".work-mark[data-live]"))`)
	p.net("block", false)
	p.eval(`(window.dispatchEvent(new Event("online")), true)`)
	p.until("online again", connIs("online")+` && document.getElementById("thread").dataset.loaded === "true"`, 2*uiWait)
	p.holds("the hidden list was not read", fmt.Sprintf(`window.__tetherActions.filter((a) => a === "codex.conversations.list").length === %d`, lists))
	p.tapOn("#view .head a.back")
	p.until("back on the list after the gap", `location.hash === "#/" && document.getElementById("conv-list") === window.__list && `+still, uiWait)
	p.until("read again once it shows", fmt.Sprintf(`window.__tetherActions.filter((a) => a === "codex.conversations.list").length === %d`, lists+1), uiWait)
	p.holds("the working mark is live again", `((m) => getComputedStyle(m).animationName !== "none")(window.__list.querySelector(".work-mark[data-live]"))`)

	// the tab bar swaps its pages: a round trip through them leaves one entry above the list at most
	p.click("tools tab", "#tabs a", "设置")
	p.until("tools", `document.querySelector("#view h1")?.textContent === "设置" && `+still, uiWait)
	p.click("new tab", "#tabs a", "新对话")
	p.until("new", `document.getElementById("view").dataset.page === "new" && `+still, uiWait)
	p.holds("tools to new took the same entry", fmt.Sprintf(`history.length === %d && history.state.d === 1`, h0+1))
	p.click("list tab", "#tabs a", "对话")
	p.until("the list by its tab", `location.hash === "#/" && document.getElementById("conv-list") === window.__list && `+still, uiWait)
	p.holds("the history did not grow by the tabs", fmt.Sprintf(`history.length === %d && history.state.d === 0`, h0+1))

	// the header's mark is the same element all along
	p.holds("the mark was not rebuilt", `document.querySelector("#status .conn-mark") === window.__mark && window.__mark.querySelector(".conn-core") === window.__markCore && window.__mark.querySelector(".conn-ring") === window.__markRing`)

	// a conversation reached with nothing of the page behind it (a reload, a link, a notification): back
	// takes its entry's place with the list, painted from what the page keeps
	p.shellAt("#/codex/codex-03")
	p.until("the conversation, opened directly", `document.getElementById("thread")?.dataset.loaded === "true" && `+still, uiWait)
	var h1 int
	p.evalInto(`history.length`, &h1)
	p.holds("nothing of the page below", `history.state.d === -1`)
	p.eval(watchNavJS)
	p.tapOn("#view .head a.back")
	p.until("the list in its place", `location.hash === "#/" && document.getElementById("view").dataset.page === "list" && document.querySelectorAll("#conv-list a.conv").length === 14 && `+still, uiWait)
	p.holds("the entry was taken, not added to", fmt.Sprintf(`history.length === %d && history.state.d === 0 && window.__navs.includes("pop")`, h1))
	p.clean("going back")
}

func TestPWADesktopWorkspaceLayout(t *testing.T) {
	p := navPage(t)
	p.desktop = true
	p.call("Emulation.setTouchEmulationEnabled", map[string]any{"enabled": false})
	p.viewport(1440, 900)
	p.shellAt("#/")
	p.eval(`(document.documentElement.removeAttribute("data-tether-shell"), true)`)
	p.pickHost("codex")
	p.until("desktop list and workspace", `document.querySelector("#view[data-page=list] #conv-list a.conv") && getComputedStyle(document.getElementById("desktop-home")).display === "grid"`, uiWait)
	var desktopBounds []float64
	p.evalInto(`(() => {
	  const nav = document.getElementById("tabs").getBoundingClientRect();
	  const list = document.getElementById("view").getBoundingClientRect();
	  const home = document.getElementById("desktop-home").getBoundingClientRect();
	  return [nav.left, nav.width, list.left, list.width, home.left, home.width, innerWidth];
	})()`, &desktopBounds)
	if len(desktopBounds) != 7 || desktopBounds[0] != 0 || desktopBounds[1] != 82 || desktopBounds[2] < desktopBounds[0]+desktopBounds[1] || desktopBounds[3] < 280 || desktopBounds[4] < desktopBounds[2]+desktopBounds[3] || desktopBounds[5] < 500 {
		t.Fatalf("desktop navigation rail, list and workspace bounds are wrong: %v", desktopBounds)
	}
	p.holds("desktop rail fills the height below the header", `(() => {
	  const header = document.querySelector(".bar").getBoundingClientRect();
	  const rail = document.getElementById("tabs").getBoundingClientRect();
	  const first = document.querySelector("#tabs a").getBoundingClientRect();
	  return Math.abs(rail.top - header.bottom) <= 1 && Math.abs(rail.bottom - innerHeight) <= 1 &&
	    first.top >= rail.top && first.top < rail.top + 24;
	})()`)
	p.screenshot(filepath.Join(screenshotDir(t), "desktop-home-1440.png"), 1440, 900)

	p.eval(`document.querySelector("#conv-list a.conv").click(), true`)
	p.until("desktop conversation", `location.hash === "#/codex/codex-00" && document.getElementById("thread")?.dataset.loaded === "true" && !document.getElementById("desktop-home").getClientRects().length`, uiWait)
	p.holds("desktop conversation keeps the list beside the work area", `(() => {
	  const nav = document.getElementById("tabs").getBoundingClientRect();
	  const list = document.querySelector('#stack > .view[data-pane="sidebar"]').getBoundingClientRect();
	  const main = document.getElementById("view").getBoundingClientRect();
	  const composer = document.querySelector("#view .composer").getBoundingClientRect();
	  return nav.width === 82 && list.left >= nav.right && list.width >= 280 && main.left >= list.right && composer.height >= 90;
	})()`)
	p.screenshot(filepath.Join(screenshotDir(t), "desktop-conversation-1440.png"), 1440, 900)

	for _, size := range [][2]int{{960, 600}, {1280, 720}, {1920, 1080}} {
		p.viewport(size[0], size[1])
		p.until(fmt.Sprintf("desktop conversation fits %dx%d", size[0], size[1]), `(() => {
		  const header = document.querySelector(".bar").getBoundingClientRect();
		  const rail = document.getElementById("tabs").getBoundingClientRect();
		  const list = document.querySelector('#stack > .view[data-pane="sidebar"]').getBoundingClientRect();
		  const main = document.getElementById("view").getBoundingClientRect();
		  const scroll = document.querySelector("#view .conversation-scroll");
		  const composer = document.querySelector("#view .composer").getBoundingClientRect();
		  return Math.abs(rail.top - header.bottom) <= 1 && Math.abs(rail.bottom - innerHeight) <= 1 &&
		    list.left >= rail.right && main.left >= list.right && main.right <= innerWidth &&
		    scroll.clientHeight > 250 && composer.height >= 90 && composer.bottom <= innerHeight &&
		    composer.left >= main.left && composer.right <= main.right &&
		    document.documentElement.scrollWidth === innerWidth;
		})()`, uiWait)
	}
	p.viewport(1440, 900)
	p.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": "dark"}}})
	p.screenshot(filepath.Join(screenshotDir(t), "desktop-conversation-dark-1440.png"), 1440, 900)
	p.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": "light"}}})
	p.desktop = false
	p.touchScreen()
	p.viewport(390, 844)
	p.until("resizing to mobile hides the sidebar and keeps the composer visible", `(() => {
	  const list = document.querySelector('#stack > .view[data-page="list"]');
	  const main = document.getElementById("view").getBoundingClientRect();
	  const composer = document.querySelector("#view .composer").getBoundingClientRect();
	  return list.hidden && !list.getClientRects().length && main.left === 0 && main.width === innerWidth &&
	    composer.bottom <= innerHeight && !document.getElementById("tabs").getClientRects().length;
	})()`, uiWait)
	p.screenshot(filepath.Join(screenshotDir(t), "mobile-conversation-390.png"), 390, 844)
	p.shellAt("#/")
	p.pickHost("codex")
	p.until("mobile list", `document.querySelector("#view[data-page=list] #conv-list a.conv")`, uiWait)
	p.holds("mobile keeps its bottom navigation and hides desktop workspace", `(() => {
	  const nav = document.getElementById("tabs").getBoundingClientRect();
	  const home = document.getElementById("desktop-home");
	  return nav.height === 54 && nav.bottom === innerHeight - 10 && nav.left === 12 && nav.width === innerWidth - 24 && getComputedStyle(home).display === "none";
	})()`)
	p.screenshot(filepath.Join(screenshotDir(t), "mobile-home-390.png"), 390, 844)
}

// TestPWANavSwipeBack: in the iOS shell a swipe from the left edge takes the
// page on show with the finger, the list beneath it shifted and dimmed; let
// go past a third of the width (or flicked) it goes back as the back control
// does, else it springs back. A vertical drag from the edge scrolls, a
// sideways drag on a wide table scrolls the table, a drag never ends as a
// tap, and in a browser tab the edge is left to the system. With reduced
// motion the swipe still works and nothing slides.
func TestPWANavSwipeBack(t *testing.T) {
	p := navPage(t)
	p.eval(watchNavJS)
	// a row far enough down that the list is scrolled to show it
	var row string
	var top0 float64
	p.evalInto(`((a) => { a.scrollIntoView({ block: "center" }); window.__layer = document.getElementById("view"); window.__list = document.getElementById("conv-list"); return a.getAttribute("href"); })([...document.querySelectorAll("#conv-list a.conv")][10])`, &row)
	p.evalInto(`document.getElementById("view").scrollTop`, &top0)
	if top0 < 50 {
		t.Fatalf("the list is not scrolled: %v", top0)
	}
	var h0 int
	p.evalInto(`history.length`, &h0)
	p.tapOn(`#conv-list a[href="` + row + `"]`)
	p.until("the conversation", `location.hash === `+jsonString(row)+` && document.getElementById("thread")?.dataset.loaded === "true" && `+still, uiWait)
	p.holds("one entry above the list", fmt.Sprintf(`history.length === %d`, h0+1))
	thread := `document.querySelector("#view .conversation-scroll")`
	here := `location.hash === ` + jsonString(row)

	// a short swipe follows the finger and springs back: nothing navigated
	f := p.down(8, 330)
	f.to(60, 331, 400*time.Millisecond, 8)
	p.holds("the swipe is under way", `document.getElementById("stack").dataset.nav === "swipe" && !`+keptLayer+`.hidden`)
	var pose struct{ Page, List, Scrim float64 }
	p.evalInto(`({ page: `+shiftOf(`document.getElementById("view")`)+`, list: `+shiftOf(keptLayer)+`, scrim: parseFloat(getComputedStyle(document.querySelector(".nav-scrim")).opacity) })`, &pose)
	if pose.Page < 25 || pose.Page > 60 || pose.List > -80 || pose.List < -120 || pose.Scrim < 0.2 || pose.Scrim > 0.3 {
		t.Fatalf("held: the page is at %.0f px, the list beneath at %.0f px, the scrim at %.2f; want the page with the finger (about 40), the list shifted left (about -100) and dimmed", pose.Page, pose.List, pose.Scrim)
	}
	f.up(700 * time.Millisecond)
	p.until("sprung back", still+` && `+here+` && `+keptLayer+`.hidden && !document.getElementById("view").style.transform`, uiWait)
	p.holds("nothing navigated", fmt.Sprintf(`history.length === %d && history.state.d === 1`, h0+1))

	// a drag that ends over a control does not press it: here the back control, which moved with the page
	var bx, by float64
	bx, by = p.centre("#view .head a.back")
	f = p.down(8, by)
	f.to(bx+16, by, 300*time.Millisecond, 6)
	f.up(600 * time.Millisecond)
	p.until("sprung back again", still+` && `+keptLayer+`.hidden`, uiWait)
	p.tapped("#view .conv-title h1")
	p.holds("the back control was not pressed", here)

	// a vertical drag that begins at the edge scrolls the thread and goes nowhere
	var s0 float64
	p.evalInto(thread+`.scrollTop`, &s0)
	navs := 0
	p.evalInto(`window.__navs.length`, &navs)
	p.scrollEnds(thread)
	f = p.down(6, 250)
	f.to(10, 480, 300*time.Millisecond, 10)
	f.up(320 * time.Millisecond)
	p.until("the thread scrolled and came to rest", fmt.Sprintf(`window.__scrollEnded && %s.scrollTop < %v`, thread, s0-50), uiWait)
	p.holds("and nothing else", fmt.Sprintf(`%s && window.__navs.length === %d && %s.hidden && `+still, here, navs, keptLayer))

	// a sideways drag in the middle of a wide table scrolls the table
	table := `document.querySelector("#thread .markdown-table")`
	p.eval(`(` + table + `.scrollIntoView({ block: "center" }), true)`)
	p.holds("the table is wider than the screen", table+`.scrollWidth > `+table+`.clientWidth + 100`)
	cx, cy := p.centre("#thread .markdown-table")
	p.scrollEnds(table)
	f = p.down(cx, cy)
	f.to(cx-160, cy+2, 300*time.Millisecond, 10)
	f.up(320 * time.Millisecond)
	p.until("the table scrolled", `window.__scrollEnded && `+table+`.scrollLeft > 60`, uiWait)
	p.holds("and nothing else", fmt.Sprintf(`%s && window.__navs.length === %d && %s.hidden`, here, navs, keptLayer))

	// a swipe past a third of the width goes back: to the list where it was, the same element; what was typed
	// is kept as a draft, as on any other way out
	p.fill("a draft", "#msg", "synthetic draft left by a swipe")
	f = p.down(8, 330)
	f.to(220, 334, 200*time.Millisecond, 10)
	f.up(210 * time.Millisecond)
	p.until("back on the list by the swipe", `location.hash === "#/" && document.getElementById("view") === `+keptLayer+` && `+still, uiWait)
	p.until("the draft was kept", `(localStorage.getItem("tether.drafts.v1") || "").includes("synthetic draft left by a swipe")`, uiWait)
	p.holds("the list was kept, where it was", fmt.Sprintf(`document.getElementById("conv-list") === window.__list && Math.abs(%s.scrollTop - %v) < 1`, keptLayer, top0))
	p.holds("the entry was popped", fmt.Sprintf(`history.length === %d && history.state.d === 0`, h0+1))
	p.holds("nothing is left moved", `[...document.querySelectorAll("#stack > *, #tabs")].every((e) => !e.style.transform && !e.style.opacity) && !document.getElementById("tabs").hidden && document.querySelectorAll("#stack > .view").length === 1`)
	// whatever the browser made of the finger's lift over the list, no row was opened (a tap on the list's
	// head, at the top, comes after anything the swipe could still have clicked)
	p.eval(`(document.getElementById("view").scrollTop = 0, true)`)
	p.tapped("#view .list-head > .btn")
	p.holds("no row was opened by the swipe", `location.hash === "#/"`)

	// in a browser tab the system owns the edge (its own swipe walks the history, which is in order): the page
	// leaves the touch alone
	p.openRow("codex-05")
	p.eval(`(document.documentElement.removeAttribute("data-tether-shell"), true)`)
	p.evalInto(`window.__navs.length`, &navs)
	f = p.down(8, 330)
	f.to(220, 334, 200*time.Millisecond, 10)
	f.up(500 * time.Millisecond) // the finger rests first: a flick the page did not take would leave a fling, and a tap then only stops it
	p.tapped("#view .conv-title h1")
	p.holds("the page did not move", fmt.Sprintf(`location.hash === "#/codex/codex-05" && window.__navs.length === %d && !document.getElementById("view").style.transform`, navs))
	p.eval(`(document.documentElement.setAttribute("data-tether-shell", "{}"), true)`)

	// reduced motion: the swipe still works; the page fades with the finger instead of moving, and nothing slides
	p.eval(`(document.documentElement.dataset.motion = "reduce", window.__anims = [], true)`)
	f = p.down(8, 330)
	f.to(8+10+187, 332, 300*time.Millisecond, 10)
	var faded struct {
		Opacity float64
		Shift   float64
		List    float64
	}
	p.evalInto(`({ opacity: parseFloat(getComputedStyle(document.getElementById("view")).opacity), shift: `+shiftOf(`document.getElementById("view")`)+`, list: `+shiftOf(keptLayer)+` })`, &faded)
	if faded.Shift != 0 || faded.List != 0 || faded.Opacity > 0.6 || faded.Opacity < 0.4 {
		t.Fatalf("reduced motion, held half-way: the page is at %.0f px with opacity %.2f, the list at %.0f px; want nothing moved and the page half faded", faded.Shift, faded.Opacity, faded.List)
	}
	f.up(320 * time.Millisecond)
	p.until("back on the list, with reduced motion", `location.hash === "#/" && document.getElementById("view") === `+keptLayer+` && `+still, uiWait)
	p.openRow("codex-06")
	p.tapOn("#view .head a.back")
	p.until("back again", `location.hash === "#/" && `+still, uiWait)
	p.holds("nothing slid, at most faded", `window.__anims.length > 0 && window.__anims.every((k) => k === "opacity")`)
	p.clean("swipe")
}

// TestPWANavTheSystemTakesTheEdge: a page opened from the home screen owns
// the left edge, and iOS may have a swipe back of its own there. When the
// system takes an edge touch from the page (a touchcancel), the page's own
// swipe springs back, and the step back the system then makes is shown by
// the system alone: the page swaps to the kept list without a slide of its
// own. So too when the system takes the touch before the page decided
// anything. A step back with no such touch before it still slides.
func TestPWANavTheSystemTakesTheEdge(t *testing.T) {
	p := navPage(t)
	// a home-screen page rather than the shell, told as iOS tells it (navigator.standalone): that is how it knows it
	// owns the edge. (Chromium takes the display-mode emulation over CDP without applying it.)
	p.eval(`(document.documentElement.removeAttribute("data-tether-shell"), Object.defineProperty(navigator, "standalone", { value: true, configurable: true }), true)`)
	p.holds("a home-screen page", `navigator.standalone === true && !document.documentElement.hasAttribute("data-tether-shell")`)
	p.eval(watchNavJS)
	p.eval(`(window.__layer = document.getElementById("view"), window.__list = document.getElementById("conv-list"), true)`)
	// at rest: nothing staged, nothing moved, the list resting beneath the conversation
	atRest := still + ` && ` + keptLayer + `.hidden && !document.querySelector("#stack > .nav-scrim") && !document.getElementById("stack").hasAttribute("data-over") && [...document.querySelectorAll("#stack > .view")].every((e) => !e.dataset.role && !e.style.transform && !e.style.opacity) && !document.getElementById("tabs").style.transform`
	// the system's step back: history.back() stands in for it; the page lands on the list it kept
	systemBack := func(step string) {
		t.Helper()
		p.eval(`(window.__navs = [], window.__anims = [], history.back(), true)`)
		p.until(step+": the kept list", `location.hash === "#/" && document.getElementById("view") === `+keptLayer+` && document.getElementById("conv-list") === window.__list && `+still, uiWait)
	}

	// (a) the page has taken the swipe when the system takes the touch: the page springs back and comes to rest,
	// and the system's step back after it is not slid again
	p.openRow("codex-05")
	f := p.down(8, 330)
	f.to(60, 331, 200*time.Millisecond, 8)
	p.holds("a: the page took the swipe", `document.getElementById("stack").dataset.nav === "swipe" && `+shiftOf(`document.getElementById("view")`)+` > 0`)
	f.cancel(220 * time.Millisecond)
	p.until("a: sprang back, at rest", atRest, uiWait)
	systemBack("a")
	p.holds("a: no slide of the page's own", `window.__navs.length === 0 && window.__anims.length === 0`)

	// (b) the system takes the touch before the page decided anything: it had moved less than the slop
	p.openRow("codex-05")
	f = p.down(8, 330)
	f.to(14, 330, 100*time.Millisecond, 2)
	p.holds("b: nothing taken", `!document.getElementById("stack").dataset.nav`)
	f.cancel(120 * time.Millisecond)
	p.holds("b: at rest", atRest)
	systemBack("b")
	p.holds("b: no slide of the page's own", `window.__navs.length === 0 && window.__anims.length === 0`)

	// (c) one touch of the system's makes one step: a step back with no such touch before it slides, as always
	// (TestPWANavBackPopsTheHistory shows it on a page that never had one)
	p.openRow("codex-05")
	systemBack("c")
	p.holds("c: the page slid", `window.__navs.includes("pop") && window.__anims.includes("transform")`)
	p.clean("the system's edge")
}

// TestPWANavReadingPosition: a conversation left a moment ago opens where
// the reader was, if he had scrolled up; messages that came meanwhile are
// pointed out by "新消息" instead of pulling him down, and so are messages
// that arrive while he reads further up. One left at its newest opens at its
// newest. A few places are kept, for a few minutes.
func TestPWANavReadingPosition(t *testing.T) {
	p := navPage(t)
	p.eval(watchNavJS)
	thread := `document.querySelector("#view .conversation-scroll")`
	// placeJS is where the reader is: the text of the first message at the top of the thread, and how far
	// its top is above the thread's
	const placeJS = `((s) => { const top = s.getBoundingClientRect().top; const b = [...document.getElementById("thread").children].find((e) => e.getBoundingClientRect().bottom > top); return { text: b.textContent.slice(0, 40), by: Math.round(top - b.getBoundingClientRect().top) }; })(document.querySelector("#view .conversation-scroll"))`
	type place struct {
		Text string
		By   float64
	}
	p.openRow("codex-04")
	p.until("opened at the newest", atEndJS, uiWait)
	p.eval(`((s) => { s.scrollTop = s.scrollHeight / 3; return true; })(` + thread + `)`)
	var was place
	p.evalInto(placeJS, &was)
	if was.Text == "" {
		t.Fatal("no message at the top")
	}
	p.tapOn("#view .head a.back")
	p.until("the list", `location.hash === "#/" && `+still, uiWait)
	p.openRow("codex-04")
	var now place
	p.evalInto(placeJS, &now)
	if now.Text != was.Text || now.By < was.By-2 || now.By > was.By+2 {
		t.Fatalf("reopened at %+v; the reader left it at %+v", now, was)
	}
	p.holds("nothing new to point at", `document.querySelector("#view .new-below").hidden`)

	// two messages came while he was on the list: the place stands, and they are pointed at
	p.tapOn("#view .head a.back")
	p.until("the list again", `location.hash === "#/" && `+still, uiWait)
	p.rig.mu.Lock()
	more := navThread("codex-04", 26)
	p.rig.history["codex-04"] = append(p.rig.history["codex-04"], more[24:]...)
	p.rig.mu.Unlock()
	p.openRow("codex-04")
	p.until("the new messages are read", `document.querySelectorAll("#thread > *").length === 26`, uiWait)
	p.until("and pointed at", `!document.querySelector("#view .new-below").hidden`, uiWait)
	p.evalInto(placeJS, &now)
	if now.Text != was.Text || now.By < was.By-2 || now.By > was.By+2 {
		t.Fatalf("with new messages, reopened at %+v; the reader left it at %+v", now, was)
	}
	p.scrollEnds(thread)
	p.tapOn("#view .new-below")
	p.until("down to the newest, and at rest", `window.__scrollEnded && `+atEndJS+` && document.querySelector("#view .new-below").hidden`, uiWait)

	// a message that arrives while he reads further up does not pull him down
	p.eval(`((s) => { s.scrollTop = 300; return true; })(` + thread + `)`)
	var s1 float64
	p.evalInto(thread+`.scrollTop`, &s1)
	p.rig.mu.Lock()
	p.rig.history["codex-04"] = append(p.rig.history["codex-04"], db.Bubble{ID: "late", RowID: 27, Role: "assistant", Text: "synthetic late answer", CreatedAt: time.Now().UnixMilli()})
	p.rig.mu.Unlock()
	p.emit("codex-04", map[string]any{"type": "codex", "action": "turn_ended"})
	p.until("the late message is there", `document.getElementById("thread").textContent.includes("synthetic late answer")`, 3*uiWait)
	var late struct {
		Top, Height float64
		Chip        bool
	}
	p.evalInto(`((s) => ({ top: s.scrollTop, height: s.scrollHeight, chip: !document.querySelector("#view .new-below").hidden }))(`+thread+`)`, &late)
	if late.Top < s1-2 || late.Top > s1+2 || !late.Chip {
		t.Fatalf("a message came while the reader was at %.0f: now at %.0f of %.0f, the way down shown: %v", s1, late.Top, late.Height, late.Chip)
	}

	// left at the newest, it opens at the newest
	p.scrollEnds(thread)
	p.tapOn("#view .new-below")
	p.until("at the newest, and at rest", `window.__scrollEnded && `+atEndJS, uiWait)
	p.tapOn("#view .head a.back")
	p.until("the list a third time", `location.hash === "#/" && `+still, uiWait)
	p.openRow("codex-04")
	p.holds("opened at the newest", atEndJS)

	// the page keeps five places, for five minutes
	var kept struct {
		Kept []bool
		Late bool
	}
	p.evalInto(`(async () => {
  const nav = await import(document.querySelector('link[rel=modulepreload][href*="/nav.js"]').href);
  for (let i = 0; i < 6; i++) nav.remember("synthetic-" + i, { sig: "s", fromEnd: 0, by: 0, last: "s" });
  const kept = [0, 1, 2, 3, 4, 5].map((i) => !!nav.recall("synthetic-" + i));
  const now = Date.now;
  Date.now = () => now() + 6 * 60 * 1000;
  const late = !!nav.recall("synthetic-5");
  Date.now = now;
  return { kept, late };
})()`, &kept)
	if fmt.Sprint(kept.Kept) != "[false true true true true true]" || kept.Late {
		t.Fatalf("places kept: %v, one six minutes later: %v; want the five newest, and none after five minutes", kept.Kept, kept.Late)
	}
	p.clean("reading position")
}

// TestPWANavSheetAndPull: a sheet follows a drag down on its header and goes
// past a third of its height, else comes back; its content still scrolls,
// and an edge swipe never navigates under it. A pull at the top of the list
// runs the list's own refresh once; a short one runs nothing; while the node
// is away it only says so.
func TestPWANavSheetAndPull(t *testing.T) {
	p := navPage(t)
	models := make([]map[string]any, 0, 16)
	for i := range 16 {
		models = append(models, map[string]any{"id": fmt.Sprintf("synthetic-model-%02d", i), "display": fmt.Sprintf("Synthetic model %02d", i)})
	}
	newModelHosts(p, map[string]map[string]any{"codex.models": {"codex-02": map[string]any{"models": models, "current": map[string]any{"model_id": "synthetic-model-00"}}}})
	p.eval(watchNavJS)
	p.openRow("codex-02")
	p.openModelChoice("model-chip")
	dialog := `document.getElementById("model-dialog")`
	hx, hy := p.centre("#model-dialog .workspace-dialog-head")

	// a short drag down on the header: the sheet follows, its backdrop fades a little, and it comes back
	f := p.down(hx, hy)
	f.to(hx, hy+40, 300*time.Millisecond, 6)
	var held struct{ Y, Fade float64 }
	p.evalInto(`((d) => ({ y: new DOMMatrix(getComputedStyle(d).transform).m42, fade: parseFloat(getComputedStyle(d, "::backdrop").opacity) }))(`+dialog+`)`, &held)
	// (the sheet follows from where the drag was taken: the browser holds back the first moves within its slop)
	if held.Y < 5 || held.Y > 40 || held.Fade >= 1 || held.Fade < 0.8 {
		t.Fatalf("held: the sheet is %.0f px down and its backdrop at %.2f; want it down with the finger (less than its 40 px) and a little faded", held.Y, held.Fade)
	}
	f.up(600 * time.Millisecond)
	p.until("the sheet came back", `((d) => d.open && !d.hasAttribute("data-drag") && !d.style.transform && d.getAnimations().length === 0)(`+dialog+`)`, uiWait)

	// its content still scrolls: a drag down on a list that is not at its top scrolls the list
	choices := `document.querySelector("#model-dialog .model-choices")`
	p.eval(`(` + choices + `.scrollTop = 160, true)`)
	lx, ly := p.centre("#model-dialog .model-choices")
	p.scrollEnds(choices)
	f = p.down(lx, ly)
	f.to(lx, ly+100, 300*time.Millisecond, 10)
	f.up(320 * time.Millisecond)
	p.until("the list in the sheet scrolled", `window.__scrollEnded && `+choices+`.scrollTop < 120`, uiWait)
	p.holds("and the sheet stayed", `((d) => d.open && !d.dataset.closing && !d.style.transform)(`+dialog+`)`)

	// an edge swipe under an open sheet goes nowhere
	f = p.down(8, 330)
	f.to(220, 334, 200*time.Millisecond, 10)
	f.up(210 * time.Millisecond)
	p.holds("no swipe under the sheet", `location.hash === "#/codex/codex-02" && !window.__navs.includes("swipe") && `+dialog+`.open`)

	// dragged past a third of its height it goes, the way Escape closes it: nothing is chosen
	f = p.down(hx, hy)
	f.to(hx, hy+260, 200*time.Millisecond, 10)
	f.up(210 * time.Millisecond)
	p.until("the sheet went", `!document.querySelector("dialog[open]") && !document.getElementById("model-dialog")`, uiWait)
	p.holds("nothing was chosen", `document.getElementById("model-chip").dataset.chosen === "false"`)

	// back to the list, and its refresh after coming back is done
	lists := p.asked("codex.conversations.list")
	p.tapOn("#view .head a.back")
	p.until("the list", `location.hash === "#/" && `+still+fmt.Sprintf(` && window.__tetherActions.filter((a) => a === "codex.conversations.list").length === %d`, lists+1), uiWait)
	p.until("its refresh is done", `!document.querySelector(".refresh-list[data-state=loading]")`, uiWait)
	p.eval(`(document.getElementById("view").scrollTop = 0, true)`)
	lists = p.asked("codex.conversations.list")
	listed := func(n int) string {
		return fmt.Sprintf(`window.__tetherActions.filter((a) => a === "codex.conversations.list").length === %d`, n)
	}

	// a pull at the top: the mark comes down with it, armed past the mark; let go, the list's refresh runs once
	f = p.down(187, 170)
	f.to(187, 370, 300*time.Millisecond, 10)
	p.holds("the mark is down and armed", `((m) => !!m && !m.hidden && m.hasAttribute("data-armed") && parseFloat(getComputedStyle(m).opacity) === 1)(document.querySelector(".pull-mark"))`)
	f.up(320 * time.Millisecond)
	p.until("refreshed, and the mark gone", listed(lists+1)+` && document.querySelector(".pull-mark").hidden`, uiWait)
	p.holds("once", listed(lists+1)+` && document.querySelectorAll("#conv-list a.conv").length === 14`)

	// a short pull runs nothing
	f = p.down(187, 170)
	f.to(187, 250, 300*time.Millisecond, 8)
	p.holds("the mark is down, not armed", `((m) => !m.hidden && !m.hasAttribute("data-armed"))(document.querySelector(".pull-mark"))`)
	f.up(320 * time.Millisecond)
	p.until("the mark went", `document.querySelector(".pull-mark").hidden`, uiWait)
	p.holds("nothing was asked", listed(lists+1))

	// below the top a drag down scrolls the list and pulls nothing
	p.eval(`(document.getElementById("view").scrollTop = 120, true)`)
	p.scrollEnds(`document.getElementById("view")`)
	f = p.down(187, 300)
	f.to(187, 400, 300*time.Millisecond, 10)
	f.up(320 * time.Millisecond)
	p.until("the list scrolled up and came to rest", `window.__scrollEnded && document.getElementById("view").scrollTop < 100`, uiWait)
	p.holds("no mark, nothing asked", `document.querySelector(".pull-mark").hidden && `+listed(lists+1))

	// while the node is away a pull says so, in the calm line a held control says, and asks nothing
	p.eval(`(document.getElementById("view").scrollTop = 0, true)`)
	p.net("block", true)
	p.closeSocket()
	p.until("away", connIs("connecting"), uiWait)
	f = p.down(187, 170)
	f.to(187, 370, 300*time.Millisecond, 10)
	f.up(320 * time.Millisecond)
	p.until("it says so", toastHas("还没连上，连上后再发"), uiWait)
	p.holds("and shows and asks nothing", `document.querySelector(".pull-mark").hidden && `+listed(lists+1))
	p.net("block", false)
	p.eval(`(window.dispatchEvent(new Event("online")), true)`)
	p.until("online again", connIs("online"), 2*uiWait)
	p.clean("sheet and pull")
}

// TestPWANavKeyboardAndTitle: a drag down on the messages puts the keyboard
// away (the field loses the focus); a drag that begins in the field or goes
// up does not. A tap on the title brings the view home: a conversation to
// its newest line, smoothly or at once with reduced motion; the list to its
// top, by the brand or the list's tab.
func TestPWANavKeyboardAndTitle(t *testing.T) {
	p := navPage(t)
	p.eval(watchNavJS)
	p.eval(`(window.__scrolls = [], (() => { for (const name of ["scrollBy", "scrollTo"]) { const f = Element.prototype[name]; Element.prototype[name] = function (o) { window.__scrolls.push(o && o.behavior || "auto"); return f.apply(this, arguments); }; } })(), true)`)
	p.openRow("codex-07")
	focused := `document.activeElement === document.getElementById("msg")`

	// a drag up on the messages, or one that begins in the field, leaves the keyboard up
	thread := `document.querySelector("#view .conversation-scroll")`
	p.eval(`(` + thread + `.scrollTop = 600, document.getElementById("msg").focus(), true)`)
	p.holds("the field has the focus", focused)
	p.scrollEnds(thread)
	f := p.down(187, 420)
	f.to(187, 250, 250*time.Millisecond, 8)
	f.up(270 * time.Millisecond)
	p.holds("a drag up keeps it", focused)
	p.until("the thread came to rest", `window.__scrollEnded`, uiWait)
	mx, my := p.centre("#msg")
	f = p.down(mx, my)
	f.to(mx, my+60, 250*time.Millisecond, 6)
	f.up(270 * time.Millisecond)
	p.holds("a drag from the field keeps it", focused)

	// a drag down on the messages puts it away
	p.scrollEnds(thread)
	f = p.down(187, 250)
	f.to(187, 420, 250*time.Millisecond, 8)
	f.up(270 * time.Millisecond)
	p.until("the keyboard went", `!(`+focused+`) && window.__scrollEnded`, uiWait)

	// the title: to the newest line, smoothly
	p.eval(`(document.querySelector("#view .conversation-scroll").scrollTop = 0, window.__scrolls = [], true)`)
	p.scrollEnds(thread)
	p.tapped("#view .conv-title h1")
	p.until("at the newest, and at rest", `window.__scrollEnded && `+atEndJS, uiWait)
	p.holds("smoothly", `window.__scrolls.includes("smooth")`)
	// with reduced motion, at once
	p.eval(`(document.documentElement.dataset.motion = "reduce", document.querySelector("#view .conversation-scroll").scrollTop = 0, window.__scrolls = [], true)`)
	p.tapped("#view .conv-title h1")
	p.until("at the newest again", atEndJS, uiWait)
	p.holds("at once", `!window.__scrolls.includes("smooth")`)
	p.eval(`(document.documentElement.dataset.motion = "full", true)`)

	// the list: the brand and the list's own tab bring it to its top
	p.tapOn("#view .head a.back")
	p.until("the list", `location.hash === "#/" && `+still, uiWait)
	for _, sel := range []string{".bar .brand", `#tabs a[data-tab="list"]`} {
		p.eval(`(document.getElementById("view").scrollTop = 200, true)`)
		p.tapped(sel)
		p.until("the list at its top by "+sel, `document.getElementById("view").scrollTop === 0 && location.hash === "#/"`, uiWait)
	}
	p.clean("keyboard and title")
}

// TestPWANavScreenshots: the moments of the gestures for review, at 375 x
// 667, light and dark: the swipe held half-way (both layers show), the pull
// mark held, a sheet held half-dismissed.
func TestPWANavScreenshots(t *testing.T) {
	p := navPage(t)
	out := screenshotDir(t)
	newModelHosts(p, map[string]map[string]any{"codex.models": {"codex-02": codexModelsAnswer("gpt-6-astra", "medium")}})
	shots := func(name string) {
		t.Helper()
		for _, scheme := range []string{"light", "dark"} {
			p.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": scheme}}})
			p.screenshot(filepath.Join(out, "nav-"+name+"-375-"+scheme+".png"), 375, 667)
		}
		p.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": "light"}}})
	}

	// the pull, held armed at the top of the list
	f := p.down(187, 170)
	f.to(187, 360, 300*time.Millisecond, 10)
	p.holds("the mark is armed", `document.querySelector(".pull-mark").hasAttribute("data-armed")`)
	shots("pull")
	f.to(187, 180, 600*time.Millisecond, 6)
	f.up(620 * time.Millisecond)
	p.until("the mark went", `document.querySelector(".pull-mark").hidden`, uiWait)

	// the swipe, held half-way: the conversation with the finger, the list beneath it shifted and dimmed
	p.openRow("codex-02")
	f = p.down(8, 330)
	f.to(8+10+187, 332, 300*time.Millisecond, 10)
	p.holds("half-way", `document.getElementById("stack").dataset.nav === "swipe"`)
	shots("swipe-half")
	f.to(20, 332, 600*time.Millisecond, 6)
	f.up(900 * time.Millisecond)
	p.until("sprung back", still+` && location.hash === "#/codex/codex-02"`, uiWait)

	// the model sheet, held half-dismissed
	p.openModelChoice("model-chip")
	hx, hy := p.centre("#model-dialog .workspace-dialog-head")
	var height float64
	p.evalInto(`document.getElementById("model-dialog").getBoundingClientRect().height`, &height)
	f = p.down(hx, hy)
	f.to(hx, hy+10+height/2, 300*time.Millisecond, 10)
	p.holds("half down", `document.getElementById("model-dialog").hasAttribute("data-drag")`)
	shots("sheet-drag")
	f.to(hx, hy+20, 600*time.Millisecond, 6)
	f.up(900 * time.Millisecond)
	p.until("the sheet came back", `((d) => d.open && !d.style.transform)(document.getElementById("model-dialog"))`, uiWait)
	p.clean("screenshots")
}

// A history change while a turn runs adds the new line and stays with the
// reader: following the end keeps following it, and reading further up is
// not pulled. The live line stays up, because the change does not say the
// turn stopped.
func TestPWANewMessagesDoNotShake(t *testing.T) {
	p := navPage(t)
	thread := `document.querySelector("#view .conversation-scroll")`
	p.openRow("codex-04")
	p.until("opened at the newest", atEndJS, uiWait)
	p.emit("codex-04", map[string]any{"type": "codex", "generating": true})
	p.until("the line is up", `!document.getElementById("live").hidden`, uiWait)

	p.rig.mu.Lock()
	p.rig.history["codex-04"] = append(p.rig.history["codex-04"], db.Bubble{ID: "n1", RowID: 25, Role: "assistant", Text: "synthetic new line while it runs", CreatedAt: time.Now().UnixMilli()})
	p.rig.mu.Unlock()
	p.n.EmitData(protocol.EventConversationsChanged, "", map[string]any{"host": "codex", "ids": []string{"codex-04"}})
	p.until("the new line, still at the end, the line still up", `document.getElementById("thread").textContent.includes("synthetic new line while it runs") && `+atEndJS+` && !document.getElementById("live").hidden`, 3*uiWait)

	p.eval(`((s) => { s.scrollTop = 240; return true; })(` + thread + `)`)
	var top float64
	p.evalInto(thread+`.scrollTop`, &top)
	p.rig.mu.Lock()
	p.rig.history["codex-04"] = append(p.rig.history["codex-04"], db.Bubble{ID: "n2", RowID: 26, Role: "assistant", Text: "synthetic line while reading up", CreatedAt: time.Now().UnixMilli()})
	p.rig.mu.Unlock()
	p.n.EmitData(protocol.EventConversationsChanged, "", map[string]any{"host": "codex", "ids": []string{"codex-04"}})
	p.until("the later line", `document.getElementById("thread").textContent.includes("synthetic line while reading up")`, 3*uiWait)
	var now float64
	p.evalInto(thread+`.scrollTop`, &now)
	if now < top-2 || now > top+2 {
		t.Fatalf("reading at %.0f, a new line moved the view to %.0f", top, now)
	}
}

// swipeAcross moves one finger sideways from the middle of sel and lifts.
// dir -1 goes left, 1 goes right.
func (p *hostsPage) swipeAcross(sel string, dir int) {
	p.t.Helper()
	x, y := p.centre(sel)
	f := p.down(x, y)
	f.to(x+float64(dir)*180, y+1, 160*time.Millisecond, 8)
	f.up(180 * time.Millisecond)
}

// TestPWAHostSwipe: a sideways swipe on the list moves one host tab, toward
// Kiro when the finger goes left from Codex and toward 最近 when it goes
// right, and stops at the ends (Claude Code has nothing after it). A swipe
// to the left in a conversation returns to the list. A short drag does neither.
func TestPWAHostSwipe(t *testing.T) {
	p := navPage(t)
	p.holds("codex to start", listHostOn("codex"))
	p.swipeAcross("#conv-list a.conv", -1)
	p.until("left swipe opens Kiro", listHostOn("kiro")+` && document.querySelector("#conv-list a.conv") && location.hash === "#/" && `+still, uiWait)

	x, y := p.centre("#conv-list a.conv")
	f := p.down(x, y)
	f.to(x-24, y, 220*time.Millisecond, 4)
	f.up(240 * time.Millisecond)
	p.holds("a short drag stays on Kiro", listHostOn("kiro")+` && location.hash === "#/"`)

	p.swipeAcross("#conv-list a.conv", 1)
	p.until("right swipe opens Codex", listHostOn("codex")+` && `+still, uiWait)

	p.pickHost("active")
	p.until("the recent list has a row", `document.querySelector("#conv-list a.conv")`, uiWait)
	p.swipeAcross("#conv-list a.conv", 1)
	p.holds("最近 has nothing before it", listHostOn("active"))

	p.pickHost("claude")
	var spot struct{ X, Y float64 }
	p.evalInto(`((r) => ({ x: r.left + r.width / 2, y: Math.min(r.bottom - 24, r.top + 220) }))(document.getElementById("view").getBoundingClientRect())`, &spot)
	f = p.down(spot.X, spot.Y)
	f.to(spot.X-180, spot.Y+1, 160*time.Millisecond, 8)
	f.up(180 * time.Millisecond)
	p.holds("Claude Code has nothing after it", listHostOn("claude")+` && location.hash === "#/"`)

	p.pickHost("codex")
	p.openRow("codex-02")
	p.eval(`(document.querySelector("#thread .bubble:last-of-type").scrollIntoView({ block: "center" }), true)`)
	p.swipeAcross("#thread .bubble:last-of-type", -1)
	p.until("a left swipe leaves the conversation", `location.hash === "#/" && document.getElementById("view").dataset.page === "list" && `+listHostOn("codex")+` && `+still, uiWait)
}
