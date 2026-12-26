package kiroacct

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/Miks221/tether-public/internal/config"
)

// Switch targets.
const (
	TargetIDE  = "ide"
	TargetCLI  = "cli"
	TargetCrew = "crew"
)

// Target actions in a result.
const (
	ActionWritten = "written"
	ActionSkipped = "skipped"
	ActionError   = "error"
)

// Errors a caller distinguishes.
var (
	ErrNoAccount  = errors.New("kiroacct: no account found in the input")
	ErrAmbiguous  = errors.New("kiroacct: several accounts found; choose one")
	ErrPick       = errors.New("kiroacct: no account at that number")
	ErrBadTarget  = errors.New("kiroacct: target is ide, cli or crew")
	ErrCLIMissing = errCLIUninitialized
	ErrNoBackup   = errors.New("kiroacct: no backup to undo")
)

// Stores locates every sign-in store this computer keeps and the auth hosts;
// tests set the paths to temp dirs and the hosts to a local server.
type Stores struct {
	IDECacheDir  string // ~/.aws/sso/cache
	IDEProfile   string // Kiro IDE profile.json ("" to skip)
	CLIPath      string // kiro-cli data.sqlite3
	CrewDataHome string // ~/.kiro/crew
	BackupDir    string // tether state dir for undo snapshots

	now  func() time.Time
	http *http.Client
	ep   endpoints
}

// DefaultStores resolves the real per-user locations for this OS.
func DefaultStores(cfg config.Node) *Stores {
	home, _ := os.UserHomeDir()
	env := os.Getenv
	s := &Stores{
		IDECacheDir:  filepath.Join(home, ".aws", "sso", "cache"),
		CrewDataHome: filepath.Join(home, ".kiro", "crew"),
		BackupDir:    filepath.Join(cfg.Paths.State, "kiro-account-backups"),
		now:          time.Now,
		http:         &http.Client{Timeout: 35 * time.Second},
		ep:           defaultEndpoints(),
	}
	if cfg.Paths.State == "" {
		s.BackupDir = filepath.Join(home, ".config", "tether", "kiro-account-backups")
	}
	switch runtime.GOOS {
	case "windows":
		local := env("LOCALAPPDATA")
		if local == "" {
			local = filepath.Join(home, "AppData", "Local")
		}
		app := env("APPDATA")
		if app == "" {
			app = filepath.Join(home, "AppData", "Roaming")
		}
		s.CLIPath = filepath.Join(local, "Kiro-Cli", "data.sqlite3")
		s.IDEProfile = filepath.Join(app, "Kiro", "User", "globalStorage", "kiro.kiroagent", "profile.json")
	case "darwin":
		s.CLIPath = filepath.Join(home, "Library", "Application Support", "kiro-cli", "data.sqlite3")
		s.IDEProfile = filepath.Join(home, "Library", "Application Support", "Kiro", "User", "globalStorage", "kiro.kiroagent", "profile.json")
	default:
		data := env("XDG_DATA_HOME")
		if data == "" {
			data = filepath.Join(home, ".local", "share")
		}
		conf := env("XDG_CONFIG_HOME")
		if conf == "" {
			conf = filepath.Join(home, ".config")
		}
		s.CLIPath = filepath.Join(data, "kiro-cli", "data.sqlite3")
		s.IDEProfile = filepath.Join(conf, "Kiro", "User", "globalStorage", "kiro.kiroagent", "profile.json")
	}
	return s
}

// Options is one switch request.
type Options struct {
	Text    string   // the file or clipboard content holding the account(s)
	Pick    int      // 1-based choice; 0 means the only account
	Targets []string // nil = ide, cli and crew
	// Refreshed, when set, receives the account as an export after the
	// refresh, carrying any rotated refresh token (the account pool keeps it).
	Refreshed func(Export)
}

// TargetResult is one store's outcome.
type TargetResult struct {
	Target string `json:"target"`
	Action string `json:"action"`
	Reason string `json:"reason,omitempty"`
}

