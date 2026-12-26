//go:build uicheck

package node

import (
	"fmt"
	"path/filepath"
	"testing"
)

func TestPWABooleanSwitches(tester *testing.T) {
	page := pairedHostsPage(tester)
	for _, theme := range []string{"classic", "tone"} {
		page.navigate(page.url + "?ui=" + theme + "#/tools/accounts")
		page.until("account switches ready", `document.querySelectorAll('#account-section input[role=switch]').length===2&&`+still, uiWait)
		page.holds("account defaults stay off", `!document.getElementById('login-restart').checked&&!document.getElementById('login-cli').checked`)
		for _, palette := range []string{"light", "dark"} {
			page.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": palette}}})
			for _, width := range []int{1280, 694, 390, 320} {
				page.desktop = width > 690
				page.viewport(width, 824)
				page.eval(toneLayoutReady)
				page.until(fmt.Sprintf("%s %s %d switch geometry", theme, palette, width), `(() => {
          const inputs=[...document.querySelectorAll('#account-section input[role=switch]')];
          return inputs.length===2&&inputs.every(input=>{
            const track=input.nextElementSibling,thumb=track.querySelector('.switch-thumb');
            const hit=input.getBoundingClientRect(),rail=track.getBoundingClientRect(),knob=thumb.getBoundingClientRect();
            return hit.width===44&&hit.height===44&&rail.width===32&&rail.height===20&&knob.width===16&&knob.height===16&&
              input.labels.length===1&&input.labels[0].querySelector('.switch-label').textContent.length>0;
          })&&document.getElementById('view').scrollWidth<=document.getElementById('view').clientWidth+1;
        })()`, uiWait)
				page.eval(`document.getElementById('login-restart').scrollIntoView({block:'center'}); true`)
				page.holds("switch hit area includes its edges", `(() => {
          const input=document.getElementById('login-restart'),bounds=input.getBoundingClientRect();
          return [[1,22],[43,22],[22,1],[22,43]].every(([dx,dy])=>document.elementFromPoint(bounds.left+dx,bounds.top+dy)===input);
        })()`)
				if width == 694 || width == 390 {
					page.screenshot(filepath.Join(screenshotDir(tester), fmt.Sprintf("switches-%s-%s-%d.png", theme, palette, width)), width, 824)
				}
			}
		}
		page.eval(`window.__switchChanges=0;document.getElementById('login-restart').addEventListener('change',()=>window.__switchChanges++);true`)
		page.click("toggle by label", `label[for=login-restart] .switch-label`, "")
		page.until("label toggles once", `document.getElementById('login-restart').checked&&window.__switchChanges===1`, uiWait)
		page.eval(`document.getElementById('login-restart').focus();true`)
		pressKey(page.cdpPage, " ", "Space", 32)
		page.until("Space toggles once", `!document.getElementById('login-restart').checked&&window.__switchChanges===2`, uiWait)
		page.holds("keyboard focus stays subtle and visible", `(() => {
          const input=document.getElementById('login-restart');
          return input.matches(':focus-visible')&&getComputedStyle(input.nextElementSibling).outlineWidth==='1px';
        })()`)
		page.eval(`document.getElementById('login-restart').disabled=true;true`)
		page.click("disabled label", `label[for=login-restart] .switch-label`, "")
		page.holds("disabled switch does not change", `!document.getElementById('login-restart').checked&&window.__switchChanges===2`)
		page.eval(`document.getElementById('login-restart').disabled=false;true`)
		page.touchScreen()
		page.tapOn("#login-restart")
		page.until("touch toggles once", `document.getElementById('login-restart').checked&&window.__switchChanges===3`, uiWait)
		page.click("switch UI without remounting", "#ui-switch", "")
		page.until("UI switch preserves checked state", `document.getElementById('login-restart').checked&&window.__switchChanges===3&&getComputedStyle(document.querySelector('#account-section .switch-track')).width==='32px'`, uiWait)
		page.eval(`location.hash='#/tools/device';true`)
		page.until("push switches ready", `document.querySelectorAll('.push-checks input[role=switch]').length===4&&`+still, uiWait)
		page.click("disable completed notifications", `label[for=push-done] .switch-label`, "")
		page.until("push preference persisted", `!document.getElementById('push-done').checked&&JSON.parse(localStorage.getItem('tether.push.mute')).includes('done')`, uiWait)
		page.navigate(page.url + "?ui=" + theme + "#/tools/device")
		page.until("push preference restored", `document.getElementById('push-done')?.checked===false&&document.querySelectorAll('.push-checks input:checked').length===3`, uiWait)
		page.click("restore completed notifications", `label[for=push-done] .switch-label`, "")
		page.until("push preference restored on disk", `JSON.parse(localStorage.getItem('tether.push.mute')).length===0`, uiWait)
		page.clean("boolean switches " + theme)
	}
	for _, action := range []string{"account.switch", "account.paste", "cursor.patch", "execution.set"} {
		if page.asked(action) != 0 {
			tester.Fatalf("styling unexpectedly invoked %s", action)
		}
	}
}
