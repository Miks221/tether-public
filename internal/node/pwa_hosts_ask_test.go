//go:build uicheck

package node

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/kiro"
	"github.com/Miks221/tether-public/internal/protocol"
)

// nextAction waits for the next request that reached a rig handler.
func (p *hostsPage) nextAction() hostAction {
	p.t.Helper()
	select {
	case a := <-p.rig.calls:
		return a
	case <-time.After(uiWait):
		p.t.Fatalf("the node saw no request; %s", p.state())
		return hostAction{}
	}
}

// noAction checks that nothing more reached a rig handler.
func (p *hostsPage) noAction() {
	p.t.Helper()
	time.Sleep(300 * time.Millisecond)
	select {
	case a := <-p.rig.calls:
		p.t.Fatalf("unexpected request: %+v", a)
	default:
	}
}

// open goes to a conversation's address and waits for its messages.
func (p *hostsPage) open(route string) {
	p.t.Helper()
	p.eval(`(location.hash = ` + jsonString(route) + `, true)`)
	p.until("messages of "+route, `location.hash === `+jsonString(route)+` && document.querySelectorAll("#thread .bubble").length > 0`, uiWait)
}

// toastHas is a condition: the toast is up and says sub.
func toastHas(sub string) string {
	return `!document.getElementById("toast").hidden && document.getElementById("toast").textContent.includes(` + jsonString(sub) + `)`
}

func (p *hostsPage) wantAction(action, key, value string) hostAction {
	p.t.Helper()
	a := p.nextAction()
	if a.action != action || a.args[key] != value {
		p.t.Fatalf("request %+v; want %s with %s=%q", a, action, key, value)
	}
	return a
}

// ask is a Kiro request for an approval with one allow and one reject option.
func approval(id, title, detail string) kiro.Ask {
	return kiro.Ask{ToolCallID: id, Kind: kiro.AskPermission, Tool: "execute", Title: title, Detail: detail, Options: []kiro.Option{
		{ID: "allow_once", Name: "Allow once", Kind: "allow_once"},
		{ID: "reject_once", Name: "Reject", Kind: "reject_once"},
	}}
}

// announce is a Kiro request that begins: the node lists it and says so.
func (p *hostsPage) announce(conv string, a kiro.Ask) {
	p.t.Helper()
	p.rig.mu.Lock()
	p.rig.asks[conv] = append(p.rig.asks[conv], a)
	p.rig.mu.Unlock()
	p.emit(conv, map[string]any{"type": "kiro", "ask": a})
}

// withdraw is a Kiro request the node drops by itself: it is no longer
// listed, and the node says so.
func (p *hostsPage) withdraw(conv, id string) {
	p.t.Helper()
	p.rig.mu.Lock()
	p.rig.asks[conv] = slices.DeleteFunc(slices.Clone(p.rig.asks[conv]), func(a kiro.Ask) bool { return a.ToolCallID == id })
	p.rig.mu.Unlock()
	p.emit(conv, map[string]any{"type": "kiro", "ask_cleared": id})
}

// emit sends an event of the node. The rig's Kiro reads what the event says
// (mid-turn or not), as the node's own reads agree with its events.
func (p *hostsPage) emit(conv string, data map[string]any) {
	p.t.Helper()
	if data["type"] == "kiro" {
		g, has := data["generating"].(bool)
		if data["action"] == "turn_ended" || data["action"] == "turn_failed" {
			g, has = false, true
		}
		if has {
			p.rig.mu.Lock()
			p.rig.live[conv] = g
			p.rig.mu.Unlock()
		}
	}
	p.n.EmitData(protocol.EventConversation, conv, data)
}

