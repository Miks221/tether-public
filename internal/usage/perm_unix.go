//go:build unix

package usage

import "os"

// groupReadable is true when the group or others can read the file.
func groupReadable(mode os.FileMode) bool { return mode&0o077 != 0 }

// GroupReadable reports a mode the node will not load.
func GroupReadable(mode os.FileMode) bool { return groupReadable(mode) }
