//go:build uicheck

package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/kiro"
	"github.com/Miks221/tether-public/internal/protocol"
	"github.com/Miks221/tether-public/internal/queue"
)

// The node queues a message sent to a Codex, Kiro or DSH conversation that
// works or waits on an answer, and answers {queued, item_id, position} as it
// does for Cursor (hostqueue.go). The page shows these conversations' queue
// as it shows Cursor's. The queue here is made up in the node's shapes: its
// items live in a store of their own, which the node's dispatch never sees,
// and the test says when the node delivers one. Every text is made up.

const hostDSHQ = "dsh-session-queue"

// hostQueues is the node's queue of the rig's Codex, Kiro and DSH
// conversations. A send to one that works or waits on an answer, or whose
// queue is not empty, is queued; queue.list, queue.prioritize, queue.move,
// queue.cancel and queue.edit answer as the node does; every change is pushed as
// queue.changed. deliver and fail push what the node pushes when it tries the
// head. Conversations it does not hold (Cursor's) are the node's own. With old
// set it is a node from before these hosts had a queue (abc1234): a send
// mid-turn is refused in that node's words.
type hostQueues struct {
	p     *hostsPage
	store *queue.Store
	convs map[string]string // conversation id -> host

	mu      sync.Mutex
	why     map[string]string // conversations mid-turn: "working" or "asking"
	refused map[string]error  // what the next send to a conversation fails with
	old     atomic.Bool
}

var queueVia = map[string]string{"codex": "codex-ipc", "kiro": "kiro-agent", "dsh": "dsh-bridge"}

// oldBusy is what a node from before these hosts had a queue answered a send
// mid-turn, by host and why (abc1234's codex.go, kiro.go and dsh.go).
var oldBusy = map[string]string{
	"codex/working": "Codex is still working on this conversation; send again when it has finished",
	"kiro/working":  "Kiro is still working on this conversation; send again when it has finished",
	"kiro/asking":   "Kiro is still working on this conversation and waits on an approval, a question or the end of the turn; answer it or wait, then send",
	"dsh/working":   "DSH is still working on this conversation; send again when it has finished",
	"dsh/asking":    "DSH is waiting on a question in this conversation; answer it or wait, then send",
}

func newHostQueues(p *hostsPage) *hostQueues {
	p.t.Helper()
	st, err := queue.Open(p.t.TempDir())
	if err != nil {
		p.t.Fatal(err)
	}
	q := &hostQueues{p: p, store: st, why: map[string]string{}, refused: map[string]error{},
		convs: map[string]string{hostCodexA: "codex", hostCodexB: "codex", hostKiroA: "kiro", hostKiroB: "kiro", hostDSHQ: "dsh"}}
	// DSH: one conversation, whose read says whether a turn runs and what it asks, as the node's does
	now := time.Now().UnixMilli()
	p.rig.mu.Lock()
	p.rig.history[hostDSHQ] = []db.Bubble{
		{ID: "u1", RowID: 1, Role: "user", Text: "synthetic dsh request", CreatedAt: now - 60_000},
		{ID: "a1", RowID: 2, Role: "assistant", Text: "synthetic dsh answer", CreatedAt: now - 50_000},
	}
	p.rig.mu.Unlock()
	p.lookList("dsh.conversations.list", func() []map[string]any {
		return []map[string]any{{"id": hostDSHQ, "title": "Synthetic dsh session", "workspace": "/synthetic/dsh", "updated_at": now, "status": "completed"}}
	})
	p.lookRead("dsh.conversation.read", func(id string) map[string]any {
		p.rig.mu.Lock()
		asks := slices.Clone(p.rig.asks[id])
		p.rig.mu.Unlock()
		if asks == nil {
			asks = []kiro.Ask{}
		}
		return map[string]any{"generating": q.mid(id) == "working", "asks": asks}
	})
	// each host's picker has models to show (a Codex or Kiro the rig turned off would refuse the list)
	for action, answer := range map[string]any{
		"codex.models": codexModelsAnswer("gpt-6-astra", "high"),
		"kiro.models":  kiroModelsAnswer(),
		"dsh.models":   map[string]any{"models": []map[string]any{{"id": "synthetic/dsh-pro", "display": "Synthetic DSH Pro"}}},
	} {
		p.n.Handle(action, func(context.Context, Caller, json.RawMessage) (any, error) { return answer, nil })
	}
	for _, host := range []string{"codex", "kiro", "dsh"} {
		action := host + ".conversation.send"
		p.n.Handle(action, func(_ context.Context, _ Caller, raw json.RawMessage) (any, error) { return q.send(host, action, raw) })
	}
	own := map[string]Handler{"queue.list": p.n.queueList, "queue.prioritize": p.n.queuePrioritize, "queue.move": p.n.queueMove, "queue.cancel": p.n.queueCancel, "queue.edit": p.n.queueEdit}
	for action, node := range own {
		p.n.Handle(action, func(ctx context.Context, c Caller, raw json.RawMessage) (any, error) {
			var a struct {
				ID       string `json:"id"`
				ItemID   string `json:"item_id"`
				Position int    `json:"position"`
				Text     string `json:"text"`
				FullItem string `json:"full_item"`
			}
			if err := json.Unmarshal(raw, &a); err != nil {
				return nil, err
			}
			if _, ok := q.convs[a.ID]; !ok {
				return node(ctx, c, raw)
			}
			return q.act(action, a.ID, a.ItemID, a.Position, a.Text, a.FullItem)
		})
	}
	return q
}

