//go:build uicheck

package node

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/kiro"
	"github.com/Miks221/tether-public/internal/protocol"
)

// The phone page takes over Codex and Kiro conversations as well as
// Cursor's. Every host answer here is made up; only the signed PWA transport
// and the page run. No desktop app is contacted.
const (
	hostCodexA = "019e0000-0000-7000-8000-00000000000a"
	hostCodexB = "019e0000-0000-7000-8000-00000000000b"
	hostKiroA  = "sess_019e0000-0000-7000-8000-00000000000c"
	hostKiroB  = "sess_019e0000-0000-7000-8000-00000000000d"
)

// actionWatch runs before the page's own scripts and keeps the action of
// every request the page sends, so a test can count what was asked of the
// node, refused or not (the node never shows a refused action to a handler).
const actionWatch = `window.__tetherActions = [];
(() => {
  const send = WebSocket.prototype.send;
  WebSocket.prototype.send = function (data) {
    try {
      const m = typeof data === "string" ? JSON.parse(data) : null;
      if (m && m.kind === "req") window.__tetherActions.push(m.action);
    } catch (e) {}
    return send.call(this, data);
  };
})();`

// hostRig is the made-up Codex and Kiro of one node: their lists and their
// history.
type hostRig struct {
	mu      sync.Mutex
	lists   map[string][]db.Conversation // "codex" | "kiro"
	history map[string][]db.Bubble       // by conversation id
	asks    map[string][]kiro.Ask        // what Kiro waits on, by conversation id
	live    map[string]bool              // Kiro conversations mid-turn, by conversation id
	// Codex conversations whose read says resumable, by conversation id; one left out reads as a bare page
	resumable   map[string]bool
	managedTurn string
	hold        chan struct{} // a read answers, with what it saw when it came, once this is closed
	held        chan struct{} // a held read has seen what it will answer
	// the page's own pull for what is new (the latest page, a hundred of it) answers once this is closed
	holdPulls chan struct{}
	pulled    chan struct{} // a held pull has seen what it will answer
	// the page's first read of a conversation (the latest page, forty of it) answers once this is closed
	holdFirst chan struct{}
	firstSeen chan struct{} // the held first read has seen what it will answer

	calls   chan hostAction // what the page sent: sends, stops, answers
	busy    atomic.Bool     // sends are answered "still working"
	idle    atomic.Bool     // stops find nothing running
	resolve atomic.Bool     // answers find the request already settled
	gone    atomic.Bool     // answers find no such open request
}

// hostAction is one request that reached a rig handler.
type hostAction struct {
	action string
	args   map[string]any
}

func newHostRig() *hostRig {
	now := time.Now().UnixMilli()
	return &hostRig{
		calls:     make(chan hostAction, 32),
		held:      make(chan struct{}, 8),
		pulled:    make(chan struct{}, 8),
		firstSeen: make(chan struct{}, 8),
		asks:      map[string][]kiro.Ask{},
		live:      map[string]bool{},
		resumable: map[string]bool{},
		lists: map[string][]db.Conversation{
			"codex": {
				{ID: hostCodexA, Title: "Synthetic codex alpha", Workspace: "/synthetic/codex-app", UpdatedAt: now, Status: "completed"},
				{ID: hostCodexB, Title: "Synthetic codex beta", Workspace: "/synthetic/codex-lib", UpdatedAt: now - 3600_000, Status: "generating", Generating: true},
			},
			"kiro": {
				{ID: hostKiroA, Title: "Synthetic kiro gamma", Workspace: "/synthetic/kiro-site", UpdatedAt: now - 60_000, Status: "completed"},
				{ID: hostKiroB, Title: "Synthetic kiro delta", Workspace: "/synthetic/kiro-docs", UpdatedAt: now - 7200_000, Status: "completed"},
			},
		},
		history: map[string][]db.Bubble{
			hostCodexA: {
				{ID: "u1", RowID: 1, Role: "user", Text: "synthetic codex question", CreatedAt: now - 90_000},
				{ID: "a1", RowID: 2, Role: "assistant", Text: "synthetic codex answer", CreatedAt: now - 80_000},
				{ID: "t1", RowID: 3, Role: "tool", CreatedAt: now - 70_000, Tool: &db.ToolCall{Name: "shell", Summary: "go test ./...", Status: "completed"}},
			},
			hostKiroA: {
				{ID: "u1", RowID: 1, Role: "user", Text: "synthetic kiro question", CreatedAt: now - 90_000},
				{ID: "a1", RowID: 2, Role: "assistant", Text: "synthetic kiro answer", CreatedAt: now - 80_000},
			},
			hostKiroB: {
				{ID: "u1", RowID: 1, Role: "user", Text: "synthetic kiro docs request", CreatedAt: now - 120_000},
			},
		},
	}
}

// install replaces the node's Codex and Kiro list and read actions with the
// rig's.
func (r *hostRig) install(n *Node) {
	for _, host := range []string{"codex", "kiro"} {
		n.Handle(host+".conversations.list", func(context.Context, Caller, json.RawMessage) (any, error) {
			r.mu.Lock()
			defer r.mu.Unlock()
			return append([]db.Conversation(nil), r.lists[host]...), nil
		})
		n.Handle(host+".conversation.read", func(_ context.Context, _ Caller, raw json.RawMessage) (any, error) {
			var a struct {
				ID          string `json:"id"`
				AfterRowID  int64  `json:"after_rowid"`
				BeforeRowID int64  `json:"before_rowid"`
				Limit       int    `json:"limit"`
			}
			if err := json.Unmarshal(raw, &a); err != nil {
				return nil, err
			}
			r.mu.Lock()
			bubbles, ok := r.history[a.ID]
			if !ok {
				r.mu.Unlock()
				return nil, protocol.NewError(protocol.CodeBadRequest, "no such conversation")
			}
			page := readWindow(bubbles, a.AfterRowID, a.BeforeRowID, a.Limit)
			var out any = page
			if host == "kiro" {
				asks := slices.Clone(r.asks[a.ID])
				if asks == nil {
					asks = []kiro.Ask{} // the node says "none" with an empty list
				}
				out = kiroPage{Page: page, Asks: asks, Generating: r.live[a.ID]}
			}
			if on, ok := r.resumable[a.ID]; ok && host == "codex" {
				out = codexPage{Page: page, Asks: []codexAskCard{}, Resumable: on, ManagedTurn: r.managedTurn}
			}
			hold, holdPull, holdFirst := r.hold, r.holdPulls, r.holdFirst
			r.mu.Unlock()
			if hold != nil {
				r.held <- struct{}{}
				<-hold
			}
			if holdFirst != nil && a.Limit == 40 && a.AfterRowID == 0 && a.BeforeRowID == 0 {
				r.firstSeen <- struct{}{}
				<-holdFirst
			}
			if holdPull != nil && a.Limit == 100 && a.AfterRowID == 0 {
				r.pulled <- struct{}{}
				<-holdPull
			}
			return out, nil
		})
	}
}

