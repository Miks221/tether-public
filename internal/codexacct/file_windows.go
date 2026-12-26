//go:build windows

package codexacct

import "os"

func privateFile(fi os.FileInfo) error {
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return ErrNotPrivate
	}
	return nil
}
