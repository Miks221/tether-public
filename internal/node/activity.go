package node

// What each conversation is doing now, and which conversations of each host
// work or wait for an answer.
//
// An activity is a fact, never a sentence (protocol.Activity): the tool that
// runs (the host's own tool name and the one-line summary its tool rows
// carry), the model reasoning, or working; nothing when idle. The clients
// watching a conversation get conversation.event {type:"activity",
// activity} when it changes (the same kind, name and summary is no change),
// at most one per activityGap (the last one wins), and activity null when
// the conversation stops working. These events are not stored: the replay
// of conversation.subscribe ends with the current activity, and every host's
// read carries it.
//
// The node keeps, per host, the conversations that work or wait for an
// answer as it last told them (noteHost). A change is announced with
// conversations.changed {ids, host}, sets the activity's baseline (nothing
// unless it works; working until something more is known), and pushes the
// counts (hosts.changed {hosts}) that cursor.status also gives. A
// conversation that waits for an answer counts as asking, not as working.

import (
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/Miks221/tether-public/internal/antigravity"
	"github.com/Miks221/tether-public/internal/kiro"
	"github.com/Miks221/tether-public/internal/protocol"
)

const (
	hostCursor = "cursor"

	eventActivity = "activity"

	activityGap   = 250 * time.Millisecond // between two activity events of a conversation, and two hosts.changed
	hostsRecheck  = 5 * time.Second        // between looks at every host, for a change nothing announced
	maxActivities = 4096
	maxOpenTools  = 32 // per conversation: tools a host said started and has not said ended
)

// hostIDs are the hosts the summary counts.
var hostIDs = []string{hostCursor, hostCodex, hostKiro, hostDSH, hostAntigravity, hostClaude}

var (
	activityWorking    = protocol.Activity{Kind: protocol.ActivityWorking}
	activityThinking   = protocol.Activity{Kind: protocol.ActivityThinking}
	activityBackground = protocol.Activity{Kind: protocol.ActivityBackground}
)

// activityStore holds the activity of every conversation that does
// something, by host and conversation.
type activityStore struct {
	emitMu sync.Mutex // one decision and its event at a time, so events leave in the order decided
	mu     sync.Mutex
	convs  map[string]*activityConv
}

type activityConv struct {
	host, conv string
	cur        *protocol.Activity // what it does now; nil: nothing
	sent       *protocol.Activity // what its clients were told last
	told       bool               // an event has gone out
	at         time.Time          // when the last one went out
	timer      *time.Timer        // the event after the gap is due
	toolProgress
}

type toolProgress struct {
	tools    []openTool // tools the host said started and has not said ended, oldest first
	thinking bool       // the host said the model reasons
}

// openTool is a tool call a host said started.
type openTool struct {
	id   string
	tool protocol.Activity
}

func newActivityStore() *activityStore {
	return &activityStore{convs: map[string]*activityConv{}}
}

func activityKey(host, conv string) string { return host + "\x00" + conv }

func sameActivity(a, b *protocol.Activity) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func activityData(a *protocol.Activity) map[string]any {
	return map[string]any{"type": eventActivity, "activity": a}
}

// setActivity records what conv of host does now (nil: nothing) and tells
// the clients watching it when that changed.
func (n *Node) setActivity(host, conv string, a *protocol.Activity) {
	n.changeActivity(host, conv, func(c *activityConv) *protocol.Activity {
		if a == nil {
			c.tools, c.thinking = nil, false
		}
		return a
	})
}

// toolStarted, toolEnded and thinkingSaid take a host that tells when each
// tool call starts and ends (DSH): the newest tool still running is the
// activity, else the model reasoning when the host said so, else working.
// Callers give them only conversations that work.
func (n *Node) toolStarted(host, conv, id string, tool protocol.Activity) {
	n.changeActivity(host, conv, func(c *activityConv) *protocol.Activity {
		c.startTool(id, tool)
		return c.derived()
	})
}