// readWindow pages a conversation's bubbles as the node does: after_rowid
// reads forward, before_rowid pages back, neither returns the latest page. A
// page says where older ones start only when there are older ones.
func readWindow(all []db.Bubble, after, before int64, limit int) db.Page {
	if limit <= 0 {
		limit = db.DefaultLimit
	}
	page := db.Page{Bubbles: []db.Bubble{}, NextAfterRowID: after}
	if after > 0 {
		for _, b := range all {
			if b.RowID > after {
				page.Bubbles = append(page.Bubbles, b)
				if len(page.Bubbles) == limit {
					break
				}
			}
		}
		if n := len(page.Bubbles); n > 0 {
			page.NextAfterRowID = page.Bubbles[n-1].RowID
		}
		return page
	}
	end := len(all)
	if before > 0 {
		end = 0
		for end < len(all) && all[end].RowID < before {
			end++
		}
	}
	start := max(end-limit, 0)
	page.Bubbles = append(page.Bubbles, all[start:end]...)
	if n := len(page.Bubbles); n > 0 {
		if start > 0 {
			page.NextBeforeRowID = page.Bubbles[0].RowID
		}
		if before == 0 {
			page.NextAfterRowID = page.Bubbles[n-1].RowID
		}
	}
	return page
}

// installActions replaces the node's send, stop and answer actions of both
// hosts with handlers that note what they got.
func (r *hostRig) installActions(n *Node) {
	note := func(action string) Handler {
		return func(_ context.Context, _ Caller, raw json.RawMessage) (any, error) {
			var args map[string]any
			if err := json.Unmarshal(raw, &args); err != nil {
				return nil, err
			}
			r.calls <- hostAction{action, args}
			switch {
			case strings.HasSuffix(action, ".conversation.send"):
				if r.busy.Load() {
					label := "Codex"
					if strings.HasPrefix(action, "kiro") {
						label = "Kiro"
					}
					return nil, protocol.NewError(protocol.CodeUnavailable, "%s is still working on this conversation; send again when it has finished", label)
				}
				return map[string]any{"sent": true}, nil
			case strings.HasSuffix(action, ".conversation.interrupt"):
				if args["handoff_turn"] != nil {
					r.mu.Lock()
					defer r.mu.Unlock()
					if args["handoff_turn"] != r.managedTurn {
						return nil, protocol.NewError(protocol.CodeBadRequest, "managed turn changed")
					}
					r.managedTurn = ""
					return map[string]bool{"released": true, "stopped": true}, nil
				}
				return map[string]any{"stopped": !r.idle.Load()}, nil
			case action == "codex.conversation.continue":
				conv, _ := args["id"].(string)
				r.mu.Lock()
				r.resumable[conv] = false
				r.mu.Unlock()
				return map[string]any{"continued": true, "turn_id": "turn-1"}, nil
			default: // kiro.interaction.respond
				if r.gone.Load() {
					return nil, protocol.NewError(protocol.CodeBadRequest, "no such open request in this Kiro conversation")
				}
				conv, _ := args["id"].(string)
				call, _ := args["tool_call_id"].(string)
				r.mu.Lock()
				r.asks[conv] = slices.DeleteFunc(slices.Clone(r.asks[conv]), func(a kiro.Ask) bool { return a.ToolCallID == call })
				r.mu.Unlock()
				if r.resolve.Load() {
					return map[string]any{"answered": false, "resolved": true}, nil
				}
				return map[string]any{"answered": true}, nil
			}
		}
	}
	for _, a := range []string{"codex.conversation.send", "codex.conversation.interrupt", "codex.conversation.continue", "codex.interaction.respond", "kiro.conversation.send", "kiro.conversation.interrupt", "kiro.interaction.respond"} {
		n.Handle(a, note(a))
	}
}

// hostsPage is a page paired with a node that has the rig installed.
type hostsPage struct {
	*cdpPage
	n      *Node
	rig    *hostRig
	device string
	url    string
}

