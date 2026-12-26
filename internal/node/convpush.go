package node

// Pushes about conversations of every host: done (a turn ended normally and
// nothing waits in the conversation's queue), error (a stop that automatic
// handling did not take care of) and ask (a question, an approval or a
// model's terms wait for the owner). The places that already judge how a
// turn ended or that a card needs a person call convPush; it returns at
// once, since they hold locks of their own. A done waits pushSettle and
// pushes only when the conversation still neither runs nor waits and its
// queue is still empty, so an end reported late, while the next turn runs,
// says nothing. The same push (kind, host, conversation and the card,
// request or turn it is about) goes out once within its quiet time. The
// payload names the computer, the host and the conversation with its title,
// never a message, a card's words or an error (webpush.Message); it goes to
// the devices that may read that host's conversations and did not turn the
// kind off. Logs name the kind, host and conversation, never the title.

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Miks221/tether-public/internal/antigravity"
	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/webpush"
)

const (
	defaultPushSettle = 20 * time.Second // a done waits this long before its second look
	convPushQuiet     = 15 * time.Second // the same push without a ref: the two reports of one turn
	convPushRefQuiet  = 30 * time.Minute // the same push about one card, request or turn
	maxConvPushMarks  = 1024
	convTitleBudget   = 5 * time.Second
	convTitleRunes    = 60
	pushTitleRunes    = 40
	convTitleScan     = 50 // the newest conversations a title is looked for among
)

// convReadAction is the action a device needs to get a host's
// conversation pushes: the title is what reading its list shows.
var convReadAction = map[string]capability.Action{
	hostCursor:      capability.ConversationRead,
	hostCodex:       capability.CodexConversationRead,
	hostKiro:        capability.KiroConversationRead,
	hostDSH:         capability.DSHConversationRead,
	hostAntigravity: capability.AntigravityConversationRead,
	hostClaude:      capability.ClaudeConversationRead,
}

type convPushes struct {
	mu      sync.Mutex
	marks   map[string]time.Time // push key → when it went to the push queue
	settle  time.Duration
	pending map[string]*pendingEnd
}

func newConvPushes() *convPushes {
	return &convPushes{pending: make(map[string]*pendingEnd), marks: map[string]time.Time{}, settle: defaultPushSettle}
}

// convPush asks for a push of kind (webpush.KindDone, KindError, KindAsk)
// about conv of host; ref names the card, request or turn it is about, ""
// for none.
func (n *Node) convPush(kind, host, conv, ref string) { n.convPushAs(kind, host, conv, ref, "") }

// convPushAs is convPush with the reason word an error push carries.
func (n *Node) convPushAs(kind, host, conv, ref, reason string) {
	if n.cf == nil || n.ctx.Err() != nil {
		return
	}
	if _, ok := convReadAction[host]; !ok {
		return
	}
	if n.cf.sender() == nil {
		if n.cfg.Push.Enabled {
			n.noteNoPush("no VAPID", kind, conv, 0, 0, false)
		}
		return
	}
	candidate := n.ctx
	if kind == webpush.KindDone {
		if n.Queue.Len(conv) > 0 {
			n.cp.invalidate(host, conv)
			return
		}
		candidate = n.cp.replace(n.ctx, host, conv)
	} else {
		n.cp.invalidate(host, conv)
	}
	go n.convPushRun(candidate, kind, host, conv, ref, reason)
}

type pendingEnd struct {
	context.Context
	cancel context.CancelFunc
}

func (pushes *convPushes) replace(parent context.Context, host, conv string) *pendingEnd {
	key := activityKey(host, conv)
	pushes.mu.Lock()
	defer pushes.mu.Unlock()
	if old := pushes.pending[key]; old != nil {
		old.cancel()
	}
	ctx, cancel := context.WithCancel(parent)
	end := &pendingEnd{ctx, cancel}
	pushes.pending[key] = end
	return end
}

