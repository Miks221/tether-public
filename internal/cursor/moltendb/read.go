package moltendb

import (
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Miks221/tether-public/internal/cursor/db"

	_ "modernc.org/sqlite" // pure-Go driver, registered as "sqlite"
)

// Page is a db.Page with what a session read adds.
type Page struct {
	db.Page
	Truncated bool `json:"truncated,omitempty"` // a turn or the read's decode budget was cut short
	Partial   bool `json:"partial,omitempty"`   // only a preview: the session store could not be read
}

var (
	// ErrBadID is an id that is not a session id. It never reaches the disk.
	ErrBadID = errors.New("moltendb: invalid session id")
	// ErrNotFound: no such session (or transcript) under the root.
	ErrNotFound = errors.New("moltendb: no such session")
	// ErrUndecodable: the session's store is there but cannot be read.
	ErrUndecodable = errors.New("moltendb: session store undecodable")

	errClosed = errors.New("moltendb: reader closed")
	errBusy   = errors.New("moltendb: too many session stores in use")
)

// sessionDB is one session.sqlite opened read-only (the same DSN as package
// db: mode=ro, never immutable=1). It is shared while in use and closed once
// it has been idle for lim.idle.
type sessionDB struct {
	r     *Reader
	pool  *sql.DB
	fi    os.FileInfo
	used  time.Time
	refs  int
	stale bool // replaced in the cache: close when the last user lets go
}

// acquire returns the session's open database, opening it when it is not
// open or the file was replaced since. The directories on the way and the
// file must not be links. At most lim.open databases are open at once: when
// all are in use it waits for one to be let go, at most lim.wait.
func (r *Reader) acquire(ctx context.Context, id string) (*sessionDB, error) {
	sdir := filepath.Join(r.sessionsDir(), id)
	dirs, ok := lstatDirs(r.root, r.sessionsDir())
	if !ok {
		return nil, ErrNotFound
	}
	di, err := os.Lstat(sdir)
	if errors.Is(err, fs.ErrNotExist) || err == nil && !di.IsDir() {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	dirs = append(dirs, dirStat{sdir, di})
	store := filepath.Join(sdir, "session.sqlite")
	fi, ok := lstatFile(store, r.lim.dbFile)
	if !ok {
		return nil, fmt.Errorf("%w: no readable store", ErrUndecodable)
	}
	var timeout <-chan time.Time
	r.mu.Lock()
	for {
		if r.closed {
			r.mu.Unlock()
			return nil, errClosed
		}
		if s := r.dbs[id]; s != nil {
			if os.SameFile(s.fi, fi) {
				s.refs++
				r.mu.Unlock()
				return s, nil
			}
			r.dropLocked(id, s)
		}
		if r.pools < r.lim.open || r.evictLocked() {
			r.pools++ // this open's place, given back by closeLocked
			break
		}
		if r.freed == nil {
			r.freed = make(chan struct{})
		}
		freed := r.freed
		r.mu.Unlock()
		if timeout == nil {
			t := time.NewTimer(r.lim.wait)
			defer t.Stop()
			timeout = t.C
		}
		select {
		case <-freed:
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timeout:
			return nil, errBusy
		}
		r.mu.Lock()
	}
	r.mu.Unlock()

	s, err := r.open(ctx, store, fi, dirs)
	r.mu.Lock()
	defer r.mu.Unlock()
	if err != nil {
		r.pools--
		r.signalLocked()
		return nil, err
	}
	if r.closed {
		r.closeLocked(s)
		return nil, errClosed
	}
	if other := r.dbs[id]; other != nil {
		r.dropLocked(id, other)
	}
	s.refs = 1
	r.dbs[id] = s
	return s, nil
}

func (r *Reader) open(ctx context.Context, store string, fi os.FileInfo, dirs []dirStat) (*sessionDB, error) {
	if r.onOpen != nil {
		r.onOpen(store)
	}
	pool, err := sql.Open("sqlite", db.DSN(store))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUndecodable, err)
	}
	pool.SetMaxOpenConns(2)
	pool.SetMaxIdleConns(1)
	pool.SetConnMaxIdleTime(r.lim.idle)
	qctx, cancel := context.WithTimeout(ctx, r.lim.query)
	defer cancel()
	var n int
	tables := 2
	if r.l.RecordTable == r.l.BlockTable {
		tables = 1
	}
	err = pool.QueryRowContext(qctx, `SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name IN (?, ?)`,
		r.l.RecordTable, r.l.BlockTable).Scan(&n)
	if err == nil && n != tables {
		err = errors.New("no such table")
	}
	if err == nil {
		// the file opened is still the one that was checked, where it was checked
		if now, ok := lstatFile(store, r.lim.dbFile); !ok || !os.SameFile(now, fi) || !unchanged(dirs) {
			err = errors.New("store changed while opening")
		}
	}
	if err != nil {
		pool.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("%w: %v", ErrUndecodable, err)
	}
	return &sessionDB{r: r, pool: pool, fi: fi}, nil
}