func TestPWAExecution(t *testing.T) {
	page := pairedHostsPage(t)
	page.grants([]capability.Action{capability.CodexInterrupt}, nil)
	for _, mode := range []struct {
		theme string
		width int
	}{{"classic", 390}, {"tone", 1120}, {"tone", 390}, {"classic", 1120}} {
		page.viewport(mode.width, 844)
		page.navigate(page.url + "?ui=" + mode.theme + "#/tools/runtime")
		page.until("live execution configuration", `!!document.querySelector("#execution-mode")`, uiWait)
		for _, host := range []string{"cursor", "kiro", "dsh", "antigravity", "claude", "codex"} {
			page.click("select host", ".status-host-tabs [data-host="+host+"]", "")
			page.until("host settings", `document.querySelector("#execution-setting")?.dataset.key.includes(`+jsonString(host)+`) && !document.getElementById("execution-setting").hidden`, uiWait)
		}
		page.click("execution picker", "#execution-mode .menu-select-trigger", "标准")
		page.click("full preview", "#execution-mode .menu-select-option", "完全访问")
		page.until("preview only", `document.querySelector("#execution-setting").textContent.includes("本机配置：标准") && document.querySelector(".execution-preview code")?.textContent==="tether execution codex full --confirm" && document.querySelector(".execution-preview button").getBoundingClientRect().right<=innerWidth`, uiWait)
		if page.asked("execution.set") != 0 {
			t.Fatal("mutation from web")
		}
		page.rig.mu.Lock()
		page.rig.resumable[hostCodexA] = false
		page.rig.managedTurn = "turn-fixture"
		page.rig.mu.Unlock()
		page.open("#/codex/" + hostCodexA)
		before := page.asked("codex.conversation.interrupt")
		page.click("handback", "#handback", "交还桌面")
		page.click("cancel handback", ".confirm-dialog button", "取消")
		page.until("closed confirm", `!document.querySelector(".confirm-dialog")`, uiWait)
		if page.asked("codex.conversation.interrupt") != before {
			t.Fatal("cancel interrupted")
		}
		page.click("handback", "#handback", "交还桌面")
		page.click("confirm handback", ".confirm-dialog button", "中断并交还")
		action := page.wantAction("codex.conversation.interrupt", "id", hostCodexA)
		if action.args["handoff_turn"] != "turn-fixture" {
			t.Fatal("wrong turn")
		}
		page.until("returned", toastHas("已交还")+` && document.getElementById("handback").hidden`, uiWait)
		page.clean("execution " + mode.theme)
	}
}

func pairedHostsPage(t *testing.T) *hostsPage {
	t.Helper()
	return openHostsPageMods(t, filepath.Join(t.TempDir(), "cursor-settings-missing.json"))
}

// suggestHostsMods turns on reply.suggest for browser tests that call it.
func suggestHostsMods(c *config.Node) {
	key := filepath.Join(c.Paths.Config, "suggest.key")
	_ = os.WriteFile(key, []byte("sk"), 0o600)
	c.Models = []config.Model{{Name: "ds", BaseURL: "https://127.0.0.1:9/v1", KeyFile: key, Default: true}}
	c.Suggest = config.Suggest{Enable: true, ModelID: "flash"}
}

func pairedSuggestHostsPage(t *testing.T) *hostsPage {
	t.Helper()
	return openHostsPageMods(t, filepath.Join(t.TempDir(), "cursor-settings-missing.json"), suggestHostsMods)
}

func openHostsPage(t *testing.T, settings string) *hostsPage {
	t.Helper()
	return openHostsPageMods(t, settings)
}

func openHostsPageMods(t *testing.T, settings string, mods ...func(*config.Node)) *hostsPage {
	t.Helper()
	exe := findBrowser(t)
	n, _ := startBridgeNodeLogs(t, func(c *config.Node) {
		c.Codex.Disabled, c.Codex.Home = true, t.TempDir()
		c.Kiro.Disabled, c.Kiro.Home = true, t.TempDir()
		for _, m := range mods {
			m(c)
		}
	})
	n.SetCursor(&fakeCursor{running: true, pid: 4242})
	n.SetHistory(newUIHistory())
	n.cursorSettingsPath = settings
	defaultAccount(t, n)
	rig := newHostRig()
	rig.install(n)
	rig.installActions(n)
	srv := httptest.NewServer(n.rem)
	t.Cleanup(srv.Close)
	p := launchBrowser(t, exe).openPage(t)
	p.call("Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": actionWatch})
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
	return &hostsPage{cdpPage: p, n: n, rig: rig, device: stored.Device.ID, url: srv.URL + "/"}
}

func (p *hostsPage) grants(add, remove []capability.Action) {
	p.t.Helper()
	if _, err := p.n.rem.roster.SetGrants(p.device, add, remove); err != nil {
		p.t.Fatal(err)
	}
}

// asked is how many times this page load sent the action to the node.
func (p *hostsPage) asked(action string) int {
	p.t.Helper()
	var n int
	p.evalInto(`window.__tetherActions.filter((a) => a === `+jsonString(action)+`).length`, &n)
	return n
}

// listHostOn is true when that list tab is selected. pickHost selects one:
// active, or a single host.
func listHostOn(host string) string {
	return `!!document.querySelector('#list-hosts input[value="` + host + `"]:checked')`
}

func (p *hostsPage) pickHost(host string) {
	p.t.Helper()
	p.click("host "+host, `#list-hosts .host-segment[data-host="`+host+`"]`, "")
	p.until("host "+host+" shown", listHostOn(host), uiWait)
}

// hrefs is the addresses of the conversations the list shows.
func (p *hostsPage) hrefs() string {
	p.t.Helper()
	var hrefs []string
	p.evalInto(`[...document.querySelectorAll("#conv-list a.conv")].map((a) => a.getAttribute("href"))`, &hrefs)
	return strings.Join(hrefs, " ")
}

