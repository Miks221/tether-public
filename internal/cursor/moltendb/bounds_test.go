package moltendb_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/cursor/moltendb"
	mt "github.com/Miks221/tether-public/internal/cursor/moltendb/moltentest"
)

// swapForLink moves dir away and leaves a link to it in its place.
func swapForLink(t *testing.T, dir string) {
	t.Helper()
	moved := filepath.Join(t.TempDir(), "moved")
	if err := os.Rename(dir, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(moved, dir); err != nil {
		t.Skipf("symlink: %v", err)
	}
}

func TestTurnKeyLengthBound(t *testing.T) {
	root := mt.NewRoot(t)
	dir := mt.Write(t, root, qa("k", 1))
	l := mt.Layout()
	pool, err := sql.Open("sqlite", filepath.Join(dir, "session.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	var first []byte
	if err := pool.QueryRow(`SELECT value FROM `+l.BlockTable+` WHERE key = ?`, mt.TurnKey(l, 0)).Scan(&first); err != nil {
		t.Fatal(err)
	}
	put := func(key string, v []byte) {
		t.Helper()
		if _, err := pool.Exec(`INSERT INTO `+l.BlockTable+` (key, value) VALUES (?, ?)`, key, v); err != nil {
			t.Fatal(err)
		}
	}
	pad := strings.Repeat("x", 2<<20)
	for i := range 8 {
		put(l.TurnPrefix+pad+fmt.Sprintf("%d%012d", i, 1), first)
	}
	// a turn key is the prefix and 12 digits, nothing before or after them
	put(l.TurnPrefix+fmt.Sprintf(":%012d", 2), first)
	put(l.TurnPrefix+fmt.Sprintf("%012d", 3), first)
	put(l.TurnPrefix+fmt.Sprintf("%011d", 4), first)
	put(l.TurnPrefix+fmt.Sprintf("%013d", 5), first)
	put(l.TurnPrefix+"00000000000x", first)
	put(l.TurnPrefix+fmt.Sprintf("%012d", int64(1)<<40), first)
	pool.Close()

	r := newReader(t, root)
	var m0, m1 runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&m0)
	page := read(t, r, "k", db.ReadOptions{})
	runtime.ReadMemStats(&m1)
	if got := strings.Join(texts(page), " "); got != "user:q0 assistant:a0 user:q0 assistant:a0" || page.Truncated {
		t.Fatalf("lines: %s truncated %v", got, page.Truncated)
	}
	if page.Bubbles[2].RowID != rowid(3, 0) {
		t.Fatalf("the 12-digit key: rowid %d", page.Bubbles[2].RowID)
	}
	if alloc := m1.TotalAlloc - m0.TotalAlloc; alloc > 4<<20 {
		t.Fatalf("a read allocated %d MiB with 16 MiB of overlong turn keys", alloc>>20)
	}
}

func TestSessionDirSwappedForLink(t *testing.T) {
	root := mt.NewRoot(t)
	dir := mt.Write(t, root, qa("s", 2))
	r := newReader(t, root)
	var once sync.Once
	moltendb.OnOpen(r, func(path string) {
		if filepath.Base(path) == "session.sqlite" {
			once.Do(func() { swapForLink(t, dir) })
		}
	})
	if page, err := r.Read(context.Background(), "s", db.ReadOptions{}); !errors.Is(err, moltendb.ErrUndecodable) {
		t.Fatalf("read through a session directory swapped for a link: %v %v", texts(page), err)
	}
	if n := moltendb.OpenPools(r); n != 0 {
		t.Fatalf("%d databases left open", n)
	}

	root2 := mt.NewRoot(t)
	mt.Write(t, root2, mt.Native("keep"))
	dir2 := mt.Write(t, root2, mt.Native("m"))
	r2 := newReader(t, root2)
	var once2 sync.Once
	moltendb.OnOpen(r2, func(path string) {
		if path == filepath.Join(dir2, "meta.json") {
			once2.Do(func() { swapForLink(t, dir2) })
		}
	})
	ss, err := r2.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := ids(ss); strings.Join(got, ",") != "keep" {
		t.Fatalf("scan read a meta.json through a swapped directory: %v", got)
	}
}

func TestTranscriptDirSwappedForLink(t *testing.T) {
	for _, level := range []string{"id", "agent-transcripts", "project"} {
		t.Run(level, func(t *testing.T) {
			root := mt.NewRoot(t)
			path := mt.WriteTranscript(t, root, "p", "t1", [2]string{"user", "hello"})
			dir := filepath.Dir(path)
			switch level {
			case "agent-transcripts":
				dir = filepath.Dir(dir)
			case "project":
				dir = filepath.Dir(filepath.Dir(dir))
			}
			r := newReader(t, root)
			var once sync.Once
			moltendb.OnOpen(r, func(p string) {
				if p == path {
					once.Do(func() { swapForLink(t, dir) })
				}
			})
			if page, err := r.ReadTranscript(context.Background(), "t1", db.ReadOptions{}); !errors.Is(err, moltendb.ErrNotFound) {
				t.Fatalf("read through a swapped %s directory: %v %v", level, texts(page), err)
			}
		})
	}
}

// TestBlockOf32Bytes: a 32-byte value where a block goes names a block; when
// none is stored it is a missing block, never shown as text however it reads.
func TestBlockOf32Bytes(t *testing.T) {
	root := mt.NewRoot(t)
	sp := mt.Cursor33225()
	cmd := "echo " + strings.Repeat("a", 27)
	if len(cmd) != 32 {
		t.Fatal("sample length")
	}
	// a stored command block holding 32 bytes is shown
	mt.Write(t, root, mt.Session{ID: "c", Title: "c", CreatedAt: 1, Turns: []mt.Turn{
		{Shell: cmd},
		{User: mt.User("next")},
	}})
	// 32 bytes of text, of binary and of a protobuf message in place of a block
	inline := mt.CommandBlock(sp.Turn, "echo "+strings.Repeat("c", 25))
	if len(inline) != 32 {
		t.Fatalf("inline block of %d bytes", len(inline))
	}
	mt.Write(t, root, mt.Session{ID: "b", Title: "b", CreatedAt: 1, Turns: []mt.Turn{
		{Raw: mt.ShellBlock(sp, []byte(cmd), nil)},
		{Raw: mt.ShellBlock(sp, bytes.Repeat([]byte{0xff, 0x00}, 16), nil)},
		{Raw: mt.ShellBlock(sp, inline, nil)},
		{Raw: mt.AgentBlock(sp.Turn, []byte(strings.Repeat("u", 32)), []byte(strings.Repeat("s", 32)))},
		{User: mt.User("next")},
	}})
	r := newReader(t, root)
	page := read(t, r, "c", db.ReadOptions{})
	if got := strings.Join(texts(page), "|"); got != "tool:Shell:"+cmd+"|user:next" || page.Truncated {
		t.Fatalf("a 32-byte command: %s truncated %v", got, page.Truncated)
	}
	page = read(t, r, "b", db.ReadOptions{})
	if got := strings.Join(texts(page), "|"); got != "user:next" || !page.Truncated {
		t.Fatalf("32 bytes in place of a block: %s truncated %v", got, page.Truncated)
	}
}

func TestOpenSessionsHardCap(t *testing.T) {
	root := mt.NewRoot(t)
	const sessions = 20
	id := func(i int) string { return fmt.Sprintf("s%d", i) }
	for i := range sessions {
		mt.Write(t, root, qa(id(i), 1))
	}
	r := newReader(t, root)
	limit := moltendb.OpenLimit(r)
	if limit != 16 {
		t.Fatalf("open limit %d", limit)
	}
	ctx := context.Background()
	var releases []func()
	for i := range limit {
		rel, err := moltendb.Acquire(ctx, r, id(i))
		if err != nil {
			t.Fatal(err)
		}
		releases = append(releases, rel)
	}
	if n := moltendb.OpenPools(r); n != limit {
		t.Fatalf("%d open with %d in use", n, limit)
	}
	short, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	_, err := moltendb.Acquire(short, r, id(limit))
	cancel()
	if err == nil {
		t.Fatal("opened a session database past the cap")
	}
	if n := moltendb.OpenPools(r); n != limit {
		t.Fatalf("%d open after a refused open", n)
	}
	// one in use is shared, not opened again
	rel, err := moltendb.Acquire(ctx, r, id(0))
	if err != nil {
		t.Fatal(err)
	}
	rel()
	// a waiting read gets the place a release frees
	done := make(chan error, 1)
	go func() {
		page, err := r.Read(ctx, id(limit), db.ReadOptions{})
		if err == nil && len(page.Bubbles) != 2 {
			err = fmt.Errorf("lines %v", texts(page))
		}
		done <- err
	}()
	time.Sleep(50 * time.Millisecond)
	releases[0]()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a waiting read never got a place")
	}
	for _, rel := range releases[1:] {
		rel()
	}

	// many reads at once never hold more than the cap open
	var over atomic.Int64
	check := func() {
		if n := moltendb.OpenPools(r); n > limit {
			over.Store(int64(n))
		}
	}
	moltendb.OnOpen(r, func(string) { check() })
	var wg sync.WaitGroup
	stop := make(chan struct{})
	go func() {
		for {
			select {
			case <-stop:
				return
			default:
				check()
				runtime.Gosched()
			}
		}
	}()
	errs := make(chan error, 3*sessions)
	for i := range 3 * sessions {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := r.Read(ctx, id(i%sessions), db.ReadOptions{})
			errs <- err
		}()
	}
	wg.Wait()
	close(stop)
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if n := over.Load(); n != 0 {
		t.Fatalf("%d session databases open at once", n)
	}
	if n := moltendb.OpenPools(r); n > limit {
		t.Fatalf("%d open after the reads", n)
	}
}

