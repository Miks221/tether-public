//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package relay

import (
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// lockRoster takes an exclusive flock for the read-modify-rename of path.
// The lock file stays in the directory: deleting it would let two edits
// flock different inodes. It is mode 0600, and when this process is root
// it is given the roster file's owner.
func lockRoster(path string, fi os.FileInfo) (func(), error) {
	lockPath := filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+".lock")
	f, err := os.OpenFile(lockPath, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("roster: %w", err)
	}
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return nil, fmt.Errorf("roster: %w", err)
	}
	if euid() == 0 {
		if uid, gid, ok := fileOwner(fi); ok {
			if err := chownFile(lockPath, uid, gid); err != nil {
				f.Close()
				return nil, fmt.Errorf("roster: %w", err)
			}
		}
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX); err != nil {
		f.Close()
		return nil, fmt.Errorf("roster: %w", err)
	}
	return func() {
		_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
		_ = f.Close()
	}, nil
}
