package node

import (
	"context"
	"slices"
	"time"

	"github.com/Miks221/tether-public/internal/cursor/hooks"
	"github.com/Miks221/tether-public/internal/cursor/molten/rpc"
	"github.com/Miks221/tether-public/internal/protocol"
)

// Hook generations and daemon turns are different identifiers. Keep bounded
// tombstones for late events without trying to translate between them.
type hookRun struct {
	generation string
	retired    []string
	ended      bool
	progress   moltenProgress
	activity   *protocol.Activity
}

// Fold parallel calls before noteHost publishes the winning source. An old
// stop must not release the new generation's queue.
func (n *Node) trackHookLocked(r hooks.Result) bool {
	if n.hookRuns == nil {
		n.hookRuns = make(map[string]*hookRun)
	}
	h := n.hookRuns[r.Conversation]
	if h == nil {
		if len(n.hookRuns) >= maxActivities {
			for id, old := range n.hookRuns {
				if old.ended || !n.generating[id] {
					delete(n.hookRuns, id)
					break
				}
			}
			if len(n.hookRuns) >= maxActivities {
				return true
			}
		}
		h = &hookRun{}
		n.hookRuns[r.Conversation] = h
	}
	if g := r.Generation; g != "" {
		if slices.Contains(h.retired, g) || g == h.generation && h.ended {
			return false
		}
		if g != h.generation {
			if h.generation != "" {
				if !h.ended && r.Turn == hooks.TurnIdle {
					return false
				}
				h.retired = append(h.retired, h.generation)
				if len(h.retired) > 8 {
					h.retired = h.retired[1:]
				}
			}
			h.generation = g
			h.progress = moltenProgress{}
		}
	} else if h.ended {
		h.generation = ""
		h.progress = moltenProgress{}
	}
	h.ended = r.Turn == hooks.TurnIdle
	if h.ended {
		h.progress = moltenProgress{}
		h.activity = nil
		return true
	}
	h.activity = r.Activity
	if r.ToolUseID != "" && (r.Hook == hooks.PreToolUse || r.Hook == hooks.PostToolUse || r.Hook == hooks.PostToolUseFailure) {
		step := rpc.Progress{CallID: r.ToolUseID}
		switch r.Hook {
		case hooks.PreToolUse:
			if r.Activity == nil {
				return true
			}
			step.Kind, step.Name, step.Summary = rpc.ToolStarted, r.Activity.Name, r.Activity.Summary
		case hooks.PostToolUse, hooks.PostToolUseFailure:
			step.Kind = rpc.ToolCompleted
		}
		h.progress.observe(rpc.TextEvent{Progress: &step})
		h.activity = h.progress.derived()
	} else if r.Hook == hooks.PreToolUse || r.Hook == hooks.PostToolUse || r.Hook == hooks.PostToolUseFailure {
		h.progress = moltenProgress{} // legacy hooks without correlation IDs
	} else if len(h.progress.tools) > 0 {
		h.activity = h.progress.derived()
	}
	return true
}

// AttachSession can resume an idle goal. Never open it on a sweep, on
// plugin demand, or to catch up a running turn. A submit only reserves a
// phase reader. It is not evidence of generation.
func (n *Node) beforeDesktopSubmit(ctx context.Context, r hooks.Result) {
	id := r.Conversation
	if !n.cfg.Cursor.MoltenDesktopActivity || !n.cfg.Cursor.MoltenEnabled() || r.Generation == "" || len(r.Generation) > 128 ||
		ctx.Err() != nil || n.ctx.Err() != nil || n.historyHeld() || n.Generating(id) || n.Queue.Len(id) > 0 {
		return
	}
	c := &n.mx.ctl
	c.mu.Lock()
	if !c.canObserveDesktop(id, r.Generation) {
		c.mu.Unlock()
		return
	}
	cl := c.client
	c.mu.Unlock()
	// The idle poll interval is longer than the safe reading age. Confirm
	// with a bounded, read-only list rather than trusting a stale idle row.
	b, _ := n.moltenBundle()
	if b == nil {
		return
	}
	probe, stop := context.WithTimeout(ctx, 50*time.Millisecond)
	sess, err := listMolten(probe, cl, b)
	stop()
	if err != nil || !desktopIdle(sess[id]) || ctx.Err() != nil || n.historyHeld() || n.Generating(id) || n.Queue.Len(id) > 0 {
		return
	}
	c.mu.Lock()
	if c.client != cl || !c.canObserveDesktop(id, r.Generation) {
		c.mu.Unlock()
		return
	}
	if c.desktopSeen == nil {
		c.desktopSeen = make(map[string]string)
	}
	if len(c.desktopSeen) >= maxActivities {
		for key := range c.desktopSeen {
			delete(c.desktopSeen, key)
			break
		}
	}
	c.desktopSeen[id] = r.Generation
	if c.follows == nil {
		c.follows = make(map[string]*moltenFollow)
	}
	run, cancel := context.WithTimeout(n.ctx, moltenFollowBound)
	f := &moltenFollow{desktop: true, cancel: cancel, seq: c.followSeq}
	c.followSeq++
	c.follows[id] = f
	c.mu.Unlock()
	ready := make(chan struct{})
	go n.readDesktopPhases(rpc.WithFollowReady(run, ready), cl, id, f)
	select {
	case <-ready:
	case <-ctx.Done():
		cancel()
	case <-run.Done():
	case <-time.After(80 * time.Millisecond):
		cancel()
	}
}

func desktopIdle(s daemonSession) bool {
	return moltenSessionFree(s) && !s.hidden && !s.side && s.parent == "" && s.turn == ""
}

func (c *moltenCtl) canObserveDesktop(id, generation string) bool {
	return c.ok && c.client != nil && c.listed && desktopIdle(c.sess[id]) && !c.surfaceHeld[id] &&
		c.follows[id] == nil && len(c.follows) < maxMoltenFollows && c.desktopSeen[id] != generation
}

// A normal send has priority. Its draft and skipEnd must not share state
// with a desktop observer, even when it races the pre-submit hook.
func (c *moltenCtl) retireDesktopLocked(id string) {
	if f := c.follows[id]; f != nil && f.desktop {
		delete(c.follows, id)
		f.cancel()
	}
}

func (n *Node) readDesktopPhases(ctx context.Context, cl *rpc.Client, id string, f *moltenFollow) {
	defer n.endMoltenFollow(id, f)
	defer f.cancel()
	startup := time.AfterFunc(8*time.Second, f.cancel)
	defer startup.Stop()
	var turn string
	_ = cl.Follow(rpc.WithSession(ctx, id), id, func(ev rpc.TextEvent) bool {
		if ctx.Err() != nil || n.historyHeld() {
			return false
		}
		if turn == "" {
			// Ignore checkpoints, prior settlements and unbound deltas.
			if !ev.Started || ev.Turn == "" {
				return true
			}
			turn = ev.Turn
			startup.Stop()
			n.kickMolten()
		}
		if ev.Started && ev.Turn != turn {
			return false
		}
		if ev.Ended {
			return ev.Settled != nil && ev.Settled.Turn != "" && ev.Settled.Turn != turn
		}
		// The phase reducer only needs to know that a text delta arrived.
		if ev.Text != "" {
			ev.Text = "+"
		}
		return n.followProgress(id, f, ev) != followRetired
	})
}
