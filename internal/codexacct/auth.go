// Package codexacct reads and replaces Codex's auth.json. The file is the
// desktop app's own sign-in. Tokens stay in that file and in the account
// pool; errors and logs never carry them.
package codexacct

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/Miks221/tether-public/internal/fsutil"
)

const (
	// NoteCustomProvider is the token-free note a switch returns when Codex
	// is set up not to require an OpenAI login. The file is still replaced;
	// the owner decides what the custom provider should do afterwards.
	NoteCustomProvider = "codex-custom-provider"

	keptBackups = 5
)

var (
	// ErrBusy: a restart was asked for while Codex is generating. The file
	// is left as it was.
	ErrBusy = errors.New("codexacct: Codex is generating")
	// ErrNoRestart: this OS has no restart hook. A write without restart
	// still replaces the file.
	ErrNoRestart = errors.New("codexacct: restart is not available on this OS")
	// ErrNotPrivate: auth.json is missing, a symlink, or not a private file
	// of this user. It is not read and not replaced.
	ErrNotPrivate = errors.New("codexacct: auth.json is not a private file")
	// ErrStillRunning: Codex was asked to quit and is still open. The file
	// is left as it was.
	ErrStillRunning = errors.New("codexacct: Codex did not quit")
	// ErrNoLogin: there is no auth.json to capture.
	ErrNoLogin = errors.New("codexacct: no Codex sign-in")

	customProvider = regexp.MustCompile(`(?m)^\s*requires_openai_auth\s*=\s*false\s*(?:#.*)?$`)
)

// Control quits Codex and opens it again. Tests substitute a fake. The
// platform implementations are in control_darwin.go and control_windows.go.
type Control interface {
	// Prepare checks that a restart can be carried out, before anything is
	// killed or written.
	Prepare(ctx context.Context) error
	Quit(ctx context.Context) error
	Open(ctx context.Context) error
}

// Store is one Codex home.
type Store struct {
	Home      string // $CODEX_HOME or the directory the test points at
	BackupDir string // login-backups; empty skips the backup
	Ctrl      Control
	// RestartOK is false where this OS cannot quit and reopen Codex. A
	// write that does not ask for a restart still runs.
	RestartOK bool
	// Generating, when it reports true, makes a restart return ErrBusy
	// without touching auth.json. A nil callback means not generating.
	Generating func(context.Context) (bool, error)
	Now        func() time.Time
}

// DefaultHome is $CODEX_HOME, otherwise ~/.codex.
func DefaultHome() string {
	if h := os.Getenv("CODEX_HOME"); h != "" {
		return h
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".codex")
}

func (s *Store) now() time.Time {
	if s != nil && s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Store) authPath() string {
	return filepath.Join(s.Home, "auth.json")
}

// Current is the email Codex is signed in as, or "" when auth.json is
// absent. A private-file failure is returned and the file is not read.
func (s *Store) Current(ctx context.Context) (string, error) {
	raw, err := s.read()
	if err != nil {
		return "", err
	}
	email, _ := Identity(raw)
	return email, nil
}

// Capture reads auth.json for the pool. note is NoteCustomProvider when
// config.toml opts out of OpenAI auth, otherwise "".
func (s *Store) Capture(ctx context.Context) (raw []byte, email, note string, err error) {
	raw, err = s.read()
	if err != nil {
		return nil, "", "", err
	}
	email, _ = Identity(raw)
	return append([]byte(nil), raw...), email, s.note(), nil
}

// Write replaces auth.json with raw (a Codex auth.json object). restart
// quits Codex, writes, then opens it. A generating Codex refuses the
// restart and leaves the file unchanged.
func (s *Store) Write(ctx context.Context, raw []byte, restart bool) (string, error) {
	if s == nil || s.Home == "" {
		return "", ErrNotPrivate
	}
	if len(raw) > 64<<10 {
		return "", errors.New("codexacct: auth.json is too large")
	}
	if !json.Valid(raw) || len(raw) == 0 || raw[0] != '{' {
		return "", errors.New("codexacct: auth.json must be a JSON object")
	}
	if restart {
		if !s.RestartOK || s.Ctrl == nil {
			return "", ErrNoRestart
		}
		if s.Generating != nil {
			busy, err := s.Generating(ctx)
			if err != nil {
				return "", err
			}
			if busy {
				return "", ErrBusy
			}
		}
		if err := s.Ctrl.Prepare(ctx); err != nil {
			return "", err
		}
	}
	if fi, err := os.Lstat(s.Home); err != nil {
		if !os.IsNotExist(err) || os.MkdirAll(s.Home, 0o700) != nil {
			return "", errors.New("codexacct: cannot write auth.json")
		}
	} else if !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
		return "", ErrNotPrivate
	}
	if _, _, err := s.backup(); err != nil {
		return "", err
	}
	if restart {
		// quit before the write, so a running Codex cannot put the old file back
		if err := s.Ctrl.Quit(ctx); err != nil {
			return "", err
		}
		if err := s.waitGone(ctx); err != nil {
			return "", err
		}
	}
	if err := fsutil.WriteFileAtomic(s.authPath(), raw, 0o600); err != nil {
		return "", errors.New("codexacct: cannot write auth.json")
	}
	if restart {
		if err := s.Ctrl.Open(ctx); err != nil {
			return s.note(), err
		}
	}
	return s.note(), nil
}

