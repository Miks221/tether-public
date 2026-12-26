//go:build uicheck

package node

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/identity"
)

const shareUIWait = 15 * time.Second

// TestPWAShareGuest: a share link opened in a fresh browser shows the
// confirmation page, the thread after joining, accepts a send, and says
// the share has ended after a revoke. Every text is made up.
func TestPWAShareGuest(t *testing.T) {
	for _, mode := range []string{"classic", "tone"} {
		t.Run(mode, func(t *testing.T) {
			testPWAShareGuest(t, mode)
		})
	}
}

func testPWAShareGuest(t *testing.T, mode string) {
	findBrowser(t)
	rel, nodes := startRelayRig(t, "desk-a")
	rn := nodes[0]
	page := "http://" + rel.addr + "/"

	res, err := call(t, rn.n, "share.create", `{"host":"cursor","conversation":"`+uiConv+`","history":"all","mode":"send","expires":"24h"}`)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(res)
	var created struct {
		ID   string `json:"id"`
		Link string `json:"link"`
	}
	if json.Unmarshal(raw, &created) != nil || created.Link == "" {
		t.Fatalf("create: %s", raw)
	}
	at := strings.Index(created.Link, "#share=")
	if at < 0 {
		t.Fatalf("create link has no fragment: %.40s", created.Link)
	}

	hook(t, rn.n, "afterAgentThought", `{"conversation_id":"`+uiConv+`","generation_id":"g-share","text":"t"}`)

	p := openRelayPage(t)
	p.navigate(page + "?ui=" + mode + created.Link[at:])
	p.until("guest confirmation", `document.querySelector("#view h1")?.textContent === `+jsonString("打开 desk-a 分享的对话？"), shareUIWait)
	if href := p.text(`location.href`); strings.Contains(href, "share=") {
		t.Fatalf("the share fragment stays in the address bar: %.60s", href)
	}
	if got, want := p.text(`document.getElementById("fingerprint").textContent`), identity.Fingerprint(rn.id.Public()); got != want {
		t.Fatalf("fingerprint %q, want %q", got, want)
	}
	if got := p.text(`document.getElementById("share-mode")?.textContent || ""`); got != "权限：可发送" {
		t.Fatalf("share mode %q", got)
	}
	if p.text(`document.getElementById("share-expiry")?.textContent || ""`) == "" {
		t.Fatal("confirm page has no expiry")
	}
	p.until("key storage known", `!!document.getElementById("key-note")?.dataset.storage`, uiWait)
	if mode == "tone" {
		toneMobile(p, "share-join", `box(one("#share-confirm")).height>=32 && hit(one("#share-confirm")) && one("#fingerprint").scrollWidth<=one("#fingerprint").clientWidth+1`)
	}
	p.click("join share", "#share-confirm", "打开")
	p.until("guest thread", `document.querySelector("#view .thread")?.textContent.includes(`+jsonString(uiUser)+`)`, shareUIWait)
	p.until("guest composer", `document.getElementById("share-send") && !document.getElementById("share-send").closest(".composer")?.hidden`, uiWait)
	for _, size := range [][2]int{{1440, 900}, {390, 844}, {320, 568}} {
		p.desktop = size[0] >= 960
		p.viewport(size[0], size[1])
		p.until("compact guest UI switch", `(() => {
		  const toggle = document.getElementById("ui-switch").getBoundingClientRect();
		  const brand = document.querySelector(".brand").getBoundingClientRect();
		  return toggle.width < 100 && toggle.left > brand.right && toggle.right <= innerWidth &&
		    Math.abs(toggle.top + toggle.height / 2 - brand.top - brand.height / 2) < 2;
		})()`, uiWait)
	}
	p.viewport(390, 844)
	p.screenshot(filepath.Join(screenshotDir(t), "share-guest-"+mode+".png"), 390, 844)
	if mode == "tone" {
		toneMobile(p, "share-guest", `font(one("#share-msg"))===16 && box(one("#share-msg")).height>=44 && hit(one("#share-send")) && box(one(".composer")).bottom<=innerHeight`)
	}
	p.fill("guest message", "#share-msg", "synthetic share guest line")
	p.click("guest send", "#share-send", "发送")
	p.until("send accepted", `document.getElementById("share-msg")?.value === "" && document.getElementById("share-pending")?.textContent.includes("已排队") && !document.getElementById("share-send").disabled`, uiWait)

	if _, err := call(t, rn.n, "share.revoke", `{"id":"`+created.ID+`"}`); err != nil {
		t.Fatal(err)
	}
	p.fill("after revoke", "#share-msg", "after")
	p.click("send after revoke", "#share-send", "发送")
	p.until("share ended", `document.getElementById("share-ended") && (!document.getElementById("share-ended").hidden || document.querySelector("#view h1")?.textContent === "分享已结束")`, shareUIWait)
	p.until("ended share has consistent state and retained draft", `(() => {
	  const send = document.getElementById("share-send");
	  const draft = document.getElementById("share-msg");
	  return send.hidden && send.disabled && draft.readOnly && draft.value === "after" &&
	    document.querySelector(".share-meta").textContent === "分享的对话 · 已结束" &&
        document.getElementById("share-pending").textContent === "" && document.getElementById("toast").hidden &&
        document.getElementById("share-ended").textContent === "未发送的草稿仍可复制。";
	})()`, uiWait)
	p.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": "dark"}}})
	time.Sleep(350 * time.Millisecond)
	p.screenshot(filepath.Join(screenshotDir(t), "share-ended-"+mode+"-dark.png"), 390, 844)
	if mode == "tone" {
		toneMobile(p, "share-ended", `!one("#share-send").checkVisibility() && one("#share-msg").readOnly && one("#share-msg").value==="after" && box(one("#share-msg")).bottom<=innerHeight`)
	}
	if strings.Contains(p.text(`document.body.innerText`), "电脑不再接受本机") {
		t.Fatal("guest revoke showed a pairing refusal")
	}
	time.Sleep(3 * time.Second)
	if strings.Contains(p.text(`document.body.innerText`), "电脑不再接受本机") {
		t.Fatal("guest reconnect after revoke showed a pairing refusal")
	}
	if !p.holds(`document.getElementById("share-send").hidden && document.getElementById("share-send").disabled`) {
		t.Fatal("ended share send control became enabled again")
	}
	p.call("Page.reload", map[string]any{})
	p.until("ended share remains ended after reload", `document.querySelector("#view h1")?.textContent === "分享已结束" && !document.getElementById("share-send")`, shareUIWait)
}

