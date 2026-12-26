package plugin

import (
	"context"
	"regexp"
	"slices"
	"sync"

	"github.com/Miks221/tether-public/internal/protocol"
	"github.com/Miks221/tether-public/pkg/pluginsdk"
)

// The publisher never takes a plugin runtime lock, writes to a pipe or
// waits for a consumer. Each subscription belongs to one handshaken process.
type activityBus struct {
	mu   sync.Mutex
	seq  uint64
	subs map[*process]*activitySub
}

type activitySub struct {
	queue           chan pluginsdk.Activity
	tools, thinking bool
}

var activityID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
var toolLabel = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.:-]{0,79}$`)

func (s *activitySub) project(id string, seq uint64, a *protocol.Activity) pluginsdk.Activity {
	out := pluginsdk.Activity{Conversation: id, Sequence: seq, Kind: protocol.ActivityWorking}
	switch {
	case a == nil:
		out.Kind = "idle"
	case a.Kind == protocol.ActivityTool && s.tools:
		out.Kind = a.Kind
		if toolLabel.MatchString(a.Name) {
			out.Tool = a.Name
		}
	case a.Kind == protocol.ActivityThinking && s.thinking:
		out.Kind = a.Kind
	case a.Kind == protocol.ActivityReplying || a.Kind == protocol.ActivitySummarizing || a.Kind == protocol.ActivityBackground:
		out.Kind = a.Kind
	}
	return out
}

// PublishActivity accepts Cursor metadata only. The caller selects the host
// before dispatch; a conversation ID is not unique across hosts.
func (m *Manager) PublishActivity(id string, a *protocol.Activity) {
	b := &m.activities
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.subs) == 0 || !activityID.MatchString(id) {
		return
	}
	b.seq++
	for _, sub := range b.subs {
		event := sub.project(id, b.seq, a)
		select {
		case sub.queue <- event:
		default:
			select {
			case <-sub.queue:
			default:
			}
			sub.queue <- event
		}
	}
}

// rt.mu held. Install-time grants and the verified manifest must both agree.
func (m *Manager) subscribeLocked(rt *instance, p *process) {
	caps := rt.mf.Requires.Capabilities
	if !rt.rec.Enabled || rt.mf.Mode != modeService || !slices.Contains(rt.rec.Permissions, permActivity) || !rt.mf.hasPerm(permActivity) || !slices.Contains(caps, live) {
		return
	}
	sub := &activitySub{queue: make(chan pluginsdk.Activity, 64), tools: slices.Contains(caps, tools), thinking: slices.Contains(caps, thinking)}
	b := &m.activities
	b.mu.Lock()
	if b.subs == nil {
		b.subs = make(map[*process]*activitySub)
	}
	b.subs[p] = sub
	b.mu.Unlock()
	go b.dispatch(m.ctx, rt, p, sub)
}

func (b *activityBus) dispatch(ctx context.Context, rt *instance, p *process, sub *activitySub) {
	defer func() {
		b.mu.Lock()
		delete(b.subs, p)
		b.mu.Unlock()
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case <-p.dead:
			return
		case event := <-sub.queue:
			rt.mu.Lock()
			active := rt.proc == p && rt.rec.Enabled && rt.status == statusRunning && p.alive()
			rt.mu.Unlock()
			if !active || ctx.Err() != nil {
				return
			}
			msg := map[string]any{"jsonrpc": "2.0", "method": "cursor.activity", "params": event}
			if writeJSON(&p.writeMu, p.stdin, msg) != nil {
				return
			}
		}
	}
}
