//go:build uicheck

package node

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/capability"
)

// A new conversation can be asked of Kiro as well as of Cursor and Codex.
// The device has no such action until the computer grants it; the page says
// which command to run, and keeps what was typed.
func TestPWAKiroNewAndOpen(t *testing.T) {
	p := pairedHostsPage(t)
	const project = "/synthetic/kiro-site"
	calls := make(chan hostAction, 8)
	record := func(action string, answer map[string]any) {
		p.n.Handle(action, func(_ context.Context, _ Caller, raw json.RawMessage) (any, error) {
			var args map[string]any
			if err := json.Unmarshal(raw, &args); err != nil {
				return nil, err
			}
			calls <- hostAction{action, args}
			return answer, nil
		})
	}
	record("kiro.conversation.new", map[string]any{"conversation": hostKiroA})
	record("kiro.open", map[string]any{"opened": true})
	want := func(action string) hostAction {
		t.Helper()
		select {
		case a := <-calls:
			if a.action != action {
				t.Fatalf("request %+v; want %s", a, action)
			}
			return a
		case <-time.After(uiWait):
			t.Fatalf("no %s request reached the node", action)
			return hostAction{}
		}
	}
	none := func() {
		t.Helper()
		time.Sleep(300 * time.Millisecond)
		select {
		case a := <-calls:
			t.Fatalf("unexpected request: %+v", a)
		default:
		}
	}
	setHost := func(selector, host string) {
		t.Helper()
		p.eval(`((s) => { s.value = ` + jsonString(host) + `; s.dispatchEvent(new Event("change", { bubbles: true })); return true; })(document.querySelector(` + jsonString(selector) + `))`)
	}

	// the new conversation page offers Kiro, with the folders Kiro has worked in
	p.click("new tab", "#tabs a", "新对话")
	p.until("new form", `!!document.getElementById("new-host")`, uiWait)
	p.until("the hosts", `[...document.querySelectorAll("#new-host option")].map((o) => o.textContent).join(",") === "Cursor,Codex,Kiro,DSH,Antigravity,Claude Code"`, uiWait)
	setHost("#new-host", "kiro")
	p.until("Kiro's folders", `document.getElementById("ws").dataset.loading === "false" && document.getElementById("workspace-trigger").textContent.includes("Kiro") && [...document.getElementById("ws").options].some((o) => o.value === `+jsonString(project)+`)`, uiWait)
	p.fill("prompt", "#prompt", uiPrompt)
	p.click("new without a folder", ".new-chat-form button[type=submit]", "新开对话")
	p.until("a folder is asked for", toastHas("先选择 Kiro 项目文件夹"), uiWait)
	none()

	// choose Kiro's folder from its list
	p.click("folders", "#workspace-trigger", "")
	p.click("the folder", `.workspace-option[data-value=`+jsonString(project)+`]`, "")
	p.until("chosen", `document.getElementById("ws").value === `+jsonString(project), uiWait)

	// not granted: the page says what to run, and keeps the prompt. A refused request never reaches
	// the node's handler, so what the page sent is counted at the page.
	newAsked := p.asked("kiro.conversation.new")
	p.click("new, not granted", ".new-chat-form button[type=submit]", "新开对话")
	p.until("the grant to ask for", toastHas("tether devices grant "+p.device+" kiro.conversation.new"), uiWait)
	p.until("prompt kept", `document.getElementById("prompt").value === `+jsonString(uiPrompt), uiWait)
	if got := p.asked("kiro.conversation.new") - newAsked; got != 1 {
		t.Fatalf("the refused new conversation was asked %d times, want 1", got)
	}
	none()

	// granted: the node gets the folder and the first message, and the page goes to the new conversation
	p.grants([]capability.Action{capability.KiroConversationNew}, nil)
	p.click("new, granted", ".new-chat-form button[type=submit]", "新开对话")
	a := want("kiro.conversation.new")
	if a.args["workspace"] != project || a.args["prompt"] != uiPrompt {
		t.Fatalf("new conversation asked as %+v", a)
	}
	p.until("on the new Kiro conversation", `location.hash === "#/kiro/`+hostKiroA+`"`, uiWait)
	p.until("its messages", `document.querySelectorAll("#thread .bubble").length > 0`, uiWait)
	p.clean("kiro new")
}
