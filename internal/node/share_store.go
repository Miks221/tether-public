package node

// shares.json holds one-conversation shares (0600). Guests live under the
// share they joined, never in devices.json, the account roster or push.

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/fsutil"
	"github.com/Miks221/tether-public/internal/identity"
)

const (
	maxShares        = 32
	maxShareGuests   = 16
	shareIDBytes     = 12
	shareSecretBytes = 16
	shareLockWait    = 5 * time.Second
	shareSendWindow  = time.Minute
	shareSendLimit   = 10
	sharePendingMax  = 5
	shareTextRunes   = 16000
	shareReadPages   = 50
	shareReadLimit   = 200
)

var (
	errShareFull   = errors.New("share: too many shares")
	errShareGone   = errors.New("share: gone")
	errShareGuests = errors.New("share: too many guests")
)

// shareRec is one share as stored.
type shareRec struct {
	ID           string       `json:"id"`
	Host         string       `json:"host"`
	Conversation string       `json:"conversation"`
	Mode         string       `json:"mode"` // send | approve | read
	FromRowID    int64        `json:"from_rowid"`
	History      shareHistory `json:"history"`
	Expires      int64        `json:"expires"` // unix seconds; 0 = never
	Created      int64        `json:"created"` // unix seconds
	Secret       string       `json:"secret"`  // base64url, 16 bytes
	Name         string       `json:"name,omitempty"`
	Guests       []shareGuest `json:"guests,omitempty"`
	Approvals    []string     `json:"approvals,omitempty"` // confirm ids (approve mode)
}

type shareHistory struct {
	Kind string `json:"kind"` // count | all | none
	N    int    `json:"n,omitempty"`
}

type shareGuest struct {
	ID         string `json:"id"`
	Pub        string `json:"pub"`
	Name       string `json:"name"`
	KeyStorage string `json:"key_storage,omitempty"`
	Added      int64  `json:"added"`
}

type shareFile struct {
	Shares []shareRec `json:"shares"`
}

type shareStore struct {
	path string
	now  func() time.Time
	mu   sync.Mutex
	live []shareRec
	sent map[string][]time.Time // share id → send times in the last minute
	hold map[string]int         // reserved pending slots not yet in approvals or the queue
}

func openShares(path string, now func() time.Time) (*shareStore, error) {
	if now == nil {
		now = time.Now
	}
	s := &shareStore{path: path, now: now, sent: map[string][]time.Time{}, hold: map[string]int{}}
	if err := s.reload(context.Background()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return s, nil
}

func (s *shareStore) withLock(ctx context.Context, fn func() error) error {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(s.path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	for {
		ok, err := tryShareLock(f)
		if err != nil {
			return err
		}
		if ok {
			defer unlockShare(f)
			s.mu.Lock()
			defer s.mu.Unlock()
			if err := s.loadLocked(); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			return fn()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
}

func (s *shareStore) reload(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, shareLockWait)
	defer cancel()
	return s.withLock(ctx, func() error { return nil })
}

func (s *shareStore) loadLocked() error {
	raw, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		s.live = nil
		return os.ErrNotExist
	}
	if err != nil {
		return err
	}
	if st, err := os.Stat(s.path); err != nil {
		return err
	} else if st.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("share: %s is group or world accessible", s.path)
	}
	var file shareFile
	if json.Unmarshal(raw, &file) != nil {
		return fmt.Errorf("share: %s is damaged", s.path)
	}
	s.live = file.Shares
	s.pruneLocked(s.now())
	return nil
}

func (s *shareStore) saveLocked() error {
	body, err := json.MarshalIndent(shareFile{Shares: s.live}, "", "  ")
	if err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(s.path, append(body, '\n'), 0o600)
}

func (s *shareStore) pruneLocked(now time.Time) (gone []shareRec) {
	unix := now.Unix()
	kept := s.live[:0]
	for _, sh := range s.live {
		if sh.Expires > 0 && unix >= sh.Expires {
			gone = append(gone, sh)
			continue
		}
		kept = append(kept, sh)
	}
	s.live = kept
	return gone
}

func (s *shareStore) liveOf(id string) *shareRec {
	s.mu.Lock()
	defer s.mu.Unlock()
	sh := s.findLocked(id, s.now())
	if sh == nil {
		return nil
	}
	cp := *sh
	cp.Guests = append([]shareGuest(nil), sh.Guests...)
	cp.Approvals = append([]string(nil), sh.Approvals...)
	return &cp
}

func (s *shareStore) findLocked(id string, now time.Time) *shareRec {
	unix := now.Unix()
	for i := range s.live {
		sh := &s.live[i]
		if sh.ID != id {
			continue
		}
		if sh.Expires > 0 && unix >= sh.Expires {
			return nil
		}
		return sh
	}
	return nil
}

func (s *shareStore) guestKey(id string) (share string, pub ed25519.PublicKey) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	for i := range s.live {
		sh := &s.live[i]
		if sh.Expires > 0 && now.Unix() >= sh.Expires {
			continue
		}
		for _, g := range sh.Guests {
			if g.ID != id {
				continue
			}
			p, err := identity.DecodePublic(g.Pub)
			if err != nil {
				return "", nil
			}
			return sh.ID, p
		}
	}
	return "", nil
}

func (s *shareStore) hasGuest(id string) bool {
	_, pub := s.guestKey(id)
	return len(pub) != 0
}

func (s *shareStore) guestPub(id string) ed25519.PublicKey {
	_, pub := s.guestKey(id)
	return pub
}

