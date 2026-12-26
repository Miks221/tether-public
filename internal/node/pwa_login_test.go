//go:build uicheck

package node

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/accounts"
	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/cursor/adapters"
	"github.com/Miks221/tether-public/internal/protocol"
	"github.com/Miks221/tether-public/internal/usage"
)

func TestPWALoginLinkOptions(tester *testing.T) {
	page := pairedHostsPage(tester)
	for _, theme := range []string{"classic", "tone"} {
		page.navigate(page.url + "?ui=" + theme + "#/tools/accounts")
		page.until("browser login collapsed", `(() => {
      const options=document.getElementById('login-link-options');
      return options&&!options.hidden&&!options.open&&document.getElementById('login-go').getClientRects().length>0&&
        options.getBoundingClientRect().height<=45&&
        !document.getElementById('login-go').closest('details')&&!document.getElementById('login-restart-switch').closest('details');
    })()&&`+still, uiWait)
		page.eval(`document.querySelector('#login-link-options > summary').focus(); true`)
		pressKey(page.cdpPage, "Enter", "Enter", 13)
		page.until("email purpose and optionality", `(() => {
      const field=document.getElementById('login-expect'),help=document.getElementById(field.getAttribute('aria-describedby'));
      return document.getElementById('login-link-options').open&&field.type==='email'&&field.inputMode==='email'&&!field.required&&
        field.labels[0]?.textContent==='指定登录邮箱（可选）'&&help?.textContent==='用于核对本次登录的账号，留空不限定邮箱。'&&
        field.placeholder==='name@example.com'&&document.getElementById('login-link-go').textContent==='获取登录链接';
    })()`, uiWait)
		for _, palette := range []string{"light", "dark"} {
			page.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": palette}}})
			for _, width := range []int{1060, 694, 390, 320} {
				page.desktop = width > 690
				page.viewport(width, 824)
				page.eval(toneLayoutReady)
				page.until(fmt.Sprintf("%s %s %d login options layout", theme, palette, width), `(() => {
          const panel=document.getElementById('login-link-options'),field=document.getElementById('login-expect').getBoundingClientRect();
          return panel.querySelector('summary').getBoundingClientRect().height>=44&&field.width>0&&field.width<=352&&
            field.right<=panel.getBoundingClientRect().right+1&&document.getElementById('view').scrollWidth<=document.getElementById('view').clientWidth+1;
        })()`, uiWait)
				if width == 694 || width == 390 {
					page.eval(`document.getElementById('login-link-options').scrollIntoView({block:'center'}); true`)
					page.screenshot(filepath.Join(screenshotDir(tester), fmt.Sprintf("login-options-%s-%s-%d.png", theme, palette, width)), width, 824)
				}
			}
		}
		for _, app := range []string{"kiro", "antigravity", "codex"} {
			page.fill("optional account email", "#login-expect", "login@example.com")
			page.click("choose "+app, `#account-section .status-tab[data-app="`+app+`"]`, "")
			page.until("browser login only for Cursor", `document.getElementById('login-link-options').hidden&&!document.getElementById('login-link-options').open&&document.getElementById('login-expect').value===''`, uiWait)
			page.click("return to Cursor", `#account-section .status-tab[data-app="cursor"]`, "Cursor")
			page.until("Cursor browser login stays collapsed", `!document.getElementById('login-link-options').hidden&&!document.getElementById('login-link-options').open`, uiWait)
			page.click("expand browser login", "#login-link-options > summary", "浏览器登录")
		}
		if page.asked("account.login") != 0 || page.asked("account.switch") != 0 {
			tester.Fatal("expanding browser login changed an account")
		}
		page.clean("browser login options " + theme)
	}
}

// TestPWALoginDropdown: the tools page 登录 section pastes a Codex
// auth.json, switches from the pool, and lists a copy option from another
// computer. Capture-then-switch is not exercised: the test rig has no
// mailbox, so account.capture cannot reach cloud.
func TestPWALoginDropdown(t *testing.T) {
	testPWALoginPastePool(t)
	testPWALoginCopyOptions(t)
}

