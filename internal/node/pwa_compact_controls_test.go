//go:build uicheck

package node

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
)

func TestPWACompactHeaderControls(tester *testing.T) {
	relay, nodes := startRelayRig(tester, "desk-a", "desk-b")
	page := openRelayPage(tester)
	address := "http://" + relay.addr + "/"
	for index, node := range nodes {
		pairByLink(tester, page, address, node, index == 0)
	}
	for _, theme := range []string{"classic", "tone"} {
		page.navigate(address + "?ui=" + theme + "#/")
		page.until("paired header", `!document.getElementById('node-switch').hidden&&`+still, uiWait)
		for _, palette := range []string{"light", "dark"} {
			page.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": palette}}})
			for _, width := range []int{1280, 665, 390, 320} {
				page.desktop = width >= 665
				page.call("Emulation.setTouchEmulationEnabled", map[string]any{"enabled": !page.desktop})
				page.viewport(width, 824)
				page.eval(toneLayoutReady)
				page.until(fmt.Sprintf("%s %s %d header geometry", theme, palette, width), `(() => {
                  const node=document.getElementById('node-switch'),toggle=document.getElementById('ui-switch');
                  const device=node.getBoundingClientRect(),icon=toggle.getBoundingClientRect();
                  return device.height===32&&icon.height===32&&icon.width===32&&device.top===icon.top&&device.right+12<=icon.left&&
                    getComputedStyle(node).borderRadius===getComputedStyle(toggle).borderRadius&&toggle.textContent.trim()===''&&
                    toggle.querySelectorAll('svg[aria-hidden=true]').length===1&&toggle.getAttribute('aria-label')?.startsWith('切换到')&&
                    toggle.title.includes(toggle.getAttribute('aria-label'))&&document.documentElement.scrollWidth===innerWidth;
                })()`, uiWait)
				if width <= 390 {
					misses := page.eval(`['node-switch','ui-switch'].flatMap(id=>{
                      const element=document.getElementById(id),bounds=element.getBoundingClientRect();
                      return [[0,-21.5],[0,21.5],[-21.5,0],[21.5,0]].flatMap(([dx,dy])=>{
                        const target=document.elementFromPoint(bounds.left+bounds.width/2+dx,bounds.top+bounds.height/2+dy);
                        return element.contains(target)?[]:[{id,dx,dy,target:target?.id||target?.className||target?.tagName,bounds:bounds.toJSON()}];
                      });
                    })`)
					if string(misses) != "[]" {
						tester.Fatalf("%s %s %d header touch targets: %s", theme, palette, width, misses)
					}
				} else {
					var background string
					for _, id := range []string{"node-switch", "ui-switch"} {
						var point struct{ X, Y float64 }
						if err := json.Unmarshal(page.eval(`(() => {const bounds=document.getElementById(`+jsonString(id)+`).getBoundingClientRect();return {X:bounds.left+bounds.width/2,Y:bounds.top+bounds.height/2};})()`), &point); err != nil {
							tester.Fatal(err)
						}
						page.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": point.X, "y": point.Y})
						page.until("hover fills control "+id, `(() => {const element=document.getElementById(`+jsonString(id)+`);return element.matches(':hover')&&!element.getAnimations().length&&getComputedStyle(element).backgroundColor!=='rgba(0, 0, 0, 0)';})()`, uiWait)
						color := string(page.eval(`getComputedStyle(document.getElementById(` + jsonString(id) + `)).backgroundColor`))
						if background != "" && color != background {
							tester.Fatalf("header hover colors differ: %s vs %s", background, color)
						}
						background = color
					}
				}
				if width == 665 || width == 390 {
					page.screenshot(filepath.Join(screenshotDir(tester), fmt.Sprintf("header-%s-%s-%d.png", theme, palette, width)), width, 824)
				}
			}
		}
		page.click("open computer menu", "#node-switch", "")
		page.until("computer menu expands", `document.getElementById('node-switch').getAttribute('aria-expanded')==='true'&&!document.getElementById('node-menu').hidden`, uiWait)
		page.click("close computer menu", "#node-switch", "")
		pressKey(page, "Tab", "Tab", 9)
		page.eval(`document.getElementById('ui-switch').focus();true`)
		page.until("icon keeps keyboard focus", `document.activeElement.id==='ui-switch'&&document.activeElement.matches(':focus-visible')&&parseFloat(getComputedStyle(document.activeElement).outlineWidth)>0`, uiWait)
		page.eval(`window.__headerSwitchSentinel=true;true`)
		pressKey(page, "Enter", "Enter", 13)
		destination := "tone"
		label := "切换到经典界面"
		if theme == "tone" {
			destination = "classic"
			label = "切换到 Tone 新界面"
		}
		page.until("icon switches in place", `window.__headerSwitchSentinel===true&&document.documentElement.dataset.ui===`+jsonString(destination)+`&&document.getElementById('ui-switch').getAttribute('aria-label')===`+jsonString(label)+`&&location.hash==='#/'&&`+still, uiWait)
		page.clean("header controls " + theme)
	}
}

