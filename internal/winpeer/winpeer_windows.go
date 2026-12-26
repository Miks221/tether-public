package winpeer

import (
	"errors"
	"unsafe"

	"golang.org/x/sys/windows"
)

// CheckPipeServer returns the id of the process serving the pipe h once its
// token passes: same user (ErrOtherUser otherwise) and CheckToken.
func CheckPipeServer(h windows.Handle) (uint32, error) {
	var pid uint32
	if err := windows.GetNamedPipeServerProcessId(h, &pid); err != nil {
		return 0, err
	}
	p, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return 0, err
	}
	defer windows.CloseHandle(p)
	var tok windows.Token
	if err := windows.OpenProcessToken(p, windows.TOKEN_QUERY, &tok); err != nil {
		return 0, err
	}
	defer tok.Close()
	me, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return 0, err
	}
	if err := checkServerToken(tok, me.User.Sid); err != nil {
		return 0, err
	}
	return pid, nil
}

// checkServerToken passes a server token that runs as user and passes
// CheckToken.
func checkServerToken(tok windows.Token, user *windows.SID) error {
	them, err := tok.GetTokenUser()
	if err != nil {
		return err
	}
	if !windows.EqualSid(them.User.Sid, user) {
		return ErrOtherUser
	}
	return CheckToken(tok)
}

const (
	tokenIsAppContainer = 29     // TOKEN_INFORMATION_CLASS TokenIsAppContainer
	mediumIntegrity     = 0x2000 // SECURITY_MANDATORY_MEDIUM_RID
)

var (
	errNoIntegrity  = errors.New("no integrity level")
	errLowIntegrity = errors.New("below medium integrity")
	errRestricted   = errors.New("restricted token")
	errAppContainer = errors.New("app container")
)

// CheckToken refuses a token below medium integrity, a restricted token and
// one in an app container: same user, but sandboxed, as commands an agent
// runs may be.
func CheckToken(tok windows.Token) error {
	var n uint32
	_ = windows.GetTokenInformation(tok, windows.TokenIntegrityLevel, nil, 0, &n)
	if n == 0 || n > 1<<10 {
		return errNoIntegrity
	}
	buf := make([]byte, n)
	if err := windows.GetTokenInformation(tok, windows.TokenIntegrityLevel, &buf[0], n, &n); err != nil {
		return err
	}
	sid := (*windows.Tokenmandatorylabel)(unsafe.Pointer(&buf[0])).Label.Sid
	if c := sid.SubAuthorityCount(); c == 0 || sid.SubAuthority(uint32(c)-1) < mediumIntegrity {
		return errLowIntegrity
	}
	if restricted, err := tok.IsRestricted(); err != nil || restricted {
		return errRestricted
	}
	var app uint32
	if err := windows.GetTokenInformation(tok, tokenIsAppContainer, (*byte)(unsafe.Pointer(&app)), 4, &n); err != nil || app != 0 {
		return errAppContainer
	}
	return nil
}
