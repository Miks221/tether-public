//go:build uicheck

package node

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/protocol"
	"github.com/Miks221/tether-public/internal/suggest"
)

func composerIdle(p *hostsPage) {
	p.t.Helper()
	p.settled()
	hook(p.t, p.n, "stop", `{"conversation_id":"c-alpha","generation_id":"g-composer","status":"completed","loop_count":0}`)
	p.n.EmitData(protocol.EventConversationsChanged, uiConv, map[string]any{
		"host": "cursor", "ids": []string{uiConv},
		"now": map[string]any{uiConv: map[string]any{"generating": false}},
	})
	p.until("idle", liveGone+` && document.getElementById("gen-bar").hidden`, uiWait)
}

func TestPWAComposerIgnoresPutBackAfterAcceptedSend(t *testing.T) {
	p := pairedHostsPage(t)
	newModelHosts(p, map[string]map[string]any{
		"cursor.models": {uiConv: cursorModelsAnswer(uiConv)},
	})
	p.open("#/c/" + uiConv)
	composerIdle(p)
	const text = "synthetic echo stays out"
	p.sendText(text)
	if a := p.wantAction("conversation.send", "id", uiConv); a.args["text"] != text {
		t.Fatalf("send %+v", a.args)
	}
	p.until("cleared", `document.getElementById("msg").value === ""`, uiWait)
	p.n.EmitData(protocol.EventConversation, uiConv, map[string]any{
		"type": "interrupt", "action": "notify", "class": "stopped",
		"card_id": "stop:replay", "reason": "put-back", "restore": text,
	})
	time.Sleep(400 * time.Millisecond)
	p.until("no put-back refill", `document.getElementById("msg").value === ""`, uiWait)
}

func TestPWAQuickRepliesSendFromChip(t *testing.T) {
	p := pairedSuggestHostsPage(t)
	p.n.suggestCall = func(context.Context, suggest.Input) ([]string, error) {
		return []string{"用第二种方案"}, nil
	}
	newModelHosts(p, map[string]map[string]any{
		"cursor.models": {uiConv: cursorModelsAnswer(uiConv)},
	})
	hist := newUIHistory()
	hist.bubbles[uiConv] = []db.Bubble{
		{ID: "u1", RowID: 1, Role: "user", Text: "pick one"},
		{ID: "a1", RowID: 2, Role: "assistant", Text: "Which path?\n\n1. Fast\n2. Safe\n3. Cheap"},
	}
	p.n.SetHistory(hist)
	p.open("#/c/" + uiConv)
	composerIdle(p)
	p.until("only the model response", `document.querySelectorAll('.quick-reply').length===1 && document.querySelector('.quick-reply.ai')?.textContent==="用第二种方案"`, uiWait)
	p.click("send model suggestion", ".quick-reply.ai", "用第二种方案")
	if a := p.wantAction("conversation.send", "id", uiConv); a.args["text"] != "用第二种方案" || a.args["with_cursor"] != true {
		t.Fatalf("chip send %+v", a.args)
	}
	p.until("cleared after chip", `document.getElementById("msg").value === ""`, uiWait)
}

func TestPWAQuickRepliesFromModel(t *testing.T) {
	p := pairedSuggestHostsPage(t)
	p.n.suggestCall = func(context.Context, suggest.Input) ([]string, error) {
		return []string{"模型一句"}, nil
	}
	newModelHosts(p, map[string]map[string]any{
		"cursor.models": {uiConv: cursorModelsAnswer(uiConv)},
	})
	hist := newUIHistory()
	hist.bubbles[uiConv] = []db.Bubble{
		{ID: "u1", RowID: 1, Role: "user", Text: "go"},
		{ID: "a1", RowID: 2, Role: "assistant", Text: "done"},
	}
	p.n.SetHistory(hist)
	p.open("#/c/" + uiConv)
	composerIdle(p)
	p.until("suggest sent", `window.__tetherActions.filter((a) => a === "reply.suggest").length >= 1`, uiWait)
	p.until("model chip", `(() => { const b = document.querySelector(".quick-replies .quick-reply.ai"); return b && b.textContent === "模型一句"; })()`, uiWait)
}

const noSuggestions = `(() => { const row=document.querySelector('#view .quick-replies'); return !!row && row.hidden && !row.getClientRects().length && !row.querySelector('.quick-reply'); })()`

