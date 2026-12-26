//go:build uicheck

package node

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/web"
)

func TestPWAToneInteractions(tester *testing.T) {
	testPWAInABrowser(tester, "tone")
}

// Wait for web fonts and a rendered frame after a viewport or UI mode change.
// A CDP device metrics update can return while the old layout is still painted.
const toneLayoutReady = `document.fonts.ready.then(() => new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(() => resolve(true)))))`

// toneMobile runs every assertion at each size and palette. Optional geometry
// files use CSS pixels, while the screenshots use the browser's device scale.
func toneMobile(page *cdpPage, name, check string) {
	tester := page.t
	tester.Helper()
	page.desktop = false
	page.touchScreen()
	for _, size := range [][2]int{{320, 568}, {375, 812}, {390, 844}, {414, 896}} {
		page.viewport(size[0], size[1])
		for _, palette := range []string{"light", "dark"} {
			page.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{
				{"name": "prefers-color-scheme", "value": palette},
				{"name": "prefers-reduced-motion", "value": "reduce"},
			}})
			page.until("mobile palette "+palette, `document.documentElement.dataset.toneMode === "`+palette+`" && `+still, uiWait)
			page.eval(toneLayoutReady)
			// A connection change may have started a fade before reduced motion was set.
			page.until("status text settled", `[...document.querySelectorAll(".status-text")].every(e=>!e.checkVisibility() || (getComputedStyle(e).opacity==="1" && !e.getAnimations().length))`, uiWait)
			// Check actual hits at and beyond the visible edges, including clipping by ancestors.
			label := fmt.Sprintf("mobile-%s-%d-%s", name, size[0], palette)
			result := page.eval(`(() => {
              const one = s => document.querySelector(s), box = e => e.getBoundingClientRect();
              const all = s => [...document.querySelectorAll(s)].filter(e => e.checkVisibility());
              const font = e => parseFloat(getComputedStyle(e).fontSize);
              const misses = [];
              const hit = e => {
                const r = box(e), x = r.left + r.width/2, y = r.top + r.height/2;
                return [[0,0],[0,-21],[0,21],[-21,0],[21,0]].every(([dx,dy]) => {
                  const at = document.elementFromPoint(x+dx,y+dy);
                  if (e.contains(at)) return true;
                  misses.push({control:e.id || e.className, dx, dy, found:at?.id || at?.className});
                  return false;
                });
              };
              if (document.documentElement.scrollWidth !== innerWidth) return "horizontal overflow";
              const modal = one("dialog[open]");
              if (modal) {
                const r = box(modal);
                if (r.left < 15 || r.right > innerWidth-15 || r.top < 0 || r.bottom > innerHeight ||
                    font(modal.querySelector("h2")) !== 15 || modal.scrollWidth > modal.clientWidth+1) return "dialog frame";
              } else {
                if (!hit(one("#ui-switch")) || box(one("#ui-switch")).height !== 36) return ["UI switch",misses];
                const tabs = all("#tabs a");
                if (tabs.length) {
                  const nav = box(one("#tabs"));
                  if (nav.width > 380 || nav.left < 12 || Math.abs(nav.left+nav.right-innerWidth) > 1 ||
                      innerHeight-nav.bottom < 10 || Math.abs(nav.height-54) > 1) return ["bottom bar",nav.toJSON()];
                  for (const tab of tabs) {
                    const icon = box(tab.querySelector(".ui-icon")), r = box(tab);
                    if (r.height !== 46 || r.width < 44 || font(tab) !== 11 ||
                        getComputedStyle(tab).flexDirection !== "column" || icon.width !== 16 || icon.height !== 16 || !hit(tab))
                      return ["bottom tab",tab.dataset.tab,r.toJSON(),icon.toJSON(),misses];
                  }
                }
                for (const back of all("#view .back")) {
                  if (box(back.querySelector(".ui-icon")).width !== 18 || !hit(back)) return ["back button",misses];
                }
              }
              return (` + check + `) ? "" : (misses.length ? ["missed hit target",misses] : "unexpected component size or state");
            })()`)
			if os.Getenv("TETHER_UICHECK_OUT") != "" {
				destination := filepath.Join(screenshotDir(tester), label)
				page.screenshot(destination+".png", size[0], size[1])
				geometry := page.eval(`({
				  viewport:{width:innerWidth,height:innerHeight},
				  elements:[...document.querySelectorAll(".bar,.brand,#ui-switch,#tabs,#tabs a,#tabs .ui-icon,#view .back .ui-icon,.tone-badge,.account-check,.tone-approval-card,.card-scroll,.tone-reasoning-panel > summary,.conv-head,.conv-head h1,.conv-sub,#conv-list .title,#conv-list .meta,.tone-prompt-composer,.tone-chat-message,.tone-reasoning-panel,.tone-settings-row,.switch-track,.check-box,button,input,textarea,select,dialog[open],dialog[open] h2,.tools-group h2,.tools-group-desc,.tone-tabs-trigger,.host-segment,.host-segment > span,.status-why,.status-text,.confirm-part,.confirm-part > summary,.confirm-part-text,.confirm-foot,.confirm-meta,.toast,.attach-item")].filter(element=>element.checkVisibility() && (!document.querySelector("dialog[open]") || element.closest("dialog[open]"))).map(element=>{
				    const box=element.getBoundingClientRect(),style=getComputedStyle(element);
                    const pseudo=element.matches(".attach-remove")?"::after":"::before",hit=getComputedStyle(element,pseudo);
                    let target;
                    if (pseudo==="::after") {
                      const x=box.left+element.clientLeft+parseFloat(hit.left), y=box.top+element.clientTop+parseFloat(hit.top);
                      const width=parseFloat(hit.width),height=parseFloat(hit.height);
                      const edges=[[1,height/2],[width-1,height/2],[width/2,1],[width/2,height-1],[2,height-2]];
                      target={x,y,width,height,hits:edges.map(([dx,dy])=>element.contains(document.elementFromPoint(x+dx,y+dy)))};
                    }
				    return {tag:element.tagName,id:element.id,classes:element.getAttribute("class"),text:(element.innerText||element.getAttribute("aria-label")||"").slice(0,80),x:box.x,y:box.y,width:box.width,height:box.height,font:style.fontSize,line:style.lineHeight,padding:style.padding,gap:style.gap,radius:style.borderRadius,color:style.color,background:style.backgroundColor,opacity:style.opacity,hitPseudo:pseudo,hitWidth:hit.width,hitHeight:hit.height,target};
				  })
				})`)
				if err := os.WriteFile(destination+".json", geometry, 0o644); err != nil {
					tester.Fatal(err)
				}
			}
			if string(result) != `""` {
				tester.Fatalf("%s: %s; %s", label, result, page.state())
			}
		}
	}
}

