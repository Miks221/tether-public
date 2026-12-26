//go:build unix

package suggest

import "os"

// groupReadable is true when the group or others can read the file.
func groupReadable(mode os.FileMode) bool { return mode&0o077 != 0 }
