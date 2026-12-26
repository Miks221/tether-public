//go:build uicheck

package node

import (
	"fmt"
	"path/filepath"
	"testing"
)

func TestPWAAppearance(tester *testing.T) {
	page := connPage(tester)
	choose := func(value, label string) {
		tester.Helper()
		page.click("open appearance", "#appearance .menu-select-trigger", "")
		page.until("appearance menu positioned", `(() => {
          const menu = document.getElementById("appearance-list");
          const bounds = menu.getBoundingClientRect();
          return menu.matches(":popover-open") && menu.querySelectorAll(".menu-select-option").length === 3 && bounds.left >= 0 && bounds.right <= innerWidth && menu.getAnimations().every(animation => animation.playState !== "running");
        })()`, uiWait)
		page.click("choose "+label, "#appearance .menu-select-option", label)
		page.until("appearance saved", `document.documentElement.dataset.appearance === `+jsonString(value)+` && localStorage.getItem("tether.ui.appearance") === `+jsonString(value)+` && document.getElementById("appearance").value === `+jsonString(value), uiWait)
		page.until("appearance menu closed", `!document.getElementById("appearance-list").matches(":popover-open")`, uiWait)
	}
	check := func(mode, scheme string) {
		tester.Helper()
		background, chrome := "rgb(252, 252, 252)", "#F3F3F3"
		if scheme == "dark" {
			background, chrome = "rgb(24, 24, 24)", "#141414"
		}
		if mode == "tone" {
			background, chrome = "rgb(247, 247, 245)", "#f7f7f5"
			if scheme == "dark" {
				background, chrome = "rgb(17, 17, 16)", "#111110"
			}
		}
		page.until(mode+" "+scheme+" palette", `document.documentElement.dataset.colorScheme === `+jsonString(scheme)+` && getComputedStyle(document.documentElement).colorScheme === `+jsonString(scheme)+` && getComputedStyle(document.body).backgroundColor === `+jsonString(background)+` && document.querySelector('meta[name="theme-color"]').content === `+jsonString(chrome), uiWait)
	}
	for _, mode := range []string{"classic", "tone"} {
		page.desktop = true
		page.viewport(1060, 824)
		page.scheme("light")
		page.navigate(page.url + "?ui=" + mode + "#/tools/device")
		page.until("appearance control ready", `!!document.querySelector("#appearance .menu-select-trigger") && `+connIs("online")+` && `+still, uiWait)
		page.eval(`(window.__appearanceView = document.getElementById("view"), window.__appearanceSockets = window.__uiNet.sockets, true)`)
		choose("dark", "深色")
		check(mode, "dark")
		page.scheme("dark")
		choose("light", "浅色")
		check(mode, "light")
		choose("system", "跟随系统")
		check(mode, "dark")
		page.scheme("light")
		check(mode, "light")
		page.holds("appearance does not reload or reconnect", `document.getElementById("view") === window.__appearanceView && window.__uiNet.sockets === window.__appearanceSockets`)
		for _, scheme := range []string{"dark", "light"} {
			label := "深色"
			if scheme == "light" {
				label = "浅色"
			}
			choose(scheme, label)
			check(mode, scheme)
			for _, width := range []int{1060, 320} {
				page.desktop = width > 690
				page.viewport(width, 824)
				page.eval(toneLayoutReady)
				page.until("compact appearance control", `(() => {
                  const control = document.querySelector("#appearance .menu-select-trigger");
                  const bounds = control.getBoundingClientRect();
                  const style = getComputedStyle(control);
                  return bounds.width >= 44 && bounds.width < 160 && bounds.height === 26 && style.fontSize === "12px" && control.scrollWidth <= control.clientWidth + 1 && document.getElementById("view").scrollWidth <= document.getElementById("view").clientWidth + 1;
                })()`, uiWait)
				page.screenshot(filepath.Join(screenshotDir(tester), fmt.Sprintf("appearance-%s-%s-%d.png", mode, scheme, width)), width, 824)
			}
		}
		page.desktop = true
		page.viewport(1060, 824)
		choose("dark", "深色")
		page.navigate(page.url + "?ui=" + mode + "#/tools/device")
		page.until("saved appearance restored", `document.getElementById("appearance")?.value === "dark"`, uiWait)
		check(mode, "dark")
		page.eval(`(window.dispatchEvent(new StorageEvent("storage", { key:"tether.ui.appearance", newValue:"light", storageArea:localStorage })), true)`)
		page.until("other tab updates selector", `document.getElementById("appearance").value === "light" && document.querySelector("#appearance .menu-select-value").textContent === "浅色"`, uiWait)
		check(mode, "light")
		page.eval(`(window.dispatchEvent(new StorageEvent("storage", { key:null, newValue:null, storageArea:localStorage })), true)`)
		page.until("cleared preference follows system", `document.getElementById("appearance").value === "system"`, uiWait)
		choose("dark", "深色")
		page.open("#/c/" + uiConv)
		page.settled()
		page.fill("unsent draft", "#msg", "synthetic appearance draft")
		page.eval(`(window.__appearanceComposer = document.getElementById("msg"), window.__appearanceSockets = window.__uiNet.sockets, true)`)
		page.click("switch UI without resetting appearance", "#ui-switch", "")
		other := "tone"
		if mode == "tone" {
			other = "classic"
		}
		page.until("UI switched", `document.documentElement.dataset.ui === `+jsonString(other), uiWait)
		check(other, "dark")
		page.holds("draft and connection preserved", `document.getElementById("msg") === window.__appearanceComposer && document.getElementById("msg").value === "synthetic appearance draft" && window.__uiNet.sockets === window.__appearanceSockets`)
		page.clean("appearance " + mode)
	}
}
