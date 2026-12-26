package node

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/Miks221/tether-public/internal/antigravity"
	"github.com/Miks221/tether-public/internal/codex"
	"github.com/Miks221/tether-public/internal/fsutil"
	"github.com/Miks221/tether-public/internal/kiro"
	"github.com/Miks221/tether-public/internal/protocol"
)

// Origin is the agent conversation that started a conversation through a
// local `new`. Workspace is the one the child was started in.
type Origin struct {
	Host      string    `json:"host"`
	ID        string    `json:"id"`
	Workspace string    `json:"workspace,omitempty"`
	At        time.Time `json:"at"`
}

const originLife = 30 * 24 * time.Hour

type origins struct {
	mu     sync.Mutex
	loaded bool
	recs   map[string]Origin
	toks   map[string]cardToken
	// by host: `new` calls with an origin whose conversation id is not
	// known yet, and until when one that ended without a record may have
	// made a conversation anyway
	pend      map[string]int
	unsettled map[string]time.Time
	changed   chan struct{} // closed and replaced when a record is written or a `new` ends
}

// originPendWait bounds how long an agent's answer waits for a `new` under
// way; the longest one starts Cursor and waits for its window.
var originPendWait = 2 * time.Minute

// originPushWait bounds how long a push waits for the same: one for
// another conversation is not held up.
var originPushWait = 3 * time.Second

// originUnsettled is how long a host stays unsettled after a `new` with an
// origin ended without a record: its first message may have gone out.
var originUnsettled = 10 * time.Minute

var errOriginUnsettled = protocol.NewError(protocol.CodeUnavailable, "unavailable: origin not settled; read the conversation again")

// cardToken is the token of one delegable card, kept while the card reads
// the same and is open, for at most cardTokenLife: a Kiro replay that
// changes the request gets a new one, as does a card that went and came back.
type cardToken struct {
	token, digest string
	at            time.Time
}

const cardTokenLife = 24 * time.Hour

func cardDigest(card any) string {
	raw, _ := json.Marshal(card)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:12])
}

func (n *Node) cardToken(host, conv, card, digest string) string {
	s := &n.org
	s.mu.Lock()
	defer s.mu.Unlock()
	k := originKey(host, conv) + ":" + card
	now := n.now()
	if t, ok := s.toks[k]; ok && t.digest == digest && now.Sub(t.at) <= cardTokenLife {
		return t.token
	}
	if s.toks == nil {
		s.toks = map[string]cardToken{}
	}
	for key, t := range s.toks {
		if now.Sub(t.at) > cardTokenLife {
			delete(s.toks, key)
		}
	}
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	tok := askIDCode.EncodeToString(b)
	s.toks[k] = cardToken{token: tok, digest: digest, at: now}
	return tok
}

func (n *Node) dropCardToken(host, conv, card string) {
	n.org.mu.Lock()
	delete(n.org.toks, originKey(host, conv)+":"+card)
	n.org.mu.Unlock()
}

// keepCardTokens drops the tokens of conv's cards that are no longer open.
func (n *Node) keepCardTokens(host, conv string, open map[string]cardFacts) {
	prefix := originKey(host, conv) + ":"
	n.org.mu.Lock()
	defer n.org.mu.Unlock()
	for k := range n.org.toks {
		if card, ok := strings.CutPrefix(k, prefix); ok {
			if _, still := open[card]; !still {
				delete(n.org.toks, k)
			}
		}
	}
}

// checkAgentAnswer holds an answer that names an agent or carries a token,
// in a conversation an agent started, to what that agent may decide: a
// delegable card, its current token, an option that covers this one request.
// An agent that names itself has to be the one that started the
// conversation: the conversation's own agent, which can read the token of
// its card on this computer, does not answer for itself.
// The caller has already answered resolved for a card that is gone.
func (n *Node) checkAgentAnswer(ctx context.Context, host, conv, card string, info askInfo, digest, agent, token string, once bool) error {
	if agent == "" && token == "" {
		return nil
	}
	o, ok, settled := n.settleOrigin(ctx, host, conv, originPendWait)
	if !ok {
		if !settled {
			return errOriginUnsettled
		}
		return nil
	}
	if !n.delegable(info, o.Workspace) {
		return protocol.NewError(protocol.CodeUnsupported, "this card can only be answered on the phone")
	}
	if agent != "" && agent != originKey(o.Host, o.ID) {
		return protocol.NewError(protocol.CodeUnsupported, "only the conversation that started this one answers its cards from here; the owner answers on the phone")
	}
	want := n.cardToken(host, conv, card, digest)
	if subtle.ConstantTimeCompare([]byte(token), []byte(want)) != 1 {
		return protocol.NewError(protocol.CodeBadRequest, "the token is not this card's current one; read the conversation again")
	}
	if !once {
		return protocol.NewError(protocol.CodeBadRequest, "only a one-time answer is taken here; pick allow once, refuse, an answer or skip")
	}
	return nil
}

