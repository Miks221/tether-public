package kiro

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// On Windows the install's kiro.cmd is never run: cmd.exe would read & ^ %
// in a folder name as its own syntax.
func TestCLICommandAvoidsBatchFiles(t *testing.T) {
	root := t.TempDir()
	cmd := filepath.Join(root, "bin", "kiro.cmd")
	app, js := filepath.Join(root, "Kiro.exe"), filepath.Join(root, "resources", "app", "out", "cli.js")
	if name, pre, electron, err := cliCommand("windows", cmd); !errors.Is(err, ErrBatchCLI) || name != "" || pre != nil || electron {
		t.Fatalf("a batch file outside an install: %q %v %v %v", name, pre, electron, err)
	}
	for _, f := range []string{cmd, app, js} {
		if err := os.MkdirAll(filepath.Dir(f), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, exe := range []string{cmd, filepath.Join(root, "bin", "KIRO.BAT")} {
		if exe != cmd {
			if err := os.WriteFile(exe, nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		name, pre, electron, err := cliCommand("windows", exe)
		if err != nil || name != app || len(pre) != 1 || pre[0] != js || !electron {
			t.Fatalf("%s: %q %v %v %v", exe, name, pre, electron, err)
		}
	}
	for goos, exe := range map[string]string{"windows": filepath.Join(root, "Kiro.exe"), "darwin": "/Applications/Kiro.app/Contents/Resources/app/bin/code", "linux": "/usr/bin/kiro.cmd"} {
		if name, pre, electron, err := cliCommand(goos, exe); err != nil || name != exe || pre != nil || electron {
			t.Fatalf("%s %s: %q %v %v %v", goos, exe, name, pre, electron, err)
		}
	}
	if runtime.GOOS != "windows" {
		return
	}
	// Windows finds bin\kiro.cmd for bin\kiro: still not run
	if name, pre, electron, err := cliCommand("windows", filepath.Join(root, "bin", "kiro")); err != nil || name != app || len(pre) != 1 || !electron {
		t.Fatalf("bin\\kiro: %q %v %v %v", name, pre, electron, err)
	}
	// anything else (a shell script, kiro.cmd.) is refused
	sh := filepath.Join(root, "bin", "kiro.sh")
	if err := os.WriteFile(sh, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, exe := range []string{sh, cmd + ".", filepath.Join(root, "bin", "nothing")} {
		if _, _, _, err := cliCommand("windows", exe); !errors.Is(err, ErrBatchCLI) {
			t.Fatalf("%s: %v", exe, err)
		}
	}
}

func TestOpenFolderNeedsAnAbsolutePath(t *testing.T) {
	p := Paths{Executable: filepath.Join(t.TempDir(), "never-run")}
	if err := p.OpenFolder(context.Background(), "relative"); err == nil {
		t.Fatal("a relative folder must be refused before Kiro runs")
	}
	if err := (Paths{}).OpenFolder(context.Background(), t.TempDir()); !errors.Is(err, ErrNoCLI) {
		t.Fatalf("no command line: %v", err)
	}
}
