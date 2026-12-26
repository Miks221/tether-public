package mail

import (
	"context"
	"database/sql"
	"errors"
	"time"
	"unicode/utf8"
)

// WatchProtocol is the major version of /mail/v1/ (design D14).
const WatchProtocol = 1

// maxWatchItems bounds each seat's pending and held lists.
const maxWatchItems = 20

// WatchItem is a message as the node sees it: never its body; the subject
// (cut short) only for held mail, which the owner is asked about.
type WatchItem struct {
	ID          string `json:"id"`
	Thread      string `json:"thread"`
	From        string `json:"from"`
	Origin      string `json:"origin"`
	Reply       bool   `json:"reply"`
	ReleasedVia string `json:"released_via,omitempty"`
	Fresh       bool   `json:"fresh"`
	Waiting     bool   `json:"waiting"`
	Subject40   string `json:"subject40,omitempty"`
	OwnerHold   int    `json:"owner_hold,omitempty"`
	OwnerReq    string `json:"owner_req,omitempty"`
}

// WatchSeat is one seat of a machine.
type WatchSeat struct {
	Seat      string      `json:"seat"`
	Pending   []WatchItem `json:"pending"`
	Held      []WatchItem `json:"held"`
	More      bool        `json:"more"`
	OwnerHeld int         `json:"owner_held"`
}

// WatchView is GET /mail/v1/watch's answer.
type WatchView struct {
	Protocol int         `json:"protocol"`
	Cursor   string      `json:"cursor"`
	Paused   bool        `json:"paused"`
	Seats    []WatchSeat `json:"seats"`
}

// Watch returns machine's view. When cursor is the current one it first
// waits up to wait for a change (or until ctx ends).
func (s *Store) Watch(ctx context.Context, machine, cursor string, wait time.Duration) (WatchView, error) {
	v, ch := s.subscribe()
	if cursor == s.cursor(v) && wait > 0 {
		t := time.NewTimer(wait)
		select {
		case <-ch:
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return WatchView{}, ctx.Err()
		}
		t.Stop()
	}
	return s.watchView(machine)
}

func (s *Store) watchView(machine string) (WatchView, error) {
	v, _ := s.subscribe()
	view := WatchView{Protocol: WatchProtocol, Cursor: s.cursor(v), Seats: []WatchSeat{}}
	now := s.ms()
	type pendingAsk struct {
		seat, thread string
		item         *WatchItem
	}
	err := s.tx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`UPDATE watch_tokens SET last_seen = ? WHERE machine = ?`, now, machine); err != nil {
			return err
		}
		paused, err := getSetting(tx, "paused")
		if err != nil {
			return err
		}
		view.Paused = paused == "1"
		seats, err := machineSeats(tx, machine)
		if err != nil {
			return err
		}
		for _, seat := range seats {
			ws := WatchSeat{Seat: seat, Pending: []WatchItem{}, Held: []WatchItem{}}
			rows, err := tx.Query(`SELECT id, thread, from_name, origin, reply_to IS NOT NULL, COALESCE(released_via, ''), first_delivered_at IS NULL
			    FROM messages WHERE to_name = ? AND held = 0 AND (state = 'pending' OR (state = 'claimed' AND lease_until <= ?))
			    ORDER BY first_delivered_at IS NULL DESC, created_at, id LIMIT ?`, seat, now, maxWatchItems)
			if err != nil {
				return err
			}
			for rows.Next() {
				var it WatchItem
				if err := rows.Scan(&it.ID, &it.Thread, &it.From, &it.Origin, &it.Reply, &it.ReleasedVia, &it.Fresh); err != nil {
					rows.Close()
					return err
				}
				it.Waiting = s.waiting(seat, "inbox") || s.waiting(seat, it.Thread)
				ws.Pending = append(ws.Pending, it)
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return err
			}
			rows, err = tx.Query(`SELECT `+rowCols+`, COALESCE(m.owner_req, '') FROM messages m JOIN participants p ON p.name = m.from_name
			    WHERE m.to_name = ? AND m.held = 1 AND m.state = 'pending' AND m.owner_hold IN (0, 1)
			    ORDER BY m.owner_hold DESC, m.created_at, m.id LIMIT ?`, seat, maxWatchItems+1)
			if err != nil {
				return err
			}
			var held []row
			var reqs []string
			for rows.Next() {
				var r row
				var req string
				if err := rows.Scan(&r.ID, &r.Thread, &r.ReplyTo, &r.From, &r.FromKind, &r.To, &r.Origin, &r.Subject, &r.Body,
					&r.Hop, &r.created, &r.Filtered, &r.state, &r.held, &r.leaseUntil, &r.ownerHold, &r.firstDelivered, &req); err != nil {
					rows.Close()
					return err
				}
				held, reqs = append(held, r), append(reqs, req)
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return err
			}
			if len(held) > maxWatchItems {
				held, reqs, ws.More = held[:maxWatchItems], reqs[:maxWatchItems], true
			}
			for i, r := range held {
				it := WatchItem{ID: r.ID, Thread: r.Thread, From: r.From, Origin: r.Origin, Reply: r.ReplyTo != "",
					Fresh: !r.firstDelivered.Valid, Subject40: cut(oneLine(r.Subject), 40), OwnerHold: r.ownerHold, OwnerReq: reqs[i]}
				if s.waiting(seat, r.Thread) {
					ok, err := s.exceptionLocked(tx, r, seat, now)
					if err != nil {
						return err
					}
					it.Waiting = ok
				}
				ws.Held = append(ws.Held, it)
			}
			if err := tx.QueryRow(`SELECT COUNT(*) FROM messages WHERE to_name = ? AND held = 1 AND state = 'pending' AND owner_hold = 2`, seat).Scan(&ws.OwnerHeld); err != nil {
				return err
			}
			view.Seats = append(view.Seats, ws)
		}
		return nil
	})
	if err != nil {
		return WatchView{}, err
	}
	return view, nil
}