// Result is a switch's outcome, token-free.
type Result struct {
	Account      Summary        `json:"account"`
	Email        string         `json:"email,omitempty"`
	Subscription string         `json:"subscription,omitempty"`
	Usage        string         `json:"usage,omitempty"`
	Verified     bool           `json:"verified"`
	Targets      []TargetResult `json:"targets"`
	Backup       string         `json:"backup,omitempty"`
}

func (r *Result) add(target, action, reason string) {
	r.Targets = append(r.Targets, TargetResult{Target: target, Action: action, Reason: reason})
}

// Parse lists the accounts found in text without touching the network or
// any store.
func (s *Stores) Parse(text string) ([]Summary, error) {
	accts := Accounts(text)
	if len(accts) == 0 {
		return nil, ErrNoAccount
	}
	out := make([]Summary, len(accts))
	for i, a := range accts {
		out[i] = a.Summarize(i + 1)
	}
	return out, nil
}

// Switch refreshes the chosen account and writes it to the selected stores,
// backing up what it replaces so Undo can put it back. It writes nothing
// when the refresh fails or a selected store is not ready.
func (s *Stores) Switch(ctx context.Context, in Options) (Result, error) {
	targets, err := normalizeTargets(in.Targets)
	if err != nil {
		return Result{}, err
	}
	accts := Accounts(in.Text)
	if len(accts) == 0 {
		return Result{}, ErrNoAccount
	}
	idx := in.Pick - 1
	if in.Pick == 0 {
		if len(accts) != 1 {
			return Result{}, ErrAmbiguous
		}
		idx = 0
	}
	if idx < 0 || idx >= len(accts) {
		return Result{}, ErrPick
	}
	a := accts[idx]
	res := Result{Account: a.Summarize(idx + 1), Email: a.Email}

	r, err := s.obtain(ctx, a)
	if err != nil {
		return res, err
	}
	res.Email, res.Subscription, res.Usage, res.Verified = r.email, r.subscription, r.usage, r.verified
	if in.Refreshed != nil {
		sum := a.Summarize(idx + 1)
		if r.email != "" {
			sum.Email = r.email
		}
		in.Refreshed(Export{Summary: sum, Raw: r.export()})
	}

	wantCLI := has(targets, TargetCLI)
	var cliSnap cliSnapshot
	if wantCLI {
		cliSnap, err = readCLISnapshot(ctx, s.CLIPath)
		if err != nil {
			return res, err // errCLIUninitialized or unreadable: nothing written
		}
	}

	snap := snapshot{At: s.now().UTC(), Targets: targets, NewEmail: r.email}
	if has(targets, TargetIDE) {
		is := readIDESnapshot(s.IDECacheDir, s.IDEProfile)
		snap.IDE = &is
	}
	if wantCLI {
		snap.CLI = cliSnap
	}
	snapPath, err := saveSnapshot(s.BackupDir, snap)
	if err != nil {
		return res, err
	}
	res.Backup = snapPath

	for _, tgt := range targets {
		switch tgt {
		case TargetIDE:
			if err := writeIDE(s.IDECacheDir, s.IDEProfile, r); err != nil {
				s.restore(ctx, snap)
				res.add(tgt, ActionError, "write_failed")
				return res, fmt.Errorf("kiroacct: write ide (restored prior sign-in): %w", err)
			}
			res.add(tgt, ActionWritten, "")
		case TargetCLI:
			if err := writeCLI(ctx, s.CLIPath, r); err != nil {
				s.restore(ctx, snap)
				res.add(tgt, ActionError, "write_failed")
				return res, fmt.Errorf("kiroacct: write cli (restored prior sign-in): %w", err)
			}
			res.add(tgt, ActionWritten, "")
		case TargetCrew:
			if crewVaultPresent(s.CrewDataHome) {
				res.add(tgt, ActionSkipped, "crew_has_own_login")
			} else {
				res.add(tgt, ActionWritten, "follows_cli")
			}
		}
	}
	return res, nil
}

func (s *Stores) restore(ctx context.Context, snap snapshot) {
	if snap.IDE != nil {
		_ = restoreIDE(s.IDECacheDir, s.IDEProfile, *snap.IDE)
	}
	if snap.CLI != nil {
		_ = restoreCLI(ctx, s.CLIPath, snap.CLI)
	}
}

