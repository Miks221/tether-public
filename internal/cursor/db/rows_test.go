package db

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// shorten sets one limit of the row index until the test ends. Call it
// before the reader is opened.
func shorten[T any](t *testing.T, p *T, v T) {
	t.Helper()
	old := *p
	*p = v
	t.Cleanup(func() { *p = old })
}

// readBoth reads one window from the row index and through the key index,
// and fails unless the two agree. indexed: the row index held the window.
func readBoth(t *testing.T, r *Reader, conv string, opt ReadOptions) (page Page, indexed bool) {
	t.Helper()
	ctx := context.Background()
	limit := clamp(opt.Limit)
	scan := min(limit*4, 2000)
	want, err := r.readByKey(ctx, conv, opt, limit, scan)
	if err != nil {
		t.Fatal(err)
	}
	page, indexed, err = r.readIndexed(ctx, conv, opt, limit, scan)
	if err != nil {
		t.Fatal(err)
	}
	if !indexed {
		return want, false
	}
	a, _ := json.Marshal(page)
	b, _ := json.Marshal(want)
	if string(a) != string(b) {
		t.Fatalf("read %+v of %s\nrow index: %s\nkey index: %s", opt, conv, a, b)
	}
	return page, true
}

// readEverything reads conv in pages of limit every way a page does: the
// latest page, back to the first row, and forward again from there. It
// returns how many of the reads the row index answered, and how many it
// did not.
func readEverything(t *testing.T, r *Reader, conv string, limit int) (indexed, byKey int) {
	t.Helper()
	count := func(ok bool) {
		if ok {
			indexed++
		} else {
			byKey++
		}
	}
	page, ok := readBoth(t, r, conv, ReadOptions{Limit: limit})
	count(ok)
	oldest := page.NextBeforeRowID
	for before := page.NextBeforeRowID; before > 0; {
		page, ok = readBoth(t, r, conv, ReadOptions{Limit: limit, BeforeRowID: before})
		count(ok)
		if page.NextBeforeRowID == 0 || page.NextBeforeRowID >= before {
			break
		}
		before = page.NextBeforeRowID
		oldest = before
	}
	for after := max(oldest-1, 1); ; {
		page, ok = readBoth(t, r, conv, ReadOptions{Limit: limit, AfterRowID: after})
		count(ok)
		if page.NextAfterRowID <= after {
			break
		}
		after = page.NextAfterRowID
	}
	return indexed, byKey
}

// talk writes bubbles from..to of conv, of every kind a conversation holds,
// with a row of another conversation between them.
func talk(t *testing.T, f *fixture, conv string, from, to int) {
	t.Helper()
	for i := from; i < to; i++ {
		at := base.Add(time.Duration(i) * time.Second)
		bid := fmt.Sprintf("b%03d", i)
		switch i % 4 {
		case 0:
			f.user(t, conv, bid, fmt.Sprintf("synthetic question %d", i), at)
		case 1:
			f.thinking(t, conv, bid, at)
		case 2:
			f.tool(t, conv, bid, "read_file_v2", map[string]any{"targetFile": fmt.Sprintf("/w/file%d.go", i)}, at)
		default:
			f.assistant(t, conv, bid, fmt.Sprintf("synthetic answer %d", i), at)
		}
		if i%3 == 0 {
			f.user(t, "other", fmt.Sprintf("x%03d", i), "belongs elsewhere", at)
		}
	}
}

func (f *fixture) drop(t *testing.T, key string) {
	t.Helper()
	if _, err := f.w.Exec(`DELETE FROM cursorDiskKV WHERE key = ?`, key); err != nil {
		t.Fatal(err)
	}
}