func TestPWAToneMobileCalibration(tester *testing.T) {
	page := navPage(tester)
	newModelHosts(page, map[string]map[string]any{
		"codex.models": {"codex-00": codexModelsAnswer("gpt-6-astra", "high"), "": codexModelsAnswer("", "")},
	})
	page.desktop = false
	page.navigate(page.url + "?ui=tone#/")
	page.until("mobile Tone list", `document.querySelector("#conv-list a.conv") && document.documentElement.dataset.ui === "tone" && `+still, uiWait)
	capture := func(name, check string) { tester.Helper(); toneMobile(page.cdpPage, name, check) }
	capture("list", `all("#conv-list .title").length > 0 && all("#conv-list .title").every(e=>font(e)===15) &&
      (() => {
        const rail=box(one("#list-hosts")), labels=all("#list-hosts .host-segment");
        const visible=labels.filter(e=>getComputedStyle(e).opacity==="1");
        return labels.length>=6 && visible.length>=(innerWidth<=365?2:3) && visible.some(e=>e.querySelector("input:checked")) &&
          labels.every(e=>font(e)===13 && font(e.querySelector("span"))===13 && box(e).height===28 && box(e).width>=44) &&
          visible.every(e=>box(e).left>=rail.left-1 && box(e).right<=rail.right-15 && hit(e)) && hit(one(".refresh-list"));
      })()`)
	// Rotate while a later host is selected; it must not disappear under the cue.
	page.tapOn(`#list-hosts .host-segment[data-host="kiro"]`)
	page.until("Kiro selected", listHostOn("kiro"), uiWait)
	page.viewport(320, 568)
	page.until("selected host stays visible after shrinking", `(() => {
      const rail=document.getElementById("list-hosts"), tab=rail.querySelector("[data-host=kiro]");
      return innerWidth===320 && rail.clientWidth<250 && !tab.hasAttribute("data-clipped") &&
        tab.getBoundingClientRect().right<=rail.getBoundingClientRect().right-15;
    })()`, uiWait)
	page.screenshot(filepath.Join(screenshotDir(tester), "tone-host-kiro-320.png"), 320, 568)
	page.tapOn("#ui-switch")
	page.until("classic host row has no Tone clipping", `document.documentElement.dataset.ui==="classic" && !document.querySelector("#list-hosts [data-clipped]") && `+listHostOn("kiro"), uiWait)
	page.tapOn("#ui-switch")
	page.until("return to the same selection in Tone", `document.documentElement.dataset.ui==="tone" && !!document.querySelector("#list-hosts .host-segment:not([data-clipped]) input[value=kiro]:checked")`, uiWait)
	// The style swap schedules a ResizeObserver and a new scroll snap point.
	// Start the gesture on the repainted row, not on the departing classic one.
	page.eval(toneLayoutReady)
	page.eval(`document.getElementById("list-hosts").scrollLeft=10000; true`)
	const lastHost = `#list-hosts .host-segment[data-host="claude"]`
	page.until("the last host is fully visible", `(() => {
      const rail=document.getElementById("list-hosts"), last=document.querySelector('`+lastHost+`');
      return !rail.hasAttribute("data-overflow-right") && getComputedStyle(last).opacity==="1" &&
        last.getBoundingClientRect().right<=rail.getBoundingClientRect().right+1;
    })()`, uiWait)
	page.tapOn(lastHost)
	page.until("the last host can be selected", listHostOn("claude"), uiWait)
	page.screenshot(filepath.Join(screenshotDir(tester), "tone-host-end-320.png"), 320, 568)
	page.eval(`document.getElementById("list-hosts").scrollLeft=document.querySelector('#list-hosts [data-host="codex"]').offsetLeft-36; true`)
	page.until("Codex is fully visible", `!document.querySelector('#list-hosts [data-host="codex"]').hasAttribute("data-clipped")`, uiWait)
	page.tapOn(`#list-hosts .host-segment[data-host="codex"]`)
	page.until("Codex selected again", listHostOn("codex")+` && !!document.querySelector("#conv-list a.conv")`, uiWait)
	page.eval(`location.hash="#/codex/codex-00"; true`)
	page.until("mobile conversation", `document.getElementById("thread")?.dataset.loaded === "true" && `+still, uiWait)
	capture("conversation", `(() => {
      const composer=one("#view .composer"), input=one("#msg"), send=one("#view .send-button"), bubble=one("#view .bubble.user");
      const style=getComputedStyle(composer), user=getComputedStyle(bubble);
      return font(input)===16 && box(input).height===44 && style.paddingLeft==="14px" &&
        style.paddingTop===(innerHeight<=680?"10px":"14px") && box(composer).bottom<=innerHeight &&
        font(one("#view .conv-head h1"))===15 && font(one("#view .bubble.assistant"))===15 &&
        user.padding==="10px 16px" && user.borderRadius==="22px" && box(send).height===32 &&
        Math.abs(box(send).top-box(one("#model-chip")).top)<1 &&
        [one("#model-chip"),one("#attach"),one(".composer .usage-gauge"),one("#share-open")].every(hit);
    })()`)
	toneSafeArea(page, "conversation", "#view .send-button")
	page.viewport(320, 360)
	page.fill("long draft", "#msg", "第一行中文草稿\n第二行\n第三行\n第四行\n第五行\n第六行")
	page.until("short viewport caps the editor and keeps send visible", `(() => {
      const input=document.getElementById("msg"), send=document.querySelector("#view .send-button");
      const box=send.getBoundingClientRect();
      return input.clientHeight>44 && input.scrollHeight>input.clientHeight && box.bottom+6<=innerHeight &&
        send.contains(document.elementFromPoint(box.left+16,box.bottom+4));
    })()`, uiWait)
	page.screenshot(filepath.Join(screenshotDir(tester), "tone-keyboard-320.png"), 320, 360)
	page.viewport(390, 844)
	page.fill("calibrated input retains draft", "#msg", "手机尺寸校准草稿，不发送")
	// Touch the extension, outside the visible chip, next to usage and send.
	page.until("composer settles after the viewport is restored", `(() => {
      const chip=document.getElementById("model-chip").getBoundingClientRect();
      return chip.bottom > innerHeight-60 && document.getElementById("msg").getBoundingClientRect().height===44;
    })()`, uiWait)
	x, y := page.centre("#model-chip")
	page.down(x, y-20).up(50 * time.Millisecond)
	page.until("model picker from expanded target", `!!document.querySelector("#model-dialog[open] .model-option")`, uiWait)
	capture("model", `all(".model-option").length===2 && all(".model-option").every(e=>box(e).height>=44 && hit(e)) &&
      all(".effort-stop").length===3 && all(".effort-stop").every(e=>box(e).height===28 && hit(e)) && hit(one("#model-dialog .dialog-actions .btn"))`)
	page.eval(`document.querySelector("#model-dialog").dispatchEvent(new Event("cancel",{cancelable:true})); true`)
	page.until("mobile model closed", `!document.getElementById("model-dialog")`, uiWait)
	page.click("mobile share", "#share-open", "")
	page.until("mobile share dialog", `document.getElementById("share-sheet")?.open`, uiWait)
	capture("share", `all(".share-field .menu-select-trigger").length===3 && all(".share-field .menu-select-trigger").every(e=>box(e).height===26 && hit(e)) &&
      [one("#share-create"),one("#share-close")].every(e=>box(e).height===26 && hit(e))`)
	page.click("close mobile share", "#share-close", "")
	page.until("mobile share closed", `!document.getElementById("share-sheet")`, uiWait)
	page.holds("mobile draft survives overlays", `document.getElementById("msg").value==="手机尺寸校准草稿，不发送"`)
	page.eval(`location.hash="#/new"; true`)
	page.until("mobile new conversation", `!!document.querySelector(".new-chat-form") && `+still, uiWait)
	capture("new", `box(one("#prompt")).height===88 && font(one("#prompt"))===16 && hit(one(".workspace-trigger")) &&
      all(".launch-host .host-segment").every(e=>box(e).right<=innerWidth-15 && hit(e)) && box(one(".new-prompt-actions .primary")).height===32`)
	page.click("mobile workspace chooser", ".workspace-trigger", "")
	page.until("mobile workspace dialog", `!!document.querySelector("dialog[open]")`, uiWait)
	capture("workspace", `all(".workspace-option").length>0 && all(".workspace-option").every(e=>box(e).height>=44 && hit(e)) && hit(one("#workspace-dialog .icon-button"))`)
	page.eval(`document.querySelector("dialog[open]").dispatchEvent(new Event("cancel",{cancelable:true})); true`)
	page.until("mobile workspace closed", `!document.querySelector("dialog[open]")`, uiWait)
	for _, tab := range []string{"device", "runtime", "devices", "accounts", "plugins", "maintenance"} {
		page.eval(`location.hash="#/tools/` + tab + `"; true`)
		page.until("mobile settings "+tab, `!!document.querySelector("#tools-group-`+tab+`:not([hidden])") && `+still, uiWait)
		capture("settings-"+tab, `all(".settings-tabs .status-tab").length===6 && all(".settings-tabs .status-tab").every(e=>box(e).height===28 && hit(e)) &&
          all(".tools-group .status-tabs").every(e=>e.scrollWidth<=e.clientWidth+1) &&
          all(".tools-group > section h2").every(e=>font(e)===15) &&
          all(".switch-track").every(e=>box(e).width===32 && box(e).height===20 && box(e.parentElement).height>=44) &&
          all(".account-check input[type=checkbox]").every(e=>e.getAttribute('role')==='switch' && box(e).width===44 && box(e).height===44)`)
		if tab == "device" {
			toneSafeArea(page, "settings", `#tools-group-device button:not([disabled]), #tools-group-device .push-checks label`)
		}
	}
	expand := func(name string) {
		tester.Helper()
		const selector = "#view details.confirm-part > summary"
		page.tapOn(selector)
		page.until("expand "+name, `!!document.querySelector("#view details.confirm-part[open]")`, uiWait)
		capture(name+"-expanded", `(() => {
          const detail=one("#view details.confirm-part[open]"), summary=detail.querySelector("summary"), text=detail.querySelector(".confirm-part-text");
          const surface=getComputedStyle(detail).backgroundColor, ink=getComputedStyle(text).color;
          const dark=document.documentElement.dataset.toneMode==="dark";
          const foot=one("#view .confirm-foot");
          if (foot && (font(foot)!==13 || box(foot).bottom>box(one("#tabs")).top)) return false;
          return box(summary).height>=44 && hit(summary) && font(summary)===14 && box(text).height>=20 &&
            box(text).bottom<=box(one("#tabs")).top && getComputedStyle(text).backgroundColor==="rgba(0, 0, 0, 0)" &&
            surface===(dark?"rgb(25, 25, 24)":"rgb(255, 255, 255)") && ink!==surface;
        })()`)
		if name == "confirm" {
			toneSafeArea(page, name, ".confirm-actions button")
		}
		page.tapOn(selector)
		page.until("collapse "+name, `!!document.querySelector("#view details.confirm-part:not([open])")`, uiWait)
	}
	if _, err := call(tester, page.n, actionConfirmSubmit, `{"id":"mobile-confirm","source":"synthetic","title":"确认发送摘要","summary":"手机布局测试","body":"## 内容\n这是合成确认页。\n\n### 详情\n可展开的内容。","draft":"保留的草稿","editable":true,"expires_in":600}`); err != nil {
		tester.Fatal(err)
	}
	page.eval(`location.hash="#/confirm/mobile-confirm"; true`)
	page.until("mobile confirmation", `!!document.querySelector(".confirm-draft") && `+still, uiWait)
	capture("confirm", `font(one("#view .confirm-head h1"))===15 && font(one(".confirm-draft"))===16 && all(".confirm-actions .btn").length===2 && all(".confirm-actions .btn").every(e=>box(e).height===26 && box(e).bottom<=box(one("#tabs")).top && hit(e))`)
	expand("confirm")
	submitNotice(tester, page.n, "mobile-notice", "synthetic", "通知详情", "## 结果\n合成通知正文。\n\n### 详情\n展开的通知。")
	page.eval(`location.hash="#/notice/mobile-notice"; true`)
	page.until("mobile notice", `document.querySelector("#view").dataset.page==="notice" && `+still, uiWait)
	capture("notice", `font(one("#view .confirm-head h1"))===15 && hit(one("#view .confirm-head .back"))`)
	expand("notice")
	page.eval(`location.hash="#/tools/device"; true`)
	page.until("mobile approval setting", `!!document.querySelector("#approvals-page") && `+still, uiWait)
	page.click("show approval list", "#approvals-page", "")
	page.until("approval list with pending item", `!!document.querySelector("#view[data-page=approvals] #attention .approval") && `+still, uiWait)
	capture("approvals", `font(one("#attention .approval .kind"))===15 && hit(one("#attention .approval .btn")) &&
      box(one("#tabs .badge")).left > box(one("#tabs [data-tab=approvals] .ui-icon")).right && box(one("#tabs .badge")).height===16`)
	page.clean("Tone mobile calibration")
}

