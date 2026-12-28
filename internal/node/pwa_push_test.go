//go:build uicheck

package node

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/relay"
	"github.com/Miks221/tether-public/internal/webpush"
)

// TestPWAPushOpensConversationOnItsComputer: a tapped conversation push
// opens #/at/<node>/<route>; the page shows that computer and conversation
// and drops the prefix, whether it loads with it or hears it later; a
// computer it does not know changes nothing. The settings page's four push
// switches start on and keep what is turned off on the device.
func TestPWAPushOpensConversationOnItsComputer(t *testing.T) {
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
	p.until("list", `location.hash === "#/" && document.querySelector("#tabs a")`, uiWait)
	p.until("pinned", pinnedJS+` === "`+n.rem.id.ID()+`"`, uiWait)

	const other = "dev_BBBBBBBBBBBBBBBBBBBBBBBB"
	const current = `JSON.parse(localStorage.getItem("tether.v2")).current`
	p.eval(`(() => {
		const s = JSON.parse(localStorage.getItem("tether.v2"));
		s.nodes.push({ id: "` + other + `", pub: "", name: "另一台", url: "http://127.0.0.1:9", via: "direct" });
		s.current = "` + other + `";
		localStorage.setItem("tether.v2", JSON.stringify(s));
		return true;
	})()`)
	p.navigate(srv.URL + "/?again=1#/at/" + n.rem.id.ID() + "/c/c-alpha")
	p.until("opened on its computer", `location.hash === "#/c/c-alpha" && `+current+` === "`+n.rem.id.ID()+`" && document.getElementById("msg")`, uiWait)

	p.eval(`(location.hash = "#/at/` + other + `/c/c-beta", true)`)
	p.until("switched by a later tap", `location.hash === "#/c/c-beta" && `+current+` === "`+other+`"`, uiWait)
	p.eval(`(location.hash = "#/at/dev_CCCCCCCCCCCCCCCCCCCCCCCC/", true)`)
	p.until("an unknown computer", `location.hash === "#/" && `+current+` === "`+other+`"`, uiWait)

	p.eval(`(location.hash = "#/at/` + n.rem.id.ID() + `/tools", true)`)
	p.until("tools", `document.querySelector("#view h1")?.textContent === "设置"`, uiWait)
	p.until("four switches on", `["done","error","ask","notice"].every((k) => document.getElementById("push-" + k)?.checked)`, uiWait)
	// the tools page may still move as its sections load: tap again when a
	// tap landed elsewhere
	for deadline := time.Now().Add(uiWait); ; {
		p.click("turn off done", `label[for="push-done"]`, "")
		time.Sleep(300 * time.Millisecond)
		var off string
		p.evalInto(`localStorage.getItem("tether.push.mute") || ""`, &off)
		if off != "" || time.Now().After(deadline) {
			break
		}
	}
	p.until("kept on the device", `localStorage.getItem("tether.push.mute") === '["done"]' && !document.getElementById("push-done").checked`, uiWait)
	p.until("push status follows the heading", `!!document.querySelector("#tools-push h2 + #push-gaps")`, uiWait)
	p.until("push off has no missing-subscription hint", `!document.querySelector("#tools-push button") && document.getElementById("push-gaps").textContent.includes("未开启推送服务")`, uiWait)
}

// TestPWAPushShowsWhenThisComputerHasNoSubscription: push is on, this
// phone has not subscribed, and the tools page says so with one tap that
// would turn it on for this computer. The hint fits a phone.
func TestPWAPushShowsWhenThisComputerHasNoSubscription(t *testing.T) {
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
	p.until("list", `location.hash === "#/" && document.querySelector("#tabs a")`, uiWait)
	p.click("tools", "#tabs a", "设置")
	p.until("tools", `document.querySelector("#view h1")?.textContent === "设置"`, uiWait)
	p.until("this computer has no subscription", `document.getElementById("push-gaps").textContent.includes("允许通知后") && document.querySelector("#push-gaps button")?.textContent === "开启推送" && [...document.querySelectorAll("#tools-push button")].filter((b) => b.getClientRects().length).length === 1`, uiWait)
	if issues := p.layout(390); len(issues) > 0 {
		t.Fatalf("390: %s", issues)
	}
	p.eval(`(document.getElementById("tools-push").scrollIntoView({ block: "start" }), true)`)
	p.screenshot(filepath.Join(screenshotDir(t), "push-settings-390.png"), 390, 844)
	p.viewport(320, 568)
	p.until("hint still there", `document.getElementById("push-gaps").textContent.includes("允许通知后")`, uiWait)
	if issues := p.layout(320); len(issues) > 0 {
		t.Fatalf("320: %s", issues)
	}
}

