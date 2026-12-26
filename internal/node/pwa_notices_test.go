//go:build uicheck

package node

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/notice"
)

// submitNotice hands the node a notice the way a local program does.
func submitNotice(t *testing.T, n *Node, id, source, title, body string) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"id": id, "source": source, "title": title, "body": body})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := call(t, n, "notice.submit", string(raw)); err != nil {
		t.Fatalf("notice.submit %s: %v", id, err)
	}
}

// noticeStates is every notice the node keeps, by id, with its state.
func noticeStates(t *testing.T, n *Node) map[string]string {
	t.Helper()
	res, err := call(t, n, "notice.list", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Notices []struct {
			ID    string `json:"id"`
			State string `json:"state"`
		} `json:"notices"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, it := range got.Notices {
		out[it.ID] = it.State
	}
	return out
}

func pendingConfirms(t *testing.T, n *Node) int {
	t.Helper()
	res, err := call(t, n, "confirm.list", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(res)
	var got struct {
		Requests []struct {
			State string `json:"state"`
		} `json:"requests"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	pending := 0
	for _, r := range got.Requests {
		if r.State == "pending" {
			pending++
		}
	}
	return pending
}

func noticeContrast(t *testing.T, p *cdpPage, what string) {
	t.Helper()
	// a control's colour fades into a new scheme; it is judged once there
	p.until(what+": transitions over", `document.getAnimations().filter((a) => a instanceof CSSTransition).length === 0`, uiWait)
	var worst [][]any
	p.evalInto(contrastJS, &worst)
	for _, w := range worst {
		if ratio, _ := w[0].(float64); ratio < 4.5 {
			t.Errorf("%s: %v has contrast %.2f, want at least 4.5", what, w[1], ratio)
		}
	}
}

// TestPWANoticeGroupAndDetail: notices show as a 通知 group under the
// confirmation cards, newest first and marked unread; opening one shows its
// body in parts and marks it read on the node, and the pending confirmation
// stays as it was. notice.changed from elsewhere marks a row read or takes
// it away; past ten rows the rest wait behind 「再显示 N 条」. Every text is
// made up.
func TestPWANoticeGroupAndDetail(t *testing.T) {
	exe := findBrowser(t)
	n, _ := startBridgeNodeLogs(t)
	n.SetCursor(&fakeCursor{running: true, pid: 4242})
	n.SetHistory(newUIHistory())
	confirm, err := json.Marshal(map[string]any{"id": "synthetic:ask:1", "source": "synthetic", "title": "Synthetic ask", "summary": "synthetic summary", "body": "synthetic body", "draft": "synthetic draft", "expires_in": 600})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := call(t, n, actionConfirmSubmit, string(confirm)); err != nil {
		t.Fatal(err)
	}
	submitNotice(t, n, "nt-old", "talos", "演示 · 较早的结局", "较早的一条")
	time.Sleep(20 * time.Millisecond)
	submitNotice(t, n, "nt-new", "talos", "演示 · 已修复", "## 问题\n测试通知\n\n## 结果\n已交付。\n\n### 更多信息\n处理单：test")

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
	p.until("list", `location.hash === "#/" && document.getElementById("view")?.dataset.page === "list"`, uiWait)

	rows := `[...document.querySelectorAll("#view #notices #notice-list a.notice-row")]`
	p.until("the confirmation card", `[...document.querySelectorAll("#attention .card")].some((c) => c.textContent.includes("Synthetic ask"))`, uiWait)
	p.until("the group, newest first, both unread", rows+`.map((a) => a.getAttribute("href")).join(",") === "#/notice/nt-new,#/notice/nt-old" && `+rows+`.every((a) => a.dataset.state === "unread" && a.querySelector('.list-dot[data-kind="unread"]')) && document.querySelector("#notices h2")?.textContent === "通知"`, uiWait)
	p.until("source · title · time", rows+`[0].querySelector(".title").textContent.endsWith("talos · 演示 · 已修复") && `+rows+`[0].querySelector(".when").textContent === "刚刚" && !`+rows+`[0].querySelector(".meta")`, uiWait)
	p.until("under the cards, above the conversations", `(() => {
		const cards = document.getElementById("attention").getBoundingClientRect();
		const group = document.getElementById("notices");
		return group.getBoundingClientRect().top >= cards.bottom - 1 && group.nextElementSibling === document.getElementById("conv-list");
	})()`, uiWait)
	if issues := p.layout(390); len(issues) > 0 {
		t.Fatalf("list layout: %s", issues)
	}
	for _, scheme := range []string{"light", "dark"} {
		p.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": scheme}}})
		noticeContrast(t, p, scheme+" list")
		p.screenshot(filepath.Join(screenshotDir(t), "notices-list-"+scheme+".png"), 390, 844)
	}

	p.click("open the notice", `#notices a[href="#/notice/nt-new"]`, "")
	p.until("detail", `location.hash === "#/notice/nt-new" && document.querySelector("#view h1")?.textContent === "演示 · 已修复" && (document.querySelector("#view .confirm-meta")?.textContent || "").includes("talos")`, uiWait)
	p.until("parts in order", `[...document.querySelectorAll("#view .confirm-part > .confirm-kicker")].map((e) => e.textContent).join(",") === "问题,结果,更多信息"`, uiWait)
	p.until("one folded", `document.querySelectorAll("#view details.confirm-part:not([open])").length === 1 && !document.querySelector("#view").innerText.includes("## ")`, uiWait)
	for _, scheme := range []string{"light", "dark"} {
		p.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": scheme}}})
		noticeContrast(t, p, scheme+" detail")
		p.screenshot(filepath.Join(screenshotDir(t), "notice-detail-"+scheme+".png"), 390, 844)
	}
	if issues := p.layout(390); len(issues) > 0 {
		t.Fatalf("detail layout: %s", issues)
	}
	deadline := time.Now().Add(uiWait)
	for noticeStates(t, n)["nt-new"] != "read" {
		if time.Now().After(deadline) {
			t.Fatalf("opening did not mark it read: %v", noticeStates(t, n))
		}
		time.Sleep(50 * time.Millisecond)
	}
	if got := pendingConfirms(t, n); got != 1 {
		t.Fatalf("pending confirmations: %d, want 1", got)
	}

	p.click("back", "#view .confirm-head .back", "")
	p.until("read here, it left the group", `location.hash === "#/" && `+rows+`.map((a) => a.getAttribute("href")).join(",") === "#/notice/nt-old" && `+rows+`[0].dataset.state === "unread"`, uiWait)
	p.until("the card is still there", `[...document.querySelectorAll("#attention .card")].some((c) => c.textContent.includes("Synthetic ask"))`, uiWait)

	// read elsewhere: notice.changed read takes the last unread row, and the group with it
	if _, err := call(t, n, "notice.read", `{"id":"nt-old"}`); err != nil {
		t.Fatal(err)
	}
	p.until("read elsewhere, no group", `!document.getElementById("notices") && document.getElementById("conv-list")`, uiWait)

	// 99 more fill the node's hundred and push the oldest out (notice.changed
	// gone); the unread ones fold after ten
	for i := 0; i < 99; i++ {
		submitNotice(t, n, fmt.Sprintf("nt-more-%03d", i), "talos", fmt.Sprintf("演示 · 第 %d 条", i), "")
	}
	if _, ok := noticeStates(t, n)["nt-old"]; ok {
		t.Fatal("the oldest notice is still kept")
	}
	p.until("folded after ten", rows+`.length === 10 && document.querySelector("#notices .notices-more")?.textContent === "再显示 89 条"`, uiWait)
	p.click("show the rest", "#notices .notices-more", "再显示 89 条")
	p.until("every unread one shown", rows+`.length === 99 && `+rows+`.every((a) => a.dataset.state === "unread") && !document.querySelector('#notices a[href="#/notice/nt-new"]') && !document.querySelector("#notices .notices-more")`, uiWait)
	p.clean("notices")

	// a second computer: each row names its computer as a tag, under the
	// title where the title's text starts; a long title stays on one line
	submitNotice(t, n, "nt-long", "talos", "演示 · 这是一条标题很长很长的通知，用来看它在手机上是不是只占一行并且在末尾省略", "")
	p.eval(`(() => {
		const s = JSON.parse(localStorage.getItem("tether.v2"));
		s.nodes.push({ id: "dev_BBBBBBBBBBBBBBBBBBBBBBBB", pub: "", name: "另一台", url: "http://127.0.0.1:9", via: "direct" });
		localStorage.setItem("tether.v2", JSON.stringify(s));
		return true;
	})()`)
	p.navigate(srv.URL + "/?again=1#/")
	p.until("tagged rows", rows+`.length === 10 && `+rows+`.every((a) => a.querySelector(".meta .badge.notice-node")?.textContent.trim()) && `+rows+`[0].getAttribute("href") === "#/notice/nt-long"`, 2*uiWait)
	var geo struct {
		Misaligned []string
		Heights    []float64
		OneLine    bool
		Ellipsis   bool
	}
	p.evalInto(`(() => {
		const out = { misaligned: [], heights: [], oneLine: false, ellipsis: false };
		const rows = [...document.querySelectorAll("#notice-list a.notice-row")];
		const whens = new Set();
		for (const a of rows) {
			const title = a.querySelector(".title");
			const tag = a.querySelector(".notice-node");
			const textLeft = title.getBoundingClientRect().left + parseFloat(getComputedStyle(title).paddingLeft);
			const tagLeft = tag.getBoundingClientRect().left;
			if (Math.abs(textLeft - tagLeft) > 0.5) out.misaligned.push(a.getAttribute("href") + ": title text at " + textLeft + ", tag at " + tagLeft);
			if (tag.getBoundingClientRect().top < title.getBoundingClientRect().bottom - 0.5) out.misaligned.push(a.getAttribute("href") + ": the tag is not under the title");
			whens.add(Math.round(a.querySelector(".when").getBoundingClientRect().right));
			out.heights.push(Math.round(a.getBoundingClientRect().height));
		}
		if (whens.size !== 1) out.misaligned.push("times end at " + [...whens].join(","));
		const long = rows[0].querySelector(".title");
		out.oneLine = long.getBoundingClientRect().height < parseFloat(getComputedStyle(long).lineHeight) * 1.5;
		out.ellipsis = long.scrollWidth > long.clientWidth && getComputedStyle(long).textOverflow === "ellipsis";
		return out;
	})()`, &geo)
	for _, m := range geo.Misaligned {
		t.Errorf("row: %s", m)
	}
	for _, h := range geo.Heights {
		if h != geo.Heights[0] {
			t.Errorf("row heights differ: %v", geo.Heights)
			break
		}
	}
	if !geo.OneLine || !geo.Ellipsis {
		t.Errorf("long title: one line %v, ellipsis %v", geo.OneLine, geo.Ellipsis)
	}
	for _, scheme := range []string{"light", "dark"} {
		p.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": scheme}}})
		noticeContrast(t, p, scheme+" tagged list")
		p.screenshot(filepath.Join(screenshotDir(t), "notices-tagged-"+scheme+".png"), 390, 844)
	}
	if issues := p.layout(390); len(issues) > 0 {
		t.Fatalf("tagged list layout: %s", issues)
	}
}

func TestPWANoticeTab(t *testing.T) {
	exe := findBrowser(t)
	n, _ := startBridgeNodeLogs(t)
	n.SetCursor(&fakeCursor{running: true, pid: 4242})
	n.SetHistory(newUIHistory())
	submitNotice(t, n, "nt-a", "talos", "演示 · 早先读过的", "已读的一条")
	time.Sleep(20 * time.Millisecond)
	submitNotice(t, n, "nt-b", "talos", "演示 · 还没读的", "未读的一条")
	if _, err := call(t, n, "notice.read", `{"id":"nt-a"}`); err != nil {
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
	p.until("list", `location.hash === "#/" && document.querySelector("#tabs a[href='#/tools']") && !document.getElementById("tabs").hidden`, uiWait)

	group := `[...document.querySelectorAll("#notices #notice-list a.notice-row")]`
	tabRows := `[...document.querySelectorAll('#view #notice-history a.notice-row')]`
	noticeSeg := `document.querySelector('#tabs a[data-tab="notices"]:not([hidden])')`
	p.until("off: only the unread one in the group, no 通知 tab", group+`.map((a) => a.getAttribute("href")).join(",") === "#/notice/nt-b" && !`+noticeSeg, uiWait)

	toggle := func(what, want string) {
		t.Helper()
		p.click("settings tab", `#tabs a[href="#/tools"]`, "设置")
		p.until("tools", `document.querySelector("#view h1")?.textContent === "设置" && document.getElementById("notice-tab")`, uiWait)
		for deadline := time.Now().Add(uiWait); ; {
			p.click(what, "#notice-tab", "")
			time.Sleep(300 * time.Millisecond)
			var got string
			p.evalInto(`localStorage.getItem("tether.ui.notice-tab") || ""`, &got)
			if got == want || time.Now().After(deadline) {
				break
			}
		}
		p.until(what+": kept", `localStorage.getItem("tether.ui.notice-tab") === `+jsonString(want)+` && document.getElementById("notice-tab").getAttribute("aria-checked") === `+jsonString(fmt.Sprint(want == "on")), uiWait)
		p.click("list tab", `#tabs a[data-tab="list"]`, "")
		p.until("list again", `location.hash === "#/" && document.getElementById("view")?.dataset.page === "list"`, uiWait)
	}
	p.click("settings tab", `#tabs a[href="#/tools"]`, "设置")
	p.until("the switch, off", `((b) => b && b.getAttribute("role") === "switch" && b.getAttribute("aria-checked") === "false" && document.getElementById("notice-tab-setting-label").textContent === "单独的通知列表" && b.closest("#tools-group-device") && !b.closest("#tools-group-device").hidden)(document.getElementById("notice-tab"))`, uiWait)
	if issues := p.layout(390); len(issues) > 0 {
		t.Fatalf("settings layout: %s", issues)
	}
	p.click("list tab", `#tabs a[data-tab="list"]`, "")
	toggle("turn the notice tab on", "on")

	p.until("on: 通知 before settings with a badge, outside host filters", `((tab) => tab?.nextElementSibling.dataset.tab === "tools" && tab.querySelector(".tab-icon .badge")?.textContent === "1" && tab.getAttribute("aria-label") === "通知，1 条未读")(`+noticeSeg+`) && !document.querySelector('#notices,#list-hosts [data-host="notices"]')`, uiWait)
	p.click("select recent", `#list-hosts label[data-host="active"]`, "")
	p.until("recent selected", `localStorage.getItem("tether.ui.host") === "active"`, uiWait)
	p.click("the 通知 tab", `#tabs a[data-tab="notices"]`, "")
	p.until("every notice, newest first, unread marked", tabRows+`.map((a) => a.getAttribute("href") + ":" + a.dataset.state).join(",") === "#/notice/nt-b:unread,#/notice/nt-a:read" && !!`+tabRows+`[0].querySelector('.list-dot[data-kind="unread"]') && !`+tabRows+`[1].querySelector('.list-dot[data-kind]') && localStorage.getItem("tether.ui.host") === "active" && location.hash === "#/notices" && `+noticeSeg+`.getAttribute("aria-current") === "page"`, uiWait)
	if noticeStates(t, n)["nt-b"] != "unread" {
		t.Fatal("opening the tab marked a notice read")
	}
	for _, scheme := range []string{"light", "dark"} {
		p.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": scheme}}})
		noticeContrast(t, p, scheme+" notice tab")
		p.screenshot(filepath.Join(screenshotDir(t), "notice-tab-"+scheme+".png"), 390, 844)
	}
	if issues := p.layout(390); len(issues) > 0 {
		t.Fatalf("notice tab layout: %s", issues)
	}

	p.click("open from the tab", `#notice-history a[href="#/notice/nt-b"]`, "")
	p.until("detail", `location.hash === "#/notice/nt-b" && document.querySelector("#view h1")?.textContent === "演示 · 还没读的"`, uiWait)
	p.click("back", "#view .confirm-head .back", "")
	p.until("back on the 通知 tab, read, no count", `location.hash === "#/notices" && `+tabRows+`.every((a) => a.dataset.state === "read") && `+tabRows+`.length === 2 && !`+noticeSeg+`.querySelector(".badge")`, uiWait)
	for _, method := range []string{"browser", "swipe"} {
		p.click("read again", `#notice-history a[href="#/notice/nt-b"]`, "")
		p.until("notice ready", `location.hash === "#/notice/nt-b" && document.querySelector("#view h1")?.textContent === "演示 · 还没读的" && `+still, uiWait)
		if method == "browser" {
			p.eval(`(history.back(), true)`)
		} else {
			p.eval(`(document.documentElement.setAttribute("data-tether-shell", "{}"), true)`)
			finger := p.down(8, 330)
			finger.to(285, 330, 240*time.Millisecond, 8)
			finger.up(20 * time.Millisecond)
		}
		p.until(method+" returns to 通知", `location.hash === "#/notices" && `+tabRows+`.length === 2`, uiWait)
	}

	submitNotice(t, n, "nt-c", "talos", "演示 · 新来的", "")
	p.until("a new one on top, counted", tabRows+`[0]?.getAttribute("href") === "#/notice/nt-c" && `+tabRows+`[0].dataset.state === "unread" && `+noticeSeg+`.querySelector(".badge")?.textContent === "1"`, uiWait)
	p.click("refresh", "#view .refresh-list", "")
	p.until("still the notices after a refresh", tabRows+`.length === 3`, uiWait)
	p.clean("notice tab")

	p.navigate(srv.URL + "/?again=1#/notices")
	p.until("remembered over a reload", `!!`+noticeSeg+` && `+tabRows+`.length === 3`, 2*uiWait)
	p.eval(`(localStorage.setItem("tether.ui.approvals", "on"), true)`)
	for _, theme := range []string{"classic", "tone"} {
		p.navigate(srv.URL + "/?ui=" + theme + "#/")
		p.until("five main tabs and recent selected", `document.querySelectorAll("#tabs a:not([hidden])").length === 5 && !!document.querySelector('#list-hosts input[value="active"]:checked') && !!document.querySelector('#tabs [data-tab=notices] .badge')`, 2*uiWait)
		for _, width := range []int{320, 390, 510, 511, 855, 959, 960, 1280} {
			p.viewport(width, 824)
			p.eval(toneLayoutReady)
			p.until(fmt.Sprintf("%s %d: hosts fit their labels or scroll; navigation fits", theme, width), `(() => {
				const hosts = document.querySelector("#list-hosts");
				if (!hosts || !hosts.clientWidth || document.documentElement.scrollWidth > innerWidth) return false;
				const last = hosts.querySelector(".host-segment:last-of-type");
				const slack = hosts.clientWidth - last.offsetLeft - last.offsetWidth;
				const bar = document.querySelector("#tabs").getBoundingClientRect();
				const tile = document.querySelector("#tabs a[aria-current=page]");
				if (!tile || getComputedStyle(tile).boxShadow === "none") return false;
				if (innerWidth < 960) {
					if (bar.left < 11 || bar.bottom > innerHeight-9 || Math.abs(bar.left+bar.right-innerWidth)>1) return false;
					if (Math.abs(bar.height - (innerWidth<=510 ? 54 : 42)) > 1) return false;
					if (![...document.querySelectorAll("#tabs a:not([hidden])")].every(tab => {
						const rect = tab.getBoundingClientRect();
						return [-21,0,21].every(offset => tab.contains(document.elementFromPoint(rect.left+rect.width/2,rect.top+rect.height/2+offset)));
					})) return false;
				} else if (bar.width !== 82 || bar.left !== 0 || bar.bottom !== innerHeight) return false;
				if (innerWidth === 855 && (bar.width > 445 || Math.abs(hosts.querySelector(".host-segment").getBoundingClientRect().height - 25) > 1)) return false;
				if (innerWidth === 855 && (slack < -1 || slack > 5 || hosts.parentElement.clientWidth > hosts.clientWidth + 1)) return false;
				if (innerWidth <= 390 && hosts.scrollWidth <= hosts.clientWidth) return false;
				return [...document.querySelectorAll("#tabs a:not([hidden]),#tabs .badge,#recent-window,.list-head .refresh-list")].every(control => {
					const rect = control.getBoundingClientRect();
					const label = document.createRange();
					label.selectNodeContents(control.lastChild);
					const text = label.getBoundingClientRect();
					return rect.width > 0 && rect.left >= 0 && rect.right <= innerWidth + 1 && rect.bottom <= innerHeight + 1 &&
						(!text.width || (text.left >= rect.left - 1 && text.right <= rect.right + 1));
				});
			})()`, uiWait)
			if width == 855 || width == 320 || width == 1280 {
				p.screenshot(filepath.Join(screenshotDir(t), fmt.Sprintf("main-tabs-%s-%d.png", theme, width)), width, 824)
			}
		}
	}
	p.viewport(390, 844)
	p.navigate(srv.URL + "/?ui=classic#/notices")
	p.until("notice history still available", tabRows+`.length === 3`, 2*uiWait)

	toggle("turn the notice tab off", "off")
	p.until("off: recent retained, unread group restored", `!!document.querySelector('#list-hosts input[value="active"]:checked') && !`+noticeSeg+` && localStorage.getItem("tether.ui.host") === "active" && `+group+`.map((a) => a.getAttribute("href")).join(",") === "#/notice/nt-c"`, uiWait)

	p.eval(`(localStorage.setItem("tether.ui.host", "notices"), true)`)
	p.navigate(srv.URL + "/?again=2#/notices")
	p.until("a saved 通知 while off is Cursor", `location.hash === "#/" && localStorage.getItem("tether.ui.host") === "cursor" && !!document.querySelector('#list-hosts input[value="cursor"]:checked') && !`+noticeSeg, 2*uiWait)
	p.clean("notice tab off")
}

// TestPWANoticeOwnAddress: #/notice/<node>/<id> opens the notice on the
// computer it names and leaves the computer on screen as it was; a notice
// that is gone says so.
func TestPWANoticeOwnAddress(t *testing.T) {
	exe := findBrowser(t)
	n, _ := startBridgeNodeLogs(t)
	n.SetCursor(&fakeCursor{running: true, pid: 4242})
	n.SetHistory(newUIHistory())
	submitNotice(t, n, "nt-addr", "talos", "演示 · 直达", "只有一行，不分段")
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
	p.until("pinned", pinnedJS+` === "`+n.rem.id.ID()+`"`, uiWait)

	current := `JSON.parse(localStorage.getItem("tether.v2")).current`
	p.navigate(srv.URL + "/?again=1#/notice/" + n.rem.id.ID() + "/nt-addr")
	p.until("opened by its address", `location.hash === "#/notice/`+n.rem.id.ID()+`/nt-addr" && document.querySelector("#view h1")?.textContent === "演示 · 直达" && document.querySelector("#view pre.confirm-body")?.textContent === "只有一行，不分段" && `+current+` === "`+n.rem.id.ID()+`"`, uiWait)
	if noticeStates(t, n)["nt-addr"] != "read" {
		t.Fatal("opening by its address did not mark it read")
	}
	p.eval(`(location.hash = "#/notice/nt-none", true)`)
	p.until("gone", `document.querySelector("#view").textContent.includes("这条通知已经不在了")`, uiWait)

	// a notice the node wrote about one of its conversations opens it; one a program sent has no link
	if _, _, err := n.notices.Submit(notice.Input{ID: "nt-conv", Source: "tether-origin", Title: "Cursor 对话替 Codex 对话放行了一次 MCP 工具调用", Host: "codex", Conversation: "conv-synthetic"}); err != nil {
		t.Fatal(err)
	}
	p.eval(`(location.hash = "#/notice/nt-conv", true)`)
	p.until("a link to the conversation", `((a) => !!a && a.textContent === "打开这个对话" && a.getAttribute("href") === "#/codex/conv-synthetic")(document.querySelector("#view .notice-open a")) && (document.querySelector("#view .confirm-meta")?.textContent || "").startsWith("tether")`, uiWait)
	if issues := p.layout(390); len(issues) > 0 {
		t.Fatalf("notice with a link: %s", issues)
	}
	p.screenshot(filepath.Join(screenshotDir(t), "notice-conversation-390.png"), 390, 844)
	p.eval(`(location.hash = "#/notice/nt-addr", true)`)
	p.until("no link on a program's notice", `document.querySelector("#view h1")?.textContent === "演示 · 直达" && !document.querySelector("#view .notice-open")`, uiWait)
}

// TestPWANoticePushSwitch: 推送提醒 has a fourth switch, 结局通知, on until
// turned off; what is off is kept in the order the node wants.
func TestPWANoticePushSwitch(t *testing.T) {
	exe := findBrowser(t)
	n, _ := startBridgeNodeLogs(t)
	n.SetCursor(&fakeCursor{running: true, pid: 4242})
	n.SetHistory(newUIHistory())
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
	p.until("list", `location.hash === "#/" && document.querySelector("#tabs a[href='#/tools']") && !document.getElementById("tabs").hidden`, uiWait)
	p.click("settings tab", `#tabs a[href="#/tools"]`, "设置")
	p.until("tools", `document.querySelector("#view h1")?.textContent === "设置"`, uiWait)
	p.until("four switches on", `["done","error","ask","notice"].every((k) => document.getElementById("push-" + k)?.checked) && [...document.querySelectorAll("#tools-push .push-checks label")].map((l) => l.getAttribute("for")).join(",") === "push-done,push-error,push-ask,push-notice" && document.querySelector('label[for="push-notice"]').textContent.startsWith("结局通知")`, uiWait)
	tap := func(what, kind, want string) {
		t.Helper()
		// the tools page may still move as its sections load: tap again when a tap landed elsewhere
		for deadline := time.Now().Add(uiWait); ; {
			p.click(what, `label[for="push-`+kind+`"]`, "")
			time.Sleep(300 * time.Millisecond)
			var off string
			p.evalInto(`localStorage.getItem("tether.push.mute") || ""`, &off)
			if off == want || time.Now().After(deadline) {
				break
			}
		}
		p.until(what+": kept", `localStorage.getItem("tether.push.mute") === `+jsonString(want), uiWait)
	}
	tap("turn off notices", "notice", `["notice"]`)
	tap("turn off done", "done", `["done","notice"]`)
	p.until("notice switch off", `!document.getElementById("push-notice").checked && !document.getElementById("push-done").checked && document.getElementById("push-ask").checked`, uiWait)
	p.until("push section names notices", `(document.querySelector("#tools-push > .hint")?.textContent || "").includes("报告结局")`, uiWait)
	if issues := p.layout(390); len(issues) > 0 {
		t.Fatalf("layout: %s", issues)
	}
}