// Undo restores the most recent switch and removes its snapshot.
func (s *Stores) Undo(ctx context.Context) (Result, error) {
	snap, path, err := latestSnapshot(s.BackupDir)
	if err != nil {
		return Result{}, err
	}
	var res Result
	res.Email = snap.NewEmail
	if snap.IDE != nil {
		if err := restoreIDE(s.IDECacheDir, s.IDEProfile, *snap.IDE); err != nil {
			res.add(TargetIDE, ActionError, "restore_failed")
			return res, err
		}
		res.add(TargetIDE, ActionWritten, "restored")
	}
	if snap.CLI != nil {
		if err := restoreCLI(ctx, s.CLIPath, snap.CLI); err != nil {
			res.add(TargetCLI, ActionError, "restore_failed")
			return res, err
		}
		res.add(TargetCLI, ActionWritten, "restored")
	}
	if has(snap.Targets, TargetCrew) && !crewVaultPresent(s.CrewDataHome) {
		res.add(TargetCrew, ActionWritten, "follows_cli")
	}
	_ = os.Remove(path)
	return res, nil
}

// IdentityView is a token-free view of one store's sign-in.
type IdentityView struct {
	Present  bool       `json:"present"`
	Kind     string     `json:"kind,omitempty"`
	Provider string     `json:"provider,omitempty"`
	Expires  *time.Time `json:"expires,omitempty"`
}

// StatusReport is what `tether kiro account status` prints.
type StatusReport struct {
	IDE         IdentityView `json:"ide"`
	CLI         IdentityView `json:"cli"`
	SameAccount bool         `json:"same_account"`
	Crew        string       `json:"crew"` // follows_cli | own_login | not_installed
	LastSwitch  *LastSwitch  `json:"last_switch,omitempty"`
}

// LastSwitch names the most recent switch.
type LastSwitch struct {
	At    time.Time `json:"at"`
	Email string    `json:"email,omitempty"`
}

// Status reports both stores and Crew without exposing tokens.
func (s *Stores) Status(ctx context.Context) StatusReport {
	var rep StatusReport
	if k, p, e, ok := ideIdentity(s.IDECacheDir); ok {
		rep.IDE = identityView(k, p, e)
	}
	if k, p, e, ok := cliIdentity(ctx, s.CLIPath); ok {
		rep.CLI = identityView(k, p, e)
	}
	// the desktop app spells a social provider "Github", the CLI "github"
	rep.SameAccount = rep.IDE.Present && rep.CLI.Present &&
		rep.IDE.Kind == rep.CLI.Kind && strings.EqualFold(rep.IDE.Provider, rep.CLI.Provider)
	switch {
	case crewVaultPresent(s.CrewDataHome):
		rep.Crew = "own_login"
	case dirExists(s.CrewDataHome):
		rep.Crew = "follows_cli"
	default:
		rep.Crew = "not_installed"
	}
	if snap, _, err := latestSnapshot(s.BackupDir); err == nil {
		rep.LastSwitch = &LastSwitch{At: snap.At, Email: snap.NewEmail}
	}
	return rep
}

func identityView(kind, provider string, exp time.Time) IdentityView {
	v := IdentityView{Present: true, Kind: kind, Provider: provider}
	if !exp.IsZero() {
		t := exp
		v.Expires = &t
	}
	return v
}

func dirExists(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}

func normalizeTargets(in []string) ([]string, error) {
	want := map[string]bool{}
	if len(in) == 0 {
		want[TargetIDE], want[TargetCLI], want[TargetCrew] = true, true, true
	} else {
		for _, t := range in {
			if t != TargetIDE && t != TargetCLI && t != TargetCrew {
				return nil, ErrBadTarget
			}
			want[t] = true
		}
	}
	if want[TargetCrew] {
		want[TargetCLI] = true // Crew follows the CLI sign-in
	}
	var out []string
	for _, t := range []string{TargetIDE, TargetCLI, TargetCrew} {
		if want[t] {
			out = append(out, t)
		}
	}
	return out, nil
}

func has(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}