// TestReadLeavesOutFileContents: a user line keeps attached paths and block
// names, not their bodies; a tool line keeps its summary argument, never
// the arguments that carry contents nor the result.
func TestReadLeavesOutFileContents(t *testing.T) {
	root := mt.NewRoot(t)
	attached := "<attached_files>\n<code_selection path=\"/src/a.go\" lines=\"1-3\">\nSECRET-FILE-BODY\n</code_selection>\n" +
		"<file_contents path=\"/src/b.go\">\nSECRET-FILE-TWO\n</file_contents>\nSECRET-LOOSE\n</attached_files>\n" +
		"<rules>\nSECRET-RULES-BODY\n</rules>\n<git_status>\nM SECRET-GIT-BODY\n</git_status>\n<rules>SECRET-RULES-AGAIN</rules>\n" +
		"<user_query>fix it</user_query>"
	unclosed := "<user_query>look</user_query>\n<attached_files>\n<file_contents path=\"/src/c.go\">\nSECRET-UNCLOSED"
	unclosedRules := "<timestamp>SECRET-TIME</timestamp>\n<user_query>and this</user_query>\n<rules>\nSECRET-RULES-UNCLOSED"
	mt.Write(t, root, mt.Session{ID: "f", Title: "f", CreatedAt: 1, Turns: []mt.Turn{
		{User: mt.User(attached), Steps: []mt.Step{
			mt.EditCall("/src/a.go", "SECRET-EDIT-BODY"),
			mt.ReadCall("/src/b.go", "SECRET-READ-BODY"),
			mt.Tool(12, "ok", mt.Arg{Field: 6, Text: "SECRET-NO-PATH"}),
			mt.Tool(8, "SECRET-BLANK", mt.Arg{Field: 1, Text: "   "}),
			mt.Tool(23, "SECRET-ANSWERS"),
		}},
		{User: mt.User(unclosed)},
		{User: mt.User(unclosedRules)},
	}})
	r := newReader(t, root)
	page := read(t, r, "f", db.ReadOptions{})
	want := []string{"user:fix it", "tool:Edit:/src/a.go", "tool:Read:/src/b.go", "tool:Edit:", "tool:Read:", "tool:AskQuestion:", "user:look", "user:and this"}
	if got := texts(page); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("lines:\n got %q\nwant %q", got, want)
	}
	n := len(page.Bubbles)
	if c := page.Bubbles[0].Context; c != "/src/a.go\n/src/b.go\n附带上下文：rules、git_status" {
		t.Fatalf("attached paths and block names: %q", c)
	}
	if c := page.Bubbles[n-2].Context; c != "/src/c.go" {
		t.Fatalf("unclosed attached paths: %q", c)
	}
	if c := page.Bubbles[n-1].Context; c != "附带上下文：timestamp、rules" {
		t.Fatalf("unclosed context block: %q", c)
	}
	b, _ := json.Marshal(page)
	if strings.Contains(string(b), "SECRET") {
		t.Fatalf("file contents leaked: %s", b)
	}

	mt.WriteTranscript(t, root, "p", "tf", [2]string{"user", attached}, [2]string{"assistant", "ok"}, [2]string{"user", unclosed})
	tp, err := r.ReadTranscript(context.Background(), "tf", db.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(texts(tp), "|"); got != "user:fix it|assistant:ok|user:look" {
		t.Fatalf("transcript lines: %s", got)
	}
	b, _ = json.Marshal(tp)
	if strings.Contains(string(b), "SECRET") {
		t.Fatalf("file contents leaked from the transcript: %s", b)
	}
}

