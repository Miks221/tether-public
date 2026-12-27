// Package queue keeps the per-conversation send queue: messages that arrive
// while a conversation is generating wait here, persisted to
// queue/<conversation>.json (0600) so a node restart loses nothing; an empty
// queue/<conversation>.hold marks a queue that waits for a person. Each item
// names the app that delivers it (Cursor when it names none). Reordering
// never touches an app; only dispatch sends anything.
package queue

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Miks221/tether-public/internal/fsutil"
)

const (
	MaxText        = 64 << 10 // one queued message
	PreviewRunes   = 80
	MaxAttachments = 8 // pictures one message carries
)

var (
	ErrNoItem         = errors.New("queue: no such item")
	ErrEditConflict   = errors.New("queue: message changed during edit")
	ErrBadText        = errors.New("queue: text must be non-empty, without NUL, at most 64 KiB")
	ErrBadConv        = errors.New("queue: invalid conversation id")
	ErrBadAttachments = errors.New("queue: at most 8 attachments")
)

// Item is one queued message.
type Item struct {
	ID         string `json:"item_id"`
	Text       string `json:"text"`
	EnqueuedAt int64  `json:"enqueued_at"` // unix ms
	Source     string `json:"source,omitempty"`
	Model      string `json:"model,omitempty"`  // the model of its turn; "" keeps the conversation's
	Effort     string `json:"effort,omitempty"` // that model's reasoning effort; "" leaves it
	Fast       *bool  `json:"fast,omitempty"`   // Cursor Fast for this turn; nil leaves it
	Host       string `json:"host,omitempty"`   // the app that delivers it (codex, kiro, dsh); "" is Cursor, as items written before hosts were recorded
	Share      string `json:"share,omitempty"`  // the conversation share that enqueued it; "" is the owner's
	// Attachments are the ids of pictures uploaded to the node that go out
	// with the message; their files are looked up when it is delivered.
	Attachments []string `json:"attachments,omitempty"`
}

// Preview is the single-line head of the text shown in queue listings.
func (it Item) Preview() string {
	s := strings.Join(strings.Fields(it.Text), " ")
	if utf8.RuneCountInString(s) <= PreviewRunes {
		return s
	}
	return string([]rune(s)[:PreviewRunes-1]) + "…"
}

// Store is safe for concurrent use.
type Store struct {
	dir    string
	mu     sync.Mutex
	queues map[string][]Item
}

var convID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)

// Open loads every queue file in dir (created 0700 when missing). A file
// that does not parse is renamed to .corrupt and its queue starts empty.
func Open(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("queue: create %s: %w", dir, err)
	}
	s := &Store{dir: dir, queues: map[string][]Item{}}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("queue: read %s: %w", dir, err)
	}
	for _, e := range entries {
		name := e.Name()
		conv, ok := strings.CutSuffix(name, ".json")
		if !ok || e.IsDir() || !convID.MatchString(conv) {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		var items []Item
		if err := json.Unmarshal(raw, &items); err != nil {
			_ = os.Rename(filepath.Join(dir, name), filepath.Join(dir, name+".corrupt"))
			continue
		}
		if len(items) > 0 {
			s.queues[conv] = items
		}
	}
	return s, nil
}

// Enqueue appends text and returns the item with its 1-based position.
func (s *Store) Enqueue(conv, text, source string, now time.Time) (Item, int, error) {
	return s.EnqueueModel(conv, text, source, "", "", now)
}

// EnqueueModel is Enqueue for a message that goes out with model and effort,
// the model of its turn and that model's reasoning effort ("" keeps the
// conversation's).
func (s *Store) EnqueueModel(conv, text, source, model, effort string, now time.Time) (Item, int, error) {
	return s.EnqueueFor("", conv, text, source, model, effort, now)
}

// EnqueueFor is EnqueueModel for a conversation of host ("" for Cursor),
// recorded with the item so that whoever reads the queue later knows who
// delivers it.
func (s *Store) EnqueueFor(host, conv, text, source, model, effort string, now time.Time) (Item, int, error) {
	return s.enqueueItem(host, conv, text, source, model, effort, "", nil, nil, now)
}

