package node

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Miks221/tether-public/internal/protocol"
)

// Cursor's own per-conversation send queue: messages typed in the desktop
// while a turn runs. An agent window reports them; a queue.list that asked
// with_cursor shows them as cursor_items (queue.changed always does), the
// node holds tether's own dispatch until they are gone, and a client's
// delete goes on as queue_remove. There is no edit: the agent handle
// exposes getQueueItems and removeFromQueue, not an update of the text.
// queue.edit of one of these items is the same bad_request as move and
// prioritize. Nothing about them is written down: not in the event store,
// not in the log except the conversation id and how many there are.

// CursorQueued is one item of Cursor's own send queue.
type CursorQueued struct {
	Conversation string `json:"conversation"`
	ID           string `json:"id"`
	Text         string `json:"text"`
	Model        string `json:"model,omitempty"`
}

// cursorQueueRow is what a with_cursor queue.list and queue.changed show of
// one Cursor-own item: the same shape as a tether row's preview, with id
// not item_id.
type cursorQueueRow struct {
	ID      string `json:"id"`
	Preview string `json:"preview"`
	Model   string `json:"model,omitempty"`
}

// queueView is queue.changed, and queue.list / cancel / move / prioritize / edit
// when the caller sent with_cursor: tether's items (preview only, unless
// queue.list named full_item), and Cursor's own when a window has said what
// they are. Without with_cursor those five still return the array older
// pages and CLIs map over.
// queueFace is why a queue with items is not going out. Held is a stop
// (stopped, failed, interrupted, uncertain, surface) and waiting is ask,
// turn, subagents or unreachable. Since is unix milliseconds. Words stay
// short; there is no message body.
type queueFace struct {
	Held    string `json:"held,omitempty"`
	Waiting string `json:"waiting,omitempty"`
	Since   int64  `json:"since,omitempty"`
}

type queueView struct {
	Items       []queueEntry      `json:"items"`
	CursorItems *[]cursorQueueRow `json:"cursor_items,omitempty"`
	State       *queueFace        `json:"state,omitempty"`
}

const (
	maxCursorQueued     = 32
	maxCursorQueuedConv = 8
)

var queuedID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// cursorQueuedOf is the part of a window's report the node takes: valid
// conversation and item ids, text on one line cut at 300, a short model
// name, bounded counts. A nil input stays nil (the script did not say); an
// empty input stays empty (none).
func cursorQueuedOf(in []CursorQueued) []CursorQueued {
	if in == nil {
		return nil
	}
	out := make([]CursorQueued, 0, len(in))
	per := map[string]int{}
	for _, q := range in {
		if len(out) >= maxCursorQueued {
			break
		}
		if !validConv(q.Conversation) || !queuedID.MatchString(q.ID) {
			continue
		}
		if per[q.Conversation] >= maxCursorQueuedConv {
			continue
		}
		per[q.Conversation]++
		item := CursorQueued{Conversation: q.Conversation, ID: q.ID, Text: terminalText(q.Text)}
		if m := queuedModel(q.Model); m != "" {
			item.Model = m
		}
		out = append(out, item)
	}
	return out
}

// queuedModel is a short plain model name the node will pass on; anything
// else is dropped.
func queuedModel(s string) string {
	if s == "" || len(s) > 64 || !utf8.ValidString(s) {
		return ""
	}
	if strings.ContainsFunc(s, func(r rune) bool { return r < 0x20 || r == 0x7f || unicode.IsSpace(r) }) {
		return ""
	}
	return s
}

// cursorQueued are Cursor's own items of conv, as the windows report them.
func (n *Node) cursorQueued(conv string) []CursorQueued {
	out := []CursorQueued{}
	seen := map[string]bool{}
	for _, w := range n.br.list() {
		for _, q := range w.snapshot().Queued {
			if q.Conversation == conv && !seen[q.ID] {
				seen[q.ID] = true
				out = append(out, q)
			}
		}
	}
	return out
}

// cursorHasQueued is true when a window has reported at least one of
// Cursor's own items for conv. A window that has not said (nil) does not
// count; [] is none.
func (n *Node) cursorHasQueued(conv string) bool {
	return len(n.cursorQueued(conv)) > 0
}

// cursorQueueReported is true when any window has said what Cursor's own
// queue is (including none).
func (n *Node) cursorQueueReported() bool {
	for _, w := range n.br.list() {
		if w.snapshot().Queued != nil {
			return true
		}
	}
	return false
}

func (n *Node) cursorQueueRows(conv string) (rows []cursorQueueRow, ok bool) {
	if !n.cursorQueueReported() {
		return nil, false
	}
	rows = make([]cursorQueueRow, 0)
	for _, q := range n.cursorQueued(conv) {
		row := cursorQueueRow{ID: q.ID, Preview: q.Text}
		if q.Model != "" {
			row.Model = q.Model
		}
		rows = append(rows, row)
	}
	return rows, true
}

func (n *Node) queueView(conv string) queueView {
	return n.queueViewOf(conv, "")
}

func (n *Node) queueViewOf(conv, fullItem string) queueView {
	v := queueView{Items: entriesOf(n.Queue.List(conv), fullItem)}
	if n.owned(conv) {
		rows := n.moltenComputerRows(conv)
		v.CursorItems = &rows
	} else if rows, ok := n.cursorQueueRows(conv); ok {
		v.CursorItems = &rows
	}
	if len(v.Items) > 0 || v.CursorItems != nil && len(*v.CursorItems) > 0 {
		v.State = n.queueState(conv)
	}
	return v
}