func TestPWAQuickRepliesNoFallback(t *testing.T) {
	for _, tc := range []struct {
		name, message string
		reason        string
	}{
		{"list", "1. Fast\n2. Slow", "off"},
		{"bullets", "- first\n- second", ""},
		{"formatting", "1. Fast\n2. Slow", ""},
		{"question", "需要继续吗？", "no_read"},
		{"long", strings.Repeat("A", 405), "model_error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := pairedSuggestHostsPage(t)
			p.n.Handle(string(capability.ReplySuggest), func(context.Context, Caller, json.RawMessage) (any, error) {
				if tc.name == "formatting" {
					return map[string]any{"replies": []string{">"}}, nil
				}
				if tc.reason == "model_error" {
					return nil, protocol.NewError(protocol.CodeUnavailable, "synthetic failure")
				}
				return map[string]any{"replies": []string{}, "reason": tc.reason}, nil
			})
			hist := newUIHistory()
			hist.bubbles[uiConv] = []db.Bubble{{ID: "u1", RowID: 1, Role: "user", Text: "go"}, {ID: "a1", RowID: 2, Role: "assistant", Text: tc.message}}
			p.n.SetHistory(hist)
			p.open("#/c/" + uiConv)
			composerIdle(p)
			p.until("no local replies", `window.__tetherActions.includes("reply.suggest") && `+noSuggestions, uiWait)
			p.eval(`document.querySelector('#msg').dispatchEvent(new Event('input',{bubbles:true})); true`)
			p.holds("no empty header after repaint", noSuggestions)
			p.holds("no input or toast", `!document.querySelector('#msg').value && document.querySelector('#toast').hidden`)
			p.clean("empty suggestions")
		})
	}
}

const pendingSuggestions = `window.__tetherActions.includes("reply.suggest") && document.querySelector(".quick-caption")?.textContent==="正在生成建议…" && !document.querySelector(".quick-reply")`

func TestPWAQuickRepliesPreferences(t *testing.T) {
	p := pairedSuggestHostsPage(t)
	ch := make(chan struct{})
	release := sync.OnceFunc(func() { close(ch) })
	t.Cleanup(release)
	p.n.suggestCall = func(context.Context, suggest.Input) ([]string, error) { <-ch; return []string{"late reply"}, nil }
	newModelHosts(p, map[string]map[string]any{"cursor.models": {uiConv: cursorModelsAnswer(uiConv)}})
	hist := newUIHistory()
	hist.bubbles[uiConv] = []db.Bubble{{ID: "u1", RowID: 1, Role: "user", Text: "go"}, {ID: "a1", RowID: 2, Role: "assistant", Text: "1. **Fast** path\n2. Slow"}}
	p.n.SetHistory(hist)
	p.open("#/c/" + uiConv)
	composerIdle(p)
	p.until("waiting without local chips", pendingSuggestions, uiWait)
	p.click("disable while pending", "#suggestions-inline", "")
	release()
	p.until("off removes the entire row", noSuggestions+` && localStorage.getItem("tether.ui.suggestions")==="off"`, uiWait)
	before := p.asked("reply.suggest")
	p.viewport(320, 568)
	p.click("Tone", "#ui-switch", "")
	p.fill("type while off", "#msg", "自己写")
	p.eval(`(() => {const m=document.querySelector('#msg');m.value="";m.dispatchEvent(new Event('input',{bubbles:true}));return true})()`)
	p.settled()
	p.holds("late reply and local lists stay hidden", noSuggestions)
	if p.asked("reply.suggest") != before {
		t.Fatal("requested suggestions while off")
	}
	p.screenshot(filepath.Join(screenshotDir(t), "suggestions-off-tone.png"), 320, 568)
	p.navigate(p.url + "?ui=classic#/c/" + uiConv)
	p.until("restored conversation", `!!document.querySelector("#thread .bubble.assistant") && `+still, uiWait)
	composerIdle(p)
	p.holds("off survives reload", noSuggestions)
	if p.asked("reply.suggest") != 0 {
		t.Fatal("asked on reload with suggestions off")
	}
	p.eval(`location.hash="#/tools";true`)
	p.until("settings reflect off", `document.querySelector('#suggestions-setting')?.getAttribute('aria-checked')==="false" && `+still, uiWait)
	p.click("enable suggestions from settings", "#suggestions-setting", "")
	p.open("#/c/" + uiConv)
	composerIdle(p)
	p.until("re-enabled", `document.querySelector(".quick-reply.ai")?.textContent==="late reply" && window.__tetherActions.includes("reply.suggest")`, uiWait)
	p.click("collapse AI suggestions", ".quick-caption", "")
	p.until("folded", `!!document.querySelector('.quick-caption[aria-expanded=false]') && document.querySelector('.quick-list').hidden && localStorage.getItem("tether.ui.quick-folded")==="on" && localStorage.getItem("tether.ui.suggestions")==="on"`, uiWait)
	p.click("show suggestions again", ".quick-caption", "")
	p.until("restored AI suggestions", `document.querySelector('.quick-caption[aria-expanded=true]') && !!document.querySelector('.quick-reply.ai')?.getClientRects().length`, uiWait)
	p.click("turn off populated row", "#suggestions-inline", "")
	p.until("remove populated row", noSuggestions, uiWait)
	p.clean("suggestion preferences")
}

