//go:build !windows

package acctlock

import (
	"os"
	"path/filepath"
	"testing"
)

func TestTryRejectsSymlink(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real")
	if err := os.WriteFile(real, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "account-switch.lock")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	f, ok, err := Try(link)
	if f != nil {
		Release(f)
	}
	if ok || err != nil {
		t.Fatalf("symlink: ok %v err %v", ok, err)
	}
}

func TestTryReplacedInode(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "account-switch.lock")
	f, ok, err := Try(path)
	if err != nil || !ok {
		t.Fatal(err)
	}
	defer Release(f)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	same, err := sameFile(f, path)
	if err != nil || same {
		t.Fatalf("replaced inode still matches: same %v err %v", same, err)
	}
}
