//go:build uicheck

package node

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// A Cursor agent in Plan mode stops to ask (ask_question): its window
// reports the form, the node tells the pages and lists the form in the read,
// and the page answers it from a card. The window is a fake bridge; every
// question and answer is made up.

// questionWindow is a Cursor agent window whose reports carry the forms its
// agents wait on. It takes answer_question as the script does: the form
// leaves its next report. With gone set, the form was answered in Cursor
// just before the page's answer came.
type questionWindow struct {
	fb   *fakeBridge
	mu   sync.Mutex
	asks []CursorAsk
	gone bool
}

func newQuestionWindow(t *testing.T, n *Node) *questionWindow {
	t.Helper()
	fb, err := dialBridge(t, n, bridgeKeyHex, BridgeHello{WindowID: 1, Version: "3.23.12"})
	if err != nil {
		t.Fatal(err)
	}
	w := &questionWindow{fb: fb}
	fb.mu.Lock()
	fb.reply = func(op string, args json.RawMessage) (any, string) {
		if op != "answer_question" {
			return map[string]bool{"done": true}, ""
		}
		var a struct {
			ToolCallID string `json:"tool_call_id"`
		}
		_ = json.Unmarshal(args, &a)
		w.mu.Lock()
		gone := w.gone
		w.mu.Unlock()
		go w.drop(a.ToolCallID)
		if gone {
			return nil, "gone"
		}
		return map[string]bool{"done": true}, ""
	}
	fb.mu.Unlock()
	w.mu.Lock()
	w.report()
	w.mu.Unlock()
	return w
}

// report sends what the window shows: an idle agent in front, and the
// forms. w.mu is held, so reports leave in the order the forms changed.
func (w *questionWindow) report() {
	w.fb.send(BridgeState{Active: "c-front", InputReady: true, Focused: true, Glass: true, GlassReady: true, Asks: slices.Clone(w.asks)})
}

func (w *questionWindow) ask(a CursorAsk) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.asks = append(w.asks, a)
	w.report()
}

func (w *questionWindow) set(a CursorAsk) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.asks = []CursorAsk{a}
	w.report()
}

func (w *questionWindow) drop(id string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.asks = slices.DeleteFunc(w.asks, func(a CursorAsk) bool { return a.ToolCallID == id })
	w.report()
}

func (w *questionWindow) answeredElsewhere(on bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.gone = on
}

// planForm is a form of two questions: the first takes one answer, the
// second several.
func planForm(id string, truncated bool) CursorAsk {
	return CursorAsk{Conversation: uiConv, ToolCallID: id, Title: "Synthetic plan <b>not markup</b>", Truncated: truncated, Questions: []AskQuestion{
		{ID: "q-db", Prompt: "Which synthetic database?", Options: []AskOption{{ID: "o-sqlite", Label: "SQLite"}, {ID: "o-pg", Label: "Postgres"}}},
		{ID: "q-extras", Prompt: "Which synthetic extras?", AllowMultiple: true, Options: []AskOption{{ID: "o-cache", Label: "Cache"}, {ID: "o-search", Label: "Search"}, {ID: "o-auth", Label: "Auth"}}},
	}}
}

// yesNoForm is a form of one question with two options and no title.
func yesNoForm(id string) CursorAsk {
	return CursorAsk{Conversation: uiConv, ToolCallID: id, Questions: []AskQuestion{
		{ID: "q-go", Prompt: "Synthetic: go ahead with " + id + "?", Options: []AskOption{{ID: "o-yes", Label: "Yes"}, {ID: "o-no", Label: "No"}}},
	}}
}

