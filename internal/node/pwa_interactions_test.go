//go:build uicheck

package node

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/protocol"
)

// Use a real browser and the local synthetic node, not a paired desktop.
func TestPWAWorkspaceAndTabs(t *testing.T) {
	p := pairedHostsPage(t)
	p.desktop = true
	p.viewport(1009, 822)
	rows := make([]map[string]any, 22)
	for i := range rows {
		rows[i] = map[string]any{"id": fmt.Sprintf("synthetic-%02d", i), "title": fmt.Sprintf("项目 %02d", i), "workspace": fmt.Sprintf("/synthetic/%sfolder-%02d", strings.Repeat("projects/", 8), i), "updated_at": time.Now().UnixMilli() - int64(i*1000)}
	}
	p.lookList("conversations.list", func() []map[string]any { return rows })
	if _, err := call(t, p.n, actionConfirmSubmit, `{"id":"ui-badge","source":"synthetic","title":"确认操作","summary":"测试","body":"合成内容","draft":"示例草稿","editable":true,"expires_in":600}`); err != nil {
		t.Fatal(err)
	}
	p.eval(`localStorage.setItem("tether.ui.approvals","on"); true`)
	p.navigate(p.url + "?ui=classic#/")
	p.until("approval count", `document.querySelector('#tabs [data-tab="approvals"] .badge')?.textContent === "1" && !!document.querySelector("#list-hosts") && `+still, uiWait)
	p.pickHost("active")
	p.click("next time range", "#recent-window", "")
	p.until("one day", `document.getElementById("recent-window")?.textContent==="24小时"`, uiWait)
	p.eval(watchNavJS)
	p.click("new tab", `#tabs [data-tab="new"]`, "")
	const loaded = `document.querySelector("#view[data-page=new] #ws")?.options.length===24 && !document.querySelector("dialog[open]") && ` + still
	p.until("new workspace list", loaded, uiWait)
	for _, mode := range []string{"classic", "tone"} {
		if mode == "tone" {
			p.click("change theme", "#ui-switch", "")
		}
		p.eval(toneLayoutReady)
		p.holds("theme and switch", `document.documentElement.dataset.ui===`+jsonString(mode)+` && !!document.querySelector("#ui-switch svg")`)
		for _, w := range []int{1009, 1280} {
			p.viewport(w, 822)
			p.eval(toneLayoutReady)
			p.holds("badge attached to icon and actions share a row", `(() => {
    const box=s=>document.querySelector(s).getBoundingClientRect(), icon=box('[data-tab="approvals"] .ui-icon'), badge=box('#tabs .badge');
    const rail=box('.list-hosts-shell'),hours=box('#recent-window'),refresh=box('.refresh-list'),head=box('.list-head');
    return badge.top<icon.top && badge.right>icon.right && badge.bottom<=icon.bottom && badge.height>=14 &&
      rail.right<=hours.left+1 && hours.right<=refresh.left+1 && refresh.right<=head.right+1 && rail.width>96 &&
      Math.abs(rail.y+rail.height/2-hours.y-hours.height/2)<2 && Math.abs(hours.y+hours.height/2-refresh.y-refresh.height/2)<2;
   })()`)
			p.holds("large badge stays clear of label", `(() => {
    const a=document.querySelector('#tabs [data-tab="approvals"]'),b=a.querySelector('.badge'),saved=b.textContent;
    b.textContent='99+'; b.setAttribute('data-wide',''); const r=document.createRange();r.selectNodeContents(a.lastChild);
    const text=r.getBoundingClientRect(),tag=b.getBoundingClientRect(),rail=document.querySelector('#tabs').getBoundingClientRect();
    b.removeAttribute('data-wide');b.textContent=saved;
    return tag.right<=rail.right && (tag.right<=text.left || tag.bottom<=text.top);
   })()`)
			p.click("workspace", "#workspace-trigger", "")
			p.until("anchored popover", `(() => {
    const d=document.querySelector('#workspace-dialog[open]'),list=d?.querySelector('.workspace-choices');if(!d || d.matches(':modal'))return false;
    const r=d.getBoundingClientRect(),a=document.querySelector('#workspace-trigger').getBoundingClientRect();
    return !d.querySelector('.workspace-dialog-head').getClientRects().length && Math.abs(r.top-a.bottom-4)<1 && Math.abs(r.left-a.left)<1 && Math.abs(r.width-a.width)<1 && r.height<=357 && r.bottom<=innerHeight && list.scrollHeight>list.clientHeight && d.scrollWidth<=d.clientWidth+1;
   })()`, uiWait)
			p.screenshot(filepath.Join(screenshotDir(t), fmt.Sprintf("interaction-%s-%d.png", mode, w)), w, 822)
			pressKey(p.cdpPage, "End", "End", 35)
			p.until("last folder visible", `document.activeElement?.title.endsWith("folder-21") && document.querySelector(".workspace-choices").scrollTop>0`, uiWait)
			pressKey(p.cdpPage, "Escape", "Escape", 27)
			p.until("escape restored focus", loaded+` && document.activeElement.id==="workspace-trigger"`, uiWait)
			p.click("open again", "#workspace-trigger", "")
			p.click("trigger toggles off", "#workspace-trigger", "")
			p.until("toggled off", loaded, uiWait)
			p.click("open again", "#workspace-trigger", "")
			p.eval(`document.getElementById("prompt").focus(); true`)
			p.until("focus outside stays outside", loaded+` && document.activeElement.id==="prompt"`, uiWait)
		}
		p.click("open before change of layout", "#workspace-trigger", "")
		p.desktop = false
		for _, size := range [][2]int{{320, 568}, {375, 812}, {390, 844}} {
			w, h := size[0], size[1]
			p.viewport(w, h)
			p.eval(toneLayoutReady)
			p.until("previous dropdown removed", loaded, uiWait)
			p.click("phone workspace", "#workspace-trigger", "")
			p.until("compact modal scrolls internally", `(() => {
    const d=document.querySelector('#workspace-dialog:modal'),list=d?.querySelector('.workspace-choices');if(!d)return false;
    const r=d.getBoundingClientRect();return r.height<=Math.min(480,innerHeight*.64)+1 && r.left>=0 && r.right<=innerWidth && list.clientHeight>70 && list.scrollHeight>list.clientHeight && d.scrollWidth<=d.clientWidth+1 && d.querySelector('.workspace-browse').getBoundingClientRect().bottom<=r.bottom;
   })()`, uiWait)
			p.screenshot(filepath.Join(screenshotDir(t), fmt.Sprintf("interaction-%s-%d.png", mode, w)), w, h)
			p.click("close", "#workspace-dialog .icon-button", "")
			p.until("closed", loaded, uiWait)
		}
		p.desktop = true
		p.viewport(1009, 822)
		p.eval(toneLayoutReady)
		p.click("open before tab switch", "#workspace-trigger", "")
		p.click("outside to approvals", `#tabs [data-tab="approvals"]`, "")
		p.until("closed on navigation", `!!document.querySelector("#view[data-page=approvals]") && !document.querySelector("#workspace-dialog") && `+still, uiWait)
		p.eval(`for(const tab of ["tools","new","list","approvals","new"]) document.querySelector('#tabs [data-tab="'+tab+'"]').click(); true`)
		p.until("last route wins", loaded, uiWait)
		p.eval(`for(const tab of ["list","approvals","tools"]) document.querySelector('#tabs [data-tab="'+tab+'"]').click(); true`)
		p.until("last tab wins across history traversal", `!!document.querySelector('#view[data-page=tools]') && `+still, uiWait)
		p.click("back to new", `#tabs [data-tab="new"]`, "")
		p.until("new form again", loaded, uiWait)
		p.holds("no desktop stack slides or full screen swap", `!window.__navs.length && !document.documentElement.dataset.vt && !document.querySelector('#stack [data-role=moving]')`)
	}
	p.clean("workspace popover and tabs")
}