func TestPWAQuickRepliesOtherTab(t *testing.T) {
	p := pairedSuggestHostsPage(t)
	p.n.suggestCall = func(context.Context, suggest.Input) ([]string, error) { return []string{"跨页建议"}, nil }
	p.open("#/c/" + uiConv)
	composerIdle(p)
	const shown = `document.querySelector(".quick-reply.ai")?.textContent==="跨页建议"`
	p.until("suggestions enabled", shown, uiWait)
	// openPage can attach to the conversation tab; create a distinct target.
	settings := &cdpPage{t: t, c: p.c}
	var target struct{ TargetID string }
	var session struct{ SessionID string }
	settings.callInto("Target.createTarget", map[string]any{"url": "about:blank"}, &target)
	settings.callInto("Target.attachToTarget", map[string]any{"targetId": target.TargetID, "flatten": true}, &session)
	settings.s = session.SessionID
	settings.call("Page.enable", nil)
	settings.call("Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": cspWatch})
	settings.viewport(1060, 824)
	settings.navigate(p.url + "?ui=tone#/tools")
	settings.click("turn off in a second tab", "#suggestions-setting", "")
	p.until("existing chat hides suggestions", noSuggestions, uiWait)
	settings.click("turn back on", "#suggestions-setting", "")
	p.until("existing chat can show suggestions again", shown, uiWait)
	p.clean("cross-tab suggestions")
}

func TestPWAQuickRepliesMarkdownAndCaption(t *testing.T) {
	p := pairedSuggestHostsPage(t)
	waitSuggest := make(chan struct{})
	release := sync.OnceFunc(func() { close(waitSuggest) })
	t.Cleanup(release)
	p.n.suggestCall = func(context.Context, suggest.Input) ([]string, error) {
		<-waitSuggest
		return []string{"**确认**并部署 `prod`", "看 [日志](https://example.com/x) 再说"}, nil
	}
	newModelHosts(p, map[string]map[string]any{
		"cursor.models": {uiConv: cursorModelsAnswer(uiConv)},
	})
	hist := newUIHistory()
	hist.bubbles[uiConv] = []db.Bubble{
		{ID: "u1", RowID: 1, Role: "user", Text: "go"},
		{ID: "a1", RowID: 2, Role: "assistant", Text: "1. **Fast** path\n2. Slow"},
	}
	p.n.SetHistory(hist)
	p.open("#/c/" + uiConv)
	composerIdle(p)
	p.until("pending suggestions have no throwaway chips", pendingSuggestions, uiWait)
	shots := os.Getenv("TETHER_SHOTS")
	release()
	p.until("model caption", `document.querySelector(".quick-replies.ai .quick-caption")?.textContent === "AI 建议"`, uiWait)
	if shots != "" {
		p.screenshot(filepath.Join(shots, "quick-replies-ai.png"), 390, 844)
	}
	var shape struct {
		Texts []string
		Code  string
		Links int
	}
	p.evalInto(`(() => { const bs = [...document.querySelectorAll(".quick-replies .quick-reply.ai")]; return { texts: bs.map((b) => b.textContent), code: bs[0]?.querySelector("code")?.textContent || "", links: document.querySelectorAll(".quick-replies a").length }; })()`, &shape)
	if len(shape.Texts) != 2 || shape.Texts[0] != "确认并部署 prod" || shape.Texts[1] != "看 日志 再说" || shape.Code != "prod" || shape.Links != 0 {
		t.Fatalf("model chips %+v", shape)
	}
	p.eval(`document.querySelector(".quick-replies .quick-reply.ai")?.click(), true`)
	if a := p.wantAction("conversation.send", "id", uiConv); a.args["text"] != "确认并部署 prod" {
		t.Fatalf("chip send %+v", a.args)
	}
}