func TestPWACodexApprovalCard(t *testing.T) {
	p := pairedHostsPage(t)
	p.grants([]capability.Action{capability.CodexInteractionRespond}, nil)
	p.open("#/codex/" + hostCodexA)
	ask := map[string]any{
		"tool_call_id": "ap-1",
		"kind":         "permission",
		"tool":         "命令",
		"title":        "运行命令",
		"detail":       "touch approved.txt",
		"options": []map[string]string{
			{"id": "accept", "name": "仅这一次", "kind": "allow_once"},
			{"id": "acceptForSession", "name": "本对话都允许", "kind": "allow_session"},
			{"id": "decline", "name": "拒绝", "kind": "reject_once"},
		},
	}
	p.emit(hostCodexA, map[string]any{"type": "codex", "ask": ask})
	p.until("codex approval card", `document.querySelector('#asks [data-ask="ap-1"]') && document.getElementById("asks").textContent.includes("仅这一次") && document.getElementById("asks").textContent.includes("本对话都允许") && document.getElementById("asks").textContent.includes("拒绝") && document.getElementById("asks").textContent.includes("touch approved.txt")`, uiWait)
	p.screenshot(filepath.Join(screenshotDir(t), "codex-approval-390.png"), 390, 844)
	p.click("allow once", `#asks [data-ask="ap-1"] .btn`, "仅这一次")
	if a := p.wantAction("codex.interaction.respond", "tool_call_id", "ap-1"); a.args["id"] != hostCodexA || a.args["option_id"] != "accept" {
		t.Fatalf("once %+v", a)
	}
	p.until("once card gone", `!document.querySelector('#asks [data-ask="ap-1"]')`, uiWait)

	ask["tool_call_id"] = "ap-2"
	p.emit(hostCodexA, map[string]any{"type": "codex", "ask": ask})
	p.until("session card", `!!document.querySelector('#asks [data-ask="ap-2"]')`, uiWait)
	p.click("allow for session", `#asks [data-ask="ap-2"] .btn`, "本对话都允许")
	if a := p.wantAction("codex.interaction.respond", "tool_call_id", "ap-2"); a.args["option_id"] != "acceptForSession" {
		t.Fatalf("session %+v", a)
	}

	ask["tool_call_id"] = "ap-3"
	p.emit(hostCodexA, map[string]any{"type": "codex", "ask": ask})
	p.until("decline card", `!!document.querySelector('#asks [data-ask="ap-3"]')`, uiWait)
	p.click("decline", `#asks [data-ask="ap-3"] .btn`, "拒绝")
	if a := p.wantAction("codex.interaction.respond", "tool_call_id", "ap-3"); a.args["option_id"] != "decline" {
		t.Fatalf("decline %+v", a)
	}

	ask["tool_call_id"] = "ap-4"
	p.emit(hostCodexA, map[string]any{"type": "codex", "ask": ask})
	p.until("clearable card", `!!document.querySelector('#asks [data-ask="ap-4"]')`, uiWait)
	p.emit(hostCodexA, map[string]any{"type": "codex", "ask_cleared": "ap-4"})
	p.until("desktop cleared the card", `!document.querySelector('#asks [data-ask="ap-4"]')`, uiWait)
	p.clean("codex approval card")
}

// TestPWACodexLongCommandReachable: a command far taller than a phone screen
// scrolls inside its own box, and the card's buttons stay on screen.
func TestPWACodexLongCommandReachable(t *testing.T) {
	p := pairedHostsPage(t)
	p.grants([]capability.Action{capability.CodexInteractionRespond}, nil)
	p.viewport(390, 844)
	p.open("#/codex/" + hostCodexA)
	long := "/tmp/synthetic — /bin/zsh -lc \"" + strings.Repeat("python3 -c 'print(1)' && ls -la /v/p10-system/system/apex | grep -Ei \\\"forecast|power\\\"; ", 60) + "\""
	p.emit(hostCodexA, map[string]any{"type": "codex", "ask": map[string]any{
		"tool_call_id": "ap-long", "kind": "permission", "tool": "命令", "title": "运行命令", "detail": long,
		"options": []map[string]string{{"id": "accept", "name": "仅这一次", "kind": "allow_once"}, {"id": "decline", "name": "拒绝", "kind": "reject_once"}},
	}})
	card := `document.querySelector('#asks [data-ask="ap-long"]')`
	p.until("long card", card+` && `+card+`.textContent.includes("仅这一次")`, uiWait)
	onScreen := `(() => { const d = ` + card + `.querySelector(".ask-detail"); const bs = [...` + card + `.querySelectorAll(".btn")]; return d.scrollHeight > d.clientHeight + 40 && bs.length === 2 && bs.every((b) => { const r = b.getBoundingClientRect(); return r.height > 0 && r.top >= 0 && r.bottom <= innerHeight; }) && document.querySelector(".composer").getBoundingClientRect().bottom <= innerHeight + 1; })()`
	p.until("buttons and composer on screen, the command scrolls", onScreen, uiWait)
	p.screenshot(filepath.Join(screenshotDir(t), "codex-long-command-390.png"), 390, 844)
	// the head's button folds the card to its head, and opens it again
	p.until("small buttons under a head", `(() => { const c = `+card+`; return c.querySelector(":scope > .card-head .kind").textContent.includes("等你批准") && [...c.querySelectorAll(":scope > .row .btn")].every((b) => b.getBoundingClientRect().height <= 36); })()`, uiWait)
	p.click("fold", `#asks [data-ask="ap-long"] .card-fold`, "")
	p.until("folded", `(() => { const c = `+card+`; return c.hasAttribute("data-folded") && c.getBoundingClientRect().height < 64 && c.querySelector(".ask-detail").getBoundingClientRect().height === 0 && c.querySelector(".card-fold").getAttribute("aria-expanded") === "false"; })()`, uiWait)
	p.click("unfold", `#asks [data-ask="ap-long"] .card-fold`, "")
	p.until("open again", `!`+card+`.hasAttribute("data-folded") && `+onScreen, uiWait)
	p.click("allow once", `#asks [data-ask="ap-long"] .btn`, "仅这一次")
	if a := p.wantAction("codex.interaction.respond", "tool_call_id", "ap-long"); a.args["option_id"] != "accept" {
		t.Fatalf("once %+v", a)
	}
	p.clean("codex long command")
}