// TestPWAShareReload: joining then reloading #/s/<id> restores the guest
// session from the stored share entry and still sends.
func TestPWAShareReload(t *testing.T) {
	findBrowser(t)
	rel, nodes := startRelayRig(t, "desk-a")
	rn := nodes[0]
	page := "http://" + rel.addr + "/"

	res, err := call(t, rn.n, "share.create", `{"host":"cursor","conversation":"`+uiConv+`","history":"all","mode":"send","expires":"24h"}`)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(res)
	var created struct {
		ID   string `json:"id"`
		Link string `json:"link"`
	}
	if json.Unmarshal(raw, &created) != nil || created.Link == "" {
		t.Fatalf("create: %s", raw)
	}
	at := strings.Index(created.Link, "#share=")
	if at < 0 {
		t.Fatalf("create link has no fragment: %.40s", created.Link)
	}

	hook(t, rn.n, "afterAgentThought", `{"conversation_id":"`+uiConv+`","generation_id":"g-share-reload","text":"t"}`)

	p := openRelayPage(t)
	p.navigate(page + created.Link[at:])
	p.until("guest confirmation", `document.querySelector("#view h1")?.textContent === `+jsonString("打开 desk-a 分享的对话？"), shareUIWait)
	p.until("key storage known", `!!document.getElementById("key-note")?.dataset.storage`, uiWait)
	p.click("join share", "#share-confirm", "打开")
	p.until("guest thread", `document.querySelector("#view .thread")?.textContent.includes(`+jsonString(uiUser)+`)`, shareUIWait)
	p.call("Page.reload", map[string]any{})
	p.until("thread after reload", `location.hash.includes("#/s/") && document.querySelector("#view .thread")?.textContent.includes(`+jsonString(uiUser)+`)`, shareUIWait)
	p.until("composer after reload", `document.getElementById("share-send") && !document.getElementById("share-send").closest(".composer")?.hidden`, shareUIWait)
	p.fill("guest message after reload", "#share-msg", "synthetic share after reload")
	p.click("guest send after reload", "#share-send", "发送")
	p.until("send after reload", `(document.getElementById("toast") && !document.getElementById("toast").hidden) || (document.getElementById("share-msg")?.value === "")`, shareUIWait)
	_ = created.ID
}

