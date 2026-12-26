//go:build !windows

package codex

import (
	"io"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// dialIPC connects to the router's socket once it and its directory are
// owned by this user and the directory is closed to everyone else, as the
// desktop app itself requires.
func dialIPC(addr string) (io.ReadWriteCloser, error) {
	if err := checkSocket(addr); err != nil {
		return nil, err
	}
	return net.DialTimeout("unix", addr, 2*time.Second)
}

func checkSocket(addr string) error {
	uid := os.Getuid()
	st, err := os.Lstat(addr)
	if err != nil {
		return err
	}
	if st.Mode()&os.ModeSocket == 0 || owner(st) != uid {
		return errPeer
	}
	dir, err := os.Lstat(filepath.Dir(addr))
	if err != nil {
		return err
	}
	if !dir.IsDir() || owner(dir) != uid || dir.Mode().Perm()&0o022 != 0 {
		return errPeer
	}
	return nil
}

func owner(fi os.FileInfo) int {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return int(st.Uid)
	}
	return -1
}
