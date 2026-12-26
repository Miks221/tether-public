//go:build uicheck

package node

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/protocol"
)

// What every app is doing now, from the node (activity.go): the marks on the
// host menu and its switch button come from the node's own counts
// (cursor.status hosts, hosts.changed), an older node's from the lists the
// page loaded; the live line and the list rows say what each host's
// conversation runs, with the node's shapes and each app's own tool names, in
// Cursor's words, from reads, events and the cache. Every text is made up.

const (
	dshNow     = "dsh-session-now"
	describing = "Build abc1234 for three platforms; check relay-demo"
)

// hostsStatus answers cursor.status as the node does, with the counts the
// test gives in place of the node's own; with old set, as a node too old to
// give them. While a gate is set, every answer waits for it to close.
type hostsStatus struct {
	mu      sync.Mutex
	hosts   map[string]hostCounts
	old     bool
	gate    chan struct{}
	entered chan struct{}
}

func installHostsStatus(p *hostsPage) *hostsStatus {
	s := &hostsStatus{hosts: map[string]hostCounts{}}
	p.n.Handle("cursor.status", func(ctx context.Context, c Caller, raw json.RawMessage) (any, error) {
		s.mu.Lock()
		gate, entered := s.gate, s.entered
		s.mu.Unlock()
		if gate != nil {
			select {
			case entered <- struct{}{}:
			default:
			}
			<-gate
		}
		res, err := p.n.cursorStatus(ctx, c, raw)
		if err != nil {
			return nil, err
		}
		st := res.(CursorStatus)
		s.mu.Lock()
		defer s.mu.Unlock()
		if !s.old {
			st.Hosts = maps.Clone(s.hosts)
			return st, nil
		}
		b, err := json.Marshal(st)
		if err != nil {
			return nil, err
		}
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			return nil, err
		}
		delete(m, "hosts")
		return m, nil
	})
	return s
}

// installOlderStatus answers cursor.status as a node too old to count each
// host's conversations; a page that read the node's counts before has to
// load again to forget them.
func installOlderStatus(p *hostsPage) {
	s := installHostsStatus(p)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.old = true
}

func (s *hostsStatus) set(hosts map[string]hostCounts) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hosts = hosts
}

// hold makes cursor.status wait until release; entered says when one waits.
func (s *hostsStatus) hold() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gate, s.entered = make(chan struct{}), make(chan struct{}, 1)
	return s.entered
}

func (s *hostsStatus) release() {
	s.mu.Lock()
	defer s.mu.Unlock()
	close(s.gate)
	s.gate = nil
}

// hostsChanged is the node's push of new counts.
func (p *hostsPage) hostsChanged(hosts map[string]hostCounts) {
	p.t.Helper()
	p.n.EmitData(protocol.EventHostsChanged, "", map[string]any{"hosts": hosts})
}

// marksJS is the blue number on each host's capsule, "" when it has none.
// A conversation that is only running does not add to it.
const marksJS = `(() => {
  const num = (e) => { const m = e && e.querySelector(":scope > .host-mark"); return m && m.dataset.kind === "count" ? (m.textContent || "") : ""; };
  const out = {};
  for (const h of ["cursor", "codex", "kiro", "dsh", "antigravity"]) out[h] = num(document.querySelector('#list-hosts .host-segment[data-host="' + h + '"]'));
  return out;
})()`

// marks is a condition: the host tabs carry these marks.
func marks(cursor, codex, kiro, dsh string) string {
	want := fmt.Sprintf(`{"cursor":%q,"codex":%q,"kiro":%q,"dsh":%q,"antigravity":%q}`, cursor, codex, kiro, dsh, "")
	return `JSON.stringify(` + marksJS + `) === ` + jsonString(want)
}

// workMarksJS is how each turning mark on a host tab stands: its opacity
// and its animation.
const workMarksJS = `[...document.querySelectorAll("#list-hosts .host-mark[data-kind=work]")].map((m) => parseFloat(getComputedStyle(m).opacity) + "/" + getComputedStyle(m).animationName)`

