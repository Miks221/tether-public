// Package accounts is the account pool at work on one computer: adding
// Cursor, Kiro, Antigravity and Codex sign-ins to the shared pool (web login,
// capture of this computer's sign-in, a paste, or a plugin payload) and
// switching this computer's apps to a pool entry. Every result is token-free.
package accounts

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"testing"

	"github.com/Miks221/tether-public/internal/acctlock"
	"github.com/Miks221/tether-public/internal/acctpool"
	"github.com/Miks221/tether-public/internal/agacct"
	"github.com/Miks221/tether-public/internal/codexacct"
	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/cursor/launch"
	"github.com/Miks221/tether-public/internal/cursoracct"
	"github.com/Miks221/tether-public/internal/cursorhold"
	"github.com/Miks221/tether-public/internal/identity"
	"github.com/Miks221/tether-public/internal/kiroacct"
	"github.com/Miks221/tether-public/internal/mail"
)

// Cursor switch targets.
const (
	TargetDesktop = "desktop"
	TargetCLI     = "cli"
)

// Service runs the pool on this computer.
type Service struct {
	Pool     *acctpool.Store
	Kiro     *kiroacct.Stores
	Desktop  *cursoracct.Desktop
	CLI      *cursoracct.CLI
	Web      *cursoracct.Client
	Ag       *agacct.Store
	Codex    *codexacct.Store
	Now      func() time.Time
	HoldPath string // cursor-hold.json; empty skips the file check
	LockPath string // account-switch.lock, shared with the node
}

// New wires the pool (shared through the configured mailbox with this
// computer's watch token; this computer only without one) and the stores.
func New(cfg config.Node) *Service {
	store := PoolStore(cfg)
	dbPath := cfg.Cursor.StateDB
	if dbPath == "" {
		dbPath = db.DefaultPath()
	}
	l := launch.New(launch.Options{Executable: cfg.Cursor.Executable, Workspaces: cfg.Cursor.Workspaces, DebugPort: cfg.Cursor.DebugPort})
	backup := ""
	if cfg.Paths.State != "" {
		backup = filepath.Join(cfg.Paths.State, "login-backups")
	}
	home := cfg.Codex.Home
	if home == "" {
		if testing.Testing() {
			base := cfg.Paths.State
			if base == "" {
				base = os.TempDir()
			}
			home = filepath.Join(base, "codex-acct")
		} else {
			home = codexacct.DefaultHome()
		}
	}
	codex := &codexacct.Store{Home: home, BackupDir: backup, RestartOK: true, Ctrl: codexacct.Platform()}
	if testing.Testing() {
		// a test must not quit the owner's Codex or read a home it did not name
		codex.RestartOK = false
		codex.Ctrl = codexNoRestart{}
	}
	s := &Service{
		Pool:     store,
		Kiro:     kiroacct.DefaultStores(cfg),
		Desktop:  cursorDesktop(dbPath, cursoracct.NewLauncher(l), cfg.Cursor.Version, l.Version),
		CLI:      cursoracct.DefaultCLI(),
		Web:      cursoracct.NewClient(),
		Ag:       agacct.Default(backup),
		Codex:    codex,
		HoldPath: holdPath(cfg),
		LockPath: acctlock.Path(cfg.Paths.State),
	}
	if testing.Testing() {
		// listings must not open the owner's keychain, CLI auth or Kiro cache
		base := cfg.Paths.State
		if base == "" {
			base = os.TempDir()
		}
		s.CLI = &cursoracct.CLI{
			AuthPath:   filepath.Join(base, "no-cursor-cli", "auth.json"),
			ConfigPath: filepath.Join(base, "no-cursor-cli", "cli-config.json"),
		}
		if s.Kiro != nil {
			s.Kiro.IDECacheDir = filepath.Join(base, "no-aws", "sso", "cache")
			s.Kiro.CLIPath = filepath.Join(base, "no-kiro-cli", "data.sqlite3")
			s.Kiro.IDEProfile = filepath.Join(base, "no-kiro-profile.json")
			s.Kiro.CrewDataHome = filepath.Join(base, "no-crew")
		}
	}
	return s
}

