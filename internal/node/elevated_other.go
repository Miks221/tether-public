//go:build !windows

package node

// processElevated is always false off Windows.
func processElevated() bool { return false }
