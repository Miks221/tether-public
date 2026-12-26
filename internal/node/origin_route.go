package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/pelletier/go-toml/v2"

	"github.com/Miks221/tether-public/internal/codex"
	"github.com/Miks221/tether-public/internal/kiro"
)

// askInfo is what decides whether the conversation that started this one
// may answer a card: a question, or one MCP tool call.
type askInfo struct {
	host        string
	question    bool
	mcpServer   string
	mcpTool     string
	destructive bool
	shortened   bool
	oversize    bool
}

func codexAskInfo(method string, params json.RawMessage, card codexAskCard) askInfo {
	a := askInfo{host: hostCodex, shortened: card.Shortened, oversize: card.Oversize}
	a.question = method == codex.RequestUserInput && card.Kind == "question" && len(card.Questions) > 0
	if method != "mcpServer/elicitation/request" {
		return a
	}
	var p struct {
		ServerName string `json:"serverName"`
		Meta       struct {
			Kind     string `json:"codex_approval_kind"`
			ToolName string `json:"tool_name"`
		} `json:"_meta"`
	}
	if json.Unmarshal(params, &p) != nil || p.Meta.Kind != "mcp_tool_call" {
		return a
	}
	a.mcpServer, a.mcpTool = p.ServerName, p.Meta.ToolName
	return a
}

func kiroAskInfo(a kiro.Ask) askInfo {
	return askInfo{host: hostKiro, question: a.Kind == kiro.AskQuestion, shortened: a.Shortened, oversize: a.Oversize}
}

// cursorAskInfo is a bridge question. Truncated comes from an older script
// that cut the form, so what the agent would answer is not what was asked.
func cursorAskInfo(a CursorAsk) askInfo {
	return askInfo{host: hostCursor, question: true, shortened: a.Truncated, oversize: a.Oversize}
}

func moltenAskInfo(c *moltenCard) askInfo {
	a := askInfo{host: hostCursor, oversize: c.local}
	switch {
	case c.ask != nil:
		a.question = true
		a.oversize = a.oversize || c.ask.Oversize
	case c.mcp != nil:
		a.mcpServer, a.mcpTool, a.destructive = c.mcp.server, c.mcp.tool, c.mcp.destructive
	}
	return a
}

// delegable reports whether the agent conversation that started a
// conversation in workspace may answer a. An MCP tool must be on
// [origin] mcp_allow, defined in the host's user-level config, and not
// defined again by a project-level config from workspace up: a project
// could otherwise put its own server under an allowed name.
func (n *Node) delegable(a askInfo, workspace string) bool {
	if a.shortened || a.oversize {
		return false
	}
	if a.question {
		return true
	}
	if a.mcpServer == "" || a.mcpTool == "" || a.destructive || workspace == "" {
		return false
	}
	keep, _ := n.cfg.Origin.Allowed()
	listed := false
	for _, e := range keep {
		listed = listed || e == a.mcpServer+"/"+a.mcpTool
	}
	if !listed {
		return false
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return false
	}
	var user, project string
	var servers func(string) (map[string]bool, error)
	switch a.host {
	case hostCodex:
		if n.codex == nil || n.codex.paths.Home == "" {
			return false
		}
		user, project, servers = filepath.Join(n.codex.paths.Home, "config.toml"), filepath.Join(".codex", "config.toml"), codexMCPServers
	case hostCursor:
		user, project, servers = filepath.Join(home, ".cursor", "mcp.json"), filepath.Join(".cursor", "mcp.json"), cursorMCPServers
	default:
		return false
	}
	if got, err := mcpConfig(user, servers); err != nil || !got[a.mcpServer] {
		return false
	}
	home = filepath.Clean(home)
	for dir := filepath.Clean(workspace); dir != home; {
		got, err := mcpConfig(filepath.Join(dir, project), servers)
		if err != nil && !errors.Is(err, fs.ErrNotExist) || got[a.mcpServer] {
			return false
		}
		up := filepath.Dir(dir)
		if up == dir {
			break
		}
		dir = up
	}
	return true
}

type cardFacts struct {
	info   askInfo
	digest string
}