// TestReadsFromTheRowIndexMatchTheKeyIndex: a conversation short enough to
// be held whole is read from the row index alone, every window of it, and
// each window is what the key index gives, also after bubbles landed, were
// rewritten (Cursor replaces the row: the key gets a new rowid) and deleted.
func TestReadsFromTheRowIndexMatchTheKeyIndex(t *testing.T) {
	f := newFixture(t)
	f.composer(t, "c1", "One", "", 1_000, "completed", 40, false)
	f.composer(t, "other", "Other", "", 900, "completed", 20, false)
	talk(t, f, "c1", 0, 40)
	r := openReader(t, f.path)
	for _, limit := range []int{1, 3, 7, 50} {
		if _, byKey := readEverything(t, r, "c1", limit); byKey != 0 {
			t.Fatalf("limit %d: %d reads of a short conversation went through the key index", limit, byKey)
		}
	}
	talk(t, f, "c1", 40, 60)
	for _, i := range []int{3, 22, 43, 59} { // rewritten: a new rowid each
		f.assistant(t, "c1", fmt.Sprintf("b%03d", i), fmt.Sprintf("synthetic answer %d, rewritten", i), base.Add(time.Duration(i)*time.Second))
		f.user(t, "other", fmt.Sprintf("y%03d", i), "belongs elsewhere", base)
	}
	for _, i := range []int{0, 30, 58} {
		f.drop(t, fmt.Sprintf("bubbleId:c1:b%03d", i))
	}
	for _, limit := range []int{1, 3, 7, 50} {
		if _, byKey := readEverything(t, r, "c1", limit); byKey != 0 {
			t.Fatalf("limit %d after the writes: %d reads went through the key index", limit, byKey)
		}
	}
	page, err := r.Read(context.Background(), "c1", ReadOptions{Limit: 500})
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]int{}
	for _, b := range page.Bubbles {
		seen[b.ID]++
		if b.ID == "b043" && !strings.HasSuffix(b.Text, "rewritten") {
			t.Fatalf("a rewritten bubble reads as it was: %+v", b)
		}
	}
	if seen["b043"] != 1 || seen["b059"] != 1 || seen["b000"] != 0 || seen["b030"] != 0 || seen["b058"] != 0 {
		t.Fatalf("rewritten bubbles once, deleted ones gone: %v", seen)
	}
	list, err := r.List(context.Background(), ListOptions{})
	if err != nil || lastRowIDs(list)["c1"] != f.rowid(t, "bubbleId:c1:b059") {
		t.Fatalf("last_rowid %v, want the rewritten b059 at %d: %v", lastRowIDs(list), f.rowid(t, "bubbleId:c1:b059"), err)
	}
}

// TestALongConversationIsReadFromItsNewestRows: only the newest rows of a
// long conversation are kept. The latest page, the pages just before it and
// the polling reads come from the row index; paging far back, or polling
// from a cursor older than the index, goes through the key index and still
// reads the same rows.
func TestALongConversationIsReadFromItsNewestRows(t *testing.T) {
	shorten(t, &seedMax, 16)
	f := newFixture(t)
	f.composer(t, "c1", "One", "", 1_000, "completed", 80, false)
	f.composer(t, "other", "Other", "", 900, "completed", 20, false)
	talk(t, f, "c1", 0, 80)
	r := openReader(t, f.path)
	latest, ok := readBoth(t, r, "c1", ReadOptions{Limit: 3})
	if !ok || len(latest.Bubbles) != 3 {
		t.Fatalf("latest page: indexed %v, %+v", ok, latest)
	}
	if _, ok := readBoth(t, r, "c1", ReadOptions{Limit: 2, BeforeRowID: latest.NextBeforeRowID}); !ok {
		t.Fatal("the page before the latest must come from the row index")
	}
	if _, ok := readBoth(t, r, "c1", ReadOptions{Limit: 3, AfterRowID: latest.NextAfterRowID}); !ok {
		t.Fatal("polling after the latest page must come from the row index")
	}
	first := f.rowid(t, "bubbleId:c1:b000")
	if page, ok := readBoth(t, r, "c1", ReadOptions{Limit: 3, AfterRowID: first}); ok || len(page.Bubbles) != 3 {
		t.Fatalf("polling from the first row: indexed %v, %+v", ok, page)
	}
	if page, ok := readBoth(t, r, "c1", ReadOptions{Limit: 3, BeforeRowID: first + 20}); ok || len(page.Bubbles) == 0 {
		t.Fatalf("a page far back: indexed %v, %+v", ok, page)
	}
	talk(t, f, "c1", 80, 120)
	f.assistant(t, "c1", "b075", "synthetic answer 75, rewritten", base)
	for _, limit := range []int{1, 4, 50} {
		indexed, byKey := readEverything(t, r, "c1", limit)
		if indexed == 0 || byKey == 0 {
			t.Fatalf("limit %d: %d reads from the row index, %d through the key index", limit, indexed, byKey)
		}
	}
	// rows written since the reader opened are all held: polling over them
	// never needs the key index
	if page, ok := readBoth(t, r, "c1", ReadOptions{Limit: 500, AfterRowID: latest.NextAfterRowID}); !ok || len(page.Bubbles) != 31 {
		t.Fatalf("polling over the new rows: indexed %v, %d bubbles", ok, len(page.Bubbles))
	}
}

