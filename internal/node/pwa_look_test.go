//go:build uicheck

package node

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/protocol"
)

// The page looks like Cursor's chat and says what runs the way Cursor does:
// Cursor 3.23.12's numbers for the user message, the input and an activity
// row (a verb a step brighter than its details, the verb alone shimmering
// while the work is in progress), the live line at the end of a thread for
// all four hosts, send turning into stop, and the mark of a working
// conversation in the list. Every text here is made up.

const lookRunning = "Build abc1234 for three platforms; check relay-demo"

// lookThread is a made-up conversation with everything a thread shows: a
// question, answers, two single tool calls, a run of nine and a run of
// three: eighteen bubbles. Cursor's is in its history's tool names (three
// reads and six commands, then a read, a search and a command); Codex's in
// what the node's rollout reader names its items (commands, an edit, a web
// search).
func lookThread(host string) []db.Bubble {
	now := time.Now().UnixMilli()
	var out []db.Bubble
	add := func(role, text string, tool *db.ToolCall) {
		out = append(out, db.Bubble{ID: fmt.Sprintf("b%d", len(out)+1), RowID: int64(len(out) + 1), Role: role, Text: text, CreatedAt: now - int64(90-len(out))*1000, Tool: tool})
	}
	call := func(name, summary string) {
		add("tool", "", &db.ToolCall{Name: name, Summary: summary, Status: "completed"})
	}
	add("user", "Synthetic request: build abc1234 for the three platforms, then check relay-demo.", nil)
	add("assistant", "Synthetic answer: I will read the build script first, then run the three builds.", nil)
	targets := []string{"windows/amd64", "darwin/arm64", "linux/amd64"}
	if host == "codex" {
		call("shell", "sed -n 1,80p scripts/build.ps1")
		call("shell", "git status --short")
		add("assistant", "Synthetic answer: the tree is clean, so the builds can start.", nil)
		for _, target := range targets {
			call("shell", "go build -o dist/"+target+" ./cmd/tether")
			call("shell", "go vet ./... # "+target)
			call("shell", "go test ./... # "+target)
		}
		add("assistant", "Synthetic answer: all three builds passed. Checking relay-demo next.", nil)
		call("edit", "relay.toml")
		call("web_search", "systemd unit listen address")
		call("shell", "ssh relay-demo systemctl status tether-relay")
		return out
	}
	call("read_file", "/synthetic/tether/scripts/build.ps1")
	call("run_terminal_cmd", "git status --short")
	add("assistant", "Synthetic answer: the tree is clean, so the builds can start.", nil)
	for i := range 3 {
		call("read_file", fmt.Sprintf("/synthetic/tether/cmd/tether/platform_%d.go", i))
	}
	for _, target := range targets {
		call("run_terminal_cmd", "go build -o dist/"+target+" ./cmd/tether")
		call("run_terminal_cmd", "go vet ./... # "+target)
	}
	add("assistant", "Synthetic answer: all three builds passed. Checking relay-demo next.", nil)
	call("read_file", "/synthetic/tether/deploy/relay.toml")
	call("grep_search", "listen")
	call("run_terminal_cmd", "ssh relay-demo systemctl status tether-relay")
	return out
}

// lookHistory is Cursor's made-up history with lookThread as its first
// conversation.
func lookHistory() *uiHistory {
	h := newUIHistory()
	h.bubbles[uiConv] = lookThread("cursor")
	return h
}

// lookRead makes a host's read answer from the rig's history with more
// fields beside the page (the node's activity, a generating flag).
func (p *hostsPage) lookRead(action string, extra func(id string) map[string]any) {
	p.n.Handle(action, func(_ context.Context, _ Caller, raw json.RawMessage) (any, error) {
		var a struct {
			ID          string `json:"id"`
			AfterRowID  int64  `json:"after_rowid"`
			BeforeRowID int64  `json:"before_rowid"`
			Limit       int    `json:"limit"`
		}
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, err
		}
		p.rig.mu.Lock()
		bubbles, ok := p.rig.history[a.ID]
		p.rig.mu.Unlock()
		if !ok {
			return nil, protocol.NewError(protocol.CodeBadRequest, "no such conversation")
		}
		page := readWindow(bubbles, a.AfterRowID, a.BeforeRowID, a.Limit)
		out := map[string]any{"bubbles": page.Bubbles, "next_after_rowid": page.NextAfterRowID}
		if page.NextBeforeRowID != 0 {
			out["next_before_rowid"] = page.NextBeforeRowID
		}
		for k, v := range extra(a.ID) {
			out[k] = v
		}
		return out, nil
	})
}

// lookList makes a host's list answer rows as given: a node that reports
// activity puts it on a working row.
func (p *hostsPage) lookList(action string, rows func() []map[string]any) {
	p.n.Handle(action, func(context.Context, Caller, json.RawMessage) (any, error) { return rows(), nil })
}

// scheme switches the colour scheme and waits for the colour transitions it
// starts (a computed colour read mid-way is neither palette's).
func (p *hostsPage) scheme(name string) {
	p.t.Helper()
	p.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": name}}})
	p.eval(`new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(() => r(true))))`)
	p.until(name+" colours settled", `document.getAnimations().every((a) => !(a instanceof CSSTransition))`, uiWait)
}

// settled waits until the open thread shows what the node just read (a
// cached thread is painted first): only what happens after that read is a
// step of the turn under way.
func (p *hostsPage) settled() {
	p.t.Helper()
	p.until("the thread is read", `document.getElementById("thread")?.dataset.loaded === "true"`, uiWait)
}

// activity is the node's word of what a conversation does now.
func (p *hostsPage) activity(conv string, a any) {
	p.t.Helper()
	p.emit(conv, map[string]any{"type": "activity", "activity": a})
}

func toolActivity(name, summary string) map[string]any {
	return map[string]any{"kind": "tool", "name": name, "summary": summary}
}

// liveSays is a condition: the live line shows, in progress, with this verb
// and these details.
func liveSays(verb, details string) string {
	return `((l) => !l.hidden && l.hasAttribute("data-live") && l.hasAttribute("data-loading") && l.querySelector(".activity-verb").textContent === ` + jsonString(verb) + ` && l.querySelector(".activity-details").textContent === ` + jsonString(details) + `)(document.getElementById("live"))`
}

const liveGone = `((l) => l.hidden && !l.hasAttribute("data-live") && !l.hasAttribute("data-loading"))(document.getElementById("live"))`