// PoolStore is this computer's view of the pool: shared through the
// configured mailbox with its watch token, this computer only without one.
func PoolStore(cfg config.Node) *acctpool.Store {
	store := &acctpool.Store{
		KeyPath:   filepath.Join(cfg.Paths.Config, "account-pool.key"),
		LocalPath: filepath.Join(cfg.Paths.Config, "account-pool.json"),
		Machine:   acctpool.Machine(),
		Keep:      trustedKeep(cfg),
	}
	if cfg.Mail.Enabled() {
		if raw, err := os.ReadFile(cfg.MailWatchTokenPath()); err == nil {
			if t := strings.TrimSpace(string(raw)); mail.ValidKey(mail.WatchPrefix, t) {
				store.Cloud = &acctpool.MailboxCloud{URL: cfg.Mail.MailBase(), Token: t, Client: &http.Client{Timeout: 30 * time.Second}}
			}
		}
	}
	return store
}

// trustedKeep names the computers this one trusts, whose roster records a
// merge over the limits keeps before newer ones of others; without an
// identity it keeps by age alone.
func trustedKeep(cfg config.Node) func(acctpool.Doc) map[string]bool {
	return func(d acctpool.Doc) map[string]bool {
		id, err := identity.Load(cfg.IdentityPath())
		if err != nil {
			// no view of its own: the pool's computers before anyone else
			keep := map[string]bool{}
			for _, c := range d.Computers {
				keep[c.ID] = true
			}
			return keep
		}
		tf, err := acctpool.LoadTrust(filepath.Join(cfg.Paths.Config, acctpool.TrustFileName))
		if err != nil {
			tf = acctpool.TrustFile{}
		}
		t, _ := d.TrustedBy(id.ID(), tf.IDs())
		return t
	}
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func holdPath(cfg config.Node) string {
	if cfg.Paths.State == "" {
		return ""
	}
	return cfg.CursorHoldPath()
}

// HoldError is a maintenance hold that still lasts. The desktop is not written.
type HoldError struct {
	Reason string
	Until  time.Time
}

func (e *HoldError) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("unavailable: Cursor is held for maintenance (%s) until %s", e.Reason, e.Until.Local().Format("15:04:05"))
}

// HoldRefusal reads the hold file. A missing file is no hold. An unreadable
// file is refused, so a broken hold does not let a write through.
func HoldRefusal(path string, now time.Time) error {
	if path == "" {
		return nil
	}
	h, ok, err := cursorhold.Read(path)
	if err != nil {
		return fmt.Errorf("unavailable: cursor hold file unreadable")
	}
	if !ok || !h.Active(now) {
		return nil
	}
	return &HoldError{Reason: h.Reason, Until: h.Until}
}

// ErrBusy: another process holds the account lock. The approved session can
// stay in the pool; this process does not restart Cursor.
var ErrBusy = errors.New("busy")

// View is the pool as one computer sees it.
type View struct {
	Entries []acctpool.Summary `json:"entries"`
	Active  Active             `json:"active"`
	Sync    acctpool.SyncState `json:"sync"`
	Apps    map[string]AppView `json:"apps,omitempty"`
	Pool    bool               `json:"pool,omitempty"`

	// here is what this computer's app is signed in as when that sign-in is
	// not a pool entry, so the listing does not call it signed out.
	here map[string]*AppRow
}

// Active names the pool entries this computer's apps are signed in as.
type Active struct {
	CursorDesktop string `json:"cursor_desktop,omitempty"`
	CursorCLI     string `json:"cursor_cli,omitempty"`
	Kiro          string `json:"kiro,omitempty"` // the last switch's entry
	Antigravity   string `json:"antigravity,omitempty"`
	Codex         string `json:"codex,omitempty"`
}

// List returns the pool without credentials and what this computer uses.
func (s *Service) List(ctx context.Context, app string) (View, error) {
	if app != "" && !KnownApp(app) {
		return View{}, ErrBadApp
	}
	doc, st, err := s.Pool.Load(ctx)
	if err != nil {
		return View{}, err
	}
	v := View{Entries: []acctpool.Summary{}, Sync: st}
	for _, e := range doc.Live(app) {
		v.Entries = append(v.Entries, e.Summarize())
	}
	v.here = map[string]*AppRow{}
	sub, email := s.Desktop.Who(ctx)
	email = emailOrEmpty(email)
	if sub != "" {
		id := acctpool.EntryID(acctpool.AppCursor, sub)
		v.Active.CursorDesktop = liveID(doc, id)
		v.here[acctpool.AppCursor] = &AppRow{ID: id, Email: email, Health: "unknown"}
	} else if email != "" {
		v.here[acctpool.AppCursor] = &AppRow{Email: email, Health: "unknown"}
	}
	if !s.CLI.Keychain { // reading the keychain may prompt; not for a listing
		if sub := s.CLI.Current(ctx); sub != "" {
			v.Active.CursorCLI = liveID(doc, acctpool.EntryID(acctpool.AppCursor, sub))
		}
	}
	if s.Kiro != nil {
		st := s.Kiro.Status(ctx)
		if last := st.LastSwitch; last != nil && last.Email != "" {
			v.Active.Kiro = liveID(doc, acctpool.EntryID(acctpool.AppKiro, last.Email))
		}
		if st.IDE.Present {
			// Kiro's own files do not name the account
			v.here[acctpool.AppKiro] = &AppRow{Health: "unknown"}
		}
	}
	v.Pool = true
	s.fillApps(ctx, doc, app, &v)
	return v, nil
}

