//go:build uicheck

package node

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/protocol"
)

// Opening a Cursor subagent from the page: a cited agent that is a Molten
// session on this computer opens as its conversation, any other as the card
// of its text; a running subagent's card opens its conversation; and a
// subagent that takes no follow-ups has a line and 去主对话 where the
// composer was. The node's answers are stubs in the shapes the node gives
// (cursormolten_followups_test.go holds the node to them). Every text is
// made up.

const (
	openSub1    = "11111111-1111-4111-8111-111111111111" // a direct child of c-alpha: takes follow-ups
	openSub2    = "22222222-2222-4222-8222-222222222222" // openSub1's own subagent: does not
	openUnknown = "33333333-3333-4333-8333-333333333333" // not a session on this computer
)

type subagentOpenStub struct {
	mu          sync.Mutex
	sub1Open    bool // openSub1 takes follow-ups (the gate)
	refuseSends bool
	sends       []map[string]any
	cites       []string
}

func (s *subagentOpenStub) set(f func(*subagentOpenStub)) {
	s.mu.Lock()
	f(s)
	s.mu.Unlock()
}

func (s *subagentOpenStub) snapshot() (sends []map[string]any, cites []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]map[string]any(nil), s.sends...), append([]string(nil), s.cites...)
}

func openPageBubbles(id, user, reply string) []any {
	return []any{
		map[string]any{"id": id + "-u", "rowid": int64(1), "role": "user", "text": user},
		map[string]any{"id": id + "-a", "rowid": int64(2), "role": "assistant", "text": reply},
	}
}

func (s *subagentOpenStub) page(id string) map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	page := map[string]any{"source": "molten", "next_after_rowid": int64(2), "generating": false}
	switch id {
	case uiConv:
		page["bubbles"] = openPageBubbles(id, "synthetic parent request", "派了两个：[评审·架构 r2]("+openSub1+")，旧的在 [别处的记录]("+openUnknown+")。")
		page["subagents"] = []any{
			map[string]any{"id": openSub2, "title": "Synthetic nested check", "status": "Reading files", "generating": true},
			map[string]any{"title": "Synthetic unnamed helper", "status": "Starting", "generating": true},
		}
	case openSub1:
		page["bubbles"] = openPageBubbles(id, "synthetic review request", "synthetic review reply")
		page["related"] = map[string]any{"kind": "subagent", "title": "Synthetic review r2", "parent": map[string]any{"id": uiConv, "title": "Synthetic alpha title"}}
		page["followups"] = s.sub1Open
	case openSub2:
		page["bubbles"] = openPageBubbles(id, "synthetic nested request", "synthetic nested reply")
		page["related"] = map[string]any{"kind": "subagent", "title": "Synthetic nested check", "parent": map[string]any{"id": openSub1, "title": "Synthetic review r2"}}
		page["followups"] = false
	default:
		page["bubbles"] = []any{}
		page["next_after_rowid"] = int64(0)
	}
	return page
}

func (s *subagentOpenStub) install(n *Node) {
	n.Handle("conversation.read", func(_ context.Context, _ Caller, raw json.RawMessage) (any, error) {
		var args struct {
			ID         string `json:"id"`
			Transcript string `json:"transcript"`
			After      int64  `json:"after_rowid"`
			Before     int64  `json:"before_rowid"`
		}
		_ = json.Unmarshal(raw, &args)
		if args.Transcript != "" {
			s.mu.Lock()
			s.cites = append(s.cites, args.Transcript)
			s.mu.Unlock()
			if args.Transcript == openSub1 || args.Transcript == openSub2 {
				return map[string]any{"found": false, "conversation": true}, nil
			}
			return map[string]any{"found": false}, nil
		}
		if args.After > 0 || args.Before > 0 {
			return map[string]any{"source": "molten", "bubbles": []any{}, "next_after_rowid": max(args.After, 2)}, nil
		}
		return s.page(args.ID), nil
	})
	n.Handle("conversation.send", func(_ context.Context, _ Caller, raw json.RawMessage) (any, error) {
		var args map[string]any
		_ = json.Unmarshal(raw, &args)
		s.mu.Lock()
		defer s.mu.Unlock()
		s.sends = append(s.sends, args)
		if s.refuseSends {
			return nil, protocol.NewError(protocol.CodeUnavailable, "send: follow-ups aren't available for this subagent; nothing was sent")
		}
		return map[string]any{"sent": true}, nil
	})
}

// lockedContrastJS is contrastJS over the text of the locked line, the
// header and the subagent cards.
func lockedContrastJS(t *testing.T) string {
	t.Helper()
	const views = `#view :is(.title, .when, .meta, .badge, h1, .conv-sub, .host-count, .bubble, .activity-verb, summary, .kind, .body, .btn:not(:disabled), .host-note)`
	js := strings.Replace(contrastJS, views, `#view :is(h1, .kin-main, .bubble, .followups-locked-text, .followups-parent, .subagent-title, .subagent-status)`, 1)
	if js == contrastJS {
		t.Fatal("contrastJS no longer has the selector this test narrows")
	}
	return js
}

