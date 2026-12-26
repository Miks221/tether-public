package web

import (
	"context"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestAppearancePreference(tester *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		tester.Skip("node is not installed")
	}
	script, _ := filepath.Abs(filepath.Join("testdata", "appearance.mjs"))
	module, _ := filepath.Abs(filepath.Join("app", "ui-mode.js"))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if output, err := exec.CommandContext(ctx, nodeBin, script, module).CombinedOutput(); err != nil {
		tester.Fatalf("appearance preference: %v\n%s", err, output)
	}
}
