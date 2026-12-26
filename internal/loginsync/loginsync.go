// Package loginsync copies desktop credentials into local CLI stores.
// All credentials remain private to this package; public results are redacted.
package loginsync

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/cursor/adapters"
	"github.com/Miks221/tether-public/internal/cursor/db"
)

const (
	// Written reports a credential update (or a dry-run preview).
	Written = "written"
	// Skipped reports a policy decision that leaves credentials unchanged.
	Skipped = "skipped"
	// Error reports a local synchronization failure.
	Error = "error"
	// Disabled identifies an app whose synchronization switch is off.
	Disabled = "disabled"
	// SourceMissing identifies absent or empty desktop credentials.
	SourceMissing = "source_missing"
	// SourceExpired identifies expired desktop credentials.
	SourceExpired = "source_expired"
	// SourceInvalid identifies an unrecognized desktop credential format.
	SourceInvalid = "source_invalid"
	// SourceEncrypted identifies a desktop token stored as ciphertext.
	SourceEncrypted = "source_encrypted"
	// SourceDeviceBound identifies a refresh token tied to one computer.
	SourceDeviceBound = "source_device_bound"
	// DifferentAccount protects a valid CLI login for another account.
	DifferentAccount = "different_account"
	// TargetUnrecognized protects a CLI login in an unknown format.
	TargetUnrecognized = "target_unrecognized"
	// UpToDate identifies a CLI login that needs no update.
	UpToDate = "up_to_date"
	// AlreadyWritten preserves the write-once and logout guard.
	AlreadyWritten = "already_written"
	// CLIStoreUninitialized identifies a missing Kiro database or table.
	CLIStoreUninitialized = "cli_store_uninitialized"
	// UnsupportedStore identifies an unsupported store or login mapping.
	UnsupportedStore = "unsupported_store"
	// StoreReadFailed reports a credential read failure without details.
	StoreReadFailed = "store_read_failed"
	// StoreWriteFailed reports a credential write failure without details.
	StoreWriteFailed = "store_write_failed"
	// StateReadFailed reports an unreadable synchronization journal.
	StateReadFailed = "state_read_failed"
	// StateWriteFailed reports a journal or lock write failure.
	StateWriteFailed = "state_write_failed"
	// StoreConflict identifies overlapping source, target, or state paths.
	StoreConflict = "store_conflict"
)

// Result contains only fixed classifications and times, never store errors.
type Result struct {
	App       string     `json:"app"`
	Action    string     `json:"action"`
	Reason    string     `json:"reason,omitempty"`
	SourceExp *time.Time `json:"source_exp,omitempty"`
	TargetExp *time.Time `json:"target_exp,omitempty"`
	DryRun    bool       `json:"dry_run,omitempty"`
}

// Options selects apps and optional sync overrides.
type Options struct {
	App           string
	DryRun, Force bool
}

type credentials struct {
	present                                                           bool
	problem                                                           string
	access, refresh, email, identity                                  string
	expires                                                           time.Time
	kind, provider, profile, region, startURL, clientID, clientSecret string
	clientExpires                                                     time.Time
	registrationPath                                                  string
	warning                                                           string
	alternatives                                                      []credentials
}

func (c credentials) valid(now time.Time) bool { return c.sourceReason(now) == "" }

func (c credentials) sourceReason(now time.Time) string {
	if c.problem != "" {
		return c.problem
	}
	if !c.present {
		return SourceMissing
	}
	if !c.expires.After(now) || (!c.clientExpires.IsZero() && !c.clientExpires.After(now)) {
		return SourceExpired
	}
	return ""
}

// App implementations re-read the target at the write boundary. For SQLite,
// both the recheck and the writes happen under the same immediate transaction.
type App interface {
	ReadDesktop(context.Context) (credentials, error)
	ReadCLI(context.Context) (credentials, error)
	WriteCLI(context.Context, credentials, func(credentials) bool) error
}

type application struct {
	name                             string
	enabled                          bool
	desktop, target, storeKind, hint string
	store                            App
	unsupported                      bool
}

