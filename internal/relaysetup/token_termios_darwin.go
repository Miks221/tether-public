//go:build darwin

package relaysetup

import "golang.org/x/sys/unix"

const (
	termiosGet uint = unix.TIOCGETA
	termiosSet uint = unix.TIOCSETA
)
