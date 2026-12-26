package featureop

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Miks221/tether-public/internal/cursor/adapters"
)

func appOf(bundle string) string { return filepath.Join(bundle, "Contents", "Resources", "app") }

// SnapshotLeft sees only a snapshot of this bundle: one of another bundle
// beside it does not count, and none is left once recovery removed it.
func TestSnapshotLeftSeesOnlyThisBundle(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("bundle snapshots are taken on darwin")
	}
	bundle := demoBundle(t)
	app := appOf(bundle)
	writeFile(t, filepath.Join(app, "product.json"), "{}")
	state := t.TempDir()
	if SnapshotLeft(app, state) {
		t.Fatal("snapshot reported before any was taken")
	}
	other := filepath.Join(filepath.Dir(bundle), "Other.app")
	writeFile(t, filepath.Join(other, "Contents", "MacOS", "tool"), "other")
	if _, err := Take(other, state); err != nil {
		t.Fatal(err)
	}
	if SnapshotLeft(app, state) {
		t.Fatal("another bundle's snapshot counted")
	}
	if _, err := Take(bundle, state); err != nil {
		t.Fatal(err)
	}
	if !SnapshotLeft(app, state) {
		t.Fatal("this bundle's snapshot not seen")
	}
	lk, err := LockInstall(context.Background(), app, state)
	if err != nil {
		t.Fatal(err)
	}
	defer lk.Release()
	if err := RecoverHeld(lk); err != nil {
		t.Fatal(err)
	}
	if SnapshotLeft(app, state) {
		t.Fatal("snapshot still reported after recovery")
	}
}

// A lock path that is a symlink is not followed: two processes would lock
// whatever file it points at, or different files.
func TestLockRefusesSymlinkedLockFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs privileges on windows")
	}
	bundle := demoBundle(t)
	state := t.TempDir()
	elsewhere := filepath.Join(t.TempDir(), "other")
	if err := os.WriteFile(elsewhere, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, lockPath(bundle, state)); err != nil {
		t.Fatal(err)
	}
	if lk, err := LockInstall(context.Background(), appOf(bundle), state); err == nil {
		lk.Release()
		t.Fatal("symlinked lock file was locked")
	}
	if _, _, err := TryLockInstall(appOf(bundle), state); err == nil {
		t.Fatal("symlinked lock file was try-locked")
	}
	err := Guard(context.Background(), GuardRequest{GOOS: "darwin", Bundle: bundle, SnapDir: state}, func() error {
		t.Fatal("write ran without the lock")
		return nil
	})
	if err == nil {
		t.Fatal("guard ran on a symlinked lock file")
	}
}