// queueState is the face of conv's queue. Callers hold neither n.mu nor
// hq.mu. A stop hold wins. Otherwise a card, a question, a running turn,
// a judgement still open, or a Molten that is not taking writes.
func (n *Node) queueState(conv string) *queueFace {
	n.mu.Lock()
	h := n.holds[conv]
	n.mu.Unlock()
	if h.stop {
		why := h.why
		if why == "" {
			why = "stopped"
		}
		since := h.since
		if since.IsZero() {
			since = h.stopAt
		}
		if since.IsZero() {
			since = n.now()
		}
		return &queueFace{Held: why, Since: since.UnixMilli()}
	}
	if h.network && !h.card {
		return n.waitingFace(conv, "unreachable")
	}
	if h.card {
		return n.waitingFace(conv, "ask")
	}
	host := ""
	if qh := n.queueHostOf(conv); qh != nil {
		host = qh.name
	}
	if host == hostCursorMolten {
		if sess, listed := n.moltenSessions(); listed {
			if s, ok := sess[conv]; ok {
				if s.ask {
					return n.waitingFace(conv, "ask")
				}
				if moltenSubagentGap(s, true) {
					return n.waitingFace(conv, "subagents")
				}
				if s.gen {
					return n.waitingFace(conv, "turn")
				}
			}
		}
	}
	if host == "" || host == hostCursor {
		if n.cursorAsking(conv) {
			return n.waitingFace(conv, "ask")
		}
		if n.Generating(conv) {
			return n.waitingFace(conv, "turn")
		}
	}
	switch host {
	case hostCodex, hostKiro, hostDSH, hostAntigravity:
		f := n.hostFlags(host)[conv]
		if f.asking {
			return n.waitingFace(conv, "ask")
		}
		if f.generating {
			return n.waitingFace(conv, "turn")
		}
	}
	if n.hq.judging(conv) {
		return n.waitingFace(conv, "turn")
	}
	if host == hostCursorMolten {
		if _, listed := n.moltenSessions(); !listed {
			return n.waitingFace(conv, "unreachable")
		}
	}
	return nil
}

func queuedConvs(qs []CursorQueued) map[string]bool {
	out := map[string]bool{}
	for _, q := range qs {
		out[q.Conversation] = true
	}
	return out
}

func queuedSame(a, b CursorQueued) bool {
	return a.Conversation == b.Conversation && a.ID == b.ID && a.Text == b.Text && a.Model == b.Model
}

func queuedOfConv(qs []CursorQueued, conv string) []CursorQueued {
	return slices.DeleteFunc(slices.Clone(qs), func(q CursorQueued) bool { return q.Conversation != conv })
}

// onQueued tells the clients a conversation's queue.changed when Cursor's
// own items for it changed, and lets tether's queue go on once they are gone.
func (n *Node) onQueued(prev, st BridgeState) {
	if prev.Queued == nil && st.Queued == nil {
		return
	}
	convs := queuedConvs(prev.Queued)
	for k := range queuedConvs(st.Queued) {
		convs[k] = true
	}
	ids := make([]string, 0, len(convs))
	for k := range convs {
		ids = append(ids, k)
	}
	slices.Sort(ids)
	for _, conv := range ids {
		before, after := queuedOfConv(prev.Queued, conv), queuedOfConv(st.Queued, conv)
		if slices.EqualFunc(before, after, queuedSame) {
			continue
		}
		n.log.Info("cursor queue", "conversation", conv, "items", len(n.cursorQueued(conv)))
		n.emitQueue(conv)
		if n.Queue.Len(conv) > 0 && !n.cursorHasQueued(conv) {
			go func(conv string) {
				select {
				case <-n.ctx.Done():
					return
				case <-time.After(n.dispatchSettle):
				}
				n.tryDispatch(conv, "idle")
			}(conv)
		}
	}
}

func (n *Node) cursorQueuedWindow(conv, id string) *bridgeConn {
	var w *bridgeConn
	for _, x := range n.br.list() {
		for _, q := range x.snapshot().Queued {
			if q.Conversation == conv && q.ID == id {
				w = x
			}
		}
	}
	return w
}

func (n *Node) dropReportedQueued(w *bridgeConn, conv, id string) {
	w.mu.Lock()
	prev := w.state
	if prev.Queued != nil {
		next := slices.Clone(prev.Queued)
		w.state.Queued = slices.DeleteFunc(next, func(q CursorQueued) bool { return q.Conversation == conv && q.ID == id })
	}
	st := w.state
	w.mu.Unlock()
	n.onQueued(prev, st)
}

func (n *Node) cancelCursorQueued(ctx context.Context, conv, id string, w *bridgeConn, withCursor bool) (any, error) {
	if w == nil {
		return nil, protocol.NewError(protocol.CodeBadRequest, "no such queue item")
	}
	_, err := n.br.call(ctx, w, "queue_remove", map[string]any{"conversation": conv, "item_id": id}, bridgeCallTimeout)
	if err != nil {
		return nil, cursorQueueError(err)
	}
	n.dropReportedQueued(w, conv, id)
	n.log.Info("cursor queue", "conversation", conv, "items", len(n.cursorQueued(conv)))
	return n.queueReply(conv, withCursor), nil
}

func cursorQueueError(err error) error {
	var eb *errBridge
	if !errors.As(err, &eb) {
		return bridgeError("queue cancel", err)
	}
	switch eb.reason {
	case "gone":
		return protocol.NewError(protocol.CodeBadRequest, "no such queue item")
	case "unsupported":
		return protocol.NewError(protocol.CodeUnsupported, "queue cancel: the Cursor bridge is older than this node; patch Cursor again and reload it")
	}
	return bridgeError("queue cancel", err)
}