func (c *toolProgress) startTool(id string, tool protocol.Activity) {
	c.tools = slices.DeleteFunc(c.tools, func(t openTool) bool { return t.id == id })
	if len(c.tools) >= maxOpenTools {
		c.tools = c.tools[1:]
	}
	c.tools = append(c.tools, openTool{id: id, tool: tool})
	c.thinking = false
}

func (n *Node) toolEnded(host, conv, id string) {
	n.changeActivity(host, conv, func(c *activityConv) *protocol.Activity {
		c.tools = slices.DeleteFunc(c.tools, func(t openTool) bool { return t.id == id })
		c.thinking = false
		return c.derived()
	})
}

// toolFinished ends a tool the host said had started. One it never started
// leaves the line as it is, so a completion that arrives on its own does
// not replace a thought with working.
func (n *Node) toolFinished(host, conv, id string) {
	n.changeActivity(host, conv, func(c *activityConv) *protocol.Activity {
		if !slices.ContainsFunc(c.tools, func(t openTool) bool { return t.id == id }) {
			return c.derived()
		}
		c.tools = slices.DeleteFunc(c.tools, func(t openTool) bool { return t.id == id })
		c.thinking = false
		return c.derived()
	})
}

// activityQuiet drops the live line while a reply is on screen, and leaves
// a tool that is still running. Nil is a real line: nothing, not working.
func (n *Node) activityQuiet(host, conv string) {
	n.changeActivity(host, conv, func(c *activityConv) *protocol.Activity {
		if len(c.tools) > 0 {
			return c.derived()
		}
		c.thinking = false
		return nil
	})
}

func (n *Node) thinkingSaid(host, conv string, thinking bool) {
	n.changeActivity(host, conv, func(c *activityConv) *protocol.Activity {
		c.thinking = thinking
		return c.derived()
	})
}

func (c *toolProgress) derived() *protocol.Activity {
	a := activityWorking
	switch {
	case len(c.tools) > 0:
		a = c.tools[len(c.tools)-1].tool
	case c.thinking:
		a = activityThinking
	}
	return &a
}

// changeActivity lets change update conv's entry and takes what it returns
// as the activity now. The event goes out at once unless one went out less
// than activityGap ago; then one timer sends the latest when the gap is over.
func (n *Node) changeActivity(host, conv string, change func(*activityConv) *protocol.Activity) {
	s := n.act
	s.emitMu.Lock()
	defer s.emitMu.Unlock()
	key := activityKey(host, conv)
	s.mu.Lock()
	c := s.convs[key]
	if c == nil {
		if len(s.convs) >= maxActivities {
			s.pruneLocked()
		}
		c = &activityConv{host: host, conv: conv}
		s.convs[key] = c
	}
	a := change(c)
	if a != nil {
		cp := *a
		a = &cp
	}
	if sameActivity(c.cur, a) {
		s.dropIdleLocked(key, c)
		s.mu.Unlock()
		return
	}
	c.cur = a
	if c.timer != nil {
		s.mu.Unlock()
		return
	}
	if wait := activityGap - time.Since(c.at); c.told && wait > 0 {
		c.timer = time.AfterFunc(wait, func() { n.flushActivity(key) })
		s.mu.Unlock()
		return
	}
	ev, ok := n.takeActivityLocked(key, c)
	s.mu.Unlock()
	if ok {
		n.publishActivity(c, ev)
	}
}

// flushActivity sends what a conversation does now once its gap is over.
func (n *Node) flushActivity(key string) {
	s := n.act
	s.emitMu.Lock()
	defer s.emitMu.Unlock()
	s.mu.Lock()
	c := s.convs[key]
	if c == nil {
		s.mu.Unlock()
		return
	}
	c.timer = nil
	if n.ctx.Err() != nil {
		s.mu.Unlock()
		return
	}
	ev, ok := n.takeActivityLocked(key, c)
	s.mu.Unlock()
	if ok {
		n.publishActivity(c, ev)
	}
}

// emitMu serializes projection with both immediate and trailing emissions.
func (n *Node) publishActivity(c *activityConv, ev protocol.Event) {
	n.Hub.Publish(ev)
	if c.host == hostCursor && n.plugins != nil {
		n.plugins.PublishActivity(c.conv, c.sent)
	}
}

