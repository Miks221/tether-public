package db

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// The tests build a synthetic state.vscdb of the 3.23.12 shape. No real
// conversation content is used anywhere.

type fixture struct {
	path string
	w    *sql.DB
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	path := filepath.Join(t.TempDir(), "state.vscdb")
	w, err := sql.Open("sqlite", fileURI(path)+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Close() })
	for _, q := range []string{
		`CREATE TABLE ItemTable (key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB)`,
		`CREATE TABLE cursorDiskKV (key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB)`,
	} {
		if _, err := w.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	return &fixture{path: path, w: w}
}

func (f *fixture) put(t *testing.T, key string, v any) {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.w.Exec(`INSERT INTO cursorDiskKV (key, value) VALUES (?, ?)`, key, string(raw)); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) composer(t *testing.T, id, name, ws string, updated int64, status string, headers int, draft bool) {
	t.Helper()
	hs := make([]map[string]any, headers)
	for i := range hs {
		hs[i] = map[string]any{"bubbleId": fmt.Sprintf("b%d", i), "type": 1}
	}
	doc := map[string]any{
		"_v": 13, "composerId": id, "name": name, "lastUpdatedAt": updated, "createdAt": updated - 1000,
		"status": status, "isDraft": draft, "fullConversationHeadersOnly": hs,
		"blobEncryptionKey": "synthetic-not-a-key", "conversationState": "~synthetic",
	}
	if ws != "" {
		doc["workspaceIdentifier"] = map[string]any{"id": "0123456789abcdef0123456789abcdef", "uri": map[string]any{"fsPath": ws, "scheme": "file"}}
	}
	f.put(t, "composerData:"+id, doc)
}

