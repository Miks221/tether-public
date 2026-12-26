//go:build uicheck

package node

// TestPWAInABrowser drives the phone PWA (package web) in a headless Edge or
// Chrome over the Chrome DevTools Protocol, against a real node with a fake
// Cursor, a fixed history and a fake bridge. A plain `go test ./...` leaves
// it out; run it with
//
//	go test -tags uicheck -run TestPWA -count=1 -timeout 5m ./internal/node/
//
// One screenshot per page and width lands in $TETHER_UICHECK_OUT (default: a
// temporary directory). Every text in this file is made up.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/cursor/db"
)

const (
	uiWait     = 5 * time.Second  // one expectation on the page
	cdpTimeout = 15 * time.Second // one DevTools command
	// A browser on a busy computer takes tens of seconds to wind up after
	// Browser.close; one that is still there after exitWait is killed, and
	// killExitWait is how long that may take to show.
	exitWait     = 40 * time.Second
	killExitWait = 20 * time.Second

	uiConv        = "c-alpha"
	uiUser        = "synthetic user bubble for the browser check"
	uiAssistant   = "synthetic assistant bubble for the browser check"
	uiTool        = "synthetic_tool"
	uiThought     = "synthetic live thought"
	uiBusyThought = "synthetic thought while the queue fills"
	uiQueuedOne   = "synthetic queued message one"
	uiQueuedTwo   = "synthetic queued message two"
	uiQueuedModel = "synthetic queued message with a model"
	uiPrompt      = "synthetic new chat prompt"
	// card texts are UI strings of the 3.23.12 bundle, as in cards_test.go
	uiApproval = "Waiting for approval go test ./..."
	uiBilling  = "Payment failed Please update your payment method to keep using Cursor."
)

func TestPWAInABrowser(t *testing.T) {
	testPWAInABrowser(t, "classic")
}

