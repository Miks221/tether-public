package node

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/protocol"
)

type fakeHistory struct {
	calls   sync.Mutex // a node may list from more than one goroutine
	list    []db.Conversation
	page    db.Page
	gotList db.ListOptions
	gotID   string
	gotRead db.ReadOptions
	err     error
}

func (f *fakeHistory) List(_ context.Context, opt db.ListOptions) ([]db.Conversation, error) {
	f.calls.Lock()
	defer f.calls.Unlock()
	f.gotList = opt
	out := append([]db.Conversation(nil), f.list...)
	if f.err != nil {
		return out, f.err
	}
	if opt.Only != nil {
		keep := map[string]bool{}
		for _, id := range opt.Only {
			keep[id] = true
		}
		picked := make([]db.Conversation, 0, len(opt.Only))
		for _, c := range out {
			if keep[c.ID] {
				picked = append(picked, c)
			}
		}
		return picked, nil
	}
	if opt.Workspace != "" {
		picked := make([]db.Conversation, 0, len(out))
		for _, c := range out {
			if db.WorkspaceMatch(opt.Workspace, c.Workspace) {
				picked = append(picked, c)
			}
		}
		out = picked
	}
	return out, nil
}

func (f *fakeHistory) Read(_ context.Context, id string, opt db.ReadOptions) (db.Page, error) {
	f.calls.Lock()
	defer f.calls.Unlock()
	f.gotID, f.gotRead = id, opt
	return f.page, f.err
}

// warmingHistory is a history whose warm-up fails the first fails times,
// as a count over a busy disk right after a restart does.
type warmingHistory struct {
	fakeHistory
	mu    sync.Mutex
	fails int
	calls int
}

func (w *warmingHistory) Warm(context.Context) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.calls++
	if w.calls <= w.fails {
		return errors.New("cursor db: count composers: context deadline exceeded")
	}
	return nil
}

func (w *warmingHistory) warmed() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.calls
}

func shortenWarmRetries(t *testing.T, waits ...time.Duration) {
	t.Helper()
	old := warmRetries
	warmRetries = waits
	t.Cleanup(func() { warmRetries = old })
}

func TestWarmHistoryRetriesUntilReady(t *testing.T) {
	n, logs := newTestNode(t)
	shortenWarmRetries(t, time.Millisecond, time.Millisecond, time.Millisecond)
	h := &warmingHistory{fails: 2}
	n.SetHistory(h)
	n.warmHistory(h)
	if got := h.warmed(); got != 3 {
		t.Fatalf("%d warm attempts, want 3", got)
	}
	if strings.Count(logs.String(), `"msg":"history warm failed"`) != 2 ||
		!strings.Contains(logs.String(), `"msg":"history ready"`) || !strings.Contains(logs.String(), `"attempts":3`) {
		t.Fatalf("log:\n%s", logs)
	}

	h = &warmingHistory{fails: 100}
	n.SetHistory(h)
	n.warmHistory(h)
	if got := h.warmed(); got != len(warmRetries)+1 {
		t.Fatalf("%d warm attempts, want %d and then give up", got, len(warmRetries)+1)
	}
}

func TestWarmHistoryStopsWithTheNode(t *testing.T) {
	n, logs := newTestNode(t)
	shortenWarmRetries(t, time.Hour)
	h := &warmingHistory{fails: 100}
	n.SetHistory(h)
	done := make(chan struct{})
	go func() {
		n.warmHistory(h)
		close(done)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(logs.String(), `"msg":"history warm failed"`) {
		if time.Now().After(deadline) {
			t.Fatal("no failed warm attempt")
		}
		time.Sleep(time.Millisecond)
	}
	n.Close()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the warm-up kept waiting to retry after the node closed")
	}
	if got := strings.Count(logs.String(), `"msg":"history warm failed"`); got != 1 {
		t.Fatalf("%d warm failures logged, want the one before the node closed:\n%s", got, logs)
	}
}

// followingHistory is a history that catches up when told to; the calls
// numbered in fails fail, as a walk over a busy disk does.
type followingHistory struct {
	fakeHistory
	mu    sync.Mutex
	fails map[int]bool
	calls int
}

func (f *followingHistory) Follow(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.fails[f.calls] {
		return errors.New("cursor db: written rows: context deadline exceeded")
	}
	return nil
}