func liveID(doc acctpool.Doc, id string) string {
	for _, e := range doc.Live("") {
		if e.ID == id {
			return id
		}
	}
	return ""
}

// Added is the outcome of adding sign-ins.
type Added struct {
	Entries []acctpool.Summary `json:"entries"`
	Sync    acctpool.SyncState `json:"sync"`
}

func (s *Service) put(ctx context.Context, entries []acctpool.Entry) (Added, error) {
	now := s.now()
	doc, st, err := s.Pool.Update(ctx, func(d *acctpool.Doc) (bool, error) {
		for _, e := range entries {
			e.AddedBy = s.Pool.Machine
			d.Put(e, now)
		}
		return len(entries) > 0, nil
	})
	if err != nil {
		return Added{}, err
	}
	out := Added{Entries: []acctpool.Summary{}, Sync: st}
	for _, e := range entries {
		if got, err := doc.Find("", e.ID); err == nil {
			out.Entries = append(out.Entries, got.Summarize())
		}
	}
	return out, nil
}

// cursorEntry checks a session with Cursor and makes its pool entry. A
// session Cursor rejects is not added.
func (s *Service) cursorEntry(ctx context.Context, sess cursoracct.Session, source, note string) (acctpool.Entry, error) {
	if err := sess.Check(); err != nil {
		return acctpool.Entry{}, asCursorReason(err)
	}
	h := s.Web.Check(ctx, sess)
	switch h.Status {
	case "rejected", "expired":
		return acctpool.Entry{}, fmt.Errorf("accounts: Cursor %s this sign-in; not added", map[string]string{"rejected": "rejects", "expired": "has expired"}[h.Status])
	}
	if sess.Email == "" {
		sess.Email = h.Email
	}
	if sess.Membership == "" {
		sess.Membership = h.Membership
	}
	var expires *time.Time
	if exp := sess.Expires(); !exp.IsZero() {
		expires = &exp
	}
	return acctpool.Entry{
		ID: acctpool.EntryID(acctpool.AppCursor, sess.Subject()), App: acctpool.AppCursor,
		Email: sess.Email, Kind: "session", Source: source, Note: note, Expires: expires,
		Health: &acctpool.Health{CheckedAt: s.now().UTC(), Status: h.Status, Plan: sess.Membership},
		Secret: sess.Secret(),
	}, nil
}

// AddCursor puts a Cursor session into the pool.
func (s *Service) AddCursor(ctx context.Context, sess cursoracct.Session, source, note string) (Added, error) {
	e, err := s.cursorEntry(ctx, sess, source, note)
	if err != nil {
		return Added{}, err
	}
	return s.put(ctx, []acctpool.Entry{e})
}

// CursorWebLogin opens Cursor's login page (open shows it to the owner) and
// adds the session the browser approves.
func (s *Service) CursorWebLogin(ctx context.Context, open func(url string) error, limit time.Duration, note string) (Added, error) {
	p, err := s.Web.Begin()
	if err != nil {
		return Added{}, err
	}
	if err := open(p.URL); err != nil {
		return Added{}, err
	}
	sess, err := s.Web.Wait(ctx, p, limit)
	if err != nil {
		return Added{}, err
	}
	return s.AddCursor(ctx, sess, acctpool.SourceWebLogin, note)
}

// ErrExpectMismatch: the approved account's email is not the one asked for.
// The desktop is left as it was.
var ErrExpectMismatch = errors.New("expect-mismatch")