// dropLocked takes s out of the cache, closing it unless it is in use.
func (r *Reader) dropLocked(id string, s *sessionDB) {
	if r.dbs[id] == s {
		delete(r.dbs, id)
	}
	if s.refs == 0 {
		r.closeLocked(s)
	} else {
		s.stale = true
	}
}

// closeLocked closes s and gives back its place.
func (r *Reader) closeLocked(s *sessionDB) {
	s.pool.Close()
	r.pools--
	r.signalLocked()
}

// signalLocked wakes the opens waiting for a place.
func (r *Reader) signalLocked() {
	if r.freed != nil {
		close(r.freed)
		r.freed = nil
	}
}

// evictLocked closes the least recently used idle database, reporting
// whether there was one.
func (r *Reader) evictLocked() bool {
	var lruID string
	var lru *sessionDB
	for id, s := range r.dbs {
		if s.refs == 0 && (lru == nil || s.used.Before(lru.used)) {
			lruID, lru = id, s
		}
	}
	if lru == nil {
		return false
	}
	r.dropLocked(lruID, lru)
	return true
}

func (r *Reader) release(s *sessionDB) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s.refs--
	s.used = time.Now()
	if s.refs > 0 {
		return
	}
	if s.stale {
		r.closeLocked(s)
		return
	}
	r.signalLocked() // idle now: a waiting open may close it
	r.scheduleLocked()
}

func (r *Reader) scheduleLocked() {
	if r.sweep == nil && !r.closed && len(r.dbs) > 0 {
		r.sweep = time.AfterFunc(r.lim.idle, r.sweepIdle)
	}
}

// sweepIdle closes the databases idle for lim.idle: an idle connection holds
// session.sqlite and its -wal and -shm open.
func (r *Reader) sweepIdle() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sweep = nil
	now := time.Now()
	for id, s := range r.dbs {
		if s.refs == 0 && now.Sub(s.used) >= r.lim.idle {
			r.dropLocked(id, s)
		}
	}
	r.scheduleLocked()
}

func (r *Reader) openSessions() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.dbs)
}

// Close closes every session database; reads afterwards fail.
func (r *Reader) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	if r.sweep != nil {
		r.sweep.Stop()
		r.sweep = nil
	}
	for id, s := range r.dbs {
		delete(r.dbs, id)
		if s.refs == 0 {
			r.closeLocked(s)
		} else {
			s.stale = true
		}
	}
	r.signalLocked()
	return nil
}