// lookStylesJS reads the computed styles the reference gives numbers for.
// A colour is [r, g, b, a], whatever form the browser computes it in.
const lookStylesJS = `(() => {
  const cs = (e, pseudo) => getComputedStyle(e, pseudo || null);
  const q = (s) => document.querySelector(s);
  const color = (s) => {
    let m = /^rgba?\(([^)]+)\)$/.exec(s);
    if (m) { const p = m[1].split(/[\s,\/]+/).map(Number); return [p[0], p[1], p[2], p.length > 3 ? p[3] : 1]; }
    m = /^color\(srgb ([^)]+)\)$/.exec(s);
    if (m) { const p = m[1].split(/[\s\/]+/).map(Number); return [Math.round(p[0] * 255), Math.round(p[1] * 255), Math.round(p[2] * 255), p.length > 3 ? Math.round(p[3] * 100) / 100 : 1]; }
    return [s];
  };
  const font = (c) => c.fontSize + "/" + c.lineHeight + "/" + c.fontWeight;
  const box = (e) => e.getBoundingClientRect();
  const user = q("#thread .bubble.user"), assistant = q("#thread .bubble.assistant"), thread = q("#thread");
  const row = q("#thread > .bubble.tool"), run = q("#thread details.tool-run > summary"), live = q("#live");
  const composer = q(".composer"), field = q("#msg"), send = q(".composer .send-button");
  const words = (r) => ({
    display: cs(r).display, gap: cs(r).columnGap, font: font(cs(r)), height: Math.round(box(r).height), border: cs(r).borderTopWidth + "/" + cs(r).borderBottomWidth,
    bg: color(cs(r).backgroundColor), wrap: cs(r).whiteSpace, verb: color(cs(r.querySelector(".activity-verb")).color), details: color(cs(r.querySelector(".activity-details")).color),
    verbAnimation: cs(r.querySelector(".activity-verb")).animationName, detailsAnimation: cs(r.querySelector(".activity-details")).animationName,
    verbWeight: cs(r.querySelector(".activity-verb")).fontWeight, ellipsis: cs(r.querySelector(".activity-details")).textOverflow, tap: cs(r, "::after").height,
  });
  const lv = cs(live.querySelector(".activity-verb"));
  const u = cs(user), a = cs(assistant), c = cs(composer), f = cs(field);
  return {
    user: { radius: u.borderTopLeftRadius, padding: u.padding, border: u.borderTopWidth + " " + u.borderTopStyle, borderColor: color(u.borderTopColor), bg: color(u.backgroundColor), font: font(u), color: color(u.color), align: u.alignSelf, blur: u.backdropFilter, shadow: u.boxShadow, right: Math.round(box(thread).right - box(user).right), room: Math.round(box(thread).width - box(user).width) },
    assistant: { font: font(a), color: color(a.color), bg: color(a.backgroundColor), padding: a.padding, border: a.borderTopWidth },
    gap: cs(thread).rowGap,
    row: words(row), run: words(run), live: words(live),
    chevron: !!run.querySelector(".icon-chevron"),
    shimmer: { name: lv.animationName, duration: lv.animationDuration, timing: lv.animationTimingFunction, count: lv.animationIterationCount, size: lv.backgroundSize, clip: lv.webkitBackgroundClip || lv.backgroundClip, fill: color(lv.webkitTextFillColor), stops: [...lv.backgroundImage.matchAll(/\/ ([0-9.]+)\) ([0-9]+)%/g)].map((m) => m[1] + "@" + m[2]), angle: lv.backgroundImage.startsWith("linear-gradient(90deg, ") },
    composer: { radius: c.borderTopLeftRadius, border: c.borderTopWidth + " " + c.borderTopStyle, borderColor: color(c.borderTopColor), bg: color(c.backgroundColor), blur: c.backdropFilter, shadow: c.boxShadow, field: font(f), fieldPadding: f.padding, fieldColor: color(f.color), height: Math.round(box(composer).height) },
    send: { hit: [send.offsetWidth, send.offsetHeight], circle: [cs(send, "::before").width, cs(send, "::before").height], insideRight: Math.round(box(composer).right - box(send).right + 8), insideBottom: Math.round(box(composer).bottom - box(send).bottom + 8) },
    canvas: color(cs(document.body).backgroundColor), chrome: color(cs(q(".bar")).backgroundColor), ink: color(cs(document.body).color),
    family: cs(document.body).fontFamily,
  };
})()`

// lookTapsJS measures the tap targets of the rows on show (tool rows, the
// lines of runs and thoughts, the live line not being one): how many reach
// over another row's line, and the height of the smallest.
const lookTapsJS = `(() => {
  const rows = [...document.querySelectorAll("#thread .bubble.tool, #thread summary.activity, #tail .bubble.tool, #tail summary.activity")].filter((e) => e.checkVisibility());
  const reach = rows.map((e) => { const r = e.getBoundingClientRect(), c = getComputedStyle(e, "::after"); return { top: r.top + parseFloat(c.top), bottom: r.bottom - parseFloat(c.bottom), line: [r.top, r.bottom] }; });
  let overlaps = 0, least = 1e9;
  reach.forEach((a, i) => {
    least = Math.min(least, a.bottom - a.top);
    reach.forEach((b, j) => { if (i !== j && a.top < b.line[1] - 0.01 && a.bottom > b.line[0] + 0.01) overlaps += 1; });
  });
  return { rows: rows.length, overlaps, least };
})()`

type lookWords struct {
	Display, Gap, Font, Border, Wrap string
	Height                           int
	Bg, Verb, Details                []any
	VerbAnimation, DetailsAnimation  string
	VerbWeight, Ellipsis, Tap        string
}

type lookStyles struct {
	User struct {
		Radius, Padding, Border, Font, Align, Blur, Shadow string
		BorderColor, Bg, Color                             []any
		Right, Room                                        int
	}
	Assistant struct {
		Font, Padding, Border string
		Color, Bg             []any
	}
	Gap            string
	Row, Run, Live lookWords
	Chevron        bool
	Shimmer        struct {
		Name, Duration, Timing, Count, Size, Clip string
		Angle                                     bool
		Fill                                      []any
		Stops                                     []string
	}
	Composer struct {
		Radius, Border, Blur, Shadow, Field, FieldPadding string
		BorderColor, Bg, FieldColor                       []any
		Height                                            int
	}
	Send struct {
		Hit                       []int
		Circle                    []string
		InsideRight, InsideBottom int
	}
	Canvas, Chrome, Ink []any
	Family              string
}

func rgba(r, g, b int, a float64) []any {
	return []any{float64(r), float64(g), float64(b), a}
}

