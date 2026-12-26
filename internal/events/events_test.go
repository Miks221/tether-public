package events

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/protocol"
)

func ev(conv string, i int) protocol.Event {
	e, _ := protocol.NewEvent(protocol.EventConversation, conv, int64(1000+i), map[string]int{"i": i})
	return e
}

func indexOf(t *testing.T, e protocol.Event) int {
	t.Helper()
	var d struct {
		I int `json:"i"`
	}
	if err := json.Unmarshal(e.Data, &d); err != nil {
		t.Fatalf("bad data %s: %v", e.Data, err)
	}
	return d.I
}

func countLines(t *testing.T, path string) int {
	t.Helper()
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	n := 0
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		n++
	}
	return n
}

func TestRingKeepsTheLastEntriesInOrder(t *testing.T) {
	s, err := Open(t.TempDir(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 600; i++ {
		if _, err := s.Append(ev("conv-a", i)); err != nil {
			t.Fatal(err)
		}
	}
	got := s.Recent("conv-a", 0)
	if len(got) != DefaultRingSize {
		t.Fatalf("ring size: want %d, got %d", DefaultRingSize, len(got))
	}
	if first, last := indexOf(t, got[0]), indexOf(t, got[len(got)-1]); first != 100 || last != 599 {
		t.Fatalf("want 100..599, got %d..%d", first, last)
	}
	tail := s.Recent("conv-a", 3)
	if len(tail) != 3 || indexOf(t, tail[0]) != 597 || indexOf(t, tail[2]) != 599 {
		t.Fatalf("tail wrong: %d entries", len(tail))
	}
	if other := s.Recent("conv-b", 0); len(other) != 0 {
		t.Fatalf("conversations must not mix: %d", len(other))
	}
}

func TestAppendPersistsAndReloads(t *testing.T) {
	dir := t.TempDir()
	s, _ := Open(dir, Options{RingSize: 10})
	for i := 0; i < 25; i++ {
		if _, err := s.Append(ev("c1", i)); err != nil {
			t.Fatal(err)
		}
	}
	if n := countLines(t, filepath.Join(dir, "c1.jsonl")); n != 25 {
		t.Fatalf("file must hold every event: %d", n)
	}
	reopened, _ := Open(dir, Options{RingSize: 10})
	got := reopened.Recent("c1", 0)
	if len(got) != 10 || indexOf(t, got[0]) != 15 || indexOf(t, got[9]) != 24 {
		t.Fatalf("reload must restore the last ring entries, got %d", len(got))
	}
	if got[0].Kind != protocol.KindEvent || got[0].Conversation != "c1" {
		t.Fatalf("frame fields lost: %+v", got[0])
	}
}

func TestFileRotatesPastTheLimit(t *testing.T) {
	dir := t.TempDir()
	s, _ := Open(dir, Options{MaxFileBytes: 2048})
	for i := 0; i < 200; i++ {
		if _, err := s.Append(ev("c1", i)); err != nil {
			t.Fatal(err)
		}
	}
	cur, rotated := filepath.Join(dir, "c1.jsonl"), filepath.Join(dir, "c1.jsonl.1")
	fi, err := os.Stat(cur)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Size() > 2048 {
		t.Fatalf("current file over the limit: %d", fi.Size())
	}
	if _, err := os.Stat(rotated); err != nil {
		t.Fatalf("rotated file missing: %v", err)
	}
	if got := s.Recent("c1", 1); indexOf(t, got[0]) != 199 {
		t.Fatal("rotation must not disturb the ring")
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 2 {
		t.Fatalf("only one rotated generation is kept, got %d files", len(entries))
	}
}

func TestTimestampAndKindAreFilled(t *testing.T) {
	now := time.UnixMilli(1_700_000_000_123)
	s, _ := Open(t.TempDir(), Options{Now: func() time.Time { return now }})
	got, err := s.Append(protocol.Event{Type: protocol.EventConversationsChanged})
	if err != nil {
		t.Fatal(err)
	}
	if got.TS != now.UnixMilli() || got.Kind != protocol.KindEvent {
		t.Fatalf("defaults not applied: %+v", got)
	}
	if n := len(s.Recent("", 0)); n != 1 {
		t.Fatalf("node stream must keep events without a conversation: %d", n)
	}
}

func TestHostileConversationIDsStayInsideTheDirectory(t *testing.T) {
	dir := t.TempDir()
	s, _ := Open(dir, Options{})
	for _, id := range []string{"../../escape", `..\..\escape`, "a/b", "C:evil", "_node", strings.Repeat("x", 300)} {
		if _, err := s.Append(ev(id, 1)); err != nil {
			t.Fatalf("%q: %v", id, err)
		}
		name := FileName(id)
		if strings.ContainsAny(name, `/\:`) || strings.Contains(name, "..") || name == FileName("") {
			t.Fatalf("%q mapped to unsafe or colliding name %q", id, name)
		}
	}
	err := filepath.Walk(filepath.Dir(dir), func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() && strings.Contains(p, "escape") {
			t.Fatalf("file escaped the events dir: %s", p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if FileName("0f1e2d3c-aaaa-bbbb-cccc-0123456789ab") != "0f1e2d3c-aaaa-bbbb-cccc-0123456789ab.jsonl" {
		t.Fatal("uuid conversation ids keep a readable file name")
	}
}

func TestOnlyRecentConversationsStayInMemory(t *testing.T) {
	s, _ := Open(t.TempDir(), Options{RingSize: 4, MaxRings: 2})
	for _, c := range []string{"a", "b", "c"} {
		if _, err := s.Append(ev(c, 1)); err != nil {
			t.Fatal(err)
		}
	}
	if n := s.resident(); n > 2 {
		t.Fatalf("rings in memory: %d", n)
	}
	if got := s.Recent("a", 0); len(got) != 1 {
		t.Fatalf("evicted conversation must reload from disk, got %d", len(got))
	}
}
