// Package db reads Cursor's state.vscdb strictly read-only (mode=ro, never
// immutable=1, which breaks on a live WAL database). Every query is one short
// statement bounded by a context timeout so Cursor's WAL checkpoints are not
// held back, and bubbles are read by rowid (see rows.go) instead of whole
// conversations.
//
// Only user messages, assistant replies and a one-line tool summary leave
// the history API, plus the answered ask_question record on a finished tool
// row; thinking blocks, tool results and encryption keys are never decoded
// into history results. ReadAuth separately serves the local-only login
// synchronizer, with no logging or serialization of credentials.
package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Miks221/tether-public/internal/cursor/hooks"
	"github.com/Miks221/tether-public/internal/protocol"

	_ "modernc.org/sqlite" // pure-Go driver, registered as "sqlite"
)

const (
	MaxBubbleText = 64 << 10
	DefaultLimit  = 50
	MaxLimit      = 500
	queryTimeout  = 5 * time.Second
	idleConn      = 5 * time.Second
	// hotFor is how long a conversation whose rows were written stays re-read
	// on every refresh: Cursor updates a composer record in place (same
	// rowid), so the end of a turn shows only in a re-read.
	hotFor = 10 * time.Minute
)

// Limits of the load of every composer record (variables so tests can
// shorten them). It reads each record whole, a few hundred megabytes on a
// database in long use: seconds from the page cache, minutes from a cold
// disk. Each statement of it is short; the timeout bounds all of them.
var (
	fullLoadTimeout = 5 * time.Minute
	// fullReloadEvery is how often every record is read again: it drops a
	// composer deleted while the count stayed level and picks up a record
	// changed in place that no written row pointed at.
	fullReloadEvery = 30 * time.Minute
	reloadRetry     = 5 * time.Minute // wait after a reload that failed
)

// Limits of the last-bubble lookups of List (variables so tests can shorten
// them). A conversation the row index does not know yet is looked up through
// the key index, which on a long conversation or a cold page cache can take
// seconds; a List call waits lookupTimeout for one lookup and lookupBudget
// for all of them, then falls back instead of failing the list. The budget
// keeps a List call well inside the 60 s the node gives a remote request.
var (
	lookupTimeout = queryTimeout
	lookupBudget  = 15 * time.Second
)

// Mapping is the key layout of one Cursor version.
type Mapping struct {
	AuthAccessTokenKey  string
	AuthRefreshTokenKey string
	AuthEmailKey        string
	Version             string
	ComposerPrefix      string // composerData:<conversation>
	BubblePrefix        string // bubbleId:<conversation>:<bubble>
}

// V3_23_12 is the layout verified on Cursor 3.23.12.
var V3_23_12 = Mapping{Version: "3.23.12", ComposerPrefix: "composerData:", BubblePrefix: "bubbleId:"}

// V3_32_24 is Cursor 3.32.24's layout: the same keys as 3.23.12's.
var V3_32_24 = Mapping{Version: "3.32.24", ComposerPrefix: "composerData:", BubblePrefix: "bubbleId:"}

// V3_32_25 is Cursor 3.32.25's layout: unchanged from 3.32.24.
var V3_32_25 = Mapping{Version: "3.32.25", ComposerPrefix: "composerData:", BubblePrefix: "bubbleId:"}

var mappings = map[string]Mapping{V3_23_12.Version: V3_23_12, V3_32_24.Version: V3_32_24, V3_32_25.Version: V3_32_25}

// MappingFor returns the layout for a Cursor version.
func MappingFor(version string) (Mapping, bool) {
	m, ok := mappings[version]
	return m, ok
}

// DefaultPath is where Cursor keeps the global state database.
func DefaultPath() string {
	home, _ := os.UserHomeDir()
	switch runtime.GOOS {
	case "windows":
		base := os.Getenv("APPDATA")
		if base == "" {
			base = filepath.Join(home, "AppData", "Roaming")
		}
		return filepath.Join(base, "Cursor", "User", "globalStorage", "state.vscdb")
	case "darwin":
		return filepath.Join(home, "Library", "Application Support", "Cursor", "User", "globalStorage", "state.vscdb")
	default:
		return filepath.Join(home, ".config", "Cursor", "User", "globalStorage", "state.vscdb")
	}
}

// FileURI is the sqlite file: URI for path (absolute, slashes, query-safe).
func FileURI(path string) string { return fileURI(path) }

// DSN is the read-only connection string for path.
func DSN(path string) string {
	return fileURI(path) + "?mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(3000)"
}

// WriteDSN is the read-write connection string the account switch uses for
// its one short write while Cursor is not running.
func WriteDSN(path string) string {
	return fileURI(path) + "?_pragma=busy_timeout(5000)"
}

