package acctpool

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Miks221/tether-public/internal/fsutil"
)

// Cloud is where the sealed pool is shared: the mailbox's /mail/v1/pool.
type Cloud interface {
	Get(ctx context.Context) (rev int64, data string, err error)
	Put(ctx context.Context, base int64, data string) (rev int64, err error)
}

// ErrConflict: the cloud copy changed since it was read.
var ErrConflict = errors.New("acctpool: the pool changed in the meantime")

// ErrCloudUnauthorized: the mailbox refused this computer's watch token.
var ErrCloudUnauthorized = errors.New("acctpool: the mailbox refused this computer's watch token")

// ErrPoolExists: init found a pool already in the mailbox.
var ErrPoolExists = errors.New("acctpool: the mailbox already holds a pool; join it with the code a computer in the pool prints (tether account key)")

// MailboxCloud talks to the mailbox with the computer's watch token.
type MailboxCloud struct {
	URL    string // the mailbox base, no trailing slash
	Token  string // tmw_…
	Client *http.Client
}

func (m *MailboxCloud) do(ctx context.Context, method string, body any) (*http.Response, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, m.URL+"/mail/v1/pool", rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+m.Token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	c := m.Client
	if c == nil {
		c = &http.Client{Timeout: 30 * time.Second}
	}
	res, err := c.Do(req)
	if err != nil {
		return nil, errors.New("acctpool: the mailbox is unreachable")
	}
	return res, nil
}

// Get reads the sealed pool (rev 0, no data before the first write).
func (m *MailboxCloud) Get(ctx context.Context) (int64, string, error) {
	res, err := m.do(ctx, http.MethodGet, nil)
	if err != nil {
		return 0, "", err
	}
	defer res.Body.Close()
	if err := statusErr(res); err != nil {
		return 0, "", err
	}
	var b struct {
		Rev  int64  `json:"rev"`
		Data string `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 8<<20)).Decode(&b); err != nil {
		return 0, "", errors.New("acctpool: the mailbox answered without the pool")
	}
	return b.Rev, b.Data, nil
}

// Put stores data as the revision after base.
func (m *MailboxCloud) Put(ctx context.Context, base int64, data string) (int64, error) {
	res, err := m.do(ctx, http.MethodPut, map[string]any{"base_rev": base, "data": data})
	if err != nil {
		return 0, err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusConflict {
		return 0, ErrConflict
	}
	if err := statusErr(res); err != nil {
		return 0, err
	}
	var b struct {
		Rev int64 `json:"rev"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&b); err != nil || b.Rev == 0 {
		return 0, errors.New("acctpool: the mailbox answered without a revision")
	}
	return b.Rev, nil
}

func statusErr(res *http.Response) error {
	switch {
	case res.StatusCode == http.StatusUnauthorized:
		return ErrCloudUnauthorized
	case res.StatusCode == http.StatusNotFound:
		return errors.New("acctpool: the mailbox does not keep a pool yet (update tether on the mailbox)")
	case res.StatusCode != http.StatusOK:
		return fmt.Errorf("acctpool: the mailbox answered %d", res.StatusCode)
	}
	return nil
}

// Store is this computer's view of the pool: the key, the last sealed copy
// it saw (so the pool still works offline) and the cloud.
type Store struct {
	KeyPath   string // <config>/account-pool.key
	LocalPath string // <config>/account-pool.json
	Cloud     Cloud  // nil: this computer only
	Machine   string // who adds entries (AddedBy)
	Now       func() time.Time
	// Keep names the computers whose roster statements this computer keeps
	// first when a merged copy is over the limits (nil: the newest stay).
	Keep func(Doc) map[string]bool
}

type localFile struct {
	Rev   int64  `json:"rev"`
	Data  string `json:"data,omitempty"`
	Dirty bool   `json:"dirty,omitempty"` // changed here and not yet stored in the cloud
}

// SyncState says how the last Update went with the cloud.
type SyncState struct {
	Cloud  bool   `json:"cloud"`  // a cloud is configured
	Online bool   `json:"online"` // the cloud answered
	Rev    int64  `json:"rev"`
	Pushed bool   `json:"pushed"`
	Dirty  bool   `json:"dirty"` // changes waiting for the cloud
	Error  string `json:"error,omitempty"`
}

func (s *Store) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Store) readLocal() (localFile, error) {
	var lf localFile
	b, err := os.ReadFile(s.LocalPath)
	if errors.Is(err, os.ErrNotExist) {
		return lf, nil
	}
	if err != nil {
		return lf, err
	}
	if json.Unmarshal(b, &lf) != nil {
		return localFile{}, errors.New("acctpool: " + filepath.Base(s.LocalPath) + " is damaged")
	}
	return lf, nil
}

func (s *Store) writeLocal(lf localFile) error {
	b, err := json.Marshal(lf)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.LocalPath), 0o700); err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(s.LocalPath, b, 0o600)
}

// Load returns the pool, after bringing this computer and the cloud level.
func (s *Store) Load(ctx context.Context) (Doc, SyncState, error) {
	return s.Update(ctx, nil)
}

// Peek reads the copy kept here without the cloud and without writing; no
// copy yet is an empty pool.
func (s *Store) Peek() (Doc, error) {
	key, err := LoadKey(s.KeyPath)
	if err != nil {
		return Doc{}, err
	}
	lf, err := s.readLocal()
	if err != nil || lf.Data == "" {
		return Doc{}, err
	}
	return Open(key, lf.Data)
}

