//go:build linux || darwin

package relaysetup

import (
	"sync"

	"golang.org/x/sys/unix"
)

// silenceEcho turns off terminal echo and returns a restore that is safe
// to call more than once, including after a later error.
func silenceEcho(fd int) (func() error, error) {
	state, err := unix.IoctlGetTermios(fd, termiosGet)
	if err != nil {
		return nil, err
	}
	old := *state
	next := old
	next.Lflag &^= unix.ECHO
	next.Lflag |= unix.ECHONL
	if err := unix.IoctlSetTermios(fd, termiosSet, &next); err != nil {
		return nil, err
	}
	var once sync.Once
	var rerr error
	return func() error {
		once.Do(func() {
			rerr = unix.IoctlSetTermios(fd, termiosSet, &old)
		})
		return rerr
	}, nil
}
