//go:build darwin

package launch

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// startDetached launches an app bundle through LaunchServices. Started
// directly, the app would count node as its responsible process, and every
// permission prompt raised from its terminals (1Password, Touch ID for sudo,
// privacy consent) would name tether. -n keeps the direct-start behaviour: a
// running instance gets the arguments from a short-lived second one. The pid
// is unknown (0); callers wait for the main process instead.
func startDetached(exe string, args, env []string) (int, error) {
	app, ok := appBundle(exe)
	if !ok {
		return execDetached(exe, args, env)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/usr/bin/open", openArgs(app, args)...).CombinedOutput()
	if err != nil {
		line, _, _ := bytes.Cut(bytes.TrimSpace(out), []byte("\n"))
		return 0, fmt.Errorf("open %s: %w: %s", filepath.Base(app), err, line)
	}
	return 0, nil
}

func openArgs(app string, args []string) []string {
	return append([]string{"-n", "-a", app, "--args"}, args...)
}

// appBundle returns the .app whose Contents/MacOS holds exe.
func appBundle(exe string) (string, bool) {
	macos := filepath.Dir(filepath.Clean(exe))
	if filepath.Base(macos) != "MacOS" || filepath.Base(filepath.Dir(macos)) != "Contents" {
		return "", false
	}
	app := filepath.Dir(filepath.Dir(macos))
	if !strings.HasSuffix(app, ".app") {
		return "", false
	}
	if fi, err := os.Stat(app); err != nil || !fi.IsDir() {
		return "", false
	}
	return app, true
}
