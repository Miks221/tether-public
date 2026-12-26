//go:build unix

package rpc

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

// openRecord opens a daemon record without following a link and refuses
// anything but a regular file of this user.
func openRecord(path string) (*os.File, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil, fs.ErrNotExist
		}
		return nil, fmt.Errorf("%w: record not openable", ErrPeer)
	}
	f := os.NewFile(uintptr(fd), path)
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || owner(fi) != os.Getuid() {
		f.Close()
		return nil, fmt.Errorf("%w: record is not a regular file of this user", ErrPeer)
	}
	return f, nil
}

func owner(fi os.FileInfo) int {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return int(st.Uid)
	}
	return -1
}

// checkSocket refuses a socket that is a link, not a socket, another
// user's, or open to anyone but its owner.
func checkSocket(fi os.FileInfo, uid int) error {
	if fi.Mode()&os.ModeSymlink != 0 || fi.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("%w: not a socket", ErrPeer)
	}
	if owner(fi) != uid || fi.Mode().Perm()&0o177 != 0 {
		return fmt.Errorf("%w: socket owner or mode", ErrPeer)
	}
	return nil
}

// checkSocketDir refuses a directory that is a link, another user's, or
// open to anyone but its owner.
func checkSocketDir(fi os.FileInfo, uid int) error {
	if !fi.IsDir() || owner(fi) != uid || fi.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("%w: socket directory owner or mode", ErrPeer)
	}
	return nil
}

// endpoint is the socket file. A missing file is a daemon that has exited;
// a pid file left beside it is not checked here.
func (c *Client) endpoint(context.Context) error {
	if _, err := os.Lstat(filepath.Join(c.cfg.Root, c.cfg.Profile.Socket)); err != nil {
		return ErrUnavailable
	}
	return nil
}

// dial connects to the daemon's socket in cfg.Root once the socket and its
// directory pass, and keeps the connection only if the kernel says the
// process at the other end is this user's and the one the record names.
func (c *Client) dial(ctx context.Context, rec record) (net.Conn, error) {
	uid := os.Getuid()
	sock := filepath.Join(c.cfg.Root, c.cfg.Profile.Socket)
	dir, err := os.Lstat(filepath.Dir(sock))
	if err != nil {
		return nil, ErrUnavailable
	}
	if err := checkSocketDir(dir, uid); err != nil {
		return nil, err
	}
	fi, err := os.Lstat(sock)
	if err != nil {
		return nil, ErrUnavailable
	}
	if err := checkSocket(fi, uid); err != nil {
		return nil, err
	}
	d := net.Dialer{Timeout: dialTimeout}
	nc, err := d.DialContext(ctx, "unix", sock)
	if err != nil {
		return nil, ErrUnavailable
	}
	if err := c.checkPeer(nc.(*net.UnixConn), rec); err != nil {
		nc.Close()
		return nil, err
	}
	return nc, nil
}

func (c *Client) checkPeer(uc *net.UnixConn, rec record) error {
	raw, err := uc.SyscallConn()
	if err != nil {
		return fmt.Errorf("%w: no peer credentials", ErrPeer)
	}
	uid, pid, perr := -1, -1, error(nil)
	if err := raw.Control(func(fd uintptr) { uid, pid, perr = peerCred(int(fd)) }); err != nil || perr != nil {
		return fmt.Errorf("%w: no peer credentials", ErrPeer)
	}
	if uid != os.Getuid() {
		return fmt.Errorf("%w: peer is another user", ErrPeer)
	}
	if pid != rec.pid {
		return fmt.Errorf("%w: peer is not the recorded process", ErrPeer)
	}
	start, err := ProcessStart(pid)
	if err != nil {
		return fmt.Errorf("%w: peer start unknown", ErrPeer)
	}
	return checkStart(start, rec.start)
}
