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
		page.click("choose "+label, `#appearance label[title="`+label+`"]`, "")
		page.until("appearance saved", `document.documentElement.dataset.appearance === `+jsonString(value)+` && localStorage.getItem("tether.ui.appearance") === `+jsonString(value)+` && document.querySelector("#appearance input:checked")?.value === `+jsonString(value), uiWait)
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
		page.until("appearance control ready", `document.querySelectorAll("#appearance input[type=radio]").length===3 && !document.querySelector("#appearance .menu-select-trigger") && `+connIs("online")+` && `+still, uiWait)
		page.eval(`(window.__appearanceView = document.getElementById("view"), window.__appearanceSockets = window.__uiNet.sockets, true)`)
		choose("dark", "夜间")
		check(mode, "dark")
		page.scheme("dark")
		choose("light", "日间")
		check(mode, "light")
		choose("system", "自动（跟随系统）")
		check(mode, "dark")
		page.scheme("light")
		check(mode, "light")
		page.holds("appearance does not reload or reconnect", `document.getElementById("view") === window.__appearanceView && window.__uiNet.sockets === window.__appearanceSockets`)
		for _, scheme := range []string{"dark", "light"} {
			label := "夜间"
			if scheme == "light" {
				label = "日间"
			}
			choose(scheme, label)
			check(mode, scheme)
			for _, width := range []int{1060, 665, 390, 320} {
				page.desktop = width > 690
				page.viewport(width, 824)
				page.eval(toneLayoutReady)
				page.until("compact appearance control", `(() => {
                  const control = document.querySelector("#appearance"), options = [...control.querySelectorAll("label")];
                  const bounds = control.getBoundingClientRect(), view = document.getElementById("view");
                  return bounds.width < 160 && view.scrollWidth <= view.clientWidth + 1 && options.length === 3 && options.every((option, index) => {
                    const rect = option.getBoundingClientRect(), radio = option.querySelector("input");
                    return rect.top === options[0].getBoundingClientRect().top && rect.height === 28 &&
                      radio.getAttribute("aria-label") === option.title && !option.textContent.trim() &&
                      !!option.querySelector(".icon-" + ["monitor","sun","moon"][index]) &&
                      (innerWidth > 690 || (rect.width >= 44 && [-21,21].every(offset =>
                        option.contains(document.elementFromPoint(rect.left + rect.width/2, rect.top + rect.height/2 + offset)))));
                  });
                })()`, uiWait)
				page.screenshot(filepath.Join(screenshotDir(tester), fmt.Sprintf("appearance-%s-%s-%d.png", mode, scheme, width)), width, 824)
			}
		}
		page.desktop = true
		page.viewport(1060, 824)
		choose("dark", "夜间")
		page.navigate(page.url + "?ui=" + mode + "#/tools/device")
		page.until("saved appearance restored", `document.querySelector("#appearance input:checked")?.value === "dark"`, uiWait)
		check(mode, "dark")
		page.eval(`(window.dispatchEvent(new StorageEvent("storage", { key:"tether.ui.appearance", newValue:"light", storageArea:localStorage })), true)`)
		page.until("other tab updates selector", `document.querySelector("#appearance input:checked")?.value === "light"`, uiWait)
		check(mode, "light")
		page.eval(`(window.dispatchEvent(new StorageEvent("storage", { key:null, newValue:null, storageArea:localStorage })), true)`)
		page.until("cleared preference follows system", `document.querySelector("#appearance input:checked")?.value === "system"`, uiWait)
		choose("dark", "夜间")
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
