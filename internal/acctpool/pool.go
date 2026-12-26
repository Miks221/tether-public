// Package acctpool is the account pool the owner's computers share: Cursor,
// Kiro, Antigravity and Codex sign-ins, each with the credentials a switch
// needs, sealed with
// a pool key only the computers in the pool hold and kept in the mailbox
// (one sealed blob, see internal/mail/pool.go) so every computer sees the
// same pool. Credentials never leave this package except to the switchers;
// every public view is token-free.
package acctpool

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"time"
)

// Apps a pool entry belongs to.
const (
	AppCursor      = "cursor"
	AppKiro        = "kiro"
	AppAntigravity = "antigravity"
	AppCodex       = "codex"
)

// Where an entry's sign-in came from.
const (
	SourceWebLogin = "web_login" // a Cursor web login this pool started
	SourceCapture  = "capture"   // copied from a computer's current sign-in
	SourceImport   = "import"    // an export an older tether stored; new writes use paste or plugin
	SourceToken    = "token"     // a session the owner supplied to one computer
	SourcePaste    = "paste"     // text the owner pasted
	SourcePlugin   = "plugin"    // a plugin host call; the pool only, no switch
)

// tombstoneTTL is how long a removal is remembered so a computer that was
// offline does not bring the entry back.
const tombstoneTTL = 30 * 24 * time.Hour

// Health is the last check of an entry, token-free.
type Health struct {
	CheckedAt time.Time `json:"checked_at"`
	Status    string    `json:"status"` // ok | expired | rejected | unknown
	Plan      string    `json:"plan,omitempty"`
	Usage     string    `json:"usage,omitempty"`
}

// Entry is one sign-in in the pool.
type Entry struct {
	ID        string          `json:"id"`
	App       string          `json:"app"`
	Email     string          `json:"email,omitempty"`
	Kind      string          `json:"kind,omitempty"`     // cursor: session; kiro: builder_id | social
	Provider  string          `json:"provider,omitempty"` // kiro: BuilderId | Github | Google
	Source    string          `json:"source"`
	Note      string          `json:"note,omitempty"`
	AddedAt   time.Time       `json:"added_at"`
	AddedBy   string          `json:"added_by,omitempty"`
	UpdatedAt time.Time       `json:"updated_at"`
	Expires   *time.Time      `json:"expires,omitempty"`
	Health    *Health         `json:"health,omitempty"`
	Secret    json.RawMessage `json:"secret,omitempty"`
	Deleted   bool            `json:"deleted,omitempty"`
}

// Summary is the token-free view of an entry.
type Summary struct {
	ID        string     `json:"id"`
	App       string     `json:"app"`
	Email     string     `json:"email,omitempty"`
	Kind      string     `json:"kind,omitempty"`
	Provider  string     `json:"provider,omitempty"`
	Source    string     `json:"source"`
	Note      string     `json:"note,omitempty"`
	AddedAt   time.Time  `json:"added_at"`
	AddedBy   string     `json:"added_by,omitempty"`
	UpdatedAt time.Time  `json:"updated_at"`
	Expires   *time.Time `json:"expires,omitempty"`
	Health    *Health    `json:"health,omitempty"`
}

// Summarize drops the credentials.
func (e Entry) Summarize() Summary {
	return Summary{ID: e.ID, App: e.App, Email: e.Email, Kind: e.Kind, Provider: e.Provider, Source: e.Source,
		Note: e.Note, AddedAt: e.AddedAt, AddedBy: e.AddedBy, UpdatedAt: e.UpdatedAt, Expires: e.Expires, Health: e.Health}
}

// Doc is the whole pool, the plaintext that gets sealed. Besides the
// sign-ins it carries, once the owner turns it on, the account roster
// (roster.go): the owner's devices every computer in the pool accepts, the
// computers themselves, and the Web Push key pair and subscriptions they
// share.
type Doc struct {
	Format    int        `json:"format"`
	Entries   []Entry    `json:"entries"`
	Switches  []Switch   `json:"roster,omitempty"`
	Devices   []Device   `json:"devices,omitempty"`
	Vouches   []Vouch    `json:"vouches,omitempty"`
	Computers []Computer `json:"computers,omitempty"`
	Pushes    []PushKeys `json:"push_keys,omitempty"`
	PushSubs  []PushSub  `json:"push_subs,omitempty"`
}

// docFormat is the newest format this tether reads. A pool with the roster
// on is sealed as format 2, which a tether of format 1 refuses instead of
// writing it back without the roster; with it off the pool stays format 1
// (the roster records ride along, and a tether of format 1 drops them when
// it writes; the next newer tether to merge puts its copy back).
const docFormat = 2