// EnqueueCursor is EnqueueModel for a Cursor message that may also name Fast.
// fast nil leaves the conversation's Fast parameter as it is.
func (s *Store) EnqueueCursor(conv, text, source, model, effort string, fast *bool, now time.Time) (Item, int, error) {
	return s.enqueueItem("", conv, text, source, model, effort, "", fast, nil, now)
}

// EnqueueShared is EnqueueFor that records the conversation share the
// message came from, so guests see only their own queue events.
func (s *Store) EnqueueShared(host, conv, text, source, model, effort, share string, fast *bool, now time.Time) (Item, int, error) {
	return s.enqueueItem(host, conv, text, source, model, effort, share, fast, nil, now)
}

// EnqueueAttached is EnqueueShared for a message that carries pictures
// (attachment ids; at most MaxAttachments).
func (s *Store) EnqueueAttached(host, conv, text, source, model, effort, share string, fast *bool, attachments []string, now time.Time) (Item, int, error) {
	if len(attachments) > MaxAttachments {
		return Item{}, 0, ErrBadAttachments
	}
	return s.enqueueItem(host, conv, text, source, model, effort, share, fast, append([]string(nil), attachments...), now)
}

func (s *Store) enqueueItem(host, conv, text, source, model, effort, share string, fast *bool, attachments []string, now time.Time) (Item, int, error) {
	if !convID.MatchString(conv) {
		return Item{}, 0, ErrBadConv
	}
	if err := checkText(text); err != nil {
		return Item{}, 0, err
	}
	id := make([]byte, 8)
	if _, err := rand.Read(id); err != nil {
		return Item{}, 0, fmt.Errorf("queue: item id: %w", err)
	}
	it := Item{ID: "q_" + hex.EncodeToString(id), Text: text, EnqueuedAt: now.UnixMilli(), Source: source, Model: model, Effort: effort, Fast: fast, Host: host, Share: share}
	if len(attachments) > 0 {
		it.Attachments = attachments
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	q := append(append([]Item(nil), s.queues[conv]...), it)
	if err := s.saveLocked(conv, q); err != nil {
		return Item{}, 0, err
	}
	return it, len(q), nil
}

// List returns a copy of a conversation's queue, head first.
func (s *Store) List(conv string) []Item {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Item(nil), s.queues[conv]...)
}

// Len is the number of waiting items.
func (s *Store) Len(conv string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.queues[conv])
}

// Conversations lists conversations with waiting items, sorted.
func (s *Store) Conversations() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.queues))
	for c := range s.queues {
		out = append(out, c)
	}
	sort.Strings(out)
	return out
}

// Prioritize moves an item to the head.
func (s *Store) Prioritize(conv, itemID string) ([]Item, error) { return s.Move(conv, itemID, 1) }

// Move puts an item at a 1-based position (clamped to the queue).
func (s *Store) Move(conv, itemID string, position int) ([]Item, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	q := append([]Item(nil), s.queues[conv]...)
	i := indexOf(q, itemID)
	if i < 0 {
		return nil, ErrNoItem
	}
	it := q[i]
	q = append(q[:i], q[i+1:]...)
	pos := position - 1
	if pos < 0 {
		pos = 0
	}
	if pos > len(q) {
		pos = len(q)
	}
	q = append(q[:pos], append([]Item{it}, q[pos:]...)...)
	if err := s.saveLocked(conv, q); err != nil {
		return nil, err
	}
	return append([]Item(nil), q...), nil
}

// Take removes one item and returns it. The caller sends it, or puts it back
// with Requeue when the send does not go out.
func (s *Store) Take(conv, itemID string) (Item, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	q := append([]Item(nil), s.queues[conv]...)
	i := indexOf(q, itemID)
	if i < 0 {
		return Item{}, ErrNoItem
	}
	it := q[i]
	q = append(q[:i], q[i+1:]...)
	if err := s.saveLocked(conv, q); err != nil {
		return Item{}, err
	}
	return it, nil
}