// send is the host's send action of a node that queues (or, with old set,
// refuses) a message to a conversation mid-turn.
func (q *hostQueues) send(host, action string, raw json.RawMessage) (any, error) {
	var a struct {
		ID     string `json:"id"`
		Text   string `json:"text"`
		Model  string `json:"model"`
		Effort string `json:"effort"`
	}
	var args map[string]any
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil, err
	}
	_ = json.Unmarshal(raw, &args)
	q.p.rig.calls <- hostAction{action, args}
	q.mu.Lock()
	why, refused := q.why[a.ID], q.refused[a.ID]
	delete(q.refused, a.ID)
	q.mu.Unlock()
	switch {
	case refused != nil:
		return nil, refused
	case why != "" && q.old.Load():
		return nil, protocol.NewError(protocol.CodeUnavailable, "%s", oldBusy[host+"/"+why])
	case why != "" || q.store.Len(a.ID) > 0:
		it, pos, err := q.store.EnqueueFor(host, a.ID, a.Text, "synthetic-device", a.Model, a.Effort, time.Now())
		if err != nil {
			return nil, err
		}
		q.changed(a.ID)
		return map[string]any{"queued": true, "item_id": it.ID, "position": pos}, nil
	case host == "codex":
		return map[string]any{"sent": true, "turn_id": "turn-synthetic"}, nil
	}
	return map[string]any{"sent": true}, nil
}

// act answers the queue actions as the node's handlers do (send.go).
func (q *hostQueues) act(action, conv, item string, position int, text, fullItem string) (any, error) {
	var items []queue.Item
	var err error
	switch action {
	case "queue.list":
		return entriesOf(q.store.List(conv), fullItem), nil
	case "queue.prioritize":
		items, err = q.store.Prioritize(conv, item)
	case "queue.move":
		items, err = q.store.Move(conv, item, position)
	case "queue.edit":
		items, err = q.store.Edit(conv, item, text)
	default:
		items, err = q.store.Cancel(conv, item)
	}
	if errors.Is(err, queue.ErrNoItem) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "no such queue item")
	}
	if errors.Is(err, queue.ErrBadText) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "text must be non-empty, at most 64 KiB")
	}
	if err != nil {
		return nil, err
	}
	q.changed(conv)
	return entries(items), nil
}

// changed pushes conv's queue to the pages that watch it.
func (q *hostQueues) changed(conv string) {
	q.p.n.EmitData(protocol.EventQueueChanged, conv, map[string]any{"items": entries(q.store.List(conv))})
}

// add is a message another device queued: the node pushes the queue.
func (q *hostQueues) add(conv, text string) {
	q.p.t.Helper()
	if _, _, err := q.store.EnqueueFor(q.convs[conv], conv, text, "synthetic-other-device", "", "", time.Now()); err != nil {
		q.p.t.Fatal(err)
	}
	q.changed(conv)
}

func (q *hostQueues) set(conv, why string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if why == "" {
		delete(q.why, conv)
	} else {
		q.why[conv] = why
	}
}

func (q *hostQueues) mid(conv string) string {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.why[conv]
}

// refuse makes the next send to conv fail with err.
func (q *hostQueues) refuse(conv string, err error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.refused[conv] = err
}

// turn is a turn of conv that starts or ends, as the node hears of it: sends
// to it are queued while it runs, and the node says so.
func (q *hostQueues) turn(conv string, on bool) {
	q.p.t.Helper()
	host := q.convs[conv]
	why := ""
	if on {
		why = "working"
	}
	q.set(conv, why)
	data := map[string]any{"type": host, "generating": on}
	if on && host == "kiro" {
		data["status"] = "in_progress"
	}
	if !on {
		data["action"] = "turn_ended"
	}
	q.p.emit(conv, data)
}

// deliver is the node sending the head of conv's queue through its host, as
// hostTry does: the head leaves the queue (pushed when push is set; the
// node always pushes it), the host's own send path tells of the message going
// and the host's history has it from then on, a turn runs, and the queue says
// the item went.
func (q *hostQueues) deliver(conv string, push bool) queue.Item {
	q.p.t.Helper()
	host := q.convs[conv]
	it, ok, err := q.store.Pop(conv)
	if err != nil || !ok {
		q.p.t.Fatalf("nothing to deliver in %s (%v)", conv, err)
	}
	if push {
		q.changed(conv)
	}
	q.p.rig.mu.Lock()
	h := q.p.rig.history[conv]
	row := int64(1)
	if len(h) > 0 {
		row = h[len(h)-1].RowID + 1
	}
	q.p.rig.history[conv] = append(h, db.Bubble{ID: "u-" + it.ID, RowID: row, Role: "user", Text: it.Text, CreatedAt: time.Now().UnixMilli()})
	q.p.rig.mu.Unlock()
	q.set(conv, "working")
	switch host {
	case "codex":
		q.p.emit(conv, map[string]any{"type": "codex", "action": "sent", "turn_id": "turn-" + it.ID})
		q.p.emit(conv, map[string]any{"type": "codex", "generating": true, "last_rowid": row})
	case "kiro":
		q.p.emit(conv, map[string]any{"type": "kiro", "generating": true, "status": "in_progress"})
	case "dsh":
		q.p.emit(conv, map[string]any{"type": "dsh", "generating": true, "action": "sent"})
	}
	q.p.emit(conv, map[string]any{"type": "queue", "action": "sent", "item_id": it.ID, "via": queueVia[host]})
	return it
}

// fail is the node trying the head and failing: uncertain (it may have gone
// out: not sent again, not put back, the queue held) or model_refused
// (dropped, the queue pushed once more).
func (q *hostQueues) fail(conv, reason string) queue.Item {
	q.p.t.Helper()
	it, ok, err := q.store.Pop(conv)
	if err != nil || !ok {
		q.p.t.Fatalf("nothing to try in %s (%v)", conv, err)
	}
	q.changed(conv)
	if reason == "model_refused" {
		q.changed(conv)
	}
	q.p.emit(conv, map[string]any{"type": "queue", "action": "failed", "reason": reason, "item_id": it.ID, "via": queueVia[q.convs[conv]]})
	return it
}

