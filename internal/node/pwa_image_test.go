//go:build uicheck

package node

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math/rand/v2"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/cursor/db"
)

func TestPWACodexPreview(t *testing.T) {
	exe := findBrowser(t)
	home := codexPreviewHome(t, "![对照](large.png)\n\n![日间](second.png)\n\n[打开交互原型](<demo.html>)")
	var data bytes.Buffer
	if err := png.Encode(&data, image.NewRGBA(image.Rect(0, 0, 1080, 600))); err != nil {
		t.Fatal(err)
	}
	data.Write(make([]byte, 2800000))
	for _, file := range []string{"large.png", "second.png"} {
		if err := os.WriteFile(filepath.Join(home, file), data.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	html := `<!-- demo -->
<!DOCTYPE html><meta charset="UTF-8"><style>body{background:#eee}button{width:90vw;height:80vh}</style>
<button id="switch">白天</button><script>
let isolated = false;
try { parent.document.title; } catch { isolated = true; }
const button = document.getElementById("switch");
button.onclick = () => { button.textContent = "夜晚"; parent.postMessage("night", "*"); };
if (isolated && self.origin === "null" && getComputedStyle(document.body).backgroundColor === "rgb(238, 238, 238)") parent.postMessage("isolated", "*");
</script>` + strings.Repeat(" ", 7000000)
	if err := os.WriteFile(filepath.Join(home, "demo.html"), []byte(html), 0o600); err != nil {
		t.Fatal(err)
	}
	server, _ := startBridgeNodeLogs(t, func(cfg *config.Node) {
		cfg.Codex.Disabled = false
		cfg.Codex.Home = home
		cfg.Codex.Executable = filepath.Join(home, "no-codex")
	})
	server.SetCursor(&fakeCursor{running: true, pid: 4242})
	server.SetHistory(newUIHistory())
	srv := httptest.NewServer(server.rem)
	t.Cleanup(srv.Close)
	page := launchBrowser(t, exe).openPage(t)
	page.viewport(655, 824)
	page.navigate(srv.URL + "/")
	page.until("pairing", `document.getElementById("code")`, uiWait)
	res, err := call(t, server, "pair.issue", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	page.fill("code", "#code", res.(map[string]any)["code"].(string))
	page.click("pair", "#view button[type=submit]", "配对")
	page.click("recent", "#list-hosts label", "最近")
	const grouped = `document.querySelectorAll('#conv-list a[data-host="codex"]').length === 2 && document.querySelector('#conv-list li.side-chat')?.previousElementSibling.querySelector('.title')?.textContent === "Main"`
	page.until("recent side chat keeps the older parent", grouped, uiWait)
	page.click("Codex", `#list-hosts label[data-host="codex"]`, "")
	page.until("both Codex rows grouped once", grouped+` && !document.querySelector("#conv-list .software-group")`, uiWait)
	page.screenshot(filepath.Join(screenshotDir(t), "codex-side.png"), 655, 824)
	var stored v2Storage
	page.evalInto(`JSON.parse(localStorage.getItem("tether.v2"))`, &stored)
	if _, err := server.rem.roster.SetGrants(stored.Device.ID, []capability.Action{capability.ConversationPreview}, nil); err != nil {
		t.Fatal(err)
	}
	page.click("side chat", "#conv-list li.side-chat a", "")
	page.until("both inline thumbnails", `[...document.querySelectorAll('.md-image[data-state=big] img')].filter(img => img.naturalWidth === 720).length === 2 && !!document.querySelector("button.md-file") && !document.querySelector(".file-preview")`, uiWait)
	page.click("load original", ".md-image", "")
	page.until("large image", `document.querySelector('.md-image[data-state=shown] img')?.naturalWidth === 1080`, 15*time.Second)
	page.eval(`window.addEventListener("message", ev => { if (ev.source === document.querySelector(".file-preview iframe")?.contentWindow) window.previewStatus = ev.data; }); true`)
	page.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": 390, "height": 844, "deviceScaleFactor": 1, "mobile": true})
	page.click("open preview", "button.md-file", "打开交互原型")
	page.until("script and style inside sandbox", `window.previewStatus === "isolated" && document.querySelector(".file-preview iframe").contentDocument === null`, 25*time.Second)
	page.click("prototype interaction", ".file-preview iframe", "")
	page.until("interacted with preview", `window.previewStatus === "night"`, uiWait)
	page.screenshot(filepath.Join(screenshotDir(t), "codex-preview.png"), 390, 844)
	page.click("close preview", ".file-preview button", "")
	page.until("return to conversation", `!document.querySelector(".file-preview") && location.hash === "#/codex/`+codexBusy+`"`, uiWait)
	page.clean("codex preview")
}

// TestPWAConversationImages: a picture a Cursor reply shows by its path on
// the computer comes over conversation.image. A small one loads by itself; a
// large one says its size, loads on a tap with a progress bar, and opens over
// the page on another tap. Both are kept on the phone, so the page opened
// again shows them without asking the node.
func TestPWAConversationImages(t *testing.T) {
	exe := findBrowser(t)
	n, logs := startBridgeNodeLogs(t)
	n.SetCursor(&fakeCursor{running: true, pid: 4242})
	dir := t.TempDir()
	writePNG := func(name string, w, h int, noise bool) string {
		t.Helper()
		img := image.NewNRGBA(image.Rect(0, 0, w, h))
		r := rand.New(rand.NewPCG(1, 2))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				c := color.NRGBA{40, 120, 200, 255}
				if noise {
					c = color.NRGBA{uint8(r.UintN(256)), uint8(r.UintN(256)), uint8(r.UintN(256)), 255}
				}
				img.SetNRGBA(x, y, c)
			}
		}
		var buf bytes.Buffer
		if err := png.Encode(&buf, img); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	small := writePNG("small.png", 4, 3, false)
	big := writePNG("big.png", 640, 480, true)
	if fi, err := os.Stat(big); err != nil || fi.Size() <= 512<<10 {
		t.Fatalf("the large picture is not large: %v", err)
	}
	hist := newUIHistory()
	now := time.Now().UnixMilli()
	hist.bubbles[uiConv] = append(hist.bubbles[uiConv], db.Bubble{
		ID: "r-img", RowID: 4, Role: "assistant", CreatedAt: now,
		Text: "Here they are.\n\n![small shot](" + small + ")\n\n![big shot](<" + big + ">)\n\nThe path " + filepath.Join(dir, "other.png") + " is only mentioned.",
	})
	n.SetHistory(hist)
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

	card := func(path string) string {
		return `[...document.querySelectorAll('.bubble[data-rowid="4"] .md-image')].find((c) => c.dataset.src === ` + jsonString(path) + `)`
	}
	p.until("two picture cards, the mention is text", `document.querySelectorAll(".md-image").length === 2 && (document.querySelector('.bubble[data-rowid="4"]')?.textContent || "").includes(`+jsonString(filepath.Join(dir, "other.png"))+`) && !document.querySelector('.bubble[data-rowid="4"] em')`, uiWait)
	p.until("the small one loads by itself", `(() => { const img = `+card(small)+`?.querySelector("img.md-image-img"); return img && img.complete && img.naturalWidth === 4 && img.src.startsWith("blob:") && `+card(small)+`.dataset.state === "shown"; })()`, uiWait)
	p.until("the large one waits for a tap", `(() => { const c = `+card(big)+`; return c?.dataset.state === "big" && /^\d+(\.\d)? (KB|MB) · 点按加载$/.test(c.querySelector(".md-image-status").textContent) && c.getAttribute("role") === "button" && !c.querySelector("img"); })()`, uiWait)
	if issues := p.layout(390); len(issues) > 0 {
		t.Fatalf("cards layout: %s", issues)
	}
	p.screenshot(filepath.Join(screenshotDir(t), "images-tap-390.png"), 390, 844)
	p.eval(`(() => { window.__bar = []; new MutationObserver(() => { const f = document.querySelector(".md-image-fill"); if (f) window.__bar.push(f.style.transform); }).observe(document.getElementById("thread"), { subtree: true, childList: true, attributes: true }); return true; })()`)
	p.eval(card(big) + `.click()`)
	p.until("the large one arrives after a progress bar", `(() => { const img = `+card(big)+`?.querySelector("img.md-image-img"); return img && img.complete && img.naturalWidth === 640 && !`+card(big)+`.querySelector(".md-image-bar") && window.__bar.length > 1; })()`, uiWait)
	if got := strings.Count(logs.String(), `conversation image`); got < 4 {
		t.Fatalf("expected the node to serve the pictures in pieces, got %d reads", got)
	}
	p.until("both are kept on the phone", `(async () => { const keys = await (await caches.open("tether-images-v1")).keys(); return keys.length === 2 && Object.keys(JSON.parse(localStorage.getItem("tether.images.v1") || "{}")).length === 2; })()`, uiWait)

	p.eval(card(big) + `.querySelector("img").click()`)
	p.until("the picture opens over the page", `document.querySelector(".image-view > img")?.src === `+card(big)+`.querySelector("img").src`, uiWait)
	p.eval(`document.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true }))`)
	p.until("Esc closes it", `!document.querySelector(".image-view")`, uiWait)

	served := strings.Count(logs.String(), `conversation image`)
	p.eval(`location.reload()`)
	p.until("the conversation again", `location.hash === "#/c/c-alpha" && document.getElementById("thread")?.dataset.loaded === "true"`, uiWait)
	p.until("both come from the phone", `[`+card(small)+`, `+card(big)+`].every((c) => c?.dataset.state === "shown" && c.querySelector("img")?.naturalWidth > 0)`, uiWait)
	if got := strings.Count(logs.String(), `conversation image`); got != served {
		t.Fatalf("the kept pictures were asked for again: %d reads, was %d", got, served)
	}
	if strings.Contains(logs.String(), dir) {
		t.Fatal("a picture's path reached the log")
	}
	p.screenshot(filepath.Join(screenshotDir(t), "images-390.png"), 390, 844)

	// the size that loads by itself is this device's choice on the tools page; 不自动 leaves every picture to a tap
	p.eval(`location.hash = "#/tools"; true`)
	p.until("the setting", `document.getElementById("image-auto")?.textContent === "512 KB" && !document.getElementById("image-setting-state")`, uiWait)
	p.click("a larger size", "#image-auto", "512 KB")
	p.until("1 MB", `document.getElementById("image-auto").textContent === "1 MB" && localStorage.getItem("tether.ui.image-auto") === String(1 << 20)`, uiWait)
	p.eval(`window.__before = true; localStorage.setItem("tether.ui.image-auto", "0"); localStorage.removeItem("tether.images.v1"); caches.delete("tether-images-v1").then(() => { location.hash = "#/c/c-alpha"; location.reload(); }); true`)
	p.until("the conversation once more", `!window.__before && location.hash === "#/c/c-alpha" && document.getElementById("thread")?.dataset.loaded === "true"`, uiWait)
	p.until("none loads by itself", `[`+card(small)+`, `+card(big)+`].every((c) => c?.dataset.state === "big" && !c.querySelector("img")) && /点按加载$/.test(`+card(small)+`.querySelector(".md-image-status").textContent)`, uiWait)
}

// imageCardsOutside lists the picture cards of the thread, or parts of
// them, that reach past the reply they are in.
const imageCardsOutside = `(() => {
  const out = [];
  for (const c of document.querySelectorAll("#thread .md-image")) {
    const b = c.closest(".bubble").getBoundingClientRect(), r = c.getBoundingClientRect();
    if (r.left < b.left - 0.5 || r.right > b.right + 0.5) out.push(c.dataset.state + " card " + Math.round(r.width) + " px in a reply of " + Math.round(b.width));
    if (c.scrollWidth > c.clientWidth + 1) out.push(c.dataset.state + " card scrolls inside");
    for (const k of c.querySelectorAll("*")) {
      const kr = k.getBoundingClientRect();
      if (kr.width && (kr.left < r.left - 0.5 || kr.right > r.right + 0.5)) out.push(c.dataset.state + " ." + k.className + " sticks out");
    }
  }
  return out;
})()`

// TestPWAImageCardsFitTheReply: a picture card stays inside the column of
// its reply whatever it holds (a long name, a long error, a picture wider
// than the screen, the size and its tap), on a phone and on a desktop.
func TestPWAImageCardsFitTheReply(t *testing.T) {
	exe := findBrowser(t)
	n, _ := startBridgeNodeLogs(t)
	n.SetCursor(&fakeCursor{running: true, pid: 4242})
	dir := t.TempDir()
	long := strings.Repeat("v3-4-braun-loop-warm-stone-ring-orange-dot-", 4)
	writePNG := func(name string, w, h int, noise bool) string {
		t.Helper()
		img := image.NewNRGBA(image.Rect(0, 0, w, h))
		r := rand.New(rand.NewPCG(3, 4))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				c := color.NRGBA{214, 92, 40, 255}
				if noise {
					c = color.NRGBA{uint8(r.UintN(256)), uint8(r.UintN(256)), uint8(r.UintN(256)), 255}
				}
				img.SetNRGBA(x, y, c)
			}
		}
		var buf bytes.Buffer
		if err := png.Encode(&buf, img); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	wide := writePNG(long+"wide.png", 1600, 240, false)
	big := writePNG(long+"big.png", 640, 480, true)
	missing := filepath.Join(dir, long+"missing.jpg")
	hist := newUIHistory()
	hist.bubbles[uiConv] = append(hist.bubbles[uiConv], db.Bubble{
		ID: "r-img", RowID: 4, Role: "assistant", CreatedAt: time.Now().UnixMilli(),
		Text: "Three of them.\n\n![新方案 D 暖石白底黑环国际橙点](" + wide + ")\n\n![](" + missing + ")\n\n![" + long + "](" + big + ")",
	})
	n.SetHistory(hist)
	srv := httptest.NewServer(n.rem)
	t.Cleanup(srv.Close)
	p := launchBrowser(t, exe).openPage(t)
	p.viewport(375, 812)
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

	card := func(path string) string {
		return `[...document.querySelectorAll('.bubble[data-rowid="4"] .md-image')].find((c) => c.dataset.src === ` + jsonString(path) + `)`
	}
	p.until("the wide one is shown", `(() => { const img = `+card(wide)+`?.querySelector("img.md-image-img"); return img && img.complete && img.naturalWidth === 1600; })()`, uiWait)
	p.until("the missing one is an error", card(missing)+`?.dataset.state === "error"`, uiWait)
	p.until("the large one waits for a tap", card(big)+`?.dataset.state === "big"`, uiWait)
	// what a node answers that the page does not know yet, as a phone showed it
	p.eval(`(() => { const s = ` + card(missing) + `.querySelector(".md-image-status"); s.textContent = "电脑返回了一个还不认识的错误 "; s.append(Object.assign(document.createElement("span"), { className: "hint", textContent: "no such picture in that message ` + long + `" })); return true; })()`)

	out := screenshotDir(t)
	for _, size := range [][2]int{{375, 812}, {1280, 900}} {
		p.viewport(size[0], size[1])
		p.eval(`new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(() => r(true))))`)
		var issues []string
		p.evalInto(imageCardsOutside, &issues)
		if len(issues) > 0 {
			t.Errorf("at %d px: %s", size[0], strings.Join(issues, "; "))
		}
		if l := p.layout(size[0]); len(l) > 0 {
			t.Errorf("at %d px: %s", size[0], strings.Join(l, "; "))
		}
		p.screenshot(filepath.Join(out, fmt.Sprintf("image-cards-%d.png", size[0])), size[0], size[1])
	}
}
