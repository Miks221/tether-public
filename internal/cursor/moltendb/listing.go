package moltendb

import (
	"context"
	"encoding/json"
	"strings"
)

// SessionTitle is the title in one session's meta.json. A missing record,
// another schema, or an id that is not a session id is empty. The title is
// not logged.
func (r *Reader) SessionTitle(ctx context.Context, id string) string {
	if r == nil || !validID(id) || ctx.Err() != nil {
		return ""
	}
	ent, ok := r.meta(r.sessionsDir(), id, nil)
	if !ok {
		return ""
	}
	return ent.s.Title
}

// sessionListTitle is the title Cursor keeps in the session store for the
// sidebar when meta.json does not have one yet.
func (r *Reader) sessionListTitle(ctx context.Context, id string) string {
	name := r.l.Meta.Title
	if name == "" || r.l.SessionListKey == "" || r.l.RecordTable == "" {
		return ""
	}
	s, err := r.acquire(ctx, id)
	if err != nil {
		return ""
	}
	defer r.release(s)
	var title string
	if json.Unmarshal(s.listing(ctx)[name], &title) != nil {
		return ""
	}
	return strings.TrimSpace(title)
}

// SessionModel is the model id in the session's listing record, when the
// layout names that field and the store has it. The bytes of the record are
// not returned.
func (r *Reader) SessionModel(ctx context.Context, id string) string {
	name := r.l.ListingModel
	if name == "" || r.l.SessionListKey == "" || r.l.RecordTable == "" {
		return ""
	}
	s, err := r.acquire(ctx, id)
	if err != nil {
		return ""
	}
	defer r.release(s)
	var model string
	if json.Unmarshal(s.listing(ctx)[name], &model) != nil {
		return ""
	}
	return strings.TrimSpace(model)
}

// listingUnread is the unread flag of the session's sidebar listing; nil
// when the layout has no listing or the record has no bool there.
func (s *sessionDB) listingUnread(ctx context.Context) *bool {
	name := s.r.l.Meta.Unread
	if name == "" || s.r.l.SessionListKey == "" || s.r.l.RecordTable == "" {
		return nil
	}
	var v *bool
	_ = json.Unmarshal(s.listing(ctx)[name], &v) // null or another type leaves it unknown
	return v
}

// listing is the session's sidebar listing record by field; nil when it is
// missing or not a JSON object.
func (s *sessionDB) listing(ctx context.Context) map[string]json.RawMessage {
	qctx, cancel := context.WithTimeout(ctx, s.r.lim.query)
	defer cancel()
	var raw []byte
	err := s.pool.QueryRowContext(qctx,
		`SELECT value FROM `+s.r.l.RecordTable+` WHERE key = ?`, s.r.l.SessionListKey).Scan(&raw)
	if err != nil {
		return nil
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return nil
	}
	return m
}