func testPWAInABrowser(t *testing.T, mode string) {
	exe := findBrowser(t)
	n, logs := startBridgeNodeLogs(t, func(c *config.Node) { sampleInstall(t, c) })
	fc := &fakeCursor{running: true, pid: 4242}
	n.SetCursor(fc)
	n.newChatDelay = 0
	hist := newUIHistory()
	n.SetHistory(hist)
	fb, err := dialBridge(t, n, bridgeKeyHex, BridgeHello{WindowID: 1, Version: "3.23.12"})
	if err != nil {
		t.Fatal(err)
	}
	fb.mu.Lock()
	fb.reply = func(op string, args json.RawMessage) (any, string) {
		switch op {
		case "new_chat":
			return map[string]string{"conversation": "c-new"}, ""
		case "models":
			return map[string]any{
				"conversation": uiConv,
				"current":      map[string]any{"model_id": "default", "display": "Auto", "auto": true},
				"models":       []map[string]any{{"id": "gpt-5", "display": "GPT-5"}, {"id": "opus-max", "display": "Opus Max", "max_only": true}},
			}, ""
		case "set_model":
			var a struct {
				ModelID string `json:"model_id"`
			}
			_ = json.Unmarshal(args, &a)
			return map[string]any{"conversation": uiConv, "model_id": a.ModelID, "max_mode": false}, ""
		}
		return map[string]bool{"done": true}, ""
	}
	fb.mu.Unlock()
	waitFor(t, time.Second, n.br.Connected)
	srv := httptest.NewServer(n.rem)
	t.Cleanup(srv.Close)
	out := os.Getenv("TETHER_UICHECK_OUT")
	if out == "" {
		out = t.TempDir()
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Logf("screenshots: %s", out)

	p := launchBrowser(t, exe).openPage(t)
	p.viewport(390, 844)
	p.navigate(srv.URL + "/?ui=" + mode)

	toast := `(document.getElementById("toast").hidden ? "" : document.getElementById("toast").textContent)`
	queued := `[...document.querySelectorAll("#queue li .text")].map((e) => e.textContent).join("|")`
	card := func(text string) string {
		return `[...document.querySelectorAll("#attention .card")].some((c) => c.textContent.includes(` + jsonString(text) + `))`
	}

	// a. A wrong code pairs nothing; a fresh one from pair.issue opens the list.
	p.until("a: pairing page", `document.querySelector("#view h1")?.textContent === "配对这台设备"`, uiWait)
	p.screenshot(filepath.Join(out, "pair-375-light.png"), 375, 667)
	p.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": "dark"}}})
	p.screenshot(filepath.Join(out, "pair-375-dark.png"), 375, 667)
	p.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": "light"}}})
	p.viewport(390, 844)
	p.clean("a: pairing page")
	p.fill("a: wrong code", "#code", "00000000")
	p.click("a: wrong code", "#view button[type=submit]", "配对")
	p.until("a: wrong code refused", `(document.querySelector("#view .form-error")?.textContent || "").includes("配对码不对")`, uiWait)
	if got := len(n.rem.roster.List()); got != 0 {
		t.Fatalf("a: a wrong code paired %d devices", got)
	}
	res, err := call(t, n, "pair.issue", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	p.fill("a: pairing code", "#code", res.(map[string]any)["code"].(string))
	p.click("a: pair", "#view button[type=submit]", "配对")
	p.until("a: list after pairing", `location.hash === "#/" && document.querySelectorAll("#conv-list a.conv").length === 3`, uiWait)
	var titles []string
	p.evalInto(`[...document.querySelectorAll("#conv-list .title")].map((e) => e.textContent)`, &titles)
	for i, c := range hist.list {
		if i >= len(titles) || titles[i] != c.Title {
			t.Fatalf("a: list titles %q", titles)
		}
	}
	var badges []string
	p.evalInto(`[...document.querySelectorAll("#conv-list .badge")].map((e) => e.textContent)`, &badges)
	if strings.Join(badges, ",") != ",中止," { // only what needs a look carries a tag
		t.Fatalf("a: list badges %q", badges)
	}
	waitFor(t, 2*time.Second, func() bool {
		n.loadsMu.Lock()
		defer n.loadsMu.Unlock()
		return len(n.loads) > 0
	})
	if got, err := n.Do(context.Background(), Caller{}, actionLoadsList, json.RawMessage(`{"limit":1}`)); err != nil {
		t.Fatal(err)
	} else if list := got.([]pageLoad); len(list) != 1 || list[0].Kind != "open" || list[0].T.Online == nil || list[0].T.List == nil {
		t.Fatalf("a: the page did not report its open: %+v", got)
	}
	var device, pinned string
	var stored v2Storage
	p.evalInto(`JSON.parse(localStorage.getItem("tether.v2"))`, &stored)
	device = stored.Device.ID
	if devs := n.rem.roster.List(); len(devs) != 1 || devs[0].ID != device {
		t.Fatalf("a: the roster holds %d devices, the page %q", len(devs), device)
	}
	if stored.Device.KeyStorage != "exportable" || stored.Device.SK == "" || len(stored.Nodes) != 1 || stored.Nodes[0].Via != "direct" || stored.Nodes[0].URL != srv.URL {
		t.Fatalf("a: tether.v2 %+v", stored)
	}
	p.evalInto(pinnedJS, &pinned)
	if pinned != n.rem.self || stored.Current != n.rem.self {
		t.Fatalf("a: the page pinned node %q (current %q), the node is %q", pinned, stored.Current, n.rem.self)
	}
	var old []string
	p.evalInto(`["tether.device", "tether.node"].filter((k) => localStorage.getItem(k) !== null)`, &old)
	if len(old) != 0 {
		t.Fatalf("a: the page keeps %q", old)
	}
	p.clean("a")

	// b. The status bar shows cursor.status.
	p.until("b: status bar", `((s) => s.textContent === "已连接" && s.dataset.state === "online" && ["Cursor 运行中", "旁路已连"].every(v => s.title.includes(v)))(document.getElementById("status"))`, uiWait)

	// c. A conversation shows its bubbles; the tool bubble names the tool.
	p.click("c: open the conversation", `#conv-list a.conv[href="#/c/c-alpha"]`, "")
	p.until("c: bubbles", `((text) => text(".bubble.user").includes(`+jsonString(uiUser)+`) && text(".bubble.assistant").includes(`+jsonString(uiAssistant)+`) && text(".bubble.tool").includes(`+jsonString(uiTool)+`))((sel) => document.querySelector("#thread " + sel)?.textContent || "")`, uiWait)
	p.until("c: title", `document.querySelector("#view h1").textContent === `+jsonString(hist.list[0].Title), uiWait)
	// Cursor's Copy message under the turn's last reply: the reply's markdown goes on the clipboard, a toast says so
	p.until("c: copy under the reply", `document.querySelectorAll("#thread .copy-turn").length === 1 && document.querySelector("#thread .bubble.assistant > .turn-actions > button.copy-turn[aria-label='复制这条回复'] > .icon-copy")`, uiWait)
	p.eval(`(window.__copied = null, navigator.clipboard.writeText = async (t) => { window.__copied = t; }, true)`)
	p.click("c: copy the reply", "#thread button.copy-turn", "")
	p.until("c: copied", `window.__copied === `+jsonString(uiAssistant)+` && document.getElementById("toast").textContent === "已复制到剪贴板" && !document.getElementById("toast").hidden && document.querySelector("#thread button.copy-turn[data-copied] > .icon-check")`, uiWait)
	p.until("c: the check goes back", `document.querySelector("#thread button.copy-turn:not([data-copied]) > .icon-copy")`, 4*time.Second)
	p.clean("c")

	// d. Hook progress shows live and goes away when the turn stops: the
	// thought that just ended is a step of the turn, its text behind a tap,
	// and the live line says, in Cursor's words, that the agent works on.
	// (A step is what happens after the page's own read of the thread; the
	// thread shown so far may be the cached one.)
	p.until("d: the thread is read", `document.getElementById("thread").dataset.loaded === "true"`, uiWait)
	hook(t, n, "afterAgentThought", `{"conversation_id":"c-alpha","generation_id":"g1","text":"`+uiThought+`"}`)
	p.until("d: live progress", `!document.getElementById("live").hidden && document.getElementById("live").textContent === "正在规划下一步" && document.querySelector("#tail details.thought .activity-verb")?.textContent === "思考了" && document.querySelector("#tail details.thought .thought-text")?.textContent === `+jsonString(uiThought), 2*time.Second)
	hook(t, n, "stop", `{"conversation_id":"c-alpha","generation_id":"g1","status":"completed","loop_count":0}`)
	p.until("d: live progress ends", `document.getElementById("live").hidden`, 2*time.Second)
	p.clean("d")

	// e. While generating, messages queue; 插队 reorders, 取消 removes.
	hook(t, n, "afterAgentThought", `{"conversation_id":"c-alpha","generation_id":"g2","text":"`+uiBusyThought+`"}`)
	p.fill("e: first message", "#msg", uiQueuedOne)
	p.click("e: send the first", ".composer button", "发送")
	p.until("e: first queued", toast+`.includes("排队") && `+queued+` === `+jsonString(uiQueuedOne), uiWait)
	p.fill("e: second message", "#msg", uiQueuedTwo)
	p.click("e: send the second", ".composer button", "发送")
	p.until("e: second queued", toast+`.includes("第 2 位") && `+queued+` === `+jsonString(uiQueuedOne+"|"+uiQueuedTwo), uiWait)
	p.dragQueue("e: drag the second first", 2, 1, "mouse")
	p.until("e: order after the drag", queued+` === `+jsonString(uiQueuedTwo+"|"+uiQueuedOne), uiWait)
	waitFor(t, uiWait, func() bool { return queueTexts(t, n, uiConv) == uiQueuedTwo+","+uiQueuedOne })
	p.click("e: 取消", "#queue li:nth-child(2) button", "取消")
	p.until("e: cancelled", queued+` === `+jsonString(uiQueuedTwo), uiWait)
	waitFor(t, uiWait, func() bool { return queueTexts(t, n, uiConv) == uiQueuedTwo })
	p.clean("e")

	// e2. The model chip passively reads the front conversation; a Max-only model
	// is listed but cannot be chosen; choosing sets nothing in Cursor, the next
	// message names the model (queued while the turn runs, it names it when it
	// goes) and the chip is back to 不变.
	p.until("e2: current model shown without a send choice", chipIs("model-chip", "Auto", false), uiWait)
	if slices.ContainsFunc(fb.opList(), func(op string) bool {
		return strings.HasPrefix(op, "models ") && !strings.Contains(op, `"conversation":""`)
	}) {
		t.Fatal("e2: the background model read targeted a conversation and could change desktop focus")
	}
	fb.send(BridgeState{Active: uiConv, Generating: true, InputReady: true, Focused: true})
	p.click("e2: the model chip", "#model-chip", "")
	p.until("e2: the models, Auto first and current", `[...document.querySelectorAll("#model-dialog .model-option")].map((o) => o.dataset.value).join() === "default,gpt-5,opus-max" && document.querySelector('#model-dialog .model-option[data-value="default"]').getAttribute("aria-selected") === "true" && document.querySelector('#model-dialog .model-option[data-value="default"] .model-check') && !document.querySelector("#model-dialog .model-current")`, uiWait)
	var maxDisabled bool
	p.evalInto(`document.querySelector('#model-dialog .model-option[data-value="opus-max"]').disabled`, &maxDisabled)
	if !maxDisabled {
		t.Fatal("e2: a Max-only model can be chosen from the page")
	}
	p.click("e2: GPT-5", `#model-dialog .model-option[data-value="gpt-5"]`, "")
	p.until("e2: chosen", `!document.getElementById("model-dialog") && ((c) => c.dataset.chosen === "true" && c.textContent.trim() === "GPT-5")(document.getElementById("model-chip"))`, uiWait)
	if slices.ContainsFunc(fb.opList(), func(op string) bool { return strings.HasPrefix(op, "set_model") }) {
		t.Fatalf("e2: choosing set the model at once: %q", fb.opList())
	}
	p.fill("e2: a message with a model", "#msg", uiQueuedModel)
	p.click("e2: send it", ".composer button", "发送")
	p.until("e2: queued with its model", toast+`.includes("第 2 位") && `+toast+`.includes("GPT-5") && `+queued+` === `+jsonString(uiQueuedTwo+"|"+uiQueuedModel)+` && document.querySelector("#queue li:nth-child(2) .queue-model")?.textContent === "GPT-5" && !document.querySelector("#queue li:nth-child(1) .queue-model")`, uiWait)
	p.until("e2: the chip is back to 不变", `document.getElementById("model-chip").dataset.chosen === "false"`, uiWait)
	if items := n.Queue.List(uiConv); len(items) != 2 || items[0].Model != "" || items[1].Model != "gpt-5" {
		t.Fatalf("e2: queue %+v", items)
	}
	p.click("e2: 取消", "#queue li:nth-child(2) button", "取消")
	p.until("e2: cancelled", queued+` === `+jsonString(uiQueuedTwo), uiWait)
	waitFor(t, uiWait, func() bool { return queueTexts(t, n, uiConv) == uiQueuedTwo })
	p.clean("e2")

	// f. An approval card reaches the page within 1.5 s; 允许 presses Run.
	// The window reports the turn as running, as Cursor does while it waits.
	a1 := Card{ID: "a1", Conversation: uiConv, Text: uiApproval, Buttons: []string{"Run", "Skip"}}
	fb.send(BridgeState{Active: uiConv, Generating: true, InputReady: true, Focused: true, Cards: []Card{a1}})
	p.until("f: approval card", card(uiApproval), 1500*time.Millisecond)
	p.screenshot(filepath.Join(out, "attention-approval-390.png"), 390, 844)
	p.click("f: 允许", "#attention .card.approval button", "允许")
	waitFor(t, uiWait, func() bool { return slices.Contains(clicks(fb), `{"card_id":"a1","label":"Run"}`) })
	p.until("f: approval card answered", "!"+card(uiApproval), uiWait)
	p.clean("f")

	// g. A billing card offers 继续 (a message, never the card's own button) and nothing that presses Manage Billing.
	b1 := Card{ID: "b1", Conversation: uiConv, Text: uiBilling, Buttons: []string{"Manage Billing"}}
	fb.send(BridgeState{Active: uiConv, Generating: true, InputReady: true, Focused: true, Cards: []Card{b1}})
	p.until("g: billing card", card(uiBilling), uiWait)
	p.screenshot(filepath.Join(out, "interrupt-deck-390.png"), 390, 844)
	var labels []string
	p.evalInto(`[...[...document.querySelectorAll("#attention .card")].find((c) => c.textContent.includes(`+jsonString(uiBilling)+`)).querySelectorAll("button:not(.card-toggle), a")].map((b) => b.classList.contains("card-close") ? "×" + b.getAttribute("aria-label") : b.textContent.trim())`, &labels)
	if strings.Join(labels, ",") != "打开对话,继续,×关闭" {
		t.Fatalf("g: the billing card offers %q; 继续 must not press the card's own button", labels)
	}
	p.click("g: open the reason", "#attention .card.bad .card-toggle", "")
	p.until("g: the whole reason", `!document.querySelector("#attention .card.bad .body").hidden`, uiWait)
	p.until("g: toast gone", `document.getElementById("toast").hidden`, uiWait)
	p.screenshot(filepath.Join(out, "interrupt-deck-open-390.png"), 390, 844)
	p.click("g: fold the reason", "#attention .card.bad .card-toggle", "")
	p.until("g: folded", `document.querySelector("#attention .card.bad .body").hidden`, uiWait)
	time.Sleep(300 * time.Millisecond)
	for _, op := range fb.opList() {
		if strings.Contains(op, `"b1"`) {
			t.Fatalf("g: the billing card was pressed: %s", op)
		}
	}
	p.clean("g")

	// h. A new chat goes through the bridge and opens; no deeplink. (The open
	// conversation has no tabs: back to the list first.)
	p.until("h: no tabs in a conversation", `document.getElementById("tabs").hidden`, uiWait)
	p.click("h: back to the list", "#view .head a", "返回")
	p.until("h: tabs on the list", `!document.getElementById("tabs").hidden`, uiWait)
	p.click("h: new chat tab", "#tabs a", "新对话")
	p.fill("h: prompt", "#prompt", uiPrompt)
	p.click("h: start", "#view button[type=submit]", "新开对话")
	p.until("h: the new conversation opens", `location.hash === "#/c/c-new"`, uiWait)
	if !slices.Contains(fb.opList(), `new_chat {"text":"`+uiPrompt+`"}`) {
		t.Fatalf("h: bridge ops %q", fb.opList())
	}
	fc.mu.Lock()
	urls := len(fc.urls)
	fc.mu.Unlock()
	if urls != 0 {
		t.Fatalf("h: %d deeplinks were opened", urls)
	}
	p.clean("h")

	// i. Tools: 重启 Cursor (confirmed) restarts the fake Cursor.
	p.click("i: back from the new conversation", "#view .head a", "返回")
	p.click("i: tools tab", "#tabs a", "设置")
	p.until("i: tools page", `document.querySelector("#view h1")?.textContent === "设置"`, uiWait)
	p.click("i: maintenance tab", ".settings-tabs button", "维护")
	p.click("i: restart", "#view button", "重启 Cursor")
	p.click("i: cancel restart", ".confirm-dialog .btn", "取消")
	p.until("i: closed", `!document.querySelector("dialog[open]")`, uiWait)
	fc.mu.Lock()
	restarts := fc.restarts
	fc.mu.Unlock()
	if restarts != 0 {
		t.Fatal("cancel restarted Cursor")
	}
	p.click("i: restart again", "#view button", "重启 Cursor")
	p.click("i: confirm restart", ".confirm-dialog .danger", "确认重启 Cursor")
	p.until("i: restart toast", toast+`.includes("Cursor 已重启")`, uiWait)
	fc.mu.Lock()
	restarts = fc.restarts
	fc.mu.Unlock()
	if restarts != 1 {
		t.Fatalf("i: %d restarts", restarts)
	}
	p.clean("i")

	// i2. Cursor 补丁, once granted on the node's computer: 检查 reports the
	// unpatched install, 打补丁 (confirmed) patches it and restarts Cursor.
	if _, err := n.rem.roster.SetGrants(device, []capability.Action{capability.CursorPatch}, nil); err != nil {
		t.Fatal(err)
	}
	p.click("i2: computer tab", ".settings-tabs button", "电脑")
	p.click("i2: 检查", "#view button", "检查")
	p.until("i2: not patched", toast+`.includes("还没打补丁")`, uiWait)
	p.click("i2: 打补丁", "#view button", "打补丁")
	p.click("i2: confirm patch", ".confirm-dialog .danger", "确认安装补丁")
	p.until("i2: restart confirmation", `document.querySelector("#confirm-title")?.textContent === "重启 Cursor？"`, uiWait)
	p.click("i2: confirm restart", ".confirm-dialog .danger", "确认重启 Cursor")
	p.until("i2: patched and restarted", toast+`.includes("Cursor 已重启") && document.getElementById("patch-state").textContent.includes("已打补丁")`, uiWait)
	fc.mu.Lock()
	restarts = fc.restarts
	fc.mu.Unlock()
	if restarts != 2 {
		t.Fatalf("i2: %d restarts", restarts)
	}
	p.clean("i2")

	// i3. A new conversation picks its workspace. Opening a folder is that page, not 工具.
	p.click("i3: workspace tab", "#tabs a", "新对话")
	p.until("i3: workspaces loaded", `document.getElementById("ws")?.dataset.loading === "false"`, uiWait)
	p.click("i3: workspace picker", "#workspace-trigger", "")
	p.until("i3: custom picker", `document.getElementById("workspace-dialog")?.open && document.getElementById("ws").hidden && document.querySelectorAll(".workspace-option").length > 1`, uiWait)
	p.click("i3: current workspace", ".workspace-option[data-value='']", "")
	p.until("i3: workspace selected", `!document.querySelector("dialog[open]") && document.getElementById("ws").value === ""`, uiWait)
	p.clean("i3")

	// j. Every page at phone and tablet widths: nothing sideways, no label
	// on two lines. The conversation shows three queued items and two cards.
	for _, text := range []string{"synthetic queued message three", "synthetic queued message four"} {
		if r := send(t, n, `{"id":"c-alpha","text":"`+text+`"}`); !r.Queued {
			t.Fatalf("j: not queued: %+v", r)
		}
	}
	a2 := Card{ID: "a2", Conversation: uiConv, Text: "Waiting for approval to use synthetic-mcp", Buttons: []string{"Allow", "Deny"}}
	fb.send(BridgeState{Active: uiConv, Generating: true, InputReady: true, Focused: true, Cards: []Card{b1, a2}})
	p.until("j: second approval card", card(a2.Text), uiWait)
	p.until("j: toast gone", `document.getElementById("toast").hidden`, uiWait)
	pages := []struct{ name, hash, ready string }{
		{"list", "#/", `document.querySelectorAll("#conv-list a.conv").length === 3`},
		{"conversation", "#/c/c-alpha", `document.querySelectorAll("#thread .bubble").length === 3 && document.querySelectorAll("#queue li").length === 3 && !document.getElementById("live").hidden && document.querySelectorAll("#attention .card").length === 2`},
		{"tools", "#/tools", `document.querySelector("#view h1")?.textContent === "设置"`},
	}
	// the newest bubble, as the page scrolled it on opening, is not behind
	// the sticky composer or the tabs
	lastShown := `((b) => { const r = b.getBoundingClientRect(); const hit = document.elementFromPoint(r.left + r.width / 2, r.bottom - 4); return r.bottom > 4 && r.bottom <= innerHeight && !!hit && (hit === b || b.contains(hit)); })([...document.querySelectorAll("#thread .bubble")].pop())`
	for _, size := range [][2]int{{320, 568}, {375, 667}, {414, 896}, {768, 1024}} {
		p.viewport(size[0], size[1])
		for _, pg := range pages {
			p.eval(`(location.hash = ` + jsonString(pg.hash) + `, true)`)
			p.until("j: "+pg.name+" page", pg.ready, uiWait)
			time.Sleep(300 * time.Millisecond) // replayed events settle
			p.until("j: "+pg.name+" page settled", pg.ready, uiWait)
			if pg.name == "conversation" {
				p.eval(`((s) => { if (s) s.scrollTop = s.scrollHeight; return true; })(document.querySelector(".conversation-scroll"))`)
				if !p.holds(`(() => { const composer = document.querySelector("#view .composer").getBoundingClientRect(); return composer.top >= 0 && composer.bottom <= innerHeight; })()`) {
					t.Errorf("j: conversation page at %d px: the composer leaves the viewport", size[0])
				}
				var ok bool
				p.evalInto(lastShown, &ok)
				if !ok {
					var boxes string
					p.evalInto(`JSON.stringify([...document.querySelectorAll("#attention, #view, #view .conv-head, #view .conversation-scroll, #view .thread-dock, #view .composer, #tabs")].map(node => ({name: node.id || node.className, box: node.getBoundingClientRect().toJSON()})))`, &boxes)
					t.Logf("j: conversation layout at %d px: %s", size[0], boxes)
					t.Errorf("j: conversation page at %d px: the newest bubble opens hidden behind the composer", size[0])
				}
			}
			for _, issue := range p.layout(size[0]) {
				t.Errorf("j: %s page at %d px: %s", pg.name, size[0], issue)
			}
			p.screenshot(filepath.Join(out, fmt.Sprintf("%s-%d.png", pg.name, size[0])), size[0], size[1])
		}
	}
	p.viewport(390, 844)
	p.clean("j")

	// k. On 127.0.0.1 (a secure context) the service worker installs and
	// caches the shell.
	p.until("k: service worker", `window.isSecureContext && navigator.serviceWorker.getRegistration().then((r) => !!r && !!(r.installing || r.waiting || r.active))`, uiWait)
	p.until("k: shell cache", `caches.match(document.querySelector('script[type="module"]').src).then((r) => !!r)`, uiWait)

	// l. Every request of the page was verified; no message or card text
	// reached the node log.
	logText := logs.String()
	if !strings.Contains(logText, "device paired") {
		t.Fatal("l: the node log does not show the pairing; is it the right log?")
	}
	for _, line := range strings.Split(logText, "\n") {
		if strings.Contains(line, "remote request refused") {
			t.Fatalf("l: the node refused a request of the page: %.200s", line)
		}
		if strings.Contains(strings.ToLower(line), "synthetic") || strings.Contains(line, uiApproval) || strings.Contains(line, uiBilling) {
			t.Fatalf("l: message or card text reached the node log: %.200s", line)
		}
	}
	p.clean("end")
	// Display preferences remain local and reduced motion survives a reload.
	p.eval(`(localStorage.setItem("tether.ui.theme", "claude"), true)`)
	p.click("preferences: tools", "#tabs a", "设置")
	p.click("preferences: this device tab", ".settings-tabs button", "本机")
	p.click("preferences: this device tab", ".settings-tabs button", "本机")
	p.until("preferences: motion control", `!!document.getElementById("reduce-motion")`, uiWait)
	p.click("preferences: reduce motion", "#reduce-motion", "")
	p.until("preferences: saved", `localStorage.getItem("tether.ui.motion") === "reduce" && document.getElementById("reduce-motion").getAttribute("aria-checked") === "true"`, uiWait)
	p.navigate(srv.URL + "/?preferences=reload#/tools")
	p.until("preferences: restored", `document.documentElement.dataset.motion === "reduce" && document.getElementById("reduce-motion")?.getAttribute("aria-checked") === "true" && !document.documentElement.dataset.theme && !localStorage.getItem("tether.ui.theme") && !document.getElementById("theme-switch")`, uiWait)
	p.clean("preferences")
	var csp []string
	p.evalInto(`window.__tetherCSP || []`, &csp)
	if len(csp) > 0 {
		t.Fatalf("CSP violations: %q", csp)
	}

	// m. The node's id is pinned. A page paired before nodes named
	// themselves takes it from the hello; a node that names itself otherwise
	// gets no request, and one that refuses the page's protocol version no
	// reconnecting. The status bar says why. (Each load starts a new CSP
	// record, so this comes after the check above.)
	p.eval(pinJS(""))
	p.navigate(srv.URL + "/")
	p.until("m: the id from the hello", pinnedJS+` === `+jsonString(n.rem.self)+` && document.querySelectorAll("#conv-list a.conv").length === 3`, uiWait)
	p.call("Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": socketWatch})
	stopped := func(step, status string) {
		t.Helper()
		p.until(step, `document.getElementById("status").textContent.includes(`+jsonString(status)+`)`, uiWait)
		time.Sleep(1500 * time.Millisecond) // a reconnect would come after 1 s
		var count struct{ Sockets, Requests int }
		p.evalInto(`({ sockets: window.__tetherSockets, requests: window.__tetherRequests })`, &count)
		if count.Sockets != 1 || count.Requests != 0 {
			t.Fatalf("%s: %d connections and %d requests, want 1 and none", step, count.Sockets, count.Requests)
		}
	}
	p.eval(pinJS("dev_AAAAAAAAAAAAAAAAAAAAAAAA"))
	p.eval(`(sessionStorage.setItem("tether.uicheck", "count"), true)`)
	p.navigate(srv.URL + "/")
	stopped("m: another node", "重新配对")
	p.eval(pinJS(n.rem.self))
	p.eval(`(sessionStorage.setItem("tether.uicheck", "v1"), true)`)
	p.navigate(srv.URL + "/")
	stopped("m: a version the node refuses", "刷新页面")
	// A node whose hello lacks protocol v2 or the node's id: the page stops
	// at the version notice and leaves the pinned id as it was.
	for _, c := range []struct {
		step, mode string
		pinned     bool
	}{
		{"m: a node without protocol v2", "hello-no-v2", true},
		{"m: a node that does not name itself", "hello-no-node", true},
		{"m: a node that does not name itself, none pinned", "hello-no-node", false},
	} {
		pin := n.rem.self
		if !c.pinned {
			pin = ""
		}
		p.eval(pinJS(pin))
		p.eval(`(sessionStorage.setItem("tether.uicheck", ` + jsonString(c.mode) + `), true)`)
		p.navigate(srv.URL + "/")
		stopped(c.step, "刷新页面")
		var pinned string
		p.evalInto(pinnedJS, &pinned)
		if pinned != pin {
			t.Fatalf("%s: the pinned id changed from %q to %q", c.step, pin, pinned)
		}
	}
	p.eval(pinJS(n.rem.self))
	p.eval(`(sessionStorage.removeItem("tether.uicheck"), true)`)
	p.navigate(srv.URL + "/")
	p.until("m: connected again", `document.querySelectorAll("#conv-list a.conv").length === 3`, uiWait)
	p.clean("m")

	// n. A page that still keeps tether.device and tether.node (before
	// tether.v2) moves them over on load and connects as the same device.
	p.eval(`((s) => { localStorage.setItem("tether.device", JSON.stringify({ device: s.device.id, secret: s.device.sk, name: s.device.name })); localStorage.setItem("tether.node", s.nodes[0].id); localStorage.removeItem("tether.v2"); return true; })(JSON.parse(localStorage.getItem("tether.v2")))`)
	p.navigate(srv.URL + "/")
	p.until("n: migrated and connected", `localStorage.getItem("tether.device") === null && localStorage.getItem("tether.node") === null && `+pinnedJS+` === `+jsonString(n.rem.self)+` && JSON.parse(localStorage.getItem("tether.v2")).device.id === `+jsonString(device)+` && document.querySelectorAll("#conv-list a.conv").length === 3`, uiWait)
	p.clean("n")
	if strings.Contains(logs.String(), "remote request refused") {
		t.Fatal("m: the node refused a request of the page")
	}
	if w := p.c.warningSummary(); w != "" {
		t.Logf("page warnings: %s", w)
	}
}

// TestPWAShowsTheCachedListOnTheWayBack: after the first list, going into a
// conversation and back paints the stored titles at once, even when the next
// conversations.list is held up.
func TestPWAShowsTheCachedListOnTheWayBack(t *testing.T) {
	exe := findBrowser(t)
	n, _ := startBridgeNodeLogs(t)
	n.SetCursor(&fakeCursor{running: true, pid: 4242})
	hist := &slowList{uiHistory: newUIHistory(), delay: 2 * time.Second}
	n.SetHistory(hist)
	if _, err := dialBridge(t, n, bridgeKeyHex, BridgeHello{WindowID: 1, Version: "3.23.12"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, time.Second, n.br.Connected)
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
	p.until("list", `location.hash === "#/" && document.querySelectorAll("#conv-list a.conv").length === 3`, uiWait)
	p.click("open", `#conv-list a.conv[href="#/c/c-alpha"]`, "")
	p.until("conversation", `location.hash === "#/c/c-alpha"`, uiWait)
	p.click("back", `#view a[href="#/"]`, "返回")
	p.until("cached list", `location.hash === "#/" && [...document.querySelectorAll("#conv-list .title")].map((e) => e.textContent).join("|") === "Synthetic alpha title|Synthetic beta title|Synthetic gamma title that is long enough to be cut off on a narrow phone"`, 500*time.Millisecond)
}

type slowList struct {
	*uiHistory
	delay time.Duration
	mu    sync.Mutex
	n     int
}

func (h *slowList) List(ctx context.Context, opt db.ListOptions) ([]db.Conversation, error) {
	h.mu.Lock()
	h.n++
	n := h.n
	delay := h.delay
	h.mu.Unlock()
	if n > 1 && delay > 0 {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(delay):
		}
	}
	return h.uiHistory.List(ctx, opt)
}

// --- fixtures --------------------------------------------------------------

// v2Storage is the page's tether.v2 (web/app/store.js).
type v2Storage struct {
	Device struct {
		PK         string `json:"pk"`
		SK         string `json:"sk"`
		ID         string `json:"id"`
		KeyStorage string `json:"key_storage"`
		Name       string `json:"name"`
	} `json:"device"`
	Nodes []struct {
		ID   string `json:"id"`
		Pub  string `json:"pub"`
		Name string `json:"name"`
		URL  string `json:"url"`
		Via  string `json:"via"`
	} `json:"nodes"`
	Current string `json:"current"`
}

// pinnedJS is the node id the page pinned for its first node.
const pinnedJS = `JSON.parse(localStorage.getItem("tether.v2")).nodes[0].id`

// pinJS makes the page's first node pinned to id ("" as if paired before
// nodes named themselves), and current.
func pinJS(id string) string {
	return `((s) => { s.nodes[0].id = ` + jsonString(id) + `; s.current = ` + jsonString(id) + `; localStorage.setItem("tether.v2", JSON.stringify(s)); return true; })(JSON.parse(localStorage.getItem("tether.v2")))`
}

// uiHistory is a fixed, made-up history. Reads honour the row cursors like
// the real reader, so the page's catch-up reads after a turn add nothing.
type uiHistory struct {
	list    []db.Conversation
	bubbles map[string][]db.Bubble
	relMu   sync.Mutex
	related map[string]db.Related
}

// setRelated changes what Related answers while the node serves the page.
func (h *uiHistory) setRelated(id string, r db.Related) {
	h.relMu.Lock()
	defer h.relMu.Unlock()
	h.related[id] = r
}

func newUIHistory() *uiHistory {
	now := time.Now().UnixMilli()
	return &uiHistory{
		list: []db.Conversation{
			{ID: uiConv, Title: "Synthetic alpha title", Workspace: filepath.Join("synthetic", "alpha"), UpdatedAt: now, Status: "completed"},
			{ID: "c-beta", Title: "Synthetic beta title", UpdatedAt: now - 2*3600*1000, Status: "aborted"},
			{ID: "c-gamma", Title: "Synthetic gamma title that is long enough to be cut off on a narrow phone", UpdatedAt: now - 3*24*3600*1000, Status: "none"},
		},
		bubbles: map[string][]db.Bubble{uiConv: {
			{ID: "u1", RowID: 1, Role: "user", Text: uiUser, CreatedAt: now - 60_000},
			{ID: "r1", RowID: 2, Role: "assistant", Text: uiAssistant, CreatedAt: now - 50_000},
			{ID: "t1", RowID: 3, Role: "tool", CreatedAt: now - 40_000, Tool: &db.ToolCall{Name: uiTool, Summary: "synthetic/path.go", Status: "completed"}},
		}},
	}
}

func (h *uiHistory) List(context.Context, db.ListOptions) ([]db.Conversation, error) {
	return append([]db.Conversation(nil), h.list...), nil
}

func (h *uiHistory) Read(_ context.Context, id string, opt db.ReadOptions) (db.Page, error) {
	page := db.Page{Bubbles: []db.Bubble{}, NextAfterRowID: opt.AfterRowID}
	for _, b := range h.bubbles[id] {
		if b.RowID <= opt.AfterRowID || opt.BeforeRowID > 0 && b.RowID >= opt.BeforeRowID {
			continue
		}
		page.Bubbles = append(page.Bubbles, b)
		page.NextAfterRowID = max(page.NextAfterRowID, b.RowID)
	}
	return page, nil
}

func (h *uiHistory) Related(_ context.Context, id string) (db.Related, error) {
	h.relMu.Lock()
	defer h.relMu.Unlock()
	if h.related == nil {
		return db.Related{}, nil
	}
	return h.related[id], nil
}

// --- the browser -----------------------------------------------------------

func findBrowser(t *testing.T) string {
	t.Helper()
	var candidates []string
	switch runtime.GOOS {
	case "windows":
		for _, env := range []string{"ProgramFiles(x86)", "ProgramFiles"} {
			if dir := os.Getenv(env); dir != "" {
				candidates = append(candidates, filepath.Join(dir, "Microsoft", "Edge", "Application", "msedge.exe"))
			}
		}
		for _, env := range []string{"ProgramFiles", "ProgramFiles(x86)", "LOCALAPPDATA"} {
			if dir := os.Getenv(env); dir != "" {
				candidates = append(candidates, filepath.Join(dir, "Google", "Chrome", "Application", "chrome.exe"))
			}
		}
	case "darwin":
		candidates = []string{
			"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
			"/Applications/Microsoft Edge.app/Contents/MacOS/Microsoft Edge",
		}
	}
	for _, c := range candidates {
		if fi, err := os.Stat(c); err == nil && !fi.IsDir() {
			return c
		}
	}
	t.Skip("no Edge or Chrome found; the browser check runs where one is installed")
	return ""
}

// launchBrowser starts a headless browser on a profile of its own and
// connects to its DevTools endpoint. Cleanup closes it, kills the process
// this test started if it hangs, and removes the profile. extra are more
// flags for the browser (a camera that plays a file, say).
func launchBrowser(t *testing.T, exe string, extra ...string) *cdp {
	t.Helper()
	profile := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	args := append([]string{
		"--headless=new",
		"--remote-debugging-port=0",
		"--user-data-dir=" + profile,
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-extensions",
		"--disable-sync",
		// the run needs none of the browser's own network traffic
		"--disable-background-networking",
		"--disable-component-update",
		"--disable-default-apps",
		"--disable-breakpad",
		"--no-pings",
		"--window-size=390,844",
	}, extra...)
	cmd := exec.CommandContext(ctx, exe, append(args, "about:blank")...)
	stderr := &browserTail{}
	cmd.Stdout, cmd.Stderr = stderr, stderr
	cmd.WaitDelay = 3 * time.Second
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatalf("start %s: %v", filepath.Base(exe), err)
	}
	exited := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(exited)
	}()
	var c *cdp
	t.Cleanup(func() {
		if c != nil {
			c.closeBrowser()
		}
		select {
		case <-exited:
		case <-time.After(exitWait):
			_ = cmd.Process.Kill() // the process this test started, nothing else
			select {
			case <-exited:
			case <-time.After(killExitWait):
				t.Errorf("browser pid %d did not exit", cmd.Process.Pid)
			}
		}
		cancel()
		// helper processes let go of the profile shortly after the browser
		deadline := time.Now().Add(exitWait)
		for os.RemoveAll(profile) != nil && time.Now().Before(deadline) {
			time.Sleep(200 * time.Millisecond)
		}
	})
	port, path := devToolsEndpoint(t, profile, exited, stderr)
	dctx, dcancel := context.WithTimeout(ctx, 10*time.Second)
	defer dcancel()
	ws, _, err := websocket.Dial(dctx, "ws://127.0.0.1:"+port+path, nil)
	if err != nil {
		t.Fatalf("devtools: %v", err)
	}
	ws.SetReadLimit(64 << 20) // a screenshot arrives as one message
	c = &cdp{ws: ws, ctx: ctx, gone: make(chan struct{}), pending: map[int64]chan cdpMsg{}}
	go c.read()
	return c
}