// The marks come from the node's counts, with no list of those hosts loaded;
// hosts.changed updates them; a list the page loads refines nothing the node
// said. Opened with the node out of reach, the page shows the last counts at
// rest, and the node's read when it is back.
func TestPWAHostMarksComeFromTheNode(t *testing.T) {
	p := connPage(t)
	s := installHostsStatus(p)
	s.set(map[string]hostCounts{"codex": {Generating: 1}, "kiro": {Asking: 1}})
	p.navigate(p.url + "?marks=1#/")
	p.until("online on the Cursor list", connIs("online")+` && document.querySelectorAll("#conv-list a.conv").length === 3`, uiWait)
	p.until("the node's counts: Kiro waits, Cursor has finished work to see", marks("2", "", "1", ""), uiWait)
	if n := p.asked("codex.conversations.list") + p.asked("kiro.conversations.list") + p.asked("dsh.conversations.list"); n != 0 {
		t.Fatalf("the marks asked for %d lists", n)
	}

	// pushed: DSH works now, nothing else
	p.hostsChanged(map[string]hostCounts{"cursor": {}, "codex": {}, "kiro": {}, "dsh": {Generating: 2}})
	p.until("hosts.changed", marks("2", "", "", ""), uiWait)
	p.until("a running host does not spin its capsule", `(`+workMarksJS+`).length === 0`, uiWait)

	// the Codex list says a conversation works; the node says none does, and it is the node that is believed
	p.pickHost("codex")
	p.until("the Codex list, a working row", `document.querySelectorAll("#conv-list a.conv").length === 2 && !!document.querySelector("#conv-list .work-mark")`, uiWait)
	p.until("a finished row adds its number, a running one does not", marks("2", "1", "", ""), uiWait)

	// opened while the node is out of reach: the counts it gave last, at rest
	p.eval(`(sessionStorage.setItem("tether.uiblock", "1"), true)`)
	p.navigate(p.url + "?marks=away#/")
	p.until("away: the cached Codex list", `document.querySelectorAll("#conv-list a.conv").length === 2 && !`+connIs("online"), uiWait)
	p.until("away: the cached list's number, and no spinner", marks("", "1", "", "")+` && (`+workMarksJS+`).length === 0`, uiWait)
	p.atRest("away")

	// back: the node's own counts again, live
	p.eval(`(sessionStorage.removeItem("tether.uiblock"), true)`)
	p.net("block", false)
	p.eval(`(window.dispatchEvent(new Event("online")), true)`) // the page tries again at once
	p.until("back online", connIs("online"), 3*uiWait)
	p.until("back: the node's read", marks("", "1", "1", ""), uiWait)
	p.until("back: still no spinner", `(`+workMarksJS+`).length === 0`, uiWait)

	// a status read that a hosts.changed overtook is older than the event: its counts are not taken (the list
	// stays beneath the tools page, so its marks can be read there)
	p.click("tools tab", "#tabs a", "设置")
	p.until("the tools page", `document.querySelector("#view h1")?.textContent === "设置"`, uiWait)
	p.click("computer tab", ".settings-tabs button", "电脑")
	entered := s.hold()
	p.click("read the status", "section .head button", "刷新")
	select {
	case <-entered:
	case <-time.After(uiWait):
		s.release()
		t.Fatalf("the page did not read the status; %s", p.state())
	}
	p.hostsChanged(map[string]hostCounts{"cursor": {}, "codex": {}, "kiro": {}, "dsh": {Asking: 1}})
	p.until("the event's counts, beneath", marks("", "1", "", "1"), uiWait)
	s.release()
	p.until("the status read has landed", `document.querySelector("section .head button").dataset.state === "success"`, uiWait)
	p.click("back to the list", "#tabs a", "对话")
	p.until("still the event's counts", `location.hash === "#/" && `+marks("", "1", "", "1"), uiWait)
	p.clean("host marks from the node")
}

// A node too old to give its counts: the marks come from the lists this page
// loaded, as before.
func TestPWAHostMarksOfAnOlderNode(t *testing.T) {
	p := pairedHostsPage(t)
	installOlderStatus(p)
	p.navigate(p.url + "?marks=old#/")
	p.until("the Cursor list", `document.querySelectorAll("#conv-list a.conv").length === 3`, uiWait)
	p.until("the Cursor list's finished rows", marks("2", "", "", ""), uiWait)
	p.pickHost("codex")
	p.until("the Codex list", `document.querySelectorAll("#conv-list a.conv").length === 2`, uiWait)
	p.until("Codex's finished row, counted in its list", marks("2", "1", "", ""), uiWait)
	p.pickHost("kiro")
	p.until("the Kiro list", `document.querySelectorAll("#conv-list a.conv").length === 2`, uiWait)
	p.until("Codex's count stands on its tab", marks("2", "1", "2", ""), uiWait)
	p.clean("host marks of an older node")
}

