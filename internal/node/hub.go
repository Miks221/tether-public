package node

import (
	"encoding/json"
	"sync"

	"github.com/Miks221/tether-public/internal/protocol"
)

// Hub fans events out to connected clients. Conversation-scoped events
// (conversation.event, queue.changed) reach only subscribers watching that
// conversation; everything else (conversations.changed, node.*, cursor.*,
// events without a conversation, and interrupts and approval requests of any
// conversation) reaches every subscriber.
type Hub struct {
	mu   sync.Mutex
	subs map[*Sub]struct{}
}

// Sub is one client's subscription.
type Sub struct {
	hub    *Hub
	ch     chan protocol.Event
	closed bool // guarded by hub.mu

	mu    sync.Mutex
	convs map[string]bool
	guest bool
	share string // the share a guest joined; empty for a paired device
}

func NewHub() *Hub { return &Hub{subs: map[*Sub]struct{}{}} }

// Subscribe registers a subscriber with the given channel buffer.
func (h *Hub) Subscribe(buffer int) *Sub {
	return h.subscribe(buffer, false, "")
}

// SubscribeGuest registers a share guest. guest and share are set before
// the sub is in hub.subs, so Publish never sees it unmarked.
func (h *Hub) SubscribeGuest(buffer int, share string) *Sub {
	return h.subscribe(buffer, true, share)
}

func (h *Hub) subscribe(buffer int, guest bool, share string) *Sub {
	if buffer <= 0 {
		buffer = 64
	}
	s := &Sub{hub: h, ch: make(chan protocol.Event, buffer), convs: map[string]bool{}, guest: guest, share: share}
	h.mu.Lock()
	h.subs[s] = struct{}{}
	h.mu.Unlock()
	return s
}

// Len is the number of live subscribers.
func (h *Hub) Len() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.subs)
}

// Publish delivers ev without blocking. A subscriber whose buffer is full is
// closed so one slow client cannot stall the node.
func (h *Hub) Publish(ev protocol.Event) {
	scoped := Scoped(ev)
	h.mu.Lock()
	defer h.mu.Unlock()
	for s := range h.subs {
		if s.Guest() {
			if !scoped || !s.Watching(ev.Conversation) || !guestEventOK(ev, s.Share()) {
				continue
			}
		} else if scoped && !s.Watching(ev.Conversation) {
			continue
		}
		select {
		case s.ch <- ev:
		default:
			h.dropLocked(s)
		}
	}
}

// Scoped reports whether ev is delivered only to watchers of its conversation.
func Scoped(ev protocol.Event) bool {
	if ev.Conversation == "" {
		return false
	}
	switch ev.Type {
	case protocol.EventQueueChanged:
		return true
	case protocol.EventConversation:
		var d struct {
			Type string `json:"type"`
		}
		_ = json.Unmarshal(ev.Data, &d)
		return d.Type != eventInterrupt && d.Type != eventApproval
	}
	return false
}

func (h *Hub) dropLocked(s *Sub) {
	if s.closed {
		return
	}
	s.closed = true
	delete(h.subs, s)
	close(s.ch)
}

// Events is the delivery channel; it is closed when the subscription ends.
func (s *Sub) Events() <-chan protocol.Event { return s.ch }

// Watch turns delivery of one conversation's scoped events on or off.
func (s *Sub) Watch(conversation string, on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if on {
		s.convs[conversation] = true
	} else {
		delete(s.convs, conversation)
	}
}

// WatchWithReplay starts delivery of conversation's scoped events to s and
// first queues recent (that conversation's latest events, oldest first), so
// they arrive before anything newer; the newest replayed event may also come
// live once more. A subscriber that cannot take the replay is closed.
func (h *Hub) WatchWithReplay(s *Sub, conversation string, recent func() []protocol.Event) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if s.closed {
		return
	}
	evs := recent()
	s.Watch(conversation, true)
	for _, ev := range evs {
		select {
		case s.ch <- ev:
		default:
			h.dropLocked(s)
			return
		}
	}
}

// WatchingAny reports whether any subscriber follows one of ids.
func (h *Hub) WatchingAny(ids []string) bool {
	if len(ids) == 0 {
		return false
	}
	want := make(map[string]bool, len(ids))
	for _, id := range ids {
		want[id] = true
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for s := range h.subs {
		s.mu.Lock()
		for id := range s.convs {
			if want[id] {
				s.mu.Unlock()
				return true
			}
		}
		s.mu.Unlock()
	}
	return false
}

// Watching reports whether the subscriber follows conversation.
func (s *Sub) Watching(conversation string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.convs[conversation]
}

// MarkGuest records that s is a share guest of share, so Publish keeps
// unscoped events and types outside the guest whitelist from it.
func (s *Sub) MarkGuest(share string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.guest = true
	s.share = share
}

func (s *Sub) Guest() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.guest
}

func (s *Sub) Share() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.share
}

// CloseGuests stops delivering to every guest of share. The subscription
// channel stays open so the session is not taken for a slow client; the
// session itself ends on the next keepalive once the guest is gone.
func (h *Hub) CloseGuests(share string) {
	if share == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for s := range h.subs {
		s.mu.Lock()
		if s.guest && s.share == share {
			s.convs = map[string]bool{}
			s.share = ""
		}
		s.mu.Unlock()
	}
}

// Close ends the subscription; it is safe to call more than once.
func (s *Sub) Close() {
	s.hub.mu.Lock()
	defer s.hub.mu.Unlock()
	s.hub.dropLocked(s)
}