// A lock file swapped for another file between the open and the check is
// refused: the process holds a lock nobody else opening the path sees.
func TestLockRefusesLockFileSwappedAfterOpen(t *testing.T) {
	bundle := demoBundle(t)
	state := t.TempDir()
	t.Cleanup(func() { lockOpened = nil })
	lockOpened = func(p string) {
		other := p + ".swap"
		if err := os.WriteFile(other, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(other, p); err != nil {
			t.Fatal(err)
		}
	}
	if lk, err := LockInstall(context.Background(), appOf(bundle), state); err == nil {
		lk.Release()
		t.Fatal("swapped lock file was locked")
	}
	lockOpened = nil
	lk, err := LockInstall(context.Background(), appOf(bundle), state)
	if err != nil {
		t.Fatal(err)
	}
	lk.Release()
}

// A caller that holds the install lock hands it to Guard, which does not
// lock again; a lock for another bundle is refused.
func TestGuardUsesHeldInstallLock(t *testing.T) {
	bundle := demoBundle(t)
	state := t.TempDir()
	lk, err := LockInstall(context.Background(), appOf(bundle), state)
	if err != nil {
		t.Fatal(err)
	}
	defer lk.Release()
	if _, held, err := TryLockInstall(appOf(bundle), state); err != nil || !held {
		t.Fatalf("lock not held: %v %v", held, err)
	}
	wrote := false
	err = Guard(context.Background(), GuardRequest{
		GOOS: "darwin", Bundle: bundle, Identity: "Fixture Sign Identity", WillWrite: true,
		Order: []adapters.SignSlot{{Rel: "."}}, SnapDir: state, Run: signingRunner(t, nil), Lock: lk,
	}, func() error {
		wrote = true
		return os.WriteFile(frameworkLib(bundle), []byte(machoStub("lib-v2")), 0o644)
	})
	if err != nil || !wrote {
		t.Fatalf("guard with a held lock: %v %v", wrote, err)
	}
	other := demoBundle(t)
	err = Guard(context.Background(), GuardRequest{GOOS: "darwin", Bundle: other, SnapDir: state, Lock: lk}, func() error {
		t.Fatal("write ran under another bundle's lock")
		return nil
	})
	if err == nil {
		t.Fatal("lock for another bundle accepted")
	}
}

// One snapshot whose side list names a path this install does not keep is
// left in place and named by its absolute path. Another uncommitted
// snapshot of the same bundle is still restored, and the write goes on.
func TestGuardRecoversPastUnknownSnapshot(t *testing.T) {
	bundle := demoBundle(t)
	lib := frameworkLib(bundle)
	s := newSides(t)
	unknown, err := Take(bundle, "", s.list()...)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(unknown.dir, snapSidesName))
	if err != nil {
		t.Fatal(err)
	}
	var list []side
	if err := json.Unmarshal(raw, &list); err != nil || len(list) == 0 {
		t.Fatalf("sides %v %v", list, err)
	}
	list[0].Path = filepath.Join(t.TempDir(), "planted")
	raw, _ = json.Marshal(list)
	if err := os.WriteFile(filepath.Join(unknown.dir, snapSidesName), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	legit, err := Take(bundle, "", s.list()...)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lib, []byte("crashed-write"), 0o644); err != nil {
		t.Fatal(err)
	}
	s.writeNew(t, false)

	var warned []error
	var sawAtWrite string
	err = Guard(context.Background(), GuardRequest{
		GOOS: "darwin", Bundle: bundle, Identity: "Fixture Sign Identity", Resigned: true,
		Order: []adapters.SignSlot{{Rel: "."}}, Sides: s.list(), Run: signingRunner(t, nil),
		Warn: func(err error) { warned = append(warned, err) },
	}, func() error {
		body, _ := os.ReadFile(lib)
		sawAtWrite = string(body)
		return nil
	})
	if err != nil {
		t.Fatalf("guard refused past an unknown snapshot: %v", err)
	}
	if sawAtWrite != machoStub("lib-v1") {
		t.Fatalf("write saw %q, the legitimate snapshot was not restored first", sawAtWrite)
	}
	if _, err := os.Lstat(legit.dir); !os.IsNotExist(err) {
		t.Fatalf("restored snapshot kept: %v", err)
	}
	if _, err := os.Lstat(unknown.dir); err != nil {
		t.Fatalf("unknown snapshot removed: %v", err)
	}
	abs, _ := filepath.Abs(unknown.dir)
	if len(warned) != 1 || !errors.Is(warned[0], ErrSnapUnknown) || !strings.Contains(warned[0].Error(), abs) {
		t.Fatalf("warning %v, want the absolute path %s", warned, abs)
	}
	err = Recover(bundle, "", s.list()...)
	if !errors.Is(err, ErrSnapUnknown) || !strings.Contains(err.Error(), abs) {
		t.Fatalf("recover %v", err)
	}
}

// A side list that cannot be read now may be readable later, so that
// snapshot still stops the write.
func TestGuardStopsOnUnreadableSideList(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("file permission check is unix, non-root")
	}
	bundle := demoBundle(t)
	s := newSides(t)
	snap, err := Take(bundle, "", s.list()...)
	if err != nil {
		t.Fatal(err)
	}
	list := filepath.Join(snap.dir, snapSidesName)
	if err := os.Chmod(list, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(list, 0o600) })
	err = Guard(context.Background(), GuardRequest{
		GOOS: "darwin", Bundle: bundle, Identity: "Fixture Sign Identity", Resigned: true,
		Order: []adapters.SignSlot{{Rel: "."}}, Sides: s.list(), Run: signingRunner(t, nil),
		Warn: func(error) { t.Fatal("unreadable side list was taken as unknown") },
	}, func() error {
		t.Fatal("write ran past a snapshot that could not be read")
		return nil
	})
	if err == nil || errors.Is(err, ErrSnapUnknown) {
		t.Fatalf("err %v", err)
	}
	if _, err := os.Lstat(snap.dir); err != nil {
		t.Fatalf("snapshot removed: %v", err)
	}
}
