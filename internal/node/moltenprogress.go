package node

import (
	"slices"

	"github.com/Miks221/tether-public/internal/cursor/molten/rpc"
	"github.com/Miks221/tether-public/internal/protocol"
)

// Keep progress with its reader, not the history or the session ID. An
// approval can hide the line without losing the outstanding calls. A
// superseded reader cannot clear or resurrect the next reader's work.
type moltenProgress struct {
	toolProgress
	turn   string
	phase  string   // text or context summary, never derived from a stored draft
	closed []string // bounded recent completions: ignore delayed starts/partials
}

// An open call takes precedence over a parallel text delta. A live phase
// ends at its own boundary; a late completion must not hide the next phase.
func (p *moltenProgress) derived() *protocol.Activity {
	if len(p.tools) == 0 && !p.thinking && p.phase != "" {
		return &protocol.Activity{Kind: p.phase}
	}
	return p.toolProgress.derived()
}

func (p *moltenProgress) observe(ev rpc.TextEvent) {
	if ev.Started || ev.Ended {
		*p = moltenProgress{turn: ev.Turn}
		return
	}
	step := ev.Progress
	if step == nil {
		switch {
		case ev.Boundary:
			p.thinking, p.phase = false, ""
		case ev.Text != "":
			p.thinking, p.phase = false, protocol.ActivityReplying
		}
		return
	}
	switch step.Kind {
	case rpc.ThinkingStarted:
		p.thinking, p.phase = true, ""
	case rpc.ThinkingCompleted:
		p.thinking = false
	case rpc.SummaryStarted:
		p.thinking, p.phase = false, protocol.ActivitySummarizing
	case rpc.SummaryCompleted:
		if p.phase == protocol.ActivitySummarizing {
			p.phase = ""
		}
	case rpc.StepCompleted:
		if p.phase == protocol.ActivityReplying {
			p.phase = ""
		}
	case rpc.ToolCompleted:
		if slices.Contains(p.closed, step.CallID) {
			return
		}
		if len(p.closed) == maxOpenTools {
			p.closed = p.closed[1:]
		}
		p.closed = append(p.closed, step.CallID)
		p.tools = slices.DeleteFunc(p.tools, func(t openTool) bool { return t.id == step.CallID })
	case rpc.ToolPartial, rpc.ToolStarted:
		if slices.Contains(p.closed, step.CallID) {
			return
		}
		tool := protocol.Activity{Kind: protocol.ActivityTool, Name: step.Name, Summary: step.Summary}
		for i, t := range p.tools {
			if t.id == step.CallID {
				// Enrich in place. A partial must not demote a detailed call
				// or push it ahead of a newer, parallel one.
				if step.Kind == rpc.ToolStarted && (tool.Summary != "" || t.tool.Summary == "") {
					p.tools[i].tool = tool
				}
				return
			}
		}
		p.phase = ""
		p.startTool(step.CallID, tool)
	}
}

type followAction uint8

const (
	followRetired followAction = iota
	followIgnore
	followAccept
	followNewTurn
)

func (n *Node) followProgress(id string, f *moltenFollow, ev rpc.TextEvent) followAction {
	c := &n.mx.ctl
	c.mu.Lock()
	if c.follows[id] != f {
		c.mu.Unlock()
		return followRetired
	}
	p := &f.progress
	// A reused stream may deliver the old turn's settlement after the new
	// start. It must not consume the pending skip for another send either.
	if ev.Ended && ev.Settled != nil && ev.Settled.Turn != "" && p.turn != "" && ev.Settled.Turn != p.turn {
		c.mu.Unlock()
		return followIgnore
	}
	action := followAccept
	if ev.Started && ev.Turn != "" && p.turn != "" {
		if ev.Turn == p.turn {
			c.mu.Unlock()
			return followIgnore
		}
		f.skipEnd = false
		action = followNewTurn
	}
	before := p.derived()
	p.observe(ev)
	changed := !sameActivity(before, p.derived())
	c.mu.Unlock()
	if changed {
		n.refreshMoltenActivities()
	}
	return action
}

// Reconcile with the last announced flags under the same lock as noteHost.
// In particular, do not announce a new conversation or refresh the entire
// list on each tool call. A frame ahead of the first list is picked up by
// noteHost when the daemon confirms the turn.
func (n *Node) refreshMoltenActivities() {
	l := n.lists
	l.mu.Lock()
	defer l.mu.Unlock()
	n.tellWindowActivities(l.flags[hostCursor])
}

func (n *Node) addMoltenActivities(acts map[string]*protocol.Activity) {
	c := &n.mx.ctl
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.listed {
		return
	}
	for id, f := range c.follows {
		s := c.sess[id]
		if !s.gen || s.hidden || s.ask || s.turn == "" {
			continue
		}
		p := &f.progress
		if !p.thinking && len(p.tools) == 0 && p.phase == "" {
			continue // leave Glass and hook reports alone
		}
		if p.turn == "" {
			p.turn = s.turn
		}
		if p.turn == s.turn {
			acts[id] = p.derived()
		}
	}
}