// Exercise the last actionable row above a simulated gesture area, then
// restore the fixture's real CSS environment for the remaining assertions.
func toneSafeArea(page *hostsPage, name, selector string) {
	page.t.Helper()
	page.viewport(320, 568)
	page.eval(`document.documentElement.style.setProperty("--safe-bottom","34px"); true`)
	page.until(name+" clears the gesture area", `(() => {
      const view=document.getElementById("view"), tabs=document.getElementById("tabs");
      view.scrollTop=view.scrollHeight;
      const e=[...view.querySelectorAll(`+jsonString(selector)+`)].filter(el=>el.checkVisibility()).at(-1);
      if (!e) return false;
      const r=e.getBoundingClientRect(), nav=tabs.getBoundingClientRect();
      return (tabs.hidden || Math.abs(innerHeight-nav.bottom-34)<1) && r.top>=0 &&
        r.bottom <= (tabs.hidden ? innerHeight-34 : nav.top) && e.contains(document.elementFromPoint(r.left+r.width/2,r.top+r.height/2));
    })()`, uiWait)
	page.screenshot(filepath.Join(screenshotDir(page.t), "tone-safe-"+name+"-320.png"), 320, 568)
	page.eval(`document.documentElement.style.removeProperty("--safe-bottom"); document.getElementById("view").scrollTop=0; true`)
	page.viewport(414, 896)
}

func TestPWAToneMobileAlert(t *testing.T) {
	page := pairedHostsPage(t)
	page.touchScreen()
	page.viewport(320, 568)
	const clearHead = `(() => {
      const rect=e=>e.getBoundingClientRect(), head=rect(document.querySelector("#view .conv-head"));
      const toast=document.getElementById("toast"), msg=rect(document.querySelector(".conversation-scroll"));
      const controls=[document.querySelector("#view .back"),document.getElementById("share-open"),document.getElementById("attach")];
      return (toast.hidden || (rect(toast).top>=rect(document.querySelector(".bar")).bottom && rect(toast).bottom<=head.top && toast.scrollHeight<=toast.clientHeight+1)) &&
        head.bottom<=msg.top+1 && msg.height>=100 && rect(document.querySelector(".composer")).bottom<=innerHeight &&
        controls.every(e=>{ const r=rect(e); return e.contains(document.elementFromPoint(r.left+r.width/2,r.top+r.height/2)); });
    })()`
	for _, palette := range []string{"light", "dark"} {
		page.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": palette}, {"name": "prefers-reduced-motion", "value": "reduce"}}})
		// This node deliberately lacks codex.models. Exercise its real error and timer.
		page.navigate(page.url + "?ui=tone&alert=" + palette + "#/codex/" + hostCodexA)
		page.until("long host alert", `!!document.querySelector("#thread .bubble") && !!document.querySelector("#share-open") && `+toastHas("这台电脑还没打开 Codex")+` && `+still, uiWait)
		page.eval(toneLayoutReady)
		page.until("alert leaves title and thread clear", `!document.getElementById("toast").hidden && `+clearHead, uiWait)
		page.screenshot(filepath.Join(screenshotDir(t), "tone-alert-320-"+palette+".png"), 320, 568)
		page.tapOn("#share-open")
		page.until("share under alert", `!!document.querySelector("#share-sheet[open]") && !document.getElementById("toast").hidden`, uiWait)
		page.tapOn("#share-close")
		page.until("alert expires and header remains operable", `!document.getElementById("share-sheet") && document.getElementById("toast").hidden && `+clearHead, 2*uiWait)
		page.screenshot(filepath.Join(screenshotDir(t), "tone-alert-gone-320-"+palette+".png"), 320, 568)
		page.tapOn("#view .back")
		page.until("back from conversation", `!!document.querySelector("#view[data-page=list]") && `+still, uiWait)
	}
	page.clean("mobile host alert")
}

