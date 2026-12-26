package node

// Cursor's subagent models switch ("子 agent 可选全部变体"). A Cursor turn
// offers its subagents one variant of each model switched on in Cursor's
// settings: the one with that model's saved parameters. With the switch on,
// the bridge script of each agent window adds every other variant of those
// models that needs no Max Mode (bridge op subagent_models). Off, the
// default, leaves Cursor as it is; a window that was never told on is not
// touched at all. Fast variants cost more, so turning it on takes
// cursor.subagents.set, which is not in the default set; policy.get and
// cursor.status read it. It lives in policy.json beside the auto-resume
// switch, and policy.changed pushes it.

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/fsutil"
	"github.com/Miks221/tether-public/internal/protocol"
)

// subagentRetry: a window that did not take the switch is asked again after
// this long (its services may not have been there yet).
const subagentRetry = time.Minute

type subagentSwitch struct {
	mu   sync.Mutex
	on   bool
	sent map[int]subagentAsk // per window connection: what it was last asked
}

type subagentAsk struct {
	all      bool
	at       time.Time
	inFlight bool
}

func newSubagentSwitch() *subagentSwitch { return &subagentSwitch{sent: map[int]subagentAsk{}} }

// SubagentStatus is cursor.status's subagent_variants: the switch, the
// agent windows connected, and how many of them apply it as it stands (on:
// they report it on; off: they report it off or were never touched).
type SubagentStatus struct {
	On      bool `json:"on"`
	Windows int  `json:"windows"`
	Applied int  `json:"windows_applied"`
}

func (n *Node) registerSubagents() {
	n.Handle(string(capability.CursorSubagentsSet), n.subagentsSet)
}

func (n *Node) subagentsOn() bool {
	n.sub.mu.Lock()
	defer n.sub.mu.Unlock()
	return n.sub.on
}

func (n *Node) subagentStatus() SubagentStatus {
	st := SubagentStatus{On: n.subagentsOn()}
	for _, c := range n.br.list() {
		s := c.snapshot()
		if !s.Glass {
			continue
		}
		st.Windows++
		if applied := s.SubagentModelsAll; (applied != nil && *applied == st.On) || (applied == nil && !st.On) {
			st.Applied++
		}
	}
	return st
}

// subagentsSet turns the switch on or off, keeps it in policy.json, tells
// every client and every agent window.
func (n *Node) subagentsSet(_ context.Context, c Caller, args json.RawMessage) (any, error) {
	var a struct {
		On *bool `json:"on"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if a.On == nil {
		return nil, protocol.NewError(protocol.CodeBadRequest, "give on (true or false)")
	}
	n.policyFileMu.Lock()
	fallback := n.originFallbackField()
	n.ar.mu.Lock()
	f := policyFile{AutoResume: n.ar.on, QuestionWait: formatWait(n.ar.wait), CursorSubagentVariants: *a.On, OriginFallback: fallback}
	n.ar.mu.Unlock()
	err := n.writePolicyLocked(f)
	if err == nil {
		n.sub.mu.Lock()
		n.sub.on = *a.On
		n.sub.mu.Unlock()
	}
	n.policyFileMu.Unlock()
	if err != nil {
		return nil, err
	}
	by := "local"
	if c.Remote {
		by = c.Device
	}
	n.log.Info("subagent variants switch", "on", *a.On, "by", by)
	n.EmitData(eventPolicyChanged, "", n.policyStatus())
	for _, w := range n.br.list() {
		n.subagentsReconcile(w, w.snapshot())
	}
	return n.subagentStatus(), nil
}

// subagentsReconcile tells window c the switch when its report does not
// match it: once per value, then again after subagentRetry while the window
// does not apply it. Off is never sent to a window that was not touched.
// The call runs aside: the window's answer comes in on the loop that hands
// over its reports.
func (n *Node) subagentsReconcile(c *bridgeConn, st BridgeState) {
	if !st.Glass || !st.GlassReady {
		return
	}
	s := n.sub
	s.mu.Lock()
	want := s.on
	have := st.SubagentModelsAll
	last, asked := s.sent[c.id]
	switch {
	case last.inFlight, have != nil && *have == want, have == nil && !want:
		s.mu.Unlock()
		return
	case asked && last.all == want && n.now().Sub(last.at) < subagentRetry:
		s.mu.Unlock()
		return
	}
	s.sent[c.id] = subagentAsk{all: want, at: n.now(), inFlight: true}
	s.mu.Unlock()
	fresh := !asked || last.all != want
	go func() {
		var res struct {
			All       bool `json:"all"`
			Supported bool `json:"supported"`
		}
		raw, err := n.br.call(n.ctx, c, "subagent_models", map[string]bool{"all": want}, bridgeCallTimeout)
		if err == nil {
			err = json.Unmarshal(raw, &res)
		}
		applied := err == nil && res.Supported && res.All == want
		s.mu.Lock()
		if cur, ok := s.sent[c.id]; ok && cur.inFlight {
			cur.inFlight = false
			s.sent[c.id] = cur
		}
		s.mu.Unlock()
		if fresh {
			n.log.Info("subagent variants to window", "on", want, "window", c.hello.WindowID, "applied", applied)
		}
	}()
}

// subagentsWindowGone forgets what a window that went away was asked.
func (n *Node) subagentsWindowGone(c *bridgeConn) {
	n.sub.mu.Lock()
	delete(n.sub.sent, c.id)
	n.sub.mu.Unlock()
}

// writePolicyLocked writes policy.json; the caller holds policyFileMu.
func (n *Node) writePolicyLocked(f policyFile) error {
	raw, _ := json.Marshal(f)
	if err := fsutil.WriteFileAtomic(n.cfg.PolicyPath(), raw, 0o600); err != nil {
		n.log.Error("policy not saved", "err", err.Error())
		return protocol.NewError(protocol.CodeUnavailable, "the switch was not saved; nothing changed")
	}
	return nil
}
