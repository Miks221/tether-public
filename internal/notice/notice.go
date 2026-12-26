// Package notice keeps the read-only notices a local program hands the node
// (notice.submit). A notice is unread or read; opening it marks it read, and
// it is deleted when it expires. Notices survive a restart in a 0600 file.
//
// The package holds titles and bodies but never logs them; callers must not
// either.
package notice

import (
	"bytes"
	"crypto/rand"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Miks221/tether-public/internal/fsutil"
)

// States stored for a notice. Gone is only a change: the notice was deleted.
const (
	Unread = "unread"
	Read   = "read"
	Gone   = "gone"
)

// Limits.
const (
	Max        = 100
	DefaultTTL = 72 * time.Hour
	MinTTL     = time.Minute
	MaxTTL     = 7 * 24 * time.Hour
	maxID      = 128
	maxSource  = 32
	maxTitle   = 360 // bytes: about 120 CJK characters
	maxBody    = 40 << 10
	// maxConversation bounds the id of the conversation a notice names.
	maxConversation = 256
	// maxFile holds Max notices even when every byte of title and body is a
	// control character JSON writes as \u00XX (six bytes).
	maxFile = 32 << 20
)

var (
	idPattern     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9:._-]*$`)
	sourcePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)
	idRand        = base32.StdEncoding.WithPadding(base32.NoPadding)
)

// Errors.
var (
	ErrNotFound = errors.New("notice: no such notice")
	ErrInvalid  = errors.New("notice: invalid notice")
)

// Input is what notice.submit takes. TTL is seconds; 0 means DefaultTTL.
type Input struct {
	ID     string `json:"id"`
	Source string `json:"source"`
	Title  string `json:"title"`
	Body   string `json:"body"`
	TTL    int64  `json:"ttl"`
	// Host and Conversation name a conversation of this computer the notice
	// is about (both or neither). Only the node sets them: they are not part
	// of what notice.submit decodes.
	Host         string `json:"-"`
	Conversation string `json:"-"`
}

// Notice is one notice.
type Notice struct {
	ID      string `json:"id"`
	Source  string `json:"source"`
	Title   string `json:"title"`
	Body    string `json:"body"`
	Created int64  `json:"created"` // unix ms
	Expires int64  `json:"expires"` // unix ms
	State   string `json:"state"`
	// Host and Conversation: the conversation the notice opens, if any.
	Host         string `json:"host,omitempty"`
	Conversation string `json:"conversation,omitempty"`
}

// Change is reported to OnChange after a notice was added, read or deleted.
// State is unread when one was added, read when it was marked read, or gone
// when it was deleted. Unread is the number of unread notices after the change.
type Change struct {
	Notice Notice
	Unread int
	State  string
}

// Store holds the notices.
type Store struct {
	path string
	now  func() time.Time

	mu      sync.Mutex
	notices map[string]*Notice

	// OnChange runs after each add, read or deletion, outside the lock.
	OnChange func(Change)

	// SetAside is where Open moved a store it could not load ("" = none);
	// notices are only a convenience, so they never keep the node down.
	SetAside string
}

// Open loads path (a missing file is an empty store). A file too large or
// not parseable is renamed to path.bad and the store starts empty.
func Open(path string, now func() time.Time) (*Store, error) {
	if now == nil {
		now = time.Now
	}
	s := &Store{path: path, now: now, notices: map[string]*Notice{}}
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, fmt.Errorf("notice: stat store: %w", err)
	}
	var file struct {
		Notices []*Notice `json:"notices"`
	}
	if info.Size() > maxFile {
		return s.setAside()
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("notice: read store: %w", err)
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		return s.setAside()
	}
	for _, n := range file.Notices {
		if n.valid() {
			if !conversationLink(n.Host, n.Conversation) {
				n.Host, n.Conversation = "", ""
			}
			if limit := n.Created + MaxTTL.Milliseconds(); n.Expires > limit {
				n.Expires = limit
			}
			s.notices[n.ID] = n
		}
	}
	s.trimLocked()
	return s, nil
}

func (s *Store) setAside() (*Store, error) {
	bad := s.path + ".bad"
	if err := os.Rename(s.path, bad); err != nil {
		return nil, fmt.Errorf("notice: set aside unreadable store: %w", err)
	}
	s.SetAside = bad
	return s, nil
}

// valid: a loaded notice with an id, a source and a state this version knows.
func (n *Notice) valid() bool {
	return n != nil && len(n.ID) <= maxID && idPattern.MatchString(n.ID) &&
		len(n.Source) <= maxSource && sourcePattern.MatchString(n.Source) &&
		(n.State == Unread || n.State == Read)
}

// trimLocked keeps the newest Max notices of a loaded file.
func (s *Store) trimLocked() {
	if len(s.notices) <= Max {
		return
	}
	list := s.sortedLocked()
	for _, n := range list[:len(list)-Max] {
		delete(s.notices, n.ID)
	}
}

// sortedLocked lists the notices oldest first (ties by id).
func (s *Store) sortedLocked() []*Notice {
	list := make([]*Notice, 0, len(s.notices))
	for _, n := range s.notices {
		list = append(list, n)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].Created == list[j].Created {
			return list[i].ID < list[j].ID
		}
		return list[i].Created < list[j].Created
	})
	return list
}

func (s *Store) ms() int64 { return s.now().UnixMilli() }

func checkLen(field, v string, max int) error {
	if !utf8.ValidString(v) {
		return fmt.Errorf("%w: %s is not UTF-8", ErrInvalid, field)
	}
	if len(v) > max {
		return fmt.Errorf("%w: %s longer than %d bytes", ErrInvalid, field, max)
	}
	return nil
}

func (in Input) check() error {
	if in.ID != "" && (len(in.ID) > maxID || !idPattern.MatchString(in.ID)) {
		return fmt.Errorf("%w: id", ErrInvalid)
	}
	if len(in.Source) > maxSource || !sourcePattern.MatchString(in.Source) {
		return fmt.Errorf("%w: source", ErrInvalid)
	}
	if err := checkLen("title", in.Title, maxTitle); err != nil {
		return err
	}
	if in.Title == "" {
		return fmt.Errorf("%w: title is empty", ErrInvalid)
	}
	if err := checkLen("body", in.Body, maxBody); err != nil {
		return err
	}
	if in.TTL != 0 && (in.TTL < int64(MinTTL/time.Second) || in.TTL > int64(MaxTTL/time.Second)) {
		return fmt.Errorf("%w: ttl must be between %d and %d seconds", ErrInvalid, int(MinTTL/time.Second), int(MaxTTL/time.Second))
	}
	if !conversationLink(in.Host, in.Conversation) {
		return fmt.Errorf("%w: conversation", ErrInvalid)
	}
	return nil
}

// conversationLink is true when host and conv name no conversation, or both
// name one: host in the same form as a source, conv at most maxConversation
// bytes and with no control or hidden character.
func conversationLink(host, conv string) bool {
	if host == "" && conv == "" {
		return true
	}
	if host == "" || conv == "" {
		return false
	}
	if len(host) > maxSource || !sourcePattern.MatchString(host) {
		return false
	}
	if !utf8.ValidString(conv) || len(conv) > maxConversation {
		return false
	}
	for _, r := range conv {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029' {
			return false
		}
	}
	return true
}

// newID is "nt_" + unix milliseconds in base 36 + 8 random bytes in
// lowercase unpadded base32. It matches the id pattern.
func newID(now time.Time) (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	id := "nt_" + strconv.FormatInt(now.UnixMilli(), 36) + "_" + strings.ToLower(idRand.EncodeToString(b[:]))
	if len(id) > maxID || !idPattern.MatchString(id) {
		return "", fmt.Errorf("%w: id", ErrInvalid)
	}
	return id, nil
}

// Submit adds a notice. The same id again returns the existing notice
// (created false) and does not change it. An empty id is generated.
func (s *Store) Submit(in Input) (Notice, bool, error) {
	if err := in.check(); err != nil {
		return Notice{}, false, err
	}
	s.mu.Lock()
	changes := s.sweepLocked()
	if in.ID != "" {
		if n, ok := s.notices[in.ID]; ok {
			out := *n
			s.mu.Unlock()
			s.reportAll(changes)
			return out, false, nil
		}
	} else {
		var err error
		for try := 0; try < 8; try++ {
			in.ID, err = newID(s.now())
			if err != nil || s.notices[in.ID] == nil {
				break
			}
		}
		if err != nil {
			s.mu.Unlock()
			s.reportAll(changes)
			return Notice{}, false, err
		}
		if s.notices[in.ID] != nil {
			s.mu.Unlock()
			s.reportAll(changes)
			return Notice{}, false, fmt.Errorf("%w: id", ErrInvalid)
		}
	}
	ttl := DefaultTTL
	if in.TTL != 0 {
		ttl = time.Duration(in.TTL) * time.Second
	}
	var dropped *Notice
	if len(s.notices) >= Max {
		dropped = s.dropOldestLocked()
	}
	now := s.ms()
	n := &Notice{
		ID: in.ID, Source: in.Source, Title: in.Title, Body: in.Body,
		Created: now, Expires: now + ttl.Milliseconds(), State: Unread,
		Host: in.Host, Conversation: in.Conversation,
	}
	s.notices[n.ID] = n
	if err := s.saveLocked(); err != nil {
		delete(s.notices, n.ID)
		if dropped != nil {
			s.notices[dropped.ID] = dropped
		}
		s.mu.Unlock()
		s.reportAll(changes)
		return Notice{}, false, err
	}
	out := *n
	unread := s.unreadLocked()
	var gone *Change
	if dropped != nil {
		// The notice just added is unread, so the count right after the drop
		// is one less than the count after the add.
		ch := Change{Notice: *dropped, Unread: unread - 1, State: Gone}
		gone = &ch
	}
	added := Change{Notice: out, Unread: unread, State: Unread}
	s.mu.Unlock()
	s.reportAll(changes)
	if gone != nil {
		s.report(*gone)
	}
	s.report(added)
	return out, true, nil
}

// dropOldestLocked removes the notice with the smallest Created, then the
// smallest id, and returns it.
func (s *Store) dropOldestLocked() *Notice {
	var old *Notice
	for _, n := range s.notices {
		if old == nil || n.Created < old.Created || (n.Created == old.Created && n.ID < old.ID) {
			old = n
		}
	}
	if old == nil {
		return nil
	}
	delete(s.notices, old.ID)
	return old
}

// List returns every notice that has not expired, oldest first.
func (s *Store) List() []Notice {
	s.mu.Lock()
	changes := s.sweepLocked()
	out := make([]Notice, 0, len(s.notices))
	for _, n := range s.notices {
		out = append(out, *n)
	}
	s.mu.Unlock()
	s.reportAll(changes)
	sort.Slice(out, func(i, j int) bool {
		if out[i].Created == out[j].Created {
			return out[i].ID < out[j].ID
		}
		return out[i].Created < out[j].Created
	})
	return out
}

// Read returns the notice and marks it read. changed is false when it was
// already read. An unknown id is ErrNotFound.
func (s *Store) Read(id string) (Notice, bool, error) {
	s.mu.Lock()
	changes := s.sweepLocked()
	n, ok := s.notices[id]
	if !ok {
		s.mu.Unlock()
		s.reportAll(changes)
		return Notice{}, false, ErrNotFound
	}
	if n.State == Read {
		out := *n
		s.mu.Unlock()
		s.reportAll(changes)
		return out, false, nil
	}
	prev := *n
	n.State = Read
	if err := s.saveLocked(); err != nil {
		*n = prev
		s.mu.Unlock()
		s.reportAll(changes)
		return Notice{}, false, err
	}
	out := *n
	ch := Change{Notice: out, Unread: s.unreadLocked(), State: Read}
	s.mu.Unlock()
	s.reportAll(changes)
	s.report(ch)
	return out, true, nil
}

// Unread counts notices in the unread state, after deleting expired ones.
func (s *Store) Unread() int {
	s.mu.Lock()
	changes := s.sweepLocked()
	n := s.unreadLocked()
	s.mu.Unlock()
	s.reportAll(changes)
	return n
}

// Sweep deletes expired notices.
func (s *Store) Sweep() {
	s.mu.Lock()
	changes := s.sweepLocked()
	s.mu.Unlock()
	s.reportAll(changes)
}

func (s *Store) unreadLocked() int {
	n := 0
	for _, it := range s.notices {
		if it.State == Unread {
			n++
		}
	}
	return n
}

// sweepLocked deletes expired notices, saving when any were removed. The
// returned changes are reported after unlocking.
func (s *Store) sweepLocked() []Change {
	now := s.ms()
	var gone []Notice
	for id, n := range s.notices {
		if now >= n.Expires {
			gone = append(gone, *n)
			delete(s.notices, id)
		}
	}
	if len(gone) == 0 {
		return nil
	}
	_ = s.saveLocked() // retried on the next change; the in-memory state is authoritative
	sort.Slice(gone, func(i, j int) bool { return gone[i].ID < gone[j].ID })
	unread := s.unreadLocked()
	out := make([]Change, 0, len(gone))
	for _, n := range gone {
		out = append(out, Change{Notice: n, Unread: unread, State: Gone})
	}
	return out
}

func (s *Store) saveLocked() error {
	if s.path == "" {
		return nil
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(struct {
		Notices []*Notice `json:"notices"`
	}{s.sortedLocked()}); err != nil {
		return fmt.Errorf("notice: encode store: %w", err)
	}
	if err := fsutil.WriteFileAtomic(s.path, buf.Bytes(), 0o600); err != nil {
		return fmt.Errorf("notice: save store: %w", err)
	}
	return nil
}

func (s *Store) report(c Change) {
	if s.OnChange != nil {
		s.OnChange(c)
	}
}

func (s *Store) reportAll(cs []Change) {
	for _, c := range cs {
		s.report(c)
	}
}
