// Package agacct switches the Antigravity desktop sign-in that the app keeps
// in the macOS keychain (service "gemini", account "antigravity"). The value
// is `go-keyring-base64:` plus standard base64 of the JSON object. It is
// written on stdin of `security -i` and never appears in argv. Tokens never
// appear in errors or logs. A test process does not open the login keychain
// and does not quit Antigravity.
package agacct

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/fsutil"
)

const keptBackups = 5

var (
	// ErrUnsupported: this OS has no keychain writer, or the existing item is
	// not the known encoding. The item is left as it was.
	ErrUnsupported     = errors.New("agacct: keychain encoding is not supported")
	errRefreshRequired = errors.New("agacct: a refresh token is required")
	// ErrRunning: Antigravity is open and the caller did not ask to restart
	// it. The keychain is left unchanged.
	ErrRunning = errors.New("agacct: Antigravity is running")
	// ErrStillRunning: Antigravity was asked to quit and is still open.
	// The keychain is untouched.
	ErrStillRunning = errors.New("agacct: Antigravity did not quit")
	// ErrNoRestart: this OS cannot quit and reopen Antigravity.
	ErrNoRestart = errors.New("agacct: restart is not available on this OS")
	// ErrNoLogin: the keychain has no Antigravity item.
	ErrNoLogin = errors.New("agacct: no Antigravity sign-in")
)

// Account is the sign-in a codec turns into the keychain value. Raw is the
// original JSON object when the account arrived as one, so a future codec
// can use fields this struct does not name. Nothing here is logged.
type Account struct {
	Email        string
	RefreshToken string
	AccessToken  string
	ProjectID    string
	Expired      time.Time
	ExpiresIn    int
	Timestamp    int64
	Disabled     bool
	Raw          []byte
}

// Codec turns an account into the keychain value and back. Encode receives
// the previous value so fields this switch does not own stay put. The note
// is token-free (empty, or fresh-entry when there was no previous item).
type Codec interface {
	Encode(prev []byte, a Account) (blob []byte, note string, err error)
	Decode([]byte) (Account, error)
}

// UnsupportedCodec refuses every conversion. It does not look at the
// account or the bytes, and it does not call the keychain.
type UnsupportedCodec struct{}

func (UnsupportedCodec) Encode([]byte, Account) ([]byte, string, error) {
	return nil, "", ErrUnsupported
}
func (UnsupportedCodec) Decode([]byte) (Account, error) { return Account{}, ErrUnsupported }

// Keychain is the gemini/antigravity item. Get and Set transfer the opaque
// value; they do not interpret it.
type Keychain interface {
	Get(ctx context.Context) ([]byte, error)
	Set(ctx context.Context, value []byte) error
}

// Control reports whether Antigravity is open and can quit and reopen it.
type Control interface {
	Running(ctx context.Context) (bool, error)
	Prepare(ctx context.Context) error
	Quit(ctx context.Context) error
	Open(ctx context.Context) error
}

// EmailStore would record the address somewhere other than the keychain.
// The address the UI shows is id_token_email inside the keychain item, so
// the field stays nil and a switch does not write a second copy.
type EmailStore interface {
	Set(ctx context.Context, email string) error
}

// Store is one computer's Antigravity sign-in.
type Store struct {
	Codec     Codec
	Keys      Keychain
	Ctrl      Control
	Email     EmailStore
	BackupDir string
	RestartOK bool
	Now       func() time.Time
}

