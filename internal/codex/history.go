package codex

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite" // pure-Go driver, registered as "sqlite"

	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/fsutil"
	"github.com/Miks221/tether-public/internal/protocol"
)

const queryTimeout = 5 * time.Second

// rolloutCache bounds the parsed rollouts kept between reads.
const rolloutCache = 16

// ErrNotFound: no listed thread has this id.
var ErrNotFound = errors.New("codex: no such conversation")

// Thread is one row of Codex's thread index.
type Thread struct {
	ID        string
	ParentID  string
	Title     string
	Cwd       string
	UpdatedAt int64 // unix ms
	Rollout   string
	Unread    *bool
}

// Reader reads Codex's history strictly read only (mode=ro, query_only).
type Reader struct {
	home    string
	db      *sql.DB
	columns string

	hasReceipts bool
	receiptMu   sync.Mutex
	receipts    map[string]sql.NullBool

	mu    sync.Mutex
	files map[string]*rollout // by thread id
	order []string            // least recently used first
}

// Open opens the thread index of p.
func Open(p Paths) (*Reader, error) {
	pool, err := sql.Open("sqlite", db.DSN(p.StateDB()))
	if err != nil {
		return nil, fmt.Errorf("codex: open: %w", err)
	}
	pool.SetMaxOpenConns(2)
	ctx, cancel := context.WithTimeout(context.Background(), queryTimeout)
	defer cancel()
	if err := pool.PingContext(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("codex: open: %w", err)
	}
	var attached, receipts bool
	if err := pool.QueryRowContext(ctx, `SELECT
		EXISTS(SELECT 1 FROM pragma_table_info('threads') WHERE name = 'attached_thread_parent_id'),
		(SELECT count(*) FROM pragma_table_info('thread_read_receipts') WHERE name IN ('thread_id', 'first_unread_turn')) = 2`).Scan(&attached, &receipts); err != nil {
		pool.Close()
		return nil, fmt.Errorf("codex: thread columns: %w", err)
	}
	columns := threadColumns + ", ''"
	if attached {
		columns = threadColumns + ", coalesce(attached_thread_parent_id, '')"
	}
	return &Reader{home: p.Home, db: pool, columns: columns, hasReceipts: receipts, files: map[string]*rollout{}}, nil
}

// Close releases the database.
func (r *Reader) Close() error { return r.db.Close() }

// userThreads keeps the conversations Codex's own sidebar lists: not
// archived, not a sub-agent (their source is a JSON object), not a guardian
// review, and not a run of `codex exec` or of Codex's MCP server (sources
// exec and mcp), which a program starts and nobody talks to.
const userThreads = `archived = 0 AND substr(source, 1, 1) <> '{' AND source NOT IN ('exec', 'mcp') AND coalesce(thread_source, '') IN ('', 'user')`

const threadColumns = `id, coalesce(nullif(name, ''), nullif(title, ''), preview, ''), coalesce(cwd, ''),
	coalesce(updated_at_ms, updated_at * 1000, 0), coalesce(rollout_path, '')`

func scanThread(s interface{ Scan(...any) error }) (Thread, error) {
	var t Thread
	err := s.Scan(&t.ID, &t.Title, &t.Cwd, &t.UpdatedAt, &t.Rollout, &t.ParentID)
	if !ValidID(t.ParentID) || t.ParentID == t.ID {
		t.ParentID = ""
	}
	return t, err
}

// Threads lists user conversations, most recently updated first. A non-empty
// workspace keeps those whose working directory is that path, as given,
// cleaned or with its symlinks resolved (Codex records /private/tmp for /tmp,
// and \\?\C:\... on Windows, where case is ignored).
func (r *Reader) Threads(ctx context.Context, limit int, workspace string) ([]Thread, error) {
	if limit <= 0 {
		limit = db.DefaultLimit
	}
	limit = min(limit, db.MaxLimit)
	q := `SELECT ` + r.columns + ` FROM threads WHERE ` + userThreads
	args := []any{}
	if workspace != "" {
		forms := workspaceForms(workspace)
		col := `cwd`
		if runtime.GOOS == "windows" {
			col += ` COLLATE NOCASE`
		}
		q += ` AND ` + col + ` IN (?` + strings.Repeat(`, ?`, len(forms)-1) + `)`
		for _, f := range forms {
			args = append(args, f)
		}
	}
	q += ` ORDER BY 4 DESC LIMIT ?`
	args = append(args, limit)
	threads, err := r.query(ctx, q, args...)
	if err != nil || len(threads) == 0 || !r.hasReceipts {
		return threads, err
	}
	ids := make([]any, len(threads))
	for index, thread := range threads {
		ids[index] = thread.ID
	}
	received, receiptErr := r.readReceipts(ctx, ids)
	r.receiptMu.Lock()
	defer r.receiptMu.Unlock()
	keep := make(map[string]sql.NullBool, len(threads))
	for index, thread := range threads {
		previous, tracked := r.receipts[thread.ID]
		unread := received[thread.ID]
		if receiptErr != nil {
			unread = previous
		}
		if unread.Valid {
			threads[index].Unread = &unread.Bool
		}
		if tracked {
			keep[thread.ID] = previous
		} else {
			keep[thread.ID] = unread
		}
	}
	for id, previous := range r.receipts {
		if len(keep) == db.MaxLimit {
			break
		}
		keep[id] = previous
	}
	r.receipts = keep
	return threads, nil
}