// TestAKnownConversationIsNotLookedUpAgain: the statement that walks a
// conversation's keys runs once per conversation. Lists and reads after it,
// with bubbles landing in between, take their rows from the walk of the
// written rows.
func TestAKnownConversationIsNotLookedUpAgain(t *testing.T) {
	f := newFixture(t)
	for _, id := range []string{"c1", "c2", "c3"} {
		f.composer(t, id, "Talk "+id, "", 1_000, "completed", 2, false)
		f.user(t, id, "b1", "synthetic question", base)
	}
	r := openReader(t, f.path)
	var calls atomic.Int32
	r.lookupHook = func(context.Context, string) error {
		calls.Add(1)
		return nil
	}
	ctx := context.Background()
	if _, err := r.List(ctx, ListOptions{}); err != nil || calls.Load() != 3 {
		t.Fatalf("first list: %d lookups, %v", calls.Load(), err)
	}
	// a conversation that starts after the reader opened is listed without
	// one; its first read runs one, for the rows it may have had before
	f.composer(t, "c4", "Talk c4", "", 2_000, "none", 1, false)
	f.user(t, "c4", "b1", "synthetic question", base)
	if _, err := r.List(ctx, ListOptions{}); err != nil || calls.Load() != 3 {
		t.Fatalf("list with a new conversation: %d lookups, %v", calls.Load(), err)
	}
	for round := 0; round < 3; round++ {
		for _, id := range []string{"c1", "c2", "c3", "c4"} {
			latest, err := r.Read(ctx, id, ReadOptions{})
			if err != nil || len(latest.Bubbles) == 0 {
				t.Fatalf("%s round %d: %+v, %v", id, round, latest, err)
			}
			bid := fmt.Sprintf("r%d", round)
			f.assistant(t, id, bid, "synthetic answer", base.Add(time.Second))
			f.rewrite(t, id, map[string]any{"lastUpdatedAt": 3_000 + round})
			inc, err := r.Read(ctx, id, ReadOptions{AfterRowID: latest.NextAfterRowID})
			if err != nil || len(inc.Bubbles) != 1 || inc.Bubbles[0].ID != bid {
				t.Fatalf("%s round %d: polled %+v, %v", id, round, inc, err)
			}
			list, err := r.List(ctx, ListOptions{})
			if err != nil || lastRowIDs(list)[id] != inc.NextAfterRowID {
				t.Fatalf("%s round %d: list %v, read cursor %d, %v", id, round, lastRowIDs(list), inc.NextAfterRowID, err)
			}
		}
	}
	if n := calls.Load(); n != 4 {
		t.Fatalf("%d lookups ran, want one for each conversation", n)
	}
}