// Only the browser permission and PushManager are synthetic. The relay,
// pairings, push.config, push.subscribe and subscription stores are real.
func openPushPage(t *testing.T) *cdpPage {
	t.Helper()
	p := openRelayPage(t)
	pub, auth := testKeys(t)
	p.call("Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": `(() => {
	  const state = window.pushTest = { permission:"default", requests:0, created:0, removed:0, sub:null };
	  Object.defineProperty(Notification,"permission", { get:()=>state.permission });
	  Notification.requestPermission = async () => {
	    state.requests++;
	    state.tapped = navigator.userActivation.isActive;
	    return state.permission="granted";
	  };
	  PushManager.prototype.getSubscription = async () => state.sub;
	  PushManager.prototype.subscribe = async options => {
	    const endpoint = "https://fcm.googleapis.com/fcm/send/synthetic-" + ++state.created;
	    return state.sub = {options,endpoint,
	      toJSON:()=>({endpoint:state.unknown ? "https://synthetic.invalid/hidden" : endpoint,keys:{p256dh:` + jsonString(pub) + `,auth:state.incomplete ? "" : ` + jsonString(auth) + `}}),
	      unsubscribe:async()=>{ state.removed++; state.sub=null; return true; }};
	  };
	})()`})
	return p
}

func TestPWAPushRegistrationAndPreferenceErrors(t *testing.T) {
	rel, nodes := startRelayRig(t, "书房")
	key, _, err := webpush.Init(filepath.Join(t.TempDir(), "vapid.json"))
	if err != nil {
		t.Fatal(err)
	}
	nodes[0].n.cf.setPushKeys(key, nodes[0].n.pushSubject())
	page := openPushPage(t)
	pairByLink(t, page, "http://"+rel.addr+"/", nodes[0], true)
	page.click("device settings", `#tabs a[href="#/tools"]`, "设置")
	const text = `document.getElementById("push-gaps").textContent`
	const connected = text + `.includes("已开启来自「书房」的通知") && !document.querySelector("#push-gaps button") && pushTest.requests===1 && pushTest.created===1`
	page.eval(`pushTest.unknown=true`)
	page.click("enable notifications", "#push-gaps button", "开启推送")
	page.until("unsupported service offers browser guidance", text+`.includes("「书房」不支持这个浏览器的通知服务") && !`+text+`.includes("synthetic.invalid") && !document.querySelector("#push-gaps button")`, uiWait)
	page.eval(`pushTest.unknown=false; pushTest.incomplete=true; document.getElementById("push-error").click(); true`)
	page.until("failed registration explains missing alerts", text+`.includes("未能开启「书房」的通知：浏览器提供的通知信息无效") && pushTest.requests===1`, uiWait)
	page.eval(`document.getElementById("tools-push").scrollIntoView({block:"center"});true`)
	page.screenshot(filepath.Join(screenshotDir(t), "push-connection-error.png"), 390, 844)
	page.viewport(320, 568)
	if issues := page.layout(320); len(issues) > 0 {
		t.Fatalf("push error layout: %s", issues)
	}
	page.viewport(390, 844)
	page.eval(`pushTest.incomplete=false;true`)
	page.click("reconnect notifications", "#push-gaps button", "重试开启")
	page.until("registration recovered", connected, uiWait)
	page.eval(`pushTest.incomplete=true`)
	page.click("mute done", `label[for="push-done"]`, "")
	page.until("failed preference explains prior settings", text+`.includes("「书房」的通知已开启，刚改的选项还没确认保存") && !`+text+`.includes("收不到")`, uiWait)
	page.eval(`pushTest.incomplete=false;true`)
	page.click("save preferences again", "#push-gaps button", "重新保存")
	page.until("preference recovered", connected, uiWait)
	if subs := nodes[0].n.cf.subs.All(); len(subs) != 1 || !subs[0].Muted("done") {
		t.Fatal("retry did not update the original subscription")
	}
	page.clean("push failures")
}

