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

// queueTwoLines is a condition for a phone: each queued row's text has the
// first line to itself and is whole, and the row's controls, ↑ and ↵ among
// them, sit on the line under it. What a tap reaches of each (its box, or
// the ::before that reaches past it) is at least 44px each way, inside the
// row, and overlaps no other's.
const queueTwoLines = `(() => {
  const rows = [...document.querySelectorAll("#queue li")];
  const reach = (b) => {
    const r = b.getBoundingClientRect(), s = getComputedStyle(b, "::before");
    const on = s.content !== "none" && s.position === "absolute";
    const x = on ? Math.max(0, -parseFloat(s.left)) : 0, y = on ? Math.max(0, -parseFloat(s.top)) : 0;
    return { l: r.left - x, r: r.right + x, t: r.top - y, b: r.bottom + y, drawn: r };
  };
  return rows.length === 2 && rows.every((li) => {
    const box = li.getBoundingClientRect();
    const text = li.querySelector(":scope > .text");
    const t = text.getBoundingClientRect();
    const btns = [...li.querySelectorAll(":scope > .row > .btn")].map(reach).sort((a, b) => a.l - b.l);
    const pair = li.querySelector(".queue-send") && li.querySelector(".queue-steer");
    return !!pair && t.width >= box.width * 0.85 && text.scrollWidth <= text.clientWidth + 1 && btns.length >= 4
      && btns.every((x, i) => x.r - x.l >= 43.5 && x.b - x.t >= 43.5 && x.drawn.top >= t.bottom - 1 && x.l >= box.left - 0.5 && x.r <= box.right + 0.5 && x.b <= box.bottom + 0.5 && (i === 0 || x.l >= btns[i - 1].r - 0.5));
  });
})()`

// queueOneLine is the same row on a wide screen: Cursor's single line.
const queueOneLine = `(() => {
  const rows = [...document.querySelectorAll("#queue li")];
  return rows.length === 2 && rows.every((li) => {
    const t = li.querySelector(":scope > .text").getBoundingClientRect();
    const r = li.querySelector(":scope > .row").getBoundingClientRect();
    return r.top < t.bottom && r.bottom > t.top && Math.round(li.getBoundingClientRect().height) === 44;
  });
})()`