// TestARowIDHandedOutAgainIsSeen: Cursor deletes the table's last row and
// the next row written, of another conversation, gets its rowid. The walk
// has been past that rowid; it reads the table's end again and files the
// row under the conversation it belongs to now.
func TestARowIDHandedOutAgainIsSeen(t *testing.T) {
	f := newFixture(t)
	f.composer(t, "c1", "One", "", 1_000, "completed", 2, false)
	f.composer(t, "c2", "Two", "", 2_000, "completed", 2, false)
	f.user(t, "c1", "b1", "synthetic question", base)
	f.user(t, "c2", "x1", "synthetic question", base)
	f.assistant(t, "c2", "x2", "synthetic answer", base.Add(time.Second))
	r := openReader(t, f.path)
	ctx := context.Background()
	one, _ := r.Read(ctx, "c1", ReadOptions{})
	two, _ := r.Read(ctx, "c2", ReadOptions{})
	if len(one.Bubbles) != 1 || len(two.Bubbles) != 2 {
		t.Fatalf("before: %+v %+v", one, two)
	}
	reused := f.rowid(t, "bubbleId:c2:x2")
	f.drop(t, "bubbleId:c2:x2")
	f.assistant(t, "c1", "b2", "synthetic answer", base.Add(time.Second))
	if f.rowid(t, "bubbleId:c1:b2") != reused {
		t.Fatal("fixture: the new row must take the deleted row's rowid")
	}
	inc, ok := readBoth(t, r, "c1", ReadOptions{AfterRowID: one.NextAfterRowID})
	if !ok || len(inc.Bubbles) != 1 || inc.Bubbles[0].ID != "b2" {
		t.Fatalf("the row under a reused rowid: indexed %v, %+v", ok, inc)
	}
	if page, ok := readBoth(t, r, "c2", ReadOptions{}); !ok || len(page.Bubbles) != 1 || page.Bubbles[0].ID != "x1" {
		t.Fatalf("the conversation that lost the row: indexed %v, %+v", ok, page)
	}
	list, err := r.List(ctx, ListOptions{})
	if got := lastRowIDs(list); err != nil || got["c1"] != reused || got["c2"] != f.rowid(t, "bubbleId:c2:x1") {
		t.Fatalf("list: %v, %v", got, err)
	}
}

// TestTheRowIndexIsDroppedWhenTheWalkCannotVouchForIt: with every row it
// remembered from the table's end gone, or more rows written than one walk
// reads, the walk starts over. Lists and reads stay right, a composer
// changed meanwhile is read again, and the log says what happened without
// naming a conversation.
func TestTheRowIndexIsDroppedWhenTheWalkCannotVouchForIt(t *testing.T) {
	shorten(t, &tailKeep, 2)
	shorten(t, &touchChunk, 10)
	shorten(t, &touchScanMax, 50)
	f := newFixture(t)
	f.composer(t, "conv-one", "One talk", "", 1_000, "completed", 2, false)
	f.user(t, "conv-one", "b1", "synthetic question", base)
	f.assistant(t, "conv-one", "b2", "synthetic answer", base.Add(time.Second))
	r, logs := openReaderLogs(t, f.path)
	ctx := context.Background()
	check := func(what string, bubbles int) {
		t.Helper()
		page, ok := readBoth(t, r, "conv-one", ReadOptions{})
		list, err := r.List(ctx, ListOptions{})
		if err != nil || !ok || len(page.Bubbles) != bubbles || len(list) != 1 || list[0].LastRowID != page.NextAfterRowID {
			t.Fatalf("%s: indexed %v, %d bubbles, list %+v, %v", what, ok, len(page.Bubbles), list, err)
		}
	}
	check("before", 2)
	if len(warnings(logs)) != 0 {
		t.Fatalf("nothing happened yet:\n%s", logs)
	}

	// both rows at the table's end are rewritten: none the walk knew is left
	f.user(t, "conv-one", "b1", "synthetic question, rewritten", base)
	f.assistant(t, "conv-one", "b2", "synthetic answer, rewritten", base.Add(time.Second))
	check("after the table's end was rewritten", 2)
	if w := warnings(logs); len(w) != 1 || !strings.Contains(w[0], "history index dropped") || !strings.Contains(w[0], "why=tail") {
		t.Fatalf("want one warning for the drop:\n%s", logs)
	}

	// more rows than one walk reads, and a run that ended meanwhile
	talk(t, f, "conv-one", 10, 90)
	f.rewrite(t, "conv-one", map[string]any{"lastUpdatedAt": 9_000, "status": "aborted"})
	check("after a long burst", DefaultLimit)
	if w := warnings(logs); len(w) != 2 || !strings.Contains(w[1], "why=behind") {
		t.Fatalf("want a second warning for the burst:\n%s", logs)
	}
	if list, _ := r.List(ctx, ListOptions{}); list[0].UpdatedAt != 9_000 || list[0].Status != "aborted" {
		t.Fatalf("the composer was not read again: %+v", list[0])
	}
	for _, leak := range []string{"conv-", "talk"} {
		if strings.Contains(logs.String(), leak) {
			t.Fatalf("log names a conversation (%q):\n%s", leak, logs)
		}
	}
}