func TestPWALookFollowsCursorNumbers(t *testing.T) {
	p := pairedHostsPage(t)
	p.n.SetHistory(lookHistory())
	p.viewport(375, 667)
	p.open("#/c/" + uiConv)
	p.until("the thread", `document.querySelectorAll("#thread .bubble").length === 18 && document.querySelectorAll("#thread details.tool-run").length === 2`, uiWait)
	// a line in progress: the node says a command runs
	p.activity(uiConv, toolActivity("Shell", lookRunning))
	p.until("the live line", liveSays("正在运行", lookRunning), uiWait)

	for _, scheme := range []string{"light", "dark"} {
		p.scheme(scheme)
		base, canvas, chrome := [3]int{20, 20, 20}, rgba(252, 252, 252, 1), rgba(243, 243, 243, 1)
		tint, field := rgba(252, 252, 252, 1), rgba(20, 20, 20, 0.2)
		if scheme == "dark" {
			base, canvas, chrome = [3]int{240, 240, 240}, rgba(24, 24, 24, 1), rgba(20, 20, 20, 1)
			tint, field = rgba(240, 240, 240, 0.04), rgba(240, 240, 240, 0.08)
		}
		level := func(a float64) []any { return rgba(base[0], base[1], base[2], a) }
		// dark lifts the quaternary level to 50%: 36% on #181818 is under 4.5:1
		quaternary := 0.36
		if scheme == "dark" {
			quaternary = 0.5
		}
		var got lookStyles
		p.evalInto(lookStylesJS, &got)
		check := func(what string, have, want any) {
			t.Helper()
			if !reflect.DeepEqual(have, want) {
				t.Errorf("%s: %s is %v, want %v", scheme, what, have, want)
			}
		}
		// the tokens: canvas, chrome, primary text, Glass list-dot colours and size
		check("canvas", got.Canvas, canvas)
		check("chrome (the header bar)", got.Chrome, chrome)
		check("primary text", got.Ink, level(1))
		var dots struct {
			Accent, Yellow, Red, ListDot, Slot string
		}
		p.evalInto(`(() => { const s = getComputedStyle(document.documentElement); return { accent: s.getPropertyValue("--cursor-accent").trim(), yellow: s.getPropertyValue("--cursor-yellow").trim(), red: s.getPropertyValue("--cursor-red").trim(), listDot: s.getPropertyValue("--cursor-list-dot").trim(), slot: s.getPropertyValue("--cursor-list-dot-slot").trim() }; })()`, &dots)
		wantAccent := "#2778C1"
		if scheme == "dark" {
			wantAccent = "#599CE7"
		}
		check("list unread (accent)", dots.Accent, wantAccent)
		check("list ask (yellow)", dots.Yellow, "#F1B467")
		check("list error (red)", dots.Red, "#FC6B83")
		check("list dot size", dots.ListDot, "6px")
		check("list dot slot", dots.Slot, "14px")
		// newer Chromium reports BlinkMacSystemFont as "system-ui" and flex-end as flow-end
		family := strings.Replace(got.Family, `"system-ui"`, "BlinkMacSystemFont", 1)
		if !strings.HasPrefix(family, `-apple-system, BlinkMacSystemFont, "Segoe UI", "PingFang SC", "Microsoft YaHei"`) {
			t.Errorf("%s: the font stack is %s; want Cursor's three, then the CJK fallbacks", scheme, got.Family)
		}
		// the user message: radius 12, 8px 10px, a hairline at the 12%% stroke, the input tint, 14/22, right, fit to its text, blur and the small shadow
		u := got.User
		check("user bubble radius", u.Radius, "12px")
		check("user bubble padding", u.Padding, "8px 10px")
		check("user bubble border", u.Border, "1px solid")
		check("user bubble border colour", u.BorderColor, level(0.12))
		check("user bubble fill", u.Bg, tint)
		check("user bubble type", u.Font, "14px/22px/400")
		check("user bubble text", u.Color, level(1))
		check("user bubble side", strings.Replace(u.Align, "flow-end", "flex-end", 1), "flex-end")
		check("user bubble blur", u.Blur, "blur(10px)")
		check("user bubble shadow", u.Shadow, "rgba(0, 0, 0, 0.05) 0px 1px 2px 0px")
		if u.Right != 0 || u.Room < 32 {
			t.Errorf("%s: the user bubble ends %d px from the right edge and leaves %d px beside it; want 0 and at least 32 (fit-content, Cursor's inset)", scheme, u.Right, u.Room)
		}
		// the assistant's text: no bubble
		check("assistant type", got.Assistant.Font, "14px/22px/400")
		check("assistant text", got.Assistant.Color, level(1))
		check("assistant fill", got.Assistant.Bg, rgba(0, 0, 0, 0))
		check("assistant padding", got.Assistant.Padding, "0px")
		check("assistant border", got.Assistant.Border, "0px")
		check("gap between blocks", got.Gap, "16px")
		// an activity row: a flex row, gap 4, 14/22, weight 400, no box, no fixed height, one line; verb 60%, details 36%
		for name, r := range map[string]lookWords{"a tool row": got.Row, "a run's line": got.Run, "the live line": got.Live} {
			check(name+" display", r.Display, "flex")
			check(name+" gap", r.Gap, "4px")
			check(name+" type", r.Font, "14px/22px/400")
			check(name+" verb weight", r.VerbWeight, "400")
			check(name+" height", r.Height, 22)
			check(name+" border", r.Border, "0px/0px")
			check(name+" fill", r.Bg, rgba(0, 0, 0, 0))
			check(name+" on one line", r.Wrap+" "+r.Ellipsis, "nowrap ellipsis")
			check(name+" details colour", r.Details, level(quaternary))
			check(name+" details animation", r.DetailsAnimation, "none")
		}
		check("a tool row's verb colour", got.Row.Verb, level(0.6))
		check("a run's verb colour", got.Run.Verb, level(0.6))
		check("a finished row's verb animation", got.Row.VerbAnimation+" "+got.Run.VerbAnimation, "none none")
		// a row's tap target reaches past its 22 px line: 8 px towards a message, 2 px towards another row
		check("a tool row's tap height (a message above, a row below)", got.Row.Tap, "32px")
		check("a run's tap height (messages around it)", got.Run.Tap, "38px")
		if !got.Chevron {
			t.Errorf("%s: a run's line has no chevron", scheme)
		}
		// Cursor's shimmer, on the verb of the line in progress only
		s := got.Shimmer
		check("shimmer animation", s.Name+" "+s.Duration+" "+s.Timing+" "+s.Count, "activity-shimmer 1s linear infinite")
		check("shimmer size", s.Size, "200% 100%")
		check("shimmer clip", s.Clip, "text")
		check("shimmer text fill", s.Fill, rgba(0, 0, 0, 0))
		check("shimmer gradient runs left to right (90deg)", s.Angle, true)
		// base = the 60% colour at 60% (36% of the text colour), highlight = the 74% level
		check("shimmer stops", s.Stops, []string{"0.36@0", "0.36@25", "0.74@60", "0.36@75", "0.36@100"})
		check("the live line's verb animation", got.Live.VerbAnimation, "activity-shimmer")
		// the input: the bubble's surface
		c := got.Composer
		check("input radius", c.Radius, "12px")
		check("input border", c.Border, "1px solid")
		check("input border colour", c.BorderColor, field)
		check("input fill", c.Bg, tint)
		check("input blur", c.Blur, "blur(10px)")
		check("input shadow", c.Shadow, "rgba(0, 0, 0, 0.05) 0px 1px 2px 0px")
		check("input type", c.Field, "14px/22px/400")
		check("input padding", c.FieldPadding, "8px 10px")
		check("input text", c.FieldColor, level(1))
		if c.Height > 76 {
			t.Errorf("%s: Cursor's input (a line of text over its row of controls) is %d px high, want at most 76", scheme, c.Height)
		}
		// send: 28 px to the eye inside the surface at its lower right, 44 px to the finger
		check("send touch target", got.Send.Hit, []int{44, 44})
		check("send circle", got.Send.Circle, []string{"28px", "28px"})
		if got.Send.InsideRight < 4 || got.Send.InsideRight > 8 || got.Send.InsideBottom < 4 || got.Send.InsideBottom > 8 {
			t.Errorf("%s: the send circle sits %d px from the input's right edge and %d px from its bottom; want 4 to 8 (inside, at the lower right)", scheme, got.Send.InsideRight, got.Send.InsideBottom)
		}
	}
	p.scheme("light")

	// focus strengthens the input's hairline
	p.eval(`(document.getElementById("msg").focus(), true)`)
	p.until("a stronger hairline on focus", `getComputedStyle(document.querySelector(".composer")).borderTopColor.includes("0.36")`, uiWait)
	p.eval(`(document.getElementById("msg").blur(), true)`)

	// reduced motion: no gradient, no animation, the verb in its plain colour
	p.eval(`(document.documentElement.dataset.motion = "reduce", true)`)
	p.until("no shimmer under reduced motion", `((c) => c.animationName === "none" && c.backgroundImage === "none" && c.webkitTextFillColor === c.color && c.color.includes("0.6"))(getComputedStyle(document.querySelector("#live .activity-verb")))`, uiWait)
	p.eval(`(document.documentElement.dataset.motion = "full", true)`)
	p.until("the shimmer is back", `getComputedStyle(document.querySelector("#live .activity-verb")).animationName === "activity-shimmer"`, uiWait)

	// the line reads as Cursor's: no tool name in mono, no status in parentheses
	var lines []string
	p.evalInto(`[...document.querySelectorAll("#thread > .bubble.tool, #thread details.tool-run > summary")].map((r) => r.querySelector(".activity-verb").textContent + "|" + r.querySelector(".activity-details").textContent)`, &lines)
	if want := []string{"已读取|build.ps1", "已运行|git status --short", "已查看|3 个文件，运行 6 条命令", "已查看|relay.toml，1 次搜索，运行 1 条命令"}; !reflect.DeepEqual(lines, want) {
		t.Errorf("the thread's lines are %q, want %q", lines, want)
	}
	if strings.Contains(strings.Join(lines, " "), "(completed)") {
		t.Errorf("a line still carries its status: %q", lines)
	}
	p.until("no mono tool name", `!document.querySelector("#thread .bubble.tool .mono")`, uiWait)

	// a run opens to its rows, its chevron turning; a row opens to the whole of what it worked on
	p.click("open the run", "#thread details.tool-run > summary", "")
	p.until("the run is open", `((d) => d.open && d.querySelectorAll(".bubble.tool").length === 9 && getComputedStyle(d.querySelector("summary .icon-chevron")).transform !== "none")(document.querySelector("#thread details.tool-run"))`, uiWait)
	// the tap targets of rows that stand close never reach over each other's line, and none is under 26 px
	var taps struct {
		Rows, Overlaps int
		Least          float64
	}
	p.evalInto(lookTapsJS, &taps)
	if taps.Rows != 13 || taps.Overlaps != 0 || taps.Least < 26 {
		t.Errorf("tap targets of the %d rows on show: %d reach over another row's line, the smallest is %.0f px high; want 13 rows, none, at least 26", taps.Rows, taps.Overlaps, taps.Least)
	}
	p.click("open a row", "#thread details.tool-run .bubble.tool", "")
	p.until("the row says the whole path", `((r) => r.classList.contains("open") && r.getAttribute("aria-expanded") === "true" && getComputedStyle(r.querySelector(".activity-full")).display !== "none" && r.querySelector(".activity-full").textContent === "/synthetic/tether/cmd/tether/platform_0.go" && getComputedStyle(r.querySelector(".activity-details")).display === "none")(document.querySelector("#thread details.tool-run .bubble.tool"))`, uiWait)
	p.click("close the row", "#thread details.tool-run .bubble.tool", "")
	p.click("close the run", "#thread details.tool-run > summary", "")
	p.until("closed again", `!document.querySelector("#thread details.tool-run").open`, uiWait)

	// a failed call is Cursor's bare imperative and "attempted"; what it tried is on the row once opened, and in its title
	more := lookHistory()
	more.bubbles[uiConv] = append(more.bubbles[uiConv],
		db.Bubble{ID: "b19", RowID: 19, Role: "assistant", Text: "Synthetic answer: one more check.", CreatedAt: time.Now().UnixMilli()},
		db.Bubble{ID: "b20", RowID: 20, Role: "tool", CreatedAt: time.Now().UnixMilli(), Tool: &db.ToolCall{Name: "run_terminal_cmd", Summary: "go test ./internal/relay/", Status: "error"}})
	p.n.SetHistory(more)
	p.activity(uiConv, nil)
	hook(t, p.n, "stop", `{"conversation_id":"c-alpha","generation_id":"g1","status":"completed","loop_count":0}`)
	failed := `[...document.querySelectorAll("#thread > .bubble.tool")].pop()`
	p.until("the failed call", `((r) => r.hasAttribute("data-failed") && r.querySelector(".activity-verb").textContent === "运行" && r.querySelector(".activity-details").textContent === "没成功" && r.title === "go test ./internal/relay/")(`+failed+`)`, 3*uiWait)
	p.eval(`(` + failed + `.click(), true)`)
	p.until("what failed, once opened", `((r) => getComputedStyle(r.querySelector(".activity-full")).display !== "none" && r.querySelector(".activity-full").textContent === "go test ./internal/relay/" && getComputedStyle(r.querySelector(".activity-details")).display !== "none")(`+failed+`)`, uiWait)
	p.until("the line went with the turn", liveGone, uiWait)

	// nothing sideways at 320, every control still a 44 px target
	for _, size := range [][2]int{{320, 568}, {375, 667}} {
		p.viewport(size[0], size[1])
		for _, issue := range p.layout(size[0]) {
			t.Errorf("conversation at %d px: %s", size[0], issue)
		}
	}
	p.viewport(390, 844)
	p.clean("look: numbers")
}

