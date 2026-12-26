//go:build !windows

package main

import (
	"fmt"
	"os"
	"syscall"
)

// checkKeyFile: the key file belongs to this user and is mode 0600.
func checkKeyFile(path string) error {
	fi, err := os.Stat(path)
	if err != nil {
		return err
	}
	if fi.Mode().Perm() != 0o600 || !fi.Mode().IsRegular() {
		return fmt.Errorf("%s must be a file of mode 0600 (it is %v)", path, fi.Mode().Perm())
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Getuid() {
		return fmt.Errorf("%s must belong to this user", path)
	}
	return nil
}