// TestPWACodexResume: after a turn that stopped midway, the send slot holds
// resume while nothing is typed, and resume continues the turn with no message.
func TestPWACodexResume(t *testing.T) {
	p := pairedHostsPage(t)
	p.rig.mu.Lock()
	p.rig.resumable[hostCodexA] = true
	p.rig.mu.Unlock()
	p.open("#/codex/" + hostCodexA)
	resumeShown := `!document.getElementById("resume").hidden && document.querySelector(".composer .send-button").hidden`
	p.until("resume in the send slot", resumeShown, uiWait)
	p.fill("message", "#msg", "typed")
	p.until("send while there is text", `document.getElementById("resume").hidden && !document.querySelector(".composer .send-button").hidden`, uiWait)
	p.eval(`((m) => { m.value = ""; m.dispatchEvent(new Event("input", { bubbles: true })); return true; })(document.getElementById("msg"))`)
	p.until("resume again", resumeShown, uiWait)
	p.click("resume", "#resume", "继续")
	if a := p.wantAction("codex.conversation.continue", "id", hostCodexA); a.args["text"] != nil {
		t.Fatalf("resume sent a message: %+v", a)
	}
	p.until("resumed", toastHas("已让它继续")+` && document.getElementById("resume").hidden && !document.querySelector(".composer .send-button").hidden`, uiWait)

	// a turn stopped before Codex saved anything: no messages, and resume still in the slot
	p.rig.mu.Lock()
	p.rig.history[hostCodexB] = []db.Bubble{}
	p.rig.resumable[hostCodexB] = true
	p.rig.mu.Unlock()
	p.eval(`(location.hash = ` + jsonString("#/codex/"+hostCodexB) + `, true)`)
	p.until("empty but resumable", `document.querySelector("#thread .page-empty") && `+resumeShown, uiWait)
	if dir := os.Getenv("TETHER_SHOTS"); dir != "" {
		p.screenshot(filepath.Join(dir, "codex-resume-empty.png"), 1000, 900)
	}

	p.open("#/kiro/" + hostKiroA)
	p.until("no resume for Kiro", `!!document.querySelector(".composer .send-button") && !document.getElementById("resume")`, uiWait)
}