// fileURI turns an OS path into an SQLite file: URI with the path escaped.
func fileURI(path string) string {
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	p := filepath.ToSlash(path)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p // C:/x -> /C:/x
	}
	var b strings.Builder
	for i := 0; i < len(p); i++ {
		c := p[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("-._~/:", c) >= 0 {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return "file://" + b.String()
}

// Reader is safe for concurrent use.
type Reader struct {
	db  *sql.DB
	m   Mapping
	log *slog.Logger

	// lookupHook, set by tests, runs before each seed of the row index (the
	// one statement that walks a conversation's keys) with the seed's
	// context; an error it returns stands in for the statement's.
	lookupHook func(ctx context.Context, conv string) error
	// refreshHook, set by tests, runs once a refresh has read the table and
	// before it keeps what it read, with the refresh's context; an error it
	// returns stands in for the refresh's.
	refreshHook func(ctx context.Context) error
	// reloadHook, set by tests, runs once a reload has read every record
	// and before it keeps them.
	reloadHook func()

	// life is the context refreshes and seeds run under, detached from
	// their callers; Close cancels it and waits for their goroutines.
	life      context.Context
	stop      context.CancelFunc
	refreshes sync.WaitGroup

	walkSem chan struct{} // one walk of the written rows at a time
	// slow bounds the statements that walk a conversation's whole key range
	// (seeds, reads the row index cannot answer), so that they never hold
	// every connection of the pool.
	slow chan struct{}

	mu          sync.Mutex
	closed      bool
	running     *refreshCall // the refresh in progress
	queued      *refreshCall // the next one, shared by every caller since running started
	composers   map[string]Conversation
	headerTable bool                 // Cursor's composerHeaders table is present
	headerByID  map[string]headerRow // that table's sidebar flags, reread every refresh
	maxRowID    int64                // highest composer rowid loaded
	rawCount    int                  // composer keys present at the last refresh
	loadedAt    time.Time            // last full load
	seq         int64                // counts the refreshes kept; a composer carries the one that read it
	followed    bool                 // Follow is being called: it does the periodic full load
	reloadTried time.Time            // when Follow last started one
	hot         map[string]time.Time // conversations written lately, re-read on every refresh

	// the row index (rows.go)
	walkReady   bool
	walkLast    int64                // highest rowid the walk has read
	tail        []tailRow            // the last rows it read, oldest first
	base        int64                // every row above it was walked since the index was last dropped
	gen         int                  // counts the drops of the index
	clock       int64                // counts the times a conversation's rows were asked for
	convs       map[string]*convRows // bubble rowids by conversation
	pending     map[string]bool      // conversations written since a refresh last took them
	pendingFull bool                 // the index was dropped since: that refresh loads every composer
	reseed      bool                 // and Follow seeds the listed conversations again
}

// Open checks that path exists and opens a read-only pool on it. log gets
// the warnings of List (nil discards them).
func Open(path string, m Mapping, log *slog.Logger) (*Reader, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("cursor db: %w", err)
	}
	pool, err := sql.Open("sqlite", DSN(path))
	if err != nil {
		return nil, fmt.Errorf("cursor db: open: %w", err)
	}
	pool.SetMaxOpenConns(4)
	pool.SetMaxIdleConns(2)
	// An idle connection holds state.vscdb and its -wal and -shm open, which
	// keeps a cleanup from checkpointing or replacing the file: it goes soon.
	pool.SetConnMaxIdleTime(idleConn)
	if log == nil {
		log = slog.New(slog.NewJSONHandler(io.Discard, nil))
	}
	life, stop := context.WithCancel(context.Background())
	return &Reader{db: pool, m: m, log: log, life: life, stop: stop,
		walkSem: make(chan struct{}, 1), slow: make(chan struct{}, 2),
		composers: map[string]Conversation{}, hot: map[string]time.Time{},
		convs: map[string]*convRows{}, pending: map[string]bool{}}, nil
}

// Close stops a refresh or a seed still running, which may have outlived the
// callers that asked for it (those still waiting get its error), and closes
// the pool. Refreshes asked for afterwards fail.
func (r *Reader) Close() error {
	r.mu.Lock()
	r.closed = true
	r.mu.Unlock()
	r.stop()
	r.refreshes.Wait()
	return r.db.Close()
}

var errClosed = errors.New("cursor db: reader closed")

// Check verifies the database has the layout this mapping expects.
func (r *Reader) Check(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	var updated sql.NullInt64
	err := r.db.QueryRowContext(ctx, `SELECT json_extract(value, '$.lastUpdatedAt') FROM cursorDiskKV WHERE key >= ? AND key < ? LIMIT 1`,
		r.m.ComposerPrefix, upper(r.m.ComposerPrefix)).Scan(&updated)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("cursor db: no %s records", strings.TrimSuffix(r.m.ComposerPrefix, ":"))
	}
	if err != nil {
		return fmt.Errorf("cursor db: layout check: %w", err)
	}
	if !updated.Valid {
		return errors.New("cursor db: composer records lack lastUpdatedAt")
	}
	return nil
}

