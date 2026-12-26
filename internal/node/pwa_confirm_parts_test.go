//go:build uicheck

package node

import (
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

// TestPWAConfirmParts: a body written in "## " / "### " parts shows its open
// parts in order and the "### " ones folded until tapped.
func TestPWAConfirmParts(t *testing.T) {
	exe := findBrowser(t)
	n, _ := startBridgeNodeLogs(t)
	body := "## 问题\n列表顺序反了\n\n## 步骤\n1. 补回归测试\n2. 改比较函数\n\n" +
		"### 原始反馈\n排序不对，麻烦看一下\n\n### 更多信息\n处理单：demo:1"
	payload, err := json.Marshal(map[string]any{
		"id": "talos:demo:1", "source": "talos", "title": "演示 · 做法待确认", "summary": "列表顺序反了",
		"body": body, "draft": "同意按此做法开始",
		"choices":    []map[string]string{{"id": "revise", "label": "修正", "input": "text"}},
		"expires_in": 600,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := call(t, n, "confirm.submit", string(payload)); err != nil {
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
	p.until("the card", `document.querySelector('a[href="#/confirm/talos%3Ademo%3A1"]')`, uiWait)
	p.click("open", `a[href="#/confirm/talos%3Ademo%3A1"]`, "查看")
	p.until("parts in order", `[...document.querySelectorAll(".confirm-part > .confirm-kicker")].map((e) => e.textContent).join(",") === "问题,步骤,原始反馈,更多信息"`, uiWait)
	p.until("two folded", `document.querySelectorAll("details.confirm-part:not([open])").length === 2`, uiWait)
	p.until("no raw body", `![...document.querySelectorAll(".confirm-body")].some((e) => e.textContent.includes("## ")) && !document.body.innerText.includes("## ")`, uiWait)
	p.screenshot(filepath.Join(screenshotDir(t), "confirm-parts-390.png"), 390, 844)
	if issues := p.layout(390); len(issues) > 0 {
		t.Fatalf("layout: %s", issues)
	}
	p.click("unfold the feedback", "details.confirm-part > summary", "原始反馈")
	p.until("the feedback shows", `document.querySelector("details.confirm-part[open] .confirm-part-text")?.textContent === "排序不对，麻烦看一下"`, uiWait)
}
