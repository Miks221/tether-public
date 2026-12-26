//go:build uicheck

package node

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/protocol"
)

// lookEveryWay shoots the page light and dark at 390 and 320 px, then puts
// it back to light at 390.
func (p *hostsPage) lookEveryWay(out, name string) {
	p.t.Helper()
	for _, scheme := range []string{"light", "dark"} {
		p.scheme(scheme)
		for _, w := range []int{390, 320} {
			p.viewport(w, 844)
			p.screenshot(filepath.Join(out, name+"-"+scheme+"-"+strconv.Itoa(w)+".png"), w, 844)
		}
	}
	p.scheme("light")
	p.viewport(390, 844)
}

// moltenAsk is a Molten form whose title says again what its one question
// asks, as Cursor's AskQuestion forms often do.
func moltenAsk() []any {
	return []any{map[string]any{
		"conversation": uiConv, "tool_call_id": "mq-1", "title": "Which synthetic option?",
		"questions": []any{map[string]any{"id": "choice", "prompt": "Which synthetic option?", "options": []any{
			map[string]any{"id": "A", "label": "Option A"}, map[string]any{"id": "B", "label": "Option B"},
		}}},
	}}
}

// r3AskRow is the row Molten keeps of an AskQuestion call: its name, nothing more.
func r3AskRow(row int64, status string) map[string]any {
	return map[string]any{"id": "ask-" + strconv.FormatInt(row, 10), "rowid": row, "role": "tool", "tool": map[string]any{"name": "AskQuestion", "summary": "", "status": status}}
}

func r3User(row int64, text string) map[string]any {
	return map[string]any{"id": "u" + strconv.FormatInt(row, 10), "rowid": row, "role": "user", "text": text}
}

func r3Reply(row int64, text string) map[string]any {
	return map[string]any{"id": "a" + strconv.FormatInt(row, 10), "rowid": row, "role": "assistant", "text": text}
}

// askInPlace is a condition: the answered form is a record in the thread at
// its row, before the reply that followed it, with the answer picked; no
// copy of it waits at the end, no bare row of the call is left, and the box
// of pending questions is empty.
const askInPlace = `(() => {
  const thread = document.getElementById("thread");
  const done = thread.querySelectorAll(".ask-done");
  const rec = thread.querySelector('.ask-done[data-ask="mq-1"]:not([data-draft])');
  const reply = [...thread.querySelectorAll(".bubble")].find((b) => b.textContent.includes("synthetic final reply"));
  return done.length === 1 && !!rec && !!reply && rec.textContent.includes("Option B") && rec.textContent.split("Which synthetic option?").length === 2
    && !!(rec.compareDocumentPosition(reply) & Node.DOCUMENT_POSITION_FOLLOWING)
    && !thread.querySelector('[data-tool="AskQuestion"]')
    && !document.querySelector("#asks .cursor-ask");
})()`

func answerMoltenAsk(t *testing.T, p *hostsPage, stub *moltenStub, after map[string]any) {
	t.Helper()
	got := make(chan map[string]any, 1)
	p.n.Handle(string(capability.CursorAskRespond), func(_ context.Context, _ Caller, raw json.RawMessage) (any, error) {
		var args map[string]any
		_ = json.Unmarshal(raw, &args)
		stub.setPage(after)
		got <- args
		return map[string]bool{"answered": true}, nil
	})
	card := `#asks .cursor-ask[data-ask="mq-1"]`
	p.openMolten(`!!document.querySelector(` + jsonString(card) + `)`)
	// the title only says again what the question asks: the card says it once
	p.until("the question once", `document.querySelector(`+jsonString(card)+`).textContent.split("Which synthetic option?").length === 2 && !document.querySelector(`+jsonString(card+" p.body")+`)`, uiWait)
	p.click("pick B", card+" label.ask-option", "Option B")
	p.click("submit", card+" button", "提交")
	select {
	case <-got:
	case <-time.After(uiWait):
		t.Fatal("the answer did not reach the node")
	}
	p.until("the card goes", `!document.querySelector(`+jsonString(card)+`) && `+toastHas("已回答"), uiWait)
}