func TestPWAHostsSendStopAndAsk(t *testing.T) {
	p := pairedHostsPage(t)
	p.grants([]capability.Action{capability.KiroInteractionRespond}, nil)

	// Codex: a send goes to Codex's own action; no "continue"; a model is named only when chosen.
	p.open("#/codex/" + hostCodexA)
	p.until("only what Codex has", `document.getElementById("model-chip")?.dataset.chosen === "false" && ![...document.querySelectorAll(".composer .btn")].some((b) => b.textContent.trim() === "让它继续") && document.getElementById("gen-bar").hidden`, uiWait)
	p.fill("message", "#msg", "synthetic codex message")
	p.click("send", ".composer .primary", "发送")
	if a := p.wantAction("codex.conversation.send", "id", hostCodexA); a.args["text"] != "synthetic codex message" || a.args["model"] != nil || a.args["effort"] != nil {
		t.Fatalf("sent text %+v", a)
	}
	p.until("sent", toastHas("已发送")+` && document.getElementById("msg").value === ""`, uiWait)

	// A node older than Codex's queue says so mid-turn; the message stays in the box and nothing queues.
	p.rig.busy.Store(true)
	p.fill("second message", "#msg", "second message")
	p.click("send while busy", ".composer .primary", "发送")
	p.wantAction("codex.conversation.send", "id", hostCodexA)
	p.until("busy says so", toastHas("Codex 正在生成，稍后再发"), uiWait)
	p.until("message kept, nothing queued", `document.getElementById("msg").value === "second message" && document.getElementById("queue").hidden`, uiWait)
	p.rig.busy.Store(false)

	// The generating bar follows the host's events, and stop reaches the host.
	p.emit(hostCodexA, map[string]any{"type": "codex", "generating": true, "last_rowid": 3})
	p.until("generating bar", `!document.getElementById("gen-bar").hidden && !!document.getElementById("stop")`, uiWait)
	// as in Cursor, the message kept in the box keeps the button on send; with the box empty it is stop
	p.until("send while there is text", `document.getElementById("stop").hidden && !document.querySelector(".composer .send-button").hidden`, uiWait)
	p.eval(`((m) => { m.value = ""; m.dispatchEvent(new Event("input", { bubbles: true })); return true; })(document.getElementById("msg"))`)
	p.click("stop", "#stop", "停止")
	p.wantAction("codex.conversation.interrupt", "id", hostCodexA)
	p.until("stop said", toastHas("已请求停止"), uiWait)
	p.emit(hostCodexA, map[string]any{"type": "codex", "generating": false, "last_rowid": 3})
	p.until("bar gone", `document.getElementById("gen-bar").hidden`, uiWait)

	// Kiro: what it waits on shows with the page, as cards of text.
	p.rig.mu.Lock()
	p.rig.asks[hostKiroB] = []kiro.Ask{approval("tc-open", "Run shell command", "go test ./... <b>not markup</b>")}
	p.rig.mu.Unlock()
	p.open("#/kiro/" + hostKiroB)
	p.until("pending approval", `document.querySelectorAll("#asks .card").length === 1 && document.getElementById("asks").textContent.includes("Run shell command")`, uiWait)
	p.until("detail is text", `document.querySelector("#asks .ask-detail").textContent === "go test ./... <b>not markup</b>" && !document.querySelector("#asks .ask-detail b")`, uiWait)

	// a question arrives as an event
	p.announce(hostKiroB, kiro.Ask{ToolCallID: "tc-q", Kind: kiro.AskQuestion, Title: "Which database?", Options: []kiro.Option{{Name: "sqlite"}, {Name: "postgres"}}})
	p.until("two cards", `document.querySelectorAll("#asks .card").length === 2`, uiWait)
	for _, width := range []int{320, 768} {
		p.viewport(width, 844)
		for _, issue := range p.layout(width) {
			t.Errorf("Kiro asks at %d: %s", width, issue)
		}
	}
	p.viewport(390, 844)

	// a half-written answer stays while other requests come and go
	p.fill("a half-written answer", `#asks [data-ask="tc-q"] textarea`, "half writ")
	p.announce(hostKiroB, approval("tc-x", "Read file", ""))
	p.until("a third card", `document.querySelectorAll("#asks .card").length === 3`, uiWait)
	p.until("a new request is said to a screen reader", `document.getElementById("ask-live").textContent.includes("Kiro 在等你")`, uiWait)
	p.withdraw(hostKiroB, "tc-x")
	p.until("back to two", `document.querySelectorAll("#asks .card").length === 2`, uiWait)
	p.until("the half-written answer stays, and the focus with it", `((t) => t.value === "half writ" && document.activeElement === t)(document.querySelector('#asks [data-ask="tc-q"] textarea'))`, uiWait)
	p.until("a wait that is over is no longer said", `document.getElementById("ask-live").textContent === ""`, uiWait)
	p.eval(`(document.querySelector('#asks [data-ask="tc-q"] textarea').value = "", true)`)

	// approve one option: only the node's option id goes back
	p.click("allow once", `#asks [data-ask="tc-open"] .btn`, "Allow once")
	a := p.wantAction("kiro.interaction.respond", "tool_call_id", "tc-open")
	if a.args["id"] != hostKiroB || a.args["option_id"] != "allow_once" || a.args["answer"] != nil || a.args["dismiss"] != nil {
		t.Fatalf("approval answer %+v", a)
	}
	p.until("approval card gone", `!document.querySelector('#asks [data-ask="tc-open"]')`, uiWait)

	// an empty answer is refused on the page; a suggestion fills the box and goes back as text
	p.click("answer without text", `#asks [data-ask="tc-q"] .btn`, "回答")
	p.until("asks for text", toastHas("先写回答"), uiWait)
	p.noAction()
	p.click("suggestion", `#asks [data-ask="tc-q"] .btn`, "sqlite")
	p.until("suggestion filled", `document.querySelector('#asks [data-ask="tc-q"] textarea').value === "sqlite"`, uiWait)
	p.click("answer", `#asks [data-ask="tc-q"] .btn`, "回答")
	a = p.wantAction("kiro.interaction.respond", "tool_call_id", "tc-q")
	if a.args["answer"] != "sqlite" || a.args["option_id"] != nil {
		t.Fatalf("question answer %+v", a)
	}
	p.until("question card gone", `document.querySelectorAll("#asks .card").length === 0 && document.getElementById("asks").hidden`, uiWait)

	// answered at the computer meanwhile: the node says resolved
	p.announce(hostKiroB, approval("tc-r", "Edit file", ""))
	p.until("third card", `!!document.querySelector('#asks [data-ask="tc-r"]')`, uiWait)
	p.rig.resolve.Store(true)
	p.click("allow resolved", `#asks [data-ask="tc-r"] .btn`, "Allow once")
	p.wantAction("kiro.interaction.respond", "tool_call_id", "tc-r")
	p.until("already handled", toastHas("电脑上已处理")+` && !document.querySelector('#asks [data-ask="tc-r"]')`, uiWait)
	p.rig.resolve.Store(false)

	// the node clears a request by itself
	p.announce(hostKiroB, approval("tc-c", "Fetch url", ""))
	p.until("fourth card", `!!document.querySelector('#asks [data-ask="tc-c"]')`, uiWait)
	p.withdraw(hostKiroB, "tc-c")
	p.until("cleared", `!document.querySelector('#asks [data-ask="tc-c"]')`, uiWait)

	// Kiro: send and stop use Kiro's actions
	p.open("#/kiro/" + hostKiroA)
	p.fill("kiro message", "#msg", "synthetic kiro message")
	p.click("send to Kiro", ".composer .primary", "发送")
	p.wantAction("kiro.conversation.send", "id", hostKiroA)
	p.emit(hostKiroA, map[string]any{"type": "kiro", "generating": true, "status": "in_progress"})
	p.until("Kiro generating bar", `!document.getElementById("gen-bar").hidden`, uiWait)
	p.click("stop Kiro", "#stop", "停止")
	p.wantAction("kiro.conversation.interrupt", "id", hostKiroA)
	p.emit(hostKiroA, map[string]any{"type": "kiro", "action": "turn_ended", "stop_reason": "end_turn"})
	p.until("Kiro bar gone after the turn", `document.getElementById("gen-bar").hidden`, uiWait)

	// A device that may not answer is told what to run. What is tapped always goes out (it may have been granted since).
	p.grants(nil, []capability.Action{capability.KiroInteractionRespond})
	p.announce(hostKiroA, approval("tc-d", "Delete file", ""))
	p.until("fifth card", `!!document.querySelector('#asks [data-ask="tc-d"]')`, uiWait)
	before := p.asked("kiro.interaction.respond")
	p.click("allow while refused", `#asks [data-ask="tc-d"] .btn`, "Allow once")
	p.until("what to run", toastHas("tether devices grant "+p.device+" kiro.interaction.respond"), uiWait)
	p.until("card stays", `!!document.querySelector('#asks [data-ask="tc-d"]')`, uiWait)
	p.click("allow again", `#asks [data-ask="tc-d"] .btn`, "Allow once")
	p.until("asked a second time", fmt.Sprintf(`window.__tetherActions.filter((a) => a === "kiro.interaction.respond").length === %d`, before+2), uiWait)
	p.noAction()
	p.clean("hosts send, stop and ask")
}

