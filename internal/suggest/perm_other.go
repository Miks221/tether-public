//go:build !unix

package suggest

import "os"

// groupReadable is a Unix check. Windows keeps the file's inherited ACL.
func groupReadable(os.FileMode) bool { return false }
