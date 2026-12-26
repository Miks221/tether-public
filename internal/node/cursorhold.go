package node

// The maintenance hold (`tether cursor hold` / `release`, local only): while
// it lasts the node starts no Cursor (the watch loop, cursor.open, new
// chats, deeplinks, restarts, account switches) and touches no state.vscdb
// (the reader is closed and its index dropped; history, login sync and the
// Cursor account actions are refused), so that a cleanup can quit Cursor,
// prune, checkpoint or swap the database. The hold is written to the state
// directory before it takes effect, survives a node restart and always ends
// by itself; the reader that follows starts its index over, since a VACUUM
// renumbers rows.

import (
	"context"
	"encoding/json"
	"time"

	"github.com/Miks221/tether-public/internal/cursorhold"
	"github.com/Miks221/tether-public/internal/protocol"
)

const (
	actionCursorHold    = "cursor.hold"
	actionCursorRelease = "cursor.release"
	// holdCloseWait bounds how long cursor.hold waits for the history's
	// statements in flight; each of them is bounded by a few seconds.
	holdCloseWait = 20 * time.Second
)

// HoldStatus is cursor.hold's and cursor.release's answer, and the hold in
// cursor.status.
type HoldStatus struct {
	Held   bool       `json:"held"`
	Since  *time.Time `json:"since,omitempty"`
	Until  *time.Time `json:"until,omitempty"`
	Reason string     `json:"reason,omitempty"`
	// HistoryClosed: the node holds no state.vscdb handle (cursor.hold).
	HistoryClosed *bool `json:"history_closed,omitempty"`
	// Released: a hold was lifted (cursor.release).
	Released *bool `json:"released,omitempty"`
}

func (n *Node) registerCursorHold() {
	n.HandleLocal(actionCursorHold, n.cursorHoldAction)
	n.HandleLocal(actionCursorRelease, n.cursorReleaseAction)
}

// loadCursorHold picks up a hold a node before this one recorded.
func (n *Node) loadCursorHold() {
	h, ok, err := cursorhold.Read(n.cfg.CursorHoldPath())
	if err != nil {
		n.log.Warn("cursor hold file ignored", "err", err.Error())
		return
	}
	if !ok || !h.Active(n.now()) {
		_ = cursorhold.Remove(n.cfg.CursorHoldPath())
		return
	}
	n.mu.Lock()
	n.cursorHold = h
	n.mu.Unlock()
	n.log.Info("cursor held", "reason", h.Reason, "until", h.Until.Format(time.RFC3339), "restored", true)
}

func (n *Node) heldLocked() bool { return n.cursorHold.Active(n.now()) }

// historyHeld reports a hold that lasts now.
func (n *Node) historyHeld() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.heldLocked()
}

func (n *Node) holdErrorLocked() error {
	return protocol.NewError(protocol.CodeUnavailable, "Cursor is held for maintenance (%s) until %s",
		n.cursorHold.Reason, n.cursorHold.Until.Local().Format("15:04:05"))
}

// cursorHeldError is the refusal of an action a hold stops; nil without one.
func (n *Node) cursorHeldError() error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if !n.heldLocked() {
		return nil
	}
	return n.holdErrorLocked()
}

// launchGate is the launcher's gate: nothing starts Cursor during a hold.
func (n *Node) launchGate() error { return n.cursorHeldError() }

func (n *Node) holdStatusLocked() HoldStatus {
	if !n.heldLocked() {
		return HoldStatus{}
	}
	since, until := n.cursorHold.Since, n.cursorHold.Until
	return HoldStatus{Held: true, Since: &since, Until: &until, Reason: n.cursorHold.Reason}
}

func (n *Node) holdStatus() HoldStatus {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.holdStatusLocked()
}

