package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

// The row index.
//
// A conversation's bubbles are found through the key index, which is in key
// order: its newest rows, or its rows above a cursor, take a walk of every
// key of the conversation. On a conversation of millions of rows that is
// seconds, on every list and every read. So the reader keeps, per
// conversation, the rowids of its bubbles:
//
//   - follow walks the rows written since the last walk (a rowid range of
//     the table itself, a few rows) and files each bubble row under its
//     conversation; the same walk tells refresh which composers to re-read;
//   - seed reads the newest rowids of one conversation through the key
//     index, once, the first time the conversation is listed or read.
//
// List and Read then take rowids from memory and fetch only those rows.
// Whatever the index cannot answer (paging far back, a cursor older than
// the index) goes through the key index as before.
//
// Cursor's table replaces a row on a key conflict: the old rowid is gone
// and the key gets a new one. A rowid in the index may therefore be dead
// (Read finds out when it fetches the row, and drops it), and a rowid at
// the very end of the table can come back under another key. follow reads
// the last tailKeep rows again on every walk and compares their keys, so
// reuse there is seen; when none of them is left it cannot tell what
// happened and drops the index.

// Limits of the row index (variables so tests can shorten them).
var (
	// touchScanMax bounds the rows one walk reads. Past it the index is
	// dropped and every composer is loaded again.
	touchScanMax = 20_000
	touchChunk   = 2_000  // rows one statement of the walk reads
	tailKeep     = 64     // rows at the table's end a walk reads again
	seedMax      = 4_096  // newest rowids one seed reads
	idsMax       = 16_384 // rowids kept for one conversation
	convsMax     = 2_048  // conversations kept
	// seedTimeout bounds one seed: one statement, and the longest this
	// package runs (seconds on a conversation of millions of rows), once
	// per conversation. It runs detached from its callers, like a refresh,
	// so that a caller giving up does not throw the scan away.
	seedTimeout = 15 * time.Second
)

type tailRow struct {
	id  int64
	key string
}

// convRows are the bubble rowids known for one conversation.
type convRows struct {
	ids []int64 // ascending
	// from: every bubble row of the conversation above this rowid that the
	// walk has reached is in ids. 0: ids hold the whole conversation.
	from    int64
	seeded  bool
	seeding *seedCall // the seed in progress
	used    int64     // r.clock when it was last asked for
}

type seedCall struct {
	done chan struct{} // closed once err is set
	err  error
}

var errIndexDropped = errors.New("cursor db: the row index was dropped meanwhile")

func (e *convRows) add(id int64) {
	n := len(e.ids)
	if n == 0 || id > e.ids[n-1] {
		e.ids = append(e.ids, id)
		return
	}
	i := sort.Search(n, func(i int) bool { return e.ids[i] >= id })
	if e.ids[i] == id {
		return
	}
	e.ids = append(e.ids, 0)
	copy(e.ids[i+1:], e.ids[i:])
	e.ids[i] = id
}

// trim keeps the newer half once ids outgrow idsMax.
func (e *convRows) trim() {
	if len(e.ids) <= idsMax || e.seeding != nil {
		return // a seed in progress reasons from the rows it found here
	}
	e.ids = append([]int64(nil), e.ids[len(e.ids)-idsMax/2:]...)
	e.from = e.ids[0] - 1
}

// keyConv is the conversation a composer or bubble key belongs to.
func (r *Reader) keyConv(key string) (conv string, bubble bool) {
	switch {
	case strings.HasPrefix(key, r.m.ComposerPrefix):
		conv = strings.TrimPrefix(key, r.m.ComposerPrefix)
	case strings.HasPrefix(key, r.m.BubblePrefix):
		conv, _, _ = strings.Cut(strings.TrimPrefix(key, r.m.BubblePrefix), ":")
		bubble = true
	}
	if !validID(conv) {
		return "", false
	}
	return conv, bubble
}

