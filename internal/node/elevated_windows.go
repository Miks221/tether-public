//go:build windows

package node

import "golang.org/x/sys/windows"

// processElevated reports whether this process acts as an administrator: its
// token has the Administrators group enabled. A token whose Administrators
// group is deny-only (the filtered token of a normal shell, or one restricted
// with runas /trustlevel) does not count, even when it was derived from an
// elevated token, and neither does the Cursor it starts.
func processElevated() bool {
	sid, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		return false
	}
	member, err := windows.Token(0).IsMember(sid)
	return err == nil && member
}