// devToolsEndpoint waits for DevToolsActivePort in the profile: the port on
// the first line, the browser target's path on the second.
func devToolsEndpoint(t *testing.T, profile string, exited <-chan struct{}, stderr *browserTail) (string, string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		if raw, err := os.ReadFile(filepath.Join(profile, "DevToolsActivePort")); err == nil {
			if f := strings.Fields(string(raw)); len(f) >= 2 && strings.HasPrefix(f[1], "/devtools/browser/") {
				if _, err := strconv.Atoi(f[0]); err == nil {
					return f[0], f[1]
				}
			}
		}
		select {
		case <-exited:
			t.Fatalf("the browser exited before DevTools was up:\n%s", stderr.String())
		case <-time.After(100 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatalf("no DevToolsActivePort within 30s:\n%s", stderr.String())
		}
	}
}

// browserTail keeps the last 4 KiB the browser printed, for failure messages.
type browserTail struct {
	mu sync.Mutex
	b  []byte
}

func (w *browserTail) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.b = append(w.b, p...)
	if len(w.b) > 4096 {
		w.b = w.b[len(w.b)-4096:]
	}
	return len(p), nil
}

func (w *browserTail) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return string(w.b)
}

// --- DevTools protocol -----------------------------------------------------

// cdp is the DevTools connection to the browser; page sessions share it
// (flat sessions). It records what the page reports: uncaught exceptions,
// console errors and error log entries (failed loads, CSP violations).
type cdp struct {
	ws   *websocket.Conn
	ctx  context.Context
	gone chan struct{} // closed when the connection ends

	mu        sync.Mutex
	seq       int64
	pending   map[int64]chan cdpMsg
	problems  []string
	warnings  []string
	wrongPair int // refused /pair requests: the check sends one wrong code
}

