//go:build uicheck

package node

import (
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/cursor/db"
)

// TestPWATurnNotice: a host error stays in the thread as a card, with the
// message as text. It does not become a toast or markup. A notice with no
// words (part of a long turn left out) is a plain line, not a stop.
func TestPWATurnNotice(t *testing.T) {
	const notice = "synthetic block: start a new session <img src=x onerror=alert(1)>"
	exe := findBrowser(t)
	n, _ := startBridgeNodeLogs(t)
	n.SetCursor(&fakeCursor{running: true, pid: 4242})
	hist := newUIHistory()
	now := time.Now().UnixMilli()
	hist.bubbles[uiConv] = append(hist.bubbles[uiConv], db.Bubble{
		ID: "n1", RowID: 4, Role: "notice", Text: notice, CreatedAt: now,
	}, db.Bubble{
		ID: "n2", RowID: 5, Role: "notice", Truncated: true, CreatedAt: now,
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

	card := `document.querySelector("#thread .host-notice")`
	p.until("the notice is a card", card+`?.querySelector(".kind")?.textContent === "这一轮停了" && `+card+`?.querySelector(".body")?.textContent === `+jsonString(notice)+` && !`+card+`?.querySelector("img") && document.getElementById("toast").hidden`, uiWait)
	p.until("the gap is a line", `document.querySelectorAll("#thread .host-notice").length === 1 && document.querySelector("#thread .turn-gap")?.textContent === "这里有一段记录太长，省略了"`, uiWait)
	if issues := p.layout(390); len(issues) > 0 {
		t.Fatalf("layout: %s", issues)
	}
}
