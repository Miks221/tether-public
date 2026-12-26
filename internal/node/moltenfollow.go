package node

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Miks221/tether-public/internal/cursor/molten/rpc"
	"github.com/Miks221/tether-public/internal/protocol"
)

// maxMoltenStream is the assistant text one AttachSession follow keeps.
// Later deltas set the truncated flag and are not appended. The text is
// not logged. The stream itself keeps being read.
const maxMoltenStream = 64 << 10

// maxMoltenFollows is how many AttachSession readers stay open. A new one
// past this closes the oldest. The stream's own text cap is maxMoltenStream.
const maxMoltenFollows = 16

// moltenFollowCoalesce is how long a burst of text deltas waits before the
// latest draft is published. The first text, a segment boundary and the
// final text go out at once. Tests shorten it.
var moltenFollowCoalesce = 200 * time.Millisecond

// moltenFollowBound is how long a follow may stay up when the turn never
// ends and the daemon never closes the stream. The goroutine logs and
// returns then. Tests shorten it.
var moltenFollowBound = 6 * time.Hour

// moltenCursorLearn is how long a send with no stored event id may spend
// reading the snapshot. moltenFollowReadyWait is the held stream after
// that. The two together stay within two seconds. Tests shorten the learn.
const (
	moltenCursorLearnDefault = 1500 * time.Millisecond
	moltenFollowReadyDefault = 300 * time.Millisecond
	moltenCursorLearnFrames  = 4
)

var (
	moltenCursorLearn     = moltenCursorLearnDefault
	moltenFollowReadyWait = moltenFollowReadyDefault
)

// moltenFollow is one AttachSession reader opened for a tether send.
type moltenFollow struct {
	desktop   bool // phase-only observer, never a draft or a send
	cancel    context.CancelFunc
	seq       int64
	skipEnd   bool           // the next turn end belongs to the turn this send replaced
	seenTurn  bool           // this stream has seen the turn that the send started
	progress  moltenProgress // guarded by ctl.mu, retained across a pending approval
	draft     string
	trunc     bool
	sent      string
	sentSet   bool
	sentTrunc bool
	pubAt     time.Time
	dirty     bool
	gen       uint64
	arm       *time.Timer
}

// moltenFollowStreams does not open an AttachSession: a stream opened after
// the turn is running ends at the checkpoint. The sweep only
// publishes text a tether send already has, reads the store for a turn
// tether did not start, and cancels streams when Molten stops taking writes.
func (n *Node) moltenFollowStreams(ctx context.Context) {
	enabled := n.cfg.Cursor.MoltenEnabled()
	c := &n.mx.ctl
	c.mu.Lock()
	var stop []context.CancelFunc
	var live []struct {
		id string
		f  *moltenFollow
	}
	if !enabled {
		for id, f := range c.follows {
			if f.cancel != nil {
				stop = append(stop, f.cancel)
			}
			delete(c.follows, id)
		}
	} else {
		for id, f := range c.follows {
			live = append(live, struct {
				id string
				f  *moltenFollow
			}{id, f})
		}
	}
	c.mu.Unlock()
	for _, fn := range stop {
		fn()
	}
	if len(stop) != 0 {
		n.refreshMoltenActivities()
	}
	for _, s := range live {
		n.publishFollow(s.id, s.f)
	}
	if enabled {
		n.moltenFollowDrafts(ctx)
	}
}

// primeMoltenFollow opens the live stream before SendMessage, whether or not
// a page is watching. The daemon delivers text deltas on a stream that was
// already open. One session has one stream; a later send reuses it and lets
// the previous turn's end pass. An idle session with an active goal can
// take this attach as the cue to continue that goal.
//
// A client that has not yet seen an event id learns the snapshot's id on a
// short attach, closes it, and opens the held stream with that id. Closing
// the short attach does not change the window count. A learn that fails or
// finds nothing still opens the held stream, and the send is not failed.
func (n *Node) primeMoltenFollow(id string) {
	if n.ctx == nil || n.ctx.Err() != nil || !n.cfg.Cursor.MoltenEnabled() {
		return
	}
	cl, _ := n.moltenClient()
	if cl == nil {
		return
	}
	c := &n.mx.ctl
	c.mu.Lock()
	if c.follows == nil {
		c.follows = map[string]*moltenFollow{}
	}
	c.retireDesktopLocked(id)
	if f := c.follows[id]; f != nil {
		f.skipEnd = true
		c.mu.Unlock()
		return
	}
	c.mu.Unlock()
	if !cl.HasEventCursor(id) {
		n.learnMoltenCursor(cl, id)
	}
	c.mu.Lock()
	c.retireDesktopLocked(id)
	if f := c.follows[id]; f != nil {
		f.skipEnd = true
		c.mu.Unlock()
		return
	}
	fctx, cancel := context.WithTimeout(n.ctx, moltenFollowBound)
	f := &moltenFollow{cancel: cancel}
	var evict context.CancelFunc
	if len(c.follows) >= maxMoltenFollows {
		var oldID string
		var old *moltenFollow
		for fid, ex := range c.follows {
			if old == nil || ex.seq < old.seq {
				oldID, old = fid, ex
			}
		}
		if old != nil {
			delete(c.follows, oldID)
			if old.arm != nil {
				old.arm.Stop()
				old.arm = nil
			}
			evict = old.cancel
		}
	}
	f.seq = c.followSeq
	c.followSeq++
	c.follows[id] = f
	c.mu.Unlock()
	if evict != nil {
		evict()
		n.refreshMoltenActivities()
	}
	ready := make(chan struct{})
	n.log.Info("molten follow open", "session", id)
	go n.runMoltenFollow(rpc.WithFollowReady(fctx, ready), cl, id, f)
	select {
	case <-ready:
	case <-time.After(moltenFollowReadyWait):
	case <-n.ctx.Done():
	case <-fctx.Done():
	}
}

