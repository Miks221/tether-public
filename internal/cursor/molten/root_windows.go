//go:build windows

package molten

import "os"

// ownedByMe is not consulted on Windows: the daemon root lives in the
// user's profile, whose ACL keeps other accounts out.
func ownedByMe(os.FileInfo) bool { return true }
