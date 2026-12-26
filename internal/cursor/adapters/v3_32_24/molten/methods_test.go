package molten

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// The thirteen methods tether may call. Every other name in the version's
// method table must not appear as a whole word inside any string literal in
// non-test Go source.
var allowlistedMethods = []string{
	"GetDaemonInfo",
	"ListSessions",
	"SendMessage",
	"InterruptTurn",
	"CancelQueuedTurn",
	"WatchSessionInteractions",
	"RespondToInteraction",
	"CreateSession",
	"ListModels",
	"SendAction",
	"PushAgentHostSessionPermissions",
	"SetSessionTitle",
	"AttachSession",
}

var identWord = regexp.MustCompile(`[A-Za-z0-9_]+`)

func TestOnlyAllowlistedMethodsInSource(t *testing.T) {
	raw, err := os.ReadFile("testdata/agenthost-methods-3.32.25.txt")
	if err != nil {
		t.Fatal(err)
	}
	all := methodLines(t, string(raw))
	allowed := map[string]bool{}
	for _, name := range allowlistedMethods {
		allowed[name] = true
	}
	forbidden := map[string]bool{}
	for _, name := range all {
		if !allowed[name] {
			forbidden[name] = true
		}
	}
	if len(all)-len(forbidden) != len(allowlistedMethods) {
		t.Fatalf("allowlist does not match the table: %d table, %d forbidden", len(all), len(forbidden))
	}

	root := moduleRoot(t)
	pkgPrefix := filepath.Join(root, "internal", "cursor", "adapters", "v3_32_24", "molten") + string(filepath.Separator)
	fset := token.NewFileSet()
	var hits []string
	seenAllowed := map[string]bool{}
	err = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := d.Name()
		if d.IsDir() {
			if name == ".git" || name == "testdata" || name == "vendor" || name == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		ast.Inspect(f, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			val, err := strconv.Unquote(lit.Value)
			if err != nil {
				t.Errorf("%s: %v", fset.Position(lit.Pos()), err)
				return true
			}
			for _, word := range identWord.FindAllString(val, -1) {
				if forbidden[word] {
					hits = append(hits, fset.Position(lit.Pos()).String()+" "+word+" in "+strconv.Quote(val))
				}
			}
			if allowed[val] && strings.HasPrefix(path, pkgPrefix) {
				seenAllowed[val] = true
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) > 0 {
		t.Fatalf("method names outside the allowlist:\n%s", strings.Join(hits, "\n"))
	}
	for _, name := range allowlistedMethods {
		if !seenAllowed[name] {
			t.Errorf("allowlisted method %s is not a string literal under %s", name, pkgPrefix)
		}
	}
}

func moduleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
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