// nowReads answers each host's reads from the rig's history with the activity
// the test sets per conversation (none set: null), and with generating as
// the activity says for the hosts whose read tells it.
type nowReads struct {
	mu  sync.Mutex
	now map[string]any
}

func (r *nowReads) set(conv string, a any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.now[conv] = a
}

func (r *nowReads) of(conv string) any {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.now[conv]
}

// installNowReads gives the rig a DSH conversation and Cursor's first one,
// and answers every host's read with what the test sets.
func installNowReads(p *hostsPage) *nowReads {
	r := &nowReads{now: map[string]any{}}
	now := time.Now().UnixMilli()
	p.rig.mu.Lock()
	p.rig.history[uiConv] = newUIHistory().bubbles[uiConv]
	p.rig.history[dshNow] = []db.Bubble{{ID: "u1", RowID: 1, Role: "user", Text: "synthetic dsh request", CreatedAt: now - 60_000}}
	p.rig.mu.Unlock()
	for action, tells := range map[string]bool{"conversation.read": false, "codex.conversation.read": false, "kiro.conversation.read": true, "dsh.conversation.read": true} {
		p.lookRead(action, func(id string) map[string]any {
			a := r.of(id)
			out := map[string]any{"activity": a}
			if tells {
				out["generating"], out["asks"] = a != nil, []any{}
			}
			return out
		})
	}
	return r
}

// The live line of each host: a running tool from a read and from an event,
// with the node's shapes and the app's own tool names, in Cursor's words;
// thinking and working; null ends it.
func TestPWALiveLineSaysWhatEachHostRuns(t *testing.T) {
	p := pairedHostsPage(t)
	r := installNowReads(p)
	tool := func(name, summary string) map[string]any {
		return map[string]any{"kind": "tool", "name": name, "summary": summary}
	}
	for _, c := range []struct {
		host, route, conv   string
		read                map[string]any
		readVerb, readSays  string
		event               map[string]any
		eventVerb, eventSay string
	}{
		{"cursor", "#/c/" + uiConv, uiConv, tool("Shell", describing), "正在运行", describing, tool("List", "/synthetic/tether/internal"), "正在列出", "internal"},
		{"codex", "#/codex/" + hostCodexA, hostCodexA, tool("exec_command", "go test ./..."), "正在运行", "go test ./...", tool("mcp__synthetic__lookup", "query one"), "正在运行", "synthetic.lookup query one"},
		{"kiro", "#/kiro/" + hostKiroA, hostKiroA, tool("executePwsh", "go vet ./..."), "正在运行", "go vet ./...", tool("readFile", "/synthetic/kiro-site/main.go"), "正在读取", "main.go"},
		{"dsh", "#/dsh/" + dshNow, dshNow, tool("pwsh", describing), "正在运行", describing, tool("str_replace_editor", `C:\synthetic\dsh\store.js`), "正在编辑", "store.js"},
	} {
		r.set(c.conv, c.read)
		p.open(c.route)
		p.settled()
		p.until(c.host+": from the read", liveSays(c.readVerb, c.readSays), uiWait)
		p.activity(c.conv, c.event)
		p.until(c.host+": from an event", liveSays(c.eventVerb, c.eventSay), uiWait)
		p.activity(c.conv, map[string]any{"kind": "thinking"})
		p.until(c.host+": thinking", liveSays("思考中", ""), uiWait)
		p.activity(c.conv, map[string]any{"kind": "working"})
		p.until(c.host+": working", liveSays("正在规划下一步", ""), uiWait)
		r.set(c.conv, nil)
		p.activity(c.conv, nil)
		p.until(c.host+": null ends it", liveGone, uiWait)
	}
	p.clean("live line of each host")
}

// A cold thread has only its list row while the first read is in flight.
// An older node never gives activity, even in that first read.
func TestPWAMoltenFirstActivity(t *testing.T) {
	p := pairedHostsPage(t)
	const cold = "c-cold"
	p.rig.mu.Lock()
	p.rig.history[cold] = newUIHistory().bubbles[uiConv]
	p.rig.mu.Unlock()
	p.lookList("conversations.list", func() []map[string]any {
		return []map[string]any{{"id": cold, "source": "molten", "title": "Synthetic cold conversation", "updated_at": time.Now().UnixMilli(), "generating": true, "activity": map[string]any{"kind": "working"}}}
	})
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	defer release()
	p.lookRead("conversation.read", func(string) map[string]any {
		select {
		case <-gate:
		case <-time.After(2 * uiWait):
			t.Error("first read not released")
		}
		return map[string]any{"source": "molten", "generating": true}
	})
	p.navigate(p.url + "?cold=1#/")
	p.until("Molten list before read", `document.querySelector('#conv-list a[data-host="cursor-molten"] .activity-verb')?.textContent === "处理中"`, uiWait)
	p.eval(`(location.hash = "#/c/` + cold + `", true)`)
	p.until("Molten without thread cache", `!!document.getElementById("live") && !document.querySelector("#thread .bubble") && `+liveSays("处理中", ""), uiWait)
	release()
	p.settled()
	p.until("generating flag alone", liveSays("处理中", ""), uiWait)
	p.clean("Molten first read")
}