func TestPWAHostsListAndRead(t *testing.T) {
	p := pairedHostsPage(t)
	listText := `document.getElementById("conv-list").textContent`

	// Cursor is the first host; the first screen asks nothing of the others.
	p.until("the Cursor tab", listHostOn("cursor"), uiWait)
	if got := p.asked("codex.conversations.list") + p.asked("kiro.conversations.list"); got != 0 {
		t.Fatalf("the first screen asked Codex or Kiro %d times", got)
	}

	// Codex: only its conversations, behind its own addresses.
	p.pickHost("codex")
	p.until("Codex list", `document.querySelectorAll("#conv-list a.conv").length === 2`, uiWait)
	if got := p.hrefs(); got != "#/codex/"+hostCodexA+" #/codex/"+hostCodexB {
		t.Fatalf("Codex addresses: %s", got)
	}
	p.until("only Codex titles", listText+`.includes("Synthetic codex alpha") && !`+listText+`.includes("Synthetic alpha title") && !`+listText+`.includes("kiro")`, uiWait)
	// a working conversation carries the turning mark before its title, and no badge
	p.until("generating shown", `((a) => !!a.querySelector(".title > .work-mark[data-live]") && a.querySelector(".badge").hidden)(document.querySelector('#conv-list a[href$="`+hostCodexB+`"]'))`, uiWait)
	p.until("the Codex tab", listHostOn("codex"), uiWait)

	// Open a Codex conversation, read it, come back to the same host.
	cursorReads := p.asked("conversation.read") // the Cursor list was prefetched before the switch
	p.click("open Codex conversation", `#conv-list a[href$="`+hostCodexA+`"]`, "")
	p.until("Codex route", `location.hash === "#/codex/`+hostCodexA+`"`, uiWait)
	p.until("Codex bubbles", `((t) => t(".bubble.user").includes("synthetic codex question") && t(".bubble.assistant").includes("synthetic codex answer") && t(".bubble.tool").includes("go test"))((sel) => document.querySelector("#thread " + sel)?.textContent || "")`, uiWait)
	p.until("Codex title", `document.querySelector("#view h1").textContent === "Synthetic codex alpha"`, uiWait)
	if p.asked("codex.conversation.read") == 0 || p.asked("conversation.read") != cursorReads {
		t.Fatalf("reads: codex %d, cursor's went from %d to %d", p.asked("codex.conversation.read"), cursorReads, p.asked("conversation.read"))
	}
	p.click("back", "#view .head a", "返回")
	p.until("back on the Codex list", `location.hash === "#/" && `+listHostOn("codex")+` && document.querySelectorAll("#conv-list a.conv").length === 2`, uiWait)

	// Kiro: its own list and addresses.
	p.pickHost("kiro")
	p.until("Kiro list", `document.querySelectorAll("#conv-list a.conv").length === 2`, uiWait)
	if got := p.hrefs(); got != "#/kiro/"+hostKiroA+" #/kiro/"+hostKiroB {
		t.Fatalf("Kiro addresses: %s", got)
	}
	p.click("open Kiro conversation", `#conv-list a[href$="`+hostKiroA+`"]`, "")
	p.until("Kiro bubbles", `((t) => t(".bubble.user").includes("synthetic kiro question") && t(".bubble.assistant").includes("synthetic kiro answer"))((sel) => document.querySelector("#thread " + sel)?.textContent || "")`, uiWait)

	// A reload lands on the host that was chosen.
	p.eval(`(location.hash = "#/", true)`)
	p.until("back to the list", `location.hash === "#/"`, uiWait)
	p.call("Page.reload", map[string]any{})
	p.until("remembered host", listHostOn("kiro"), uiWait)
	p.until("Kiro list again", `document.querySelectorAll("#conv-list a.conv").length === 2 && `+listText+`.includes("Synthetic kiro gamma")`, uiWait)

	// Cursor's list is what it was.
	p.pickHost("cursor")
	p.until("Cursor list again", `document.querySelectorAll("#conv-list a.conv").length === 3 && `+listText+`.includes("Synthetic alpha title")`, uiWait)

	// A host the device may not read says what to run on the computer, and
	// the page asks the node for that action once.
	p.grants(nil, []capability.Action{capability.CodexConversationsList})
	hint := `(` + listText + `).includes("tether devices grant ` + p.device + ` codex.conversations.list")`
	before := p.asked("codex.conversations.list")
	p.pickHost("codex")
	p.until("authorization hint", hint, uiWait)
	p.pickHost("kiro")
	p.until("Kiro is not blocked by Codex's refusal", `document.querySelectorAll("#conv-list a.conv").length === 2`, uiWait)
	p.pickHost("codex")
	p.until("hint again", hint, uiWait)
	if got := p.asked("codex.conversations.list") - before; got != 1 {
		t.Fatalf("the refused Codex list was sent %d times, want 1", got)
	}
	p.clean("hosts list and read")
}

