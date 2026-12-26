package node

import (
	"strings"

	"golang.org/x/sys/unix"
)

func localDirectoryVolume(path string) bool {
	if path == "/net" || strings.HasPrefix(path, "/net/") || path == "/Network" || strings.HasPrefix(path, "/Network/") {
		return false
	}
	// Read the cached mount table, without probing the target or triggering
	// an automount. Use the most specific mount covering the selected path.
	mounts := make([]unix.Statfs_t, 1024)
	count, err := unix.Getfsstat(mounts, unix.MNT_NOWAIT)
	if err != nil || count >= len(mounts) {
		return false
	}
	longest, local := -1, false
	for _, mount := range mounts[:count] {
		at := unix.ByteSliceToString(mount.Mntonname[:])
		if at == "/" || path == at || strings.HasPrefix(path, strings.TrimRight(at, "/")+"/") {
			if len(at) > longest {
				longest = len(at)
				local = mount.Flags&unix.MNT_LOCAL != 0 && unix.ByteSliceToString(mount.Fstypename[:]) != "autofs"
			}
		}
	}
	return local
}