// Follow brings the row index up to the table's end. The node calls it on a
// timer so that a list or a read after a quiet spell has little to walk.
// It also does, away from the requests, what would make one of them wait:
// seeding the listed conversations again after the index was dropped, and
// the periodic load of every composer record.
func (r *Reader) Follow(ctx context.Context) error {
	if err := r.follow(ctx); err != nil {
		return err
	}
	now := time.Now()
	r.mu.Lock()
	r.followed = true
	again := r.reseed
	r.reseed = false
	due := !r.loadedAt.IsZero() && now.Sub(r.loadedAt) > fullReloadEvery && now.Sub(r.reloadTried) > reloadRetry
	r.mu.Unlock()
	if again {
		r.seedListed(ctx)
	}
	if due {
		return r.reload(ctx)
	}
	return nil
}

// follow walks the rows written since the last walk, one walk at a time.
// What a chunk found is kept as soon as it is read, so a walk that runs out
// of time has still moved on.
func (r *Reader) follow(ctx context.Context) error {
	select {
	case r.walkSem <- struct{}{}:
	case <-ctx.Done():
		return fmt.Errorf("cursor db: written rows: %w", ctx.Err())
	}
	defer func() { <-r.walkSem }()
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	r.mu.Lock()
	ready, last, old := r.walkReady, r.walkLast, r.tail // only a walk writes these
	r.mu.Unlock()
	if !ready {
		return r.resetWalk(ctx, "")
	}
	start := last + 1
	known := make(map[int64]string, len(old))
	if len(old) > 0 {
		start = old[0].id
		for _, t := range old {
			known[t.id] = t.key
		}
	}
	var keep []tailRow // the newest rows read: the next walk's tail
	survivors, walked := 0, 0
	for first := true; ; first = false {
		rows, err := r.db.QueryContext(ctx, `SELECT rowid, key FROM cursorDiskKV WHERE rowid >= ? ORDER BY rowid LIMIT ?`, start, touchChunk)
		if err != nil {
			return fmt.Errorf("cursor db: written rows: %w", err)
		}
		var fresh []tailRow
		n := 0
		for rows.Next() {
			var id int64
			var key sql.NullString
			if err := rows.Scan(&id, &key); err != nil {
				rows.Close()
				return fmt.Errorf("cursor db: written rows: %w", err)
			}
			n++
			start = id + 1
			row := tailRow{id, key.String}
			keep = append(keep, row)
			if was, ok := known[id]; ok && was == row.key {
				survivors++
				continue
			}
			fresh = append(fresh, row)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return fmt.Errorf("cursor db: written rows: %w", err)
		}
		if first && len(old) > 0 && survivors == 0 {
			// every row remembered from the table's end is gone: rowids
			// below them may have been handed out again
			return r.resetWalk(ctx, "tail")
		}
		if len(keep) > tailKeep {
			keep = append([]tailRow(nil), keep[len(keep)-tailKeep:]...)
		}
		r.keepWalked(fresh, keep)
		walked += len(fresh)
		if n < touchChunk {
			return nil
		}
		if walked >= touchScanMax {
			return r.resetWalk(ctx, "behind")
		}
	}
}

// keepWalked files the rows a chunk found.
func (r *Reader) keepWalked(fresh, tail []tailRow) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, row := range fresh {
		conv, bubble := r.keyConv(row.key)
		if conv == "" {
			continue
		}
		r.pending[conv] = true
		if !bubble {
			continue
		}
		e := r.convs[conv]
		if e == nil {
			e = &convRows{from: r.base}
			r.convs[conv] = e
		}
		e.add(row.id)
		e.trim()
	}
	r.tail = append([]tailRow(nil), tail...)
	if n := len(tail); n > 0 && tail[n-1].id > r.walkLast {
		r.walkLast = tail[n-1].id
	}
	if len(r.convs) > convsMax {
		r.forget()
	}
}

// forget drops the conversations nobody asked for, then those asked for
// longest ago, until three quarters of convsMax are left; r.mu is held. A
// conversation that comes back starts from the new base: rows above it are
// filed as they are written, the rest it is seeded with again.
func (r *Reader) forget() {
	r.base = r.walkLast
	var asked []string
	for id, e := range r.convs {
		switch {
		case e.seeding != nil:
		case !e.seeded:
			delete(r.convs, id)
		default:
			asked = append(asked, id)
		}
	}
	sort.Slice(asked, func(i, j int) bool { return r.convs[asked[i]].used < r.convs[asked[j]].used })
	for _, id := range asked {
		if len(r.convs) <= convsMax*3/4 {
			return
		}
		delete(r.convs, id)
	}
}

