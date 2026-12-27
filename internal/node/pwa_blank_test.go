//go:build uicheck

package node

// White screen on the home-screen PWA: a reload mid-stack must not send
// history.go into another document; a bfcache restore must keep a visible
// view; a new service worker must not reload while the page is on screen;
// coming back to a kept list that lost its rows must paint the cache at
// once. Every text is made up.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miks221/tether-public/web"
)

const blankWait = 12 * time.Second

func TestPWADiagnosticLateScript(tester *testing.T) {
	page := pairedHostsPage(tester)
	page.call("Network.enable", nil)
	page.call("Network.setBypassServiceWorker", map[string]any{"bypass": true})
	page.call("Network.setBlockedURLs", map[string]any{"urls": []string{"*/app/diagnostics.js*"}})
	page.navigate(page.url + "?ui=classic#/")
	page.until("app runs independently", `location.search === "?ui=classic" && !window.tetherDiagnostics && !!document.querySelector("#conv-list .conv")`, blankWait)
	page.call("Network.setBlockedURLs", map[string]any{"urls": []string{}})
	page.eval(`(() => {
		const script = document.createElement("script");
		script.src = document.querySelector('script[src*="/diagnostics.js"]').src;
		localStorage.setItem("tether.diag.v1", JSON.stringify({pending:[{at:1, event:"script", build:""}]}));
		document.head.append(script);
		return true;
	})()`)
	page.until("late monitor recognizes a running interface", `window.tetherDiagnostics && !window.tetherDiagnostics.pending().length && JSON.parse(localStorage.getItem("tether.diag.v1")).events.some(entry => entry.event === "ready")`, uiWait)
}

func TestPWADiagnosticOfflineShell(tester *testing.T) {
	var fail atomic.Bool
	handler := web.Handler()
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if fail.Load() && request.URL.Path == "/" {
			writer.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		handler.ServeHTTP(writer, request)
	}))
	tester.Cleanup(server.Close)
	page := launchBrowser(tester, findBrowser(tester)).openPage(tester)
	page.navigate(server.URL + "/")
	page.until("worker controls the shell", `!!navigator.serviceWorker.controller`, blankWait)
	page.eval(`(async () => {
		for (const name of await caches.keys()) {
			if (name.startsWith("tether-shell-")) await (await caches.open(name)).delete("/");
		}
		return true;
	})()`)
	fail.Store(true)
	page.navigate(server.URL + "/?ui=tone")
	page.until("fallback even without cached HTML", `document.body.innerText.includes("shell-failed") && !!document.querySelector('a[href="/index.html"]')`, blankWait)
	page.until("failure marker is independent of the shell version", `(async () => {
		const cache = await caches.open("tether-diagnostics-v1");
		const marker = await (await cache.match("/.tether-shell-failure")).json();
		return marker.at > 0 && marker.build.length === 10;
	})()`, uiWait)
	fail.Store(false)
	page.navigate(server.URL + "/index.html")
	page.until("shell failure survives return to network", `localStorage.getItem("tether.diag.v1")?.includes("shell-failed")`, blankWait)
}

func TestPWADiagnosticOldNode(tester *testing.T) {
	page := pairedHostsPage(tester)
	var received atomic.Bool
	page.n.Handle("client.metrics", func(_ context.Context, _ Caller, raw json.RawMessage) (any, error) {
		if strings.Contains(string(raw), "rejection") {
			received.Store(true)
		}
		return map[string]bool{"ok": true}, nil
	})
	page.eval(`(() => {
		window.dispatchEvent(new PromiseRejectionEvent("unhandledrejection", {promise:Promise.resolve(), reason:"synthetic-secret"}));
		return true;
	})()`)
	page.navigate(page.url + "?ui=tone#/")
	waitFor(tester, blankWait, received.Load)
	page.until("old node leaves summary pending", `JSON.parse(localStorage.getItem("tether.diag.v1")).pending.some(entry => entry.event === "rejection")`, uiWait)
	page.holds("reports exclude raw exception", `!localStorage.getItem("tether.diag.v1").includes("synthetic-secret")`)
}

