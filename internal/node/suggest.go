package node

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/protocol"
	"github.com/Miks221/tether-public/internal/suggest"
)

const (
	suggestReadLimit  = 40
	suggestTTL        = time.Hour
	suggestNegTTL     = 60 * time.Second
	suggestMaxEntries = 256
	suggestPerHour    = 120
	suggestPerDay     = 1000
)

var (
	errSuggestRate = errors.New("suggest: rate")
	errSuggestNeg  = errors.New("suggest: negative")
)

// suggestReply is the reply.suggest result.
type suggestReply struct {
	Replies []string `json:"replies"`
	Cached  bool     `json:"cached,omitempty"`
	Busy    bool     `json:"busy,omitempty"`
	Reason  string   `json:"reason,omitempty"`
}

type suggestSlot struct {
	replies []string
	until   time.Time
	neg     bool
	err     error
	saved   time.Time
}

type suggestFlight struct {
	ch      chan struct{}
	replies []string
	err     error
}

// suggestBox is the in-memory cache, the single-flight table, and the
// outbound timestamps. Nothing here is written to disk.
type suggestBox struct {
	mu  sync.Mutex
	mem map[string]suggestSlot
	fly map[string]*suggestFlight
	at  []time.Time
}

func (b *suggestBox) init() {
	if b.mem == nil {
		b.mem = map[string]suggestSlot{}
	}
	if b.fly == nil {
		b.fly = map[string]*suggestFlight{}
	}
}

func (n *Node) registerSuggest() {
	n.suggests.init()
	if n.suggestCall == nil {
		n.suggestCall = func(ctx context.Context, in suggest.Input) ([]string, error) {
			return suggest.Generate(ctx, in)
		}
	}
	n.Handle(string(capability.ReplySuggest), n.replySuggest)
}

func (n *Node) replySuggest(ctx context.Context, c Caller, args json.RawMessage) (any, error) {
	var in struct {
		Host string `json:"host"`
		ID   string `json:"id"`
	}
	if err := decodeArgs(args, &in); err != nil {
		return nil, err
	}
	in.ID = strings.TrimSpace(in.ID)
	if _, ok := convReadAction[in.Host]; !ok || in.ID == "" {
		return nil, protocol.NewError(protocol.CodeBadRequest, "host must be cursor, codex, kiro, dsh, antigravity or claude, and id is required")
	}
	if !n.cfg.Suggest.Enable {
		return nil, protocol.NewError(protocol.CodeUnsupported, "reply.suggest is off")
	}
	if !n.suggestHostOn(in.Host) {
		n.suggestLog(in.Host, in.ID, 0, 0, "host_off")
		return suggestEmpty("host_off"), nil
	}
	if c.Remote && !n.deviceHas(c.Device, convReadAction[in.Host]) {
		n.suggestLog(in.Host, in.ID, 0, 0, "no_read")
		return suggestEmpty("no_read"), nil
	}
	if n.suggestBusy(in.Host, in.ID) {
		n.suggestLog(in.Host, in.ID, 0, 0, "busy")
		return suggestReply{Replies: []string{}, Busy: true}, nil
	}
	start := time.Now()
	bubbles, err := n.suggestPage(ctx, c, in.Host, in.ID)
	if err != nil {
		n.suggestLog(in.Host, in.ID, 0, time.Since(start).Milliseconds(), "read")
		return nil, protocol.NewError(protocol.CodeUnavailable, "suggestion unavailable")
	}
	turns, last, ok := suggestTurns(bubbles)
	if !ok {
		n.suggestLog(in.Host, in.ID, 0, time.Since(start).Milliseconds(), "no_reply")
		return suggestEmpty("no_reply"), nil
	}
	title, _ := n.convTitle(ctx, in.Host, in.ID)
	prompt, ok := suggest.BuildPrompt(clipTitle(title), turns)
	if !ok {
		n.suggestLog(in.Host, in.ID, 0, time.Since(start).Milliseconds(), "no_reply")
		return suggestEmpty("no_reply"), nil
	}
	model, modelOK := n.cfg.SuggestModel()
	if !modelOK || strings.TrimSpace(n.cfg.Suggest.ModelID) == "" || n.suggestCall == nil {
		n.suggestLog(in.Host, in.ID, 0, time.Since(start).Milliseconds(), "model")
		return nil, protocol.NewError(protocol.CodeUnavailable, "suggestion unavailable")
	}
	key := suggestKey(in.Host, in.ID, last)
	replies, cached, err := n.suggestFetch(ctx, key, func(ctx context.Context) ([]string, error) {
		return n.suggestCall(ctx, suggest.Input{
			BaseURL:    model.BaseURL,
			ModelID:    n.cfg.Suggest.ModelID,
			KeyFile:    model.KeyFile,
			NoThinking: n.cfg.Suggest.NoThinking,
			System:     prompt.System,
			User:       prompt.User,
		})
	})
	kind := suggestKind(err)
	n.suggestLog(in.Host, in.ID, len(replies), time.Since(start).Milliseconds(), kind)
	if err != nil {
		if errors.Is(err, suggest.ErrUnparsed) {
			return suggestEmpty(""), nil
		}
		return nil, protocol.NewError(protocol.CodeUnavailable, "suggestion unavailable")
	}
	return suggestReply{Replies: replies, Cached: cached}, nil
}

func suggestEmpty(reason string) suggestReply {
	return suggestReply{Replies: []string{}, Reason: reason}
}

func (n *Node) suggestHostOn(host string) bool {
	if len(n.cfg.Suggest.Hosts) == 0 {
		return true
	}
	for _, h := range n.cfg.Suggest.Hosts {
		if h == host {
			return true
		}
	}
	return false
}

