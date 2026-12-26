package moltendb

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/cursor/hooks"
)

// Session is one session directory's list record.
type Session struct {
	ID        string
	Title     string
	Workspace string
	UpdatedAt int64 // unix ms: the last change, else the creation
	Updated   bool  // the record gave the last change; UpdatedAt is the creation otherwise
	Unread    *bool // nil: the record does not say
	Archived  bool
	Parent    bool // a subagent's session
	SideChat  bool
}

// ListOptions filter List.
type ListOptions struct {
	Limit     int
	Workspace string
	// Only, when non-nil, lists these ids and no others. Workspace and Limit
	// do not apply. Archived sessions, subagents and side chats stay out.
	Only []string
	// Hidden, when set, decides which sessions stay out of the list (the
	// daemon's own view of subagents and side chats); else meta.json does.
	// Archived sessions stay out either way.
	Hidden func(Session) bool
	// DaemonAt is a daemon list row's updatedAt, unix ms, for ids the
	// daemon listed. A session whose record has no last-change time uses
	// it before the newest-first cut, ahead of its creation time.
	DaemonAt map[string]int64
}

// Reader reads one daemon root. It is safe for concurrent use.
type Reader struct {
	root string
	l    Layout
	lim  limits
	log  *slog.Logger

	onOpen func(path string) // set by tests: every file this reader opens

	mu     sync.Mutex
	closed bool
	metas  map[string]metaEntry  // by session id, from the last scan
	heads  map[string]headEntry  // last rowid and listing unread by session id
	dbs    map[string]*sessionDB // open session databases
	pools  int                   // session databases open, cached or not; at most lim.open
	freed  chan struct{}         // closed when a place may have come free
	sweep  *time.Timer
}

type metaEntry struct {
	dir, meta os.FileInfo
	s         Session
}

type headEntry struct {
	store, wal os.FileInfo
	last       int64
	unread     *bool
}

var idPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

func validID(id string) bool { return idPattern.MatchString(id) }

var errNoRoot = errors.New("moltendb: daemon root missing or not a directory")

