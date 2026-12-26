// Package mail is the mailbox (tether mailbox serve): participants, the
// grants between them, the mail and its rules, the MCP tools the
// participants call, the watch and mark endpoints the nodes call, the
// webhook wakes and the admin entry. It runs as its own role on a unix
// socket and links nothing of the node (deps_test.go).
package mail

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite" // pure-Go driver, registered as "sqlite"

	"github.com/Miks221/tether-public/internal/config"
)

// Options are the store's knobs besides the configuration; tests set Now.
type Options struct {
	Now func() time.Time
	// Webhook says which participants have a webhook (for peers).
	Webhook func(name string) bool
}

// Store is the mailbox's database and the in-memory state around it: the
// version every change bumps (for the waits and the watch long poll) and
// who is waiting where (for "someone is waiting").
type Store struct {
	path   string
	db     *sql.DB
	lim    config.MailboxLimits
	st     config.MailboxStore
	loc    *time.Location
	now    func() time.Time
	hasWeb func(string) bool
	boot   string // tells a restarted mailbox's cursors apart

	mu sync.Mutex // serialises every database operation

	nmu     sync.Mutex
	version uint64
	changed chan struct{}
	waits   map[waitKey]*waitEntry

	kick chan struct{} // the webhook worker looks again (wake.go)
}

type waitKey struct {
	who   string
	scope string // "inbox" or a thread id
}

type waitEntry struct {
	active int
	until  time.Time // after the last wait ended, it still counts until then
}

// waitGrace is how long a wait still counts after it ended, so that a
// caller waiting again right away leaves no gap for a confirmation.
const waitGrace = 20 * time.Second

const schemaVersion = 1

var schema = []string{
	`CREATE TABLE participants(name TEXT PRIMARY KEY, kind TEXT NOT NULL CHECK(kind IN ('cloud','seat')),
	  host TEXT CHECK(host IN ('kiro','cursor','codex')), intro TEXT NOT NULL, key_sha256 TEXT NOT NULL UNIQUE,
	  created_at INTEGER NOT NULL, removed_at INTEGER, last_seen INTEGER)`,
	`CREATE TABLE grants(from_name TEXT NOT NULL, to_name TEXT NOT NULL, created_at INTEGER NOT NULL, PRIMARY KEY(from_name, to_name))`,
	`CREATE TABLE messages(id TEXT PRIMARY KEY, thread TEXT NOT NULL, reply_to TEXT,
	  from_name TEXT NOT NULL, to_name TEXT NOT NULL, origin TEXT NOT NULL CHECK(origin IN ('seat','cloud')),
	  subject TEXT, body TEXT, body_bytes INTEGER NOT NULL, filtered INTEGER NOT NULL, hop INTEGER NOT NULL,
	  held INTEGER NOT NULL, state TEXT NOT NULL CHECK(state IN ('pending','claimed','done','expired')),
	  lease_until INTEGER, created_at INTEGER NOT NULL, first_delivered_at INTEGER, delivered_at INTEGER,
	  wakes INTEGER NOT NULL DEFAULT 0,
	  released_via TEXT CHECK(released_via IN ('confirm','admin','reply')), released_at INTEGER,
	  owner_hold INTEGER NOT NULL DEFAULT 0 CHECK(owner_hold IN (0,1,2)), owner_req TEXT,
	  done_at INTEGER, purged_at INTEGER)`,
	`CREATE INDEX messages_inbox ON messages(to_name, state, held, created_at)`,
	`CREATE INDEX messages_thread ON messages(thread, created_at)`,
	`CREATE INDEX messages_delivered ON messages(to_name, delivered_at)`,
	`CREATE INDEX messages_reply ON messages(reply_to, released_via)`,
	`CREATE TABLE watch_tokens(machine TEXT PRIMARY KEY, token_sha256 TEXT NOT NULL UNIQUE, created_at INTEGER NOT NULL, last_seen INTEGER)`,
	`CREATE TABLE watch_seats(seat TEXT PRIMARY KEY REFERENCES participants(name), machine TEXT NOT NULL REFERENCES watch_tokens(machine))`,
	`CREATE TABLE wake(participant TEXT PRIMARY KEY, state TEXT NOT NULL, sent_at INTEGER, last_status TEXT)`,
	`CREATE TABLE counters(participant TEXT NOT NULL, day TEXT NOT NULL, sends INTEGER NOT NULL DEFAULT 0,
	  bytes INTEGER NOT NULL DEFAULT 0, wakes INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(participant, day))`,
	`CREATE TABLE settings(key TEXT PRIMARY KEY, value TEXT NOT NULL)`,
}

