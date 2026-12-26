//go:build unix

package relaysetup

import "os"

func currentEuid() int { return os.Geteuid() }

func osChown(path string, uid, gid int) error {
	return os.Chown(path, uid, gid)
}