// texts is what conv's queue holds, head first.
func (q *hostQueues) texts(conv string) string {
	var out []string
	for _, it := range q.store.List(conv) {
		out = append(out, it.Text)
	}
	return strings.Join(out, "|")
}

// queueShows is a condition: the queue section lists these texts, in this
// order, under its heading.
func queueShows(texts ...string) string {
	return fmt.Sprintf(`((b) => !b.hidden && b.hasAttribute("data-live") && b.querySelector("h2")?.textContent === %s && [...b.querySelectorAll("li .text")].map((e) => e.textContent).join("|") === %s)(document.getElementById("queue"))`,
		jsonString(fmt.Sprintf("%d 条排队", len(texts))), jsonString(strings.Join(texts, "|")))
}

// dragQueue takes the queue row at from (1-based) by its grip to the row at
// to: "touch" holds the grip with a finger until the row lifts, then drags;
// "swipe" drags the finger at once, which lifts nothing; "mouse" drags with
// the button held.
func (p *cdpPage) dragQueue(what string, from, to int, how string) {
	p.t.Helper()
	var r struct {
		OK          bool
		X, Y, TY, H float64
	}
	p.evalInto(`(() => { const g = document.querySelector("#queue li:nth-child(`+strconv.Itoa(from)+`) .queue-grip"); const t = document.querySelector("#queue li:nth-child(`+strconv.Itoa(to)+`)"); if (!g || !t) return { ok: false }; const a = g.getBoundingClientRect(), b = t.getBoundingClientRect(); return { ok: true, x: a.x + a.width / 2, y: a.y + a.height / 2, ty: b.y + b.height / 2, h: b.height }; })()`, &r)
	if !r.OK {
		p.t.Fatalf("%s: no grip on row %d or no row %d; %s", what, from, to, p.state())
	}
	// past the middle of the row it goes to
	ty := r.TY + r.H/4
	if to < from {
		ty = r.TY - r.H/4
	}
	switch how {
	case "touch", "swipe":
		f := p.down(r.X, r.Y)
		start := time.Duration(0)
		if how == "touch" {
			start = 350 * time.Millisecond
			f.to(r.X, r.Y, start, 1)
		}
		f.to(r.X, ty, start+300*time.Millisecond, 8)
		f.up(start + 350*time.Millisecond)
	case "mouse":
		p.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": r.X, "y": r.Y})
		p.call("Input.dispatchMouseEvent", map[string]any{"type": "mousePressed", "x": r.X, "y": r.Y, "button": "left", "buttons": 1, "clickCount": 1})
		for i := 1; i <= 8; i++ {
			p.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": r.X, "y": r.Y + (ty-r.Y)*float64(i)/8, "button": "left", "buttons": 1})
			time.Sleep(16 * time.Millisecond)
		}
		p.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseReleased", "x": r.X, "y": ty, "button": "left", "buttons": 0, "clickCount": 1})
	default:
		p.t.Fatalf("dragQueue: %q", how)
	}
}

const queueGone = `((b) => b.hidden && !b.hasAttribute("data-live") && b.children.length === 0)(document.getElementById("queue"))`

// oneLine is a condition: the composer is empty, the field is one line across
// the box, and the model chip sits on the row under it.
const oneLine = `((c, m) => { const t = m.getBoundingClientRect(), box = c.getBoundingClientRect(), row = c.querySelector(".row").getBoundingClientRect(), chip = c.querySelector(".model-chip"), cr = chip && !chip.hidden ? chip.getBoundingClientRect() : null; return m.value === "" && m.scrollHeight <= m.clientHeight + 1 && t.height <= 48 && t.width >= box.width - 8 && row.top >= t.bottom - 8 && (!cr || cr.top >= t.bottom - 8); })(document.querySelector(".composer"), document.getElementById("msg"))`

// emptied types into the box and takes it out again: the box measures itself
// at the width on show.
func (p *hostsPage) emptied() {
	p.t.Helper()
	p.eval(`((m) => { m.value = "x"; m.dispatchEvent(new Event("input", { bubbles: true })); m.value = ""; m.dispatchEvent(new Event("input", { bubbles: true })); return true; })(document.getElementById("msg"))`)
}

// userCopies is how many user messages of the thread say text.
func userCopies(text string) string {
	return `[...document.querySelectorAll("#thread .bubble.user")].filter((b) => b.textContent.includes(` + jsonString(text) + `)).length`
}

// afterDelivery is what the page shows once the node delivered a message it
// queued: the message once in the thread, no toast since quiet was reset, the
// send button in no state of its own, and the box as it was.
type afterDelivery struct {
	Copies int      `json:"copies"`
	Toasts []string `json:"toasts"`
	State  string   `json:"state"`
	Box    string   `json:"box"`
}

func (p *hostsPage) delivered(text string) afterDelivery {
	p.t.Helper()
	// the page's reads after a send event and a turn's end (0.8 s, 1.5 s) have come and gone
	time.Sleep(2 * time.Second)
	var got afterDelivery
	p.evalInto(`({ copies: `+userCopies(text)+`, toasts: window.__toasts, state: document.querySelector(".composer .send-button").dataset.state || "", box: document.getElementById("msg").value })`, &got)
	return got
}