// resetWalk starts the walk over at the table's end. Called with the index
// in use (why says what happened) it drops the index and has the next
// refresh load every composer.
func (r *Reader) resetWalk(ctx context.Context, why string) error {
	rows, err := r.db.QueryContext(ctx, `SELECT rowid, key FROM cursorDiskKV ORDER BY rowid DESC LIMIT ?`, tailKeep)
	if err != nil {
		return fmt.Errorf("cursor db: written rows: %w", err)
	}
	var tail []tailRow
	for rows.Next() {
		var id int64
		var key sql.NullString
		if err := rows.Scan(&id, &key); err != nil {
			rows.Close()
			return fmt.Errorf("cursor db: written rows: %w", err)
		}
		tail = append(tail, tailRow{id, key.String})
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return fmt.Errorf("cursor db: written rows: %w", err)
	}
	for i, j := 0, len(tail)-1; i < j; i, j = i+1, j-1 {
		tail[i], tail[j] = tail[j], tail[i]
	}
	r.mu.Lock()
	again := r.walkReady
	known := len(r.convs)
	r.walkReady, r.tail, r.walkLast = true, tail, 0
	if n := len(tail); n > 0 {
		r.walkLast = tail[n-1].id
	}
	r.dropIndex()
	if again {
		r.pendingFull, r.reseed = true, true
	}
	r.mu.Unlock()
	if again {
		r.log.Warn("history index dropped", "why", why, "conversations", known)
	}
	return nil
}

// dropIndex forgets every conversation's rows; r.mu is held. Seeds still
// running see the generation move and discard what they read.
func (r *Reader) dropIndex() {
	r.gen++
	r.convs = map[string]*convRows{}
	r.base = r.walkLast
}

// takeTouched hands refresh the conversations written since it last took
// them, and whether the index was dropped meanwhile.
func (r *Reader) takeTouched() (map[string]bool, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	touched, full := r.pending, r.pendingFull
	r.pending, r.pendingFull = map[string]bool{}, false
	return touched, full
}

// putBack returns what a refresh took and could not use.
func (r *Reader) putBack(touched map[string]bool, full bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for id := range touched {
		r.pending[id] = true
	}
	r.pendingFull = r.pendingFull || full
}

// lastKnown is the highest bubble rowid of conv when the index can tell.
func (r *Reader) lastKnown(conv string) (int64, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	e := r.convs[conv]
	if e == nil {
		return 0, r.walkReady && r.base == 0
	}
	r.clock++
	e.used = r.clock
	if len(e.ids) > 0 {
		return e.ids[len(e.ids)-1], true
	}
	return 0, e.seeded || e.from == 0
}

// seed reads the newest rowids of conv into the index unless it has them.
// One seed runs per conversation, on a goroutine of its own under the
// reader's context: ctx only bounds how long this caller waits for it.
func (r *Reader) seed(ctx context.Context, conv string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return errClosed
	}
	if !r.walkReady {
		r.mu.Unlock()
		return errors.New("cursor db: no walk yet")
	}
	e := r.convs[conv]
	if e == nil {
		e = &convRows{from: r.base}
		r.convs[conv] = e
	}
	r.clock++
	e.used = r.clock
	if e.seeded {
		r.mu.Unlock()
		return nil
	}
	call := e.seeding
	if call == nil {
		call = &seedCall{done: make(chan struct{})}
		e.seeding = call
		r.refreshes.Add(1)
		go r.runSeed(conv, e, call, r.gen, r.lookupHook)
	}
	r.mu.Unlock()
	select {
	case <-call.done:
		return call.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *Reader) runSeed(conv string, e *convRows, call *seedCall, gen int, hook func(context.Context, string) error) {
	defer r.refreshes.Done()
	err := r.seedOnce(conv, e, gen, hook)
	r.mu.Lock()
	e.seeding = nil
	e.trim()
	call.err = err
	r.mu.Unlock()
	close(call.done)
}