// openCards is every card conv waits on, by the id an answer names.
func (n *Node) openCards(host, conv string) map[string]cardFacts {
	out := map[string]cardFacts{}
	switch host {
	case hostCodex:
		if h := n.codex; h != nil {
			h.mu.Lock()
			for _, p := range h.asks {
				if p.conv == conv {
					out[p.card.ToolCallID] = cardFacts{codexAskInfo(p.method, p.params, p.card), cardDigest(p.card)}
				}
			}
			h.mu.Unlock()
		}
	case hostKiro:
		if h := n.kiro; h != nil {
			h.mu.Lock()
			for _, a := range h.asks {
				if a.Session == conv {
					out[a.ToolCallID] = cardFacts{kiroAskInfo(a.Ask), cardDigest(a.Ask)}
				}
			}
			h.mu.Unlock()
		}
	case hostCursor:
		for _, a := range n.cursorAsks(conv) {
			out[a.ToolCallID] = cardFacts{cursorAskInfo(a), cardDigest(a)}
		}
		if t := n.moltenCards(); t.use() {
			t.mu.Lock()
			for _, c := range t.by {
				if c != nil && c.conv == conv && !c.done {
					out[c.id] = cardFacts{moltenAskInfo(c), c.digest}
				}
			}
			t.mu.Unlock()
		}
	case hostDSH:
		if h := n.dsh; h != nil {
			h.mu.Lock()
			for id := range h.asks[conv] {
				out[id] = cardFacts{info: askInfo{host: hostDSH}}
			}
			h.mu.Unlock()
		}
	case hostAntigravity:
		if h := n.ag; h != nil {
			h.mu.Lock()
			for _, a := range h.asks[conv] {
				out[a.ToolCallID] = cardFacts{info: askInfo{host: hostAntigravity}}
			}
			h.mu.Unlock()
		}
	}
	return out
}

// withOrigin adds to a read of a conversation an agent started: origin,
// the agent's host and, for a caller that may read that host, its title;
// delegation, whether each open card is the agent's to answer, whether its
// conversation got it and, read on this computer, its token.
func (n *Node) withOrigin(host string, fn Handler) Handler {
	return func(ctx context.Context, c Caller, args json.RawMessage) (any, error) {
		res, err := fn(ctx, c, args)
		if err != nil {
			return res, err
		}
		var a struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(args, &a) != nil || a.ID == "" {
			return res, nil
		}
		o, ok := n.originOf(host, a.ID)
		if !ok {
			return res, nil
		}
		raw, err := json.Marshal(res)
		if err != nil {
			return res, nil
		}
		var page map[string]any
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if dec.Decode(&page) != nil || page == nil {
			return res, nil
		}
		local := !c.Remote && c.Share == ""
		view := map[string]any{"host": o.Host}
		if read, ok := convReadAction[o.Host]; ok && (local || c.Share == "" && n.deviceHas(c.Device, read)) {
			tctx, cancel := context.WithTimeout(ctx, convTitleBudget)
			t, _ := n.convTitle(tctx, o.Host, o.ID)
			cancel()
			if t = pushTitle(t); t != "" {
				view["title"] = t
			}
		}
		page["origin"] = view
		grants := map[string]any{}
		open := n.openCards(host, a.ID)
		n.keepCardTokens(host, a.ID, open)
		for id, f := range open {
			ok := n.delegable(f.info, o.Workspace)
			g := map[string]any{"delegable": ok}
			if ok && local {
				g["token"] = n.cardToken(host, a.ID, id, f.digest)
			}
			if n.delegated(host, a.ID, id) {
				g["delegated"] = true
			}
			grants[id] = g
		}
		if len(grants) > 0 {
			page["delegation"] = grants
		}
		return page, nil
	}
}

type mcpCached struct {
	mod     time.Time
	size    int64
	servers map[string]bool
}

var mcpConfigs = struct {
	sync.Mutex
	by map[string]mcpCached
}{by: map[string]mcpCached{}}

// mcpConfig reads the MCP server names one config defines, again only when
// the file changed.
func mcpConfig(path string, servers func(string) (map[string]bool, error)) (map[string]bool, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	mcpConfigs.Lock()
	c, ok := mcpConfigs.by[path]
	mcpConfigs.Unlock()
	if ok && c.mod.Equal(fi.ModTime()) && c.size == fi.Size() {
		return c.servers, nil
	}
	got, err := servers(path)
	if err != nil {
		return nil, err
	}
	mcpConfigs.Lock()
	mcpConfigs.by[path] = mcpCached{mod: fi.ModTime(), size: fi.Size(), servers: got}
	mcpConfigs.Unlock()
	return got, nil
}

func codexMCPServers(path string) (map[string]bool, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c struct {
		Servers map[string]any `toml:"mcp_servers"`
	}
	if err := toml.Unmarshal(raw, &c); err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for k := range c.Servers {
		out[k] = true
	}
	return out, nil
}

func cursorMCPServers(path string) (map[string]bool, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c struct {
		Servers map[string]json.RawMessage `json:"mcpServers"`
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for k := range c.Servers {
		out[k] = true
	}
	return out, nil
}