// runner is a Control that can tell whether Codex is still open.
type runner interface {
	Running(ctx context.Context) (bool, error)
}

// quitWait is how long a quit may take before the write is refused.
var quitWait = 10 * time.Second

// waitGone returns once Codex has exited, or ErrStillRunning when it is
// still open after quitWait: a Codex that is still closing can put the old
// file back. A Control that cannot tell is not waited for.
func (s *Store) waitGone(ctx context.Context) error {
	r, ok := s.Ctrl.(runner)
	if !ok {
		return nil
	}
	deadline := time.Now().Add(quitWait)
	for {
		running, err := r.Running(ctx)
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

// backup copies the current auth.json aside (0600, five kept) and reports
// whether there was one. A missing file is not an error.
func (s *Store) backup() ([]byte, bool, error) {
	raw, err := s.read()
	if errors.Is(err, ErrNoLogin) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if s.BackupDir == "" {
		return raw, true, nil
	}
	if err := os.MkdirAll(s.BackupDir, 0o700); err != nil {
		return nil, true, errors.New("codexacct: cannot keep a backup")
	}
	name := "codex-" + s.now().UTC().Format("20060102-150405.000") + ".json"
	if err := fsutil.WriteFileAtomic(filepath.Join(s.BackupDir, name), raw, 0o600); err != nil {
		return nil, true, errors.New("codexacct: cannot keep a backup")
	}
	prune(s.BackupDir, "codex-", ".json", keptBackups)
	return raw, true, nil
}

func (s *Store) read() ([]byte, error) {
	if s == nil || s.Home == "" {
		return nil, ErrNotPrivate
	}
	path := s.authPath()
	fi, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrNoLogin
		}
		return nil, ErrNotPrivate
	}
	if err := privateFile(fi); err != nil {
		return nil, err
	}
	if fi.Size() > 64<<10 {
		return nil, errors.New("codexacct: auth.json is too large")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, ErrNotPrivate
	}
	return b, nil
}

func (s *Store) note() string {
	if s == nil || s.Home == "" {
		return ""
	}
	b, err := os.ReadFile(filepath.Join(s.Home, "config.toml"))
	if err != nil || len(b) > 1<<20 {
		return ""
	}
	if customProvider.Match(b) {
		return NoteCustomProvider
	}
	return ""
}

func prune(dir, prefix, ext string, keep int) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	var names []string
	for _, e := range entries {
		n := e.Name()
		if strings.HasPrefix(n, prefix) && strings.HasSuffix(n, ext) {
			names = append(names, n)
		}
	}
	sortStrings(names)
	for len(names) > keep {
		_ = os.Remove(filepath.Join(dir, names[0]))
		names = names[1:]
	}
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

// Identity returns the address to show and the stable pool identity for an
// auth.json. The identity is the email, otherwise the account id, otherwise
// a short hash of the refresh token. The refresh token itself is never returned.
func Identity(raw []byte) (email, ident string) {
	var f struct {
		Tokens struct {
			IDToken      string `json:"id_token"`
			RefreshToken string `json:"refresh_token"`
			AccountID    string `json:"account_id"`
		} `json:"tokens"`
	}
	if json.Unmarshal(raw, &f) != nil {
		return "", ""
	}
	email = emailClaim(f.Tokens.IDToken)
	ident = email
	if ident == "" {
		ident = strings.TrimSpace(f.Tokens.AccountID)
	}
	show := email
	if show == "" {
		show = strings.TrimSpace(f.Tokens.AccountID)
	}
	if ident == "" && f.Tokens.RefreshToken != "" {
		ident = "h:" + shortHash(f.Tokens.RefreshToken)
	}
	if ident == "" {
		var k struct {
			Key string `json:"OPENAI_API_KEY"`
		}
		if json.Unmarshal(raw, &k) == nil && strings.TrimSpace(k.Key) != "" {
			ident = "h:" + shortHash(k.Key)
		}
	}
	return show, ident
}

func emailClaim(jwt string) string {
	p := strings.Split(jwt, ".")
	if len(p) < 2 {
		return ""
	}
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(p[1], "="))
	if err != nil {
		return ""
	}
	var v struct {
		Email string `json:"email"`
	}
	if json.Unmarshal(b, &v) != nil {
		return ""
	}
	email := strings.TrimSpace(v.Email)
	if !strings.Contains(email, "@") || strings.ContainsAny(email, " \t\r\n") {
		return ""
	}
	return email
}

func shortHash(s string) string {
	// a local identity only; not a password hash
	var h [32]byte
	sum := sha256sum(s)
	copy(h[:], sum)
	const hexd = "0123456789abcdef"
	out := make([]byte, 16)
	for i := 0; i < 8; i++ {
		out[i*2] = hexd[h[i]>>4]
		out[i*2+1] = hexd[h[i]&0x0f]
	}
	return string(out)
}
