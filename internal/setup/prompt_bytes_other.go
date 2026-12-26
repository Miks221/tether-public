//go:build unix && !darwin && !linux

package setup

import "golang.org/x/sys/unix"

// BSD FIONREAD, _IOR('f', 127, int).
const fionRead uint = 0x4004667f

func bytesPending(fd int) (int, error) {
	return unix.IoctlGetInt(fd, fionRead)
}
