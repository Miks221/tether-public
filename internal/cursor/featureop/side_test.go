package featureop

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/cursor/adapters"
)

type sideFixture struct {
	backup, manifest, blob, key, json string
}

func (s sideFixture) list() []string { return []string{s.backup, s.key, s.json} }

func newSides(t *testing.T) sideFixture {
	t.Helper()
	state := t.TempDir()
	cfg := t.TempDir()
	s := sideFixture{
		backup: filepath.Join(state, "patch-backup"),
		key:    filepath.Join(cfg, "bridge.key"),
		json:   filepath.Join(cfg, "cursor-patch.json"),
	}
	s.manifest = filepath.Join(s.backup, "3.32.24", "manifest.json")
	s.blob = filepath.Join(s.backup, "3.32.24", "out", "engine.cjs")
	writeFile(t, s.manifest, `{"written":"old"}`)
	writeFile(t, s.blob, "engine-original")
	if err := os.WriteFile(s.key, []byte("old-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.json, []byte(`{"features":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	return s
}

func (s sideFixture) assertOld(t *testing.T) {
	t.Helper()
	for path, want := range map[string]string{
		s.manifest: `{"written":"old"}`,
		s.blob:     "engine-original",
		s.key:      "old-key\n",
		s.json:     `{"features":[]}`,
	} {
		raw, err := os.ReadFile(path)
		if err != nil || string(raw) != want {
			t.Fatalf("%s = %q %v, want %q", filepath.Base(path), raw, err, want)
		}
	}
	if _, err := os.Lstat(filepath.Join(s.backup, "3.32.24", "out", "fresh.cjs")); !os.IsNotExist(err) {
		t.Fatalf("file the write added to the backup was kept: %v", err)
	}
	if fi, err := os.Stat(s.key); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("key mode %v %v", fi, err)
	}
}

// writeNew stands for a rebuild or a revert plus its Commit: the backup
// manifest and blobs, bridge.key and cursor-patch.json all change.
func (s sideFixture) writeNew(t *testing.T, dropBackup bool) {
	t.Helper()
	if dropBackup {
		if err := os.RemoveAll(s.backup); err != nil {
			t.Fatal(err)
		}
	} else {
		writeFile(t, s.manifest, `{"written":"new"}`)
		writeFile(t, filepath.Join(s.backup, "3.32.24", "out", "fresh.cjs"), "fresh")
	}
	if err := os.WriteFile(s.key, []byte("new-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.json, []byte(`{"features":["molten-login"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
}

func failingVerify(t *testing.T) Command {
	t.Helper()
	ok := signingRunner(t, nil)
	return func(ctx context.Context, name string, args []string) ([]byte, error) {
		if containsArg(args, "--verify") {
			return []byte("invalid signature\n"), errors.New("exit status 1")
		}
		return ok(ctx, name, args)
	}
}

func snapDirs(t *testing.T, dir string) []string {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".tether-bundle-snap-") {
			out = append(out, filepath.Join(dir, e.Name()))
		}
	}
	return out
}

// A revert deletes the patch backup before the bundle is signed. A failed
// signature puts the backup back with the bundle, so revert and apply still
// find it.
func TestGuardSignFailureRestoresRemovedBackup(t *testing.T) {
	bundle := demoBundle(t)
	lib := frameworkLib(bundle)
	s := newSides(t)
	err := Guard(context.Background(), GuardRequest{
		GOOS: "darwin", Bundle: bundle, Identity: "Fixture Sign Identity", Resigned: true,
		Order: []adapters.SignSlot{{Rel: "."}}, Sides: s.list(), Run: failingVerify(t),
		Commit: func() error {
			t.Fatal("commit ran after a failed signature")
			return nil
		},
	}, func() error {
		if err := os.WriteFile(lib, []byte("reverted"), 0o644); err != nil {
			return err
		}
		return os.RemoveAll(s.backup)
	})
	if !errors.Is(err, ErrSign) {
		t.Fatalf("err %v", err)
	}
	body, rerr := os.ReadFile(lib)
	if rerr != nil || string(body) != machoStub("lib-v1") {
		t.Fatalf("lib %q %v", body, rerr)
	}
	s.assertOld(t)
	if left := snapDirs(t, filepath.Dir(bundle)); len(left) != 0 {
		t.Fatalf("snapshot left: %v", left)
	}
}

// A rebuild writes its final manifest before the bundle is signed. A failed
// signature puts the manifest written before the rebuild back.
func TestGuardSignFailureRestoresManifest(t *testing.T) {
	bundle := demoBundle(t)
	s := newSides(t)
	err := Guard(context.Background(), GuardRequest{
		GOOS: "darwin", Bundle: bundle, Identity: "Fixture Sign Identity", WillWrite: true,
		Order: []adapters.SignSlot{{Rel: "."}}, Sides: s.list(), Run: failingVerify(t),
	}, func() error {
		writeFile(t, s.manifest, `{"written":"new"}`)
		writeFile(t, filepath.Join(s.backup, "3.32.24", "out", "fresh.cjs"), "fresh")
		return os.WriteFile(frameworkLib(bundle), []byte("patched"), 0o644)
	})
	if !errors.Is(err, ErrSign) {
		t.Fatalf("err %v", err)
	}
	s.assertOld(t)
}

// A crash after Commit renamed bridge.key and saved cursor-patch.json, and
// before the committed marker, leaves the snapshot. The next Recover puts
// the bundle, the backup, the key and the switch file back together.
func TestRecoverAfterCrashBeforeMarkRollsBackBundleAndKey(t *testing.T) {
	bundle := demoBundle(t)
	lib := frameworkLib(bundle)
	s := newSides(t)
	beforeMark = func() { panic("crash before mark") }
	t.Cleanup(func() { beforeMark = nil })
	func() {
		defer func() {
			if r := recover(); r == nil {
				t.Fatal("guard did not reach the mark")
			}
		}()
		_ = Guard(context.Background(), GuardRequest{
			GOOS: "darwin", Bundle: bundle, Identity: "Fixture Sign Identity", WillWrite: true,
			Order: []adapters.SignSlot{{Rel: "."}}, Sides: s.list(), Run: signingRunner(t, nil),
			Commit: func() error {
				s.writeNew(t, false)
				return nil
			},
			Release: func() { t.Fatal("release ran before the mark") },
		}, func() error {
			return os.WriteFile(lib, []byte("signed-new"), 0o644)
		})
	}()
	beforeMark = nil
	if raw, _ := os.ReadFile(s.key); string(raw) != "new-key\n" {
		t.Fatalf("crash state key %q", raw)
	}
	left := snapDirs(t, filepath.Dir(bundle))
	if len(left) != 1 {
		t.Fatalf("snapshots %v", left)
	}
	if _, err := os.Lstat(filepath.Join(left[0], SnapCommittedName)); !os.IsNotExist(err) {
		t.Fatal("crashed snapshot is marked committed")
	}
	if err := Recover(bundle, "", s.list()...); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(lib)
	if err != nil || string(body) != machoStub("lib-v1") {
		t.Fatalf("lib %q %v", body, err)
	}
	s.assertOld(t)
	if left := snapDirs(t, filepath.Dir(bundle)); len(left) != 0 {
		t.Fatalf("snapshot left: %v", left)
	}
}

// A failure of the marker itself restores the switch file with the bundle
// and the key.
func TestGuardMarkFailureRestoresSwitchFile(t *testing.T) {
	bundle := demoBundle(t)
	s := newSides(t)
	beforeMark = func() {
		for _, dir := range snapDirs(t, filepath.Dir(bundle)) {
			if err := os.Mkdir(filepath.Join(dir, SnapCommittedName), 0o700); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Cleanup(func() { beforeMark = nil })
	err := Guard(context.Background(), GuardRequest{
		GOOS: "darwin", Bundle: bundle, Identity: "Fixture Sign Identity", WillWrite: true,
		Order: []adapters.SignSlot{{Rel: "."}}, Sides: s.list(), Run: signingRunner(t, nil),
		Commit: func() error {
			s.writeNew(t, false)
			return nil
		},
	}, func() error {
		return os.WriteFile(frameworkLib(bundle), []byte("signed-new"), 0o644)
	})
	if err == nil {
		t.Fatal("mark failure was accepted")
	}
	s.assertOld(t)
}

// Recover on a bundle whose lock another write holds leaves that write's
// snapshot alone; once the lock is free it restores it.
func TestRecoverSkipsSnapshotWhileBundleLockIsHeld(t *testing.T) {
	bundle := demoBundle(t)
	lib := frameworkLib(bundle)
	s := newSides(t)
	release, held, err := tryLockBundle(bundle, "")
	if err != nil || held {
		t.Fatalf("lock %v %v", held, err)
	}
	snap, err := Take(bundle, "", s.list()...)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lib, []byte("signing"), 0o644); err != nil {
		t.Fatal(err)
	}
	s.writeNew(t, true)
	if err := Recover(bundle, "", s.list()...); err != nil {
		t.Fatal(err)
	}
	if body, _ := os.ReadFile(lib); string(body) != "signing" {
		t.Fatalf("recover wrote under a held lock: %q", body)
	}
	if _, err := os.Lstat(snap.dir); err != nil {
		t.Fatalf("snapshot in use was removed: %v", err)
	}
	if raw, _ := os.ReadFile(s.key); string(raw) != "new-key\n" {
		t.Fatal("recover put the key back under a held lock")
	}
	release()
	if err := Recover(bundle, "", s.list()...); err != nil {
		t.Fatal(err)
	}
	if body, _ := os.ReadFile(lib); string(body) != machoStub("lib-v1") {
		t.Fatalf("lib %q", body)
	}
	s.assertOld(t)
}

// A second Guard on the same bundle waits for the lock and gives up with
// ErrBusy without writing.
func TestGuardWaitsForBundleLock(t *testing.T) {
	bundle := demoBundle(t)
	release, held, err := tryLockBundle(bundle, "")
	if err != nil || held {
		t.Fatalf("lock %v %v", held, err)
	}
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	err = Guard(ctx, GuardRequest{
		GOOS: "darwin", Bundle: bundle, Identity: "Fixture Sign Identity", WillWrite: true,
		Order: []adapters.SignSlot{{Rel: "."}}, Run: signingRunner(t, nil),
	}, func() error {
		t.Fatal("write ran under another holder's lock")
		return nil
	})
	if !errors.Is(err, ErrBusy) {
		t.Fatalf("err %v", err)
	}
	err = Guard(ctx, GuardRequest{GOOS: "darwin", Bundle: bundle}, func() error {
		t.Fatal("unsigned write ran under another holder's lock")
		return nil
	})
	if !errors.Is(err, ErrBusy) {
		t.Fatalf("unsigned err %v", err)
	}
}

// Once the marker is written the write is final. A snapshot that cannot be
// deleted is left for the next Recover, which deletes it without restoring.
func TestGuardSucceedsWhenSnapshotCleanupFails(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("directory permission check is unix")
	}
	bundle := demoBundle(t)
	lib := frameworkLib(bundle)
	parent := filepath.Dir(bundle)
	t.Cleanup(func() { _ = os.Chmod(parent, 0o700) })
	released := false
	err := Guard(context.Background(), GuardRequest{
		GOOS: "darwin", Bundle: bundle, Identity: "Fixture Sign Identity", WillWrite: true,
		Order: []adapters.SignSlot{{Rel: "."}}, Run: signingRunner(t, nil),
		Release: func() {
			released = true
			for _, dir := range snapDirs(t, parent) {
				if err := os.Chmod(dir, 0o500); err != nil {
					t.Fatal(err)
				}
			}
		},
	}, func() error {
		return os.WriteFile(lib, []byte("signed-new"), 0o644)
	})
	if err != nil || !released {
		t.Fatalf("err %v released %v", err, released)
	}
	left := snapDirs(t, parent)
	if len(left) != 1 {
		t.Fatalf("snapshots %v", left)
	}
	if err := os.Chmod(left[0], 0o700); err != nil {
		t.Fatal(err)
	}
	if err := Recover(bundle, ""); err != nil {
		t.Fatal(err)
	}
	if body, _ := os.ReadFile(lib); string(body) != "signed-new" {
		t.Fatalf("committed snapshot was restored: %q", body)
	}
	if left := snapDirs(t, parent); len(left) != 0 {
		t.Fatalf("snapshot left: %v", left)
	}
}

// A committed marker that cannot be checked is not taken as absent: the
// snapshot stays and the bundle is not rolled back.
func TestRecoverKeepsSnapshotWhenMarkerCannotBeRead(t *testing.T) {
	bundle := demoBundle(t)
	lib := frameworkLib(bundle)
	snap, err := Take(bundle, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lib, []byte("signed"), 0o644); err != nil {
		t.Fatal(err)
	}
	lstatCommitted = func(string) (os.FileInfo, error) {
		return nil, &fs.PathError{Op: "lstat", Path: SnapCommittedName, Err: fs.ErrPermission}
	}
	t.Cleanup(func() { lstatCommitted = os.Lstat })
	if err := Recover(bundle, ""); err == nil {
		t.Fatal("unreadable marker was not reported")
	}
	if body, _ := os.ReadFile(lib); string(body) != "signed" {
		t.Fatalf("bundle rolled back: %q", body)
	}
	if _, err := os.Lstat(snap.dir); err != nil {
		t.Fatalf("snapshot removed: %v", err)
	}
}

// A snapshot that names a side path this caller does not keep is left in
// place and nothing is written.
func TestRecoverRefusesUnknownSide(t *testing.T) {
	bundle := demoBundle(t)
	lib := frameworkLib(bundle)
	s := newSides(t)
	snap, err := Take(bundle, "", s.list()...)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lib, []byte("changed"), 0o644); err != nil {
		t.Fatal(err)
	}
	s.writeNew(t, false)
	if err := Recover(bundle, "", s.backup, s.json); err == nil {
		t.Fatal("unknown side was accepted")
	}
	if body, _ := os.ReadFile(lib); string(body) != "changed" {
		t.Fatalf("bundle written: %q", body)
	}
	if raw, _ := os.ReadFile(s.key); string(raw) != "new-key\n" {
		t.Fatal("unknown side was written")
	}
	if _, err := os.Lstat(snap.dir); err != nil {
		t.Fatalf("snapshot removed: %v", err)
	}
}

// A side that did not exist is deleted again on restore, and a side inside
// the bundle is refused.
func TestTakeSidesAbsentAndOverlap(t *testing.T) {
	bundle := demoBundle(t)
	missing := filepath.Join(t.TempDir(), "bridge.key")
	snap, err := Take(bundle, "", missing)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(missing, []byte("new-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := snap.Restore(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(missing); !os.IsNotExist(err) {
		t.Fatalf("absent side was kept: %v", err)
	}
	for _, bad := range []string{filepath.Join(bundle, "Contents"), filepath.Dir(bundle)} {
		if _, err := Take(bundle, "", bad); err == nil {
			t.Fatalf("side %s accepted", bad)
		}
	}
	if left := snapDirs(t, filepath.Dir(bundle)); len(left) != 0 {
		t.Fatalf("snapshot left: %v", left)
	}
}