// quiet puts away the toast on show (it would be noted again as it leaves) and
// starts the record of toasts afresh (toastsJS, installed once per page).
func (p *hostsPage) quiet() {
	p.t.Helper()
	p.eval(`(document.getElementById("toast").hidden = true, Array.isArray(window.__toasts) ? (window.__toasts = [], true) : ` + toastsJS + `)`)
}

// Codex while a turn runs: a send is queued and said so, the box and its
// draft are emptied, the queue shows it; the actions Cursor's queue has work
// on it; queue.changed and the queue's own events update it; a delivered item
// shows in the thread as any message does, without the page taking it for a
// send of its own; failures are said, history is not; the queue empties as
// its items go, and the cache keeps it in Codex's section.
func TestPWAHostQueueCodex(t *testing.T) {
	p := pairedHostsPage(t)
	q := newHostQueues(p)
	const one, two, three, four = "synthetic queued codex one", "synthetic queued codex two", "synthetic queued codex three", "synthetic queued codex four"
	p.viewport(375, 812)
	p.open("#/codex/" + hostCodexA)
	p.settled()
	p.until("the composer names Codex; nothing is queued", `document.getElementById("msg").placeholder === "发消息给 Codex" && `+queueGone, uiWait)
	p.until("the page read the queue", `window.__tetherActions.includes("queue.list")`, uiWait)

	// a failure the node replays is history: no toast. The turn that starts after it says so, so once the page
	// shows the turn it has heard the failure.
	p.quiet()
	old, err := protocol.NewEvent(protocol.EventConversation, hostCodexA, time.Now().Add(-10*time.Minute).UnixMilli(), map[string]any{"type": "queue", "action": "failed", "reason": "model_refused", "item_id": "q_0000000000000001", "via": "codex-ipc"})
	if err != nil {
		t.Fatal(err)
	}
	p.n.Emit(old)

	// the turn runs: a send is queued; the box and its draft are emptied, and nothing of it is in the thread
	q.turn(hostCodexA, true)
	p.until("generating", `!document.getElementById("gen-bar").hidden`, uiWait)
	var toasts []string
	p.evalInto(`window.__toasts`, &toasts)
	if len(toasts) != 0 {
		t.Fatalf("a replayed failure said %q", toasts)
	}
	p.fill("a message", "#msg", one)
	p.until("its draft is kept", `(`+draftsJS+`)[`+jsonString("codex/"+hostCodexA)+`] === `+jsonString(one), uiWait)
	p.click("send", ".composer .primary", "发送")
	if a := p.wantAction("codex.conversation.send", "id", hostCodexA); a.args["text"] != one || a.args["model"] != nil {
		t.Fatalf("send %+v", a.args)
	}
	p.until("queued, first", toastHas("已排队，第 1 位")+` && document.getElementById("msg").value === "" && `+queueShows(one), uiWait)
	p.until("the empty field is one line across the box", oneLine+` && `+chipIs("model-chip", "GPT-6 Astra · 高", false), uiWait)
	p.until("its draft is gone", `!(`+draftsJS+`)[`+jsonString("codex/"+hostCodexA)+`]`, uiWait)
	p.until("nothing of it in the thread", `!document.getElementById("thread").textContent.includes(`+jsonString(one)+`)`, uiWait)

	// a second, naming a model: the toast says when it is used, the queue shows it with the message
	p.openModelChoice("model-chip")
	p.pickModel("gpt-6-mini", false)
	p.click("done", "#model-dialog .dialog-actions .btn", "完成")
	p.until("chosen", noModelDialog+` && `+chipIs("model-chip", "GPT-6 Mini", true), uiWait)
	p.sendText(two)
	if a := p.wantAction("codex.conversation.send", "id", hostCodexA); a.args["text"] != two || a.args["model"] != "gpt-6-mini" {
		t.Fatalf("send %+v", a.args)
	}
	p.until("queued, second, with its model", toastHas("已排队，第 2 位 · 轮到它时改用 GPT-6 Mini，之后沿用")+` && `+queueShows(one, two)+` && document.querySelector("#queue li:nth-child(2) .queue-model")?.textContent === "GPT-6 Mini" && !document.querySelector("#queue li:nth-child(1) .queue-model") && document.getElementById("model-chip").dataset.chosen === "false"`, uiWait)
	p.sendText(three)
	p.wantAction("codex.conversation.send", "id", hostCodexA)
	p.until("queued, third", toastHas("已排队，第 3 位")+` && `+queueShows(one, two, three), uiWait)
	for _, width := range []int{320, 375} {
		p.viewport(width, 812)
		for _, issue := range p.layout(width) {
			t.Errorf("Codex conversation with its queue at %d px: %s", width, issue)
		}
	}
	p.viewport(375, 812)
	// on a phone the preview has its own line and the controls sit under it; no rules between rows, a trash can to delete
	p.until("Cursor's queue", `[...document.querySelectorAll("#queue li")].every((li) => {
	  const text = li.querySelector(":scope > .text")?.getBoundingClientRect();
	  const row = li.querySelector(":scope > .row")?.getBoundingClientRect();
	  return !!text && !!row && row.top >= text.bottom - 1 && li.getBoundingClientRect().height > 32 && getComputedStyle(li).borderTopWidth === "0px" && li.querySelector('button[aria-label="取消"] .icon-trash');
	})`, uiWait)

	// the order goes by the grip at the row's end: held and dragged (a finger, or the mouse); the node's order is the page's
	if p.is(`[...document.querySelectorAll("#queue button")].some((b) => /插队|上移/.test(b.title))`) {
		t.Fatal("the queue still has 插队 or 上移 buttons: the grip orders it")
	}
	listedBefore := p.asked("queue.move")
	p.touchScreen()
	p.dragQueue("a finger that moves at once scrolls", 3, 2, "swipe")
	time.Sleep(400 * time.Millisecond)
	if got := p.asked("queue.move"); got != listedBefore || !p.is(queueShows(one, two, three)) {
		t.Fatal("a touch that did not hold the grip moved a row")
	}
	p.dragQueue("held and dragged up", 3, 2, "touch")
	p.until("moved up", queueShows(one, three, two)+` && !document.querySelector("#queue ol[data-sorting]")`, uiWait)
	waitFor(t, uiWait, func() bool { return q.texts(hostCodexA) == one+"|"+three+"|"+two })
	p.dragQueue("dragged first with the mouse", 2, 1, "mouse")
	p.until("put first", queueShows(three, one, two), uiWait)
	waitFor(t, uiWait, func() bool { return q.texts(hostCodexA) == three+"|"+one+"|"+two })
	p.eval(`((g) => { g.focus(); g.dispatchEvent(new KeyboardEvent("keydown", { key: "ArrowDown", bubbles: true })); return true; })(document.querySelector("#queue li:nth-child(1) .queue-grip"))`)
	p.until("moved down by key", queueShows(one, three, two), uiWait)
	waitFor(t, uiWait, func() bool { return q.texts(hostCodexA) == one+"|"+three+"|"+two })
	p.eval(`((g) => { g.focus(); g.dispatchEvent(new KeyboardEvent("keydown", { key: "ArrowUp", bubbles: true })); return true; })(document.querySelector("#queue li:nth-child(2) .queue-grip"))`)
	p.until("back up by key", queueShows(three, one, two), uiWait)
	waitFor(t, uiWait, func() bool { return q.texts(hostCodexA) == three+"|"+one+"|"+two })
	// two keys before the node answers the first: both moves reach it, its last answer is drawn, the grip keeps the focus
	p.eval(`((g) => { g.focus(); g.dispatchEvent(new KeyboardEvent("keydown", { key: "ArrowDown", bubbles: true })); g.dispatchEvent(new KeyboardEvent("keydown", { key: "ArrowDown", bubbles: true })); return true; })(document.querySelector("#queue li:nth-child(1) .queue-grip"))`)
	waitFor(t, uiWait, func() bool { return q.texts(hostCodexA) == one+"|"+two+"|"+three })
	p.until("both keys drawn", queueShows(one, two, three)+` && document.activeElement?.closest("#queue li:nth-child(3) .queue-grip")`, uiWait)
	p.eval(`((g) => { g.focus(); g.dispatchEvent(new KeyboardEvent("keydown", { key: "ArrowUp", bubbles: true })); g.dispatchEvent(new KeyboardEvent("keydown", { key: "ArrowUp", bubbles: true })); return true; })(document.querySelector("#queue li:nth-child(3) .queue-grip"))`)
	waitFor(t, uiWait, func() bool { return q.texts(hostCodexA) == three+"|"+one+"|"+two })
	p.until("and back", queueShows(three, one, two), uiWait)
	p.click("取消", "#queue li:nth-child(2) button", "取消")
	p.until("cancelled", queueShows(three, two)+` && document.querySelector("#queue li:nth-child(2) .queue-model")?.textContent === "GPT-6 Mini"`, uiWait)
	waitFor(t, uiWait, func() bool { return q.texts(hostCodexA) == three+"|"+two })

	// the cache keeps the queue in Codex's own section, with the model each item goes with
	cachedQueue := `(() => { const n = Object.values(JSON.parse(localStorage.getItem("tether.cache.v1") || "{}"))[0] || {}; const t = n.hosts?.codex?.threads?.[` + jsonString(hostCodexA) + `]; return { cursor: !!n.threads?.[` + jsonString(hostCodexA) + `], kept: t?.queue ? t.queue.count + "|" + t.queue.items.map((i) => i.preview + "@" + i.model).join(",") : "" }; })()`
	p.until("the cache keeps it", `((c) => !c.cursor && c.kept === `+jsonString("2|"+three+"@,"+two+"@gpt-6-mini")+`)(`+cachedQueue+`)`, uiWait)

	// a message another device queued: the node's queue.changed shows it without the page asking
	listed := p.asked("queue.list")
	q.add(hostCodexA, four)
	p.until("another device's message", queueShows(three, two, four), uiWait)
	if got := p.asked("queue.list"); got != listed {
		t.Errorf("queue.changed made the page ask queue.list %d times", got-listed)
	}

	// away from the conversation the queue changes; coming back it is read again
	p.eval(`(location.hash = "#/", true)`)
	p.until("the list", `location.hash === "#/" && !!document.getElementById("conv-list")`, uiWait)
	if _, err := q.store.Cancel(hostCodexA, q.store.List(hostCodexA)[2].ID); err != nil {
		t.Fatal(err)
	}
	q.changed(hostCodexA)
	p.open("#/codex/" + hostCodexA)
	p.until("read again", queueShows(three, two), uiWait)

	// the turn ends and the node delivers the head. Here it does not push the queue: the queue's "sent" alone
	// has the page read it again. The message shows in the thread once; the page says nothing, its send button
	// stays as it was, and what is typed in the box stays.
	p.fill("words typed meanwhile", "#msg", "synthetic words typed meanwhile")
	p.until("send's own state has settled", `!document.querySelector(".composer .send-button").dataset.state`, uiWait)
	p.quiet()
	q.turn(hostCodexA, false)
	p.until("the turn ended", `document.getElementById("gen-bar").hidden`, uiWait)
	q.deliver(hostCodexA, false)
	p.until("the delivered message in the thread; the queue read again", userCopies(three)+` === 1 && `+queueShows(two)+` && !document.getElementById("gen-bar").hidden`, uiWait)
	if got := p.delivered(three); got.Copies != 1 || len(got.Toasts) != 0 || got.State != "" || got.Box != "synthetic words typed meanwhile" {
		t.Fatalf("after the node delivered a queued message: %+v; want it once in the thread, no toast, no state on send, the box as it was", got)
	}

	// the head names a model Codex does not take: dropped, and said
	q.turn(hostCodexA, false)
	q.add(hostCodexA, four)
	p.until("four again", queueShows(two, four), uiWait)
	q.fail(hostCodexA, "model_refused")
	p.until("model refused", toastHas("排队的一条消息没发出：Codex 不接受它选的模型，已从队列里拿掉")+` && document.getElementById("toast").dataset.kind === "error" && `+queueShows(four), uiWait)

	// the last may have gone out: said, and the queue is empty
	q.fail(hostCodexA, "uncertain")
	p.until("uncertain", toastHas("排队的一条消息可能已经发出：Codex 没有及时回应，不会重发；队列已暂停，点「继续发出」再试")+` && document.getElementById("toast").dataset.kind === "error" && `+queueGone, uiWait)
	p.until("the cache lets the queue go", `(`+cachedQueue+`).kept === ""`, uiWait)
	p.noAction()
	p.clean("codex queue")
}