func TestPWALiveLineSaysWhatRuns(t *testing.T) {
	p := pairedHostsPage(t)
	const filler = "正在规划下一步"
	genShown := `!document.getElementById("gen-bar").hidden`
	tail := func(sel string) string { return `document.querySelectorAll("#tail ` + sel + `").length` }

	// Cursor, from a node that says no more than its hooks: each finished step joins the turn's steps, the
	// live line says the agent works on, and all of it goes with the turn
	p.open("#/c/" + uiConv)
	p.settled()
	p.until("idle", liveGone+` && document.getElementById("gen-bar").hidden`, uiWait)
	hook(t, p.n, "afterAgentThought", `{"conversation_id":"c-alpha","generation_id":"g1","text":"synthetic thought text","duration_ms":3000}`)
	p.until("Cursor: working", liveSays(filler, "")+` && `+genShown, uiWait)
	p.until("Cursor: Thought 3s", `((t) => !!t && !t.open && t.querySelector(".activity-verb").textContent === "思考了" && t.querySelector(".activity-details").textContent === "3 秒" && getComputedStyle(t.querySelector(".activity-verb")).animationName === "none")(document.querySelector("#tail details.thought"))`, uiWait)
	p.click("open the thought", "#tail details.thought > summary", "")
	p.until("the thought's text", `((t) => t.open && t.querySelector(".thought-text").textContent === "synthetic thought text")(document.querySelector("#tail details.thought"))`, uiWait)
	hook(t, p.n, "postToolUse", `{"conversation_id":"c-alpha","generation_id":"g1","tool_name":"Shell","tool_input":{"command":"go test ./..."}}`)
	p.until("Cursor: the finished command is a step", `((r) => !!r && r.querySelector(".activity-verb").textContent === "已运行" && r.querySelector(".activity-details").textContent === "go test ./...")(document.querySelector("#tail .bubble.tool"))`, uiWait)
	hook(t, p.n, "afterAgentResponse", `{"conversation_id":"c-alpha","generation_id":"g1","text":"synthetic reply while the turn goes on"}`)
	p.until("Cursor: the reply shows as assistant text", `((b) => !!b && b.textContent === "synthetic reply while the turn goes on" && getComputedStyle(b).fontSize === "14px" && getComputedStyle(b).lineHeight === "22px")(document.querySelector("#tail .bubble.assistant"))`, uiWait)
	p.until("Cursor: still working", liveSays(filler, ""), uiWait)
	// the steps stand close under the thread's last row: no tap target reaches over a neighbour's line
	var taps struct {
		Rows, Overlaps int
		Least          float64
	}
	p.evalInto(lookTapsJS, &taps)
	if taps.Rows != 3 || taps.Overlaps != 0 || taps.Least < 26 {
		t.Errorf("tap targets of the %d rows at the end of the thread: %d reach over another row's line, the smallest is %.0f px high; want 3 rows, none, at least 26", taps.Rows, taps.Overlaps, taps.Least)
	}
	// a node that reports what runs: its word replaces the filler, and a hook's step no longer moves the line
	p.activity(uiConv, toolActivity("Shell", lookRunning))
	p.until("Cursor: Running, by the node's word", liveSays("正在运行", lookRunning), uiWait)
	hook(t, p.n, "postToolUse", `{"conversation_id":"c-alpha","generation_id":"g1","tool_name":"Read","tool_input":{"file_path":"/synthetic/a.go"}}`)
	p.until("Cursor: a step more, the line as the node said", tail(".bubble.tool")+` === 2 && `+liveSays("正在运行", lookRunning), uiWait)
	hook(t, p.n, "stop", `{"conversation_id":"c-alpha","generation_id":"g1","status":"completed","loop_count":0}`)
	p.until("Cursor: the line goes with the turn", liveGone+` && document.getElementById("gen-bar").hidden`, uiWait)
	p.until("Cursor: the steps go once the history had its time", `document.getElementById("tail").childElementCount === 0`, 12*time.Second)
	// coming back to the conversation, the node replays those events, seconds old: none shows as a step
	// again (the read holds what the turn saved), and nothing claims to run
	p.eval(`(location.hash = "#/", true)`)
	p.until("the list", `location.hash === "#/" && !!document.getElementById("conv-list")`, uiWait)
	p.open("#/c/" + uiConv)
	p.settled()
	time.Sleep(500 * time.Millisecond) // the replay has arrived
	p.until("Cursor: replayed events add no step", `document.getElementById("tail").childElementCount === 0 && `+liveGone, uiWait)
	if got := p.asked("conversation.send"); got != 0 {
		t.Fatalf("the page sent %d messages by itself", got)
	}

	// Codex, the flag alone (an older node): the filler while it generates, nothing after
	p.open("#/codex/" + hostCodexA)
	p.settled()
	p.until("Codex: idle, send in place", liveGone+` && document.getElementById("stop").hidden && !document.querySelector(".composer .send-button").hidden`, uiWait)
	p.emit(hostCodexA, map[string]any{"type": "codex", "generating": true, "last_rowid": 3})
	p.until("Codex: working", liveSays(filler, "")+` && `+genShown, uiWait)
	// send is stop while the agent works and nothing is typed; with text in the box it is send again
	sendShown := `((s, b) => s.hidden && s.getClientRects().length === 0 && !b.hidden && b.getClientRects().length > 0)(document.getElementById("stop"), document.querySelector(".composer .send-button"))`
	stopShown := `((s, b) => !s.hidden && s.getClientRects().length > 0 && b.hidden && b.getClientRects().length === 0 && s.querySelector(".icon-square") !== null)(document.getElementById("stop"), document.querySelector(".composer .send-button"))`
	p.until("stop in send's place", stopShown, uiWait)
	var same bool
	p.evalInto(`((s, b) => { b.hidden = false; s.hidden = true; const send = b.getBoundingClientRect(); b.hidden = true; s.hidden = false; const stop = s.getBoundingClientRect(); return Math.abs(send.left - stop.left) < 1 && Math.abs(send.top - stop.top) < 1 && stop.width === 44 && stop.height === 44; })(document.getElementById("stop"), document.querySelector(".composer .send-button"))`, &same)
	if !same {
		t.Error("stop does not sit exactly where send does, as a 44 px target")
	}
	p.fill("typing", "#msg", "synthetic words")
	p.until("send again, with text", sendShown, uiWait)
	p.eval(`((m) => { m.value = ""; m.dispatchEvent(new Event("input", { bubbles: true })); return true; })(document.getElementById("msg"))`)
	p.until("stop again, the box empty", stopShown, uiWait)
	p.click("stop", "#stop", "停止")
	p.wantAction("codex.conversation.interrupt", "id", hostCodexA)
	p.emit(hostCodexA, map[string]any{"type": "codex", "generating": false, "last_rowid": 3})
	p.until("Codex: the line goes, send is back", liveGone+` && `+sendShown+` && document.getElementById("gen-bar").hidden`, uiWait)

	// Codex, a node that reports what runs: the tool's verb in progress and its summary, Thinking, the filler,
	// and nothing once the turn ended; what the agent moved on from stays as a finished step
	p.activity(hostCodexA, toolActivity("apply_patch", "main.go"))
	p.until("Codex: Editing main.go", liveSays("正在编辑", "main.go")+` && `+stopShown, uiWait)
	p.activity(hostCodexA, map[string]any{"kind": "thinking"})
	p.until("Codex: Thinking, the edit a finished step", liveSays("思考中", "")+` && ((r) => !!r && r.textContent === "已编辑main.go")(document.querySelector("#tail .bubble.tool"))`, uiWait)
	p.activity(hostCodexA, map[string]any{"kind": "working"})
	p.until("Codex: the filler, the thought a finished step", liveSays(filler, "")+` && document.querySelector("#tail details.thought .activity-verb")?.textContent === "思考了"`, uiWait)
	p.activity(hostCodexA, toolActivity("synthetic_tool", ""))
	p.until("Codex: a tool the table does not have", liveSays("正在运行", "synthetic_tool"), uiWait)
	p.activity(hostCodexA, nil)
	p.until("Codex: nothing once the turn ended", liveGone+` && `+sendShown, uiWait)

	// a conversation opened mid-turn shows its line at once, from the read's own activity
	var midTurn atomic.Bool
	midTurn.Store(true)
	p.lookRead("codex.conversation.read", func(id string) map[string]any {
		if id == hostCodexB && midTurn.Load() {
			return map[string]any{"activity": toolActivity("shell", lookRunning)}
		}
		return map[string]any{"activity": nil}
	})
	p.rig.mu.Lock()
	p.rig.history[hostCodexB] = []db.Bubble{{ID: "u1", RowID: 1, Role: "user", Text: "synthetic codex beta request", CreatedAt: time.Now().UnixMilli()}}
	p.rig.mu.Unlock()
	p.open("#/codex/" + hostCodexB)
	p.until("Codex: mid-turn, by the read", liveSays("正在运行", lookRunning)+` && `+stopShown, uiWait)
	p.until("a lean field is one line across the box", `((c) => { const m = c.querySelector("textarea"), t = m.getBoundingClientRect(), row = c.querySelector(".row").getBoundingClientRect(), box = c.getBoundingClientRect(); return m.value === "" && m.scrollHeight <= m.clientHeight + 1 && t.width >= box.width - 8 && row.top >= t.bottom - 8; })(document.querySelector(".composer.lean"))`, uiWait)
	midTurn.Store(false)
	p.activity(hostCodexB, nil)
	p.until("Codex: ended", liveGone, uiWait)

	// Kiro, the flag alone
	p.open("#/kiro/" + hostKiroA)
	p.until("Kiro: idle", liveGone, uiWait)
	p.emit(hostKiroA, map[string]any{"type": "kiro", "generating": true, "status": "in_progress"})
	p.until("Kiro: working", liveSays(filler, "")+` && `+stopShown, uiWait)
	p.activity(hostKiroA, toolActivity("execute_pwsh", "go test ./..."))
	p.until("Kiro: Running go test", liveSays("正在运行", "go test ./..."), uiWait)
	// The prefix is already in history. Only the new suffix belongs in the draft.
	p.emit(hostKiroA, map[string]any{"type": "kiro", "reply": "synthetic kiro answer with new text"})
	p.activity(hostKiroA, nil)
	p.until("Kiro: the answer grows, the line goes, stop stays", `document.querySelector("#tail .bubble.assistant[data-draft]")?.textContent === " with new text" && `+liveGone+` && `+stopShown, uiWait)
	p.emit(hostKiroA, map[string]any{"type": "kiro", "action": "turn_ended", "stop_reason": "end_turn"})
	p.until("Kiro: the line goes with the turn", liveGone+` && `+sendShown, uiWait)

	// DSH, the flag alone
	const dshConv = "dsh-session-look"
	now := time.Now().UnixMilli()
	p.rig.mu.Lock()
	p.rig.history[dshConv] = []db.Bubble{{ID: "u1", RowID: 1, Role: "user", Text: "synthetic dsh request", CreatedAt: now}}
	p.rig.mu.Unlock()
	p.lookList("dsh.conversations.list", func() []map[string]any {
		return []map[string]any{{"id": dshConv, "title": "Synthetic dsh session", "workspace": "/synthetic/dsh", "updated_at": now, "status": "completed", "generating": false}}
	})
	var dshLive atomic.Bool // DSH's read says whether a turn runs, as the node's own does
	p.lookRead("dsh.conversation.read", func(string) map[string]any { return map[string]any{"generating": dshLive.Load(), "asks": []any{}} })
	p.open("#/dsh/" + dshConv)
	p.until("DSH: idle", liveGone, uiWait)
	dshLive.Store(true)
	p.emit(dshConv, map[string]any{"type": "dsh", "generating": true})
	p.until("DSH: working", liveSays(filler, "")+` && `+stopShown, uiWait)
	p.activity(dshConv, toolActivity("execute", "go build ./..."))
	p.until("DSH: Running go build", liveSays("正在运行", "go build ./..."), uiWait)
	dshLive.Store(false)
	p.emit(dshConv, map[string]any{"type": "dsh", "generating": false, "action": "turn_ended"})
	p.until("DSH: the line goes with the turn", liveGone+` && `+sendShown, uiWait)
	p.clean("look: live line")
}