// toastsJS keeps every text the page's toast shows from the moment it runs.
const toastsJS = `(window.__toasts = [], new MutationObserver(() => {
  const t = document.getElementById("toast");
  if (t && !t.hidden && t.textContent && window.__toasts[window.__toasts.length - 1] !== t.textContent) window.__toasts.push(t.textContent);
}).observe(document.getElementById("toast"), { attributes: true, childList: true, characterData: true, subtree: true }), true)`

// What the node replays when the page subscribes is history. A request it
// has forgotten (a node that restarted) leaves no card and does not take the
// composer, and an old failure or an old "continue" leaves no toast.
func TestPWAHostsReplayIsHistory(t *testing.T) {
	p := pairedHostsPage(t)
	old := time.Now().Add(-10 * time.Minute).UnixMilli()
	for _, data := range []map[string]any{
		{"type": "kiro", "ask": approval("tc-forgotten", "Run forgotten command", "rm -rf /synthetic")},
		{"type": "kiro", "generating": true, "status": "in_progress"},
		{"type": "kiro", "action": "turn_failed"},
		{"type": "kiro", "action": "auto_continued", "attempt": 1},
	} {
		ev, err := protocol.NewEvent(protocol.EventConversation, hostKiroA, old, data)
		if err != nil {
			t.Fatal(err)
		}
		p.n.Emit(ev)
	}
	p.eval(toastsJS)

	// Codex's read does not say whether a turn runs: what its events last said stands, old or not
	codexOld, err := protocol.NewEvent(protocol.EventConversation, hostCodexA, old, map[string]any{"type": "codex", "generating": true, "last_rowid": 3})
	if err != nil {
		t.Fatal(err)
	}
	p.n.Emit(codexOld)
	p.open("#/codex/" + hostCodexA)
	p.until("Codex generating, by its last word", `!document.getElementById("gen-bar").hidden && !document.getElementById("stop").hidden`, uiWait)
	p.emit(hostCodexA, map[string]any{"type": "codex", "generating": false, "last_rowid": 3})
	p.until("Codex idle again", `document.getElementById("gen-bar").hidden`, uiWait)

	p.open("#/kiro/" + hostKiroA)
	// an event of now comes after the replayed ones on the same connection:
	// once its toast shows, all of them were heard
	p.emit(hostKiroA, map[string]any{"type": "kiro", "action": "turn_failed"})
	p.until("the event of now", toastHas("Kiro 这一轮没有跑完"), uiWait)
	var failures, continues int
	p.evalInto(`window.__toasts.filter((t) => t.includes("这一轮没有跑完")).length`, &failures)
	p.evalInto(`window.__toasts.filter((t) => t.includes("自动发送")).length`, &continues)
	if failures != 1 || continues != 0 {
		t.Fatalf("toasts: %d failures, %d automatic continues; want 1 and 0 (only the event of now speaks)", failures, continues)
	}
	p.until("no card, composer in place, nothing generating", `document.querySelectorAll("#asks .card").length === 0 && document.getElementById("asks").hidden && !document.querySelector(".composer").hidden && document.getElementById("gen-bar").hidden`, uiWait)

	// the page reads how things stand: a request the node lists shows, with or without an event
	p.rig.mu.Lock()
	p.rig.asks[hostKiroB] = []kiro.Ask{approval("tc-real", "Run shell command", "")}
	p.rig.mu.Unlock()
	p.open("#/kiro/" + hostKiroB)
	p.until("the listed request, and the composer stays", `!!document.querySelector('#asks [data-ask="tc-real"]') && !document.querySelector(".composer").hidden`, uiWait)
	p.clean("replayed events are history")
}