func TestPWAQuickRepliesHoldNoSwap(t *testing.T) {
	p := pairedSuggestHostsPage(t)
	waitSuggest := make(chan struct{})
	release := sync.OnceFunc(func() { close(waitSuggest) })
	t.Cleanup(release)
	p.n.suggestCall = func(context.Context, suggest.Input) ([]string, error) {
		<-waitSuggest
		return []string{"晚到的"}, nil
	}
	newModelHosts(p, map[string]map[string]any{
		"cursor.models": {uiConv: cursorModelsAnswer(uiConv)},
	})
	hist := newUIHistory()
	hist.bubbles[uiConv] = []db.Bubble{
		{ID: "u1", RowID: 1, Role: "user", Text: "go"},
		{ID: "a1", RowID: 2, Role: "assistant", Text: "1. Fast\n2. Slow"},
	}
	p.n.SetHistory(hist)
	p.open("#/c/" + uiConv)
	composerIdle(p)
	p.until("pending suggestions", pendingSuggestions, uiWait)
	p.eval(`(() => { const r = document.querySelector(".quick-replies"); r?.dispatchEvent(new PointerEvent("pointerdown", {bubbles:true,cancelable:true,pointerId:1,pointerType:"touch",isPrimary:true})); return true; })()`)
	time.Sleep(200 * time.Millisecond)
	release()
	time.Sleep(100 * time.Millisecond)
	var label string
	p.evalInto(`document.querySelector(".quick-replies .quick-reply")?.textContent || ""`, &label)
	if label != "" {
		t.Fatalf("unexpected chips during hold: %q", label)
	}
	p.eval(`(() => { const r = document.querySelector(".quick-replies"); r?.dispatchEvent(new PointerEvent("pointerup", {bubbles:true})); return true; })()`)
	time.Sleep(300 * time.Millisecond)
	p.evalInto(`document.querySelector(".quick-replies .quick-reply")?.textContent || ""`, &label)
	if label != "" {
		t.Fatalf("swapped within 800ms of release, got %q", label)
	}
	p.until("model after hold", `document.querySelector(".quick-replies .quick-reply.ai")?.textContent === "晚到的"`, uiWait)
}

func TestPWAQuickRepliesHoldThenTyping(t *testing.T) {
	p := pairedSuggestHostsPage(t)
	waitSuggest := make(chan struct{})
	release := sync.OnceFunc(func() { close(waitSuggest) })
	t.Cleanup(release)
	p.n.suggestCall = func(context.Context, suggest.Input) ([]string, error) {
		<-waitSuggest
		return []string{"旧的建议"}, nil
	}
	newModelHosts(p, map[string]map[string]any{
		"cursor.models": {uiConv: cursorModelsAnswer(uiConv)},
	})
	hist := newUIHistory()
	hist.bubbles[uiConv] = []db.Bubble{
		{ID: "u1", RowID: 1, Role: "user", Text: "go"},
		{ID: "a1", RowID: 2, Role: "assistant", Text: "1. Fast\n2. Slow"},
	}
	p.n.SetHistory(hist)
	p.open("#/c/" + uiConv)
	composerIdle(p)
	p.until("pending suggestions", pendingSuggestions, uiWait)
	p.eval(`(() => { document.querySelector(".quick-replies")?.dispatchEvent(new PointerEvent("pointerdown", {bubbles:true,pointerId:1,pointerType:"mouse",isPrimary:true})); return true; })()`)
	release()
	time.Sleep(200 * time.Millisecond)
	p.eval(`(() => { document.body.dispatchEvent(new PointerEvent("pointerup", {bubbles:true,pointerId:1,pointerType:"mouse"})); const m = document.getElementById("msg"); m.value = "我自己写"; m.dispatchEvent(new Event("input", {bubbles:true})); return true; })()`)
	time.Sleep(1200 * time.Millisecond)
	var shown bool
	p.evalInto(`(() => { const r = document.querySelector(".quick-replies"); return !!r && !r.hidden && !!r.querySelector(".quick-reply"); })()`, &shown)
	if shown {
		t.Fatal("chips came back while the field has text")
	}
	p.eval(`(() => { const m = document.getElementById("msg"); m.value = ""; m.dispatchEvent(new Event("input", {bubbles:true})); return true; })()`)
	p.until("model chip after clearing", `document.querySelector(".quick-replies .quick-reply.ai")?.textContent === "旧的建议"`, uiWait)
}