// Kiro waiting on an approval: the card shows, the composer stays and so does
// the way out of the turn; a message sent meanwhile is queued. Once it is
// answered and the turn has ended, the node delivers it: the thread shows it
// as any message, the queue empties, and the page says nothing.
func TestPWAHostQueueKiroAsk(t *testing.T) {
	p := pairedHostsPage(t)
	q := newHostQueues(p)
	const text = "synthetic message while kiro asks"
	p.rig.mu.Lock()
	p.rig.asks[hostKiroB] = []kiro.Ask{approval("tc-wait", "Run shell command", "go test ./internal/relay/")}
	p.rig.mu.Unlock()
	q.set(hostKiroB, "asking")
	p.viewport(375, 812)
	p.open("#/kiro/" + hostKiroB)
	p.until("the card, the way out and the composer", `!!document.querySelector('#asks [data-ask="tc-wait"]') && !document.querySelector(".conv-head .ask-stop").hidden && !document.querySelector(".composer").hidden && document.getElementById("msg").placeholder === "发消息给 Kiro" && `+queueGone, uiWait)
	p.until("the model chip", chipIs("model-chip", "Synthetic Kiro Sonnet", false), uiWait)
	p.sendText(text)
	if a := p.wantAction("kiro.conversation.send", "id", hostKiroB); a.args["text"] != text {
		t.Fatalf("send %+v", a.args)
	}
	p.until("queued", toastHas("已排队，第 1 位")+` && document.getElementById("msg").value === "" && `+queueShows(text)+` && `+oneLine, uiWait)
	p.until("the card and the way out stay", `!!document.querySelector('#asks [data-ask="tc-wait"]') && !document.querySelector(".conv-head .ask-stop").hidden && !document.querySelector(".composer").hidden`, uiWait)
	for _, width := range []int{320, 375} {
		p.viewport(width, 812)
		p.emptied()
		p.until(fmt.Sprintf("the empty box is one line at %d px", width), oneLine, uiWait)
		for _, issue := range p.layout(width) {
			t.Errorf("Kiro asking, with the composer and a queued message, at %d px: %s", width, issue)
		}
	}
	p.viewport(390, 844)

	// answered on the computer; the turn ends; the node delivers the head
	p.quiet()
	p.withdraw(hostKiroB, "tc-wait")
	q.set(hostKiroB, "")
	p.until("the card goes, the composer stays", `document.getElementById("asks").hidden && document.querySelector(".conv-head .ask-stop").hidden && !document.querySelector(".composer").hidden`, uiWait)
	p.emit(hostKiroB, map[string]any{"type": "kiro", "action": "turn_ended", "stop_reason": "end_turn"})
	q.deliver(hostKiroB, true)
	p.until("delivered", userCopies(text)+` === 1 && `+queueGone+` && !document.getElementById("gen-bar").hidden`, uiWait)
	if got := p.delivered(text); got.Copies != 1 || len(got.Toasts) != 0 || got.State != "" || got.Box != "" {
		t.Fatalf("after the node delivered a queued message: %+v; want it once in the thread, no toast, no state on send, the box empty", got)
	}
	p.noAction()
	p.clean("kiro ask and queue")
}

