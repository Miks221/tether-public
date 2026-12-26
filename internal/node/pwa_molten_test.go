//go:build uicheck

package node

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/protocol"
)

// Molten page checks. The node answers are stubs: conversation.read and
// cursor.status are replaced here, and the two by-name actions answer only
// what the page sent. Nothing starts Cursor or reads a state database.

type moltenRead struct {
	After  int64
	Before int64
	Limit  int
	Phase  string
	Gen    int
}

type moltenStub struct {
	mu          sync.Mutex
	phase       string
	fullServed  bool
	page        map[string]any
	older       map[string]any
	replacement map[string]any
	sawBefore   bool
	failFull    int
	fails       int
	gen         int
	holdFull    chan struct{}
	holdBefore  chan struct{}
	holdAfter   chan struct{}
	reads       []moltenRead
	stops       []map[string]any
	responds    []map[string]any
	control     bool
	reason      string
	statusOn    bool
}

func (s *moltenStub) setPhase(phase string) {
	s.mu.Lock()
	s.phase = phase
	s.mu.Unlock()
}

func (s *moltenStub) setPage(page map[string]any) {
	s.mu.Lock()
	s.page = page
	s.mu.Unlock()
}

func (s *moltenStub) setFailFull(n int) {
	s.mu.Lock()
	s.failFull = n
	s.mu.Unlock()
}

func (s *moltenStub) armHold() chan struct{} {
	ch := make(chan struct{})
	s.mu.Lock()
	s.holdFull = ch
	s.mu.Unlock()
	return ch
}

func (s *moltenStub) armHoldBefore() chan struct{} {
	ch := make(chan struct{})
	s.mu.Lock()
	s.holdBefore = ch
	s.mu.Unlock()
	return ch
}

func (s *moltenStub) armHoldAfter() chan struct{} {
	ch := make(chan struct{})
	s.mu.Lock()
	s.holdAfter = ch
	s.mu.Unlock()
	return ch
}

func (s *moltenStub) failureCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fails
}

func (s *moltenStub) mark() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gen++
	return s.gen
}

func (s *moltenStub) setControl(on bool, reason string) {
	s.mu.Lock()
	s.statusOn = true
	s.control = on
	s.reason = reason
	s.mu.Unlock()
}

func (s *moltenStub) snapshot() (reads []moltenRead, stops, responds []map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	reads = append([]moltenRead(nil), s.reads...)
	stops = append([]map[string]any(nil), s.stops...)
	responds = append([]map[string]any(nil), s.responds...)
	return reads, stops, responds
}

func (s *moltenStub) installRead(n *Node) {
	n.Handle("conversation.read", func(_ context.Context, _ Caller, raw json.RawMessage) (any, error) {
		var args struct {
			ID     string `json:"id"`
			After  int64  `json:"after_rowid"`
			Before int64  `json:"before_rowid"`
			Limit  int    `json:"limit"`
		}
		_ = json.Unmarshal(raw, &args)
		return s.answer(args.ID, args.After, args.Before, args.Limit)
	})
}

func (s *moltenStub) installStatus(n *Node) {
	old := n.routes[string(capability.CursorStatus)].fn
	n.Handle(string(capability.CursorStatus), func(ctx context.Context, c Caller, raw json.RawMessage) (any, error) {
		res, err := old(ctx, c, raw)
		if err != nil {
			return res, err
		}
		s.mu.Lock()
		on, reason, use := s.statusOn, s.reason, s.control
		s.mu.Unlock()
		if !on {
			return res, nil
		}
		return overlayMolten(res, use, reason), nil
	})
}

func (s *moltenStub) installStop(n *Node) {
	n.Handle(string(capability.CursorInterrupt), func(_ context.Context, _ Caller, raw json.RawMessage) (any, error) {
		var args map[string]any
		_ = json.Unmarshal(raw, &args)
		s.mu.Lock()
		s.stops = append(s.stops, args)
		s.mu.Unlock()
		return nil, protocol.NewError("changed", "turn changed")
	})
}

func (s *moltenStub) installRespond(n *Node) {
	n.Handle(string(capability.CursorInteractionRespond), func(_ context.Context, _ Caller, raw json.RawMessage) (any, error) {
		var args map[string]any
		_ = json.Unmarshal(raw, &args)
		s.mu.Lock()
		s.responds = append(s.responds, args)
		s.mu.Unlock()
		return map[string]any{"done": true}, nil
	})
}

func (s *moltenStub) answer(id string, after, before int64, limit int) (any, error) {
	s.mu.Lock()
	if id == uiConv && after == 0 && before == 0 && limit >= 40 && s.holdFull != nil {
		hold := s.holdFull
		snap := s.page
		s.holdFull = nil
		s.reads = append(s.reads, moltenRead{After: after, Before: before, Limit: limit, Phase: s.phase, Gen: s.gen})
		s.mu.Unlock()
		select {
		case <-hold:
		case <-time.After(3 * time.Second):
		}
		if snap != nil {
			return snap, nil
		}
		s.mu.Lock()
	}
	if id == uiConv && before > 0 && s.holdBefore != nil {
		hold := s.holdBefore
		snap := s.older
		s.holdBefore = nil
		s.sawBefore = true
		s.reads = append(s.reads, moltenRead{After: after, Before: before, Limit: limit, Phase: s.phase, Gen: s.gen})
		s.mu.Unlock()
		select {
		case <-hold:
		case <-time.After(3 * time.Second):
		}
		if snap != nil {
			return snap, nil
		}
		s.mu.Lock()
	}
	if id == uiConv && after > 0 && before == 0 && s.holdAfter != nil {
		hold := s.holdAfter
		snap := s.page
		s.holdAfter = nil
		s.reads = append(s.reads, moltenRead{After: after, Before: before, Limit: limit, Phase: s.phase, Gen: s.gen})
		s.mu.Unlock()
		select {
		case <-hold:
		case <-time.After(3 * time.Second):
		}
		if snap != nil {
			return snap, nil
		}
		s.mu.Lock()
	}
	defer s.mu.Unlock()
	s.reads = append(s.reads, moltenRead{After: after, Before: before, Limit: limit, Phase: s.phase, Gen: s.gen})
	if id != uiConv {
		return map[string]any{"bubbles": []any{}, "next_after_rowid": 0}, nil
	}
	if before > 0 && s.older != nil {
		s.sawBefore = true
		return s.older, nil
	}
	if s.phase == "switch" || s.phase == "glass" || s.phase == "molten" {
		if s.phase == "molten" && after == 0 && before == 0 && limit >= 40 && s.failFull > 0 {
			s.failFull--
			s.fails++
			return nil, protocol.NewError(protocol.CodeUnavailable, "synthetic source read failed")
		}
		return s.switchAnswer(after), nil
	}
	if s.sawBefore && s.replacement != nil {
		if after == 0 && before == 0 {
			return s.replacement, nil
		}
		src, _ := s.replacement["source"].(string)
		return map[string]any{"source": src, "bubbles": []any{}, "next_after_rowid": s.replacement["next_after_rowid"]}, nil
	}
	if s.page != nil {
		return s.page, nil
	}
	return map[string]any{"bubbles": []any{}, "next_after_rowid": 0}, nil
}

func (s *moltenStub) switchAnswer(after int64) map[string]any {
	if s.phase != "molten" {
		if after > 0 {
			return map[string]any{
				"source": "glass", "bubbles": []any{}, "next_after_rowid": int64(11),
			}
		}
		return map[string]any{
			"source": "glass",
			"bubbles": []any{
				map[string]any{"id": "g1", "rowid": int64(10), "role": "user", "text": "glass question"},
				map[string]any{"id": "g2", "rowid": int64(11), "role": "assistant", "text": "glass answer"},
			},
			"next_after_rowid": int64(11),
		}
	}
	if after > 0 && !s.fullServed {
		return map[string]any{
			"source": "molten",
			"bubbles": []any{
				map[string]any{"id": "bad", "rowid": int64(99), "role": "assistant", "text": "incremental molten must not stick"},
			},
			"next_after_rowid": int64(99),
		}
	}
	if after == 0 {
		s.fullServed = true
		return map[string]any{
			"source":  "molten",
			"partial": true,
			"bubbles": []any{
				map[string]any{"id": "m1", "rowid": int64(2), "role": "user", "text": "molten question"},
				map[string]any{"id": "m2", "rowid": int64(3), "role": "assistant", "text": "molten answer"},
			},
			"next_after_rowid": int64(3),
		}
	}
	return map[string]any{"source": "molten", "bubbles": []any{}, "next_after_rowid": after}
}

func overlayMolten(res any, control bool, reason string) any {
	raw, err := json.Marshal(res)
	if err != nil {
		return res
	}
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil || m == nil {
		return res
	}
	molten := map[string]any{"control": control}
	if reason != "" {
		molten["reason"] = reason
	}
	m["molten"] = molten
	return m
}

func moltenBubbles() []any {
	return []any{
		map[string]any{"id": "u", "rowid": int64(1), "role": "user", "text": "synthetic molten question"},
		map[string]any{"id": "a", "rowid": int64(2), "role": "assistant", "text": "synthetic molten answer"},
	}
}

func moltenThread(source, turn string, cards []any) map[string]any {
	page := map[string]any{
		"source":           source,
		"bubbles":          moltenBubbles(),
		"next_after_rowid": int64(2),
		"generating":       turn != "",
		"running_turn_id":  turn,
	}
	if cards != nil {
		page["interactions"] = cards
	}
	return page
}

func (p *hostsPage) openMolten(cond string) {
	p.t.Helper()
	p.click("open", `#conv-list a.conv[href="#/c/`+uiConv+`"]`, "")
	p.until("molten conversation", `location.hash === "#/c/`+uiConv+`" && (`+cond+`)`, uiWait)
}

