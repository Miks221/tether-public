//go:build uicheck

package node

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

const motionW, motionH = 390, 844

// motionShot captures the viewport as it stands (mid-transition included).
func motionShot(p *hostsPage, name string) {
	p.t.Helper()
	p.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": 0, "y": 0})
	var shot struct {
		Data string `json:"data"`
	}
	p.callInto("Page.captureScreenshot", map[string]any{"format": "png"}, &shot)
	raw, err := base64.StdEncoding.DecodeString(shot.Data)
	if err != nil {
		p.t.Fatalf("screenshot %s: %v", name, err)
	}
	path := filepath.Join(screenshotDir(p.t), name)
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		p.t.Fatal(err)
	}
}

func TestPWAMotion(t *testing.T) {
	p := navPage(t)
	p.viewport(motionW, motionH)
	p.eval(watchNavJS)
	p.until("codex list", `document.querySelectorAll("#conv-list a.conv").length === 14 && `+still, uiWait)

	var flips0 int
	p.evalInto(`window.__listFlips || 0`, &flips0)
	if flips0 != 0 {
		t.Fatalf("first paint flipped %d rows; want none", flips0)
	}

	p.rig.mu.Lock()
	slices.Reverse(p.rig.lists["codex"])
	p.rig.mu.Unlock()
	p.click("refresh list", "#view .list-head > .btn.refresh-list", "")
	p.until("list reversed", `document.querySelector("#conv-list a.conv")?.getAttribute("href") === "#/codex/codex-13" && `+still, uiWait)
	var flips1 int
	p.evalInto(`window.__listFlips || 0`, &flips1)
	if flips1 <= flips0 {
		t.Fatalf("a later list paint did not FLIP: __listFlips %d after %d", flips1, flips0)
	}
	motionShot(p, "list-reorder-390.png")

	var callout string
	p.evalInto(`(() => {
	  const e = document.querySelector("#conv-list a.conv");
	  const v = (e.style.webkitTouchCallout || getComputedStyle(e).webkitTouchCallout || getComputedStyle(e).getPropertyValue("-webkit-touch-callout") || "").trim();
	  if (v === "none") return "none";
	  for (const sheet of document.styleSheets) {
	    let rules;
	    try { rules = sheet.cssRules; } catch (err) { continue; }
	    for (const r of rules) {
	      if (r.cssText && r.cssText.indexOf("-webkit-touch-callout") >= 0 && r.cssText.indexOf("none") >= 0) return "none";
	    }
	  }
	  return v;
	})()`, &callout)
	if callout != "none" {
		t.Fatalf("list links -webkit-touch-callout %q, want none", callout)
	}

	sel := `#conv-list a[href="#/codex/codex-03"]`
	p.eval(`(document.querySelector(` + jsonString(sel) + `).scrollIntoView({ block: "center" }), true)`)
	p.eval(`(window.__layer = document.getElementById("view"), window.__navs = [], window.__anims = [], true)`)
	// freeze the first painted frame: a snappy spring can sit at identity
	// while data-nav is still "push", which is too late to read parallax
	p.eval(`(() => {
	  window.__pushPose = null;
	  window.__pushPaused = [];
	  const stack = document.getElementById("stack");
	  const obs = new MutationObserver(() => {
	    if (stack.dataset.nav !== "push") return;
	    obs.disconnect();
	    requestAnimationFrame(() => requestAnimationFrame(() => {
	      const anims = document.getAnimations ? document.getAnimations() : [];
	      const paused = [];
	      for (let i = 0; i < anims.length; i++) {
	        const a = anims[i];
	        if (a.playState !== "running" && a.playState !== "finished") continue;
	        try {
	          const d = a.effect && a.effect.getComputedTiming ? a.effect.getComputedTiming().duration : 0;
	          if (typeof d === "number" && d > 0) a.currentTime = d * 0.4;
	          a.pause();
	          paused.push(a);
	        } catch (err) {}
	      }
	      window.__pushPaused = paused;
	      const px = (el) => {
	        if (!el) return 0;
	        try { return new DOMMatrix(getComputedStyle(el).transform).m41; } catch (err) { return 0; }
	      };
	      window.__pushPose = { page: px(document.getElementById("view")), list: px(window.__layer) };
	    }));
	  });
	  obs.observe(stack, { attributes: true, attributeFilter: ["data-nav"] });
	  return true;
	})()`)
	p.tapOn(sel)
	p.until("push pose captured", `!!window.__pushPose`, uiWait)
	var push struct{ Page, List float64 }
	p.evalInto(`window.__pushPose`, &push)
	if push.Page <= 0 || push.List >= 0 {
		t.Fatalf("push parallax: page %.0f px, list %.0f px; want the page in from the right and the list shifted left", push.Page, push.List)
	}
	motionShot(p, "push-390.png")
	p.eval(`(() => {
	  const paused = window.__pushPaused || [];
	  for (let i = 0; i < paused.length; i++) {
	    try { paused[i].play(); } catch (err) {}
	  }
	  window.__pushPaused = null;
	  return true;
	})()`)
	p.until("the conversation", `location.hash === "#/codex/codex-03" && document.getElementById("thread")?.dataset.loaded === "true" && `+still, uiWait)
	p.holds("push used transform", `window.__navs.includes("push") && window.__anims.includes("transform")`)
	p.holds("nothing left moving", still+` && !document.getElementById("stack").dataset.nav && [...document.querySelectorAll("#stack > *, #tabs")].every((e) => !e.style.transform && !e.style.opacity)`)

	p.eval(`(window.__layer = document.querySelector("#stack > .view:not(#view)") || window.__layer, true)`)
	f := p.down(8, 330)
	f.to(70, 331, 400*time.Millisecond, 8)
	p.holds("the swipe is under way", `document.getElementById("stack").dataset.nav === "swipe" && !`+keptLayer+`.hidden`)
	var swipe struct{ Page, List, Scrim float64 }
	p.evalInto(`({ page: `+shiftOf(`document.getElementById("view")`)+`, list: `+shiftOf(keptLayer)+`, scrim: parseFloat(getComputedStyle(document.querySelector(".nav-scrim")).opacity) })`, &swipe)
	if swipe.Page < 25 || swipe.Page > 90 || swipe.List > -80 || swipe.List < -130 || swipe.Scrim < 0.18 || swipe.Scrim > 0.32 {
		t.Fatalf("held swipe: page %.0f, list %.0f, scrim %.2f", swipe.Page, swipe.List, swipe.Scrim)
	}
	motionShot(p, "swipe-390.png")
	f.up(700 * time.Millisecond)
	p.until("sprung back", still+` && location.hash === "#/codex/codex-03" && `+keptLayer+`.hidden`, uiWait)

	f = p.down(8, 330)
	f.to(96, 332, 80*time.Millisecond, 8)
	f.up(90 * time.Millisecond)
	p.until("back on the list by a flick", `location.hash === "#/" && document.getElementById("view") === `+keptLayer+` && `+still, uiWait)
	p.holds("flick left nothing moved", `[...document.querySelectorAll("#stack > *, #tabs")].every((e) => !e.style.transform && !e.style.opacity) && !document.getElementById("stack").dataset.nav`)

	var hasVT bool
	p.evalInto(`typeof document.startViewTransition === "function" && document.documentElement.dataset.motion !== "reduce"`, &hasVT)
	p.eval(`(window.__navs = [], true)`)
	p.click("tools tab", "#tabs a", "设置")
	p.until("tools", `document.querySelector("#view h1")?.textContent === "设置" && `+still, uiWait)
	if hasVT {
		p.holds("tabs used a view transition", `window.__navs.includes("swap")`)
	}
	motionShot(p, "tab-switch-390.png")
	p.click("list tab", "#tabs a", "对话")
	p.until("the list by its tab", `location.hash === "#/" && `+still, uiWait)

	p.openRow("codex-04")
	p.eval(`(() => {
	  const thread = document.getElementById("thread");
	  const n = document.createElement("div");
	  n.className = "bubble assistant markdown motion-item";
	  n.textContent = "synthetic appended reply";
	  thread.append(n);
	  return true;
	})()`)
	p.until("appended line", `[...document.querySelectorAll("#thread .bubble")].some((e) => e.textContent.includes("synthetic appended reply"))`, uiWait)
	motionShot(p, "thread-append-390.png")

	p.eval(`(async () => {
	  const href = [...document.querySelectorAll("link[rel=modulepreload]")].map((l) => l.href).find((h) => h.includes("/app/motion.js"));
	  const { zoomFrom } = await import(href);
	  const from = document.querySelector("#thread .bubble") || document.getElementById("thread");
	  const pic = document.createElement("img");
	  pic.src = "data:image/gif;base64,R0lGODlhAQABAIAAAAAAAP///ywAAAAAAQABAAACAUwAOw==";
	  pic.alt = "synthetic";
	  const view = document.createElement("div");
	  view.className = "image-view";
	  view.setAttribute("role", "dialog");
	  view.append(pic);
	  document.body.append(view);
	  zoomFrom(pic, from, false);
	  return true;
	})()`)
	p.until("image viewer", `!!document.querySelector(".image-view > img")`, uiWait)
	motionShot(p, "image-viewer-390.png")
	p.eval(`(document.querySelector(".image-view")?.remove(), true)`)

	p.tapOn("#view .head a.back")
	p.until("list again", `location.hash === "#/" && `+still, uiWait)
	p.eval(`(document.documentElement.dataset.motion = "reduce", window.__anims = [], window.__navs = [], true)`)
	p.openRow("codex-06")
	p.holds("reduced motion did not slide", `window.__anims.every((k) => k === "opacity")`)
	p.holds("and came to rest", still+` && !document.getElementById("stack").dataset.nav`)
	p.clean("motion")
}
