//go:build uicheck

package node

import (
	"context"
	"encoding/json"
	"strconv"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/capability"
)

// TestPWATurnEndDropsLiveLineAndShowsChild: a turn that has ended drops the
// live line at once. A subagent that is still running is shown, and that
// hand-off is not 已停止. A real interrupt with no child still is.
func TestPWATurnEndDropsLiveLineAndShowsChild(t *testing.T) {
	p := pairedHostsPage(t)
	stub := &moltenStub{page: moltenThread("molten", "turn-1", nil)}
	openRunningMolten(t, stub, p)
	p.until("the live line", liveSays("处理中", ""), uiWait)
	child := map[string]any{"id": "c1", "title": "Synthetic child", "status": "Checking assets", "generating": true}
	ended := moltenQuiet()
	ended["subagents"] = []any{child}
	stub.setPage(ended)
	p.emit(uiConv, map[string]any{
		"type": "cursor_molten", "generating": false, "turn_ended": true, "reason": "interrupted",
		"subagents": []any{child},
	})
	p.until("the line is gone and the child stays", `document.getElementById("live").hidden && !document.querySelector("#thread .turn-stopped") && document.querySelector("#subagents .subagent-title")?.textContent === "Synthetic child" && document.querySelector("#subagents .subagent-status")?.textContent === "Checking assets"`, uiWait)
	quiet := moltenQuiet()
	quiet["subagents"] = []any{}
	stub.setPage(quiet)
	p.emit(uiConv, map[string]any{
		"type": "cursor_molten", "generating": false, "turn_ended": true, "reason": "interrupted",
		"subagents": []any{},
	})
	p.until("a real stop", `document.querySelectorAll("#thread > .turn-stopped").length === 1 && document.querySelector("#thread > .turn-stopped").textContent === "已停止" && document.getElementById("subagents").hidden`, uiWait)
}

// TestPWAAskAnswerScrollsToEnd: answering a question adds height after the
// click, and the thread is at the bottom once that answer has been laid out.
func TestPWAAskAnswerScrollsToEnd(t *testing.T) {
	p := pairedHostsPage(t)
	stub := &moltenStub{page: map[string]any{
		"source": "molten", "bubbles": []any{r3User(1, "synthetic pick request")},
		"next_after_rowid": int64(1), "generating": true, "asks": moltenAsk(),
	}}
	stub.installRead(p.n)
	p.n.Handle(string(capability.CursorAskRespond), func(context.Context, Caller, json.RawMessage) (any, error) {
		return map[string]bool{"answered": true}, nil
	})
	card := `#asks .cursor-ask[data-ask="mq-1"]`
	p.openMolten(`!!document.querySelector(` + jsonString(card) + `)`)
	var tall bool
	p.evalInto(`(() => {
	  const thread = document.getElementById("thread");
	  for (let i = 0; i < 40; i++) {
	    const row = document.createElement("p");
	    row.className = "bubble assistant";
	    row.textContent = "synthetic pad line ".repeat(12);
	    thread.append(row);
	  }
	  const s = thread.closest(".conversation-scroll");
	  s.scrollTop = 0;
	  return s.scrollHeight > s.clientHeight + 200 && s.scrollTop === 0;
	})()`, &tall)
	if !tall {
		t.Fatal("the thread was not taller than the screen")
	}
	p.click("pick B", card+" label.ask-option", "Option B")
	p.click("submit", card+" button", "提交")
	p.until("the answer is at the bottom", `(() => {
	  const s = document.querySelector(".conversation-scroll");
	  const done = document.querySelector("#thread .ask-done");
	  if (!s || !done) return false;
	  return s.scrollHeight - s.scrollTop - s.clientHeight < 2;
	})()`, uiWait)
}

