//go:build !unix

package relay

import "os"

func euid() int { return -1 }

func chownFile(string, int, int) error { return nil }

func fileOwner(os.FileInfo) (uid, gid int, ok bool) { return 0, 0, false }