func sealFormat(d Doc) int {
	if d.RosterOn() {
		return 2
	}
	return 1
}

// EntryID derives an entry's id from the app and the account's identity
// (Cursor: the session subject; Kiro: the email, else the refresh token),
// so adding the same account again updates it instead of duplicating it.
func EntryID(app, identity string) string {
	sum := sha256.Sum256([]byte(app + "\x00" + strings.ToLower(strings.TrimSpace(identity))))
	prefix := "c"
	switch app {
	case AppKiro:
		prefix = "k"
	case AppAntigravity:
		prefix = "a"
	case AppCodex:
		prefix = "x"
	}
	return prefix + "-" + hex.EncodeToString(sum[:])[:10]
}

// ErrNotFound: no live entry matches.
var ErrNotFound = errors.New("acctpool: no such account in the pool")

// ErrAmbiguous: several live entries match.
var ErrAmbiguous = errors.New("acctpool: several accounts match; give the id")

// Live returns the entries not removed, newest first, optionally of one app.
func (d *Doc) Live(app string) []Entry {
	var out []Entry
	for _, e := range d.Entries {
		if e.Deleted || (app != "" && e.App != app) {
			continue
		}
		out = append(out, e)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].UpdatedAt.After(out[j].UpdatedAt) })
	return out
}

// Find resolves an id, an id prefix or an email (case-insensitive) among the
// live entries, optionally of one app.
func (d *Doc) Find(app, key string) (Entry, error) {
	key = strings.ToLower(strings.TrimSpace(key))
	if key == "" {
		return Entry{}, ErrNotFound
	}
	var hits []Entry
	for _, e := range d.Live(app) {
		if e.ID == key {
			return e, nil
		}
		if strings.HasPrefix(e.ID, key) || strings.EqualFold(e.Email, key) {
			hits = append(hits, e)
		}
	}
	switch len(hits) {
	case 0:
		return Entry{}, ErrNotFound
	case 1:
		return hits[0], nil
	}
	return Entry{}, ErrAmbiguous
}

// Put adds e or replaces the entry with its id (a removed one comes back).
// AddedAt and AddedBy of an existing entry are kept.
func (d *Doc) Put(e Entry, now time.Time) {
	e.UpdatedAt = now.UTC()
	e.Deleted = false
	for i, old := range d.Entries {
		if old.ID == e.ID {
			if !old.Deleted && !old.AddedAt.IsZero() {
				e.AddedAt, e.AddedBy = old.AddedAt, old.AddedBy
			}
			if e.Note == "" {
				e.Note = old.Note
			}
			if e.Health == nil {
				e.Health = old.Health
			}
			d.Entries[i] = e
			return
		}
	}
	if e.AddedAt.IsZero() {
		e.AddedAt = now.UTC()
	}
	d.Entries = append(d.Entries, e)
}

// Remove turns the entry into a tombstone; false when there is none.
func (d *Doc) Remove(id string, now time.Time) bool {
	for i, e := range d.Entries {
		if e.ID == id && !e.Deleted {
			d.Entries[i] = Entry{ID: e.ID, App: e.App, Source: e.Source, Deleted: true, UpdatedAt: now.UTC()}
			return true
		}
	}
	return false
}

// Merge combines two copies of the pool: per id the newer change wins
// (a removal is a change), tombstones older than tombstoneTTL go; the
// roster as mergeRoster has it.
func Merge(a, b Doc, now time.Time) Doc { return MergeFor(a, b, now, nil) }

// MergeFor is Merge where, over the roster's limits, the statements of the
// computers keep names (worked out on the merged copy) stay first.
func MergeFor(a, b Doc, now time.Time, keep func(Doc) map[string]bool) Doc {
	byID := map[string]Entry{}
	var order []string
	for _, src := range [][]Entry{a.Entries, b.Entries} {
		for _, e := range src {
			old, ok := byID[e.ID]
			if !ok {
				order = append(order, e.ID)
				byID[e.ID] = e
				continue
			}
			if e.UpdatedAt.After(old.UpdatedAt) {
				byID[e.ID] = e
			}
		}
	}
	out := Doc{Format: docFormat}
	for _, id := range order {
		e := byID[id]
		if e.Deleted && now.Sub(e.UpdatedAt) > tombstoneTTL {
			continue
		}
		out.Entries = append(out.Entries, e)
	}
	mergeRoster(&out, a, b, now, keep)
	return out
}