// DSH while a turn runs: a send is queued and the queue shows it; a question
// meanwhile shows as its card, with the composer and the way out, and a send
// then is queued too. The node delivers both in turn.
func TestPWAHostQueueDSH(t *testing.T) {
	p := pairedHostsPage(t)
	q := newHostQueues(p)
	const one, two = "synthetic queued dsh one", "synthetic queued dsh two"
	p.open("#/dsh/" + hostDSHQ)
	p.settled()
	p.until("the placeholder", `document.getElementById("msg").placeholder === "发消息给 DSH" && `+queueGone, uiWait)
	q.turn(hostDSHQ, true)
	p.until("generating", `!document.getElementById("gen-bar").hidden`, uiWait)
	p.sendText(one)
	if a := p.wantAction("dsh.conversation.send", "id", hostDSHQ); a.args["text"] != one {
		t.Fatalf("send %+v", a.args)
	}
	p.until("queued", toastHas("已排队，第 1 位")+` && document.getElementById("msg").value === "" && `+queueShows(one), uiWait)

	ask := kiro.Ask{ToolCallID: "tc-dsh-q", Kind: kiro.AskQuestion, Title: "Which synthetic branch?", Options: []kiro.Option{{Name: "main"}, {Name: "next"}}}
	p.rig.mu.Lock()
	p.rig.asks[hostDSHQ] = []kiro.Ask{ask}
	p.rig.mu.Unlock()
	p.emit(hostDSHQ, map[string]any{"type": "dsh", "ask": ask})
	p.until("the question, the way out and the composer", `!!document.querySelector('#asks [data-ask="tc-dsh-q"]') && !document.querySelector(".conv-head .ask-stop").hidden && !document.querySelector(".composer").hidden`, uiWait)
	p.sendText(two)
	p.wantAction("dsh.conversation.send", "id", hostDSHQ)
	p.until("queued behind", toastHas("已排队，第 2 位")+` && `+queueShows(one, two), uiWait)

	// answered; the turn ends; the node delivers the head, then the next after the next turn
	p.quiet()
	p.rig.mu.Lock()
	delete(p.rig.asks, hostDSHQ)
	p.rig.mu.Unlock()
	p.emit(hostDSHQ, map[string]any{"type": "dsh", "ask_cleared": "tc-dsh-q"})
	q.turn(hostDSHQ, false)
	p.until("the card goes", `document.getElementById("asks").hidden && document.getElementById("gen-bar").hidden`, uiWait)
	q.deliver(hostDSHQ, true)
	p.until("the first delivered", userCopies(one)+` === 1 && `+queueShows(two)+` && !document.getElementById("gen-bar").hidden`, uiWait)
	if got := p.delivered(one); got.Copies != 1 || len(got.Toasts) != 0 || got.State != "" {
		t.Fatalf("after the node delivered a queued message: %+v", got)
	}
	q.turn(hostDSHQ, false)
	q.deliver(hostDSHQ, true)
	p.until("the second delivered, the queue empty", userCopies(two)+` === 1 && `+userCopies(one)+` === 1 && `+queueGone, uiWait)
	p.noAction()
	p.clean("dsh queue")
}