func TestPWACompactControls(tester *testing.T) {
	page := pairedHostsPage(tester)
	if _, err := page.n.policySet(context.Background(), Caller{}, json.RawMessage(`{"origin_fallback":"45m"}`)); err != nil {
		tester.Fatal(err)
	}
	const geometry = `(() => {
      const visible=element=>element.getClientRects().length>0;
      const controls=[...document.querySelectorAll('.settings-tabs .status-tab,.status-host-tabs .status-tab,#question-wait .host-segment,#origin-fallback .host-segment,#execution-mode .menu-select-trigger')].filter(visible);
      const groups=[...document.querySelectorAll('.settings-tabs,.status-host-tabs,#question-wait,#origin-fallback')].filter(visible);
      return controls.length>=21&&groups.length===4&&controls.every(element=>{
        const bounds=element.getBoundingClientRect(),style=getComputedStyle(element);
        const dropdown=element.matches('.menu-select-trigger');
        return bounds.height===(dropdown?26:28)&&style.fontSize===(dropdown?'12px':'13px')&&style.borderTopLeftRadius==='6px'&&element.scrollWidth<=element.clientWidth+1;
      })&&groups.every(element=>element.scrollWidth<=element.clientWidth+1)&&document.getElementById('view').scrollWidth<=document.getElementById('view').clientWidth+1;
    })()`
	for _, theme := range []string{"classic", "tone"} {
		page.navigate(page.url + "?ui=" + theme + "#/tools/runtime")
		page.until("runtime controls ready", `!!document.querySelector('#execution-mode .menu-select-trigger')&&!!document.querySelector('#question-wait .host-segment')&&`+still, uiWait)
		for _, dark := range []bool{false, true} {
			palette := "light"
			if dark {
				palette = "dark"
			}
			page.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": palette}}})
			for _, width := range []int{1280, 694, 665, 390, 320} {
				page.desktop = width > 690
				page.viewport(width, 824)
				page.eval(toneLayoutReady)
				page.until(fmt.Sprintf("%s %s %d compact geometry", theme, palette, width), geometry, uiWait)
				page.holds("settings rail matches home", `(() => {
                  const bar=document.querySelector('.settings-tabs'),style=getComputedStyle(bar),surface=getComputedStyle(bar,'::before');
                  return style.backgroundImage==='none'&&style.backgroundColor==='rgba(0, 0, 0, 0)'&&
                    surface.content==='""'&&surface.height==='34px'&&surface.borderRadius==='9px'&&
                    surface.backgroundColor!=='rgba(0, 0, 0, 0)'&&surface.pointerEvents==='none';
                })()`)
				if width == 694 || width == 665 || width == 390 {
					page.eval(`document.getElementById('view').scrollTop=0; true`)
					page.screenshot(filepath.Join(screenshotDir(tester), fmt.Sprintf("compact-%s-%s-%d.png", theme, palette, width)), width, 824)
				}
				if width <= 390 {
					for _, selector := range []string{`.settings-tabs .status-tab[aria-selected=true]`, `.status-host-tabs .status-tab[aria-selected=true]`, `#question-wait .host-segment`, `#execution-mode .menu-select-trigger`} {
						page.eval(`document.querySelector(` + jsonString(selector) + `).scrollIntoView({block:'center'}); true`)
						page.until("44px touch target "+selector, `(() => {
          const element=document.querySelector(`+jsonString(selector)+`),bounds=element.getBoundingClientRect();
          return bounds.width>=44&&[-21,21].every(offset=>element.contains(document.elementFromPoint(bounds.left+bounds.width/2,bounds.top+bounds.height/2+offset)));
        })()`, uiWait)
					}
				}
			}
		}
		page.click("open execution preview", "#execution-mode .menu-select-trigger", "")
		page.until("menu fits screen", `(() => {
      const menu=document.querySelector('#execution-mode-list');
      if(!menu?.matches(':popover-open'))return false;
      const bounds=menu.getBoundingClientRect();
      return bounds.left>=0&&bounds.right<=innerWidth&&bounds.top>=0&&bounds.bottom<=innerHeight&&menu.scrollWidth<=menu.clientWidth+1;
    })()`, uiWait)
		pressKey(page.cdpPage, "Escape", "Escape", 27)
		page.until("keyboard dismissal keeps focus", `!document.querySelector('#execution-mode-list')?.matches(':popover-open')&&document.activeElement?.matches('#execution-mode .menu-select-trigger')`, uiWait)
		page.click("change wait", "#question-wait .host-segment", "10 分钟")
		page.until("wait choice persists", `document.querySelector('#question-wait input:checked')?.value==='10m'`, uiWait)
		page.clean("compact controls " + theme)
	}
	if page.asked("execution.set") != 0 {
		tester.Fatal("styling changed execution permissions")
	}
}

