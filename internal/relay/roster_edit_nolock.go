//go:build !darwin && !dragonfly && !freebsd && !linux && !netbsd && !openbsd && !solaris

package relay

import "os"

func lockRoster(string, os.FileInfo) (func(), error) {
	return func() {}, nil
}