func testPWALoginPastePool(t *testing.T) {
	t.Helper()
	exe := findBrowser(t)
	n, logs := startBridgeNodeLogs(t)
	n.SetCursor(&fakeCursor{running: true, pid: 4242})
	defaultAccount(t, n)
	if _, err := accounts.New(n.cfg).Pool.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	home := n.cfg.Codex.Home
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	authPath := filepath.Join(home, "auth.json")
	before := []byte(`{"tokens":{"refresh_token":"old","id_token":"a.b.c"}}` + "\n")
	if err := os.WriteFile(authPath, before, 0o600); err != nil {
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
	waitFor(t, uiWait, func() bool { return len(n.rem.roster.List()) == 1 })
	device := n.rem.roster.List()[0].ID
	if _, err := n.rem.roster.SetGrants(device, []capability.Action{capability.AccountSwitch, capability.AccountCapture}, nil); err != nil {
		t.Fatal(err)
	}

	openLoginCodex(p)
	pickPaste(p)
	const tokenA = "cx-pwa-login-a" // alloc: fake test fixture
	textA := fakeCodexAuth("a@x.com", tokenA)
	p.fill("paste", "#login-paste", textA)
	p.click("go without paste grant", "#login-go", "切换")
	p.until("grant hint", toastHas("tether devices grant")+" && document.getElementById(\"toast\").textContent.includes(\"account.paste\") && document.getElementById(\"toast\").textContent.includes("+jsonString(device)+")", uiWait)
	got, err := os.ReadFile(authPath)
	if err != nil || string(got) != string(before) {
		t.Fatal("auth.json changed without account.paste")
	}

	if _, err := n.rem.roster.SetGrants(device, []capability.Action{capability.AccountPaste}, nil); err != nil {
		t.Fatal(err)
	}
	p.click("go paste", "#login-go", "切换")
	p.until("pasted", toastHas("已切到 a@x.com")+` && document.getElementById("login-paste").value === ""`, uiWait)
	got, err = os.ReadFile(authPath)
	if err != nil || !strings.Contains(string(got), tokenA) {
		t.Fatal("auth.json missing the pasted sign-in")
	}
	assertTokenGone(t, p, logs, tokenA)
	p.until("paste toast gone", `document.getElementById("toast").hidden`, 5*time.Second)

	p.until("pool row", `[...document.querySelectorAll("#login-pick option")].some((o) => o.textContent.includes("号池") && o.textContent.includes("a@x.com"))`, uiWait)

	const tokenB = "cx-pwa-login-b" // alloc: fake test fixture
	textB := fakeCodexAuth("b@x.com", tokenB)
	if err := os.WriteFile(authPath, []byte(textB), 0o600); err != nil {
		t.Fatal(err)
	}
	p.click("cursor tab", `#account-section .status-tab[data-app="cursor"]`, "Cursor")
	p.click("codex again", `#account-section .status-tab[data-app="codex"]`, "Codex")
	p.until("current is the second", `[...document.querySelectorAll("#login-pick option")].some((o) => o.disabled && o.textContent === "当前：b@x.com")`, uiWait)
	var picked string
	p.evalInto(`(() => {
  const s = document.getElementById("login-pick");
  const o = [...s.options].find((x) => x.value.startsWith("pool:") && x.textContent.includes("a@x.com"));
  if (!o) return "";
  s.value = o.value;
  s.dispatchEvent(new Event("change", { bubbles: true }));
  return s.value;
})()`, &picked)
	if !strings.HasPrefix(picked, "pool:") {
		t.Fatal("pool option was not selected")
	}
	p.click("go pool", "#login-go", "切换")
	waitFor(t, uiWait, func() bool {
		got, err := os.ReadFile(authPath)
		return err == nil && strings.Contains(string(got), tokenA) && !strings.Contains(string(got), tokenB)
	})
	p.until("pooled toast", toastHas("已切到 a@x.com"), uiWait)
	assertTokenGone(t, p, logs, tokenA)
	assertTokenGone(t, p, logs, tokenB)
	p.clean("login paste/pool")
}

func testPWALoginCopyOptions(t *testing.T) {
	t.Helper()
	rel, nodes := startRelayRig(t, "desk-a", "desk-b")
	a, b := nodes[0], nodes[1]
	const tokenA = "cx-pwa-copy-a" // alloc: fake test fixture
	const tokenB = "cx-pwa-copy-b" // alloc: fake test fixture
	for i, rn := range []*relayNode{a, b} {
		defaultAccount(t, rn.n)
		if _, err := accounts.New(rn.n.cfg).Pool.Init(context.Background()); err != nil {
			t.Fatal(err)
		}
		home := rn.n.cfg.Codex.Home
		if err := os.MkdirAll(home, 0o700); err != nil {
			t.Fatal(err)
		}
		email, token := "a@x.com", tokenA
		if i == 1 {
			email, token = "b@x.com", tokenB // alloc: fake test fixture
		}
		if err := os.WriteFile(filepath.Join(home, "auth.json"), []byte(fakeCodexAuth(email, token)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	p := openRelayPage(t)
	page := "http://" + rel.addr + "/"
	pairByLink(t, p, page, a, true)
	pairByLink(t, p, page, b, false)
	p.eval(`(location.hash = "#/tools/accounts", true)`)
	p.until("two computers", `document.querySelector("#account-section h2")?.textContent === "登录" && document.querySelectorAll("#login-node option").length === 2`, uiWait)
	p.click("codex", `#account-section .status-tab[data-app="codex"]`, "Codex")
	p.until("copy of the other computer", `(() => {
  const node = document.getElementById("login-node");
  const name = node?.options[node.selectedIndex]?.textContent;
  const texts = [...document.querySelectorAll("#login-pick option")].map((o) => o.textContent);
  if (name === "desk-b") return texts.some((t) => t.includes("复制 desk-a 的登录") && t.includes("a@x.com"));
  return texts.some((t) => t.includes("复制 desk-b 的登录") && t.includes("b@x.com"));
})()`, 15*time.Second)
	p.clean("login copy options")
}

func openLoginCodex(p *cdpPage) {
	p.t.Helper()
	p.click("tools", "#tabs a", "设置")
	p.click("accounts tab", ".settings-tabs button", "账号")
	p.until("login section", `document.querySelector("#view h1")?.textContent === "设置" && document.querySelector("#account-section h2")?.textContent === "登录" && [...document.querySelectorAll("#login-pick option")].some((o) => o.textContent === "粘贴登录…")`, uiWait)
	p.click("codex", `#account-section .status-tab[data-app="codex"]`, "Codex")
	p.until("codex selected", `document.querySelector('#account-section .status-tab[data-app="codex"]')?.getAttribute("aria-selected") === "true"`, uiWait)
}

func pickPaste(p *cdpPage) {
	p.t.Helper()
	p.eval(`(() => {
  const s = document.getElementById("login-pick");
  s.value = "paste";
  s.dispatchEvent(new Event("change", { bubbles: true }));
  return s.value;
})()`)
	p.until("paste box", `!document.getElementById("login-paste").hidden`, uiWait)
}

func fakeCodexAuth(email, refresh string) string {
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`))
	body := base64.RawURLEncoding.EncodeToString([]byte(`{"email":"` + email + `"}`))
	id := hdr + "." + body + ".sig" // alloc: fake test fixture
	return `{"tokens":{"refresh_token":"` + refresh + `","id_token":"` + id + `"}}`
}

// TestPWALoginLinkNotStored: a login link stays in memory. A mismatch is a
// failure, and a running 3.32 desktop offers 重启换号 instead of a hot switch.
func TestPWALoginLinkNotStored(t *testing.T) {
	exe := findBrowser(t)
	n, logs := startBridgeNodeLogs(t)
	l := pinRunning(t, n, "3.32.25", true)
	putCursor(t, n, "auth0|user_pool", "pool@example.com")
	sub := "auth0|user_pwa"
	access, refresh := sessionJWT(sub), sessionJWT(sub)+"r"
	var approved atomic.Bool
	n.loginWeb = fastCursorWeb(cursorLoginServer(t, access, refresh, "pwa@example.com", &approved))
	writeSignin(t, n.cfg.Cursor.StateDB, "auth0|user_desk", "desk@example.com", "r-pwa-desk")
	defaultAccount(t, n)

	srv := httptest.NewServer(n.rem)
	t.Cleanup(srv.Close)
	page := launchBrowser(t, exe).openPage(t)
	page.viewport(390, 844)
	page.navigate(srv.URL + "/")
	page.until("pairing page", `document.querySelector("#view h1")?.textContent === "配对这台设备"`, uiWait)
	res, err := call(t, n, "pair.issue", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	page.fill("code", "#code", res.(map[string]any)["code"].(string))
	page.click("pair", "#view button[type=submit]", "配对")
	page.until("list", `location.hash === "#/" && document.querySelector("#tabs a")`, uiWait)
	waitFor(t, uiWait, func() bool { return len(n.rem.roster.List()) == 1 })
	device := n.rem.roster.List()[0].ID
	if _, err := n.rem.roster.SetGrants(device, []capability.Action{capability.AccountLogin, capability.AccountSwitch, capability.AccountList}, nil); err != nil {
		t.Fatal(err)
	}

	page.click("tools", "#tabs a", "设置")
	page.click("accounts tab", ".settings-tabs button", "账号")
	page.until("login section", `document.querySelector("#account-section h2")?.textContent === "登录" && document.getElementById("login-link-go")`, uiWait)
	page.eval(`(() => { document.querySelector('label[for="login-restart"]').click(); document.querySelector('label[for="login-cli"]').click(); return true; })()`)
	page.until("checks on", `document.getElementById("login-restart").checked && document.getElementById("login-cli").checked`, uiWait)
	page.click("browser login options", "#login-link-options > summary", "浏览器登录")
	page.fill("expected email", "#login-expect", "pwa@example.com")
	page.click("login link", "#login-link-go", "获取登录链接")
	page.until("restart hint", `document.getElementById("login-via")?.textContent.includes("tether") && !document.getElementById("login-switch-note")?.hidden && document.getElementById("login-switch-note")?.textContent === "批准后会重启 Cursor" && (document.getElementById("login-link")?.textContent || "").includes("loginDeepControl")`, uiWait)
	if restart, targets, ok := askedLogin(n); !ok || !restart || !slices.Contains(targets, "cli") || !slices.Contains(targets, "desktop") {
		t.Fatalf("login request: restart %v targets %v ok %v", restart, targets, ok)
	}
	n.logins.mu.Lock()
	var expectedEmail string
	for _, pending := range n.logins.m {
		expectedEmail = pending.expect
	}
	n.logins.mu.Unlock()
	if expectedEmail != "pwa@example.com" {
		t.Fatalf("login email check: got %q", expectedEmail)
	}
	var held struct {
		Link, Local, Session, URL, IDB, Cache, Toast, Body string
	}
	page.evalInto(`(async () => {
  const link = document.getElementById("login-link")?.textContent || "";
  let idb = "";
  if (indexedDB.databases) idb = JSON.stringify(await indexedDB.databases());
  let cache = "";
  if (window.caches) {
    const urls = [];
    for (const name of await caches.keys()) {
      const c = await caches.open(name);
      for (const req of await c.keys()) urls.push(req.url);
    }
    cache = urls.join("\n");
  }
  return { link, local: JSON.stringify(localStorage), session: JSON.stringify(sessionStorage), url: location.href, idb, cache, toast: document.getElementById("toast")?.textContent || "", body: document.body.innerText };
})()`, &held)
	if !strings.Contains(held.Link, "loginDeepControl") {
		t.Fatal("link was not shown")
	}
	for _, part := range []string{held.Local, held.Session, held.URL, held.IDB, held.Cache, held.Toast} {
		if strings.Contains(part, held.Link) || strings.Contains(part, "loginDeepControl") {
			t.Fatal("login link left the page memory")
		}
	}
	if strings.Contains(logs.String(), held.Link) || strings.Contains(logs.String(), "loginDeepControl") {
		t.Fatal("login link was logged")
	}
	link := held.Link
	page.eval(`(location.reload(), true)`)
	page.until("login after reload", `document.querySelector("#account-section h2")?.textContent === "登录"`, uiWait)
	page.click("cursor tab", `#account-section .status-tab[data-app="cursor"]`, "Cursor")
	page.evalInto(`({
  link: document.getElementById("login-link")?.textContent || "",
  local: JSON.stringify(localStorage),
  session: JSON.stringify(sessionStorage),
  url: location.href
})`, &held)
	if strings.Contains(held.Link, link) || strings.Contains(held.Local, link) || strings.Contains(held.Session, link) || strings.Contains(held.URL, link) {
		t.Fatal("login link survived a reload")
	}

	page.until("pool row", `[...document.querySelectorAll("#login-pick option")].some((o) => o.value.startsWith("pool:"))`, 15*time.Second)
	page.eval(`(() => { const s = document.getElementById("login-pick"); s.value = [...s.options].find((o) => o.value.startsWith("pool:")).value; s.dispatchEvent(new Event("change", { bubbles: true })); return s.value; })()`)
	page.click("switch", "#login-go", "切换")
	page.until("needs restart", `document.getElementById("login-restart-switch")?.textContent === "重启换号" && !(document.getElementById("toast")?.textContent || "").includes("已切到")`, uiWait)
	page.click("restart switch", "#login-restart-switch", "重启换号")
	page.click("confirm restart", ".confirm-dialog .danger", "确认重启 Cursor")
	page.until("switched after restart", `(document.getElementById("toast")?.textContent || "").includes("已切到")`, uiWait)
	if l.restarts() < 1 || len(l.urls()) != 0 {
		t.Fatalf("restart button: restarts %d urls %d", l.restarts(), len(l.urls()))
	}
	page.clean("login link")
}

// A desktop write may complete before the restart fails. The error must still
// be visible, but neither the old numbers nor an unsolicited refresh may follow.
func TestPWALoginPastePartialWrite(t *testing.T) {
	p := pairedHostsPage(t)
	n := p.n
	initPool(t, n)
	n.loginLauncher = failedRelaunch{pinRunning(t, n, "3.32.25", true)}
	writeSignin(t, n.cfg.Cursor.StateDB, "auth0|user_prev", "before@example.com", "synthetic")
	const sub = "auth0|user_paste_next"
	jwt := sessionJWT(sub)
	n.loginWeb = fastCursorWeb(cursorLoginServer(t, jwt, jwt, "next@example.com", nil))
	n.setUsageFetcher("cursor", func(context.Context) usage.Report { return usage.Report{App: "cursor", Plan: "Unrequested"} })
	p.grants([]capability.Action{capability.AccountPaste, capability.AccountList}, nil)
	p.click("tools", "#tabs a", "设置")
	p.click("accounts", ".settings-tabs button", "账号")
	p.until("paste option", `!!document.querySelector('#login-pick option[value="paste"]')`, uiWait)
	p.eval(`(async()=>{
      const store=await import(document.querySelector('script[type=module]').src.replace('/app.js?', '/store.js?'));
      const id=JSON.parse(localStorage.getItem(store.STORE)).current;
      store.putUsage(localStorage,id,{app:"cursor",plan:"Previous"},store.cursorEpoch(localStorage,id));
      store.putUsage(localStorage,id,{app:"codex",plan:"Other"});store.flush(localStorage);
      window.plans=()=>[store.usageOf(localStorage,id,"cursor")?.plan,store.usageOf(localStorage,id,"codex")?.plan].join("/");
      return true;
    })()`)
	pickPaste(p.cdpPage)
	p.fill("invalid", "#login-paste", "not-a-login")
	p.click("reject", "#login-go", "切换")
	p.until("failed before write", toastHas("没认出"), uiWait)
	p.holds("unchanged before write", `window.plans()==="Previous/Other"`)
	p.eval(`document.querySelector('label[for="login-restart"]').click();true`)
	p.fill("synthetic", "#login-paste", jwt)
	p.click("paste", "#login-go", "切换")
	p.click("confirm", ".confirm-dialog .danger", "确认重启 Cursor")
	p.until("partial write reported", toastHas("桌面登录已写入"), uiWait)
	p.holds("only cursor cleared", `window.plans()==="/Other"`)
	if p.asked("usage.get") != 0 || n.accounts().Desktop.Current(context.Background()) != sub {
		t.Fatal("expected desktop change without a usage read")
	}
	p.clean("failed paste after desktop write")
}

// TestPWALoginRestartSwitchKeepsCLITargets: with CLI checked, a 3.32 hot
// switch that comes back needs-restart must still send the CLI target on 重启换号.
func TestPWALoginRestartSwitchKeepsCLITargets(t *testing.T) {
	exe := findBrowser(t)
	n, _ := startBridgeNodeLogs(t)
	l := pinRunning(t, n, "3.32.25", true)
	putCursor(t, n, "auth0|user_pool_rs", "pool-rs@example.com")
	writeSignin(t, n.cfg.Cursor.StateDB, "auth0|user_desk_rs", "desk-rs@example.com", "r-rs-desk")
	defaultAccount(t, n)

	srv := httptest.NewServer(n.rem)
	t.Cleanup(srv.Close)
	page := launchBrowser(t, exe).openPage(t)
	page.viewport(390, 844)
	page.navigate(srv.URL + "/")
	page.until("pairing page", `document.querySelector("#view h1")?.textContent === "配对这台设备"`, uiWait)
	res, err := call(t, n, "pair.issue", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	page.fill("code", "#code", res.(map[string]any)["code"].(string))
	page.click("pair", "#view button[type=submit]", "配对")
	page.until("list", `location.hash === "#/" && document.querySelector("#tabs a")`, uiWait)
	waitFor(t, uiWait, func() bool { return len(n.rem.roster.List()) == 1 })
	device := n.rem.roster.List()[0].ID
	if _, err := n.rem.roster.SetGrants(device, []capability.Action{capability.AccountSwitch, capability.AccountList}, nil); err != nil {
		t.Fatal(err)
	}

	page.click("tools", "#tabs a", "设置")
	page.click("accounts tab", ".settings-tabs button", "账号")
	page.until("login section", `document.querySelector("#account-section h2")?.textContent === "登录"`, uiWait)
	page.eval(`(() => { document.querySelector('label[for="login-cli"]').click(); return true; })()`)
	page.until("cli on", `document.getElementById("login-cli").checked && !document.getElementById("login-restart").checked`, uiWait)
	page.until("pool row", `[...document.querySelectorAll("#login-pick option")].some((o) => o.value.startsWith("pool:"))`, 15*time.Second)
	page.eval(`(() => { const s = document.getElementById("login-pick"); s.value = [...s.options].find((o) => o.value.startsWith("pool:")).value; s.dispatchEvent(new Event("change", { bubbles: true })); return s.value; })()`)

	var switches []accounts.SwitchOptions
	n.accountSwitchTap = func(o accounts.SwitchOptions) {
		switches = append(switches, o)
	}
	var usageReads atomic.Int32
	n.setUsageFetcher("cursor", func(context.Context) usage.Report {
		usageReads.Add(1)
		return usage.Report{App: "cursor", Account: "pool-rs@example.com", Plan: "New plan"}
	})
	page.eval(`(async()=>{
      const store=await import(document.querySelector('script[type=module]').src.replace('/app.js?', '/store.js?'));
      const id=JSON.parse(localStorage.getItem(store.STORE)).current;
      store.putUsage(localStorage,id,{app:"cursor",plan:"Previous"},store.cursorEpoch(localStorage,id));
      store.putUsage(localStorage,id,{app:"codex",plan:"Other"});
      store.flush(localStorage);
      window.plans=()=>[store.usageOf(localStorage,id,"cursor")?.plan,store.usageOf(localStorage,id,"codex")?.plan].join("/");
      return true;
    })()`)
	page.click("switch", "#login-go", "切换")
	page.until("needs restart", `document.getElementById("login-restart-switch")?.textContent === "重启换号"`, uiWait)
	if !page.holds(`window.plans()==="Previous/Other"`) || usageReads.Load() != 0 {
		t.Fatal("a refused switch changed usage")
	}
	if len(switches) != 1 || !slices.Contains(switches[0].Targets, "cli") || !slices.Contains(switches[0].Targets, "desktop") {
		t.Fatalf("first switch: %+v", switches)
	}
	page.click("restart switch", "#login-restart-switch", "重启换号")
	page.click("confirm restart", ".confirm-dialog .danger", "确认重启 Cursor")
	page.until("switched", toastHas("已切到"), uiWait)
	if len(switches) != 2 || !switches[1].Restart || !slices.Contains(switches[1].Targets, "desktop") || !slices.Contains(switches[1].Targets, "cli") {
		t.Fatalf("restart switch: %+v", switches)
	}
	if l.restarts() < 1 || len(l.urls()) != 0 {
		t.Fatalf("restarts %d urls %v", l.restarts(), l.urls())
	}
	s := accounts.New(n.cfg)
	if sub := s.CLI.Current(context.Background()); sub != "auth0|user_pool_rs" {
		t.Fatalf("cli subject: %q", sub)
	}
	page.until("only the changed desktop gets a new report", `window.plans()==="New plan/Other"`, uiWait)
	if usageReads.Load() != 1 {
		t.Fatalf("usage reads after restart: %d", usageReads.Load())
	}
	page.clean("restart cli targets")
}

// TestPWALoginRestartSwitchDropsStale: once needs-restart has shown 重启换号,
// changing the checks, the computer or the app tab, or canceling the confirm,
// drops the saved retry; the next 重启换号 sends what the page shows now.
func TestPWALoginRestartSwitchDropsStale(t *testing.T) {
	exe := findBrowser(t)
	n, _ := startBridgeNodeLogs(t)
	l := pinRunning(t, n, "3.32.25", true)
	putCursor(t, n, "auth0|user_pool_st", "pool-st@example.com")
	writeSignin(t, n.cfg.Cursor.StateDB, "auth0|user_desk_st", "desk-st@example.com", "r-st-desk")
	defaultAccount(t, n)

	srv := httptest.NewServer(n.rem)
	t.Cleanup(srv.Close)
	page := launchBrowser(t, exe).openPage(t)
	page.viewport(390, 844)
	page.navigate(srv.URL + "/")
	page.until("pairing page", `document.querySelector("#view h1")?.textContent === "配对这台设备"`, uiWait)
	res, err := call(t, n, "pair.issue", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	page.fill("code", "#code", res.(map[string]any)["code"].(string))
	page.click("pair", "#view button[type=submit]", "配对")
	page.until("list", `location.hash === "#/" && document.querySelector("#tabs a")`, uiWait)
	waitFor(t, uiWait, func() bool { return len(n.rem.roster.List()) == 1 })
	device := n.rem.roster.List()[0].ID
	if _, err := n.rem.roster.SetGrants(device, []capability.Action{capability.AccountSwitch, capability.AccountList}, nil); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var switches []accounts.SwitchOptions
	n.accountSwitchTap = func(o accounts.SwitchOptions) {
		mu.Lock()
		switches = append(switches, o)
		mu.Unlock()
	}
	sent := func(i int) accounts.SwitchOptions {
		t.Helper()
		var o accounts.SwitchOptions
		waitFor(t, uiWait, func() bool {
			mu.Lock()
			defer mu.Unlock()
			if len(switches) <= i {
				return false
			}
			o = switches[i]
			return true
		})
		mu.Lock()
		defer mu.Unlock()
		if len(switches) != i+1 {
			t.Fatalf("switch %d: %d sent: %+v", i, len(switches), switches)
		}
		return o
	}
	const shown = `!document.getElementById("login-restart-switch").hidden`
	const gone = `document.getElementById("login-restart-switch").hidden`
	pickPool := func() {
		page.until("pool row", `[...document.querySelectorAll("#login-pick option")].some((o) => o.value.startsWith("pool:"))`, 15*time.Second)
		page.eval(`(() => { const s = document.getElementById("login-pick"); s.value = [...s.options].find((o) => o.value.startsWith("pool:")).value; s.dispatchEvent(new Event("change", { bubbles: true })); return s.value; })()`)
	}
	needsRestart := func(i int, cli bool) {
		t.Helper()
		page.click("switch", "#login-go", "切换")
		page.until("needs restart", shown, uiWait)
		o := sent(i)
		if o.Restart || slices.Contains(o.Targets, "cli") != cli {
			t.Fatalf("switch %d: %+v; want cli %v", i, o, cli)
		}
	}

	page.click("tools", "#tabs a", "设置")
	page.click("accounts tab", ".settings-tabs button", "账号")
	page.until("login section", `document.querySelector("#account-section h2")?.textContent === "登录"`, uiWait)
	page.eval(`(() => { document.querySelector('label[for="login-cli"]').click(); return true; })()`)
	page.until("cli on", `document.getElementById("login-cli").checked`, uiWait)
	pickPool()

	needsRestart(0, true)
	page.eval(`(() => { document.querySelector('label[for="login-cli"]').click(); return true; })()`)
	page.until("cli off drops 重启换号", `!document.getElementById("login-cli").checked && `+gone, uiWait)

	needsRestart(1, false)
	page.click("restart switch", "#login-restart-switch", "重启换号")
	page.click("cancel restart", ".confirm-dialog .btn", "取消")
	page.until("cancel drops 重启换号", `!document.querySelector("dialog[open]") && `+gone, uiWait)
	sent(1)

	page.eval(`(() => { document.querySelector('label[for="login-cli"]').click(); return true; })()`)
	page.until("cli on again", `document.getElementById("login-cli").checked`, uiWait)
	needsRestart(2, true)
	page.eval(`(() => { document.getElementById("login-node").dispatchEvent(new Event("change", { bubbles: true })); return true; })()`)
	page.until("computer change drops 重启换号", gone, uiWait)

	needsRestart(3, true)
	page.click("codex tab", `#account-section .status-tab[data-app="codex"]`, "Codex")
	page.until("tab change drops 重启换号", gone, uiWait)
	page.click("cursor tab", `#account-section .status-tab[data-app="cursor"]`, "Cursor")
	page.until("cli cleared by the tab", `!document.getElementById("login-cli").checked && `+gone, uiWait)
	pickPool()

	needsRestart(4, false)
	page.click("restart switch", "#login-restart-switch", "重启换号")
	page.click("confirm restart", ".confirm-dialog .danger", "确认重启 Cursor")
	page.until("switched", toastHas("已切到"), uiWait)
	if o := sent(5); !o.Restart || slices.Contains(o.Targets, "cli") {
		t.Fatalf("restart switch: %+v", o)
	}
	if l.restarts() < 1 || len(l.urls()) != 0 {
		t.Fatalf("restarts %d urls %v", l.restarts(), l.urls())
	}
	if sub := accounts.New(n.cfg).CLI.Current(context.Background()); sub == "auth0|user_pool_st" {
		t.Fatal("cli was written from a stale 重启换号")
	}
	page.clean("restart drops stale")
}

func askedLogin(n *Node) (bool, []string, bool) {
	n.logins.mu.Lock()
	defer n.logins.mu.Unlock()
	for _, w := range n.logins.m {
		return w.askedRestart, append([]string(nil), w.askedTargets...), true
	}
	return false, nil, false
}

func assertTokenGone(t *testing.T, p *cdpPage, logs *syncBuffer, token string) {
	t.Helper()
	var dump struct {
		Local, Session, URL string
	}
	p.evalInto(`({
  local: JSON.stringify(localStorage),
  session: JSON.stringify(sessionStorage),
  url: location.href
})`, &dump)
	if strings.Contains(dump.Local, token) || strings.Contains(dump.Session, token) || strings.Contains(dump.URL, token) {
		t.Fatal("pasted token was kept on the page")
	}
	if logs != nil && strings.Contains(logs.String(), token) {
		t.Fatal("token in the log")
	}
}

// TestPWALoginLinkRefreshDropsRestart: a login link that finishes and
// refreshes the account list drops a 重启换号 that still names the old pool
// entry. Starting the link does not drop it, and removing the entry on the
// computer does not either, until the refresh changes the pick.
func TestPWALoginLinkRefreshDropsRestart(t *testing.T) {
	t.Run("pool", testPWALoginLinkRefreshDropsPool)
	t.Run("other-computer", testPWALoginOtherComputerDropsRestart)
	t.Run("retry", testPWALoginRestartRetryAfterWriteError)
}

func testPWALoginLinkRefreshDropsPool(t *testing.T) {
	exe := findBrowser(t)
	n, _ := startBridgeNodeLogs(t)
	l := pinRunning(t, n, "3.32.25", true)
	id := putCursor(t, n, "auth0|user_pool_rf", "pool-rf@example.com")
	sub := "auth0|user_rf"
	access, refresh := sessionJWT(sub), sessionJWT(sub)+"r"
	var approved atomic.Bool
	n.loginWeb = fastCursorWeb(cursorLoginServer(t, access, refresh, "rf@example.com", &approved))
	writeSignin(t, n.cfg.Cursor.StateDB, "auth0|user_desk_rf", "desk-rf@example.com", "r-rf-desk")
	defaultAccount(t, n)

	srv := httptest.NewServer(n.rem)
	t.Cleanup(srv.Close)
	page := launchBrowser(t, exe).openPage(t)
	page.viewport(390, 844)
	page.navigate(srv.URL + "/")
	page.until("pairing page", `document.querySelector("#view h1")?.textContent === "配对这台设备"`, uiWait)
	res, err := call(t, n, "pair.issue", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	page.fill("code", "#code", res.(map[string]any)["code"].(string))
	page.click("pair", "#view button[type=submit]", "配对")
	page.until("list", `location.hash === "#/" && document.querySelector("#tabs a")`, uiWait)
	waitFor(t, uiWait, func() bool { return len(n.rem.roster.List()) == 1 })
	device := n.rem.roster.List()[0].ID
	if _, err := n.rem.roster.SetGrants(device, []capability.Action{capability.AccountLogin, capability.AccountSwitch, capability.AccountList}, nil); err != nil {
		t.Fatal(err)
	}

	page.click("tools", "#tabs a", "设置")
	page.click("accounts tab", ".settings-tabs button", "账号")
	page.until("login section", `document.querySelector("#account-section h2")?.textContent === "登录" && document.getElementById("login-link-go")`, uiWait)
	page.until("pool row", `[...document.querySelectorAll("#login-pick option")].some((o) => o.value === "pool:" + `+jsonString(id)+`)`, 15*time.Second)
	page.eval(`(() => { const s = document.getElementById("login-pick"); s.value = "pool:" + ` + jsonString(id) + `; s.dispatchEvent(new Event("change", { bubbles: true })); return s.value; })()`)
	page.click("switch", "#login-go", "切换")
	page.until("needs restart", `document.getElementById("login-restart-switch")?.textContent === "重启换号" && !document.getElementById("login-restart-switch").hidden`, uiWait)
	if _, err := accounts.New(n.cfg).Remove(context.Background(), "cursor", id); err != nil {
		t.Fatal(err)
	}
	page.until("remove leaves 重启换号", `!document.getElementById("login-restart-switch").hidden`, uiWait)
	page.click("browser login options", "#login-link-options > summary", "浏览器登录")
	page.click("login link", "#login-link-go", "获取登录链接")
	page.until("link keeps 重启换号", `document.getElementById("login-via")?.textContent.includes("tether") && !document.getElementById("login-restart-switch").hidden`, uiWait)
	approved.Store(true)
	page.until("refresh drops 重启换号", `document.getElementById("login-restart-switch").hidden && document.getElementById("login-fail").hidden && ![...document.querySelectorAll("#login-pick option")].some((o) => o.value === "pool:" + `+jsonString(id)+`)`, 15*time.Second)
	if l.restarts() < 1 {
		t.Fatalf("login did not finish: restarts %d", l.restarts())
	}
	page.clean("link refresh drops restart")
}

// testPWALoginOtherComputerDropsRestart: choosing another computer, one that
// still has an id, drops 重启换号.
func testPWALoginOtherComputerDropsRestart(t *testing.T) {
	rel, nodes := startRelayRig(t, "desk-a", "desk-b")
	a := nodes[0]
	l := pinRunning(t, a.n, "3.32.25", true)
	putCursor(t, a.n, "auth0|user_pool_oc", "pool-oc@example.com")
	writeSignin(t, a.n.cfg.Cursor.StateDB, "auth0|user_desk_oc", "desk-oc@example.com", "r-oc-desk")
	for _, rn := range nodes {
		defaultAccount(t, rn.n)
	}
	p := openRelayPage(t)
	page := "http://" + rel.addr + "/"
	pairByLink(t, p, page, nodes[0], true)
	pairByLink(t, p, page, nodes[1], false)
	for _, rn := range nodes {
		if got := len(rn.n.rem.roster.List()); got != 1 {
			t.Fatalf("%s roster %d", rn.name, got)
		}
		device := rn.n.rem.roster.List()[0].ID
		if _, err := rn.n.rem.roster.SetGrants(device, []capability.Action{capability.AccountSwitch, capability.AccountList}, nil); err != nil {
			t.Fatal(err)
		}
	}
	p.eval(`(location.hash = "#/tools/accounts", true)`)
	p.until("two computers", `document.querySelector("#account-section h2")?.textContent === "登录" && document.querySelectorAll("#login-node option").length === 2`, uiWait)
	p.eval(`(() => {
  const s = document.getElementById("login-node");
  const o = [...s.options].find((o) => o.textContent === "desk-a");
  s.value = o.value;
  s.dispatchEvent(new Event("change", { bubbles: true }));
  return s.value;
})()`)
	p.until("pool row", `[...document.querySelectorAll("#login-pick option")].some((o) => o.value.startsWith("pool:"))`, 15*time.Second)
	p.eval(`(() => { const s = document.getElementById("login-pick"); s.value = [...s.options].find((o) => o.value.startsWith("pool:")).value; s.dispatchEvent(new Event("change", { bubbles: true })); return s.value; })()`)
	p.click("switch", "#login-go", "切换")
	p.until("needs restart", `!document.getElementById("login-restart-switch").hidden && document.getElementById("login-restart-switch").textContent === "重启换号"`, uiWait)
	p.eval(`(() => {
  const s = document.getElementById("login-node");
  const o = [...s.options].find((o) => o.textContent === "desk-b");
  s.value = o.value;
  s.dispatchEvent(new Event("change", { bubbles: true }));
  return s.value;
})()`)
	p.until("other computer drops 重启换号", `(() => {
  const s = document.getElementById("login-node");
  const name = s.options[s.selectedIndex] && s.options[s.selectedIndex].textContent;
  return document.getElementById("login-restart-switch").hidden && s.value !== "" && name === "desk-b";
})()`, uiWait)
	if l.restarts() != 0 {
		t.Fatalf("restarts %d", l.restarts())
	}
	p.clean("other computer drops restart")
}

// testPWALoginRestartRetryAfterWriteError: account.switch can return a
// target error without throwing. The retry stays, the error is shown, and
// the next click still switches.
func testPWALoginRestartRetryAfterWriteError(t *testing.T) {
	exe := findBrowser(t)
	n, _ := startBridgeNodeLogs(t)
	l := pinRunning(t, n, "3.32.25", true)
	putCursor(t, n, "auth0|user_pool_rt", "pool-rt@example.com")
	writeSignin(t, n.cfg.Cursor.StateDB, "auth0|user_desk_rt", "desk-rt@example.com", "r-rt-desk")
	defaultAccount(t, n)

	srv := httptest.NewServer(n.rem)
	t.Cleanup(srv.Close)
	page := launchBrowser(t, exe).openPage(t)
	page.viewport(390, 844)
	page.navigate(srv.URL + "/")
	page.until("pairing page", `document.querySelector("#view h1")?.textContent === "配对这台设备"`, uiWait)
	res, err := call(t, n, "pair.issue", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	page.fill("code", "#code", res.(map[string]any)["code"].(string))
	page.click("pair", "#view button[type=submit]", "配对")
	page.until("list", `location.hash === "#/" && document.querySelector("#tabs a")`, uiWait)
	waitFor(t, uiWait, func() bool { return len(n.rem.roster.List()) == 1 })
	device := n.rem.roster.List()[0].ID
	if _, err := n.rem.roster.SetGrants(device, []capability.Action{capability.AccountSwitch, capability.AccountList}, nil); err != nil {
		t.Fatal(err)
	}

	page.click("tools", "#tabs a", "设置")
	page.click("accounts tab", ".settings-tabs button", "账号")
	page.until("login section", `document.querySelector("#account-section h2")?.textContent === "登录"`, uiWait)
	page.until("pool row", `[...document.querySelectorAll("#login-pick option")].some((o) => o.value.startsWith("pool:"))`, 15*time.Second)
	page.eval(`(() => { const s = document.getElementById("login-pick"); s.value = [...s.options].find((o) => o.value.startsWith("pool:")).value; s.dispatchEvent(new Event("change", { bubbles: true })); return s.value; })()`)
	page.click("switch", "#login-go", "切换")
	page.until("needs restart", `document.getElementById("login-restart-switch")?.textContent === "重启换号" && !document.getElementById("login-restart-switch").hidden`, uiWait)
	n.accountSwitchRes = accounts.Switched{
		Targets: []accounts.TargetResult{{Target: accounts.TargetDesktop, Action: "error", Reason: "disk-full"}},
	}
	page.click("restart switch", "#login-restart-switch", "重启换号")
	page.click("confirm restart", ".confirm-dialog .danger", "确认重启 Cursor")
	page.until("write error", toastHas("写入没完成")+` && (document.getElementById("toast")?.textContent || "").includes("disk-full") && !(document.getElementById("toast")?.textContent || "").includes("已切到") && !document.getElementById("login-restart-switch").hidden`, uiWait)
	if l.restarts() != 0 || itemValue(t, n.cfg.Cursor.StateDB, "cursorAuth/refreshToken") != "r-rt-desk" {
		t.Fatal("the failed write changed the desktop")
	}
	page.click("retry", "#login-restart-switch", "重启换号")
	page.click("confirm retry", ".confirm-dialog .danger", "确认重启 Cursor")
	page.until("retried", toastHas("已切到")+` && document.getElementById("login-restart-switch").hidden`, 15*time.Second)
	if l.restarts() < 1 {
		t.Fatalf("retry did not switch: restarts %d", l.restarts())
	}
	page.clean("restart retry after write error")
}

// TestPWALoginRestartSwitchShowsError: a 重启换号 that fails is shown through
// the same error text as the other login buttons, and the retry stays.
func TestPWALoginRestartSwitchShowsError(t *testing.T) {
	exe := findBrowser(t)
	n, _ := startBridgeNodeLogs(t)
	l := pinRunning(t, n, "3.32.25", true)
	putCursor(t, n, "auth0|user_pool_er", "pool-er@example.com")
	writeSignin(t, n.cfg.Cursor.StateDB, "auth0|user_desk_er", "desk-er@example.com", "r-er-desk")
	defaultAccount(t, n)

	srv := httptest.NewServer(n.rem)
	t.Cleanup(srv.Close)
	page := launchBrowser(t, exe).openPage(t)
	page.viewport(390, 844)
	page.navigate(srv.URL + "/")
	page.until("pairing page", `document.querySelector("#view h1")?.textContent === "配对这台设备"`, uiWait)
	res, err := call(t, n, "pair.issue", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	page.fill("code", "#code", res.(map[string]any)["code"].(string))
	page.click("pair", "#view button[type=submit]", "配对")
	page.until("list", `location.hash === "#/" && document.querySelector("#tabs a")`, uiWait)
	waitFor(t, uiWait, func() bool { return len(n.rem.roster.List()) == 1 })
	device := n.rem.roster.List()[0].ID
	if _, err := n.rem.roster.SetGrants(device, []capability.Action{capability.AccountSwitch, capability.AccountList}, nil); err != nil {
		t.Fatal(err)
	}

	page.click("tools", "#tabs a", "设置")
	page.click("accounts tab", ".settings-tabs button", "账号")
	page.until("login section", `document.querySelector("#account-section h2")?.textContent === "登录"`, uiWait)
	page.until("pool row", `[...document.querySelectorAll("#login-pick option")].some((o) => o.value.startsWith("pool:"))`, 15*time.Second)
	page.eval(`(() => { const s = document.getElementById("login-pick"); s.value = [...s.options].find((o) => o.value.startsWith("pool:")).value; s.dispatchEvent(new Event("change", { bubbles: true })); return s.value; })()`)
	page.click("switch", "#login-go", "切换")
	page.until("needs restart", `document.getElementById("login-restart-switch")?.textContent === "重启换号" && !document.getElementById("login-restart-switch").hidden`, uiWait)
	n.accountSwitchErr = protocol.NewError(protocol.CodeUnavailable, "running")
	page.click("restart switch", "#login-restart-switch", "重启换号")
	page.click("confirm restart", ".confirm-dialog .danger", "确认重启 Cursor")
	page.until("restart error", toastHas("应用开着，勾上「先关掉应用再写入」再试")+` && !(document.getElementById("toast")?.textContent || "").includes("已切到") && document.getElementById("login-restart-switch").dataset.state === "error" && !document.getElementById("login-restart-switch").hidden`, uiWait)
	if l.restarts() != 0 || len(l.urls()) != 0 {
		t.Fatalf("restarts %d urls %v", l.restarts(), l.urls())
	}
	if itemValue(t, n.cfg.Cursor.StateDB, "cursorAuth/refreshToken") != "r-er-desk" {
		t.Fatal("desktop refresh token changed")
	}
	page.clean("restart switch shows error")
}

func TestPWAPatchFeatureConfirm(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("feature resign tests run on darwin")
	}
	exe := findBrowser(t)
	script := &signScript{matches: 1}
	n, _ := startBridgeNodeLogs(t, func(c *config.Node) {
		featureBundle(t, c)
	})
	n.SetHistory(newUIHistory())
	cur := &fakeCursor{running: true, pid: 42}
	n.SetCursor(cur)
	token := moltenFeature()
	token.Name = "token-deliver"
	token.Files = nil
	token.NewFiles = []adapters.NewFile{{Rel: "molten/dist/engine/tether-token-fixture.cjs", Mode: 0o600}}
	n.setFeatureHooks(&featureHooks{
		catalog: func(string) []adapters.Feature { return []adapters.Feature{moltenFeature(), token} },
		run:     script.Run,
		goos:    "darwin",
	})
	if _, err := call(t, n, "cursor.patch", `{"op":"apply"}`); err != nil {
		t.Fatal(err)
	}
	saveIdentity(t, n, fixtureIdentity, nil)
	defaultAccount(t, n)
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
	p.click("tools tab", "#tabs a", "设置")
	p.until("tools", `document.querySelector("#view h1")?.textContent === "设置"`, uiWait)
	p.click("plugins tab", ".settings-tabs button", "插件")
	p.until("switches", `document.getElementById("patch-feature-molten-login") && document.getElementById("patch-feature-token-deliver") && document.getElementById("patch-feature-state-molten-login").textContent === "关"`, uiWait)
	// A node with the 扩展能力 switch keeps it off until something was
	// ticked: the refusal is seen on the switch, then it is turned on.
	var hasSwitch bool
	p.evalInto(`!document.getElementById("patch-extension-row").hidden`, &hasSwitch)
	first := "patch-feature-molten-login"
	if hasSwitch {
		first = "patch-extension"
	}
	p.eval(`document.getElementById("patch-features").scrollIntoView({block:"center"}); document.getElementById(` + jsonString(first) + `).click()`)
	p.until("confirm", `(() => { const m = document.getElementById("confirm-message"); return !!m && m.textContent.includes("改电脑上的 Cursor 应用包") && m.textContent.includes("重签") && m.textContent.includes("正在生成的回复会中断"); })()`, uiWait)
	p.click("cancel", "dialog.confirm-dialog button", "取消")
	p.until("grant", `document.getElementById("patch-feature-grant").textContent.includes("tether devices grant") && document.getElementById("patch-feature-grant").textContent.includes("cursor.patch.feature")`, uiWait)
	if cur.restarts != 0 {
		t.Fatal("cancel restarted Cursor")
	}
	waitFor(t, uiWait, func() bool { return len(n.rem.roster.List()) == 1 })
	device := n.rem.roster.List()[0].ID
	if _, err := n.rem.roster.SetGrants(device, []capability.Action{capability.CursorPatchFeature}, nil); err != nil {
		t.Fatal(err)
	}
	if hasSwitch && p.holds(`document.getElementById("patch-extension").getAttribute("aria-checked") !== "true"`) {
		p.eval(`document.getElementById("patch-extension").click()`)
		p.until("confirm switch", `!!document.getElementById("confirm-message")`, uiWait)
		p.click("switch without restart", "dialog.confirm-dialog button", "取消")
		p.until("switch on", `document.getElementById("patch-extension").getAttribute("aria-checked") === "true" && document.getElementById("patch-feature-list").dataset.off === "false"`, uiWait)
	}
	p.eval(`document.getElementById("patch-feature-molten-login").click()`)
	p.until("confirm again", `!!document.getElementById("confirm-message")`, uiWait)
	p.click("cancel again", "dialog.confirm-dialog button", "取消")
	p.until("pending", `document.getElementById("patch-feature-state-molten-login").textContent === "已开，重启 Cursor 后生效"`, uiWait)
	if cur.restarts != 0 {
		t.Fatal("unconfirmed restart")
	}
	p.eval(`document.getElementById("patch-feature-token-deliver").click()`)
	p.until("confirm restart", `document.querySelector("dialog.confirm-dialog button.danger")?.textContent.includes("确认并重启")`, uiWait)
	p.click("confirm", "dialog.confirm-dialog button.danger", "确认并重启")
	p.until("applied", `document.getElementById("patch-feature-state-token-deliver").textContent === "已开"`, uiWait)
	if cur.restarts != 1 {
		t.Fatalf("restarts %d", cur.restarts)
	}
}