// TestPWAMoltenQueueRowNarrow: on a phone a queued row's text is not cut to
// a few letters by its four controls; on a wide screen it stays one line.
func TestPWAMoltenQueueRowNarrow(t *testing.T) {
	out := screenshotDir(t)
	p := pairedHostsPage(t)
	for _, text := range []string{"Reply with exactly: queued-ok", "Reply with exactly: second"} {
		if _, _, err := p.n.Queue.EnqueueFor(hostCursorMolten, uiConv, text, "local", "", "", time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	stub := &moltenStub{page: moltenThread("molten", "turn-1", nil)}
	stub.installRead(p.n)
	p.openMolten(`document.querySelectorAll("#queue .queue-steer").length === 2`)
	for _, w := range []int{390, 320} {
		p.viewport(w, 844)
		p.until("text on its own line at "+strconv.Itoa(w), queueTwoLines, uiWait)
		for _, issue := range p.layout(w) {
			t.Errorf("queue at %d: %s", w, issue)
		}
	}
	p.viewport(800, 844)
	p.until("one line when wide", queueOneLine, uiWait)
	p.viewport(390, 844)
	p.lookEveryWay(out, "queue-narrow")
	p.clean("molten queue row narrow")
}

// chipEvenDots is a condition: both separators of the chip's words have the
// same room on each side.
const chipEvenDots = `(() => {
  const chip = document.getElementById("model-chip");
  const chars = [];
  const walk = document.createTreeWalker(chip, NodeFilter.SHOW_TEXT);
  for (let n = walk.nextNode(); n; n = walk.nextNode()) {
    for (let i = 0; i < n.data.length; i++) {
      if (n.data[i] === " ") continue;
      const r = document.createRange();
      r.setStart(n, i); r.setEnd(n, i + 1);
      chars.push({ c: n.data[i], box: r.getBoundingClientRect() });
    }
  }
  const gaps = [];
  chars.forEach((x, i) => { if (x.c === "·" && i > 0 && i < chars.length - 1) gaps.push([x.box.left - chars[i - 1].box.right, chars[i + 1].box.left - x.box.right]); });
  return gaps.length === 2 && gaps.flat().every((g) => g > 1) && Math.abs(gaps[0][0] - gaps[1][0]) < 1 && Math.abs(gaps[0][1] - gaps[1][1]) < 1;
})()`

// noModelsYet is a models answer that does not know the model in use, as
// the node's when it reads without a conversation in front.
func noModelsYet(conv string) map[string]any {
	a := shortcodeModelsAnswer(conv)
	a["current"] = map[string]any{"model_id": "", "display": "", "max_mode": false, "auto": false}
	return a
}

// TestPWAComposerChipWords: the chip's separators are even, and its name for
// a screen reader says what the next send uses when no model is known.
func TestPWAComposerChipWords(t *testing.T) {
	out := screenshotDir(t)
	p := pairedHostsPage(t)
	newModelHosts(p, map[string]map[string]any{
		"cursor.models": {"": noModelsYet(uiConv), uiConv: noModelsYet(uiConv)},
	})
	p.open("#/c/" + uiConv)
	p.until("no model known", chipIs("model-chip", "默认", false)+` && document.getElementById("model-chip").getAttribute("aria-label") === "本轮模型：默认"`, uiWait)
	p.fill("shortcode", "#msg", "g47xhf 看下日志")
	p.until("the token", chipIs("model-chip", "Grok 4.7 · 极高 · 更快", true)+` && document.getElementById("model-chip").getAttribute("aria-label") === "本轮模型：Grok 4.7 · 极高 · 更快"`, uiWait)
	for _, w := range []int{390, 320} {
		p.viewport(w, 844)
		p.until("even separators at "+strconv.Itoa(w), chipEvenDots, uiWait)
	}
	p.viewport(390, 844)
	p.lookEveryWay(out, "chip-words")
	p.clean("composer chip words")
}

// toastOnHead is a condition: the toast is shown on the conversation's head,
// clear of the thread and the composer.
const toastOnHead = `(() => {
  const t = document.getElementById("toast");
  if (t.hidden) return false;
  const r = t.getBoundingClientRect();
  const head = document.querySelector("#view .conv-head").getBoundingClientRect();
  const thread = document.getElementById("thread").getBoundingClientRect();
  const composer = document.querySelector(".composer").getBoundingClientRect();
  return r.top >= head.top && r.bottom <= head.bottom && r.bottom <= thread.top + 0.5 && r.bottom < composer.top && r.width < head.width;
})()`

// TestPWAToastOnHead: a toast in a conversation does not cover the messages.
func TestPWAToastOnHead(t *testing.T) {
	out := screenshotDir(t)
	p := pairedHostsPage(t)
	stub := &moltenStub{page: moltenQuiet()}
	stub.installRead(p.n)
	p.openMolten(`document.getElementById("thread").dataset.loaded === "true" && !!document.querySelector("#thread button.copy-turn")`)
	for _, scheme := range []string{"light", "dark"} {
		p.scheme(scheme)
		for _, w := range []int{390, 320} {
			p.viewport(w, 844)
			p.eval(`document.querySelector("#thread button.copy-turn").click(); true`)
			p.until("the toast on the head at "+strconv.Itoa(w), toastOnHead, uiWait)
			p.screenshot(filepath.Join(out, "toast-"+scheme+"-"+strconv.Itoa(w)+".png"), w, 844)
		}
	}
	p.scheme("light")
	p.viewport(390, 844)
	p.clean("toast on head")
}

// TestPWAMoltenAskLiveClears: the hidden status line that told a screen
// reader a question waits is emptied once it is answered.
func TestPWAMoltenAskLiveClears(t *testing.T) {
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
	p.n.Handle(string(capability.CursorAskRespond), func(context.Context, Caller, json.RawMessage) (any, error) {
		stub.setPage(answeredPage())
		return map[string]bool{"answered": true}, nil
	})
	card := `#asks .cursor-ask[data-ask="mq-1"]`
	p.openMolten(`!!document.querySelector(` + jsonString(card) + `) && (document.getElementById("ask-live")?.textContent || "").includes("在等你：Which synthetic option?")`)
	p.click("pick B", card+" label.ask-option", "Option B")
	p.click("submit", card+" button", "提交")
	p.until("the card goes", `!document.querySelector(`+jsonString(card)+`)`, uiWait)
	p.n.EmitData(protocol.EventConversation, uiConv, map[string]any{"type": "cursor_molten", "generating": false, "turn_ended": true, "reason": "completed"})
	p.until("the wait is no longer said", `document.getElementById("ask-live").textContent === "" && !document.querySelector("#asks .cursor-ask")`, uiWait)
	p.clean("molten ask live clears")
}

const queuePreview = "Reply with exactly the one word R5-NARROW"

// queueStacked is a condition: every matched row shows the long preview whole,
// on a line of its own, with each control under that line and a 44px target.
func queueStacked(scope string) string {
	return `(() => {
	  const long = ` + jsonString(queuePreview) + `;
	  const reach = (b) => {
	    const r = b.getBoundingClientRect(), s = getComputedStyle(b, "::before");
	    const on = s.content !== "none" && s.position === "absolute";
	    const x = on ? Math.max(0, -parseFloat(s.left)) : 0, y = on ? Math.max(0, -parseFloat(s.top)) : 0;
	    return { l: r.left - x, r: r.right + x, t: r.top - y, b: r.bottom + y, drawn: r };
	  };
	  const rows = [...document.querySelectorAll(` + jsonString(scope) + `)];
	  if (!rows.length) return false;
	  const overlap = (a, b) => a.l < b.r - 0.5 && b.l < a.r - 0.5 && a.t < b.b - 0.5 && b.t < a.b - 0.5;
	  return rows.every((li) => {
	    const box = li.getBoundingClientRect();
	    const text = li.querySelector(":scope > .text");
	    if (!text) return false;
	    const t = text.getBoundingClientRect();
	    const btns = [...li.querySelectorAll(":scope > .row > .btn")].map(reach);
	    return text.textContent === long && t.width >= box.width * 0.85 && text.scrollWidth <= text.clientWidth + 1
	      && btns.length >= 1
	      && btns.every((x, i) => x.r - x.l >= 43.5 && x.b - x.t >= 43.5 && x.drawn.top >= t.bottom - 1
	        && x.l >= box.left - 0.5 && x.r <= box.right + 0.5 && x.b <= box.bottom + 0.5
	        && btns.every((y, j) => j <= i || !overlap(x, y)));
	  });
	})()`
}

// TestPWAQueueRowsNarrow: below 480px every queue row (a tether row, a computer
// row, a shared row, with and without Send Now) gives a long preview its own
// wrapped line and puts the controls under it.
func TestPWAQueueRowsNarrow(t *testing.T) {
	p := pairedHostsPage(t)
	page := moltenThread("molten", "turn-1", nil)
	stub := &moltenStub{page: page}
	stub.installRead(p.n)
	mode := "plain"
	p.n.Handle("queue.list", func(_ context.Context, _ Caller, raw json.RawMessage) (any, error) {
		var args struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(raw, &args)
		row := func(id, share string) map[string]any {
			item := map[string]any{"item_id": id, "preview": queuePreview, "model": "Grok 4.7"}
			if share != "" {
				item["share"] = share
			}
			return item
		}
		switch args.ID {
		case uiConv:
			share := ""
			if mode == "share" {
				share = "share-1"
			}
			face := map[string]any{"waiting": "turn"}
			if mode == "idle" {
				face = map[string]any{}
			}
			return map[string]any{
				"items":        []any{row("q_row", share)},
				"cursor_items": []any{map[string]any{"id": "desk-1", "preview": queuePreview, "model": "Grok 4.7"}},
				"state":        face,
			}, nil
		case hostCodexA:
			return map[string]any{"items": []any{row("q_codex", ""), row("q_codex_share", "share-1")}}, nil
		default:
			return map[string]any{"items": []any{}}, nil
		}
	})
	check := func(scope, extra, name string) {
		t.Helper()
		for _, w := range []int{390, 320} {
			p.viewport(w, 844)
			p.until(name+" at "+strconv.Itoa(w), queueStacked(scope)+` && `+extra, uiWait)
			for _, issue := range p.layout(w) {
				t.Errorf("%s at %d: %s", name, w, issue)
			}
		}
	}
	p.openMolten(`document.querySelector("#queue .queue-steer") && document.querySelector("#queue .queue-cursor") && !document.querySelector("#queue .queue-share")`)
	check(`#queue ol:not(.queue-cursor) li`, `document.querySelectorAll("#queue ol:not(.queue-cursor) .row .btn").length >= 4 && document.querySelector("#queue .queue-send") && document.querySelector("#queue .queue-steer")`, "tether row while generating")
	check(`#queue .queue-cursor li`, `document.querySelector("#queue .queue-local") && !document.querySelector("#queue .queue-cursor .queue-send")`, "computer row")

	mode = "share"
	p.n.EmitData(protocol.EventConversation, uiConv, map[string]any{"type": "queue", "action": "changed"})
	p.until("the share badge", `document.querySelector("#queue .queue-share")?.textContent === "来自分享"`, uiWait)
	check(`#queue ol:not(.queue-cursor) li`, `document.querySelector("#queue .queue-share") && document.querySelector("#queue .queue-steer")`, "shared row")

	mode = "idle"
	stub.setPage(moltenThread("molten", "", nil))
	p.eval(`(location.hash = "#/", true)`)
	p.until("the list", `location.hash === "#/" || location.hash === ""`, uiWait)
	p.openMolten(`document.querySelector("#queue .queue-send span")?.textContent === "停止并发出" && !document.querySelector("#queue .queue-steer")`)
	check(`#queue ol:not(.queue-cursor) li`, `document.querySelector("#queue .queue-send span")?.textContent === "停止并发出" && !document.querySelector("#queue .queue-share")`, "tether row with send now")

	p.open("#/codex/" + hostCodexA)
	check(`#queue li`, `document.querySelectorAll("#queue li").length === 2 && !document.querySelector("#queue .queue-send") && document.querySelector("#queue .queue-share")`, "row without send now")
	p.clean("queue rows narrow")
}