// LoginOptions is what an approved web login signs in.
type LoginOptions struct {
	Targets []string `json:"targets,omitempty"` // desktop, cli (default desktop)
	Restart bool     `json:"restart,omitempty"`
	Note    string   `json:"note,omitempty"`
	Expect  string   `json:"expect,omitempty"` // email the approved account must have; empty skips the check
}

// CheckCursorTargets refuses a target a Cursor sign-in has no store for.
func CheckCursorTargets(targets []string) error {
	if len(targets) > 2 {
		return ErrBadTarget
	}
	for _, t := range targets {
		if t != TargetDesktop && t != TargetCLI {
			return ErrBadTarget
		}
	}
	return nil
}

// CursorLogin waits for the browser to approve p, keeps the new session in
// the pool and signs this computer in with it. The session is one of its
// own: the sign-in it replaces is not signed out anywhere else.
func (s *Service) CursorLogin(ctx context.Context, p cursoracct.Pending, limit time.Duration, o LoginOptions) (Switched, error) {
	if err := CheckCursorTargets(o.Targets); err != nil {
		return Switched{}, err
	}
	sess, err := s.Web.Wait(ctx, p, limit)
	if err != nil {
		return Switched{}, err
	}
	return s.SignInCursor(ctx, sess, o)
}

// SignInCursor keeps a web-login session in the pool and switches to it.
func (s *Service) SignInCursor(ctx context.Context, sess cursoracct.Session, o LoginOptions) (Switched, error) {
	added, err := s.AddCursor(ctx, sess, acctpool.SourceWebLogin, o.Note)
	if err != nil {
		return Switched{}, err
	}
	if len(added.Entries) == 0 {
		return Switched{}, errors.New("accounts: the sign-in was not kept")
	}
	if o.Expect != "" && added.Entries[0].Email != o.Expect {
		return Switched{}, ErrExpectMismatch
	}
	// The write decides from Switch's own Find. A desktop target always asks
	// for a restart: a stopped Cursor is written cold, a running one is
	// restarted, and the token deeplink is not opened. The hold is a gate on
	// this call only.
	var gate func(bool) error
	if loginHasDesktop(o.Targets) {
		o.Restart = true
		if s.Desktop != nil {
			gate = func(bool) error { return HoldRefusal(s.HoldPath, s.now()) }
		}
	}
	return s.Switch(ctx, SwitchOptions{App: acctpool.AppCursor, Key: added.Entries[0].ID, Targets: o.Targets, Restart: o.Restart, Gate: gate})
}

// LoginWillRestart is account.login's choice at the moment it writes.
// A running desktop is restarted. A stopped one is written cold. The
// deeplink is not used. A login that does not touch the desktop is not a restart.
func LoginWillRestart(l cursoracct.Launcher, targets []string) (bool, error) {
	if !loginHasDesktop(targets) {
		return false, nil
	}
	if l == nil {
		return false, nil
	}
	return l.Find()
}

func loginLauncher(s *Service) cursoracct.Launcher {
	if s == nil || s.Desktop == nil {
		return nil
	}
	return s.Desktop.Launcher
}

func loginHasDesktop(targets []string) bool {
	if len(targets) == 0 {
		return true
	}
	for _, t := range targets {
		if t == TargetDesktop {
			return true
		}
	}
	return false
}

type kiroIdentity struct {
	Email        string `json:"email"`
	RefreshToken string `json:"refreshToken"`
}

// kiroEntry makes a Kiro pool entry; id fixes it to an existing entry (a
// refresh may rotate the refresh token the id would otherwise come from).
func kiroEntry(x kiroacct.Export, source, note, id string) acctpool.Entry {
	var k kiroIdentity
	_ = json.Unmarshal(x.Raw, &k)
	if id == "" {
		ident := k.Email
		if ident == "" {
			ident = "rt:" + k.RefreshToken
		}
		id = acctpool.EntryID(acctpool.AppKiro, ident)
	}
	return acctpool.Entry{ID: id, App: acctpool.AppKiro, Email: k.Email, Kind: x.Summary.Kind, Provider: x.Summary.Provider,
		Source: source, Note: note, Secret: json.RawMessage(x.Raw)}
}

// AddKiro puts every Kiro account found in text into the pool.
func (s *Service) AddKiro(ctx context.Context, text, source, note string) (Added, error) {
	xs := kiroacct.Exports(text)
	if len(xs) == 0 {
		return Added{}, kiroacct.ErrNoAccount
	}
	var es []acctpool.Entry
	for _, x := range xs {
		es = append(es, kiroEntry(x, source, note, ""))
	}
	return s.put(ctx, es)
}

