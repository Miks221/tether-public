package node

// What runs in Cursor, from the windows themselves. Each window's script
// reports the conversations Cursor runs there (in front or not) and the
// tool call each is in; a script that cannot read that, or is older than
// the report, says nothing of it. A conversation one window names runs. When
// every window says what runs, a conversation none names does not, whatever
// its record (unfinishedRunAt outlives a turn that died with Cursor) or a
// hook without its stop says, save a record or hook younger than the
// windows' next report. Without that, a record counts only once the Cursor
// running now has written it, and none while Cursor is not running; hook
// state goes with the main process it came from.

import (
	"slices"
	"time"

	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/cursor/hooks"
	"github.com/Miks221/tether-public/internal/protocol"
)

const (
	maxRunning = 32 // conversations the node takes from one report
	// runFresh: a record written or a busy hook come this recently may be
	// ahead of the windows' next report (a script reports every half second)
	runFresh = 2 * time.Second
	// lateHook: a busy hook this soon after the windows saw its turn end is
	// that turn's (a hook process takes up to a second and a half)
	lateHook = 2 * time.Second
	// runSettle: how long a turn the windows saw end shows as completed
	// while its record still says it runs
	runSettle = 30 * time.Second
	// defaultRosterSettle: after a window came or went, the windows that say
	// what runs are not the whole story until this long has passed (a script
	// tries to reconnect every 15 s at the most)
	defaultRosterSettle = 20 * time.Second
)

// RunningConv is a conversation a window runs now, with the tool call in
// progress when the script found one.
type RunningConv struct {
	Conversation string       `json:"conversation"`
	Tool         *RunningTool `json:"tool,omitempty"`
}

// RunningTool is a tool call in progress: Cursor's own name for it and, of
// its arguments, the ones a tool summary reads (hooks.SummaryKeys).
type RunningTool struct {
	Name string         `json:"name"`
	Args map[string]any `json:"args,omitempty"`
}

// windowRun is what one connected window has said of the conversations
// that run in it (n.windowRuns, by bridge connection).
type windowRun struct {
	said     bool                          // it has said what runs on this connection: its script can
	runs     map[string]*protocol.Activity // what its last report that could say named, with the tool each is in (nil: none named)
	stale    bool                          // its latest report could not say; the last word stands
	cut      bool                          // the script names fewer than run
	stops    map[string]StoppedConv        // what its last report says stopped (stops.go); nil: it does not say
	statuses map[string]string             // the in-memory status of what it has loaded; nil: it does not say
	// sidebar is what its sidebar showed last (cursorsidebar.go), nil
	// until a report on this connection said; sideCut: that report names
	// fewer than it shows; sideEdges: that report was complete, so the
	// next complete one may raise pushes.
	sidebar   map[string]string
	sideCut   bool
	sideEdges bool
}

// runningOf is what the node takes of a report's running list: valid ids,
// at most maxRunning, and for each the tool it is in, summed up as the
// history's tool rows are (the description first); nil when the report
// does not say what runs. cut: more run than the result names.
func runningOf(st BridgeState) (map[string]*protocol.Activity, bool) {
	if st.Running == nil {
		return nil, false
	}
	out := map[string]*protocol.Activity{}
	cut := st.RunningIncomplete
	for _, r := range *st.Running {
		if !validConv(r.Conversation) {
			continue
		}
		if len(out) >= maxRunning {
			cut = true
			break
		}
		var a *protocol.Activity
		if r.Tool != nil && askID(r.Tool.Name) { // the bounds of a question's ids
			a = &protocol.Activity{Kind: protocol.ActivityTool, Name: r.Tool.Name, Summary: hooks.ToolSummary(r.Tool.Args)}
		}
		out[r.Conversation] = a
	}
	return out, cut
}