func answeredPage() map[string]any {
	return map[string]any{
		"source": "molten",
		"bubbles": []any{
			r3User(1, "synthetic pick request"), r3AskRow(2, "completed"), r3Reply(3, "synthetic final reply"),
		},
		"next_after_rowid": int64(3),
		"generating":       false,
	}
}

// TestPWAMoltenAskInPlace: Molten keeps an AskQuestion call as a bare row.
// The answer sent from the card is shown on that row, in its place in the
// thread, and stays there when the conversation is opened again.
func TestPWAMoltenAskInPlace(t *testing.T) {
	out := screenshotDir(t)
	p := pairedHostsPage(t)
	page := map[string]any{
		"source":           "molten",
		"bubbles":          []any{r3User(1, "synthetic pick request"), r3AskRow(2, "running")},
		"next_after_rowid": int64(2),
		"generating":       true,
		"running_turn_id":  "turn-1",
		"asks":             moltenAsk(),
	}
	stub := &moltenStub{page: page}
	stub.installRead(p.n)
	answerMoltenAsk(t, p, stub, answeredPage())
	p.n.EmitData(protocol.EventConversation, uiConv, map[string]any{"type": "cursor_molten", "generating": false, "turn_ended": true, "reason": "completed"})
	p.until("the answer in its place", askInPlace, uiWait)
	p.lookEveryWay(out, "ask-in-place")

	p.click("back", "#view .head a", "返回")
	p.until("list", `location.hash === "#/"`, uiWait)
	p.openMolten(`document.getElementById("thread").dataset.loaded === "true"`)
	p.until("still in its place", askInPlace, uiWait)
	p.clean("molten ask in place")
}

// TestPWAMoltenAskRowLater: when the call's row is written only after the
// answer, the answer waits at the end and then moves onto that row.
func TestPWAMoltenAskRowLater(t *testing.T) {
	p := pairedHostsPage(t)
	page := map[string]any{
		"source":           "molten",
		"bubbles":          []any{r3User(1, "synthetic pick request")},
		"next_after_rowid": int64(1),
		"generating":       true,
		"running_turn_id":  "turn-1",
		"asks":             moltenAsk(),
	}
	stub := &moltenStub{page: page}
	stub.installRead(p.n)
	answerMoltenAsk(t, p, stub, map[string]any{
		"source": "molten", "bubbles": []any{r3User(1, "synthetic pick request")}, "next_after_rowid": int64(1), "generating": true, "running_turn_id": "turn-1",
	})
	p.until("the answer waits at the end", `!!document.querySelector('#thread > .ask-done[data-draft]:last-child')`, uiWait)
	stub.setPage(answeredPage())
	p.n.EmitData(protocol.EventConversation, uiConv, map[string]any{"type": "cursor_molten", "generating": false, "turn_ended": true, "reason": "completed"})
	p.until("the answer moved onto its row", askInPlace, uiWait)
	p.clean("molten ask row later")
}

