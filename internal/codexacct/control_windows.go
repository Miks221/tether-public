//go:build windows

package codexacct

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

const restartSupported = true

type winControl struct {
	image string
	lnk   string
}

// Platform ends Codex.exe and starts the Start Menu shortcut, so the
// launch does not go through cmd.exe.
func Platform() Control { return &winControl{image: "Codex.exe"} }

func (c *winControl) Prepare(context.Context) error {
	lnk, err := findShortcut("Codex.lnk")
	if err != nil {
		return err
	}
	c.lnk = lnk
	return nil
}

func (c *winControl) Running(ctx context.Context) (bool, error) {
	system := os.Getenv("SystemRoot")
	if system == "" {
		system = `C:\Windows`
	}
	out, err := exec.CommandContext(ctx, filepath.Join(system, "System32", "tasklist.exe"), "/FI", "IMAGENAME eq "+c.image, "/NH").Output()
	if err != nil {
		return false, ErrNoRestart
	}
	return strings.Contains(strings.ToLower(string(out)), strings.ToLower(c.image)), nil
}

func (c *winControl) Quit(ctx context.Context) error {
	system := os.Getenv("SystemRoot")
	if system == "" {
		system = `C:\Windows`
	}
	_ = exec.CommandContext(ctx, filepath.Join(system, "System32", "taskkill.exe"), "/IM", c.image).Run()
	return nil
}

func (c *winControl) Open(context.Context) error {
	if c.lnk == "" {
		return ErrNoRestart
	}
	verb, _ := windows.UTF16PtrFromString("open")
	file, err := windows.UTF16PtrFromString(c.lnk)
	if err != nil {
		return ErrNoRestart
	}
	if err := windows.ShellExecute(0, verb, file, nil, nil, windows.SW_SHOWNORMAL); err != nil {
		return ErrNoRestart
	}
	return nil
}

func findShortcut(name string) (string, error) {
	var roots []string
	if app := os.Getenv("APPDATA"); app != "" {
		roots = append(roots, filepath.Join(app, `Microsoft\Windows\Start Menu\Programs`))
	}
	if pd := os.Getenv("ProgramData"); pd != "" {
		roots = append(roots, filepath.Join(pd, `Microsoft\Windows\Start Menu\Programs`))
	}
	var found string
	for _, root := range roots {
		_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() || found != "" {
				return nil
			}
			if strings.EqualFold(d.Name(), name) {
				found = path
			}
			return nil
		})
		if found != "" {
			return found, nil
		}
	}
	return "", ErrNoRestart
}
