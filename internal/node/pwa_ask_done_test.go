//go:build uicheck

package node

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/cursor/db"
)

// The phone shows a finished ask_question as its own block in the thread
// (not folded into a tool-run), with the answers chosen. A form just
// answered on the page appears at once from the local draft, then the
// history row takes its place.

func askDoneThread() []db.Bubble {
	now := time.Now().UnixMilli()
	var out []db.Bubble
	add := func(role, text string, tool *db.ToolCall) {
		out = append(out, db.Bubble{ID: "b" + strconv.Itoa(len(out)+1), RowID: int64(len(out) + 1), Role: role, Text: text, CreatedAt: now - int64(80-len(out))*1000, Tool: tool})
	}
	call := func(name, summary string) {
		add("tool", "", &db.ToolCall{Name: name, Summary: summary, Status: "completed"})
	}
	add("user", "synthetic question: which plan?", nil)
	call("read_file", "a.go")
	call("read_file", "b.go")
	call("read_file", "c.go")
	add("tool", "", &db.ToolCall{Name: "ask_question", Status: "completed", Ask: &db.AskRecord{
		ID: "tc-hist", Title: "Pick",
		Questions: []db.AskAnswered{{Prompt: strings.Repeat("synthetic question text ", 8) + "which option? <b>not markup</b>", Answers: []string{"Alpha"}}},
	}})
	call("run_terminal_cmd", "go test ./...")
	call("run_terminal_cmd", "go vet ./...")
	call("run_terminal_cmd", "git diff --stat")
	return out
}

func TestPWAAskDoneShowsTheAnsweredForm(t *testing.T) {
	p := pairedHostsPage(t)
	h := newUIHistory()
	h.bubbles[uiConv] = askDoneThread()
	p.n.SetHistory(h)

	p.click("open the conversation", `#conv-list a[href="#/c/`+uiConv+`"]`, "")
	p.until("the answered form is in the thread", `document.querySelectorAll("#thread > .ask-done").length === 1 && document.querySelector("#thread > .ask-done .activity-verb").textContent === "已提问"`, uiWait)
	p.until("it is not inside a tool-run", `document.querySelectorAll("#thread details.tool-run").length === 2 && document.querySelectorAll("#thread details.tool-run .ask-done").length === 0`, uiWait)
	p.until("the chosen answer", `((n) => n && n.textContent.includes("Alpha") && n.textContent.includes("<b>not markup</b>") && !n.querySelector("b") && n.querySelector(".ask-done-a"))(document.querySelector("#thread > .ask-done"))`, uiWait)
	p.until("the history row is in the cache", `(() => { const c = JSON.parse(localStorage.getItem("tether.cache.v1") || "{}"); const t = Object.values(c)[0]?.threads?.[`+jsonString(uiConv)+`]; return !!t?.bubbles?.some((b) => b.tool?.ask?.id === "tc-hist" && b.tool.ask.questions?.[0]?.answers?.[0] === "Alpha"); })()`, uiWait)

	p.viewport(320, 568)
	p.until("the block stays in the column", `((n) => n && n.scrollWidth <= n.clientWidth + 1 && n.getBoundingClientRect().right <= document.documentElement.clientWidth + 1)(document.querySelector("#thread > .ask-done"))`, uiWait)
	if issues := p.layout(320); len(issues) > 0 {
		t.Errorf("answered form at 320 px: %s", issues)
	}
	p.viewport(390, 844)

	w := newQuestionWindow(t, p.n)
	card := func(id string) string { return `#asks .cursor-ask[data-ask="` + id + `"]` }

	w.ask(yesNoForm("tc-live"))
	p.until("the live card", `!!document.querySelector(`+jsonString(card("tc-live"))+`)`, uiWait)
	p.click("yes", card("tc-live")+" .ask-option", "Yes")
	p.click("submit", card("tc-live")+" .btn", "提交")
	p.until("the local draft", `document.querySelectorAll('.ask-done[data-ask="tc-live"][data-draft]').length === 1 && document.querySelector('.ask-done[data-ask="tc-live"] .ask-done-a span').textContent === "Yes"`, uiWait)
	p.until("the draft is not in the cache", `!JSON.stringify(JSON.parse(localStorage.getItem("tether.cache.v1") || "{}")).includes("tc-live")`, uiWait)

	next := int64(len(h.bubbles[uiConv]) + 1)
	h.bubbles[uiConv] = append(h.bubbles[uiConv], db.Bubble{
		ID: "b-live", RowID: next, Role: "tool", CreatedAt: time.Now().UnixMilli(),
		Tool: &db.ToolCall{Name: "ask_question", Status: "completed", Ask: &db.AskRecord{
			ID: "tc-live", Questions: []db.AskAnswered{{Prompt: "Synthetic: go ahead with tc-live?", Answers: []string{"Yes"}}},
		}},
	})
	p.until("the history row replaces the draft", `document.querySelectorAll('.ask-done[data-ask="tc-live"]').length === 1 && !document.querySelector('.ask-done[data-ask="tc-live"][data-draft]')`, 3*uiWait)

	w.ask(yesNoForm("tc-skip"))
	p.until("the skip card", `!!document.querySelector(`+jsonString(card("tc-skip"))+`)`, uiWait)
	p.click("skip", card("tc-skip")+" .btn", "跳过")
	p.until("skipped questions", `document.querySelector('.ask-done[data-ask="tc-skip"] .activity-verb').textContent === "跳过了问题" && document.querySelector('.ask-done[data-ask="tc-skip"] .ask-done-prompt') && !document.querySelector('.ask-done[data-ask="tc-skip"] .ask-done-a')`, uiWait)
	p.click("back", `#view a[href="#/"]`, "返回")
	p.until("the list after leaving", `location.hash === "#/" && !document.querySelector(".ask-done[data-draft]")`, uiWait)
	p.until("the skip draft stayed out of the cache", `!JSON.stringify(JSON.parse(localStorage.getItem("tether.cache.v1") || "{}")).includes("tc-skip")`, uiWait)
	p.click("open again", `#conv-list a[href="#/c/`+uiConv+`"]`, "")
	p.until("the skip draft did not come back", `document.querySelectorAll('.ask-done[data-ask="tc-skip"]').length === 0 && document.querySelectorAll('.ask-done[data-ask="tc-hist"]').length === 1`, uiWait)
	p.clean("ask-done")
}
