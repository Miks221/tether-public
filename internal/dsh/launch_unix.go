//go:build !windows

package dsh

import (
	"errors"
	"os/exec"
	"runtime"
	"strings"
)

// Launch starts DSH in the background. On macOS an .app opens with `open -g`,
// which does not bring it to the front; any other path is started directly.
func Launch(executable string) error {
	if !processNeedle(executable) {
		return errors.New("dsh: no executable to start")
	}
	if runtime.GOOS == "darwin" && strings.HasSuffix(executable, ".app") {
		return exec.Command("/usr/bin/open", "-g", "-a", executable).Run()
	}
	cmd := exec.Command(executable)
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}