func (r *Reader) readReceipts(ctx context.Context, ids []any) (map[string]sql.NullBool, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	rows, err := r.db.QueryContext(ctx, `SELECT id,
		(SELECT first_unread_turn IS NOT NULL FROM thread_read_receipts WHERE thread_id = threads.id)
		FROM threads WHERE `+userThreads+` AND id IN (?`+strings.Repeat(",?", len(ids)-1)+`)`, ids...)
	if err != nil {
		return nil, fmt.Errorf("codex: read receipts: %w", err)
	}
	defer rows.Close()
	out := make(map[string]sql.NullBool, len(ids))
	for rows.Next() {
		var id string
		var unread sql.NullBool
		if err := rows.Scan(&id, &unread); err != nil {
			return nil, fmt.Errorf("codex: read receipt: %w", err)
		}
		out[id] = unread
	}
	return out, rows.Err()
}

func (r *Reader) ReceiptsChanged(ctx context.Context) bool {
	r.receiptMu.Lock()
	ids := make([]any, 0, len(r.receipts))
	for id := range r.receipts {
		ids = append(ids, id)
	}
	r.receiptMu.Unlock()
	if len(ids) == 0 {
		return false
	}
	received, err := r.readReceipts(ctx, ids)
	if err != nil {
		return false
	}
	r.receiptMu.Lock()
	defer r.receiptMu.Unlock()
	changed := false
	for _, key := range ids {
		id := key.(string)
		if previous, tracked := r.receipts[id]; tracked {
			if unread, ok := received[id]; !ok {
				delete(r.receipts, id)
			} else if unread != previous {
				r.receipts[id] = unread
				changed = true
			}
		}
	}
	return changed
}