// value is key's value in table (one of the layout's) when it is at most
// max bytes; size is its length either way, found false when the key is
// absent.
func (s *sessionDB) value(ctx context.Context, table, key string, max int64) (v []byte, size int64, found bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, s.r.lim.query)
	defer cancel()
	var n sql.NullInt64
	err = s.pool.QueryRowContext(ctx,
		`SELECT octet_length(value), CASE WHEN octet_length(value) <= ? THEN value END FROM `+table+` WHERE key = ?`,
		max, key).Scan(&n, &v)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, 0, false, nil
	}
	if err != nil {
		return nil, 0, false, err
	}
	return v, n.Int64, true, nil
}

// turnRef is one entry of the turn index.
type turnRef struct {
	seq int64
	id  []byte // the turn block's id; nil when the entry is not 32 bytes
}

// turns reads the turn index in sequence order. Only a key of the prefix
// and 12 digits is a turn: the query leaves out every other length before
// a key is read.
func (s *sessionDB) turns(ctx context.Context) ([]turnRef, error) {
	ctx, cancel := context.WithTimeout(ctx, s.r.lim.query)
	defer cancel()
	p := s.r.l.TurnPrefix
	rows, err := s.pool.QueryContext(ctx,
		`SELECT key, CASE WHEN octet_length(value) = 32 THEN value END FROM `+s.r.l.BlockTable+
			` WHERE key >= ? AND key < ? AND octet_length(key) = ? ORDER BY key DESC LIMIT ?`,
		p, prefixEnd(p), len(p)+turnDigits, s.r.lim.turnKeys)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []turnRef
	for rows.Next() {
		var key string
		var v []byte
		if err := rows.Scan(&key, &v); err != nil {
			return nil, err
		}
		seq, ok := turnSeq(strings.TrimPrefix(key, p))
		if !ok {
			continue
		}
		t := turnRef{seq: seq}
		if len(v) == 32 {
			t.id = v
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	slices.SortStableFunc(out, func(a, b turnRef) int { return int(a.seq - b.seq) })
	return slices.CompactFunc(out, func(a, b turnRef) bool { return a.seq == b.seq }), nil
}

// unindexedTurnID is the turn the session's root block names when the turn
// index does not have that block yet. The daemon writes the running turn
// there and copies it into the index when the turn settles; a read that
// looks only at the index misses it, including after a settle that never
// copied. Nil when this layout has no root block, the block names nothing,
// or the index already has the id.
func (s *sessionDB) unindexedTurnID(ctx context.Context) []byte {
	l := s.r.l
	if len(l.RootBlob) == 0 || l.LastTurn == "" {
		return nil
	}
	doc, found, err := s.manifest(ctx)
	if err != nil || !found {
		return nil
	}
	raw, ok := lookup(doc, l.RootBlob)
	if !ok {
		return nil
	}
	var rootHex string
	if json.Unmarshal(raw, &rootHex) != nil || len(rootHex) != 64 {
		return nil
	}
	rootHex = strings.ToLower(rootHex)
	root, _, found, err := s.value(ctx, l.BlockTable, l.BlobPrefix+rootHex, s.r.lim.value)
	if err != nil || !found || len(root) < 4 {
		return nil
	}
	n := binary.LittleEndian.Uint32(root[:4])
	if n == 0 || uint64(n) > uint64(len(root)-4) {
		return nil
	}
	var body map[string]any
	if json.Unmarshal(root[4:4+n], &body) != nil {
		return nil
	}
	turnHex, _ := body[l.LastTurn].(string)
	if len(turnHex) != 64 {
		return nil
	}
	turnHex = strings.ToLower(turnHex)
	id, err := hex.DecodeString(turnHex)
	if err != nil || len(id) != 32 {
		return nil
	}
	if _, _, found, err = s.value(ctx, l.BlockTable, l.BlobPrefix+turnHex, 0); err != nil || !found {
		return nil
	}
	p := l.TurnPrefix
	ctx, cancel := context.WithTimeout(ctx, s.r.lim.query)
	defer cancel()
	var one int
	err = s.pool.QueryRowContext(ctx,
		`SELECT 1 FROM `+l.BlockTable+` WHERE key >= ? AND key < ? AND octet_length(key) = ? AND value = ? LIMIT 1`,
		p, prefixEnd(p), len(p)+turnDigits, id).Scan(&one)
	if err == nil {
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	return id
}

// turnSeq is the sequence a turn key's rest spells: exactly 12 digits.
func turnSeq(rest string) (int64, bool) {
	if len(rest) != turnDigits {
		return 0, false
	}
	var n int64
	for _, c := range rest {
		if c < '0' || c > '9' {
			return 0, false
		}
		n = n*10 + int64(c-'0')
	}
	return n, n < 1<<40
}

// prefixEnd is the exclusive end of the keys starting with p.
func prefixEnd(p string) string {
	b := []byte(p)
	for i := len(b) - 1; i >= 0; i-- {
		if b[i] < 0xff {
			b[i]++
			return string(b[:i+1])
		}
	}
	return "\xff\xff\xff\xff"
}

// Read returns one window of a session's lines, by turn: the latest page,
// AfterRowID forward or BeforeRowID back, as package db reads a conversation.
// Line rowids are turn sequence × 1024 + 1 + line. A turn that does not decode
// is skipped and the page marked Truncated; a window where none decodes is
// ErrUndecodable.
func (r *Reader) Read(ctx context.Context, id string, opt db.ReadOptions) (Page, error) {
	if !validID(id) {
		return Page{}, ErrBadID
	}
	s, err := r.acquire(ctx, id)
	if err != nil {
		return Page{}, err
	}
	defer r.release(s)
	// a manifest of another version: the turns may be laid out otherwise
	if _, _, err := s.manifest(ctx); err != nil {
		if ctx.Err() != nil {
			return Page{}, ctx.Err()
		}
		return Page{}, fmt.Errorf("%w: %v", ErrUndecodable, err)
	}
	refs, err := s.turns(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return Page{}, ctx.Err()
		}
		return Page{}, fmt.Errorf("%w: %v", ErrUndecodable, err)
	}
	if id := s.unindexedTurnID(ctx); id != nil {
		seq := int64(0)
		if n := len(refs); n > 0 {
			seq = refs[n-1].seq + 1
		}
		refs = append(refs, turnRef{seq: seq, id: id})
	}
	d := &decoder{r: r, s: s, left: r.lim.budget}
	limit := clamp(opt.Limit)
	if opt.AfterRowID > 0 {
		return d.forward(ctx, refs, opt.AfterRowID, limit)
	}
	return d.backward(ctx, refs, opt.BeforeRowID, limit)
}

// decoder decodes the turns of one read within its budget.
type decoder struct {
	r    *Reader
	s    *sessionDB
	left int64 // budget left, in block bytes
}

// turnOut is what one turn shows.
type turnOut struct {
	lines []db.Bubble
	ok    bool // the turn decoded
	cut   bool // something in it was left out
	over  bool // the budget ran out inside it; lines are the part read and a mark
}

type window struct {
	lines     []db.Bubble
	decoded   int
	bad       int
	truncated bool
}

// add takes what a turn shows, keeping the lines keep accepts; it reports
// whether the walk goes on. A turn over the budget is taken only when it is
// the first decoded, so a read always moves on.
func (w *window) add(t turnOut, keep func(db.Bubble) bool, prepend bool) bool {
	if !t.ok {
		w.bad++
		w.truncated = true
		return true
	}
	w.truncated = w.truncated || t.cut || t.over
	var lines []db.Bubble
	for _, l := range t.lines {
		if keep(l) {
			lines = append(lines, l)
		}
	}
	if t.over {
		if w.decoded > 0 {
			return false
		}
		if len(lines) == 0 {
			return true
		}
	}
	w.decoded++
	if prepend {
		w.lines = append(lines, w.lines...)
	} else {
		w.lines = append(w.lines, lines...)
	}
	return !t.over
}

func (w *window) err() error {
	if w.decoded == 0 && w.bad > 0 {
		return fmt.Errorf("%w: no turn decodes", ErrUndecodable)
	}
	return nil
}

func (d *decoder) backward(ctx context.Context, refs []turnRef, before int64, limit int) (Page, error) {
	bound := int64(1) << 62
	if before > 0 {
		bound = before
	}
	keep := func(l db.Bubble) bool { return l.RowID < bound }
	var w window
	for i := len(refs) - 1; i >= 0 && len(w.lines) < limit; i-- {
		if refs[i].seq*rowsPerTurn+1 >= bound {
			continue
		}
		t, err := d.turn(ctx, refs[i])
		if err != nil {
			return Page{}, err
		}
		if !w.add(t, keep, true) {
			break
		}
	}
	if err := w.err(); err != nil {
		return Page{}, err
	}
	if len(w.lines) > limit {
		w.lines = w.lines[len(w.lines)-limit:]
	}
	page := Page{Page: db.Page{Bubbles: nonNil(w.lines)}, Truncated: w.truncated}
	if n := len(w.lines); n > 0 {
		page.NextBeforeRowID = w.lines[0].RowID
		if before == 0 {
			page.NextAfterRowID = w.lines[n-1].RowID
		}
	}
	return page, nil
}

func (d *decoder) forward(ctx context.Context, refs []turnRef, after int64, limit int) (Page, error) {
	keep := func(l db.Bubble) bool { return l.RowID > after }
	var w window
	first := true
	for i := 0; i < len(refs) && len(w.lines) < limit; i++ {
		if refs[i].seq*rowsPerTurn+rowsPerTurn-1 <= after {
			continue
		}
		left := d.left
		t, err := d.turn(ctx, refs[i])
		if err != nil {
			return Page{}, err
		}
		if first && t.ok && !t.over && !slices.ContainsFunc(t.lines, keep) {
			// the turn the cursor sits at the end of: read again only to
			// find its place, so it is not charged to the page
			d.left = left
			first = false
			continue
		}
		first = false
		if !w.add(t, keep, false) {
			break
		}
	}
	if err := w.err(); err != nil {
		return Page{}, err
	}
	if len(w.lines) > limit {
		w.lines = w.lines[:limit]
	}
	page := Page{Page: db.Page{Bubbles: nonNil(w.lines), NextAfterRowID: after}, Truncated: w.truncated}
	if n := len(w.lines); n > 0 {
		page.NextAfterRowID = w.lines[n-1].RowID
	}
	return page, nil
}

func nonNil(l []db.Bubble) []db.Bubble {
	if l == nil {
		return []db.Bubble{}
	}
	return l
}

// block statuses
type blockStatus int

const (
	blockOK blockStatus = iota
	blockMissing
	blockTooBig
	blockOver // past the read's budget
)

// block fetches a content block by id and charges it to the budget.
func (d *decoder) block(ctx context.Context, id []byte) ([]byte, blockStatus, error) {
	key := d.r.l.BlobPrefix + hex.EncodeToString(id)
	v, size, found, err := d.s.value(ctx, d.r.l.BlockTable, key, min(d.r.lim.value, d.left))
	switch {
	case err != nil:
		return nil, 0, err
	case !found:
		return nil, blockMissing, nil
	case size > d.r.lim.value:
		return nil, blockTooBig, nil
	case size > d.left:
		return nil, blockOver, nil
	}
	d.left -= size
	return v, blockOK, nil
}

// resolve is a field that holds a block id or the block itself: a 32-byte
// value is an id, whatever it reads as, and names a missing block when
// none is stored under it.
func (d *decoder) resolve(ctx context.Context, v []byte) ([]byte, blockStatus, error) {
	if len(v) != 32 {
		return v, blockOK, nil
	}
	return d.block(ctx, v)
}

var lineID = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)

// turn decodes one turn into its lines.
func (d *decoder) turn(ctx context.Context, ref turnRef) (turnOut, error) {
	var out turnOut
	if ref.id == nil {
		return out, nil
	}
	tb, st, err := d.block(ctx, ref.id)
	if err != nil {
		return out, d.fail(ctx, err)
	}
	if st == blockOver {
		out.ok, out.over = true, true
		out.lines = []db.Bubble{d.mark(ref.seq)}
		return out, nil
	}
	if st != blockOK {
		return out, nil
	}
	turn, err := DecodeTurn(d.r.l.Turn, tb, d.r.lim.steps)
	if err != nil {
		return out, nil
	}
	out.ok = true
	full := false
	add := func(msgID string, ls []db.Bubble) {
		for k, l := range ls {
			if len(out.lines) >= d.r.lim.turnLines {
				full = true
				return
			}
			n := int64(len(out.lines))
			l.RowID = ref.seq*rowsPerTurn + 1 + n
			switch {
			case lineID.MatchString(msgID) && k == 0:
				l.ID = msgID
			case lineID.MatchString(msgID):
				l.ID = fmt.Sprintf("%s-%d", msgID, k)
			default:
				l.ID = fmt.Sprintf("m%d-%d", ref.seq, n)
			}
			out.lines = append(out.lines, l)
		}
	}
	// fetch reads a block field; false when there is no block to decode: a
	// missing or oversize one marks the turn cut, the budget running out
	// marks it over.
	fetch := func(v []byte) ([]byte, bool) {
		b, st, err2 := d.resolve(ctx, v)
		switch {
		case err2 != nil:
			err = err2
		case st == blockOver:
			out.over = true
		case st != blockOK:
			out.cut = true
		default:
			return b, true
		}
		return nil, false
	}
	stopped := func() bool { return err != nil || out.over || full }
	f := d.r.l.Turn
	switch turn.Kind {
	case TurnAgent:
		if turn.User != nil {
			if b, ok := fetch(turn.User); ok {
				id, line, shown, err2 := decodeUser(f, b)
				switch {
				case err2 != nil:
					out.cut = true
				case shown:
					add(id, []db.Bubble{line})
				}
			}
		}
		for i, step := range turn.Steps {
			if stopped() {
				break
			}
			if i == turn.Gap && turn.MoreSteps > 0 {
				out.cut = true
				add("", []db.Bubble{gapLine()})
			}
			b, ok := fetch(step)
			if !ok {
				continue
			}
			ls, err2 := decodeStep(&d.r.l, b)
			if err2 != nil {
				out.cut = true
				continue
			}
			add("", ls)
		}
	case TurnShell:
		if b, ok := fetch(turn.Command); ok {
			cmd, err2 := decodeCommand(f, b)
			if line := oneLine(cmd); err2 != nil || line == "" {
				out.cut = true
			} else {
				add("", []db.Bubble{{Role: "tool", Tool: &db.ToolCall{Name: d.r.l.ShellTool, Summary: line}}})
			}
		}
	}
	if err != nil {
		return turnOut{}, d.fail(ctx, err)
	}
	if full {
		out.cut = true
	}
	if out.over || full {
		out.lines = append(out.lines, d.mark(ref.seq))
	}
	return out, nil
}

// mark is the line that stands for what a turn left out at its end; it
// takes the turn's last rowid, so a read past it moves on to the next turn.
// An omission line has no text, which tells it from a host's error notice.
func (d *decoder) mark(seq int64) db.Bubble {
	return db.Bubble{ID: fmt.Sprintf("m%d-cut", seq), RowID: seq*rowsPerTurn + rowsPerTurn - 1, Role: "notice", Truncated: true}
}

// gapLine stands for the steps of a long turn left out between its first
// and its last ones.
func gapLine() db.Bubble { return db.Bubble{Role: "notice", Truncated: true} }

func (d *decoder) fail(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return fmt.Errorf("moltendb: read: %w", err)
}
