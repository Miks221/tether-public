package mail

import (
	"database/sql"
	"errors"
	"time"
	"unicode/utf8"
)

// SendInput is the send tool's arguments.
type SendInput struct {
	To      string `json:"to,omitempty"`
	ReplyTo string `json:"reply_to,omitempty"`
	Subject string `json:"subject"`
	Body    string `json:"body"`
}

// SendResult is the send tool's answer.
type SendResult struct {
	ID     string `json:"id"`
	Thread string `json:"thread"`
	Hop    int    `json:"hop"`
}

// hopWindow: mail handed to a sender this recently raises the hop count of
// what it sends next, whatever thread it sends in.
const hopWindow = 30 * time.Minute

type origMessage struct {
	id, thread, from, to string
	hop                  int
	firstDelivered       sql.NullInt64
}

// Send stores a message from participant from. Who sends is the key's
// owner; the input names no sender.
func (s *Store) Send(from string, in SendInput) (SendResult, error) {
	return s.SendAs(from, "", in)
}

// SendAs is Send for a caller that showed the key hashing to keyHash: the
// message is stored only if that is still from's key when it is written.
func (s *Store) SendAs(from, keyHash string, in SendInput) (SendResult, error) {
	if !utf8.ValidString(in.Subject) || !utf8.ValidString(in.Body) {
		return SendResult{}, refuse(CodeBadRequest, "subject and body must be UTF-8 text")
	}
	subject, n1 := Clean(in.Subject)
	body, n2 := Clean(in.Body)
	if rule := SecretShape(subject); rule != "" {
		return SendResult{}, refuse(CodeRefusedSecret, "the subject looks like a key or token ("+rule+"); nothing was stored")
	}
	if rule := SecretShape(body); rule != "" {
		return SendResult{}, refuse(CodeRefusedSecret, "the body looks like a key or token ("+rule+"); nothing was stored")
	}
	if utf8.RuneCountInString(subject) > s.lim.SubjectChars || len(body) > s.lim.BodyBytes {
		return SendResult{}, refuse(CodeTooLarge, "the subject is at most "+itoa(s.lim.SubjectChars)+" characters and the body at most "+itoa(s.lim.BodyBytes)+" bytes")
	}
	if body == "" {
		return SendResult{}, refuse(CodeBadRequest, "the body is empty")
	}
	if in.ReplyTo == "" && in.To == "" {
		return SendResult{}, refuse(CodeBadRequest, "name the recipient (to) or the message replied to (reply_to)")
	}
	if in.ReplyTo != "" && !ValidMessageID(in.ReplyTo) || in.To != "" && !ValidName(in.To) {
		return SendResult{}, refuse(CodeBadRequest, "to is a participant's name and reply_to a message id")
	}
	now := s.now()
	var res SendResult
	err := s.tx(func(tx *sql.Tx) error {
		paused, err := getSetting(tx, "paused")
		if err != nil {
			return err
		}
		if paused == "1" {
			return refuse(CodePaused, "the mailbox is paused; reading and ack still work")
		}
		if err := keyStill(tx, from, keyHash); err != nil {
			return err
		}
		sender, err := activeParticipant(tx, from)
		if err != nil {
			return refuse(CodeNotAllowed, "not allowed")
		}
		to, thread, baseHop, free := in.To, "", 0, false
		var replyTo any
		if in.ReplyTo != "" {
			var o origMessage
			err := tx.QueryRow(`SELECT id, thread, from_name, to_name, hop, first_delivered_at FROM messages WHERE id = ? AND to_name = ?`, in.ReplyTo, from).
				Scan(&o.id, &o.thread, &o.from, &o.to, &o.hop, &o.firstDelivered)
			if errors.Is(err, sql.ErrNoRows) {
				return refuse(CodeNotAllowed, "not allowed")
			}
			if err != nil {
				return err
			}
			if in.To != "" && in.To != o.from {
				return refuse(CodeBadRequest, "a reply goes to the sender of the message it replies to")
			}
			to, thread, baseHop, replyTo = o.from, o.thread, o.hop, o.id
			if o.firstDelivered.Valid && now.UnixMilli()-o.firstDelivered.Int64 < int64(s.lim.ReplyGrantHours)*3600_000 {
				if free, err = hasGrant(tx, o.from, o.to); err != nil {
					return err
				}
			}
		}
		recipient, err := activeParticipant(tx, to)
		if err != nil || to == from {
			return refuse(CodeNotAllowed, "not allowed")
		}
		if !free {
			ok, err := hasGrant(tx, from, to)
			if err != nil {
				return err
			}
			if !ok {
				return refuse(CodeNotAllowed, "not allowed")
			}
		}
		var recent sql.NullInt64
		if err := tx.QueryRow(`SELECT MAX(hop) FROM messages WHERE to_name = ? AND delivered_at >= ?`, from, now.Add(-hopWindow).UnixMilli()).Scan(&recent); err != nil {
			return err
		}
		hop := max(baseHop, int(recent.Int64)) + 1
		if hop > s.lim.MaxHops {
			return refuse(CodeHopLimit, "this conversation has gone back and forth "+itoa(s.lim.MaxHops)+" times; stop and ask the owner")
		}
		day := s.day(now)
		var sends int
		var bytes int64
		err = tx.QueryRow(`SELECT sends, bytes FROM counters WHERE participant = ? AND day = ?`, from, day).Scan(&sends, &bytes)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		size := int64(len(subject) + len(body))
		if sends+1 > s.lim.SendsPerDay || bytes+size > s.lim.BytesPerDay {
			return refuse(CodeQuotaExceeded, "today's sending allowance is used up")
		}
		used, err := usedBytes(tx)
		if err != nil {
			return err
		}
		if used >= s.st.MaxBytes {
			return refuse(CodeMailboxFull, "the mailbox is full; tell the owner")
		}
		origin, err := s.originLocked(tx, sender, now)
		if err != nil {
			return err
		}
		held := 0
		if origin == KindCloud && recipient.Kind == KindSeat {
			held = 1
		}
		id := newMessageID(now)
		if thread == "" {
			thread = id
		}
		if _, err := tx.Exec(`INSERT INTO messages(id, thread, reply_to, from_name, to_name, origin, subject, body, body_bytes, filtered, hop, held, state, created_at)
		    VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'pending', ?)`,
			id, thread, replyTo, from, to, origin, subject, body, len(body), n1+n2, hop, held, now.UnixMilli()); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO counters(participant, day, sends, bytes) VALUES(?, ?, 1, ?)
		    ON CONFLICT(participant, day) DO UPDATE SET sends = sends + 1, bytes = bytes + excluded.bytes`, from, day, size); err != nil {
			return err
		}
		res = SendResult{ID: id, Thread: thread, Hop: hop}
		return nil
	})
	if err != nil {
		return SendResult{}, err
	}
	s.bump()
	return res, nil
}

// originLocked: cloud for a cloud participant, for a seat under no watch
// token, and for a seat whose machine was handed cloud mail within
// taint_hours; seat otherwise.
func (s *Store) originLocked(tx *sql.Tx, sender Participant, now time.Time) (string, error) {
	if sender.Kind == KindCloud {
		return KindCloud, nil
	}
	var machine string
	err := tx.QueryRow(`SELECT machine FROM watch_seats WHERE seat = ?`, sender.Name).Scan(&machine)
	if errors.Is(err, sql.ErrNoRows) {
		return KindCloud, nil
	}
	if err != nil {
		return "", err
	}
	var tainted bool
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM messages m JOIN watch_seats w ON w.seat = m.to_name
	    WHERE w.machine = ? AND m.origin = 'cloud' AND m.delivered_at >= ?)`, machine, now.Add(-time.Duration(s.lim.TaintHours)*time.Hour).UnixMilli()).Scan(&tainted)
	if err != nil {
		return "", err
	}
	if tainted {
		return KindCloud, nil
	}
	return KindSeat, nil
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	neg := n < 0
	if neg {
		n = -n
	}
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}