func (s *Store) now() time.Time {
	if s != nil && s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// Default is the store production uses. A test process gets a keychain and
// a restart hook that refuse, so the suite cannot open the login keychain
// or quit the owner's Antigravity.
func Default(backupDir string) *Store {
	s := &Store{
		Codec: keychainCodec{}, Keys: DefaultKeychain(), Ctrl: Platform(),
		BackupDir: backupDir, RestartOK: canRestart(),
	}
	if testing.Testing() {
		s.RestartOK = false
		s.Keys = closedKeychain{}
		s.Ctrl = closedControl{}
	}
	return s
}

// closedControl is the restart hook a test process uses. It never looks
// for, quits, or opens Antigravity.
type closedControl struct{}

func (closedControl) Running(context.Context) (bool, error) { return false, nil }
func (closedControl) Prepare(context.Context) error         { return ErrNoRestart }
func (closedControl) Quit(context.Context) error            { return ErrNoRestart }
func (closedControl) Open(context.Context) error            { return ErrNoRestart }

func (s *Store) codec() Codec {
	if s != nil && s.Codec != nil {
		return s.Codec
	}
	return keychainCodec{}
}

func (s *Store) ready() error {
	if s == nil {
		return ErrUnsupported
	}
	if _, ok := s.codec().(UnsupportedCodec); ok {
		return ErrUnsupported
	}
	return nil
}

// How long Peek keeps what it read, and how long it keeps a failure.
const (
	peekFresh   = 30 * time.Second
	peekRefused = 5 * time.Minute
)

var peeked struct {
	sync.Mutex
	at  time.Time
	a   Account
	err error
}

// Peek is Read for listings. Every page that opens asks for the list, so
// the macOS keychain is read at most once per peekFresh, and a read that
// failed (no item, a refused or unanswered access prompt) is not tried
// again for peekRefused. A write through this package forgets both. Stores
// with another keychain (tests) read every time.
func (s *Store) Peek(ctx context.Context) (Account, error) {
	if s == nil {
		return Account{}, ErrUnsupported
	}
	if _, real := s.Keys.(Security); !real {
		return s.Read(ctx)
	}
	peeked.Lock()
	defer peeked.Unlock()
	if !peeked.at.IsZero() {
		keep := peekFresh
		if peeked.err != nil {
			keep = peekRefused
		}
		if age := time.Since(peeked.at); age >= 0 && age < keep {
			return peeked.a, peeked.err
		}
	}
	a, err := s.Read(ctx)
	if ctx.Err() != nil {
		return a, err // the caller gave up; that says nothing about the keychain
	}
	peeked.at, peeked.a, peeked.err = time.Now(), a, err
	return a, err
}

func forgetPeek() {
	peeked.Lock()
	peeked.at, peeked.a, peeked.err = time.Time{}, Account{}, nil
	peeked.Unlock()
}

// Read returns the current sign-in. A value that is not the known encoding
// is ErrUnsupported and is not rewritten.
func (s *Store) Read(ctx context.Context) (Account, error) {
	if err := s.ready(); err != nil {
		return Account{}, err
	}
	if s.Keys == nil {
		return Account{}, ErrNoLogin
	}
	if _, ok := s.Keys.(closedKeychain); ok {
		return Account{}, ErrUnsupported
	}
	b, err := s.Keys.Get(ctx)
	if err != nil {
		return Account{}, err
	}
	return s.codec().Decode(b)
}

// Prepare reports whether a write would be refused, before the pool or the
// keychain changes. A running app without restart is ErrRunning.
func (s *Store) Prepare(ctx context.Context, restart bool) error {
	if err := s.ready(); err != nil {
		return err
	}
	running, err := s.running(ctx)
	if err != nil {
		return err
	}
	if running && !restart {
		return ErrRunning
	}
	if restart && (!s.RestartOK || s.Ctrl == nil) {
		return ErrNoRestart
	}
	if restart {
		if err := s.Ctrl.Prepare(ctx); err != nil {
			return err
		}
	}
	return nil
}

// Write encodes the account and stores it. restart quits a running
// Antigravity, writes, then opens it. Without restart, a running app is
// left untouched. The previous item's auth_method, writer_id and any field
// this switch does not replace stay. The returned note is token-free.
func (s *Store) Write(ctx context.Context, a Account, restart bool) (string, error) {
	if s == nil || s.Keys == nil {
		return "", ErrUnsupported
	}
	if _, ok := s.Keys.(closedKeychain); ok {
		return "", ErrUnsupported
	}
	if err := s.Prepare(ctx, restart); err != nil {
		return "", err
	}
	prev, err := s.Keys.Get(ctx)
	if errors.Is(err, ErrNoLogin) {
		prev, err = nil, nil
	}
	if err != nil {
		return "", errors.New("agacct: cannot read the keychain item")
	}
	blob, note, err := s.codec().Encode(prev, a)
	if err != nil {
		return "", err
	}
	running, err := s.running(ctx)
	if err != nil {
		return "", err
	}
	if restart && running {
		if err := s.Ctrl.Quit(ctx); err != nil {
			return "", err
		}
		// an app that is still closing can put its old sign-in back
		if err := s.waitGone(ctx); err != nil {
			return "", err
		}
	}
	if err := s.backup(ctx); err != nil {
		return "", err
	}
	forgetPeek()
	if err := s.Keys.Set(ctx, blob); err != nil {
		return "", errors.New("agacct: cannot write the keychain item")
	}
	if got, err := s.Keys.Get(ctx); err != nil || !bytes.Equal(bytes.TrimSpace(got), blob) {
		return "", errors.New("agacct: the keychain item was not written")
	}
	if a.Email != "" && s.Email != nil {
		if err := s.Email.Set(ctx, a.Email); err != nil {
			return "", errors.New("agacct: cannot record the account address")
		}
	}
	if restart {
		if err := s.Ctrl.Open(ctx); err != nil {
			return note, err
		}
	}
	return note, nil
}

// quitWait is how long a quit may take before the write is refused.
var quitWait = 10 * time.Second

// waitGone returns once Antigravity has exited, or ErrStillRunning when it is
// still open after quitWait. The keychain is untouched in that case.
func (s *Store) waitGone(ctx context.Context) error {
	deadline := time.Now().Add(quitWait)
	for {
		running, err := s.running(ctx)
		if err != nil {
			return err
		}
		if !running {
			return nil
		}
		if !time.Now().Before(deadline) {
			return ErrStillRunning
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func (s *Store) running(ctx context.Context) (bool, error) {
	if s.Ctrl == nil {
		return false, nil
	}
	return s.Ctrl.Running(ctx)
}

func (s *Store) backup(ctx context.Context) error {
	if s.BackupDir == "" || s.Keys == nil {
		return nil
	}
	cur, err := s.Keys.Get(ctx)
	if errors.Is(err, ErrNoLogin) {
		return nil
	}
	if err != nil {
		return errors.New("agacct: cannot read the keychain item")
	}
	if err := os.MkdirAll(s.BackupDir, 0o700); err != nil {
		return errors.New("agacct: cannot keep a backup")
	}
	name := "antigravity-" + s.now().UTC().Format("20060102-150405.000") + ".bin"
	if err := fsutil.WriteFileAtomic(filepath.Join(s.BackupDir, name), cur, 0o600); err != nil {
		return errors.New("agacct: cannot keep a backup")
	}
	prune(s.BackupDir, keptBackups)
	return nil
}

func prune(dir string, keep int) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	var names []string
	for _, e := range entries {
		n := e.Name()
		if strings.HasPrefix(n, "antigravity-") && strings.HasSuffix(n, ".bin") {
			names = append(names, n)
		}
	}
	for i := 1; i < len(names); i++ {
		for j := i; j > 0 && names[j] < names[j-1]; j-- {
			names[j], names[j-1] = names[j-1], names[j]
		}
	}
	for len(names) > keep {
		_ = os.Remove(filepath.Join(dir, names[0]))
		names = names[1:]
	}
}