func (r *Reader) seedOnce(conv string, e *convRows, gen int, hook func(context.Context, string) error) error {
	select {
	case r.slow <- struct{}{}:
	case <-r.life.Done():
		return errClosed
	}
	defer func() { <-r.slow }()
	ctx, cancel := context.WithTimeout(r.life, seedTimeout)
	defer cancel()
	if hook != nil {
		if err := hook(ctx, conv); err != nil {
			return err
		}
	}
	lo := r.m.BubblePrefix + conv + ":"
	// only the key index is read (it holds the rowid; "+rowid" keeps the
	// planner off a walk of the whole table)
	rows, err := r.db.QueryContext(ctx, `SELECT rowid FROM cursorDiskKV WHERE key >= ? AND key < ? ORDER BY +rowid DESC LIMIT ?`, lo, upper(lo), seedMax)
	if err != nil {
		return err
	}
	var found []int64 // newest first
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		found = append(found, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.gen != gen || r.convs[conv] != e {
		return errIndexDropped
	}
	// The seed holds every row from its lowest up to the table's end as it
	// was; the walk holds every row above e.from, which is no higher than
	// that end. Together they hold every row above the lower of the two.
	var floor int64
	if len(found) >= seedMax {
		floor = found[len(found)-1] - 1
	}
	for i := len(found) - 1; i >= 0; i-- {
		e.add(found[i])
	}
	if floor < e.from {
		e.from = floor
	}
	e.seeded = true
	return nil
}

// seedListed seeds the conversations a default list shows, newest first, so
// that the list and the first read of each find their rows in memory.
func (r *Reader) seedListed(ctx context.Context) {
	r.mu.Lock()
	listed := make([]Conversation, 0, len(r.composers))
	for _, c := range r.composers {
		if r.shown(c) {
			listed = append(listed, c)
		}
	}
	r.mu.Unlock()
	sortNewestFirst(listed)
	if len(listed) > DefaultLimit {
		listed = listed[:DefaultLimit]
	}
	for _, c := range listed {
		if ctx.Err() != nil {
			return
		}
		_ = r.seed(ctx, c.ID) // a seed that fails is tried again when the conversation is asked for
	}
}

// candidates are up to n rowids of conv beyond cursor in reading order
// (ascending above it when forward, descending below it otherwise), and the
// rowid above which the index is complete for the conversation.
func (r *Reader) candidates(conv string, forward bool, cursor int64, n int) ([]int64, int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	e := r.convs[conv]
	if e == nil {
		return nil, r.base
	}
	r.clock++
	e.used = r.clock
	ids := e.ids
	if forward {
		i := sort.Search(len(ids), func(i int) bool { return ids[i] > cursor })
		return append([]int64(nil), ids[i:min(i+n, len(ids))]...), e.from
	}
	j := sort.Search(len(ids), func(i int) bool { return ids[i] >= cursor })
	out := make([]int64, 0, min(n, j))
	for k := j - 1; k >= 0 && len(out) < n; k-- {
		out = append(out, ids[k])
	}
	return out, e.from
}

// prune drops rowids whose rows are gone (replaced under a new rowid, or
// deleted).
func (r *Reader) prune(conv string, dead []int64) {
	if len(dead) == 0 {
		return
	}
	gone := make(map[int64]bool, len(dead))
	for _, id := range dead {
		gone[id] = true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	e := r.convs[conv]
	if e == nil {
		return
	}
	kept := e.ids[:0]
	for _, id := range e.ids {
		if !gone[id] {
			kept = append(kept, id)
		}
	}
	e.ids = kept
}

func (r *Reader) isSeeded(conv string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	e := r.convs[conv]
	return e != nil && e.seeded
}

// readIndexed answers a read from the row index. ok false: the index cannot
// (the walk failed, or the window reaches below what the index holds), and
// the caller reads through the key index.
func (r *Reader) readIndexed(ctx context.Context, conv string, opt ReadOptions, limit, scan int) (Page, bool, error) {
	if r.follow(ctx) != nil {
		return Page{}, false, nil
	}
	page, ok, err := r.readWindow(ctx, conv, opt, limit, scan)
	if err != nil || ok {
		return page, ok, err
	}
	if r.isSeeded(conv) || r.seed(ctx, conv) != nil {
		return Page{}, false, nil
	}
	return r.readWindow(ctx, conv, opt, limit, scan)
}

// readWindow fetches the rows of one window by rowid. It stops, like the
// key-index read, at limit bubbles or scan rows.
func (r *Reader) readWindow(ctx context.Context, conv string, opt ReadOptions, limit, scan int) (Page, bool, error) {
	forward := opt.AfterRowID > 0
	cursor, dir := opt.AfterRowID, "ASC"
	if !forward {
		dir = "DESC"
		if cursor = opt.BeforeRowID; cursor <= 0 {
			cursor = int64(^uint64(0) >> 1)
		}
	}
	lo := r.m.BubblePrefix + conv + ":"
	w := window{page: Page{Bubbles: []Bubble{}, NextAfterRowID: opt.AfterRowID}}
	for w.rows < scan && len(w.page.Bubbles) < limit {
		cand, from := r.candidates(conv, forward, cursor, scan-w.rows)
		if forward && cursor < from {
			return Page{}, false, nil
		}
		if len(cand) == 0 {
			if forward || from == 0 {
				break // nothing newer; or the conversation's first row is behind us
			}
			return Page{}, false, nil
		}
		var list strings.Builder
		for i, id := range cand {
			if i > 0 {
				list.WriteByte(',')
			}
			list.WriteString(strconv.FormatInt(id, 10))
		}
		// "+key" keeps the planner on the rowids; the key range leaves out
		// a rowid that now belongs to another key
		rows, err := r.db.QueryContext(ctx, `SELECT rowid, value FROM cursorDiskKV WHERE rowid IN (`+list.String()+`) AND +key >= ? AND +key < ? ORDER BY rowid `+dir, lo, upper(lo))
		if err != nil {
			return Page{}, false, fmt.Errorf("cursor db: read: %w", err)
		}
		var dead []int64
		at, whole, sure := 0, true, true
		for rows.Next() {
			if len(w.page.Bubbles) >= limit {
				whole = false
				break
			}
			var rowID int64
			var raw []byte
			if err := rows.Scan(&rowID, &raw); err != nil {
				sure = false // which row this was is not known
				continue
			}
			for at < len(cand) && cand[at] != rowID {
				dead = append(dead, cand[at])
				at++
			}
			at++
			w.take(rowID, raw)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return Page{}, false, fmt.Errorf("cursor db: read: %w", err)
		}
		if whole && at < len(cand) {
			dead = append(dead, cand[at:]...)
		}
		if sure {
			r.prune(conv, dead)
		}
		if !whole {
			break
		}
		cursor = cand[len(cand)-1]
	}
	return w.finish(opt), true, nil
}

// window collects the rows of one read in the order they were read.
type window struct {
	page       Page
	rows       int
	considered int64 // the last row looked at
	maxSeen    int64
}

func (w *window) take(rowID int64, raw []byte) {
	w.rows++
	w.considered = rowID
	if rowID > w.maxSeen {
		w.maxSeen = rowID
	}
	if b, ok := decodeBubble(rowID, raw); ok {
		w.page.Bubbles = append(w.page.Bubbles, b)
	}
}

func (w *window) finish(opt ReadOptions) Page {
	page := w.page
	if opt.AfterRowID > 0 {
		if w.considered > 0 {
			page.NextAfterRowID = w.considered
		}
		return page
	}
	// newest-first scan: flip to oldest first; the newest row seen is the
	// polling cursor and the oldest one considered is where paging back resumes
	for i, j := 0, len(page.Bubbles)-1; i < j; i, j = i+1, j-1 {
		page.Bubbles[i], page.Bubbles[j] = page.Bubbles[j], page.Bubbles[i]
	}
	page.NextBeforeRowID = w.considered
	if opt.BeforeRowID == 0 {
		page.NextAfterRowID = w.maxSeen
	}
	return page
}