// Capture copies this computer's current sign-in of app into the pool: the
// "copy my login to the other computer" path, no web login needed.
// CaptureCursorCLI adds the Cursor CLI's current sign-in, so a desktop can
// switch to it.
func (s *Service) CaptureCursorCLI(ctx context.Context, note string) (Added, error) {
	if s.CLI == nil {
		return Added{}, cursoracct.ErrNoCLILogin
	}
	sess, err := s.CLI.Read(ctx)
	if err != nil {
		return Added{}, err
	}
	return s.AddCursor(ctx, sess, acctpool.SourceCapture, note)
}

func (s *Service) Capture(ctx context.Context, app, note string) (Added, error) {
	switch app {
	case acctpool.AppCursor:
		sess, err := s.Desktop.Read(ctx)
		if err != nil {
			return Added{}, asCursorReason(err)
		}
		return s.AddCursor(ctx, sess, acctpool.SourceCapture, note)
	case acctpool.AppKiro:
		x, err := s.Kiro.CaptureIDE(ctx)
		if err != nil {
			return Added{}, err
		}
		return s.put(ctx, []acctpool.Entry{kiroEntry(x, acctpool.SourceCapture, note, "")})
	case acctpool.AppAntigravity:
		if s.Ag == nil {
			return Added{}, agacct.ErrUnsupported
		}
		a, err := s.Ag.Read(ctx)
		if err != nil {
			return Added{}, err
		}
		return s.put(ctx, []acctpool.Entry{agEntry(a, antigravitySecret(a), acctpool.SourceCapture, note)})
	case acctpool.AppCodex:
		if s.Codex == nil {
			return Added{}, codexacct.ErrNotPrivate
		}
		raw, _, _, err := s.Codex.Capture(ctx)
		if err != nil {
			return Added{}, err
		}
		e, err := codexEntry(raw, acctpool.SourceCapture, note)
		if err != nil {
			return Added{}, err
		}
		return s.put(ctx, []acctpool.Entry{e})
	}
	return Added{}, ErrBadApp
}

// ErrBadApp: the app is cursor, kiro, antigravity or codex.
var ErrBadApp = errors.New("accounts: the app is cursor, kiro, antigravity or codex")

// Reason words for a Cursor sign-in this computer will not take.
var (
	ErrEncrypted    = errors.New("encrypted")
	ErrDeviceBound  = errors.New("device-bound")
	ErrNeedsRestart = errors.New("needs-restart")
)

func cursorDesktop(dbPath string, l cursoracct.Launcher, version string, installed func() string) *cursoracct.Desktop {
	return &cursoracct.Desktop{DBPath: dbPath, Launcher: l, Version: version, Installed: installed}
}

func asCursorReason(err error) error {
	switch {
	case errors.Is(err, cursoracct.ErrEncrypted):
		return ErrEncrypted
	case errors.Is(err, cursoracct.ErrDeviceBound):
		return ErrDeviceBound
	case errors.Is(err, cursoracct.ErrNeedsRestart):
		return ErrNeedsRestart
	default:
		return err
	}
}

// ErrBadTarget: a Cursor target is desktop or cli.
var ErrBadTarget = errors.New("accounts: a Cursor target is desktop or cli")

// SwitchOptions is one switch request.
type SwitchOptions struct {
	App     string   `json:"app,omitempty"`     // narrows the lookup
	Key     string   `json:"key"`               // id, id prefix or email
	Targets []string `json:"targets,omitempty"` // cursor: desktop, cli (default desktop); kiro: ide, cli, crew (default all)
	Restart bool     `json:"restart,omitempty"` // cursor: close a running desktop and write instead of the deeplink
	// Gate runs inside this call's desktop Switch, after Find and before a
	// write. It is not part of the JSON request. account.switch leaves it nil.
	Gate func(running bool) error `json:"-"`
}

