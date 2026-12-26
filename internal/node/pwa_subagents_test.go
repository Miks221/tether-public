//go:build uicheck

package node

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/Miks221/tether-public/internal/capability"
)

// TestPWASubagentVariants: the 工具 page switch 子 agent 可选全部变体 sits
// in the Cursor status card, follows cursor.subagents.set and
// policy.changed, and a missing grant shows the command.
func TestPWASubagentVariants(t *testing.T) {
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
	p.click("plugins tab", ".settings-tabs button", "插件")

	const (
		sw    = `document.getElementById("subagent-variants")`
		state = `(document.getElementById("subagent-variants-state")?.textContent || "")`
		hint  = `(document.getElementById("subagent-variants-hint")?.textContent || "")`
	)
	p.until("switch off, in built-in plugins", sw+`.closest("#tools-group-plugins #tools-builtin") && `+sw+`.getAttribute("aria-checked") === "false" && !`+sw+`.disabled && `+state+`.match(/^(?:$|\d+\/\d+ 个窗口已生效$)/) && `+hint+`.includes("Cursor 设置里已打开的模型") && `+hint+`.includes("更贵")`, uiWait)
	p.click("turn on", "#subagent-variants", "")
	p.until("switch on", sw+`.getAttribute("aria-checked") === "true" && `+state+`.match(/^(?:$|\d+\/\d+ 个窗口已生效$)/) && (document.getElementById("toast").textContent || "").includes("子代理可选全部变体")`, uiWait)
	if !n.subagentsOn() {
		t.Fatal("the node did not take the switch")
	}

	if _, err := n.subagentsSet(context.Background(), Caller{}, json.RawMessage(`{"on":false}`)); err != nil {
		t.Fatal(err)
	}
	p.until("a policy.changed turns it off", sw+`.getAttribute("aria-checked") === "false" && `+state+`.match(/^(?:$|\d+\/\d+ 个窗口已生效$)/)`, uiWait)
	if _, err := n.policySet(context.Background(), Caller{}, json.RawMessage(`{"auto_resume":true}`)); err != nil {
		t.Fatal(err)
	}
	p.until("auto-resume on leaves it off", `document.getElementById("auto-resume").getAttribute("aria-checked") === "true" && `+sw+`.getAttribute("aria-checked") === "false"`, uiWait)

	devs := n.rem.roster.List()
	if len(devs) != 1 {
		t.Fatalf("paired devices: %d", len(devs))
	}
	id := devs[0].ID
	if _, err := n.rem.roster.SetGrants(id, nil, []capability.Action{capability.CursorSubagentsSet}); err != nil {
		t.Fatal(err)
	}
	p.click("turn on without the grant", "#subagent-variants", "")
	p.until("grant line", `!document.getElementById("subagent-variants-grant").hidden && document.getElementById("subagent-variants-grant").textContent.includes("tether devices grant `+id+` cursor.subagents.set") && `+sw+`.getAttribute("aria-checked") === "false"`, uiWait)
	if n.subagentsOn() {
		t.Fatal("a refused tap turned the switch on")
	}
	p.clean("subagent-variants")
}
