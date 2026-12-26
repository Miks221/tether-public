//go:build uicheck

package node

import (
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/Miks221/tether-public/internal/capability"
)

// TestPWAConfirm: a request a local program submits shows on two open pages;
// answering it on one removes it from the other; a settled request opened
// later shows its state and no buttons. Every text is made up.
func TestPWAConfirm(t *testing.T) {
	exe := findBrowser(t)
	n, _ := startBridgeNodeLogs(t)
	n.SetCursor(&fakeCursor{running: true, pid: 4242})
	n.SetHistory(newUIHistory())
	srv := httptest.NewServer(n.rem)
	t.Cleanup(srv.Close)
	b := launchBrowser(t, exe)
	p1 := b.openPage(t)
	p1.viewport(390, 844)
	p1.navigate(srv.URL + "/")
	p1.until("pairing page", `document.querySelector("#view h1")?.textContent === "配对这台设备"`, uiWait)
	res, err := call(t, n, "pair.issue", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	p1.fill("code", "#code", res.(map[string]any)["code"].(string))
	p1.click("pair", "#view button[type=submit]", "配对")
	p1.until("list", `location.hash === "#/" && document.getElementById("view")?.dataset.page === "list"`, uiWait)
	device := n.rem.roster.List()[0].ID
	if _, err := n.rem.roster.SetGrants(device, []capability.Action{capability.ConfirmAnswer}, nil); err != nil {
		t.Fatal(err)
	}
	p2 := b.openPage(t) // same profile: the same paired device
	p2.viewport(390, 844)
	p2.navigate(srv.URL + "/")
	p2.until("second page online", `location.hash === "" || location.hash === "#/"`, uiWait)

	in := map[string]any{
		"id": "synthetic:item:1", "source": "synthetic", "title": "Synthetic sender", "summary": "synthetic one-line summary",
		"body": "synthetic incoming text\nsynthetic found line", "draft": "synthetic draft reply", "editable": true,
		"choices": []map[string]any{{"id": "redraft", "label": "重拟", "input": "text", "hint": "怎么改"}}, "expires_in": 600,
	}
	raw, _ := json.Marshal(in)
	if _, err := call(t, n, actionConfirmSubmit, string(raw)); err != nil {
		t.Fatal(err)
	}
	card := `[...document.querySelectorAll("#attention .card")].some((c) => c.textContent.includes("Synthetic sender"))`
	p1.until("card on page 1", card, uiWait)
	p2.until("card on page 2", card, uiWait)
	p1.screenshot(filepath.Join(screenshotDir(t), "attention-confirm-390.png"), 390, 844)
	p1.click("open request", `#attention a[href="#/confirm/synthetic%3Aitem%3A1"]`, "查看")
	p1.until("request detail", `document.querySelector("#view h1")?.textContent === "Synthetic sender" && document.querySelector(".confirm-draft")?.value === "synthetic draft reply"`, uiWait)
	for _, scheme := range []string{"light", "dark"} {
		p1.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": scheme}}})
		p1.screenshot(filepath.Join(screenshotDir(t), "confirm-375-"+scheme+".png"), 375, 667)
	}
	p1.until("note box waits for its choice", `document.querySelector(".confirm-note-part").hidden && ![...document.querySelectorAll("#attention .card")].some((c) => c.textContent.includes("Synthetic sender"))`, uiWait)
	p1.click("choice needs text", "#view button", "重拟")
	p1.until("note box opened", `!document.querySelector(".confirm-note-part").hidden && document.activeElement === document.querySelector(".confirm-note")`, uiWait)
	p1.click("choice still without text", "#view button", "重拟")
	p1.until("text asked for", `(document.getElementById("toast").textContent || "").includes("要先在说明里写")`, uiWait)
	p1.eval(`(document.querySelector(".confirm-draft").value = "   ", true)`)
	p1.click("approve an emptied draft", "#view button.primary", "同意")
	p1.until("emptied draft refused", `(document.getElementById("toast").textContent || "").includes("要发出的内容是空的") && location.hash.startsWith("#/confirm/")`, uiWait)
	if r, _ := n.cf.store.Get("synthetic:item:1"); r.State != "pending" {
		t.Fatalf("an emptied draft was submitted: %s", r.State)
	}
	p1.eval(`(document.querySelector(".confirm-draft").value = "synthetic edited reply", true)`)
	p1.click("approve", "#view button.primary", "同意")
	p1.until("answered", `location.hash === "#/" && !(`+card+`)`, uiWait)
	p2.until("gone on page 2", `!(`+card+`)`, uiWait)
	r, err := n.cf.store.Get("synthetic:item:1")
	if err != nil || r.State != "edited" || r.Answer.Text != "synthetic edited reply" || r.Answer.Device != device {
		t.Fatalf("settled: %+v %v", r, err)
	}
	p2.navigate(srv.URL + "/#/confirm/synthetic%3Aitem%3A1")
	p2.until("settled detail", `document.querySelector("#view").textContent.includes("已处理，不用再操作") && !document.querySelector("#view button.primary")`, uiWait)
}
