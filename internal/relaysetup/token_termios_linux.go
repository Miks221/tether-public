//go:build linux

package relaysetup

import "golang.org/x/sys/unix"

const (
	termiosGet uint = unix.TCGETS
	termiosSet uint = unix.TCSETS
)