// New returns a reader of root laid out as l. Nothing is opened yet.
func New(root string, l Layout, log *slog.Logger) (*Reader, error) {
	if err := l.Validate(); err != nil {
		return nil, err
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if log == nil {
		log = slog.New(slog.NewJSONHandler(io.Discard, nil))
	}
	return &Reader{root: abs, l: l, lim: defaultLimits(), log: log,
		metas: map[string]metaEntry{}, heads: map[string]headEntry{}, dbs: map[string]*sessionDB{}}, nil
}

func (r *Reader) sessionsDir() string { return filepath.Join(r.root, "sessions") }

// Scan returns every readable session record, archived and child ones too.
// A session directory or meta.json that is a link, a meta.json over the size
// limit, of another schema or naming another session is left out.
func (r *Reader) Scan(ctx context.Context) ([]Session, error) {
	if !lstatDir(r.root) {
		return nil, errNoRoot
	}
	dir := r.sessionsDir()
	di, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil || !di.IsDir() {
		return nil, errNoRoot
	}
	f, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !os.SameFile(di, fi) {
		return nil, errNoRoot
	}
	r.mu.Lock()
	old := r.metas
	r.mu.Unlock()
	fresh := map[string]metaEntry{}
	var out []Session
	seen := 0
	for seen < r.lim.dirs {
		ents, err := f.ReadDir(256)
		for _, e := range ents {
			if !validID(e.Name()) || seen >= r.lim.dirs {
				continue
			}
			seen++
			if ent, ok := r.meta(dir, e.Name(), old); ok {
				fresh[e.Name()] = ent
				out = append(out, ent.s)
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	r.mu.Lock()
	r.metas = fresh
	r.mu.Unlock()
	return out, nil
}

// meta reads one session's meta.json, or reuses what the last scan read
// when neither the directory nor the file changed since.
func (r *Reader) meta(dir, id string, old map[string]metaEntry) (metaEntry, bool) {
	sdir := filepath.Join(dir, id)
	di, err := os.Lstat(sdir)
	if err != nil || !di.IsDir() {
		return metaEntry{}, false
	}
	path := filepath.Join(sdir, "meta.json")
	mi, ok := lstatFile(path, r.lim.metaFile)
	if !ok {
		return metaEntry{}, false
	}
	if e, ok := old[id]; ok && sameStat(e.dir, di) && sameStat(e.meta, mi) {
		return e, true
	}
	dirs, ok := lstatDirs(r.root, dir)
	if !ok {
		return metaEntry{}, false
	}
	dirs = append(dirs, dirStat{sdir, di})
	b, err := r.readFile(path, mi, r.lim.metaFile)
	if err != nil || !unchanged(dirs) {
		return metaEntry{}, false
	}
	s, ok := r.parseMeta(id, b)
	if !ok {
		return metaEntry{}, false
	}
	return metaEntry{dir: di, meta: mi, s: s}, true
}

func sameStat(a, b os.FileInfo) bool {
	return a.ModTime().Equal(b.ModTime()) && a.Size() == b.Size() && os.SameFile(a, b)
}

func (r *Reader) parseMeta(id string, b []byte) (Session, bool) {
	var m map[string]json.RawMessage
	if json.Unmarshal(b, &m) != nil {
		return Session{}, false
	}
	f := r.l.Meta
	var schema float64
	if json.Unmarshal(m[f.Schema], &schema) != nil || schema != float64(r.l.MetaSchema) {
		return Session{}, false
	}
	var sid string
	if json.Unmarshal(m[f.ID], &sid) != nil || sid != id {
		return Session{}, false
	}
	s := Session{ID: id}
	_ = json.Unmarshal(m[f.Title], &s.Title)
	s.Title = strings.TrimSpace(s.Title)
	var paths []string
	if json.Unmarshal(m[f.Workspaces], &paths) == nil && len(paths) > 0 {
		s.Workspace = hooks.NormalizeRoot(paths[0])
	}
	s.UpdatedAt = number(m[f.CreatedMs])
	if u := optional(m, f.UpdatedMs); u != nil {
		if ms := number(u); ms > 0 {
			s.UpdatedAt, s.Updated = ms, true
		}
	}
	if u := optional(m, f.Unread); u != nil {
		_ = json.Unmarshal(u, &s.Unread) // a bool; null or another type leaves it unknown
	}
	s.Archived = truthy(optional(m, f.Archived))
	s.Parent = truthy(optional(m, f.Parent))
	s.SideChat = truthy(optional(m, f.SideChat))
	return s, true
}

// optional is the value of an optional field: nil when the layout has no
// such field or the record does not carry it.
func optional(m map[string]json.RawMessage, name string) json.RawMessage {
	if name == "" {
		return nil
	}
	return m[name]
}

// number is a JSON number, or a decimal string (a 64-bit integer in proto3
// JSON); anything else, negative or past 2^53 is 0.
func number(raw json.RawMessage) int64 {
	var n float64
	if json.Unmarshal(raw, &n) == nil {
		if n < 0 || n > 1<<53 {
			return 0
		}
		return int64(n)
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		if v, err := strconv.ParseInt(s, 10, 64); err == nil && v >= 0 && v <= 1<<53 {
			return v
		}
	}
	return 0
}

// truthy: true, a non-zero number, a non-empty string, any object or a
// non-empty array.
func truthy(raw json.RawMessage) bool {
	var v any
	if len(raw) == 0 || json.Unmarshal(raw, &v) != nil {
		return false
	}
	switch x := v.(type) {
	case bool:
		return x
	case float64:
		return x != 0
	case string:
		return strings.TrimSpace(x) != ""
	case map[string]any:
		return true
	case []any:
		return len(x) > 0
	}
	return false
}

// List returns the sessions a conversation list shows, newest first:
// archived sessions, subagents and side chats are left out.
func (r *Reader) List(ctx context.Context, opt ListOptions) ([]db.Conversation, error) {
	ss, err := r.Scan(ctx)
	if err != nil {
		return nil, err
	}
	var only map[string]bool
	if opt.Only != nil {
		only = make(map[string]bool, len(opt.Only))
		for _, id := range opt.Only {
			only[id] = true
		}
	}
	var keep []Session
	for _, s := range ss {
		if s.Archived {
			continue
		}
		hidden := s.Parent || s.SideChat
		if opt.Hidden != nil {
			hidden = opt.Hidden(s)
		}
		if hidden {
			continue
		}
		if only != nil {
			if only[s.ID] {
				keep = append(keep, s)
			}
			continue
		}
		if !db.WorkspaceMatch(opt.Workspace, s.Workspace) {
			continue
		}
		keep = append(keep, s)
	}
	for i := range keep {
		if keep[i].Updated {
			continue
		}
		if at := opt.DaemonAt[keep[i].ID]; at > 0 {
			keep[i].UpdatedAt = at
		}
	}
	slices.SortFunc(keep, func(a, b Session) int {
		if c := cmp.Compare(b.UpdatedAt, a.UpdatedAt); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	if only == nil {
		if limit := clamp(opt.Limit); len(keep) > limit {
			keep = keep[:limit]
		}
	}
	out := make([]db.Conversation, 0, len(keep))
	for _, s := range keep {
		title := s.Title
		if title == "" {
			title = r.sessionListTitle(ctx, s.ID)
		}
		if title == "" {
			title = "Untitled"
		}
		h := r.head(ctx, s.ID)
		unread := s.Unread
		if unread == nil {
			// Cursor drops isUnread from meta.json once the session is read;
			// the sidebar listing in the store still says false
			unread = h.unread
		}
		out = append(out, db.Conversation{ID: s.ID, Title: title, Workspace: s.Workspace, UpdatedAt: s.UpdatedAt,
			Unread: unread, LastRowID: h.last})
	}
	return out, nil
}

// LastRowID is the session's head: past every line of its last turn,
// including a turn the index does not have yet. 0 when it cannot be read.
func (r *Reader) LastRowID(ctx context.Context, id string) int64 {
	if r == nil || !validID(id) || ctx.Err() != nil {
		return 0
	}
	return r.head(ctx, id).last
}

// head is the session's last rowid as its manifest gives it (the head of
// the turn list, times 1024; 0 when it cannot be read) and the unread flag
// of its sidebar listing (nil when it has none). It is cached until
// session.sqlite or its WAL changes.
func (r *Reader) head(ctx context.Context, id string) headEntry {
	store := filepath.Join(r.sessionsDir(), id, "session.sqlite")
	fi, ok := lstatFile(store, r.lim.dbFile)
	if !ok {
		return headEntry{}
	}
	wal, _ := os.Lstat(store + "-wal")
	r.mu.Lock()
	e, hit := r.heads[id]
	r.mu.Unlock()
	if hit && sameStat(e.store, fi) && (e.wal == nil) == (wal == nil) && (wal == nil || sameStat(e.wal, wal)) {
		return e
	}
	e = headEntry{store: fi, wal: wal}
	if s, err := r.acquire(ctx, id); err == nil {
		e.last = s.readHead(ctx)
		e.unread = s.listingUnread(ctx)
		r.release(s)
	}
	r.mu.Lock()
	r.heads[id] = e
	if len(r.heads) > r.lim.dirs {
		clear(r.heads)
	}
	r.mu.Unlock()
	return e
}

func (s *sessionDB) readHead(ctx context.Context) int64 {
	doc, found, err := s.manifest(ctx)
	if err != nil || !found {
		return 0
	}
	count, ok := lookup(doc, s.r.l.ManifestTurns)
	if !ok {
		return 0
	}
	n := number(count)
	if n > 1<<40 {
		return 0
	}
	// a turn the root block names and the index does not have yet sits at
	// the next sequence, so the head is past that turn too
	if s.unindexedTurnID(ctx) != nil {
		n++
	}
	// the count is the next sequence: its first rowid is past every line
	// of the last turn
	return n * rowsPerTurn
}

var errManifest = errors.New("not a manifest of this layout")

// manifest reads the session's manifest: found is false when it has none,
// err set when it is not a JSON object of the layout's manifest version.
func (s *sessionDB) manifest(ctx context.Context) (doc map[string]any, found bool, err error) {
	l := &s.r.l
	v, size, found, err := s.value(ctx, l.RecordTable, l.ManifestKey, s.r.lim.value)
	if err != nil || !found {
		return nil, false, err
	}
	if size > s.r.lim.value || json.Unmarshal(v, &doc) != nil || doc == nil {
		return nil, true, errManifest
	}
	if ver, ok := lookup(doc, l.ManifestVersionPath); !ok || number(ver) != int64(l.ManifestVersion) || !isNumber(ver) {
		return nil, true, errManifest
	}
	return doc, true, nil
}

// lookup is the JSON value at path in doc.
func lookup(doc map[string]any, path []string) (json.RawMessage, bool) {
	var v any = doc
	for _, k := range path {
		m, ok := v.(map[string]any)
		if !ok {
			return nil, false
		}
		if v, ok = m[k]; !ok {
			return nil, false
		}
	}
	raw, err := json.Marshal(v)
	return raw, err == nil
}

func isNumber(raw json.RawMessage) bool {
	var n float64
	return json.Unmarshal(raw, &n) == nil
}

func clamp(limit int) int {
	if limit <= 0 {
		return db.DefaultLimit
	}
	return min(limit, db.MaxLimit)
}
