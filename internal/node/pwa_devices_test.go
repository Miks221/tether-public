//go:build uicheck

package node

import (
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/identity"
)

// TestPWADevicesTab: the settings page's 设备 tab shows the signed-update
// arrow and the problem popover, revokes another device after two
// confirmations, and unpairs this browser the same way. The bottom bar has
// no 设备 tab, and #/devices opens this one.
func TestPWADevicesTab(t *testing.T) {
	exe := findBrowser(t)
	n, _ := startBridgeNodeLogs(t)
	n.SetCursor(&fakeCursor{running: true, pid: 4242})
	n.version = "abcdef0123"
	n.exit = func(int) {}
	bin := filepath.Join(t.TempDir(), "tether")
	if err := os.WriteFile(bin, []byte("not-the-test-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	n.upd.mu.Lock()
	n.upd.exe = bin
	n.upd.state = "failed"
	n.upd.lastError = "network"
	n.upd.available = true
	n.upd.latest = "0.9.0"
	n.upd.latestSerial = 9
	n.upd.mu.Unlock()

	other, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := n.rem.roster.AddStored("side-device", other.Public(), capability.DefaultSet(), capability.KeyExportable, time.Now()); err != nil {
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
	p.until("list", `location.hash === "#/" && document.getElementById("view")?.dataset.page === "list"`, uiWait)

	p.until("no 设备 in the bar", `![...document.querySelectorAll("#tabs a")].some((a) => a.textContent.trim() === "设备")`, uiWait)
	p.click("tools tab", "#tabs a", "设置")
	p.until("settings tabs", `document.querySelector("#view h1")?.textContent === "设置" && [...document.querySelectorAll(".settings-tabs [role=tab]")].map((b) => b.textContent).join() === "本机,电脑,设备,账号,插件,维护" && document.getElementById("tools-group-devices").hidden && !document.body.textContent.includes("忘记这台电脑")`, uiWait)
	checkLayout(t, p, 390, 320)
	p.screenshot(filepath.Join(screenshotDir(t), "settings-390.png"), 390, 844)

	p.click("devices tab", ".settings-tabs button", "设备")
	p.until("devices row", `location.hash === "#/tools/devices" && !document.getElementById("tools-group-devices").hidden && document.getElementById("tools-group-device").hidden && document.querySelector(".device-version")?.textContent === "abcdef0" && document.querySelector('button[aria-label="更新"]') && document.querySelector(".device-problem")?.textContent === "2 个问题" && document.querySelector("button[data-bang]")?.textContent.trim() === "去处理" && [...document.querySelectorAll("button")].some((b) => b.textContent.trim() === "重置本机")`, uiWait)
	checkCompactDeviceUpdate(t, p, srv.URL)

	p.click("update", "button", "更新")
	p.until("update confirm", `document.getElementById("confirm-title")?.textContent === "更新？"`, uiWait)
	p.click("cancel update", "dialog button", "取消")
	p.until("update dialog gone", `!document.getElementById("confirm-title")`, uiWait)

	p.click("problems", "button[data-bang]", "去处理")
	p.until("popover", `document.querySelector(".device-pop")?.textContent.includes("还没打补丁") && document.querySelector(".device-pop")?.textContent.includes("更新失败")`, uiWait)
	p.screenshot(filepath.Join(screenshotDir(t), "devices-390.png"), 390, 844)
	p.click("close problems", "button[data-bang]", "去处理")
	p.until("popover gone", `!document.querySelector(".device-pop")`, uiWait)
	p.eval(`(location.hash = "#/", true)`)
	p.until("back on the list", `document.getElementById("view")?.dataset.page === "list"`, uiWait)
	p.eval(`(location.hash = "#/devices", true)`)
	p.until("#/devices opens the tab", `document.querySelector("#view h1")?.textContent === "设置" && !document.getElementById("tools-group-devices").hidden && document.querySelector('#tabs a[data-tab="tools"]')?.getAttribute("aria-current") === "page" && !!document.querySelector("button[data-bang]")`, uiWait)

	p.click("expand", "button", "展开")
	p.until("device list", `document.body.textContent.includes("side-device") && document.body.textContent.includes("本机") && document.querySelector('#view [role="switch"]')?.getAttribute("aria-checked") === "false" && [...document.querySelectorAll("button")].some((b) => b.textContent.trim() === "撤销")`, uiWait)
	p.until("same action column", `(() => {
	  const button = document.querySelector(".device-one > button").getBoundingClientRect();
	  const self = document.querySelector(".device-one > .device-self").getBoundingClientRect();
	  return Math.abs((button.left+button.right) - (self.left+self.right)) < 2;
	})()`, uiWait)
	p.click("revoke", "button", "撤销")
	p.until("revoke armed", `[...document.querySelectorAll("button")].some((b) => b.textContent.trim() === "确定？")`, uiWait)
	p.click("revoke again", "button", "确定？")
	p.until("revoke confirm", `document.getElementById("confirm-title")?.textContent === "撤销设备？"`, uiWait)
	p.click("confirm revoke", "dialog button", "确认撤销设备")
	p.until("side device gone", `!document.body.textContent.includes("side-device") && document.body.textContent.includes("本机")`, uiWait)
	if got := n.rem.roster.Get(other.ID()); got != nil {
		t.Fatalf("side device still enrolled: %+v", got)
	}

	p.click("unpair", "button", "取消配对")
	p.until("unpair armed", `[...document.querySelectorAll("button")].some((b) => b.textContent.trim() === "确定？")`, uiWait)
	p.click("unpair again", "button", "确定？")
	p.until("unpair confirm", `document.getElementById("confirm-title")?.textContent === "取消配对？"`, uiWait)
	p.click("confirm unpair", "dialog button", "确认取消配对")
	p.until("computer forgotten", `document.querySelector("#view h1")?.textContent === "配对这台设备"`, uiWait)
	if devs := n.rem.roster.List(); len(devs) != 0 {
		t.Fatalf("devices left after unpair: %d", len(devs))
	}
	p.clean("devices")
}

func checkCompactDeviceUpdate(tester *testing.T, page *cdpPage, baseURL string) {
	tester.Helper()
	for _, theme := range []string{"classic", "tone"} {
		page.navigate(baseURL + "/?ui=" + theme + "#/tools/devices")
		page.until("device update available", `!!document.querySelector('.device-row > .device-update')&&`+still, uiWait)
		for _, palette := range []string{"light", "dark"} {
			page.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": palette}}})
			for _, width := range []int{1060, 694, 390, 320} {
				page.desktop = width > 690
				page.call("Emulation.setTouchEmulationEnabled", map[string]any{"enabled": width <= 390})
				page.viewport(width, 824)
				page.eval(toneLayoutReady)
				page.eval(`document.querySelector('.device-update').scrollIntoView({block:'center'}); true`)
				page.until(fmt.Sprintf("%s %s %d compact update", theme, palette, width), `(() => {
          const button=document.querySelector('.device-update'),bounds=button.getBoundingClientRect(),style=getComputedStyle(button);
          const icon=button.querySelector('.ui-icon').getBoundingClientRect(),issue=document.querySelector('.device-bang').getBoundingClientRect();
          return bounds.width===26&&bounds.height===26&&style.borderTopLeftRadius==='6px'&&icon.width===16&&icon.height===16&&
            (innerWidth<694||Math.abs(bounds.top+bounds.height/2-issue.top-issue.height/2)<1)&&
            document.getElementById('view').scrollWidth<=document.getElementById('view').clientWidth+1;
        })()`, uiWait)
				if width <= 390 {
					page.until("44px square update touch target", `(() => {
            const button=document.querySelector('.device-update'),bounds=button.getBoundingClientRect();
            return [-21,21].every(horizontal=>[-21,21].every(vertical=>
              button.contains(document.elementFromPoint(bounds.left+bounds.width/2+horizontal,bounds.top+bounds.height/2+vertical))));
          })()`, uiWait)
				}
				if width == 694 || width == 390 {
					page.screenshot(filepath.Join(screenshotDir(tester), fmt.Sprintf("device-update-%s-%s-%d.png", theme, palette, width)), width, 824)
				}
			}
		}
		page.clean("compact device update " + theme)
	}
	page.desktop = false
	page.viewport(390, 844)
	page.navigate(baseURL + "/?ui=classic#/tools/devices")
	page.until("device controls restored", `!!document.querySelector('.device-update')&&`+still, uiWait)
}
