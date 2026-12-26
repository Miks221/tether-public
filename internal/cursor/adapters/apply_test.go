package adapters

import (
	"context"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type recordInstaller struct {
	keys [][]byte
	err  error
}

func (r *recordInstaller) Apply(o ApplyOptions) (Report, error) {
	r.keys = append(r.keys, o.Key)
	return Report{Patched: r.err == nil}, r.err
}
func (r *recordInstaller) Rebuild(_ context.Context, o RebuildOptions) (Report, error) {
	return r.Apply(ApplyOptions{BridgeURL: o.BridgeURL, Key: o.Key})
}
func (r *recordInstaller) Verify([]byte) Report    { return Report{} }
func (r *recordInstaller) Revert() (Report, error) { return Report{}, nil }
func (r *recordInstaller) Backed() bool            { return false }

func readKey(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(raw))
}

// Each apply gets a new key, and bridge.key holds the one the install got.
func TestApplyFreshRotatesTheKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cfg", "bridge.key")
	in := &recordInstaller{}
	for i := 0; i < 2; i++ {
		if _, err := ApplyFresh(in, "ws://127.0.0.1:1/bridge", path); err != nil {
			t.Fatal(err)
		}
		if got := readKey(t, path); got != hex.EncodeToString(in.keys[i]) || len(in.keys[i]) != 32 {
			t.Fatalf("apply %d: bridge.key does not hold the key the install got", i)
		}
	}
	if hex.EncodeToString(in.keys[0]) == hex.EncodeToString(in.keys[1]) {
		t.Fatal("the key was not rotated")
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(path), ".bridge.key.*")); len(left) != 0 {
		t.Fatalf("temporary files left: %v", left)
	}
}

// A key that cannot be written patches nothing; a failed apply leaves the
// old key in place.
func TestApplyFreshKeepsKeyAndInstallInStep(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "not-a-dir")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	in := &recordInstaller{}
	if _, err := ApplyFresh(in, "ws://127.0.0.1:1/bridge", filepath.Join(blocker, "bridge.key")); err == nil || len(in.keys) != 0 {
		t.Fatalf("unwritable key: err %v, %d applies", err, len(in.keys))
	}
	path := filepath.Join(dir, "bridge.key")
	if err := os.WriteFile(path, []byte("old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	in.err = errors.New("install is read-only")
	if _, err := ApplyFresh(in, "ws://127.0.0.1:1/bridge", path); err == nil {
		t.Fatal("a failed apply reported success")
	}
	if readKey(t, path) != "old" {
		t.Fatal("a failed apply replaced bridge.key")
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".bridge.key.*")); len(left) != 0 {
		t.Fatalf("temporary files left: %v", left)
	}
}

func TestApplyFreshHeldKeepsTheKeyUntilCommit(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bridge.key")
	if err := os.WriteFile(path, []byte("old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	in := &recordInstaller{}
	_, hold, err := ApplyFreshHeld(context.Background(), in, "ws://127.0.0.1:1/bridge", path, RebuildOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if readKey(t, path) != "old" {
		t.Fatal("held apply replaced bridge.key")
	}
	hold.Abort()
	if readKey(t, path) != "old" {
		t.Fatal("abort replaced bridge.key")
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".bridge.key.*")); len(left) != 0 {
		t.Fatalf("temporary files left: %v", left)
	}
	_, hold, err = ApplyFreshHeld(context.Background(), in, "ws://127.0.0.1:1/bridge", path, RebuildOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := hold.Commit(); err != nil {
		t.Fatal(err)
	}
	if got := readKey(t, path); got == "old" || got != hex.EncodeToString(in.keys[len(in.keys)-1]) {
		t.Fatalf("commit left %q", got)
	}
	hold.Abort()
	if readKey(t, path) != "old" {
		t.Fatal("abort after commit did not restore bridge.key")
	}
	_, hold, err = ApplyFreshHeld(context.Background(), in, "ws://127.0.0.1:1/bridge", path, RebuildOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := hold.Commit(); err != nil {
		t.Fatal(err)
	}
	hold.Release()
	hold.Abort()
	if got := readKey(t, path); got == "old" {
		t.Fatal("release let abort restore the previous key")
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".bridge.key.*")); len(left) != 0 {
		t.Fatalf("temporary files left: %v", left)
	}
}
