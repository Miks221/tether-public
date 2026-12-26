//go:build windows

package fsutil

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestRealPathResolvesJunctions(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "target")
	if err := os.MkdirAll(filepath.Join(target, "proj"), 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput(); err != nil {
		t.Skipf("mklink /J: %v %s", err, out)
	}
	want, err := RealPath(filepath.Join(target, "proj"))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{filepath.Join(link, "proj"), link} {
		got, err := RealPath(p)
		if err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		if !strings.EqualFold(strings.TrimSuffix(got, `\proj`), strings.TrimSuffix(want, `\proj`)) || strings.Contains(got, `\\?\`) {
			t.Fatalf("%s resolved to %s, want under %s", p, got, filepath.Dir(want))
		}
	}
	if _, err := RealPath(filepath.Join(root, "missing")); err == nil {
		t.Fatal("a missing path resolved")
	}
}
