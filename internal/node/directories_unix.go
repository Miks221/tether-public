//go:build !windows && !darwin && !linux

package node

func localDirectoryVolume(string) bool { return false }
