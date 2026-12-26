//go:build uicheck

package node

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/protocol"
)

func TestPWAApprovalInbox(tester *testing.T) {
	page := pairedHostsPage(tester)
	window := newQuestionWindow(tester, page.n)
	page.eval(`localStorage.setItem("tether.ui.approvals","on"); true`)
	page.navigate(page.url + "?ui=classic#/approvals")
	page.until("empty inbox", `document.querySelector('#approvals-empty')?.hidden===false && document.documentElement.dataset.conn==='online' && `+still, uiWait)
	reads := page.asked("conversation.read")
	window.ask(yesNoForm("question-only"))
	for _, kind := range []string{"stopped", "network", "billing", "quota", "unknown"} {
		page.emit(uiConv, map[string]any{"type": "interrupt", "action": "notify", "class": kind, "card_id": kind, "text": "synthetic " + kind})
	}
	page.emit(uiConv, map[string]any{"type": "approval", "card_id": "command", "text": "go test ./web"})
	page.emit(uiConv, map[string]any{"type": "interrupt", "action": "notify", "class": "model-terms", "card_id": "terms", "text": "确认模型协议"})
	const two = `document.querySelectorAll('.approval-entry').length===2 && document.querySelectorAll('.approval-pick').length===2 && document.querySelector('#tabs .badge')?.textContent==='2' && document.querySelector('.approval-tab span')?.textContent==='2'`
	page.until("only approvals pending", two, uiWait)
	const fits = `(() => {
 const box=document.querySelector('#attention'),rows=[...box.querySelectorAll('.approval-entry')],shown=rows.filter(row=>row.getClientRects().length);
 if(!rows.length||box.dataset.deck||box.querySelector('.deck')||getComputedStyle(box).boxShadow!=='none'||box.scrollWidth>box.clientWidth+1||document.querySelector('#view').scrollWidth>document.querySelector('#view').clientWidth+1)return false;
 if(shown.some(row=>row.scrollWidth>row.clientWidth+1||getComputedStyle(row).boxShadow!=='none'))return false;
 const queue=document.querySelector('.approval-queue').getBoundingClientRect();
 if(innerWidth<691)return !queue.width&&shown.length===rows.length&&shown.slice(1).every((row,index)=>row.getBoundingClientRect().top>=shown[index].getBoundingClientRect().bottom-1);
 return shown.length===1&&queue.width>=195&&queue.right<=shown[0].getBoundingClientRect().left+1&&shown[0].getBoundingClientRect().width>=300;
 })()`
	for _, mode := range []string{"classic", "tone"} {
		if mode == "tone" {
			page.click("switch", "#ui-switch", "")
		}
		for _, width := range []int{1280, 799, 694, 691, 690, 390, 320} {
			page.desktop = width > 390
			page.viewport(width, 824)
			page.eval(toneLayoutReady)
			page.until(fmt.Sprintf("%s at %d", mode, width), two+` && `+fits, uiWait)
			page.holds("approval actions only", `!document.querySelector('.approval-question')&&!/synthetic|等你回答|对话中断/.test(document.querySelector('#attention').textContent)&&document.querySelectorAll('.approval-entry .primary').length===2`)
			if width == 799 || width == 390 {
				page.screenshot(filepath.Join(screenshotDir(tester), fmt.Sprintf("inbox-%s-%d.png", mode, width)), width, 824)
			}
		}
	}
	if got := page.asked("conversation.read"); got != reads {
		tester.Fatalf("excluded question triggered preview: before=%d after=%d", reads, got)
	}
	page.emit(uiConv, map[string]any{"type": "interrupt", "action": "notify", "class": "approval", "card_id": "molten-command", "text": "Molten 审批摘要"})
	page.until("Molten approval keeps its conversation action", `document.querySelectorAll('.approval-entry').length===3&&document.querySelector('#tabs .badge')?.textContent==='3'&&[...document.querySelectorAll('.approval-entry')].some(card=>card.textContent.includes('Molten 审批摘要')&&card.querySelector('.card-open')&&card.querySelectorAll('button').length===1&&!card.querySelector('.primary'))`, uiWait)
	page.emit(uiConv, map[string]any{"type": "interrupt", "action": "answered", "card_id": "molten-command"})
	page.until("Molten approval settled", two, uiWait)
	page.desktop = true
	page.viewport(799, 824)
	page.click("select terms", `.approval-pick:last-child`, "")
	page.emit(uiConv, map[string]any{"type": "approval", "card_id": "later", "text": "go test ./internal/node"})
	page.until("selection stays", `document.querySelectorAll('.approval-entry').length===3&&document.querySelector('.approval-entry[data-selected]')?.textContent.includes('确认模型协议')`, uiWait)
	page.click("ignore terms", `[data-selected] .approval-ignore`, "")
	page.until("approval receipt only", two+`&&document.querySelectorAll('.approval-result').length===1&&document.querySelector('.approval-result')?.textContent.includes('已忽略')`, uiWait)
	page.click("history", `.approval-tab:last-child`, "")
	page.holds("history hides pending controls", `!document.querySelector('#attention').getClientRects().length&&!document.querySelector('.approval-result button')`)
	page.click("settings", `#tabs [data-tab="tools"]`, "")
	page.until("switch ready", `!!document.querySelector('#approvals-page')`, uiWait)
	page.click("turn off inbox", "#approvals-page", "")
	page.until("original strip keeps all notices", `document.querySelectorAll('#attention .deck > .card').length===8&&!document.querySelector('#attention').hidden&&document.querySelector('#tabs [data-tab=approvals]').hidden`, uiWait)
	page.click("turn inbox back on", "#approvals-page", "")
	page.until("filter after remount", two+`&&`+fits, uiWait)
	for _, id := range []string{"command", "later"} {
		page.emit(uiConv, map[string]any{"type": "interrupt", "action": "answered", "card_id": id})
	}
	const empty = `!document.querySelector('.approval-entry')&&!document.querySelector('#tabs .badge')&&document.querySelector('.approval-tab span')?.textContent==='0'&&document.querySelector('#approvals-empty')?.hidden===false`
	page.until("states alone stay empty", empty, uiWait)
	if page.asked("cursor.ask.respond") != 0 || page.asked("agent.continue") != 0 {
		tester.Fatal("filtering performed a conversation action")
	}
	page.open("#/c/" + uiConv)
	page.until("question stays in conversation", `!!document.querySelector('#asks [data-ask="question-only"] .ask-option')&&!document.querySelector('#tabs .badge')`, uiWait)
	page.click("answer in conversation", `#asks .ask-option`, "Yes")
	page.click("submit answer", `#asks .ask-go`, "提交")
	page.until("conversation answer succeeds", `!document.querySelector('#asks [data-ask="question-only"]')&&!!document.querySelector('.ask-done[data-ask="question-only"]')`, uiWait)
	page.open("#/approvals")
	page.until("answer stays outside approval history", empty+`&&document.querySelectorAll('.approval-result').length===1`, uiWait)
	page.clean("approval inbox")
}