type cdpMsg struct {
	ID        int64           `json:"id"`
	Method    string          `json:"method"`
	SessionID string          `json:"sessionId"`
	Params    json.RawMessage `json:"params"`
	Result    json.RawMessage `json:"result"`
	Error     *struct {
		Message string `json:"message"`
	} `json:"error"`
}

func (c *cdp) read() {
	defer close(c.gone)
	for {
		_, data, err := c.ws.Read(c.ctx)
		if err != nil {
			return
		}
		var m cdpMsg
		if json.Unmarshal(data, &m) != nil {
			continue
		}
		if m.Method != "" {
			c.event(m)
			continue
		}
		c.mu.Lock()
		ch := c.pending[m.ID]
		c.mu.Unlock()
		if ch != nil {
			ch <- m
		}
	}
}

// send runs one command and waits for its answer; session "" is the browser.
func (c *cdp) send(session, method string, params any) (json.RawMessage, error) {
	c.mu.Lock()
	c.seq++
	id := c.seq
	ch := make(chan cdpMsg, 1)
	c.pending[id] = ch
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
	}()
	ctx, cancel := context.WithTimeout(c.ctx, cdpTimeout)
	defer cancel()
	if err := c.write(ctx, id, session, method, params); err != nil {
		return nil, err
	}
	select {
	case m := <-ch:
		if m.Error != nil {
			return nil, fmt.Errorf("devtools %s: %s", method, m.Error.Message)
		}
		return m.Result, nil
	case <-c.gone:
		return nil, fmt.Errorf("devtools %s: connection closed", method)
	case <-ctx.Done():
		return nil, fmt.Errorf("devtools %s: no answer within %v", method, cdpTimeout)
	}
}

