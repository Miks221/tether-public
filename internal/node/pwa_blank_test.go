//go:build uicheck

package node

// White screen on the home-screen PWA: a reload mid-stack must not send
// history.go into another document; a bfcache restore must keep a visible
// view; a new service worker must not reload while the page is on screen;
// coming back to a kept list that lost its rows must paint the cache at
// once. Every text is made up.

import (
	"fmt"
	"testing"
	"time"
)

const blankWait = 12 * time.Second

// TestPWAReloadThenBackStaysInDocument: a conversation opened from the list,
// then location.reload (as a new shell does), is a direct arrival in this
// document (d === -1). Back takes #/ in place; the JS heap stays.
func TestPWAReloadThenBackStaysInDocument(t *testing.T) {
	p := navPage(t)
	p.openRow("codex-03")
	p.holds("one entry above the list before reload", `history.state.d === 1 && history.state.g`)
	p.eval(`(location.reload(), true)`)
	p.until("the conversation after reload", `location.hash === "#/codex/codex-03" && document.getElementById("thread")?.dataset.loaded === "true" && `+still, blankWait)
	p.until("online after reload", connIs("online"), blankWait)
	p.holds("this document does not own the entry below", `history.state.d === -1 && !!history.state.g`)
	p.eval(`(window.__stay = true, true)`)
	p.tapOn("#view .head a.back")
	p.until("the list in this document", `location.hash === "#/" && document.getElementById("view").dataset.page === "list" && document.querySelectorAll("#conv-list a.conv").length === 14 && `+still, uiWait)
	p.holds("the heap was not replaced", `window.__stay === true`)
	p.holds("the list took this entry", `history.state.d === 0`)
}

// TestPWABfcacheRestoreKeepsAView: pageshow with persisted, after the view
// was hidden and the stack left mid-transition, puts a visible #view back
// and clears data-nav.
func TestPWABfcacheRestoreKeepsAView(t *testing.T) {
	p := navPage(t)
	p.eval(`(() => {
    const v = document.getElementById("view");
    v.hidden = true;
    v.inert = true;
    v.style.transform = "translateX(100%)";
    document.getElementById("stack").dataset.nav = "push";
    return true;
  })()`)
	p.eval(`(window.dispatchEvent(new PageTransitionEvent("pageshow", { persisted: true })), true)`)
	p.until("a visible view", `(() => {
    const v = document.getElementById("view");
    if (!v || v.hidden || v.inert) return false;
    const r = v.getBoundingClientRect();
    return r.width > 8 && r.height > 8 && !document.getElementById("stack").dataset.nav;
  })()`, uiWait)
	p.holds("the list is still there", `document.querySelectorAll("#conv-list a.conv").length === 14`)
}

// TestPWASWTakeoverWaitsWhileHidden: a new shell does not reload a hidden
// page, however long it stays idle; it reloads once the list is visible
// and idle again.
func TestPWASWTakeoverWaitsWhileHidden(t *testing.T) {
	p := navPage(t)
	p.eval(`(() => {
    window.__vis = "hidden";
    Object.defineProperty(document, "visibilityState", { configurable: true, get: () => window.__vis });
    window.__stay = true;
    window.__tetherIdleMs = 80;
    if (typeof window.__tetherNewShell !== "function") throw new Error("no shell reload");
    window.__tetherNewShell();
    return true;
  })()`)
	time.Sleep(600 * time.Millisecond)
	p.holds("no reload while hidden", `window.__stay === true`)
	p.eval(`(window.__vis = "visible", true)`)
	p.until("reload once visible and idle", `window.__stay !== true && document.querySelectorAll("#conv-list a.conv").length === 14 && `+connIs("online"), blankWait)
}

