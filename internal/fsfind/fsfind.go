// Package fsfind is the read-only file search behind fs.find. It walks the
// configured roots, matches names (or root-relative paths) against a glob and
// returns absolute paths only. Links and junctions are never followed or
// returned, and a pattern that could point outside a root (.., absolute,
// drive or network paths) yields nothing.
package fsfind

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

const (
	DefaultMaxResults = 200
	DefaultMaxVisit   = 200_000
	DefaultBudget     = 5 * time.Second
	MaxPattern        = 256
	MaxDoubleStar     = 4 // ** segments in a pattern, after merging neighbours
)

var (
	ErrDisabled   = errors.New("fsfind: no roots configured")
	ErrBadPattern = errors.New("fsfind: invalid pattern")
)

// skipDirs are never descended into.
var skipDirs = map[string]bool{".git": true, "node_modules": true}

// Options bound one search; zero values take the defaults.
type Options struct {
	Roots      []string
	MaxResults int           // cap on returned paths
	MaxVisit   int           // cap on visited entries
	Budget     time.Duration // wall-clock cap
}

// Result lists matching paths; Truncated means more may exist.
type Result struct {
	Paths     []string `json:"paths"`
	Truncated bool     `json:"truncated,omitempty"`
}

// Find runs one search. limit <= 0 means the configured maximum.
func Find(ctx context.Context, opt Options, pattern string, limit int) (Result, error) {
	if len(opt.Roots) == 0 {
		return Result{}, ErrDisabled
	}
	segs, escape, err := compile(pattern)
	if err != nil {
		return Result{}, err
	}
	res := Result{Paths: []string{}}
	if escape {
		return res, nil
	}
	max := opt.MaxResults
	if max <= 0 {
		max = DefaultMaxResults
	}
	if limit > 0 && limit < max {
		max = limit
	}
	maxVisit := opt.MaxVisit
	if maxVisit <= 0 {
		maxVisit = DefaultMaxVisit
	}
	budget := opt.Budget
	if budget <= 0 {
		budget = DefaultBudget
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	visited := 0
	for _, root := range opt.Roots {
		rootAbs, err := filepath.Abs(root)
		if err != nil {
			continue
		}
		if fi, err := os.Lstat(rootAbs); err != nil || !fi.IsDir() {
			continue
		}
		_ = filepath.WalkDir(rootAbs, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				if d != nil && d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if ctx.Err() != nil {
				res.Truncated = true
				return fs.SkipAll
			}
			if visited++; visited > maxVisit {
				res.Truncated = true
				return fs.SkipAll
			}
			if p == rootAbs {
				return nil
			}
			if d.Type()&(fs.ModeSymlink|fs.ModeIrregular) != 0 {
				return nil // links and junctions: neither followed nor returned
			}
			if d.IsDir() && skipDirs[d.Name()] {
				return fs.SkipDir
			}
			r, err := filepath.Rel(rootAbs, p)
			if err != nil || escapes(r) {
				return nil
			}
			if !match(segs, filepath.ToSlash(r), d.Name()) {
				return nil
			}
			if len(res.Paths) >= max {
				res.Truncated = true
				return fs.SkipAll
			}
			res.Paths = append(res.Paths, p)
			return nil
		})
		if res.Truncated {
			break
		}
	}
	return res, nil
}

// compile lower-cases the pattern and splits it into "/" segments; runs of
// ** become one (same meaning) and more than MaxDoubleStar are refused.
// escape is set when the pattern could address anything outside a root.
func compile(pattern string) (segs []string, escape bool, err error) {
	p := strings.TrimSpace(pattern)
	if p == "" || len(p) > MaxPattern || strings.ContainsRune(p, 0) {
		return nil, false, ErrBadPattern
	}
	if filepath.IsAbs(p) || strings.HasPrefix(p, "/") || strings.HasPrefix(p, `\`) || (len(p) > 1 && p[1] == ':') {
		return nil, true, nil
	}
	stars := 0
	for _, s := range strings.Split(strings.ToLower(strings.ReplaceAll(p, `\`, "/")), "/") {
		switch s {
		case "", ".":
			continue
		case "..":
			escape = true
		}
		if s == "**" {
			if len(segs) > 0 && segs[len(segs)-1] == "**" {
				continue
			}
			if stars++; stars > MaxDoubleStar {
				return nil, false, ErrBadPattern
			}
		} else if _, err := path.Match(s, ""); err != nil {
			return nil, false, ErrBadPattern
		}
		segs = append(segs, s)
	}
	if len(segs) == 0 {
		return nil, false, ErrBadPattern
	}
	return segs, escape, nil
}

// match: a single segment matches the entry name; more segments (or **)
// match the root-relative path, ** spanning any number of directories.
func match(segs []string, rel, name string) bool {
	if len(segs) == 1 && segs[0] != "**" {
		ok, _ := path.Match(segs[0], strings.ToLower(name))
		return ok
	}
	return matchSegs(segs, strings.Split(strings.ToLower(rel), "/"))
}

// matchSegs reports whether the segments match the path parts, ** standing
// for zero or more parts. It fills one table row per segment from the end,
// so a path costs len(pat) x len(parts) steps at most, whatever the pattern:
// at[j] is whether pat[i:] matches parts[j:].
func matchSegs(pat, parts []string) bool {
	n := len(parts)
	at := make([]bool, n+1) // row for i = len(pat): only the empty rest matches
	at[n] = true
	row := make([]bool, n+1)
	for i := len(pat) - 1; i >= 0; i-- {
		if pat[i] == "**" {
			row[n] = at[n]
			for j := n - 1; j >= 0; j-- {
				row[j] = at[j] || row[j+1] // ** takes no part here, or parts[j] too
			}
		} else {
			row[n] = false
			for j := n - 1; j >= 0; j-- {
				row[j] = false
				if at[j+1] {
					row[j], _ = path.Match(pat[i], parts[j])
				}
			}
		}
		at, row = row, at
	}
	return at[0]
}

func escapes(rel string) bool {
	return rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || strings.HasPrefix(rel, "../") || filepath.IsAbs(rel)
}
