//go:build !windows

package cursoracct

import (
	"os/exec"
	"runtime"
)

func openURL(u string) error {
	name := "xdg-open"
	if runtime.GOOS == "darwin" {
		name = "/usr/bin/open"
	}
	return exec.Command(name, u).Run()
}
