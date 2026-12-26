package kiro

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/protocol"
)

const (
	maxIndex     = 32 << 20 // a workspace's index.json
	messageCache = 16       // parsed messages.jsonl kept between reads
	maxTitle     = 200
)

// Session is one conversation of Kiro's session store.
type Session struct {
	ID        string
	Title     string
	Workspace string // the folder it works in
	Status    string // as Kiro last saved it: idle, completed, failed, waiting_on_user, in_progress
	UpdatedAt int64  // unix ms
	dir       string // <sessions>/<workspace hash>/<id>
}

type indexEntry struct {
	ID             string   `json:"id"`
	Title          string   `json:"title"`
	Status         string   `json:"status"`
	WorkspacePaths []string `json:"workspacePaths"`
	RootPaths      []string `json:"rootPaths"`
	CreatedAt      string   `json:"createdAt"`
	LastModifiedAt string   `json:"lastModifiedAt"`
	ParentID       string   `json:"parentSessionId"`
	Meta           struct {
		Kiro struct {
			Workflow      json.RawMessage `json:"workflow"`
			ServerSession struct {
				Owner string `json:"ownerSessionId"`
			} `json:"serverSession"`
		} `json:"kiro"`
	} `json:"_meta"`
}

// own: a conversation a person started, not a workflow step or a session
// another one runs.
func (e indexEntry) own() bool {
	return e.ParentID == "" && e.Meta.Kiro.ServerSession.Owner == "" && (len(e.Meta.Kiro.Workflow) == 0 || string(e.Meta.Kiro.Workflow) == "null")
}

type indexCache struct {
	mod      time.Time
	size     int64
	sessions []Session
}

// Reader reads Kiro's session store; it never writes to it.
type Reader struct {
	root string

	mu    sync.Mutex
	index map[string]*indexCache // by workspace hash folder
	files map[string]*messages   // by session id
	order []string               // least recently used first
}

func NewReader(p Paths) *Reader {
	return &Reader{root: p.SessionsDir(), index: map[string]*indexCache{}, files: map[string]*messages{}}
}

// hashDir is the form of a workspace folder in the session store.
var hashDir = regexp.MustCompile(`^[0-9a-f]{8,64}$`)

