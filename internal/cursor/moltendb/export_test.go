package moltendb

import (
	"context"
	"time"

	"github.com/Miks221/tether-public/internal/cursor/db"
)

func SetBudget(r *Reader, n int64)          { r.lim.budget = n }
func SetIdle(r *Reader, d time.Duration)    { r.lim.idle = d }
func SetTranscriptLimit(r *Reader, n int64) { r.lim.transcript = n }
func SetDBFileLimit(r *Reader, n int64)     { r.lim.dbFile = n }
func DBFileLimit(r *Reader) int64           { return r.lim.dbFile }
func OpenLimit(r *Reader) int               { return r.lim.open }
func OnOpen(r *Reader, f func(path string)) { r.onOpen = f }
func OpenSessions(r *Reader) int            { return r.openSessions() }

// OpenPools is how many session databases are open, cached or in use.
func OpenPools(r *Reader) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.pools
}

// Acquire holds a session's database open until release is called.
func Acquire(ctx context.Context, r *Reader, id string) (release func(), err error) {
	s, err := r.acquire(ctx, id)
	if err != nil {
		return nil, err
	}
	return func() { r.release(s) }, nil
}

// StepLines, UserLines and CommandText decode one block, for the fuzz test.
func StepLines(l Layout, b []byte) []db.Bubble {
	lines, _ := decodeStep(&l, b)
	return lines
}

func UserLines(l Layout, b []byte) []db.Bubble {
	id, line, ok, _ := decodeUser(l.Turn, b)
	if !ok {
		return nil
	}
	line.ID = id
	return []db.Bubble{line}
}

func CommandText(l Layout, b []byte) (string, bool) {
	s, err := decodeCommand(l.Turn, b)
	return s, err == nil
}