func (pushes *convPushes) invalidate(host, conv string) {
	if pushes == nil {
		return
	}
	key := activityKey(host, conv)
	pushes.mu.Lock()
	defer pushes.mu.Unlock()
	if current := pushes.pending[key]; current != nil {
		current.cancel()
		delete(pushes.pending, key)
	}
}

func (n *Node) convPushRun(candidate context.Context, kind, host, conv, ref, reason string) {
	if kind == webpush.KindDone {
		defer func() {
			n.cp.mu.Lock()
			defer n.cp.mu.Unlock()
			slot := activityKey(host, conv)
			if end := n.cp.pending[slot]; end != nil && end == candidate {
				end.cancel()
				delete(n.cp.pending, slot)
			}
		}()
	}
	key := kind + "\x00" + host + "\x00" + conv + "\x00" + ref
	if kind == webpush.KindDone && (!sleepCtx(candidate, n.cp.settle) || !n.convQuiet(host, conv)) {
		return
	}
	if !n.cp.fresh(key, ref != "", n.now()) {
		return
	}
	ctx, cancel := context.WithTimeout(candidate, convTitleBudget)
	raw, own := n.convTitle(ctx, host, conv)
	cancel()
	title := pushTitle(raw)
	if kind == webpush.KindDone && host == hostClaude && (!own || !n.claude.client.Idle(candidate, conv)) {
		return
	}
	if kind == webpush.KindDone && host == hostCodex && !n.codexCompleted(candidate, conv, ref) {
		return
	}
	if kind == webpush.KindDone && (!own || candidate.Err() != nil || !n.convQuiet(host, conv)) {
		return
	}
	id := "conv:" + host + ":" + conv
	if conv == "" && ref != "" {
		id = "card:" + ref
	}
	msg := webpush.Message{Type: kind, ID: id, Host: host, Conv: conv, Title: title,
		Computer: n.cfg.Relay.DisplayName(), Node: n.rem.id.ID(), Reason: reason}
	if kind == webpush.KindAsk {
		n.pushOrigin(&msg, host, conv)
		if host == hostClaude {
			n.claude.mu.Lock()
			defer n.claude.mu.Unlock()
			turn := n.claude.running[conv]
			if turn == nil || turn.ctx.Err() != nil || turn.asks[ref] == nil {
				return
			}
		}
	}
	if n.ctx.Err() != nil {
		return
	}
	// everything that takes time is done; the same push asked for meanwhile is
	// held back by this one only once the queue has it
	switch sent, full := n.cp.put(candidate, key, ref != "", n.now(), n.cf.queue, msg); {
	case sent:
		n.log.Info("conversation push", "kind", kind, "reason", reason, "host", host, "conversation", conv)
	case full:
		n.log.Warn("push queue full; conversation push dropped", "kind", kind, "host", host, "conversation", conv)
	}
}

// pushOrigin names on an ask the agent conversation that started conv. It
// waits for a `new` under way for at most originPushWait, then the push goes
// out without one.
func (n *Node) pushOrigin(msg *webpush.Message, host, conv string) {
	o, ok, _ := n.settleOrigin(n.ctx, host, conv, originPushWait)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(n.ctx, convTitleBudget)
	t, _ := n.convTitle(ctx, o.Host, o.ID)
	cancel()
	msg.Origin, msg.OriginTitle = o.Host, pushTitle(t)
}

