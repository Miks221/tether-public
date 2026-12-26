// Package patchfile is <config>/cursor-patch.json: which built-in Cursor
// patch features are on, and the signing identity the owner configured.
// The identity string is never copied into a status, a log line or a verify
// report.
package patchfile

import (
	"encoding/json"
	"errors"
	"maps"
	"os"
	"runtime"
	"slices"

	"github.com/Miks221/tether-public/internal/fsutil"
)

// File is the on-disk switch. Features are the ticked points and Extension
// the switch over them: only Effective is written into Cursor. Status is per
// feature name. AutoAttempt is the Cursor version an automatic reapply has
// started. AutoVersion is that version once the rebuild finished. AutoWait
// is why an attempt has not written yet (held, generating).
type File struct {
	Features     []string          `json:"features"`
	Extension    bool              `json:"extension"`
	SignIdentity string            `json:"sign_identity,omitempty"`
	Resigned     bool              `json:"resigned,omitempty"`
	AutoVersion  string            `json:"auto_version,omitempty"`
	AutoAttempt  string            `json:"auto_attempt,omitempty"`
	AutoWait     string            `json:"auto_wait,omitempty"`
	Status       map[string]string `json:"status,omitempty"`
}

// Load reads path. A missing file is an empty switch, not an error.
// On Unix a mode with group or other bits is refused. A file that is not
// JSON is returned unread so a later save cannot wipe it.
func Load(path string) (File, error) {
	if err := patchMode(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return File{}, nil
		}
		return File{}, err
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return File{}, nil
	}
	if err != nil {
		return File{}, err
	}
	if len(raw) == 0 {
		return File{}, nil
	}
	var f File
	if err := json.Unmarshal(raw, &f); err != nil {
		return File{}, err
	}
	// A file written before the switch existed applied its list as it was.
	var set struct {
		Extension *bool `json:"extension"`
	}
	if json.Unmarshal(raw, &set) == nil && set.Extension == nil {
		f.Extension = len(f.Features) > 0
	}
	return f, nil
}

// patchMode refuses a switch file other users can read. Windows has no
// Unix mode bits to check. A missing file is os.ErrNotExist so Load can
// treat it as an empty switch.
func patchMode(path string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	fi, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if fi.Mode()&0o077 != 0 {
		return errors.New("patch file is readable by others")
	}
	return nil
}

// Save writes path mode 0600. Features is never null on disk.
func Save(path string, f File) error {
	if f.Features == nil {
		f.Features = []string{}
	}
	raw, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	return fsutil.WriteFileAtomic(path, raw, 0o600)
}

// Clone is a copy of f that shares no slice or map with it.
func (f File) Clone() File {
	out := f
	out.Features = slices.Clone(f.Features)
	out.Status = maps.Clone(f.Status)
	return out
}

// Equal reports whether saving g over f would change what is on disk. A
// nil and an empty list or status map are the same.
func (f File) Equal(g File) bool {
	return slices.Equal(f.Features, g.Features) && f.Extension == g.Extension && maps.Equal(f.Status, g.Status) &&
		f.SignIdentity == g.SignIdentity && f.Resigned == g.Resigned &&
		f.AutoVersion == g.AutoVersion && f.AutoAttempt == g.AutoAttempt && f.AutoWait == g.AutoWait
}

// Has reports whether name is ticked, whether or not the switch is on.
func (f File) Has(name string) bool {
	return slices.Contains(f.Features, name)
}

// Effective is what a rebuild writes: the ticked points while the switch
// is on, nothing while it is off.
func (f File) Effective() []string {
	if !f.Extension {
		return nil
	}
	return slices.Clone(f.Features)
}

// Active reports whether name is ticked and the switch is on.
func (f File) Active(name string) bool {
	return f.Extension && f.Has(name)
}
