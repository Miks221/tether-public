// Package unixsock listens on unix sockets for the roles that must not
// listen on the network (the relay, the mailbox) and tells which user is at
// the other end of a connection on one.
package unixsock

import (
	"errors"
	"fmt"
	"net"
	"os"
	"time"
)

// ErrUnsupported is returned by PeerUID where the platform cannot tell who
// is at the other end of a unix socket.
var ErrUnsupported = errors.New("unixsock: peer credentials are not supported on this platform")

// Listen listens on a unix socket at path and sets its mode, after removing
// a socket a process that died left there. A socket another process listens
// on, or anything at path that is not a socket, is left alone and refused.
// The socket is removed when the listener closes.
func Listen(path string, mode os.FileMode) (net.Listener, error) {
	fi, err := os.Lstat(path)
	switch {
	case err == nil && fi.Mode()&os.ModeSocket == 0:
		return nil, fmt.Errorf("%s is not a socket; not removing it", path)
	case err == nil:
		if c, err := net.DialTimeout("unix", path, time.Second); err == nil {
			c.Close()
			return nil, fmt.Errorf("the socket %s is in use by another process", path)
		}
		if err := os.Remove(path); err != nil {
			return nil, fmt.Errorf("removing the stale socket %s: %w", path, err)
		}
	case !errors.Is(err, os.ErrNotExist):
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("listen on %s: %w", path, err)
	}
	if err := os.Chmod(path, mode); err != nil {
		ln.Close()
		return nil, fmt.Errorf("socket %s: %w", path, err)
	}
	return ln, nil
}

// PeerUID returns the user id of the process at the other end of c, which
// must be a unix socket connection. It is read from the kernel when the
// connection was made (SO_PEERCRED on Linux, LOCAL_PEERCRED on macOS).
func PeerUID(c net.Conn) (int, error) {
	uc, ok := c.(*net.UnixConn)
	if !ok {
		return -1, errors.New("unixsock: not a unix socket connection")
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return -1, fmt.Errorf("unixsock: %w", err)
	}
	uid, perr := -1, error(nil)
	if err := raw.Control(func(fd uintptr) { uid, perr = peerUID(fd) }); err != nil {
		return -1, fmt.Errorf("unixsock: %w", err)
	}
	if perr != nil {
		return -1, perr
	}
	return uid, nil
}
