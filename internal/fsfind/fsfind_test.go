package fsfind

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

// tree builds:
//
//	root/a/report.md
//	root/a/b/notes.md
//	root/a/b/c/main.go
//	root/Docs/Plan.MD
//	root/.git/config.md          (skipped dir)
//	root/node_modules/pkg/x.md   (skipped dir)
//	outside/secret.md            (next to root, never reachable)
func tree(t *testing.T) (root, outside string) {
	t.Helper()
	base := t.TempDir()
	root = filepath.Join(base, "root")
	outside = filepath.Join(base, "outside")
	for _, p := range []string{
		"root/a/report.md", "root/a/b/notes.md", "root/a/b/c/main.go", "root/Docs/Plan.MD",
		"root/.git/config.md", "root/node_modules/pkg/x.md", "outside/secret.md",
	} {
		full := filepath.Join(base, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("synthetic"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root, outside
}

func rel(t *testing.T, root string, paths []string) string {
	t.Helper()
	var out []string
	for _, p := range paths {
		r, err := filepath.Rel(root, p)
		if err != nil || strings.HasPrefix(r, "..") || filepath.IsAbs(r) {
			t.Fatalf("result outside the root: %s", p)
		}
		out = append(out, filepath.ToSlash(r))
	}
	sort.Strings(out)
	return strings.Join(out, ",")
}

func find(t *testing.T, opt Options, pattern string, limit int) Result {
	t.Helper()
	res, err := Find(context.Background(), opt, pattern, limit)
	if err != nil {
		t.Fatalf("find %q: %v", pattern, err)
	}
	return res
}

func TestNameAndPathPatterns(t *testing.T) {
	root, _ := tree(t)
	opt := Options{Roots: []string{root}}
	cases := map[string]string{
		"*.md":            "Docs/Plan.MD,a/b/notes.md,a/report.md",
		"report.md":       "a/report.md",
		"REPORT.MD":       "a/report.md",
		"a/**/main.go":    "a/b/c/main.go",
		"**/*.go":         "a/b/c/main.go",
		"a/*/notes.md":    "a/b/notes.md",
		"docs":            "Docs",
		"no-such-file.md": "",
	}
	for pattern, want := range cases {
		if got := rel(t, root, find(t, opt, pattern, 0).Paths); got != want {
			t.Fatalf("%q: got %q want %q", pattern, got, want)
		}
	}
}

func TestEscapesAreDropped(t *testing.T) {
	root, outside := tree(t)
	opt := Options{Roots: []string{root}}
	for _, pattern := range []string{"../outside/*.md", "../*", "a/../../outside/secret.md", "..", filepath.Join(outside, "*.md"), "/etc/*", `C:\*`, `\\host\share\*`} {
		if res := find(t, opt, pattern, 0); len(res.Paths) != 0 {
			t.Fatalf("%q returned %v", pattern, res.Paths)
		}
	}
	t.Run("symlink", func(t *testing.T) {
		link := filepath.Join(root, "a", "escape")
		if err := os.Symlink(outside, link); err != nil {
			t.Skipf("cannot create a symlink here (Windows needs Developer Mode or an elevated shell), so the link case is not checked: %v", err)
		}
		if got := rel(t, root, find(t, opt, "secret.md", 0).Paths); got != "" {
			t.Fatalf("followed a symlink out of the root: %s", got)
		}
		if got := rel(t, root, find(t, opt, "escape", 0).Paths); got != "" {
			t.Fatalf("returned a link that leaves the root: %s", got)
		}
	})
}

func TestLimitsAndTruncation(t *testing.T) {
	root, _ := tree(t)
	res := find(t, Options{Roots: []string{root}}, "*.md", 1)
	if len(res.Paths) != 1 || !res.Truncated {
		t.Fatalf("limit 1: %+v", res)
	}
	res = find(t, Options{Roots: []string{root}, MaxResults: 2}, "*.md", 50)
	if len(res.Paths) != 2 || !res.Truncated {
		t.Fatalf("max_results caps the request: %+v", res)
	}
	res = find(t, Options{Roots: []string{root}, MaxVisit: 3}, "*.md", 0)
	if !res.Truncated {
		t.Fatalf("visit budget must mark the result truncated: %+v", res)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res, err := Find(ctx, Options{Roots: []string{root}}, "*.md", 0)
	if err != nil || !res.Truncated {
		t.Fatalf("cancelled search: %+v %v", res, err)
	}
}

// deepTree builds root/d/d/.../d (depth levels), with f.txt in every d.
func deepTree(t *testing.T, depth int) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "root")
	dir := root
	for i := 0; i < depth; i++ {
		dir = filepath.Join(dir, "d")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte("synthetic"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// Spec: many ** followed by a segment that never matches used to backtrack
// through every way of splitting the path; matching is now linear in
// pattern x path, so such a search ends long before the 5 s budget.
func TestPathologicalPatternsStayCheap(t *testing.T) {
	root := deepTree(t, 60)
	opt := Options{Roots: []string{root}}
	for _, pattern := range []string{
		strings.Repeat("**/", 80) + "nomatch.txt",
		"**/d/**/d/**/d/**/nomatch.txt",
		"**/*/**/*/**/*/**/*.md",
	} {
		start := time.Now()
		res, err := Find(context.Background(), opt, pattern, 0)
		if err != nil || len(res.Paths) != 0 || res.Truncated {
			t.Fatalf("%q: %+v %v", pattern, res, err)
		}
		if d := time.Since(start); d > time.Second {
			t.Fatalf("%q took %v", pattern, d)
		}
	}
	// merged ** keep their meaning
	if a, b := find(t, opt, "**/**/f.txt", 0), find(t, opt, "**/f.txt", 0); len(a.Paths) != 60 || rel(t, root, a.Paths) != rel(t, root, b.Paths) {
		t.Fatalf("**/** found %d paths", len(a.Paths))
	}
	if got := len(find(t, opt, "d/**/d/**/**/d/f.txt", 0).Paths); got != 58 {
		t.Fatalf("d/**/d/**/d/f.txt: %d paths", got)
	}
	if _, err := Find(context.Background(), opt, "**/a/**/b/**/c/**/d/**/e", 0); !errors.Is(err, ErrBadPattern) {
		t.Fatalf("five ** must be refused: %v", err)
	}
	if _, err := Find(context.Background(), opt, "**/a/**/b/**/c/**/**/d", 0); err != nil {
		t.Fatalf("four ** after merging are allowed: %v", err)
	}
}

func TestMatchSegs(t *testing.T) {
	cases := []struct {
		pat, path string
		want      bool
	}{
		{"**", "", true},
		{"**", "a/b", true},
		{"a/**", "a", true},
		{"a/**", "a/b/c", true},
		{"**/c", "c", true},
		{"**/c", "a/b/c", true},
		{"**/c", "a/b/cd", false},
		{"a/**/c", "a/c", true},
		{"a/**/c", "a/x/y/c", true},
		{"a/**/c", "b/x/c", false},
		{"a/*/c", "a/b/c", true},
		{"a/*/c", "a/b/b/c", false},
		{"**/b/**/d", "a/b/c/d", true},
		{"**/b/**/d", "a/c/d", false},
		{"a/b", "a/b/c", false},
	}
	for _, c := range cases {
		var parts []string
		if c.path != "" {
			parts = strings.Split(c.path, "/")
		}
		if got := matchSegs(strings.Split(c.pat, "/"), parts); got != c.want {
			t.Fatalf("%s ~ %q: %v", c.pat, c.path, got)
		}
	}
}

func TestRootsAndBadInput(t *testing.T) {
	root, _ := tree(t)
	other := t.TempDir()
	if err := os.WriteFile(filepath.Join(other, "other.md"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	opt := Options{Roots: []string{root, filepath.Join(root, "missing"), other}}
	res := find(t, opt, "*.md", 0)
	if len(res.Paths) != 4 {
		t.Fatalf("two roots, one missing: %v", res.Paths)
	}
	if _, err := Find(context.Background(), Options{}, "*.md", 0); !errors.Is(err, ErrDisabled) {
		t.Fatalf("no roots: %v", err)
	}
	for _, bad := range []string{"", "   ", "[", "a\x00b", strings.Repeat("x", MaxPattern+1)} {
		if _, err := Find(context.Background(), Options{Roots: []string{root}}, bad, 0); !errors.Is(err, ErrBadPattern) {
			t.Fatalf("pattern %q: %v", bad, err)
		}
	}
}
