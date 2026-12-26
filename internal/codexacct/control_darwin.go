//go:build darwin

package codexacct

import (
	"context"
	"os"
	"os/exec"
	"strings"
)

// restartSupported: macOS quits Codex through LaunchServices and opens it
// the same way, so tether is not the responsible process.
const restartSupported = true

type launchControl struct {
	app string
}

// Platform restarts the Codex app by name, not by its executable.
func Platform() Control { return launchControl{app: "Codex"} }

func (c launchControl) Prepare(context.Context) error {
	for _, p := range []string{"/usr/bin/osascript", "/usr/bin/open"} {
		if _, err := os.Stat(p); err != nil {
			return ErrNoRestart
		}
	}
	return nil
}

func (c launchControl) Running(ctx context.Context) (bool, error) {
	out, err := exec.CommandContext(ctx, "/usr/bin/osascript", "-e", `application "`+c.app+`" is running`).Output()
	if err != nil {
		return false, ErrNoRestart
	}
	return strings.TrimSpace(string(out)) == "true", nil
}

func (c launchControl) Quit(ctx context.Context) error {
	// a missing app is not a failure: the write still proceeds
	_ = exec.CommandContext(ctx, "/usr/bin/osascript", "-e", `tell application "`+c.app+`" to quit`).Run()
	return nil
}

func (c launchControl) Open(ctx context.Context) error {
	if err := exec.CommandContext(ctx, "/usr/bin/open", "-a", c.app).Run(); err != nil {
		return ErrNoRestart
	}
	return nil
}
