package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

// relatedCap is how many child composers one conversation may name. The
// bridge keeps the same cap on subagentComposerIds.
const relatedCap = 32

const (
	kindSide     = "side"
	kindSubagent = "subagent"
	sideChatType = "side-chat"
)

// RelatedItem is one conversation next to the one being read: its parent,
// a side chat, or a subagent it started. Title is for the phone; it is not
// logged.
type RelatedItem struct {
	ID         string `json:"id"`
	Title      string `json:"title,omitempty"`
	Kind       string `json:"kind,omitempty"` // side | subagent
	Generating bool   `json:"generating,omitempty"`
}

// Related is the parent and the children of one composer. Kind and Title
// are set when this composer is itself a side chat or a subagent, so the
// phone can name it and offer the way back. An ordinary conversation with
// no children is the zero value.
type Related struct {
	Title  string        `json:"title,omitempty"`
	Kind   string        `json:"kind,omitempty"`
	Parent *RelatedItem  `json:"parent,omitempty"`
	Items  []RelatedItem `json:"items,omitempty"`
}

// kinColumns are one composer record's sidebar fields. The child ids live
// on the parent, so Related point-reads that record and then those ids.
// It does not scan the composer table: those records are large.
const kinColumns = `json_extract(value, '$.name'),
	json_extract(value, '$.subagentInfo.parentComposerId'),
	json_extract(value, '$.subagentInfo.subagentTypeName'),
	json_extract(value, '$.isBestOfNSubcomposer'),
	json_extract(value, '$.isArchived'),
	json_extract(value, '$.subagentComposerIds'),
	json_array_length(value, '$.generatingBubbleIds'),
	json_type(value, '$.unfinishedRunAt') IS NOT NULL`

type kinRow struct {
	title, parent, typeName, children string
	bestOfN, archived, generating     bool
}

// Related reads the side chats and subagents of id, and id's own parent
// when id is one of them. A best-of-n child is left out: Cursor keeps those
// in the main list. A missing record is empty, not an error.
func (r *Reader) Related(ctx context.Context, id string) (Related, error) {
	if !validID(id) {
		return Related{}, ErrBadID
	}
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	self, ok, err := r.oneKin(ctx, id)
	if err != nil || !ok {
		return Related{}, err
	}
	var out Related
	if self.parent != "" && self.parent != id && validID(self.parent) && !self.bestOfN && !self.archived {
		out.Kind = kindSubagent
		if self.typeName == sideChatType {
			out.Kind = kindSide
		}
		out.Title = clipTitle(self.title)
		out.Parent = &RelatedItem{ID: self.parent}
	}
	children := childIDs(self.children)
	sides, err := r.sideChatIDs(ctx, id)
	if err != nil {
		return Related{}, err
	}
	children = append(children, sides...)
	want := make([]string, 0, len(children)+1)
	seen := map[string]bool{id: true}
	for _, child := range children {
		if seen[child] {
			continue
		}
		seen[child] = true
		want = append(want, child)
	}
	if out.Parent != nil && !seen[out.Parent.ID] {
		want = append(want, out.Parent.ID)
	}
	rows, err := r.loadKins(ctx, want)
	if err != nil {
		return Related{}, err
	}
	if out.Parent != nil {
		if p, ok := rows[out.Parent.ID]; ok {
			out.Parent.Title = clipTitle(p.title)
		}
	}
	listed := map[string]bool{}
	for _, child := range children {
		if len(out.Items) >= relatedCap {
			break
		}
		if listed[child] {
			continue
		}
		listed[child] = true
		k, ok := rows[child]
		if !ok || k.archived || k.bestOfN {
			continue
		}
		kind := kindSubagent
		if k.typeName == sideChatType {
			kind = kindSide
		}
		out.Items = append(out.Items, RelatedItem{
			ID: child, Title: clipTitle(k.title), Kind: kind, Generating: k.generating,
		})
	}
	return out, nil
}