func TestPWASubagentOpen(t *testing.T) {
	p := pairedHostsPage(t)
	stub := &subagentOpenStub{sub1Open: true}
	stub.install(p.n)
	out := screenshotDir(t)
	const (
		dialog    = `document.querySelector(".agent-cite-dialog[open]")`
		composer  = `document.querySelector("#view .composer")`
		locked    = `document.getElementById("followups-locked")`
		composing = composer + ` && !` + composer + `.hidden && getComputedStyle(` + composer + `).display !== "none" && !document.getElementById("msg").disabled && ` + locked + `?.hidden`
	)
	scheme := func(s string) {
		p.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": s}}})
	}
	contrast := func(what string) {
		t.Helper()
		p.until(what+": transitions over", `document.getAnimations().filter((a) => a instanceof CSSTransition).length === 0`, uiWait)
		var worst [][]any
		p.evalInto(lockedContrastJS(t), &worst)
		if len(worst) == 0 {
			t.Fatalf("%s: no text measured", what)
		}
		for _, w := range worst {
			if ratio, _ := w[0].(float64); ratio < 4.5 {
				t.Errorf("%s: %v has contrast %.2f, want at least 4.5", what, w[1], ratio)
			}
		}
	}

	p.openMolten(`document.getElementById("thread")?.dataset.loaded === "true" && document.querySelectorAll("#thread button.agent-cite").length === 2`)

	// the running subagents: the one with an id is a link to its conversation, the other stays a card
	p.until("running subagent cards", `(() => {
	  const cards = [...document.querySelectorAll("#subagents > .subagent-card")];
	  if (cards.length !== 2 || document.getElementById("subagents").hidden) return false;
	  const [a, b] = cards;
	  const r = a.getBoundingClientRect();
	  return a.tagName === "A" && a.getAttribute("href") === "#/c/`+openSub2+`" && a.querySelector(".subagent-title")?.textContent === "Synthetic nested check"
	    && a.querySelector(".subagent-status")?.textContent === "Reading files" && a.querySelector(".icon-chevron")
	    && getComputedStyle(a).textDecorationLine === "none" && getComputedStyle(a.querySelector(".subagent-title")).color === getComputedStyle(document.querySelector("#thread .bubble.assistant")).color
	    && r.height >= 44 && b.tagName === "ARTICLE" && b.querySelector(".subagent-title")?.textContent === "Synthetic unnamed helper";
	})()`, uiWait)
	for _, s := range []string{"light", "dark"} {
		scheme(s)
		contrast("subagent cards " + s)
		p.eval(`(document.getElementById("subagents").scrollIntoView({ block: "center" }), true)`)
		p.screenshot(filepath.Join(out, "subagent-cards-390-"+s+".png"), 390, 844)
		p.viewport(390, 844)
	}
	scheme("light")
	if issues := p.layout(390); len(issues) > 0 {
		t.Fatalf("cards layout: %s", issues)
	}

	// a cited agent elsewhere still opens the card of its text
	p.eval(`(document.querySelectorAll("#thread button.agent-cite")[1].scrollIntoView({ block: "center" }), true)`)
	p.click("cite elsewhere", "#thread button.agent-cite", "别处的记录")
	p.until("the card says it is not here", dialog+` && `+dialog+`.querySelector("h2")?.textContent === "别处的记录" && `+dialog+`.textContent.includes("这段记录不在这台电脑上。") && location.hash === "#/c/`+uiConv+`"`, uiWait)
	p.until("the cite is not busy", `[...document.querySelectorAll("#thread button.agent-cite")].every((b) => !b.hasAttribute("aria-busy"))`, uiWait)
	p.click("close the card", ".agent-cite-dialog .btn", "关闭")
	p.until("card gone", `!document.querySelector(".agent-cite-dialog")`, uiWait)

	// a cited agent that is a session on this computer opens as its conversation, with no card
	p.eval(`(document.querySelector("#thread button.agent-cite").scrollIntoView({ block: "center" }), true)`)
	p.click("cite here", "#thread button.agent-cite", "评审·架构 r2")
	p.until("the subagent's conversation opens", `location.hash === "#/c/`+openSub1+`" && !document.querySelector(".agent-cite-dialog") && document.getElementById("thread")?.dataset.loaded === "true"
	  && (document.querySelector("#thread .bubble.user")?.textContent || "").includes("synthetic review request")
	  && document.querySelector("#view h1")?.textContent === "Synthetic review r2"
	  && document.querySelector("#view a.kin-main")?.getAttribute("href") === "#/c/`+uiConv+`" && document.querySelector("#view a.kin-main")?.textContent === "主对话"`, uiWait)
	if _, cites := stub.snapshot(); len(cites) != 2 || cites[0] != openUnknown || cites[1] != openSub1 {
		t.Fatalf("cite reads %v", cites)
	}

	// a direct child takes follow-ups: the composer is there and sends to it
	p.until("composer usable", composing, uiWait)
	p.screenshot(filepath.Join(out, "subagent-direct-390-light.png"), 390, 844)
	p.viewport(390, 844)
	p.fill("message", "#msg", "synthetic follow-up")
	p.click("send", "#view .send-button", "")
	p.until("sent", toastHas("已发送"), uiWait)
	if sends, _ := stub.snapshot(); len(sends) != 1 || sends[0]["id"] != openSub1 || sends[0]["text"] != "synthetic follow-up" {
		t.Fatalf("sends %v", sends)
	}

	// the node turns a send away (the gate went off meanwhile): the composer gives way at once
	stub.set(func(s *subagentOpenStub) { s.refuseSends, s.sub1Open = true, false })
	p.fill("message", "#msg", "synthetic second follow-up")
	p.click("send", "#view .send-button", "")
	p.until("refused and locked", toastHas("这个子 agent 不接受后续消息")+` && `+composer+`.hidden && !`+locked+`.hidden && document.getElementById("msg").disabled`, uiWait)
	// the gate comes back on: a later first-page read restores the composer, with what was typed
	stub.set(func(s *subagentOpenStub) { s.refuseSends, s.sub1Open = false, true })
	p.n.EmitData(protocol.EventConversationsChanged, "", map[string]any{"ids": []string{"c-other"}})
	p.until("the composer is back", composing+` && document.getElementById("msg").value === "synthetic second follow-up"`, uiWait)

	// back to the parent, and into the running subagent that takes no follow-ups
	p.click("main conversation", "#view a.kin-main", "主对话")
	p.until("the parent", `location.hash === "#/c/`+uiConv+`" && document.querySelector("#subagents a.subagent-card")`, uiWait)
	p.eval(`(document.querySelector("#subagents a.subagent-card").scrollIntoView({ block: "center" }), true)`)
	p.click("running subagent card", `#subagents a.subagent-card[href="#/c/`+openSub2+`"]`, "")
	p.until("the nested subagent, locked", `location.hash === "#/c/`+openSub2+`" && document.getElementById("thread")?.dataset.loaded === "true"
	  && document.querySelector("#view h1")?.textContent === "Synthetic nested check"
	  && `+composer+`.hidden && getComputedStyle(`+composer+`).display === "none" && document.getElementById("msg").disabled && document.querySelector("#view .send-button").disabled
	  && !`+locked+`.hidden && `+locked+`.querySelector(".followups-locked-text")?.textContent === "这个子 agent 不接受后续消息"
	  && `+locked+`.querySelector("a.followups-parent")?.textContent === "去主对话" && `+locked+`.querySelector("a.followups-parent")?.getAttribute("href") === "#/c/`+openSub1+`"
	  && document.querySelector("#view a.kin-main")?.getAttribute("href") === "#/c/`+openSub1+`"`, uiWait)
	p.until("the line sits where the composer was", `(() => {
	  const box = document.getElementById("followups-locked"), go = box.querySelector("a.followups-parent"), c = document.querySelector("#view .composer");
	  const b = box.getBoundingClientRect(), g = go.getBoundingClientRect(), s = document.querySelector(".conversation-scroll").getBoundingClientRect();
	  c.hidden = false;
	  const w = c.getBoundingClientRect();
	  c.hidden = true;
	  return b.top >= s.bottom - 0.5 && b.bottom <= innerHeight && g.height >= 44 && g.right <= b.right && Math.abs(b.left - w.left) < 1 && Math.abs(b.right - w.right) < 1;
	})()`, uiWait)
	if issues := p.layout(390); len(issues) > 0 {
		t.Fatalf("locked layout: %s", issues)
	}
	p.viewport(320, 568)
	if issues := p.layout(320); len(issues) > 0 {
		t.Fatalf("locked narrow layout: %s", issues)
	}
	p.viewport(390, 844)
	p.until("the refusal's toast has gone", `document.getElementById("toast").hidden`, 10*time.Second)
	for _, s := range []string{"light", "dark"} {
		scheme(s)
		contrast("locked " + s)
		p.screenshot(filepath.Join(out, "subagent-locked-390-"+s+".png"), 390, 844)
		p.viewport(390, 844)
	}
	scheme("light")

	// 去主对话 goes to its parent, which takes follow-ups
	p.click("to the parent", "#followups-locked a.followups-parent", "去主对话")
	p.until("the parent subagent with its composer", `location.hash === "#/c/`+openSub1+`" && document.querySelector("#view h1")?.textContent === "Synthetic review r2" && `+composing, uiWait)
	if sends, _ := stub.snapshot(); len(sends) != 2 {
		t.Fatalf("sends %v", sends)
	}
	p.clean("subagent open")
}
