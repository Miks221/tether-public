//go:build uicheck

package node

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/cursor/db"
)

// Both components at the narrow phone width, using only synthetic data.
func TestPWAComponentScreenshots(t *testing.T) {
	p := pairedHostsPage(t)
	out := screenshotDir(t)
	newModelHosts(p, map[string]map[string]any{
		"codex.models": {hostCodexA: codexModelsAnswer("gpt-6-astra", "high")},
	})
	p.viewport(375, 667)
	p.navigate(p.url + "#/codex/" + hostCodexA)
	p.until("conversation", `!!document.getElementById("model-chip")`, uiWait)
	p.openModelChoice("model-chip")
	p.until("model motion settled", `document.getElementById("model-dialog").getAnimations().every(a => a.playState === "finished")`, uiWait)
	p.screenshot(filepath.Join(out, "model-375.png"), 375, 667)
	p.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": "dark"}}})
	p.until("dark model colours settled", `document.getAnimations().filter(a => a instanceof CSSTransition).every(a => a.playState === 'finished')`, uiWait)
	p.screenshot(filepath.Join(out, "model-375-dark.png"), 375, 667)
	p.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": "light"}}})
	p.click("close models", "#model-dialog button[aria-label]", "")
	p.until("models closed", noModelDialog, uiWait)
	w := newQuestionWindow(t, p.n)
	w.ask(planForm("tc-preview", true))
	p.navigate(p.url + "#/c/" + uiConv)
	p.until("question card", `!!document.querySelector(".cursor-ask")`, uiWait)
	p.until("question motion settled", `document.querySelector(".cursor-ask").getAnimations().every(a => a.playState === "finished")`, uiWait)
	p.screenshot(filepath.Join(out, "questions-375.png"), 375, 667)
	p.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": "dark"}}})
	p.until("dark question colours settled", `document.getAnimations().filter(a => a instanceof CSSTransition).every(a => a.playState === 'finished')`, uiWait)
	p.screenshot(filepath.Join(out, "questions-375-dark.png"), 375, 667)
	p.clean("component previews")
}