// TestPWAUsageResetOnce: every meter shares one reset row, and an old
// fetch is said in days and hours. Opening the popover asks again when
// the report is at least a minute old.
func TestPWAUsageResetOnce(t *testing.T) {
	p := pairedHostsPage(t)
	old := time.Now().Add(-(7*24*time.Hour + time.Hour)).UTC().Format(time.RFC3339)
	reset := time.Now().Add(7 * 24 * time.Hour).UTC().Format(time.RFC3339)
	p.n.Handle("usage.get", func(_ context.Context, _ Caller, args json.RawMessage) (any, error) {
		var req struct {
			App string `json:"app"`
		}
		_ = json.Unmarshal(args, &req)
		return map[string]any{
			"app": req.App, "plan": "旧套餐", "fetched_at": old, "source": "official",
			"meters": []any{
				map[string]any{"id": "cursor", "label": "Cursor 模型", "percent": 19, "resets_at": reset},
				map[string]any{"id": "gift", "label": "赠送已用", "used": 12, "unit": "usd"},
			},
		}, nil
	})
	p.click("open", `#conv-list a.conv[href="#/c/`+uiConv+`"]`, "")
	p.until("the old report is drawn", `document.querySelector(".usage-refresh")?.textContent.includes("7天1小时前")`, uiWait)
	before := p.asked("usage.get")
	p.click("gauge", ".usage-gauge", "")
	p.until("one reset, asked again", `(() => {
	  const pop = document.querySelector(".usage-pop");
	  const reset = document.querySelector(".usage-reset");
	  if (!pop || pop.hidden || !reset) return false;
	  const text = pop.textContent || "";
	  return document.querySelectorAll(".usage-reset").length === 1 && reset.textContent.includes("重置") && /\d+天\d+小时/.test(reset.textContent) && text.includes("19%") && text.includes("赠送已用") && !text.includes("天后重置") && !/\d{3,}\s*分钟前/.test(text) && window.__tetherActions.filter((a) => a === "usage.get").length === `+strconv.Itoa(before+1)+`;
	})()`, uiWait)
}

// TestPWAAnsweredQuestionLeavesAttention: a question card goes when it is
// answered, and a replayed notify does not bring it back. The strip shows
// a card while confirm.list is still out.
func TestPWAAnsweredQuestionLeavesAttention(t *testing.T) {
	p := pairedHostsPage(t)
	p.until("list", `location.hash === "#/" || location.hash === ""`, uiWait)
	note := map[string]any{"type": "interrupt", "action": "notify", "class": "question", "card_id": "mq-card", "text": "有待回答的提问"}
	p.emit(uiConv, note)
	p.until("the question card", `document.querySelector("#attention .card")?.textContent.includes("等你回答") && document.querySelector("#attention .card").textContent.includes("有待回答的提问")`, uiWait)
	p.emit(uiConv, map[string]any{"type": "interrupt", "action": "answered", "class": "question", "card_id": "mq-card"})
	p.until("the card is gone", `!document.querySelector("#attention")?.textContent.includes("有待回答的提问")`, uiWait)
	p.emit(uiConv, note)
	p.emit(uiConv, map[string]any{"type": "interrupt", "action": "notify", "class": "question", "card_id": "mq-other", "text": "另一个提问"})
	p.until("a new card shows and the answered one stays gone", `document.querySelector("#attention")?.textContent.includes("另一个提问") && !document.querySelector("#attention").textContent.includes("有待回答的提问")`, uiWait)
}

func TestPWAAttentionPaintsWhileListIsOut(t *testing.T) {
	p := pairedHostsPage(t)
	p.until("list", `location.hash === "#/" || location.hash === ""`, uiWait)
	p.emit(uiConv, map[string]any{"type": "interrupt", "action": "notify", "class": "question", "card_id": "mq-early", "text": "有待回答的提问"})
	p.until("the card is up", `document.querySelector("#attention .card")?.textContent.includes("有待回答的提问")`, uiWait)
	release := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	p.n.Handle(string(capability.ConfirmList), func(ctx context.Context, _ Caller, _ json.RawMessage) (any, error) {
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return map[string]any{"requests": []any{}}, nil
	})
	before := p.asked("confirm.list")
	p.n.EmitData("confirm.changed", "", map[string]any{"id": "synthetic", "state": "pending"})
	p.until("the card stays while confirm.list is still out", `document.querySelector("#attention .card")?.textContent.includes("有待回答的提问") && window.__tetherActions.filter((a) => a === "confirm.list").length > `+strconv.Itoa(before), uiWait)
}