// Conversation is one row of conversations.list.
type Conversation struct {
	Parent     *RelatedItem `json:"parent,omitempty"`
	ID         string       `json:"id"`
	Title      string       `json:"title"`
	Workspace  string       `json:"workspace"`
	UpdatedAt  int64        `json:"updated_at"` // unix ms
	Status     string       `json:"status"`     // Cursor's composer status: none | completed | aborted
	Generating bool         `json:"generating"`
	Asking     bool         `json:"asking"`            // set by the node: an agent waits on a question or an approval
	Offline    bool         `json:"offline,omitempty"` // set by a host when this row is from a cold index because the app is down
	// Unread is set by the node while a Cursor window says what its sidebar
	// shows: whether the row has Cursor's blue dot.
	Unread    *bool `json:"unread,omitempty"`
	LastRowID int64 `json:"last_rowid"`
	// Activity is set by the node on a row that works: what it does now.
	Activity *protocol.Activity `json:"activity,omitempty"`
	// Source is set by the node for a Cursor version with a Molten window:
	// which library the row is read from, molten or glass.
	Source string `json:"source,omitempty"`
	// RunningTurnID is set by the node on a Molten row whose turn has not
	// ended: the turn a stop names.
	RunningTurnID string `json:"running_turn_id,omitempty"`
	draft         bool
	headers       int
	rowID         int64
	seen          int64 // Reader.seq of the load that read the record
	// Sidebar fields read off the composer record. Cursor's own list uses the
	// composerHeaders table when it has one; these apply when that row is absent.
	parent       string
	bestOfN      bool
	blobArchived bool
}

// headerRow is one composerHeaders row: the flags Cursor's own sidebar uses.
type headerRow struct {
	subagent bool
	archived bool
}

// ListOptions filter conversations.list.
type ListOptions struct {
	Limit     int
	Workspace string
	// Only, when non-nil, lists these ids and no others. Workspace and Limit
	// do not apply. Drafts, subagents and archived composers stay out.
	Only []string
	// BeforeID, with BeforeAt, is the last row of the previous page. Empty
	// BeforeID starts at the newest. The next page is older in newest-first
	// order: a smaller UpdatedAt, or the same time and a greater id.
	BeforeID string
	BeforeAt int64
	// NoRefresh skips refresh. Use only for another page of the same list
	// call after a refresh on the first page, so a row that changes between
	// pages cannot appear twice.
	NoRefresh bool
}

// List returns conversations newest first. Drafts and composers without any
// message are left out, and so are subagents another agent started and
// composers the client has archived. The composer index is refreshed
// incrementally (see refresh). A failed refresh fails the list. A failed or
// timed-out last-bubble lookup does not: that conversation gets 0, and one
// warning per call counts such conversations.
func (r *Reader) List(ctx context.Context, opt ListOptions) ([]Conversation, error) {
	if !opt.NoRefresh {
		if err := r.refresh(ctx); err != nil {
			return nil, err
		}
	}
	var only map[string]bool
	if opt.Only != nil {
		only = make(map[string]bool, len(opt.Only))
		for _, id := range opt.Only {
			only[id] = true
		}
	}
	r.mu.Lock()
	out := make([]Conversation, 0, len(r.composers))
	for _, c := range r.composers {
		if !r.shown(c) {
			continue
		}
		if only != nil {
			if only[c.ID] {
				out = append(out, c)
			}
			continue
		}
		if !WorkspaceMatch(opt.Workspace, c.Workspace) {
			continue
		}
		out = append(out, c)
	}
	r.mu.Unlock()
	sortNewestFirst(out)
	if only == nil {
		if opt.BeforeID != "" {
			out = pageAfter(out, opt.BeforeAt, opt.BeforeID)
		}
		limit := clamp(opt.Limit)
		if len(out) > limit {
			out = out[:limit]
		}
	}
	budget, cancel := context.WithTimeout(ctx, lookupBudget)
	defer cancel()
	failed := 0
	var first error
	for i := range out {
		last, err := r.lastBubbleRowID(budget, out[i].ID)
		if err != nil {
			failed++
			if first == nil {
				first = err
			}
		}
		out[i].LastRowID = last
	}
	if failed > 0 {
		// counts only: ids and titles stay out of the log
		r.log.Warn("history list: last_rowid lookups failed", "failed", failed, "listed", len(out), "err", first.Error())
	}
	return out, nil
}

// pageAfter drops rows that are not strictly older than (at, id) in
// newest-first order. list is already sorted that way.
func pageAfter(list []Conversation, at int64, id string) []Conversation {
	i := 0
	for i < len(list) {
		c := list[i]
		older := c.UpdatedAt < at || (c.UpdatedAt == at && c.ID > id)
		if older {
			break
		}
		i++
	}
	return list[i:]
}