func (s *shareStore) pairingUntil(now time.Time) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	var until int64
	hour := now.Add(6 * time.Hour).Unix()
	unix := now.Unix()
	for _, sh := range s.live {
		if sh.Expires == 0 {
			if hour > until {
				until = hour
			}
			continue
		}
		if sh.Expires > unix && sh.Expires > until {
			until = sh.Expires
		}
	}
	return until
}

func (s *shareStore) keepsWindow() bool {
	return s.pairingUntil(s.now()) > 0
}

func (s *shareStore) list() []shareRec {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]shareRec, len(s.live))
	copy(out, s.live)
	return out
}

func (s *shareStore) pruneNow(ctx context.Context) ([]shareRec, error) {
	var gone []shareRec
	err := s.withLock(ctx, func() error {
		gone = s.pruneLocked(s.now())
		if len(gone) == 0 {
			return nil
		}
		return s.saveLocked()
	})
	return gone, err
}

func (s *shareStore) create(ctx context.Context, rec shareRec) (shareRec, error) {
	var out shareRec
	err := s.withLock(ctx, func() error {
		s.pruneLocked(s.now())
		if len(s.live) >= maxShares {
			return errShareFull
		}
		id := make([]byte, shareIDBytes)
		if _, err := rand.Read(id); err != nil {
			return err
		}
		secret := make([]byte, shareSecretBytes)
		if _, err := rand.Read(secret); err != nil {
			return err
		}
		rec.ID = base64.RawURLEncoding.EncodeToString(id)
		rec.Secret = base64.RawURLEncoding.EncodeToString(secret)
		rec.Created = s.now().Unix()
		s.live = append(s.live, rec)
		if err := s.saveLocked(); err != nil {
			s.live = s.live[:len(s.live)-1]
			return err
		}
		out = rec
		return nil
	})
	return out, err
}

func (s *shareStore) revoke(ctx context.Context, id string) (shareRec, error) {
	var gone shareRec
	err := s.withLock(ctx, func() error {
		for i, sh := range s.live {
			if sh.ID != id {
				continue
			}
			gone = sh
			s.live = append(s.live[:i], s.live[i+1:]...)
			return s.saveLocked()
		}
		return errShareGone
	})
	return gone, err
}

func (s *shareStore) addGuest(ctx context.Context, shareID string, g shareGuest) error {
	return s.withLock(ctx, func() error {
		sh := s.findLocked(shareID, s.now())
		if sh == nil {
			return errShareGone
		}
		for _, e := range sh.Guests {
			if e.ID == g.ID {
				return nil
			}
		}
		if len(sh.Guests) >= maxShareGuests {
			return errShareGuests
		}
		sh.Guests = append(sh.Guests, g)
		return s.saveLocked()
	})
}

func (s *shareStore) secretOf(id string) ([]byte, *shareRec, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sh := s.findLocked(id, s.now())
	if sh == nil {
		return nil, nil, errShareGone
	}
	raw, err := base64.RawURLEncoding.DecodeString(sh.Secret)
	if err != nil || len(raw) != shareSecretBytes {
		return nil, nil, errShareGone
	}
	cp := *sh
	return raw, &cp, nil
}

func (s *shareStore) allowSend(id string, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	cut := now.Add(-shareSendWindow)
	times := s.sent[id]
	kept := times[:0]
	for _, t := range times {
		if t.After(cut) {
			kept = append(kept, t)
		}
	}
	if len(kept) >= shareSendLimit {
		s.sent[id] = kept
		return false
	}
	s.sent[id] = append(kept, now)
	return true
}

func (s *shareStore) addPending(ctx context.Context, id, confirmID string) error {
	return s.withLock(ctx, func() error {
		sh := s.findLocked(id, s.now())
		if sh == nil {
			return errShareGone
		}
		n := 0
		for _, p := range sh.Approvals {
			if p != "" {
				n++
			}
		}
		if n >= sharePendingMax {
			return errShareFull
		}
		sh.Approvals = append(sh.Approvals, confirmID)
		return s.saveLocked()
	})
}

func (s *shareStore) dropPending(ctx context.Context, id, confirmID string) {
	_ = s.withLock(ctx, func() error {
		sh := s.findLocked(id, s.now())
		if sh == nil {
			return nil
		}
		kept := sh.Approvals[:0]
		for _, p := range sh.Approvals {
			if p != confirmID {
				kept = append(kept, p)
			}
		}
		sh.Approvals = kept
		return s.saveLocked()
	})
}

func (s *shareStore) pendingCount(id string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	sh := s.findLocked(id, s.now())
	if sh == nil {
		return 0
	}
	return len(sh.Approvals) + s.hold[id]
}

// reservePending counts approvals, queued items and held slots under s.mu
// and holds one more. queued is counted while this lock is held so a
// concurrent send cannot both pass the cap.
func (s *shareStore) reservePending(id string, queued func() int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	sh := s.findLocked(id, s.now())
	if sh == nil {
		return errShareGone
	}
	n := 0
	if queued != nil {
		n = queued()
	}
	if n < 0 {
		n = 0
	}
	if len(sh.Approvals)+n+s.hold[id] >= sharePendingMax {
		return errShareFull
	}
	s.hold[id]++
	return nil
}

func (s *shareStore) releasePending(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.hold[id] > 0 {
		s.hold[id]--
		if s.hold[id] == 0 {
			delete(s.hold, id)
		}
	}
}

func (s *shareStore) shareOfConfirm(confirmID string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.live {
		for _, p := range s.live[i].Approvals {
			if p == confirmID {
				return s.live[i].ID
			}
		}
	}
	return ""
}

func guestKeyStorage(s string) bool {
	return s == capability.KeyNonExportable || s == capability.KeyExportable
}