// Update merges the local and cloud copies, applies fn (when it reports a
// change) and stores the result in both. fn may run more than once (when
// another computer writes at the same time), on a fresh merge each time, so
// it must only edit the document. Offline, the change is kept here and
// stored in the cloud by the next Update that reaches it.
func (s *Store) Update(ctx context.Context, fn func(*Doc) (bool, error)) (Doc, SyncState, error) {
	key, err := LoadKey(s.KeyPath)
	if err != nil {
		return Doc{}, SyncState{}, err
	}
	lf, err := s.readLocal()
	if err != nil {
		return Doc{}, SyncState{}, err
	}
	var localDoc Doc
	if lf.Data != "" {
		if localDoc, err = Open(key, lf.Data); err != nil {
			return Doc{}, SyncState{}, err
		}
	}
	st := SyncState{Cloud: s.Cloud != nil, Rev: lf.Rev}
	for attempt := 0; ; attempt++ {
		var rev int64
		var remote Doc
		var remoteData string
		online := false
		if s.Cloud != nil {
			r, data, gerr := s.Cloud.Get(ctx)
			switch {
			case gerr == nil:
				online, rev, remoteData = true, r, data
			case errors.Is(gerr, ErrCloudUnauthorized):
				return Doc{}, st, gerr
			default:
				st.Error = gerr.Error()
			}
		}
		if remoteData != "" {
			if remote, err = Open(key, remoteData); err != nil {
				return Doc{}, st, err
			}
		}
		if err := ctx.Err(); err != nil {
			return Doc{}, st, err
		}
		merged := MergeFor(remote, localDoc, s.now(), s.Keep)
		changed := false
		if fn != nil {
			if changed, err = fn(&merged); err != nil {
				return Doc{}, st, err
			}
		}
		sealed, err := Seal(key, merged)
		if err != nil {
			return Doc{}, st, err
		}
		next := localFile{Rev: lf.Rev, Data: sealed, Dirty: lf.Dirty || changed}
		if online {
			next.Rev = rev
			if remoteData == "" || next.Dirty || !sameDoc(merged, remote) {
				nrev, perr := s.Cloud.Put(ctx, rev, sealed)
				switch {
				case perr == nil:
					next.Rev, next.Dirty, st.Pushed = nrev, false, true
				case errors.Is(perr, ErrConflict) && attempt < 4:
					continue
				default:
					online, st.Error = false, perr.Error()
					next.Dirty = true
				}
			} else {
				next.Dirty = false
			}
		}
		err = withFileLock(s.LocalPath, func() error {
			fresh, err := s.readLocal()
			if err != nil {
				return err
			}
			if fresh.Data == "" || fresh.Data == lf.Data {
				return s.writeLocal(next)
			}
			// another writer stored a copy here since it was read (offline,
			// the cloud does not catch that): keep what it added
			fd, err := Open(key, fresh.Data)
			if err != nil {
				return err
			}
			before := merged
			merged = MergeFor(merged, fd, s.now(), s.Keep)
			if next.Data, err = Seal(key, merged); err != nil {
				return err
			}
			if !sameDoc(merged, before) {
				next.Dirty = true
			}
			if fresh.Rev > next.Rev {
				next.Rev = fresh.Rev
			}
			return s.writeLocal(next)
		})
		if err != nil {
			return Doc{}, st, err
		}
		st.Online, st.Rev, st.Dirty = online, next.Rev, next.Dirty
		if online {
			st.Error = ""
		}
		return merged, st, nil
	}
}

func sameDoc(a, b Doc) bool {
	a.Format, b.Format = docFormat, docFormat
	ja, _ := json.Marshal(a)
	jb, _ := json.Marshal(b)
	return bytes.Equal(ja, jb)
}

// Init makes this computer the first of a new pool: a fresh key, an empty
// pool, stored in the cloud. It refuses when this computer already holds a
// key or the cloud already holds a pool.
func (s *Store) Init(ctx context.Context) (SyncState, error) {
	if _, err := LoadKey(s.KeyPath); err == nil {
		return SyncState{}, errors.New("acctpool: this computer is already in a pool")
	} else if !errors.Is(err, ErrNoKey) {
		return SyncState{}, err
	}
	if s.Cloud != nil {
		rev, data, err := s.Cloud.Get(ctx)
		if err != nil {
			return SyncState{}, err
		}
		if rev > 0 && data != "" {
			return SyncState{}, ErrPoolExists
		}
	}
	k, err := NewKey()
	if err != nil {
		return SyncState{}, err
	}
	if err := SaveKey(s.KeyPath, k); err != nil {
		return SyncState{}, err
	}
	_ = os.Remove(s.LocalPath)
	_, st, err := s.Update(ctx, func(*Doc) (bool, error) { return true, nil })
	return st, err
}

// Join saves code's key after checking it opens the cloud's pool, then
// brings this computer level with it.
func (s *Store) Join(ctx context.Context, code string) (Doc, SyncState, error) {
	k, err := ParseKeyCode(code)
	if err != nil {
		return Doc{}, SyncState{}, err
	}
	if s.Cloud != nil {
		_, data, err := s.Cloud.Get(ctx)
		if err != nil {
			return Doc{}, SyncState{}, err
		}
		if data != "" {
			if _, err := Open(k, data); err != nil {
				return Doc{}, SyncState{}, err
			}
		}
	}
	if err := SaveKey(s.KeyPath, k); err != nil {
		return Doc{}, SyncState{}, err
	}
	if lf, err := s.readLocal(); err == nil && lf.Data != "" {
		if _, err := Open(k, lf.Data); err != nil {
			_ = os.Remove(s.LocalPath) // a copy of another pool
		}
	}
	return s.Load(ctx)
}

// Machine names this computer for AddedBy.
func Machine() string {
	h, err := os.Hostname()
	if err != nil {
		return ""
	}
	return strings.ToLower(h)
}