// fire sends a command without waiting for the answer (from the reader).
func (c *cdp) fire(session, method string, params any) {
	c.mu.Lock()
	c.seq++
	id := c.seq
	c.mu.Unlock()
	go func() {
		ctx, cancel := context.WithTimeout(c.ctx, cdpTimeout)
		defer cancel()
		_ = c.write(ctx, id, session, method, params)
	}()
}

func (c *cdp) write(ctx context.Context, id int64, session, method string, params any) error {
	msg := map[string]any{"id": id, "method": method}
	if params != nil {
		msg["params"] = params
	}
	if session != "" {
		msg["sessionId"] = session
	}
	if err := wsjson.Write(ctx, c.ws, msg); err != nil {
		return fmt.Errorf("devtools %s: %w", method, err)
	}
	return nil
}

func (c *cdp) closeBrowser() {
	c.fire("", "Browser.close", nil)
	select {
	case <-c.gone:
	case <-time.After(5 * time.Second):
	}
	c.ws.CloseNow()
}

func (c *cdp) event(m cdpMsg) {
	switch m.Method {
	case "Runtime.exceptionThrown":
		var p struct {
			Details struct {
				Text      string `json:"text"`
				URL       string `json:"url"`
				Line      int    `json:"lineNumber"`
				Exception *struct {
					Description string `json:"description"`
				} `json:"exception"`
			} `json:"exceptionDetails"`
		}
		_ = json.Unmarshal(m.Params, &p)
		msg := p.Details.Text
		if p.Details.Exception != nil {
			msg += " " + p.Details.Exception.Description
		}
		c.note(&c.problems, "uncaught: %s (%s:%d)", firstLine(msg), p.Details.URL, p.Details.Line+1)
	case "Runtime.consoleAPICalled":
		var p struct {
			Type string `json:"type"`
			Args []struct {
				Value       json.RawMessage `json:"value"`
				Description string          `json:"description"`
			} `json:"args"`
		}
		_ = json.Unmarshal(m.Params, &p)
		parts := make([]string, 0, len(p.Args))
		for _, a := range p.Args {
			if len(a.Value) > 0 {
				parts = append(parts, string(a.Value))
			} else {
				parts = append(parts, a.Description)
			}
		}
		switch p.Type {
		case "error", "assert":
			c.note(&c.problems, "console.%s: %s", p.Type, strings.Join(parts, " "))
		case "warning":
			c.note(&c.warnings, "console.warn: %s", strings.Join(parts, " "))
		}
	case "Log.entryAdded":
		var p struct {
			Entry struct {
				Source string `json:"source"`
				Level  string `json:"level"`
				Text   string `json:"text"`
				URL    string `json:"url"`
			} `json:"entry"`
		}
		_ = json.Unmarshal(m.Params, &p)
		e := p.Entry
		switch {
		case e.Level == "warning":
			c.note(&c.warnings, "%s: %s", e.Source, e.Text)
		case e.Level != "error":
		case e.Source == "network" && strings.HasSuffix(e.URL, "/pair") && strings.Contains(e.Text, "403"):
			c.mu.Lock()
			c.wrongPair++
			c.mu.Unlock()
		case e.Source == "network" && strings.HasSuffix(e.URL, "/config.json") && strings.Contains(e.Text, "404"):
			// a node's tailnet page has no /config.json: that is how the
			// page knows it is not the relay's
		default:
			c.note(&c.problems, "%s error: %s %s", e.Source, e.Text, e.URL)
		}
	case "Page.javascriptDialogOpening":
		c.note(&c.problems, "an unexpected dialog opened")
		c.fire(m.SessionID, "Page.handleJavaScriptDialog", map[string]any{"accept": false})
	case "Inspector.targetCrashed":
		c.note(&c.problems, "the page crashed")
	}
}

