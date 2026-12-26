//go:build unix

package rpc

import "os"

// CheckSocket and CheckSocketDir are the socket checks, for file infos no
// test can make on disk (another user's).
func CheckSocket(fi os.FileInfo, uid int) error    { return checkSocket(fi, uid) }
func CheckSocketDir(fi os.FileInfo, uid int) error { return checkSocketDir(fi, uid) }