func TestPWAUIControlsAndMarkdown(t *testing.T) {
	p := pairedHostsPage(t)
	newModelHosts(p, map[string]map[string]any{"codex.models": {hostCodexA: codexModelsAnswer("gpt-6-astra", "high")}})
	out := screenshotDir(t)
	p.viewport(375, 667)
	p.navigate(p.url + "#/new")
	p.until("host segments", `document.querySelectorAll('.new-chat-target input[type=radio]').length === 5`, uiWait)
	p.click("choose Codex", `.new-chat-target .host-segment:has(input[value=codex])`, "")
	p.until("Codex selected", `document.querySelector('.new-chat-target .host-segment input[value=codex]').checked && document.getElementById('new-host').value === 'codex' && document.getElementById('ws').dataset.loading === 'false'`, uiWait)
	p.until("workspace sits under the host tabs", `document.getElementById('workspace-trigger').getBoundingClientRect().top - document.querySelector('.new-chat-target .launch-host').getBoundingClientRect().bottom >= 4`, uiWait)
	for _, issue := range p.layout(375) {
		t.Errorf("new conversation: %s", issue)
	}
	p.screenshot(filepath.Join(out, "new-375.png"), 375, 667)
	p.fill("focused prompt", "#prompt", "整理界面间距")
	// as in Cursor, focus only strengthens the surface's hairline (the 36% level in light): no ring on the surface or the field
	p.until("neutral prompt focus", `((s, f) => getComputedStyle(s).borderTopColor.includes("0.36") && getComputedStyle(s).outlineStyle === 'none' && getComputedStyle(f).outlineStyle === 'none')(document.querySelector('.new-prompt'), document.getElementById('prompt'))`, uiWait)
	p.screenshot(filepath.Join(out, "new-focused-375.png"), 375, 667)
	p.rig.mu.Lock()
	p.rig.history[hostCodexA] = []db.Bubble{
		{ID: "md", RowID: 1, Role: "assistant", Text: "## 方案\n\n**重点**和 *说明*，`code`。\n\n- 第一项\n- 第二项\n\n| 名称 | 状态 |\n| --- | --- |\n| 测试 | 通过 |\n\n```js\nconst n = 1 < 2;\n```\n\n[文档](https://example.com) [IdleBlockersTest.java](file:///Users/x/project/app/src/test/java/IdleBlockersTest.java) [本地](/tmp/x.go) [家](~/src/a.go) [盘](C:\\proj\\a.go) [盘斜](C:/proj/a.go) [协议](//example.com/x.go) [危险](javascript:alert%281%29) ![图片](https://example.com/pixel.png) <img src=x onerror=alert(1)>\n\n[9.3 角色列表](aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa)"},
		{ID: "context", RowID: 2, Role: "user", Text: "synthetic prompt", Context: "synthetic context\nsecond line\nthird line"},
	}
	p.rig.mu.Unlock()
	p.open("#/codex/" + hostCodexA)
	p.until("Markdown blocks and inline text", `!!document.querySelector('#thread .markdown h2') && document.querySelectorAll('#thread .markdown li').length === 2 && !!document.querySelector('#thread .markdown strong') && !!document.querySelector('#thread .markdown em') && !!document.querySelector('#thread .markdown table') && document.querySelector('#thread .markdown pre code').textContent === 'const n = 1 < 2;'`, uiWait)
	var tableCSS struct {
		OverflowX, WordBreak string
	}
	p.evalInto(`(() => {
	  const wrap = document.querySelector("#thread .markdown-table");
	  const td = wrap.querySelector("td");
	  return { overflowX: getComputedStyle(wrap).overflowX, wordBreak: getComputedStyle(td).wordBreak };
	})()`, &tableCSS)
	if tableCSS.OverflowX != "auto" {
		t.Errorf("markdown table overflow-x %q, want auto", tableCSS.OverflowX)
	}
	if tableCSS.WordBreak != "keep-all" {
		t.Errorf("markdown td word-break %q, want keep-all", tableCSS.WordBreak)
	}
	p.until("only safe links and literal HTML", `document.querySelectorAll('#thread .markdown a').length === 1 && document.querySelector('#thread .markdown a').rel.includes('noopener') && document.querySelectorAll('#thread .markdown .md-file').length === 5 && [...document.querySelectorAll('#thread .markdown .md-file')].every((e) => e.tagName === "SPAN" && !e.closest("a")) && document.querySelector('#thread .markdown .md-file').title === "/Users/x/project/app/src/test/java/IdleBlockersTest.java" && !document.querySelector('#thread :is(img,script,iframe,style)') && document.querySelector('#thread .markdown').textContent.includes('<img src=x onerror=alert(1)>') && document.querySelector('#thread .markdown').textContent.includes('[危险](javascript:alert%281%29)') && document.querySelector('#thread .markdown').textContent.includes('[协议](//example.com/x.go)')`, uiWait)
	p.until("a cited agent is a link in the same blue", `(() => { const b = document.querySelector('#thread button.agent-cite'); const a = document.querySelector('#thread .markdown a'); return !!b && b.dataset.agent === 'aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa' && b.textContent === '9.3 角色列表' && getComputedStyle(b).color === getComputedStyle(a).color; })()`, uiWait)
	citeRoot := t.TempDir()
	citeID := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	citeDir := filepath.Join(citeRoot, "desk", "agent-transcripts", citeID)
	if err := os.MkdirAll(citeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	citeBody := "{\"role\":\"user\",\"message\":{\"content\":[{\"type\":\"text\",\"text\":\"<timestamp>Tuesday 4:13 PM</timestamp>\\n<user_query>列出角色\\n\\n- 只读\\n- 按实现</user_query>\"}]}}\n" +
		"{\"role\":\"assistant\",\"message\":{\"content\":[{\"type\":\"text\",\"text\":\"## 结论\\n\\n**列表在这里**，见 `internal/queue`。\\n\\n- 一\\n- 二\"},{\"type\":\"tool_use\",\"name\":\"Shell\",\"input\":{\"command\":\"go test ./internal/node\"}}]}}\n"
	if err := os.WriteFile(filepath.Join(citeDir, citeID+".jsonl"), []byte(citeBody), 0o644); err != nil {
		t.Fatal(err)
	}
	p.n.SetTranscriptRoot(citeRoot)
	p.eval(`(document.querySelector('#thread button.agent-cite').scrollIntoView({block:'center'}), true)`)
	p.click("open the cited agent", "#thread button.agent-cite", "9.3 角色列表")
	p.until("the citation opens a card of its text", `(() => { const d = document.querySelector('.agent-cite-dialog[open]'); return !!d && d.textContent.includes('列出角色') && d.textContent.includes('列表在这里') && !d.textContent.includes('go test'); })()`, uiWait)
	// drawn as the thread is: the request a user bubble with its time folded under it and no tags, the reply markdown
	p.until("the cited agent reads like a thread", `(() => {
	  const d = document.querySelector('.agent-cite-dialog[open]');
	  const user = d.querySelector('.cite-body > .thread > .bubble.user'), reply = d.querySelector('.cite-body > .thread > .bubble.assistant.markdown');
	  return !!user && !!reply && user.textContent.includes('列出角色') && !d.textContent.includes('<user_query>') && !d.textContent.includes('<timestamp>')
	    && user.querySelector('details.prompt-context') && reply.querySelector('h2, h3, h4') && reply.querySelector('strong') && reply.querySelectorAll('li').length === 2 && reply.querySelector('code')
	    && !d.querySelector('.cite-role');
	})()`, uiWait)
	p.screenshot(filepath.Join(out, "cite-375.png"), 375, 667)
	p.click("close the citation", ".agent-cite-dialog .btn", "关闭")
	p.until("the citation card is gone", `!document.querySelector('.agent-cite-dialog[open]')`, uiWait)
	var parseMillis float64
	p.evalInto(`(async () => { const { markdown } = await import('/app/markdown.js'); const start = performance.now(); for (const s of ['['.repeat(199999), '[x]('.repeat(40000)]) { const nodes = markdown(s); if (nodes.map(n => n.textContent).join('') !== s) throw new Error('malformed Markdown lost text'); } return performance.now() - start; })()`, &parseMillis)
	if parseMillis > 1000 {
		t.Errorf("malformed Markdown blocked rendering for %.0f ms", parseMillis)
	}
	p.eval(`(async () => { const { markdown } = await import('/app/markdown.js'); for (const [cols, rows] of [[1000,5000], [32,100], [1000,2]]) { const s = 'x|'.repeat(cols) + '\n' + '---|'.repeat(cols) + '\n' + 'x|\n'.repeat(rows); const nodes = markdown(s); if (nodes.length !== 1 || nodes[0].tagName !== 'P' || nodes[0].textContent !== s) throw new Error('oversized table must remain literal text'); } const wrap = (s) => { const d = document.createElement("div"); d.append(...markdown(s)); return d; }; const d = wrap("[IdleBlockersTest.java](file:///Users/x/a%20b.java) [n](/tmp/a.go) [h](~/a.go) [w](C:\\\\a.go) [w2](C:/a.go) [web](https://example.com) [js](javascript:alert(1)) [proto](//example.com/x.go) ![p](/tmp/x.png) [rel](src/a.go)"); if (d.querySelectorAll("a").length !== 1) throw new Error("web link count"); if (d.querySelectorAll(".md-file").length !== 5) throw new Error("file links"); if ([...d.querySelectorAll(".md-file")].some((e) => e.tagName !== "SPAN" || e.closest("a"))) throw new Error("file link navigates"); if (d.querySelector(".md-file").getAttribute("title") !== "/Users/x/a b.java") throw new Error("file title"); if (!d.querySelector(".md-image")) throw new Error("picture card"); if (!d.textContent.includes("[js](javascript:alert(1))") || !d.textContent.includes("[rel](src/a.go)") || !d.textContent.includes("[proto](//example.com/x.go)")) throw new Error("unknown schemes stay text"); const long = wrap("[" + "abcdefghij/".repeat(40) + "z.go](file:///tmp/z.go)"); long.style.width = "320px"; long.style.position = "absolute"; long.style.left = "0"; long.className = "bubble assistant markdown"; document.body.append(long); const overflow = long.scrollWidth > long.clientWidth + 1; long.remove(); if (overflow) throw new Error("md-file overflow at 320px"); return true; })()`)
	p.eval(`(document.documentElement.dataset.motion = 'full', true)`)
	p.click("expand context", ".prompt-context summary", "")
	p.until("expanded after animation", `((d) => d.open && !d.dataset.animating)(document.querySelector('.prompt-context'))`, uiWait)
	p.click("collapse context", ".prompt-context summary", "")
	p.until("collapsed after animation", `((d) => !d.open && !d.dataset.animating)(document.querySelector('.prompt-context'))`, uiWait)
	p.eval(`(document.documentElement.dataset.motion = 'reduce', true)`)
	p.click("expand without motion", ".prompt-context summary", "")
	p.until("reduced motion opens immediately", `((d) => d.open && !d.dataset.animating && !d.getAnimations().length)(document.querySelector('.prompt-context'))`, uiWait)
	p.screenshot(filepath.Join(out, "markdown-375.png"), 375, 667)
	p.rig.mu.Lock()
	p.rig.history[hostCodexA] = []db.Bubble{
		{ID: "visual-user", RowID: 1, Role: "user", Text: "把设置页的布局再整理一下，手机上也要好用。"},
		{ID: "visual-assistant", RowID: 2, Role: "assistant", Text: "已经调整好了。\n\n### 这次改动\n\n- 常用设置放到前面\n- 相关选项归在同一组\n- 小屏幕保持 **44px** 点击区域\n\n```css\n.settings {\n  gap: var(--space-3);\n}\n```\n\n在窄屏和桌面都检查过，布局正常。"},
	}
	p.rig.mu.Unlock()
	p.navigate(p.url + "?ui-visual=1#/codex/" + hostCodexA)
	p.until("conversation visual", `document.querySelector('#thread .markdown')?.textContent.includes('布局正常')`, uiWait)
	p.screenshot(filepath.Join(out, "conversation-375.png"), 375, 667)
	p.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": "dark"}}})
	p.until("dark conversation settled", `document.getAnimations().filter(a => a instanceof CSSTransition).every(a => a.playState === 'finished')`, uiWait)
	p.screenshot(filepath.Join(out, "conversation-375-dark.png"), 375, 667)
	p.viewport(1024, 768)
	p.screenshot(filepath.Join(out, "conversation-desktop-dark.png"), 1024, 768)
	p.clean("controls and Markdown")
}

func TestPWAHostSegmentsAndWindowsPaths(t *testing.T) {
	p := pairedHostsPage(t)
	p.viewport(375, 667)
	p.navigate(p.url + "#/new")
	p.until("new form uses host segments", `document.querySelectorAll('.new-chat-target .host-segment').length === 5 && [...document.querySelectorAll('select')].every(s => !s.getClientRects().length)`, uiWait)
	p.click("select Kiro", `.new-chat-target .host-segment:has(input[value=kiro])`, "")
	p.until("Kiro selected", `document.querySelector('.new-chat-target .host-segment input[value=kiro]').checked && document.getElementById('new-host').value === 'kiro'`, uiWait)
	p.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": "dark"}}})
	p.rig.mu.Lock()
	p.rig.lists["kiro"][0].Workspace = `c:\synthetic\project`
	p.rig.mu.Unlock()
	p.eval(`(location.hash = '#/', true)`)
	p.pickHost("kiro")
	p.until("uppercase drive is display only", `((h) => h && h.querySelector('.workspace-parent').textContent.startsWith('C: /') && h.querySelector('button').title === 'C:\\synthetic\\project')(document.querySelector('.workspace-group[data-workspace="c:\\\\synthetic\\\\project"]'))`, uiWait)
	p.click("fold Windows workspace", `.workspace-group[data-workspace="c:\\synthetic\\project"] button`, "")
	p.until("original workspace identity still folds", `document.querySelector('.workspace-group').dataset.workspace === 'c:\\synthetic\\project' && document.querySelector('.workspace-group button').getAttribute('aria-expanded') === 'false' && document.querySelector('.workspace-group + li').hidden`, uiWait)
	p.screenshot(filepath.Join(screenshotDir(t), "windows-workspace-375-dark.png"), 375, 667)
	p.clean("custom hosts and display paths")
}

// Exercise shared surfaces with synthetic folders, retaining a draft throughout.
func TestPWACursorSurfaces(t *testing.T) {
	p := pairedHostsPage(t)
	out := screenshotDir(t)
	p.grants([]capability.Action{capability.FSDirectories}, nil)
	p.n.Handle("fs.directories", func(context.Context, Caller, json.RawMessage) (any, error) {
		return map[string]any{"path": "/synthetic/projects", "parent": nil, "directories": []map[string]string{{"name": "tether", "path": "/synthetic/projects/tether"}, {"name": "notes", "path": "/synthetic/projects/notes"}}}, nil
	})
	for _, scheme := range []string{"light", "dark"} {
		p.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": scheme}}})
		p.viewport(375, 667)
		p.navigate(p.url + "?surfaces=" + scheme + "#/new")
		p.until("new form ready", `document.getElementById('ws')?.dataset.loading === 'false'`, uiWait)
		p.fill("draft", "#prompt", "整理项目的设置页面")
		p.screenshot(filepath.Join(out, "new-375-"+scheme+".png"), 375, 667)
		p.click("workspaces", "#workspace-trigger", "")
		p.until("workspace options", `document.querySelectorAll('.workspace-option').length > 0`, uiWait)
		p.screenshot(filepath.Join(out, "workspace-375-"+scheme+".png"), 375, 667)
		p.click("browse", ".workspace-browse", "")
		p.until("directories", `document.querySelectorAll('.directory-item').length === 2`, uiWait)
		p.screenshot(filepath.Join(out, "directory-375-"+scheme+".png"), 375, 667)
		p.click("cancel folder", ".directory-dialog button", "取消")
		p.until("draft retained", `!document.querySelector('dialog[open]') && document.getElementById('prompt').value === '整理项目的设置页面'`, uiWait)
		p.eval(`(location.hash = '#/', true)`)
		p.until("list ready", `document.querySelectorAll('#list-hosts .host-segment').length === 6`, uiWait)
		p.screenshot(filepath.Join(out, "host-tabs-375-"+scheme+".png"), 375, 667)
		for _, issue := range p.layout(375) {
			t.Errorf("%s surfaces: %s", scheme, issue)
		}
	}
	p.clean("Cursor surfaces")
}

func TestPWAModelChipColdStartAndReconnect(t *testing.T) {
	p := pairedHostsPage(t)
	var newer, front atomic.Bool
	var targeted atomic.Int32
	p.n.Handle("codex.models", func(context.Context, Caller, json.RawMessage) (any, error) {
		if newer.Load() {
			return codexModelsAnswer("gpt-6-mini", "low"), nil
		}
		return codexModelsAnswer("gpt-6-astra", "high"), nil
	})
	p.n.Handle("cursor.models", func(_ context.Context, _ Caller, raw json.RawMessage) (any, error) {
		var a struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, err
		}
		if a.ID != "" {
			targeted.Add(1)
		}
		if a.ID == uiConv || front.Load() {
			return cursorModelsAnswer(uiConv), nil
		}
		return cursorModelsAnswer("synthetic-other-conversation"), nil
	})
	p.call("Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": `window.WebSocket = class extends WebSocket { constructor(...args) { super(...args); window.__uiSocket = this; } };`})
	p.navigate(p.url + "?ui-cold=1#/codex/" + hostCodexA)
	p.until("fresh document opened its socket", `!!window.__uiSocket`, uiWait)
	p.until("cold start reads current model", chipIs("model-chip", "GPT-6 Astra · 高", false), uiWait)
	newer.Store(true)
	p.eval(`(window.__uiSocket.close(), true)`)
	p.until("reconnect reads updated model", chipIs("model-chip", "GPT-6 Mini · 低", false), uiWait)
	p.navigate(p.url + "?ui-cold=2#/c/" + uiConv)
	p.until("passive Cursor read", `window.__tetherActions.includes('cursor.models')`, uiWait)
	p.until("another conversation is not shown as current", chipIs("model-chip", "默认", false), uiWait)
	if targeted.Load() != 0 {
		t.Fatal("background Cursor read named a conversation and could move desktop focus")
	}
	p.openModelChoice("model-chip")
	p.until("manual choice reads this conversation", chipIs("model-chip", "Synthetic Sonnet", false), uiWait)
	if targeted.Load() != 1 {
		t.Fatal("manual model picker did not read the requested conversation")
	}
	p.click("close", "#model-dialog button[aria-label]", "")
	p.until("closed", noModelDialog, uiWait)
	front.Store(true)
	p.navigate(p.url + "?ui-cold=3#/c/" + uiConv)
	p.until("front conversation model is shown automatically", chipIs("model-chip", "Synthetic Sonnet", false), uiWait)
	if targeted.Load() != 1 {
		t.Fatal("front conversation display changed desktop focus")
	}
	p.clean("model cold start and reconnect")
}

