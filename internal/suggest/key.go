package suggest

import (
	"io"
	"os"
	"strings"
)

const maxKeyFile = 4096

// ReadKeyFile reads a model key. On Unix a file the group or others can read
// is refused before it is read. The checks are made on the opened file, so a
// path swapped for a link after the check is refused too. The key is not
// logged by this package.
func ReadKeyFile(path string) (string, error) {
	lfi, err := os.Lstat(path)
	if err != nil || !lfi.Mode().IsRegular() {
		return "", ErrKey
	}
	f, err := os.Open(path)
	if err != nil {
		return "", ErrKey
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || !os.SameFile(lfi, fi) || groupReadable(fi.Mode()) {
		return "", ErrKey
	}
	b, err := io.ReadAll(io.LimitReader(f, maxKeyFile+1))
	if err != nil || len(b) > maxKeyFile {
		return "", ErrKey
	}
	key := strings.TrimSpace(string(b))
	if key == "" || strings.ContainsAny(key, "\r\n") {
		return "", ErrKey
	}
	return key, nil
}
