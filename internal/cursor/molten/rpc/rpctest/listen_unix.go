//go:build unix

package rpctest

import (
	"net"
	"os"
	"path/filepath"
	"testing"
)

// tempRoot makes a private root short enough for a unix socket path (104
// bytes on macOS, where the default temporary directory is already long).
func tempRoot(t testing.TB) string {
	base, err := filepath.EvalSymlinks("/tmp")
	if err != nil {
		base = os.TempDir()
	}
	dir, err := os.MkdirTemp(base, "rpct")
	if err != nil {
		t.Fatalf("rpctest: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatalf("rpctest: %v", err)
	}
	return dir
}

// Sock is the daemon's socket path.
func (d *Daemon) Sock() string { return filepath.Join(d.Root, d.Profile.Socket) }

func (d *Daemon) listener() (net.Listener, error) {
	ln, err := net.Listen("unix", d.Sock())
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(d.Sock(), 0o600); err != nil {
		ln.Close()
		return nil, err
	}
	return ln, nil
}