func TestPWARestartActionGroup(tester *testing.T) {
	page := pairedHostsPage(tester)
	for _, theme := range []string{"classic", "tone"} {
		page.navigate(page.url + "?ui=" + theme + "#/tools/maintenance")
		page.until("restart controls ready", `document.querySelectorAll('#tools-restart .btn.danger').length===5 && `+still, uiWait)
		for _, palette := range []string{"dark", "light"} {
			page.scheme(palette)
			for _, width := range []int{390, 320, 360, 430, 540, 665, 1060} {
				page.desktop = width > 690
				page.viewport(width, 824)
				page.eval(toneLayoutReady)
				page.eval(`document.querySelector('#tools-restart').scrollIntoView({block:'center'});true`)
				if width == 390 || width == 320 || width == 665 {
					page.screenshot(filepath.Join(screenshotDir(tester), fmt.Sprintf("restart-%s-%s-%d.png", theme, palette, width)), width, 824)
				}
				page.holds(fmt.Sprintf("%s %s %d balanced restart actions", theme, palette, width), `(() => {
                  const group=document.querySelector('#tools-restart .row'),buttons=[...group.querySelectorAll('.btn')];
                  if(group.getAttribute('role')!=='group'||group.getAttribute('aria-label')!=='重启应用'||buttons.length!==5) return false;
                  const box=group.getBoundingClientRect(),narrow=box.width<=480;
                  const rows=new Map();
                  for(const button of buttons) {
                    const rect=button.getBoundingClientRect(),top=Math.round(rect.top);
                    if(rect.height!==(narrow?34:26)||rect.left<box.left-0.5||rect.right>box.right+0.5||button.scrollWidth>button.clientWidth+1) return false;
                    const range=document.createRange();range.selectNodeContents(button);
                    if(range.getBoundingClientRect().height>20) return false;
                    if(!rows.has(top)) rows.set(top,[]);
                    rows.get(top).push(rect);
                    if(innerWidth<=690 && ![-21,21].every(offset=>button.contains(document.elementFromPoint(rect.left+rect.width/2,rect.top+rect.height/2+offset)))) return false;
                  }
                  const last=buttons.at(-1),before=last.getBoundingClientRect();
                  for(const state of ['loading','success','error']) {
                    last.dataset.state=state;
                    const after=last.getBoundingClientRect(),indicator=getComputedStyle(last,'::after');
                    const visible=getComputedStyle(last.querySelector('.action-label')).opacity==='1';
                    const stable=after.width===before.width&&after.height===before.height&&after.top===before.top&&indicator.position==='absolute'&&indicator.content!=='none';
                    delete last.dataset.state;
                    if(!stable||visible!==(state!=='loading')) return false;
                  }
                  if(!narrow) return rows.size===1;
                  const lines=[...rows.values()];
                  return lines.map(line=>line.length).join(',')===(box.width<280?'2,2,1':'3,2') &&
                    lines.every((line,index)=>Math.abs(line[0].left-box.left)<1&&Math.abs(line.at(-1).right-box.right)<1&&
                      line.every(rect=>Math.abs(rect.width-line[0].width)<1)&&(!index||line[0].top-lines[index-1][0].top===44));
                })()`)
			}
		}
		page.click("preview restart", "#tools-antigravity-restart", "")
		page.until("confirm names application", `document.querySelector('.confirm-dialog[open] #confirm-message')?.textContent.includes('Antigravity')`, uiWait)
		page.click("cancel restart", ".confirm-dialog button", "取消")
		page.until("dialog closed", `!document.querySelector('.confirm-dialog')`, uiWait)
		page.noAction()
		page.clean("restart controls " + theme)
	}
}