// takeActivityLocked builds the event of c's activity unless its clients
// have it already (or were never told and it does nothing); s.mu held. An
// entry left with nothing to tell is dropped.
func (n *Node) takeActivityLocked(key string, c *activityConv) (protocol.Event, bool) {
	s := n.act
	if c.told && sameActivity(c.sent, c.cur) || !c.told && c.cur == nil {
		s.dropIdleLocked(key, c)
		return protocol.Event{}, false
	}
	ev, err := protocol.NewEvent(protocol.EventConversation, c.conv, n.now().UnixMilli(), activityData(c.cur))
	if err != nil {
		return protocol.Event{}, false
	}
	c.sent, c.told, c.at = c.cur, true, time.Now()
	s.dropIdleLocked(key, c)
	return ev, true
}

// dropIdleLocked forgets an entry that does nothing and owes no event.
func (s *activityStore) dropIdleLocked(key string, c *activityConv) {
	if c.cur == nil && c.sent == nil && c.timer == nil && len(c.tools) == 0 && !c.thinking {
		delete(s.convs, key)
	}
}

// pruneLocked drops the entries that do nothing, to make room.
func (s *activityStore) pruneLocked() {
	for key, c := range s.convs {
		if c.cur == nil && c.timer == nil {
			delete(s.convs, key)
		}
	}
}

// activityOf is what conv of host does now; nil: nothing.
func (n *Node) activityOf(host, conv string) *protocol.Activity {
	s := n.act
	s.mu.Lock()
	defer s.mu.Unlock()
	if c := s.convs[activityKey(host, conv)]; c != nil && c.cur != nil {
		a := *c.cur
		return &a
	}
	return nil
}

// activeIn are the conversations of host that do something now.
func (n *Node) activeIn(host string) []string {
	s := n.act
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, c := range s.convs {
		if c.host == host && c.cur != nil {
			out = append(out, c.conv)
		}
	}
	return out
}

// activityReplay is the event of what conv does now, for a client that
// starts watching it; none when it does nothing. It runs under the hub's
// lock, so no change can fall between it and the live events.
func (n *Node) activityReplay(conv string) []protocol.Event {
	s := n.act
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []protocol.Event
	for _, c := range s.convs {
		if c.conv != conv || c.cur == nil {
			continue
		}
		if ev, err := protocol.NewEvent(protocol.EventConversation, conv, n.now().UnixMilli(), activityData(c.cur)); err == nil {
			out = append(out, ev)
		}
	}
	return out
}

// rowActivity is what a list row that works carries: what it does now, or
// working when nothing more is known; nil for a row that does not work.
func (n *Node) rowActivity(host, conv string, working bool) *protocol.Activity {
	if !working {
		return nil
	}
	if a := n.activityOf(host, conv); a != nil {
		return a
	}
	a := activityWorking
	return &a
}

// ---- lists and the host summary ----

// convFlags is what a host says of one of its conversations.
type convFlags struct {
	generating bool
	asking     bool // waits for the owner's answer to a question or an approval
	unread     bool // Cursor's sidebar shows its blue dot (cursorsidebar.go)
	background bool // generating only for subagents its ended turn left running
}

func (f convFlags) working() bool { return f.generating && !f.asking }

// hostCounts are how many of a host's conversations work and how many wait
// for an answer; one that waits counts there only.
type hostCounts struct {
	Generating int `json:"generating"`
	Asking     int `json:"asking"`
}

func countFlags(flags map[string]convFlags) hostCounts {
	var c hostCounts
	for _, f := range flags {
		switch {
		case f.asking:
			c.Asking++
		case f.generating:
			c.Generating++
		}
	}
	return c
}

// hostLists is what the node last told of each host's conversations.
type hostLists struct {
	mu     sync.Mutex                      // one noteHost at a time: it reads, compares and tells
	flags  map[string]map[string]convFlags // by host and conversation; idle ones are left out
	pushed map[string]hostCounts           // what hosts.changed carried last
	at     time.Time                       // when it went out
	timer  *time.Timer                     // the push after the gap is due
	named  map[string]bool                 // conversations last named by a Cursor window or live stream
}