// A node from before these hosts had a queue refuses a send mid-turn: the
// text stays in the box and in its draft, the error shows in today's words,
// and nothing is queued. Its queue.list for these conversations is empty, and
// nothing breaks.
func TestPWAHostQueueOlderNode(t *testing.T) {
	p := pairedHostsPage(t)
	q := newHostQueues(p)
	q.old.Store(true)
	p.rig.mu.Lock()
	p.rig.asks[hostKiroB] = []kiro.Ask{approval("tc-old", "Run shell command", "")}
	p.rig.asks[hostDSHQ] = []kiro.Ask{{ToolCallID: "tc-old-q", Kind: kiro.AskQuestion, Title: "Which synthetic branch?"}}
	p.rig.mu.Unlock()
	for i, c := range []struct {
		route, conv, action, why, toast string
	}{
		{"#/codex/" + hostCodexA, hostCodexA, "codex.conversation.send", "working", "Codex 正在生成，稍后再发"},
		{"#/kiro/" + hostKiroB, hostKiroB, "kiro.conversation.send", "asking", "Kiro 在等审批或提问：先回答它，再发消息"},
		{"#/kiro/" + hostKiroA, hostKiroA, "kiro.conversation.send", "working", "Kiro 正在生成，稍后再发"},
		{"#/dsh/" + hostDSHQ, hostDSHQ, "dsh.conversation.send", "asking", "DSH 在等审批或提问：先回答它，再发消息"},
	} {
		text := fmt.Sprintf("synthetic message to an older node %d", i)
		q.set(c.conv, c.why)
		p.open(c.route)
		p.settled()
		p.until(c.route+": the composer", `!document.querySelector(".composer").hidden`, uiWait)
		p.fill(c.route+": a message", "#msg", text)
		p.click(c.route+": send", ".composer .primary", "发送")
		p.wantAction(c.action, "id", c.conv)
		p.until(c.route+": the error, the text kept", toastHas(c.toast)+` && document.getElementById("toast").dataset.kind === "error" && document.getElementById("msg").value === `+jsonString(text)+` && `+queueGone, uiWait)
		p.until(c.route+": its draft kept", `(`+draftsJS+`)[`+jsonString(q.convs[c.conv]+"/"+c.conv)+`] === `+jsonString(text), uiWait)
		if n := q.store.Len(c.conv); n != 0 {
			t.Fatalf("%s: %d messages queued on an older node", c.route, n)
		}
		p.eval(`((m) => { m.value = ""; m.dispatchEvent(new Event("input", { bubbles: true })); return true; })(document.getElementById("msg"))`)
		q.set(c.conv, "")
	}
	// DSH generating, the same
	q.turn(hostDSHQ, true)
	p.fill("dsh working: a message", "#msg", "synthetic message while dsh works")
	p.click("dsh working: send", ".composer .primary", "发送")
	p.wantAction("dsh.conversation.send", "id", hostDSHQ)
	p.until("dsh working: the error, the text kept", toastHas("DSH 正在生成，稍后再发")+` && document.getElementById("msg").value === "synthetic message while dsh works" && `+queueGone, uiWait)
	p.until("the page read the queue of these conversations", `window.__tetherActions.filter((a) => a === "queue.list").length >= 4`, uiWait)
	p.noAction()
	p.clean("older node")
}