// convQuiet: conv neither runs nor waits for an answer and nothing waits in
// its queue, as the host's own state says now.
func (n *Node) convQuiet(host, conv string) bool {
	f := n.hostFlags(host)[conv]
	if f.generating || f.asking || f.background || n.Queue.Len(conv) > 0 || n.originRetryPending(host, conv) {
		return false
	}
	n.hq.mu.Lock()
	waiting := n.hq.trying[conv] || n.hq.ending[conv] != nil || n.hq.stopMarks[conv] != 0
	n.hq.mu.Unlock()
	if waiting || n.hq.awaitingTurn(conv, n.now()) {
		return false
	}
	if host == hostCursor {
		session, ok := n.moltenSession(conv)
		if n.cursorHasQueued(conv) || n.moltenHasLive(conv) || (ok && (session.gen || session.ask || session.queued > 0)) {
			return false
		}
		n.ar.mu.Lock()
		defer n.ar.mu.Unlock()
		glass, molten := n.ar.tracks[conv], n.ar.molten[conv]
		if glass != nil && (glass.timer != nil || glass.busy || glass.watch != nil) {
			return false
		}
		return molten == nil || (!molten.busy && molten.timer == nil && !molten.expectRun && molten.watch == nil)
	}
	return true
}

func (n *Node) codexCompleted(parent context.Context, id, turn string) bool {
	ctx, cancel := context.WithTimeout(parent, convTitleBudget)
	defer cancel()
	reader, err := n.codexReader()
	if err != nil {
		return false
	}
	thread, err := reader.Thread(ctx, id)
	if err != nil {
		return false
	}
	state, err := reader.State(thread)
	return err == nil && !state.Generating && !state.Resumable && !state.PendingWork && state.Ended == "completed" && (turn == "" || state.EndedTurn == turn)
}

// fresh reports whether key went out longer than its quiet time ago (or
// never).
func (p *convPushes) fresh(key string, ref bool, now time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.freshLocked(key, ref, now)
}

func (p *convPushes) freshLocked(key string, ref bool, now time.Time) bool {
	quiet := convPushQuiet
	if ref {
		quiet = convPushRefQuiet
	}
	at, ok := p.marks[key]
	return !ok || now.Sub(at) >= quiet
}

// put hands msg to queue unless key went out within its quiet time, and
// records key as gone out once the queue has taken it. The check, the queue
// and the record are under one lock: of two runs for the same push one goes
// out, and a push the queue had no room for (full) holds no later one back.
func (p *convPushes) put(candidate context.Context, key string, ref bool, now time.Time, queue chan<- webpush.Message, msg webpush.Message) (sent, full bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if candidate.Err() != nil || !p.freshLocked(key, ref, now) {
		return false, false
	}
	select {
	case queue <- msg:
	default:
		return false, true
	}
	if len(p.marks) >= maxConvPushMarks {
		for k, at := range p.marks {
			if now.Sub(at) >= convPushRefQuiet {
				delete(p.marks, k)
			}
		}
		if len(p.marks) >= maxConvPushMarks {
			clear(p.marks)
		}
	}
	p.marks[key] = now
	return true, false
}

// convTitle is conv's title as the host keeps it, and whether it is a conversation
// the owner started as far as the host's records tell: false when they
// were read and do not have it (a Cursor subagent or archived one, a Codex
// thread or Kiro session the lists leave out). A record that cannot be read
// gives no title and counts as the owner's, except for Codex and Kiro,
// whose turn ends come from the same records.
func (n *Node) convTitle(ctx context.Context, host, conv string) (string, bool) {
	if conv == "" {
		return "", true
	}
	switch host {
	case hostCursor:
		h, err := n.history()
		if err != nil {
			return "", true
		}
		list, err := h.List(ctx, db.ListOptions{Limit: convTitleScan})
		if err != nil {
			return "", true
		}
		for _, c := range list {
			if c.ID == conv {
				return c.Title, true
			}
		}
		if title, own, ok := n.moltenConvTitle(ctx, conv); ok {
			return title, own
		}
		return "", false
	case hostCodex:
		r, err := n.codexReader()
		if err != nil {
			return "", false
		}
		t, err := r.Thread(ctx, conv)
		if err != nil {
			return "", false
		}
		return t.Title, true
	case hostKiro:
		r, err := n.kiroReader()
		if err != nil {
			return "", false
		}
		s, err := r.Session(conv)
		if err != nil {
			return "", false
		}
		return s.Title, true
	case hostDSH:
		raw, err := n.dshCall(ctx, "list", map[string]any{"limit": convTitleScan})
		if err != nil {
			return "", true
		}
		var rows []struct {
			ID    string `json:"id"`
			Title string `json:"title"`
		}
		if json.Unmarshal(raw, &rows) != nil {
			return "", true
		}
		for _, r := range rows {
			if r.ID == conv {
				return r.Title, true
			}
		}
	case hostClaude:
		if n.claude == nil {
			return "", false
		}
		record, err := n.claude.client.Read(ctx, conv, db.ReadOptions{Limit: 1})
		return record.Title, err == nil
	case hostAntigravity:
		h := n.ag
		if h == nil {
			return "", true
		}
		h.mu.Lock()
		s, ok := h.last[conv]
		h.mu.Unlock()
		if ok {
			return antigravity.ListItem(s).Title, true
		}
		off, err := antigravity.OfflineList(h.dataDir)
		if err != nil {
			return "", true
		}
		for _, c := range off {
			if c.ID == conv {
				return c.Title, true
			}
		}
		return "", false
	}
	return "", true
}

