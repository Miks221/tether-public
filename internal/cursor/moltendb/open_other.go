//go:build !(darwin || linux || freebsd || netbsd || openbsd || dragonfly)

package moltendb

// openFlags: no O_NOFOLLOW here; the Lstat before and the identity check
// after the open stand in for it.
const openFlags = 0