func TestPWACompactActionButtons(tester *testing.T) {
	page := pairedHostsPage(tester)
	for _, theme := range []string{"classic", "tone"} {
		page.navigate(page.url + "?ui=" + theme + "#/tools/runtime")
		page.until("patch controls ready", `!!document.querySelector('#execution-mode .menu-select-trigger')&&!!document.querySelector('.patch-alert:not([hidden]) [data-patch-apply]')&&`+still, uiWait)
		page.eval(toneLayoutReady)
		page.click("expand patch details", ".patch-alert summary", "")
		page.until("patch actions visible", `document.querySelector('.patch-alert[open] [data-patch-apply]')?.checkVisibility()`, uiWait)
		page.eval(`(() => {
      const fixture=document.createElement('div');fixture.id='action-button-fixture';fixture.className='row';
      for(const [name,variant,state] of [['primary','primary',''],['danger','danger',''],['small','small',''],['loading','','loading'],['error','','error'],['success','','success'],['disabled','primary','']]) {
        const button=document.createElement('button');button.className='btn '+variant;button.type='button';button.textContent=name;button.id='action-'+name;
        if(state)button.dataset.state=state;
        button.disabled=name==='disabled';fixture.append(button);
      }
      document.getElementById('view').append(fixture);return true;
    })()`)
		for _, palette := range []string{"light", "dark"} {
			page.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": palette}}})
			for _, width := range []int{1280, 694, 390, 320} {
				page.desktop = width > 690
				page.viewport(width, 824)
				page.eval(toneLayoutReady)
				page.until(fmt.Sprintf("%s %s %d action button geometry", theme, palette, width), `(() => {
          const buttons=[...document.querySelectorAll('.patch-alert .btn,#action-button-fixture .btn')];
          return buttons.length===9&&buttons.every(button=>{
            const bounds=button.getBoundingClientRect(),style=getComputedStyle(button);
            return bounds.height===26&&bounds.width>=44&&style.fontSize==='12px'&&style.borderTopLeftRadius==='6px'&&button.scrollWidth<=button.clientWidth+1;
          })&&document.getElementById('view').scrollWidth<=document.getElementById('view').clientWidth+1;
        })()`, uiWait)
				page.until("action variants remain distinct", `(() => {
          const color=name=>getComputedStyle(document.getElementById('action-'+name)).backgroundColor;
          return color('primary')!==color('small')&&color('danger')!==color('small')&&color('disabled')!==color('primary')&&color('error')===color('danger')&&
            getComputedStyle(document.getElementById('action-loading'),'::after').animationName==='refresh-turn'&&getComputedStyle(document.getElementById('action-success'),'::after').content.includes('✓');
        })()`, uiWait)
				page.eval(`document.querySelector('.patch-alert').scrollIntoView({block:'center'}); true`)
				if width <= 390 {
					for _, selector := range []string{`.patch-alert [data-patch-apply]`, `#action-primary`, `#action-small`} {
						page.eval(`document.querySelector(` + jsonString(selector) + `).scrollIntoView({block:'center'}); true`)
						page.until("44px action touch target "+selector, `(() => {
              const button=document.querySelector(`+jsonString(selector)+`),bounds=button.getBoundingClientRect();
              return [-21,21].every(offset=>button.contains(document.elementFromPoint(bounds.left+bounds.width/2,bounds.top+bounds.height/2+offset)));
            })()`, uiWait)
					}
				}
				if width == 694 || width == 390 {
					page.eval(`document.querySelector('.patch-alert').scrollIntoView({block:'center'}); true`)
					page.screenshot(filepath.Join(screenshotDir(tester), fmt.Sprintf("action-buttons-%s-%s-%d.png", theme, palette, width)), width, 824)
				}
			}
		}
		pressKey(page.cdpPage, "Tab", "Tab", 9)
		page.eval(`document.querySelector('.patch-alert [data-patch-apply]').focus(); true`)
		page.until("keyboard focus stays subtle", `document.activeElement.matches('[data-patch-apply]:focus-visible')&&getComputedStyle(document.activeElement).outlineWidth==='1px'`, uiWait)
		page.clean("compact action buttons " + theme)
	}
	if page.asked("cursor.patch") != 0 {
		tester.Fatal("styling applied a real patch")
	}
}