func TestPWAApprovalInboxDecisions(tester *testing.T) {
	page := pairedHostsPage(tester)
	page.eval(`localStorage.setItem("tether.ui.approvals","on"); true`)
	page.navigate(page.url + "?ui=tone#/approvals")
	page.until("ready", `document.querySelector('#approvals-empty')?.hidden===false&&document.documentElement.dataset.conn==='online'&&`+still, uiWait)
	replies := make(chan error, 1)
	defer close(replies)
	page.n.Handle("approval.answer", func(ctx context.Context, _ Caller, _ json.RawMessage) (any, error) {
		select {
		case err := <-replies:
			return map[string]any{"sent": true}, err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	command := map[string]any{"type": "approval", "card_id": "demo-command", "text": "go test ./web"}
	page.emit(uiConv, command)
	page.until("command", `!!document.querySelector('.approval-entry .primary')`, uiWait)
	page.click("allow", ".approval-entry .primary", "允许")
	const locked = `document.querySelectorAll('.approval-entry button:disabled').length===3`
	page.until("all decisions locked", locked, uiWait)
	page.emit(uiConv, command)
	page.eval(`document.querySelectorAll('.approval-entry button').forEach(button=>button.click());true`)
	replies <- protocol.NewError(protocol.CodeBadRequest, "synthetic failure")
	page.until("can retry", `document.querySelectorAll('.approval-entry button:enabled').length===3&&!document.querySelector('.approval-result')`, uiWait)
	if got := page.asked("approval.answer"); got != 1 {
		tester.Fatalf("one answer, got %d", got)
	}
	page.click("retry", ".approval-entry .primary", "允许")
	page.until("retry locked", locked, uiWait)
	page.emit(uiConv, map[string]any{"type": "approval", "card_id": "demo-command", "text": "go test ./internal/node"})
	page.until("new approval keeps lock", locked+`&&document.querySelector('.approval-entry .body')?.textContent==='go test ./internal/node'`, uiWait)
	replies <- nil
	page.until("late reply keeps newer approval", `document.querySelectorAll('.approval-entry button:enabled').length===3&&!document.querySelector('.approval-result')`, uiWait)
	page.click("allow new approval", ".approval-entry .primary", "允许")
	replies <- nil
	page.until("only approval receipt", `document.querySelectorAll('.approval-result').length===1&&document.querySelector('.approval-result').textContent.includes('已允许')&&!document.querySelector('.approval-entry')&&!document.querySelector('#tabs .badge')`, uiWait)
	page.clean("slow approval decisions")
}

func TestPWAApprovalInboxSettlement(tester *testing.T) {
	page := pairedHostsPage(tester)
	page.eval(`localStorage.setItem("tether.ui.approvals","on"); true`)
	var calls atomic.Int32
	page.n.Handle("confirm.list", func(context.Context, Caller, json.RawMessage) (any, error) {
		if calls.Add(1) > 1 {
			return nil, protocol.NewError(protocol.CodeBadRequest, "synthetic refresh failure")
		}
		return map[string]any{"requests": []map[string]any{
			{"id": "test:pending", "title": "待确认的改动", "source": "tether-auth", "state": "pending", "summary": "确认摘要"},
			{"id": "test:app", "title": "应用主动确认", "source": "synthetic-app", "state": "pending", "summary": "应用确认摘要"},
			{"id": "test:done", "title": "已完成的改动", "source": "test", "state": "approved", "settled": time.Now().UnixMilli()},
		}}, nil
	})
	page.navigate(page.url + "?ui=classic#/approvals")
	page.until("confirmations from both sources", `document.querySelectorAll('.approval-entry').length===2&&document.querySelector('.approval-result')?.textContent.includes('已同意')&&document.querySelector('#tabs .badge')?.textContent==='2'&&document.querySelectorAll('.approval-entry .card-open').length===2`, uiWait)
	for _, id := range []string{"test:pending", "test:app"} {
		page.n.EmitData("confirm.changed", "", map[string]any{"id": id, "state": "approved"})
	}
	page.until("settlement survives refresh failure", `window.__tetherActions.filter(action=>action==='confirm.list').length>=2&&!document.querySelector('#tabs .badge')&&!document.querySelector('.approval-entry')&&!document.querySelector('#approvals-empty').hidden`, uiWait)
	page.clean("confirmation settlement")
}