// TestTheRowIndexStaysWithinItsLimits: a conversation that keeps growing
// keeps only its newer rows, and conversations nobody opened are forgotten
// once there are too many. What is asked for afterwards is still right.
func TestTheRowIndexStaysWithinItsLimits(t *testing.T) {
	shorten(t, &seedMax, 8)
	shorten(t, &idsMax, 16)
	shorten(t, &convsMax, 4)
	f := newFixture(t)
	f.composer(t, "c1", "One", "", 1_000, "completed", 2, false)
	f.composer(t, "other", "Other", "", 900, "completed", 2, false)
	f.user(t, "c1", "b000", "synthetic question", base)
	r := openReader(t, f.path)
	ctx := context.Background()
	if _, err := r.List(ctx, ListOptions{}); err != nil {
		t.Fatal(err)
	}
	talk(t, f, "c1", 1, 61)
	for i := 0; i < 12; i++ {
		id := fmt.Sprintf("side%02d", i)
		f.composer(t, id, "Side", "", int64(100+i), "completed", 1, false)
		f.user(t, id, "b1", "synthetic question", base)
	}
	list, err := r.List(ctx, ListOptions{})
	if err != nil || len(list) != 14 {
		t.Fatalf("list: %d conversations, %v", len(list), err)
	}
	for _, c := range list {
		page, ok := readBoth(t, r, c.ID, ReadOptions{Limit: 1}) // a page the rows kept can fill
		if !ok || len(page.Bubbles) == 0 || c.LastRowID != page.NextAfterRowID {
			t.Fatalf("%s: indexed %v, last_rowid %d, read cursor %d", c.ID, ok, c.LastRowID, page.NextAfterRowID)
		}
	}
	for _, limit := range []int{2, 50} {
		if indexed, _ := readEverything(t, r, "c1", limit); indexed == 0 {
			t.Fatalf("limit %d: nothing came from the row index", limit)
		}
	}
	f.assistant(t, "c1", "b061", "synthetic answer", base)
	if err := r.Follow(ctx); err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	convs, most := len(r.convs), 0
	for _, e := range r.convs {
		most = max(most, len(e.ids))
	}
	r.mu.Unlock()
	if convs > 4 || most > 16 {
		t.Fatalf("%d conversations held (limit 4), %d rowids for one (limit 16)", convs, most)
	}
	if page, ok := readBoth(t, r, "c1", ReadOptions{Limit: 2}); !ok || page.Bubbles[1].ID != "b061" {
		t.Fatalf("latest page afterwards: indexed %v, %+v", ok, page)
	}
}

// TestWarmAndFollowLookUpTheListedConversations: Warm looks up what a list
// shows, so the list after it runs no lookup; Follow walks the written rows
// without a list, and after a drop of the index looks the listed
// conversations up again.
func TestWarmAndFollowLookUpTheListedConversations(t *testing.T) {
	shorten(t, &touchChunk, 10)
	shorten(t, &touchScanMax, 30)
	f := newFixture(t)
	for _, id := range []string{"c1", "c2", "c3"} {
		f.composer(t, id, "Talk "+id, "", 1_000, "completed", 2, false)
		f.user(t, id, "b1", "synthetic question", base)
	}
	f.composer(t, "draft", "Draft", "", 5_000, "none", 0, true) // not listed: not looked up
	r, logs := openReaderLogs(t, f.path)
	var calls atomic.Int32
	r.lookupHook = func(context.Context, string) error {
		calls.Add(1)
		return nil
	}
	ctx := context.Background()
	if err := r.Warm(ctx); err != nil || calls.Load() != 3 {
		t.Fatalf("warm: %d lookups, %v", calls.Load(), err)
	}
	f.assistant(t, "c2", "b2", "synthetic answer", base.Add(time.Second))
	if err := r.Follow(ctx); err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	held := len(r.convs["c2"].ids)
	r.mu.Unlock()
	list, err := r.List(ctx, ListOptions{})
	if err != nil || held != 2 || calls.Load() != 3 || lastRowIDs(list)["c2"] != f.rowid(t, "bubbleId:c2:b2") {
		t.Fatalf("after follow: %d rows held, %d lookups, list %v, %v", held, calls.Load(), lastRowIDs(list), err)
	}
	talk(t, f, "c3", 10, 60)
	if err := r.Follow(ctx); err != nil {
		t.Fatal(err)
	}
	if w := warnings(logs); len(w) != 1 || !strings.Contains(w[0], "why=behind") || calls.Load() != 6 {
		t.Fatalf("after a burst: %d lookups\n%s", calls.Load(), logs)
	}
	list, err = r.List(ctx, ListOptions{})
	if err != nil || calls.Load() != 6 || lastRowIDs(list)["c3"] != f.rowid(t, "bubbleId:c3:b059") {
		t.Fatalf("list after the drop: %d lookups, %v, %v", calls.Load(), lastRowIDs(list), err)
	}
}

