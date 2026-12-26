//go:build !windows

package daemon

import "os/exec"

func hideWindow(*exec.Cmd) {}

// Detach is a no-op outside Windows; launchd runs the daemon without a terminal.
func Detach() {}