func (f *followingHistory) followed() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// TestFollowHistoryKeepsCatchingUp: the node has the history source catch up
// on a timer, with no page asking; a run of failures is logged once, and the
// timer stops with the node.
func TestFollowHistoryKeepsCatchingUp(t *testing.T) {
	n, logs := newTestNode(t)
	old := historyFollowEvery
	historyFollowEvery = time.Millisecond
	t.Cleanup(func() { historyFollowEvery = old })
	h := &followingHistory{fails: map[int]bool{2: true, 3: true, 4: true, 7: true}}
	n.SetHistory(h)
	markCursorRunning(n)
	n.bg.Add(1)
	go n.followHistory()
	deadline := time.Now().Add(5 * time.Second)
	for h.followed() < 10 {
		if time.Now().After(deadline) {
			t.Fatalf("%d follows in five seconds", h.followed())
		}
		time.Sleep(time.Millisecond)
	}
	n.Close() // waits for the timer's goroutine
	stopped := h.followed()
	time.Sleep(20 * time.Millisecond)
	if got := h.followed(); got != stopped {
		t.Fatalf("still following after the node closed: %d then %d", stopped, got)
	}
	if got := strings.Count(logs.String(), `"msg":"history follow failed"`); got != 2 {
		t.Fatalf("%d follow failures logged, want one for each run of failures:\n%s", got, logs)
	}

	// a history that cannot follow is left alone
	n2, _ := newTestNode(t)
	n2.SetHistory(&fakeHistory{})
	markCursorRunning(n2)
	n2.bg.Add(1)
	go n2.followHistory()
	time.Sleep(10 * time.Millisecond)
	n2.Close()
}

func markCursorRunning(n *Node) {
	n.mu.Lock()
	n.cursorKnown, n.cursorRunning = true, true
	n.mu.Unlock()
}

// TestFollowHistoryOnlyWhileCursorRuns: with Cursor down, or a hold, the
// node neither warms nor follows; once Cursor runs it warms, then follows.
func TestFollowHistoryOnlyWhileCursorRuns(t *testing.T) {
	n, _ := newTestNode(t)
	old := historyFollowEvery
	historyFollowEvery = time.Millisecond
	t.Cleanup(func() { historyFollowEvery = old })
	h := &warmFollowHistory{}
	n.SetHistory(h)
	n.mu.Lock()
	n.cursorKnown = true
	n.mu.Unlock()
	n.bg.Add(1)
	go n.followHistory()
	time.Sleep(30 * time.Millisecond)
	if w, f := h.counts(); w != 0 || f != 0 {
		t.Fatalf("Cursor down: %d warms, %d follows", w, f)
	}
	markCursorRunning(n)
	n.kickHistory()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if w, f := h.counts(); w == 1 && f >= 3 {
			break
		}
		if time.Now().After(deadline) {
			w, f := h.counts()
			t.Fatalf("Cursor up: %d warms, %d follows", w, f)
		}
		time.Sleep(time.Millisecond)
	}
	if _, err := call(t, n, actionCursorHold, `{"for":"10m","reason":"db-maintenance"}`); err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond)
	_, before := h.counts()
	time.Sleep(30 * time.Millisecond)
	if _, after := h.counts(); after != before {
		t.Fatalf("followed during a hold: %d then %d", before, after)
	}
	n.Close()
}

type warmFollowHistory struct {
	fakeHistory
	mu           sync.Mutex
	warm, follow int
}

func (w *warmFollowHistory) Warm(context.Context) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.warm++
	return nil
}

func (w *warmFollowHistory) Follow(context.Context) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.follow++
	return nil
}

func (w *warmFollowHistory) counts() (int, int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.warm, w.follow
}

func call(t *testing.T, n *Node, action, args string) (any, error) {
	t.Helper()
	return n.Do(context.Background(), Caller{}, action, json.RawMessage(args))
}

func code(err error) string {
	var pe *protocol.Error
	if errors.As(err, &pe) {
		return pe.Code
	}
	return ""
}