// Edit replaces an item's text. Model, host, share and the rest stay as they were.
func (s *Store) Edit(conv, itemID, text string) ([]Item, error) {
	return s.EditIfCurrent(conv, itemID, text, nil)
}

func (s *Store) EditIfCurrent(conv, itemID, text string, expected *string) ([]Item, error) {
	if err := checkText(text); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	q := append([]Item(nil), s.queues[conv]...)
	i := indexOf(q, itemID)
	if i < 0 {
		return nil, ErrNoItem
	}
	it := q[i]
	if expected != nil && it.Text != *expected {
		return nil, ErrEditConflict
	}
	it.Text = text
	q[i] = it
	if err := s.saveLocked(conv, q); err != nil {
		return nil, err
	}
	return append([]Item(nil), q...), nil
}

// Cancel removes an item.
func (s *Store) Cancel(conv, itemID string) ([]Item, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	q := append([]Item(nil), s.queues[conv]...)
	i := indexOf(q, itemID)
	if i < 0 {
		return nil, ErrNoItem
	}
	q = append(q[:i], q[i+1:]...)
	if err := s.saveLocked(conv, q); err != nil {
		return nil, err
	}
	return append([]Item(nil), q...), nil
}

// Pop removes and returns the head.
func (s *Store) Pop(conv string) (Item, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	q := s.queues[conv]
	if len(q) == 0 {
		return Item{}, false, nil
	}
	head := q[0]
	if err := s.saveLocked(conv, append([]Item(nil), q[1:]...)); err != nil {
		return Item{}, false, err
	}
	return head, true, nil
}

// Requeue puts a popped item back at the head (dispatch failed).
func (s *Store) Requeue(conv string, it Item) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saveLocked(conv, append([]Item{it}, s.queues[conv]...))
}

const holdSuffix = ".hold"

// Hold marks conv's queue as waiting for a person; the mark outlives a
// restart until Unhold.
func (s *Store) Hold(conv string) error {
	if !convID.MatchString(conv) {
		return ErrBadConv
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := fsutil.WriteFileAtomic(filepath.Join(s.dir, conv+holdSuffix), nil, 0o600); err != nil {
		return fmt.Errorf("queue: hold: %w", err)
	}
	return nil
}

// Unhold removes conv's mark.
func (s *Store) Unhold(conv string) error {
	if !convID.MatchString(conv) {
		return ErrBadConv
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.Remove(filepath.Join(s.dir, conv+holdSuffix)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("queue: unhold: %w", err)
	}
	return nil
}

// Held lists the conversations whose queue is marked held, sorted.
func (s *Store) Held() ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, fmt.Errorf("queue: read %s: %w", s.dir, err)
	}
	var out []string
	for _, e := range entries {
		conv, ok := strings.CutSuffix(e.Name(), holdSuffix)
		if ok && !e.IsDir() && convID.MatchString(conv) {
			out = append(out, conv)
		}
	}
	sort.Strings(out)
	return out, nil
}

func (s *Store) saveLocked(conv string, q []Item) error {
	path := filepath.Join(s.dir, conv+".json")
	if len(q) == 0 {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("queue: remove %s: %w", filepath.Base(path), err)
		}
		delete(s.queues, conv)
		return nil
	}
	raw, err := json.Marshal(q)
	if err != nil {
		return fmt.Errorf("queue: encode: %w", err)
	}
	if err := fsutil.WriteFileAtomic(path, raw, 0o600); err != nil {
		return fmt.Errorf("queue: %w", err)
	}
	s.queues[conv] = q
	return nil
}

func checkText(text string) error {
	if strings.TrimSpace(text) == "" || strings.ContainsRune(text, 0) || len(text) > MaxText || !utf8.ValidString(text) {
		return ErrBadText
	}
	return nil
}

func indexOf(q []Item, id string) int {
	for i, it := range q {
		if it.ID == id {
			return i
		}
	}
	return -1
}