// An answer to a request the node no longer has fails, and the page reads how
// things stand: the card goes, the others stay.
func TestPWAHostsForgottenRequestGoes(t *testing.T) {
	p := pairedHostsPage(t)
	p.grants([]capability.Action{capability.KiroInteractionRespond}, nil)
	p.rig.mu.Lock()
	p.rig.asks[hostKiroB] = []kiro.Ask{approval("tc-real", "Run shell command", "")}
	p.rig.mu.Unlock()
	p.open("#/kiro/" + hostKiroB)
	p.until("the listed request", `!!document.querySelector('#asks [data-ask="tc-real"]')`, uiWait)

	// announced, then dropped by the node without a word (it never listed it)
	p.emit(hostKiroB, map[string]any{"type": "kiro", "ask": approval("tc-gone", "Edit file", "")})
	p.until("two cards", `document.querySelectorAll("#asks .card").length === 2`, uiWait)
	p.rig.gone.Store(true)
	p.click("allow the forgotten one", `#asks [data-ask="tc-gone"] .btn`, "Allow once")
	p.wantAction("kiro.interaction.respond", "tool_call_id", "tc-gone")
	p.until("the forgotten card goes, the listed one stays", `!document.querySelector('#asks [data-ask="tc-gone"]') && !!document.querySelector('#asks [data-ask="tc-real"]')`, uiWait)
	p.noAction()
	p.clean("forgotten request")
}

// A read answers with how the conversation stood when the node looked. An
// event that came after the look is newer than the answer, and the answer does
// not undo it.
func TestPWAHostsAnEventBeatsAnOlderRead(t *testing.T) {
	p := pairedHostsPage(t)
	p.open("#/kiro/" + hostKiroA)

	// an event of long ago makes the page read; the node looks and finds no request, and holds the answer back
	hold := make(chan struct{})
	p.rig.mu.Lock()
	p.rig.hold = hold
	p.rig.mu.Unlock()
	ev, err := protocol.NewEvent(protocol.EventConversation, hostKiroA, time.Now().Add(-10*time.Minute).UnixMilli(), map[string]any{"type": "kiro", "action": "turn_ended"})
	if err != nil {
		t.Fatal(err)
	}
	p.n.Emit(ev)
	select {
	case <-p.rig.held:
	case <-time.After(uiWait):
		close(hold)
		t.Fatalf("the page did not read the conversation after an old event; %s", p.state())
	}

	// meanwhile a request begins and the page hears of it
	p.announce(hostKiroA, approval("tc-new", "Run shell command", ""))
	p.until("the card", `!!document.querySelector('#asks [data-ask="tc-new"]')`, uiWait)

	// the node also lists a request no event told of; the older answer, taken at the time, did not have it
	p.rig.mu.Lock()
	p.rig.asks[hostKiroA] = append(p.rig.asks[hostKiroA], approval("tc-quiet", "Edit file", ""))
	p.rig.hold = nil
	p.rig.mu.Unlock()

	// the older answer arrives: the card stays, and the page reads again, so the quiet request shows too
	close(hold)
	p.until("both cards", `!!document.querySelector('#asks [data-ask="tc-new"]') && !!document.querySelector('#asks [data-ask="tc-quiet"]') && !document.querySelector(".composer").hidden`, uiWait)
	p.clean("an event beats an older read")
}

