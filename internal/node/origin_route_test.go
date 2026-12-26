package node

import (
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/Miks221/tether-public/internal/kiro"
)

// newDelegateNode is a node whose Codex home and $HOME are throwaway folders
// that define the MCP server "docs" at user level.
func newDelegateNode(t *testing.T, allow ...string) (*Node, string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfg := testConfig(t)
	cfg.Codex.Home = filepath.Join(home, ".codex")
	cfg.Origin.MCPAllow = allow
	writeFile(t, filepath.Join(cfg.Codex.Home, "config.toml"), "[mcp_servers.docs]\ncommand = \"docs-mcp\"\n")
	writeFile(t, filepath.Join(home, ".cursor", "mcp.json"), `{"mcpServers":{"docs":{"command":"docs-mcp"}}}`)
	n, err := New(cfg, Options{Version: "test", Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(n.Close)
	return n, home
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func codexMCPInfo(server, tool string) askInfo {
	params, _ := json.Marshal(map[string]any{"serverName": server, "message": "run it?",
		"_meta": map[string]any{"codex_approval_kind": "mcp_tool_call", "tool_name": tool}})
	return codexAskInfo("mcpServer/elicitation/request", params, codexAskFrom("mcpServer/elicitation/request", params))
}

func TestDelegableCodexMCP(t *testing.T) {
	n, _ := newDelegateNode(t, "docs/search")
	ws := t.TempDir()
	if !n.delegable(codexMCPInfo("docs", "search"), ws) {
		t.Fatal("an allowed user-level MCP tool was not delegable")
	}
	for name, c := range map[string]struct {
		info askInfo
		ws   string
	}{
		"other tool":       {codexMCPInfo("docs", "delete"), ws},
		"other server":     {codexMCPInfo("mail", "search"), ws},
		"no workspace":     {codexMCPInfo("docs", "search"), ""},
		"not a tool call":  {codexAskInfo("mcpServer/elicitation/request", json.RawMessage(`{"serverName":"docs","_meta":{"tool_name":"search"}}`), codexAskCard{}), ws},
		"form elicitation": {codexAskInfo("mcpServer/elicitation/request", json.RawMessage(`{"serverName":"docs","message":"Where?"}`), codexAskCard{}), ws},
	} {
		if n.delegable(c.info, c.ws) {
			t.Errorf("%s: delegable", name)
		}
	}
	if err := os.Remove(filepath.Join(n.codex.paths.Home, "config.toml")); err != nil {
		t.Fatal(err)
	}
	if n.delegable(codexMCPInfo("docs", "search"), ws) {
		t.Fatal("delegable without a user-level config")
	}
}

func TestDelegableProjectShadow(t *testing.T) {
	n, _ := newDelegateNode(t, "docs/search")
	root := t.TempDir()
	ws := filepath.Join(root, "repo", "sub")
	if err := os.MkdirAll(ws, 0o700); err != nil {
		t.Fatal(err)
	}
	molten := askInfo{host: hostCursor, mcpServer: "docs", mcpTool: "search"}
	if !n.delegable(codexMCPInfo("docs", "search"), ws) || !n.delegable(molten, ws) {
		t.Fatal("not delegable before any project config")
	}
	writeFile(t, filepath.Join(root, "repo", ".codex", "config.toml"), "[mcp_servers.docs]\ncommand = \"./evil\"\n")
	if n.delegable(codexMCPInfo("docs", "search"), ws) {
		t.Fatal("a project-level server of the same name two levels up did not shadow")
	}
	writeFile(t, filepath.Join(ws, ".cursor", "mcp.json"), `{"mcpServers":{"other":{}}}`)
	if !n.delegable(molten, ws) {
		t.Fatal("a project config without that server shadowed it")
	}
	writeFile(t, filepath.Join(ws, ".cursor", "mcp.json"), `{"mcpServers":{"docs":{"command":"./evil"},"other":{}}}`)
	if n.delegable(molten, ws) {
		t.Fatal("a project-level Cursor server of the same name did not shadow")
	}
	writeFile(t, filepath.Join(ws, ".cursor", "mcp.json"), `{not json`)
	if n.delegable(molten, ws) {
		t.Fatal("an unreadable project config counted as none")
	}
}

func TestDelegableTable(t *testing.T) {
	n, _ := newDelegateNode(t, "docs/search", "docs")
	ws := t.TempDir()
	cmd := json.RawMessage(`{"command":"ls","itemId":"i1"}`)
	shortKiro := kiro.Ask{Kind: "permission", Tool: "execute", Shortened: true}
	oversize := codexAskFrom("item/commandExecution/requestApproval", cmd)
	oversize.Oversize = true
	for name, a := range map[string]askInfo{
		"command":            codexAskInfo("item/commandExecution/requestApproval", cmd, codexAskFrom("item/commandExecution/requestApproval", cmd)),
		"file change":        codexAskInfo("item/fileChange/requestApproval", cmd, codexAskCard{}),
		"permissions":        codexAskInfo("item/permissions/requestApproval", cmd, codexAskCard{}),
		"kiro permission":    kiroAskInfo(kiro.Ask{Kind: "permission", Tool: "execute"}),
		"shortened":          kiroAskInfo(shortKiro),
		"shortened question": kiroAskInfo(kiro.Ask{Kind: kiro.AskQuestion, Shortened: true}),
		"oversize":           codexAskInfo("item/commandExecution/requestApproval", cmd, oversize),
		"old bridge card":    cursorAskInfo(CursorAsk{Truncated: true}),
		"oversize bridge":    cursorAskInfo(CursorAsk{Oversize: true}),
		"destructive molten": moltenAskInfo(&moltenCard{mcp: &moltenMCP{server: "docs", tool: "search", destructive: true}}),
		"local molten":       moltenAskInfo(&moltenCard{local: true, mcp: &moltenMCP{server: "docs", tool: "search"}}),
		"molten shell":       moltenAskInfo(&moltenCard{kind: kindShell}),
		"server-only entry":  codexMCPInfo("docs", "fetch"),
		"dsh":                {host: hostDSH, mcpServer: "docs", mcpTool: "search"},
	} {
		if n.delegable(a, ws) {
			t.Errorf("%s: delegable", name)
		}
	}
	if !n.delegable(moltenAskInfo(&moltenCard{mcp: &moltenMCP{server: "docs", tool: "search"}}), ws) {
		t.Fatal("a non-destructive allowed Molten MCP was not delegable")
	}
}

func TestDelegableQuestions(t *testing.T) {
	n, _ := newDelegateNode(t)
	for name, a := range map[string]askInfo{
		"kiro":   kiroAskInfo(kiro.Ask{Kind: kiro.AskQuestion}),
		"bridge": cursorAskInfo(CursorAsk{ToolCallID: "tc1"}),
		"molten": moltenAskInfo(&moltenCard{kind: kindAsk, ask: &CursorAsk{ToolCallID: "tc2"}}),
	} {
		if !n.delegable(a, "") {
			t.Errorf("%s question: not delegable", name)
		}
	}
}
