//go:build darwin || linux || freebsd || netbsd || openbsd || dragonfly

package moltendb

import "syscall"

// openFlags: a link at the last component fails the open, and a file swapped
// for a FIFO does not block it.
const openFlags = syscall.O_NOFOLLOW | syscall.O_NONBLOCK
