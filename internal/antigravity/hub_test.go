package antigravity

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"testing"
	"time"
)

func TestHubDiscoveryStale(t *testing.T) {
	dir := t.TempDir()
	prev := ProcessOK
	ProcessOK = func(pid int) bool { return pid == os.Getpid() }
	t.Cleanup(func() { ProcessOK = prev })

	writeHub(t, dir, "hub_9.json", hubFile{PID: 1, HTTPPort: 9, CSRFToken: "tok-stale-xxxxxxxxxxxx"}, 0o600)
	h := &Hub{Dir: dir}
	if _, err := h.Discover(); err == nil {
		t.Fatal("stale pid must be refused")
	}

	writeHub(t, dir, "hub_7422.json", hubFile{PID: os.Getpid(), HTTPPort: 7422, CSRFToken: "tok-fresh-xxxxxxxxxxx", LSVersion: "2.35.2"}, 0o600)
	info, err := h.Discover()
	if err != nil || info.HTTPPort != 7422 || info.Token != "tok-fresh-xxxxxxxxxxx" || info.Version != "2.35.2" {
		t.Fatalf("fresh hub: %+v %v", info, err)
	}
}

func TestHubDiscoveryRefuses(t *testing.T) {
	prev := ProcessOK
	ProcessOK = func(pid int) bool { return pid > 0 }
	t.Cleanup(func() { ProcessOK = prev })

	t.Run("group-writable", func(t *testing.T) {
		dir := t.TempDir()
		writeHub(t, dir, "hub_1.json", hubFile{PID: 1, HTTPPort: 1, CSRFToken: "tok-xxxxxxxxxxxxxxxx"}, 0o644)
		if _, err := (&Hub{Dir: dir}).Discover(); err == nil {
			t.Fatal("0644 must be refused")
		}
	})
	t.Run("symlink", func(t *testing.T) {
		dir := t.TempDir()
		real := filepath.Join(dir, "real.json")
		if err := os.WriteFile(real, []byte(`{"pid":1,"httpPort":1,"csrfToken":"tok-xxxxxxxxxxxxxxxx"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(real, filepath.Join(dir, "hub_1.json")); err != nil {
			t.Fatal(err)
		}
		if _, err := (&Hub{Dir: dir}).Discover(); err == nil {
			t.Fatal("symlink must be refused")
		}
	})
	t.Run("too large", func(t *testing.T) {
		dir := t.TempDir()
		p := filepath.Join(dir, "hub_1.json")
		if err := os.WriteFile(p, make([]byte, hubFileMax+1), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := (&Hub{Dir: dir}).Discover(); err == nil {
			t.Fatal("oversize must be refused")
		}
	})
	t.Run("bad json", func(t *testing.T) {
		dir := t.TempDir()
		p := filepath.Join(dir, "hub_1.json")
		if err := os.WriteFile(p, []byte(`{`), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := (&Hub{Dir: dir}).Discover(); err == nil {
			t.Fatal("bad json must be refused")
		}
	})
	t.Run("dir-group-writable", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("unix owner/mode on daemon/")
		}
		dir := t.TempDir()
		writeHub(t, dir, "hub_1.json", hubFile{PID: 1, HTTPPort: 1, CSRFToken: "tok-xxxxxxxxxxxxxxxx"}, 0o600)
		if err := os.Chmod(dir, 0o770); err != nil {
			t.Fatal(err)
		}
		if _, err := (&Hub{Dir: dir}).Discover(); err == nil {
			t.Fatal("group-writable daemon dir must be refused")
		}
	})
	t.Run("newest of two", func(t *testing.T) {
		dir := t.TempDir()
		writeHub(t, dir, "hub_11.json", hubFile{PID: 11, HTTPPort: 11, CSRFToken: "tok-old-xxxxxxxxxxxxxx"}, 0o600)
		time.Sleep(20 * time.Millisecond)
		writeHub(t, dir, "hub_22.json", hubFile{PID: 22, HTTPPort: 22, CSRFToken: "tok-new-xxxxxxxxxxxxxx"}, 0o600)
		info, err := (&Hub{Dir: dir}).Discover()
		if err != nil || info.HTTPPort != 22 {
			t.Fatalf("want newest port 22, got %+v %v", info, err)
		}
	})
}

func TestHubSkipModeLoggedOnce(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix file mode")
	}
	prevOK := ProcessOK
	ProcessOK = func(pid int) bool { return pid > 0 }
	t.Cleanup(func() { ProcessOK = prevOK })
	var n int
	var mu sync.Mutex
	prev := hubSkipWarn
	hubSkipWarn = func(path string) {
		mu.Lock()
		n++
		mu.Unlock()
		_ = path
	}
	t.Cleanup(func() { hubSkipWarn = prev })

	dir := t.TempDir()
	writeHub(t, dir, "hub_1.json", hubFile{PID: 1, HTTPPort: 1, CSRFToken: "tok-xxxxxxxxxxxxxxxx"}, 0o644)
	h := &Hub{Dir: dir}
	if _, err := h.Discover(); err == nil {
		t.Fatal("0644 must be refused")
	}
	h.Invalidate()
	if _, err := h.Discover(); err == nil {
		t.Fatal("0644 must be refused again")
	}
	mu.Lock()
	got := n
	mu.Unlock()
	if got != 1 {
		t.Fatalf("skip warn %d, want 1", got)
	}
}

func writeHub(t *testing.T, dir, name string, hf hubFile, mode os.FileMode) {
	t.Helper()
	raw, err := json.Marshal(hf)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, raw, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
	_ = strconv.Itoa(hf.HTTPPort)
}
