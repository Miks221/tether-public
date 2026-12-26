//go:build windows

package main

import "os"

// checkKeyFile: Windows has no 0600; the file must exist (a known limit).
func checkKeyFile(path string) error {
	_, err := os.Stat(path)
	return err
}
