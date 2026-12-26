package approval

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"sync"
	"time"

	"github.com/Miks221/tether-public/internal/fsutil"
)

const keep = KeepDays * 24 * time.Hour

// Store holds approval requests. Pending ones survive a restart; settled
// ones stay KeepDays as receipts. The file is 0600.
type Store struct {
	path string
	now  func() time.Time

	mu      sync.Mutex
	reqs    map[string]*Record
	waiters map[string][]chan struct{}
	dirty   bool
}

// Open loads path (a missing file is an empty store).
func Open(path string, now func() time.Time) (*Store, error) {
	if now == nil {
		now = time.Now
	}
	s := &Store{path: path, now: now, reqs: map[string]*Record{}, waiters: map[string][]chan struct{}{}}
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, fmt.Errorf("approval: stat store: %w", err)
	}
	if info.Size() > maxFile {
		return nil, fmt.Errorf("approval: store larger than %d bytes", maxFile)
	}
	if info.Mode().Perm()&0o077 != 0 && os.PathSeparator == '/' {
		return nil, fmt.Errorf("approval: store is group or world accessible")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("approval: read store: %w", err)
	}
	var file struct {
		Requests []*Record `json:"requests"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		return nil, fmt.Errorf("approval: parse store: %w", err)
	}
	for _, r := range file.Requests {
		if r != nil && r.ID != "" {
			s.reqs[r.ID] = r
		}
	}
	return s, nil
}

func (s *Store) ms() int64 { return s.now().UnixMilli() }

// Add records a pending request. ID, Action and Digest must already be
// set; Add fills State and Created/Expires when zero.
func (s *Store) Add(r Record) (Record, error) {
	if r.ID == "" || len(r.ID) > maxID || r.Action == "" || r.Digest == "" {
		return Record{}, fmt.Errorf("%w: id, action or digest", ErrInvalid)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweepLocked()
	if _, ok := s.reqs[r.ID]; ok {
		return Record{}, fmt.Errorf("%w: id", ErrInvalid)
	}
	if s.pendingLocked() >= MaxPending {
		_ = s.saveIfDirtyLocked()
		return Record{}, ErrFull
	}
	now := s.ms()
	if r.Created == 0 {
		r.Created = now
	}
	if r.Expires == 0 {
		r.Expires = r.Created + TTLSeconds*1000
	}
	r.State = Pending
	if r.Summary == nil {
		r.Summary = map[string]string{}
	}
	cp := r
	s.reqs[r.ID] = &cp
	if err := s.saveLocked(); err != nil {
		delete(s.reqs, r.ID)
		return Record{}, err
	}
	return cp, nil
}

// Get returns a request, expiring it first when its time is up.
func (s *Store) Get(id string) (Record, error) {
	s.mu.Lock()
	s.sweepLocked()
	r, ok := s.reqs[id]
	var out Record
	if ok {
		out = *r
	}
	err := s.saveIfDirtyLocked()
	s.mu.Unlock()
	if !ok {
		return Record{}, ErrNotFound
	}
	if err != nil {
		return out, err
	}
	return out, nil
}

// Wait returns the request once it is settled, or as it is when d passes
// or ctx ends.
func (s *Store) Wait(ctx context.Context, id string, d time.Duration) (Record, error) {
	s.mu.Lock()
	s.sweepLocked()
	r, ok := s.reqs[id]
	if !ok || r.State != Pending || d <= 0 {
		var out Record
		if ok {
			out = *r
		}
		_ = s.saveIfDirtyLocked()
		s.mu.Unlock()
		if !ok {
			return Record{}, ErrNotFound
		}
		return out, nil
	}
	until := time.Duration(r.Expires-s.ms())*time.Millisecond + 50*time.Millisecond
	if until < d {
		d = until
	}
	ch := make(chan struct{})
	s.waiters[id] = append(s.waiters[id], ch)
	s.mu.Unlock()
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ch:
	case <-t.C:
	case <-ctx.Done():
	}
	s.mu.Lock()
	list := s.waiters[id]
	for i, w := range list {
		if w == ch {
			s.waiters[id] = append(list[:i], list[i+1:]...)
			break
		}
	}
	if len(s.waiters[id]) == 0 {
		delete(s.waiters, id)
	}
	s.mu.Unlock()
	return s.Get(id)
}

// Settle ends a pending request once. Result and error are stored on
// approved; by is the device id that answered.
func (s *Store) Settle(id, state, by string, result json.RawMessage, errCode, errMsg string) (Record, error) {
	switch state {
	case Approved, Rejected, Expired:
	default:
		return Record{}, fmt.Errorf("%w: state", ErrInvalid)
	}
	s.mu.Lock()
	s.sweepLocked()
	r, ok := s.reqs[id]
	if !ok {
		s.mu.Unlock()
		return Record{}, ErrNotFound
	}
	if r.State != Pending {
		out := *r
		s.mu.Unlock()
		return out, ErrSettled
	}
	prev := *r
	r.State, r.Settled, r.AnsweredBy = state, s.ms(), by
	r.Result, r.ErrorCode, r.ErrorMsg = append(json.RawMessage(nil), result...), errCode, errMsg
	if err := s.saveLocked(); err != nil {
		*r = prev
		s.mu.Unlock()
		return Record{}, err
	}
	out := *r
	s.wakeLocked(id)
	s.mu.Unlock()
	return out, nil
}

// Drop removes a pending request (confirm submit failed after Add).
func (s *Store) Drop(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.reqs[id]
	if !ok {
		return ErrNotFound
	}
	if r.State != Pending {
		return ErrSettled
	}
	delete(s.reqs, id)
	s.wakeLocked(id)
	return s.saveLocked()
}

// ReplaceDigest is for tests: it changes the stored digest so an approval
// no longer matches its confirmation.
func (s *Store) ReplaceDigest(id, digest string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.reqs[id]
	if !ok {
		return ErrNotFound
	}
	r.Digest = digest
	return s.saveLocked()
}

// List is every request still kept, pending first then by created.
func (s *Store) List() []Record {
	s.mu.Lock()
	s.sweepLocked()
	_ = s.saveIfDirtyLocked()
	out := make([]Record, 0, len(s.reqs))
	for _, r := range s.reqs {
		out = append(out, *r)
	}
	s.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		if (out[i].State == Pending) != (out[j].State == Pending) {
			return out[i].State == Pending
		}
		return out[i].Created < out[j].Created
	})
	return out
}

// PendingCount is how many are still open after a sweep.
func (s *Store) PendingCount() int {
	s.mu.Lock()
	s.sweepLocked()
	_ = s.saveIfDirtyLocked()
	n := s.pendingLocked()
	s.mu.Unlock()
	return n
}

// Sweep expires what is due and drops receipts older than keep.
func (s *Store) Sweep() []Record {
	s.mu.Lock()
	expired := s.sweepLocked()
	_ = s.saveIfDirtyLocked()
	s.mu.Unlock()
	return expired
}

func (s *Store) pendingLocked() int {
	n := 0
	for _, r := range s.reqs {
		if r.State == Pending {
			n++
		}
	}
	return n
}

func (s *Store) sweepLocked() []Record {
	now := s.ms()
	var expired []Record
	for id, r := range s.reqs {
		if r.State == Pending && now >= r.Expires {
			r.State, r.Settled = Expired, now
			expired = append(expired, *r)
			s.wakeLocked(id)
			s.dirty = true
			continue
		}
		if r.State != Pending && now-r.Settled > keep.Milliseconds() {
			delete(s.reqs, id)
			s.dirty = true
		}
	}
	return expired
}

func (s *Store) wakeLocked(id string) {
	for _, ch := range s.waiters[id] {
		close(ch)
	}
	delete(s.waiters, id)
}

func (s *Store) saveIfDirtyLocked() error {
	if !s.dirty {
		return nil
	}
	return s.saveLocked()
}

func (s *Store) saveLocked() error {
	s.dirty = false
	if s.path == "" {
		return nil
	}
	list := make([]*Record, 0, len(s.reqs))
	for _, r := range s.reqs {
		list = append(list, r)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Created < list[j].Created })
	raw, err := json.Marshal(struct {
		Requests []*Record `json:"requests"`
	}{list})
	if err != nil {
		return fmt.Errorf("approval: encode store: %w", err)
	}
	if err := fsutil.WriteFileAtomic(s.path, raw, 0o600); err != nil {
		return fmt.Errorf("approval: save store: %w", err)
	}
	return nil
}