func TestPWAMoltenPhaseIsolation(t *testing.T) {
	p := pairedHostsPage(t)
	r := installNowReads(p)
	r.set(hostCodexA, toolActivity("shell", "synthetic build"))
	p.open("#/codex/" + hostCodexA)
	p.settled()
	p.until("Codex tool", liveSays("正在运行", "synthetic build"), uiWait)
	for _, kind := range []string{"replying", "summarizing"} {
		p.activity(hostCodexA, map[string]any{"kind": kind})
	}
	// This later event puts an observable marker after both foreign events.
	p.emit(hostCodexA, map[string]any{"type": "codex", "reply": "synthetic marker"})
	p.until("no foreign phase or finished tool", `document.querySelector("#tail [data-draft]")?.textContent === "synthetic marker" && !document.querySelector("#tail .bubble.tool") && `+liveSays("正在运行", "synthetic build"), uiWait)
	p.clean("Molten phases stay with their host")
}

func TestPWAMoltenLiveProgress(t *testing.T) {
	p := pairedHostsPage(t)
	out := screenshotDir(t)
	r := installNowReads(p)
	p.lookRead("conversation.read", func(id string) map[string]any {
		return map[string]any{"source": "molten", "activity": r.of(id)}
	})
	shell := toolActivity("Shell", "运行项目测试")
	wait := toolActivity("Await", "shell (up to 240s)")
	hold := make(chan chan struct{}, 1)
	entered := make(chan struct{}, 1)
	p.lookList("conversations.list", func() []map[string]any {
		a := r.of(uiConv)
		select {
		case gate := <-hold:
			entered <- struct{}{}
			select {
			case <-gate:
			case <-time.After(uiWait):
				t.Error("stale list was not released")
			}
		default:
		}
		return []map[string]any{{
			"id": uiConv, "source": "molten", "title": "检查项目测试", "workspace": "/synthetic/tether",
			"updated_at": time.Now().UnixMilli(), "generating": true, "activity": a,
		}}
	})
	for _, v := range []struct {
		mode string
		w, h int
	}{{"classic", 375, 812}, {"tone", 320, 568}, {"tone", 1280, 800}} {
		r.set(uiConv, shell)
		p.viewport(v.w, v.h)
		p.navigate(fmt.Sprintf("%s?ui=%s&width=%d#/", p.url, v.mode, v.w))
		p.until("Molten list", `document.querySelector('#conv-list a[data-host="cursor-molten"] .activity-details')?.textContent === "运行项目测试"`, uiWait)
		p.open("#/c/" + uiConv)
		p.settled()
		p.until("running command", liveSays("正在运行", "运行项目测试"), uiWait)
		if v.w == 1280 {
			gate := make(chan struct{})
			hold <- gate
			p.click("refresh while running", ".refresh-list", "")
			select {
			case <-entered:
			case <-time.After(uiWait):
				close(gate)
				t.Fatal("no refresh")
			}
			r.set(uiConv, wait)
			p.activity(uiConv, wait)
			p.until("wait overtook the list", liveSays("正在等待终端返回", "最长 240 秒"), uiWait)
			close(gate)
			p.until("old list returned", `document.querySelector(".refresh-list").dataset.state === "success"`, uiWait)
		} else {
			r.set(uiConv, wait)
			p.activity(uiConv, wait)
		}
		p.until("wait bound on both lines", liveSays("正在等待终端返回", "最长 240 秒")+` && document.querySelector('#conv-list .activity-details')?.textContent === "最长 240 秒"`, uiWait)
		p.until("wait fits", still+` && document.documentElement.scrollWidth <= innerWidth && document.getElementById("live").scrollWidth <= document.getElementById("live").clientWidth + 1`, uiWait)
		p.screenshot(filepath.Join(out, fmt.Sprintf("molten-wait-%s-%d.png", v.mode, v.w)), v.w, v.h)
		p.activity(uiConv, toolActivity("Await", "agent"))
		p.until("agent with no bound", liveSays("正在等待子任务完成", ""), uiWait)
		p.activity(uiConv, toolActivity("Read", "/synthetic/tether/main.go"))
		p.until("file after wait", liveSays("正在读取", "main.go"), uiWait)
		for _, phase := range []struct{ kind, verb string }{
			{"thinking", "思考中"}, {"working", "处理中"}, {"summarizing", "正在整理上下文"}, {"replying", "正在回复"},
		} {
			a := map[string]any{"kind": phase.kind}
			r.set(uiConv, a)
			p.activity(uiConv, a)
			p.until(phase.kind+" on both lines", liveSays(phase.verb, "")+` && document.querySelector('#conv-list a[data-host="cursor-molten"] .activity-verb')?.textContent === `+jsonString(phase.verb), uiWait)
		}
		r.set(uiConv, nil)
		p.activity(uiConv, nil)
		p.until("no stale progress", liveGone+` && !document.querySelector('#conv-list .meta.activity')`, uiWait)
	}
	p.clean("Molten progress")
}