// refreshAnswerGrant re-reads cursor.status after the respond grant is on
// the device. The page loaded before that grant, so the card stays disabled
// until status moves.
func (p *hostsPage) refreshAnswerGrant(card, label string) {
	p.t.Helper()
	p.n.EmitData(protocol.EventCursorStarted, "", nil)
	p.until("this device can answer", fmt.Sprintf(`(() => {
		const b = [...document.querySelectorAll('#interactions [data-card=%s] button')].find((b) => b.textContent.trim() === %s);
		return !!b && !b.disabled;
	})()`, jsonString(card), jsonString(label)), uiWait)
}

func (s *moltenStub) waitRead(t *testing.T, pred func(moltenRead) bool) {
	t.Helper()
	deadline := time.Now().Add(uiWait)
	for {
		reads, _, _ := s.snapshot()
		for _, r := range reads {
			if pred(r) {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("read not seen; reads=%v; %s", reads, "")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (s *moltenStub) waitStop(t *testing.T) map[string]any {
	t.Helper()
	deadline := time.Now().Add(uiWait)
	for {
		_, stops, _ := s.snapshot()
		if len(stops) > 0 {
			return stops[len(stops)-1]
		}
		if time.Now().After(deadline) {
			t.Fatal("stop did not reach the node")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (s *moltenStub) waitRespond(t *testing.T) map[string]any {
	t.Helper()
	deadline := time.Now().Add(uiWait)
	for {
		_, _, responds := s.snapshot()
		if len(responds) > 0 {
			return responds[len(responds)-1]
		}
		if time.Now().After(deadline) {
			t.Fatal("interaction respond did not reach the node")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func shellCard() map[string]any {
	return map[string]any{
		"card":  "shell-1",
		"kind":  "shell",
		"title": "执行命令",
		"fields": []any{
			map[string]any{"label": "命令", "value": strings.Repeat("M", 180) + "TAIL", "mono": true},
			map[string]any{"label": "工作目录", "value": "/synthetic/work", "mono": true},
			map[string]any{"label": "沙箱", "value": "未启用"},
			map[string]any{"label": "超时", "value": "30s"},
			map[string]any{"label": "原因", "value": "synthetic reason"},
		},
		"actions": []any{"approve", "reject"},
	}
}

func moltenPlanCard() map[string]any {
	return map[string]any{
		"card":    "plan-1",
		"kind":    "create_plan",
		"title":   "建计划",
		"fields":  []any{map[string]any{"label": "计划", "value": "synthetic plan"}},
		"actions": []any{"approve"},
	}
}

func TestPWAMoltenSourceSwitch(t *testing.T) {
	p := pairedHostsPage(t)
	stub := &moltenStub{phase: "glass"}
	stub.installRead(p.n)
	p.openMolten(`document.getElementById("thread").textContent.includes("glass answer") && !document.querySelector("#thread .thread-partial")`)
	stub.waitRead(t, func(r moltenRead) bool { return r.After == 11 })
	stub.setPhase("molten")
	p.n.EmitData(protocol.EventConversationsChanged, uiConv, map[string]any{
		"host": "cursor",
		"ids":  []string{uiConv},
		"now":  map[string]any{uiConv: map[string]any{"generating": true}},
	})
	p.until("molten thread replaced", `(() => {
		const thread = document.getElementById("thread");
		const text = thread ? thread.textContent : "";
		const partial = thread && thread.querySelector(":scope > .thread-partial");
		const cache = JSON.parse(localStorage.getItem("tether.cache.v1") || "{}");
		const node = Object.values(cache).find((n) => n && n.threads && n.threads["c-alpha"]);
		const kept = node && node.threads["c-alpha"];
		return text.includes("molten answer") && !text.includes("glass answer") && !text.includes("incremental molten must not stick")
			&& partial && partial.textContent.includes("这次读取不完整") && thread.firstElementChild === partial
			&& kept && kept.source === "molten" && kept.lastRow === 3
			&& !(kept.bubbles || []).some((b) => String(b.text || "").includes("glass"));
	})()`, uiWait)
	reads, _, _ := stub.snapshot()
	var full bool
	for _, r := range reads {
		if r.Phase == "molten" && r.After == 0 && r.Limit == 40 {
			full = true
		}
	}
	if !full {
		t.Fatalf("source change did not full-read; reads=%v", reads)
	}
}

// TestPWAMoltenDelegated: the approval cards of a conversation an agent
// started say which conversation started it, above them, and a card handed
// to that agent says so under its first line.
func TestPWAMoltenDelegated(t *testing.T) {
	p := pairedHostsPage(t)
	page := moltenThread("molten", "", []any{shellCard()})
	page["origin"] = map[string]any{"host": "codex", "title": "ship the fix"}
	page["delegation"] = map[string]any{"shell-1": map[string]any{"delegable": true, "delegated": true}}
	stub := &moltenStub{page: page}
	stub.installRead(p.n)
	stub.installRespond(p.n)
	p.grants([]capability.Action{capability.CursorInteractionRespond}, nil)
	p.openMolten(`document.querySelector('#interactions [data-card="shell-1"]')`)
	p.until("origin line above the card, the note under its first line", `(() => {
		const box = document.getElementById("interactions");
		const first = box.firstElementChild;
		const card = box.querySelector('[data-card="shell-1"]');
		return first.classList.contains("ask-origin") && first.textContent === "由 Codex 对话「ship the fix」发起"
			&& card.children[0].classList.contains("card-head") && card.children[1].classList.contains("card-note") && card.children[1].textContent === "已交给发起 agent"
			&& box.scrollHeight <= box.clientHeight + 1;
	})()`, uiWait)
	p.refreshAnswerGrant("shell-1", "批准")
	if issues := p.layout(390); len(issues) > 0 {
		t.Fatalf("delegated card layout: %s", strings.Join(issues, "; "))
	}
	p.screenshot(filepath.Join(screenshotDir(t), "molten-delegated-390.png"), 390, 844)
	// the owner can still answer it here
	p.click("approve", `#interactions [data-card="shell-1"] button`, "批准")
	if got := stub.waitRespond(t); got["decision"] != "approve" || got["card"] != "shell-1" {
		t.Fatalf("approve sent %#v", got)
	}
}

func TestPWAMoltenApprovalDetail(t *testing.T) {
	p := pairedHostsPage(t)
	stub := &moltenStub{page: moltenThread("molten", "", []any{shellCard(), moltenPlanCard()})}
	stub.installRead(p.n)
	stub.installRespond(p.n)
	p.grants([]capability.Action{capability.CursorInteractionRespond}, nil)
	p.openMolten(`document.querySelector('#interactions [data-card="shell-1"]')`)
	shown := `(() => {
		const card = document.querySelector('#interactions [data-card="shell-1"]');
		const text = card ? card.textContent : "";
		const mono = card && card.querySelector(".molten-mono");
		const style = mono ? getComputedStyle(mono) : null;
		const plan = document.querySelector('#interactions [data-card="plan-1"]');
		return !!card && text.includes("命令") && text.includes("TAIL") && text.includes("工作目录") && text.includes("/synthetic/work")
			&& text.includes("沙箱") && text.includes("未启用") && text.includes("超时") && text.includes("30s") && text.includes("原因") && text.includes("synthetic reason")
			&& !!card.querySelector("button") && [...card.querySelectorAll("button")].some((b) => b.textContent.trim() === "批准")
			&& style && style.whiteSpace === "pre-wrap" && style.overflowWrap === "anywhere"
			&& plan && plan.textContent.includes("打开电脑上 Cursor 的 Agents 窗口后会自动处理") && plan.querySelectorAll("button:not(.card-fold)").length === 0;
	})()`
	p.until("approval card", shown, uiWait)
	p.refreshAnswerGrant("shell-1", "批准")
	if issues := p.layout(390); len(issues) > 0 {
		t.Fatalf("approval card layout: %s", strings.Join(issues, "; "))
	}
	p.click("approve", `#interactions [data-card="shell-1"] button`, "批准")
	got := stub.waitRespond(t)
	if got["decision"] != "approve" || got["card"] != "shell-1" || got["id"] != uiConv {
		t.Fatalf("approve sent %#v", got)
	}
}

// TestPWAMoltenCardPinsButtonsAndFolds: an approval with more rows than a
// phone shows keeps its head and its buttons on screen and scrolls the rows;
// the head's button folds it to one line, and a card drawn again stays folded.
func TestPWAMoltenCardPinsButtonsAndFolds(t *testing.T) {
	p := pairedHostsPage(t)
	tall := func(reason string) map[string]any {
		fields := []any{map[string]any{"label": "命令", "value": "curl -sI https://synthetic.invalid", "mono": true}}
		for i := range 24 {
			fields = append(fields, map[string]any{"label": fmt.Sprintf("字段 %d", i+1), "value": "synthetic value"})
		}
		fields = append(fields, map[string]any{"label": "原因", "value": reason})
		return map[string]any{"card": "tall-1", "kind": "shell", "fields": fields, "actions": []any{"approve", "reject"}}
	}
	stub := &moltenStub{page: moltenThread("molten", "", []any{tall("first reason")})}
	stub.installRead(p.n)
	stub.installRespond(p.n)
	p.grants([]capability.Action{capability.CursorInteractionRespond}, nil)
	p.viewport(390, 844)
	card := `document.querySelector('#interactions [data-card="tall-1"]')`
	p.openMolten(card)
	p.refreshAnswerGrant("tall-1", "批准")
	pinned := `(() => {
		const c = ` + card + `;
		const body = c.querySelector(":scope > .card-scroll");
		const head = c.querySelector(":scope > .card-head");
		const fold = head && head.querySelector(".card-fold");
		const seen = (el) => { const r = el.getBoundingClientRect(); return r.height > 0 && r.top >= 0 && r.bottom <= innerHeight; };
		const bs = [...c.querySelectorAll(":scope > .row .btn")];
		return !!body && body.scrollHeight > body.clientHeight + 200 && !!fold && fold.getAttribute("aria-expanded") === "true" && fold.getAttribute("aria-label") === "收起"
			&& head.textContent.includes("Shell 命令待批准") && seen(head) && bs.length === 2 && bs.every((b) => seen(b) && b.getBoundingClientRect().height <= 36)
			&& document.getElementById("interactions").scrollHeight <= document.getElementById("interactions").clientHeight + 1
			&& document.querySelector(".composer").getBoundingClientRect().bottom <= innerHeight + 1;
	})()`
	p.until("head and buttons on screen, the rows scroll", pinned, uiWait)
	p.screenshot(filepath.Join(screenshotDir(t), "molten-tall-card-390.png"), 390, 844)
	if issues := p.layout(390); len(issues) > 0 {
		t.Fatalf("tall card layout: %s", strings.Join(issues, "; "))
	}

	folded := `(() => {
		const c = ` + card + `;
		const fold = c.querySelector(".card-fold");
		return c.hasAttribute("data-folded") && fold.getAttribute("aria-expanded") === "false" && fold.getAttribute("aria-label") === "展开"
			&& c.getBoundingClientRect().height < 64 && [...c.querySelectorAll(":scope > .row .btn")].every((b) => b.getBoundingClientRect().height === 0)
			&& c.querySelector(".card-head").textContent.includes("Shell 命令待批准");
	})()`
	p.click("fold", `#interactions [data-card="tall-1"] .card-fold`, "")
	p.until("folded to its head", folded, uiWait)
	p.screenshot(filepath.Join(screenshotDir(t), "molten-folded-card-390.png"), 390, 844)

	// the same request drawn again, with other words, stays folded
	stub.setPage(moltenThread("molten", "", []any{tall("second reason")}))
	p.n.EmitData(protocol.EventConversationsChanged, uiConv, map[string]any{"host": "cursor", "ids": []string{uiConv}})
	p.until("drawn again", card+` && `+card+`.textContent.includes("second reason")`, uiWait)
	p.until("still folded", folded, uiWait)

	p.click("unfold", `#interactions [data-card="tall-1"] .card-fold`, "")
	p.until("open again", pinned, uiWait)
	p.click("approve", `#interactions [data-card="tall-1"] .row button`, "批准")
	if got := stub.waitRespond(t); got["decision"] != "approve" || got["card"] != "tall-1" {
		t.Fatalf("approve sent %#v", got)
	}
}

func TestPWAMoltenFormCard(t *testing.T) {
	p := pairedHostsPage(t)
	card := map[string]any{
		"card":  "miform",
		"kind":  "mcp_form",
		"title": "填写参数",
		"form": []any{
			map[string]any{"name": "city", "label": "城市", "type": "string", "required": true},
			map[string]any{"name": "count", "label": "次数", "type": "integer", "required": true},
			map[string]any{"name": "ok", "label": "确认", "type": "boolean"},
		},
		"actions": []any{"accept", "decline", "cancel"},
	}
	stub := &moltenStub{page: moltenThread("molten", "", []any{card})}
	stub.installRead(p.n)
	stub.installRespond(p.n)
	p.grants([]capability.Action{capability.CursorInteractionRespond}, nil)
	p.openMolten(`document.querySelector('#interactions [data-card="miform"] input[data-name="city"]')`)
	p.until("form actions", `["接受","拒绝","取消"].every((w) => [...document.querySelectorAll('#interactions [data-card="miform"] button')].some((b) => b.textContent.trim() === w))`, uiWait)
	p.refreshAnswerGrant("miform", "接受")
	p.fill("city", `#interactions input[data-name="city"]`, "synthetic")
	p.fill("count", `#interactions input[data-name="count"]`, "2")
	p.click("ok", `#interactions input[data-name="ok"]`, "")
	p.click("accept", `#interactions [data-card="miform"] button`, "接受")
	got := stub.waitRespond(t)
	if got["decision"] != "accept" || got["card"] != "miform" || got["id"] != uiConv {
		t.Fatalf("accept sent %#v", got)
	}
	content, _ := got["content"].(map[string]any)
	if content["city"] != "synthetic" || content["count"] != float64(2) || content["ok"] != true {
		t.Fatalf("form content %#v", got["content"])
	}
}

func TestPWAMoltenLocalOnlyCard(t *testing.T) {
	p := pairedHostsPage(t)
	card := map[string]any{
		"card":       "local-1",
		"kind":       "shell",
		"local_only": true,
		"title":      "本机处理",
		"fields":     []any{map[string]any{"label": "命令", "value": "rm -rf /synthetic/secret", "mono": true}},
		"actions":    []any{"approve", "reject"},
	}
	stub := &moltenStub{page: moltenThread("molten", "", []any{card})}
	stub.installRead(p.n)
	p.openMolten(`document.querySelector('#interactions [data-card="local-1"]')`)
	p.until("local only", `(() => {
		const card = document.querySelector('#interactions [data-card="local-1"]');
		const text = card ? card.textContent : "";
		return text.includes("请在电脑上处理") && !text.includes("rm -rf") && card.querySelectorAll("button").length === 0;
	})()`, uiWait)
}

func TestPWAMoltenEscapedVisible(t *testing.T) {
	p := pairedHostsPage(t)
	raw := "echo " + "\u202e" + "\u200b" + "\u00ad" + "\u3164" + string(rune(0xE0001)) + "\u0007" + "\u0085" + "\uFFF9" + "\u2060" + "\u2028" + "\n" + "done"
	card := map[string]any{
		"card":  "esc-1",
		"kind":  "shell",
		"title": "执行命令",
		"fields": []any{
			map[string]any{"label": "命令", "value": raw, "mono": true},
		},
		"actions": []any{"approve"},
	}
	stub := &moltenStub{page: moltenThread("molten", "", []any{card})}
	stub.installRead(p.n)
	p.openMolten(`document.querySelector('#interactions [data-card="esc-1"] .molten-mono')`)
	p.until("escaped command", `(() => {
		const card = document.querySelector('#interactions [data-card="esc-1"]');
		const text = card ? card.textContent : "";
		const want = ["\\u{202E}", "\\u{200B}", "\\u{00AD}", "\\u{3164}", "\\u{E0001}", "\\u{0007}", "\\u{0085}", "\\u{FFF9}", "\\u{2060}", "\\u{2028}"];
		return want.every((s) => text.includes(s)) && text.includes("不可见") && text.includes("共 2 行") && text.includes("echo ") && text.includes("done");
	})()`, uiWait)
}

func TestPWAMoltenObjectArgShown(t *testing.T) {
	p := pairedHostsPage(t)
	card := map[string]any{
		"card":  "mcp-obj",
		"kind":  "mcp",
		"title": "MCP 工具待批准",
		"fields": []any{
			map[string]any{"label": "说明", "value": "plain <ok>"},
			map[string]any{"label": "次数", "value": 12},
			map[string]any{"label": "开关", "value": true},
			map[string]any{
				"label": "meta",
				"mono":  true,
				"value": map[string]any{
					"q":      "a<b>c&d\u202ez",
					"nested": map[string]any{"k": []any{"x<y"}},
				},
			},
		},
		"actions": []any{"approve", "reject"},
	}
	stub := &moltenStub{page: moltenThread("molten", "", []any{card})}
	stub.installRead(p.n)
	p.openMolten(`document.querySelector('#interactions [data-card="mcp-obj"] .molten-mono')`)
	p.until("mcp object argument", `(() => {
		const card = document.querySelector('#interactions [data-card="mcp-obj"]');
		const cell = (label) => {
			const row = [...card.querySelectorAll(".molten-fields > div")].find((div) => div.querySelector("dt")?.textContent === label);
			return row ? row.querySelector("dd") : null;
		};
		const meta = cell("meta");
		const text = meta ? meta.textContent : "";
		const note = meta && meta.parentElement.querySelector(".molten-escaped");
		const buttons = [...card.querySelectorAll("button")].map((b) => b.textContent.trim());
		return cell("说明")?.textContent === "plain <ok>"
			&& cell("次数")?.textContent === "12"
			&& cell("开关")?.textContent === "true"
			&& text.includes('{"nested":{"k":["x<y"]}')
			&& text.includes('"q":"a<b>c&d\\u{202E}z"')
			&& !text.includes("[object Object]")
			&& !text.includes("\\u003c") && !text.includes("\\u003e") && !text.includes("\\u0026")
			&& !text.includes(", ") && !text.includes(": ") && !text.includes("\n")
			&& ![...text].some((ch) => ch.codePointAt(0) === 0x202E)
			&& meta.childNodes.length === 1 && meta.childNodes[0].nodeType === Node.TEXT_NODE
			&& note && note.textContent.includes("不可见")
			&& buttons.includes("批准");
	})()`, uiWait)
	if issues := p.layout(390); len(issues) > 0 {
		t.Fatalf("object argument layout: %s", strings.Join(issues, "; "))
	}
}

func TestPWAMoltenEscalationBanner(t *testing.T) {
	p := pairedHostsPage(t)
	card := map[string]any{
		"card":      "mode-1",
		"kind":      "switch_mode",
		"title":     "切换模式",
		"escalates": true,
		"fields":    []any{map[string]any{"label": "目标模式", "value": "agent"}},
		"actions":   []any{"approve", "reject"},
	}
	stub := &moltenStub{page: moltenThread("molten", "", []any{card})}
	stub.installRead(p.n)
	p.openMolten(`document.querySelector('#interactions .molten-escalates')`)
	p.until("escalation bar", `(() => {
		const card = document.querySelector('#interactions [data-card="mode-1"]');
		const bar = card && card.querySelector(".molten-escalates");
		const style = bar ? getComputedStyle(bar) : null;
		const labels = card ? [...card.querySelectorAll("button")].map((b) => b.textContent.trim()) : [];
		return bar && bar.textContent.trim() === "自主程度提高" && card.textContent.includes("目标模式") && card.textContent.includes("agent")
			&& labels.includes("批准") && labels.includes("拒绝")
			&& style && style.backgroundColor !== "rgba(0, 0, 0, 0)" && style.borderLeftWidth !== "0px";
	})()`, uiWait)
}

func TestPWAMoltenStopButton(t *testing.T) {
	p := pairedHostsPage(t)
	stub := &moltenStub{page: moltenThread("molten", "turn-1", nil)}
	stub.installRead(p.n)
	stub.installStatus(p.n)
	stub.installStop(p.n)
	stub.setControl(false, "daemon-missing")
	p.n.EmitData(protocol.EventCursorStarted, "", nil)
	p.openMolten(`document.getElementById("thread").textContent.includes("synthetic molten answer") && document.getElementById("stop") && document.getElementById("stop").hidden && document.getElementById("thread").dataset.source === "molten" && document.getElementById("thread").dataset.turn === "turn-1"`)

	stub.setPage(moltenThread("glass", "turn-1", nil))
	p.n.EmitData(protocol.EventConversationsChanged, uiConv, map[string]any{
		"host": "cursor",
		"ids":  []string{uiConv},
		"now":  map[string]any{uiConv: map[string]any{"generating": true}},
	})
	p.until("glass hides stop", `document.getElementById("thread").dataset.source === "glass" && document.getElementById("stop").hidden`, uiWait)

	stub.setPage(moltenThread("molten", "", nil))
	p.n.EmitData(protocol.EventConversationsChanged, uiConv, map[string]any{
		"host": "cursor",
		"ids":  []string{uiConv},
		"now":  map[string]any{uiConv: map[string]any{"generating": true}},
	})
	p.until("no turn hides stop", `document.getElementById("thread").dataset.source === "molten" && !document.getElementById("thread").dataset.turn && document.getElementById("stop").hidden`, uiWait)

	stub.setPage(moltenThread("molten", "turn-1", nil))
	p.n.EmitData(protocol.EventConversationsChanged, uiConv, map[string]any{
		"host": "cursor",
		"ids":  []string{uiConv},
		"now":  map[string]any{uiConv: map[string]any{"generating": true}},
	})
	p.until("control off hides stop", `document.getElementById("thread").dataset.turn === "turn-1" && document.getElementById("stop").hidden`, uiWait)

	stub.setControl(true, "")
	p.n.EmitData(protocol.EventCursorStarted, "", nil)
	p.until("stop shown", `document.getElementById("stop") && !document.getElementById("stop").hidden`, uiWait)

	p.click("stop without grant", "#stop", "停止")
	p.until("grant command", toastHas("tether devices grant ")+` && `+toastHas("cursor.conversation.interrupt"), uiWait)
	if _, stops, _ := stub.snapshot(); len(stops) != 0 {
		t.Fatalf("unauthorized stop reached the handler: %#v", stops)
	}

	p.grants([]capability.Action{capability.CursorInterrupt}, nil)
	before := p.asked("conversation.read")
	p.click("stop", "#stop", "停止")
	p.until("changed hint", toastHas("这一轮已结束，新的一轮没有停"), uiWait)
	got := stub.waitStop(t)
	if got["id"] != uiConv || got["turn"] != "turn-1" {
		t.Fatalf("stop sent %#v", got)
	}
	p.until("reread", `window.__tetherActions.filter((a) => a === "conversation.read").length > `+itoa(before), uiWait)
}

func TestPWAMoltenSourceShiftRetry(t *testing.T) {
	p := pairedHostsPage(t)
	stub := &moltenStub{phase: "glass"}
	stub.installRead(p.n)
	p.openMolten(`document.getElementById("thread").textContent.includes("glass answer")`)
	stub.waitRead(t, func(r moltenRead) bool { return r.After == 11 })
	stub.setFailFull(1)
	stub.setPhase("molten")
	p.n.EmitData(protocol.EventConversationsChanged, uiConv, map[string]any{
		"host": "cursor",
		"ids":  []string{uiConv},
		"now":  map[string]any{uiConv: map[string]any{"generating": true}},
	})
	// The failed full read keeps the glass thread. A later incremental can
	// replace it once that read has settled. Either one is a pass; the poison
	// page must not be appended onto the glass rows.
	held := false
	deadline := time.Now().Add(uiWait)
	for {
		if stub.failureCount() == 0 && time.Now().After(deadline) {
			t.Fatalf("source change did not fail a full read; %s", p.state())
		}
		var view struct {
			Hold   bool `json:"hold"`
			Done   bool `json:"done"`
			Poison bool `json:"poison"`
		}
		p.evalInto(`(() => {
			const thread = document.getElementById("thread");
			const text = thread ? thread.textContent : "";
			const poison = text.includes("incremental molten must not stick");
			const toast = !document.getElementById("toast").hidden && document.getElementById("toast").textContent.includes("synthetic source read failed");
			return {
				poison,
				hold: text.includes("glass answer") && !text.includes("molten answer") && thread.dataset.source === "glass" && toast && !poison,
				done: text.includes("molten answer") && !text.includes("glass answer") && thread.dataset.source === "molten" && !poison,
			};
		})()`, &view)
		if view.Poison {
			t.Fatalf("incremental page was appended; %s", p.state())
		}
		if view.Hold {
			held = true
			break
		}
		if view.Done && stub.failureCount() > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("failed replacement did not keep or replace the thread; %s", p.state())
		}
		time.Sleep(20 * time.Millisecond)
	}
	if held {
		stub.setPhase("molten")
		p.n.EmitData(protocol.EventConversationsChanged, uiConv, map[string]any{
			"host": "cursor",
			"ids":  []string{uiConv},
			"now":  map[string]any{uiConv: map[string]any{"generating": true}},
		})
	}
	p.until("retry replaces the thread", `(() => {
		const thread = document.getElementById("thread");
		const text = thread ? thread.textContent : "";
		const cache = JSON.parse(localStorage.getItem("tether.cache.v1") || "{}");
		const node = Object.values(cache).find((n) => n && n.threads && n.threads["c-alpha"]);
		const kept = node && node.threads["c-alpha"];
		return text.includes("molten answer") && !text.includes("glass answer") && !text.includes("incremental molten must not stick")
			&& thread.dataset.source === "molten" && kept && kept.source === "molten" && kept.lastRow === 3;
	})()`, uiWait)
}

func TestPWAMoltenOlderSourceShift(t *testing.T) {
	p := pairedHostsPage(t)
	stub := &moltenStub{
		page: map[string]any{
			"source": "molten",
			"bubbles": []any{
				map[string]any{"id": "m1", "rowid": int64(2), "role": "user", "text": "molten question"},
				map[string]any{"id": "m2", "rowid": int64(3), "role": "assistant", "text": "molten answer"},
			},
			"next_after_rowid":  int64(3),
			"next_before_rowid": int64(2),
		},
		older: map[string]any{
			"source": "glass",
			"bubbles": []any{
				map[string]any{"id": "old", "rowid": int64(1), "role": "user", "text": "glass older must not stick"},
			},
			"next_after_rowid": int64(1),
		},
		replacement: map[string]any{
			"source": "glass",
			"bubbles": []any{
				map[string]any{"id": "w", "rowid": int64(11), "role": "assistant", "text": "glass whole"},
			},
			"next_after_rowid": int64(11),
		},
	}
	stub.installRead(p.n)
	p.openMolten(`(() => {
		const thread = document.getElementById("thread");
		const text = thread ? thread.textContent : "";
		return text.includes("molten answer") || (text.includes("glass whole") && !text.includes("glass older must not stick") && thread.dataset.source === "glass");
	})()`)
	var replaced bool
	p.evalInto(`document.getElementById("thread").textContent.includes("glass whole")`, &replaced)
	if !replaced {
		p.eval(scrollThreadUp)
	}
	p.until("older page from the other source is dropped", `(() => {
		const thread = document.getElementById("thread");
		const text = thread ? thread.textContent : "";
		return text.includes("glass whole") && !text.includes("glass older must not stick") && !text.includes("molten answer")
			&& thread.dataset.source === "glass";
	})()`, uiWait)
	reads, _, _ := stub.snapshot()
	beforeAt := -1
	fullAfter := false
	for i, r := range reads {
		if r.Before > 0 && beforeAt < 0 {
			beforeAt = i
		}
		if beforeAt >= 0 && i > beforeAt && r.After == 0 && r.Before == 0 && r.Limit == 40 {
			fullAfter = true
		}
	}
	if beforeAt < 0 || !fullAfter {
		t.Fatalf("before-read did not lead to a full read; reads=%v", reads)
	}
}

func toolBubble(id string, row int64, summary string) map[string]any {
	return map[string]any{
		"id": id, "rowid": row, "role": "tool",
		"tool": map[string]any{"name": "shell", "summary": summary, "status": "completed"},
	}
}

func TestPWAMoltenPartialStaysFirst(t *testing.T) {
	p := pairedHostsPage(t)
	stub := &moltenStub{
		page: map[string]any{
			"source":  "molten",
			"partial": true,
			"bubbles": []any{
				toolBubble("t21", 21, "step-21"),
				toolBubble("t22", 22, "step-22"),
				map[string]any{"id": "a", "rowid": int64(23), "role": "assistant", "text": "molten answer"},
			},
			"next_after_rowid":  int64(23),
			"next_before_rowid": int64(21),
		},
		older: map[string]any{
			"source": "molten",
			"bubbles": []any{
				map[string]any{"id": "u", "rowid": int64(18), "role": "user", "text": "older molten line"},
				toolBubble("t19", 19, "step-19"),
				toolBubble("t20", 20, "step-20"),
			},
			"next_after_rowid": int64(20),
		},
	}
	stub.installRead(p.n)
	p.openMolten(`document.getElementById("thread").textContent.includes("molten answer") && document.querySelector("#thread > .thread-partial")`)
	p.eval(scrollThreadUp)
	p.until("partial stays first and the run joins", `(() => {
		const thread = document.getElementById("thread");
		if (!thread) return false;
		const partial = thread.firstElementChild;
		const run = thread.querySelector(":scope > details.tool-run");
		const text = thread.textContent;
		return partial && partial.classList.contains("thread-partial")
			&& text.includes("older molten line") && text.includes("molten answer")
			&& thread.querySelectorAll(":scope > details.tool-run").length === 1
			&& thread.querySelectorAll(":scope > .bubble.tool").length === 0
			&& run && (partial.compareDocumentPosition(run) & Node.DOCUMENT_POSITION_FOLLOWING);
	})()`, uiWait)
}

func TestPWAMoltenFormStrict(t *testing.T) {
	p := pairedHostsPage(t)
	card := map[string]any{
		"card":  "strict",
		"kind":  "mcp_form",
		"title": "填写参数",
		"form": []any{
			map[string]any{"name": "ok", "label": "确认", "type": "boolean", "required": true},
			map[string]any{"name": "count", "label": "次数", "type": "integer"},
		},
		"actions": []any{"accept"},
	}
	stub := &moltenStub{page: moltenThread("molten", "", []any{card})}
	stub.installRead(p.n)
	stub.installRespond(p.n)
	p.grants([]capability.Action{capability.CursorInteractionRespond}, nil)
	p.openMolten(`document.querySelector('#interactions input[data-name="count"]')`)
	p.until("integer input", `document.querySelector('#interactions input[data-name="count"]').inputMode === "numeric"`, uiWait)
	p.refreshAnswerGrant("strict", "接受")
	p.fill("decimal", `#interactions input[data-name="count"]`, "2.9")
	p.click("accept decimal", `#interactions [data-card="strict"] button`, "接受")
	p.until("decimal blocked", toastHas("请先填写完整"), uiWait)
	p.fill("junk", `#interactions input[data-name="count"]`, "10abc")
	p.click("accept junk", `#interactions [data-card="strict"] button`, "接受")
	p.until("junk blocked", toastHas("请先填写完整"), uiWait)
	if _, _, responds := stub.snapshot(); len(responds) != 0 {
		t.Fatalf("a partial integer was sent: %#v", responds)
	}
	p.fill("whole", `#interactions input[data-name="count"]`, "2")
	p.click("accept false", `#interactions [data-card="strict"] button`, "接受")
	got := stub.waitRespond(t)
	content, _ := got["content"].(map[string]any)
	if got["decision"] != "accept" || content["ok"] != false || content["count"] != float64(2) {
		t.Fatalf("strict form sent %#v", got)
	}
}

func TestPWAMoltenFullReadClears(t *testing.T) {
	p := pairedHostsPage(t)
	card := map[string]any{
		"card":    "live-1",
		"kind":    "shell",
		"title":   "执行命令",
		"fields":  []any{map[string]any{"label": "命令", "value": "echo synthetic"}},
		"actions": []any{"approve"},
	}
	stub := &moltenStub{page: moltenThread("molten", "turn-1", []any{card})}
	stub.installRead(p.n)
	stub.installStatus(p.n)
	stub.setControl(true, "")
	p.n.EmitData(protocol.EventCursorStarted, "", nil)
	p.openMolten(`!document.getElementById("stop").hidden && document.querySelector('#interactions [data-card="live-1"]')`)
	stub.mark()
	stub.setPage(map[string]any{
		"source":           "molten",
		"bubbles":          moltenBubbles(),
		"next_after_rowid": int64(2),
	})
	p.n.EmitData(protocol.EventConversationsChanged, uiConv, map[string]any{
		"host": "cursor",
		"ids":  []string{uiConv},
		"now":  map[string]any{uiConv: map[string]any{"generating": true}},
	})
	stub.waitRead(t, func(r moltenRead) bool { return r.Gen > 0 && r.After > 0 && r.Limit == 100 })
	p.until("incremental read keeps the turn and the card", `!document.getElementById("stop").hidden && document.querySelector('#interactions [data-card="live-1"]') && document.getElementById("thread").dataset.turn === "turn-1"`, uiWait)
	p.n.EmitData(protocol.EventConversationsChanged, uiConv, map[string]any{
		"host": "cursor",
		"ids":  []string{uiConv},
		"now":  map[string]any{uiConv: map[string]any{"generating": false}},
	})
	p.until("full read drops a missing turn and missing cards", `document.getElementById("stop").hidden && !document.querySelector('#interactions [data-card="live-1"]') && !document.getElementById("thread").dataset.turn`, uiWait)
}

func TestPWAMoltenEscapedLabels(t *testing.T) {
	p := pairedHostsPage(t)
	card := map[string]any{
		"card":  "labels",
		"kind":  "mcp_form",
		"title": "标题\u202e",
		"fields": []any{
			map[string]any{"label": "命令\u200b", "value": "ok"},
		},
		"form": []any{
			map[string]any{"name": "mode", "label": "模式\u00ad", "type": "string", "enum": []any{"\u202eagent", "plan"}},
		},
		"actions": []any{"accept"},
	}
	stub := &moltenStub{page: moltenThread("molten", "", []any{card})}
	stub.installRead(p.n)
	p.openMolten(`document.querySelector('#interactions [data-card="labels"] option')`)
	p.until("labels shown, enum value raw", `(() => {
		const card = document.querySelector('#interactions [data-card="labels"]');
		if (!card) return false;
		const text = card.textContent;
		const opt = card.querySelector("option");
		const sig = card.dataset.sig || "";
		return text.includes("\\u{202E}") && text.includes("\\u{200B}") && text.includes("\\u{00AD}")
			&& opt && opt.value.codePointAt(0) === 0x202E && opt.textContent.includes("\\u{202E}")
			&& !opt.value.includes("\\u{")
			&& /^[0-9a-f]+$/.test(sig) && !sig.includes(String.fromCodePoint(0x202E));
	})()`, uiWait)
}

func TestPWAMoltenControlStatus(t *testing.T) {
	p := pairedHostsPage(t)
	stub := &moltenStub{}
	stub.installStatus(p.n)
	stub.setControl(false, "daemon-missing")
	p.click("tools", "#tabs a", "设置")
	p.until("tools", `document.querySelector("#view h1")?.textContent === "设置"`, uiWait)
	p.click("computer tab", ".settings-tabs button", "电脑")
	p.click("refresh off", "#tools-status button", "刷新")
	p.until("control off", `(() => {
		const row = [...document.querySelectorAll("#tools-status .status-summary div")].find((r) => r.querySelector("dt")?.textContent === "Molten 控制面");
		return row && row.querySelector("dd")?.textContent === "已关（daemon-missing）";
	})()`, uiWait)
	stub.setControl(true, "daemon-missing")
	p.click("refresh on", "#tools-status button", "刷新")
	p.until("control on", `(() => {
		const row = [...document.querySelectorAll("#tools-status .status-summary div")].find((r) => r.querySelector("dt")?.textContent === "Molten 控制面");
		return row && row.querySelector("dd")?.textContent === "已开";
	})()`, uiWait)
}

func moltenQuiet() map[string]any {
	return map[string]any{
		"source":           "molten",
		"bubbles":          moltenBubbles(),
		"next_after_rowid": int64(2),
		"generating":       false,
	}
}

// installStopCode refuses the stop as the Molten interrupt does: a
// bad_request whose message is the word.
func (s *moltenStub) installStopCode(n *Node, word string, next map[string]any) {
	n.Handle(string(capability.CursorInterrupt), func(_ context.Context, _ Caller, raw json.RawMessage) (any, error) {
		var args map[string]any
		_ = json.Unmarshal(raw, &args)
		s.mu.Lock()
		s.stops = append(s.stops, args)
		if next != nil {
			s.page = next
		}
		s.mu.Unlock()
		return nil, protocol.NewError(protocol.CodeBadRequest, "%s", word)
	})
}

func openRunningMolten(t *testing.T, stub *moltenStub, p *hostsPage) {
	t.Helper()
	stub.installRead(p.n)
	stub.installStatus(p.n)
	stub.setControl(true, "")
	p.n.EmitData(protocol.EventCursorStarted, "", nil)
	p.grants([]capability.Action{capability.CursorInterrupt}, nil)
	p.openMolten(`!document.getElementById("stop").hidden && document.getElementById("thread").dataset.turn === "turn-1"`)
}

func TestPWAMoltenStopChangedClears(t *testing.T) {
	p := pairedHostsPage(t)
	stub := &moltenStub{page: moltenThread("molten", "turn-1", nil)}
	stub.installStopCode(p.n, "changed", moltenQuiet())
	openRunningMolten(t, stub, p)
	n := len(mustReads(stub))
	p.click("stop changed", "#stop", "停止")
	p.until("changed full read hides stop", `document.getElementById("stop").hidden && !document.getElementById("thread").dataset.turn && `+toastHas("这一轮已结束，新的一轮没有停"), uiWait)
	if !sawFullRead(stub, n) {
		t.Fatalf("changed did not full-read; reads=%v", mustReads(stub))
	}
}

func TestPWAMoltenStopNotRunning(t *testing.T) {
	p := pairedHostsPage(t)
	stub := &moltenStub{page: moltenThread("molten", "turn-1", nil)}
	stub.installStopCode(p.n, "not-running", moltenQuiet())
	openRunningMolten(t, stub, p)
	n := len(mustReads(stub))
	p.click("stop not running", "#stop", "停止")
	p.until("not-running full read hides stop", `document.getElementById("stop").hidden && !document.getElementById("thread").dataset.turn && `+toastHas("现在没有在生成"), uiWait)
	if !sawFullRead(stub, n) {
		t.Fatalf("not-running did not full-read; reads=%v", mustReads(stub))
	}
}

// TestPWAMoltenSendNow: a row queued for a running Molten turn says that
// sending it now stops the turn, sends the row by id, and tells what the node
// did: the turn stopped and the row goes next.
func TestPWAMoltenSendNow(t *testing.T) {
	p := pairedHostsPage(t)
	it, _, err := p.n.Queue.EnqueueFor(hostCursorMolten, uiConv, "synthetic molten queued line", "local", "", "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	stub := &moltenStub{page: moltenThread("molten", "turn-1", nil)}
	stub.installRead(p.n)
	got := make(chan map[string]any, 1)
	p.n.Handle("conversation.send", func(_ context.Context, _ Caller, raw json.RawMessage) (any, error) {
		var args map[string]any
		_ = json.Unmarshal(raw, &args)
		got <- args
		return map[string]any{"queued": true, "item_id": it.ID, "position": 1, "how": "stop"}, nil
	})
	p.openMolten(`!!document.querySelector("#queue .queue-send") && !!document.querySelector("#queue .queue-steer")`)
	p.until("stop-and-send needs the interrupt grant", `(() => {
	  const stop = document.querySelector("#queue .queue-send");
	  return !!stop && stop.disabled && stop.title.includes("tether devices grant") && stop.title.includes("cursor.conversation.interrupt");
	})()`, uiWait)
	p.grants([]capability.Action{capability.CursorInterrupt}, nil)
	p.n.EmitData(protocol.EventCursorStarted, "", nil)
	p.until("stop-and-send enabled", `(() => {
	  const stop = document.querySelector("#queue .queue-send");
	  return !!stop && !stop.disabled;
	})()`, uiWait)
	p.until("the row offers stop and steer, and stop is the default", `(() => {
	  const stop = document.querySelector("#queue .queue-send");
	  const steer = document.querySelector("#queue .queue-steer");
	  return stop?.getAttribute("aria-label") === "停止并发出" && stop.classList.contains("is-default")
	    && steer?.getAttribute("aria-label") === "插话" && !steer.classList.contains("is-default")
	    && steer.disabled && steer.title === "在 Cursor 设置里把队列的立即发送改成插话后可用"
	    && stop.textContent.trim() === "" && !document.getElementById("queue").textContent.includes("null");
	})()`, uiWait)
	p.click("send now", "#queue .queue-send", "停止并发出")
	select {
	case args := <-got:
		if args["id"] != uiConv || args["item_id"] != it.ID || args["now"] != true || args["steer"] == true {
			t.Fatalf("send now %v", args)
		}
	case <-time.After(uiWait):
		t.Fatal("send now did not reach the node")
	}
	p.until("told it stopped", toastHas("已停下当前回复，这条接着发出"), uiWait)
}

// TestPWAMoltenSteer: the return button is the highlighted one when Cursor's
// manual setting is steer, and tapping it asks the node to steer that row.
func TestPWAMoltenSteer(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	if err := os.WriteFile(path, []byte("{\n  // highlight the steer button\n  \"cursor.composer.queueManualSendBehavior2\": \"steer\",\n}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	p := openHostsPage(t, path)
	it, _, err := p.n.Queue.EnqueueFor(hostCursorMolten, uiConv, "synthetic molten queued line", "local", "", "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	stub := &moltenStub{page: moltenThread("molten", "turn-1", nil)}
	stub.installRead(p.n)
	got := make(chan map[string]any, 1)
	p.n.Handle("conversation.send", func(_ context.Context, _ Caller, raw json.RawMessage) (any, error) {
		var args map[string]any
		_ = json.Unmarshal(raw, &args)
		got <- args
		return map[string]any{"sent": true, "how": "steer", "turn_id": "turn-1"}, nil
	})
	p.openMolten(`!!document.querySelector("#queue .queue-steer.is-default")`)
	p.until("steer is highlighted and stop is not", `(() => {
	  const stop = document.querySelector("#queue .queue-send");
	  const steer = document.querySelector("#queue .queue-steer");
	  return stop?.getAttribute("aria-label") === "停止并发出" && !stop.classList.contains("is-default")
	    && steer?.getAttribute("aria-label") === "插话" && steer.classList.contains("is-default") && !steer.disabled;
	})()`, uiWait)
	p.click("steer", "#queue .queue-steer", "插话")
	select {
	case args := <-got:
		if args["id"] != uiConv || args["item_id"] != it.ID || args["now"] != true || args["steer"] != true {
			t.Fatalf("steer %v", args)
		}
	case <-time.After(uiWait):
		t.Fatal("steer did not reach the node")
	}
	p.until("told it was inserted", toastHas("已插入当前回复"), uiWait)
}

// TestPWAMoltenComputerRowNoText: a row queued on the computer whose text the
// node could not read says so instead of drawing an empty row.
func TestPWAMoltenComputerRowNoText(t *testing.T) {
	p := pairedHostsPage(t)
	stub := &moltenStub{page: moltenThread("molten", "turn-1", nil)}
	stub.installRead(p.n)
	p.n.Handle("queue.list", func(context.Context, Caller, json.RawMessage) (any, error) {
		return map[string]any{"items": []any{}, "cursor_items": []any{map[string]any{"id": "held-1", "preview": ""}}}, nil
	})
	p.openMolten(`!!document.querySelector("#queue .queue-cursor li")`)
	p.until("the row says why it has no text", `(() => {
	  const text = document.querySelector("#queue .queue-cursor li .text");
	  return text.textContent === "读不到文字，请在电脑上看" && text.hasAttribute("data-empty") && !text.hasAttribute("title")
	    && !document.getElementById("queue").textContent.includes("null");
	})()`, uiWait)
}

// TestPWAMoltenQuestionAnswered: a question a Molten turn waits on comes in
// the read and is answered from its card through cursor.ask.respond.
func TestPWAMoltenQuestionAnswered(t *testing.T) {
	p := pairedHostsPage(t)
	page := moltenThread("molten", "turn-1", nil)
	page["asks"] = []any{map[string]any{
		"conversation": uiConv, "tool_call_id": "mq-1", "title": "Synthetic molten pick",
		"questions": []any{map[string]any{"id": "choice", "prompt": "Which synthetic option?", "options": []any{
			map[string]any{"id": "A", "label": "Option A"}, map[string]any{"id": "B", "label": "Option B"},
		}}},
	}}
	stub := &moltenStub{page: page}
	stub.installRead(p.n)
	got := make(chan map[string]any, 1)
	p.n.Handle(string(capability.CursorAskRespond), func(_ context.Context, _ Caller, raw json.RawMessage) (any, error) {
		var args map[string]any
		_ = json.Unmarshal(raw, &args)
		stub.setPage(moltenThread("molten", "turn-1", nil))
		got <- args
		return map[string]bool{"answered": true}, nil
	})
	card := `#asks .cursor-ask[data-ask="mq-1"]`
	p.openMolten(`!!document.querySelector(` + jsonString(card) + `)`)
	p.click("pick B", card+" label.ask-option", "Option B")
	p.click("submit", card+" button", "提交")
	select {
	case args := <-got:
		answers, _ := args["answers"].(map[string]any)
		picked, _ := answers["choice"].([]any)
		if args["id"] != uiConv || args["tool_call_id"] != "mq-1" || len(picked) != 1 || picked[0] != "B" {
			t.Fatalf("answer %v", args)
		}
	case <-time.After(uiWait):
		t.Fatal("the answer did not reach the node")
	}
	p.until("the card goes", `!document.querySelector(`+jsonString(card)+`) && `+toastHas("已回答"), uiWait)
}

func TestPWAMoltenFullOmitsPartial(t *testing.T) {
	p := pairedHostsPage(t)
	page := map[string]any{
		"source":  "molten",
		"partial": true,
		"bubbles": []any{
			map[string]any{"id": "m1", "rowid": int64(2), "role": "user", "text": "molten question"},
			map[string]any{"id": "m2", "rowid": int64(3), "role": "assistant", "text": "molten answer"},
		},
		"next_after_rowid": int64(3),
	}
	stub := &moltenStub{page: page}
	stub.installRead(p.n)
	p.openMolten(`document.querySelector("#thread > .thread-partial") && document.getElementById("thread").textContent.includes("molten answer")`)
	stub.mark()
	stub.setPage(map[string]any{
		"source": "molten",
		"bubbles": []any{
			map[string]any{"id": "m1", "rowid": int64(2), "role": "user", "text": "molten question"},
			map[string]any{"id": "m2", "rowid": int64(3), "role": "assistant", "text": "molten answer"},
		},
		"next_after_rowid": int64(3),
	})
	p.n.EmitData(protocol.EventConversationsChanged, uiConv, map[string]any{
		"host": "cursor",
		"ids":  []string{uiConv},
		"now":  map[string]any{uiConv: map[string]any{"generating": true}},
	})
	stub.waitRead(t, func(r moltenRead) bool { return r.Gen > 0 && r.After > 0 && r.Limit == 100 })
	p.until("incremental read keeps the incomplete line", `document.querySelector("#thread > .thread-partial") && document.getElementById("thread").textContent.includes("molten answer")`, uiWait)
	p.n.EmitData(protocol.EventConversationsChanged, uiConv, map[string]any{
		"host": "cursor",
		"ids":  []string{uiConv},
		"now":  map[string]any{uiConv: map[string]any{"generating": false}},
	})
	p.until("full read drops a missing partial", `!document.querySelector("#thread > .thread-partial") && document.getElementById("thread").textContent.includes("molten answer")`, uiWait)
}

func TestPWAMoltenStaleFullReread(t *testing.T) {
	p := pairedHostsPage(t)
	card := map[string]any{
		"card":    "live-1",
		"kind":    "shell",
		"title":   "执行命令",
		"fields":  []any{map[string]any{"label": "命令", "value": "echo synthetic"}},
		"actions": []any{"approve"},
	}
	stub := &moltenStub{page: moltenThread("molten", "turn-1", []any{card})}
	stub.installRead(p.n)
	stub.installStatus(p.n)
	stub.setControl(true, "")
	p.n.EmitData(protocol.EventCursorStarted, "", nil)
	p.openMolten(`!document.getElementById("stop").hidden && document.querySelector('#interactions [data-card="live-1"]')`)
	hold := stub.armHold()
	stub.mark()
	p.n.EmitData(protocol.EventConversationsChanged, uiConv, map[string]any{
		"host": "cursor",
		"ids":  []string{uiConv},
		"now":  map[string]any{uiConv: map[string]any{"generating": false}},
	})
	stub.waitRead(t, func(r moltenRead) bool { return r.Gen > 0 && r.After == 0 && r.Limit == 40 })
	stub.setPage(moltenQuiet())
	p.n.EmitData(protocol.EventConversation, uiConv, map[string]any{
		"type":     "activity",
		"activity": map[string]any{"kind": "tool", "name": "shell", "summary": "synthetic-seq-marker"},
	})
	p.until("the event moved the turn", `document.getElementById("live") && document.getElementById("live").textContent.includes("synthetic-seq-marker")`, uiWait)
	close(hold)
	p.until("stale full read is read again", `document.getElementById("stop").hidden && !document.getElementById("thread").dataset.turn && !document.querySelector('#interactions [data-card="live-1"]')`, uiWait)
	var full int
	for _, r := range mustReads(stub) {
		if r.Gen > 0 && r.After == 0 && r.Limit == 40 {
			full++
		}
	}
	if full < 2 {
		t.Fatalf("discarded full read was not followed by another; reads=%v", mustReads(stub))
	}
}

func TestPWAMoltenShiftOvertaken(t *testing.T) {
	p := pairedHostsPage(t)
	glass := map[string]any{
		"source": "glass",
		"bubbles": []any{
			map[string]any{"id": "g1", "rowid": int64(10), "role": "user", "text": "glass question"},
			map[string]any{"id": "g2", "rowid": int64(11), "role": "assistant", "text": "glass answer"},
		},
		"next_after_rowid": int64(11),
		"generating":       false,
	}
	next := map[string]any{
		"source": "molten",
		"bubbles": []any{
			map[string]any{"id": "m1", "rowid": int64(2), "role": "user", "text": "molten question"},
			map[string]any{"id": "m2", "rowid": int64(3), "role": "assistant", "text": "molten answer"},
		},
		"next_after_rowid": int64(3),
		"generating":       true,
		"running_turn_id":  "turn-2",
		"interactions":     []any{map[string]any{"card": "shift-1", "kind": "shell", "title": "synthetic shift"}},
		"partial":          true,
	}
	stub := &moltenStub{page: glass}
	stub.installRead(p.n)
	stub.installStatus(p.n)
	stub.setControl(true, "")
	p.n.EmitData(protocol.EventCursorStarted, "", nil)
	p.grants([]capability.Action{capability.CursorInterrupt}, nil)
	p.openMolten(`document.getElementById("thread").textContent.includes("glass answer") && document.getElementById("thread").dataset.source === "glass" && document.getElementById("stop").hidden`)
	stub.waitRead(t, func(r moltenRead) bool { return r.After == 11 && r.Limit == 100 })
	hold := stub.armHold()
	stub.mark()
	stub.setPage(next)
	p.n.EmitData(protocol.EventConversationsChanged, uiConv, map[string]any{
		"host": "cursor",
		"ids":  []string{uiConv},
		"now":  map[string]any{uiConv: map[string]any{"generating": true}},
	})
	stub.waitRead(t, func(r moltenRead) bool { return r.Gen > 0 && r.After == 0 && r.Limit == 40 })
	p.n.EmitData(protocol.EventConversation, uiConv, map[string]any{
		"type":     "activity",
		"activity": map[string]any{"kind": "tool", "name": "shell", "summary": "synthetic-seq-marker"},
	})
	p.until("the event moved the turn", `document.getElementById("live") && document.getElementById("live").textContent.includes("synthetic-seq-marker")`, uiWait)
	close(hold)
	p.until("overtaken source switch is read again", `document.getElementById("thread").dataset.source === "molten" && document.getElementById("thread").dataset.turn === "turn-2" && document.querySelector('#interactions [data-card="shift-1"]') && !document.getElementById("stop").hidden && document.getElementById("thread").textContent.includes("molten answer") && !document.getElementById("thread").textContent.includes("glass answer")`, uiWait)
	var full int
	for _, r := range mustReads(stub) {
		if r.Gen > 0 && r.After == 0 && r.Limit == 40 {
			full++
		}
	}
	if full < 2 {
		t.Fatalf("overtaken source switch was not read again; reads=%v", mustReads(stub))
	}
}

func TestPWAMoltenSurfaceControl(t *testing.T) {
	p := pairedHostsPage(t)
	stub := &moltenStub{page: moltenThread("molten", "turn-1", nil)}
	stub.installRead(p.n)
	stub.installStatus(p.n)
	stub.setControl(false, "daemon-missing")
	p.grants([]capability.Action{capability.CursorInterrupt}, nil)
	p.click("tools", "#tabs a", "设置")
	p.until("tools", `document.querySelector("#view h1")?.textContent === "设置"`, uiWait)
	p.click("computer tab", ".settings-tabs button", "电脑")
	p.click("refresh off", "#tools-status button", "刷新")
	p.until("control off", `(() => {
		const row = [...document.querySelectorAll("#tools-status .status-summary div")].find((r) => r.querySelector("dt")?.textContent === "Molten 控制面");
		return row && row.querySelector("dd")?.textContent === "已关（daemon-missing）";
	})()`, uiWait)
	p.click("list", "#tabs a", "对话")
	p.until("list", `location.hash === "#/" && document.querySelector("#conv-list a.conv")`, uiWait)
	p.openMolten(`document.getElementById("stop").hidden && document.getElementById("thread").dataset.turn === "turn-1"`)
	p.n.EmitData("cursor.surface", "", map[string]any{
		"surface": "molten",
		"molten":  map[string]any{"control": true},
	})
	p.until("surface opens the stop button", `!document.getElementById("stop").hidden`, uiWait)
	p.click("back", "a.back", "返回")
	p.until("list", `location.hash === "#/" && document.querySelector("#tabs a")`, uiWait)
	p.click("tools again", "#tabs a", "设置")
	p.until("tools follow the surface", `(() => {
		const row = [...document.querySelectorAll("#tools-status .status-summary div")].find((r) => r.querySelector("dt")?.textContent === "Molten 控制面");
		return row && row.querySelector("dd")?.textContent === "已开";
	})()`, uiWait)
}

func TestPWAMoltenTurnQuiet(t *testing.T) {
	p := pairedHostsPage(t)
	stub := &moltenStub{page: moltenThread("molten", "turn-1", nil)}
	openRunningMolten(t, stub, p)
	stub.mark()
	stub.setPage(moltenQuiet())
	n := len(mustReads(stub))
	p.n.EmitData(protocol.EventConversation, uiConv, map[string]any{
		"type":       "cursor_molten",
		"generating": false,
	})
	p.until("a quiet molten turn hides stop", `document.getElementById("stop").hidden && !document.getElementById("thread").dataset.turn`, uiWait)
	if !sawFullRead(stub, n) {
		t.Fatalf("cursor_molten did not full-read; reads=%v", mustReads(stub))
	}
}

func TestPWAMoltenShiftOlderPage(t *testing.T) {
	p := pairedHostsPage(t)
	glass := map[string]any{
		"source": "glass",
		"bubbles": []any{
			map[string]any{"id": "g1", "rowid": int64(10), "role": "user", "text": "glass question"},
			map[string]any{"id": "g2", "rowid": int64(11), "role": "assistant", "text": "glass answer\n" + strings.Repeat("glass line\n", 100)},
		},
		"next_after_rowid":  int64(11),
		"next_before_rowid": int64(10),
		"generating":        false,
	}
	next := map[string]any{
		"source": "molten",
		"bubbles": []any{
			map[string]any{"id": "m1", "rowid": int64(2), "role": "user", "text": "molten question"},
			map[string]any{"id": "m2", "rowid": int64(3), "role": "assistant", "text": "molten answer"},
		},
		"next_after_rowid": int64(3),
		"generating":       true,
		"running_turn_id":  "turn-2",
		"partial":          true,
	}
	stub := &moltenStub{
		page: glass,
		older: map[string]any{
			"source": "molten",
			"bubbles": []any{
				map[string]any{"id": "old", "rowid": int64(1), "role": "user", "text": "glass older must not stick"},
			},
			"next_after_rowid": int64(1),
		},
	}
	stub.installRead(p.n)
	p.openMolten(`(() => {
		const thread = document.getElementById("thread");
		const scroller = thread && thread.closest(".conversation-scroll");
		return thread && thread.dataset.source === "glass" && thread.textContent.includes("glass answer")
			&& !thread.textContent.includes("glass older must not stick")
			&& scroller && scroller.scrollHeight > scroller.clientHeight + 8;
	})()`)
	for _, r := range mustReads(stub) {
		if r.Before > 0 {
			t.Fatalf("the full glass page asked for an older page; reads=%v", mustReads(stub))
		}
	}
	hold := stub.armHold()
	beforeHold := stub.armHoldBefore()
	stub.mark()
	stub.setPage(next)
	p.n.EmitData(protocol.EventConversationsChanged, uiConv, map[string]any{
		"host": "cursor",
		"ids":  []string{uiConv},
		"now":  map[string]any{uiConv: map[string]any{"generating": true}},
	})
	stub.waitRead(t, func(r moltenRead) bool { return r.Gen > 0 && r.After == 0 && r.Limit == 40 })
	p.n.EmitData(protocol.EventConversation, uiConv, map[string]any{
		"type":     "activity",
		"activity": map[string]any{"kind": "tool", "name": "shell", "summary": "synthetic-seq-marker"},
	})
	p.until("the event moved the turn", `document.getElementById("live") && document.getElementById("live").textContent.includes("synthetic-seq-marker")`, uiWait)
	close(hold)
	p.until("short molten page", `(() => {
		const thread = document.getElementById("thread");
		const scroller = thread && thread.closest(".conversation-scroll");
		const text = thread ? thread.textContent : "";
		return thread && thread.dataset.source === "molten" && text.includes("molten answer") && !text.includes("glass answer")
			&& !text.includes("glass older must not stick")
			&& scroller && scroller.scrollHeight <= scroller.clientHeight + 8;
	})()`, uiWait)
	close(beforeHold)
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		var poisoned bool
		p.evalInto(`document.getElementById("thread").textContent.includes("glass older must not stick")`, &poisoned)
		if poisoned {
			t.Fatalf("previous surface older rows joined the new page; %s", p.state())
		}
		time.Sleep(40 * time.Millisecond)
	}
}

func TestPWAMoltenTurnStaleRead(t *testing.T) {
	p := pairedHostsPage(t)
	stub := &moltenStub{page: moltenThread("molten", "turn-1", nil)}
	openRunningMolten(t, stub, p)
	stub.waitRead(t, func(r moltenRead) bool { return r.After == 2 && r.Limit == 100 })
	hold := stub.armHoldAfter()
	stub.mark()
	p.n.EmitData(protocol.EventConversationsChanged, uiConv, map[string]any{
		"host": "cursor",
		"ids":  []string{uiConv},
		"now":  map[string]any{uiConv: map[string]any{"generating": true}},
	})
	stub.waitRead(t, func(r moltenRead) bool { return r.Gen > 0 && r.After > 0 && r.Before == 0 })
	stub.setPage(moltenQuiet())
	p.n.EmitData(protocol.EventConversation, uiConv, map[string]any{
		"type":       "cursor_molten",
		"generating": false,
	})
	p.until("quiet turn hides stop", `document.getElementById("stop").hidden && !document.getElementById("thread").dataset.turn`, uiWait)
	close(hold)
	deadline := time.Now().Add(1500 * time.Millisecond)
	for time.Now().Before(deadline) {
		var back bool
		p.evalInto(`!document.getElementById("stop").hidden || !!document.getElementById("thread").dataset.turn`, &back)
		if back {
			t.Fatalf("stale read restored the turn; %s", p.state())
		}
		time.Sleep(40 * time.Millisecond)
	}
}

func TestPWAMoltenOvertakenFillOlder(t *testing.T) {
	p := pairedHostsPage(t)
	glass := map[string]any{
		"source": "glass",
		"bubbles": []any{
			map[string]any{"id": "g1", "rowid": int64(10), "role": "user", "text": "glass question"},
			map[string]any{"id": "g2", "rowid": int64(11), "role": "assistant", "text": "glass answer\n" + strings.Repeat("glass line\n", 100)},
		},
		"next_after_rowid":  int64(11),
		"next_before_rowid": int64(10),
		"generating":        false,
	}
	next := map[string]any{
		"source": "molten",
		"bubbles": []any{
			map[string]any{"id": "m1", "rowid": int64(2), "role": "user", "text": "molten question"},
			map[string]any{"id": "m2", "rowid": int64(3), "role": "assistant", "text": "molten answer"},
		},
		"next_after_rowid":  int64(3),
		"next_before_rowid": int64(2),
		"generating":        true,
		"running_turn_id":   "turn-2",
		"partial":           true,
	}
	stub := &moltenStub{
		page: glass,
		older: map[string]any{
			"source": "molten",
			"bubbles": []any{
				map[string]any{"id": "earlier", "rowid": int64(1), "role": "user", "text": "molten earlier line"},
			},
			"next_after_rowid": int64(1),
		},
	}
	stub.installRead(p.n)
	p.openMolten(`(() => {
		const thread = document.getElementById("thread");
		const scroller = thread && thread.closest(".conversation-scroll");
		return thread && thread.dataset.source === "glass" && thread.textContent.includes("glass answer")
			&& !thread.textContent.includes("molten earlier line")
			&& scroller && scroller.scrollHeight > scroller.clientHeight + 8;
	})()`)
	for _, r := range mustReads(stub) {
		if r.Before > 0 {
			t.Fatalf("the full glass page asked for an older page; reads=%v", mustReads(stub))
		}
	}
	hold := stub.armHold()
	stub.mark()
	stub.setPage(next)
	p.n.EmitData(protocol.EventConversationsChanged, uiConv, map[string]any{
		"host": "cursor",
		"ids":  []string{uiConv},
		"now":  map[string]any{uiConv: map[string]any{"generating": true}},
	})
	stub.waitRead(t, func(r moltenRead) bool { return r.Gen > 0 && r.After == 0 && r.Limit == 40 })
	p.n.EmitData(protocol.EventConversation, uiConv, map[string]any{
		"type":     "activity",
		"activity": map[string]any{"kind": "tool", "name": "shell", "summary": "synthetic-seq-marker"},
	})
	p.until("the event moved the turn", `document.getElementById("live") && document.getElementById("live").textContent.includes("synthetic-seq-marker")`, uiWait)
	close(hold)
	p.until("overtaken short page fills the new surface", `(() => {
		const thread = document.getElementById("thread");
		const text = thread ? thread.textContent : "";
		return thread && thread.dataset.source === "molten"
			&& text.includes("molten earlier line") && text.includes("molten answer")
			&& !text.includes("glass answer") && !text.includes("glass line");
	})()`, uiWait)
	var befores []int64
	for _, r := range mustReads(stub) {
		if r.Before > 0 {
			befores = append(befores, r.Before)
		}
	}
	if len(befores) != 1 || befores[0] != 2 {
		t.Fatalf("older cursor %v; reads=%v", befores, mustReads(stub))
	}
}

func mustReads(s *moltenStub) []moltenRead {
	reads, _, _ := s.snapshot()
	return reads
}

func sawFullRead(s *moltenStub, from int) bool {
	reads := mustReads(s)
	if from > len(reads) {
		from = len(reads)
	}
	for _, r := range reads[from:] {
		if r.After == 0 && r.Before == 0 && r.Limit == 40 {
			return true
		}
	}
	return false
}

// TestPWAMoltenDraftSkipsShown: the live line does not repeat assistant
// text the history already shows after the last user bubble. A longer
// draft keeps only the part past that text.
func TestPWAMoltenDraftSkipsShown(t *testing.T) {
	p := pairedHostsPage(t)
	stub := &moltenStub{page: moltenThread("molten", "turn-1", nil)}
	openRunningMolten(t, stub, p)
	p.n.EmitData(protocol.EventConversation, uiConv, map[string]any{
		"type": "cursor_molten", "generating": true, "reply": "synthetic molten answer",
	})
	p.until("the shown segment is not repeated", `!document.querySelector("#tail [data-draft]") && document.getElementById("thread").textContent.includes("synthetic molten answer")`, uiWait)
	p.n.EmitData(protocol.EventConversation, uiConv, map[string]any{
		"type": "cursor_molten", "generating": true, "reply": "synthetic molten answermore live",
	})
	p.until("only the new part is live", `(() => {
	  const d = document.querySelector("#tail [data-draft]");
	  const thread = document.getElementById("thread");
	  return !!d && d.textContent === "more live" && !d.textContent.includes("synthetic molten answer") && thread.textContent.includes("synthetic molten answer");
	})()`, uiWait)
	p.clean("molten draft skips shown")
}

const sendPendingLine = "已发出，正在写入电脑上的会话…"

func pendingShown() string {
	return `document.querySelector("#thread .thread-send-pending")?.textContent === ` + jsonString(sendPendingLine)
}

func pendingGone() string {
	return `!document.querySelector("#thread .thread-send-pending")`
}

func threadHas(text string) string {
	return `document.getElementById("thread").textContent.includes(` + jsonString(text) + `)`
}

// moltenPending is one molten read. pending nil omits the key (the send has landed).
func moltenPending(text string, pending *bool, generating bool, turn string) map[string]any {
	now := time.Now().UnixMilli()
	page := map[string]any{
		"source": "molten",
		"bubbles": []any{
			map[string]any{"id": "u", "rowid": int64(1), "role": "user", "text": text, "created_at": now - 2_000},
			map[string]any{"id": "a", "rowid": int64(2), "role": "assistant", "text": "synthetic molten answer", "created_at": now - 1_000},
		},
		"next_after_rowid": int64(2),
		"generating":       generating,
		"running_turn_id":  turn,
	}
	if pending != nil {
		page["pending"] = *pending
	}
	return page
}

// TestPWAMoltenSendPendingClears: the "writing to the computer" line covers
// only the wait between send and the turn. A turn id or the first draft
// takes it down, and a later read that still says pending does not put it back.
func TestPWAMoltenSendPendingClears(t *testing.T) {
	p := pairedHostsPage(t)
	yes := true
	stub := &moltenStub{page: moltenPending("synthetic waiting send", &yes, false, "")}
	stub.installRead(p.n)
	p.openMolten(pendingShown())
	p.n.EmitData(protocol.EventConversation, uiConv, map[string]any{
		"type": "cursor_molten", "generating": true, "running_turn_id": "turn-new",
	})
	p.until("the line goes when the turn starts", pendingGone(), uiWait)

	stub.setPage(moltenPending("synthetic still pending", &yes, false, ""))
	p.n.EmitData(protocol.EventConversation, uiConv, map[string]any{
		"type": "cursor_molten", "generating": false,
	})
	p.until("a later read keeps the line down", pendingGone()+` && `+threadHas("synthetic still pending"), uiWait)

	stub.setPage(moltenPending("synthetic stored", nil, false, ""))
	p.n.EmitData(protocol.EventConversation, uiConv, map[string]any{
		"type": "cursor_molten", "generating": false,
	})
	p.until("a stored read resets the window", pendingGone()+` && `+threadHas("synthetic stored"), uiWait)

	stub.setPage(moltenPending("synthetic next send", &yes, false, ""))
	p.n.EmitData(protocol.EventConversation, uiConv, map[string]any{
		"type": "cursor_molten", "generating": false,
	})
	p.until("the next send shows the line again", pendingShown()+` && `+threadHas("synthetic next send"), uiWait)

	p.n.EmitData(protocol.EventConversation, uiConv, map[string]any{
		"type": "cursor_molten", "generating": true, "running_turn_id": "turn-live", "reply": "R5L-1",
	})
	p.until("the first draft takes the line down", pendingGone()+` && (document.querySelector("#tail [data-draft]")?.textContent || "").includes("R5L-1")`, uiWait)
	p.clean("molten send pending clears")
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [16]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