func originKey(host, conv string) string { return host + ":" + conv }

type originCtxKey struct{}

func withOrigin(ctx context.Context, o *Origin) context.Context {
	if o == nil {
		return ctx
	}
	return context.WithValue(ctx, originCtxKey{}, o)
}

func originFrom(ctx context.Context) *Origin {
	o, _ := ctx.Value(originCtxKey{}).(*Origin)
	return o
}

func validOriginID(host, id string) bool {
	switch host {
	case hostCodex:
		return codex.ValidID(id)
	case hostKiro:
		return kiro.ValidID(id)
	case hostCursor:
		return validConv(id)
	case hostDSH:
		return dshIDPattern.MatchString(id)
	case hostAntigravity:
		return antigravity.ValidID(id)
	}
	return false
}

// parseOrigin reads a `new` request's "from". It is nil when there is none,
// or when a phone or a share sent it: only a caller on this computer can say
// which of its conversations is asking.
func (n *Node) parseOrigin(c Caller, from string) (*Origin, error) {
	if from == "" {
		return nil, nil
	}
	if c.Remote || c.Share != "" {
		reason := "remote"
		if c.Share != "" {
			reason = "share"
		}
		n.log.Info("origin dropped", "reason", reason)
		return nil, nil
	}
	host, id, _ := strings.Cut(from, ":")
	if !validOriginID(host, id) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "from must be host:conversation-id (codex, kiro, cursor, dsh or antigravity)")
	}
	return &Origin{Host: host, ID: id}, nil
}

// keepOrigin records o for the new conversation conv. It runs once the id
// is known and before the conversation's first turn can ask anything.
func (n *Node) keepOrigin(host, conv, workspace string, o *Origin) {
	if o == nil || conv == "" {
		return
	}
	if o.Host == host && o.ID == conv {
		n.log.Info("origin dropped", "reason", "self")
		return
	}
	rec := Origin{Host: o.Host, ID: o.ID, Workspace: workspace, At: n.now()}
	s := &n.org
	s.mu.Lock()
	defer s.mu.Unlock()
	n.loadOriginsLocked()
	s.recs[originKey(host, conv)] = rec
	n.saveOriginsLocked()
	s.notifyLocked()
}

// notifyLocked wakes every wait in settleOrigin to look again.
func (s *origins) notifyLocked() {
	if s.changed != nil {
		close(s.changed)
	}
	s.changed = make(chan struct{})
}

// originNew is one `new` started by an agent on host whose conversation id
// is not known until the host call returns: the bridge and DSH create a
// conversation and send its first message in one call, so its first card
// can come before the record. keep records the conversation it made; end
// runs when the call is over, however it ended.
type originNew struct {
	n    *Node
	host string
	from *Origin
	kept bool
	once sync.Once
}

func (n *Node) pendOrigin(host string, o *Origin) *originNew {
	if o == nil {
		return nil
	}
	s := &n.org
	s.mu.Lock()
	if s.pend == nil {
		s.pend = map[string]int{}
	}
	s.pend[host]++
	s.mu.Unlock()
	return &originNew{n: n, host: host, from: o}
}

func (p *originNew) keep(conv, workspace string) {
	if p == nil {
		return
	}
	p.n.keepOrigin(p.host, conv, workspace, p.from)
	p.kept = true
}