// A list row of each host says what its conversation runs, and the cache
// keeps it: opened with the node out of reach, each host's list says it at
// rest.
func TestPWAListRowsSayWhatEachHostRuns(t *testing.T) {
	p := connPage(t)
	now := time.Now().UnixMilli()
	tool := func(name, summary string) map[string]any {
		return map[string]any{"kind": "tool", "name": name, "summary": summary}
	}
	row := func(id, title string, at int64, activity map[string]any) map[string]any {
		r := map[string]any{"id": id, "title": title, "workspace": "/synthetic/tether", "updated_at": at, "status": "completed", "generating": false, "asking": false}
		if activity != nil {
			r["status"], r["generating"], r["activity"] = "generating", true, activity
		}
		return r
	}
	lists := []struct {
		host, action string
		rows         []map[string]any
		said         string // the first row's line: verb|details
	}{
		{"cursor", "conversations.list", []map[string]any{row(uiConv, "Synthetic cursor build", now, tool("Shell", describing)), row("c-beta", "Synthetic cursor quiet", now-60_000, nil)}, "正在运行|" + describing},
		{"codex", "codex.conversations.list", []map[string]any{row(hostCodexA, "Synthetic codex tests", now, tool("exec_command", "go test ./...")), row(hostCodexB, "Synthetic codex quiet", now-60_000, nil)}, "正在运行|go test ./..."},
		{"kiro", "kiro.conversations.list", []map[string]any{row(hostKiroA, "Synthetic kiro thinking", now, map[string]any{"kind": "thinking"}), row(hostKiroB, "Synthetic kiro quiet", now-60_000, nil)}, "思考中|"},
		{"dsh", "dsh.conversations.list", []map[string]any{row(dshNow, "Synthetic dsh edit", now, tool("str_replace_editor", `C:\synthetic\dsh\store.js`))}, "正在编辑|store.js"},
	}
	for _, l := range lists {
		p.lookList(l.action, func() []map[string]any { return l.rows })
	}
	lineOf := `((a) => { const m = a?.querySelector(".meta.activity"); return m ? m.querySelector(".activity-verb").textContent + "|" + m.querySelector(".activity-details").textContent : ""; })(document.querySelector("#conv-list a.conv"))`
	// The second row stays quiet. Parentheses keep || from shorting the length and the first row's line.
	quiet := `(!document.querySelectorAll("#conv-list a.conv")[1] || !document.querySelectorAll("#conv-list a.conv")[1].querySelector(".meta"))`
	p.navigate(p.url + "?rows=1#/")
	for _, l := range lists {
		if l.host != "cursor" {
			p.pickHost(l.host)
		}
		p.until(l.host+": the row says what runs", `document.querySelectorAll("#conv-list a.conv").length === `+fmt.Sprint(len(l.rows))+` && `+lineOf+` === `+jsonString(l.said)+` && `+quiet, uiWait)
	}
	p.eval(`(sessionStorage.setItem("tether.uiblock", "1"), true)`)
	p.navigate(p.url + "?rows=away#/")
	p.until("away: not online", `!`+connIs("online"), uiWait)
	for _, l := range lists {
		p.pickHost(l.host)
		p.until(l.host+": the cached row says what ran", `document.querySelectorAll("#conv-list a.conv").length === `+fmt.Sprint(len(l.rows))+` && `+lineOf+` === `+jsonString(l.said), uiWait)
		p.atRest(l.host + " away")
		var rest string
		p.evalInto(`((m) => parseFloat(getComputedStyle(m).opacity) + "/" + getComputedStyle(m.querySelector(".activity-verb")).animationName + "/" + m.hasAttribute("data-live"))(document.querySelector("#conv-list a.conv .meta.activity"))`, &rest)
		if rest != "0.5/none/true" {
			t.Errorf("%s away: the cached row's line stands %s; want at rest (0.5, no animation, data-live)", l.host, rest)
		}
	}
	p.clean("list rows of each host")
}

