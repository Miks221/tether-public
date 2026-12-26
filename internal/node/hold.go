package node

import (
	"time"

	"github.com/Miks221/tether-public/internal/cursor/adapters"
)

// hold is why a conversation's queue waits for a person: neither the idle
// nor the stop trigger sends its head while one is set. A client's own
// conversation.send / agent.continue clears all of it; a completed turn (a
// completed stop hook, or a window reporting the turn ended completed)
// clears the card holds and a stop hold from before that turn
// (releaseCompleted); a window that no longer shows such a card clears
// network and card; the node's own recovery seen starting clears network.
type hold struct {
	stop    bool      // its last turn was stopped by hand or with an error, or a send went unanswered; kept next to the queue
	stopAt  time.Time // when stop was last set; zero for one an earlier run left
	stopGen string    // generation the stop hook of that latest stop named, "" when a window or an unanswered send set it
	why     string    // wire word for a stop hold: stopped, failed, interrupted, uncertain, surface
	since   time.Time // when this stop face started; zero for one an earlier run left
	network bool      // a window showed a network or stopped card for it (one the node's own recovery answers)
	card    bool      // a window showed a card for it of another class in heldClasses
}

// active is a hold that still keeps the queue. why and since alone do not.
func (h hold) active() bool { return h.stop || h.network || h.card }

// holdWord is the wire word for a stop hold. Anything outside the five
// words the page knows is stopped.
func holdWord(reason string) string {
	switch reason {
	case "failed", "interrupted", "uncertain", "surface", "stopped":
		return reason
	case "unconfirmed":
		return "uncertain"
	default:
		return "stopped"
	}
}

// heldClasses are the card classes that need a person.
var heldClasses = map[string]bool{
	adapters.ClassNetwork: true, adapters.ClassStopped: true, adapters.ClassQuota: true, adapters.ClassBilling: true,
	adapters.ClassModelTerms: true, adapters.ClassApproval: true,
}

// held reports whether conv's queue waits for a person.
func (n *Node) held(conv string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.holds[conv].active()
}

// loadHolds takes up the stop holds an earlier run left next to the queue.
// A mark whose queue is empty holds nothing back and is dropped.
func (n *Node) loadHolds() {
	convs, err := n.Queue.Held()
	if err != nil {
		n.log.Warn("stop holds not read", "err", err.Error())
	}
	for _, conv := range convs {
		if n.Queue.Len(conv) == 0 {
			if err := n.Queue.Unhold(conv); err != nil {
				n.log.Warn("stop hold not cleared", "conversation", conv, "err", err.Error())
			}
			continue
		}
		n.holds[conv] = hold{stop: true, why: "stopped", since: n.now()}
	}
}

// holdStop holds conv's queue after a turn a window reported stopped by
// hand (reason says which source saw it).
func (n *Node) holdStop(conv, reason string) { n.setStopHold(conv, reason, "", n.now()) }

// setStopHold holds conv's queue after a turn that was stopped by hand or
// with an error, or after a send that may have gone out unanswered: at is
// when that happened (for the send, when it went in), gen the generation a
// stop hook named ("" from a window or a send). The latest stop decides the
// generation: one at or after the hold's stopAt takes stopGen over, so a
// completed hook of the turn it stopped never counts as another generation's.
// The hold is kept next to the queue, so a node restart does not send the
// head either.
func (n *Node) setStopHold(conv, reason, gen string, at time.Time) {
	word := holdWord(reason)
	n.holdMu.Lock()
	n.mu.Lock()
	h := n.holds[conv]
	was := h.stop
	h.stop = true
	if !at.Before(h.stopAt) {
		h.stopAt, h.stopGen = at, gen
	}
	changed := !was || h.why != word
	if changed {
		if !was || h.since.IsZero() {
			h.since = at
		}
		h.why = word
	}
	n.holds[conv] = h
	n.mu.Unlock()
	if !was && validConv(conv) {
		if err := n.Queue.Hold(conv); err != nil {
			n.log.Warn("stop hold not saved", "conversation", conv, "err", err.Error())
		}
	}
	n.holdMu.Unlock()
	if n.Queue.Len(conv) > 0 {
		n.log.Info("queue held", "conversation", conv, "reason", word)
	}
	if changed {
		n.clearQueueWait(conv)
		if n.Queue.Len(conv) > 0 {
			n.publishQueueFace(conv)
		}
	}
}