// windowCame registers a window that has said nothing yet.
func (n *Node) windowCame(c *bridgeConn) {
	n.mu.Lock()
	n.windowRuns[c.id] = &windowRun{}
	n.rosterAt = n.now()
	n.mu.Unlock()
}

// windowGone drops what a window that went away said. Its conversations may
// still run (a window that reloads comes back with them): none counts as
// ended, and the rest of the windows are not the whole story for a while.
func (n *Node) windowGone(c *bridgeConn) {
	n.subagentsWindowGone(c)
	n.mu.Lock()
	delete(n.windowRuns, c.id)
	n.sidebarView = n.sidebarMergedLocked()
	n.rosterAt = n.now()
	n.mu.Unlock()
}

// noteRuns records what window c's report says runs there (runs nil: it
// cannot say) and passes the turns that began or ended in no other window's
// report on to the queue.
func (n *Node) noteRuns(c *bridgeConn, runs map[string]*protocol.Activity, cut bool) {
	now := n.now()
	n.mu.Lock()
	w := n.windowRuns[c.id]
	if w == nil {
		n.mu.Unlock()
		return
	}
	if runs == nil {
		w.stale = w.said
		n.mu.Unlock()
		return
	}
	before := n.runningSetLocked()
	w.said, w.stale, w.runs, w.cut = true, false, runs, cut
	after := n.runningSetLocked()
	var began, ended []string
	for conv := range after {
		if !before[conv] {
			began = append(began, conv)
			delete(n.runEnded, conv)
		}
	}
	for conv := range before {
		if !after[conv] {
			ended = append(ended, conv)
			n.runEnded[conv] = now
		}
	}
	for conv, at := range n.runEnded {
		if now.Sub(at) >= runSettle {
			delete(n.runEnded, conv)
		}
	}
	n.mu.Unlock()
	slices.Sort(began)
	slices.Sort(ended)
	for _, conv := range began {
		n.observeRun(conv, true)
	}
	for _, conv := range ended {
		n.observeRun(conv, false)
	}
}

// runningSetLocked: the conversations some window names as running.
func (n *Node) runningSetLocked() map[string]bool {
	out := map[string]bool{}
	for _, w := range n.windowRuns {
		for conv := range w.runs {
			out[conv] = true
		}
	}
	return out
}

// runningLocked: some window names conv as running.
func (n *Node) runningLocked(conv string) bool {
	for _, w := range n.windowRuns {
		if _, ok := w.runs[conv]; ok {
			return true
		}
	}
	return false
}

// windowNames reports whether some window names conv as running: what it
// does is then the windows' word, not a hook's.
func (n *Node) windowNames(conv string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.runningLocked(conv)
}

// runsKnownLocked: every connected window says what runs in it, all of it,
// and none has come or gone for n.rosterSettle.
func (n *Node) runsKnownLocked(now time.Time) bool {
	if len(n.windowRuns) == 0 || now.Sub(n.rosterAt) < n.rosterSettle {
		return false
	}
	for _, w := range n.windowRuns {
		if !w.said || w.stale || w.cut {
			return false
		}
	}
	return true
}

// freshHookLocked: a busy hook of conv came less than runFresh ago, and not
// as the late echo of a turn the windows saw end.
func (n *Node) freshHookLocked(conv string, now time.Time) bool {
	at, ok := n.hookAt[conv]
	if !ok || !n.generating[conv] || now.Sub(at) >= runFresh {
		return false
	}
	ended, seen := n.runEnded[conv]
	return !seen || at.Sub(ended) >= lateHook
}

