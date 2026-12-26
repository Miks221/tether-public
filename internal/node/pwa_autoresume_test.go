//go:build uicheck

package node

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/protocol"
)

// TestPWAAutoResume: the 工具 page switch follows policy.set and
// policy.changed, the question wait can be chosen, a missing grant shows
// the command, the attention cards for a stop, a put-back, a billing
// problem and the attempt limit say what a person can do, and an automatic
// action names its attempt.
func TestPWAAutoResume(t *testing.T) {
	exe := findBrowser(t)
	n, _ := startBridgeNodeLogs(t)
	n.SetCursor(&fakeCursor{running: true, pid: 4242})
	n.SetHistory(newUIHistory())
	srv := httptest.NewServer(n.rem)
	t.Cleanup(srv.Close)
	p := launchBrowser(t, exe).openPage(t)
	p.viewport(390, 844)
	p.navigate(srv.URL + "/")
	p.until("pairing page", `document.querySelector("#view h1")?.textContent === "配对这台设备"`, uiWait)
	res, err := call(t, n, "pair.issue", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	p.fill("code", "#code", res.(map[string]any)["code"].(string))
	p.click("pair", "#view button[type=submit]", "配对")
	p.until("list", `location.hash === "#/" && document.querySelector("#tabs a")`, uiWait)
	p.click("tools tab", "#tabs a", "设置")
	p.until("tools", `document.querySelector("#view h1")?.textContent === "设置"`, uiWait)
	p.click("computer tab", ".settings-tabs button", "电脑")

	const (
		sw    = `document.getElementById("auto-resume")`
		state = `(document.getElementById("auto-resume-state")?.textContent || "")`
		wait  = `document.querySelector('#question-wait input:checked')?.value`
	)
	p.until("switch off, questions never skipped", sw+`.getAttribute("aria-checked") === "false" && !`+sw+`.disabled && `+state+`.startsWith("近 24 小时续跑") && `+wait+` === "0"`, uiWait)
	p.click("turn on", "#auto-resume", "")
	p.until("switch on", sw+`.getAttribute("aria-checked") === "true" && `+state+`.startsWith("近 24 小时续跑") && (document.getElementById("toast").textContent || "").includes("已开启自动续跑")`, uiWait)
	p.click("5 minutes", "#question-wait label", "5 分钟")
	p.until("questions skipped after 5m", wait+` === "5m" && `+sw+`.getAttribute("aria-checked") === "true"`, uiWait)

	// how long a request handed to the originating agent waits for it
	fallback := `document.querySelector('#origin-fallback input:checked')?.value`
	p.until("the wait for the originating agent, at its default", `!document.getElementById("origin-fallback-row").hidden && `+fallback+` === "10m"`, uiWait)
	p.click("2 minutes", "#origin-fallback label", "2 分钟")
	p.until("2m chosen, the rest kept", fallback+` === "2m" && `+wait+` === "5m" && `+sw+`.getAttribute("aria-checked") === "true"`, uiWait)
	for deadline := time.Now().Add(uiWait); n.originFallback() != 2*time.Minute; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the node waits %s for an originating agent, want 2m", n.originFallback())
		}
	}
	if _, err := n.policySet(context.Background(), Caller{}, json.RawMessage(`{"origin_fallback":"45m"}`)); err != nil {
		t.Fatal(err)
	}
	p.until("a value set elsewhere becomes a choice", fallback+` === "45m" && [...document.querySelectorAll("#origin-fallback label")].some((l) => l.textContent.trim() === "45 分钟")`, uiWait)
	if issues := p.layout(390); len(issues) > 0 {
		t.Fatalf("settings layout with the origin wait: %s", strings.Join(issues, "; "))
	}
	p.screenshot(filepath.Join(screenshotDir(t), "origin-fallback-390.png"), 390, 844)

	if _, err := n.policySet(context.Background(), Caller{}, json.RawMessage(`{"auto_resume":false}`)); err != nil {
		t.Fatal(err)
	}
	p.until("a policy.changed turns it off", sw+`.getAttribute("aria-checked") === "false" && `+state+`.startsWith("近 24 小时续跑")`, uiWait)

	n.EmitData(protocol.EventConversation, "c-stop", map[string]any{"type": "interrupt", "action": "notify", "class": "stopped", "card_id": "stop:c-stop"})
	p.until("stopped card", `[...document.querySelectorAll("#attention .card")].some((c) => c.textContent.includes("对话中断") && [...c.querySelectorAll("button")].some((b) => b.textContent.trim() === "继续"))`, uiWait)
	n.EmitData(protocol.EventConversation, "c-back", map[string]any{"type": "interrupt", "action": "notify", "class": "stopped", "card_id": "stop:c-back", "reason": "put-back", "restore": "synthetic put back"})
	p.until("put-back has no 继续", `[...document.querySelectorAll("#attention .card")].some((c) => c.textContent.includes("消息已放回输入框") && ![...c.querySelectorAll("button")].some((b) => b.textContent.trim() === "继续"))`, uiWait)
	p.until("put-back draft is kept", `Object.values(JSON.parse(localStorage.getItem("tether.drafts.v1")||"{}")).some((n) => n["cursor/c-back"]?.text === "synthetic put back")`, uiWait)
	n.EmitData(protocol.EventConversation, "c-quota", map[string]any{"type": "interrupt", "action": "notify", "class": "quota", "card_id": "stop:c-quota", "reason": "account", "text": "synthetic unpaid invoice"})
	p.until("quota card has no 继续", `[...document.querySelectorAll("#attention .card.bad")].some((c) => c.textContent.includes("额度用完") && c.textContent.includes("synthetic unpaid invoice") && ![...c.querySelectorAll("button")].some((b) => b.textContent.trim() === "继续"))`, uiWait)
	n.EmitData(protocol.EventConversation, "c-bill", map[string]any{"type": "interrupt", "action": "notify", "class": "billing", "card_id": "bill-1", "text": "synthetic billing"})
	p.until("billing card offers 继续", `[...document.querySelectorAll("#attention .card.bad")].some((c) => c.textContent.includes("账单问题") && c.textContent.includes("synthetic billing") && [...c.querySelectorAll("button")].some((b) => b.textContent.trim() === "继续"))`, uiWait)
	n.EmitData(protocol.EventConversation, "c-limit", map[string]any{"type": "interrupt", "action": "notify", "class": "stopped", "card_id": "stop:c-limit", "reason": "auto-limit", "attempt": 3})
	p.until("limit card", `[...document.querySelectorAll("#attention .card")].some((c) => c.textContent.includes("自动续跑已达上限，已试 3 次") && [...c.querySelectorAll("button")].some((b) => b.textContent.trim() === "继续") && c.querySelector("button.card-close[aria-label='关闭']"))`, uiWait)
	// the limit card sits behind others in the deck; × still closes it when invoked
	p.eval(`document.querySelector('#attention .card[data-motion-key="stop:c-limit"] button.card-close')?.click()`)
	p.until("limit card gone", `!document.querySelector('#attention .card[data-motion-key="stop:c-limit"]')`, uiWait)
	// the same notice again (as subscribe would replay on entering the conversation) stays gone;
	// a different card on the same push proves the page still heard the event
	n.EmitData(protocol.EventConversation, "c-limit", map[string]any{"type": "interrupt", "action": "notify", "class": "stopped", "card_id": "stop:c-limit", "reason": "auto-limit", "attempt": 3})
	n.EmitData(protocol.EventConversation, "c-limit2", map[string]any{"type": "interrupt", "action": "notify", "class": "stopped", "card_id": "stop:c-limit2", "reason": "auto-limit", "attempt": 4})
	p.until("dismissed limit stays gone while a new one arrives", `document.querySelector('#attention .card[data-motion-key="stop:c-limit2"]') && !document.querySelector('#attention .card[data-motion-key="stop:c-limit"]')`, uiWait)
	p.eval(`(location.hash = "#/c/c-alpha", true)`)
	p.until("the open conversation", `location.hash === "#/c/c-alpha" && document.getElementById("msg")`, uiWait)
	n.EmitData(protocol.EventConversation, "c-alpha", map[string]any{"type": "interrupt", "action": "notify", "class": "stopped", "card_id": "stop:c-alpha", "reason": "put-back", "restore": "synthetic put back open"})
	p.until("the open composer has the draft", `document.getElementById("msg").value === "synthetic put back open" && [...document.querySelectorAll("#attention .card")].some((c) => c.textContent.includes("消息已放回输入框"))`, uiWait)
	p.eval(`(() => { const m = document.getElementById("msg"); m.value = ""; m.dispatchEvent(new Event("input")); return true; })()`)
	p.until("the owner cleared the box", `document.getElementById("msg").value === ""`, uiWait)
	p.eval(`(location.hash = "#/", true)`)
	p.until("left the conversation", `location.hash === "#/" && document.querySelector("#tabs a")`, uiWait)
	p.until("cleared draft is not kept", `!Object.values(JSON.parse(localStorage.getItem("tether.drafts.v1")||"{}")).some((n) => n["cursor/c-alpha"]?.text)`, uiWait)
	p.eval(`(location.hash = "#/c/c-alpha", true)`)
	p.until("back in the conversation", `location.hash === "#/c/c-alpha" && document.getElementById("msg")`, uiWait)
	time.Sleep(500 * time.Millisecond) // subscribe replays the put-back
	p.until("replay does not restore a deleted draft", `document.getElementById("msg").value === ""`, uiWait)
	p.eval(`(location.hash = "#/", true)`)
	p.until("list before reload", `location.hash === "#/" && document.querySelector("#tabs a")`, uiWait)
	p.call("Page.reload", map[string]any{})
	p.until("list after reload", `location.hash === "#/" && document.querySelector("#tabs a")`, 15*time.Second)
	p.until("online after reload", `document.getElementById("status")?.dataset.state === "online"`, 15*time.Second)
	p.eval(`(location.hash = "#/c/c-alpha", true)`)
	p.until("conversation after reload", `location.hash === "#/c/c-alpha" && document.getElementById("msg")`, uiWait)
	time.Sleep(500 * time.Millisecond)
	p.until("reload does not restore a deleted draft", `document.getElementById("msg").value === ""`, uiWait)
	n.EmitData(protocol.EventConversation, "c-alpha", map[string]any{"type": "interrupt", "action": "notify", "class": "stopped", "card_id": "stop:c-alpha-2", "reason": "put-back", "restore": "a later put back"})
	p.until("a later put-back fills the box", `document.getElementById("msg").value === "a later put back"`, uiWait)
	p.eval(`(location.hash = "#/tools/runtime", true)`)
	p.until("tools again", `document.querySelector("#view h1")?.textContent === "设置"`, uiWait)

	n.EmitData(protocol.EventConversation, "c-stop", map[string]any{"type": "interrupt", "action": "continue", "class": "stopped", "card_id": "stop:c-stop", "auto": true, "attempt": 2})
	p.until("an automatic 继续 takes its card and names the attempt", `!document.querySelector('#attention .card[data-motion-key="stop:c-stop"]') && !document.getElementById("toast").hidden && document.getElementById("toast").textContent.includes("对话中断：已自动发送「继续」（第 2 次）")`, uiWait)
	p.eval(`document.getElementById("toast").hidden = true`)
	n.EmitData(protocol.EventConversation, "c-stop", map[string]any{"type": "interrupt", "action": "continue", "class": "stopped", "card_id": "stop:c-stop", "auto": true, "attempt": 2})
	p.until("the same automatic attempt is not toasted again", `document.getElementById("toast").hidden`, uiWait)

	devs := n.rem.roster.List()
	if len(devs) != 1 {
		t.Fatalf("paired devices: %d", len(devs))
	}
	id := devs[0].ID
	if _, err := n.rem.roster.SetGrants(id, nil, []capability.Action{capability.PolicyGet, capability.PolicySet}); err != nil {
		t.Fatal(err)
	}
	p.click("turn on without the grant", "#auto-resume", "")
	p.until("grant line", `!document.getElementById("auto-resume-grant").hidden && document.getElementById("auto-resume-grant").textContent.includes("tether devices grant `+id+` policy.get policy.set") && `+sw+`.getAttribute("aria-checked") === "false"`, uiWait)
	p.clean("auto-resume")
}
