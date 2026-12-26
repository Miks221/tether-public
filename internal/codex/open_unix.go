//go:build !windows

package codex

import (
	"os/exec"
	"runtime"
)

func openURL(u string) error {
	name := "xdg-open"
	if runtime.GOOS == "darwin" {
		name = "open"
	}
	return exec.Command(name, u).Run()
}
