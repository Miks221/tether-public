//go:build uicheck

package node

import (
	"path/filepath"
	"testing"
	"time"
)

// TestPWAQueueFace: a held queue says why, in one line, and 继续发出 lets it
// go. A normal running turn needs no explanation.
func TestPWAQueueFace(t *testing.T) {
	p := connPage(t)
	p.eval(`(localStorage.removeItem("tether.ui.queue-folded"), true)`)
	hook(t, p.n, "afterAgentThought", `{"conversation_id":"`+uiConv+`","generation_id":"g-face","text":"t"}`)
	waitFor(t, time.Second, func() bool { return p.n.Generating(uiConv) })
	r := send(t, p.n, `{"id":"`+uiConv+`","text":"synthetic queued while it runs"}`)
	if !r.Queued {
		t.Fatalf("queued %+v", r)
	}
	p.n.setStopHold(uiConv, "failed", "", p.n.now())
	p.open("#/c/" + uiConv)
	p.until("the hold line", `document.querySelector("#queue .queue-face span")?.textContent === "已暂停：上一轮出错" && document.querySelector("#queue .queue-face-act")?.textContent === "继续发出"`, uiWait)
	for _, w := range []int{390, 320} {
		height := 844
		if w == 320 {
			height = 568
		}
		p.viewport(w, height)
		if issues := p.layout(w); len(issues) > 0 {
			t.Errorf("queue face at %d px: %s", w, issues)
		}
	}
	hook(t, p.n, "afterAgentThought", `{"conversation_id":"`+uiConv+`","generation_id":"g-face","text":"t"}`)
	p.click("resume", "#queue .queue-face-act", "继续发出")
	p.until("only the row during normal generation", `!!document.querySelector("#queue li") && !document.querySelector("#queue .queue-face")`, uiWait)
	p.desktop = true
	p.viewport(1060, 824)
	for _, ui := range []string{"classic", "tone"} {
		if ui == "tone" {
			p.click("switch to Tone", "#ui-switch", "")
		}
		p.until("aligned row controls "+ui, `(() => {
		 const buttons = [...document.querySelectorAll('#queue li .row button')].map(e=>e.getBoundingClientRect());
		 const c = document.querySelector('.cont-button');
		 return buttons.length===3 && buttons[0].height===32 && buttons.every((r,i)=>Math.abs(r.top-buttons[0].top)<1 && r.height===buttons[0].height && (!i || Math.abs(r.left-buttons[i-1].right)<2)) &&
		 c && parseFloat(getComputedStyle(c).borderTopWidth)===0 && parseFloat(getComputedStyle(c,'::before').borderTopWidth)===0;
		})()`, uiWait)
		p.screenshot(filepath.Join(screenshotDir(t), "queue-controls-"+ui+".png"), 1060, 824)
	}
}

// TestPWAQueueAskFace: a queue behind a question points at the card. Cursor
// keeps that message behind the question, so the line does not skip it.
func TestPWAQueueAskFace(t *testing.T) {
	p := pairedHostsPage(t)
	p.eval(`(localStorage.removeItem("tether.ui.queue-folded"), true)`)
	w := newQuestionWindow(t, p.n)
	w.ask(yesNoForm("tc-face"))
	if _, _, err := p.n.Queue.EnqueueFor("", uiConv, "synthetic queued behind a question", "local", "", "", time.Now()); err != nil {
		t.Fatal(err)
	}
	p.open("#/c/" + uiConv)
	p.until("the question line", `document.querySelector("#queue .queue-face span")?.textContent === "等待回答" && document.querySelector("#queue .queue-face-act")?.textContent === "去回答" && !!document.querySelector('#asks [data-ask="tc-face"]')`, uiWait)
	for _, width := range []int{390, 320} {
		height := 844
		if width == 320 {
			height = 568
		}
		p.viewport(width, height)
		if issues := p.layout(width); len(issues) > 0 {
			t.Errorf("ask face at %d px: %s", width, issues)
		}
	}
	p.viewport(390, 844)
	p.click("go to the question", "#queue .queue-face-act", "去回答")
	p.until("the card has focus", `document.activeElement?.matches('#asks [data-ask="tc-face"]')`, uiWait)
}