// pushTitle is a conversation title as one short line under a push: the
// first line that has a letter or digit, without Markdown marks, at most
// pushTitleRunes characters. A title that is the first message of a brief
// keeps only its heading.
func pushTitle(t string) string {
	t = strings.ToValidUTF8(t, "")
	for _, line := range strings.Split(t, "\n") {
		line = strings.Map(func(r rune) rune {
			if unicode.IsControl(r) {
				return ' '
			}
			return r
		}, line)
		line = mdInline.Replace(line)
		line = strings.Join(strings.Fields(line), " ")
		line = mdLead.ReplaceAllString(line, "")
		if !strings.ContainsFunc(line, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) {
			continue
		}
		if utf8.RuneCountInString(line) <= pushTitleRunes {
			return line
		}
		r := []rune(line)
		return strings.TrimSpace(string(r[:pushTitleRunes-1])) + "…"
	}
	return ""
}

var (
	mdInline = strings.NewReplacer("**", "", "__", "", "`", "")
	mdLead   = regexp.MustCompile(`^(?:#{1,6} ?|> ?|[-*+] |\d{1,3}[.)] )+`)
)

// clipTitle is t on one line, at most convTitleRunes characters.
func clipTitle(t string) string {
	t = strings.Join(strings.Fields(strings.ToValidUTF8(t, "")), " ")
	if utf8.RuneCountInString(t) <= convTitleRunes {
		return t
	}
	r := []rune(t)
	return string(r[:convTitleRunes-1]) + "…"
}

// originFor is msg as device gets it: the origin's title only when device
// may read that host's conversations.
func (n *Node) originFor(device string, msg webpush.Message) webpush.Message {
	if msg.OriginTitle == "" {
		return msg
	}
	if read, ok := convReadAction[msg.Origin]; !ok || !n.deviceHas(device, read) {
		msg.OriginTitle = ""
	}
	return msg
}

// mayPush: sub gets msg. A conversation push goes to a device that may
// read that host's conversations and did not turn the kind off. A notice
// goes to a device that may read notices and did not mute them. Every
// other push goes to one that may read confirmation requests.
func (n *Node) mayPush(sub webpush.Subscription, msg webpush.Message) bool {
	switch msg.Type {
	case webpush.KindDone, webpush.KindError, webpush.KindAsk:
		read, ok := convReadAction[msg.Host]
		return ok && !sub.Muted(msg.Type) && n.deviceHas(sub.Device, read)
	case webpush.KindNotice:
		return !sub.Muted(webpush.KindNotice) && n.deviceHas(sub.Device, capability.NoticeRead)
	}
	return n.deviceHas(sub.Device, capability.ConfirmRead)
}