// TargetResult is one store's outcome.
type TargetResult struct {
	Target string `json:"target"`
	Action string `json:"action"` // written | skipped | error
	Method string `json:"method,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// Switched is a switch's outcome.
type Switched struct {
	Entry   acctpool.Summary   `json:"entry"`
	Targets []TargetResult     `json:"targets"`
	Notes   []string           `json:"notes,omitempty"`
	Sync    acctpool.SyncState `json:"sync"`
}

// Switch signs this computer's apps in as a pool entry.
func (s *Service) Switch(ctx context.Context, o SwitchOptions) (Switched, error) {
	doc, st, err := s.Pool.Load(ctx)
	if err != nil {
		return Switched{}, err
	}
	e, err := doc.Find(o.App, o.Key)
	if err != nil {
		return Switched{}, err
	}
	out := Switched{Entry: e.Summarize(), Sync: st}
	switch e.App {
	case acctpool.AppCursor:
		return s.switchCursor(ctx, e, o, out)
	case acctpool.AppKiro:
		return s.switchKiro(ctx, e, o, out)
	case acctpool.AppAntigravity:
		return s.switchAntigravity(ctx, e, o, out)
	case acctpool.AppCodex:
		return s.switchCodex(ctx, e, o, out)
	}
	return out, ErrBadApp
}

func (s *Service) switchAntigravity(ctx context.Context, e acctpool.Entry, o SwitchOptions, out Switched) (Switched, error) {
	a, err := agAccount(e.Secret)
	if err != nil {
		return out, ErrUnrecognized
	}
	if s.Ag == nil {
		return out, agacct.ErrUnsupported
	}
	note, err := s.Ag.Write(ctx, a, o.Restart)
	if err != nil {
		return out, err
	}
	out.Targets = []TargetResult{{Target: "login", Action: "written"}}
	if note != "" {
		out.Notes = append(out.Notes, note)
	}
	return out, nil
}

func (s *Service) switchCodex(ctx context.Context, e acctpool.Entry, o SwitchOptions, out Switched) (Switched, error) {
	if s.Codex == nil {
		return out, codexacct.ErrNotPrivate
	}
	note, err := s.Codex.Write(ctx, e.Secret, o.Restart)
	if err != nil {
		return out, err
	}
	out.Targets = []TargetResult{{Target: "login", Action: "written"}}
	if note != "" {
		out.Notes = append(out.Notes, note)
	}
	return out, nil
}

func (s *Service) switchCursor(ctx context.Context, e acctpool.Entry, o SwitchOptions, out Switched) (Switched, error) {
	sess, err := cursoracct.FromSecret(e.Secret)
	if err != nil {
		return out, err
	}
	if exp := sess.Expires(); !exp.IsZero() && !exp.After(s.now()) {
		return out, errors.New("accounts: this sign-in has expired; add the account again")
	}
	targets := o.Targets
	if len(targets) == 0 {
		targets = []string{TargetDesktop}
	}
	for _, t := range targets {
		if t != TargetDesktop && t != TargetCLI {
			return out, ErrBadTarget
		}
	}
	var firstErr error
	for _, t := range []string{TargetDesktop, TargetCLI} {
		if !contains(targets, t) {
			continue
		}
		r := TargetResult{Target: t, Action: "written"}
		var err error
		if t == TargetDesktop {
			r.Method, err = s.Desktop.Switch(ctx, sess, o.Restart, o.Gate)
			if err != nil {
				if errors.Is(err, cursoracct.ErrNeedsRestart) {
					return out, ErrNeedsRestart
				}
				if errors.Is(err, cursoracct.ErrHotBusy) || errors.Is(err, cursoracct.ErrHotUnsettled) || cursoracct.IsHotFailure(err) {
					return out, err
				}
				r.Action, r.Reason = "error", err.Error()
				out.Targets = append(out.Targets, r)
				if firstErr == nil {
					firstErr = err
				}
				return out, firstErr
			}
		} else {
			err = s.CLI.Write(ctx, sess)
			out.Notes = append(out.Notes, "agent processes already running keep the old sign-in until restarted (agent --resume <chat> continues a chat)")
		}
		if err != nil {
			r.Action, r.Reason = "error", err.Error()
			if firstErr == nil {
				firstErr = err
			}
		}
		out.Targets = append(out.Targets, r)
	}
	if contains(targets, TargetDesktop) && contains(targets, TargetCLI) {
		out.Notes = append(out.Notes, "the desktop and the CLI now share one session; if Cursor rotates it on one side, switch the other again")
	}
	return out, firstErr
}

func (s *Service) switchKiro(ctx context.Context, e acctpool.Entry, o SwitchOptions, out Switched) (Switched, error) {
	var rotated *kiroacct.Export
	res, err := s.Kiro.Switch(ctx, kiroacct.Options{
		Text:      string(e.Secret),
		Targets:   o.Targets,
		Refreshed: func(x kiroacct.Export) { rotated = &x },
	})
	for _, t := range res.Targets {
		out.Targets = append(out.Targets, TargetResult{Target: t.Target, Action: t.Action, Reason: t.Reason})
	}
	if rotated != nil {
		// the refresh may have rotated the refresh token: the pool keeps the
		// live one, or the other computers would hold a dead copy
		ne := kiroEntry(*rotated, e.Source, e.Note, e.ID)
		if ne.Email == "" {
			ne.Email = e.Email
		}
		ne.AddedAt, ne.Expires = e.AddedAt, e.Expires
		ne.Health = &acctpool.Health{CheckedAt: s.now().UTC(), Status: "ok", Plan: res.Subscription, Usage: res.Usage}
		if _, st, perr := s.Pool.Update(ctx, func(d *acctpool.Doc) (bool, error) {
			d.Put(ne, s.now())
			return true, nil
		}); perr == nil {
			out.Sync = st
			out.Entry = ne.Summarize()
		} else {
			out.Notes = append(out.Notes, "the pool could not keep the refreshed sign-in: "+perr.Error())
		}
	}
	if res.Backup != "" {
		out.Notes = append(out.Notes, "tether kiro account undo puts the previous Kiro sign-in back")
	}
	if contains(o.Targets, kiroacct.TargetIDE) || len(o.Targets) == 0 {
		out.Notes = append(out.Notes, "a running Kiro desktop picks the new sign-in up on its next token refresh; restart it to switch at once")
	}
	return out, err
}

// Removed is the outcome of a removal.
type Removed struct {
	Entry acctpool.Summary   `json:"entry"`
	Sync  acctpool.SyncState `json:"sync"`
}

// Remove drops an entry from the pool on every computer.
func (s *Service) Remove(ctx context.Context, app, key string) (Removed, error) {
	var gone acctpool.Entry
	_, st, err := s.Pool.Update(ctx, func(d *acctpool.Doc) (bool, error) {
		e, err := d.Find(app, key)
		if err != nil {
			return false, err
		}
		gone = e
		return d.Remove(e.ID, s.now()), nil
	})
	if err != nil {
		return Removed{}, err
	}
	return Removed{Entry: gone.Summarize(), Sync: st}, nil
}

// Checked is the outcome of health checks.
type Checked struct {
	Entries []acctpool.Summary `json:"entries"`
	Sync    acctpool.SyncState `json:"sync"`
}

// Check asks Cursor about every Cursor entry (or the one key names) and
// keeps the answer in the pool. Kiro entries are checked by a switch: a
// check would refresh, and a refresh can rotate the token another computer
// is using.
func (s *Service) Check(ctx context.Context, key string) (Checked, error) {
	doc, _, err := s.Pool.Load(ctx)
	if err != nil {
		return Checked{}, err
	}
	var todo []acctpool.Entry
	if key != "" {
		e, err := doc.Find(acctpool.AppCursor, key)
		if err != nil {
			return Checked{}, err
		}
		todo = []acctpool.Entry{e}
	} else {
		todo = doc.Live(acctpool.AppCursor)
	}
	health := map[string]acctpool.Health{}
	for _, e := range todo {
		sess, err := cursoracct.FromSecret(e.Secret)
		h := cursoracct.Health{Status: "rejected"}
		if err == nil {
			h = s.Web.Check(ctx, sess)
		}
		health[e.ID] = acctpool.Health{CheckedAt: s.now().UTC(), Status: h.Status, Plan: h.Membership}
	}
	doc, st, err := s.Pool.Update(ctx, func(d *acctpool.Doc) (bool, error) {
		changed := false
		for i := range d.Entries {
			if h, ok := health[d.Entries[i].ID]; ok && !d.Entries[i].Deleted {
				hh := h
				d.Entries[i].Health = &hh
				d.Entries[i].UpdatedAt = s.now().UTC()
				changed = true
			}
		}
		return changed, nil
	})
	if err != nil {
		return Checked{}, err
	}
	out := Checked{Entries: []acctpool.Summary{}, Sync: st}
	for _, e := range doc.Live(acctpool.AppCursor) {
		if _, ok := health[e.ID]; ok {
			out.Entries = append(out.Entries, e.Summarize())
		}
	}
	return out, nil
}

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}
