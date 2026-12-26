//go:build darwin

package featureop

import "golang.org/x/sys/unix"

// cloneFile clones src to dst. dst must not exist. A directory clone keeps
// the symbolic links inside it as links. CLONE_NOFOLLOW clones src itself
// when src is a symbolic link.
func cloneFile(src, dst string) error {
	return unix.Clonefile(src, dst, unix.CLONE_NOFOLLOW)
}