// longPath is the prefix Codex on Windows puts before a drive path.
const longPath = `\\?\`

func workspaceForms(ws string) []string {
	forms := []string{ws, filepath.Clean(ws)}
	if real, err := fsutil.RealPath(ws); err == nil {
		forms = append(forms, real)
	}
	if runtime.GOOS == "windows" {
		for _, f := range forms[:len(forms):len(forms)] {
			if p, ok := strings.CutPrefix(f, longPath); ok {
				forms = append(forms, p)
			} else if filepath.VolumeName(f) != "" && !strings.HasPrefix(f, `\\`) {
				forms = append(forms, longPath+f)
			}
		}
	}
	return forms
}

// PlainPath drops the \\?\ prefix Codex on Windows records before a drive
// path, so a working directory reads like the folder people picked.
func PlainPath(p string) string {
	if rest, ok := strings.CutPrefix(p, longPath); ok && filepath.VolumeName(rest) != "" && !strings.HasPrefix(rest, `\\`) {
		return rest
	}
	return p
}

// Changed lists user conversations updated after since (unix ms).
func (r *Reader) Changed(ctx context.Context, since int64) ([]Thread, error) {
	return r.query(ctx, `SELECT `+r.columns+` FROM threads WHERE `+userThreads+
		` AND coalesce(updated_at_ms, updated_at * 1000, 0) > ? ORDER BY 4 DESC LIMIT 100`, since)
}

func (r *Reader) query(ctx context.Context, q string, args ...any) ([]Thread, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	rows, err := r.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("codex: threads: %w", err)
	}
	defer rows.Close()
	out := []Thread{}
	for rows.Next() {
		t, err := scanThread(rows)
		if err != nil {
			return nil, fmt.Errorf("codex: threads: %w", err)
		}
		if ValidID(t.ID) {
			out = append(out, t)
		}
	}
	return out, rows.Err()
}

// Thread looks up one user conversation.
func (r *Reader) Thread(ctx context.Context, id string) (Thread, error) {
	if !ValidID(id) {
		return Thread{}, ErrBadID
	}
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	t, err := scanThread(r.db.QueryRowContext(ctx, `SELECT `+r.columns+` FROM threads WHERE id = ? AND `+userThreads, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Thread{}, ErrNotFound
	}
	if err != nil {
		return Thread{}, fmt.Errorf("codex: thread: %w", err)
	}
	return t, nil
}

// State is what the rollout says about a conversation's latest turn.
type State struct {
	Settings    ModelSettings // last persisted turn context, not a live picker
	Generating  bool
	TurnID      string // the turn in progress
	EndedTurn   string
	Failure     *TurnFailure
	ReadOnly    bool
	PendingWork bool
	LastRow     int64  // rowid of the newest message
	Ended       string // how the last turn ended: "completed", "aborted" (turn_aborted), "error" (the end line carried an error), "" when none has
	// Resumable: the last turn stopped midway, aborted or on an error worth
	// a retry, so an empty turn may go on with it (IPC.ContinueTurn).
	Resumable bool
	// Activity is what the agent does now (nil between turns): the newest
	// tool call whose output line has not come, thinking when reasoning is
	// the newest item, else working.
	Activity *protocol.Activity
}

// State reads the rollout of t up to its current end.
func (r *Reader) State(t Thread) (State, error) {
	f, err := r.rollout(t)
	if err != nil {
		return State{}, err
	}
	defer f.mu.Unlock()
	st := State{Generating: f.generating, TurnID: f.turn, Ended: f.ended, Resumable: f.resumable && !f.generating, Activity: f.activity()}
	st.Settings = f.settings
	st.EndedTurn, st.PendingWork = f.endedTurn, f.pendingWork
	if f.offset == f.size {
		st.Failure = f.failure
	}
	st.ReadOnly = f.readOnly
	if n := len(f.bubbles); n > 0 {
		st.LastRow = f.bubbles[n-1].RowID
	}
	return st, nil
}

// Read returns one window of a conversation's messages, paged like
// Cursor's: rowids are rollout line numbers, bubbles oldest first.
func (r *Reader) Read(ctx context.Context, id string, opt db.ReadOptions) (db.Page, error) {
	t, err := r.Thread(ctx, id)
	if err != nil {
		return db.Page{}, err
	}
	f, err := r.rollout(t)
	if err != nil {
		return db.Page{}, err
	}
	defer f.mu.Unlock()
	return window(f.bubbles, opt), nil
}

func window(all []db.Bubble, opt db.ReadOptions) db.Page {
	limit := opt.Limit
	if limit <= 0 {
		limit = db.DefaultLimit
	}
	if limit > db.MaxLimit {
		limit = db.MaxLimit
	}
	page := db.Page{Bubbles: []db.Bubble{}, NextAfterRowID: opt.AfterRowID}
	if opt.AfterRowID > 0 {
		for _, b := range all {
			if b.RowID > opt.AfterRowID {
				page.Bubbles = append(page.Bubbles, b)
				if len(page.Bubbles) == limit {
					break
				}
			}
		}
		if n := len(page.Bubbles); n > 0 {
			page.NextAfterRowID = page.Bubbles[n-1].RowID
		}
		return page
	}
	end := len(all)
	if opt.BeforeRowID > 0 {
		end = 0
		for end < len(all) && all[end].RowID < opt.BeforeRowID {
			end++
		}
	}
	start := max(end-limit, 0)
	page.Bubbles = append(page.Bubbles, all[start:end]...)
	if n := len(page.Bubbles); n > 0 {
		page.NextBeforeRowID = page.Bubbles[0].RowID
		if opt.BeforeRowID == 0 {
			page.NextAfterRowID = page.Bubbles[n-1].RowID
		}
	}
	return page
}

// rollout returns t's parsed rollout, brought up to date, with its lock held.
func (r *Reader) rollout(t Thread) (*rollout, error) {
	path, err := r.rolloutPath(t.Rollout)
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	f := r.files[t.ID]
	if f == nil || f.path != path {
		f = &rollout{path: path}
		r.files[t.ID] = f
	}
	r.touch(t.ID)
	r.mu.Unlock()
	f.mu.Lock()
	if err := f.update(); err != nil {
		f.mu.Unlock()
		return nil, err
	}
	return f, nil
}

// touch marks id most recently used and evicts beyond rolloutCache; r.mu held.
func (r *Reader) touch(id string) {
	for i, o := range r.order {
		if o == id {
			r.order = append(r.order[:i], r.order[i+1:]...)
			break
		}
	}
	r.order = append(r.order, id)
	for len(r.order) > rolloutCache {
		delete(r.files, r.order[0])
		r.order = r.order[1:]
	}
}

// rolloutDirs are where Codex keeps rollouts in its home.
var rolloutDirs = []string{"sessions", "archived_sessions"}

// rolloutPath accepts only a regular .jsonl file in the Codex home's
// session folders, symlinks resolved.
func (r *Reader) rolloutPath(p string) (string, error) {
	p = PlainPath(p)
	if p == "" || !filepath.IsAbs(p) || !strings.EqualFold(filepath.Ext(p), ".jsonl") {
		return "", errors.New("codex: conversation has no rollout")
	}
	outside := errors.New("codex: rollout outside the Codex session folders")
	real, err := fsutil.RealPath(filepath.Clean(p))
	if err != nil {
		return "", outside
	}
	home := PlainPath(filepath.Clean(r.home))
	if h, err := fsutil.RealPath(home); err == nil {
		home = h
	}
	rel, err := filepath.Rel(home, real)
	if err != nil || filepath.IsAbs(rel) {
		return "", outside
	}
	first, _, _ := strings.Cut(rel, string(filepath.Separator))
	ok := false
	for _, d := range rolloutDirs {
		ok = ok || first == d || runtime.GOOS == "windows" && strings.EqualFold(first, d)
	}
	if !ok || first == rel {
		return "", outside
	}
	if fi, err := os.Lstat(real); err != nil || !fi.Mode().IsRegular() {
		return "", outside
	}
	return real, nil
}