func newHostLists() *hostLists {
	l := &hostLists{flags: map[string]map[string]convFlags{}, pushed: map[string]hostCounts{}, named: map[string]bool{}}
	for _, h := range hostIDs {
		l.pushed[h] = hostCounts{}
	}
	return l
}

// noteHost compares what host says of its conversations now with what the
// node told last. A conversation that started or stopped working, or that
// started or stopped waiting for an answer, is announced with
// conversations.changed unless the caller announced it already (told); its
// activity follows; the counts are pushed when they changed. Callers hold
// no lock of the host's.
func (n *Node) noteHost(host string, told ...string) {
	l := n.lists
	l.mu.Lock()
	defer l.mu.Unlock()
	now := n.hostFlags(host)
	prev := l.flags[host]
	changed := map[string]convFlags{}
	for conv, f := range now {
		if prev[conv] != f {
			changed[conv] = f
		}
	}
	for conv := range prev {
		if _, ok := now[conv]; !ok {
			changed[conv] = convFlags{}
		}
	}
	l.flags[host] = now
	if host == hostCursor {
		n.tellWindowActivities(now)
	}
	var ids []string
	for conv, f := range changed {
		if f.generating || f.asking || f.background {
			n.cp.invalidate(host, conv)
		}
		if !slices.Contains(told, conv) {
			ids = append(ids, conv)
		}
		switch a := n.activityOf(host, conv); {
		case !f.working():
			n.setActivity(host, conv, nil)
		case f.background:
			n.setActivity(host, conv, &activityBackground)
		case a == nil || a.Kind == protocol.ActivityBackground:
			n.setActivity(host, conv, &activityWorking)
		}
	}
	for _, conv := range n.activeIn(host) {
		if !now[conv].working() { // a reader that raced the end of a turn, a conversation gone
			n.setActivity(host, conv, nil)
		}
	}
	if len(ids) > 0 {
		slices.Sort(ids)
		now := make(map[string]map[string]bool, len(ids))
		for _, conv := range ids {
			f := changed[conv]
			now[conv] = map[string]bool{"generating": f.generating, "asking": f.asking}
			if host == hostCursor && f.unread {
				now[conv]["unread"] = true
			}
		}
		n.EmitData(protocol.EventConversationsChanged, "", map[string]any{"ids": ids, "host": host, "now": now})
	}
	n.pushHostsLocked()
}

// tellWindowActivities combines Glass window reports and Molten streams
// ahead of hooks. A conversation they no longer name that still works is
// working. l.mu held.
func (n *Node) tellWindowActivities(flags map[string]convFlags) {
	l := n.lists
	acts := n.windowActivities()
	n.addMoltenActivities(acts)
	for conv, a := range acts {
		if flags[conv].working() && !flags[conv].background {
			n.setActivity(hostCursor, conv, a)
		}
	}
	for conv := range l.named {
		if _, ok := acts[conv]; !ok && flags[conv].working() && !flags[conv].background {
			n.setActivity(hostCursor, conv, &activityWorking)
		}
	}
	clear(l.named)
	for conv := range acts {
		l.named[conv] = true
	}
}

// pushHostsLocked sends hosts.changed when the counts differ from those it
// sent last, at most one per activityGap (the last counts win); l.mu held.
func (n *Node) pushHostsLocked() {
	l := n.lists
	if l.timer != nil {
		return
	}
	counts := make(map[string]hostCounts, len(hostIDs))
	for _, h := range hostIDs {
		counts[h] = countFlags(l.flags[h])
	}
	if maps.Equal(counts, l.pushed) {
		return
	}
	if wait := activityGap - time.Since(l.at); !l.at.IsZero() && wait > 0 {
		l.timer = time.AfterFunc(wait, n.flushHosts)
		return
	}
	l.pushed, l.at = counts, time.Now()
	if ev, err := protocol.NewEvent(protocol.EventHostsChanged, "", n.now().UnixMilli(), map[string]any{"hosts": counts}); err == nil {
		n.Hub.Publish(ev)
	}
}

