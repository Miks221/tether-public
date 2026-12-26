// Package acctlock is the cross-process lock for one computer's account
// switch. The node and a local login that runs while the node is down take
// the same file, so they do not write Cursor's sign-in at the same time.
package acctlock

import (
	"os"
	"path/filepath"
)

const fileName = "account-switch.lock"

// Path is the lock file in the node's state directory. An empty directory
// has no file; the caller then only has its in-process lock.
func Path(stateDir string) string {
	if stateDir == "" {
		return ""
	}
	return filepath.Join(stateDir, fileName)
}

// Try takes the lock at path. The returned file stays open until Release.
// A lock another process already holds is ok false and a nil error.
// A symlink, or a path whose inode changed after the open, is the same busy
// result: the caller does not hold a different file. An empty path is held:
// there is no file to share.
func Try(path string) (*os.File, bool, error) {
	if path == "" {
		return nil, true, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, false, err
	}
	for range 3 {
		f, err := openLock(path)
		if err != nil {
			if openRefused(err) {
				return nil, false, nil
			}
			return nil, false, err
		}
		ok, err := tryLock(f)
		if err != nil || !ok {
			_ = f.Close()
			return nil, false, err
		}
		same, err := sameFile(f, path)
		if err != nil {
			unlock(f)
			_ = f.Close()
			return nil, false, err
		}
		if !same {
			unlock(f)
			_ = f.Close()
			continue
		}
		return f, true, nil
	}
	return nil, false, nil
}

// Release drops the lock and closes f. A nil file is nothing.
func Release(f *os.File) {
	if f == nil {
		return
	}
	unlock(f)
	_ = f.Close()
}
