package moltendb

import (
	"context"
	"regexp"
)

// heldTurnID is a turn id the daemon may name. It is a key suffix, not a path.
var heldTurnID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$`)

// HeldPreview is the text of a turn the daemon is holding for sessionID,
// read from the session store. Missing, undecodable, too large, or not a
// user message is empty. The store is opened the same way as a conversation
// read: directories and the file are not followed when they are links, and
// one value stays within the reader's limit. The text is not logged.
func (r *Reader) HeldPreview(ctx context.Context, sessionID, turnID string) string {
	text, _ := r.HeldTurn(ctx, sessionID, turnID)
	return text
}

// HeldTurn is HeldPreview and whether the store holds a record for the turn
// at all. The daemon also queues turns of its own, such as the wake-up when
// a background command ends; those have no record. A store that cannot be
// read, or a layout without held turns, counts as held.
func (r *Reader) HeldTurn(ctx context.Context, sessionID, turnID string) (text string, held bool) {
	h := r.l.HeldTurn
	if h.Prefix == "" {
		return "", true
	}
	if !validID(sessionID) || !heldTurnID.MatchString(turnID) {
		return "", true
	}
	s, err := r.acquire(ctx, sessionID)
	if err != nil {
		return "", true
	}
	defer r.release(s)
	v, size, found, err := s.value(ctx, r.l.BlockTable, h.Prefix+turnID, r.lim.value)
	if err != nil {
		return "", true
	}
	if !found {
		return "", false
	}
	if size > r.lim.value || len(v) == 0 {
		return "", true
	}
	text, ok := heldText(r.l, v)
	if !ok {
		return "", true
	}
	return text, true
}

// heldText is the user text wrapped in a held-turn value. Other fields of
// the request, including attached context, are not taken.
func heldText(l Layout, b []byte) (string, bool) {
	h := l.HeldTurn
	action := messageField(b, h.Action)
	userAction := messageField(action, h.UserAction)
	user := messageField(userAction, h.UserMessage)
	if user == nil {
		return "", false
	}
	_, line, shown, err := decodeUser(l.Turn, user)
	if err != nil || !shown {
		return "", false
	}
	return line.Text, true
}

// messageField is the first length-delimited field num of b, or nil.
func messageField(b []byte, num int) []byte {
	if num == 0 || len(b) == 0 {
		return nil
	}
	budget := maxFields
	var got []byte
	if fields(b, &budget, func(fl field) {
		if got == nil && fl.bytes && is(fl, num) {
			got = fl.v
		}
	}) != nil {
		return nil
	}
	return got
}
