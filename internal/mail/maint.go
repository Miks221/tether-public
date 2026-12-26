package mail

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Expire ends mail nobody took within expire_days, held mail included, and
// gives back mail whose lease ran out.
func (s *Store) Expire() (int64, error) {
	now := s.ms()
	var n int64
	err := s.tx(func(tx *sql.Tx) error {
		res, err := tx.Exec(`UPDATE messages SET state = 'expired', lease_until = NULL WHERE state IN ('pending','claimed') AND created_at < ?`,
			now-int64(s.lim.ExpireDays)*86400_000)
		if err != nil {
			return err
		}
		n, _ = res.RowsAffected()
		_, err = tx.Exec(`UPDATE messages SET state = 'pending', lease_until = NULL WHERE state = 'claimed' AND lease_until <= ?`, now)
		return err
	})
	if err == nil && n > 0 {
		s.bump()
	}
	return n, err
}

// Purge clears the subject and body of mail older than retention_days,
// overwriting them (secure_delete), and truncates the WAL afterwards.
func (s *Store) Purge() (int64, error) {
	now := s.ms()
	var n int64
	err := s.tx(func(tx *sql.Tx) error {
		res, err := tx.Exec(`UPDATE messages SET subject = NULL, body = NULL, purged_at = ? WHERE purged_at IS NULL AND created_at < ?`,
			now, now-int64(s.lim.RetentionDays)*86400_000)
		if err != nil {
			return err
		}
		n, _ = res.RowsAffected()
		return nil
	})
	if err != nil || n == 0 {
		return n, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		return n, fmt.Errorf("mail: truncate the WAL: %w", err)
	}
	return n, nil
}

// Backup copies the database into the backup directory (VACUUM INTO, mode
// 0600) under today's name and keeps the newest Backups copies.
func (s *Store) Backup() (string, error) {
	return s.backupNow(s.now().In(s.loc).Format("20060102"))
}

func (s *Store) backupNow(tag string) (string, error) {
	dir := s.st.BackupDir
	if dir == "" {
		dir = filepath.Join(filepath.Dir(s.path), "backup")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("mail: backup: %w", err)
	}
	dst := filepath.Join(dir, "mail-"+tag+".db")
	tmp := dst + ".tmp"
	_ = os.Remove(tmp)
	s.mu.Lock()
	_, err := s.db.Exec(`VACUUM INTO ?`, tmp)
	s.mu.Unlock()
	if err != nil {
		os.Remove(tmp)
		return "", fmt.Errorf("mail: backup: %w", err)
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		os.Remove(tmp)
		return "", fmt.Errorf("mail: backup: %w", err)
	}
	// a backup is dated by the store's clock: copies are compared by it
	if now := s.now(); os.Chtimes(tmp, now, now) != nil {
		os.Remove(tmp)
		return "", fmt.Errorf("mail: backup: could not date %s", filepath.Base(dst))
	}
	if err := os.Rename(tmp, dst); err != nil {
		os.Remove(tmp)
		return "", fmt.Errorf("mail: backup: %w", err)
	}
	return dst, s.pruneBackups(dir)
}

func (s *Store) pruneBackups(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("mail: backup: %w", err)
	}
	var days []string // of the daily backups, oldest first
	for _, e := range entries {
		if d, ok := backupDay(e.Name()); ok {
			days = append(days, d)
		}
	}
	sort.Strings(days)
	keep := max(s.st.Backups, 1)
	for len(days) > keep {
		if err := os.Remove(filepath.Join(dir, "mail-"+days[0]+".db")); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("mail: backup: %w", err)
		}
		days = days[1:]
	}
	// the copy made before a schema upgrade counts by the day it was made:
	// it goes at a later day's rotation once no daily backup kept is from an
	// earlier day and it is a day old. So a rollback has at least a day (the
	// backup right after the upgrade rewrites that day's, and may fall after
	// midnight), and with three or more kept it goes together with the daily
	// backup of the day before the upgrade
	pre := filepath.Join(dir, "mail-pre-migrate.db")
	fi, err := os.Stat(pre)
	if err != nil || len(days) == 0 {
		return nil
	}
	now := s.now()
	made, today := fi.ModTime().In(s.loc).Format("20060102"), now.In(s.loc).Format("20060102")
	if made < today && made <= days[0] && !now.Before(fi.ModTime().Add(24*time.Hour)) {
		if err := os.Remove(pre); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("mail: backup: %w", err)
		}
	}
	return nil
}

// backupDay is the day (YYYYMMDD) in a daily backup's name.
func backupDay(name string) (string, bool) {
	d, ok := strings.CutPrefix(name, "mail-")
	if !ok {
		return "", false
	}
	if d, ok = strings.CutSuffix(d, ".db"); !ok || len(d) != 8 {
		return "", false
	}
	for _, c := range d {
		if c < '0' || c > '9' {
			return "", false
		}
	}
	return d, true
}