// A send clears the field optimistically. The previous response must not
// remove the shortcode the user is already previewing in the next draft.
func TestPWAToneMobileNextDraft(t *testing.T) {
	page := pairedHostsPage(t)
	newModelHosts(page, map[string]map[string]any{"cursor.models": {"": shortcodeModelsAnswer(uiConv), uiConv: shortcodeModelsAnswer(uiConv)}})
	reply := make(chan struct{}, 1)
	t.Cleanup(func() { close(reply) })
	page.n.Handle("conversation.send", func(ctx context.Context, _ Caller, _ json.RawMessage) (any, error) {
		select {
		case <-reply:
			return map[string]bool{"sent": true}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	page.viewport(320, 568)
	page.navigate(page.url + "?ui=tone#/c/" + uiConv)
	page.until("model ready", chipIs("model-chip", "Synthetic Sonnet", false)+` && `+still, uiWait)
	page.sendText("first message")
	page.until("awaiting send result", `!document.getElementById("msg").value && !!document.querySelector(".composer .send-button[data-state=loading]")`, uiWait)
	page.fill("next draft", "#msg", "o55h hi")
	preview := chipIs("model-chip", "Claude Opus 5.5 · 高", true) + ` && document.querySelector(".shortcode-code").textContent==="o55h" && !document.querySelector(".shortcode-mark").hidden`
	page.until("next shortcode preview", preview, uiWait)
	reply <- struct{}{}
	page.until("first message acknowledged", toastHas("已发送"), uiWait)
	page.holds("preview belongs to the new draft", preview+` && document.getElementById("msg").value==="o55h hi"`)
	page.screenshot(filepath.Join(screenshotDir(t), "tone-next-draft-320.png"), 320, 568)
	page.clean("mobile next draft")
}

func TestPWAToneMobileReasoning(t *testing.T) {
	page := pairedHostsPage(t)
	newModelHosts(page, map[string]map[string]any{"codex.models": {hostCodexA: codexModelsAnswer("gpt-6-astra", "high")}})
	// Keep both a collapsible tool run and a completed thought, using only fixture text.
	thread := codexLongThread()[:9]
	thread[8].Role, thread[8].Text, thread[8].Tool = "thought", "检查缓存键与版本是否一致。", nil
	page.rig.mu.Lock()
	page.rig.history[hostCodexA] = thread
	page.rig.mu.Unlock()
	page.navigate(page.url + "?ui=tone#/codex/" + hostCodexA)
	page.until("finished thought", `!!document.querySelector("#thread .thought.has-text.tone-reasoning-panel") && `+still, uiWait)
	const summary = "#thread .thought > summary"
	toneMobile(page.cdpPage, "reasoning", `all("#thread .tone-reasoning-panel > summary").length===2 &&
      all("#thread .tone-reasoning-panel > summary").every(e=>font(e)===14 && box(e).height>=44 && box(e).height<=46) &&
      !one("#thread .thought").open && hit(one("#thread .thought > summary"))`)
	page.tapOn(summary)
	page.until("thought opens", `!!document.querySelector(".thought[open] .thought-text")`, uiWait)
	toneMobile(page.cdpPage, "reasoning-open", `font(one(".thought-text"))===14 && box(one(".thought-text")).height>0 && hit(one("#thread .thought > summary"))`)
	page.tapOn(summary)
	page.until("thought closes", `!document.querySelector("#thread .thought").open`, uiWait)
	page.clean("mobile thought")
}

func TestPWAToneMobileAttachment(t *testing.T) {
	page := pairedHostsPage(t)
	newModelHosts(page, map[string]map[string]any{"codex.models": {hostCodexA: codexModelsAnswer("gpt-6-astra", "high")}})
	page.navigate(page.url + "?ui=tone#/codex/" + hostCodexA)
	page.until("image picker ready", `!!document.querySelector("#attach:not([hidden])") && `+still, uiWait)
	// Use a real picker event and the local fixture node, not a mock thumbnail.
	page.eval(`new Promise(resolve => document.createElement("canvas").toBlob(blob => {
      const files = new DataTransfer(), input = document.getElementById("attach-input");
      files.items.add(new File([blob],"fixture.png",{type:"image/png"}));
      files.items.add(new File([blob],"neighbour.png",{type:"image/png"}));
      input.files = files.files;
      input.dispatchEvent(new Event("change",{bubbles:true}));
      resolve(true);
    }))`)
	page.until("both fixture images uploaded", `document.querySelectorAll('#attach-strip [data-state="done"] .attach-remove').length===2`, uiWait)
	toneMobile(page.cdpPage, "attachment", `(() => {
      const badges=all(".attach-remove");
      return badges.length===2 && hit(one("#attach")) && badges.every(badge=>{
        const item=box(badge.parentElement), r=box(badge), after=getComputedStyle(badge,"::after");
        const x=r.left+badge.clientLeft+parseFloat(after.left), y=r.top+badge.clientTop+parseFloat(after.top);
        return getComputedStyle(badge).position==="absolute" && r.width===32 && r.height===32 &&
          parseFloat(after.width)===44 && parseFloat(after.height)===44 && x>=item.left && x+44<=item.right && y>=item.top && y+44<=item.bottom &&
          [[1,22],[43,22],[22,1],[22,43],[2,42]].every(([dx,dy])=>badge.contains(document.elementFromPoint(x+dx,y+dy)));
      });
    })()`)
	page.viewport(320, 568)
	page.until("thumbnail settles after resizing", `(() => {
      const button=document.querySelector(".attach-item:last-child .attach-remove"), r=button.getBoundingClientRect();
      return innerHeight===568 && button.contains(document.elementFromPoint(r.left-8,r.bottom+8));
    })()`, uiWait)
	page.eval(`window.__retainedThumbnail=document.querySelector(".attach-item"); true`)
	x, y := page.centre(".attach-item:last-child .attach-remove")
	page.down(x-24, y+24).up(50 * time.Millisecond)
	page.until("outside the visible icon, only the second attachment is removed", `document.querySelectorAll(".attach-item").length===1 && document.querySelector(".attach-item")===window.__retainedThumbnail`, uiWait)
	page.tapOn(".attach-remove")
	page.until("thumbnail gone", `document.getElementById("attach-strip").hidden && !document.querySelector(".attach-item")`, uiWait)
	page.clean("mobile attachment")
}

func TestPWAToneMobileQueue(t *testing.T) {
	page := pairedHostsPage(t)
	if _, _, err := page.n.Queue.EnqueueFor(hostCursorMolten, uiConv, "合成排队消息", "local", "", "", time.Now()); err != nil {
		t.Fatal(err)
	}
	stub := &moltenStub{page: moltenThread("molten", "turn-1", nil)}
	stub.installRead(page.n)
	page.click("Tone queue UI", "#ui-switch", "")
	page.openMolten(`!!document.querySelector("#queue .queue-steer")`)
	toneMobile(page.cdpPage, "queue", `(() => {
      const buttons = all("#queue li .row .btn"), send = one("#queue .queue-send"), steer = one("#queue .queue-steer");
      const tile = e => getComputedStyle(e,"::before");
      return buttons.length>=4 && buttons.every(e=>box(e).width>=44 && box(e).height>=44 && (e.disabled || hit(e))) &&
        send.classList.contains("is-default") && tile(send).backgroundColor!==tile(steer).backgroundColor &&
        tile(send).width==="28px" && tile(steer).width==="28px";
    })()`)
	page.clean("mobile queue")
}

func TestPWAToneApprovalLayout(tester *testing.T) {
	page := pairedHostsPage(tester)
	fields := make([]any, 24)
	for index := range fields {
		fields[index] = map[string]any{"label": fmt.Sprintf("字段 %d", index+1), "value": "synthetic value"}
	}
	stub := &moltenStub{page: moltenThread("molten", "", []any{
		map[string]any{"card": "tone-tall", "kind": "shell", "fields": fields, "actions": []any{"approve", "reject"}},
	})}
	stub.installRead(page.n)
	stub.installRespond(page.n)
	page.grants([]capability.Action{capability.CursorInteractionRespond}, nil)
	page.click("Tone approval UI", "#ui-switch", "")
	card := `document.querySelector('#interactions [data-card="tone-tall"]')`
	page.openMolten(card)
	page.refreshAnswerGrant("tone-tall", "批准")
	page.fill("approval draft", "#msg", "保留的审批草稿")
	toneMobile(page.cdpPage, "long-approval", `(() => {
		  const card = `+card+`;
		  const body = card.querySelector(":scope > .card-scroll");
		  const head = card.querySelector(":scope > .card-head");
		  const buttons = [...card.querySelectorAll(":scope > .row .btn")];
		  const bounds = card.getBoundingClientRect();
		  const field = card.querySelector(".molten-fields > div").getBoundingClientRect();
		  const reading = body.getBoundingClientRect();
		  return body.clientHeight >= 96 && body.scrollHeight > body.clientHeight + 100 &&
		    field.top >= reading.top && field.bottom <= reading.bottom && hit(head.querySelector(".card-fold")) &&
		    buttons.length === 2 && buttons.every(button => { const box = button.getBoundingClientRect(); return box.height >= 44 && hit(button) && box.top >= bounds.top && box.bottom <= bounds.bottom; }) &&
		    bounds.top >= 0 && bounds.bottom <= innerHeight &&
		    document.querySelector(".composer").getBoundingClientRect().bottom <= innerHeight;
		})()`)
	page.viewport(320, 568)
	page.eval(toneLayoutReady)
	page.eval(card + `.querySelector(".card-scroll").scrollTop = 10000; true`)
	page.until("last complete approval field can be read", `(() => {
	  const body = `+card+`.querySelector(".card-scroll").getBoundingClientRect();
	  const field = `+card+`.querySelector(".molten-fields > div:last-child").getBoundingClientRect();
	  return field.top >= body.top && field.bottom <= body.bottom;
	})()`, uiWait)
	page.screenshot(filepath.Join(screenshotDir(tester), "tone-approval-tall-320-dark-bottom.png"), 320, 568)
	page.tapOn("#interactions .card-fold")
	page.until("Tone approval body is hidden", card+`.hasAttribute("data-folded") && `+card+`.querySelector(".card-scroll").getClientRects().length === 0 && `+card+`.querySelector(".row").getClientRects().length === 0`, uiWait)
	page.screenshot(filepath.Join(screenshotDir(tester), "tone-approval-folded-320.png"), 320, 568)
	page.click("classic approval", "#ui-switch", "")
	page.until("classic keeps folded state", card+`.hasAttribute("data-folded") && !`+card+`.classList.contains("tone-card")`, uiWait)
	page.click("Tone approval again", "#ui-switch", "")
	page.holds("approval draft survives folding and switching", `document.getElementById("msg").value === "保留的审批草稿"`)
	page.tapOn("#interactions .card-fold")
	page.until("Tone approval reopened", `!`+card+`.hasAttribute("data-folded")`, uiWait)
	page.click("approve Tone request", "#interactions .row button", "批准")
	if response := stub.waitRespond(tester); response["decision"] != "approve" || response["card"] != "tone-tall" {
		tester.Fatalf("unexpected Tone approval response: %#v", response)
	}
	page.clean("Tone approval")
}

// Use real menu, workspace and activity rows together at the desktop breakpoint
// and in a narrow browser pane. All names, titles and paths are synthetic.
func TestPWAToneDesktopDensity(t *testing.T) {
	relay, nodes := startRelayRig(t, "studio", "notebook", "desk-a")
	projects := []string{"/synthetic/Documents/Projects/desktop/workspaces/Atlas", "/synthetic/Calendar", "/synthetic/Studio", ""}
	titles := []string{
		"整理本周的发布清单", "同步桌面端的任务进度", "Review project navigation and keyboard shortcuts", "检查离线状态",
		"日历的周视图", "同步时区设置", "更新提醒文案", "Plan the next sprint",
		"导出浅色与深色图标", "字体回退检查", "整理工作区", "Build preview",
		"检查快捷键冲突", "未分类笔记",
	}
	rows := manyConversations("desktop", len(titles))
	for i := range rows {
		rows[i].Workspace, rows[i].Title = projects[i/4], titles[i]
	}
	rows[0].Generating, rows[0].Status = true, "generating"
	rows[1].Generating, rows[1].Status = false, "completed"
	history := nodes[2].hist
	history.mu.Lock()
	history.h.list = rows
	history.mu.Unlock()
	p := openRelayPage(t)
	p.desktop = true
	p.viewport(1062, 822)
	for i, node := range nodes {
		pairByLink(t, p, "http://"+relay.addr+"/?ui=tone", node, i == 0)
	}
	p.until("desktop list with activity", `document.querySelector("#conv-list .conv .meta.activity") && document.getElementById("toast").hidden && `+still, uiWait)
	p.click("open computers", "#node-switch", "")
	p.until("three computers", `document.querySelectorAll("#node-menu:not([hidden]) .node").length===3`, uiWait)
	for _, palette := range []string{"light", "dark"} {
		p.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": palette}, {"name": "prefers-reduced-motion", "value": "reduce"}}})
		p.until("desktop palette", `document.documentElement.dataset.toneMode === `+jsonString(palette), uiWait)
		for _, width := range []int{960, 1062, 1440} {
			p.viewport(width, 822)
			p.eval(toneLayoutReady)
			if width == 1062 && os.Getenv("TETHER_UICHECK_OUT") != "" {
				p.screenshot(filepath.Join(screenshotDir(t), "tone-density-1062-"+palette+".png"), width, 822)
			}
			issue := p.eval(`(() => {
			  const one = s => document.querySelector(s), box = e => e.getBoundingClientRect();
			  const folders = [...document.querySelectorAll("#conv-list .workspace-toggle")];
			  const rows = [...document.querySelectorAll("#conv-list .conv")];
			  const first = box(rows[0]), right = box(one("#conv-list .when")).right;
			  if (folders.length !== 4 || rows.length !== 14 || box(rows.at(-1)).bottom > innerHeight) return "visible rows";
			  if (folders.some(f => box(f).height !== 28 || box(f).left !== first.left || box(f).right !== first.right || f.scrollWidth > f.clientWidth)) return "folder bounds";
			  if (box(rows[1]).top-first.bottom !== 2 || !rows[0].contains(document.elementFromPoint(first.left+2, first.top+1))) return "spacing or overlapping hit areas";
			  for (const row of rows) {
			    const title = row.querySelector(".title"), live = row.querySelector(".activity");
			    if (box(row).height !== (live ? 42 : 28) || getComputedStyle(title).fontSize !== "13px") return ["row height",box(row).height];
			    if (live && getComputedStyle(live).paddingLeft !== getComputedStyle(title).paddingLeft) return "activity alignment";
			    if (box(row.querySelector(".when")).right !== right || row.scrollWidth > row.clientWidth) return "trailing alignment";
			  }
			  const menu = one("#node-menu.tone-menu-content"), items = [...document.querySelectorAll("#node-menu .tone-menu-item")];
			  if (!menu || items.length !== 4 || Math.abs(box(menu).right-box(one("#node-switch")).right) > 1) return "menu anchor";
			  if (items.some(e => box(e).height !== 32 || getComputedStyle(e).borderTopWidth !== "0px" || e.scrollWidth > e.clientWidth)) return "menu geometry";
			  if (!one('#node-menu [aria-current=true] .icon-check')?.checkVisibility() || one('#node-menu .node:not([aria-current]) .icon-check')?.checkVisibility()) return "selection";
			  return "";
			})()`)
			if string(issue) != `""` {
				t.Fatalf("Tone desktop %d %s: %s", width, palette, issue)
			}
		}
	}
	// Remap an already open menu both ways without replacing the device controls.
	p.eval(`window.__computer = document.querySelector("#node-menu .node"); true`)
	p.viewport(959, 822)
	p.until("touch targets restored", `window.__computer.matches(".tone-btn:not(.tone-menu-item)") && window.__computer.offsetHeight>=52 && !document.querySelector("#node-menu .icon-check").checkVisibility()`, uiWait)
	p.viewport(1062, 822)
	p.until("desktop controls restored", `window.__computer.matches(".tone-menu-item:not(.tone-btn)") && window.__computer.offsetHeight===32`, uiWait)
	pressKey(p, "Tab", "Tab", 9)
	p.until("tab enters the computer list", `document.activeElement===window.__computer`, uiWait)
	pressKey(p, "Tab", "Tab", 9)
	pressKey(p, "Tab", "Tab", 9)
	p.until("focused current computer has a visible outline", `document.activeElement.matches('#node-menu [aria-current=true]:focus-visible') && getComputedStyle(document.activeElement).outlineStyle==="solid"`, uiWait)
	pressKey(p, "Escape", "Escape", 27)
	p.until("escape returns focus", `document.getElementById("node-menu").hidden && document.activeElement.id==="node-switch"`, uiWait)
	p.click("fold first group", "#conv-list .workspace-toggle", "")
	p.until("only first group folded", `document.querySelectorAll("#conv-list [data-conversation][hidden]").length===4`, uiWait)
	p.click("expand first group", "#conv-list .workspace-toggle", "")
	p.until("all rows back", `!document.querySelector("#conv-list [data-conversation][hidden]")`, uiWait)
	p.click("classic desktop", "#ui-switch", "")
	p.click("open classic computers", "#node-switch", "")
	p.until("classic menu has no Tone decoration", `document.querySelector("#node-menu:not([hidden]) .node") && !document.querySelector("#node-menu .tone-menu-item, #node-menu.tone-menu-content") && !document.querySelector("#node-menu [aria-current] .icon-check").checkVisibility()`, uiWait)
	p.click("return to Tone", "#ui-switch", "")
	p.click("open Tone computers", "#node-switch", "")
	p.click("change computer", `#node-menu .tone-menu-item.node[data-node="`+nodes[0].id.ID()+`"]`, "")
	p.until("new computer selected", `document.getElementById("node-menu").hidden && document.querySelector("#node-switch .name").textContent==="studio"`, uiWait)
	p.clean("desktop density")
}

func TestPWAToneInterface(tester *testing.T) {
	page := navPage(tester)
	newModelHosts(page, map[string]map[string]any{
		"codex.models": {"codex-00": codexModelsAnswer("gpt-6-astra", "high"), "": codexModelsAnswer("", "")},
	})
	page.desktop = true
	page.call("Emulation.setTouchEmulationEnabled", map[string]any{"enabled": false})
	page.viewport(1440, 900)
	page.navigate(page.url + "?ui=tone#/")
	page.until("Tone desktop list", `document.documentElement.dataset.ui === "tone" && document.querySelector("#conv-list a.conv") && getComputedStyle(document.body).backgroundColor === "rgb(247, 247, 245)"`, uiWait)
	page.holds("official button and local font", `document.querySelector("#ui-switch").classList.contains("tone-btn") && getComputedStyle(document.body).fontFamily.includes("Tone Sans")`)
	page.eval(`(() => { const overlay = document.createElement("button"); overlay.id = "synthetic-host-overlay"; overlay.hidden = true; overlay.textContent = "not owned by Tether"; document.body.append(overlay); return true; })()`)
	page.holds("font is available from this origin", `document.fonts.load('14px "Tone Sans"').then(fonts => fonts.length > 0 && fonts.every(font => font.status === "loaded"))`)
	page.holds("Tone desktop rail", `document.querySelector("#tabs").getBoundingClientRect().width === 82`)
	page.screenshot(filepath.Join(screenshotDir(tester), "tone-list-desktop.png"), 1440, 900)

	page.eval(`document.querySelector("#conv-list a.conv").click(), true`)
	page.until("Tone conversation", `document.getElementById("thread")?.dataset.loaded === "true" && !!document.querySelector(".tone-prompt-composer") && `+still, uiWait)
	page.fill("keep a draft", "#msg", "synthetic Tone draft\nnot sent")
	page.eval(`window.__toneMessage = document.getElementById("msg"); window.__toneThread = document.getElementById("thread"); window.__toneRoute = location.hash; true`)
	page.click("switch to classic", "#ui-switch", "")
	page.until("classic stylesheet isolated", `document.documentElement.dataset.ui === "classic" && !document.querySelector(".tone-btn") && document.getElementById("tone-system").media === "not all"`, uiWait)
	page.holds("switch keeps live controls and route", `document.getElementById("msg") === window.__toneMessage && document.getElementById("thread") === window.__toneThread && document.getElementById("msg").value === "synthetic Tone draft\nnot sent" && location.hash === window.__toneRoute && new URL(location).searchParams.get("ui") === "classic"`)
	page.screenshot(filepath.Join(screenshotDir(tester), "classic-conversation-desktop.png"), 1440, 900)
	page.click("switch back to Tone", "#ui-switch", "")
	page.until("Tone restored", `document.documentElement.dataset.ui === "tone" && document.querySelector("#msg.tone-textarea") && document.querySelector("#thread.tone-chat-thread")`, uiWait)
	page.holds("still the same input", `document.getElementById("msg") === window.__toneMessage && location.hash === window.__toneRoute`)
	page.holds("host overlays are not component-mapped", `document.getElementById("synthetic-host-overlay").className === ""`)
	page.screenshot(filepath.Join(screenshotDir(tester), "tone-conversation-desktop.png"), 1440, 900)

	for _, size := range [][2]int{{960, 600}, {1280, 720}, {1920, 1080}, {390, 844}, {320, 640}, {768, 1024}} {
		page.desktop = size[0] >= 960
		page.viewport(size[0], size[1])
		page.until(fmt.Sprintf("Tone fits %dx%d", size[0], size[1]), `(() => {
		  const composer = document.querySelector("#view .composer").getBoundingClientRect();
		  const scroll = document.querySelector("#view .conversation-scroll").getBoundingClientRect();
		  const toggle = document.getElementById("ui-switch").getBoundingClientRect();
		  return composer.bottom <= innerHeight + 1 && composer.left >= 0 && composer.right <= innerWidth + 1 &&
		    scroll.height > 160 && toggle.right <= innerWidth && toggle.left > 0 && document.documentElement.scrollWidth === innerWidth;
		})()`, uiWait)
	}
	page.viewport(390, 844)
	page.screenshot(filepath.Join(screenshotDir(tester), "tone-conversation-mobile.png"), 390, 844)
	page.holds("mobile title remains a single line", `(() => { const title = document.querySelector(".conv-head h1"); return title.clientHeight <= parseFloat(getComputedStyle(title).lineHeight) + 2; })()`)
	page.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": "dark"}, {"name": "prefers-reduced-motion", "value": "reduce"}}})
	page.until("Tone dark mode follows the system", `document.documentElement.dataset.toneMode === "dark" && getComputedStyle(document.body).backgroundColor === "rgb(17, 17, 16)"`, uiWait)
	page.screenshot(filepath.Join(screenshotDir(tester), "tone-conversation-mobile-dark.png"), 390, 844)
	page.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": "light"}}})

	page.desktop = true
	page.viewport(1440, 900)
	page.eval(`location.hash = "#/new"; true`)
	page.until("Tone new conversation", `!!document.querySelector(".new-chat-form .tone-textarea") && `+still, uiWait)
	page.fill("new conversation draft", "#prompt", "synthetic unsent first message")
	page.eval(`window.__tonePrompt = document.getElementById("prompt"); true`)
	page.click("keep new form on classic", "#ui-switch", "")
	page.holds("new form kept", `document.getElementById("prompt") === window.__tonePrompt && window.__tonePrompt.value === "synthetic unsent first message"`)
	page.click("Tone new form", "#ui-switch", "")
	page.screenshot(filepath.Join(screenshotDir(tester), "tone-new-desktop.png"), 1440, 900)
	page.eval(`document.querySelector(".workspace-trigger").click(); true`)
	page.until("workspace dialog", `!!document.querySelector("dialog[open].tone-dialog-content")`, uiWait)
	page.holds("dialog positioned inside the viewport", `(() => { const box = document.querySelector("dialog[open]").getBoundingClientRect(); return box.left >= 0 && box.top >= 0 && box.right <= innerWidth && box.bottom <= innerHeight; })()`)
	page.screenshot(filepath.Join(screenshotDir(tester), "tone-workspace-dialog.png"), 1440, 900)
	page.eval(`document.querySelector("dialog[open]").dispatchEvent(new Event("cancel", { cancelable: true })); true`)
	page.until("dialog dismissed", `!document.querySelector("dialog[open]")`, uiWait)

	for _, tab := range []string{"device", "runtime", "devices", "accounts", "plugins", "maintenance"} {
		page.eval(`location.hash = "#/tools/` + tab + `"; true`)
		page.until("Tone settings "+tab, `!!document.querySelector("#tools-group-`+tab+`:not([hidden])") && `+still, uiWait)
		page.holds("selected Tone settings tab", `document.querySelector("#settings-tab-`+tab+`").classList.contains("tone-tabs-trigger")`)
		page.screenshot(filepath.Join(screenshotDir(tester), "tone-settings-"+tab+".png"), 1440, 900)
		page.viewport(390, 844)
		page.holds("settings remain in viewport", `document.documentElement.scrollWidth === innerWidth && document.getElementById("ui-switch").getBoundingClientRect().right <= innerWidth`)
		page.screenshot(filepath.Join(screenshotDir(tester), "tone-settings-"+tab+"-mobile.png"), 390, 844)
		page.viewport(1440, 900)
	}
	page.eval(`location.hash = "#/tools/device"; true`)
	page.until("approval preference", `!!document.getElementById("approvals-page") && `+still, uiWait)
	page.click("enable approvals page", "#approvals-page", "")
	page.until("Tone approvals", `document.querySelector("#view").dataset.page === "approvals" && `+still, uiWait)
	page.screenshot(filepath.Join(screenshotDir(tester), "tone-approvals-desktop.png"), 1440, 900)
	page.eval(`location.hash = "#/"; true`)
	page.until("retained list restored", `document.querySelector("#view[data-page=list] #conv-list") && `+still, uiWait)
	page.click("classic retained list", "#ui-switch", "")
	page.until("no Tone classes leaked", `!document.querySelector('[class*="tone-"]') && document.getElementById("tone-system").media === "not all"`, uiWait)
	page.click("Tone again", "#ui-switch", "")
	page.eval(`(() => { const fixture = document.createElement("div"); fixture.id = "tone-regression"; const badge = document.createElement("span"); badge.id = "tone-badge-regression"; badge.className = "badge"; badge.textContent = "state"; const button = document.createElement("button"); button.className = "btn danger"; button.textContent = "synthetic destructive"; fixture.append(badge, button); document.getElementById("view").append(fixture); return true; })()`)
	page.until("dynamic components", `document.querySelector("#tone-badge-regression.tone-badge") && document.querySelector("#tone-regression .tone-btn")`, uiWait)
	page.eval(`document.getElementById("tone-badge-regression").className = "badge bad"; true`)
	page.until("badge remaps after incremental paint", `document.querySelector("#tone-badge-regression.tone-badge")?.dataset.tone === "destructive"`, uiWait)
	for _, palette := range []string{"light", "dark"} {
		page.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": palette}, {"name": "prefers-reduced-motion", "value": "reduce"}}})
		page.until("destructive contrast in "+palette, `(() => {
		  const style = getComputedStyle(document.querySelector("#tone-regression .danger"));
		  const luminance = value => value.match(/[\d.]+/g).slice(0, 3).map(Number).map(channel => { const linear = channel / 255; return linear <= 0.04045 ? linear / 12.92 : ((linear + 0.055) / 1.055) ** 2.4; }).reduce((total, channel, index) => total + channel * [0.2126, 0.7152, 0.0722][index], 0);
		  const ink = luminance(style.color), paper = luminance(style.backgroundColor);
		  return (Math.max(ink, paper) + 0.05) / (Math.min(ink, paper) + 0.05) >= 4.5;
		})()`, uiWait)
	}
	page.eval(`document.getElementById("tone-regression").remove(); true`)
	page.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": "light"}}})

	if _, err := call(tester, page.n, actionConfirmSubmit, `{"id":"tone-confirm","source":"synthetic","title":"确认发送测试摘要","summary":"只使用合成数据","body":"## 内容\n这是测试确认页。\n\n### 详情\n可展开内容。","draft":"synthetic confirm draft","editable":true,"expires_in":600}`); err != nil {
		tester.Fatal(err)
	}
	page.eval(`location.hash = "#/confirm/tone-confirm"; true`)
	page.until("Tone confirmation draft", `!!document.querySelector(".confirm-draft.tone-textarea") && `+still, uiWait)
	page.fill("edit confirmation draft", ".confirm-draft", "synthetic edited draft")
	page.eval(`window.__toneConfirm = document.querySelector(".confirm-draft"); true`)
	page.click("keep confirmation on classic", "#ui-switch", "")
	page.holds("confirmation edits survived", `document.querySelector(".confirm-draft") === window.__toneConfirm && window.__toneConfirm.value === "synthetic edited draft"`)
	page.click("Tone confirmation again", "#ui-switch", "")
	page.screenshot(filepath.Join(screenshotDir(tester), "tone-confirm-desktop.png"), 1440, 900)
	submitNotice(tester, page.n, "tone-notice", "synthetic", "测试通知已完成", "## 结果\n这是合成通知。\n\n### 更多信息\n没有真实业务数据。")
	page.eval(`location.hash = "#/notice/tone-notice"; true`)
	page.until("Tone notice", `document.querySelector("#view").dataset.page === "notice" && document.querySelector("#view").textContent.includes("测试通知已完成") && `+still, uiWait)
	page.screenshot(filepath.Join(screenshotDir(tester), "tone-notice-desktop.png"), 1440, 900)
	page.eval(`location.hash = "#/codex/codex-00"; true`)
	page.until("conversation for share sheet", `!!document.getElementById("share-open") && `+still, uiWait)
	page.openModelChoice("model-chip")
	page.until("one selected model check", `!document.querySelector(".model-current") && document.querySelectorAll('.model-option[aria-selected="true"] .model-check').length === 1`, uiWait)
	page.desktop = false
	page.viewport(390, 844)
	for _, palette := range []string{"light", "dark"} {
		page.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": palette}}})
		time.Sleep(350 * time.Millisecond)
		page.until("current effort remains visibly selected "+palette, `(() => {
		  const selected = document.querySelector(".effort-stop[aria-pressed=true]");
		  const other = document.querySelector(".effort-stop[aria-pressed=false]");
		  return selected?.textContent === "高" && selected.classList.contains("is-current") &&
		    getComputedStyle(selected).backgroundColor !== getComputedStyle(other).backgroundColor;
		})()`, uiWait)
		page.screenshot(filepath.Join(screenshotDir(tester), "tone-model-dialog-"+palette+".png"), 390, 844)
	}
	page.click("choose a different effort", ".effort-stop", "中")
	page.until("changed effort remains visibly selected", `document.querySelector(".effort-stop[aria-pressed=true]")?.textContent === "中"`, uiWait)
	page.eval(`document.querySelector("#model-dialog").dispatchEvent(new Event("cancel", { cancelable: true })); true`)
	page.until("model dialog dismissed", `!document.querySelector("#model-dialog[open]")`, uiWait)
	page.desktop = true
	page.viewport(1440, 900)
	page.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": "light"}}})
	page.until("desktop panes restored after model dialog", `document.querySelector("#stack[data-sidebar] > #view[data-pane=main] #share-open") && document.documentElement.dataset.toneMode === "light" && !document.getElementById("model-dialog") && `+still, uiWait)
	page.click("open share sheet", "#share-open", "")
	page.until("Tone share sheet", `document.querySelector("#share-sheet.tone-dialog-content")?.open === true`, uiWait)
	page.screenshot(filepath.Join(screenshotDir(tester), "tone-share-desktop.png"), 1440, 900)
	page.click("close share sheet", "#share-close", "")
	page.until("share sheet dismissed", `!document.getElementById("share-sheet")`, uiWait)
	page.clean("Tone routes and switching")

	page.navigate(page.url + "?ui=classic#/")
	page.until("explicit classic beats saved Tone", `document.documentElement.dataset.ui === "classic" && !!document.querySelector("#conv-list")`, uiWait)
	page.navigate(page.url + "?ui=tone#/")
	page.until("explicit Tone selected", `document.documentElement.dataset.ui === "tone" && !!document.querySelector("#conv-list")`, uiWait)
	page.navigate(page.url + "?mode-test=saved#/")
	page.until("saved Tone without mode query", `document.documentElement.dataset.ui === "tone" && !!document.querySelector("#conv-list")`, uiWait)
	page.until("service worker controls the shell", `!!navigator.serviceWorker.controller`, uiWait)
	page.call("Network.emulateNetworkConditions", map[string]any{"offline": true, "latency": 0, "downloadThroughput": 0, "uploadThroughput": 0})
	page.navigate(page.url + "?ui=classic#/")
	page.until("classic cold shell works offline", `document.documentElement.dataset.ui === "classic" && !!document.querySelector("#ui-switch")`, uiWait)
	page.navigate(page.url + "?ui=tone#/")
	page.until("Tone cold shell works offline", `document.documentElement.dataset.ui === "tone" && !!document.querySelector("#ui-switch.tone-btn") && getComputedStyle(document.body).backgroundColor === "rgb(247, 247, 245)"`, uiWait)
	page.call("Network.emulateNetworkConditions", map[string]any{"offline": false, "latency": 0, "downloadThroughput": -1, "uploadThroughput": -1})
}

func TestPWAToneURLAndStorage(tester *testing.T) {
	server := httptest.NewServer(web.Handler())
	tester.Cleanup(server.Close)
	page := launchBrowser(tester, findBrowser(tester)).openPage(tester)
	page.desktop = true
	page.viewport(1440, 900)
	page.navigate(server.URL + "/?ui=tone#/pair")
	page.until("unpaired Tone form", `!!document.querySelector("#code.tone-input")`, uiWait)
	page.screenshot(filepath.Join(screenshotDir(tester), "tone-pair-desktop.png"), 1440, 900)
	page.desktop = false
	toneMobile(page, "pair", `box(one("#code")).height>=44 && font(one("#code"))===16 && hit(one("#view button[type=submit]"))`)
	page.viewport(390, 844)
	page.fill("keep pairing form", "#code", "12345678")
	page.click("switch the pairing form", "#ui-switch", "")
	if !page.holds(`document.getElementById("code").value === "12345678" && document.documentElement.dataset.ui === "classic"`) {
		tester.Fatal("pairing form was lost during the UI switch")
	}
	page.call("Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": `Object.defineProperty(window, "localStorage", { get() { throw new DOMException("synthetic storage denial", "SecurityError"); } });`})
	for _, mode := range []string{"tone", "classic"} {
		page.navigate(server.URL + "/?ui=" + mode + "#/pair")
		page.until("mode works without storage", `document.documentElement.dataset.ui === "`+mode+`" && document.getElementById("ui-switch")?.getBoundingClientRect().width > 0`, uiWait)
	}
}

func TestPWAToneSettingsContrast(tester *testing.T) {
	page := navPage(tester)
	page.navigate(page.url + "?ui=tone#/tools/device")
	page.until("push preference controls", `document.querySelectorAll(".push-checks input:checked").length === 4 && `+still, uiWait)
	for _, palette := range []string{"light", "dark"} {
		page.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": palette}}})
		time.Sleep(350 * time.Millisecond)
		page.until("checked indicator contrast "+palette, `(() => {
		  const control = document.querySelector(".push-checks input:checked");
		  const track = control.nextElementSibling;
		  const style = getComputedStyle(track);
		  const ink = getComputedStyle(track.querySelector('.switch-thumb')).backgroundColor;
		  const luminance = value => value.match(/[\d.]+/g).slice(0, 3).map(Number).map(channel => { const linear = channel / 255; return linear <= 0.04045 ? linear / 12.92 : ((linear + 0.055) / 1.055) ** 2.4; }).reduce((total, channel, index) => total + channel * [0.2126, 0.7152, 0.0722][index], 0);
		  const foreground = luminance(ink), background = luminance(style.backgroundColor);
		  return (Math.max(foreground, background) + 0.05) / (Math.min(foreground, background) + 0.05) >= 3;
		})()`, uiWait)
		page.eval(`document.querySelector(".push-checks").scrollIntoView({block:"center"}); true`)
		page.screenshot(filepath.Join(screenshotDir(tester), "tone-settings-checks-"+palette+".png"), 390, 844)
	}
	page.click("classic switch", "#ui-switch", "")
	page.holds("classic keeps the native switch state", `document.querySelectorAll('.push-checks input[role=switch]:checked').length===4&&getComputedStyle(document.querySelector('.push-checks .switch-track')).width==='32px'`)
	page.click("Tone switch", "#ui-switch", "")
	page.eval(`location.hash = "#/tools/runtime"; true`)
	page.until("computer settings", `document.querySelector("#tools-group-runtime")?.checkVisibility() && `+still, uiWait)
	page.holds("nested computer settings have no outer frame", `["question-wait", "origin-fallback"].every(id => getComputedStyle(document.getElementById(id)).borderTopWidth === "0px") && [...document.querySelectorAll(".patch-alert")].every(alert => getComputedStyle(alert).borderLeftWidth === "0px")`)
	page.click("built-in plugins", "#settings-tab-plugins", "")
	page.until("plugin settings", `document.querySelector("#tools-group-plugins")?.checkVisibility() && `+still, uiWait)
	checkExtensions := func() {
		tester.Helper()
		page.holds("extension switches retain their geometry and readable labels", `(() => {
	  const controls = [...document.querySelectorAll(".patch-check")];
	  return controls.length === 4 && controls.every(control => {
	    const box = control.querySelector(".switch-track").getBoundingClientRect();
	    const bounds = control.getBoundingClientRect();
	    return control.getAttribute('role')==='switch' && !control.classList.contains("tone-btn") && control.classList.contains("tone-switch-control") &&
	      box.width === 32 && box.height === 20 && bounds.width >= 44 && bounds.height >= 44 &&
	      getComputedStyle(control.closest(".motion-setting-row")).opacity === "1";
	  });
    })()`)
	}
	checkExtensions()
	page.desktop = true
	page.viewport(1440, 900)
	checkExtensions()
	page.eval(`document.getElementById("view").scrollTop = 0; true`)
	for _, palette := range []string{"light", "dark"} {
		page.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": palette}}})
		time.Sleep(350 * time.Millisecond)
		page.screenshot(filepath.Join(screenshotDir(tester), "tone-settings-plugins-"+palette+".png"), 1440, 900)
	}
	page.desktop = false
	page.viewport(390, 844)
	page.eval(`location.hash = "#/devices"; true`)
	page.until("device warning", `!!document.querySelector(".device-problem") && `+still, uiWait)
	for _, palette := range []string{"light", "dark"} {
		page.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": palette}}})
		time.Sleep(350 * time.Millisecond)
		page.until("device warning text contrast "+palette, `(() => {
		  const warning = document.querySelector(".device-problem");
		  const luminance = value => value.match(/[\d.]+/g).slice(0, 3).map(Number).map(channel => { const linear = channel / 255; return linear <= 0.04045 ? linear / 12.92 : ((linear + 0.055) / 1.055) ** 2.4; }).reduce((total, channel, index) => total + channel * [0.2126, 0.7152, 0.0722][index], 0);
		  const ink = luminance(getComputedStyle(warning).color);
		  const paper = luminance(getComputedStyle(warning.closest(".device-computer")).backgroundColor);
		  return (Math.max(ink, paper) + 0.05) / (Math.min(ink, paper) + 0.05) >= 4.5;
		})()`, uiWait)
		page.screenshot(filepath.Join(screenshotDir(tester), "tone-devices-warning-"+palette+".png"), 390, 844)
	}
	page.clean("Tone settings contrast")
}

func TestPWAToneMobileNodeSwitch(t *testing.T) {
	relay, nodes := startRelayRig(t, "desk-a", "desk-b")
	page := openRelayPage(t)
	for i, node := range nodes {
		pairByLink(t, page, "http://"+relay.addr+"/?ui=tone", node, i == 0)
	}
	page.until("paired header", `!document.getElementById("node-switch").hidden && `+still, uiWait)
	toneMobile(page, "nodes", `(() => {
      const device=one("#node-switch"), toggle=one("#ui-switch");
      return hit(device) && box(device).right+4<=box(toggle).left && box(device).left>=box(one(".brand")).right &&
        Math.abs(box(device).top-box(toggle).top)<1;
    })()`)
	page.viewport(320, 568)
	page.click("open device menu", "#node-switch", "")
	page.until("two devices", `document.querySelectorAll("#node-menu:not([hidden]) .node").length===2`, uiWait)
	toneMobile(page, "node-menu", `(() => {
      const rows = all("#node-menu .node"), selected = one('#node-menu [aria-current="true"]');
      const normal = rows.find(row=>row!==selected);
      return rows.length===2 && selected && normal && getComputedStyle(selected).backgroundColor!==getComputedStyle(normal).backgroundColor &&
        rows.every(row=>box(row).height>=52 && hit(row)) && box(rows[0]).bottom<=box(rows[1]).top && hit(one("#node-menu .row a"));
    })()`)
	page.click("choose the other computer", `#node-menu .node:not([aria-current])`, "")
	page.until("menu closes and the active computer changes", `document.getElementById("node-menu").hidden && document.querySelector("#node-switch .name").textContent==="desk-a"`, uiWait)
	page.clean("mobile device menu")
}