// rewrite changes fields of a composer record in place (same rowid), as
// Cursor 3.23 does while a turn starts and ends; a nil value removes the field.
func (f *fixture) rewrite(t *testing.T, id string, fields map[string]any) {
	t.Helper()
	var raw string
	if err := f.w.QueryRow(`SELECT value FROM cursorDiskKV WHERE key = ?`, "composerData:"+id).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	doc := map[string]any{}
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatal(err)
	}
	for k, v := range fields {
		if v == nil {
			delete(doc, k)
		} else {
			doc[k] = v
		}
	}
	out, _ := json.Marshal(doc)
	if _, err := f.w.Exec(`UPDATE cursorDiskKV SET value = ? WHERE key = ?`, string(out), "composerData:"+id); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) rowid(t *testing.T, key string) int64 {
	t.Helper()
	var id int64
	if err := f.w.QueryRow(`SELECT rowid FROM cursorDiskKV WHERE key = ?`, key).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func (f *fixture) user(t *testing.T, conv, bid, text string, at time.Time) {
	t.Helper()
	f.put(t, "bubbleId:"+conv+":"+bid, map[string]any{"_v": 3, "bubbleId": bid, "type": 1, "text": text, "createdAt": at.UTC().Format("2006-01-02T15:04:05.000Z")})
}

func (f *fixture) assistant(t *testing.T, conv, bid, text string, at time.Time) {
	t.Helper()
	f.put(t, "bubbleId:"+conv+":"+bid, map[string]any{"_v": 3, "bubbleId": bid, "type": 2, "text": text, "capabilityType": nil, "createdAt": at.UTC().Format("2006-01-02T15:04:05.000Z")})
}

func (f *fixture) thinking(t *testing.T, conv, bid string, at time.Time) {
	t.Helper()
	f.put(t, "bubbleId:"+conv+":"+bid, map[string]any{"_v": 3, "bubbleId": bid, "type": 2, "text": "", "capabilityType": 30,
		"thinking": map[string]any{"text": "synthetic hidden reasoning", "signature": "sig"}, "createdAt": at.UTC().Format("2006-01-02T15:04:05.000Z")})
}

func (f *fixture) tool(t *testing.T, conv, bid, name string, params map[string]any, at time.Time) {
	t.Helper()
	p, _ := json.Marshal(params)
	f.put(t, "bubbleId:"+conv+":"+bid, map[string]any{"_v": 3, "bubbleId": bid, "type": 2, "text": "", "capabilityType": 15,
		"toolFormerData": map[string]any{"tool": 15, "name": name, "params": string(p), "status": "completed", "result": "SYNTHETIC-TOOL-RESULT", "toolCallBinary": "AAAA"},
		"createdAt":      at.UTC().Format("2006-01-02T15:04:05.000Z")})
}

func openReader(t *testing.T, path string) *Reader {
	t.Helper()
	r, err := Open(path, V3_23_12, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	return r
}

// openReaderLogs opens a reader whose log lines land in the returned buffer.
func openReaderLogs(t *testing.T, path string) (*Reader, *bytes.Buffer) {
	t.Helper()
	logs := &bytes.Buffer{}
	r, err := Open(path, V3_23_12, slog.New(slog.NewTextHandler(logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	return r, logs
}

func warnings(logs *bytes.Buffer) []string {
	var out []string
	for _, line := range strings.Split(logs.String(), "\n") {
		if strings.Contains(line, "level=WARN") {
			out = append(out, line)
		}
	}
	return out
}

// shortenLookups sets the last-bubble lookup limits (a lookup itself gives
// up at timeout too) until the returned restore runs, at the latest when the
// test ends.
func shortenLookups(t *testing.T, timeout, budget time.Duration) (restore func()) {
	t.Helper()
	oldTimeout, oldBudget, oldSeed := lookupTimeout, lookupBudget, seedTimeout
	lookupTimeout, lookupBudget, seedTimeout = timeout, budget, timeout
	restore = func() { lookupTimeout, lookupBudget, seedTimeout = oldTimeout, oldBudget, oldSeed }
	t.Cleanup(restore)
	return restore
}

// settle waits for the lookups still running on their own goroutines.
func settle(t *testing.T, r *Reader) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		r.mu.Lock()
		busy := false
		for _, e := range r.convs {
			busy = busy || e.seeding != nil
		}
		r.mu.Unlock()
		if !busy {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("lookups still running")
		}
	}
}

// stall stands in for a lookup that is slow on a cold page cache: it holds
// until the lookup's context runs out.
func stall(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

func lastRowIDs(list []Conversation) map[string]int64 {
	out := map[string]int64{}
	for _, c := range list {
		out[c.ID] = c.LastRowID
	}
	return out
}

var base = time.Date(2026, 10, 20, 8, 0, 0, 0, time.UTC)

func TestListSortsByUpdatedAndFilters(t *testing.T) {
	f := newFixture(t)
	f.composer(t, "c-old", "Old talk", `c:\Users\me\proj-a`, 1_000, "completed", 3, false)
	f.composer(t, "c-new", "New talk", `c:\Users\me\proj-b`, 3_000, "none", 2, false)
	f.composer(t, "c-mid", "", "", 2_000, "aborted", 1, false)
	f.composer(t, "c-draft", "Draft", `c:\Users\me\proj-a`, 9_000, "none", 0, true)
	f.composer(t, "c-empty", "Empty", `c:\Users\me\proj-a`, 8_000, "none", 0, false)
	r := openReader(t, f.path)
	list, err := r.List(context.Background(), ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, c := range list {
		ids = append(ids, c.ID)
	}
	if strings.Join(ids, ",") != "c-new,c-mid,c-old" {
		t.Fatalf("order / draft filter: %v", ids)
	}
	if list[0].Title != "New talk" || list[0].UpdatedAt != 3_000 || list[0].Status != "none" || !strings.HasSuffix(list[0].Workspace, "proj-b") {
		t.Fatalf("fields: %+v", list[0])
	}
	if list[1].Workspace != "" {
		t.Fatalf("missing workspace must stay empty: %+v", list[1])
	}
	if one, _ := r.List(context.Background(), ListOptions{Limit: 1}); len(one) != 1 || one[0].ID != "c-new" {
		t.Fatalf("limit: %+v", one)
	}
	inA, _ := r.List(context.Background(), ListOptions{Workspace: `C:\Users\me\proj-a\`})
	if len(inA) != 1 || inA[0].ID != "c-old" {
		t.Fatalf("workspace filter (case and trailing separator insensitive on windows paths): %+v", inA)
	}
}

func idsOf(list []Conversation) string {
	ids := make([]string, len(list))
	for i, c := range list {
		ids[i] = c.ID
	}
	return strings.Join(ids, ",")
}

// A subagent another agent started, and a composer archived on the client,
// stay out of the main list. Without Cursor's header table the composer
// record decides; a best-of-n child stays, as Cursor's own sidebar keeps it.
func TestListLeavesOutSubagentsAndArchived(t *testing.T) {
	f := newFixture(t)
	f.composer(t, "c-user", "User talk", "", 5_000, "completed", 2, false)
	f.composer(t, "c-child", "Child talk", "", 9_000, "completed", 2, false)
	f.rewrite(t, "c-child", map[string]any{"subagentInfo": map[string]any{"parentComposerId": "c-user"}})
	f.composer(t, "c-best", "Best of several", "", 8_000, "completed", 1, false)
	f.rewrite(t, "c-best", map[string]any{"isBestOfNSubcomposer": true, "subagentInfo": map[string]any{"parentComposerId": "c-user"}})
	f.composer(t, "task-7", "Task child", "", 7_000, "completed", 1, false)
	f.composer(t, "c-archived", "Archived talk", "", 6_000, "completed", 1, false)
	f.rewrite(t, "c-archived", map[string]any{"isArchived": true})
	r := openReader(t, f.path)
	list, err := r.List(context.Background(), ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := idsOf(list); got != "c-best,c-user" {
		t.Fatalf("list: %s", got)
	}
}

// composerHeaders is Cursor's sidebar index. Its columns decide, including an
// archive that never rewrites the composer record, and a best-of-n child the
// client recorded as not a subagent.
func TestListUsesComposerHeaderFlags(t *testing.T) {
	f := newFixture(t)
	if _, err := f.w.Exec(`CREATE TABLE composerHeaders (
		composerId TEXT PRIMARY KEY,
		workspaceId TEXT,
		createdAt INTEGER,
		lastUpdatedAt INTEGER,
		isArchived INTEGER,
		isSubagent INTEGER,
		recency INTEGER,
		checkpointAt INTEGER,
		value TEXT,
		subagentTypeName TEXT)`); err != nil {
		t.Fatal(err)
	}
	put := func(id string, archived, subagent int) {
		t.Helper()
		if _, err := f.w.Exec(`INSERT INTO composerHeaders (composerId, isArchived, isSubagent, value) VALUES (?, ?, ?, '{}')`, id, archived, subagent); err != nil {
			t.Fatal(err)
		}
	}
	f.composer(t, "c-user", "User talk", "", 5_000, "completed", 2, false)
	put("c-user", 0, 0)
	f.composer(t, "c-child", "Child talk", "", 9_000, "completed", 2, false)
	f.rewrite(t, "c-child", map[string]any{"subagentInfo": map[string]any{"parentComposerId": "c-user"}})
	put("c-child", 0, 1)
	f.composer(t, "c-best", "Best of several", "", 8_000, "completed", 1, false)
	f.rewrite(t, "c-best", map[string]any{"isBestOfNSubcomposer": true, "subagentInfo": map[string]any{"parentComposerId": "c-user"}})
	put("c-best", 0, 0)
	f.composer(t, "c-archived", "Archived talk", "", 7_000, "completed", 1, false)
	put("c-archived", 1, 0)
	f.composer(t, "c-unheaded", "No header yet", "", 4_000, "completed", 1, false)
	f.rewrite(t, "c-unheaded", map[string]any{"subagentInfo": map[string]any{"parentComposerId": "c-user"}})
	r := openReader(t, f.path)
	list, err := r.List(context.Background(), ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := idsOf(list); got != "c-best,c-user" {
		t.Fatalf("header flags: %s", got)
	}
	if _, err := f.w.Exec(`UPDATE composerHeaders SET isArchived = 1 WHERE composerId = 'c-user'`); err != nil {
		t.Fatal(err)
	}
	list, err = r.List(context.Background(), ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := idsOf(list); got != "c-best" {
		t.Fatalf("archive without a composer rewrite: %s", got)
	}
}

func TestListPicksUpChanges(t *testing.T) {
	f := newFixture(t)
	f.composer(t, "c1", "One", "", 1_000, "completed", 1, false)
	f.composer(t, "c2", "Two", "", 2_000, "completed", 1, false)
	r := openReader(t, f.path)
	if l, _ := r.List(context.Background(), ListOptions{}); l[0].ID != "c2" {
		t.Fatalf("initial: %+v", l)
	}
	f.composer(t, "c1", "One renamed", "", 5_000, "none", 2, false)
	f.composer(t, "c3", "Three", "", 4_000, "none", 1, false)
	l, err := r.List(context.Background(), ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(l) != 3 || l[0].ID != "c1" || l[0].Title != "One renamed" || l[1].ID != "c3" {
		t.Fatalf("incremental refresh missed updates: %+v", l)
	}
}

func TestListContinuesAfterCursor(t *testing.T) {
	f := newFixture(t)
	f.composer(t, "a", "A", "/w", 300, "completed", 1, false)
	f.composer(t, "b", "B", "/w", 200, "completed", 1, false)
	f.composer(t, "c", "C", "/w", 200, "completed", 1, false)
	f.composer(t, "d", "D", "/other", 900, "completed", 1, false)
	r := openReader(t, f.path)
	first, err := r.List(context.Background(), ListOptions{Limit: 2, Workspace: "/w"})
	if err != nil {
		t.Fatal(err)
	}
	if len(first) != 2 || first[0].ID != "a" || first[1].ID != "b" {
		t.Fatalf("first page %+v", first)
	}
	last := first[len(first)-1]
	next, err := r.List(context.Background(), ListOptions{Limit: 2, Workspace: "/w", BeforeAt: last.UpdatedAt, BeforeID: last.ID})
	if err != nil {
		t.Fatal(err)
	}
	if len(next) != 1 || next[0].ID != "c" {
		t.Fatalf("next page %+v", next)
	}
}

func TestListNoRefreshOnSecondPage(t *testing.T) {
	f := newFixture(t)
	f.composer(t, "a", "A", "/w", 300, "completed", 1, false)
	f.composer(t, "b", "B", "/w", 200, "completed", 1, false)
	f.composer(t, "c", "C", "/w", 100, "completed", 1, false)
	r := openReader(t, f.path)
	first, err := r.List(context.Background(), ListOptions{Limit: 1, Workspace: "/w"})
	if err != nil || len(first) != 1 || first[0].ID != "a" {
		t.Fatalf("first %+v err %v", first, err)
	}
	f.composer(t, "a", "A bumped", "/w", 500, "completed", 1, false)
	last := first[0]
	next, err := r.List(context.Background(), ListOptions{
		Limit: 10, Workspace: "/w", BeforeAt: last.UpdatedAt, BeforeID: last.ID, NoRefresh: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, c := range append(first, next...) {
		if seen[c.ID] {
			t.Fatalf("duplicate id %q across pages", c.ID)
		}
		seen[c.ID] = true
	}
	if len(next) != 2 || next[0].ID != "b" || next[1].ID != "c" {
		t.Fatalf("second page %+v", next)
	}
}

func TestListLoadsManyComposersInChunks(t *testing.T) {
	f := newFixture(t)
	for i := 0; i < 3*composerChunk+5; i++ {
		f.composer(t, fmt.Sprintf("c%03d", i), "synthetic", "", int64(1000+i), "completed", 1, false)
	}
	if _, err := f.w.Exec(`INSERT INTO cursorDiskKV (key, value) VALUES ('composerData:broken', '{not json')`); err != nil {
		t.Fatal(err)
	}
	r := openReader(t, f.path)
	l, err := r.List(context.Background(), ListOptions{Limit: MaxLimit})
	if err != nil {
		t.Fatal(err)
	}
	if len(l) != 3*composerChunk+5 || l[0].ID != fmt.Sprintf("c%03d", 3*composerChunk+4) {
		t.Fatalf("chunked load: %d composers, first %q", len(l), l[0].ID)
	}
	f.composer(t, "c000", "renamed", "", 99_999, "none", 1, false)
	l, _ = r.List(context.Background(), ListOptions{Limit: 1})
	if l[0].ID != "c000" || l[0].Title != "renamed" {
		t.Fatalf("incremental after chunked load: %+v", l[0])
	}
}

func TestListLastRowIDTracksBubbles(t *testing.T) {
	f := newFixture(t)
	f.composer(t, "c1", "One", "", 1_000, "completed", 2, false)
	f.user(t, "c1", "b1", "synthetic question", base)
	f.assistant(t, "c1", "b2", "synthetic answer", base.Add(time.Second))
	r := openReader(t, f.path)
	l, _ := r.List(context.Background(), ListOptions{})
	page, _ := r.Read(context.Background(), "c1", ReadOptions{})
	if l[0].LastRowID == 0 || l[0].LastRowID != page.NextAfterRowID {
		t.Fatalf("last_rowid %d vs read cursor %d", l[0].LastRowID, page.NextAfterRowID)
	}
	// a new bubble lands together with a rewrite of the composer record
	f.user(t, "c1", "b3", "synthetic follow-up", base.Add(2*time.Second))
	f.composer(t, "c1", "One", "", 2_000, "none", 3, false)
	l, _ = r.List(context.Background(), ListOptions{})
	page, _ = r.Read(context.Background(), "c1", ReadOptions{})
	if l[0].LastRowID != page.NextAfterRowID || l[0].LastRowID <= page.Bubbles[0].RowID {
		t.Fatalf("cached last_rowid not refreshed: %d vs %d", l[0].LastRowID, page.NextAfterRowID)
	}
}

// TestListSeesTurnsOfARecordUpdatedInPlace: Cursor keeps a composer's rowid
// when it updates the record, so a run that starts (a bubble lands, the
// record gains unfinishedRunAt while status still says the last turn was
// aborted) and ends (only the record changes) both show in the list.
func TestListSeesTurnsOfARecordUpdatedInPlace(t *testing.T) {
	f := newFixture(t)
	f.composer(t, "c1", "One", "", 1_000, "aborted", 1, false)
	f.composer(t, "c2", "Two", "", 2_000, "completed", 1, false)
	f.user(t, "c1", "b1", "synthetic question", base)
	r := openReader(t, f.path)
	byID := func() map[string]Conversation {
		t.Helper()
		l, err := r.List(context.Background(), ListOptions{})
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]Conversation{}
		for _, c := range l {
			out[c.ID] = c
		}
		return out
	}
	if c := byID()["c1"]; c.Generating || c.Status != "aborted" {
		t.Fatalf("before the run: %+v", c)
	}
	row := f.rowid(t, "composerData:c1")
	f.user(t, "c1", "b2", "synthetic follow-up", base.Add(time.Second))
	f.rewrite(t, "c1", map[string]any{"lastUpdatedAt": 5_000, "unfinishedRunAt": 5_000})
	if f.rowid(t, "composerData:c1") != row {
		t.Fatal("fixture: the rewrite must keep the rowid")
	}
	c := byID()["c1"]
	if !c.Generating || c.UpdatedAt != 5_000 {
		t.Fatalf("a started run is not seen: %+v", c)
	}
	f.rewrite(t, "c1", map[string]any{"lastUpdatedAt": 6_000, "status": "completed", "unfinishedRunAt": nil})
	c = byID()["c1"]
	if c.Generating || c.Status != "completed" || c.UpdatedAt != 6_000 {
		t.Fatalf("the end of the run is not seen: %+v", c)
	}
}

// TestListLastRowIDAfterInPlaceUpdate: a bubble that lands while the
// composer record keeps its rowid still moves last_rowid.
func TestListLastRowIDAfterInPlaceUpdate(t *testing.T) {
	f := newFixture(t)
	f.composer(t, "c1", "One", "", 1_000, "completed", 2, false)
	f.user(t, "c1", "b1", "synthetic question", base)
	r := openReader(t, f.path)
	l, _ := r.List(context.Background(), ListOptions{})
	before := l[0].LastRowID
	f.assistant(t, "c1", "b2", "synthetic answer", base.Add(time.Second))
	f.rewrite(t, "c1", map[string]any{"lastUpdatedAt": 2_000})
	l, _ = r.List(context.Background(), ListOptions{})
	if want := f.rowid(t, "bubbleId:c1:b2"); l[0].LastRowID != want || want <= before {
		t.Fatalf("last_rowid %d, want %d (was %d)", l[0].LastRowID, want, before)
	}
}

// TestListSurvivesOneFailedLookup: the first lookup of one conversation
// times out (a long conversation, a cold page cache), or fails outright; the
// list still carries every conversation, that one with 0. Once a lookup has
// worked the row index follows the conversation by itself.
func TestListSurvivesOneFailedLookup(t *testing.T) {
	f := newFixture(t)
	titles := map[string]string{"conv-alpha": "Alpha talk", "conv-beta": "Beta talk", "conv-gamma": "Gamma talk"}
	want := map[string]int64{}
	for i, id := range []string{"conv-alpha", "conv-beta", "conv-gamma"} {
		f.composer(t, id, titles[id], "", int64(1_000*(i+1)), "completed", 2, false)
		f.user(t, id, "q1", "synthetic question", base)
		f.assistant(t, id, "a1", "synthetic answer", base.Add(time.Second))
		want[id] = f.rowid(t, "bubbleId:"+id+":a1")
	}
	r, logs := openReaderLogs(t, f.path)
	ctx := context.Background()
	gone, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := r.List(gone, ListOptions{}); err == nil {
		t.Fatal("a list whose composer load cannot run must fail")
	}

	restore := shortenLookups(t, 100*time.Millisecond, lookupBudget)
	r.lookupHook = func(ctx context.Context, conv string) error {
		if conv == "conv-beta" {
			return stall(ctx)
		}
		return nil
	}
	list, err := r.List(ctx, ListOptions{})
	settle(t, r)
	restore()
	if err != nil {
		t.Fatalf("one slow lookup failed the list: %v", err)
	}
	got := lastRowIDs(list)
	if len(list) != 3 || list[0].ID != "conv-gamma" || list[1].ID != "conv-beta" || list[2].ID != "conv-alpha" ||
		got["conv-beta"] != 0 || got["conv-alpha"] != want["conv-alpha"] || got["conv-gamma"] != want["conv-gamma"] {
		t.Fatalf("list with a timed-out lookup: %+v (want %v, beta 0)", list, want)
	}
	raw, _ := json.Marshal(list)
	var shaped []map[string]any
	if err := json.Unmarshal(raw, &shaped); err != nil {
		t.Fatal(err)
	}
	for _, c := range shaped {
		for _, k := range []string{"id", "title", "workspace", "updated_at", "status", "last_rowid"} {
			if _, ok := c[k]; !ok {
				t.Fatalf("result lost %q: %s", k, raw)
			}
		}
	}
	if shaped[1]["last_rowid"] != float64(0) || shaped[1]["title"] != "Beta talk" {
		t.Fatalf("fallback entry: %v", shaped[1])
	}
	if w := warnings(logs); len(w) != 1 || !strings.Contains(w[0], "failed=1") || !strings.Contains(w[0], "listed=3") ||
		!strings.Contains(w[0], "deadline exceeded") {
		t.Fatalf("want one warning counting one failed lookup:\n%s", logs)
	}

	// the failure is not kept: the next list looks beta up again
	r.lookupHook = nil
	if list, err = r.List(ctx, ListOptions{}); err != nil || lastRowIDs(list)["conv-beta"] != want["conv-beta"] {
		t.Fatalf("retry after the timeout: %+v, %v", list, err)
	}
	if len(warnings(logs)) != 1 {
		t.Fatalf("a list without failures must not warn:\n%s", logs)
	}

	// from here on no lookup runs for beta, so one that would fail changes
	// nothing: a bubble lands (with its composer rewrite) and the list has it
	var calls atomic.Int32
	failing := func(_ context.Context, conv string) error {
		calls.Add(1)
		if conv == "conv-beta" {
			return errors.New("synthetic lookup failure")
		}
		return nil
	}
	r.lookupHook = failing
	f.user(t, "conv-beta", "q2", "synthetic follow-up", base.Add(2*time.Second))
	f.composer(t, "conv-beta", "Beta talk", "", 2_500, "none", 3, false)
	list, err = r.List(ctx, ListOptions{})
	got = lastRowIDs(list)
	if err != nil || len(list) != 3 || got["conv-beta"] != f.rowid(t, "bubbleId:conv-beta:q2") ||
		got["conv-alpha"] != want["conv-alpha"] || got["conv-gamma"] != want["conv-gamma"] {
		t.Fatalf("list after a bubble landed: %+v, %v (want %v)", list, err, want)
	}
	page, _ := r.Read(ctx, "conv-beta", ReadOptions{})
	if page.NextAfterRowID != got["conv-beta"] || calls.Load() != 0 || len(warnings(logs)) != 1 {
		t.Fatalf("beta once known: read cursor %d, list %d, %d lookups\n%s", page.NextAfterRowID, got["conv-beta"], calls.Load(), logs)
	}

	// a reader that has not looked beta up yet, and whose lookup fails outright
	r2, logs2 := openReaderLogs(t, f.path)
	r2.lookupHook = failing
	list, err = r2.List(ctx, ListOptions{})
	got = lastRowIDs(list)
	if err != nil || len(list) != 3 || got["conv-beta"] != 0 ||
		got["conv-alpha"] != want["conv-alpha"] || got["conv-gamma"] != want["conv-gamma"] {
		t.Fatalf("list with a failed lookup: %+v, %v (want %v, beta 0)", list, err, want)
	}
	if w := warnings(logs2); len(w) != 1 || !strings.Contains(w[0], "failed=1") || !strings.Contains(w[0], "synthetic lookup failure") {
		t.Fatalf("want one warning for the failed lookup:\n%s", logs2)
	}
	r2.lookupHook = nil
	if list, err = r2.List(ctx, ListOptions{}); err != nil || lastRowIDs(list)["conv-beta"] != page.NextAfterRowID {
		t.Fatalf("beta after the failure: %+v, %v (read cursor %d)", list, err, page.NextAfterRowID)
	}
	for _, leak := range []string{"conv-", "talk"} {
		if strings.Contains(logs.String()+logs2.String(), leak) {
			t.Fatalf("log names a conversation (%q):\n%s%s", leak, logs, logs2)
		}
	}
}

// TestListLookupsShareOneBudget: no conversation has been looked up yet and
// every lookup stalls (a cold page cache). Each is waited for up to its own
// limit, and once the list's budget is spent the rest fall back without a
// lookup, so the list still returns in bounded time.
func TestListLookupsShareOneBudget(t *testing.T) {
	const total, written = 40, 30
	f := newFixture(t)
	id := func(i int) string { return fmt.Sprintf("conv-%02d", i) }
	want := map[string]int64{}
	for i := 0; i < total; i++ {
		f.composer(t, id(i), "Synthetic talk", "", int64(1_000+i), "completed", 1, false)
		f.user(t, id(i), "q1", "synthetic question", base)
		want[id(i)] = f.rowid(t, "bubbleId:"+id(i)+":q1")
	}
	r, logs := openReaderLogs(t, f.path)
	ctx := context.Background()

	const perLookup, budget = 200 * time.Millisecond, 500 * time.Millisecond
	restore := shortenLookups(t, perLookup, budget)
	var calls atomic.Int32
	r.lookupHook = func(ctx context.Context, _ string) error {
		calls.Add(1)
		return stall(ctx)
	}
	start := time.Now()
	list, err := r.List(ctx, ListOptions{Limit: MaxLimit})
	took := time.Since(start)
	settle(t, r)
	restore()
	if err != nil || len(list) != total {
		t.Fatalf("list with stalled lookups: %d conversations, %v", len(list), err)
	}
	// one after another the stalled lookups would take total*perLookup (8 s)
	if took > 3*time.Second {
		t.Fatalf("list took %v: the budget did not bound the lookups", took)
	}
	if n := calls.Load(); n < 1 || n >= total {
		t.Fatalf("%d lookups ran: past the budget the rest must fall back without one", n)
	}
	for _, c := range list {
		if c.LastRowID != 0 {
			t.Fatalf("%s: last_rowid %d from a lookup that never ended", c.ID, c.LastRowID)
		}
	}
	if w := warnings(logs); len(w) != 1 || !strings.Contains(w[0], fmt.Sprintf("failed=%d", total)) ||
		!strings.Contains(w[0], fmt.Sprintf("listed=%d", total)) {
		t.Fatalf("want one warning counting %d failed lookups:\n%s", total, logs)
	}

	// the stall is over: the next list looks every conversation up
	r.lookupHook = nil
	list, err = r.List(ctx, ListOptions{Limit: MaxLimit})
	if err != nil || len(list) != total {
		t.Fatalf("list after the stall: %d conversations, %v", len(list), err)
	}
	for _, c := range list {
		page, err := r.Read(ctx, c.ID, ReadOptions{})
		if err != nil || c.LastRowID != want[c.ID] || c.LastRowID != page.NextAfterRowID {
			t.Fatalf("%s after the stall: last_rowid %d, read cursor %d, want %d, %v", c.ID, c.LastRowID, page.NextAfterRowID, want[c.ID], err)
		}
	}

	// a bubble lands in most conversations: the list follows them without a
	// lookup, so lookups that would stall again cost nothing
	calls.Store(0)
	r.lookupHook = func(ctx context.Context, _ string) error {
		calls.Add(1)
		return stall(ctx)
	}
	for i := 0; i < written; i++ {
		f.user(t, id(i), "q2", "synthetic follow-up", base.Add(time.Second))
		f.composer(t, id(i), "Synthetic talk", "", int64(5_000+i), "none", 2, false)
		want[id(i)] = f.rowid(t, "bubbleId:"+id(i)+":q2")
	}
	list, err = r.List(ctx, ListOptions{Limit: MaxLimit})
	if err != nil || len(list) != total || calls.Load() != 0 {
		t.Fatalf("list after the bubbles: %d conversations, %d lookups, %v", len(list), calls.Load(), err)
	}
	for _, c := range list {
		if c.LastRowID != want[c.ID] {
			t.Fatalf("%s: last_rowid %d, want %d", c.ID, c.LastRowID, want[c.ID])
		}
	}
	if len(warnings(logs)) != 1 {
		t.Fatalf("a list without failures must not warn:\n%s", logs)
	}
	for _, leak := range []string{"conv-", "talk"} {
		if strings.Contains(logs.String(), leak) {
			t.Fatalf("log names a conversation (%q):\n%s", leak, logs)
		}
	}
}

func loadedAt(r *Reader) time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.loadedAt
}

// within fails the test unless ch is closed within five seconds.
func within(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal(what)
	}
}

// TestRefreshOutlivesACallerThatGivesUp: the first list of a cold index
// starts the full load, and its caller goes away (a page sent to the
// background, a CLI that timed out). The caller stops waiting at once, the
// load goes on to the end on its own, and the next caller finds the index
// loaded rather than starting the full load over.
func TestRefreshOutlivesACallerThatGivesUp(t *testing.T) {
	f := newFixture(t)
	f.composer(t, "c1", "One", "", 1_000, "completed", 1, false)
	r := openReader(t, f.path)
	entered, release := make(chan struct{}), make(chan struct{})
	var runs atomic.Int32
	r.refreshHook = func(ctx context.Context) error {
		if runs.Add(1) == 1 {
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	gaveUp := make(chan error, 1)
	go func() {
		_, err := r.List(ctx, ListOptions{})
		gaveUp <- err
	}()
	within(t, entered, "the first list started no load")
	r.mu.Lock()
	load := r.running
	r.mu.Unlock()
	cancel()
	select {
	case err := <-gaveUp:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("the caller that gave up: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the caller kept waiting after it gave up")
	}
	if !loadedAt(r).IsZero() {
		t.Fatal("the load finished before it was let go")
	}
	close(release)
	within(t, load.done, "the load the caller started did not finish")
	loaded := loadedAt(r)
	if load.err != nil || loaded.IsZero() {
		t.Fatalf("the load the caller started was dropped: %v", load.err)
	}
	l, err := r.List(context.Background(), ListOptions{})
	if err != nil || len(l) != 1 || l[0].ID != "c1" {
		t.Fatalf("list after the load: %+v %v", l, err)
	}
	if !loadedAt(r).Equal(loaded) {
		t.Fatal("the list after the load loaded every composer again")
	}
	if got := runs.Load(); got != 2 {
		t.Fatalf("%d refreshes: want the detached load and one refresh after it", got)
	}
}

// TestAGoneCallerStartsNoRefresh: a caller that gave up before it asked
// gets its error and leaves no refresh running that nobody waits for.
func TestAGoneCallerStartsNoRefresh(t *testing.T) {
	f := newFixture(t)
	f.composer(t, "c1", "One", "", 1_000, "completed", 1, false)
	r := openReader(t, f.path)
	r.refreshHook = stall // a refresh that started would still be running below
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := r.List(ctx, ListOptions{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("list for a caller that gave up: %v", err)
	}
	r.mu.Lock()
	started := r.running != nil || r.queued != nil
	r.mu.Unlock()
	if started {
		t.Fatal("a refresh started that nobody waits for")
	}
}

// TestCallersDuringARefreshShareTheNextOne: callers arriving while a refresh
// runs wait for it and then share one more refresh, which starts after they
// called: each sees what was written before it asked, and five callers cost
// one refresh between them.
func TestCallersDuringARefreshShareTheNextOne(t *testing.T) {
	f := newFixture(t)
	f.composer(t, "c1", "One", "", 1_000, "completed", 1, false)
	r := openReader(t, f.path)
	if _, err := r.List(context.Background(), ListOptions{}); err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	var runs atomic.Int32
	r.refreshHook = func(ctx context.Context) error {
		if runs.Add(1) == 1 {
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	}
	first := make(chan error, 1)
	go func() { first <- r.refresh(context.Background()) }()
	within(t, entered, "the refresh did not start")
	// written after the running refresh has read the table, before the callers ask
	f.composer(t, "c2", "Two", "", 2_000, "completed", 1, false)
	const callers = 5
	lists, errs := make([][]Conversation, callers), make([]error, callers)
	var wg sync.WaitGroup
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			lists[i], errs[i] = r.List(context.Background(), ListOptions{})
		}(i)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		r.mu.Lock()
		joined := 0
		if r.queued != nil {
			joined = r.queued.joined
		}
		r.mu.Unlock()
		if joined == callers {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d of %d callers queued behind the running refresh", joined, callers)
		}
		time.Sleep(time.Millisecond)
	}
	close(release)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	for i := range lists {
		if errs[i] != nil || len(lists[i]) != 2 || lists[i][0].ID != "c2" {
			t.Fatalf("caller %d got a refresh that started before it asked: %+v %v", i, lists[i], errs[i])
		}
	}
	if got := runs.Load(); got != 2 {
		t.Fatalf("%d refreshes for one running and %d queued callers, want 2", got, callers)
	}
}

// TestCloseStopsARunningRefresh: a refresh nobody waits for any more still
// ends when the reader closes, a caller queued behind it gets an answer
// rather than waiting for ever, and a closed reader refreshes no more.
func TestCloseStopsARunningRefresh(t *testing.T) {
	f := newFixture(t)
	f.composer(t, "c1", "One", "", 1_000, "completed", 1, false)
	r, err := Open(f.path, V3_23_12, nil)
	if err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{})
	var runs atomic.Int32
	r.refreshHook = func(ctx context.Context) error {
		if runs.Add(1) == 1 {
			close(entered)
		}
		return stall(ctx)
	}
	ctx, cancel := context.WithCancel(context.Background())
	gaveUp := make(chan struct{})
	go func() {
		r.List(ctx, ListOptions{})
		close(gaveUp)
	}()
	within(t, entered, "the first list started no refresh")
	queued := make(chan error, 1)
	go func() {
		_, err := r.List(context.Background(), ListOptions{})
		queued <- err
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		r.mu.Lock()
		waiting := r.queued != nil && r.queued.joined == 1
		r.mu.Unlock()
		if waiting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the second caller did not queue behind the running refresh")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	within(t, gaveUp, "the caller kept waiting after it gave up")
	closed := make(chan error, 1)
	go func() { closed <- r.Close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close waited on a refresh it should have ended")
	}
	select {
	case err := <-queued:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("the caller queued when the reader closed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the caller queued when the reader closed got no answer")
	}
	if _, err := r.List(context.Background(), ListOptions{}); !errors.Is(err, errClosed) {
		t.Fatalf("list on a closed reader: %v", err)
	}
	if err := r.Close(); err != nil {
		t.Fatalf("closing again: %v", err)
	}
}

func seedConversation(t *testing.T, f *fixture) {
	f.composer(t, "c1", "One", "", 1_000, "completed", 6, false)
	f.user(t, "c1", "b1", "synthetic question one", base)
	f.thinking(t, "c1", "b2", base.Add(1*time.Second))
	f.tool(t, "c1", "b3", "run_terminal_command_v2", map[string]any{"command": "go   test\n ./...", "cwd": "/w"}, base.Add(2*time.Second))
	f.assistant(t, "c1", "b4", "synthetic answer one", base.Add(3*time.Second))
	f.user(t, "c1", "b5", "synthetic question two", base.Add(4*time.Second))
	f.assistant(t, "c1", "b6", "synthetic answer two", base.Add(5*time.Second))
	f.user(t, "other", "x1", "belongs elsewhere", base)
}

func TestReadReturnsOnlyUserReplyAndToolSummary(t *testing.T) {
	f := newFixture(t)
	seedConversation(t, f)
	r := openReader(t, f.path)
	page, err := r.Read(context.Background(), "c1", ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, b := range page.Bubbles {
		got = append(got, b.Role+":"+b.ID)
	}
	if strings.Join(got, ",") != "user:b1,tool:b3,assistant:b4,user:b5,assistant:b6" {
		t.Fatalf("bubbles: %v", got)
	}
	tool := page.Bubbles[1].Tool
	if tool == nil || tool.Name != "run_terminal_command_v2" || tool.Summary != "go test ./..." || tool.Status != "completed" {
		t.Fatalf("tool: %+v", tool)
	}
	if page.Bubbles[0].CreatedAt != base.UnixMilli() || page.Bubbles[0].Text != "synthetic question one" {
		t.Fatalf("user bubble: %+v", page.Bubbles[0])
	}
	raw, _ := json.Marshal(page)
	for _, leak := range []string{"SYNTHETIC-TOOL-RESULT", "hidden reasoning", "synthetic-not-a-key", "belongs elsewhere", "AAAA"} {
		if strings.Contains(string(raw), leak) {
			t.Fatalf("read leaked %q: %s", leak, raw)
		}
	}
	if page.NextAfterRowID != page.Bubbles[len(page.Bubbles)-1].RowID {
		t.Fatalf("cursor %d", page.NextAfterRowID)
	}
}

// Cursor stores a shell call's description in its parameters as
// commandDescription; the tool row says that, not the command.
func TestReadToolSummaryTakesAStoredShellDescription(t *testing.T) {
	f := newFixture(t)
	f.composer(t, "c1", "One", "", 1_000, "completed", 2, false)
	f.user(t, "c1", "b1", "synthetic question one", base)
	f.tool(t, "c1", "b2", "run_terminal_command_v2", map[string]any{"command": "Start-Sleep -Seconds 8", "commandDescription": "Sleep for 8 seconds", "cwd": "/w"}, base.Add(time.Second))
	r := openReader(t, f.path)
	page, err := r.Read(context.Background(), "c1", ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Bubbles) != 2 {
		t.Fatalf("bubbles: %d", len(page.Bubbles))
	}
	if tool := page.Bubbles[1].Tool; tool == nil || tool.Summary != "Sleep for 8 seconds" {
		t.Fatalf("tool: %+v", tool)
	}
}

func TestReadPaginates(t *testing.T) {
	f := newFixture(t)
	seedConversation(t, f)
	r := openReader(t, f.path)
	ctx := context.Background()
	latest, _ := r.Read(ctx, "c1", ReadOptions{Limit: 2})
	if len(latest.Bubbles) != 2 || latest.Bubbles[0].ID != "b5" || latest.Bubbles[1].ID != "b6" {
		t.Fatalf("latest page: %+v", latest.Bubbles)
	}
	older, _ := r.Read(ctx, "c1", ReadOptions{Limit: 2, BeforeRowID: latest.Bubbles[0].RowID})
	if len(older.Bubbles) != 2 || older.Bubbles[0].ID != "b3" || older.Bubbles[1].ID != "b4" {
		t.Fatalf("older page: %+v", older.Bubbles)
	}
	none, _ := r.Read(ctx, "c1", ReadOptions{AfterRowID: latest.NextAfterRowID})
	if len(none.Bubbles) != 0 || none.NextAfterRowID != latest.NextAfterRowID {
		t.Fatalf("nothing new must keep the cursor: %+v", none)
	}
	f.user(t, "c1", "b7", "synthetic question three", base.Add(6*time.Second))
	f.assistant(t, "c1", "b8", "synthetic answer three", base.Add(7*time.Second))
	inc, _ := r.Read(ctx, "c1", ReadOptions{AfterRowID: latest.NextAfterRowID})
	if len(inc.Bubbles) != 2 || inc.Bubbles[0].ID != "b7" || inc.NextAfterRowID <= latest.NextAfterRowID {
		t.Fatalf("incremental: %+v", inc)
	}
}

func TestReadRejectsHostileIDs(t *testing.T) {
	f := newFixture(t)
	seedConversation(t, f)
	r := openReader(t, f.path)
	for _, id := range []string{"", "c1:", "c1;x", "%", "c1' OR 1=1 --", strings.Repeat("a", 65), "../c1"} {
		if _, err := r.Read(context.Background(), id, ReadOptions{}); err == nil {
			t.Fatalf("id %q accepted", id)
		}
	}
}

func TestReadMissingComposer(t *testing.T) {
	f := newFixture(t)
	f.composer(t, "empty", "Empty", "", 1_000, "completed", 0, false)
	r := openReader(t, f.path)
	page, err := r.Read(context.Background(), "empty", ReadOptions{})
	if err != nil || len(page.Bubbles) != 0 {
		t.Fatalf("empty composer: %v bubbles %d", err, len(page.Bubbles))
	}
	if _, err := r.Read(context.Background(), "does-not-exist", ReadOptions{}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
	if _, err := r.Read(context.Background(), "bad id", ReadOptions{}); !errors.Is(err, ErrBadID) {
		t.Fatalf("bad id: %v", err)
	}
}

func TestLongTextIsCapped(t *testing.T) {
	f := newFixture(t)
	f.composer(t, "c1", "One", "", 1_000, "completed", 1, false)
	f.user(t, "c1", "b1", strings.Repeat("长", MaxBubbleText), base)
	r := openReader(t, f.path)
	page, _ := r.Read(context.Background(), "c1", ReadOptions{})
	if b := page.Bubbles[0]; len(b.Text) > MaxBubbleText || !b.Truncated {
		t.Fatalf("len %d truncated %v", len(b.Text), b.Truncated)
	}
}

func TestReaderIsReadOnly(t *testing.T) {
	if strings.Contains(DSN(`C:\x\state.vscdb`), "immutable") || !strings.Contains(DSN("/x/state.vscdb"), "mode=ro") {
		t.Fatalf("dsn: %s", DSN("/x/state.vscdb"))
	}
	f := newFixture(t)
	seedConversation(t, f)
	r := openReader(t, f.path)
	if _, err := r.db.Exec(`INSERT INTO cursorDiskKV (key, value) VALUES ('x', 'y')`); err == nil {
		t.Fatal("reader connection accepted a write")
	}
	if _, err := r.db.Exec(`DELETE FROM cursorDiskKV`); err == nil {
		t.Fatal("reader connection accepted a delete")
	}
	var n int
	if err := f.w.QueryRow(`SELECT count(*) FROM cursorDiskKV`).Scan(&n); err != nil || n != 8 {
		t.Fatalf("rows after write attempts: %d %v", n, err)
	}
}

// TestReadWhileCursorWrites stands in for "Cursor is generating": a writer
// keeps inserting bubbles in WAL mode while the reader reads.
func TestReadWhileCursorWrites(t *testing.T) {
	f := newFixture(t)
	seedConversation(t, f)
	r := openReader(t, f.path)
	stop := make(chan struct{})
	var wrote atomic.Int32
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			tx, err := f.w.Begin()
			if err != nil {
				continue
			}
			raw, _ := json.Marshal(map[string]any{"bubbleId": fmt.Sprintf("w%d", i), "type": 2, "text": "synthetic stream", "createdAt": base.Format("2006-01-02T15:04:05.000Z")})
			_, _ = tx.Exec(`INSERT INTO cursorDiskKV (key, value) VALUES (?, ?)`, fmt.Sprintf("bubbleId:c1:w%d", i), string(raw))
			time.Sleep(2 * time.Millisecond) // hold the write transaction open briefly
			if tx.Commit() == nil {
				wrote.Add(1)
			}
		}
	}()
	deadline := time.Now().Add(400 * time.Millisecond)
	reads := 0
	for time.Now().Before(deadline) {
		page, err := r.Read(context.Background(), "c1", ReadOptions{Limit: 20})
		if err != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("read during writes: %v", err)
		}
		if len(page.Bubbles) == 0 {
			t.Fatal("committed bubbles missing")
		}
		if _, err := r.List(context.Background(), ListOptions{}); err != nil {
			t.Fatalf("list during writes: %v", err)
		}
		reads++
	}
	close(stop)
	wg.Wait()
	if reads < 3 || wrote.Load() == 0 {
		t.Fatalf("reads %d writes %d", reads, wrote.Load())
	}
}

// TestReadAfterCursorClosed: once the writer is gone (WAL checkpointed and
// its side files removed) the read-only reader still works.
func TestReadAfterCursorClosed(t *testing.T) {
	f := newFixture(t)
	seedConversation(t, f)
	if err := f.w.Close(); err != nil {
		t.Fatal(err)
	}
	r := openReader(t, f.path)
	page, err := r.Read(context.Background(), "c1", ReadOptions{})
	if err != nil || len(page.Bubbles) != 5 {
		t.Fatalf("read with no writer: %d bubbles, %v", len(page.Bubbles), err)
	}
}

func TestPathsWithSpacesAndUnicode(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "Application Support", "Cursor 数据#1")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "state.vscdb")
	w, err := sql.Open("sqlite", fileURI(path))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Exec(`CREATE TABLE cursorDiskKV (key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB)`); err != nil {
		t.Fatal(err)
	}
	w.Close()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("uri escaping created the file elsewhere: %v", err)
	}
	if _, err := openReader(t, path).List(context.Background(), ListOptions{}); err != nil {
		t.Fatalf("list on a path with spaces: %v", err)
	}
}

func TestOpenMissingFile(t *testing.T) {
	if _, err := Open(filepath.Join(t.TempDir(), "absent.vscdb"), V3_23_12, nil); err == nil {
		t.Fatal("missing file accepted")
	}
}

func TestCheckRecognisesTheShape(t *testing.T) {
	f := newFixture(t)
	seedConversation(t, f)
	if err := openReader(t, f.path).Check(context.Background()); err != nil {
		t.Fatalf("synthetic 3.23.12 db: %v", err)
	}
	other := filepath.Join(t.TempDir(), "other.vscdb")
	w, _ := sql.Open("sqlite", fileURI(other))
	_, _ = w.Exec(`CREATE TABLE ItemTable (key TEXT, value BLOB)`)
	w.Close()
	if err := openReader(t, other).Check(context.Background()); err == nil {
		t.Fatal("db without cursorDiskKV passed the check")
	}
}

func TestMappingFor(t *testing.T) {
	if m, ok := MappingFor("3.23.12"); !ok || m.Version != "3.23.12" {
		t.Fatal("3.23.12 mapping missing")
	}
	if m, ok := MappingFor("3.32.24"); !ok || m.Version != "3.32.24" || m.ComposerPrefix != V3_23_12.ComposerPrefix {
		t.Fatal("3.32.24 mapping missing or keys changed")
	}
	if _, ok := MappingFor("9.9.9"); ok {
		t.Fatal("unknown version must not claim a mapping")
	}
	if DefaultPath() == "" || !strings.HasSuffix(filepath.ToSlash(DefaultPath()), "User/globalStorage/state.vscdb") {
		t.Fatalf("default path %q", DefaultPath())
	}
	_ = os.Getenv
}