func TestPWAQuickRepliesBusyRetriesThree(t *testing.T) {
	p := pairedSuggestHostsPage(t)
	newModelHosts(p, map[string]map[string]any{
		"cursor.models": {uiConv: cursorModelsAnswer(uiConv)},
	})
	var mu sync.Mutex
	var asks []time.Time
	p.n.Handle(string(capability.ReplySuggest), func(context.Context, Caller, json.RawMessage) (any, error) {
		mu.Lock()
		asks = append(asks, time.Now())
		mu.Unlock()
		return map[string]any{"replies": []string{}, "busy": true}, nil
	})
	hist := newUIHistory()
	hist.bubbles[uiConv] = []db.Bubble{
		{ID: "u1", RowID: 1, Role: "user", Text: "go"},
		{ID: "a1", RowID: 2, Role: "assistant", Text: "1. Fast\n2. Slow"},
	}
	p.n.SetHistory(hist)
	p.open("#/c/" + uiConv)
	composerIdle(p)
	p.until("pending suggestions", pendingSuggestions, uiWait)
	deadline := time.Now().Add(20 * time.Second)
	for {
		mu.Lock()
		n := len(asks)
		mu.Unlock()
		if n >= 4 || time.Now().After(deadline) {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	p.until("busy hides row after retries", `window.__tetherActions.includes("reply.suggest") && `+noSuggestions, uiWait)
	time.Sleep(3500 * time.Millisecond)
	p.eval(`(() => { const m = document.getElementById("msg"); m.value = "x"; m.dispatchEvent(new Event("input", {bubbles:true})); m.value = ""; m.dispatchEvent(new Event("input", {bubbles:true})); return true; })()`)
	time.Sleep(4 * time.Second)
	mu.Lock()
	defer mu.Unlock()
	// The rig paints a placeholder message before this history, and that
	// message may be asked for once too.
	if len(asks) < 4 || len(asks) > 5 {
		t.Fatalf("asked %d times, want the first ask and three retries", len(asks))
	}
	tail := asks[len(asks)-4:]
	for i := 1; i < len(tail); i++ {
		if gap := tail[i].Sub(tail[i-1]); gap < 2900*time.Millisecond {
			t.Fatalf("retry %d came %v after the one before", i, gap)
		}
	}
}

func TestPWAQuickRepliesUnsupportedStops(t *testing.T) {
	p := pairedSuggestHostsPage(t)
	newModelHosts(p, map[string]map[string]any{
		"cursor.models": {uiConv: cursorModelsAnswer(uiConv)},
	})
	p.n.Handle(string(capability.ReplySuggest), func(context.Context, Caller, json.RawMessage) (any, error) {
		return nil, protocol.NewError(protocol.CodeUnsupported, "reply.suggest is off")
	})
	hist := newUIHistory()
	hist.bubbles[uiConv] = []db.Bubble{
		{ID: "u1", RowID: 1, Role: "user", Text: "go"},
		{ID: "a1", RowID: 2, Role: "assistant", Text: "1. Fast\n2. Slow"},
	}
	p.n.SetHistory(hist)
	p.open("#/c/" + uiConv)
	composerIdle(p)
	p.until("asked once", `window.__tetherActions.filter((a) => a === "reply.suggest").length >= 1`, uiWait)
	p.eval(`(() => { const m = document.getElementById("msg"); m.value = "x"; m.dispatchEvent(new Event("input", {bubbles:true})); m.value = ""; m.dispatchEvent(new Event("input", {bubbles:true})); return true; })()`)
	time.Sleep(600 * time.Millisecond)
	if n := p.asked("reply.suggest"); n != 1 {
		t.Fatalf("asked %d times after unsupported", n)
	}
	p.until("no chips on unsupported", `window.__tetherActions.includes("reply.suggest") && `+noSuggestions, uiWait)
	p.until("no error toast", `document.getElementById("toast").hidden`, uiWait)
}

func TestPWAQuickRepliesModelUnavailable(t *testing.T) {
	p := pairedSuggestHostsPage(t)
	p.grants(nil, []capability.Action{capability.ReplySuggest})
	newModelHosts(p, map[string]map[string]any{
		"cursor.models": {uiConv: cursorModelsAnswer(uiConv)},
	})
	hist := newUIHistory()
	hist.bubbles[uiConv] = []db.Bubble{
		{ID: "u1", RowID: 1, Role: "user", Text: "go"},
		{ID: "a1", RowID: 2, Role: "assistant", Text: "1. Fast\n2. Slow"},
	}
	p.n.SetHistory(hist)
	p.open("#/c/" + uiConv)
	composerIdle(p)
	p.until("no chips on unauthorized", `window.__tetherActions.includes("reply.suggest") && `+noSuggestions, uiWait)
	time.Sleep(600 * time.Millisecond)
	if n := p.asked("reply.suggest"); n > 1 {
		t.Fatalf("asked %d times after unauthorized", n)
	}
	p.until("no error toast", `document.getElementById("toast").hidden`, uiWait)
}