// The active tab lists only conversations that are running or waiting, from
// every host, with the software name above each host's workspace groups.
// Opening one and coming back stays on that tab. A host tab is that host's
// whole list, with no software heading.
func TestPWAActiveListGroupsBySoftware(t *testing.T) {
	p := pairedHostsPage(t)
	now := time.Now().UnixMilli()
	p.lookList("conversations.list", func() []map[string]any {
		return []map[string]any{
			{"id": "c-alpha", "title": "Synthetic alpha title", "workspace": "/synthetic/alpha", "updated_at": now, "status": "generating", "generating": true},
			{"id": "c-beta", "title": "Synthetic beta title", "workspace": "/synthetic/alpha", "updated_at": now - 1000, "status": "completed"},
		}
	})
	p.lookList("codex.conversations.list", func() []map[string]any {
		return []map[string]any{
			{"id": hostCodexA, "title": "Synthetic codex alpha", "workspace": "/synthetic/codex-app", "updated_at": now, "asking": true},
			{"id": hostCodexB, "title": "Synthetic codex beta", "workspace": "/synthetic/codex-lib", "updated_at": now - 1000, "status": "completed"},
		}
	})
	p.lookList("kiro.conversations.list", func() []map[string]any { return []map[string]any{} })
	p.lookList("dsh.conversations.list", func() []map[string]any { return []map[string]any{} })
	p.lookList("antigravity.conversations.list", func() []map[string]any { return []map[string]any{} })
	p.pickHost("active")
	listText := `document.getElementById("conv-list").textContent`
	order := `(() => [...document.querySelectorAll("#conv-list > li")].map((li) => li.classList.contains("software-group") ? "s:" + li.dataset.host : li.classList.contains("workspace-group") ? "w" : "c").join(","))() === "s:cursor,w,c,c,s:codex,w,c,w,c"`
	p.until("recent rows under their software, running first", listHostOn("active")+` && [...document.querySelectorAll("#list-hosts .host-segment span:not(.host-mark)")].map((s) => s.textContent).join("|") === "最近|Cursor|Codex|Kiro|DSH|Antigravity|Claude Code" && document.getElementById("recent-window")?.textContent === "8小时" && document.querySelectorAll("#conv-list a.conv").length === 4 && [...document.querySelectorAll("#conv-list a.conv .title")].map((e) => [...e.childNodes].filter((n) => n.nodeType === 3).map((n) => n.textContent.trim()).join("")).join("|") === "Synthetic alpha title|Synthetic beta title|Synthetic codex alpha|Synthetic codex beta" && `+order+` && !`+listText+`.includes("Synthetic kiro")`, uiWait)
	p.until("compact recent segment inside a full touch target", `(() => {
	  const rail = document.getElementById("list-hosts"), radio = rail.querySelector("input:checked");
	  const tab = radio.parentElement, rect = tab.getBoundingClientRect();
	  return rail.offsetHeight === 44 && rect.height === 28 && getComputedStyle(radio.nextElementSibling).borderRadius === "6px" &&
	    [tab, radio, radio.nextElementSibling].every(item => getComputedStyle(item).outlineStyle === "none") &&
	    [-21, 21].every(edge => tab.contains(document.elementFromPoint(rect.left + rect.width / 2, rect.top + rect.height / 2 + edge)));
	})()`, uiWait)
	for _, width := range []int{320, 390} {
		p.viewport(width, 844)
		for _, issue := range p.layout(width) {
			t.Errorf("active list at %d: %s", width, issue)
		}
	}
	p.viewport(390, 844)
	p.click("fold the Cursor workspace", "#conv-list .workspace-toggle", "")
	p.until("the Cursor row hides and Codex stays", `document.querySelector('#conv-list a[href="#/c/c-alpha"]').closest("li").hidden && !document.querySelector('#conv-list .software-group[data-host="codex"]').hidden && !document.querySelector('#conv-list a[href="#/codex/`+hostCodexA+`"]').closest("li").hidden`, uiWait)
	p.click("open that workspace again", "#conv-list .workspace-toggle", "")
	p.until("the Cursor row is back", `!document.querySelector("#conv-list .workspace-motion") && !document.querySelector('#conv-list a[href="#/c/c-alpha"]').closest("li").hidden`, uiWait)
	p.click("open the live one", `#conv-list a[href="#/c/c-alpha"]`, "")
	p.until("the conversation", `location.hash === "#/c/c-alpha"`, uiWait)
	p.click("back", "#view .head a", "返回")
	p.until("back on the recent list", `location.hash === "#/" && `+listHostOn("active")+` && document.querySelectorAll("#conv-list a.conv").length === 4 && `+listText+`.includes("Synthetic codex alpha")`, uiWait)
	p.call("Page.reload", map[string]any{})
	p.until("the recent tab is remembered", listHostOn("active")+` && document.querySelectorAll("#conv-list a.conv").length === 4`, uiWait)
	p.lookList("codex.conversations.list", func() []map[string]any {
		return []map[string]any{
			{"id": hostCodexA, "title": "Synthetic codex alpha", "workspace": "/synthetic/codex-app", "updated_at": now - 9*3600*1000, "status": "completed"},
		}
	})
	p.n.EmitData(protocol.EventConversationsChanged, "", map[string]any{"host": "codex"})
	p.until("a Codex conversation outside the window leaves", `document.querySelectorAll("#conv-list .software-group").length === 1 && document.querySelector("#conv-list .software-name").textContent === "Cursor" && !`+listText+`.includes("Synthetic codex alpha")`, uiWait)
	p.pickHost("cursor")
	p.until("a host tab lists everything, with no software heading", `!document.querySelector("#conv-list .software-group") && document.querySelectorAll("#conv-list a.conv").length === 2 && `+listText+`.includes("Synthetic beta title")`, uiWait)
	p.clean("active list")
}

func TestPWAHostTouchSelection(t *testing.T) {
	page := pairedHostsPage(t)
	page.touchScreen()
	for _, mode := range []string{"classic", "tone"} {
		if mode == "tone" {
			page.tapOn("#ui-switch")
		}
		page.until("host theme "+mode, `document.documentElement.dataset.ui === `+jsonString(mode), uiWait)
		for _, size := range []struct{ width, height int }{{390, 844}, {694, 824}} {
			page.viewport(size.width, size.height)
			page.eval(toneLayoutReady)
			page.tapOn("#list-hosts .host-segment[data-host=active]")
			page.until("recent list", listHostOn("active"), uiWait)
			page.tapOn("#list-hosts .host-segment[data-host=cursor]")
			page.until("touch selects Cursor", listHostOn("cursor"), uiWait)
			page.eval(toneLayoutReady)
			page.screenshot(filepath.Join(screenshotDir(t), fmt.Sprintf("host-touch-%s-%d.png", mode, size.width)), size.width, size.height)
			page.until("compact filled selection without a touch outline "+mode, `(() => {
			  const rail = document.getElementById("list-hosts"), radio = rail.querySelector("input:checked");
			  const tab = radio.parentElement, face = tab;
			  const style = getComputedStyle(face), rect = tab.getBoundingClientRect();
			  const context = document.createElement("canvas").getContext("2d");
			  context.fillStyle = style.backgroundColor;
			  context.fillRect(0, 0, 1, 1);
			  const [red, green, blue, alpha] = context.getImageData(0, 0, 1, 1).data;
			  return alpha > 0 && Math.max(red, green, blue) - Math.min(red, green, blue) < 12 &&
			    style.borderTopLeftRadius === "6px" && rect.height === 28 && Math.abs(face.getBoundingClientRect().width - rect.width) <= 1 &&
			    [tab, radio, radio.nextElementSibling].every(item => getComputedStyle(item).outlineStyle === "none");
			})()`, uiWait)
			pressKey(page.cdpPage, "Escape", "Escape", 27)
			page.holds("escape keeps the touch highlight", `getComputedStyle(document.querySelector("#list-hosts input:checked").parentElement).outlineStyle === "none"`)
			page.eval(`document.querySelector("#ui-switch").focus(); true`)
			pressKey(page.cdpPage, "Tab", "Tab", 9)
			page.until("tab focuses the selected host", `document.activeElement.matches("#list-hosts input:checked") &&
			  getComputedStyle(document.activeElement.parentElement).outlineWidth === "1px"`, uiWait)
			pressKey(page.cdpPage, "ArrowRight", "ArrowRight", 39)
			page.until("keyboard selects and highlights Codex "+mode, listHostOn("codex")+` &&
			  document.activeElement.matches("#list-hosts input:checked") &&
			  getComputedStyle(document.activeElement.parentElement).outlineWidth === "1px"`, uiWait)
			page.swipeAcross("#conv-list a.conv", 1)
			page.until("swipe moves selection and focus together", listHostOn("cursor")+` &&
			  document.activeElement.matches("#list-hosts input:checked") &&
			  getComputedStyle(document.activeElement.parentElement).outlineStyle === "none"`, uiWait)
			pressKey(page.cdpPage, "Home", "Home", 36)
			page.until("keyboard returns to recent", listHostOn("active"), uiWait)
		}
	}
	page.noAction()
}

