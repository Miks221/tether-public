package node

import (
	"context"
	"runtime"
	"sync"

	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/cursor/molten"
	"github.com/Miks221/tether-public/internal/protocol"
	"github.com/Miks221/tether-public/internal/queue"
)

// Why a Molten subagent takes no follow-ups, in Cursor's terms.
const (
	lockedEmbedded = "embedded" // it is embedded in its parent's turn
	lockedNested   = "nested"   // its parent is itself a subagent
	lockedGate     = "gate"     // glass_subagent_followups is off for the account
)

// moltenKin reads what Cursor's engine keeps outside the daemon about
// subagents: which session is whose (subagent-links.json) and the
// glass_subagent_followups gate it last logged.
type moltenKin struct {
	links molten.Links
	gate  molten.Gate

	mu        sync.Mutex
	told      bool // the gate's state was logged
	on, known bool // what was logged
}

// moltenSubagent is one Molten session's place under its parent.
type moltenSubagent struct {
	parent string
	ok     bool   // it takes follow-ups
	why    string // why it does not
	links  map[string]molten.Link
}

// moltenParentOf is id's parent: subagent-links.json first, then the
// daemon's list. "" when neither names one.
func moltenParentOf(id string, links map[string]molten.Link, sess map[string]daemonSession) string {
	if l, ok := links[id]; ok {
		return l.Parent
	}
	return sess[id].parent
}

// moltenFollowupsOf is Cursor's rule for a session on this computer: a
// subagent takes follow-ups when its parent is a root, it is not embedded
// in its parent's turn, and the gate is on. A gate that cannot be read
// leaves the lineage to decide. A session with no parent is not a subagent.
func moltenFollowupsOf(id string, links map[string]molten.Link, sess map[string]daemonSession, gate func() (on, known bool)) (moltenSubagent, bool) {
	p := moltenParentOf(id, links, sess)
	if p == "" {
		return moltenSubagent{}, false
	}
	s := moltenSubagent{parent: p, links: links}
	switch {
	case links[id].Embedded:
		s.why = lockedEmbedded
	case moltenParentOf(p, links, sess) != "":
		s.why = lockedNested
	default:
		if on, known := gate(); known && !on {
			s.why = lockedGate
		} else {
			s.ok = true
		}
	}
	return s, true
}

// moltenSubagentOf reads the links file, the daemon's last list and, when
// the lineage allows follow-ups, the gate, now.
func (n *Node) moltenSubagentOf(id string) (moltenSubagent, bool) {
	dir := molten.EngineDir(runtime.GOOS, n.statePath())
	k := &n.mx.kin
	links := k.links.Read(dir)
	var sess map[string]daemonSession
	if s, listed := n.moltenSessions(); listed {
		sess = s
	}
	return moltenFollowupsOf(id, links, sess, func() (bool, bool) { return n.moltenGate(dir) })
}

// moltenFollowups reports whether id is a Molten subagent, whether it takes
// follow-ups, and why it does not (embedded, nested or gate).
func (n *Node) moltenFollowups(id string) (sub, ok bool, why string) {
	s, sub := n.moltenSubagentOf(id)
	if !sub {
		return false, true, ""
	}
	return true, s.ok, s.why
}

// moltenGate is the gate, with its state logged when it changes.
func (n *Node) moltenGate(dir string) (on, known bool) {
	k := &n.mx.kin
	on, known = k.gate.Read(dir)
	k.mu.Lock()
	changed := !k.told || k.on != on || k.known != known
	k.told, k.on, k.known = true, on, known
	k.mu.Unlock()
	if changed {
		n.log.Info("molten subagent follow-up gate", "known", known, "on", on)
	}
	return on, known
}

// moltenFollowupsRefusal is the refusal of a write that would deliver a
// message to a Molten subagent that takes no follow-ups, judged now.
func (n *Node) moltenFollowupsRefusal(conv string) error {
	sub, ok, _ := n.moltenFollowups(conv)
	if !sub || ok {
		return nil
	}
	n.log.Info("molten send refused", "conversation", conv, "subagent", true, "followups", false)
	return protocol.NewError(protocol.CodeUnavailable, "send: follow-ups aren't available for this subagent; nothing was sent")
}

// holdMoltenLocked holds conv's queue because conv is a subagent that takes
// no follow-ups. The failed event goes out when the hold is set, not on
// every sweep.
func (n *Node) holdMoltenLocked(conv string, it queue.Item) {
	if n.held(conv) {
		return
	}
	n.setStopHold(conv, "followups", "", n.now())
	n.EmitData(protocol.EventConversation, conv, queueEventData("failed", it, map[string]string{"reason": "followups", "via": "molten-daemon"}))
}

// fillMoltenSubagent names a subagent's page and its parent, and says
// whether it takes follow-ups. Titles come from the session library, else
// from the links file. An ordinary conversation's page is left as it was.
func (n *Node) fillMoltenSubagent(ctx context.Context, id string, page *cursorPage) {
	s, sub := n.moltenSubagentOf(id)
	if !sub {
		return
	}
	r := n.moltenReader()
	title := clipTitle(r.SessionTitle(ctx, id))
	if title == "" {
		title = clipTitle(s.links[id].Title)
	}
	parentTitle := clipTitle(r.SessionTitle(ctx, s.parent))
	if parentTitle == "" {
		parentTitle = clipTitle(s.links[s.parent].Title)
	}
	page.Related = &db.Related{Kind: "subagent", Title: title, Parent: &db.RelatedItem{ID: s.parent, Title: parentTitle}}
	ok := s.ok
	page.Followups = &ok
}
