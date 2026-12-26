//go:build unix

package relay

import (
	"os"
	"syscall"
)

func euid() int { return os.Geteuid() }

func chownFile(path string, uid, gid int) error {
	return os.Chown(path, uid, gid)
}

func fileOwner(fi os.FileInfo) (uid, gid int, ok bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}
	return int(st.Uid), int(st.Gid), true
}
