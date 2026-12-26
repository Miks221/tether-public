package queue

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

var t0 = time.UnixMilli(1_760_000_000_000)

func open(t *testing.T, dir string) *Store {
	t.Helper()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func texts(items []Item) string {
	var out []string
	for _, it := range items {
		out = append(out, it.Text)
	}
	return strings.Join(out, ",")
}

func TestEnqueueReportsPositionsInOrder(t *testing.T) {
	s := open(t, t.TempDir())
	a, pa, err := s.Enqueue("c1", "A", "local", t0)
	if err != nil || pa != 1 || a.ID == "" || a.EnqueuedAt != t0.UnixMilli() {
		t.Fatalf("A: %+v %d %v", a, pa, err)
	}
	b, pb, _ := s.Enqueue("c1", "B", "dev_x", t0.Add(time.Second))
	if pb != 2 || b.ID == a.ID {
		t.Fatalf("B: %+v %d", b, pb)
	}
	if got := texts(s.List("c1")); got != "A,B" {
		t.Fatalf("order %s", got)
	}
	if len(s.List("c2")) != 0 {
		t.Fatal("queues are per conversation")
	}
}

func TestPrioritizeMoveCancel(t *testing.T) {
	s := open(t, t.TempDir())
	var ids []string
	for _, x := range []string{"A", "B", "C", "D"} {
		it, _, _ := s.Enqueue("c1", x, "local", t0)
		ids = append(ids, it.ID)
	}
	if q, err := s.Prioritize("c1", ids[2]); err != nil || texts(q) != "C,A,B,D" {
		t.Fatalf("prioritize: %s %v", texts(q), err)
	}
	if q, _ := s.Move("c1", ids[2], 3); texts(q) != "A,B,C,D" {
		t.Fatalf("move to 3: %s", texts(q))
	}
	if q, _ := s.Move("c1", ids[0], 99); texts(q) != "B,C,D,A" {
		t.Fatalf("move past the end clamps: %s", texts(q))
	}
	if q, _ := s.Move("c1", ids[0], 0); texts(q) != "A,B,C,D" {
		t.Fatalf("move before the start clamps: %s", texts(q))
	}
	if q, err := s.Cancel("c1", ids[1]); err != nil || texts(q) != "A,C,D" {
		t.Fatalf("cancel: %s %v", texts(q), err)
	}
	for _, op := range []func() error{
		func() error { _, err := s.Prioritize("c1", "q_nope"); return err },
		func() error { _, err := s.Move("c1", ids[1], 1); return err },
		func() error { _, err := s.Cancel("c9", ids[0]); return err },
	} {
		if err := op(); !errors.Is(err, ErrNoItem) {
			t.Fatalf("unknown item: %v", err)
		}
	}
}

func TestEditReplacesTextAndKeepsShare(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir)
	it, _, err := s.EnqueueShared("codex", "c1", "old body", "guest", "gpt-6", "high", "share-1", nil, t0)
	if err != nil {
		t.Fatal(err)
	}
	q, err := s.Edit("c1", it.ID, "new body")
	if err != nil || len(q) != 1 || q[0].Text != "new body" || q[0].Share != "share-1" || q[0].Host != "codex" || q[0].Model != "gpt-6" || q[0].Effort != "high" || q[0].ID != it.ID {
		t.Fatalf("edit: %+v %v", q, err)
	}
	got := open(t, dir).List("c1")
	if len(got) != 1 || got[0].Text != "new body" || got[0].Share != "share-1" || got[0].Host != "codex" {
		t.Fatalf("after reopen: %+v", got)
	}
	if _, err := s.Edit("c1", "q_nope", "x"); !errors.Is(err, ErrNoItem) {
		t.Fatalf("missing: %v", err)
	}
	for _, text := range []string{"", "   ", "a\x00b", strings.Repeat("x", MaxText+1)} {
		if _, err := s.Edit("c1", it.ID, text); !errors.Is(err, ErrBadText) {
			t.Fatalf("bad text %q: %v", text, err)
		}
	}
	if texts(s.List("c1")) != "new body" {
		t.Fatalf("rejected edit wrote: %s", texts(s.List("c1")))
	}
}

func TestEditWrongConversation(t *testing.T) {
	s := open(t, t.TempDir())
	a, _, err := s.Enqueue("c1", "A", "local", t0)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Enqueue("c2", "B", "local", t0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Edit("c2", a.ID, "hijack"); !errors.Is(err, ErrNoItem) {
		t.Fatalf("cross-conv: %v", err)
	}
	if texts(s.List("c1")) != "A" || texts(s.List("c2")) != "B" {
		t.Fatalf("cross-conv wrote: c1=%s c2=%s", texts(s.List("c1")), texts(s.List("c2")))
	}
}

func TestEditDoesNotResurrectPoppedItem(t *testing.T) {
	s := open(t, t.TempDir())
	it, _, err := s.Enqueue("c1", "old", "local", t0)
	if err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	var popIt Item
	var popOK bool
	var popErr, editErr error
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		popIt, popOK, popErr = s.Pop("c1")
	}()
	go func() {
		defer wg.Done()
		<-start
		_, editErr = s.Edit("c1", it.ID, "new")
	}()
	close(start)
	wg.Wait()
	if popErr != nil {
		t.Fatalf("pop: %v", popErr)
	}
	if editErr != nil && !errors.Is(editErr, ErrNoItem) {
		t.Fatalf("edit: %v", editErr)
	}
	if !popOK {
		t.Fatal("pop of a one-item queue must succeed")
	}
	if len(s.List("c1")) != 0 {
		t.Fatalf("edit resurrected a popped item: %s", texts(s.List("c1")))
	}
	if popIt.Text != "old" && popIt.Text != "new" {
		t.Fatalf("popped %q", popIt.Text)
	}
	if errors.Is(editErr, ErrNoItem) && popIt.Text != "old" {
		t.Fatalf("pop won but carried %q", popIt.Text)
	}
}

