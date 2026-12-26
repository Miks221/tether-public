package update

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/Miks221/tether-public/internal/fsutil"
)

// State is update.json. Serials below HighestSerial are discarded.
// Pending is set after a swap and cleared once this serial has run for
// two minutes. FailedSerial blocks automatic install of that serial only.
type State struct {
	HighestSerial int64    `json:"highest_serial"`
	CheckedAt     string   `json:"checked_at,omitempty"`
	LastError     string   `json:"last_error,omitempty"`
	Auto          bool     `json:"auto"`
	Pending       *Pending `json:"pending,omitempty"`
	FailedSerial  int64    `json:"failed_serial,omitempty"`
	InstalledAt   string   `json:"installed_at,omitempty"`
}

// Pending is the swap that has not yet stayed up.
type Pending struct {
	Serial      int64  `json:"serial"`
	FromVersion string `json:"from_version"`
	At          string `json:"at"`
}

// Load reads update.json. A missing file is an empty state. A file that
// cannot be read or parsed is an error: the caller must not replace it
// with a lower serial.
func Load(path string) (State, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return State{}, nil
	}
	if err != nil {
		return State{}, err
	}
	var s State
	if json.Unmarshal(raw, &s) != nil || s.HighestSerial < 0 {
		return State{}, errors.New("unreadable")
	}
	return s, nil
}

// Save writes update.json mode 0600. It never lowers a serial that was
// already stored: the caller passes the merged state.
func Save(path string, s State) error {
	if s.HighestSerial < 0 {
		s.HighestSerial = 0
	}
	raw, err := json.Marshal(s)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	if writePause != nil {
		writePause()
	}
	return fsutil.WriteFileAtomic(path, raw, 0o600)
}

// writePause, when set, runs immediately before update.json is replaced.
// Tests use it to overlap a second writer with that replace.
var writePause func()

// stateMu covers writers in this process. The lock file beside update.json
// covers the daemon and the node; a flock does not always keep two
// goroutines of one process apart, so both are held across the reread.
var stateMu sync.Mutex

// mutate rereads update.json and lets fn change it. fn returns false when
// the file should stay as it was. Pending, highest_serial and failed_serial
// change only inside fn, so a writer cannot put back a snapshot that dropped
// them.
func mutate(path string, fn func(*State) bool) error {
	stateMu.Lock()
	defer stateMu.Unlock()
	return withFileLock(path, func() error {
		s, err := Load(path)
		if err != nil {
			return err
		}
		if !fn(&s) {
			return nil
		}
		return Save(path, s)
	})
}

// withFileLock runs fn holding <path>.lock.
func withFileLock(path string, fn func() error) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	lf, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lf.Close()
	if err := lockFile(lf); err != nil {
		return err
	}
	defer unlockFile(lf)
	return fn()
}

// Note records a check. raise is the highest valid serial seen (0 keeps
// the stored one). last is the fixed error word, or "" when the check
// was accepted. A state that cannot be read is left untouched. It does
// not change pending, failed_serial, auto or installed_at.
func Note(path string, raise int64, at, last string) error {
	return mutate(path, func(s *State) bool {
		if raise > s.HighestSerial {
			s.HighestSerial = raise
		}
		s.CheckedAt = at
		s.LastError = last
		return true
	})
}

// SetAuto stores the automatic-install switch.
func SetAuto(path string, on bool) error {
	return mutate(path, func(s *State) bool {
		s.Auto = on
		return true
	})
}

// SetPending records a swap that is waiting to stay up.
func SetPending(path string, p Pending) error {
	return mutate(path, func(s *State) bool {
		s.Pending = &p
		s.LastError = ""
		return true
	})
}

// ClearPending drops a pending swap of serial, records installedAt, and
// clears a failed serial that was this same one. Another serial's pending
// is left as it is. cleared is false when there was nothing to clear.
func ClearPending(path string, serial int64, installedAt string) (bool, error) {
	var cleared bool
	err := mutate(path, func(s *State) bool {
		if s.Pending == nil || s.Pending.Serial != serial {
			return false
		}
		if s.FailedSerial == serial {
			s.FailedSerial = 0
		}
		s.Pending = nil
		s.InstalledAt = installedAt
		cleared = true
		return true
	})
	return cleared, err
}

// MarkFailed records the pending serial as failed and clears pending.
// The previous binary is already back in place when the daemon calls this.
// A missing pending leaves the file unchanged.
func MarkFailed(path string) error {
	return mutate(path, func(s *State) bool {
		if s.Pending == nil {
			return false
		}
		s.FailedSerial = s.Pending.Serial
		s.Pending = nil
		return true
	})
}

// Stamp is an RFC3339 time in UTC.
func Stamp(t time.Time) string { return t.UTC().Format(time.RFC3339) }