func TestPWACursorQuestionsAreAnswered(t *testing.T) {
	p := pairedHostsPage(t)
	w := newQuestionWindow(t, p.n)
	// what the page sends is noted; the node's own handler answers it, through the window
	p.n.Handle("cursor.ask.respond", func(ctx context.Context, c Caller, raw json.RawMessage) (any, error) {
		var args map[string]any
		if err := json.Unmarshal(raw, &args); err != nil {
			return nil, err
		}
		p.rig.calls <- hostAction{"cursor.ask.respond", args}
		return p.n.cursorAskRespond(ctx, c, raw)
	})
	card := func(id string) string { return `#asks .cursor-ask[data-ask="` + id + `"]` }
	has := func(id string) string { return `!!document.querySelector(` + jsonString(card(id)) + `)` }
	gone := func(id string) string { return `!document.querySelector(` + jsonString(card(id)) + `)` }
	sent := func(id, want string) {
		t.Helper()
		if got := jsonOf(p.wantAction("cursor.ask.respond", "tool_call_id", id).args); got != want {
			t.Fatalf("answer sent as %s\nwant %s", got, want)
		}
	}
	windowGot := func(op string) {
		t.Helper()
		deadline := time.Now().Add(uiWait)
		for !slices.Contains(w.fb.opList(), op) {
			if time.Now().After(deadline) {
				t.Fatalf("the window was not asked %s; it got %v", op, w.fb.opList())
			}
			time.Sleep(20 * time.Millisecond)
		}
	}

	// A form arrives while the page shows the list: the person is told, and the list says which conversation waits.
	w.ask(planForm("tc-plan", true))
	p.until("attention", `((a) => !a.hidden && a.textContent.includes("等你回答") && a.textContent.includes("Synthetic plan <b>not markup</b>") && !a.querySelector("b"))(document.getElementById("attention"))`, uiWait)
	p.until("the list's badge", `document.querySelector('#conv-list a[href="#/c/`+uiConv+`"] .badge.ask')?.textContent === "等你回答"`, uiWait)

	// The attention opens the conversation; its read brings the form, as text, and the attention steps aside for the card.
	p.click("open the conversation", "#attention .btn", "打开对话")
	p.until("the conversation", `location.hash === "#/c/`+uiConv+`" && document.querySelectorAll("#thread .bubble").length > 0`, uiWait)
	p.until("the form as a card", has("tc-plan"), uiWait)
	p.until("no attention over its own card", `document.getElementById("attention").hidden`, uiWait)
	type cardText struct {
		Kicker, Note                 string
		Prompts, Options, Keys       []string
		Others, Radios, Boxes, Wide  int
		Markup, Composer, Removed    bool
		Buttons                      []string
		RowH, Pitch                  float64
		KeyW, KeyR, RowBorder, GoRad string
		GoBg, GoFg                   []any
	}
	var got cardText
	p.evalInto(`((c) => {
  const color = (s) => (s.match(/[\d.]+/g) || []).slice(0, 4).map(Number);
  const shown = c.querySelector(".ask-question:not([hidden])");
  const opts = [...shown.querySelectorAll(".ask-option")];
  const a = opts[0].getBoundingClientRect(), b = opts[1].getBoundingClientRect();
  const go = c.querySelector(".ask-go");
  const gs = getComputedStyle(go);
  const key = getComputedStyle(opts[0], "::before");
  const native = [...c.querySelectorAll("input[type=radio], input[type=checkbox]")];
  return {
    kicker: c.querySelector(".ask-kicker")?.textContent || "",
    note: c.querySelector(".ask-warn")?.textContent || "",
    prompts: [...c.querySelectorAll(".ask-prompt")].map((e) => e.textContent),
    options: [...c.querySelectorAll(".ask-option")].map((e) => e.textContent),
    keys: [...c.querySelectorAll(".ask-question")].map((q) => [...q.querySelectorAll("[data-key]")].map((e) => e.dataset.key).join("")),
    others: c.querySelectorAll(".ask-other .ask-other-text").length,
    radios: c.querySelectorAll("input[type=radio]").length,
    boxes: c.querySelectorAll("input[type=checkbox]").length,
    wide: native.filter((i) => i.getBoundingClientRect().width > 1 || i.getBoundingClientRect().height > 1).length,
    markup: !!c.querySelector("b"),
    composer: !document.querySelector(".composer").hidden,
    removed: !c.querySelector(".kind") && !c.querySelector(".ask-mode") && !c.querySelector(".ask-dots") && !c.querySelector(".ask-nav") && !c.textContent.includes("Cursor 在问你") && !c.textContent.includes("可多选") && !c.textContent.includes("单选") && !c.textContent.includes("Synthetic plan"),
    buttons: [...c.querySelectorAll(".ask-foot > .btn")].map((e) => e.textContent.trim()),
    rowH: a.height, pitch: b.top - a.top,
    keyW: key.width, keyR: key.borderRadius,
    rowBorder: getComputedStyle(opts[0]).borderTopWidth,
    goRad: gs.borderRadius, goBg: color(gs.backgroundColor), goFg: color(gs.color),
  };
})(document.querySelector(`+jsonString(card("tc-plan"))+`))`, &got)
	want := cardText{
		Kicker: "问题", Note: "",
		Prompts: []string{"Which synthetic database?", "Which synthetic extras?"},
		Options: []string{"SQLite", "Postgres", "Cache", "Search", "Auth"},
		Keys:    []string{"ABC", "ABCD"},
		Others:  2, Radios: 2, Boxes: 3, Removed: true, Composer: true,
		Buttons: []string{"跳过", "下一题"},
		RowH:    got.RowH, Pitch: got.Pitch, KeyW: "20px", KeyR: "4px", RowBorder: "0px", GoRad: "9999px",
		GoBg: got.GoBg, GoFg: got.GoFg,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("card %+v\nwant %+v", got, want)
	}
	if got.Wide != 0 {
		t.Errorf("native boxes still drawn: %d", got.Wide)
	}
	if got.RowH < 34 || got.RowH > 38 || got.Pitch > 40 || got.Pitch < got.RowH {
		t.Errorf("row height %.1f pitch %.1f; want rows of about 36px on a pitch of at most 40px, as compact as Cursor", got.RowH, got.Pitch)
	}
	if !colorsClose(got.GoBg, rgba(186, 102, 15, 1)) || !colorsClose(got.GoFg, rgba(255, 255, 255, 1)) {
		t.Errorf("primary light %+v on %+v; want #BA660F and white", got.GoBg, got.GoFg)
	}
	if !strings.HasPrefix(got.Keys[0], "A") || !strings.HasPrefix(got.Keys[1], "A") {
		t.Errorf("letters %v; want each question to start at A", got.Keys)
	}
	p.scheme("dark")
	var darkGo struct{ Bg, Fg []any }
	p.evalInto(`((c) => { const color = (s) => (s.match(/[\d.]+/g) || []).slice(0, 4).map(Number); const s = getComputedStyle(c.querySelector(".ask-go")); return { bg: color(s.backgroundColor), fg: color(s.color) }; })(document.querySelector(`+jsonString(card("tc-plan"))+`))`, &darkGo)
	if !colorsClose(darkGo.Bg, rgba(186, 102, 15, 1)) || !colorsClose(darkGo.Fg, rgba(245, 245, 245, 1)) {
		t.Errorf("primary dark %+v on %+v; want #BA660F and #F5F5F5", darkGo.Bg, darkGo.Fg)
	}
	p.scheme("light")
	if dir := os.Getenv("TETHER_ASK_SHOTS"); dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		p.viewport(390, 844)
		p.screenshot(filepath.Join(dir, "ask-390-light.png"), 390, 844)
		p.scheme("dark")
		p.screenshot(filepath.Join(dir, "ask-390-dark.png"), 390, 844)
		p.scheme("light")
	}
	for _, size := range [][2]int{{320, 568}, {768, 1024}} {
		p.viewport(size[0], size[1])
		for _, issue := range p.layout(size[0]) {
			t.Errorf("Cursor's form at %d px: %s", size[0], issue)
		}
		p.screenshot(filepath.Join(screenshotDir(t), fmt.Sprintf("cursor-ask-%d.png", size[0])), size[0], size[1])
	}
	p.viewport(390, 844)

	// One question at a time, as Cursor: ‹ 1 / 2 ›, the arrows and the keys turn the page, the form keeps both.
	pageShown := func(n int) string {
		return `((c) => { const qs = [...c.querySelectorAll(".ask-question")]; return c.querySelector(".ask-count")?.textContent === "` + strconv.Itoa(n) + ` / 2" && qs.length === 2 && qs.every((q, i) => q.hidden === (i !== ` + strconv.Itoa(n-1) + `)); })(document.querySelector(` + jsonString(card("tc-plan")) + `))`
	}
	p.until("the first question only", pageShown(1)+` && document.querySelector(`+jsonString(card("tc-plan")+" .ask-prev")+`).disabled`, uiWait)
	p.click("next question", card("tc-plan")+" .ask-next", "")
	p.until("the second question", pageShown(2)+` && document.querySelector(`+jsonString(card("tc-plan")+" .ask-next")+`).disabled`, uiWait)
	p.eval(`(document.querySelector(` + jsonString(card("tc-plan")+" .ask-pages") + `).dispatchEvent(new KeyboardEvent("keydown", { key: "ArrowLeft", bubbles: true })), true)`)
	p.until("back with the key", pageShown(1), uiWait)
	if issues := p.layout(390); len(issues) > 0 {
		t.Fatalf("paged form: %s", issues)
	}

	// The head's button folds the form to its head and opens it again, where it was.
	p.click("second question again", card("tc-plan")+" .ask-next", "")
	p.until("the second question", pageShown(2), uiWait)
	p.click("fold", card("tc-plan")+" .card-fold", "")
	p.until("folded to its head", `((c) => c.hasAttribute("data-folded") && c.getBoundingClientRect().height < 64 && c.querySelector(".card-head").textContent.includes("问题") && c.querySelector(".ask-foot").getBoundingClientRect().height === 0 && c.querySelector(".card-fold").getAttribute("aria-expanded") === "false")(document.querySelector(`+jsonString(card("tc-plan"))+`))`, uiWait)
	p.screenshot(filepath.Join(screenshotDir(t), "cursor-ask-folded-390.png"), 390, 844)
	p.click("unfold", card("tc-plan")+" .card-fold", "")
	p.until("open on the same question", `((c) => !c.hasAttribute("data-folded") && c.querySelector(".ask-foot").getBoundingClientRect().height > 0 && c.querySelector(".ask-scroll").getBoundingClientRect().height > 40)(document.querySelector(`+jsonString(card("tc-plan"))+`)) && `+pageShown(2), uiWait)
	p.click("first question again", card("tc-plan")+" .ask-prev", "")
	p.until("the first question", pageShown(1), uiWait)

	// Nothing chosen: 下一题 only turns the page. 提交, on the last question, says which one and sends nothing.
	p.click("next without an answer", card("tc-plan")+" .ask-go", "下一题")
	p.until("the second question before an answer", pageShown(2), uiWait)
	p.click("submit unanswered", card("tc-plan")+" .ask-go", "提交")
	p.until("which question", toastHas("第 1 题还没回答")+` && document.querySelector(`+jsonString(card("tc-plan")+" .ask-question")+`).dataset.invalid === "true" && `+pageShown(1), uiWait)
	p.noAction()

	// One answer is taken: an option and a text of one's own are two. 下一题 leaves that for 提交.
	p.fill("an answer of one's own", card("tc-plan")+` .ask-other-text[data-q="q-db"]`, "synthetic own database")
	p.click("and an option", card("tc-plan")+" .ask-option", "Postgres")
	p.click("on to the last question", card("tc-plan")+" .ask-go", "下一题")
	p.click("submit two answers", card("tc-plan")+" .ask-go", "提交")
	p.until("one answer only", toastHas("第 1 题只能有一个答案")+` && `+pageShown(1), uiWait)
	p.noAction()

	// The option alone, and for the second question two options and a text: the answer goes as the form says.
	p.eval(`(document.querySelector(` + jsonString(card("tc-plan")+` .ask-other-text[data-q="q-db"]`) + `).value = "", true)`)
	// a single answer picked moves on to the next question
	p.click("pick another database", card("tc-plan")+" .ask-option", "SQLite")
	p.until("moved on to the extras", pageShown(2), uiWait)
	p.click("previous question", card("tc-plan")+" .ask-prev", "")
	p.until("the database again", pageShown(1), uiWait)
	p.click("and back to Postgres", card("tc-plan")+" .ask-option", "Postgres")
	p.until("moved on again", pageShown(2), uiWait)
	p.click("first extra", card("tc-plan")+" .ask-option", "Cache")
	p.click("second extra", card("tc-plan")+" .ask-option", "Auth")
	p.fill("an extra of one's own", card("tc-plan")+` .ask-other-text[data-q="q-extras"]`, "synthetic own extra")
	p.click("submit", card("tc-plan")+" .ask-go", "提交")
	sent("tc-plan", `{"answers":{"q-db":["o-pg"],"q-extras":["o-cache","o-auth"]},"id":"c-alpha","other":{"q-extras":"synthetic own extra"},"tool_call_id":"tc-plan"}`)
	windowGot(`answer_question {"answers":{"q-db":["o-pg"],"q-extras":["o-cache","o-auth"]},"conversation":"c-alpha","other":{"q-extras":"synthetic own extra"},"tool_call_id":"tc-plan"}`)
	p.until("answered", toastHas("已回答")+` && `+gone("tc-plan")+` && document.getElementById("asks").hidden`, uiWait)

	// A form that arrives while the page is open shows at once, and is said to a screen reader; skipping it sends only that.
	w.ask(yesNoForm("tc-skip"))
	p.until("the card from the event", has("tc-skip"), uiWait)
	p.until("one question has no pager", `(() => { const c = document.querySelector(`+jsonString(card("tc-skip"))+`); return !!c && !c.querySelector(".ask-pager") && !c.querySelector(".ask-count") && !c.querySelector(".ask-dots") && c.querySelector(".ask-go").textContent.trim() === "提交"; })()`, uiWait)
	p.until("said to a screen reader", `document.getElementById("ask-live").textContent === "Cursor 在等你：Synthetic: go ahead with tc-skip?"`, uiWait)
	p.until("the composer stays: a message meanwhile is queued", `!document.querySelector(".composer").hidden`, uiWait)
	p.click("skip", card("tc-skip")+" .ask-skip", "跳过")
	sent("tc-skip", `{"id":"c-alpha","skip":true,"tool_call_id":"tc-skip"}`)
	windowGot(`answer_question {"conversation":"c-alpha","skip":true,"tool_call_id":"tc-skip"}`)
	p.until("skipped", toastHas("已跳过")+` && `+gone("tc-skip"), uiWait)

	// A form answered in Cursor itself leaves the window's report, and the card goes.
	w.ask(yesNoForm("tc-elsewhere"))
	p.until("another card", has("tc-elsewhere"), uiWait)
	w.drop("tc-elsewhere")
	p.until("the card goes", gone("tc-elsewhere")+` && document.getElementById("asks").hidden`, uiWait)
	p.noAction()

	// Answered in Cursor just before the page's answer: the node says it no longer waits, and the card goes.
	w.ask(yesNoForm("tc-late"))
	p.until("a card", has("tc-late"), uiWait)
	w.answeredElsewhere(true)
	p.click("an option", card("tc-late")+" .ask-option", "Yes")
	p.click("submit late", card("tc-late")+" .ask-go", "提交")
	sent("tc-late", `{"answers":{"q-go":["o-yes"]},"id":"c-alpha","tool_call_id":"tc-late"}`)
	p.until("no longer waiting", toastHas("这个问题已经不在等了")+` && `+gone("tc-late"), uiWait)
	w.answeredElsewhere(false)

	// Nothing waits now: away from the conversation there is no attention left, and no badge.
	p.click("back", "#view .head a", "返回")
	p.until("no badge", `document.querySelectorAll("#conv-list a.conv").length === 3 && !document.querySelector("#conv-list .badge.ask")`, uiWait)
	p.until("no attention", `document.getElementById("attention").hidden`, uiWait)
	p.noAction()
	p.clean("cursor questions")
}

