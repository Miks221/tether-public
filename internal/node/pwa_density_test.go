//go:build uicheck

package node

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/cursor/db"
)

// The list and the conversation page spend the screen on content: a phone
// shows many conversations at once, the page's own chrome stays small, and a
// long run of tool calls is one line until asked for.

// manyConversations makes n made-up conversations, the newest first.
func manyConversations(prefix string, n int) []db.Conversation {
	now := time.Now().UnixMilli()
	out := make([]db.Conversation, n)
	for i := range out {
		c := db.Conversation{ID: fmt.Sprintf("%s-%02d", prefix, i), Title: fmt.Sprintf("Synthetic %s conversation %02d about a task with a fairly long title", prefix, i), Workspace: fmt.Sprintf("/synthetic/project-%d", i%4), UpdatedAt: now - int64(i)*40*60_000, Status: "completed"}
		if i == 1 {
			c.Status, c.Generating = "generating", true
		}
		if i == 3 {
			c.Status = "aborted"
		}
		out[i] = c
	}
	return out
}

// screenshotDir is where a test keeps its screenshots.
func screenshotDir(t *testing.T) string {
	t.Helper()
	out := os.Getenv("TETHER_UICHECK_OUT")
	if out == "" {
		out = t.TempDir()
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestPWAListShowsManyConversations(t *testing.T) {
	p := pairedHostsPage(t)
	p.rig.mu.Lock()
	p.rig.lists["codex"] = manyConversations("codex", 14)
	p.rig.mu.Unlock()
	p.pickHost("codex")
	p.until("fourteen rows", `document.querySelectorAll("#conv-list a.conv").length === 14`, uiWait)
	out := screenshotDir(t)

	// rows that are wholly on the first screen, above the tabs
	const visibleRows = `((tabs) => [...document.querySelectorAll("#conv-list a.conv")].filter((a) => { const r = a.getBoundingClientRect(); return r.top >= 0 && r.bottom <= tabs.getBoundingClientRect().top; }).length)(document.getElementById("tabs"))`
	const rowHeights = `[...document.querySelectorAll("#conv-list a.conv")].map((a) => Math.round(a.getBoundingClientRect().height))`
	for _, size := range [][2]int{{320, 568}, {375, 667}, {414, 896}, {768, 1024}} {
		p.viewport(size[0], size[1])
		p.until("settled at "+fmt.Sprint(size[0]), `document.querySelectorAll("#conv-list a.conv").length === 14`, uiWait)
		var rows int
		var heights []int
		p.evalInto(visibleRows, &rows)
		p.evalInto(rowHeights, &heights)
		for _, h := range heights {
			if h < 44 || h > 68 {
				t.Errorf("at %d px a row is %d px high; want 44 to 68 (two lines, still a target)", size[0], h)
				break
			}
		}
		// 320x568 is the small phone: the screen less its bars holds at least 6;
		// 375x667 at least 8
		want := map[int]int{320: 6, 375: 8, 414: 10, 768: 10}[size[0]]
		if rows < want {
			t.Errorf("at %d x %d the first screen holds %d conversations, want at least %d (rows %v)", size[0], size[1], rows, want, heights)
		}
		for _, issue := range p.layout(size[0]) {
			t.Errorf("list at %d px: %s", size[0], issue)
		}
		// the times end on one line, whatever tag a row has beside them (the text's own edge: a box wider than its text would hide it)
		var spread float64
		p.evalInto(`(() => { const r = [...document.querySelectorAll("#conv-list .when")].map((e) => { const g = document.createRange(); g.selectNodeContents(e); return g.getBoundingClientRect().right; }); return Math.max(...r) - Math.min(...r); })()`, &spread)
		if spread > 1 {
			t.Errorf("at %d px the times of the rows end %.1f px apart", size[0], spread)
		}
		p.screenshot(filepath.Join(out, fmt.Sprintf("dense-list-%d.png", size[0])), size[0], size[1])
	}
	// the times say how long ago, and are read again when the page is seen again
	p.eval(`(document.querySelector("#conv-list > li[data-conversation]").dataset.updated = String(Date.now() - 12 * 60000), document.dispatchEvent(new Event("visibilitychange")), true)`)
	p.until("the time moves on", `document.querySelector("#conv-list > li[data-conversation] .when").textContent === "12 分钟"`, uiWait)
	p.viewport(390, 844)
	p.clean("dense list")
}

// codexLongThread is a made-up Codex conversation: a question, a run of six
// tool calls, an answer and a pair of tool calls: ten messages.
func codexLongThread() []db.Bubble {
	now := time.Now().UnixMilli()
	var out []db.Bubble
	add := func(role, text string, tool *db.ToolCall) {
		out = append(out, db.Bubble{ID: fmt.Sprintf("b%d", len(out)+1), RowID: int64(len(out) + 1), Role: role, Text: text, CreatedAt: now - int64(60-len(out))*1000, Tool: tool})
	}
	add("user", "synthetic question: why does the build fail on the second run?", nil)
	for i, name := range []string{"read_file", "read_file", "grep", "shell", "edit_file", "shell"} {
		add("tool", "", &db.ToolCall{Name: name, Summary: fmt.Sprintf("synthetic/dir/file-%d.go", i), Status: "completed"})
	}
	add("assistant", "synthetic answer: the second run reuses a stale cache, so the key must include the version.", nil)
	add("tool", "", &db.ToolCall{Name: "shell", Summary: "go test ./...", Status: "completed"})
	add("tool", "", &db.ToolCall{Name: "shell", Summary: "git diff --stat", Status: "completed"})
	return out
}

func TestPWAConversationSpendsTheScreenOnContent(t *testing.T) {
	p := pairedHostsPage(t)
	p.rig.mu.Lock()
	p.rig.history[hostCodexA] = codexLongThread()
	p.rig.mu.Unlock()
	out := screenshotDir(t)

	p.viewport(375, 667)
	p.pickHost("codex") // by way of the list, which is where the project's name comes from
	p.until("the Codex list", `document.querySelectorAll("#conv-list a.conv").length === 2`, uiWait)
	p.click("open the conversation", `#conv-list a[href$="`+hostCodexA+`"]`, "")
	p.until("the thread is there", `document.querySelectorAll("#thread .bubble").length === 10`, uiWait)

	// the page's own chrome is small: the thread's own scroller takes most of the screen
	var ratio float64
	p.evalInto(`document.querySelector(".conversation-scroll").getBoundingClientRect().height / innerHeight`, &ratio)
	if ratio < 0.6 {
		t.Errorf("the thread takes %.0f%% of a 375 x 667 screen, want at least 60%%", ratio*100)
	}
	// the header is one row, with no conversation id line, and the tabs are away
	p.until("one-row header", `!document.querySelector("#view > .hint.mono") && document.querySelector("#view .head").getBoundingClientRect().height <= 52 && document.getElementById("tabs").hidden`, uiWait)
	p.until("the context line names the project and host", `document.querySelector("#view .conv-sub")?.textContent === "codex-app · Codex"`, uiWait)

	// a run of tool calls is one closed line; two in a row are plain rows
	p.until("one run, closed", `document.querySelectorAll("#thread details.tool-run").length === 1 && !document.querySelector("#thread details.tool-run").open`, uiWait)
	// in Cursor's group sentence: what was changed, then what was looked at and run
	p.until("the run says what it holds", `((s) => s.querySelector(".activity-verb").textContent === "已编辑" && s.querySelector(".activity-details").textContent === "file-4.go，查看 2 个文件，1 次搜索，运行 2 条命令")(document.querySelector("#thread details.tool-run > summary"))`, uiWait)
	p.until("two tool calls stay plain rows", `document.querySelectorAll("#thread > .bubble.tool").length === 2`, uiWait)
	var closed, opened float64
	p.evalInto(`document.querySelector("#thread details.tool-run").getBoundingClientRect().height`, &closed)
	if closed > 52 {
		t.Errorf("a closed run is %.0f px high, want one line (at most 52)", closed)
	}
	p.click("open the run", "#thread details.tool-run > summary", "")
	p.until("the run opens to its six rows", `document.querySelector("#thread details.tool-run").open && document.querySelectorAll("#thread details.tool-run .bubble.tool").length === 6`, uiWait)
	p.evalInto(`document.querySelector("#thread details.tool-run").getBoundingClientRect().height`, &opened)
	if opened < closed+100 {
		t.Errorf("an open run is %.0f px, a closed one %.0f: the rows did not show", opened, closed)
	}
	p.click("close the run", "#thread details.tool-run > summary", "")
	p.until("closed again", `!document.querySelector("#thread details.tool-run").open`, uiWait)

	// tool calls that arrive later join the plain rows at the end of the thread as one run, not as another pair
	p.rig.mu.Lock()
	p.rig.history[hostCodexA] = append(p.rig.history[hostCodexA],
		db.Bubble{ID: "b11", RowID: 11, Role: "tool", CreatedAt: time.Now().UnixMilli(), Tool: &db.ToolCall{Name: "shell", Summary: "go vet ./...", Status: "completed"}},
		db.Bubble{ID: "b12", RowID: 12, Role: "tool", CreatedAt: time.Now().UnixMilli(), Tool: &db.ToolCall{Name: "grep", Summary: "TODO", Status: "completed"}})
	p.rig.mu.Unlock()
	p.emit(hostCodexA, map[string]any{"type": "codex", "action": "turn_ended"})
	p.until("a run of four", `document.querySelectorAll("#thread details.tool-run").length === 2 && document.querySelectorAll("#thread > .bubble.tool").length === 0 && [...document.querySelectorAll("#thread details.tool-run > summary")].pop().textContent === "已查看1 次搜索，运行 3 条命令"`, 3*uiWait)

	// the field takes the width; the model name and the send button sit on the row under it
	p.until("a lean composer", `((c) => { const t = c.querySelector("textarea").getBoundingClientRect(), b = c.querySelector(".primary").getBoundingClientRect(), box = c.getBoundingClientRect(); return c.classList.contains("lean") && t.width >= box.width - 8 && b.top >= t.bottom - 8 && b.right >= box.right - 12 && box.height <= 120; })(document.querySelector(".composer"))`, uiWait)
	p.until("no stop button while idle", `document.getElementById("stop").hidden && document.getElementById("gen-bar").hidden`, uiWait)

	// it grows with what is typed, stops at a quarter of the screen, and shrinks back after a send
	var one float64
	p.evalInto(`document.getElementById("msg").getBoundingClientRect().height`, &one)
	p.eval(`((m) => { m.value = Array.from({length: 80}, () => "synthetic line that wraps the composer").join("\n"); m.dispatchEvent(new Event("input", { bubbles: true })); return true; })(document.getElementById("msg"))`)
	p.until("the box stops at a quarter of the screen", `((m) => { const h = m.getBoundingClientRect().height; return h <= innerHeight / 4 + 2 && h > `+fmt.Sprint(one+30)+` && m.scrollHeight > m.clientHeight + 1; })(document.getElementById("msg"))`, uiWait)
	p.eval(`((m) => { m.value = ""; m.dispatchEvent(new Event("input", { bubbles: true })); return true; })(document.getElementById("msg"))`)
	p.until("the box shrank before the send", `document.getElementById("msg").getBoundingClientRect().height <= `+fmt.Sprint(one+2), uiWait)
	p.fill("a long message", "#msg", "synthetic line one synthetic line two synthetic line three synthetic line four synthetic line five synthetic line six synthetic line seven synthetic line eight")
	p.until("the box grew", `document.getElementById("msg").getBoundingClientRect().height > `+fmt.Sprint(one+30), uiWait)
	p.click("send", ".composer .primary", "发送")
	p.wantAction("codex.conversation.send", "id", hostCodexA)
	p.until("the box shrank back", `document.getElementById("msg").value === "" && document.getElementById("msg").getBoundingClientRect().height <= `+fmt.Sprint(one+2), uiWait)

	// generating shows in the header and gives the composer a stop button; both go when it ends
	p.emit(hostCodexA, map[string]any{"type": "codex", "generating": true, "last_rowid": 12})
	p.until("generating", `!document.getElementById("gen-bar").hidden && !document.getElementById("stop").hidden && document.querySelector(".composer").getBoundingClientRect().height <= 120`, uiWait)
	p.emit(hostCodexA, map[string]any{"type": "codex", "generating": false, "last_rowid": 12})
	p.until("idle again", `document.getElementById("gen-bar").hidden && document.getElementById("stop").hidden`, uiWait)

	for _, size := range [][2]int{{320, 568}, {375, 667}, {414, 896}, {768, 1024}} {
		p.viewport(size[0], size[1])
		p.until("settled", `document.querySelectorAll("#thread .bubble:not([data-echo])").length === 12`, uiWait)
		for _, issue := range p.layout(size[0]) {
			t.Errorf("conversation at %d px: %s", size[0], issue)
		}
		// the last thing in the thread (a message, or a closed run) is whole above the composer
		var shown bool
		p.evalInto(`((b) => { const r = b.getBoundingClientRect(); const hit = document.elementFromPoint(r.left + r.width / 2, r.bottom - 4); return r.bottom > 4 && r.bottom <= innerHeight && !!hit && (hit === b || b.contains(hit)); })(document.getElementById("thread").lastElementChild)`, &shown)
		if !shown {
			t.Errorf("conversation at %d px: the newest line is not fully shown above the composer", size[0])
		}
		p.screenshot(filepath.Join(out, fmt.Sprintf("dense-conversation-%d.png", size[0])), size[0], size[1])
	}
	p.viewport(375, 667)
	p.click("open the first run", "#thread details.tool-run > summary", "")
	p.screenshot(filepath.Join(out, "dense-conversation-run-open-375.png"), 375, 667)

	// going back brings the tabs back
	p.click("back", "#view .head a", "返回")
	p.until("the list and its tabs", `location.hash === "#/" && !document.getElementById("tabs").hidden`, uiWait)
	p.viewport(390, 844)
	p.clean("dense conversation")
}

func TestPWAKiroAsksStayReadable(t *testing.T) {
	p := pairedHostsPage(t)
	p.open("#/kiro/" + hostKiroA)
	// an approval card keeps everything the node gave: a long command is not cut
	long := "go test ./... -run 'TestSyntheticVeryLongCommandName' -count=1 -timeout 5m -tags uicheck -v 2>&1 | tee /tmp/synthetic/out.log && echo finished with a very long tail of words to make it wrap onto several lines"
	p.announce(hostKiroA, approval("tc-long", "Run shell command", long))
	p.until("card", `!!document.querySelector('#asks [data-ask="tc-long"]')`, uiWait)
	p.until("the whole command is on the card", `((d) => d.textContent === `+jsonString(long)+` && d.scrollHeight <= d.clientHeight + 1)(document.querySelector('#asks [data-ask="tc-long"] .ask-detail'))`, uiWait)
	for _, size := range [][2]int{{320, 568}, {375, 667}} {
		p.viewport(size[0], size[1])
		for _, issue := range p.layout(size[0]) {
			t.Errorf("Kiro ask at %d px: %s", size[0], issue)
		}
		// the composer stays while it waits (a message sent then is queued), so the card has the room Cursor's
		// questions have beside it: a long card scrolls within its box, and scrolled there its end and its
		// buttons are on screen; the composer is on screen, and the thread keeps a strip of the screen
		var ok struct {
			Whole, Buttons, Thread, Composer bool
			Card, Rest                       float64
		}
		p.evalInto(`((c, box, scroll, composer) => {
		  box.scrollTop = box.scrollHeight;
		  const cr = c.getBoundingClientRect(), br = box.getBoundingClientRect();
		  const btn = c.querySelector(".row .btn").getBoundingClientRect();
		  const hit = document.elementFromPoint(btn.left + btn.width / 2, btn.top + btn.height / 2);
		  return { whole: cr.bottom <= br.bottom + 1 && cr.bottom <= innerHeight, buttons: !!hit && c.querySelector(".row .btn").contains(hit), thread: scroll.getBoundingClientRect().height >= innerHeight * 0.12, composer: !composer.hidden && composer.getBoundingClientRect().bottom <= innerHeight, card: cr.height / innerHeight, rest: scroll.getBoundingClientRect().height / innerHeight };
		})(document.querySelector('#asks [data-ask="tc-long"]'), document.getElementById("asks"), document.querySelector(".conversation-scroll"), document.querySelector(".composer"))`, &ok)
		if !ok.Whole || !ok.Buttons || !ok.Thread || !ok.Composer {
			t.Errorf("Kiro ask at %d px: the card's end in reach %v, its button reachable %v, thread keeps 12%% of the screen %v (card %.0f%%, thread %.0f%%), composer on screen while it waits %v", size[0], ok.Whole, ok.Buttons, ok.Thread, ok.Card*100, ok.Rest*100, ok.Composer)
		}
		p.screenshot(filepath.Join(screenshotDir(t), fmt.Sprintf("dense-ask-%d.png", size[0])), size[0], size[1])
	}
	p.viewport(390, 844)
	p.clean("kiro ask density")
}
