package unixsock

import (
	"fmt"

	"golang.org/x/sys/unix"
)

func peerUID(fd uintptr) (int, error) {
	cred, err := unix.GetsockoptXucred(int(fd), unix.SOL_LOCAL, unix.LOCAL_PEERCRED)
	if err != nil {
		return -1, fmt.Errorf("unixsock: LOCAL_PEERCRED: %w", err)
	}
	return int(cred.Uid), nil
}