// What it looks like, at 375 px in both schemes: the list with two hosts
// working (the tabs' marks, the rows' lines), and a conversation whose live
// line is a running Shell call with a long description.
func TestPWAActivityScreenshots(t *testing.T) {
	p := pairedHostsPage(t)
	out := screenshotDir(t)
	t.Logf("screenshots: %s", out)
	s := installHostsStatus(p)
	s.set(map[string]hostCounts{"codex": {Generating: 2}, "kiro": {Generating: 1}})
	r := installNowReads(p)
	now := time.Now().UnixMilli()
	p.lookList("codex.conversations.list", func() []map[string]any {
		return []map[string]any{
			{"id": hostCodexA, "title": "Synthetic: build abc1234 for three platforms", "workspace": "/synthetic/tether", "updated_at": now, "status": "generating", "generating": true, "asking": false, "activity": map[string]any{"kind": "tool", "name": "exec_command", "summary": describing}},
			{"id": hostCodexB, "title": "Synthetic: tidy the relay's logs", "workspace": "/synthetic/tether", "updated_at": now - 3*60_000, "status": "generating", "generating": true, "asking": false, "activity": map[string]any{"kind": "thinking"}},
			{"id": "019e0000-0000-7000-8000-00000000000e", "title": "Synthetic: release notes", "workspace": "/synthetic/tether", "updated_at": now - 50*60_000, "status": "completed", "generating": false, "asking": false},
		}
	})
	shot := func(name string) {
		t.Helper()
		for _, scheme := range []string{"light", "dark"} {
			p.scheme(scheme)
			p.viewport(375, 812)
			p.eval(`new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(() => r(true))))`)
			p.pinShimmer()
			p.screenshot(filepath.Join(out, fmt.Sprintf("activity-%s-375-%s.png", name, scheme)), 375, 812)
		}
		p.scheme("light")
	}

	p.viewport(375, 812)
	p.navigate(p.url + "?shots=1#/")
	p.until("the Cursor list", `document.querySelectorAll("#conv-list a.conv").length === 3`, uiWait)
	p.pickHost("codex")
	p.until("the Codex list, two working", `document.querySelectorAll("#conv-list .meta.activity").length === 2`, uiWait)
	p.until("the marks", marks("2", "1", "", ""), uiWait)
	shot("list")

	shell := map[string]any{"kind": "tool", "name": "Shell", "summary": "Build abc1234 for three platforms, run the relay tests against the staging relay, then check relay-demo's service and its logs"}
	p.lookList("conversations.list", func() []map[string]any {
		return []map[string]any{
			{"id": uiConv, "title": "Synthetic alpha title", "workspace": filepath.Join("synthetic", "alpha"), "updated_at": now, "status": "generating", "generating": true, "asking": false, "activity": shell},
			{"id": "c-beta", "title": "Synthetic beta title", "workspace": "", "updated_at": now - 2*3600_000, "status": "aborted", "generating": false, "asking": false},
		}
	})
	r.set(uiConv, shell)
	p.eval(`(location.hash = "#/", true)`)
	p.pickHost("cursor")
	p.until("the Cursor row at work", `!!document.querySelector('#conv-list a[href="#/c/`+uiConv+`"] .meta.activity')`, uiWait)
	p.open("#/c/" + uiConv)
	p.settled()
	p.until("the running Shell call", `document.querySelector("#live .activity-verb")?.textContent === "正在运行" && document.querySelector("#live .activity-details")?.textContent.startsWith("Build abc1234 for three platforms, run")`, uiWait)
	p.eval(`((s) => { s.scrollTop = s.scrollHeight; return true; })(document.querySelector(".conversation-scroll"))`)
	shot("live-shell")
	p.viewport(390, 844)
	p.clean("activity screenshots")
}
