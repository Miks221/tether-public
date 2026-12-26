package kiroacct

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/Miks221/tether-public/internal/fsutil"
)

// keptSnapshots is how many prior sign-ins stay available to undo.
const keptSnapshots = 5

// snapshot is one switch's prior state, enough to undo it.
type snapshot struct {
	At       time.Time    `json:"at"`
	Targets  []string     `json:"targets"`
	NewEmail string       `json:"new_email,omitempty"` // the account switched to
	IDE      *ideSnapshot `json:"ide,omitempty"`
	CLI      cliSnapshot  `json:"cli,omitempty"`
}

func snapshotName(at time.Time) string {
	return "kiro-" + at.UTC().Format("20060102-150405.000") + ".json"
}

// saveSnapshot writes snap (0600, dir 0700) and keeps the newest few.
func saveSnapshot(dir string, snap snapshot) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	b, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, snapshotName(snap.At))
	if err := fsutil.WriteFileAtomic(path, b, 0o600); err != nil {
		return "", err
	}
	pruneSnapshots(dir)
	return path, nil
}

func snapshotFiles(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range entries {
		if n := e.Name(); len(n) > 5 && n[:5] == "kiro-" && filepath.Ext(n) == ".json" {
			names = append(names, n)
		}
	}
	sort.Strings(names) // the timestamped names sort oldest first
	return names
}

func pruneSnapshots(dir string) {
	names := snapshotFiles(dir)
	for len(names) > keptSnapshots {
		_ = os.Remove(filepath.Join(dir, names[0]))
		names = names[1:]
	}
}

// latestSnapshot reads the newest snapshot, or errNoSnapshot.
func latestSnapshot(dir string) (snapshot, string, error) {
	names := snapshotFiles(dir)
	if len(names) == 0 {
		return snapshot{}, "", ErrNoBackup
	}
	path := filepath.Join(dir, names[len(names)-1])
	b, err := os.ReadFile(path)
	if err != nil {
		return snapshot{}, "", err
	}
	var snap snapshot
	if err := json.Unmarshal(b, &snap); err != nil {
		return snapshot{}, "", err
	}
	return snap, path, nil
}