// all lists every own conversation, most recently updated first.
func (r *Reader) all() ([]Session, error) {
	dirs, err := os.ReadDir(r.root)
	if err != nil {
		return nil, fmt.Errorf("kiro: sessions: %w", err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []Session
	seen := map[string]bool{}
	for _, d := range dirs {
		if !d.IsDir() || !hashDir.MatchString(d.Name()) { // DirEntry.IsDir is false for a symlink
			continue
		}
		seen[d.Name()] = true
		out = append(out, r.workspace(d.Name())...)
	}
	for h := range r.index {
		if !seen[h] {
			delete(r.index, h)
		}
	}
	slices.SortStableFunc(out, func(a, b Session) int {
		switch {
		case a.UpdatedAt > b.UpdatedAt:
			return -1
		case a.UpdatedAt < b.UpdatedAt:
			return 1
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out, nil
}

// workspace reads one workspace's index, again only when it changed; r.mu held.
func (r *Reader) workspace(hash string) []Session {
	dir := filepath.Join(r.root, hash, ".index")
	if di, err := os.Lstat(dir); err != nil || !di.IsDir() {
		delete(r.index, hash)
		return nil
	}
	fh, fi, err := openRegular(filepath.Join(dir, "index.json"))
	if err != nil || fi.Size() > maxIndex {
		if fh != nil {
			fh.Close()
		}
		delete(r.index, hash)
		return nil
	}
	if c := r.index[hash]; c != nil && c.mod.Equal(fi.ModTime()) && c.size == fi.Size() {
		fh.Close()
		return c.sessions
	}
	raw, err := io.ReadAll(io.LimitReader(fh, maxIndex))
	fh.Close()
	if err != nil {
		return nil
	}
	var idx struct {
		Entries []indexEntry `json:"entries"`
	}
	if json.Unmarshal(raw, &idx) != nil {
		return nil
	}
	c := &indexCache{mod: fi.ModTime(), size: fi.Size()}
	for _, e := range idx.Entries {
		if !ValidID(e.ID) || !e.own() {
			continue
		}
		s := Session{ID: e.ID, Status: e.Status, dir: filepath.Join(r.root, hash, e.ID)}
		s.Title, _ = clip(oneLine(e.Title), maxTitle)
		if len(e.WorkspacePaths) > 0 {
			s.Workspace = e.WorkspacePaths[0]
		} else if len(e.RootPaths) > 0 {
			s.Workspace = e.RootPaths[0]
		}
		s.UpdatedAt = millis(e.LastModifiedAt)
		if s.UpdatedAt == 0 {
			s.UpdatedAt = millis(e.CreatedAt)
		}
		c.sessions = append(c.sessions, s)
	}
	r.index[hash] = c
	return c.sessions
}

// openRegular opens path only when it is a regular file, not through a
// symlink, and still the file that was checked once open.
func openRegular(path string) (*os.File, os.FileInfo, error) {
	li, err := os.Lstat(path)
	if err != nil {
		return nil, nil, err
	}
	if !li.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("kiro: %s is not a regular file", filepath.Base(path))
	}
	fh, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	fi, err := fh.Stat()
	if err != nil || !os.SameFile(li, fi) {
		fh.Close()
		return nil, nil, fmt.Errorf("kiro: %s changed while opening", filepath.Base(path))
	}
	return fh, fi, nil
}

func millis(s string) int64 {
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UnixMilli()
	}
	return 0
}

// Sessions lists own conversations, most recently updated first; a
// non-empty workspace keeps those working in that folder.
func (r *Reader) Sessions(limit int, workspace string) ([]Session, error) {
	if limit <= 0 {
		limit = db.DefaultLimit
	}
	limit = min(limit, db.MaxLimit)
	all, err := r.all()
	if err != nil {
		return nil, err
	}
	out := []Session{}
	for _, s := range all {
		if workspace != "" && !SameFolder(s.Workspace, workspace) {
			continue
		}
		out = append(out, s)
		if len(out) == limit {
			break
		}
	}
	return out, nil
}

// Session looks up one own conversation.
func (r *Reader) Session(id string) (Session, error) {
	if !ValidID(id) {
		return Session{}, ErrBadID
	}
	all, err := r.all()
	if err != nil {
		return Session{}, err
	}
	for _, s := range all {
		if s.ID == id {
			return s, nil
		}
	}
	return Session{}, ErrNotFound
}

// Read returns one window of a conversation's messages, paged like
// Cursor's: rowids are messages.jsonl line numbers, bubbles oldest first.
func (r *Reader) Read(id string, opt db.ReadOptions) (db.Page, error) {
	s, err := r.Session(id)
	if err != nil {
		return db.Page{}, err
	}
	m, err := r.messages(s)
	if err != nil {
		return db.Page{}, err
	}
	defer m.mu.Unlock()
	return window(m.bubbles, opt), nil
}

// TurnOpen: the conversation's last turn record is a turn_start, so a turn
// started and has not ended (it may be waiting on an approval).
func (r *Reader) TurnOpen(id string) (bool, error) {
	s, err := r.Session(id)
	if err != nil {
		return false, err
	}
	m, err := r.messages(s)
	if err != nil {
		return false, err
	}
	defer m.mu.Unlock()
	return m.turnOpen, nil
}

// Activity is what the agent of conversation id does now, from the end of
// its messages: the newest tool call without a tool_result is the tool that
// runs, else it works. Ask it only of a conversation a window reports
// working.
func (r *Reader) Activity(id string) (protocol.Activity, error) {
	s, err := r.Session(id)
	if err != nil {
		return protocol.Activity{}, err
	}
	m, err := r.messages(s)
	if err != nil {
		return protocol.Activity{}, err
	}
	defer m.mu.Unlock()
	if k := len(m.open); k > 0 {
		c := m.open[k-1]
		return protocol.Activity{Kind: protocol.ActivityTool, Name: c.name, Summary: c.summary}, nil
	}
	return protocol.Activity{Kind: protocol.ActivityWorking}, nil
}

// LastTurn reports how conversation id's last finished turn ended, and
// whether a turn is open after it.
func (r *Reader) LastTurn(id string) (LastTurn, bool, error) {
	s, err := r.Session(id)
	if err != nil {
		return LastTurn{}, false, err
	}
	m, err := r.messages(s)
	if err != nil {
		return LastTurn{}, false, err
	}
	defer m.mu.Unlock()
	return m.lastTurn, m.turnOpen, nil
}

// Retryable: a turn that failed on the network or on a busy model, which a
// plain 继续 should get going again; quotas, billing, models that are not
// available and anything else are not.
func (e TurnError) Retryable() bool {
	switch e.Type {
	case "ConnectionResetError", "ClientNetworkError", "NetworkError", "TimeoutError", "ModelThrottleError", "ThrottlingError", "ServiceUnavailableError":
		return true
	case "InvalidModelError", "QuotaExceededError", "UsageLimitError", "AccessDeniedError", "AuthError", "ValidationError", "ImageValidationError":
		return false
	}
	if retryableType.MatchString(e.Type) {
		return true
	}
	return retryableText.MatchString(e.Message) && !fatalText.MatchString(e.Message)
}

var (
	// Chromium's net errors: ERR_SSL_BAD_DECRYPT, ERR_CONNECTION_RESET, ...
	retryableType = regexp.MustCompile(`^ERR_(SSL|CONNECTION|NETWORK|TIMED_OUT|INTERNET|NAME_NOT_RESOLVED|PROXY|SOCKET|ADDRESS_UNREACHABLE|EMPTY_RESPONSE|HTTP2)`)
	retryableText = regexp.MustCompile(`(?i)socket|\btls\b|\bssl\b|bad_decrypt|econnreset|etimedout|econnrefused|enotfound|eai_again|epipe|enetunreach|ehostunreach|fetch failed|proxy|network|connection (was )?(interrupted|reset|closed|refused)|timed? ?out|超时|网络|high traffic`)
	fatalText     = regexp.MustCompile(`(?i)quota|usage limit|limit (reached|exceeded)|reached [a-z ]*limit|billing|payment|credits?|subscription|not available|invalid|unauthori[sz]ed|forbidden|sign ?in|log ?in|额度|余额`)
)

// messages returns s's parsed messages, brought up to date, with its lock held.
func (r *Reader) messages(s Session) (*messages, error) {
	if fi, err := os.Lstat(s.dir); err != nil || !fi.IsDir() {
		return nil, fmt.Errorf("kiro: %s: no session folder", s.ID)
	}
	path := filepath.Join(s.dir, "messages.jsonl")
	if fi, err := os.Lstat(path); err != nil || !fi.Mode().IsRegular() {
		if os.IsNotExist(err) { // created, nothing said yet
			m := &messages{}
			m.mu.Lock()
			return m, nil
		}
		return nil, fmt.Errorf("kiro: %s: messages are not a regular file", s.ID)
	}
	r.mu.Lock()
	m := r.files[s.ID]
	if m == nil {
		m = &messages{path: path}
		r.files[s.ID] = m
	}
	r.touch(s.ID)
	r.mu.Unlock()
	m.mu.Lock()
	if err := m.update(); err != nil {
		m.mu.Unlock()
		return nil, err
	}
	return m, nil
}

// touch marks id most recently used and evicts beyond messageCache; r.mu held.
func (r *Reader) touch(id string) {
	if i := slices.Index(r.order, id); i >= 0 {
		r.order = slices.Delete(r.order, i, i+1)
	}
	r.order = append(r.order, id)
	for len(r.order) > messageCache {
		delete(r.files, r.order[0])
		r.order = r.order[1:]
	}
}

// SameFolder reports whether a and b name one folder: compared as files
// when both exist, else by their cleaned paths (case-blind on Windows).
func SameFolder(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	fa, ea := os.Stat(a)
	fb, eb := os.Stat(b)
	if ea == nil && eb == nil {
		return os.SameFile(fa, fb)
	}
	ca, cb := filepath.Clean(a), filepath.Clean(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}
