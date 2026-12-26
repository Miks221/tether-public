//go:build uicheck

package node

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Miks221/tether-public/internal/kiro"
)

// Cursor appearance follows the system in every view. Saved legacy choices
// migrate to the same palette without changing contrast or hiding content.

// contrastJS is the lowest contrast ratio between the text colour and the
// background it sits on, over the text the views show (the first opaque
// background up the tree): what a person reads to act (titles, messages,
// buttons, tags, the verb of an activity row). The details of an activity
// row are left out on purpose: they are Cursor's quietest text level (36%),
// which is under 4.5:1 in Cursor too; pwa_look_test.go holds them to
// Cursor's value instead.
const contrastJS = `(() => {
  const canvas = document.createElement("canvas"); canvas.width = canvas.height = 1;
  const ctx = canvas.getContext("2d", {willReadFrequently: true});
  const parse = (c) => { ctx.clearRect(0, 0, 1, 1); ctx.fillStyle = c; ctx.fillRect(0, 0, 1, 1); const p = [...ctx.getImageData(0, 0, 1, 1).data]; p[3] /= 255; return p; };
  const over = (a, b) => [a[0]*a[3]+b[0]*(1-a[3]), a[1]*a[3]+b[1]*(1-a[3]), a[2]*a[3]+b[2]*(1-a[3]), 1];
  const lum = ([r, g, b]) => { const f = (v) => { v /= 255; return v <= 0.03928 ? v / 12.92 : Math.pow((v + 0.055) / 1.055, 2.4); }; return 0.2126 * f(r) + 0.7152 * f(g) + 0.0722 * f(b); };
  const backdrop = (e) => { const layers = []; for (let n = e; n; n = n.parentElement) { const c = parse(getComputedStyle(n).backgroundColor); layers.push(c); if (c[3] === 1) break; } return layers.reverse().reduce((b, a) => over(a, b), [255, 255, 255, 1]); };
  const ratio = (a, b) => { const x = lum(a), y = lum(b); return (Math.max(x, y) + 0.05) / (Math.min(x, y) + 0.05); };
  const worst = [];
  for (const e of document.querySelectorAll("#view :is(.title, .when, .meta, .badge, h1, .conv-sub, .host-count, .bubble, .activity-verb, summary, .kind, .body, .btn:not(:disabled), .host-note)")) {
    if (!e.getClientRects().length || !(e.textContent || "").trim()) continue;
    const fg = parse(getComputedStyle(e).color);
    // Send and stop icons sit on a smaller painted circle inside their touch target.
    const bg = e.matches('.send-button, .stop-button') ? over(parse(getComputedStyle(e, '::before').backgroundColor), backdrop(e)) : backdrop(e);
    const r = ratio(over(fg, bg), bg);
    worst.push([r, e.className.toString().slice(0, 30) || e.tagName.toLowerCase()]);
  }
  worst.sort((a, b) => a[0] - b[0]);
  return worst.slice(0, 3);
})()`

func TestPWANewViewsInEveryColourScheme(t *testing.T) {
	p := pairedHostsPage(t)
	p.rig.mu.Lock()
	list := manyConversations("codex", 9)
	list[0].ID = hostCodexA // the one the test opens
	p.rig.lists["codex"] = list
	p.rig.history[hostCodexA] = codexLongThread()
	p.rig.asks[hostKiroA] = []kiro.Ask{approval("tc-theme", "Run shell command", "go test ./... -count=1"), approval("tc-cut", "Run shell command", strings.Repeat("go test ./... -count=1 ", 24))}
	p.rig.mu.Unlock()
	out := screenshotDir(t)

	for _, scheme := range []string{"light", "dark"} {
		for _, legacy := range []string{"tether", "claude", "watch"} {
			name := scheme + "-" + legacy
			p.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": scheme}}})
			p.eval(`(localStorage.setItem("tether.ui.theme", ` + jsonString(legacy) + `), true)`)
			p.navigate(p.url + "?appearance=" + name + "#/tools")
			p.until(name+": one appearance", `!document.documentElement.dataset.theme && !localStorage.getItem("tether.ui.theme") && !document.getElementById("theme-switch") && !!document.getElementById("reduce-motion")`, uiWait)
			if legacy == "tether" {
				p.viewport(375, 667)
				p.screenshot(filepath.Join(out, "tools-375-"+scheme+".png"), 375, 667)
			}
			p.eval(`(location.hash = "#/", true)`)
			p.viewport(375, 667)

			// the list
			p.pickHost("codex")
			p.until(name+": the list", `document.querySelectorAll("#conv-list a.conv").length === 9`, uiWait)
			var worst [][]any
			p.evalInto(contrastJS, &worst)
			for _, w := range worst {
				if ratio, _ := w[0].(float64); ratio < 4.5 {
					t.Errorf("%s list: %v has contrast %.2f, want at least 4.5", name, w[1], ratio)
				}
			}
			p.screenshot(filepath.Join(out, fmt.Sprintf("theme-list-%s.png", name)), 375, 667)

			// the conversation, a run opened
			p.click(name+": open", `#conv-list a[href$="`+hostCodexA+`"]`, "")
			p.until(name+": thread", `document.querySelectorAll("#thread .bubble").length === 10`, uiWait)
			p.click(name+": open the run", "#thread details.tool-run > summary", "")
			p.until(name+": run open", `document.querySelector("#thread details.tool-run").open`, uiWait)
			p.evalInto(contrastJS, &worst)
			for _, w := range worst {
				if ratio, _ := w[0].(float64); ratio < 4.5 {
					t.Errorf("%s conversation: %v has contrast %.2f, want at least 4.5", name, w[1], ratio)
				}
			}
			p.screenshot(filepath.Join(out, fmt.Sprintf("theme-conversation-%s.png", name)), 375, 667)

			// a Kiro request
			p.eval(`(location.hash = "#/kiro/` + hostKiroA + `", true)`)
			p.until(name+": the request", `document.querySelectorAll("#asks .card").length === 2 && !!document.querySelector("#asks .ask-warn")`, uiWait)
			p.evalInto(contrastJS, &worst)
			for _, w := range worst {
				if ratio, _ := w[0].(float64); ratio < 4.5 {
					t.Errorf("%s request: %v has contrast %.2f, want at least 4.5", name, w[1], ratio)
				}
			}
			p.screenshot(filepath.Join(out, fmt.Sprintf("theme-ask-%s.png", name)), 375, 667)
			p.eval(`(location.hash = "#/", true)`)
			p.until(name+": back on the list", `location.hash === "#/" && !document.getElementById("tabs").hidden`, uiWait)
		}
	}
	p.viewport(390, 844)
	p.clean("every colour scheme")
}
