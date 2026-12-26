//go:build uicheck

package node

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/protocol"
)

// All host actions and directory responses are synthetic; only the signed
// PWA transport and browser interaction run here. No desktop app is contacted.
func TestPWACodexDirectoryLaunch(t *testing.T) {
	exe := findBrowser(t)
	n, _ := startBridgeNodeLogs(t, func(c *config.Node) {
		c.Codex.Disabled = true
		c.Codex.Home = t.TempDir()
		c.Codex.Executable = filepath.Join(t.TempDir(), "no-codex")
	})
	n.SetCursor(&fakeCursor{running: true, pid: 4242})
	n.SetHistory(newUIHistory())
	project := filepath.Join(t.TempDir(), "synthetic project 中文")
	type request struct {
		action string
		args   map[string]string
	}
	requests := make(chan request, 10)
	record := func(action string) Handler {
		return func(_ context.Context, _ Caller, raw json.RawMessage) (any, error) {
			var args map[string]string
			if err := json.Unmarshal(raw, &args); err != nil {
				return nil, err
			}
			requests <- request{action, args}
			return map[string]any{"done": true, "conversation": codexNew}, nil
		}
	}
	n.Handle("codex.open", record("codex.open"))
	n.Handle("codex.conversation.new", record("codex.conversation.new"))
	n.Handle("cursor.open", record("cursor.open"))
	n.Handle("conversation.new", record("conversation.new"))
	n.Handle("codex.conversations.list", func(context.Context, Caller, json.RawMessage) (any, error) {
		return []any{}, nil // an unregistered folder must still be selectable
	})
	var unsupported atomic.Bool
	n.Handle("fs.directories", func(_ context.Context, _ Caller, raw json.RawMessage) (any, error) {
		if unsupported.Load() {
			return nil, protocol.NewError(protocol.CodeUnsupported, "synthetic old node")
		}
		var args struct {
			Path string `json:"path"`
		}
		if err := json.Unmarshal(raw, &args); err != nil {
			return nil, err
		}
		if args.Path == project {
			return map[string]any{"path": project, "parent": "", "directories": []any{}}, nil
		}
		if args.Path != "" {
			return nil, protocol.NewError(protocol.CodeBadRequest, "unexpected synthetic directory")
		}
		return map[string]any{"path": "", "parent": nil, "directories": []map[string]string{{"name": "synthetic project 中文", "path": project}}}, nil
	})
	srv := httptest.NewServer(n.rem)
	t.Cleanup(srv.Close)
	p := launchBrowser(t, exe).openPage(t)
	p.viewport(390, 844)
	p.navigate(srv.URL + "/")
	p.until("pairing page", `document.getElementById("code") !== null`, uiWait)
	res, err := call(t, n, "pair.issue", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	p.fill("pair code", "#code", res.(map[string]any)["code"].(string))
	p.click("pair", "#view button[type=submit]", "配对")
	p.until("list", `document.querySelectorAll("#conv-list a.conv").length === 3`, uiWait)
	var stored v2Storage
	p.evalInto(`JSON.parse(localStorage.getItem("tether.v2"))`, &stored)
	device := stored.Device.ID
	grants := func(add, remove []capability.Action) {
		t.Helper()
		if _, err := n.rem.roster.SetGrants(device, add, remove); err != nil {
			t.Fatal(err)
		}
	}
	grants(nil, []capability.Action{capability.FSDirectories, capability.CodexConversationNew})
	toast := `document.getElementById("toast").textContent`
	noAction := func() {
		t.Helper()
		select {
		case r := <-requests:
			t.Fatalf("unexpected host action: %+v", r)
		default:
		}
	}
	wantAction := func(action, key, value string) {
		t.Helper()
		select {
		case r := <-requests:
			if r.action != action || r.args[key] != value {
				t.Fatalf("action: %+v; want %s %s=%q", r, action, key, value)
			}
			if action == "codex.open" && len(r.args) != 1 {
				t.Fatalf("open included a message: %+v", r)
			}
			if action == "codex.conversation.new" && (len(r.args) != 2 || r.args["prompt"] != uiPrompt) {
				t.Fatalf("new prompt: %+v", r)
			}
		default:
			t.Fatalf("no %s request", action)
		}
	}
	changeHost := func(selector, value string) {
		t.Helper()
		p.click("choose launch host", `.launch-host:has(`+selector+`) .host-segment:has(input[value="`+value+`"])`, "")
		p.until("launch host selected", `document.querySelector(`+jsonString(selector)+`).value === `+jsonString(value), uiWait)
	}
	browseNew := func() {
		t.Helper()
		p.click("workspaces", "#workspace-trigger", "")
		p.click("browse", ".workspace-browse", "选择其他文件夹…")
		p.until("directory dialog", `!!document.querySelector(".directory-dialog[open]")`, uiWait)
	}
	cancel := func() {
		t.Helper()
		p.click("cancel directory", ".directory-dialog .btn", "取消")
		p.until("directory closed", `!document.querySelector("dialog[open]")`, uiWait)
	}
	pick := func() {
		t.Helper()
		p.click("project directory", ".directory-item", "synthetic project 中文")
		p.until("inside project", `document.querySelector(".directory-path").textContent === `+jsonString(project), uiWait)
		p.click("select project", ".directory-dialog .primary", "选择此文件夹")
		p.until("directory selected", `!document.querySelector("dialog[open]")`, uiWait)
	}

	p.click("new tab", "#tabs a", "新对话")
	p.until("new form", `!!document.getElementById("new-host")`, uiWait)
	changeHost("#new-host", "codex")
	p.until("Codex workspaces", `document.getElementById("ws").dataset.loading === "false" && document.getElementById("workspace-trigger").textContent.includes("Codex")`, uiWait)
	p.fill("prompt", "#prompt", uiPrompt)
	p.click("new without path", ".new-chat-form button[type=submit]", "新开对话")
	p.until("path required", toast+`.includes("先选择 Codex 项目文件夹")`, uiWait)
	noAction()
	browseNew()
	p.until("directory authorization", `document.querySelector(".directory-dialog .form-error")?.textContent.includes("fs.directories 目录浏览权限")`, uiWait)
	p.until("cannot select denied directory", `document.querySelector(".directory-dialog .primary").disabled`, uiWait)
	cancel()
	grants([]capability.Action{capability.FSDirectories}, nil)
	unsupported.Store(true)
	browseNew()
	p.until("directory version hint", `document.querySelector(".directory-dialog .form-error")?.textContent.includes("请先升级这台电脑上的 tether")`, uiWait)
	cancel()
	unsupported.Store(false)
	browseNew()
	pick()
	p.until("new path", `document.getElementById("ws").value === `+jsonString(project), uiWait)
	p.click("new not granted", ".new-chat-form button[type=submit]", "新开对话")
	p.until("new authorization", toast+`.includes("codex.conversation.new 权限")`, uiWait)
	p.until("prompt retained", `document.getElementById("prompt").value === `+jsonString(uiPrompt), uiWait)
	noAction()
	grants([]capability.Action{capability.CodexConversationNew}, nil)
	browseNew()
	cancel()
	p.until("cancel keeps path and focus", `document.getElementById("ws").value === `+jsonString(project)+` && document.activeElement.id === "workspace-trigger"`, uiWait)
	for _, width := range []int{320, 768} {
		p.viewport(width, 844)
		for _, issue := range p.layout(width) {
			t.Errorf("Codex new at %d: %s", width, issue)
		}
	}
	p.click("new Codex", ".new-chat-form button[type=submit]", "新开对话")
	p.until("new Codex thread and first message", `location.hash === "#/codex/`+codexNew+`" && !!document.querySelector("#view .composer") && document.querySelector("#thread .bubble.user")?.textContent === `+jsonString(uiPrompt), uiWait)
	wantAction("codex.conversation.new", "workspace", project)
	p.until("launch form removed", `!document.querySelector(".new-chat-form, .launch-preview")`, uiWait)
	p.clean("Codex directory launch")
}
