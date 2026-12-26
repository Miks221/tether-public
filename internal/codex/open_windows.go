package codex

import "golang.org/x/sys/windows"

// openURL hands the link to the shell, which starts the registered
// protocol handler; nothing is parsed by a command interpreter.
func openURL(u string) error {
	verb, _ := windows.UTF16PtrFromString("open")
	file, err := windows.UTF16PtrFromString(u)
	if err != nil {
		return err
	}
	return windows.ShellExecute(0, verb, file, nil, nil, windows.SW_SHOWNORMAL)
}
