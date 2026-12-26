//go:build windows

package dsh

import (
	"fmt"
	"os/exec"
)

// linkDir creates a directory junction. A junction does not need an
// administrator token, which a symbolic link on Windows does.
func linkDir(link, target string) error {
	cmd := exec.Command("cmd", "/c", "mklink", "/J", link, target)
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := string(out)
		if len(msg) > 200 {
			msg = msg[len(msg)-200:]
		}
		return fmt.Errorf("dsh: junction %s: %v: %s", link, err, msg)
	}
	return nil
}