// A turn that waits on an answer can be stopped from the header (the node
// stops a waiting turn), and the composer stays under the cards meanwhile.
func TestPWAKiroTurnCanBeStoppedWhileItAsks(t *testing.T) {
	p := pairedHostsPage(t)
	p.open("#/kiro/" + hostKiroA)
	p.until("the way out is not there before anything asks", `document.querySelector(".conv-head .ask-stop").hidden`, uiWait)
	p.announce(hostKiroA, approval("tc-s", "Run shell command", ""))
	p.until("the card, the way out, and the composer", `!!document.querySelector('#asks [data-ask="tc-s"]') && !document.querySelector(".conv-head .ask-stop").hidden && !document.querySelector(".composer").hidden`, uiWait)
	p.announce(hostKiroA, approval("tc-t", "Fetch url", ""))
	p.until("two cards, one way out", `document.querySelectorAll("#asks .card").length === 2 && document.querySelectorAll(".ask-stop").length === 1`, uiWait)
	for _, width := range []int{320, 390} {
		p.viewport(width, 844)
		for _, issue := range p.layout(width) {
			t.Errorf("Kiro asks with the way out at %d: %s", width, issue)
		}
	}
	p.viewport(390, 844)

	p.click("stop the turn", ".conv-head .ask-stop", "")
	p.wantAction("kiro.conversation.interrupt", "id", hostKiroA)
	p.until("said", toastHas("已请求停止"), uiWait)
	p.noAction()

	// once nothing is asked the way out goes with the cards, and the composer is still there
	p.withdraw(hostKiroA, "tc-s")
	p.withdraw(hostKiroA, "tc-t")
	p.until("all gone", `document.querySelector(".conv-head .ask-stop").hidden && document.getElementById("asks").hidden && !document.querySelector(".composer").hidden`, uiWait)
	p.clean("stop while asking")
}

// The host tabs are a radio group: the arrow keys move the choice, and Home
// and End go to its ends. The list is built again, and the focus stays on
// the segment that is there now.
func TestPWAHostMenuTakesTheArrowKeys(t *testing.T) {
	p := pairedHostsPage(t)
	p.until("the tabs", `document.querySelectorAll("#list-hosts .host-segment").length === 7 && `+listHostOn("cursor"), uiWait)
	key := func(k string) {
		t.Helper()
		p.eval(`((e, k) => { e.dispatchEvent(new KeyboardEvent("keydown", { key: k, bubbles: true, cancelable: true })); return true; })(document.activeElement, ` + jsonString(k) + `)`)
	}
	focused := func(what, want string) {
		t.Helper()
		p.until(what, `document.activeElement.dataset.host === `+jsonString(want), uiWait)
	}
	p.eval(`(document.querySelector('#list-hosts input[value="cursor"]').focus(), true)`)
	for _, step := range []struct{ key, host string }{
		{"ArrowDown", "codex"}, {"ArrowDown", "kiro"}, {"ArrowDown", "dsh"}, {"ArrowDown", "antigravity"}, {"ArrowDown", "claude"}, {"ArrowDown", "active"}, {"ArrowDown", "cursor"},
		{"ArrowUp", "active"},
		{"Home", "active"}, {"End", "claude"},
	} {
		key(step.key)
		focused(step.key+" to "+step.host, step.host)
	}
	p.eval(`(document.querySelector('#list-hosts input[value="cursor"]').focus(), true)`)
	key("ArrowDown")
	p.until("Codex is the list, and the focus stays on its tab", listHostOn("codex")+` && document.activeElement.dataset.host === "codex" && document.querySelectorAll("#conv-list a.conv").length === 2`, uiWait)
	p.noAction()
	p.clean("host menu keys")
}

// TestPWAAskOriginLine: the cards of a conversation an agent started say
// which conversation started it, above them.
func TestPWAAskOriginLine(t *testing.T) {
	p := pairedHostsPage(t)
	p.grants([]capability.Action{capability.CodexInteractionRespond}, nil)
	ask := map[string]any{
		"tool_call_id": "ap-o", "kind": "permission", "tool": "MCP", "title": "MCP 确认", "detail": "search the docs",
		"options": []map[string]string{{"id": "accept", "name": "允许", "kind": "allow_once"}, {"id": "decline", "name": "拒绝", "kind": "reject_once"}},
	}
	p.lookRead("codex.conversation.read", func(string) map[string]any {
		return map[string]any{"asks": []any{ask}, "origin": map[string]any{"host": "cursor", "title": "fix the build"}}
	})
	p.open("#/codex/" + hostCodexA)
	p.until("origin line above the card", `(() => { const box = document.getElementById("asks"); const first = box && box.firstElementChild;
		return !!first && first.classList.contains("ask-origin") && first.textContent === "由 Cursor 对话「fix the build」发起" && !!box.querySelector('[data-ask="ap-o"]'); })()`, uiWait)
	p.screenshot(filepath.Join(screenshotDir(t), "codex-origin-390.png"), 390, 844)
	p.clean("origin line")
}