func TestPWAListMarksWorkingConversations(t *testing.T) {
	p := pairedHostsPage(t)
	// the host tabs count the lists this page loaded only for a node that does not count them itself
	// (pwa_activity_test.go has a node that does)
	installOlderStatus(p)
	p.navigate(p.url + "?look=marks#/")
	p.until("the Cursor list", `document.querySelectorAll("#conv-list a.conv").length === 3`, uiWait)
	now := time.Now().UnixMilli()
	rows := []map[string]any{
		{"id": hostCodexA, "title": "Synthetic codex working", "workspace": "/synthetic/codex-app", "updated_at": now, "status": "generating", "generating": true, "activity": toolActivity("shell", lookRunning)},
		{"id": hostCodexB, "title": "Synthetic codex waiting", "workspace": "/synthetic/codex-app", "updated_at": now - 60_000, "status": "generating", "generating": true, "asking": true},
		{"id": "019e0000-0000-7000-8000-00000000000e", "title": "Synthetic codex working, no more known", "workspace": "/synthetic/codex-lib", "updated_at": now - 120_000, "status": "generating", "generating": true},
		{"id": "019e0000-0000-7000-8000-00000000000f", "title": "Synthetic codex finished", "workspace": "/synthetic/codex-lib", "updated_at": now - 3600_000, "status": "completed", "generating": false},
	}
	p.lookList("codex.conversations.list", func() []map[string]any { return rows })
	p.viewport(375, 667)
	p.pickHost("codex")
	p.until("the Codex list", `document.querySelectorAll("#conv-list a.conv").length === 4`, uiWait)
	row := func(id string) string { return `document.querySelector('#conv-list a[href$="` + id + `"]')` }

	// a working conversation: a small turning mark before its title (Cursor's spinner timing), and what it does under the title
	p.until("the mark", `((a) => { const m = a.querySelector(".title > .work-mark"); if (!m) return false; const c = getComputedStyle(m); return m.hasAttribute("data-live") && m === a.querySelector(".title").firstChild && m.dataset.host === "codex" && m.dataset.indicator === "codex" && c.animationName === "codex-spin" && c.animationDuration === "0.8s" && c.animationTimingFunction === "linear" && c.animationIterationCount === "infinite" && m.offsetWidth > 0 && m.offsetWidth <= 16; })(`+row(hostCodexA)+`)`, uiWait)
	p.until("what it is doing", `((m) => !!m && m.hasAttribute("data-live") && m.querySelector(".activity-verb").textContent === "正在运行" && m.querySelector(".activity-details").textContent === `+jsonString(lookRunning)+` && getComputedStyle(m).fontSize === "12px" && getComputedStyle(m).lineHeight === "16px")(`+row(hostCodexA)+`.querySelector(".meta.activity"))`, uiWait)
	p.until("its title is still its title", row(hostCodexA)+`.querySelector(".title").textContent === "Synthetic codex working"`, uiWait)
	// working with no more known: the mark, and nothing more
	p.until("the mark alone", `((a) => !!a.querySelector(".title > .work-mark") && !a.querySelector(".meta"))(`+row("019e0000-0000-7000-8000-00000000000e")+`)`, uiWait)
	// no static badge for generating anywhere
	p.until("no generating badge", `!document.querySelector("#conv-list .badge.live") && !document.getElementById("conv-list").textContent.includes("生成中")`, uiWait)
	// Compare layout boxes: the spinning circle's bounding rectangle changes with its rotation.
	// One that waits keeps its tag, with no mark, and stands out more than a working one.
	var ask struct {
		Text, Class string
		Mark        bool
		Tag, Sign   float64
	}
	p.evalInto(`((a, w) => { const b = a.querySelector(".badge"), m = w.querySelector(".work-mark"); return { text: b.hidden ? "" : b.textContent, class: b.className, mark: !!a.querySelector(".work-mark"), tag: b.offsetWidth * b.offsetHeight, sign: m.offsetWidth * m.offsetHeight }; })(`+row(hostCodexB)+`, `+row(hostCodexA)+`)`, &ask)
	if ask.Text != "等你回答" || ask.Class != "badge ask" || ask.Mark || ask.Tag < 4*ask.Sign {
		t.Errorf("a waiting conversation: tag %q (%s), turning mark %v, tag area %.0f against the working mark's %.0f; want its tag, no mark, and several times the mark's size", ask.Text, ask.Class, ask.Mark, ask.Tag, ask.Sign)
	}
	p.until("a finished one has neither", `((a) => !a.querySelector(".work-mark") && !a.querySelector(".meta") && a.querySelector(".badge").hidden)(`+row("019e0000-0000-7000-8000-00000000000f")+`)`, uiWait)
	for _, width := range []int{320, 375} {
		p.viewport(width, 667)
		for _, issue := range p.layout(width) {
			t.Errorf("list at %d px: %s", width, issue)
		}
	}
	var heights []int
	p.evalInto(`[...document.querySelectorAll("#conv-list a.conv")].map((a) => Math.round(a.getBoundingClientRect().height))`, &heights)
	for _, h := range heights {
		if h < 44 || h > 68 {
			t.Errorf("a row is %d px high; want 44 to 68", h)
		}
	}

	// reduced motion: a static mark
	p.eval(`(document.documentElement.dataset.motion = "reduce", true)`)
	p.until("a static mark", `getComputedStyle(document.querySelector("#conv-list .work-mark")).animationName === "none" && document.querySelector("#conv-list .work-mark").getClientRects().length > 0`, uiWait)
	p.eval(`(document.documentElement.dataset.motion = "full", true)`)

	// from a node that does not count them, the host's tab carries what its list said: a waiting conversation is
	// the stronger mark
	p.until("Codex's tab", `((t) => !!t && t.dataset.kind === "count" && t.textContent === "2" && !document.querySelector('#list-hosts .host-segment[data-host="kiro"] > .host-mark'))(document.querySelector('#list-hosts .host-segment[data-host="codex"] > .host-mark'))`, uiWait)
	p.pickHost("kiro")
	p.until("the Kiro list", `document.querySelectorAll("#conv-list a.conv").length === 2 && !!document.querySelector('#list-hosts input[value="kiro"]:checked')`, uiWait)
	p.until("Codex's tab still says a look is needed", `document.querySelector('#list-hosts .host-segment[data-host="codex"] > .host-mark')?.textContent === "2"`, uiWait)
	// once nothing waits there, the working mark; once nothing works, none
	rows = rows[2:]
	p.pickHost("codex")
	p.until("the Codex list again", `document.querySelectorAll("#conv-list a.conv").length === 2`, uiWait)
	p.pickHost("kiro")
	p.until("a number for the finished Codex row", `((t) => !!t && t.dataset.kind === "count" && t.textContent === "1" && getComputedStyle(t).animationName === "none")(document.querySelector('#list-hosts .host-segment[data-host="codex"] > .host-mark'))`, uiWait)
	p.n.EmitData(protocol.EventConversationsChanged, "", map[string]any{"host": "codex", "ids": []string{hostCodexA}})
	p.n.EmitData(protocol.EventHostsChanged, "", map[string]any{"hosts": map[string]any{"cursor": map[string]any{"asking": 3}}})
	p.until("later host event was received", `document.querySelector('#list-hosts .host-segment[data-host="cursor"] > .host-mark')?.textContent === "5"`, uiWait)
	p.holds("Codex keeps its last known count while Kiro is selected", `document.querySelector('#list-hosts .host-segment[data-host="codex"] > .host-mark')?.textContent === "1"`)
	for _, theme := range []string{"tone", "classic"} {
		p.eval(`(() => {const target = new URL(location.href); target.searchParams.set("ui", ` + jsonString(theme) + `); location.replace(target); return true;})()`)
		p.until("cached badge restored in "+theme, `document.documentElement.dataset.ui === `+jsonString(theme)+` && `+listHostOn("kiro")+` && document.querySelector('#list-hosts .host-segment[data-host="codex"] > .host-mark')?.textContent === "1"`, uiWait)
	}
	rows = nil
	p.pickHost("codex")
	p.until("a fresh empty list clears the cached badge", `document.querySelectorAll("#conv-list a.conv").length === 0 && !document.querySelector('#list-hosts .host-segment[data-host="codex"] > .host-mark')`, uiWait)
	p.viewport(390, 844)
	p.clean("look: list marks")
}