// learnMoltenCursor reads the snapshot until its event id is known, then
// closes that stream. The held follow opens afterwards and sends the id.
// The bound is moltenCursorLearn; a few recognized frames stop it sooner.
// Closing after the id is known is the normal end of this attach.
func (n *Node) learnMoltenCursor(cl *rpc.Client, id string) {
	ctx, cancel := context.WithTimeout(n.ctx, moltenCursorLearn)
	defer cancel()
	frames := 0
	_ = cl.Follow(rpc.WithCursorLearn(ctx), id, func(ev rpc.TextEvent) bool {
		frames++
		// turnSettled is the snapshot. Text, a turn start, or a tool
		// boundary means that snapshot has already passed.
		if ev.Ended || ev.Started || ev.Text != "" || ev.Boundary || frames >= moltenCursorLearnFrames {
			return false
		}
		return true
	})
}

// dropMoltenFollow closes the stream because the send did not start a turn.
func (n *Node) dropMoltenFollow(id string) {
	c := &n.mx.ctl
	c.mu.Lock()
	f := c.follows[id]
	if f != nil {
		delete(c.follows, id)
	}
	c.mu.Unlock()
	if f != nil && f.cancel != nil {
		f.cancel()
	}
	if f != nil {
		n.refreshMoltenActivities()
	}
}

func (n *Node) endMoltenFollow(id string, f *moltenFollow) {
	c := &n.mx.ctl
	c.mu.Lock()
	current := f != nil && c.follows[id] == f
	if current {
		delete(c.follows, id)
	}
	if f != nil && f.arm != nil {
		f.arm.Stop()
		f.arm = nil
	}
	c.mu.Unlock()
	if current {
		n.refreshMoltenActivities()
	}
}

func (n *Node) followSkipsEnd(f *moltenFollow) bool {
	c := &n.mx.ctl
	c.mu.Lock()
	defer c.mu.Unlock()
	if !f.skipEnd {
		return false
	}
	f.skipEnd = false
	return true
}

func (n *Node) stageFollow(f *moltenFollow, text string, trunc bool) {
	c := &n.mx.ctl
	c.mu.Lock()
	f.draft, f.trunc = text, trunc
	c.mu.Unlock()
}

// publishFollow emits the staged draft while a page is watching. The same
// text is not sent twice. Nothing is emitted when nobody is watching; the
// stream stays open.
func (n *Node) publishFollow(id string, f *moltenFollow) {
	if f == nil || f.desktop || !n.Hub.WatchingAny([]string{id}) {
		return
	}
	c := &n.mx.ctl
	c.mu.Lock()
	text, trunc := f.draft, f.trunc
	if f.sentSet && text == f.sent && trunc == f.sentTrunc {
		c.mu.Unlock()
		return
	}
	f.sent, f.sentTrunc, f.sentSet = text, trunc, true
	c.mu.Unlock()
	n.noteMoltenDraft(id, text)
	ev := map[string]any{"type": "cursor_molten", "generating": true, "reply": text}
	if trunc {
		ev["reply_truncated"] = true
	}
	n.EmitData(protocol.EventConversation, id, ev)
}

// followPublish sends the staged draft. force is a boundary or the end of
// the stream: the text staged now goes out, including the final one. Other
// deltas inside moltenFollowCoalesce are folded into one publish.
func (n *Node) followPublish(id string, f *moltenFollow, force bool) {
	c := &n.mx.ctl
	c.mu.Lock()
	now := time.Now()
	if !force && !f.pubAt.IsZero() && now.Sub(f.pubAt) < moltenFollowCoalesce {
		f.dirty = true
		if f.arm == nil {
			delay := moltenFollowCoalesce - now.Sub(f.pubAt)
			f.arm = time.AfterFunc(delay, func() { n.followFlush(id, f) })
		}
		c.mu.Unlock()
		return
	}
	text, trunc, emit := n.takeFollowLocked(f)
	c.mu.Unlock()
	if emit {
		n.emitFollow(id, f, text, trunc)
	}
}

