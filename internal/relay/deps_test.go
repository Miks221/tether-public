package relay

import (
	"os/exec"
	"strings"
	"testing"
)

// The relay passes messages between legs and holds no capability: it must
// not link the node's authorization (internal/capability), the end-to-end
// layer it cannot read (internal/e2e) or the node (internal/node).
func TestRelayDoesNotDependOnCapabilityOrNode(t *testing.T) {
	out, err := exec.Command("go", "list", "-deps", ".").CombinedOutput()
	if err != nil {
		t.Fatalf("go list -deps: %v\n%s", err, out)
	}
	deps := strings.Fields(string(out))
	if len(deps) == 0 || deps[len(deps)-1] != "github.com/Miks221/tether-public/internal/relay" {
		t.Fatalf("go list -deps did not list internal/relay last:\n%s", out)
	}
	for _, d := range deps {
		for _, banned := range []string{"internal/capability", "internal/e2e", "internal/node"} {
			p := "github.com/Miks221/tether-public/" + banned
			if d == p || strings.HasPrefix(d, p+"/") {
				t.Fatalf("internal/relay depends on %s", d)
			}
		}
	}
}