// TestPWASWTakeoverWaitsOffList: a new shell does not reload a conversation
// left idle, nor the list the moment it comes back to it; the list reloads
// after its own idle.
func TestPWASWTakeoverWaitsOffList(t *testing.T) {
	p := navPage(t)
	p.openRow("codex-03")
	p.eval(`(() => {
    window.__stay = true;
    window.__tetherIdleMs = 400;
    if (typeof window.__tetherNewShell !== "function") throw new Error("no shell reload");
    window.__tetherNewShell();
    return true;
  })()`)
	time.Sleep(1200 * time.Millisecond)
	p.holds("no reload on a conversation", `window.__stay === true`)
	p.tapOn("#view .head a.back")
	p.until("back on the list", `location.hash === "#/" && document.getElementById("view").dataset.page === "list"`, uiWait)
	p.holds("no reload on the way back", `window.__stay === true`)
	p.until("reload after idle on the list", `window.__stay !== true && location.hash === "#/" && document.querySelectorAll("#conv-list a.conv").length === 14 && `+connIs("online"), blankWait)
}

// TestPWASWTakeoverReloadsAfterIdle: a new shell on the visible list reloads
// after a short idle with no input (tests set __tetherIdleMs; the page uses
// 10 min), and the next open does not report the reload as a killed page.
func TestPWASWTakeoverReloadsAfterIdle(t *testing.T) {
	p := navPage(t)
	p.eval(`(() => {
    window.__stay = true;
    window.__tetherIdleMs = 80;
    if (typeof window.__tetherNewShell !== "function") throw new Error("no shell reload");
    window.__tetherNewShell();
    return true;
  })()`)
	p.until("reload after idle", `window.__stay !== true && document.querySelectorAll("#conv-list a.conv").length === 14 && `+connIs("online"), blankWait)
	deadline := time.Now().Add(blankWait + 15*time.Second)
	for {
		p.n.loadsMu.Lock()
		var got *pageLoad
		for i := range p.n.loads {
			if l := &p.n.loads[i]; l.Kind == "open" && l.Nav != nil && l.Nav.Type == "reload" {
				got = l
			}
		}
		var prev string
		if got != nil {
			prev = got.Prev
		}
		p.n.loadsMu.Unlock()
		if got != nil {
			if prev != "" {
				t.Fatalf("a reload for a new shell was reported as %q", prev)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("no open report after the reload")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// TestPWAReportsKilledWhenPreviousSessionHadNoPagehide: a heartbeat left
// without pagehide is reported once on the next open as prev:killed.
func TestPWAReportsKilledWhenPreviousSessionHadNoPagehide(t *testing.T) {
	p := navPage(t)
	p.call("Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": `try { localStorage.setItem("tether.hb.v1", JSON.stringify({at: Date.now()-4000, vis:"v", born: Date.now()-120000, visAt: Date.now()-4000})); } catch (e) {}`})
	p.eval(`(location.reload(), true)`)
	p.until("online after reload", connIs("online"), blankWait)
	deadline := time.Now().Add(blankWait)
	var found bool
	for time.Now().Before(deadline) {
		p.n.loadsMu.Lock()
		for _, l := range p.n.loads {
			if l.Kind == "open" && l.Prev == "killed" && l.PrevVis == "v" && l.PrevGap != nil && l.PrevAge != nil {
				found = true
				break
			}
		}
		p.n.loadsMu.Unlock()
		if found {
			break
		}
		time.Sleep(80 * time.Millisecond)
	}
	if !found {
		t.Fatal("open report did not carry prev=killed after a session without pagehide")
	}
}

// TestPWAListAgainPaintsCacheWhenEmpty: the kept list under a conversation
// with its rows removed paints them from the cache on the way back, even
// when the node does not answer.
func TestPWAListAgainPaintsCacheWhenEmpty(t *testing.T) {
	p := navPage(t)
	p.openRow("codex-03")
	var n int
	p.evalInto(`(() => {
    const ul = document.querySelector("#stack > .view:not(#view) #conv-list");
    if (!ul) return -1;
    ul.replaceChildren();
    return ul.querySelectorAll("a.conv").length;
  })()`, &n)
	if n != 0 {
		t.Fatalf("the kept list still has %d rows; want it emptied", n)
	}
	p.net("silent", true)
	p.tapOn("#view .head a.back")
	p.until("rows from the cache", `location.hash === "#/" && document.querySelectorAll("#conv-list a.conv").length === 14 && `+still, uiWait)
	p.holds("the node was not waited on", fmt.Sprintf(`document.querySelectorAll("#conv-list a.conv").length === 14`))
}
