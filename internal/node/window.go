package node

// Window tools for `tether cursor inspect` and `tether cursor reload`, in
// place of Cursor's debug port: both go to the bridge of every connected
// window, which has proven it holds the bridge key. Local-only: a device can
// neither look into a window nor reload it.

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"time"

	"github.com/Miks221/tether-public/internal/protocol"
)

const (
	actionCursorInspect = "cursor.inspect"
	actionCursorReload  = "cursor.reload"
	windowToolTimeout   = 5 * time.Second
	maxProbeSelector    = 300
	maxProbeFiber       = 60
)

// reloadGrace is how long a window that took a reload is not asked to
// reload again; one that reloads is gone sooner.
var reloadGrace = 10 * time.Second

const hooksBusy = "Cursor's hooks report a conversation of this folder generating; if none is, reload the window by hand (Developer: Reload Window)"

const windowRunsBusy = "a conversation runs in this window, or the window cannot tell what runs now; try again once it is done"

func (n *Node) registerWindowTools() {
	n.HandleLocal(actionCursorInspect, n.cursorInspect)
	n.HandleLocal(actionCursorReload, n.cursorReload)
}

// WindowResult is one window's answer to inspect or reload.
type WindowResult struct {
	Window    int             `json:"window"`
	Workspace string          `json:"workspace,omitempty"`
	Result    json.RawMessage `json:"result,omitempty"`
	Error     string          `json:"error,omitempty"`
}

var errWindowBusy = &errBridge{reason: "busy"}

// windows lists the connected windows, oldest first.
func (n *Node) windows(what string) ([]*bridgeConn, error) {
	conns := n.br.list()
	if len(conns) == 0 {
		return nil, bridgeError(what, errNoBridge)
	}
	sort.Slice(conns, func(i, j int) bool { return conns[i].id < conns[j].id })
	return conns, nil
}

func windowResult(c *bridgeConn, raw json.RawMessage, err error) WindowResult {
	r := WindowResult{Window: c.hello.WindowID, Workspace: c.workspace, Result: raw}
	if err != nil {
		r.Result, r.Error = nil, windowError(err)
	}
	return r
}

func windowError(err error) string {
	var eb *errBridge
	switch {
	case errors.As(err, &eb) && eb.reason == "unsupported":
		return "the Cursor bridge is older than this node; patch Cursor again and reload it once by hand"
	case errors.As(err, &eb) && eb.reason == "busy":
		return "a conversation is generating or a request is under way in this window; try again once it is done"
	case errors.As(err, &eb):
		return eb.reason
	case errors.Is(err, errBridgeTimeout):
		return "Cursor did not answer in time"
	}
	return err.Error()
}

// cursorInspect: the overview of each window, or with a selector a probe of
// what it finds (and with fiber, the React props up to that many levels
// above each node).
func (n *Node) cursorInspect(ctx context.Context, _ Caller, args json.RawMessage) (any, error) {
	var a struct {
		Selector string `json:"selector"`
		Fiber    int    `json:"fiber"`
		Services bool   `json:"services"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if len(a.Selector) > maxProbeSelector || a.Fiber < 0 || a.Fiber > maxProbeFiber || (a.Fiber > 0 && a.Selector == "") || (a.Services && a.Selector != "") {
		return nil, protocol.NewError(protocol.CodeBadRequest, "selector up to %d bytes; fiber 0..%d and only with a selector; services alone", maxProbeSelector, maxProbeFiber)
	}
	var probe any
	switch {
	case a.Services:
		probe = map[string]any{"services": true}
	case a.Selector != "":
		probe = map[string]any{"selector": a.Selector, "fiber": a.Fiber}
	}
	conns, err := n.windows("inspect")
	if err != nil {
		return nil, err
	}
	out := make([]WindowResult, 0, len(conns))
	for _, c := range conns {
		raw, err := n.br.call(ctx, c, "inspect", probe, windowToolTimeout)
		out = append(out, windowResult(c, raw, err))
	}
	return out, nil
}

// cursorReload reloads every connected window but one where a conversation
// is generating or a request is under way. A window that takes it answers
// first; until it goes, its script answers busy to every request, which
// then waits (a queued message stays queued) rather than go elsewhere.
func (n *Node) cursorReload(ctx context.Context, _ Caller, _ json.RawMessage) (any, error) {
	conns, err := n.windows("reload")
	if err != nil {
		return nil, err
	}
	out := make([]WindowResult, 0, len(conns))
	for _, c := range conns {
		if why := n.windowBusy(c); why != "" {
			r := windowResult(c, nil, nil)
			r.Error = why
			out = append(out, r)
			continue
		}
		if !c.startReload() {
			out = append(out, windowResult(c, nil, errWindowBusy))
			continue
		}
		raw, err := n.br.call(ctx, c, "reload", nil, windowToolTimeout)
		if err != nil {
			c.endReload()
		} else {
			time.AfterFunc(reloadGrace, c.endReload)
			n.log.Info("cursor window reload requested", "window", c.hello.WindowID)
		}
		out = append(out, windowResult(c, raw, err))
	}
	return out, nil
}

// windowBusy says why the window may not reload now, "" when it may: a
// conversation runs in it by its own report, or its script, which says
// what runs, cannot read that now; else a conversation of the window's
// folder that the hooks or the adapter see generating, or for an agent
// window, which holds every folder's agents, any conversation.
func (n *Node) windowBusy(c *bridgeConn) string {
	glass := c.snapshot().Glass
	want := normWorkspace(c.workspace)
	n.mu.Lock()
	defer n.mu.Unlock()
	if w := n.windowRuns[c.id]; w != nil && w.said && (w.stale || len(w.runs) > 0) {
		return windowRunsBusy
	}
	if glass {
		for conv := range n.generating {
			if n.generatingLocked(conv) {
				return hooksBusy
			}
		}
		for conv := range n.uiGenerating {
			if n.generatingLocked(conv) {
				return hooksBusy
			}
		}
		return ""
	}
	for conv, ws := range n.workspaces {
		if want != "" && normWorkspace(ws) == want && n.generatingLocked(conv) {
			return hooksBusy
		}
	}
	return ""
}

// startReload marks an idle window as reloading: no request of the node is
// waiting on it, and none has been asked to reload it.
func (c *bridgeConn) startReload() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.reloading || len(c.pending) > 0 {
		return false
	}
	c.reloading = true
	return true
}

func (c *bridgeConn) endReload() {
	c.mu.Lock()
	c.reloading = false
	c.mu.Unlock()
}
