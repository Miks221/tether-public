package acctpool

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var t0 = time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)

func TestMergeNewestWins(t *testing.T) {
	a := Doc{Entries: []Entry{{ID: "x", Email: "old", UpdatedAt: t0}, {ID: "y", UpdatedAt: t0}}}
	b := Doc{Entries: []Entry{{ID: "x", Email: "new", UpdatedAt: t0.Add(time.Second)}, {ID: "y", Deleted: true, UpdatedAt: t0.Add(time.Second)}, {ID: "z", UpdatedAt: t0}}}
	m := Merge(a, b, t0)
	if len(m.Entries) != 3 {
		t.Fatalf("entries: %+v", m.Entries)
	}
	x, _ := m.Find("", "x")
	if x.Email != "new" {
		t.Fatalf("x: %+v", x)
	}
	if _, err := m.Find("", "y"); !errors.Is(err, ErrNotFound) {
		t.Fatal("removed entry still live")
	}
	// an old tombstone goes, so it cannot grow forever
	old := Doc{Entries: []Entry{{ID: "y", Deleted: true, UpdatedAt: t0.Add(-tombstoneTTL - time.Hour)}}}
	if got := Merge(old, Doc{}, t0); len(got.Entries) != 0 {
		t.Fatalf("old tombstone kept: %+v", got.Entries)
	}
}

func TestPutKeepsOriginAndFind(t *testing.T) {
	var d Doc
	d.Put(Entry{ID: EntryID(AppCursor, "auth0|user_1"), App: AppCursor, Email: "A@x.com", AddedBy: "mac", Note: "n"}, t0)
	id := d.Entries[0].ID
	d.Put(Entry{ID: id, App: AppCursor, Email: "a@x.com", AddedBy: "omen"}, t0.Add(time.Hour))
	e := d.Entries[0]
	if e.AddedBy != "mac" || !e.AddedAt.Equal(t0) || e.Note != "n" || !e.UpdatedAt.Equal(t0.Add(time.Hour)) {
		t.Fatalf("put: %+v", e)
	}
	for _, key := range []string{id, id[:5], "A@X.COM"} {
		if got, err := d.Find(AppCursor, key); err != nil || got.ID != id {
			t.Fatalf("find %q: %v", key, err)
		}
	}
	if _, err := d.Find(AppKiro, id); !errors.Is(err, ErrNotFound) {
		t.Fatal("app filter ignored")
	}
	d.Put(Entry{ID: "c-" + id[2:7] + "zzzzz", App: AppCursor}, t0)
	if _, err := d.Find("", id[:5]); !errors.Is(err, ErrAmbiguous) {
		t.Fatalf("ambiguous prefix: %v", err)
	}
	if !d.Remove(id, t0) || d.Remove(id, t0) {
		t.Fatal("remove")
	}
	if strings.Contains(string(mustJSON(d.Entries[0])), "a@x.com") {
		t.Fatal("a tombstone keeps the email")
	}
	if EntryID(AppKiro, "a@x.com")[:2] != "k-" || EntryID(AppCursor, " A@x.com ") != EntryID(AppCursor, "a@x.com") {
		t.Fatal("entry id")
	}
}

func mustJSON(v any) []byte { b, _ := json.Marshal(v); return b }

func TestSealAndKeys(t *testing.T) {
	k, err := NewKey()
	if err != nil {
		t.Fatal(err)
	}
	doc := Doc{Format: docFormat, Entries: []Entry{{ID: "c-1", Secret: json.RawMessage(`{"accessToken":"PLAIN"}`)}}}
	sealed, err := Seal(k, doc)
	if err != nil || strings.Contains(sealed, "PLAIN") {
		t.Fatalf("seal: %v", err)
	}
	back, err := Open(k, sealed)
	if err != nil || back.Entries[0].ID != "c-1" {
		t.Fatalf("open: %v %+v", err, back)
	}
	other, _ := NewKey()
	if _, err := Open(other, sealed); !errors.Is(err, ErrWrongKey) {
		t.Fatalf("other key: %v", err)
	}
	got, err := ParseKeyCode("join with\n" + k.Code() + "\nthanks")
	if err != nil || got != k {
		t.Fatalf("parse code: %v", err)
	}
	if _, err := ParseKeyCode("tpk1.short"); !errors.Is(err, ErrBadKeyCode) {
		t.Fatalf("short code: %v", err)
	}
	p := filepath.Join(t.TempDir(), "k")
	if _, err := LoadKey(p); !errors.Is(err, ErrNoKey) {
		t.Fatalf("missing key: %v", err)
	}
	if err := SaveKey(p, k); err != nil {
		t.Fatal(err)
	}
	if err := SaveKey(p, k); err != nil {
		t.Fatalf("same key again: %v", err)
	}
	if err := SaveKey(p, other); err == nil {
		t.Fatal("a different key replaced the pool key")
	}
	if got, err := LoadKey(p); err != nil || got != k {
		t.Fatalf("load: %v", err)
	}
}

// fakeCloud is the mailbox's pool endpoint in memory.
type fakeCloud struct {
	rev     int64
	data    string
	down    bool
	collide int // answer the next n puts with a conflict after a foreign write
	foreign func() string
}

func (f *fakeCloud) Get(context.Context) (int64, string, error) {
	if f.down {
		return 0, "", errors.New("down")
	}
	return f.rev, f.data, nil
}

func (f *fakeCloud) Put(_ context.Context, base int64, data string) (int64, error) {
	if f.down {
		return 0, errors.New("down")
	}
	if f.collide > 0 {
		f.collide--
		f.rev, f.data = f.rev+1, f.foreign()
		return 0, ErrConflict
	}
	if base != f.rev {
		return 0, ErrConflict
	}
	f.rev, f.data = f.rev+1, data
	return f.rev, nil
}

func TestUpdateRetriesOnConflict(t *testing.T) {
	dir := t.TempDir()
	cloud := &fakeCloud{}
	s := &Store{KeyPath: filepath.Join(dir, "k"), LocalPath: filepath.Join(dir, "p.json"), Cloud: cloud, Now: func() time.Time { return t0 }}
	if _, err := s.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	k, _ := LoadKey(s.KeyPath)
	// another computer writes between our read and our write
	cloud.collide = 1
	cloud.foreign = func() string {
		sealed, _ := Seal(k, Doc{Format: docFormat, Entries: []Entry{{ID: "theirs", UpdatedAt: t0}}})
		return sealed
	}
	runs := 0
	doc, st, err := s.Update(context.Background(), func(d *Doc) (bool, error) {
		runs++
		d.Put(Entry{ID: "ours"}, t0)
		return true, nil
	})
	if err != nil || !st.Pushed || runs != 2 {
		t.Fatalf("update: %v %+v runs %d", err, st, runs)
	}
	if len(doc.Live("")) != 2 {
		t.Fatalf("lost a change: %+v", doc.Entries)
	}
	// a local copy of another pool is not read with this key
	cloud.down = true
	if _, _, err := s.Load(context.Background()); err != nil {
		t.Fatalf("offline load: %v", err)
	}
}
