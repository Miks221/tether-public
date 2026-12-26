//go:build !windows

package dsh

import "os"

// linkDir creates a symbolic link from link to target.
func linkDir(link, target string) error {
	return os.Symlink(target, link)
}