// TestPWAMoltenStopMark: a turn stopped while the page watches leaves a
// quiet 已停止 where it stopped, which stays before the next message.
func TestPWAMoltenStopMark(t *testing.T) {
	out := screenshotDir(t)
	p := pairedHostsPage(t)
	stub := &moltenStub{page: moltenThread("molten", "turn-1", nil)}
	openRunningMolten(t, stub, p)
	stub.setPage(moltenQuiet())
	p.n.EmitData(protocol.EventConversation, uiConv, map[string]any{"type": "cursor_molten", "generating": false, "turn_ended": true, "reason": "interrupted"})
	p.until("the mark at the end", `(() => {
	  const m = document.querySelectorAll("#thread > .turn-stopped");
	  return m.length === 1 && m[0].textContent === "已停止" && m[0].getAttribute("role") === "note" && m[0].previousElementSibling?.textContent.includes("synthetic molten answer");
	})()`, uiWait)
	stub.setPage(map[string]any{
		"source": "molten",
		"bubbles": []any{
			moltenBubbles()[0], moltenBubbles()[1], r3User(3, "synthetic line after the stop"), r3Reply(4, "synthetic reply after the stop"),
		},
		"next_after_rowid": int64(4),
		"generating":       false,
	})
	p.n.EmitData(protocol.EventConversation, uiConv, map[string]any{"type": "cursor_molten", "generating": false, "turn_ended": true, "reason": "completed"})
	p.until("the mark stays where the turn stopped", `(() => {
	  const m = document.querySelectorAll("#thread > .turn-stopped");
	  return m.length === 1 && m[0].nextElementSibling?.matches(".bubble.user") && m[0].nextElementSibling.textContent.includes("synthetic line after the stop")
	    && document.getElementById("thread").textContent.includes("synthetic reply after the stop");
	})()`, uiWait)
	p.lookEveryWay(out, "stop-mark")
	p.clean("molten stop mark")
}

// TestPWAMoltenStopMarkRead: a stop the node remembered comes back at its
// row, before the next line of the owner's or at the end. One with no row,
// or one followed by messages with no line of the owner's, is not drawn.
func TestPWAMoltenStopMarkRead(t *testing.T) {
	p := pairedHostsPage(t)
	page := map[string]any{
		"source": "molten",
		"bubbles": []any{
			r3User(1, "synthetic first line"), r3Reply(2, "synthetic first reply"),
			r3User(3, "synthetic second line"), r3Reply(4, "synthetic second reply"),
			r3User(5, "synthetic third line"), r3Reply(6, "synthetic third reply"),
		},
		"next_after_rowid": int64(6),
		"generating":       false,
		"stops": []any{
			map[string]any{"conversation": uiConv, "turn": "t-a", "reason": "interrupted", "row": 3},
			map[string]any{"conversation": uiConv, "turn": "t-old", "reason": "interrupted"},
			map[string]any{"conversation": uiConv, "turn": "t-wake", "reason": "interrupted", "row": 6},
			map[string]any{"conversation": uiConv, "turn": "t-end", "reason": "interrupted", "row": 7},
		},
	}
	stub := &moltenStub{page: page}
	stub.installRead(p.n)
	stub.installStatus(p.n)
	stub.setControl(true, "")
	p.n.EmitData(protocol.EventCursorStarted, "", nil)
	p.openMolten(`document.getElementById("thread").textContent.includes("synthetic third reply")`)
	p.until("two marks, each where it stopped", `(() => {
	  const m = [...document.querySelectorAll("#thread > .turn-stopped")];
	  return m.length === 2 && m[0].nextElementSibling?.textContent.includes("synthetic second line")
	    && m[1] === document.getElementById("thread").lastElementChild && m[1].previousElementSibling?.textContent.includes("synthetic third reply");
	})()`, uiWait)
	var sizes [2]string
	p.evalInto(`(() => {
	  const a = document.createElement("p");
	  a.className = "activity";
	  document.getElementById("thread").append(a);
	  const s = [getComputedStyle(document.querySelector("#thread > .turn-stopped")).fontSize, getComputedStyle(a).fontSize];
	  a.remove();
	  return s;
	})()`, &sizes)
	if sizes[0] == "" || sizes[0] != sizes[1] {
		t.Fatalf("stop mark font %s, activity line %s", sizes[0], sizes[1])
	}
	p.clean("molten stop mark read")
}

