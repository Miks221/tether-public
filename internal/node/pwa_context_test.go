//go:build uicheck

package node

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/cursor/db"
)

// What came with a user message is one closed line, and the page itself
// never scrolls: the view does, between a bar and tabs that stay put.

func contextThread() []db.Bubble {
	now := time.Now().UnixMilli()
	return []db.Bubble{
		{ID: "b1", RowID: 1, Role: "user", Text: "", Context: "Friday, Nov 6\nsynthetic background task finished", CreatedAt: now - 3000},
		{ID: "b2", RowID: 2, Role: "assistant", Text: "synthetic reply to the notice", CreatedAt: now - 2000},
		{ID: "b3", RowID: 3, Role: "user", Text: "synthetic typed request", Context: "Friday, Nov 6", CreatedAt: now - 1000},
	}
}

func TestPWAUserContextFoldsAndThePageStays(t *testing.T) {
	p := pairedHostsPage(t)
	p.rig.mu.Lock()
	p.rig.lists["codex"] = manyConversations("codex", 30)
	p.rig.lists["codex"][0].ID = hostCodexA
	p.rig.history[hostCodexA] = contextThread()
	p.rig.mu.Unlock()
	out := screenshotDir(t)
	p.viewport(375, 667)

	p.pickHost("codex")
	p.until("the long list", `document.querySelectorAll("#conv-list a.conv").length === 30`, uiWait)
	p.until("the document does not scroll, the view does", `document.documentElement.scrollHeight <= innerHeight + 1 && document.body.scrollHeight <= innerHeight + 1 && (() => { const v = document.getElementById("view"); return getComputedStyle(v).overflowY === "auto" && v.scrollHeight > v.clientHeight; })()`, uiWait)
	p.eval(`(document.getElementById("view").scrollTop = 400, true)`)
	p.until("the bar stays at the top while the view scrolls", `document.querySelector(".bar").getBoundingClientRect().top === 0 && document.getElementById("view").scrollTop > 0`, uiWait)
	for _, issue := range p.layout(375) {
		t.Errorf("list: %s", issue)
	}

	p.click("open", `#conv-list a[href$="`+hostCodexA+`"]`, "")
	p.until("the thread", `document.querySelectorAll("#thread .bubble").length === 2`, uiWait)
	p.until("an injected context row is not shown", `!document.querySelector("#thread .context-only") && ![...document.querySelectorAll("#thread .bubble")].some((b) => b.textContent.includes("系统消息")) && [...document.querySelectorAll("#thread .bubble")].some((b) => b.textContent.includes("synthetic reply to the notice"))`, uiWait)
	p.until("a typed message shows its text, its context closed under it", `((b) => b.firstChild.textContent === "synthetic typed request" && !b.querySelector("details").open && b.querySelector("summary").textContent === "附加内容")(document.querySelector("#thread .bubble.user"))`, uiWait)
	p.click("open the context", "#thread .bubble.user summary", "")
	p.until("the context opens", `((d) => d.open && d.querySelector(".prompt-context-body").textContent.includes("Friday, Nov 6"))(document.querySelector("#thread .bubble.user details"))`, uiWait)
	p.screenshot(filepath.Join(out, "context-fold.png"), 375, 667)
	p.viewport(390, 844)
	p.clean("context fold")
}

// A message that answers an agent's questions shows them as Cursor does:
// each question, the choice under it, then what was typed.
func TestPWAUserAnswersShowAsCursorDoes(t *testing.T) {
	p := pairedHostsPage(t)
	now := time.Now().UnixMilli()
	p.rig.mu.Lock()
	p.rig.lists["codex"] = manyConversations("codex", 3)
	p.rig.lists["codex"][0].ID = hostCodexA
	p.rig.history[hostCodexA] = []db.Bubble{
		{ID: "b1", RowID: 1, Role: "assistant", Text: "synthetic question asked", CreatedAt: now - 3000},
		{ID: "b2", RowID: 2, Role: "user", Text: "synthetic follow-up", Answers: []db.Answer{{Question: "Synthetic: turn the switch off and on?", Answer: "Synthetic: done"}}, CreatedAt: now - 2000},
		{ID: "b3", RowID: 3, Role: "user", Answers: []db.Answer{{Question: "Synthetic db?", Answer: "SQLite"}, {Question: "Synthetic extras?", Answer: "Cache、Auth"}}, CreatedAt: now - 1000},
	}
	p.rig.mu.Unlock()
	p.viewport(375, 667)
	p.pickHost("codex")
	p.click("open", `#conv-list a[href$="`+hostCodexA+`"]`, "")
	p.until("the thread", `document.querySelectorAll("#thread .bubble.user").length === 2`, uiWait)
	p.until("the answer, then the typed text", `((b) => b.firstChild.classList.contains("prompt-answers") && b.querySelector(".prompt-answers-kind").textContent === "回答了提问" && b.querySelector(".prompt-answer-q").textContent === "Synthetic: turn the switch off and on?" && b.querySelector(".prompt-answer-a").textContent === "Synthetic: done" && b.lastChild.textContent === "synthetic follow-up" && !b.textContent.includes("<"))(document.querySelectorAll("#thread .bubble.user")[0])`, uiWait)
	p.until("answers alone, one per question", `((b) => !b.classList.contains("context-only") && [...b.querySelectorAll(".prompt-answer-a")].map((e) => e.textContent).join("|") === "SQLite|Cache、Auth")(document.querySelectorAll("#thread .bubble.user")[1])`, uiWait)
	for _, issue := range p.layout(375) {
		t.Errorf("answers: %s", issue)
	}
	p.screenshot(filepath.Join(screenshotDir(t), "user-answers.png"), 375, 667)
	p.viewport(390, 844)
	p.clean("user answers")
}
