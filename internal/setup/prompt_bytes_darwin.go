//go:build darwin

package setup

import "golang.org/x/sys/unix"

// FIONREAD is _IOR('f', 127, int). golang.org/x/sys/unix does not export it.
const fionRead uint = 0x4004667f

func bytesPending(fd int) (int, error) {
	return unix.IoctlGetInt(fd, fionRead)
}