// release lets conv's queue go on: a client acted, which also ends the
// automatic attempts on its stop.
func (n *Node) release(conv string) {
	n.clearMoltenSurface(conv)
	n.ar.reset(conv)
	n.holdMu.Lock()
	n.mu.Lock()
	h := n.holds[conv]
	delete(n.holds, conv)
	n.mu.Unlock()
	if h.stop && validConv(conv) {
		if err := n.Queue.Unhold(conv); err != nil {
			n.log.Warn("stop hold not cleared", "conversation", conv, "err", err.Error())
		}
	}
	n.holdMu.Unlock()
	if h.stop && n.Queue.Len(conv) > 0 {
		n.publishQueueFace(conv)
	}
}

// releaseCompleted lets conv's queue go on after a completed turn; gen is
// the generation a stop hook named, "" when a window reported it. The card
// holds go. A stop hold goes when it was set before that turn began (as a
// window showed it go from idle to running), by a stop hook of another
// generation, or by an earlier run of the node. A stop hook and a window can
// disagree about one turn (one says stopped, the other completed): the one
// that says stopped holds the queue until a later turn completes or a client
// acts. Hooks tell a later turn only by its generation, so after a stop a
// window saw, a completed turn only hooks saw waits for a client.
func (n *Node) releaseCompleted(conv, gen string) {
	n.holdMu.Lock()
	n.mu.Lock()
	h := n.holds[conv]
	var began time.Time
	if t := n.turns[conv]; t != nil {
		began = t.began
	}
	earlier := h.stopAt.IsZero() || h.stopAt.Before(began) || (gen != "" && h.stopGen != "" && gen != h.stopGen)
	keep := h.stop && !earlier
	if keep {
		n.holds[conv] = hold{stop: true, stopAt: h.stopAt, stopGen: h.stopGen, why: h.why, since: h.since}
	} else {
		delete(n.holds, conv)
	}
	n.mu.Unlock()
	if keep {
		if n.Queue.Len(conv) > 0 {
			n.log.Info("queue stays held: the turn was also seen stopped", "conversation", conv)
		}
		n.holdMu.Unlock()
		return
	}
	if h.stop && validConv(conv) {
		if err := n.Queue.Unhold(conv); err != nil {
			n.log.Warn("stop hold not cleared", "conversation", conv, "err", err.Error())
		}
	}
	n.holdMu.Unlock()
	if h.stop && n.Queue.Len(conv) > 0 {
		n.publishQueueFace(conv)
	}
}

// setHoldLocked stores h, or drops conv's entry once nothing holds it.
// Caller holds n.mu.
func (n *Node) setHoldLocked(conv string, h hold) {
	if !h.active() {
		delete(n.holds, conv)
		return
	}
	n.holds[conv] = h
}

// heldCards are the cards of a window report that need a person, by the
// conversation they belong to: card id -> class.
func heldCards(st BridgeState) map[string]map[string]string {
	out := map[string]map[string]string{}
	for _, k := range st.Cards {
		conv := cardConversation(k, st.Active)
		if conv == "" || !heldClasses[k.Class] {
			continue
		}
		if out[conv] == nil {
			out[conv] = map[string]string{}
		}
		out[conv][k.ID] = k.Class
	}
	return out
}

// holdCards applies a window's report to the card holds: a card that needs a
// person and was not in the window's previous report holds its
// conversation's queue; a conversation the window showed such cards for and
// now shows none is let go (a stop hold stays). A report the script cut short
// keeps the cards it left out (onState), so they do not let go. A client that
// sent or continued while a card stays on screen is not held again by the
// same card.
func (n *Node) holdCards(prev, st BridgeState) {
	before, now := heldCards(prev), heldCards(st)
	touched := map[string]bool{}
	n.mu.Lock()
	for conv, cards := range now {
		h := n.holds[conv]
		for id, class := range cards {
			if _, shown := before[conv][id]; shown {
				continue
			}
			if class == adapters.ClassNetwork || class == adapters.ClassStopped {
				h.network = true
			} else {
				h.card = true
			}
			touched[conv] = true
		}
		n.setHoldLocked(conv, h)
	}
	for conv := range before {
		if len(now[conv]) > 0 {
			continue
		}
		h := n.holds[conv]
		h.network, h.card = false, false
		n.setHoldLocked(conv, h)
		touched[conv] = true
	}
	n.mu.Unlock()
	for conv := range touched {
		if n.Queue.Len(conv) > 0 {
			n.publishQueueFace(conv)
		}
	}
}

// quotaOrBillingShown reports whether any window shows a quota or billing
// card. Both are about the account, not one conversation: while one is
// shown only a client's send lets a message go, into any conversation.
func (n *Node) quotaOrBillingShown() bool {
	for _, c := range n.br.list() {
		for _, k := range c.snapshot().Cards {
			if k.Class == adapters.ClassQuota || k.Class == adapters.ClassBilling {
				return true
			}
		}
	}
	return false
}
