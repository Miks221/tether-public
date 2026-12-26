package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// node.log rotates while the node runs, keeping one older generation.
func TestNodeLogRotatesWhileRunning(t *testing.T) {
	path := filepath.Join(t.TempDir(), "node.log")
	l, err := openRotatingLog(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	write := func(s string, times int) {
		t.Helper()
		line := []byte(s + strings.Repeat(".", 39-len(s)) + "\n") // 40 bytes
		for i := 0; i < times; i++ {
			if n, err := l.Write(line); err != nil || n != len(line) {
				t.Fatalf("write: %d %v", n, err)
			}
		}
	}
	size := func(p string) int64 {
		t.Helper()
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		return fi.Size()
	}
	write("first", 2)
	if size(path) != 80 {
		t.Fatalf("below the limit nothing rotates: %d", size(path))
	}
	write("first", 1) // 120 bytes: past the limit
	if size(path+".1") != 120 || size(path) != 0 {
		t.Fatalf("after passing the limit: .1=%d current=%d", size(path+".1"), size(path))
	}
	write("second", 3)
	old, _ := os.ReadFile(path + ".1")
	if !strings.HasPrefix(string(old), "second") || strings.Contains(string(old), "first") {
		t.Fatalf("one generation is kept, the newest: %q", old)
	}
	if _, err := os.Stat(path + ".2"); err == nil {
		t.Fatal("only one rotated generation may exist")
	}
	write("third", 1)
	if cur, _ := os.ReadFile(path); !strings.HasPrefix(string(cur), "third") || len(cur) != 40 {
		t.Fatalf("logging goes on in a fresh file: %q", cur)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Write([]byte("late\n")); err == nil {
		t.Fatal("a closed log must not reopen the file")
	}
	if size(path) != 40 {
		t.Fatal("a write after close changed the file")
	}
}