// A long question is never cut. The card scrolls, and when the options are
// what runs past the cap the bottom edge falls through the middle of a row.
// A prompt taller than the cap (the second question) just uses the cap: a
// 6000-character prompt cannot leave half an option on screen.
func TestPWACursorLongQuestionScrolls(t *testing.T) {
	p := pairedHostsPage(t)
	w := newQuestionWindow(t, p.n)
	const prompt = "Which synthetic row?"
	long := strings.Repeat("p", 6000)
	labels := make([]string, 40)
	opts := make([]AskOption, 40)
	for i := range opts {
		labels[i] = fmt.Sprintf("option %02d %s", i, strings.Repeat("x", 80))
		opts[i] = AskOption{ID: fmt.Sprintf("o-%02d", i), Label: labels[i]}
	}
	w.ask(CursorAsk{Conversation: uiConv, ToolCallID: "tc-long", Questions: []AskQuestion{
		{ID: "q-rows", Prompt: prompt, Options: opts},
		{ID: "q-long", Prompt: long, Options: []AskOption{{ID: "o-a", Label: "Alpha"}, {ID: "o-b", Label: "Beta"}}},
	}})
	p.until("attention", `!document.getElementById("attention").hidden && document.querySelector("#attention .btn")`, uiWait)
	p.click("open the conversation", "#attention .btn", "打开对话")
	p.until("the long card", `location.hash === "#/c/`+uiConv+`" && document.querySelector(".cursor-ask .ask-scroll")`, uiWait)
	p.settled()

	check := func(width, height int, wantCut bool) askFit {
		t.Helper()
		p.viewport(width, height)
		p.until("the scroller is capped", `(() => { const s = document.querySelector(".ask-scroll"); return !!s && s.clientHeight > 0 && s.clientHeight < window.innerHeight * 0.65; })()`, uiWait)
		var got askFit
		p.evalInto(askFitJS, &got)
		if strings.Contains(got.Text, "部分内容过长已截断") || got.Warn || strings.Contains(got.Text, "这个提问太大") {
			t.Fatalf("truncated or oversize at %dx%d: warn %v", width, height, got.Warn)
		}
		if !strings.Contains(got.Text, long) || !strings.Contains(got.Text, prompt) {
			t.Fatalf("text missing the prompt (%d chars)", len(got.Text))
		}
		for _, label := range labels {
			if !strings.Contains(got.Text, label) {
				t.Fatalf("missing %q", label[:16])
			}
		}
		if !got.Scrolls {
			t.Fatalf("does not scroll at %dx%d: client %d scroll %d", width, height, got.Client, got.ScrollH)
		}
		if !got.Foot || !got.Composer || !got.Header || !got.PageFits || got.FootBottom > got.CompTop+1 {
			t.Fatalf("off screen at %dx%d: %+v", width, height, got)
		}
		if got.Behind1 != got.Behind0 || got.View1 != got.View0 || got.Ask1 < got.Ask0+20 {
			t.Fatalf("scroll leaked at %dx%d: behind %v→%v view %v→%v ask %v→%v", width, height, got.Behind0, got.Behind1, got.View0, got.View1, got.Ask0, got.Ask1)
		}
		if wantCut && (got.Frac < 0.3 || got.Frac > 0.7) {
			t.Fatalf("cut %.3f at %dx%d; want 0.3..0.7 (client %d scroll %d)", got.Frac, width, height, got.Client, got.ScrollH)
		}
		if issues := p.layout(width); len(issues) > 0 {
			t.Fatalf("layout at %d: %s", width, strings.Join(issues, "; "))
		}
		return got
	}
	p.scheme("light")
	fit := check(390, 844, true)
	if dir := os.Getenv("TETHER_ASK_SHOTS"); dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		p.shotFixed(filepath.Join(dir, "ask-long-390-light.png"), 390, 844)
		p.scheme("dark")
		p.shotFixed(filepath.Join(dir, "ask-long-390-dark.png"), 390, 844)
		p.scheme("light")
		p.viewport(390, 844)
	}
	// A finger moving up the options scrolls the card and leaves the question
	// where it is. The page behind does not follow.
	p.touchScreen()
	y := fit.Y + float64(fit.Client)/2
	finger := p.down(fit.X, y)
	finger.to(fit.X, y-90, 280*time.Millisecond, 7)
	finger.up(320 * time.Millisecond)
	var after askFit
	p.evalInto(askPosJS, &after)
	if after.Behind != fit.Behind0 || after.View != fit.View0 {
		t.Fatalf("page scrolled: behind %v→%v view %v→%v", fit.Behind0, after.Behind, fit.View0, after.View)
	}
	if after.Ask < 20 {
		t.Fatalf("a vertical drag did not scroll the question: %v", after.Ask)
	}
	if after.Page != "" && after.Page != "1 / 2" {
		t.Fatalf("vertical drag turned the page: %q", after.Page)
	}
	check(320, 568, true)
	if dir := os.Getenv("TETHER_ASK_SHOTS"); dir != "" {
		p.shotFixed(filepath.Join(os.Getenv("TETHER_ASK_SHOTS"), "ask-long-320-light.png"), 320, 568)
	}

	p.viewport(390, 844)
	p.eval(`document.querySelector(".ask-next").click()`)
	p.until("the long prompt", `document.querySelector(".ask-count")?.textContent === "2 / 2"`, uiWait)
	var second askFit
	p.evalInto(askFitJS, &second)
	if !second.PromptTaller || !second.Scrolls || !strings.Contains(second.Text, long) {
		t.Fatalf("prompt taller %v scrolls %v client %d", second.PromptTaller, second.Scrolls, second.Client)
	}

	w.set(yesNoForm("tc-short"))
	p.until("the short card", `document.querySelector(".cursor-ask")?.dataset.ask === "tc-short"`, uiWait)
	for _, wh := range [][2]int{{390, 844}, {320, 568}} {
		p.viewport(wh[0], wh[1])
		p.eval(`new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(() => r(true))))`)
		var short askFit
		p.evalInto(askFitJS, &short)
		if short.Scrolls {
			t.Fatalf("short form scrolls at %dx%d: client %d scroll %d frac %.2f", wh[0], wh[1], short.Client, short.ScrollH, short.Frac)
		}
		if !short.Foot || !short.Composer || !short.Header || !short.PageFits {
			t.Fatalf("short form off screen at %dx%d: %+v", wh[0], wh[1], short)
		}
	}
	p.clean("long question")
}