func TestPWAPushPermissionAndSync(t *testing.T) {
	rel, nodes := startRelayRig(t, "书房", "客厅")
	key, _, err := webpush.Init(filepath.Join(t.TempDir(), "vapid.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, rn := range nodes {
		rn.n.cf.setPushKeys(key, rn.n.pushSubject())
	}
	p := openPushPage(t)
	page := "http://" + rel.addr + "/"
	for i, rn := range nodes {
		pairByLink(t, p, page, rn, i == 0)
	}
	// Both links reconnect while the add-computer page defers push.config.
	p.watchMode("count")
	p.navigate(page + "?return=1#/pair")
	p.until("both connected while pairing", `document.getElementById("pair-link") && window.__tetherAsked?.filter(a=>a==="account.computers").length===2 && !__tetherAsked.includes("push.config")`, uiWait)
	p.click("leave pairing", `#view a[href="#/"]`, "返回")
	p.click("device settings", `#tabs a[href="#/tools"]`, "设置")
	const text = `document.getElementById("push-gaps").textContent`
	const buttons = `document.querySelectorAll("#tools-push button").length`
	const refresh = `document.dispatchEvent(new Event("visibilitychange"))`
	p.until("one browser permission action for both computers", buttons+` === 1 && `+text+`.includes("书房") && `+text+`.includes("客厅") && pushTest.requests===0`, uiWait)
	p.eval(`document.getElementById("tools-push").scrollIntoView({block:"center"});true`)
	p.screenshot(filepath.Join(screenshotDir(t), "push-permission-390.png"), 390, 844)
	p.eval(`pushTest.permission="denied"; ` + refresh)
	p.until("blocked permission has guidance instead of an action", buttons+`===0 && `+text+`.includes("设置") && pushTest.requests===0`, uiWait)
	// The active computer refuses registration. The other computer should
	// still succeed, and only the failed one should need a retry.
	active := nodes[1].n.rem.roster
	device := active.List()[0].ID
	grant := func(add, remove []capability.Action) {
		t.Helper()
		if _, err := active.SetGrants(device, add, remove); err != nil {
			t.Fatal(err)
		}
	}
	grant(nil, []capability.Action{capability.PushSubscribe})
	p.eval(`pushTest.permission="default"; ` + refresh)
	p.click("allow once", "#push-gaps button", "开启推送")
	p.until("independent registrations", text+`.includes("已开启来自「书房」的通知") && `+text+`.includes("请先在电脑上允许这台设备设置通知：客厅") && `+buttons+`===1 && pushTest.requests===1`, uiWait)
	if len(nodes[0].n.cf.subs.All()) != 1 || len(nodes[1].n.cf.subs.All()) != 0 {
		t.Fatal("the refused computer affected the other subscription")
	}
	p.viewport(855, 824)
	for _, mode := range []string{"classic", "tone"} {
		if mode == "tone" {
			p.click("switch push controls to Tone", "#ui-switch", "")
		}
		p.eval(`document.getElementById("tools-push").scrollIntoView({block:"center"}); true`)
		p.until("compact push action "+mode, `(() => {
		  const button = document.querySelector("#push-gaps button"), face = button?.querySelector("span");
		  if (!face || button.getAttribute("aria-label") !== "重试：客厅") return false;
		  const box = button.getBoundingClientRect(), style = getComputedStyle(face);
		  return box.height >= 44 && box.width >= 44 && getComputedStyle(button).borderWidth === "0px" &&
		    face.offsetHeight === 24 && style.fontSize === "12px" && style.borderRadius === "6px" &&
		    [box.top + 1, box.bottom - 1].every(edge => button.contains(document.elementFromPoint(box.left + box.width / 2, edge)));
		})()`, uiWait)
		p.screenshot(filepath.Join(screenshotDir(t), "push-retry-"+mode+".png"), 855, 824)
	}
	p.click("restore classic push controls", "#ui-switch", "")
	p.viewport(390, 844)
	grant([]capability.Action{capability.PushSubscribe}, nil)
	p.click("retry just the missing registration", "#push-gaps button", "重试")
	const subscribed = buttons + `===0 && ` + text + `.includes("已开启来自") && ` + text + `.includes("书房") && ` + text + `.includes("客厅")`
	p.until("single permission and subscription", subscribed+` && pushTest.tapped && pushTest.requests===1 && pushTest.created===1`, uiWait)
	grant(nil, []capability.Action{capability.PushSubscribe})
	p.click("change preferences with one write refused", `label[for="push-done"]`, "")
	p.until("preference failure keeps the existing subscription", text+`.includes("「客厅」的通知已开启，请先在电脑上允许这台设备修改通知选项") && pushTest.requests===1`, uiWait)
	if subs := nodes[1].n.cf.subs.All(); len(subs) != 1 || subs[0].Muted("done") {
		t.Fatal("the original subscription should still deliver notifications")
	}
	grant([]capability.Action{capability.PushSubscribe}, nil)
	p.click("restore preference", `label[for="push-done"]`, "")
	p.until("preferences restored", subscribed+` && pushTest.requests===1 && pushTest.created===1`, uiWait)
	for _, rn := range nodes {
		if len(rn.n.cf.subs.All()) != 1 {
			t.Fatalf("%s: missing subscription", rn.name)
		}
	}
	// A computer may be away while the endpoint changes. Its old entry still
	// makes push.config report subscribed when it returns.
	roster, err := os.ReadFile(rel.roster)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rel.roster, []byte(relay.RosterLine(nodes[1].id.ID(), nodes[1].id.Public(), "test")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	p.until("one computer away", text+`.includes("已开启来自「客厅」的通知") && !`+text+`.includes("书房")`, relayWaitFor)
	// An expired browser subscription does not mean the user lost permission.
	p.eval(`pushTest.sub=null; ` + refresh)
	p.until("repair without another permission prompt", buttons+`===1 && `+text+`.includes("开启通知")`, uiWait)
	grant(nil, []capability.Action{capability.PushUnsubscribe})
	p.click("repair", "#push-gaps button", "开启通知")
	p.until("recreated but cleanup still pending", text+`.includes("已开启来自「客厅」的通知") && `+text+`.includes("旧推送地址待清理：客厅") && pushTest.requests===1 && pushTest.created===2`, uiWait)
	if len(nodes[1].n.cf.subs.All()) != 2 {
		t.Fatal("the failed cleanup should leave both endpoints on the computer")
	}
	grant([]capability.Action{capability.PushUnsubscribe}, nil)
	p.click("retry removing the old address", "#push-gaps button", "重试清理")
	p.until("cleanup retried without a new subscription", buttons+`===0 && `+text+`.includes("已开启来自「客厅」的通知") && pushTest.requests===1 && pushTest.created===2`, uiWait)
	if len(nodes[1].n.cf.subs.All()) != 1 {
		t.Fatal("retry did not remove the old endpoint")
	}
	p.click("mute while the first computer is away", `label[for="push-done"]`, "")
	updated := func(rn *relayNode) bool {
		subs := rn.n.cf.subs.All()
		return len(subs) == 1 && subs[0].Endpoint == "https://fcm.googleapis.com/fcm/send/synthetic-2" && subs[0].Muted("done")
	}
	waitUntil(t, "new address and preferences on the online computer", uiWait, func() bool { return updated(nodes[1]) })
	if updated(nodes[0]) {
		t.Fatal("offline computer unexpectedly received the update")
	}
	if err := os.WriteFile(rel.roster, roster, 0o600); err != nil {
		t.Fatal(err)
	}
	p.until("both computers in sync after reconnect", subscribed+` && pushTest.requests===1 && pushTest.created===2`, 2*relayWaitFor)
	waitUntil(t, "old address removed on reconnect", uiWait, func() bool { return updated(nodes[0]) })
	grant(nil, []capability.Action{capability.PushConfig})
	p.click("restore preference with one config unavailable", `label[for="push-done"]`, "")
	p.until("one unavailable config can be retried", text+`.includes("请先在电脑上允许这台设备设置通知：客厅") && `+text+`.includes("已开启来自「书房」的通知")`, uiWait)
	grant([]capability.Action{capability.PushConfig}, nil)
	p.click("retry config", "#push-gaps button", "重试")
	p.until("retried without prompting", subscribed+` && pushTest.requests===1 && pushTest.created===2`, uiWait)
	for _, rn := range nodes {
		if subs := rn.n.cf.subs.All(); len(subs) != 1 || subs[0].Muted("done") {
			t.Fatalf("%s: preference not restored", rn.name)
		}
	}
	// Returning from system settings must also reflect a revoked grant.
	p.eval(`pushTest.permission="denied"; ` + refresh)
	p.until("revoked despite server registrations", buttons+`===0 && `+text+`.includes("权限已关闭") && pushTest.requests===1`, uiWait)
	p.eval(`pushTest.permission="granted"; ` + refresh)
	p.until("restored without another request", subscribed+` && pushTest.requests===1 && pushTest.created===2 && !pushTest.removed`, uiWait)
	// A browser can keep its subscription after a computer needs to register it again.
	// The button must reuse the browser subscription, not ask for permission or replace it.
	p.eval(`pushTest.saved=pushTest.sub; pushTest.sub=null; ` + refresh)
	p.until("stale view offers sync", text+`.includes("开启通知")`, uiWait)
	p.eval(`pushTest.sub=pushTest.saved; true`)
	p.click("sync an existing subscription", "#push-gaps button", "开启通知")
	p.until("the same subscription was reused", subscribed+` && pushTest.requests===1 && pushTest.created===2 && !pushTest.removed`, uiWait)
	// A different server key is not a missing permission. Canceling must leave the original intact.
	p.eval(`pushTest.sub.options.applicationServerKey=new Uint8Array([1]); ` + refresh)
	p.until("other key offers a switch", buttons+`===1 && `+text+`.includes("切换来源")`, uiWait)
	p.click("other key", "#push-gaps button", "切换来源")
	p.click("keep original", ".confirm-dialog button", "取消")
	p.until("original remains", `!document.querySelector("dialog[open]") && pushTest.requests===1 && pushTest.created===2 && !pushTest.removed`, uiWait)
	p.clean("permissions")
}

// Delay an old subscription write across a confirmed switch. Its reply must
// never trigger cleanup on the new computer or send an address across groups.
func TestPWAPushSwitchWithLateReply(t *testing.T) {
	rel, nodes := startRelayRig(t, "新电脑", "原电脑")
	p := openPushPage(t)
	p.call("Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": `(() => {
	  const state=window.pushTest, encode=TextEncoder.prototype.encode;
	  state.queue=[]; state.unsubscribes=0;
	  TextEncoder.prototype.encode=function(s) {
	    if (typeof s==="string" && s.startsWith('{"kind":"req"')) {
	      const action=JSON.parse(s).action;
	      if (action==="push.subscribe" && state.delayNext) { state.delayNext=false; state.hold=true; }
	      if (action==="push.unsubscribe") state.unsubscribes++;
	    }
	    return encode.call(this,s);
	  };
	  window.WebSocket=class extends WebSocket {
	    addEventListener(type, fn, ...args) {
	      if (type!=="message" || !this.url.includes(` + jsonString(nodes[1].id.ID()) + `)) return super.addEventListener(type,fn,...args);
	      return super.addEventListener(type, ev=>state.hold ? state.queue.push(()=>fn(ev)) : fn(ev), ...args);
	    }
	  };
	})()`})
	for i, rn := range nodes {
		key, _, err := webpush.Init(filepath.Join(t.TempDir(), "vapid.json"))
		if err != nil {
			t.Fatal(err)
		}
		rn.n.cf.setPushKeys(key, rn.n.pushSubject())
		pairByLink(t, p, "http://"+rel.addr+"/", rn, i == 0)
	}
	p.click("open push settings", `#tabs a[href="#/tools"]`, "设置")
	const text = `document.getElementById("push-gaps").textContent`
	p.until("permission for current computer", text+`.includes("原电脑")`, uiWait)
	p.click("subscribe to the current computer", "#push-gaps button", "开启推送")
	p.until("two separate groups", text+`.includes("已开启来自「原电脑」的通知") && `+text+`.includes("新电脑 使用另一组")`, uiWait)
	if len(nodes[0].n.cf.subs.All()) != 0 {
		t.Fatal("different push key received the original subscription")
	}
	p.eval(`pushTest.delayNext=true; true`)
	p.click("change preference", `label[for="push-ask"]`, "")
	p.until("old registration reply held", `pushTest.hold && pushTest.queue.length>0`, uiWait)
	p.click("switch", "#push-gaps button", "切换来源")
	p.click("confirm", ".confirm-dialog button", "切换来源")
	p.until("new computer subscribed", text+`.includes("已开启来自「新电脑」的通知") && pushTest.removed===1 && pushTest.created===2 && pushTest.requests===1`, uiWait)
	p.eval(`pushTest.hold=false; pushTest.queue.splice(0).forEach(release=>release()); true`)
	p.eval(toneLayoutReady)
	p.until("new subscription remains active", text+`.includes("已开启来自「新电脑」的通知") && `+text+`.includes("原电脑 使用另一组") && !pushTest.unsubscribes`, uiWait)
	if subs := nodes[0].n.cf.subs.All(); len(subs) != 1 || !subs[0].Muted("ask") || subs[0].Endpoint != "https://fcm.googleapis.com/fcm/send/synthetic-2" {
		t.Fatal("new subscription lost after a late reply")
	}
	p.clean("different push keys")
}