// TestTheFullReloadDoesNotHoldUpLists: reading every composer record again
// takes seconds to minutes on a large database. A reader the node follows
// leaves it to Follow, which runs it beside the refreshes: a list during it
// is answered as usual, and what that list read is not overwritten by the
// reload's older copy. A deleted composer leaves the list without a reload.
func TestTheFullReloadDoesNotHoldUpLists(t *testing.T) {
	shorten(t, &fullReloadEvery, time.Hour)
	shorten(t, &reloadRetry, 0)
	f := newFixture(t)
	f.composer(t, "c1", "One", "", 1_000, "completed", 2, false)
	f.composer(t, "c2", "Two", "", 2_000, "completed", 2, false)
	f.composer(t, "c3", "Three", "", 3_000, "completed", 2, false)
	for _, id := range []string{"c1", "c2", "c3"} {
		f.user(t, id, "b1", "synthetic question", base)
	}
	r := openReader(t, f.path)
	ctx := context.Background()
	byID := func() map[string]Conversation {
		t.Helper()
		list, err := r.List(ctx, ListOptions{})
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]Conversation{}
		for _, c := range list {
			out[c.ID] = c
		}
		return out
	}
	if len(byID()) != 3 {
		t.Fatal("first list")
	}
	loaded := loadedAt(r)

	// a reader nobody follows reloads by itself once the records are old: a
	// title changed in place, with no row written, shows then
	f.rewrite(t, "c2", map[string]any{"name": "Two, renamed"})
	if c := byID()["c2"]; c.Title != "Two" || loadedAt(r) != loaded {
		t.Fatalf("no reload is due yet: %+v", c)
	}
	fullReloadEvery = 0
	if c := byID()["c2"]; c.Title != "Two, renamed" || !loadedAt(r).After(loaded) {
		t.Fatalf("an unfollowed reader must reload by itself: %+v", c)
	}
	loaded = loadedAt(r)

	// followed, a list never reloads; Follow does
	fullReloadEvery = time.Hour
	if err := r.Follow(ctx); err != nil || loadedAt(r) != loaded {
		t.Fatalf("follow with no reload due: %v", err)
	}
	fullReloadEvery = 0
	f.rewrite(t, "c3", map[string]any{"name": "Three, renamed"})
	if c := byID()["c3"]; c.Title != "Three" || loadedAt(r) != loaded {
		t.Fatalf("a list of a followed reader reloaded: %+v", c)
	}
	// while the reload runs a turn starts in c1 and a list reads it
	r.reloadHook = func() {
		f.user(t, "c1", "b2", "synthetic follow-up", base.Add(time.Second))
		f.rewrite(t, "c1", map[string]any{"lastUpdatedAt": 7_000, "unfinishedRunAt": 7_000})
		if c := byID()["c1"]; !c.Generating || c.UpdatedAt != 7_000 {
			t.Errorf("a list during the reload: %+v", c)
		}
	}
	if err := r.Follow(ctx); err != nil || !loadedAt(r).After(loaded) {
		t.Fatalf("follow with a reload due: %v", err)
	}
	r.reloadHook = nil
	fullReloadEvery = time.Hour
	r.mu.Lock()
	c1, c3 := r.composers["c1"], r.composers["c3"]
	r.mu.Unlock()
	if !c1.Generating || c1.UpdatedAt != 7_000 || c3.Title != "Three, renamed" {
		t.Fatalf("after the reload: c1 %+v, c3 %+v", c1, c3)
	}
	loaded = loadedAt(r)

	// a composer is deleted: gone from the next list, with no reload
	f.drop(t, "composerData:c2")
	if got := byID(); len(got) != 2 || got["c2"].ID != "" || loadedAt(r) != loaded {
		t.Fatalf("after a delete: %v", got)
	}
}
