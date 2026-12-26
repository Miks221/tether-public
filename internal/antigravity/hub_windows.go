//go:build windows

package antigravity

import (
	"os"
	"strings"

	"golang.org/x/sys/windows"
)

func checkHubDir(dir string) error {
	fi, err := os.Lstat(dir)
	if err != nil {
		return errHubMissing
	}
	if !fi.IsDir() {
		return errHubDenied
	}
	return nil
}

func openHubFile(path string) (*os.File, os.FileInfo, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, errHubMissing
	}
	link, err := os.Lstat(path)
	if err != nil {
		f.Close()
		return nil, nil, errHubMissing
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, errHubMissing
	}
	if !os.SameFile(link, fi) {
		f.Close()
		return nil, nil, errHubDenied
	}
	return f, fi, nil
}

func checkHubFileOwner(path string, fi os.FileInfo) error {
	_ = fi
	owner, err := fileOwnerSID(path)
	if err != nil || owner == nil {
		return errHubDenied
	}
	me, err := currentUserSID()
	if err != nil || me == nil || !windows.EqualSid(owner, me) {
		return errHubDenied
	}
	return nil
}

func languageServerRunning(pid int) bool {
	if pid <= 0 {
		return false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	buf := make([]uint16, windows.MAX_LONG_PATH)
	size := uint32(len(buf))
	if err := windows.QueryFullProcessImageName(h, 0, &buf[0], &size); err != nil {
		return false
	}
	name := windows.UTF16ToString(buf[:size])
	if i := strings.LastIndexAny(name, `/\`); i >= 0 {
		name = name[i+1:]
	}
	if !strings.EqualFold(name, "language_server.exe") && !strings.EqualFold(name, "language_server") {
		return false
	}
	them, err := processUserSID(h)
	if err != nil || them == nil {
		return false
	}
	me, err := currentUserSID()
	if err != nil || me == nil || !windows.EqualSid(them, me) {
		return false
	}
	return true
}

func processUserSID(h windows.Handle) (*windows.SID, error) {
	var tok windows.Token
	if err := windows.OpenProcessToken(h, windows.TOKEN_QUERY, &tok); err != nil {
		return nil, err
	}
	defer tok.Close()
	u, err := tok.GetTokenUser()
	if err != nil {
		return nil, err
	}
	return u.User.Sid, nil
}

func currentUserSID() (*windows.SID, error) {
	u, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, err
	}
	return u.User.Sid, nil
}

func fileOwnerSID(path string) (*windows.SID, error) {
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil || sd == nil {
		return nil, errHubDenied
	}
	owner, _, err := sd.Owner()
	if err != nil || owner == nil {
		return nil, errHubDenied
	}
	return owner, nil
}
