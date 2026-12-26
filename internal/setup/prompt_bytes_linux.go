//go:build linux

package setup

import "golang.org/x/sys/unix"

func bytesPending(fd int) (int, error) {
	return unix.IoctlGetInt(fd, unix.TIOCINQ)
}