func sortNewestFirst(list []Conversation) {
	sort.Slice(list, func(i, j int) bool {
		if list[i].UpdatedAt != list[j].UpdatedAt {
			return list[i].UpdatedAt > list[j].UpdatedAt
		}
		return list[i].ID < list[j].ID
	})
}

// Warm loads the composer index and the rows of the conversations a list
// shows; the node calls it in the background at start so the first
// conversations.list and the first reads do not pay for the cold load.
func (r *Reader) Warm(ctx context.Context) error {
	if err := r.refresh(ctx); err != nil {
		return err
	}
	r.seedListed(ctx)
	return nil
}

// refresh brings the composer index up to date. The first load parses every
// composer record (the slow part on a large database, bounded by
// fullLoadTimeout). Afterwards it reads composer rows with a rowid above the
// last one seen (new conversations, and records Cursor replaced), plus the
// composers of every row written since the last refresh (see follow) and of
// the conversations written in the last hotFor or still generating: Cursor
// updates a composer record in place, so a rowid alone misses a turn that
// started or ended. A count below the last one (deletions) has the composers
// that are gone dropped by key. A walk that dropped the row index forces a
// full reload. The periodic full reload is Follow's, off this queue, so that
// no list waits for it; a reader nobody follows does it here.
//
// Refreshes run one at a time on a goroutine of their own, under the
// reader's context rather than a caller's: a caller that gives up (a page
// that went away, a CLI that timed out) stops waiting, but the refresh goes
// on, bounded by its own timeouts, so a cold full load is not thrown away
// and started over by the next request; one that gave up before it called
// starts nothing. A caller never gets a refresh that started before it
// called: one arriving while a refresh runs waits for the next, which every
// caller arriving meanwhile shares.
func (r *Reader) refresh(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("cursor db: refresh: %w", err)
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return errClosed
	}
	call := r.queued
	if call == nil {
		call = &refreshCall{done: make(chan struct{})}
		if r.running == nil {
			r.running = call
			r.refreshes.Add(1)
			go r.runRefreshes(call)
		} else {
			r.queued = call
		}
	}
	call.joined++
	r.mu.Unlock()
	select {
	case <-call.done:
		return call.err
	case <-ctx.Done():
		return fmt.Errorf("cursor db: refresh: %w", ctx.Err())
	}
}

type refreshCall struct {
	done   chan struct{} // closed once err is set
	err    error
	joined int // callers that waited on it (tests read it)
}

// runRefreshes runs call, then the refresh queued while it ran, until none is.
func (r *Reader) runRefreshes(call *refreshCall) {
	defer r.refreshes.Done()
	for call != nil {
		call.err = r.refreshOnce(r.life)
		close(call.done)
		r.mu.Lock()
		call, r.queued = r.queued, nil
		r.running = call
		r.mu.Unlock()
	}
}

func (r *Reader) refreshOnce(ctx context.Context) error {
	count, err := r.composerCount(ctx)
	if err != nil {
		return err
	}
	if err := r.follow(ctx); err != nil {
		return err
	}
	touched, dropped := r.takeTouched()
	kept := false
	defer func() {
		if !kept {
			r.putBack(touched, dropped) // the next refresh re-reads them
		}
	}()
	now := time.Now()
	r.mu.Lock()
	full := dropped || r.loadedAt.IsZero() || !r.followed && now.Sub(r.loadedAt) > fullReloadEvery
	fewer := !full && count < r.rawCount
	after := r.maxRowID
	hot := map[string]bool{}
	for id, at := range r.hot {
		if now.Sub(at) < hotFor {
			hot[id] = true
		} else {
			delete(r.hot, id)
		}
	}
	for id, c := range r.composers {
		if c.Generating {
			hot[id] = true
		}
	}
	r.mu.Unlock()
	if full {
		after = 0
	}
	var present map[string]bool
	if fewer {
		if present, err = r.composerIDs(ctx); err != nil {
			return err
		}
	}
	fresh, maxRow, err := r.loadComposers(ctx, after, fullLoadTimeout)
	if err != nil {
		return err
	}
	if !full {
		var again []string
		for id := range touched {
			hot[id] = true
		}
		for id := range hot {
			if _, ok := fresh[id]; !ok {
				again = append(again, id)
			}
		}
		if err := r.loadByID(ctx, again, fresh); err != nil {
			return err
		}
	}
	if r.refreshHook != nil {
		if err := r.refreshHook(ctx); err != nil {
			return err
		}
	}
	headers, headerTable, err := r.loadHeaders(ctx)
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seq++
	for id, c := range fresh {
		c.seen = r.seq
		fresh[id] = c
	}
	if full {
		r.composers, r.loadedAt = fresh, now
	} else {
		for id, c := range fresh {
			r.composers[id] = c
		}
		if present != nil {
			for id := range r.composers {
				if _, ok := fresh[id]; !ok && !present[id] {
					delete(r.composers, id)
				}
			}
		}
	}
	for id := range touched {
		r.hot[id] = now
	}
	if maxRow > r.maxRowID || full {
		r.maxRowID = maxRow
	}
	r.rawCount = count
	r.headerTable, r.headerByID = headerTable, headers
	kept = true
	return nil
}

