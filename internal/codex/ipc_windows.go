package codex

import (
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"golang.org/x/sys/windows"

	"github.com/Miks221/tether-public/internal/winpeer"
)

// dialIPC opens the router's named pipe for overlapped I/O, so a read in
// progress neither blocks writes nor Close, and checks that the process
// serving it runs as this user.
func dialIPC(addr string) (io.ReadWriteCloser, error) {
	name, err := windows.UTF16PtrFromString(addr)
	if err != nil {
		return nil, err
	}
	var h windows.Handle
	for attempt := 0; ; attempt++ {
		h, err = windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil,
			windows.OPEN_EXISTING, windows.FILE_FLAG_OVERLAPPED|windows.SECURITY_SQOS_PRESENT|windows.SECURITY_IDENTIFICATION, 0)
		if !errors.Is(err, windows.ERROR_PIPE_BUSY) || attempt == 20 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err != nil {
		return nil, err
	}
	if err := checkPipeServer(h); err != nil {
		windows.CloseHandle(h)
		return nil, err
	}
	return os.NewFile(uintptr(h), addr), nil
}

// checkPipeServer refuses a pipe served by another user, or by this user
// below medium integrity, with a restricted token or in an app container:
// same user, but sandboxed, as commands Codex runs may be.
func checkPipeServer(h windows.Handle) error {
	if _, err := winpeer.CheckPipeServer(h); err != nil {
		if errors.Is(err, winpeer.ErrOtherUser) {
			return errPeer
		}
		return fmt.Errorf("%w: %v", errPeer, err)
	}
	return nil
}