// Mark results.
const (
	MarkReleased = "released"
	MarkMarked   = "marked"
	MarkCleared  = "cleared"
	MarkRefused  = "refused"
	MarkGone     = "gone"
)

// Mark actions.
const (
	ActionRelease = "release"
	ActionAwait   = "await"
	ActionHold    = "hold"
	ActionClear   = "clear"
)

// Mark applies action, on behalf of confirmation request req, to each of
// ids that is held mail to one of machine's seats, and answers per id. A
// message that is not held, does not exist or is not the machine's is
// "gone" (nothing tells which). A request whose client gave up before it
// was run is not run.
func (s *Store) Mark(ctx context.Context, machine, action, req string, ids []string) (map[string]string, error) {
	switch action {
	case ActionRelease, ActionAwait, ActionHold, ActionClear:
	default:
		return nil, refuse(CodeBadRequest, "action is release, await, hold or clear")
	}
	if !ValidReq(req) {
		return nil, refuse(CodeBadRequest, "req is the confirmation request's id")
	}
	if len(ids) == 0 || len(ids) > 50 {
		return nil, refuse(CodeBadRequest, "ids holds 1-50 message ids")
	}
	now := s.ms()
	out := make(map[string]string, len(ids))
	changed := false
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	err := s.txLocked(func(tx *sql.Tx) error {
		seats, err := machineSeats(tx, machine)
		if err != nil {
			return err
		}
		for _, id := range ids {
			var to, state string
			var held bool
			var hold int
			var owner sql.NullString
			err := tx.QueryRow(`SELECT to_name, state, held, owner_hold, owner_req FROM messages WHERE id = ?`, id).Scan(&to, &state, &held, &hold, &owner)
			if errors.Is(err, sql.ErrNoRows) || err == nil && (!held || state != "pending" || !knownSeats(seats, to)) {
				out[id] = MarkGone
				continue
			}
			if err != nil {
				return err
			}
			same := hold == 1 && owner.String == req
			var q string
			var args []any
			res := MarkRefused
			switch action {
			case ActionRelease:
				if hold == 0 || same {
					q, args, res = `UPDATE messages SET held = 0, released_via = 'confirm', released_at = ?, owner_hold = 0, owner_req = NULL WHERE id = ?`, []any{now, id}, MarkReleased
				}
			case ActionAwait:
				switch {
				case hold == 0:
					q, args, res = `UPDATE messages SET owner_hold = 1, owner_req = ? WHERE id = ?`, []any{req, id}, MarkMarked
				case same:
					res = MarkMarked
				}
			case ActionHold:
				q, args, res = `UPDATE messages SET owner_hold = 2, owner_req = NULL WHERE id = ?`, []any{id}, MarkMarked
				if hold == 2 {
					q = ""
				}
			case ActionClear:
				switch {
				case same:
					q, args, res = `UPDATE messages SET owner_hold = 0, owner_req = NULL WHERE id = ?`, []any{id}, MarkCleared
				case hold == 0:
					res = MarkCleared
				}
			}
			if q != "" {
				if _, err := tx.Exec(q, args...); err != nil {
					return err
				}
				changed = true
			}
			out[id] = res
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if changed {
		s.bump() // takes only the notifier's lock
	}
	return out, nil
}

// AdminRelease releases held messages from the mailbox's computer (tether
// mailbox release), the owner's hold included.
func (s *Store) AdminRelease(ids []string) (map[string]string, error) {
	now := s.ms()
	out := make(map[string]string, len(ids))
	err := s.tx(func(tx *sql.Tx) error {
		for _, id := range ids {
			res, err := tx.Exec(`UPDATE messages SET held = 0, released_via = 'admin', released_at = ?, owner_hold = 0, owner_req = NULL
			    WHERE id = ? AND held = 1 AND state = 'pending'`, now, id)
			if err != nil {
				return err
			}
			if k, _ := res.RowsAffected(); k == 1 {
				out[id] = MarkReleased
			} else {
				out[id] = MarkGone
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.bump()
	return out, nil
}

func oneLine(s string) string {
	b := []rune(s)
	for i, r := range b {
		if r == '\n' || r == '\t' {
			b[i] = ' '
		}
	}
	return string(b)
}

// cut returns at most n characters of s.
func cut(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}
