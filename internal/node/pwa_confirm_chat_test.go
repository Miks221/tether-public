//go:build uicheck

package node

import (
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

// TestPWAConfirmChat: a ding-duty confirmation shows the chat as bubbles.
// A picture is a slot or the picture itself. The media id is not on the page.
func TestPWAConfirmChat(t *testing.T) {
	exe := findBrowser(t)
	n, _ := startBridgeNodeLogs(t)
	body := "12:29 来信：[图片消息](mediaId=@synthetic)请看这张\n" +
		"12:31 来信：![图](https://example.com/synthetic.png)\n" +
		"查到：没有查资料\n" +
		"查到：11-18 12:29 测甲：请看这张（带图片）\n" +
		"查到：测乙 12:30 说“丙”\n" +
		"查到：11-18 12:32 自己：稍等\n" +
		"草稿：收到\n" +
		"拟稿：测模型 · 12:33"
	payload, err := json.Marshal(map[string]any{
		"id": "dingduty:a1:1", "source": "dingduty", "title": "测甲", "summary": "问一张图",
		"body": body, "draft": "收到", "editable": true,
		"choices":    []map[string]string{{"id": "redraft", "label": "重拟", "input": "text"}},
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
	p.until("the card", `document.querySelector('a[href="#/confirm/dingduty%3Aa1%3A1"]')`, uiWait)
	p.click("open", `a[href="#/confirm/dingduty%3Aa1%3A1"]`, "查看")
	p.until("bubbles", `location.hash.indexOf("#/confirm/") === 0 && document.querySelector(".duty-chat .bubble.duty") && !document.querySelector(".duty-chat .bubble.user") && !document.querySelector(".confirm-body")`, uiWait)
	p.until("the media id stays off the page", `!document.body.innerText.includes("mediaId") && !document.body.innerText.includes("@synthetic") && document.querySelector(".duty-hold")?.textContent === "图片" && document.querySelector(".duty-hold")?.getAttribute("aria-label") === "图片"`, uiWait)
	p.until("three sections, and a quoted find stays under 查到",
		`[...document.querySelectorAll(".duty-kicker")].map((e) => e.textContent).join(",") === "原始消息,查到,草稿" && `+
			`(document.querySelector(".duty-chat")?.innerText || "").includes("请看这张") && `+
			`!(document.querySelector(".duty-chat")?.innerText || "").includes("稍等") && `+
			`!(document.querySelector(".duty-chat")?.innerText || "").includes("测乙") && `+
			`(document.querySelector(".duty-notes")?.innerText || "").includes("没有查资料") && `+
			`(document.querySelector(".duty-notes")?.innerText || "").includes("稍等") && `+
			`(document.querySelector(".duty-notes")?.innerText || "").includes("测乙") && `+
			`document.querySelector(".confirm-draft")?.value === "收到" && `+
			`!(document.querySelector(".duty")?.innerText || "").includes("草稿：")`, uiWait)
	p.until("who drafted it sits under the draft, the source by its name",
		`document.querySelector(".confirm-draft")?.parentElement.querySelector(".confirm-drafter")?.textContent === "拟稿：测模型 · 12:33" && `+
			`!(document.querySelector(".duty-notes")?.innerText || "").includes("拟稿") && `+
			`(document.querySelector(".confirm-meta")?.textContent || "").startsWith("钉钉 · 等你确认") && `+
			`![...document.querySelectorAll("#attention .card")].some((c) => c.textContent.includes("测甲"))`, uiWait)
	p.screenshot(filepath.Join(screenshotDir(t), "confirm-duty-390.png"), 390, 844)
	p.until("the picture is the picture", `document.querySelector("img.duty-pic")?.getAttribute("src") === "https://example.com/synthetic.png"`, uiWait)
	if issues := p.layout(390); len(issues) > 0 {
		t.Fatalf("layout: %s", issues)
	}
	p.until("back returns to the page this was opened from", `document.querySelector("#view .confirm-head a.back")?.getAttribute("href") === "#/" && document.querySelector("#view .confirm-head a.back")?.getAttribute("aria-label") === "返回"`, uiWait)
	p.click("open the picture", "img.duty-pic", "")
	p.until("the picture is large", `document.querySelector("dialog.duty-zoom[open] img")?.getAttribute("src") === "https://example.com/synthetic.png"`, uiWait)
	p.click("close the picture", "dialog.duty-zoom", "")
	p.until("the picture is closed", `!document.querySelector("dialog.duty-zoom[open]")`, uiWait)
	p.click("back", "#view .confirm-head a.back", "")
	p.until("the list again", `location.hash === "#/" && document.querySelector("#tabs a")`, uiWait)
	p.click("tools", "#tabs a", "设置")
	p.until("the switch", `document.querySelector("#approvals-page")`, uiWait)
	p.click("the separate approvals page", "#approvals-page", "")
	p.until("approvals", `location.hash === "#/approvals" && document.querySelector("#view h1")?.textContent === "审批"`, uiWait)
	p.click("open from approvals", `a[href="#/confirm/dingduty%3Aa1%3A1"]`, "查看")
	p.until("back returns to approvals", `location.hash.indexOf("#/confirm/") === 0 && document.querySelector("#view .confirm-head a.back")?.getAttribute("href") === "#/approvals"`, uiWait)
	p.click("back to approvals", "#view .confirm-head a.back", "")
	p.until("approvals again", `location.hash === "#/approvals" && document.querySelector("#view h1")?.textContent === "审批"`, uiWait)
}
