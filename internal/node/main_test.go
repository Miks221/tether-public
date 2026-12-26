package node

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Miks221/tether-public/internal/cursor/launch/launchtest"
)

func TestMain(m *testing.M) {
	launchtest.MaybeRun() // lets tests launch this binary as a fake Cursor
	// Nodes under test must never read this computer's Codex.
	os.Setenv("CODEX_HOME", filepath.Join(os.TempDir(), "tether-test-no-codex"))
	// Nor its Molten daemon roots: a node that pins none scans an empty home.
	noHome, err := os.MkdirTemp("", "tether-test-no-molten")
	if err != nil {
		panic(err)
	}
	moltenHomeDir = func() (string, error) { return noHome, nil }
	code := m.Run()
	os.RemoveAll(noHome)
	os.Exit(code)
}