// TestPWAAskDelegated: a card the node handed to the agent conversation
// that started this one says so under its first line, from the read and
// from the event that tells it; a card that was not handed over does not.
func TestPWAAskDelegated(t *testing.T) {
	p := pairedHostsPage(t)
	p.grants([]capability.Action{capability.CodexInteractionRespond}, nil)
	ask := func(id string) map[string]any {
		return map[string]any{
			"tool_call_id": id, "kind": "permission", "tool": "MCP", "title": "MCP 确认", "detail": "search the docs",
			"options": []map[string]string{{"id": "accept", "name": "允许", "kind": "allow_once"}, {"id": "decline", "name": "拒绝", "kind": "reject_once"}},
		}
	}
	var both atomic.Bool
	p.lookRead("codex.conversation.read", func(string) map[string]any {
		grants := map[string]any{"ap-a": map[string]any{"delegable": true, "delegated": true}, "ap-b": map[string]any{"delegable": true}}
		if both.Load() {
			grants["ap-b"] = map[string]any{"delegable": true, "delegated": true}
		}
		return map[string]any{"asks": []any{ask("ap-a"), ask("ap-b")}, "origin": map[string]any{"host": "cursor", "title": "fix the build"}, "delegation": grants}
	})
	p.open("#/codex/" + hostCodexA)
	note := func(id string) string {
		return `((c) => !!c && c.children[0].classList.contains("card-head") && c.children[1].classList.contains("card-note") ? c.children[1].textContent : "")(document.querySelector('#asks [data-ask="` + id + `"]'))`
	}
	p.until("the handed card says so, the other does not", note("ap-a")+` === "已交给发起 agent" && !!document.querySelector('#asks [data-ask="ap-b"]') && `+note("ap-b")+` === ""`, uiWait)
	p.until("its buttons stay", `document.querySelectorAll('#asks [data-ask="ap-a"] .row .btn').length === 2`, uiWait)
	for _, issue := range p.layout(390) {
		t.Errorf("delegated card: %s", issue)
	}
	p.screenshot(filepath.Join(screenshotDir(t), "codex-delegated-390.png"), 390, 844)

	both.Store(true)
	p.emit(hostCodexA, map[string]any{"type": "codex", "card": "ap-b", "delegated": true})
	p.until("the event marks the other card", note("ap-b")+` === "已交给发起 agent" && `+note("ap-a")+` === "已交给发起 agent"`, uiWait)

	// folded, a card is its first line alone
	p.click("fold", `#asks [data-ask="ap-a"] .card-fold`, "")
	p.until("folded: the note is not shown", `((c) => c.hasAttribute("data-folded") && getComputedStyle(c.querySelector(".card-note")).display === "none")(document.querySelector('#asks [data-ask="ap-a"]'))`, uiWait)
	p.clean("delegated card")
}

// TestPWAAskDelegatedKeepsDraft: word that a question went to the agent
// conversation that started this one, coming while its answer is being
// typed, puts the note on the card and leaves what was typed, and the
// keyboard, where they are; a read that takes the word back takes the note.
func TestPWAAskDelegatedKeepsDraft(t *testing.T) {
	p := pairedHostsPage(t)
	p.grants([]capability.Action{capability.CodexInteractionRespond}, nil)
	var handed atomic.Bool
	p.lookRead("codex.conversation.read", func(string) map[string]any {
		return map[string]any{
			"asks":       []any{map[string]any{"tool_call_id": "ap-q", "kind": "question", "title": "which branch should it build?"}},
			"origin":     map[string]any{"host": "cursor", "title": "fix the build"},
			"delegation": map[string]any{"ap-q": map[string]any{"delegable": true, "delegated": handed.Load()}},
		}
	})
	p.open("#/codex/" + hostCodexA)
	const field = `#asks [data-ask="ap-q"] textarea.ask-answer`
	p.fill("draft", field, "the release branch")
	p.eval(`(document.querySelector('#asks [data-ask="ap-q"]').dataset.drawn = "once", true)`)
	kept := `((c) => !!c && c.dataset.drawn === "once" && c.querySelector("textarea.ask-answer").value === "the release branch" && document.activeElement === c.querySelector("textarea.ask-answer"))(document.querySelector('#asks [data-ask="ap-q"]'))`
	noted := `!!document.querySelector('#asks [data-ask="ap-q"] > .card-head + .card-note')`

	handed.Store(true)
	p.emit(hostCodexA, map[string]any{"type": "codex", "card": "ap-q", "delegated": true})
	p.until("the note comes", noted, uiWait)
	p.until("the draft and the focus stay", kept, uiWait)
	for _, issue := range p.layout(390) {
		t.Errorf("delegated question: %s", issue)
	}

	handed.Store(false)
	p.emit(hostCodexA, map[string]any{"type": "codex", "generating": true}) // the page reads again
	p.until("the note goes", "!"+noted, uiWait)
	p.until("the draft and the focus still stay", kept, uiWait)
	p.clean("delegated question")
}
