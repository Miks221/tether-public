package node

import (
	"go/parser"
	"go/token"
	"os"
	"strconv"
	"strings"
	"testing"

	_ "github.com/Miks221/tether-public/internal/cursor/adapters/v3_23_12"        // registers the 3.23.12 card table
	_ "github.com/Miks221/tether-public/internal/cursor/adapters/v3_32_24"        // registers the 3.32.24 card table
	_ "github.com/Miks221/tether-public/internal/cursor/adapters/v3_32_24/molten" // registers the 3.32.25 Molten spec
)

func TestNodeDoesNotImportVersionAdapters(t *testing.T) {
	ents, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, e := range ents {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range f.Imports {
			path, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(path, "internal/cursor/adapters/v") {
				t.Errorf("%s imports %s", name, path)
			}
		}
	}
}
