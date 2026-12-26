package node

// Automatic 继续 for Kiro (the counterpart of the Cursor network card's
// automatic Resume): when a window stops reporting a conversation busy and
// its last turn ended with stopReason error after Kiro showed a network or
// busy-model error (kiro.TurnError.Retryable: a dropped socket, a TLS
// handshake or decrypt failure, a proxy that did not answer, "connection
// was interrupted", high traffic), the node waits a little and sends 继续
// to that conversation the way kiro.conversation.send does. At most
// policy.network_resume_limit times in a row (0 turns it off); a turn that
// ends any other way, or a message sent through tether, starts the count
// again. Quota, billing, unavailable models and other errors are left to
// the owner. Each attempt and the limit are told as conversation events
// (type kiro, action auto_continued / auto_continue_limit); the error text
// is never logged.

import (
	"context"
	"errors"
	"time"

	"github.com/Miks221/tether-public/internal/kiro"
	"github.com/Miks221/tether-public/internal/protocol"
	"github.com/Miks221/tether-public/internal/webpush"
)

const kiroAutoText = "继续"

// kiroAutoSettle is how long after a turn ended the node looks at how; the
// windows report the status a moment before messages.jsonl has the turn_end.
// It looks kiroAutoLooks times while the turn still reads as open.
var kiroAutoSettle = 3 * time.Second

const kiroAutoLooks = 3

// kiroAutoBackoff is the wait before the n-th 继续 in a row.
var kiroAutoBackoff = func(n int) time.Duration { return time.Duration(n) * 5 * time.Second }

// takeEndedLocked hands over the conversations that stopped being busy, each
// counted in h.runs for kiroAutoCheck and in h.autoPending until its check
// is over (kiroAutoEnded).
func (h *kiroHost) takeEndedLocked() []string {
	ended := h.ended
	h.ended = nil
	if h.closed {
		return nil
	}
	h.runs.Add(len(ended))
	for _, id := range ended {
		h.autoPending[id]++
	}
	return ended
}

// kiroAutoEnded: an automatic 继续 check of conversation id is over, whether
// it sent 继续 or not; the mail wake, which gives way to it, looks again.
func (n *Node) kiroAutoEnded(id string) {
	h := n.kiro
	h.mu.Lock()
	if h.autoPending[id] <= 1 {
		delete(h.autoPending, id)
	} else {
		h.autoPending[id]--
	}
	hook := h.idleHook
	h.mu.Unlock()
	if hook != nil {
		hook(id)
	}
}

// autoPendingFor: an automatic 继续 check of conversation id is under way.
func (h *kiroHost) autoPendingFor(id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.autoPending[id] > 0
}

func (n *Node) kiroAutoCheck(ended []string) {
	for _, id := range ended {
		go func() {
			defer n.kiro.runs.Done()
			n.kiroAutoContinue(id)
		}()
	}
}

// resetAuto forgets conversation id's automatic 继续 count.
func (h *kiroHost) resetAuto(id string) {
	h.mu.Lock()
	delete(h.autoStreak, id)
	delete(h.autoDone, id)
	h.mu.Unlock()
}

// kiroAutoContinue also decides the conversation push of the turn's end:
// done for a turn that ended normally, error for a refusal and for an error
// automatic 继续 does not take (or no longer takes), none for a turn
// someone cancelled.
func (n *Node) kiroAutoContinue(id string) {
	defer n.kiroAutoEnded(id) // every way out, a sent 继续 included
	limit := n.cfg.Policy.NetworkResumeLimit
	if limit <= 0 && (n.cf == nil || n.cf.sender() == nil) {
		return
	}
	r, err := n.kiroReader()
	if err != nil {
		return
	}
	var last kiro.LastTurn
	for look := 0; ; look++ {
		if look == kiroAutoLooks || !sleepCtx(n.ctx, kiroAutoSettle) {
			return
		}
		var open bool
		if last, open, err = r.LastTurn(id); err != nil {
			return
		}
		if !open {
			break
		}
	}
	h := n.kiro
	h.mu.Lock()
	if last.Stop != "error" {
		delete(h.autoStreak, id)
		delete(h.autoDone, id)
		h.mu.Unlock()
		switch last.Stop {
		case "cancelled":
		case "refusal":
			n.convPush(webpush.KindError, hostKiro, id, last.ID)
		default:
			n.convPush(webpush.KindDone, hostKiro, id, last.ID)
		}
		return
	}
	if limit <= 0 {
		h.mu.Unlock()
		n.convPush(webpush.KindError, hostKiro, id, last.ID)
		return
	}
	if last.ID == "" || h.autoDone[id] == last.ID {
		h.mu.Unlock()
		return
	}
	if len(h.autoDone) >= maxKiroLive { // keep the bookkeeping bounded
		clear(h.autoDone)
		clear(h.autoStreak)
	}
	h.autoDone[id] = last.ID
	if !last.Error.Retryable() {
		h.mu.Unlock()
		n.log.Info("kiro turn failed; not continued automatically", "conversation", id, "error_type", kiroWord(last.Error.Type))
		n.convPush(webpush.KindError, hostKiro, id, last.ID)
		return
	}
	streak := h.autoStreak[id] + 1
	if streak > limit {
		h.mu.Unlock()
		n.log.Warn("kiro turn failed again; automatic 继续 at its limit", "conversation", id, "limit", limit)
		n.EmitData(protocol.EventConversation, id, map[string]any{"type": "kiro", "action": "auto_continue_limit", "error_type": kiroWord(last.Error.Type)})
		n.convPushAs(webpush.KindError, hostKiro, id, last.ID, "limit")
		return
	}
	h.autoStreak[id] = streak
	h.mu.Unlock()
	handled := false // sent, or no longer called for
	defer func() {
		if !handled { // not sent after all: the turn may be tried again when it next reports
			h.mu.Lock()
			if h.autoDone[id] == last.ID {
				delete(h.autoDone, id)
				if h.autoStreak[id] == streak {
					h.autoStreak[id] = streak - 1
				}
			}
			h.mu.Unlock()
		}
	}()
	if !sleepCtx(n.ctx, kiroAutoBackoff(streak)) {
		return
	}
	s, err := r.Session(id)
	if err != nil {
		return
	}
	// still: the window has it, nobody went on, and the failed turn is the last
	still := func() bool {
		if n.kiroMidTurn(r, s.ID) {
			return false
		}
		now, open, err := r.LastTurn(id)
		return err == nil && !open && now.ID == last.ID
	}
	if !still() {
		handled = true // someone went on: this turn is done with
		return
	}
	m, ep, _ := n.kiroWindowFor(s.ID, s.Workspace)
	if m == nil {
		return // the window went away
	}
	if !h.claim(s.ID) {
		handled = true // a send is under way
		return
	}
	if _, err := n.kiroStartIf(n.ctx, m, ep, s.ID, kiroAutoText, still); err != nil {
		if errors.Is(err, errKiroStillWanted) {
			handled = true
		} else {
			n.log.Warn("kiro automatic 继续 not sent", "conversation", id)
		}
		return
	}
	handled = true
	n.log.Info("kiro turn failed on the network; sent 继续", "conversation", id, "attempt", streak, "error_type", kiroWord(last.Error.Type))
	n.EmitData(protocol.EventConversation, id, map[string]any{"type": "kiro", "action": "auto_continued", "attempt": streak, "error_type": kiroWord(last.Error.Type)})
}

// sleepCtx waits d unless ctx ends first; false when it did.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
