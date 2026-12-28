//go:build uicheck

package node

import (
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestPWAHostRailHeight(tester *testing.T) {
	page := pairedHostsPage(tester)
	for _, theme := range []string{"classic", "tone"} {
		page.navigate(page.url + "?ui=" + theme + "#/")
		page.until("host rail ready", `!!document.querySelector('#list-hosts input:checked')`, uiWait)
		for _, touch := range []bool{false, true} {
			page.call("Emulation.setTouchEmulationEnabled", map[string]any{"enabled": touch, "maxTouchPoints": 5})
			page.desktop = !touch
			for _, palette := range []string{"light", "dark"} {
				page.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": palette}}})
				for _, width := range []int{320, 390, 690, 694, 1060} {
					page.viewport(width, 824)
					page.eval(toneLayoutReady)
					page.holds(fmt.Sprintf("%s %s touch=%t %d compact visible rail", theme, palette, touch, width), `(() => {
                      const rail=document.querySelector('#list-hosts'),shell=rail.parentElement;
                      const tab=rail.querySelector('input:checked').parentElement,bounds=tab.getBoundingClientRect();
                      const surface=getComputedStyle(shell,'::before'),style=getComputedStyle(rail);
                      const target=bounds.top+bounds.height/2,container=shell.getBoundingClientRect();
                      return style.backgroundColor==='rgba(0, 0, 0, 0)'&&style.backgroundImage==='none'&&
                        surface.content==='""'&&surface.height==='34px'&&surface.borderTopLeftRadius==='9px'&&
                        surface.backgroundColor!=='rgba(0, 0, 0, 0)'&&surface.pointerEvents==='none'&&
                        Math.abs(container.top+parseFloat(surface.top)-target)<.1&&
                        surface.transform==='matrix(1, 0, 0, 1, 0, -17)'&&
                        bounds.height===28&&getComputedStyle(tab).fontSize==='13px'&&rail.getBoundingClientRect().height===44;
                    })()`)
					if touch {
						page.holds("transparent padding retains touch target", `(() => {
                          const tab=document.querySelector('#list-hosts input:checked').parentElement,bounds=tab.getBoundingClientRect();
                          return [-21,21].every(offset=>tab.contains(document.elementFromPoint(bounds.left+bounds.width/2,bounds.top+bounds.height/2+offset)));
                        })()`)
					}
					if width == 694 || width == 390 {
						page.screenshot(filepath.Join(screenshotDir(tester), fmt.Sprintf("rail-height-%s-%s-touch-%t-%d.png", theme, palette, touch, width)), width, 824)
					}
				}
			}
		}
	}
	page.noAction()
	page.clean("host rail visual height")
}

func TestPWAHostTabsFixedWidth(tester *testing.T) {
	page := pairedHostsPage(tester)
	page.touchScreen()
	for _, theme := range []string{"classic", "tone"} {
		page.navigate(page.url + "?ui=" + theme + "#/")
		page.until("host tabs ready", `document.querySelectorAll('#list-hosts .host-segment').length===7`, uiWait)
		for _, palette := range []string{"light", "dark"} {
			page.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": palette}}})
			for _, width := range []int{320, 390, 694, 1060} {
				page.viewport(width, 824)
				page.eval(toneLayoutReady)
				page.pickHost("active")
				page.eval(`(() => {
                  window.__hostRail=document.querySelector('#list-hosts');
                  window.__hostBounds=[...window.__hostRail.children].filter(element=>element.matches('.host-segment')).map(element=>({width:element.getBoundingClientRect().width,left:element.offsetLeft}));
                  window.__hostTools=['#list-hosts','.list-hosts-shell','#recent-window','.refresh-list'].map(selector=>{
                    const bounds=document.querySelector(selector).getBoundingClientRect();return {left:bounds.left,width:bounds.width};
                  });return true;
                })()`)
				for _, host := range []string{"cursor", "codex", "kiro", "dsh", "antigravity", "claude", "active"} {
					page.eval(`(() => {const tab=document.querySelector('#list-hosts [data-host="` + host + `"]');tab.parentElement.scrollLeft=tab.offsetLeft-36;return true;})()`)
					page.eval(toneLayoutReady)
					page.pickHost(host)
					page.eval(toneLayoutReady)
					page.holds(fmt.Sprintf("%s %s %d %s fixed rail", theme, palette, width, host), `(() => {
                      const rail=document.querySelector('#list-hosts');
                      const stable=[...rail.querySelectorAll('.host-segment')].every((element,index)=>{
                        const bounds=element.getBoundingClientRect(),before=window.__hostBounds[index];
                        const label=element.querySelector('input + span'),range=document.createRange();range.selectNodeContents(label);
                        const ink=range.getBoundingClientRect();
                        return Math.abs(bounds.width-before.width)<.1&&element.offsetLeft===before.left&&
                          ink.left>=bounds.left+4&&ink.right<=bounds.right-4&&label.scrollWidth<=label.clientWidth;
                      });
                      const tools=['#list-hosts','.list-hosts-shell','#recent-window','.refresh-list'].every((selector,index)=>{
                        const bounds=document.querySelector(selector).getBoundingClientRect(),before=window.__hostTools[index];
                        return Math.abs(bounds.width-before.width)<.1&&Math.abs(bounds.left-before.left)<.1;
                      });
                      const active=rail.querySelector('input:checked').value==='active',hours=document.querySelector('#recent-window');
                      return rail===window.__hostRail&&stable&&tools&&hours.disabled===!active&&
                        getComputedStyle(hours).visibility===(active?'visible':'hidden')&&
                        document.documentElement.scrollWidth<=innerWidth;
                    })()`)
				}
				if width == 390 || width == 694 {
					page.screenshot(filepath.Join(screenshotDir(tester), fmt.Sprintf("fixed-tabs-%s-%s-%d.png", theme, palette, width)), width, 824)
				}
			}
		}
	}
	page.noAction()
	page.clean("fixed host tabs")
}

func TestPWAHostListSwitchMotion(tester *testing.T) {
	page := pairedHostsPage(tester)
	for _, theme := range []string{"classic", "tone"} {
		page.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-reduced-motion", "value": "no-preference"}}})
		page.navigate(page.url + "?ui=" + theme + "#/")
		page.pickHost("cursor")
		page.until("motion enabled", `document.documentElement.dataset.motion==='full'`, uiWait)
		page.until("header settled", `document.querySelector('.list-head').getAnimations().length===0`, uiWait)
		page.holds("quick changes animate only the latest list", `(() => {
              const rail=document.querySelector('#list-hosts'),head=rail.closest('.list-head');
              const results=[];
              for(const [host,direction] of [['codex','forward'],['kiro','forward'],['cursor','back']]) {
                rail.querySelector('[data-host="'+host+'"] input').click();
                const list=document.querySelector('#conv-list');
                const animations=list.getAnimations().filter(animation=>animation.animationName==='list-switch-enter');
                const animation=animations[0],frames=animation?.effect.getKeyframes();
                results.push(list.dataset.direction===direction&&animations.length===1&&
                  animation.effect.getTiming().duration>=200&&animation.effect.getTiming().duration<=300&&Number(frames[0].opacity)>=.5&&
                  new DOMMatrix(frames[0].transform).m41*(direction==='forward'?1:-1)>=12&&
                  rail.querySelectorAll('.selection-glide').length===1&&
                  head===document.querySelector('.list-head')&&head.getAnimations().length===0&&
                  document.querySelectorAll('#conv-list').length===1);
              }
              return results.every(Boolean);
            })()`)
		page.until("switch animation cleaned up", `!document.querySelector('#conv-list.motion-list-switch,#conv-list[data-direction]')`, uiWait)
		page.eval(`document.querySelector('#list-hosts [data-host="codex"] input').click();true`)
		page.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-reduced-motion", "value": "reduce"}}})
		page.until("system preference clears current motion", `document.documentElement.dataset.motion==='reduce'&&!document.querySelector('.motion-list-switch,#conv-list[data-direction]')`, uiWait)
		page.holds("reduced motion switches directly", `(() => {
              document.querySelector('#list-hosts [data-host="cursor"] input').click();
              const list=document.querySelector('#conv-list');
              return !list.classList.contains('motion-list-switch')&&!list.dataset.direction&&list.getAnimations().length===0&&
                getComputedStyle(list).transform==='none'&&getComputedStyle(list).opacity==='1';
            })()`)
	}
	page.noAction()
	page.clean("host list switch motion")
}

func TestPWAHostDragAndFoldMotion(tester *testing.T) {
	page := navPage(tester)
	for _, theme := range []string{"classic", "tone"} {
		page.navigate(page.url + "?ui=" + theme + "#/")
		page.until("theme connected", `document.getElementById("status").dataset.state==="online" && document.documentElement.dataset.ui===`+jsonString(theme), uiWait)
		page.eval(toneLayoutReady)
		if !page.cdpPage.holds(listHostOn("kiro")) {
			page.pickHost("kiro")
		}
		page.until("cache peer", `document.querySelectorAll("#conv-list a.conv").length===2`, uiWait)
		page.pickHost("codex")
		page.until("host ready", `document.querySelectorAll("#conv-list a.conv").length===14&&!document.querySelector(".motion-list-switch,.selection-glide")`, uiWait)
		finger := page.down(295, 232)
		finger.to(130, 232, 300*time.Millisecond, 10)
		page.until("adjacent list tracks a held swipe", `(() => {
			const list=document.querySelector("#conv-list"), peer=document.querySelector(".list-track[inert] .list-peer");
			if (!peer || peer.querySelectorAll("a.conv").length!==2) return false;
			const left=list.getBoundingClientRect(), right=peer.getBoundingClientRect();
			const pill=document.querySelector("#list-hosts .selection-glide");
			return pill && new DOMMatrix(getComputedStyle(pill).transform).m41>10 &&
			  left.left < -80 && right.left < innerWidth && Math.abs(right.left-left.right-12)<2 &&
			  Math.abs(left.top-right.top)<2 && document.querySelectorAll("#conv-list").length===1;
		})()`, uiWait)
		if os.Getenv("TETHER_UICHECK_OUT") != "" {
			page.screenshot(filepath.Join(screenshotDir(tester), "host-drag-"+theme+".png"), 375, 667)
		}
		finger.cancel(350 * time.Millisecond)
		page.until("cancel returns to one list", listHostOn("codex")+` && !document.querySelector(".list-track") && getComputedStyle(document.querySelector("#conv-list")).transform==="none"`, uiWait)
		page.holds("folder closes and can reverse from the current height", `(() => {
			const toggle=document.querySelector("#conv-list .workspace-toggle");
			toggle.click();
			const box=document.querySelector(".workspace-motion");
			if (!box?.inert) return false;
			const animation=box.getAnimations()[0];
			animation.pause();
			animation.currentTime=animation.effect.getTiming().duration*.35;
			const height=box.getBoundingClientRect().height;
			toggle.click();
			const next=document.querySelector(".workspace-motion");
			return height>0 && next && !next.inert && Math.abs(next.getBoundingClientRect().height-height)<2;
		})()`)
		page.until("folder cleans up", `!document.querySelector(".workspace-motion") && document.querySelectorAll("#conv-list > li[data-conversation]:not([hidden])").length===14`, uiWait)
		page.eval(`(document.querySelector("#view").scrollTop=230,true)`)
		finger = page.down(295, 270)
		finger.to(120, 270, 250*time.Millisecond, 9)
		page.until("short peer starts at the top after scrolling", `(() => {
			const view=document.querySelector("#view"), peer=document.querySelector(".list-track .list-peer");
			return view.scrollTop>100 && peer && Math.abs(peer.getBoundingClientRect().top-view.getBoundingClientRect().top-document.querySelector("#conv-list").offsetTop)<2;
		})()`, uiWait)
		finger.up(270 * time.Millisecond)
		page.until("release commits only the selected host", listHostOn("kiro")+` && !document.querySelector(".list-track,.selection-glide") && document.querySelectorAll("#conv-list a.conv").length===2`, uiWait)
		page.holds("new host at top with no stale drag", `document.querySelector("#view").scrollTop===0 && getComputedStyle(document.querySelector("#conv-list")).transform==="none"`)
	}
	page.noAction()
	page.clean("host drag and workspace motion")
}

func TestPWAHostBadgesOverlay(tester *testing.T) {
	page := pairedHostsPage(tester)
	page.touchScreen()
	page.eval(`localStorage.setItem('tether.ui.approvals','on'); true`)
	for _, theme := range []string{"classic", "tone"} {
		page.navigate(page.url + "?ui=" + theme + "#/")
		page.until("host tabs ready", listHostOn("cursor"), uiWait)
		for _, palette := range []string{"light", "dark"} {
			page.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": palette}}})
			for _, width := range []int{320, 390, 694, 1060} {
				page.viewport(width, 824)
				page.eval(toneLayoutReady)
				page.holds(fmt.Sprintf("%s %s %d badge overlays without reflow", theme, palette, width), `(() => {
                  const tab=document.querySelector('#list-hosts [data-host="cursor"]');
                  const label=tab.querySelector('input + span');
                  const original=tab.querySelector('.host-mark');original?.remove();
                  const badge=document.createElement('span');badge.className='host-mark count-mark';
                  const before=tab.getBoundingClientRect();const labelBefore=label.getBoundingClientRect();
                  const nextBefore=tab.nextElementSibling.getBoundingClientRect();
                  const results=[];
                  for(const value of ['1','12','99+']) {
                    badge.textContent=value;tab.append(badge);
                    const after=tab.getBoundingClientRect(),bounds=badge.getBoundingClientRect(),next=tab.nextElementSibling.getBoundingClientRect();
                    const text=document.createRange();text.selectNodeContents(label);const ink=text.getBoundingClientRect();
                    const rail=tab.closest('#list-hosts').getBoundingClientRect();
                    results.push(Math.abs(after.width-before.width)<.1&&Math.abs(next.left-nextBefore.left)<.1&&
                      Math.abs(label.getBoundingClientRect().width-labelBefore.width)<.1&&getComputedStyle(badge).position==='absolute'&&
                      bounds.top<after.top&&bounds.right>=after.right-2&&bounds.top>=rail.top&&bounds.bottom<=ink.top+1&&
                      getComputedStyle(badge).transform==='none');
                  }
                  badge.remove();if(original)tab.append(original);return results.every(Boolean);
                })()`)
				page.until("selection painted on its own tile", `(() => {
                  const label=document.querySelector('#list-hosts input:checked').parentElement;
                  const bounds=label.getBoundingClientRect(),style=getComputedStyle(label);
                  const canvas=document.createElement('canvas').getContext('2d');
                  canvas.fillStyle=style.backgroundColor;canvas.fillRect(0,0,1,1);
                  return bounds.height===28&&canvas.getImageData(0,0,1,1).data[3]>0;
                })()`, uiWait)
				page.holds("navigation badges do not resize tabs", `(() => {
                  const tab=document.querySelector('#tabs [data-tab=approvals]');
                  const icon=tab.querySelector('.tab-icon'),before=tab.getBoundingClientRect();
                  const badge=document.createElement('span');badge.className='badge count';badge.dataset.wide='';badge.textContent='99+';
                  icon.append(badge);
                  const after=tab.getBoundingClientRect(),bounds=badge.getBoundingClientRect();
                  const text=document.createRange();text.selectNodeContents(tab.lastChild);const ink=text.getBoundingClientRect();
                  badge.remove();return Math.abs(before.width-after.width)<.1&&bounds.top<icon.getBoundingClientRect().top&&
                    (bounds.right<=ink.left||bounds.bottom<=ink.top+1);
                })()`)
				if width == 390 || width == 694 {
					page.screenshot(filepath.Join(screenshotDir(tester), fmt.Sprintf("host-tabs-%s-%s-%d.png", theme, palette, width)), width, 824)
				}
				if width == 390 && os.Getenv("TETHER_UICHECK_OUT") != "" {
					var snapshot string
					page.evalInto(`(() => {
                      const copy=document.documentElement.cloneNode(true);
                      copy.querySelectorAll('script,link[rel=modulepreload],link[rel=manifest]').forEach(element=>element.remove());
                      return '<!doctype html>'+copy.outerHTML;
                    })()`, &snapshot)
					path := filepath.Join(screenshotDir(tester), fmt.Sprintf("host-tabs-%s-%s.html", theme, palette))
					if err := os.WriteFile(path, []byte(snapshot), 0o600); err != nil {
						tester.Fatal(err)
					}
				}
			}
		}
	}
	page.noAction()
	page.clean("host badges and selection")
}

func TestPWARecentHostOrderStable(tester *testing.T) {
	page := pairedHostsPage(tester)
	var cursorUpdated, codexUpdated atomic.Int64
	var cursorRunning, codexRunning atomic.Bool
	for _, host := range []string{"kiro", "dsh", "antigravity", "claude"} {
		page.lookList(host+".conversations.list", func() []map[string]any { return nil })
	}
	page.lookList("conversations.list", func() []map[string]any {
		return []map[string]any{{"id": uiConv, "title": fmt.Sprintf("Stable Cursor %d", cursorUpdated.Load()), "workspace": "/synthetic/cursor", "updated_at": cursorUpdated.Load(), "generating": cursorRunning.Load()}}
	})
	page.lookList("codex.conversations.list", func() []map[string]any {
		return []map[string]any{{"id": hostCodexA, "title": "Stable Codex", "workspace": "/synthetic/codex", "updated_at": codexUpdated.Load(), "generating": codexRunning.Load()}}
	})
	for _, theme := range []string{"classic", "tone"} {
		cursorUpdated.Store(time.Now().UnixMilli())
		codexUpdated.Store(time.Now().UnixMilli() + 1000)
		cursorRunning.Store(true)
		codexRunning.Store(true)
		page.navigate(page.url + "?ui=" + theme + "#/")
		page.pickHost("active")
		for _, state := range []struct{ cursor, codex bool }{{true, true}, {true, true}, {false, true}, {true, false}, {false, false}} {
			cursorRunning.Store(state.cursor)
			codexRunning.Store(state.codex)
			previousCursor := cursorUpdated.Load()
			cursorUpdated.Store(codexUpdated.Load() + 1000)
			codexUpdated.Store(previousCursor + 1000)
			page.click("refresh recent", ".refresh-list", "")
			page.until("latest rows rendered", `document.querySelector('#conv-list')?.textContent.includes(`+jsonString(fmt.Sprintf("Stable Cursor %d", cursorUpdated.Load()))+`)`, uiWait)
			page.until("fixed software order with current state", `(() => {
                  const groups=[...document.querySelectorAll('#conv-list .software-group')].map(group=>group.dataset.host);
                  return groups.join(',')==='cursor,codex'&&document.querySelectorAll('#conv-list a.conv').length===2;
                })()`, uiWait)
			page.until("list settled", still+` && !document.querySelector('.refresh-list[data-state=loading]')`, uiWait)
		}
	}
	page.noAction()
	page.clean("stable software groups")
}