func TestPopAndRequeue(t *testing.T) {
	s := open(t, t.TempDir())
	s.Enqueue("c1", "A", "local", t0)
	s.Enqueue("c1", "B", "local", t0)
	head, ok, err := s.Pop("c1")
	if err != nil || !ok || head.Text != "A" || texts(s.List("c1")) != "B" {
		t.Fatalf("pop: %+v %v %v", head, ok, err)
	}
	if err := s.Requeue("c1", head); err != nil || texts(s.List("c1")) != "A,B" {
		t.Fatalf("requeue goes back to the head: %s %v", texts(s.List("c1")), err)
	}
	s.Pop("c1")
	s.Pop("c1")
	if _, ok, _ := s.Pop("c1"); ok {
		t.Fatal("empty queue popped an item")
	}
	if _, err := os.Stat(filepath.Join(s.dir, "c1.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("an empty queue leaves no file behind")
	}
}

func TestQueuesSurviveARestart(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir)
	s.Enqueue("c1", "A", "local", t0)
	b, _, _ := s.Enqueue("c1", "B", "local", t0)
	s.Prioritize("c1", b.ID)
	s.Enqueue("c2", "X", "local", t0)
	// a new process opens the same directory
	r := open(t, dir)
	if texts(r.List("c1")) != "B,A" || texts(r.List("c2")) != "X" {
		t.Fatalf("after restart: c1=%s c2=%s", texts(r.List("c1")), texts(r.List("c2")))
	}
	if got := strings.Join(r.Conversations(), ","); got != "c1,c2" {
		t.Fatalf("pending conversations: %s", got)
	}
	if fi, err := os.Stat(filepath.Join(dir, "c1.json")); err != nil || (fi.Mode().Perm()&0o077 != 0 && os.PathSeparator == '/') {
		t.Fatalf("queue file mode: %v %v", fi, err)
	}
}

// An item keeps the app that delivers it across a reopen; one written before
// hosts were recorded names none, which is Cursor.
func TestItemsKeepTheirHost(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "c1.json"), []byte(`[{"item_id":"q_00","text":"old","enqueued_at":1}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	s := open(t, dir)
	it, pos, err := s.EnqueueFor("codex", "c1", "new", "local", "gpt-6-astra", "high", t0)
	if err != nil || pos != 2 || it.Host != "codex" {
		t.Fatalf("enqueue: %+v %d %v", it, pos, err)
	}
	q := open(t, dir).List("c1")
	if len(q) != 2 || q[0].Host != "" || q[1].Host != "codex" || q[1].Model != "gpt-6-astra" || q[1].Effort != "high" {
		t.Fatalf("after reopen: %+v", q)
	}
	if _, _, err := s.EnqueueFor("kiro", "../c1", "x", "local", "", "", t0); !errors.Is(err, ErrBadConv) {
		t.Fatalf("bad id: %v", err)
	}
}

// A hold mark outlives a reopen of the directory until Unhold; it never
// turns into a queue, and a conversation id that is no file name is refused.
func TestHoldMarksOutliveARestart(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir)
	for _, conv := range []string{"c2", "c1"} {
		if err := s.Hold(conv); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Hold("../c1"); !errors.Is(err, ErrBadConv) {
		t.Fatalf("hold ../c1: %v", err)
	}
	r := open(t, dir)
	if held, err := r.Held(); err != nil || strings.Join(held, ",") != "c1,c2" || len(r.Conversations()) != 0 {
		t.Fatalf("after reopen: held %v %v, queues %v", held, err, r.Conversations())
	}
	if err := r.Unhold("c1"); err != nil {
		t.Fatal(err)
	}
	if err := r.Unhold("c1"); err != nil {
		t.Fatalf("unhold twice: %v", err)
	}
	if held, _ := open(t, dir).Held(); strings.Join(held, ",") != "c2" {
		t.Fatalf("after unhold: %v", held)
	}
}

func TestCorruptQueueFileIsSetAside(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "c1.json"), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := open(t, dir)
	if len(s.List("c1")) != 0 {
		t.Fatal("corrupt file must not produce items")
	}
	if _, err := os.Stat(filepath.Join(dir, "c1.json.corrupt")); err != nil {
		t.Fatalf("corrupt file kept for inspection: %v", err)
	}
	if _, _, err := s.Enqueue("c1", "A", "local", t0); err != nil {
		t.Fatal(err)
	}
}

func TestRejectsBadInput(t *testing.T) {
	s := open(t, t.TempDir())
	for _, c := range []struct{ conv, text string }{
		{"", "x"}, {"c1", ""}, {"c1", "   "}, {"c1", "a\x00b"}, {"../c1", "x"}, {"c1", strings.Repeat("x", MaxText+1)},
	} {
		if _, _, err := s.Enqueue(c.conv, c.text, "local", t0); err == nil {
			t.Fatalf("accepted conv %q text len %d", c.conv, len(c.text))
		}
	}
	entries, _ := os.ReadDir(s.dir)
	if len(entries) != 0 {
		t.Fatalf("rejected input wrote files: %v", entries)
	}
}

func TestPreview(t *testing.T) {
	it := Item{Text: "第一行\n" + strings.Repeat("长", 200)}
	p := it.Preview()
	if strings.Contains(p, "\n") || len([]rune(p)) > PreviewRunes || !strings.HasSuffix(p, "…") {
		t.Fatalf("preview %q", p)
	}
	if (Item{Text: "short"}).Preview() != "short" {
		t.Fatal("short text unchanged")
	}
}