func (n *Node) suggestBusy(host, id string) bool {
	f := n.hostFlags(host)[id]
	return f.generating || f.asking
}

func (n *Node) suggestPage(ctx context.Context, c Caller, host, id string) ([]db.Bubble, error) {
	raw, err := json.Marshal(map[string]any{"id": id, "limit": suggestReadLimit})
	if err != nil {
		return nil, err
	}
	res, err := n.Do(ctx, c, string(convReadAction[host]), raw)
	if err != nil {
		return nil, err
	}
	buf, err := json.Marshal(res)
	if err != nil {
		return nil, err
	}
	var page struct {
		Bubbles []db.Bubble `json:"bubbles"`
	}
	if json.Unmarshal(buf, &page) != nil {
		return nil, errors.New("suggest: page")
	}
	return page.Bubbles, nil
}

func suggestTurns(bubbles []db.Bubble) ([]suggest.Bubble, db.Bubble, bool) {
	turns := make([]suggest.Bubble, 0, len(bubbles))
	var last db.Bubble
	for _, b := range bubbles {
		if b.Role != "user" && b.Role != "assistant" {
			continue
		}
		if strings.TrimSpace(b.Text) == "" {
			continue
		}
		turns = append(turns, suggest.Bubble{Role: b.Role, Text: b.Text})
		if b.Role == "assistant" {
			last = b
		}
	}
	if len(turns) == 0 || turns[len(turns)-1].Role != "assistant" {
		return nil, db.Bubble{}, false
	}
	return turns, last, true
}

func suggestKey(host, id string, last db.Bubble) string {
	sum := sha256.Sum256([]byte(last.Text))
	return host + "\x00" + id + "\x00" + last.ID + "\x00" + hex.EncodeToString(sum[:16]) + "\x00" + strconv.FormatInt(last.RowID, 10)
}

func (n *Node) suggestFetch(ctx context.Context, key string, call func(context.Context) ([]string, error)) ([]string, bool, error) {
	n.suggests.init()
	now := n.now()
	n.suggests.mu.Lock()
	n.suggests.expire(now)
	if s, ok := n.suggests.mem[key]; ok {
		if s.neg {
			n.suggests.mu.Unlock()
			return nil, false, fmt.Errorf("%w: %w", errSuggestNeg, s.err)
		}
		out := cloneStrings(s.replies)
		n.suggests.mu.Unlock()
		return out, true, nil
	}
	if f := n.suggests.fly[key]; f != nil {
		n.suggests.mu.Unlock()
		select {
		case <-f.ch:
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
		if f.err != nil {
			return nil, false, f.err
		}
		return cloneStrings(f.replies), false, nil
	}
	if !n.suggests.budget(now) {
		n.suggests.mu.Unlock()
		return nil, false, errSuggestRate
	}
	n.suggests.at = append(n.suggests.at, now)
	f := &suggestFlight{ch: make(chan struct{}), err: errSuggestNeg}
	n.suggests.fly[key] = f
	n.suggests.mu.Unlock()
	defer n.suggests.land(key, f, n.now)

	// Other devices may be waiting on this call, so the asker leaving does
	// not cancel it; the client's own timeout still bounds it.
	reps, callErr := call(context.WithoutCancel(ctx))
	if callErr == nil && len(reps) == 0 {
		callErr = suggest.ErrUnparsed
	}
	if callErr != nil {
		f.err = callErr
		return nil, false, callErr
	}
	f.replies, f.err = cloneStrings(reps), nil
	return cloneStrings(f.replies), false, nil
}

// land records a finished call, a panic included, and wakes its waiters.
// A failure is remembered for suggestNegTTL with its error.
func (b *suggestBox) land(key string, f *suggestFlight, now func() time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	saved := now()
	if f.err != nil {
		b.mem[key] = suggestSlot{neg: true, err: f.err, until: saved.Add(suggestNegTTL), saved: saved}
	} else {
		b.mem[key] = suggestSlot{replies: f.replies, until: saved.Add(suggestTTL), saved: saved}
	}
	b.evict()
	delete(b.fly, key)
	close(f.ch)
}

func (b *suggestBox) expire(now time.Time) {
	for k, s := range b.mem {
		if !now.Before(s.until) {
			delete(b.mem, k)
		}
	}
}

func (b *suggestBox) budget(now time.Time) bool {
	hourCut := now.Add(-time.Hour)
	dayCut := now.Add(-24 * time.Hour)
	kept := b.at[:0]
	hour := 0
	for _, t := range b.at {
		if t.Before(dayCut) {
			continue
		}
		kept = append(kept, t)
		if !t.Before(hourCut) {
			hour++
		}
	}
	b.at = kept
	return hour < suggestPerHour && len(kept) < suggestPerDay
}

func (b *suggestBox) evict() {
	for len(b.mem) > suggestMaxEntries {
		var oldest string
		var when time.Time
		first := true
		for k, s := range b.mem {
			if first || s.saved.Before(when) {
				oldest, when, first = k, s.saved, false
			}
		}
		delete(b.mem, oldest)
	}
}

func cloneStrings(in []string) []string {
	if len(in) == 0 {
		return []string{}
	}
	return append([]string(nil), in...)
}

func suggestKind(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, errSuggestRate):
		return "rate"
	case errors.Is(err, errSuggestNeg):
		return "negative"
	case errors.Is(err, suggest.ErrKey):
		return "key"
	case errors.Is(err, suggest.ErrUnparsed):
		return "parse"
	default:
		return "model"
	}
}

// suggestLog records the host, conversation, count, duration and error kind.
// Title, message text, suggestions and the key stay out of it.
func (n *Node) suggestLog(host, id string, nReplies int, ms int64, kind string) {
	n.log.Info("reply suggest", "host", host, "conversation", id, "n", nReplies, "ms", ms, "err", kind)
}