func TestConversationsListMergesHookState(t *testing.T) {
	n, _ := newTestNode(t)
	h := &fakeHistory{list: []db.Conversation{
		{ID: "c1", Title: "One", UpdatedAt: 2, Status: "completed", Workspace: `C:\w\b`},
		{ID: "c2", Title: "Two", UpdatedAt: 1, Status: "none", Workspace: `C:\w\b`},
	}}
	n.SetHistory(h)
	hook(t, n, "sessionStart", `{"session_id":"c1","workspace_roots":["/c:/w/a"]}`)
	hook(t, n, "afterAgentThought", `{"conversation_id":"c1","text":"t"}`)
	res, err := call(t, n, "conversations.list", `{"limit":10,"workspace":"C:\\w\\b"}`)
	if err != nil {
		t.Fatal(err)
	}
	list := res.([]db.Conversation)
	// Molten is on and the version is unread, so the libraries are scanned to
	// the cap and the caller's limit is applied after the merge.
	if h.gotList.Limit != db.MaxLimit || h.gotList.Workspace != `C:\w\b` {
		t.Fatalf("scan options: %+v", h.gotList)
	}
	if len(list) != 2 {
		t.Fatalf("list %+v", list)
	}
	if list[0].Status != "generating" || !list[0].Generating || list[0].Workspace == "" {
		t.Fatalf("hook state not merged: %+v", list[0])
	}
	if list[1].Status != "none" || list[1].Workspace != `C:\w\b` {
		t.Fatalf("db fields must win when present: %+v", list[1])
	}
}

func TestConversationReadPassesAsk(t *testing.T) {
	n, _ := newTestNode(t)
	ask := &db.AskRecord{ID: "tc1", Title: "Pick", Questions: []db.AskAnswered{{Prompt: "Which?", Answers: []string{"Alpha"}}}}
	h := &fakeHistory{page: db.Page{Bubbles: []db.Bubble{
		{ID: "t1", RowID: 3, Role: "tool", Tool: &db.ToolCall{Name: "ask_question", Status: "completed", Ask: ask}},
	}, NextAfterRowID: 3}}
	n.SetHistory(h)
	res, err := call(t, n, "conversation.read", `{"id":"c1","limit":40}`)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(res)
	var page struct {
		Bubbles []db.Bubble `json:"bubbles"`
	}
	if json.Unmarshal(raw, &page) != nil || len(page.Bubbles) != 1 || page.Bubbles[0].Tool == nil || page.Bubbles[0].Tool.Ask == nil {
		t.Fatalf("ask not passed: %s", raw)
	}
	got := page.Bubbles[0].Tool.Ask
	if got.ID != "tc1" || got.Title != "Pick" || got.Questions[0].Answers[0] != "Alpha" {
		t.Fatalf("ask: %+v", got)
	}
}

func TestConversationReadPassesCursors(t *testing.T) {
	n, _ := newTestNode(t)
	h := &fakeHistory{page: db.Page{Bubbles: []db.Bubble{{ID: "b1", RowID: 7, Role: "user", Text: "x"}}, NextAfterRowID: 7}}
	n.SetHistory(h)
	res, err := call(t, n, "conversation.read", `{"id":"c1","after_rowid":5,"limit":3}`)
	if err != nil {
		t.Fatal(err)
	}
	if h.gotID != "c1" || h.gotRead.AfterRowID != 5 || h.gotRead.Limit != 3 {
		t.Fatalf("cursor not passed: %q %+v", h.gotID, h.gotRead)
	}
	if res.(cursorPage).NextAfterRowID != 7 {
		t.Fatalf("page: %+v", res)
	}
	if _, err := call(t, n, "conversation.read", `{}`); code(err) != protocol.CodeBadRequest {
		t.Fatalf("missing id: %v", err)
	}
	if _, err := call(t, n, "conversation.read", `{"id":5}`); code(err) != protocol.CodeBadRequest {
		t.Fatalf("wrong arg type: %v", err)
	}
	h.err = db.ErrBadID
	if _, err := call(t, n, "conversation.read", `{"id":"bad:id"}`); code(err) != protocol.CodeBadRequest {
		t.Fatalf("bad id: %v", err)
	}
}

func TestConversationReadMissing(t *testing.T) {
	n, _ := newTestNode(t)
	h := &fakeHistory{}
	n.SetHistory(h)
	h.err = db.ErrNotFound
	_, err := call(t, n, "conversation.read", `{"id":"does-not-exist"}`)
	if code(err) != protocol.CodeBadRequest || !strings.Contains(err.Error(), "no such conversation") {
		t.Fatalf("missing: %v", err)
	}
	h.err = db.ErrBadID
	_, err = call(t, n, "conversation.read", `{"id":"does-not-exist"}`)
	if code(err) != protocol.CodeBadRequest || !strings.Contains(err.Error(), "invalid conversation id") {
		t.Fatalf("bad id: %v", err)
	}
}