// Open opens (creating) the database at st.Path, mode 0600. A database of
// an older schema is backed up before it is upgraded.
func Open(st config.MailboxStore, lim config.MailboxLimits, opt Options) (*Store, error) {
	loc, err := time.LoadLocation(lim.Timezone)
	if err != nil {
		return nil, fmt.Errorf("mail: timezone: %w", err)
	}
	if opt.Now == nil {
		opt.Now = time.Now
	}
	if opt.Webhook == nil {
		opt.Webhook = func(string) bool { return false }
	}
	if err := os.MkdirAll(filepath.Dir(st.Path), 0o700); err != nil {
		return nil, fmt.Errorf("mail: %w", err)
	}
	f, err := os.OpenFile(st.Path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("mail: %w", err)
	}
	f.Close()
	db, err := sql.Open("sqlite", fileURI(st.Path)+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=secure_delete(1)&_pragma=synchronous(NORMAL)")
	if err != nil {
		return nil, fmt.Errorf("mail: open %s: %w", st.Path, err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	s := &Store{
		path: st.Path, db: db, lim: lim, st: st, loc: loc, now: opt.Now, hasWeb: opt.Webhook,
		boot: newMessageID(opt.Now())[2:12], changed: make(chan struct{}), waits: map[waitKey]*waitEntry{}, kick: make(chan struct{}, 1),
	}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	for _, p := range []string{st.Path, st.Path + "-wal", st.Path + "-shm"} {
		if _, err := os.Stat(p); err == nil {
			_ = os.Chmod(p, 0o600)
		}
	}
	return s, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

func (s *Store) migrate() error {
	var v int
	if err := s.db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		return fmt.Errorf("mail: read the schema version: %w", err)
	}
	switch {
	case v == schemaVersion:
		return nil
	case v > schemaVersion:
		return fmt.Errorf("mail: the database is of a newer schema (%d) than this tether (%d)", v, schemaVersion)
	case v > 0:
		if _, err := s.backupNow("pre-migrate"); err != nil {
			return fmt.Errorf("mail: back up before upgrading the schema: %w", err)
		}
	}
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("mail: %w", err)
	}
	defer tx.Rollback()
	for _, q := range schema {
		if _, err := tx.Exec(q); err != nil {
			return fmt.Errorf("mail: create the schema: %w", err)
		}
	}
	if _, err := tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, schemaVersion)); err != nil {
		return fmt.Errorf("mail: %w", err)
	}
	return tx.Commit()
}

// fileURI turns an absolute path into an SQLite file: URI.
func fileURI(path string) string {
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	p := filepath.ToSlash(path)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	var b strings.Builder
	b.WriteString("file:")
	for i := 0; i < len(p); i++ {
		c := p[i]
		if c == '?' || c == '#' || c == '%' || c < 0x20 || c >= 0x7f {
			fmt.Fprintf(&b, "%%%02X", c)
			continue
		}
		b.WriteByte(c)
	}
	return b.String()
}

// ms is the store's clock in unix milliseconds.
func (s *Store) ms() int64 { return s.now().UnixMilli() }

// day is the day in the mailbox's time zone that a daily limit counts in.
func (s *Store) day(t time.Time) string { return t.In(s.loc).Format("2006-01-02") }

// tx runs fn in a transaction under the store's lock.
func (s *Store) tx(fn func(*sql.Tx) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.txLocked(fn)
}

