//go:build !windows

package dsh

import (
	"os"
	"os/exec"
	"strings"
)

// AppRunning reports whether executable's process is already running.
// It never starts the executable. An empty path is not running.
func AppRunning(executable string) bool {
	if !processNeedle(executable) {
		return false
	}
	cmd := exec.Command("/bin/ps", "-axww", "-o", "command=")
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	out, err := cmd.Output()
	if err != nil {
		return false
	}
	needle := executable
	if strings.HasSuffix(needle, ".app") {
		needle += "/"
	}
	for _, line := range strings.Split(string(out), "\n") {
		if strings.Contains(line, needle) {
			return true
		}
	}
	return false
}

func processNeedle(executable string) bool {
	if executable == "" {
		return false
	}
	return strings.Contains(executable, "/") || strings.Contains(executable, `\`)
}