func TestPWAClaudeHost(t *testing.T) {
	page := pairedHostsPage(t)
	page.grants([]capability.Action{capability.ClaudeInteractionRespond, capability.ClaudeConversationNew, capability.ClaudeInterrupt}, nil)
	const id = "1a3d9db1-002a-4d90-9855-13823f6b1658"
	page.lookList("claude.conversations.list", func() []map[string]any {
		return []map[string]any{{"id": id, "title": "Claude fixture", "workspace": "/fixture/agent", "updated_at": time.Now().UnixMilli()}}
	})
	page.n.Handle("claude.models", func(context.Context, Caller, json.RawMessage) (any, error) {
		return map[string]any{"models": []any{map[string]any{"id": "alpha/luna", "display": "Luna · Magpie / alpha", "efforts": []string{"low", "high"}}}}, nil
	})
	page.n.Handle("claude.conversation.new", func(_ context.Context, _ Caller, raw json.RawMessage) (any, error) {
		var payload struct{ Workspace, Prompt, Model, Effort string }
		if json.Unmarshal(raw, &payload) != nil || payload.Workspace != "/fixture/agent" || payload.Prompt != "fixture" || payload.Model != "alpha/luna" || payload.Effort != "high" {
			return nil, protocol.NewError(protocol.CodeBadRequest, "wrong launch arguments")
		}
		return map[string]string{"conversation": id}, nil
	})
	page.n.Handle("claude.interaction.respond", func(_ context.Context, _ Caller, raw json.RawMessage) (any, error) {
		var decision claudeDecision
		if json.Unmarshal(raw, &decision) != nil || decision.Card != "one" || len(decision.Answers) != 1 || len(decision.Answers[0].IDs) != 1 || decision.Answers[0].IDs[0] != "1" {
			return nil, protocol.NewError(protocol.CodeBadRequest, "wrong answer")
		}
		return map[string]bool{"answered": true}, nil
	})
	page.n.Handle("claude.conversation.read", func(context.Context, Caller, json.RawMessage) (any, error) {
		return claudePage{Page: db.Page{Bubbles: []db.Bubble{{Role: "assistant", ID: "1", RowID: 1, Text: "Fixture answer"}}, NextAfterRowID: 1}, Generating: true, RunningTurnID: id, Asks: []codexAskCard{{ToolCallID: "one", Kind: "question", Questions: []codexQuestion{{Prompt: "Pick one", Other: true, Options: []AskOption{{ID: "1", Label: "Choice A"}}}}}}}, nil
	})
	for _, size := range []struct {
		theme string
		width int
	}{{"tone", 390}, {"classic", 1120}, {"classic", 390}, {"tone", 1120}} {
		page.viewport(size.width, 844)
		page.navigate(page.url + "?ui=" + size.theme + "&width=" + strconv.Itoa(size.width) + "#/")
		page.until("connected list", connIs("online")+` && location.hash==="#/" && document.querySelector("#conv-list a.conv")`, uiWait)
		page.click("open new", "#tabs a", "新对话")
		page.until("new form ready", connIs("online")+` && location.hash==="#/new" && document.getElementById("ws")?.dataset.loading==="false" && document.querySelector(".launch-host input[value=claude]") && !document.getElementById("model-dialog")`, uiWait)
		page.click("Claude tab", "#view .launch-host .host-segment", "Claude Code")
		page.screenshot(filepath.Join(screenshotDir(t), "claude-tab-"+size.theme+".png"), size.width, 844)
		page.until("folder available", `[...document.getElementById("ws").options].some(opt=>opt.value==="/fixture/agent")`, uiWait)
		page.click("workspace", "#workspace-trigger", "")
		page.click("choose workspace", ".workspace-option[data-value='/fixture/agent']", "")
		page.until("workspace selected", `document.getElementById("ws").value==="/fixture/agent" && !document.getElementById("workspace-dialog")`, uiWait)
		page.fill("prompt", "#prompt", "fixture")
		page.openModelChoice("new-model-chip")
		page.pickModel("alpha/luna", false)
		page.pickModel("high", true)
		page.click("confirm model", "#model-dialog .dialog-actions .btn", "完成")
		page.until("model selected", noModelDialog, uiWait)
		page.click("new Claude", ".new-chat-form button[type=submit]", "新开对话")
		page.until("new Claude conversation", `location.hash==="#/claude/`+id+`"`, uiWait)
		page.until("Claude question", `document.querySelector("#thread")?.textContent.includes("Fixture answer") && document.querySelector(".ask-sheet")?.textContent.includes("Choice A") && !document.querySelector("#usage-pop")`, uiWait)
		page.click("select answer", "#asks .ask-option", "Choice A")
		page.click("answer", "#asks .ask-go", "提交")
		page.until("answered", toastHas("已回答"), uiWait)
		page.click("model picker", "#model-chip", "")
		page.until("provider", `document.getElementById("model-dialog")?.textContent.includes("Luna · Magpie / alpha") && document.documentElement.scrollWidth<=innerWidth`, uiWait)
		page.clean("Claude " + size.theme)
	}
}

