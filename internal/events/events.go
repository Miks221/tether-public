// Package events stores the per-conversation event stream: a bounded ring in
// memory for replay and an append-only events/<conversation>.jsonl file that
// rotates once it passes the size limit (one rotated generation is kept).
//
// Only what hooks and the adapter report (progress text, status) is stored;
// nothing is copied from state.vscdb.
package events

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"time"

	"github.com/Miks221/tether-public/internal/protocol"
)

const (
	DefaultRingSize     = 500
	DefaultMaxFileBytes = 5 << 20
	DefaultMaxRings     = 64
	// NodeStream holds events that belong to no conversation.
	NodeStream = "_node"
)

// Options tune a Store; zero values take the defaults.
type Options struct {
	RingSize     int
	MaxFileBytes int64
	MaxRings     int // conversations kept in memory; older ones reload from disk on demand
	Now          func() time.Time
}

// Store is safe for concurrent use.
type Store struct {
	dir      string
	ringSize int
	maxBytes int64
	maxRings int
	now      func() time.Time

	mu    sync.Mutex
	rings map[string]*ring
	tick  uint64
}

// Open creates dir (0700) and returns a store rooted there.
func Open(dir string, opt Options) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("events: create %s: %w", dir, err)
	}
	s := &Store{dir: dir, ringSize: opt.RingSize, maxBytes: opt.MaxFileBytes, maxRings: opt.MaxRings, now: opt.Now, rings: map[string]*ring{}}
	if s.ringSize <= 0 {
		s.ringSize = DefaultRingSize
	}
	if s.maxBytes <= 0 {
		s.maxBytes = DefaultMaxFileBytes
	}
	if s.maxRings <= 0 {
		s.maxRings = DefaultMaxRings
	}
	if s.now == nil {
		s.now = time.Now
	}
	return s, nil
}

// Append fills Kind and TS when missing, keeps the event in the ring of its
// conversation and appends it to that conversation's file.
func (s *Store) Append(ev protocol.Event) (protocol.Event, error) {
	if ev.Kind == "" {
		ev.Kind = protocol.KindEvent
	}
	if ev.TS == 0 {
		ev.TS = s.now().UnixMilli()
	}
	line, err := json.Marshal(ev)
	if err != nil {
		return ev, fmt.Errorf("events: encode: %w", err)
	}
	key := FileName(ev.Conversation)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ringLocked(key).push(ev)
	return ev, s.writeLocked(key, append(line, '\n'))
}

// Recent returns up to n of the latest events of a conversation ("" = node
// stream), oldest first; n <= 0 returns the whole ring.
func (s *Store) Recent(conversation string, n int) []protocol.Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	items := s.ringLocked(FileName(conversation)).items()
	if n > 0 && len(items) > n {
		items = items[len(items)-n:]
	}
	return items
}

// FileName maps a conversation id ("" = node stream) to its file name inside
// the events directory. Readable ids (UUIDs and the like) keep their name;
// anything else is hashed so a hostile id can never leave the directory or
// collide with the node stream.
func FileName(conversation string) string {
	if conversation == "" {
		return NodeStream + ".jsonl"
	}
	if safeID.MatchString(conversation) {
		return conversation + ".jsonl"
	}
	sum := sha256.Sum256([]byte(conversation))
	return "x-" + hex.EncodeToString(sum[:12]) + ".jsonl"
}

var safeID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)

func (s *Store) resident() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.rings)
}

// ringLocked returns the ring for a file key, loading it from disk on first
// use and evicting the least recently used ring past maxRings.
func (s *Store) ringLocked(key string) *ring {
	s.tick++
	if r, ok := s.rings[key]; ok {
		r.used = s.tick
		return r
	}
	if len(s.rings) >= s.maxRings {
		var oldest string
		var at uint64
		for k, r := range s.rings {
			if oldest == "" || r.used < at {
				oldest, at = k, r.used
			}
		}
		delete(s.rings, oldest)
	}
	r := newRing(s.ringSize)
	r.used = s.tick
	for _, ev := range s.loadTail(key) {
		r.push(ev)
	}
	s.rings[key] = r
	return r
}

// loadTail reads the rotated and current files and returns their last
// ringSize events. Undecodable lines are skipped.
func (s *Store) loadTail(key string) []protocol.Event {
	path := filepath.Join(s.dir, key)
	tail := newRing(s.ringSize)
	for _, p := range []string{path + ".1", path} {
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(bytes.NewReader(raw))
		sc.Buffer(make([]byte, 64<<10), int(s.maxBytes)+1)
		for sc.Scan() {
			var ev protocol.Event
			if json.Unmarshal(sc.Bytes(), &ev) == nil && ev.Kind == protocol.KindEvent {
				tail.push(ev)
			}
		}
	}
	return tail.items()
}

func (s *Store) writeLocked(key string, line []byte) error {
	path := filepath.Join(s.dir, key)
	if fi, err := os.Stat(path); err == nil && fi.Size() > 0 && fi.Size()+int64(len(line)) > s.maxBytes {
		if err := os.Rename(path, path+".1"); err != nil {
			return fmt.Errorf("events: rotate %s: %w", filepath.Base(path), err)
		}
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("events: stat %s: %w", filepath.Base(path), err)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("events: open %s: %w", filepath.Base(path), err)
	}
	if _, err := f.Write(line); err != nil {
		f.Close()
		return fmt.Errorf("events: append %s: %w", filepath.Base(path), err)
	}
	return f.Close()
}

type ring struct {
	buf  []protocol.Event
	next int
	full bool
	used uint64
}

func newRing(n int) *ring { return &ring{buf: make([]protocol.Event, n)} }

func (r *ring) push(ev protocol.Event) {
	r.buf[r.next] = ev
	r.next = (r.next + 1) % len(r.buf)
	if r.next == 0 {
		r.full = true
	}
}

func (r *ring) items() []protocol.Event {
	if !r.full {
		return append([]protocol.Event(nil), r.buf[:r.next]...)
	}
	out := make([]protocol.Event, 0, len(r.buf))
	out = append(out, r.buf[r.next:]...)
	return append(out, r.buf[:r.next]...)
}
