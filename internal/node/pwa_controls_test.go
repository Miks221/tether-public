//go:build uicheck

package node

import (
	"net/http/httptest"
	"os"
	"testing"

	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/webpush"
)

// TestPWALookControls checks the shared empty hint, the 设置 tab, the
// custom listbox that replaced the native select, and the push rows at
// phone widths. Every string here is made up.
func TestPWALookControls(t *testing.T) {
	exe := findBrowser(t)
	n, _ := startBridgeNodeLogs(t, func(c *config.Node) {
		c.Push.Enabled = true
		if err := os.MkdirAll(c.Paths.Config, 0o700); err != nil {
			t.Fatal(err)
		}
		if _, _, err := webpush.Init(c.VAPIDPath()); err != nil {
			t.Fatal(err)
		}
	})
	n.SetCursor(&fakeCursor{running: true, pid: 4242})
	hist := newUIHistory()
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

	p.click("open conversation", `#conv-list a.conv[href="#/c/`+uiConv+`"]`, "")
	p.until("share control", `document.getElementById("share-open")`, uiWait)
	p.click("share sheet", "#share-open", "")
	p.until("sheet", `document.getElementById("share-sheet")?.open === true && document.getElementById("share-history")`, uiWait)
	p.until("no native select", `document.querySelectorAll("select").length === 0`, uiWait)
	p.click("history", "#share-history .menu-select-trigger", "")
	p.until("history menu", `document.getElementById("share-history-list")?.matches(":popover-open") && document.getElementById("share-history-list").classList.contains("menu-pop") && document.getElementById("share-history-list").getAttribute("role") === "listbox"`, uiWait)
	pressKey(p, "ArrowDown", "ArrowDown", 40)
	pressKey(p, "Enter", "Enter", 13)
	p.until("picked next expiry row", `document.getElementById("share-history").value === "50" && !document.getElementById("share-history-list").matches(":popover-open") && document.activeElement?.classList.contains("menu-select-trigger")`, uiWait)
	p.click("history again", "#share-history .menu-select-trigger", "")
	p.until("history menu again", `document.getElementById("share-history-list")?.matches(":popover-open")`, uiWait)
	pressKey(p, "Escape", "Escape", 27)
	p.until("escape closes the menu", `!document.getElementById("share-history-list").matches(":popover-open") && document.getElementById("share-sheet")?.open === true && document.activeElement?.classList.contains("menu-select-trigger")`, uiWait)
	p.click("history for outside", "#share-history .menu-select-trigger", "")
	p.until("menu before outside tap", `document.getElementById("share-history-list")?.matches(":popover-open")`, uiWait)
	p.click("outside the menu", "#share-title", "")
	p.until("outside tap closes the menu", `!document.getElementById("share-history-list").matches(":popover-open") && document.getElementById("share-sheet")?.open === true`, uiWait)
	if issues := p.layout(390); len(issues) > 0 {
		t.Fatalf("share 390: %s", issues)
	}
	p.viewport(320, 568)
	p.until("sheet at 320", `document.getElementById("share-sheet")?.open === true`, uiWait)
	if issues := p.layout(320); len(issues) > 0 {
		t.Fatalf("share 320: %s", issues)
	}
	p.click("history at 320", "#share-history .menu-select-trigger", "")
	p.until("menu inside the phone", `(() => {
		const m = document.getElementById("share-history-list");
		if (!m?.matches(":popover-open") || !m.classList.contains("menu-pop")) return false;
		const r = m.getBoundingClientRect();
		return r.left >= -1 && r.top >= -1 && r.right <= window.innerWidth + 1 && r.bottom <= window.innerHeight + 1 && !!m.querySelector('[role="option"][aria-selected="true"]');
	})()`, uiWait)
	if issues := p.layout(320); len(issues) > 0 {
		t.Fatalf("share menu 320: %s", issues)
	}
	pressKey(p, "Escape", "Escape", 27)
	p.until("menu closed before leaving", `!document.getElementById("share-history-list").matches(":popover-open")`, uiWait)
	p.click("close sheet", "#share-close", "关闭")
	p.until("sheet closed", `!document.getElementById("share-sheet")`, uiWait)
	// A conversation hides the tab bar. The 设置 tab is on the list.
	p.click("back to list", "a.back", "")
	p.until("list", `location.hash === "#/" && document.querySelector("#tabs a[href='#/tools']") && !document.getElementById("tabs").hidden`, uiWait)

	p.viewport(390, 844)
	p.click("settings tab", `#tabs a[href="#/tools"]`, "设置")
	p.until("settings", `document.querySelector("#view h1")?.textContent === "设置" && document.querySelector('#tabs a[data-tab="tools"]')?.textContent.includes("设置") && !document.querySelector('#tabs a[data-tab="tools"]')?.textContent.includes("工具") && document.querySelectorAll("select").length === 0`, uiWait)
	p.until("push row", `document.querySelector("#push-gaps .push-gap-row .btn")?.textContent === "开启推送"`, uiWait)
	if got := p.text(pushGapJS); got != "" {
		t.Fatalf("push rows: %s", got)
	}
	if issues := p.layout(390); len(issues) > 0 {
		t.Fatalf("settings 390: %s", issues)
	}
	p.viewport(320, 568)
	p.until("push row at 320", `document.querySelector("#push-gaps .btn")?.textContent === "开启推送"`, uiWait)
	if got := p.text(pushGapJS); got != "" {
		t.Fatalf("push rows 320: %s", got)
	}
	if issues := p.layout(320); len(issues) > 0 {
		t.Fatalf("settings 320: %s", issues)
	}

	p.viewport(390, 844)
	p.click("approvals page", "#approvals-page", "")
	p.until("approvals empty", `location.hash === "#/approvals" && document.querySelector("#view h1")?.textContent === "审批" && document.getElementById("approvals-empty") && !document.getElementById("approvals-empty").hidden && document.getElementById("approvals-empty").classList.contains("page-empty") && document.querySelectorAll("select").length === 0`, uiWait)
	if got := p.text(emptyCenterJS); got != "" {
		t.Fatalf("approvals empty: %s", got)
	}
	if issues := p.layout(390); len(issues) > 0 {
		t.Fatalf("approvals 390: %s", issues)
	}
	p.viewport(320, 568)
	p.until("approvals still empty", `!document.getElementById("approvals-empty").hidden`, uiWait)
	if got := p.text(emptyCenterJS); got != "" {
		t.Fatalf("approvals empty 320: %s", got)
	}
	if issues := p.layout(320); len(issues) > 0 {
		t.Fatalf("approvals 320: %s", issues)
	}

	hist.list = hist.list[:0]
	p.navigate(srv.URL + "/?empty=1#/")
	p.until("empty conversation list", `!!document.querySelector("#conv-list > .page-empty") && document.querySelectorAll("select").length === 0`, uiWait)
	if got := p.text(emptyCenterJS); got != "" {
		t.Fatalf("list empty: %s", got)
	}
}

