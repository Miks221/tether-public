package node

// What the sidebar of each agent window shows, from the window's own
// script: per agent the turning mark (running, also while a background
// subagent works), the yellow dot (attention), the red one (error) or the
// blue one (unread: a turn ended that nobody has looked at since). An agent
// that shows none is done and read. A report without the field does not
// say; the window's last word stands.
//
// While some window says, Cursor's done push follows its blue dot: a
// conversation that turns unread in the windows' merged view, and the one a
// window shows that stops running there (Cursor lights no dot for it, with
// or without focus; the phone is told either way), unless its composer
// says it was stopped by hand. The stop hook and the front report no
// longer push done then. A window's first complete report on a
// connection, and the first after one it cut, only record: what it shows
// then may have turned unread long before. Several windows merge by
// running > attention > error > unread. A phone that opens a conversation
// marks it read in the windows that show it unread (mark_read).

import (
	"context"
	"slices"

	"github.com/Miks221/tether-public/internal/webpush"
)

const (
	maxSidebar    = 128 // agents the node takes from one report
	sideRunning   = "running"
	sideAttention = "attention"
	sideError     = "error"
	sideUnread    = "unread"
)

// sideRank orders the marks when windows disagree; 0 is no mark.
var sideRank = map[string]int{sideUnread: 1, sideError: 2, sideAttention: 3, sideRunning: 4}

// sidebarOf is what the node takes of a report's sidebar: valid ids with
// one of the four marks, at most maxSidebar (the smallest ids); nil when
// the report does not say. cut: the sidebar shows more than the result.
func sidebarOf(st BridgeState) (map[string]string, bool) {
	if st.Sidebar == nil {
		return nil, false
	}
	ids := make([]string, 0, min(len(st.Sidebar), maxSidebar+1))
	for id, mark := range st.Sidebar {
		if validConv(id) && sideRank[mark] > 0 {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	cut := st.SidebarIncomplete
	if len(ids) > maxSidebar {
		ids, cut = ids[:maxSidebar], true
	}
	out := make(map[string]string, len(ids))
	for _, id := range ids {
		out[id] = st.Sidebar[id]
	}
	return out, cut
}

// noteSidebar records what window c's report says its sidebar shows (side
// nil: it does not say) and pushes done for what that turned unread, or
// for the conversation the window shows (active) that stopped running
// there, unless the same report says it was stopped by hand (stopped).
func (n *Node) noteSidebar(c *bridgeConn, side map[string]string, cut bool, active string, stopped bool) {
	if side == nil {
		return
	}
	n.mu.Lock()
	w := n.windowRuns[c.id]
	if w == nil {
		n.mu.Unlock()
		return
	}
	own, edges := w.sidebar, w.sideEdges && !cut
	before := n.sidebarView
	w.sidebar, w.sideCut, w.sideEdges = side, cut, !cut
	after := n.sidebarMergedLocked()
	n.sidebarView = after
	var done []string
	if edges {
		for conv, mark := range after {
			if mark == sideUnread && before[conv] != sideUnread {
				done = append(done, conv)
			}
		}
		if _, still := side[active]; active != "" && !stopped && own[active] == sideRunning && !still && !slices.Contains(done, active) {
			done = append(done, active)
		}
	}
	n.mu.Unlock()
	slices.Sort(done)
	for _, conv := range done {
		n.convPush(webpush.KindDone, hostCursor, conv, "")
	}
}

// sidebarMergedLocked merges what the connected windows' sidebars show,
// the stronger mark first. n.mu held.
func (n *Node) sidebarMergedLocked() map[string]string {
	out := map[string]string{}
	for _, w := range n.windowRuns {
		for conv, mark := range w.sidebar {
			if sideRank[mark] > sideRank[out[conv]] {
				out[conv] = mark
			}
		}
	}
	return out
}

// sidebarLocked is the merged sidebar of the connected windows, whether any
// of them says (known), and whether one names fewer than it shows (cut).
// n.mu held.
func (n *Node) sidebarLocked() (side map[string]string, known, cut bool) {
	for _, w := range n.windowRuns {
		if w.sidebar != nil {
			known = true
			cut = cut || w.sideCut
		}
	}
	if !known {
		return nil, false, false
	}
	return n.sidebarMergedLocked(), true, cut
}

// sidebarLive: a connected window says what its sidebar shows, so done
// pushes follow it rather than the stop hook and the front report.
func (n *Node) sidebarLive() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	_, known, _ := n.sidebarLocked()
	return known
}

// sidebarRow applies the windows' sidebar to a conversation's list row
// flags: running works, attention waits for an answer, and unread is said
// (nil when no window says, or the conversation may be one a cut sidebar
// left out).
func sidebarRow(side map[string]string, known, cut bool, conv string, generating, asking bool) (bool, bool, *bool) {
	if !known {
		return generating, asking, nil
	}
	mark, named := side[conv]
	if !named && cut {
		return generating, asking, nil
	}
	switch mark {
	case sideRunning:
		generating = !asking
	case sideAttention:
		generating, asking = false, true
	default:
		generating, asking = false, false
	}
	unread := mark == sideUnread
	return generating, asking, &unread
}

// overlaySidebar applies sidebarRow to every conversation in flags and
// every one the sidebar names, so host counts and conversations.changed
// match the list. Idle conversations (none of generating, asking, unread)
// are left out.
func overlaySidebar(flags map[string]convFlags, side map[string]string, known, cut bool) {
	if !known {
		return
	}
	seen := make(map[string]struct{}, len(flags)+len(side))
	for conv := range flags {
		seen[conv] = struct{}{}
	}
	for conv := range side {
		seen[conv] = struct{}{}
	}
	for conv := range seen {
		f := flags[conv]
		gen, asking, unread := sidebarRow(side, known, cut, conv, f.generating, f.asking)
		f.generating, f.asking = gen, asking
		if unread != nil {
			f.unread = *unread
		}
		if f.generating || f.asking || f.unread {
			flags[conv] = f
		} else {
			delete(flags, conv)
		}
	}
}

// markSeen tells the windows whose sidebar shows conv unread (or may, being
// cut) that it was read elsewhere, as selecting it there would. In the
// background; a window that cannot or fails is left as it is.
func (n *Node) markSeen(conv string) {
	if !validConv(conv) {
		return
	}
	conns := n.br.list()
	var to []*bridgeConn
	n.mu.Lock()
	for _, c := range conns {
		w := n.windowRuns[c.id]
		if w == nil || w.sidebar == nil {
			continue
		}
		if mark, named := w.sidebar[conv]; mark == sideUnread || (!named && w.sideCut) {
			to = append(to, c)
		}
	}
	n.mu.Unlock()
	for _, c := range to {
		go func() {
			ctx, cancel := context.WithTimeout(n.ctx, bridgeCallTimeout)
			defer cancel()
			if _, err := n.br.call(ctx, c, "mark_read", map[string]string{"conversation": conv}, bridgeCallTimeout); err != nil {
				n.log.Debug("cursor mark read", "conversation", conv, "err", err.Error())
			}
		}()
	}
}
