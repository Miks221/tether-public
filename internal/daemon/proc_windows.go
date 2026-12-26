//go:build windows

package daemon

import (
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"
)

// hideWindow keeps the console-subsystem node from opening a console window
// when the daemon itself runs without one (scheduled task, --background).
func hideWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
}

var freeConsole = windows.NewLazySystemDLL("kernel32.dll").NewProc("FreeConsole")

// Detach drops the console the scheduled task opened for the daemon, so no
// window stays on screen.
func Detach() { _, _, _ = freeConsole.Call() }
