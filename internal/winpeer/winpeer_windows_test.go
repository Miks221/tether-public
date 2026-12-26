package winpeer

import (
	"errors"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

// A test run from a normal console is the kind of process a real pipe
// server is: same user, medium integrity, unrestricted, no app container.
func TestCheckTokenSelf(t *testing.T) {
	if err := CheckToken(windows.GetCurrentProcessToken()); err != nil {
		t.Skipf("this test process itself is sandboxed: %v", err)
	}
}

// The tests below take a copy of this process's token and break one thing
// in it. They skip only when this process is itself sandboxed, since then
// the unbroken token fails too. An app-container token cannot be made
// without creating an app-container profile and starting a process in it,
// so that refusal has no test here.

func unsandboxed(t *testing.T) {
	t.Helper()
	if err := CheckToken(windows.GetCurrentProcessToken()); err != nil {
		t.Skipf("this test process itself is sandboxed: %v", err)
	}
}

func ownToken(t *testing.T, access uint32) windows.Token {
	t.Helper()
	var tok windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), access, &tok); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tok.Close() })
	return tok
}

func TestServerTokenOtherUser(t *testing.T) {
	unsandboxed(t)
	tok := ownToken(t, windows.TOKEN_QUERY)
	me, err := tok.GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	if err := checkServerToken(tok, me.User.Sid); err != nil {
		t.Fatalf("a server running as this user: %v", err)
	}
	// No logon runs as Everyone, so this stands in for any other user.
	other, err := windows.CreateWellKnownSid(windows.WinWorldSid)
	if err != nil {
		t.Fatal(err)
	}
	if err := checkServerToken(tok, other); !errors.Is(err, ErrOtherUser) {
		t.Fatalf("a server running as someone else = %v, want ErrOtherUser", err)
	}
}

func TestCheckTokenLowIntegrity(t *testing.T) {
	unsandboxed(t)
	src := ownToken(t, windows.TOKEN_DUPLICATE|windows.TOKEN_QUERY)
	var tok windows.Token
	if err := windows.DuplicateTokenEx(src, windows.TOKEN_QUERY|windows.TOKEN_ADJUST_DEFAULT, nil,
		windows.SecurityImpersonation, windows.TokenPrimary, &tok); err != nil {
		t.Fatal(err)
	}
	defer tok.Close()
	if err := CheckToken(tok); err != nil {
		t.Fatalf("the unchanged copy: %v", err)
	}
	low, err := windows.CreateWellKnownSid(windows.WinLowLabelSid)
	if err != nil {
		t.Fatal(err)
	}
	label := windows.Tokenmandatorylabel{Label: windows.SIDAndAttributes{Sid: low, Attributes: windows.SE_GROUP_INTEGRITY}}
	if err := windows.SetTokenInformation(tok, windows.TokenIntegrityLevel, (*byte)(unsafe.Pointer(&label)), label.Size()); err != nil {
		t.Fatal(err)
	}
	if err := CheckToken(tok); !errors.Is(err, errLowIntegrity) {
		t.Fatalf("a low-integrity token = %v, want errLowIntegrity", err)
	}
}

var procCreateRestrictedToken = windows.NewLazySystemDLL("advapi32.dll").NewProc("CreateRestrictedToken")

func TestCheckTokenRestricted(t *testing.T) {
	unsandboxed(t)
	src := ownToken(t, windows.TOKEN_DUPLICATE|windows.TOKEN_QUERY|windows.TOKEN_ASSIGN_PRIMARY)
	world, err := windows.CreateWellKnownSid(windows.WinWorldSid)
	if err != nil {
		t.Fatal(err)
	}
	restrict := windows.SIDAndAttributes{Sid: world}
	var tok windows.Token
	if r, _, err := procCreateRestrictedToken.Call(uintptr(src), 0, 0, 0, 0, 0,
		1, uintptr(unsafe.Pointer(&restrict)), uintptr(unsafe.Pointer(&tok))); r == 0 {
		t.Fatalf("CreateRestrictedToken: %v", err)
	}
	defer tok.Close()
	if err := CheckToken(tok); !errors.Is(err, errRestricted) {
		t.Fatalf("a restricted token = %v, want errRestricted", err)
	}
}
