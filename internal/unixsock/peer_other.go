//go:build !linux && !darwin

package unixsock

func peerUID(uintptr) (int, error) { return -1, ErrUnsupported }