// reload reads every composer record again without holding up the refreshes:
// they go on, incrementally, while it runs. What a refresh read meanwhile is
// newer than what the reload read and is kept.
func (r *Reader) reload(ctx context.Context) error {
	started := time.Now()
	r.mu.Lock()
	seq := r.seq
	r.reloadTried = started
	r.mu.Unlock()
	fresh, maxRow, err := r.loadComposers(ctx, 0, fullLoadTimeout)
	if err != nil {
		return err
	}
	if r.reloadHook != nil {
		r.reloadHook()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.loadedAt.After(started) {
		return nil // a refresh loaded everything meanwhile
	}
	for id, c := range fresh {
		c.seen = seq
		fresh[id] = c
	}
	for id, c := range r.composers {
		if c.seen > seq {
			fresh[id] = c
		}
	}
	r.composers, r.loadedAt = fresh, started
	if maxRow > r.maxRowID {
		r.maxRowID = maxRow
	}
	return nil
}

// loadHeaders reads the flags Cursor's sidebar stores in composerHeaders.
// A database without that table (headerTable false) leaves the decision to
// the composer record. Archive lives on this table: changing it does not
// rewrite the composer record, so every refresh reads the table again.
func (r *Reader) loadHeaders(ctx context.Context) (map[string]headerRow, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	var name string
	err := r.db.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type='table' AND name='composerHeaders'`).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("cursor db: composer headers: %w", err)
	}
	rows, err := r.db.QueryContext(ctx, `SELECT composerId, isArchived, isSubagent FROM composerHeaders`)
	if err != nil {
		return nil, false, fmt.Errorf("cursor db: composer headers: %w", err)
	}
	defer rows.Close()
	out := map[string]headerRow{}
	for rows.Next() {
		var id string
		var archived, subagent sql.NullInt64
		if err := rows.Scan(&id, &archived, &subagent); err != nil {
			return nil, false, fmt.Errorf("cursor db: composer headers: %w", err)
		}
		if !validID(id) {
			continue
		}
		out[id] = headerRow{subagent: subagent.Int64 != 0, archived: archived.Int64 != 0}
	}
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("cursor db: composer headers: %w", err)
	}
	return out, true, nil
}

// shown is a conversation the main list keeps. Cursor's sidebar drops a
// subagent another agent started and a composer it has archived; with its
// composerHeaders table those columns decide, and a best-of-n child stays
// because Cursor records it as not a subagent. Without a header row the same
// rule is read from the composer record.
func (r *Reader) shown(c Conversation) bool {
	if c.draft || c.headers == 0 {
		return false
	}
	if r.headerTable {
		if h, ok := r.headerByID[c.ID]; ok {
			return !h.subagent && !h.archived
		}
	}
	return !c.offList()
}

// offList is the sidebar rule read from the composer record itself.
func (c Conversation) offList() bool {
	if c.blobArchived {
		return true
	}
	if c.bestOfN {
		return false
	}
	return strings.HasPrefix(c.ID, "task-") || c.parent != ""
}

func (r *Reader) composerCount(ctx context.Context) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	var count int
	err := r.db.QueryRowContext(ctx, `SELECT count(*) FROM cursorDiskKV WHERE key >= ? AND key < ?`, r.m.ComposerPrefix, upper(r.m.ComposerPrefix)).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("cursor db: count composers: %w", err)
	}
	return count, nil
}

// composerIDs are the conversations that have a composer record. Only the
// key index is read.
func (r *Reader) composerIDs(ctx context.Context) (map[string]bool, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	rows, err := r.db.QueryContext(ctx, `SELECT key FROM cursorDiskKV WHERE key >= ? AND key < ?`, r.m.ComposerPrefix, upper(r.m.ComposerPrefix))
	if err != nil {
		return nil, fmt.Errorf("cursor db: composer keys: %w", err)
	}
	defer rows.Close()
	ids := map[string]bool{}
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, fmt.Errorf("cursor db: composer keys: %w", err)
		}
		ids[strings.TrimPrefix(key, r.m.ComposerPrefix)] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("cursor db: composer keys: %w", err)
	}
	return ids, nil
}

// composerChunk bounds one statement of the composer load so no single read
// transaction stays open long enough to hold back Cursor's WAL checkpoint.
const composerChunk = 64

// loadComposers reads composer records with rowid > after, in key order and
// in chunks of composerChunk (one short statement each).
func (r *Reader) loadComposers(ctx context.Context, after int64, budget time.Duration) (map[string]Conversation, int64, error) {
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	fresh := map[string]Conversation{}
	var maxRow int64
	from := r.m.ComposerPrefix
	for {
		n, last, err := r.loadChunk(ctx, from, after, fresh, &maxRow)
		if err != nil {
			return nil, 0, err
		}
		if n < composerChunk {
			return fresh, maxRow, nil
		}
		from = last
	}
}

// composerColumns are the fields of a composer record conversations.list
// uses. A turn in progress shows as generatingBubbleIds while a reply
// streams, and as unfinishedRunAt for the whole run (status still holds the
// previous turn's outcome until the run ends).
const composerColumns = `rowid, key,
		json_extract(value, '$.name'), json_extract(value, '$.lastUpdatedAt'), json_extract(value, '$.status'),
		json_extract(value, '$.isDraft'), json_extract(value, '$.workspaceIdentifier.uri.fsPath'),
		json_array_length(value, '$.fullConversationHeadersOnly'), json_array_length(value, '$.generatingBubbleIds'),
		json_type(value, '$.unfinishedRunAt') IS NOT NULL,
		json_extract(value, '$.subagentInfo.parentComposerId'), json_extract(value, '$.isBestOfNSubcomposer'),
		json_extract(value, '$.isArchived')`

func (r *Reader) loadChunk(ctx context.Context, from string, after int64, fresh map[string]Conversation, maxRow *int64) (int, string, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT `+composerColumns+`
		FROM cursorDiskKV WHERE key > ? AND key < ? AND rowid > ? AND json_valid(value) ORDER BY key LIMIT ?`, from, upper(r.m.ComposerPrefix), after, composerChunk)
	if err != nil {
		return 0, "", fmt.Errorf("cursor db: list composers: %w", err)
	}
	n, last, err := r.scanComposers(rows, fresh, maxRow)
	if err != nil {
		return 0, "", err
	}
	if last == "" {
		last = from
	}
	return n, last, nil
}