func TestPWACodexReadReceipts(t *testing.T) {
	page := pairedHostsPage(t)
	page.viewport(655, 824)
	var unread atomic.Bool
	unread.Store(true)
	now := time.Now().UnixMilli()
	page.lookList("codex.conversations.list", func() []map[string]any {
		return []map[string]any{
			{"id": hostCodexA, "title": "Synthetic desktop thread", "updated_at": now, "status": "completed", "unread": unread.Load()},
			{"id": hostCodexB, "title": "Synthetic already read", "updated_at": now - 100, "status": "completed", "unread": false},
		}
	})
	setUnread := func(value bool) {
		unread.Store(value)
		page.n.EmitData(protocol.EventConversationsChanged, "", map[string]any{"host": "codex", "ids": []string{}, "receipts": true})
	}
	const badge = `document.querySelector('#list-hosts .host-segment[data-host="codex"] > .host-mark')`
	const dots = `document.querySelectorAll('#conv-list a[data-host="codex"] .list-dot[data-kind="unread"]').length`
	page.pickHost("codex")
	page.until("only one unread conversation", dots+` === 1 && `+badge+`?.textContent === "1"`, uiWait)
	setUnread(false)
	page.until("read on desktop without changing timestamp", dots+` === 0 && !`+badge, uiWait)
	page.pickHost("kiro")
	setUnread(true)
	page.until("Codex count updates on another tab", listHostOn("kiro")+` && `+badge+`?.textContent === "1"`, uiWait)
	setUnread(false)
	page.until("Codex count clears on another tab", listHostOn("kiro")+` && !`+badge, uiWait)
	page.pickHost("active")
	page.until("recent list shows the read conversation", `!!document.querySelector('#conv-list a[href$="`+hostCodexA+`"]') && `+dots+` === 0`, uiWait)
	setUnread(true)
	page.until("new unread receipt in recent list", dots+` === 1 && `+badge+`?.textContent === "1"`, uiWait)
	setUnread(false)
	page.until("recent list clears the dot and badge", dots+` === 0 && !`+badge, uiWait)
	setUnread(true)
	page.n.EmitData(protocol.EventHostsChanged, "", map[string]any{"hosts": map[string]any{"cursor": map[string]any{"asking": 7}}})
	page.until("receipt delivered before switching tabs", `Number(document.querySelector('#list-hosts .host-segment[data-host="cursor"] > .host-mark')?.textContent) >= 7`, uiWait)
	page.pickHost("kiro")
	page.until("leaving recent before refresh keeps the new badge", listHostOn("kiro")+` && `+badge+`?.textContent === "1"`, uiWait)
	page.clean("Codex desktop read receipts")
}

