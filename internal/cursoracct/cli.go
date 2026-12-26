package cursoracct

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/Miks221/tether-public/internal/fsutil"
)

// CLI is the Cursor CLI's (agent) credential store on this computer: a JSON
// file, or on macOS the login keychain unless AGENT_CLI_CREDENTIAL_STORE=file.
type CLI struct {
	AuthPath   string // auth.json; "" with Keychain set
	Keychain   bool   // macOS keychain items cursor-access-token / cursor-refresh-token
	ConfigPath string // ~/.cursor/cli-config.json (authInfo is kept in step)
	security   func(ctx context.Context, stdin string, args ...string) ([]byte, error)
}

// DefaultCLI resolves the store the installed CLI reads.
func DefaultCLI() *CLI {
	home, _ := os.UserHomeDir()
	c := &CLI{ConfigPath: filepath.Join(home, ".cursor", "cli-config.json")}
	switch runtime.GOOS {
	case "windows":
		base := os.Getenv("APPDATA")
		if base == "" {
			base = filepath.Join(home, "AppData", "Roaming")
		}
		c.AuthPath = filepath.Join(base, "Cursor", "auth.json")
	case "darwin":
		if os.Getenv("AGENT_CLI_CREDENTIAL_STORE") == "file" {
			c.AuthPath = filepath.Join(home, ".cursor", "auth.json")
		} else {
			c.Keychain = true
		}
	default:
		base := os.Getenv("XDG_CONFIG_HOME")
		if base == "" {
			base = filepath.Join(home, ".config")
		}
		c.AuthPath = filepath.Join(base, "cursor", "auth.json")
	}
	return c
}

const (
	kcAccess  = "cursor-access-token"
	kcRefresh = "cursor-refresh-token"
	kcAccount = "cursor-user"
)

func (c *CLI) run(ctx context.Context, stdin string, args ...string) ([]byte, error) {
	if c.security != nil {
		return c.security(ctx, stdin, args...)
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/usr/bin/security", args...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var out bytes.Buffer
	cmd.Stdout = &out
	err := cmd.Run()
	return out.Bytes(), err
}

// Current is the subject the CLI is signed in as ("" when signed out or
// unreadable).
func (c *CLI) Current(ctx context.Context) string {
	if c.Keychain {
		b, err := c.run(ctx, "", "find-generic-password", "-s", kcAccess, "-a", kcAccount, "-w")
		if err != nil {
			return ""
		}
		cl, _ := parseJWT(strings.TrimSpace(string(b)))
		return cl.Sub
	}
	b, err := os.ReadFile(c.AuthPath)
	if err != nil {
		return ""
	}
	var v struct {
		AccessToken string `json:"accessToken"`
	}
	if json.Unmarshal(b, &v) != nil {
		return ""
	}
	cl, _ := parseJWT(v.AccessToken)
	return cl.Sub
}

// ErrNoCLILogin: the Cursor CLI is not signed in, or its store cannot be read.
var ErrNoCLILogin = errors.New("cursoracct: the Cursor CLI is not signed in (or its sign-in cannot be read)")

// Read is the CLI's current sign-in.
func (c *CLI) Read(ctx context.Context) (Session, error) {
	var s Session
	if c.Keychain {
		a, err := c.run(ctx, "", "find-generic-password", "-s", kcAccess, "-a", kcAccount, "-w")
		if err != nil {
			return Session{}, ErrNoCLILogin
		}
		r, err := c.run(ctx, "", "find-generic-password", "-s", kcRefresh, "-a", kcAccount, "-w")
		if err != nil {
			return Session{}, ErrNoCLILogin
		}
		s = Session{AccessToken: strings.TrimSpace(string(a)), RefreshToken: strings.TrimSpace(string(r))}
	} else {
		b, err := os.ReadFile(c.AuthPath)
		if err != nil || json.Unmarshal(b, &s) != nil {
			return Session{}, ErrNoCLILogin
		}
		s = Session{AccessToken: s.AccessToken, RefreshToken: s.RefreshToken}
	}
	if s.AccessToken == "" {
		return Session{}, ErrNoCLILogin
	}
	if s.RefreshToken == "" {
		s.RefreshToken = s.AccessToken
	}
	if err := s.Check(); err != nil {
		return Session{}, err
	}
	return s, nil
}

// Write signs the CLI in as s. Running agent processes keep the sign-in they
// started with until restarted (agent --resume <chat> picks the chat up).
func (c *CLI) Write(ctx context.Context, s Session) error {
	if err := s.Check(); err != nil {
		return err
	}
	if c.Keychain {
		if err := c.writeKeychain(ctx, s); err != nil {
			return err
		}
	} else if err := c.writeFile(s); err != nil {
		return err
	}
	if c.Current(ctx) != s.Subject() {
		return errors.New("cursoracct: the CLI store does not read back the new sign-in")
	}
	c.writeConfig(s)
	return nil
}

func (c *CLI) writeFile(s Session) error {
	fields := map[string]json.RawMessage{}
	if b, err := os.ReadFile(c.AuthPath); err == nil {
		if json.Unmarshal(b, &fields) != nil || fields == nil {
			return errors.New("cursoracct: the CLI's auth.json is not JSON; left alone")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return errors.New("cursoracct: cannot read the CLI's auth.json")
	}
	fields["accessToken"], _ = json.Marshal(s.AccessToken)
	fields["refreshToken"], _ = json.Marshal(s.RefreshToken)
	b, err := json.MarshalIndent(fields, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(c.AuthPath), 0o700); err != nil {
		return errors.New("cursoracct: cannot create the CLI's config folder")
	}
	if err := fsutil.WriteFileAtomic(c.AuthPath, b, 0o600); err != nil {
		return errors.New("cursoracct: writing the CLI's auth.json failed")
	}
	return nil
}

// writeKeychain updates both items through security's own command reader,
// so the tokens are never in a process's arguments.
func (c *CLI) writeKeychain(ctx context.Context, s Session) error {
	var in strings.Builder
	for _, it := range [][2]string{{kcAccess, s.AccessToken}, {kcRefresh, s.RefreshToken}} {
		in.WriteString("add-generic-password -U -s " + it[0] + " -a " + kcAccount + " -w " + it[1] + "\n")
	}
	if _, err := c.run(ctx, in.String(), "-i"); err != nil {
		return errors.New("cursoracct: the keychain refused the CLI's sign-in (allow security in the keychain prompt)")
	}
	return nil
}

// writeConfig keeps cli-config.json's authInfo (what `agent status` shows) in
// step, best-effort, only when the file exists.
func (c *CLI) writeConfig(s Session) {
	b, err := os.ReadFile(c.ConfigPath)
	if err != nil {
		return
	}
	var cfg map[string]json.RawMessage
	if json.Unmarshal(b, &cfg) != nil || cfg == nil {
		return
	}
	info := map[string]json.RawMessage{}
	if raw, ok := cfg["authInfo"]; ok && json.Unmarshal(raw, &info) != nil {
		return
	}
	if info == nil {
		info = map[string]json.RawMessage{}
	}
	info["authId"], _ = json.Marshal(s.Subject())
	if s.Email != "" {
		info["email"], _ = json.Marshal(s.Email)
	} else {
		delete(info, "email")
	}
	cfg["authInfo"], _ = json.Marshal(info)
	out, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return
	}
	_ = fsutil.WriteFileAtomic(c.ConfigPath, out, 0o600)
}