// TestPWAHostListRunningFirst: a host's list puts what still runs or waits
// first, with its workspace, and keeps the node's order otherwise.
func TestPWAHostListRunningFirst(t *testing.T) {
	p := pairedHostsPage(t)
	now := time.Now().UnixMilli()
	p.lookList("conversations.list", func() []map[string]any {
		return []map[string]any{
			{"id": "c-new", "title": "Synthetic newest", "workspace": "/synthetic/alpha", "updated_at": now, "status": "completed"},
			{"id": "c-mid", "title": "Synthetic middle", "workspace": "/synthetic/alpha", "updated_at": now - 1000, "status": "completed"},
			{"id": "c-run", "title": "Synthetic running", "workspace": "/synthetic/beta", "updated_at": now - 60_000, "status": "generating", "generating": true},
			{"id": "c-ask", "title": "Synthetic asking", "workspace": "/synthetic/alpha", "updated_at": now - 90_000, "asking": true},
		}
	})
	p.pickHost("cursor")
	p.n.EmitData(protocol.EventConversationsChanged, "", map[string]any{"host": "cursor"})
	p.until("running and waiting first", `[...document.querySelectorAll("#conv-list a.conv")].map((a) => a.getAttribute("href")).join(",") === "#/c/c-run,#/c/c-ask,#/c/c-new,#/c/c-mid"`, uiWait)
	p.clean("host list running first")
}

// TestPWAMoltenNoPictures: Molten turns a picture away, so a Molten
// conversation has no picture button; another conversation keeps it.
func TestPWAMoltenNoPictures(t *testing.T) {
	p := pairedHostsPage(t)
	stub := &moltenStub{page: moltenQuiet()}
	stub.installRead(p.n)
	p.click("open beta", `#conv-list a.conv[href="#/c/c-beta"]`, "")
	p.until("a picture button", `location.hash === "#/c/c-beta" && document.getElementById("thread").dataset.loaded === "true" && !!document.querySelector(".composer .attach-button:not([hidden])")`, uiWait)
	p.click("back", "#view .head a", "返回")
	p.until("list", `location.hash === "#/"`, uiWait)
	p.openMolten(`document.getElementById("thread").dataset.source === "molten"`)
	p.until("no picture button", `!!document.querySelector(".composer .attach-button[hidden]")`, uiWait)
	p.clean("molten no pictures")
}

// chipLegible is a condition: the model's name shows at least its first
// letters (it may end in …), the effort and fast words are whole, the
// token's × is a 44px target, and nothing in the row spills out.
const chipLegible = `(() => {
  const row = document.querySelector(".composer .row");
  const chip = document.getElementById("model-chip");
  const name = chip.querySelector(".model-chip-name");
  const parts = [...chip.querySelectorAll(".model-chip-text > span:not(.model-chip-name)")];
  const shown = Math.round(name.getBoundingClientRect().width);
  const box = row.getBoundingClientRect();
  const inside = [...row.children].filter((e) => !e.hidden && e.getBoundingClientRect().width > 0).every((e) => { const r = e.getBoundingClientRect(); return r.left >= box.left - 4 && r.right <= box.right + 4; });
  const mark = document.querySelector(".shortcode-mark");
  const undo = mark && !mark.hidden ? mark.querySelector(".shortcode-undo").getBoundingClientRect() : null;
  return !!name && shown >= Math.min(name.scrollWidth, 40) && parts.every((s) => s.scrollWidth <= Math.ceil(s.getBoundingClientRect().width) + 1 && s.getBoundingClientRect().width > 0)
    && row.scrollWidth <= row.clientWidth + 1 && inside && (!undo || (undo.width >= 44 && undo.height >= 44));
})()`