// loadByID re-reads the composer records of ids into fresh, composerChunk
// keys a statement. An id with no (valid) record is left out.
func (r *Reader) loadByID(ctx context.Context, ids []string, fresh map[string]Conversation) error {
	if len(ids) == 0 {
		return nil
	}
	sort.Strings(ids)
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	var ignored int64
	for len(ids) > 0 {
		chunk := ids
		if len(chunk) > composerChunk {
			chunk = chunk[:composerChunk]
		}
		ids = ids[len(chunk):]
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = r.m.ComposerPrefix + id
		}
		rows, err := r.db.QueryContext(ctx, `SELECT `+composerColumns+`
			FROM cursorDiskKV WHERE key IN (?`+strings.Repeat(",?", len(chunk)-1)+`) AND json_valid(value)`, args...)
		if err != nil {
			return fmt.Errorf("cursor db: reread composers: %w", err)
		}
		if _, _, err := r.scanComposers(rows, fresh, &ignored); err != nil {
			return err
		}
	}
	return nil
}

// scanComposers decodes rows of composerColumns into fresh and closes rows.
// It returns how many rows it read and the last key.
func (r *Reader) scanComposers(rows *sql.Rows, fresh map[string]Conversation, maxRow *int64) (int, string, error) {
	defer rows.Close()
	n, last := 0, ""
	for rows.Next() {
		var (
			rowID             int64
			key               string
			name, status, ws  sql.NullString
			updated, draft    sql.NullInt64
			headers, inFlight sql.NullInt64
			running           bool
			parent            sql.NullString
			best, archived    sql.NullInt64
		)
		if err := rows.Scan(&rowID, &key, &name, &updated, &status, &draft, &ws, &headers, &inFlight, &running, &parent, &best, &archived); err != nil {
			return 0, "", fmt.Errorf("cursor db: list composers: %w", err)
		}
		n++
		last = key
		id := strings.TrimPrefix(key, r.m.ComposerPrefix)
		if !validID(id) {
			continue
		}
		fresh[id] = Conversation{
			ID: id, Title: name.String, Workspace: hooks.NormalizeRoot(ws.String), UpdatedAt: updated.Int64,
			Status: status.String, Generating: inFlight.Int64 > 0 || running, draft: draft.Int64 != 0, headers: int(headers.Int64), rowID: rowID,
			parent: parent.String, bestOfN: best.Int64 != 0, blobArchived: archived.Int64 != 0,
		}
		if rowID > *maxRow {
			*maxRow = rowID
		}
	}
	if err := rows.Err(); err != nil {
		return 0, "", fmt.Errorf("cursor db: list composers: %w", err)
	}
	return n, last, nil
}

// lastBubbleRowID is the highest bubble rowid of a conversation, taken from
// the row index. A conversation the index does not know yet is seeded first.
// ctx is the List call's budget: once it is spent no seed is started, and a
// seed still running is not waited for past lookupTimeout (it goes on, for
// the next call). On error the value is 0.
func (r *Reader) lastBubbleRowID(ctx context.Context, conv string) (int64, error) {
	if last, ok := r.lastKnown(conv); ok {
		return last, nil
	}
	ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()
	if err := r.seed(ctx, conv); err != nil {
		return 0, fmt.Errorf("cursor db: last bubble: %w", err)
	}
	last, _ := r.lastKnown(conv)
	return last, nil
}