// sideChatIDs are the side chats of id, oldest first. Cursor does not name
// them on the parent record (subagentComposerIds holds its subagents only);
// it finds them by their own parent. Its composerHeaders table carries each
// composer's subagentInfo on a small row, so this reads that table rather
// than every composer record. A database without it has none to offer.
func (r *Reader) sideChatIDs(ctx context.Context, id string) ([]string, error) {
	var name string
	err := r.db.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type='table' AND name='composerHeaders'`).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("cursor db: related: %w", err)
	}
	rows, err := r.db.QueryContext(ctx, `SELECT composerId FROM composerHeaders
		WHERE json_valid(value)
		AND json_extract(value, '$.subagentInfo.subagentTypeName') = ?
		AND json_extract(value, '$.subagentInfo.parentComposerId') = ?
		AND coalesce(isArchived, 0) = 0
		ORDER BY coalesce(createdAt, 0), composerId LIMIT ?`, sideChatType, id, relatedCap)
	if err != nil {
		return nil, fmt.Errorf("cursor db: related: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var child string
		if err := rows.Scan(&child); err != nil {
			return nil, fmt.Errorf("cursor db: related: %w", err)
		}
		if validID(child) && child != id {
			out = append(out, child)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("cursor db: related: %w", err)
	}
	return out, nil
}

func (r *Reader) oneKin(ctx context.Context, id string) (kinRow, bool, error) {
	row := r.db.QueryRowContext(ctx, `SELECT `+kinColumns+` FROM cursorDiskKV WHERE key = ? AND json_valid(value)`, r.m.ComposerPrefix+id)
	k, err := scanKin(row.Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return kinRow{}, false, nil
	}
	if err != nil {
		return kinRow{}, false, fmt.Errorf("cursor db: related: %w", err)
	}
	return k, true, nil
}

func (r *Reader) loadKins(ctx context.Context, ids []string) (map[string]kinRow, error) {
	out := make(map[string]kinRow, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = r.m.ComposerPrefix + id
	}
	q := `SELECT key, ` + kinColumns + ` FROM cursorDiskKV WHERE key IN (?` + strings.Repeat(",?", len(ids)-1) + `) AND json_valid(value)`
	rows, err := r.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("cursor db: related: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		k, err := scanKin(func(dest ...any) error {
			return rows.Scan(append([]any{&key}, dest...)...)
		})
		if err != nil {
			return nil, fmt.Errorf("cursor db: related: %w", err)
		}
		id := strings.TrimPrefix(key, r.m.ComposerPrefix)
		if validID(id) {
			out[id] = k
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("cursor db: related: %w", err)
	}
	return out, nil
}

func scanKin(scan func(dest ...any) error) (kinRow, error) {
	var (
		name, parent, typeName, kids sql.NullString
		best, archived, bubbles      sql.NullInt64
		running                      bool
	)
	if err := scan(&name, &parent, &typeName, &best, &archived, &kids, &bubbles, &running); err != nil {
		return kinRow{}, err
	}
	return kinRow{
		title: name.String, parent: parent.String, typeName: typeName.String, children: kids.String,
		bestOfN: best.Int64 != 0, archived: archived.Int64 != 0, generating: bubbles.Int64 > 0 || running,
	}, nil
}

// childIDs reads the first relatedCap valid composer ids from a
// subagentComposerIds cell. Anything else in the cell is ignored.
func childIDs(raw string) []string {
	dec := json.NewDecoder(strings.NewReader(raw))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('[') {
		return nil
	}
	out := make([]string, 0, 8)
	seen := map[string]struct{}{}
	for dec.More() {
		var id string
		if err := dec.Decode(&id); err != nil {
			return out
		}
		if !validID(id) {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
		if len(out) >= relatedCap {
			return out
		}
	}
	return out
}

// clipTitle drops control characters and keeps the first 80 runes.
func clipTitle(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	const max = 80
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	return string([]rune(s)[:max])
}