func TestPWAListDots(t *testing.T) {
	p := pairedHostsPage(t)
	now := time.Now().UnixMilli()
	const (
		seenID   = "019e0000-0000-7000-8000-0000000000d1"
		unreadID = "019e0000-0000-7000-8000-0000000000d2"
		askID    = "019e0000-0000-7000-8000-0000000000d3"
		runID    = "019e0000-0000-7000-8000-0000000000d4"
		errID    = "019e0000-0000-7000-8000-0000000000d5"
	)
	p.rig.mu.Lock()
	p.rig.history[unreadID] = []db.Bubble{{ID: "u1", RowID: 1, Role: "user", Text: "synthetic unread conversation", CreatedAt: now}}
	p.rig.mu.Unlock()
	rows := []map[string]any{
		{"id": seenID, "title": "Synthetic already finished", "workspace": "/synthetic/dots", "updated_at": now - 60_000, "status": "completed", "generating": false},
		{"id": askID, "title": "Synthetic asking", "workspace": "/synthetic/dots", "updated_at": now - 30_000, "status": "completed", "generating": false, "asking": true},
		{"id": runID, "title": "Synthetic running", "workspace": "/synthetic/dots", "updated_at": now - 10_000, "status": "generating", "generating": true, "activity": toolActivity("shell", lookRunning)},
	}
	p.lookList("codex.conversations.list", func() []map[string]any { return rows })
	p.pickHost("codex")
	p.until("the Codex list", `document.querySelectorAll("#conv-list a.conv").length === 3`, uiWait)
	row := func(id string) string { return `document.querySelector('#conv-list a[href$="` + id + `"]')` }
	dotJS := func(id, kind string) string {
		return `((a) => { const d = a && a.querySelector(".title > .list-dot"); return !!d && d.dataset.kind === ` + jsonString(kind) + ` && d.querySelector(".visually-hidden")?.textContent === ` + jsonString(map[string]string{"unread": "未读", "ask": "等你回答", "error": "出错"}[kind]) + `; })(` + row(id) + `)`
	}

	p.until("first load marks nothing unread", `((a) => { const d = a.querySelector(".title > .list-dot"); return !!d && !d.dataset.kind; })(`+row(seenID)+`)`, uiWait)
	p.until("asking is yellow", dotJS(askID, "ask"), uiWait)
	p.until("running keeps the spinner", `((a) => !!a.querySelector(".title > .work-mark") && !a.querySelector(".list-dot"))(`+row(runID)+`)`, uiWait)

	var askDot lookDot
	p.evalInto(lookDotJS(row(askID)), &askDot)
	if askDot.Kind != "ask" || askDot.Size != "6px" || askDot.Slot != 14 || !colorsClose(askDot.Face, rgba(241, 180, 103, 1)) {
		t.Errorf("ask dot: %+v; want kind ask, 6px in a 14px slot, yellow #F1B467", askDot)
	}

	rows = []map[string]any{
		{"id": seenID, "title": "Synthetic already finished", "workspace": "/synthetic/dots", "updated_at": now - 60_000, "status": "completed", "generating": false},
		{"id": unreadID, "title": "Synthetic just finished", "workspace": "/synthetic/dots", "updated_at": now, "status": "completed", "generating": false},
		{"id": askID, "title": "Synthetic asking", "workspace": "/synthetic/dots", "updated_at": now - 30_000, "status": "completed", "generating": false, "asking": true},
		{"id": runID, "title": "Synthetic running", "workspace": "/synthetic/dots", "updated_at": now - 10_000, "status": "generating", "generating": true, "activity": toolActivity("shell", lookRunning)},
		{"id": errID, "title": "Synthetic error", "workspace": "/synthetic/dots", "updated_at": now - 5_000, "status": "error", "generating": false},
	}
	p.n.EmitData(protocol.EventConversationsChanged, "", map[string]any{"host": "codex", "ids": []string{unreadID}})
	p.until("a later finish is unread", dotJS(unreadID, "unread"), uiWait)
	p.until("the first-load row stays seen", `((a) => { const d = a.querySelector(".title > .list-dot"); return !!d && !d.dataset.kind; })(`+row(seenID)+`)`, uiWait)
	p.until("error is red", dotJS(errID, "error"), uiWait)
	p.until("asking stays yellow", dotJS(askID, "ask"), uiWait)
	p.until("running still spins", `((a) => !!a.querySelector(".title > .work-mark") && !a.querySelector(".list-dot"))(`+row(runID)+`)`, uiWait)

	var unread lookDot
	p.evalInto(lookDotJS(row(unreadID)), &unread)
	if unread.Kind != "unread" || unread.Size != "6px" || unread.Slot != 14 || !colorsClose(unread.Face, rgba(39, 120, 193, 1)) {
		t.Errorf("unread dot: %+v; want kind unread, 6px in a 14px slot, light accent #2778C1", unread)
	}
	var errDot lookDot
	p.evalInto(lookDotJS(row(errID)), &errDot)
	if errDot.Kind != "error" || !colorsClose(errDot.Face, rgba(252, 107, 131, 1)) {
		t.Errorf("error dot: %+v; want red #FC6B83", errDot)
	}

	p.viewport(320, 568)
	for _, issue := range p.layout(320) {
		t.Errorf("list dots at 320 px: %s", issue)
	}
	var titleLeft struct{ Seen, Unread, Ask, Err int }
	p.evalInto(`(() => {
	  const left = (id) => {
	    const a = document.querySelector('#conv-list a[href$="'+id+'"]');
	    const t = a && a.querySelector(".title");
	    const n = t && [...t.childNodes].find((x) => x.nodeType === 3);
	    if (!n) return 0;
	    const r = document.createRange();
	    r.selectNode(n);
	    return Math.round(r.getBoundingClientRect().left);
	  };
	  return { seen: left(`+jsonString(seenID)+`), unread: left(`+jsonString(unreadID)+`), ask: left(`+jsonString(askID)+`), err: left(`+jsonString(errID)+`) };
	})()`, &titleLeft)
	if titleLeft.Seen == 0 || titleLeft.Seen != titleLeft.Unread || titleLeft.Seen != titleLeft.Ask || titleLeft.Seen != titleLeft.Err {
		t.Errorf("title left at 320 px: %+v; idle rows should share one origin", titleLeft)
	}

	p.open("#/codex/" + unreadID)
	p.click("back", "#view .head a", "返回")
	p.until("the list again", `document.querySelectorAll("#conv-list a.conv").length === 5`, uiWait)
	p.until("opening it clears the unread dot", `((a) => { const d = a.querySelector(".title > .list-dot"); return !!d && !d.dataset.kind; })(`+row(unreadID)+`)`, uiWait)
	p.until("error still has its dot", dotJS(errID, "error"), uiWait)

	rows = []map[string]any{
		{"id": seenID, "title": "Synthetic already finished", "workspace": "/synthetic/dots", "updated_at": now - 60_000, "status": "completed", "generating": false},
		{"id": unreadID, "title": "Synthetic just finished", "workspace": "/synthetic/dots", "updated_at": now + 60_000, "status": "completed", "generating": false},
		{"id": askID, "title": "Synthetic asking", "workspace": "/synthetic/dots", "updated_at": now - 30_000, "status": "completed", "generating": false, "asking": true},
		{"id": runID, "title": "Synthetic running", "workspace": "/synthetic/dots", "updated_at": now - 10_000, "status": "generating", "generating": true, "activity": toolActivity("shell", lookRunning)},
		{"id": errID, "title": "Synthetic error", "workspace": "/synthetic/dots", "updated_at": now - 5_000, "status": "error", "generating": false},
	}
	p.n.EmitData(protocol.EventConversationsChanged, "", map[string]any{"host": "codex", "ids": []string{unreadID}})
	p.until("a later finish is unread again", dotJS(unreadID, "unread"), uiWait)

	p.eval(`(() => {
	  const raw = JSON.parse(localStorage.getItem("tether.opened.v1") || "{}");
	  const node = Object.keys(raw)[0];
	  if (!node) return false;
	  const mine = raw[node];
	  mine.opened = mine.opened || {};
	  for (let i = 0; i < 200; i++) mine.opened["codex/pad-" + i] = { at: 1, seen: i };
	  localStorage.setItem("tether.opened.v1", JSON.stringify(raw));
	  return true;
	})()`)
	p.click("open again so the bound is applied", `#conv-list a[href$="`+unreadID+`"]`, "")
	p.until("thread again", `location.hash.includes(`+jsonString(unreadID)+`) && document.getElementById("thread")`, uiWait)
	var bound struct {
		Count          int
		Newest, Oldest bool
	}
	p.evalInto(`(() => {
	  const raw = JSON.parse(localStorage.getItem("tether.opened.v1") || "{}");
	  const mine = raw[Object.keys(raw)[0]] || {};
	  const keys = Object.keys(mine.opened || {});
	  return { count: keys.length, newest: keys.includes("codex/`+unreadID+`"), oldest: keys.includes("codex/pad-0") };
	})()`, &bound)
	if bound.Count > 200 || !bound.Newest || bound.Oldest {
		t.Errorf("opened bound: %+v; want at most 200, the opened conversation kept, the oldest pad dropped", bound)
	}
	p.viewport(390, 844)
	p.clean("look: list dots")
}