func (s *Store) txLocked(fn func(*sql.Tx) error) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("mail: %w", err)
	}
	if err := fn(tx); err != nil {
		tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("mail: %w", err)
	}
	return nil
}

// bump tells every wait and long poll that something changed.
func (s *Store) bump() {
	s.nmu.Lock()
	s.version++
	close(s.changed)
	s.changed = make(chan struct{})
	s.nmu.Unlock()
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

// subscribe returns the current version and a channel closed at the next
// change.
func (s *Store) subscribe() (uint64, <-chan struct{}) {
	s.nmu.Lock()
	defer s.nmu.Unlock()
	return s.version, s.changed
}

// cursor is the watch cursor of version v.
func (s *Store) cursor(v uint64) string { return fmt.Sprintf("%s:%d", s.boot, v) }

// waitStart records that who waits in scope; the returned func ends it.
func (s *Store) waitStart(who, scope string) func() {
	k := waitKey{who, scope}
	s.nmu.Lock()
	e := s.waits[k]
	if e == nil {
		e = &waitEntry{}
		s.waits[k] = e
	}
	e.active++
	s.nmu.Unlock()
	s.bump()
	return func() {
		s.nmu.Lock()
		e.active--
		if e.active == 0 {
			e.until = s.now().Add(waitGrace)
		}
		s.nmu.Unlock()
		s.bump()
		time.AfterFunc(waitGrace+50*time.Millisecond, s.dropWaits)
	}
}

// dropWaits forgets waits whose grace is over, and tells the long polls.
func (s *Store) dropWaits() {
	now := s.now()
	dropped := false
	s.nmu.Lock()
	for k, e := range s.waits {
		if e.active == 0 && !now.Before(e.until) {
			delete(s.waits, k)
			dropped = true
		}
	}
	s.nmu.Unlock()
	if dropped {
		s.bump()
	}
}

// waiting: who waits (or waited within the grace) in scope.
func (s *Store) waiting(who, scope string) bool {
	s.nmu.Lock()
	defer s.nmu.Unlock()
	e := s.waits[waitKey{who, scope}]
	return e != nil && (e.active > 0 || s.now().Before(e.until))
}

// querier is a *sql.DB or the *sql.Tx in progress. With one connection, a
// query inside a transaction must go through the transaction.
type querier interface {
	QueryRow(string, ...any) *sql.Row
}

// usedBytes is the database's size without its free pages.
func usedBytes(q querier) (int64, error) {
	var pages, free, size int64
	for qs, dst := range map[string]*int64{`PRAGMA page_count`: &pages, `PRAGMA freelist_count`: &free, `PRAGMA page_size`: &size} {
		if err := q.QueryRow(qs).Scan(dst); err != nil {
			return 0, fmt.Errorf("mail: %w", err)
		}
	}
	return (pages - free) * size, nil
}

func getSetting(q querier, key string) (string, error) {
	var v string
	err := q.QueryRow(`SELECT value FROM settings WHERE key = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

// Paused reports whether send is refused (tether mailbox pause).
func (s *Store) Paused() (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, err := getSetting(s.db, "paused")
	return v == "1", err
}

// SetPaused pauses or resumes send.
func (s *Store) SetPaused(p bool) error {
	v := "0"
	if p {
		v = "1"
	}
	err := s.tx(func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO settings(key, value) VALUES('paused', ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, v)
		return err
	})
	s.bump()
	return err
}

// waitFor runs check until it reports done, the wait is over, ctx ends or
// still says the caller's key is no longer valid. check runs with the
// store unlocked; it returns done when it has something to hand over.
func (s *Store) waitFor(ctx context.Context, wait time.Duration, still func() bool, check func() (bool, error)) error {
	var timer <-chan time.Time
	if wait > 0 {
		t := time.NewTimer(wait)
		defer t.Stop()
		timer = t.C
	}
	for {
		_, ch := s.subscribe()
		done, err := check()
		if err != nil || done || wait <= 0 {
			return err
		}
		select {
		case <-ch:
			if still != nil && !still() {
				return ErrRevoked
			}
		case <-timer:
			_, err := check()
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}