func (n *Node) flushHosts() {
	l := n.lists
	l.mu.Lock()
	defer l.mu.Unlock()
	l.timer = nil
	if n.ctx.Err() == nil {
		n.pushHostsLocked()
	}
}

// hostSummary counts, per host, the conversations that work and those that
// wait for an answer, as the hosts' own state says now (cursor.status).
func (n *Node) hostSummary() map[string]hostCounts {
	out := make(map[string]hostCounts, len(hostIDs))
	for _, h := range hostIDs {
		out[h] = countFlags(n.hostFlags(h))
	}
	return out
}

// hostFlags reads, from host's own state, its conversations that work or
// wait for an answer. It takes the host's locks, so callers hold none.
func (n *Node) hostFlags(host string) map[string]convFlags {
	out := map[string]convFlags{}
	ask := func(conv string) {
		f := out[conv]
		f.asking = true
		out[conv] = f
	}
	switch host {
	case hostCursor:
		n.mu.Lock()
		for _, m := range []map[string]bool{n.generating, n.uiGenerating, n.runningSetLocked()} {
			for conv := range m {
				if n.generatingLocked(conv) {
					out[conv] = convFlags{generating: true}
				}
			}
		}
		side, known, cut := n.sidebarLocked()
		n.mu.Unlock()
		for _, w := range n.br.list() {
			for _, a := range w.snapshot().Asks {
				ask(a.Conversation)
			}
		}
		// the same overlay conversations.list uses: a conversation the
		// complete sidebar does not name is idle, even if a hook still
		// says generating, so the host counts and conversations.changed
		// match the list
		overlaySidebar(out, side, known, cut)
		n.moltenFlags(out)
	case hostCodex:
		h := n.codex
		h.mu.Lock()
		for id, g := range h.gen {
			if h.askN[id] > 0 {
				ask(id)
				continue
			}
			if g || h.inTether(id) {
				out[id] = convFlags{generating: true}
			}
		}
		for id := range h.firsts {
			if h.askN[id] > 0 {
				ask(id)
				continue
			}
			out[id] = convFlags{generating: true}
		}
		for id, nAsk := range h.askN {
			if nAsk > 0 {
				ask(id)
			}
		}
		h.mu.Unlock()
	case hostKiro:
		h := n.kiro
		h.mu.Lock()
		for id, l := range h.live {
			if kiro.Busy(l.status) {
				out[id] = convFlags{generating: true}
			}
		}
		for _, a := range h.asks {
			ask(a.Session)
		}
		h.mu.Unlock()
	case hostDSH:
		h := n.dsh
		h.mu.Lock()
		for id, g := range h.gen {
			if g {
				out[id] = convFlags{generating: true}
			}
		}
		for id, m := range h.asks {
			if len(m) > 0 {
				ask(id)
			}
		}
		h.mu.Unlock()
	case hostClaude:
		if n.claude != nil {
			n.claude.mu.Lock()
			for id, turn := range n.claude.running {
				out[id] = convFlags{generating: true, asking: len(turn.asks) > 0}
			}
			n.claude.mu.Unlock()
		}
	case hostAntigravity:
		h := n.ag
		if h == nil {
			break
		}
		h.mu.Lock()
		for id, g := range h.gen {
			if g {
				out[id] = convFlags{generating: true}
			}
		}
		for id, asks := range h.asks {
			if len(asks) > 0 {
				ask(id)
			}
		}
		for id, s := range h.last {
			if antigravity.HasAsk(s) {
				ask(id)
			}
		}
		h.mu.Unlock()
	}
	return out
}

// watchHosts looks at every host every hostsRecheck, so a change that came
// without an event of its own (a host's state read in a list, a window that
// went away) is told late rather than never.
func (n *Node) watchHosts() {
	defer n.bg.Done()
	t := time.NewTicker(hostsRecheck)
	defer t.Stop()
	for {
		select {
		case <-n.ctx.Done():
			return
		case <-t.C:
			for _, h := range hostIDs {
				n.noteHost(h)
			}
		}
	}
}