type lookDot struct {
	Kind, Size string
	Slot       int
	Face       []any
}

func lookDotJS(row string) string {
	return `((a) => {
	  const d = a.querySelector(".title > .list-dot");
	  const f = d && d.querySelector(".list-dot-face");
	  const cs = (e) => getComputedStyle(e);
	  const color = (c) => { const m = c.match(/[\d.]+/g) || []; return m.slice(0, 4).map(Number); };
	  if (!d || !f) return { kind: "", size: "", slot: 0, face: [] };
	  const face = cs(f);
	  return { kind: d.dataset.kind, size: face.width, slot: Math.round(d.getBoundingClientRect().width), face: color(face.backgroundColor) };
	})(` + row + `)`
}

func colorsClose(got []any, want []any) bool {
	if len(got) < 3 || len(want) < 3 {
		return false
	}
	near := func(i int) bool {
		a, _ := got[i].(float64)
		b, _ := want[i].(float64)
		return a > b-2 && a < b+2
	}
	return near(0) && near(1) && near(2)
}

// pinShimmer holds every shimmer at the same point of its sweep and every
// turning mark still, for a screenshot.
func (p *hostsPage) pinShimmer() {
	p.t.Helper()
	// 150 ms into the sweep the highlight is over the middle of the verb
	p.eval(`(document.getAnimations().forEach((a) => { const n = a.animationName || ""; if (n === "activity-shimmer") { a.pause(); a.currentTime = 150; } else if (n === "work-turn" || n === "codex-spin" || n === "dsh-spin") { a.pause(); a.currentTime = 200; } else if (n.startsWith("work-dot-") || n === "kiro-pulse" || n === "dsh-dash") { a.pause(); a.currentTime = 0; } }), true)`)
}

func TestPWALookScreenshots(t *testing.T) {
	p := pairedHostsPage(t)
	out := screenshotDir(t)
	t.Logf("screenshots: %s", out)
	newModelHosts(p, map[string]map[string]any{"codex.models": {hostCodexA: codexModelsAnswer("gpt-6-astra", "high")}})
	// shot takes a picture in both colour schemes; a conversation is shown at its newest line, or with top
	// from its first
	shot := func(name string, width, height int, top bool) {
		t.Helper()
		for _, scheme := range []string{"light", "dark"} {
			p.scheme(scheme)
			p.viewport(width, height)
			p.eval(`new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(() => r(true))))`)
			p.eval(`((s, top) => { if (s) s.scrollTop = top ? 0 : s.scrollHeight; return true; })(document.querySelector(".conversation-scroll"), ` + fmt.Sprint(top) + `)`)
			p.pinShimmer()
			p.screenshot(filepath.Join(out, fmt.Sprintf("look-%s-%d-%s.png", name, width, scheme)), width, height)
		}
		p.scheme("light")
	}

	// a Cursor thread: user message, assistant text, single tool rows, a collapsed and an expanded group,
	// a Thought 3s, and the live line in progress
	p.n.SetHistory(lookHistory())
	p.viewport(375, 812)
	p.open("#/c/" + uiConv)
	p.until("Cursor thread", `document.querySelectorAll("#thread .bubble").length === 18 && document.querySelectorAll("#thread details.tool-run").length === 2`, uiWait)
	p.settled()
	p.eval(`([...document.querySelectorAll("#thread details.tool-run")].pop().open = true, true)`)
	hook(t, p.n, "afterAgentThought", `{"conversation_id":"c-alpha","generation_id":"g1","text":"synthetic thought: the relay unit is up; the builds are next","duration_ms":3000}`)
	p.until("Thought 3s", `document.querySelector("#tail details.thought .activity-details")?.textContent === "3 秒"`, uiWait)
	p.activity(uiConv, toolActivity("Shell", lookRunning))
	p.until("Running", liveSays("正在运行", lookRunning), uiWait)
	shot("cursor-thread", 375, 812, false)
	shot("cursor-thread", 320, 568, false)
	shot("cursor-thread-top", 375, 812, true)
	hook(t, p.n, "stop", `{"conversation_id":"c-alpha","generation_id":"g1","status":"completed","loop_count":0}`)
	p.activity(uiConv, nil)

	// a Codex thread, the same parts in Codex's tools; its thought is timed by the page. It is opened from
	// its list, which is where the title and the project's name come from.
	p.rig.mu.Lock()
	p.rig.history[hostCodexA] = lookThread("codex")
	p.rig.mu.Unlock()
	p.viewport(375, 812)
	p.eval(`(location.hash = "#/", true)`)
	p.pickHost("codex")
	p.until("the Codex list", `document.querySelectorAll("#conv-list a.conv").length === 2`, uiWait)
	p.click("open the Codex conversation", `#conv-list a[href$="`+hostCodexA+`"]`, "")
	p.until("Codex thread", `document.querySelectorAll("#thread .bubble").length === 18 && document.querySelectorAll("#thread details.tool-run").length === 2`, uiWait)
	p.until("the model in use", chipIs("model-chip", "GPT-6 Astra · 高", false), uiWait)
	p.settled()
	// the input: empty, then with text
	shot("input-empty", 375, 667, false)
	p.fill("a message", "#msg", "Synthetic follow-up: also check the relay log.")
	shot("input-text", 375, 667, false)
	p.eval(`((m) => { m.value = ""; m.dispatchEvent(new Event("input", { bubbles: true })); m.blur(); return true; })(document.getElementById("msg"))`)
	p.eval(`([...document.querySelectorAll("#thread details.tool-run")].pop().open = true, true)`)
	p.activity(hostCodexA, map[string]any{"kind": "thinking"})
	p.until("Thinking", liveSays("思考中", ""), uiWait)
	time.Sleep(3 * time.Second) // the thought the page times: three seconds of Thinking
	p.activity(hostCodexA, toolActivity("shell", "go build ./cmd/tether"))
	p.until("Thought 3s, then Running", `document.querySelector("#tail details.thought .activity-details")?.textContent === "3 秒" && `+liveSays("正在运行", "go build ./cmd/tether"), uiWait)
	shot("codex-thread", 375, 812, false)
	// the input while running: stop in send's place
	shot("input-running", 375, 667, false)
	// thinking, with what the agent just finished above it
	p.activity(hostCodexA, map[string]any{"kind": "thinking"})
	p.until("Thinking again", liveSays("思考中", ""), uiWait)
	shot("codex-thinking", 375, 667, false)
	p.activity(hostCodexA, nil)
	p.until("toast gone", `document.getElementById("toast").hidden`, 8*time.Second)

	// the list: one working, one waiting
	now := time.Now().UnixMilli()
	p.lookList("codex.conversations.list", func() []map[string]any {
		return []map[string]any{
			{"id": hostCodexA, "title": "Synthetic: build abc1234 for three platforms", "workspace": "/synthetic/tether", "updated_at": now, "status": "generating", "generating": true, "activity": toolActivity("shell", lookRunning)},
			{"id": hostCodexB, "title": "Synthetic: pick the database for the relay", "workspace": "/synthetic/tether", "updated_at": now - 4*60_000, "status": "generating", "generating": true, "asking": true},
			{"id": "019e0000-0000-7000-8000-00000000000e", "title": "Synthetic: tidy the release notes", "workspace": "/synthetic/tether", "updated_at": now - 50*60_000, "status": "completed", "generating": false},
			{"id": "019e0000-0000-7000-8000-00000000000f", "title": "Synthetic: an aborted experiment", "workspace": "/synthetic/notes", "updated_at": now - 26*3600_000, "status": "aborted", "generating": false},
		}
	})
	p.eval(`(location.hash = "#/", true)`)
	p.until("the Codex list", `document.querySelectorAll("#conv-list a.conv").length === 4 && !!document.querySelector("#conv-list .meta.activity")`, uiWait)
	shot("list", 375, 667, false)
	p.viewport(390, 844)
	p.clean("look: screenshots")
}