func TestPWAOpenPickerRecoversAfterConnection(t *testing.T) {
	p := pairedHostsPage(t)
	newModelHosts(p, map[string]map[string]any{"codex.models": {"": codexModelsAnswer("", "")}})
	p.viewport(375, 667)
	p.call("Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": `window.WebSocket = class extends WebSocket { constructor(...args) { super(...args); window.__uiSocket = this; } };`})
	p.navigate(p.url + "?ui-recovery=1#/new")
	p.until("online", `document.getElementById('status').dataset.state === 'online'`, uiWait)
	p.call("Network.enable", nil)
	p.call("Network.emulateNetworkConditions", map[string]any{"offline": true, "latency": 0, "downloadThroughput": -1, "uploadThroughput": -1})
	p.eval(`(window.__uiSocket.close(), true)`)
	p.until("offline", `document.getElementById('status').dataset.state !== 'online'`, uiWait)
	p.click("Codex while offline", `.new-chat-target .host-segment:has(input[value=codex])`, "")
	p.until("connection status only in header", `document.getElementById('workspace-hint').textContent === ''`, uiWait)
	p.fill("keep draft", "#prompt", "synthetic draft survives reconnect")
	p.click("open waiting picker", "#new-model-chip", "")
	p.until("waiting for connection", `document.querySelector('.model-load-state').textContent.includes('连上后会自动读取模型') && !document.querySelector('.model-load-state').classList.contains('form-error')`, uiWait)
	p.until("one header row", `(() => { const a = document.querySelector('.brand').getBoundingClientRect(), b = document.getElementById('status').getBoundingClientRect(); return b.left - a.right >= 8 && Math.abs((a.top+a.bottom-b.top-b.bottom)/2) < 2 && document.querySelector('.bar').getBoundingClientRect().height <= 60; })()`, uiWait)
	p.call("Network.emulateNetworkConditions", map[string]any{"offline": false, "latency": 0, "downloadThroughput": -1, "uploadThroughput": -1})
	p.until("open dialog recovers", `document.querySelectorAll('#model-dialog .model-option').length >= 3 && document.querySelector('.model-load-state').hidden`, uiWait)
	p.click("close recovered picker", "#model-dialog button[aria-label]", "")
	p.until("workspace recovers without losing draft", noModelDialog+` && document.getElementById('ws').options.length > 2 && document.getElementById('ws').dataset.loading === 'false' && document.getElementById('prompt').value === 'synthetic draft survives reconnect' && document.getElementById('new-host').value === 'codex'`, uiWait)
	p.until("title has space", `document.querySelector('.new-chat-target').getBoundingClientRect().top - document.querySelector('.new-chat-form > h1').getBoundingClientRect().bottom >= 16`, uiWait)
	p.grants([]capability.Action{capability.FSDirectories}, nil)
	p.n.Handle("fs.directories", func(context.Context, Caller, json.RawMessage) (any, error) {
		return map[string]any{"path": "/synthetic/selected", "parent": nil, "directories": []any{}}, nil
	})
	p.click("open workspace picker", "#workspace-trigger", "")
	p.click("browse folders", ".workspace-browse", "选择其他文件夹…")
	p.until("folder ready", `document.querySelector('.directory-path')?.textContent === '/synthetic/selected' && !document.querySelector('.directory-dialog .primary').disabled`, uiWait)
	p.eval(`(window.__uiSocket.close(), true)`)
	p.until("folder picker disconnected", `document.getElementById('status').dataset.state !== 'online'`, uiWait)
	p.until("folder picker reconnected", `document.getElementById('status').dataset.state === 'online' && document.getElementById('ws').dataset.loading === 'false'`, uiWait)
	p.click("choose after reconnect", ".directory-dialog .primary", "选择此文件夹")
	p.until("folder choice survives refresh", `!document.querySelector('dialog[open]') && document.getElementById('ws').value === '/synthetic/selected' && document.getElementById('prompt').value === 'synthetic draft survives reconnect'`, uiWait)
	p.grants(nil, []capability.Action{capability.CodexModels})
	p.eval(`(window.__uiSocket.close(), true)`)
	p.until("clear cached models on disconnect", `document.getElementById('status').dataset.state !== 'online'`, uiWait)
	p.until("new connection", `document.getElementById('status').dataset.state === 'online'`, uiWait)
	p.click("request ungranted models", "#new-model-chip", "")
	p.until("refused chip hidden", `document.getElementById('new-model-chip').hidden && !document.querySelector('dialog[open]')`, uiWait)
	p.grants([]capability.Action{capability.CodexModels}, nil)
	p.eval(`(window.__uiSocket.close(), true)`)
	p.until("reconnecting after grant", `document.getElementById('status').dataset.state !== 'online'`, uiWait)
	p.until("new form chip recovers after grant", `document.getElementById('status').dataset.state === 'online' && !document.getElementById('new-model-chip').hidden`, uiWait)
	for _, issue := range p.layout(375) {
		t.Error(issue)
	}
	p.clean("picker and new form recover")
}