func TestPWAAntigravityHost(t *testing.T) {
	p := pairedHostsPage(t)
	now := time.Now().UnixMilli()
	const id = "cascade01"
	p.n.Handle("antigravity.conversations.list", func(context.Context, Caller, json.RawMessage) (any, error) {
		return []map[string]any{{"id": id, "title": "Synthetic antigravity chat", "workspace": "/synthetic/ag", "updated_at": now, "status": "completed"}}, nil
	})
	p.n.Handle("antigravity.conversation.read", func(context.Context, Caller, json.RawMessage) (any, error) {
		return db.Page{Bubbles: []db.Bubble{
			{ID: "1", RowID: 1, Role: "user", Text: "synthetic antigravity question"},
			{ID: "2", RowID: 2, Role: "assistant", Text: "synthetic antigravity answer"},
		}, NextAfterRowID: 2}, nil
	})
	p.until("the tabs include Antigravity", `[...document.querySelectorAll("#list-hosts .host-segment span:not(.host-mark)")].map((s) => s.textContent).join("|").includes("Antigravity")`, uiWait)
	p.pickHost("antigravity")
	p.until("Antigravity list", `document.querySelectorAll("#conv-list a.conv").length === 1`, uiWait)
	if got := p.hrefs(); got != "#/antigravity/"+id {
		t.Fatalf("Antigravity address: %s", got)
	}
	p.click("open Antigravity conversation", `#conv-list a[href$="`+id+`"]`, "")
	p.until("Antigravity route", `location.hash === "#/antigravity/`+id+`"`, uiWait)
	p.until("Antigravity bubbles", `((t) => t(".bubble.user").includes("synthetic antigravity question") && t(".bubble.assistant").includes("synthetic antigravity answer"))((sel) => document.querySelector("#thread " + sel)?.textContent || "")`, uiWait)
	p.clean("antigravity host")
}

func TestPWAAntigravityOfflineNote(t *testing.T) {
	p := pairedHostsPage(t)
	now := time.Now().UnixMilli()
	const id = "cascade01"
	p.n.Handle("antigravity.conversations.list", func(context.Context, Caller, json.RawMessage) (any, error) {
		return []map[string]any{{"id": id, "title": "Synthetic antigravity chat", "workspace": "/synthetic/ag", "updated_at": now, "status": "completed"}}, nil
	})
	p.n.Handle("antigravity.conversation.read", func(context.Context, Caller, json.RawMessage) (any, error) {
		return map[string]any{
			"bubbles": []map[string]any{{"id": "1", "rowid": 1, "role": "user", "text": "synthetic saved line"}},
			"offline": true, "asks": []any{}, "generating": false,
		}, nil
	})
	p.n.Handle("antigravity.conversation.send", func(_ context.Context, _ Caller, raw json.RawMessage) (any, error) {
		var args map[string]any
		if err := json.Unmarshal(raw, &args); err != nil {
			return nil, err
		}
		p.rig.calls <- hostAction{action: "antigravity.conversation.send", args: args}
		return nil, protocol.NewError(protocol.CodeUnavailable, "Antigravity is not running; open it on this computer and try again")
	})
	p.pickHost("antigravity")
	p.until("Antigravity list", `document.querySelectorAll("#conv-list a.conv").length === 1`, uiWait)
	p.click("open Antigravity conversation", `#conv-list a[href$="`+id+`"]`, "")
	p.until("offline note", `document.querySelector("#thread .thread-offline")?.textContent === "Antigravity 没开，显示的是本机存的记录" && (document.querySelector("#thread .bubble.user")?.textContent || "").includes("synthetic saved line")`, uiWait)
	p.fill("offline send", "#msg", "synthetic message while antigravity is closed")
	p.click("offline send", ".composer .primary", "发送")
	p.wantAction("antigravity.conversation.send", "id", id)
	p.until("offline send refused", toastHas("Antigravity 没开，发不了；在电脑上打开它再试"), uiWait)
	p.clean("antigravity offline")
}

func TestPWADSHOfflineNote(t *testing.T) {
	p := pairedHostsPage(t)
	now := time.Now().UnixMilli()
	p.n.Handle("dsh.conversations.list", func(context.Context, Caller, json.RawMessage) (any, error) {
		return []map[string]any{{"id": dshSess, "title": "Synthetic dsh chat", "workspace": "/synthetic/dsh", "updated_at": now, "generating": false, "asking": false, "offline": true}}, nil
	})
	p.n.Handle("dsh.conversation.read", func(context.Context, Caller, json.RawMessage) (any, error) {
		return map[string]any{
			"bubbles": []map[string]any{{"id": "1", "rowid": 1, "role": "user", "text": "synthetic saved dsh line"}},
			"offline": true, "asks": []any{}, "generating": false, "title": "Synthetic dsh chat",
		}, nil
	})
	p.n.Handle("dsh.conversation.send", func(_ context.Context, _ Caller, raw json.RawMessage) (any, error) {
		var args map[string]any
		if err := json.Unmarshal(raw, &args); err != nil {
			return nil, err
		}
		p.rig.calls <- hostAction{action: "dsh.conversation.send", args: args}
		return nil, protocol.NewError(protocol.CodeUnavailable, "DSH did not start in time")
	})
	p.pickHost("dsh")
	p.until("DSH list", `document.querySelectorAll("#conv-list a.conv").length === 1`, uiWait)
	p.click("open DSH conversation", `#conv-list a[href$="`+dshSess+`"]`, "")
	p.until("offline note", `document.querySelector("#thread .thread-offline")?.textContent === "DSH 没开，显示的是本机存的记录" && (document.querySelector("#thread .bubble.user")?.textContent || "").includes("synthetic saved dsh line")`, uiWait)
	p.fill("offline send", "#msg", "synthetic message while dsh is closed")
	p.click("offline send", ".composer .primary", "发送")
	p.wantAction("dsh.conversation.send", "id", dshSess)
	p.until("start timed out", toastHas("DSH 没有及时打开，没有发出去；稍后再试"), uiWait)
	p.clean("dsh offline")
}