// Bubble is one entry of conversation.read.
type Bubble struct {
	ID        string `json:"id"`
	RowID     int64  `json:"rowid"`
	Role      string `json:"role"` // user | assistant | tool | notice
	Text      string `json:"text,omitempty"`
	Truncated bool   `json:"truncated,omitempty"`
	// Context is what Cursor put around a user message (the time, a
	// background task's notice, reminders); Text is then only what was typed,
	// and may be empty.
	Context string `json:"context,omitempty"`
	// Answers are the replies to an agent's questions this message carries;
	// they are not in Text.
	Answers   []Answer  `json:"answers,omitempty"`
	CreatedAt int64     `json:"created_at"` // unix ms
	Tool      *ToolCall `json:"tool,omitempty"`
}

// ToolCall is the summary of one tool bubble. Ask is set only for a
// finished ask_question call; a pending form is the live card instead.
type ToolCall struct {
	Name    string     `json:"name"`
	Summary string     `json:"summary,omitempty"`
	Status  string     `json:"status,omitempty"`
	Ask     *AskRecord `json:"ask,omitempty"`
}

// AskRecord is the answered (or skipped) ask_question form stored on a
// finished tool row. Id is the tool call id, so the page can match a local
// draft to the history row.
type AskRecord struct {
	ID        string        `json:"id,omitempty"`
	Title     string        `json:"title,omitempty"`
	Questions []AskAnswered `json:"questions"`
	Skipped   bool          `json:"skipped,omitempty"`
	Truncated bool          `json:"truncated,omitempty"`
	Oversize  bool          `json:"oversize,omitempty"`
}

// AskAnswered is one question of AskRecord: the prompt, the labels of the
// chosen options in the question's option order, and the text typed for Other.
type AskAnswered struct {
	Prompt  string   `json:"prompt"`
	Answers []string `json:"answers,omitempty"`
	Other   string   `json:"other,omitempty"`
}

// ReadOptions select a window of bubbles. With neither cursor set the latest
// page is returned; AfterRowID reads forward (polling), BeforeRowID pages
// back through older history.
type ReadOptions struct {
	AfterRowID  int64
	BeforeRowID int64
	Limit       int
}

// Page is the result of conversation.read. Bubbles are oldest first.
type Page struct {
	Bubbles         []Bubble `json:"bubbles"`
	NextAfterRowID  int64    `json:"next_after_rowid"`
	NextBeforeRowID int64    `json:"next_before_rowid,omitempty"`
}

var idPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

func validID(id string) bool { return idPattern.MatchString(id) }

// ErrBadID: the conversation id does not look like a Cursor composer id.
var ErrBadID = errors.New("cursor db: invalid conversation id")

// ErrNotFound: the id is well formed and this database has no composer for it.
// An empty conversation that does have a composer is a normal empty page.
var ErrNotFound = errors.New("cursor db: no such conversation")

// Read returns one window of a conversation's bubbles: from the row index
// when it holds the window, through the key index otherwise. A first page
// with no bubbles is ErrNotFound when the composer record itself is absent,
// so a missing id is not the same as a conversation that has not been saved yet.
func (r *Reader) Read(ctx context.Context, conv string, opt ReadOptions) (Page, error) {
	if !validID(conv) {
		return Page{}, ErrBadID
	}
	limit := clamp(opt.Limit)
	scan := min(limit*4, 2000)
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	page, ok, err := r.readIndexed(ctx, conv, opt, limit, scan)
	if err != nil {
		return page, err
	}
	if !ok {
		page, err = r.readByKey(ctx, conv, opt, limit, scan)
		if err != nil {
			return page, err
		}
	}
	if len(page.Bubbles) == 0 && opt.AfterRowID == 0 && opt.BeforeRowID == 0 {
		there, err := r.composerPresent(ctx, conv)
		if err != nil {
			return Page{}, err
		}
		if !there {
			return Page{}, ErrNotFound
		}
	}
	return page, nil
}

// composerPresent reports whether this database has that conversation's composer row.
func (r *Reader) composerPresent(ctx context.Context, id string) (bool, error) {
	var one int
	err := r.db.QueryRowContext(ctx, `SELECT 1 FROM cursorDiskKV WHERE key = ?`, r.m.ComposerPrefix+id).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("cursor db: composer: %w", err)
	}
	return true, nil
}

