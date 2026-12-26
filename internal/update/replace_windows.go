//go:build windows

package update

import (
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"
)

// Replace starts exe detached (no console window, its own process group)
// and returns. The caller then exits. argv[0] is the program name and is
// not passed again.
func Replace(exe string, argv, env []string) error {
	args := []string{}
	if len(argv) > 1 {
		args = argv[1:]
	}
	cmd := exec.Command(exe, args...)
	cmd.Env = env
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.DETACHED_PROCESS | windows.CREATE_NEW_PROCESS_GROUP | windows.CREATE_NO_WINDOW,
	}
	return cmd.Start()
}
