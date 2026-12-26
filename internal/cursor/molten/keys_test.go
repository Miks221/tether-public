package molten

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Cursor keeps the Agents Window gate mirror and the user's choice under
// per-account storage keys in its "agentsWindow." namespace. Window
// detection reads the main log instead; no non-test source may name that
// namespace or the gate mirror, whole or split across a string join.
var (
	agentsWindowNeedles = []string{"agentsWindow" + ".", "gate" + "Mirror"}
	stringJoin          = regexp.MustCompile("[\"'`]\\s*\\+\\s*[\"'`]")
)

// namesAgentsWindowKey reports the needle src names once string literals
// joined with + are put back together.
func namesAgentsWindowKey(src string) string {
	joined := stringJoin.ReplaceAllString(src, "")
	for _, n := range agentsWindowNeedles {
		if strings.Contains(joined, n) {
			return n
		}
	}
	return ""
}

func TestNoAgentsWindowKeys(t *testing.T) {
	root := moduleRoot(t)
	scanned := 0
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := d.Name()
		if d.IsDir() {
			switch name {
			case ".git", "testdata", "node_modules", "target", "gen", "_temp":
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(name, "_test.go") || !(strings.HasSuffix(name, ".go") || strings.HasSuffix(name, ".js")) {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		scanned++
		if n := namesAgentsWindowKey(string(raw)); n != "" {
			rel, _ := filepath.Rel(root, path)
			t.Errorf("%s names %q", rel, n)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if scanned < 100 {
		t.Fatalf("scanned only %d files under %s", scanned, root)
	}
}

func TestAgentsWindowKeyScanner(t *testing.T) {
	for _, src := range []string{
		`k := "cursor.agentsWindow.override"`,
		`const p = 'cursor.agentsWindow.'`,
		`key := "cursor.agents" + "Window." + id`,
		"const k = `cursor.agentsWindow` + `.gate` + `Mirror`",
		`x = "gateMirror"`,
		`x = "gate" +   "Mirror"`,
	} {
		if namesAgentsWindowKey(src) == "" {
			t.Errorf("missed %s", src)
		}
	}
	for _, src := range []string{`n.subagentsWindowGone(c)`, `"agentsWindowType"`, `mirror := gate`} {
		if n := namesAgentsWindowKey(src); n != "" {
			t.Errorf("%s flagged as %q", src, n)
		}
	}
}

func moduleRoot(t *testing.T) string {
	t.Helper()
	dir, err := filepath.Abs(".")
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found")
		}
		dir = parent
	}
}
