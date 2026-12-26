package moltendb

import (
	"errors"
	"io"
	"os"
)

var errNotRegular = errors.New("moltendb: not a regular file")

// lstatDir reports whether path is a directory and not a link.
func lstatDir(path string) bool {
	fi, err := os.Lstat(path)
	return err == nil && fi.IsDir()
}

// dirStat is a directory on the way to a file, as Lstat saw it.
type dirStat struct {
	path string
	fi   os.FileInfo
}

// lstatDirs is each path's information when every one is a directory and
// not a link.
func lstatDirs(paths ...string) ([]dirStat, bool) {
	out := make([]dirStat, 0, len(paths)+1)
	for _, p := range paths {
		fi, err := os.Lstat(p)
		if err != nil || !fi.IsDir() {
			return nil, false
		}
		out = append(out, dirStat{p, fi})
	}
	return out, true
}

// unchanged reports whether every directory is still the one Lstat saw and
// still not a link: a file opened through them was opened where it was
// checked, not through a directory swapped for a link in between.
func unchanged(dirs []dirStat) bool {
	for _, d := range dirs {
		fi, err := os.Lstat(d.path)
		if err != nil || !fi.IsDir() || !os.SameFile(d.fi, fi) {
			return false
		}
	}
	return true
}

// lstatFile is path's information when it is a regular file (not a link)
// of at most max bytes.
func lstatFile(path string, max int64) (os.FileInfo, bool) {
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > max {
		return nil, false
	}
	return fi, true
}

// openFile opens the regular file path that Lstat described as want, not
// through a link (O_NOFOLLOW where the platform has it), and checks that the
// open file is still that one.
func (r *Reader) openFile(path string, want os.FileInfo) (*os.File, error) {
	if r.onOpen != nil {
		r.onOpen(path)
	}
	f, err := os.OpenFile(path, os.O_RDONLY|openFlags, 0)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || !os.SameFile(want, fi) {
		f.Close()
		return nil, errNotRegular
	}
	return f, nil
}

// readFile reads at most max bytes of the regular file path described by want.
func (r *Reader) readFile(path string, want os.FileInfo, max int64) ([]byte, error) {
	f, err := r.openFile(path, want)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > max {
		return nil, errNotRegular
	}
	return b, nil
}
