//go:build !windows

package fsutil

import "path/filepath"

// RealPath is p with symlinks resolved.
func RealPath(p string) (string, error) {
	return filepath.EvalSymlinks(p)
}