// TestPWAShareOwner: the owner creates a share from a conversation, sees
// the link and the shared mark, then revokes it from the tools page.
func TestPWAShareOwner(t *testing.T) {
	findBrowser(t)
	rel, nodes := startRelayRig(t, "desk-a")
	rn := nodes[0]
	page := "http://" + rel.addr + "/"
	p := openRelayPage(t)
	p.navigate(page)
	p.until("pairing page", `document.querySelector("#view h1")?.textContent === "配对这台设备" || document.querySelector("#view h1")?.textContent?.includes("配对")`, uiWait)
	pairByLink(t, p, page, rn, true)
	if _, err := rn.n.rem.roster.SetGrants(rn.n.rem.roster.List()[0].ID, []capability.Action{capability.ShareCreate, capability.ShareList, capability.ShareRevoke}, nil); err != nil {
		t.Fatal(err)
	}

	p.click("open conversation", `#conv-list a.conv[href="#/c/`+uiConv+`"]`, "")
	p.until("conversation", `document.getElementById("share-open")`, uiWait)
	p.click("share sheet", "#share-open", "")
	p.until("sheet", `document.getElementById("share-sheet")?.open === true`, uiWait)
	p.click("create link", "#share-create", "创建链接")
	p.until("waiting or link", `(document.getElementById("share-wait") && !document.getElementById("share-wait").hidden) || (document.getElementById("share-link")?.textContent.includes("#share=") && !!document.getElementById("share-copy"))`, shareUIWait)
	var waiting bool
	p.evalInto(`!!(document.getElementById("share-wait") && !document.getElementById("share-wait").hidden)`, &waiting)
	if waiting {
		p.until("approve in sheet", `document.getElementById("share-wait-approve") && !document.getElementById("share-wait-approve").hidden`, uiWait)
		p.click("approve share", "#share-wait-approve", "批准")
	}
	p.until("link shown", `document.getElementById("share-link")?.textContent.includes("#share=") && !!document.getElementById("share-copy")`, shareUIWait)
	p.until("listed in the sheet", `document.querySelectorAll("#share-active li").length === 1`, uiWait)
	p.until("shared mark", `document.getElementById("share-mark") && !document.getElementById("share-mark").hidden`, uiWait)
	p.click("close sheet", "#share-close", "关闭")
	p.until("sheet closed", `!document.getElementById("share-sheet")`, uiWait)

	p.click("back to list", "a.back", "")
	p.until("list again", titlesJS+` === `+jsonString(rn.titles()), uiWait)
	p.click("tools", `a[href="#/tools"]`, "设置")
	p.click("accounts tab", ".settings-tabs button", "账号")
	p.until("tools shares", `document.getElementById("tools-shares")`, uiWait)
	p.click("revoke", "#tools-shares button", "撤销")
	p.until("revoked", `document.querySelector("#tools-shares-list .empty")`, uiWait)
}
