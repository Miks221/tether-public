// Package cursorhold is the maintenance hold of this computer's Cursor
// (`tether cursor hold` / `release`): while it lasts the node neither starts
// Cursor nor touches state.vscdb, so that a cleanup can quit Cursor and
// rewrite the database. It is a file in the node's state directory, so a
// node that restarts mid-maintenance keeps it, and it always ends by itself.
package cursorhold

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"time"

	"github.com/Miks221/tether-public/internal/fsutil"
)

const (
	MinFor        = time.Minute
	MaxFor        = 6 * time.Hour
	DefaultFor    = 45 * time.Minute
	DefaultReason = "maintenance"
	maxFile       = 4 << 10
)

// Hold is the file's content.
type Hold struct {
	Since  time.Time `json:"since"`
	Until  time.Time `json:"until"`
	Reason string    `json:"reason"`
}

var reasonPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,31}$`)

// ValidReason accepts a short lowercase word: it goes into the log.
func ValidReason(s string) bool { return reasonPattern.MatchString(s) }

// New is a hold from now for d with reason ("" is DefaultReason).
func New(now time.Time, d time.Duration, reason string) (Hold, error) {
	if reason == "" {
		reason = DefaultReason
	}
	if !ValidReason(reason) {
		return Hold{}, errors.New("reason must be 1 to 32 of a-z, 0-9, '.', '_' and '-'")
	}
	if d < MinFor || d > MaxFor {
		return Hold{}, fmt.Errorf("hold lasts from %s to %s", MinFor, MaxFor)
	}
	return Hold{Since: now.UTC(), Until: now.Add(d).UTC(), Reason: reason}, nil
}

// Active reports whether the hold still lasts at now.
func (h Hold) Active(now time.Time) bool { return !h.Until.IsZero() && now.Before(h.Until) }

// Read returns the hold in path. A missing file is no hold; a file that is
// not one is an error (and no hold). A hold longer than MaxFor is cut to it.
func Read(path string) (Hold, bool, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return Hold{}, false, nil
	}
	if err != nil {
		return Hold{}, false, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxFile+1))
	if err != nil {
		return Hold{}, false, err
	}
	if len(raw) > maxFile {
		return Hold{}, false, errors.New("cursor hold file too large")
	}
	var h Hold
	if err := json.Unmarshal(raw, &h); err != nil || h.Until.IsZero() || h.Since.IsZero() || !ValidReason(h.Reason) {
		return Hold{}, false, errors.New("cursor hold file unreadable")
	}
	if h.Until.Sub(h.Since) > MaxFor {
		h.Until = h.Since.Add(MaxFor)
	}
	return h, true, nil
}

// Write stores h in path (0600, atomically).
func Write(path string, h Hold) error {
	raw, err := json.Marshal(h)
	if err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(path, append(raw, '\n'), 0o600)
}

// Remove deletes the file; a missing one is not an error.
func Remove(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