type askFit struct {
	Text         string  `json:"text"`
	Warn         bool    `json:"warn"`
	Scrolls      bool    `json:"scrolls"`
	Frac         float64 `json:"frac"`
	PromptTaller bool    `json:"promptTaller"`
	Foot         bool    `json:"foot"`
	Composer     bool    `json:"composer"`
	Header       bool    `json:"header"`
	PageFits     bool    `json:"pageFits"`
	Behind0      float64 `json:"behind0"`
	View0        float64 `json:"view0"`
	Behind1      float64 `json:"behind1"`
	View1        float64 `json:"view1"`
	Ask0         float64 `json:"ask0"`
	Ask1         float64 `json:"ask1"`
	X            float64 `json:"x"`
	Y            float64 `json:"y"`
	Client       int     `json:"client"`
	ScrollH      int     `json:"scrollH"`
	FootBottom   float64 `json:"footBottom"`
	CompTop      float64 `json:"compTop"`
	Behind       float64 `json:"behind"`
	View         float64 `json:"view"`
	Ask          float64 `json:"ask"`
	Page         string  `json:"page"`
}

const askFitJS = `(async () => {
  await new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r)));
  const card = document.querySelector(".cursor-ask");
  const scroll = card.querySelector(".ask-scroll");
  const foot = card.querySelector(".ask-foot");
  const comp = document.querySelector(".composer");
  const head = document.querySelector("#view .head");
  const view = document.getElementById("view");
  const behind = document.querySelector(".conversation-scroll");
  const edge = scroll.getBoundingClientRect().bottom;
  let frac = -1;
  for (const row of scroll.querySelectorAll(".ask-question:not([hidden]) .ask-option, .ask-question:not([hidden]) .ask-other")) {
    const r = row.getBoundingClientRect();
    if (r.top < edge - 0.5 && r.bottom > edge + 0.5 && r.height > 0) { frac = (edge - r.top) / r.height; break; }
  }
  const prompt = scroll.querySelector(".ask-question:not([hidden]) .ask-prompt");
  const fr = foot.getBoundingClientRect(), cr = comp.getBoundingClientRect(), hr = head.getBoundingClientRect();
  const ih = window.innerHeight;
  const b0 = behind.scrollTop, v0 = view.scrollTop, a0 = scroll.scrollTop;
  scroll.scrollTop = scroll.scrollHeight;
  const a1 = scroll.scrollTop, b1 = behind.scrollTop, v1 = view.scrollTop;
  scroll.scrollTop = 0;
  const sr = scroll.getBoundingClientRect();
  return {
    text: card.textContent || "", warn: !!card.querySelector(".ask-warn"),
    scrolls: scroll.scrollHeight > scroll.clientHeight + 1, frac,
    promptTaller: !!(prompt && prompt.offsetHeight >= scroll.clientHeight),
    foot: fr.top >= -1 && fr.bottom <= ih + 1,
    composer: cr.top >= -1 && cr.bottom <= ih + 1,
    header: hr.top >= -1 && hr.bottom <= ih + 1,
    pageFits: view.scrollHeight <= view.clientHeight + 2,
    behind0: b0, view0: v0, behind1: b1, view1: v1, ask0: a0, ask1: a1,
    x: sr.left + sr.width / 2, y: Math.max(1, sr.top + 8),
    client: scroll.clientHeight, scrollH: scroll.scrollHeight,
    footBottom: fr.bottom, compTop: cr.top,
  };
})()`

const askPosJS = `(() => {
  const scroll = document.querySelector(".ask-scroll");
  const view = document.getElementById("view");
  const behind = document.querySelector(".conversation-scroll");
  return { behind: behind.scrollTop, view: view.scrollTop, ask: scroll.scrollTop, page: document.querySelector(".ask-count")?.textContent || "" };
})()`

func (p *hostsPage) shotFixed(path string, width, height int) {
	p.t.Helper()
	p.viewport(width, height)
	p.eval(`new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(() => r(true))))`)
	p.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": 0, "y": 0})
	var shot struct {
		Data string `json:"data"`
	}
	p.callInto("Page.captureScreenshot", map[string]any{"format": "png"}, &shot)
	raw, err := base64.StdEncoding.DecodeString(shot.Data)
	if err != nil {
		p.t.Fatalf("screenshot: %v", err)
	}
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		p.t.Fatal(err)
	}
}