func (n *Node) takeFollowLocked(f *moltenFollow) (text string, trunc, emit bool) {
	if f.arm != nil {
		f.arm.Stop()
		f.arm = nil
	}
	f.dirty = false
	f.gen++
	text, trunc = f.draft, f.trunc
	f.pubAt = time.Now()
	if f.sentSet && text == f.sent && trunc == f.sentTrunc {
		return text, trunc, false
	}
	return text, trunc, true
}

func (n *Node) followFlush(id string, f *moltenFollow) {
	c := &n.mx.ctl
	c.mu.Lock()
	if f == nil || !f.dirty || c.follows[id] != f {
		c.mu.Unlock()
		return
	}
	text, trunc := f.draft, f.trunc
	f.dirty = false
	f.arm = nil
	f.gen++
	f.pubAt = time.Now()
	same := f.sentSet && text == f.sent && trunc == f.sentTrunc
	c.mu.Unlock()
	if !same {
		n.emitFollow(id, f, text, trunc)
	}
}

func (n *Node) emitFollow(id string, f *moltenFollow, text string, trunc bool) {
	if f == nil || !n.Hub.WatchingAny([]string{id}) {
		return
	}
	c := &n.mx.ctl
	c.mu.Lock()
	if c.follows[id] != f || (f.sentSet && f.sent == text && f.sentTrunc == trunc) || f.draft != text || f.trunc != trunc {
		c.mu.Unlock()
		return
	}
	f.sent, f.sentTrunc, f.sentSet = text, trunc, true
	c.mu.Unlock()
	n.noteMoltenDraft(id, text)
	ev := map[string]any{"type": "cursor_molten", "generating": true, "reply": text}
	if trunc {
		ev["reply_truncated"] = true
	}
	n.EmitData(protocol.EventConversation, id, ev)
}

func (n *Node) runMoltenFollow(ctx context.Context, cl *rpc.Client, id string, f *moltenFollow) {
	defer n.endMoltenFollow(id, f)
	if f.cancel != nil {
		defer f.cancel()
	}
	var buf strings.Builder
	trunc := false
	finishSegment := func() {
		n.followPublish(id, f, true)
		buf.Reset()
		trunc = false
		n.stageFollow(f, "", false)
		n.followPublish(id, f, true)
	}
	_ = cl.Follow(rpc.WithSession(ctx, id), id, func(ev rpc.TextEvent) bool {
		if ctx.Err() != nil {
			return false
		}
		switch n.followProgress(id, f, ev) {
		case followRetired:
			return false
		case followIgnore:
			return true
		case followNewTurn:
			finishSegment()
		}
		// A turn end before this stream has seen the turn start, any text,
		// or a tool boundary is the previous turn's settlement. The text
		// of the turn this send started is still coming.
		if ev.Started {
			f.seenTurn = true
			return true
		}
		if ev.Ended {
			if !f.seenTurn {
				return true
			}
			if n.followSkipsEnd(f) {
				f.seenTurn = false
				finishSegment()
				return true
			}
			return false
		}
		if ev.Boundary {
			f.seenTurn = true
			finishSegment()
			return true
		}
		if ev.Progress != nil {
			if ev.Progress.Kind == rpc.ThinkingStarted {
				f.seenTurn = true
			}
			return true // progress is neither a draft nor a segment boundary
		}
		if ev.Text != "" {
			f.seenTurn = true
		}
		if !trunc {
			chunk := ev.Text
			room := maxMoltenStream - buf.Len()
			if room <= 0 || ev.Truncated && chunk == "" {
				trunc = true
			} else {
				if len(chunk) > room {
					chunk = chunk[:room]
					for len(chunk) > 0 && !utf8.ValidString(chunk) {
						chunk = chunk[:len(chunk)-1]
					}
					trunc = true
				}
				if ev.Truncated {
					trunc = true
				}
				if chunk != "" {
					buf.WriteString(chunk)
				}
			}
		}
		n.stageFollow(f, buf.String(), trunc)
		n.followPublish(id, f, false)
		return true
	})
	n.followPublish(id, f, true)
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		n.log.Info("molten follow bound", "session", id)
	}
}

// moltenHasFollow reports an AttachSession reader for id. The store draft
// stays quiet while it is there: the stream is the text for that session.
func (n *Node) moltenHasFollow(id string) bool {
	c := &n.mx.ctl
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.follows[id] != nil && !c.follows[id].desktop
}