func TestPWAAntigravityCommandAndApproval(t *testing.T) {
	p := pairedHostsPage(t)
	p.grants([]capability.Action{capability.AntigravityInteractionRespond}, nil)
	const id = "cascade01"
	now := time.Now().UnixMilli()
	var mu sync.Mutex
	asks := []map[string]any{}
	p.n.Handle("antigravity.conversations.list", func(context.Context, Caller, json.RawMessage) (any, error) {
		return []map[string]any{{"id": id, "title": "Synthetic antigravity chat", "workspace": "/synthetic/ag", "updated_at": now, "status": "completed"}}, nil
	})
	p.n.Handle("antigravity.conversation.read", func(context.Context, Caller, json.RawMessage) (any, error) {
		mu.Lock()
		defer mu.Unlock()
		return map[string]any{
			"bubbles": []map[string]any{
				{"id": "1", "rowid": 1, "role": "user", "text": "synthetic antigravity question"},
				{"id": "2", "rowid": 2, "role": "assistant", "text": "synthetic antigravity answer"},
			},
			"asks": asks, "generating": false,
		}, nil
	})
	p.n.Handle("antigravity.interaction.respond", func(_ context.Context, _ Caller, raw json.RawMessage) (any, error) {
		var args map[string]any
		if err := json.Unmarshal(raw, &args); err != nil {
			return nil, err
		}
		p.rig.calls <- hostAction{action: "antigravity.interaction.respond", args: args}
		call, _ := args["tool_call_id"].(string)
		mu.Lock()
		kept := asks[:0]
		for _, a := range asks {
			if a["tool_call_id"] != call {
				kept = append(kept, a)
			}
		}
		asks = kept
		mu.Unlock()
		return map[string]any{"answered": true}, nil
	})
	p.pickHost("antigravity")
	p.until("Antigravity list", `document.querySelectorAll("#conv-list a.conv").length === 1`, uiWait)
	p.click("open Antigravity conversation", `#conv-list a[href$="`+id+`"]`, "")
	p.until("Antigravity route", `location.hash === "#/antigravity/`+id+`"`, uiWait)
	p.until("Antigravity bubbles", `!!document.querySelector("#thread .bubble")`, uiWait)

	cmd := map[string]any{
		"tool_call_id": "3", "kind": "command", "title": "Run command", "detail": "ls",
		"options": []map[string]string{{"id": "confirm", "name": "Allow"}, {"id": "skip", "name": "Skip"}},
	}
	mu.Lock()
	asks = append(asks, cmd)
	mu.Unlock()
	p.n.EmitData(protocol.EventConversation, id, map[string]any{"type": "antigravity", "ask": cmd})
	p.until("command card", `!!document.querySelector('#asks [data-ask="3"]')`, uiWait)
	p.click("allow command", `#asks [data-ask="3"] .btn`, "Allow")
	a := p.wantAction("antigravity.interaction.respond", "tool_call_id", "3")
	if a.args["option_id"] != "confirm" {
		t.Fatalf("command respond %+v", a)
	}
	p.until("command card gone", `!document.querySelector('#asks [data-ask="3"]')`, uiWait)

	appr := map[string]any{
		"tool_call_id": "4", "kind": "approval", "title": "Confirm",
		"options": []map[string]string{{"id": "confirm", "name": "Allow"}, {"id": "skip", "name": "Skip"}},
	}
	mu.Lock()
	asks = append(asks, appr)
	mu.Unlock()
	p.n.EmitData(protocol.EventConversation, id, map[string]any{"type": "antigravity", "ask": appr})
	p.until("approval card", `!!document.querySelector('#asks [data-ask="4"]')`, uiWait)
	p.click("allow approval", `#asks [data-ask="4"] .btn`, "Allow")
	a = p.wantAction("antigravity.interaction.respond", "tool_call_id", "4")
	if a.args["option_id"] != "confirm" {
		t.Fatalf("approval respond %+v", a)
	}
	p.until("approval card gone", `!document.querySelector('#asks [data-ask="4"]')`, uiWait)

	q := map[string]any{
		"tool_call_id": "5", "kind": "question", "title": "Color?",
		"questions": []map[string]any{
			{"question": "Color?", "options": []map[string]string{{"id": "red", "text": "Red"}, {"id": "blue", "text": "Blue"}}},
			{"question": "Size?", "isMultiSelect": true, "options": []map[string]string{{"id": "s", "text": "S"}, {"id": "l", "text": "L"}}},
		},
		"options": []map[string]string{{"id": "dismiss", "name": "Skip"}},
	}
	mu.Lock()
	asks = append(asks, q)
	mu.Unlock()
	p.n.EmitData(protocol.EventConversation, id, map[string]any{"type": "antigravity", "ask": q})
	p.until("two question groups", `document.querySelectorAll('#asks [data-ask="5"] fieldset.ask-question').length === 2`, uiWait)
	p.eval(`(() => {
	  const card = document.querySelector('#asks [data-ask="5"]');
	  const sets = card.querySelectorAll("fieldset.ask-question");
	  sets[0].querySelector('input[value="red"]').click();
	  sets[1].querySelector('input[value="s"]').click();
	  const go = card.querySelector(".ask-go");
	  if (go.textContent.trim() === "下一题") go.click();
	  card.querySelector(".ask-go").click();
	  return true;
	})()`)
	a = p.wantAction("antigravity.interaction.respond", "tool_call_id", "5")
	raw, _ := json.Marshal(a.args["answers"])
	if !strings.Contains(string(raw), `"option_ids":["red"]`) || !strings.Contains(string(raw), `"option_ids":["s"]`) {
		t.Fatalf("answers %+v", a.args)
	}
	p.clean("antigravity command and approval")
}