func TestPWADiagnosticStartup(tester *testing.T) {
	page := pairedHostsPage(tester)
	page.call("Network.enable", nil)
	page.call("Network.setBypassServiceWorker", map[string]any{"bypass": true})
	page.call("Network.setBlockedURLs", map[string]any{"urls": []string{"*/app/app.js*"}})
	page.navigate(page.url + "?ui=classic#/codex/synthetic-private-id")
	page.until("standalone startup warning", `document.querySelector("#pwa-diagnostics[open]")?.textContent.includes("启动")`, 16*time.Second)
	page.holds("startup recorded without main bundle", `!document.querySelector("#view").children.length &&
		localStorage.getItem("tether.diag.v1").includes("startup-timeout") &&
		!localStorage.getItem("tether.diag.v1").includes("synthetic-private-id")`)
	page.eval(`(window.dispatchEvent(new PageTransitionEvent("pagehide")), true)`)
	page.holds("clean exit clears launch marker", `!sessionStorage.getItem("tether.diag.start")`)
	page.call("Network.setBlockedURLs", map[string]any{"urls": []string{}})
	page.navigate(page.url + "?ui=tone#/tools/device")
	page.until("settings after re-opening", `!!document.querySelector("#open-diagnostics")`, uiWait)
	page.eval(`(() => {
		const create = URL.createObjectURL.bind(URL);
		URL.createObjectURL = blob => { window.diagnosticFile = blob; return create(blob); };
		return true;
	})()`)
	page.click("read diagnostics", "#open-diagnostics", "查看日志")
	page.until("diagnostic survived reopen", `document.querySelector("#pwa-diagnostics[open]")?.textContent.includes("启动超时") && !!document.querySelector("#export-diagnostics")`, uiWait)
	var exported string
	page.evalInto("window.diagnosticFile.text()", &exported)
	if !json.Valid([]byte(exported)) || !strings.Contains(exported, "startup-timeout") || strings.Contains(exported, "synthetic-private-id") {
		tester.Fatal("expected redacted, valid diagnostic export")
	}
	waitFor(tester, 18*time.Second, func() bool {
		page.n.loadsMu.Lock()
		defer page.n.loadsMu.Unlock()
		raw, err := json.Marshal(page.n.loads)
		return err == nil && strings.Contains(string(raw), "startup-timeout") && !strings.Contains(string(raw), "synthetic-private-id")
	})
}

func TestPWADiagnosticBlank(tester *testing.T) {
	page := navPage(tester)
	page.eval(`(() => {
		const view = document.querySelector("#view");
		view.hidden = true;
		window.dispatchEvent(new ErrorEvent("error", {message:"private-message", filename:location.origin+"/app/app.js?key=private-key", lineno:321}));
		window.dispatchEvent(new PromiseRejectionEvent("unhandledrejection", {promise: Promise.resolve(), reason:"private-reason"}));
		return true;
	})()`)
	page.until("independent blank view warning", `document.querySelector("#pwa-diagnostics[open]")?.textContent.includes("视图")`, 16*time.Second)
	page.holds("only safe markers recorded", `(() => {
		const log = localStorage.getItem("tether.diag.v1");
		return log.includes("view-blank") && log.includes("321") && log.includes("rejection") && !log.includes("private-");
	})()`)
	page.holds("manual recovery does not force a reload", `document.querySelector("#view").hidden && !!document.querySelector("#retry-diagnostics")`)
	page.until("live report accepted", `window.tetherDiagnostics.pending().length === 0`, uiWait)
	page.n.loadsMu.Lock()
	defer page.n.loadsMu.Unlock()
	raw, err := json.Marshal(page.n.loads)
	if err != nil || !strings.Contains(string(raw), "view-blank") || strings.Contains(string(raw), "private-") {
		tester.Fatal("expected redacted live diagnostics")
	}
}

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