// readByKey reads a window through the key index, which walks every key of
// the conversation.
func (r *Reader) readByKey(ctx context.Context, conv string, opt ReadOptions, limit, scan int) (Page, error) {
	select {
	case r.slow <- struct{}{}:
	case <-ctx.Done():
		return Page{}, fmt.Errorf("cursor db: read: %w", ctx.Err())
	}
	defer func() { <-r.slow }()
	lo := r.m.BubblePrefix + conv + ":"
	// The inner query only touches the key index (it covers rowid; "+rowid"
	// keeps the planner off a table scan), so a long conversation never goes
	// through the sorter with its values; values are then fetched by rowid for
	// just the selected window.
	inner := `SELECT rowid FROM cursorDiskKV WHERE key >= ? AND key < ?`
	args := []any{lo, upper(lo)}
	dir := "DESC"
	switch {
	case opt.AfterRowID > 0:
		inner += ` AND rowid > ? ORDER BY +rowid ASC LIMIT ?`
		args = append(args, opt.AfterRowID, scan)
		dir = "ASC"
	case opt.BeforeRowID > 0:
		inner += ` AND rowid < ? ORDER BY +rowid DESC LIMIT ?`
		args = append(args, opt.BeforeRowID, scan)
	default:
		inner += ` ORDER BY +rowid DESC LIMIT ?`
		args = append(args, scan)
	}
	q := `SELECT rowid, value FROM cursorDiskKV WHERE rowid IN (` + inner + `) ORDER BY rowid ` + dir
	rows, err := r.db.QueryContext(ctx, q, args...)
	if err != nil {
		return Page{}, fmt.Errorf("cursor db: read: %w", err)
	}
	defer rows.Close()
	w := window{page: Page{Bubbles: []Bubble{}, NextAfterRowID: opt.AfterRowID}}
	for rows.Next() && len(w.page.Bubbles) < limit {
		var rowID int64
		var raw []byte
		if err := rows.Scan(&rowID, &raw); err != nil {
			continue
		}
		w.take(rowID, raw)
	}
	if err := rows.Err(); err != nil {
		return Page{}, fmt.Errorf("cursor db: read: %w", err)
	}
	return w.finish(opt), nil
}

// rawBubble is the subset of a 3.23.12 bubble record that is decoded.
type rawBubble struct {
	BubbleID  string          `json:"bubbleId"`
	Type      int             `json:"type"` // 1 user, 2 assistant
	Text      string          `json:"text"`
	CreatedAt json.RawMessage `json:"createdAt"`
	Tool      *rawTool        `json:"toolFormerData"`
}

func decodeBubble(rowID int64, raw []byte) (Bubble, bool) {
	var rb rawBubble
	if json.Unmarshal(raw, &rb) != nil {
		return Bubble{}, false
	}
	b := Bubble{ID: rb.BubbleID, RowID: rowID, CreatedAt: millis(rb.CreatedAt)}
	switch {
	case rb.Type == 1 && strings.TrimSpace(rb.Text) != "":
		b.Role = "user"
	case rb.Type == 2 && rb.Tool != nil && rb.Tool.Name != "":
		b.Role = "tool"
		b.Tool = &ToolCall{Name: rb.Tool.Name, Summary: hooks.ToolSummary(paramsText(rb.Tool.Params)), Status: rb.Tool.Status}
		if ask := decodeAsk(rb.Tool); ask != nil {
			b.Tool.Ask = ask
		}
		return b, true
	case rb.Type == 2 && strings.TrimSpace(rb.Text) != "":
		b.Role = "assistant"
	default:
		return Bubble{}, false // thinking blocks, empty placeholders, unknown kinds
	}
	text := rb.Text
	if b.Role == "user" {
		text, b.Context, b.Answers = SplitUserText(text)
	}
	b.Text, b.Truncated = clip(text, MaxBubbleText)
	return b, true
}

func millis(raw json.RawMessage) int64 {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
			return t.UnixMilli()
		}
		return 0
	}
	var n float64
	if json.Unmarshal(raw, &n) == nil {
		return int64(n)
	}
	return 0
}

func clip(s string, max int) (string, bool) {
	if len(s) <= max {
		return s, false
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut], true
}

// upper is the exclusive end of the key range starting with prefix (prefix
// ends with ':' and ';' sorts right after it).
func upper(prefix string) string { return strings.TrimSuffix(prefix, ":") + ";" }

func clamp(limit int) int {
	if limit <= 0 {
		return DefaultLimit
	}
	if limit > MaxLimit {
		return MaxLimit
	}
	return limit
}

// WorkspaceMatch reports whether got is the workspace want. An empty want
// matches every got. Separators are unified, a trailing separator is
// dropped, and a Windows drive letter is case-insensitive.
func WorkspaceMatch(want, got string) bool {
	if strings.TrimSpace(want) == "" {
		return true
	}
	return normWS(want) == normWS(got)
}

// normWS compares workspace paths: separators unified, trailing separator
// dropped, Windows drive paths case-insensitive.
func normWS(p string) string {
	p = strings.TrimRight(strings.ReplaceAll(strings.TrimSpace(p), `\`, "/"), "/")
	if len(p) >= 2 && p[1] == ':' {
		p = strings.ToLower(p)
	}
	return p
}
