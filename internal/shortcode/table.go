// Package shortcode resolves a model shortcode at the start of a message
// against a host model catalog.
//
// A code is a family code, version digits, an optional effort code and an
// optional trailing f. The whole token is lowercase and contains a digit.
// Parse reports that shape. Resolve reports a choice only when the catalog
// has that family and version and offers the named effort and fast bit;
// otherwise the text is left unchanged.
//
// The family table is web/app/shortcode-families.json, embedded with the
// phone app. Call Load with those bytes before Parse or Resolve. The web
// package loads it at process start.
package shortcode

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
)

// effortNames is the effort grammar: code to name, low to high.
// m is only medium.
var effortNames = map[string]string{
	"n":   "none",
	"min": "minimal",
	"l":   "low",
	"m":   "medium",
	"h":   "high",
	"xh":  "xhigh",
	"max": "max",
	"u":   "ultra",
}

type family struct {
	Code          string
	Name          string
	Match         []string
	Exclude       []string
	VersionPrefix []string
}

type effort struct {
	Code string
	Name string
}

type table struct {
	families []family // longest code first
	efforts  []effort // longest code first
	ignore   []string
}

var (
	mu      sync.RWMutex
	current *table
)

type tableJSON struct {
	Ignore   []string     `json:"ignore"`
	Efforts  []effortJSON `json:"efforts"`
	Families []familyJSON `json:"families"`
}

type effortJSON struct {
	Code string `json:"code"`
	Name string `json:"name"`
}

type familyJSON struct {
	Code          string   `json:"code"`
	Name          string   `json:"name"`
	Match         []string `json:"match"`
	Exclude       []string `json:"exclude"`
	VersionPrefix []string `json:"version_prefix"`
}

// Load installs the family table. data is the JSON object in
// web/app/shortcode-families.json. A later Load replaces it. Parse and
// Resolve read the table installed by the latest successful Load.
func Load(data []byte) error {
	t, err := compile(data)
	if err != nil {
		return err
	}
	mu.Lock()
	current = t
	mu.Unlock()
	return nil
}

func snapshot() *table {
	mu.RLock()
	defer mu.RUnlock()
	return current
}

func compile(data []byte) (*table, error) {
	var raw tableJSON
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("shortcode: family table: %w", err)
	}
	if len(raw.Efforts) != len(effortNames) {
		return nil, fmt.Errorf("shortcode: family table: want %d effort codes", len(effortNames))
	}
	seenEffort := map[string]bool{}
	efforts := make([]effort, 0, len(raw.Efforts))
	for _, e := range raw.Efforts {
		name, ok := effortNames[e.Code]
		if !ok || e.Name != name || seenEffort[e.Code] {
			return nil, fmt.Errorf("shortcode: family table: effort %q", e.Code)
		}
		seenEffort[e.Code] = true
		efforts = append(efforts, effort{Code: e.Code, Name: e.Name})
	}
	if len(raw.Families) == 0 {
		return nil, fmt.Errorf("shortcode: family table: no families")
	}
	seen := map[string]bool{}
	families := make([]family, 0, len(raw.Families))
	for _, f := range raw.Families {
		if !letters(f.Code) || f.Name == "" || len(f.Match) == 0 || seen[f.Code] {
			return nil, fmt.Errorf("shortcode: family table: family %q", f.Code)
		}
		seen[f.Code] = true
		for _, w := range slices.Concat(f.Match, f.Exclude, f.VersionPrefix) {
			if !letters(w) {
				return nil, fmt.Errorf("shortcode: family table: family %q word %q", f.Code, w)
			}
		}
		families = append(families, family{
			Code: f.Code, Name: f.Name,
			Match: slices.Clone(f.Match), Exclude: slices.Clone(f.Exclude),
			VersionPrefix: slices.Clone(f.VersionPrefix),
		})
	}
	for _, w := range raw.Ignore {
		if !letters(w) {
			return nil, fmt.Errorf("shortcode: family table: ignore %q", w)
		}
	}
	slices.SortStableFunc(families, func(a, b family) int {
		if len(a.Code) != len(b.Code) {
			return len(b.Code) - len(a.Code)
		}
		return strings.Compare(a.Code, b.Code)
	})
	slices.SortStableFunc(efforts, func(a, b effort) int {
		if len(a.Code) != len(b.Code) {
			return len(b.Code) - len(a.Code)
		}
		return strings.Compare(a.Code, b.Code)
	})
	return &table{families: families, efforts: efforts, ignore: slices.Clone(raw.Ignore)}, nil
}

func letters(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 'a' || s[i] > 'z' {
			return false
		}
	}
	return true
}