func (c *cdp) note(list *[]string, format string, a ...any) {
	s := fmt.Sprintf(format, a...)
	if r := []rune(s); len(r) > 300 {
		s = string(r[:300]) + "…"
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(*list) < 20 {
		*list = append(*list, s)
	}
}

func (c *cdp) warningSummary() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.warnings) == 0 {
		return ""
	}
	return fmt.Sprintf("%d, first: %s", len(c.warnings), strings.Join(c.warnings[:min(3, len(c.warnings))], " | "))
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}

// cdpPage is one attached page session.
type cdpPage struct {
	t       *testing.T
	c       *cdp
	s       string
	desktop bool
}

// cspWatch runs before the page's own scripts and keeps every CSP violation.
const cspWatch = `window.__tetherCSP = [];
document.addEventListener("securitypolicyviolation", (e) => window.__tetherCSP.push(e.violatedDirective + " " + (e.blockedURI || "inline")));`

// socketWatch runs before the page's own scripts while sessionStorage holds
// tether.uicheck: it counts the page's WebSocket connections and requests;
// with "v1" it makes the page's hello list protocol v1 only, as an old
// page's, and with "hello-no-v2" or "hello-no-node" it takes protocol v2 or
// the node's id out of the hello the page receives.
const socketWatch = `(() => {
  const mode = sessionStorage.getItem("tether.uicheck");
  if (!mode) return;
  window.__tetherSockets = 0;
  window.__tetherRequests = 0;
  const received = (e) => {
    if (typeof e.data !== "string" || !e.data.startsWith('{"kind":"hello"')) return e;
    const h = JSON.parse(e.data);
    if (mode === "hello-no-v2") h.versions = [1];
    if (mode === "hello-no-node") delete h.node;
    return new MessageEvent("message", { data: JSON.stringify(h) });
  };
  const Native = window.WebSocket;
  window.WebSocket = class extends Native {
    constructor(...args) {
      super(...args);
      window.__tetherSockets += 1;
    }
    send(data) {
      if (typeof data === "string" && data.startsWith('{"kind":"req"')) window.__tetherRequests += 1;
      if (mode === "v1" && typeof data === "string" && data.startsWith('{"kind":"hello"')) data = data.replace(/"versions":\[[^\]]*\]/, '"versions":[1]');
      super.send(data);
    }
    get onmessage() {
      return super.onmessage;
    }
    set onmessage(fn) {
      super.onmessage = mode.startsWith("hello-") && fn ? (e) => fn.call(this, received(e)) : fn;
    }
  };
})();`

func (c *cdp) openPage(t *testing.T) *cdpPage {
	t.Helper()
	p := &cdpPage{t: t, c: c}
	var target string
	deadline := time.Now().Add(uiWait)
	for target == "" && time.Now().Before(deadline) {
		var list struct {
			TargetInfos []struct {
				TargetID string `json:"targetId"`
				Type     string `json:"type"`
			} `json:"targetInfos"`
		}
		p.callInto("Target.getTargets", nil, &list)
		for _, ti := range list.TargetInfos {
			if ti.Type == "page" {
				target = ti.TargetID
				break
			}
		}
		if target == "" {
			time.Sleep(100 * time.Millisecond)
		}
	}
	if target == "" {
		var created struct {
			TargetID string `json:"targetId"`
		}
		p.callInto("Target.createTarget", map[string]any{"url": "about:blank"}, &created)
		target = created.TargetID
	}
	var attached struct {
		SessionID string `json:"sessionId"`
	}
	p.callInto("Target.attachToTarget", map[string]any{"targetId": target, "flatten": true}, &attached)
	p.s = attached.SessionID
	for _, m := range []string{"Page.enable", "Runtime.enable", "Log.enable"} {
		p.call(m, nil)
	}
	p.call("Emulation.setFocusEmulationEnabled", map[string]any{"enabled": true})
	// the same palette on every machine, whatever its system theme
	p.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": "light"}}})
	p.call("Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": cspWatch})
	return p
}

func (p *cdpPage) call(method string, params any) json.RawMessage {
	p.t.Helper()
	res, err := p.c.send(p.s, method, params)
	if err != nil {
		p.t.Fatal(err)
	}
	return res
}

func (p *cdpPage) callInto(method string, params, v any) {
	p.t.Helper()
	if err := json.Unmarshal(p.call(method, params), v); err != nil {
		p.t.Fatalf("devtools %s: %v", method, err)
	}
}

func (p *cdpPage) navigate(url string) {
	p.t.Helper()
	var r struct {
		ErrorText string `json:"errorText"`
	}
	p.callInto("Page.navigate", map[string]any{"url": url}, &r)
	if r.ErrorText != "" {
		p.t.Fatalf("navigate: %s", r.ErrorText)
	}
}

func (p *cdpPage) viewport(width, height int) {
	p.t.Helper()
	p.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": width, "height": height, "deviceScaleFactor": 2, "mobile": !p.desktop})
}