// end: a call that made no record (it failed, timed out, was cancelled or
// panicked) leaves its host unsettled for originUnsettled, since its first
// message may have gone out anyway.
func (p *originNew) end() {
	if p == nil {
		return
	}
	p.once.Do(func() {
		s := &p.n.org
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.pend[p.host]--; s.pend[p.host] <= 0 {
			delete(s.pend, p.host)
		}
		if !p.kept {
			if s.unsettled == nil {
				s.unsettled = map[string]time.Time{}
			}
			s.unsettled[p.host] = p.n.now().Add(originUnsettled)
			p.n.log.Warn("origin: new ended without a record; agent answers on this host wait", "host", p.host)
		}
		s.notifyLocked()
	})
}

// settleOrigin is conv's record. With none, while a `new` with an origin
// is under way on host, conv may be the one it is making: it waits for the
// record or the call's end, at most wait and no longer than ctx. settled
// is false when it stopped waiting with such a call still under way, or
// while the host is unsettled: then whether an agent started conv is not
// known.
func (n *Node) settleOrigin(ctx context.Context, host, conv string, wait time.Duration) (o Origin, ok, settled bool) {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	s := &n.org
	for {
		s.mu.Lock()
		n.loadOriginsLocked()
		o, ok := s.recs[originKey(host, conv)]
		if ok && n.now().Sub(o.At) <= originLife {
			s.mu.Unlock()
			return o, true, true
		}
		pending := s.pend[host] > 0
		unsettled := n.now().Before(s.unsettled[host])
		if s.changed == nil {
			s.changed = make(chan struct{})
		}
		changed := s.changed
		s.mu.Unlock()
		if !pending {
			return Origin{}, false, !unsettled
		}
		select {
		case <-changed:
		case <-timer.C:
			return Origin{}, false, false
		case <-ctx.Done():
			return Origin{}, false, false
		case <-n.ctx.Done():
			return Origin{}, false, false
		}
	}
}

func (n *Node) originOf(host, conv string) (Origin, bool) {
	s := &n.org
	s.mu.Lock()
	defer s.mu.Unlock()
	n.loadOriginsLocked()
	o, ok := s.recs[originKey(host, conv)]
	if !ok || n.now().Sub(o.At) > originLife {
		return Origin{}, false
	}
	return o, true
}

// sweepOrigins drops expired records, tokens and unsettled marks; the node
// runs it with its confirm sweep, so they go even when nothing reads or
// writes them.
func (n *Node) sweepOrigins() {
	s := &n.org
	s.mu.Lock()
	defer s.mu.Unlock()
	now := n.now()
	for k, t := range s.toks {
		if now.Sub(t.at) > cardTokenLife {
			delete(s.toks, k)
		}
	}
	for h, until := range s.unsettled {
		if !now.Before(until) {
			delete(s.unsettled, h)
		}
	}
	if !s.loaded {
		n.loadOriginsLocked() // prunes and saves
		return
	}
	if n.pruneOriginsLocked() {
		n.saveOriginsLocked()
	}
}

func (n *Node) forgetOrigin(host, conv string) {
	s := &n.org
	s.mu.Lock()
	defer s.mu.Unlock()
	n.loadOriginsLocked()
	if _, ok := s.recs[originKey(host, conv)]; ok {
		delete(s.recs, originKey(host, conv))
		n.saveOriginsLocked()
	}
}

func (n *Node) loadOriginsLocked() {
	s := &n.org
	if s.loaded {
		return
	}
	s.loaded = true
	s.recs = map[string]Origin{}
	raw, err := os.ReadFile(n.cfg.OriginsPath())
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			n.log.Warn("origins unreadable", "err", err.Error())
		}
		return
	}
	if err := json.Unmarshal(raw, &s.recs); err != nil {
		n.log.Warn("origins unreadable", "err", err.Error())
		s.recs = map[string]Origin{}
		return
	}
	if n.pruneOriginsLocked() {
		n.saveOriginsLocked()
	}
}

func (n *Node) pruneOriginsLocked() (pruned bool) {
	now := n.now()
	for k, o := range n.org.recs {
		if now.Sub(o.At) > originLife {
			delete(n.org.recs, k)
			pruned = true
		}
	}
	return pruned
}

func (n *Node) saveOriginsLocked() {
	s := &n.org
	n.pruneOriginsLocked()
	raw, err := json.Marshal(s.recs)
	if err == nil {
		err = fsutil.WriteFileAtomic(n.cfg.OriginsPath(), raw, 0o600)
	}
	if err != nil {
		n.log.Warn("origins not saved", "err", err.Error())
	}
}
