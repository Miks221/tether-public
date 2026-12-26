package mail

import (
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The mailbox faces the internet: it must not link the node (and with it
// the device key and the local send), the node's authorization or the
// end-to-end layer.
func TestMailDeps(t *testing.T) {
	out, err := exec.Command("go", "list", "-deps", ".").CombinedOutput()
	if err != nil {
		t.Fatalf("go list -deps: %v\n%s", err, out)
	}
	deps := strings.Fields(string(out))
	if len(deps) == 0 || deps[len(deps)-1] != "github.com/Miks221/tether-public/internal/mail" {
		t.Fatalf("go list -deps did not list internal/mail last:\n%s", out)
	}
	for _, d := range deps {
		for _, banned := range []string{"internal/capability", "internal/e2e", "internal/node", "internal/identity", "internal/relay"} {
			p := "github.com/Miks221/tether-public/" + banned
			if d == p || strings.HasPrefix(d, p+"/") {
				t.Fatalf("internal/mail depends on %s", d)
			}
		}
	}
}

// The MCP SDK is used in mcp.go only.
func TestSDKImportConfined(t *testing.T) {
	files, _ := filepath.Glob("*.go")
	fset := token.NewFileSet()
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") || f == "mcp.go" {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		af, err := parser.ParseFile(fset, f, src, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range af.Imports {
			if strings.Contains(imp.Path.Value, "modelcontextprotocol") {
				t.Fatalf("%s imports the MCP SDK", f)
			}
		}
	}
}