// eval runs a JavaScript expression in the page (a promise is awaited) and
// returns its value as JSON.
func (p *cdpPage) eval(expr string) json.RawMessage {
	p.t.Helper()
	var r struct {
		Result struct {
			Value json.RawMessage `json:"value"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text      string `json:"text"`
			Exception *struct {
				Description string `json:"description"`
			} `json:"exception"`
		} `json:"exceptionDetails"`
	}
	p.callInto("Runtime.evaluate", map[string]any{"expression": expr, "returnByValue": true, "awaitPromise": true, "silent": true}, &r)
	if d := r.ExceptionDetails; d != nil {
		msg := d.Text
		if d.Exception != nil {
			msg = d.Exception.Description
		}
		p.t.Fatalf("page script failed: %s", firstLine(msg))
	}
	return r.Result.Value
}

func (p *cdpPage) evalInto(expr string, v any) {
	p.t.Helper()
	raw := p.eval(expr)
	if len(raw) == 0 {
		raw = json.RawMessage("null")
	}
	if err := json.Unmarshal(raw, v); err != nil {
		p.t.Fatalf("page value %.80s: %v", raw, err)
	}
}

// holds evaluates a condition once. A page that is reloading answers a
// navigated or destroyed context; that counts as not yet, not as a failure.
func (p *cdpPage) holds(expr string) bool {
	p.t.Helper()
	raw, err := p.c.send(p.s, "Runtime.evaluate", map[string]any{"expression": expr, "returnByValue": true, "awaitPromise": true, "silent": true})
	if err != nil {
		if s := err.Error(); strings.Contains(s, "navigated or closed") || strings.Contains(s, "context was destroyed") || strings.Contains(s, "Cannot find context") {
			return false
		}
		p.t.Fatal(err)
	}
	var r struct {
		Result struct {
			Value bool `json:"value"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		p.t.Fatalf("devtools Runtime.evaluate: %v", err)
	}
	return r.Result.Value
}

// until polls a JavaScript condition (it may be a promise) until it holds.
func (p *cdpPage) until(what, cond string, limit time.Duration) {
	p.t.Helper()
	expr := "(async () => { try { return !!(await (" + cond + ")); } catch (e) { return false; } })()"
	deadline := time.Now().Add(limit)
	for {
		if p.holds(expr) {
			return
		}
		if time.Now().After(deadline) {
			p.t.Fatalf("%s: not within %v; %s", what, limit, p.state())
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// clickJS finds the shown element for a click, scrolls it to the middle and
// checks that nothing covers its centre. While a view slides in or out
// (web/app/nav.js marks #stack with data-nav) it waits, as a person does:
// what is tapped then may be half off the screen, or on its way out.
const clickJS = `(async (sel, text) => {
  if (document.getElementById("stack")?.dataset.nav) return { wait: "is behind a view that is still moving" };
  const el = [...document.querySelectorAll(sel)].find((e) => e.getClientRects().length > 0 && (text === "" || e.textContent.trim() === text || e.getAttribute("aria-label") === text));
  if (!el) return { wait: "is not shown" };
  if (el.disabled) return { wait: "stays disabled" };
  el.scrollIntoView({ block: "center", inline: "nearest" });
  // The box is current in this turn. Hit testing can lag the scroll and
  // answer with <html> until the next frame. That is not a control on top.
  const read = () => {
    const r = el.getBoundingClientRect();
    const x = r.left + r.width / 2, y = r.top + r.height / 2;
    const hit = document.elementFromPoint(x, y);
    if (hit !== el && !el.contains(hit)) {
      if (!hit) return { covered: "the edge of the screen" };
      const cls = typeof hit.className === "string" && hit.className.trim() ? "." + hit.className.trim().split(/\s+/).join(".") : "";
      return { covered: hit.tagName.toLowerCase() + (hit.id ? "#" + hit.id : "") + cls };
    }
    return { x, y };
  };
  let got = read();
  if (got.covered === "html") {
    await new Promise((resolve) => {
      let settled = false;
      const finish = () => { if (!settled) { settled = true; resolve(); } };
      requestAnimationFrame(() => requestAnimationFrame(finish));
      setTimeout(finish, 100);
    });
    got = read();
  }
  return got;
})`

// click presses the shown element matching sel (and text, when given) with
// real mouse events at its centre, as a tap would.
func (p *cdpPage) click(what, sel, text string) {
	p.t.Helper()
	expr := clickJS + "(" + jsonString(sel) + ", " + jsonString(text) + ")"
	deadline := time.Now().Add(uiWait)
	// scrollIntoView has already moved the element, but hit testing can lag
	// that scroll by a frame and answer with <html>. That is not a control
	// on top. Sample it again; any other covering node still fails at once.
	var htmlUntil time.Time
	for {
		var r struct {
			X, Y          float64
			Wait, Covered string
		}
		p.evalInto(expr, &r)
		if r.Covered != "" {
			if r.Covered == "html" && time.Now().Before(deadline) {
				if htmlUntil.IsZero() {
					htmlUntil = time.Now().Add(300 * time.Millisecond)
				}
				if time.Now().Before(htmlUntil) {
					time.Sleep(50 * time.Millisecond)
					continue
				}
			}
			p.t.Fatalf("%s: %s %q is covered by %s; %s", what, sel, text, r.Covered, p.state())
		}
		htmlUntil = time.Time{}
		if r.Wait == "" {
			for _, typ := range []string{"mouseMoved", "mousePressed", "mouseReleased"} {
				ev := map[string]any{"type": typ, "x": r.X, "y": r.Y}
				if typ != "mouseMoved" {
					ev["button"], ev["clickCount"] = "left", 1
				}
				p.call("Input.dispatchMouseEvent", ev)
			}
			return
		}
		if time.Now().After(deadline) {
			p.t.Fatalf("%s: %s %q %s after %v; %s", what, sel, text, r.Wait, uiWait, p.state())
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// fill focuses a field and types text into it.
func (p *cdpPage) fill(what, sel, text string) {
	p.t.Helper()
	p.until(what+": "+sel, "document.querySelector("+jsonString(sel)+")", uiWait)
	p.eval(`((e) => { e.focus(); e.value = ""; return true; })(document.querySelector(` + jsonString(sel) + `))`)
	p.call("Input.insertText", map[string]any{"text": text})
	var got string
	p.evalInto("document.querySelector("+jsonString(sel)+").value", &got)
	if got != text {
		p.t.Fatalf("%s: %s holds %d characters after typing %d", what, sel, len([]rune(got)), len([]rune(text)))
	}
}

// touchScreen makes the page a touch screen's from here on: it hears touch
// events, and its pointer is coarse.
func (p *cdpPage) touchScreen() {
	p.t.Helper()
	p.call("Emulation.setTouchEmulationEnabled", map[string]any{"enabled": true, "maxTouchPoints": 5})
}

// finger is one finger on the touch screen (touchScreen): it comes down,
// moves and lifts with Input.dispatchTouchEvent. Every event carries the
// time the finger's path gives it, counted from when it came down, so the
// page reads the speed the path was drawn with however long a busy computer
// takes to send it; no event is sent before its time has come.
type finger struct {
	p    *cdpPage
	at   time.Time     // when it came down
	last time.Duration // the time of the event sent last
	x, y float64
}

// down puts a finger on the page at (x, y).
func (p *cdpPage) down(x, y float64) *finger {
	p.t.Helper()
	f := &finger{p: p, at: time.Now(), x: x, y: y}
	f.send("touchStart", 0, true)
	return f
}

// to moves the finger to (x, y) in steps moves, evenly from the time of the
// last event to t (the time since it came down).
func (f *finger) to(x, y float64, t time.Duration, steps int) {
	f.p.t.Helper()
	x0, y0, from := f.x, f.y, f.last
	for i := 1; i <= steps; i++ {
		k := float64(i) / float64(steps)
		f.x, f.y = x0+(x-x0)*k, y0+(y-y0)*k
		f.send("touchMove", from+time.Duration(float64(t-from)*k), true)
	}
}

// up lifts the finger where it is, when it has been down for t.
func (f *finger) up(t time.Duration) {
	f.p.t.Helper()
	f.send("touchEnd", t, false)
}

// cancel ends the touch as the system does when it takes the finger over
// (its own swipe back, say): a touchcancel, when it has been down for t.
func (f *finger) cancel(t time.Duration) {
	f.p.t.Helper()
	f.send("touchCancel", t, false)
}

func (f *finger) send(typ string, t time.Duration, on bool) {
	f.p.t.Helper()
	if t < f.last {
		t = f.last
	}
	f.last = t
	when := f.at.Add(t)
	if d := time.Until(when); d > 0 {
		time.Sleep(d)
	}
	points := []map[string]any{}
	if on {
		points = append(points, map[string]any{"x": f.x, "y": f.y, "id": 1, "radiusX": 4, "radiusY": 4, "force": 1})
	}
	f.p.call("Input.dispatchTouchEvent", map[string]any{"type": typ, "touchPoints": points, "timestamp": float64(when.UnixNano()) / 1e9})
}

// layoutJS measures the page at the current width: sideways scrolling,
// elements sticking out of the viewport (html and body clip overflow, so
// scrollWidth alone would not show them) and buttons or tabs whose label
// wraps or does not fit.
const layoutJS = `(async () => {
  // a view that is still sliding in or out is measured once it stands (web/app/nav.js: #stack[data-nav])
  for (let i = 0; document.getElementById("stack")?.dataset.nav && i < 100; i++) await new Promise((r) => setTimeout(r, 50));
  await new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r)));
  const vw = window.innerWidth;
  const issues = [];
  const shown = (e) => e.checkVisibility() && getComputedStyle(e).visibility !== "hidden";
  const name = (e) => {
    const cls = typeof e.className === "string" && e.className.trim() ? "." + e.className.trim().split(/\s+/).join(".") : "";
    const text = (e.textContent || "").replace(/\s+/g, " ").trim().slice(0, 24);
    return e.tagName.toLowerCase() + (e.id ? "#" + e.id : "") + cls + (text ? " \"" + text + "\"" : "");
  };
  const lines = (e) => {
    const range = document.createRange();
    const walker = document.createTreeWalker(e, NodeFilter.SHOW_TEXT);
    const tops = [];
    while (walker.nextNode()) {
      if (!walker.currentNode.textContent.trim()) continue;
      if (walker.currentNode.parentElement.closest("#tabs .tab-icon .badge")) continue;
      range.selectNodeContents(walker.currentNode);
      for (const q of range.getClientRects()) {
        if (q.width >= 1 && q.height >= 1 && !tops.some((top) => Math.abs(top - q.top) < q.height / 2)) tops.push(q.top);
      }
    }
    return tops.length;
  };
  for (const e of document.querySelectorAll(".btn, #tabs a")) {
    if (!shown(e)) continue;
    const n = lines(e);
    // the queue's rows are Cursor's 32 px, and so are their controls and the buttons a waiting card keeps in place; the interrupt deck is compact
    const compactAction = parseFloat(getComputedStyle(e).getPropertyValue("--action-height")) === 26;
    const touchAction = compactAction && matchMedia('(max-width:690px), (pointer:coarse)').matches;
    const least = compactAction ? (touchAction ? 44 : 26) : e.closest("#queue, .card-pin > .row") ? 32 : e.closest("#attention .card.warn, #attention .card.bad") ? 28 : 44;
    // A compact Tone button uses a centered ::before for touch. The pseudo-element
    // increases scrollWidth, not offsetHeight. Verify its actual exposed edges
    // and measure the label itself rather than mistaking that area for text.
    const compact = (touchAction || (e.matches(".tone-mobile-control") && vw < 960)) && (e.offsetHeight < least || e.offsetWidth < least);
    let clippedLabel = e.scrollWidth > e.clientWidth + 1;
    if (compact) {
      const target = getComputedStyle(e, "::before"), r = e.getBoundingClientRect();
      const x = r.left + r.width / 2, y = r.top + r.height / 2, edge = least / 2 - 1;
      const overlay=document.querySelector(':popover-open') || document.querySelector('dialog[open]');
      let exposed=!overlay || overlay.contains(e);
      for(let parent=e.parentElement;parent;parent=parent.parentElement) {
        const bounds=parent.getBoundingClientRect(),style=getComputedStyle(parent);
        if(style.overflowY!=='visible'&&(y<bounds.top||y>=bounds.bottom))exposed=false;
        if(style.overflowX!=='visible'&&(x<bounds.left||x>=bounds.right))exposed=false;
      }
      if (target.content === "none" || !(parseFloat(target.height) >= least && parseFloat(target.width) >= least)) {
        issues.push(name(e) + " lacks a " + least + " px touch target");
      } else if (exposed && !e.disabled && y >= edge && y < innerHeight - edge) {
        for (const [dx,dy] of [[0,0],[0,-edge],[0,edge],[-edge,0],[edge,0]]) {
          const at = document.elementFromPoint(x+dx, y+dy);
          if (!e.contains(at)) {
            issues.push(name(e) + " misses at " + dx + "," + dy + " (hit " + (at ? name(at) : "outside viewport") + ")");
            break;
          }
        }
      }
      if (clippedLabel) {
        const label = document.createRange();
        label.selectNodeContents(e);
        clippedLabel = [...label.getClientRects()].some(q => q.left < r.left-1 || q.right > r.right+1);
      }
    } else if (e.matches("#tabs a") && e.offsetHeight < least) {
      const rect = e.getBoundingClientRect();
      const center = rect.left + rect.width / 2;
      for (const offset of [-21,21]) {
        if (!e.contains(document.elementFromPoint(center, rect.top + rect.height / 2 + offset))) issues.push(name(e) + " misses its touch area");
      }
    } else if (e.offsetHeight < least) issues.push(name(e) + " is shorter than " + least + " px");
    if (n > 1) issues.push(name(e) + " wraps onto " + n + " lines");
    if (clippedLabel) issues.push(name(e) + " is narrower than its label");
  }
  for (const e of document.body.querySelectorAll("*")) {
    if (!shown(e)) continue;
    const r = e.getBoundingClientRect();
    if (r.width < 1 || (r.left >= -1 && r.right <= vw + 1)) continue;
    let clipped = false;
    for (let a = e.parentElement; a && a !== document.body; a = a.parentElement) {
      if (getComputedStyle(a).overflowX !== "visible") { clipped = true; break; }
    }
    if (!clipped) issues.push(name(e) + " sticks out (" + Math.round(r.left) + " to " + Math.round(r.right) + " of " + vw + ")");
  }
  return { vw, sw: document.documentElement.scrollWidth, issues };
})()`

func (p *cdpPage) layout(width int) []string {
	p.t.Helper()
	var r struct {
		VW     int      `json:"vw"`
		SW     int      `json:"sw"`
		Issues []string `json:"issues"`
	}
	p.evalInto(layoutJS, &r)
	if r.VW != width {
		return []string{fmt.Sprintf("the viewport is %d px wide", r.VW)}
	}
	if r.SW > r.VW {
		r.Issues = append([]string{fmt.Sprintf("scrolls sideways (%d > %d)", r.SW, r.VW)}, r.Issues...)
	}
	if len(r.Issues) > 6 {
		r.Issues = append(r.Issues[:6], fmt.Sprintf("and %d more", len(r.Issues)-6))
	}
	return r.Issues
}

// screenshot saves the whole page as PNG: the viewport is made as tall as
// the page for the shot (fixed and sticky parts then sit where a scrolling
// screenshot shows them), then set back to width x height.
func (p *cdpPage) screenshot(path string, width, height int) {
	p.t.Helper()
	p.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": 0, "y": 0}) // no hover state in the shot
	var full int
	p.evalInto(`document.documentElement.scrollHeight`, &full)
	p.viewport(width, min(max(full, height), 4000))
	p.eval(`new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(() => r(true))))`)
	// Closed details suspend their descendants' animations; only visible finite
	// animations can affect the screenshot and are expected to finish here.
	p.eval(`Promise.all(document.getAnimations().filter(a => a.effect.target?.checkVisibility() && Number.isFinite(a.effect.getComputedTiming().endTime)).map(a => a.finished.catch(() => {}))).then(() => true)`)
	var shot struct {
		Data string `json:"data"`
	}
	p.callInto("Page.captureScreenshot", map[string]any{"format": "png"}, &shot)
	p.viewport(width, height)
	raw, err := base64.StdEncoding.DecodeString(shot.Data)
	if err != nil {
		p.t.Fatalf("screenshot: %v", err)
	}
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		p.t.Fatal(err)
	}
}

// hiddenShownJS lists elements marked hidden that still render (an author
// display rule overrides the browser's own [hidden] rule).
const hiddenShownJS = `[...document.querySelectorAll("[hidden]")].filter((e) => e.getClientRects().length > 0).map((e) => e.tagName.toLowerCase() + (e.id ? "#" + e.id : "") + " " + JSON.stringify((e.textContent || "").trim().slice(0, 24)))`

// clean fails the test when the page reported a problem since the last
// check, or shows an element it marked hidden.
func (p *cdpPage) clean(step string) {
	p.t.Helper()
	var shown []string
	p.evalInto(hiddenShownJS, &shown)
	p.c.mu.Lock()
	probs := append([]string(nil), p.c.problems...)
	p.c.problems = nil
	wrong := p.c.wrongPair
	p.c.mu.Unlock()
	for _, s := range shown {
		probs = append(probs, "hidden but shown: "+s)
	}
	if wrong > 1 {
		probs = append(probs, fmt.Sprintf("%d refused pairing requests; the check sends one", wrong))
	}
	if len(probs) > 0 {
		p.t.Fatalf("%s: the page reported:\n%s", step, strings.Join(probs, "\n"))
	}
}

// state is a short picture of the page for failure messages.
func (p *cdpPage) state() string {
	const js = `(() => {
  const t = (id) => { const e = document.getElementById(id); return e && !e.hidden ? e.textContent.replace(/\s+/g, " ").trim().slice(0, 160) : ""; };
  return "hash=" + location.hash + " status=[" + t("status") + "|" + (document.documentElement.dataset.conn || "") + "] view=[" + t("view") + "] toast=[" + t("toast") + "] attention=[" + t("attention") + "]";
})()`
	res, err := p.c.send(p.s, "Runtime.evaluate", map[string]any{"expression": js, "returnByValue": true, "silent": true})
	if err != nil {
		return err.Error()
	}
	var r struct {
		Result struct {
			Value string `json:"value"`
		} `json:"result"`
	}
	_ = json.Unmarshal(res, &r)
	p.c.mu.Lock()
	defer p.c.mu.Unlock()
	if len(p.c.problems) > 0 {
		return r.Result.Value + " problems=" + strings.Join(p.c.problems, " | ")
	}
	return r.Result.Value
}