func TestPWAWorkspaceGroupsFold(t *testing.T) {
	p := pairedHostsPage(t)
	p.rig.mu.Lock()
	p.rig.lists["codex"] = manyConversations("codex", 8)
	p.rig.lists["kiro"] = manyConversations("kiro", 8)
	p.rig.mu.Unlock()
	p.pickHost("codex")
	p.until("workspace groups ready", `document.querySelectorAll('.workspace-toggle').length === 4`, uiWait)
	const first = `.workspace-group[data-workspace='/synthetic/project-0'] .workspace-toggle`
	const collapsed = `document.querySelector('.workspace-toggle').getAttribute('aria-expanded') === 'false' && document.querySelectorAll('#conv-list > li[data-conversation][hidden]').length === 2`
	p.click("fold first workspace", first, "")
	p.until("only first group hidden", collapsed, uiWait)
	p.click("refresh folded list", ".refresh-list", "")
	p.until("refresh finished", `document.querySelector('.refresh-list').dataset.state === 'success'`, uiWait)
	p.until("fold survives refresh", collapsed, uiWait)
	p.navigate(p.url + "?fold-reload=1#/")
	p.until("reloaded list connected", `document.readyState === 'complete' && document.getElementById('status').dataset.state === 'online'`, uiWait)
	p.until("fold survives reload", collapsed, uiWait)
	p.eval(`(document.querySelector('.workspace-toggle').focus(), true)`)
	p.until("workspace button focused", `document.activeElement.matches('.workspace-toggle')`, uiWait)
	for _, key := range []string{"Enter", " "} {
		code, keyText, vk := "Enter", "\r", 13
		if key == " " {
			code, keyText, vk = "Space", " ", 32
		}
		p.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": key, "code": code, "windowsVirtualKeyCode": vk, "text": keyText})
		p.call("Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": key, "code": code, "windowsVirtualKeyCode": vk})
		if key == "Enter" {
			p.until("Enter opens workspace", `document.querySelectorAll('#conv-list > li[data-conversation][hidden]').length === 0`, uiWait)
		} else {
			p.until("Space folds workspace", collapsed, uiWait)
		}
	}
	p.pickHost("kiro")
	p.until("other host stays expanded", `document.querySelectorAll('#conv-list a.conv').length === 8 && document.querySelectorAll('#conv-list > li[data-conversation][hidden]').length === 0`, uiWait)
	p.pickHost("codex")
	p.until("original host keeps fold", collapsed, uiWait)
	p.viewport(375, 667)
	p.screenshot(filepath.Join(screenshotDir(t), "workspace-folded-375.png"), 375, 667)
	p.rig.mu.Lock()
	list := p.rig.lists["codex"]
	list[0], list[1] = list[1], list[0]
	p.rig.mu.Unlock()
	p.eval(`(document.querySelector('.workspace-group[data-workspace="/synthetic/project-1"] button').focus(), document.querySelector('.refresh-list').click(), true)`)
	p.until("reordered workspace retains keyboard focus", `document.querySelector('.workspace-group').dataset.workspace === '/synthetic/project-1' && document.activeElement === document.querySelector('.workspace-group button')`, uiWait)
	p.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Enter", "code": "Enter", "windowsVirtualKeyCode": 13, "text": "\r"})
	p.call("Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": "Enter", "code": "Enter", "windowsVirtualKeyCode": 13})
	p.until("reordered heading still folds from keyboard", `document.querySelectorAll('#conv-list > li[data-conversation][hidden]').length === 4`, uiWait)
	p.clean("workspace folds")
}
