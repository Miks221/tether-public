//go:build darwin

package launch

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// A bundled Cursor is launched through LaunchServices so macOS does not
// name tether as the app behind Cursor's permission prompts.
func TestBundledExecutableLaunchesThroughOpen(t *testing.T) {
	app := filepath.Join(t.TempDir(), "Cursor.app")
	macos := filepath.Join(app, "Contents", "MacOS")
	if err := os.MkdirAll(macos, 0o700); err != nil {
		t.Fatal(err)
	}
	got, ok := appBundle(filepath.Join(macos, "Cursor"))
	if !ok || got != app {
		t.Fatalf("bundle: %q %v", got, ok)
	}
	want := []string{"-n", "-a", app, "--args", "--remote-debugging-port=9555", "/w"}
	if a := openArgs(app, []string{"--remote-debugging-port=9555", "/w"}); !slices.Equal(a, want) {
		t.Fatalf("open args: %q", a)
	}
	for _, exe := range []string{
		filepath.Join(t.TempDir(), "Cursor"),
		filepath.Join(t.TempDir(), "Cursor.app", "Contents", "MacOS", "Cursor"),
		filepath.Join(macos, "bin", "cursor"),
	} {
		if b, ok := appBundle(exe); ok {
			t.Fatalf("%s taken as bundle %s", exe, b)
		}
	}
}
