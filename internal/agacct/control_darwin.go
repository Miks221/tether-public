//go:build darwin

package agacct

import (
	"context"
	"os"
	"os/exec"
	"strings"
)

func canRestart() bool { return true }

type launchControl struct{ app string }

// Platform quits and opens Antigravity by its application name.
func Platform() Control { return launchControl{app: "Antigravity"} }

func (c launchControl) Running(ctx context.Context) (bool, error) {
	out, err := exec.CommandContext(ctx, "/usr/bin/osascript", "-e", `application "`+c.app+`" is running`).Output()
	if err != nil {
		return false, ErrNoRestart
	}
	return strings.TrimSpace(string(out)) == "true", nil
}

func (c launchControl) Prepare(context.Context) error {
	for _, p := range []string{"/usr/bin/osascript", "/usr/bin/open"} {
		if _, err := os.Stat(p); err != nil {
			return ErrNoRestart
		}
	}
	return nil
}

func (c launchControl) Quit(ctx context.Context) error {
	_ = exec.CommandContext(ctx, "/usr/bin/osascript", "-e", `tell application "`+c.app+`" to quit`).Run()
	return nil
}

func (c launchControl) Open(ctx context.Context) error {
	if err := exec.CommandContext(ctx, "/usr/bin/open", "-a", c.app).Run(); err != nil {
		return ErrNoRestart
	}
	return nil
}
