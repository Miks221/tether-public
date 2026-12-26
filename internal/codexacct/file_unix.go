//go:build unix

package codexacct

import (
	"os"
	"syscall"
)

func privateFile(fi os.FileInfo) error {
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return ErrNotPrivate
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return ErrNotPrivate
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || st.Uid != uint32(os.Getuid()) {
		return ErrNotPrivate
	}
	return nil
}