// The send errors a node still gives for these hosts show as they did.
func TestPWAHostQueueSendErrors(t *testing.T) {
	p := pairedHostsPage(t)
	q := newHostQueues(p)
	addCodexBeta(p)
	for i, c := range []struct {
		route, conv, action string
		err                 error
		model               string
		toast               string
	}{
		{"#/codex/" + hostCodexA, hostCodexA, "codex.conversation.send", protocol.NewError(protocol.CodeUnavailable, "another Codex message is still being delivered; try again"), "", "Codex 正在生成，稍后再发"},
		{"#/codex/" + hostCodexB, hostCodexB, "codex.conversation.send", protocol.NewError(protocol.CodeUnavailable, "send: an earlier send to this conversation has not settled"), "", "Codex 上一句还没发完，稍后再发"},
		{"#/kiro/" + hostKiroA, hostKiroA, "kiro.conversation.send", protocol.NewError(protocol.CodeUnavailable, "no Kiro window with tether's bridge has this conversation's project open; open the project in Kiro"), "", "Kiro 里没有打开这个项目的窗口：在电脑上打开这个项目再发"},
		{"#/dsh/" + hostDSHQ, hostDSHQ, "dsh.conversation.send", protocol.NewError(protocol.CodeUnavailable, "DSH is not running"), "", "电脑上的 DSH 没开"},
		{"#/dsh/" + hostDSHQ, hostDSHQ, "dsh.conversation.send", protocol.NewError(protocol.CodeUnavailable, "tether's DSH bridge is not installed"), "", "tether 的 DSH 插件没装"},
		{"#/dsh/" + hostDSHQ, hostDSHQ, "dsh.conversation.send", protocol.NewError(protocol.CodeUnavailable, "tether's DSH bridge is out of date; restart DSH"), "", "tether 的 DSH 插件是旧版，重启 DSH 后生效"},
		{"#/dsh/" + hostDSHQ, hostDSHQ, "dsh.conversation.send", protocol.NewError(protocol.CodeBadRequest, "unknown model; nothing was sent"), "synthetic/dsh-pro", "选的模型没被接受，没有发出去（unknown model; nothing was sent）：换一个，或不选模型再试"},
	} {
		text := fmt.Sprintf("synthetic message the node refuses %d", i)
		p.open(c.route)
		p.settled()
		if c.model != "" {
			p.openModelChoice("model-chip")
			p.pickModel(c.model, false)
			p.until(c.route+": chosen", noModelDialog+` && document.getElementById("model-chip").dataset.chosen === "true"`, uiWait)
		}
		q.refuse(c.conv, c.err)
		p.fill(c.route+": a message", "#msg", text)
		p.click(c.route+": send", ".composer .primary", "发送")
		if a := p.wantAction(c.action, "id", c.conv); c.model != "" && a.args["model"] != c.model {
			t.Fatalf("%s: send %+v", c.route, a.args)
		}
		p.until(c.route+": "+c.toast, toastHas(c.toast)+` && document.getElementById("msg").value === `+jsonString(text)+` && `+queueGone, uiWait)
		p.eval(`((m) => { m.value = ""; m.dispatchEvent(new Event("input", { bubbles: true })); return true; })(document.getElementById("msg"))`)
	}
	p.noAction()
	p.clean("send errors")
}

// What the queue of these hosts looks like, at 375 px in both schemes: a Codex
// conversation whose turn runs with two messages waiting, one of them with
// its model; a Kiro conversation waiting on an approval, with the composer
// and a message sent meanwhile.
func TestPWAHostQueueScreenshots(t *testing.T) {
	p := pairedHostsPage(t)
	q := newHostQueues(p)
	out := screenshotDir(t)
	t.Logf("screenshots: %s", out)
	shot := func(name string) {
		t.Helper()
		for _, scheme := range []string{"light", "dark"} {
			p.scheme(scheme)
			p.viewport(375, 812)
			p.eval(`new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(() => r(true))))`)
			p.eval(`((s) => { if (s) s.scrollTop = s.scrollHeight; return true; })(document.querySelector(".conversation-scroll"))`)
			p.pinShimmer()
			p.screenshot(filepath.Join(out, fmt.Sprintf("hostqueue-%s-375-%s.png", name, scheme)), 375, 812)
		}
		p.scheme("light")
	}

	p.viewport(375, 812)
	p.open("#/codex/" + hostCodexA)
	p.settled()
	q.turn(hostCodexA, true)
	p.until("generating", `!document.getElementById("gen-bar").hidden`, uiWait)
	p.sendText("Synthetic: run the relay tests once the build is done")
	p.wantAction("codex.conversation.send", "id", hostCodexA)
	p.openModelChoice("model-chip")
	p.pickModel("gpt-6-mini", false)
	p.click("done", "#model-dialog .dialog-actions .btn", "完成")
	p.until("chosen", noModelDialog+` && `+chipIs("model-chip", "GPT-6 Mini", true), uiWait)
	p.sendText("Synthetic: then tag the release candidate")
	p.wantAction("codex.conversation.send", "id", hostCodexA)
	p.until("two queued", queueShows("Synthetic: run the relay tests once the build is done", "Synthetic: then tag the release candidate"), uiWait)
	p.until("the toast gone", `document.getElementById("toast").hidden`, 8*time.Second)
	shot("codex")

	p.rig.mu.Lock()
	p.rig.asks[hostKiroB] = []kiro.Ask{approval("tc-shot", "Run shell command", "go test ./internal/relay/")}
	p.rig.mu.Unlock()
	q.set(hostKiroB, "asking")
	p.open("#/kiro/" + hostKiroB)
	p.until("the card and the composer", `!!document.querySelector('#asks [data-ask="tc-shot"]') && !document.querySelector(".composer").hidden`, uiWait)
	p.sendText("Synthetic: after that, update the changelog")
	p.wantAction("kiro.conversation.send", "id", hostKiroB)
	p.until("queued", queueShows("Synthetic: after that, update the changelog"), uiWait)
	p.until("the toast gone", `document.getElementById("toast").hidden`, 8*time.Second)
	shot("kiro-ask")
	p.viewport(390, 844)
	p.noAction()
	p.clean("host queue screenshots")
}