// Maintain runs the periodic work until ctx ends: expiry every minute,
// purge and the daily backup once a day (and at the start).
func (s *Store) Maintain(ctx context.Context, logf func(msg string, args ...any)) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	lastDay := ""
	for {
		if _, err := s.Expire(); err != nil {
			logf("mail expiry failed", "err", err.Error())
		}
		if day := s.day(s.now()); day != lastDay {
			lastDay = day
			if _, err := s.Purge(); err != nil {
				logf("mail purge failed", "err", err.Error())
			}
			if _, err := s.Backup(); err != nil {
				logf("mail backup failed", "err", err.Error())
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Status is tether mailbox status.
type Status struct {
	Participants int            `json:"participants"`
	Messages     map[string]int `json:"messages"` // by state
	Held         int            `json:"held"`
	OwnerHeld    int            `json:"owner_held"`
	UsedBytes    int64          `json:"used_bytes"`
	MaxBytes     int64          `json:"max_bytes"`
	Paused       bool           `json:"paused"`
	Wakes        []WakeStatus   `json:"wakes"`
}

// WakeStatus is a cloud participant's webhook state.
type WakeStatus struct {
	Participant string `json:"participant"`
	State       string `json:"state"`
	LastStatus  string `json:"last_status,omitempty"`
	WakesToday  int    `json:"wakes_today"`
	QuotaFull   bool   `json:"quota_full"`
}

// Status reports counts only.
func (s *Store) Status() (Status, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := Status{Messages: map[string]int{}, MaxBytes: s.st.MaxBytes, Wakes: []WakeStatus{}}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM participants WHERE removed_at IS NULL`).Scan(&st.Participants); err != nil {
		return st, err
	}
	rows, err := s.db.Query(`SELECT state, COUNT(*) FROM messages GROUP BY state`)
	if err != nil {
		return st, err
	}
	for rows.Next() {
		var k string
		var n int
		if err := rows.Scan(&k, &n); err != nil {
			rows.Close()
			return st, err
		}
		st.Messages[k] = n
	}
	rows.Close()
	if err := s.db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(owner_hold = 2), 0) FROM messages WHERE held = 1 AND state = 'pending'`).Scan(&st.Held, &st.OwnerHeld); err != nil {
		return st, err
	}
	if st.UsedBytes, err = usedBytes(s.db); err != nil {
		return st, err
	}
	p, err := getSetting(s.db, "paused")
	if err != nil {
		return st, err
	}
	st.Paused = p == "1"
	day := s.day(s.now())
	wrows, err := s.db.Query(`SELECT p.name, COALESCE(w.state, 'idle'), COALESCE(w.last_status, ''), COALESCE(c.wakes, 0)
	    FROM participants p LEFT JOIN wake w ON w.participant = p.name LEFT JOIN counters c ON c.participant = p.name AND c.day = ?
	    WHERE p.kind = 'cloud' AND p.removed_at IS NULL ORDER BY p.name`, day)
	if err != nil {
		return st, err
	}
	defer wrows.Close()
	for wrows.Next() {
		var w WakeStatus
		if err := wrows.Scan(&w.Participant, &w.State, &w.LastStatus, &w.WakesToday); err != nil {
			return st, err
		}
		if !s.hasWeb(w.Participant) {
			continue
		}
		w.QuotaFull = w.WakesToday >= s.lim.WakesPerDay
		st.Wakes = append(st.Wakes, w)
	}
	return st, wrows.Err()
}

// Record is a message's envelope: who, when, where it stands; no content.
type Record struct {
	ID          string `json:"id"`
	Thread      string `json:"thread"`
	ReplyTo     string `json:"reply_to,omitempty"`
	From        string `json:"from"`
	To          string `json:"to"`
	Origin      string `json:"origin"`
	State       string `json:"state"`
	Held        bool   `json:"held"`
	OwnerHold   int    `json:"owner_hold"`
	ReleasedVia string `json:"released_via,omitempty"`
	Hop         int    `json:"hop"`
	Bytes       int    `json:"bytes"`
	Created     int64  `json:"created"`
	Purged      bool   `json:"purged"`
	Subject     string `json:"subject,omitempty"` // tether mailbox show only
	Body        string `json:"body,omitempty"`    // tether mailbox show only
}

const recordCols = `id, thread, COALESCE(reply_to, ''), from_name, to_name, origin, state, held, owner_hold, COALESCE(released_via, ''), hop, body_bytes, created_at, purged_at IS NOT NULL`

func scanRecord(row interface{ Scan(...any) error }, extra ...any) (Record, error) {
	var r Record
	dst := append([]any{&r.ID, &r.Thread, &r.ReplyTo, &r.From, &r.To, &r.Origin, &r.State, &r.Held, &r.OwnerHold, &r.ReleasedVia, &r.Hop, &r.Bytes, &r.Created, &r.Purged}, extra...)
	return r, row.Scan(dst...)
}

// Log lists the newest limit envelopes.
func (s *Store) Log(limit int) ([]Record, error) {
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT `+recordCols+` FROM messages ORDER BY created_at DESC, id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Record{}
	for rows.Next() {
		r, err := scanRecord(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Show returns one message with its subject and body (until purged).
func (s *Store) Show(id string) (Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var subject, body sql.NullString
	r, err := scanRecord(s.db.QueryRow(`SELECT `+recordCols+`, subject, body FROM messages WHERE id = ?`, id), &subject, &body)
	if errors.Is(err, sql.ErrNoRows) {
		return r, ErrUnknown
	}
	r.Subject, r.Body = subject.String, body.String
	return r, err
}