func TestStoreOver4GiBSkipped(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no sparse files by default")
	}
	root := mt.NewRoot(t)
	dir := mt.Write(t, root, mt.Native("big"))
	mt.Write(t, root, mt.Native("small"))
	r := newReader(t, root)
	if n := moltendb.DBFileLimit(r); n != 4<<30 {
		t.Fatalf("store limit %d", n)
	}
	store := filepath.Join(dir, "session.sqlite")
	if err := os.Truncate(store, 4<<30+1); err != nil {
		t.Skipf("sparse file: %v", err)
	}
	var opened []string
	var mu sync.Mutex
	moltendb.OnOpen(r, func(p string) { mu.Lock(); opened = append(opened, p); mu.Unlock() })
	if _, err := r.Read(context.Background(), "big", db.ReadOptions{}); !errors.Is(err, moltendb.ErrUndecodable) {
		t.Fatalf("read a store over 4 GiB: %v", err)
	}
	list, err := r.List(context.Background(), moltendb.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range list {
		if c.ID == "big" && c.LastRowID != 0 || c.ID == "small" && c.LastRowID == 0 {
			t.Fatalf("list row %s: last rowid %d", c.ID, c.LastRowID)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	for _, p := range opened {
		if p == store {
			t.Fatal("opened a store over 4 GiB")
		}
	}

	// the limit is inclusive
	r2 := newReader(t, root)
	small := filepath.Join(root, "sessions", "small", "session.sqlite")
	fi, err := os.Stat(small)
	if err != nil {
		t.Fatal(err)
	}
	moltendb.SetDBFileLimit(r2, fi.Size())
	read(t, r2, "small", db.ReadOptions{})
	r3 := newReader(t, root)
	moltendb.SetDBFileLimit(r3, fi.Size()-1)
	if _, err := r3.Read(context.Background(), "small", db.ReadOptions{}); !errors.Is(err, moltendb.ErrUndecodable) {
		t.Fatalf("read a store one byte over the limit: %v", err)
	}
}