// Manager synchronizes enabled local apps and reports redacted state.
type Manager struct {
	cfg        config.Node
	apps       []application
	now        func() time.Time
	log        *slog.Logger
	mu         sync.Mutex
	errorAt    map[string]time.Time
	lastResult map[string]Result
	// Paused, when set and true, skips a background round: the node's
	// Cursor maintenance hold keeps state.vscdb untouched.
	Paused func() bool
}

// New builds a manager without opening credential stores.
func New(cfg config.Node, log *slog.Logger) *Manager {
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	m := &Manager{cfg: cfg, now: time.Now, log: log, errorAt: map[string]time.Time{}, lastResult: map[string]Result{}}
	for _, name := range []string{"cursor", "kiro"} {
		m.apps = append(m.apps, makeApp(name, cfg, runtime.GOOS, os.Getenv))
	}
	return m
}

func makeApp(name string, cfg config.Node, platform string, getenv func(string) string) application {
	home, _ := os.UserHomeDir()
	s := cfg.LoginSync.Cursor
	if name == "kiro" {
		s = cfg.LoginSync.Kiro
	}
	a := application{name: name, enabled: s.Enabled, desktop: s.DesktopStore, target: s.CLIStore, storeKind: "file"}
	if name == "cursor" {
		if a.desktop == "" {
			a.desktop = cfg.Cursor.StateDB
		}
		if a.desktop == "" {
			a.desktop = db.DefaultPath()
		}
		if a.target == "" {
			switch platform {
			case "windows":
				base := getenv("APPDATA")
				if base == "" {
					base = filepath.Join(home, "AppData", "Roaming")
				}
				a.target = filepath.Join(base, "Cursor", "auth.json")
			case "darwin":
				if getenv("AGENT_CLI_CREDENTIAL_STORE") == "file" {
					a.target = filepath.Join(home, ".cursor", "auth.json")
				} else {
					a.unsupported = true
					a.storeKind = "keychain"
					a.hint = "set AGENT_CLI_CREDENTIAL_STORE=file or set login_sync.cursor.cli_store to use the Cursor CLI file store"
				}
			default:
				base := getenv("XDG_CONFIG_HOME")
				if base == "" {
					base = filepath.Join(home, ".config")
				}
				a.target = filepath.Join(base, "cursor", "auth.json")
			}
		}
		version := cfg.Cursor.Version
		if version == "" {
			version = db.V3_23_12.Version
		}
		adapter, ok := adapters.For(version)
		if !ok || adapter.LoginMapping == nil {
			a.unsupported = true
			a.hint = fmt.Sprintf("cursor version %s has no login mapping", version)
		}
		a.store = &cursorStore{desktop: a.desktop, target: a.target, version: version}
	} else {
		a.storeKind = "sqlite"
		if a.desktop == "" {
			a.desktop = filepath.Join(home, ".aws", "sso", "cache", "kiro-auth-token.json")
		}
		if a.target == "" {
			switch platform {
			case "windows":
				base := getenv("LOCALAPPDATA")
				if base == "" {
					base = filepath.Join(home, "AppData", "Local")
				}
				a.target = filepath.Join(base, "Kiro-Cli", "data.sqlite3")
			case "darwin":
				a.unsupported = true
				a.hint = "configure login_sync.kiro.cli_store for the Kiro CLI database"
			default:
				base := getenv("XDG_DATA_HOME")
				if base == "" {
					base = filepath.Join(home, ".local", "share")
				}
				a.target = filepath.Join(base, "kiro-cli", "data.sqlite3")
			}
		}
		a.store = &kiroStore{desktop: a.desktop, target: a.target}
	}
	if a.target != "" {
		a.target = filepath.Clean(a.target)
	}
	return a
}

var errChanged = errors.New("login sync: target changed")
var errUninitialized = errors.New("login sync: CLI store uninitialized")
var errStore = errors.New("login sync: store unavailable")

const maxStoreSize = 2 << 20

// readFile bounds parsing and refuses non-regular credential files.
func readFile(p string) ([]byte, error) {
	st, err := os.Lstat(p)
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() || st.Size() > maxStoreSize {
		return nil, errStore
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxStoreSize+1))
	if err != nil || len(b) > maxStoreSize {
		return nil, errStore
	}
	return b, nil
}

func timePtr(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}