// windowActivities is what the windows say each conversation they name
// does: the tool call it is in, else working. With several windows naming
// one, the first (by connection) that names its tool says it.
func (n *Node) windowActivities() map[string]*protocol.Activity {
	n.mu.Lock()
	defer n.mu.Unlock()
	ids := make([]int, 0, len(n.windowRuns))
	for id := range n.windowRuns {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	out := map[string]*protocol.Activity{}
	for _, id := range ids {
		for conv, a := range n.windowRuns[id].runs {
			if a != nil && (out[conv] == nil || out[conv].Kind != protocol.ActivityTool) {
				cp := *a
				out[conv] = &cp
			} else if out[conv] == nil {
				w := activityWorking
				out[conv] = &w
			}
		}
	}
	// Merge once, instead of publishing a hook over a live phase and
	// correcting it on the next poll. Glass and Molten have priority.
	for id, r := range n.hookRuns {
		if out[id] == nil && n.generating[id] && !r.ended && r.activity != nil {
			a := *r.activity
			out[id] = &a
		}
	}
	return out
}

// dropHooksLocked forgets what hooks said runs: the main process they came
// from is gone, and the stops it owed will never come.
func (n *Node) dropHooksLocked() {
	clear(n.generating)
	clear(n.hookAt)
	clear(n.hookRuns)
}

// cursorMainStart is when the Cursor main process running now started: the
// process probe's start, else what a window of that process said in its
// hello; zero when neither is known.
func (n *Node) cursorMainStart() time.Time {
	n.mu.Lock()
	running, pid, started := n.cursorRunning, n.cursorPID, n.cursorStarted
	n.mu.Unlock()
	if running && !started.IsZero() {
		return started
	}
	var latest int64
	for _, c := range n.br.list() {
		if h := c.hello; h.MainStart > latest && (!running || pid == 0 || h.MainPID == pid) {
			latest = h.MainStart
		}
	}
	if latest == 0 {
		return time.Time{}
	}
	return time.UnixMilli(latest)
}

// cursorRow is whether a history row's conversation runs now and the status
// the row shows; start is when the running Cursor started (zero: unknown).
// The record's flag counts, while every window says what runs, only for a
// record written less than runFresh ago and after the windows last saw the
// conversation end (the start of a turn not reported yet); otherwise only
// for a record the Cursor running now has written, and none while Cursor
// is not running. A turn that died shows as stopped (aborted), as Cursor
// shows an interrupted run once it loads it; one the windows saw end within
// runSettle as completed while its record catches up, never aborted. A
// conversation that waits for an answer is alive: its row is left as it is.
// One a window has loaded shows the status that window holds for it.
func (n *Node) cursorRow(c db.Conversation, start time.Time, asking bool) (bool, string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.generatingLocked(c.ID) {
		return true, c.Status
	}
	if asking {
		return false, c.Status
	}
	if s := n.windowStatusLocked(c.ID); s != "" && s != "generating" {
		return false, s
	}
	if !c.Generating {
		return false, c.Status
	}
	now := n.now()
	written := time.UnixMilli(c.UpdatedAt)
	ended, seen := n.runEnded[c.ID]
	switch {
	case n.runsKnownLocked(now):
		if now.Sub(written) < runFresh && (!seen || written.After(ended)) {
			return true, c.Status
		}
	case n.cursorKnown && !n.cursorRunning && len(n.windowRuns) == 0:
		// Cursor is not running, nor are its turns
	case start.IsZero() || !written.Before(start):
		return true, c.Status
	}
	if seen && now.Sub(ended) < runSettle {
		return false, "completed"
	}
	return false, "aborted"
}

// observeRun takes a conversation that began or stopped running in the
// windows' reports, in front or not: like a front report, the start marks
// the turn a message was sent for as started, and after the end the queue
// is tried once the grace for a stop hook is over.
func (n *Node) observeRun(conv string, running bool) {
	n.observeTurn(conv, running, "")
	n.mu.Lock()
	if st := n.dispatch[conv]; st != nil && running && (!st.recovery || st.resumed) {
		st.started = true
	}
	t := n.turns[conv]
	inGrace := t != nil && n.now().Before(t.until)
	n.mu.Unlock()
	if running || inGrace || n.Queue.Len(conv) == 0 {
		return
	}
	go n.tryDispatch(conv, "idle")
}