// cursorHoldAction starts or renews the hold: {for: "45m", reason}. The file
// is written first; the answer comes once the history reader is closed.
func (n *Node) cursorHoldAction(_ context.Context, _ Caller, args json.RawMessage) (any, error) {
	var a struct {
		For    string `json:"for"`
		Reason string `json:"reason"`
	}
	if len(args) > 0 {
		if err := decodeArgs(args, &a); err != nil {
			return nil, err
		}
	}
	d := cursorhold.DefaultFor
	if a.For != "" {
		var err error
		if d, err = time.ParseDuration(a.For); err != nil {
			return nil, protocol.NewError(protocol.CodeBadRequest, "for: a duration such as 45m")
		}
	}
	h, err := cursorhold.New(n.now(), d, a.Reason)
	if err != nil {
		return nil, protocol.NewError(protocol.CodeBadRequest, "%v", err)
	}
	n.cursorHoldMu.Lock()
	if err := cursorhold.Write(n.cfg.CursorHoldPath(), h); err != nil {
		n.cursorHoldMu.Unlock()
		n.log.Warn("cursor hold not recorded", "err", err.Error())
		return nil, protocol.NewError(protocol.CodeUnavailable, "hold not recorded")
	}
	n.mu.Lock()
	n.cursorHold = h
	n.mu.Unlock()
	n.cursorHoldMu.Unlock()
	closed := n.closeHistory(holdCloseWait)
	n.log.Info("cursor held", "reason", h.Reason, "until", h.Until.Format(time.RFC3339), "history_closed", closed)
	st := n.holdStatus()
	st.HistoryClosed = &closed
	if !closed {
		return st, protocol.NewError(protocol.CodeUnavailable, "held, but the history reader did not close within %s", holdCloseWait)
	}
	return st, nil
}

// cursorReleaseAction ends the hold; with none it answers released: false.
func (n *Node) cursorReleaseAction(_ context.Context, _ Caller, args json.RawMessage) (any, error) {
	if len(args) > 0 && string(args) != "{}" && string(args) != "null" {
		return nil, protocol.NewError(protocol.CodeBadRequest, "cursor.release takes no arguments")
	}
	n.cursorHoldMu.Lock()
	if err := cursorhold.Remove(n.cfg.CursorHoldPath()); err != nil {
		n.cursorHoldMu.Unlock()
		n.log.Warn("cursor hold file not removed", "err", err.Error())
		return nil, protocol.NewError(protocol.CodeUnavailable, "hold file not removed")
	}
	n.mu.Lock()
	was := n.heldLocked()
	reason := n.cursorHold.Reason
	n.cursorHold = cursorhold.Hold{}
	n.mu.Unlock()
	n.cursorHoldMu.Unlock()
	if was {
		n.endHold(reason, "released")
	}
	return HoldStatus{Released: &was}, nil
}

// endHold lets the history and the watch loop go again.
func (n *Node) endHold(reason, how string) {
	n.closeHistory(holdCloseWait) // resets a failure kept from the hold; a reader opened since starts over anyway
	n.log.Info("cursor hold ended", "reason", reason, "how", how)
	n.kickHistory()
}

// syncCursorHold follows the hold file (the watch loop's tick): a hold the
// CLI recorded while this node was not answering takes effect, one whose
// file went away or whose time is up ends. An unreadable file changes
// nothing.
func (n *Node) syncCursorHold() {
	path := n.cfg.CursorHoldPath()
	n.cursorHoldMu.Lock()
	h, ok, err := cursorhold.Read(path)
	if err != nil {
		n.cursorHoldMu.Unlock()
		return
	}
	now := n.now()
	n.mu.Lock()
	cur := n.cursorHold
	var started, ended bool
	switch {
	case ok && h.Active(now):
		if !h.Until.Equal(cur.Until) || h.Reason != cur.Reason {
			n.cursorHold = h
			started = !cur.Active(now)
		}
	case !cur.Until.IsZero():
		n.cursorHold = cursorhold.Hold{}
		ended = true
	}
	n.mu.Unlock()
	if ok && !h.Active(now) {
		_ = cursorhold.Remove(path)
	}
	n.cursorHoldMu.Unlock()
	if started {
		closed := n.closeHistory(holdCloseWait)
		n.log.Info("cursor held", "reason", h.Reason, "until", h.Until.Format(time.RFC3339), "history_closed", closed, "from_file", true)
	}
	if ended {
		how := "expired"
		if cur.Active(now) {
			how = "released"
		}
		n.endHold(cur.Reason, how)
	}
}