// TestPWAComposerChipAndToken: the chip's words stay whole on a narrow
// phone, and a shortcode's token stands beside the chip, on a line of its
// own when the row is short, with a 44px × named for its code.
func TestPWAComposerChipAndToken(t *testing.T) {
	out := screenshotDir(t)
	p := pairedHostsPage(t)
	newModelHosts(p, map[string]map[string]any{
		"cursor.models": {"": shortcodeModelsAnswer(uiConv), uiConv: shortcodeModelsAnswer(uiConv)},
	})
	p.open("#/c/" + uiConv)
	p.until("the model in use", chipIs("model-chip", "Synthetic Sonnet", false), uiWait)
	for _, w := range []int{390, 320} {
		p.viewport(w, 844)
		p.until("whole chip at "+strconv.Itoa(w), chipLegible, uiWait)
	}
	p.viewport(390, 844)
	p.lookEveryWay(out, "composer-chip")
	p.fill("shortcode", "#msg", "g47xhf 看下日志")
	p.until("the token", chipIs("model-chip", "Grok 4.7 · 极高 · 更快", true)+` && document.querySelector(".shortcode-undo").getAttribute("aria-label") === "撤销短码 g47xhf，照原文发送" && !!document.querySelector(".shortcode-undo .icon-close")`, uiWait)
	for _, w := range []int{390, 320} {
		p.viewport(w, 844)
		p.until("whole chip and token at "+strconv.Itoa(w), chipLegible+` && (() => {
		  const chip = document.getElementById("model-chip").getBoundingClientRect();
		  const mark = document.querySelector(".shortcode-mark").getBoundingClientRect();
		  const send = document.querySelector(".composer .send-button").getBoundingClientRect();
		  return Math.abs(mark.top - chip.top) < 2 && mark.left >= chip.right - 1 && send.top >= chip.bottom - 1;
		})()`, uiWait)
		for _, issue := range p.layout(w) {
			t.Errorf("composer with a token at %d: %s", w, issue)
		}
	}
	p.viewport(390, 844)
	p.lookEveryWay(out, "composer-token")
	p.click("undo", ".shortcode-undo", "")
	p.until("undo puts the model back", chipIs("model-chip", "Synthetic Sonnet", false)+` && !!document.querySelector(".shortcode-mark[hidden]")`, uiWait)
	p.clean("composer chip and token")
}

// TestPWAMoltenQueuePairLook: the stop-and-send and steer buttons of a row
// are 44px targets on a 44px line, drawn as tiles; the default one is filled.
func TestPWAMoltenQueuePairLook(t *testing.T) {
	out := screenshotDir(t)
	p := pairedHostsPage(t)
	for _, text := range []string{"synthetic molten queued line", "synthetic second queued line"} {
		if _, _, err := p.n.Queue.EnqueueFor(hostCursorMolten, uiConv, text, "local", "", "", time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	stub := &moltenStub{page: moltenThread("molten", "turn-1", nil)}
	stub.installRead(p.n)
	p.openMolten(`document.querySelectorAll("#queue .queue-steer").length === 2`)
	const pair = `(() => {
	  const tile = (b) => getComputedStyle(b, "::before").backgroundColor;
	  const rows = [...document.querySelectorAll("#queue li")];
	  const btns = [...document.querySelectorAll("#queue :is(.queue-send,.queue-steer)")];
	  const sized = btns.every((b) => { const r = b.getBoundingClientRect(); return r.width >= 44 && r.height >= 44; });
	  // on a phone a row takes two lines (TestPWAMoltenQueueRowNarrow), the controls' line 44px
	  const lines = rows.every((li) => Math.round(li.getBoundingClientRect().height) >= 44);
	  const apart = rows.slice(1).every((li, i) => li.getBoundingClientRect().top >= rows[i].getBoundingClientRect().bottom - 0.5);
	  const stop = document.querySelector("#queue .queue-send"), steer = document.querySelector("#queue .queue-steer");
	  const clear = (c) => c === "rgba(0, 0, 0, 0)" || c === "transparent";
	  return sized && lines && apart && stop.classList.contains("is-default") && !clear(tile(stop)) && clear(tile(steer))
	    && getComputedStyle(stop).color !== getComputedStyle(steer).color;
	})()`
	for _, w := range []int{390, 320} {
		p.viewport(w, 844)
		p.until("the pair at "+strconv.Itoa(w), pair, uiWait)
		for _, issue := range p.layout(w) {
			t.Errorf("molten queue at %d: %s", w, issue)
		}
	}
	p.viewport(390, 844)
	p.lookEveryWay(out, "queue-pair")
	p.clean("molten queue pair")
}
