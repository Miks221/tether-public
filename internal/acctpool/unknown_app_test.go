package acctpool

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestPoolKeepsUnknownApps(t *testing.T) {
	const token = "pool-secret-value" // alloc: fake test fixture
	e := Entry{
		ID: "z-1", App: "future-app", Email: "a@x.com", Source: SourceCapture,
		Secret: json.RawMessage(`{"token":"` + token + `"}`),
	}
	var d Doc
	d.Put(e, t0)
	raw, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	var back Doc
	if json.Unmarshal(raw, &back) != nil {
		t.Fatal("json round trip")
	}
	got, err := back.Find("", "z-1")
	if err != nil || got.App != "future-app" {
		t.Fatal("unknown app was dropped")
	}
	k, err := NewKey()
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := Seal(k, d)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(sealed, token) {
		t.Fatal("plaintext survived the seal")
	}
	opened, err := Open(k, sealed)
	if err != nil || opened.Format != 1 {
		t.Fatal("format changed")
	}
	other := Doc{Entries: []Entry{{ID: EntryID(AppCursor, "auth0|u"), App: AppCursor, Email: "c@x.com", UpdatedAt: t0}}}
	merged := Merge(opened, other, t0)
	if _, err := merged.Find("", "z-1"); err != nil {
		t.Fatal("merge dropped the unknown app")
	}
	if _, err := merged.Find(AppCursor, other.Entries[0].ID); err != nil {
		t.Fatal("merge dropped the cursor entry")
	}
	if sealFormat(merged) != 1 {
		t.Fatal("unknown app bumped the format")
	}
	if !strings.HasPrefix(EntryID(AppAntigravity, "a@x.com"), "a-") ||
		!strings.HasPrefix(EntryID(AppCodex, "a@x.com"), "x-") ||
		!strings.HasPrefix(EntryID("future-app", "a@x.com"), "c-") {
		t.Fatal("entry id prefix")
	}
	if EntryID("future-app", "a@x.com") == EntryID(AppCursor, "a@x.com") {
		t.Fatal("unknown app collided with cursor")
	}
}