func pressKey(p *cdpPage, key, code string, vk int) {
	p.t.Helper()
	text := ""
	if key == "Enter" {
		text = "\r"
	}
	p.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": key, "code": code, "windowsVirtualKeyCode": vk, "text": text})
	p.call("Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": key, "code": code, "windowsVirtualKeyCode": vk})
}

// emptyCenterJS reports how far an empty hint sits from the middle of the
// content above the tab bar. An empty string means it is there.
const emptyCenterJS = `(() => {
  const e = document.querySelector(".page-empty:not([hidden])");
  if (!e) return "missing";
  const range = document.createRange();
  range.selectNodeContents(e);
  const t = range.getBoundingClientRect();
  if (t.width < 1 || t.height < 1) return "no text";
  const view = document.getElementById("view").getBoundingClientRect();
  const tabs = document.getElementById("tabs").getBoundingClientRect();
  const bottom = tabs.height ? Math.min(view.bottom, tabs.top) : view.bottom;
  const midY = (t.top + t.bottom) / 2;
  const wantY = (view.top + bottom) / 2;
  const midX = (t.left + t.right) / 2;
  const wantX = (view.left + view.right) / 2;
  if (Math.abs(midX - wantX) > 28) return "x " + Math.round(midX) + " want " + Math.round(wantX);
  if (Math.abs(midY - wantY) > 48) return "y " + Math.round(midY) + " want " + Math.round(wantY);
  if (t.top < view.top + 36) return "high";
  return "";
})()`

// pushGapJS reports a push row whose hint and button touch, or two rows
// that touch. An empty string means the gaps are there.
const pushGapJS = `(() => {
  const rows = [...document.querySelectorAll("#push-gaps .push-gap-row")];
  if (!rows.length) return "no row";
  for (let i = 0; i < rows.length; i++) {
    const h = rows[i].querySelector(".hint").getBoundingClientRect();
    const b = rows[i].querySelector(".btn").getBoundingClientRect();
    if (b.left - h.right < 8) return "gap " + Math.round(b.left - h.right);
    if (i === 0) continue;
    const prev = rows[i - 1].getBoundingClientRect();
    const cur = rows[i].getBoundingClientRect();
    if (cur.top - prev.bottom < 8) return "rows " + Math.round(cur.top - prev.bottom);
  }
  return "";
})()`
