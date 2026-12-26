package unixsock

import (
	"fmt"

	"golang.org/x/sys/unix"
)

func peerUID(fd uintptr) (int, error) {
	cred, err := unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	if err != nil {
		return -1, fmt.Errorf("unixsock: SO_PEERCRED: %w", err)
	}
	return int(cred.Uid), nil
}
