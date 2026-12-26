package unixsock

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func skipWindows(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the roles that listen on unix sockets run on Linux and macOS; on Windows os.Lstat does not report AF_UNIX socket files as sockets")
	}
}

// sockPath is a socket path short enough for macOS (104 bytes), which
// t.TempDir under a long test name is not.
func sockPath(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "us")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return filepath.Join(dir, "s.sock")
}

func TestListenSetsModeAndReplacesStaleSocket(t *testing.T) {
	skipWindows(t)
	sock := sockPath(t)
	stale, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	stale.(*net.UnixListener).SetUnlinkOnClose(false)
	stale.Close()
	ln, err := Listen(sock, 0o600)
	if err != nil {
		t.Fatalf("a stale socket must be replaced: %v", err)
	}
	fi, err := os.Lstat(sock)
	if err != nil || fi.Mode()&os.ModeSocket == 0 || fi.Mode().Perm() != 0o600 {
		t.Fatalf("socket mode: %v %v", fi.Mode(), err)
	}
	// a second listener does not take over a socket in use
	if _, err := Listen(sock, 0o600); err == nil || !strings.Contains(err.Error(), "in use") {
		t.Fatalf("a socket in use: %v", err)
	}
	ln.Close()
	if _, err := os.Lstat(sock); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the socket must be gone after the listener closes: %v", err)
	}
}

func TestListenLeavesNonSocketAlone(t *testing.T) {
	skipWindows(t)
	sock := sockPath(t)
	if err := os.WriteFile(sock, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Listen(sock, 0o600); err == nil || !strings.Contains(err.Error(), "not a socket") {
		t.Fatalf("a file in the way: %v", err)
	}
	if b, err := os.ReadFile(sock); err != nil || string(b) != "x" {
		t.Fatalf("the file in the way was touched: %q %v", b, err)
	}
}

func TestPeerUID(t *testing.T) {
	skipWindows(t)
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("peer credentials are read on Linux and macOS only")
	}
	sock := sockPath(t)
	ln, err := Listen(sock, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	got := make(chan int, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			got <- -2
			return
		}
		defer c.Close()
		uid, err := PeerUID(c)
		if err != nil {
			got <- -3
			return
		}
		got <- uid
	}()
	c, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if uid := <-got; uid != os.Getuid() {
		t.Fatalf("peer uid: %d, want %d", uid, os.Getuid())
	}
	// the client sees the server's user too
	if uid, err := PeerUID(c); err != nil || uid != os.Getuid() {
		t.Fatalf("client side peer uid: %d %v", uid, err)
	}
}

func TestPeerUIDNeedsAUnixConn(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	if _, err := PeerUID(a); err == nil {
		t.Fatal("a pipe is not a unix socket connection")
	}
}
