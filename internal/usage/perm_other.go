//go:build !unix

package usage

import "os"

// groupReadable is a Unix check. Windows keeps the file's inherited ACL.
func groupReadable(os.FileMode) bool { return false }

// GroupReadable reports a mode the node will not load. Other platforms do
// not refuse on the mode bits.
func GroupReadable(mode os.FileMode) bool { return groupReadable(mode) }