type relatedHistory struct {
	fakeHistory
	rel    db.Related
	errRel error
	calls  int
}

func (h *relatedHistory) Related(context.Context, string) (db.Related, error) {
	h.calls++
	return h.rel, h.errRel
}

func TestReadAttachesRelatedOnTheFirstPage(t *testing.T) {
	n, logs := newTestNode(t)
	h := &relatedHistory{rel: db.Related{Items: []db.RelatedItem{{
		ID: "c-task", Title: "Synthetic related title", Kind: "subagent",
	}}}}
	n.SetHistory(h)
	hook(t, n, "afterAgentThought", `{"conversation_id":"c-task","text":"t"}`)
	res, err := call(t, n, "conversation.read", `{"id":"c-main","limit":40}`)
	if err != nil {
		t.Fatal(err)
	}
	page := res.(cursorPage)
	if page.Related == nil || len(page.Related.Items) != 1 || page.Related.Items[0].ID != "c-task" || !page.Related.Items[0].Generating {
		t.Fatalf("related: %+v", page.Related)
	}
	if h.calls != 1 {
		t.Fatalf("related calls %d", h.calls)
	}
	if strings.Contains(logs.String(), "Synthetic related title") {
		t.Fatal("the title was logged")
	}
	res, err = call(t, n, "conversation.read", `{"id":"c-main","after_rowid":5,"limit":40}`)
	if err != nil {
		t.Fatal(err)
	}
	if res.(cursorPage).Related != nil || h.calls != 1 {
		t.Fatalf("a later page carries related=%v after %d lookups", res.(cursorPage).Related != nil, h.calls)
	}

	h.errRel = errors.New("related lookup failed")
	res, err = call(t, n, "conversation.read", `{"id":"c-main","limit":40}`)
	if err != nil {
		t.Fatal(err)
	}
	if res.(cursorPage).Related != nil {
		t.Fatal("a failed lookup must still return the page")
	}
	if !strings.Contains(logs.String(), `"msg":"history related failed"`) || strings.Contains(logs.String(), "Synthetic related title") {
		t.Fatalf("log:\n%s", logs)
	}
}

func TestMergeMoltenListsDedupesByID(t *testing.T) {
	legacy := []db.Conversation{
		{ID: "dup", Title: "older", UpdatedAt: 100, Workspace: "/w"},
		{ID: "dup", Title: "newer glass", UpdatedAt: 200, Workspace: "/w"},
		{ID: "glass", Title: "G", UpdatedAt: 50, Workspace: "/w"},
	}
	mol := []db.Conversation{
		{ID: "dup", Title: "molten", UpdatedAt: 150, Workspace: "/w/other"},
		{ID: "only", Title: "M", UpdatedAt: 80, Workspace: "/w"},
	}
	out := mergeMoltenLists(legacy, mol, nil, false)
	byID := map[string]db.Conversation{}
	for _, c := range out {
		if _, ok := byID[c.ID]; ok {
			t.Fatalf("duplicate %q", c.ID)
		}
		byID[c.ID] = c
	}
	if len(byID) != 3 {
		t.Fatalf("got %d rows", len(byID))
	}
	if byID["dup"].Source != "molten" || byID["dup"].Title != "molten" || byID["dup"].Workspace != "/w/other" {
		t.Fatalf("molten overlay %+v", byID["dup"])
	}
	if byID["glass"].Source != "glass" || byID["glass"].UpdatedAt != 50 {
		t.Fatalf("glass %+v", byID["glass"])
	}
	if byID["only"].Source != "molten" {
		t.Fatalf("molten-only %+v", byID["only"])
	}
}

func TestHistoryUnavailableWithoutDatabase(t *testing.T) {
	cfg := testConfig(t)
	cfg.Cursor.StateDB = filepath.Join(t.TempDir(), "absent.vscdb")
	n, err := New(cfg, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer n.Close()
	if _, err := call(t, n, "conversations.list", `{}`); code(err) != protocol.CodeUnavailable {
		t.Fatalf("want unavailable, got %v", err)
	}
	h := &fakeHistory{err: errors.New("database is locked: /some/path")}
	n.SetHistory(h)
	if _, err := call(t, n, "conversations.list", `{}`); code(err) != protocol.CodeUnavailable {
		t.Fatalf("db errors must surface as unavailable, got %v", err)
	}
}
