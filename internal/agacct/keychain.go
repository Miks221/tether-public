package agacct

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"
)

// security service and account. The value is a single argument of the
// command fed to `security -i` on stdin. It is never an argv element.
const (
	service = "gemini"
	account = "antigravity"
)

// Security talks to the macOS keychain through /usr/bin/security. Run, when
// set, replaces the process (tests). argv is only the security binary and
// its flags; the secret rides on stdin.
type Security struct {
	Run func(ctx context.Context, name string, args []string, stdin []byte) (stdout []byte, err error)
}

// DefaultKeychain is the macOS keychain. Every other OS, and any test
// process, gets a keychain that refuses: the suite must not open the
// login keychain.
func DefaultKeychain() Keychain {
	if runtime.GOOS != "darwin" || testing.Testing() {
		return closedKeychain{}
	}
	return Security{}
}

// keychainFor is the keychain a given GOOS would use, ignoring whether
// this process is a test. Callers use it to assert that a non-darwin
// write refuses before it quits anything.
func keychainFor(goos string) Keychain {
	if goos == "darwin" {
		return Security{}
	}
	return closedKeychain{}
}

type closedKeychain struct{}

func (closedKeychain) Get(context.Context) ([]byte, error) { return nil, ErrUnsupported }
func (closedKeychain) Set(context.Context, []byte) error   { return ErrUnsupported }

// keychainWait bounds one security call. A locked keychain or an access
// prompt nobody answers must not hold a request open.
const keychainWait = 8 * time.Second

func (s Security) run(ctx context.Context, name string, args []string, stdin []byte) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, keychainWait)
	defer cancel()
	if s.Run != nil {
		return s.Run(ctx, name, args, stdin)
	}
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = bytes.NewReader(stdin)
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Get prints the item. The password is the command's stdout, not an argument.
func (s Security) Get(ctx context.Context) ([]byte, error) {
	out, err := s.run(ctx, "/usr/bin/security", []string{
		"find-generic-password", "-s", service, "-a", account, "-w",
	}, nil)
	if err != nil {
		return nil, ErrNoLogin
	}
	return bytes.TrimRight(out, "\r\n"), nil
}

// Set adds or replaces the item. value must be one shell word (the stored
// form is base64). The process argv is only `/usr/bin/security -i`.
func (s Security) Set(ctx context.Context, value []byte) error {
	word, err := shellWord(value)
	if err != nil {
		return err
	}
	cmd := "add-generic-password -U -s " + service + " -a " + account + " -w " + word + "\n"
	if _, err := s.run(ctx, "/usr/bin/security", []string{"-i"}, []byte(cmd)); err != nil {
		return errors.New("agacct: cannot write the keychain item")
	}
	return nil
}

func shellWord(b []byte) (string, error) {
	if len(b) == 0 || bytes.IndexAny(b, " \t\r\n'\"\\$`;&|<>") >= 0 {
		return "", errors.New("agacct: the keychain value is not a single token")
	}
	return string(b), nil
}

func argvHas(args []string, secret string) bool {
	if secret == "" {
		return false
	}
	for _, a := range args {
		if strings.Contains(a, secret) {
			return true
		}
	}
	return false
}
