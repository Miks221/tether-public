package plugin

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/Miks221/tether-public/internal/fsutil"
)

// record is one installed plugin in plugins.json. The hash is what the next
// process start is checked against; a manifest edit changes it.
type record struct {
	ID          string          `json:"id"`
	Version     string          `json:"version"`
	Hash        string          `json:"hash"`
	Enabled     bool            `json:"enabled"`
	Permissions []string        `json:"permissions"`
	InstalledAt time.Time       `json:"installed_at"`
	Units       map[string]bool `json:"units,omitempty"` // unit id → enabled; missing means off
}

type indexFile struct {
	Plugins []record `json:"plugins"`
}

func readIndex(path string) (indexFile, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return indexFile{}, err
	}
	raw = bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf"))
	if len(bytes.TrimSpace(raw)) == 0 {
		return indexFile{}, fmt.Errorf("plugins.json is empty")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var idx indexFile
	if err := dec.Decode(&idx); err != nil {
		return indexFile{}, fmt.Errorf("plugins.json: %w", err)
	}
	seen := map[string]bool{}
	for _, r := range idx.Plugins {
		if !idPattern.MatchString(r.ID) || r.Hash == "" || r.Version == "" {
			return indexFile{}, fmt.Errorf("plugins.json: entry %q is incomplete", r.ID)
		}
		if seen[r.ID] {
			return indexFile{}, fmt.Errorf("plugins.json: %s is listed twice", r.ID)
		}
		seen[r.ID] = true
		for unit := range r.Units {
			if !actionNamePat.MatchString(unit) {
				return indexFile{}, fmt.Errorf("plugins.json: %s has a bad patch unit id", r.ID)
			}
		}
	}
	return idx, nil
}

func writeIndex(path string, idx indexFile) error {
	if idx.Plugins == nil {
		idx.Plugins = []record{}
	}
	body, err := json.MarshalIndent(idx, "", "  ")
	if err != nil {
		return err
	}
	body = append(body, '\n')
	return fsutil.WriteFileAtomic(path, body, 0o600)
}

func (idx indexFile) find(id string) (record, bool) {
	for _, r := range idx.Plugins {
		if r.ID == id {
			return r, true
		}
	}
	return record{}, false
}

func (idx *indexFile) put(r record) {
	for i := range idx.Plugins {
		if idx.Plugins[i].ID == r.ID {
			idx.Plugins[i] = r
			return
		}
	}
	idx.Plugins = append(idx.Plugins, r)
}

func (idx *indexFile) remove(id string) {
	out := idx.Plugins[:0]
	for _, r := range idx.Plugins {
		if r.ID != id {
			out = append(out, r)
		}
	}
	idx.Plugins = out
}

// missingIndex is a missing plugins.json, which is an empty installation.
func missingIndex(err error) bool { return errors.Is(err, os.ErrNotExist) }