func TestPWALaunchPreview(t *testing.T) {
	p := pairedHostsPage(t)
	p.grants([]capability.Action{capability.CodexConversationNew}, nil)
	p.desktop = true
	p.viewport(1009, 822)
	newModelHosts(p, map[string]map[string]any{
		"cursor.models": {"": cursorModelsAnswer("")},
		"codex.models":  {"": codexModelsAnswer("", ""), hostCodexA: codexModelsAnswer("gpt-6-astra", "high")},
	})
	replies := make(chan bool, 3)
	defer close(replies)
	var starts atomic.Int32
	p.n.Handle("codex.conversation.new", func(ctx context.Context, _ Caller, _ json.RawMessage) (any, error) {
		starts.Add(1)
		select {
		case ok := <-replies:
			if !ok {
				return nil, protocol.NewError(protocol.CodeUnavailable, "synthetic failure")
			}
			return map[string]any{"conversation": hostCodexA}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	const prompt = "整理最近的改动，按模块列出待办。"
	p.rig.mu.Lock()
	p.rig.history[hostCodexA] = []db.Bubble{{RowID: 1, ID: "user-1", Role: "user", Text: prompt, CreatedAt: time.Now().UnixMilli()}}
	p.rig.mu.Unlock()
	prepare := func() {
		t.Helper()
		p.click("new tab", `#tabs [data-tab="new"]`, "")
		p.until("form", `!!document.querySelector("#view[data-page=new] #prompt") && `+still, uiWait)
		p.eval(`(() => { const host=document.querySelector("#new-host");host.value="codex";host.dispatchEvent(new Event("change",{bubbles:true}));return true; })()`)
		p.until("folders", `!!document.querySelector('#ws option[value="/synthetic/codex-app"]')`, uiWait)
		p.click("workspace", "#workspace-trigger", "")
		p.click("choose project", `.workspace-option[data-value="/synthetic/codex-app"]`, "")
		p.until("chosen", `document.getElementById("ws").value==="/synthetic/codex-app"`, uiWait)
		p.fill("prompt", "#prompt", prompt)
	}
	send := func() {
		t.Helper()
		p.click("send", ".new-chat-form button[type=submit]", "")
		p.until("optimistic thread", `document.querySelector(".launch-preview .bubble.user")?.textContent===`+jsonString(prompt)+` && !!document.querySelector(".launch-status") && !document.querySelector(".new-chat-form").getClientRects().length`, uiWait)
	}
	prepare()
	send()
	p.eval(`document.querySelector(".new-chat-form").requestSubmit();true`)
	p.screenshot(filepath.Join(screenshotDir(t), "launch-preview.png"), 1009, 822)
	replies <- false
	p.until("failed launch restores draft, project and focus", `document.activeElement.id==="prompt" && document.getElementById("prompt").value===`+jsonString(prompt)+` && document.getElementById("ws").value==="/synthetic/codex-app" && !document.querySelector(".launch-preview")`, uiWait)
	send()
	replies <- true
	p.until("normal conversation, no duplicate prompt", `location.hash==="#/codex/`+hostCodexA+`" && document.querySelector("#thread")?.dataset.loaded==="true" && document.querySelectorAll("#thread .bubble.user").length===1 && !document.querySelector("[data-echo],.launch-preview") && !!document.querySelector(".composer")`, uiWait)
	p.until("new host active", listHostOn("codex")+` && !!document.querySelector("#model-chip:not([hidden])")`, uiWait)
	p.holds("successful retry has no error toast", `!document.querySelector('#toast[data-kind=error]:not([hidden])')`)
	p.screenshot(filepath.Join(screenshotDir(t), "launch-ready.png"), 1009, 822)
	if starts.Load() != 2 || p.asked("codex.conversation.new") != 2 {
		t.Fatal("duplicate submission")
	}
	prepare()
	send()
	p.eval(`window.__pendingForm=document.querySelector('.new-chat-form'); true`)
	p.click("leave while waiting", `#tabs [data-tab="tools"]`, "")
	replies <- true
	p.until("late success does not navigate", `window.__pendingForm.querySelector('button[type=submit]').dataset.state==="success" && !!document.querySelector('#view[data-page="tools"]') && !document.querySelector('.launch-preview')`, uiWait)
	p.clean("optimistic launch")
}
