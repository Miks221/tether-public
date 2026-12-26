package featureop

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ErrBusy means another process, or another write in this one, holds the
// bundle lock past the wait. Nothing was written.
var ErrBusy = errors.New("featureop: another tether is writing this Cursor install")

// lockWait bounds how long Guard waits for the bundle lock. Tests lower it.
var lockWait = 5 * time.Minute

const lockPrefix = ".tether-bundle-lock-"

// lockPath is the per-bundle lock file. It lives in snapDir when one is
// given, else beside the bundle. The node and the command line pass the
// same snapDir, so they take the same file. The file is never deleted:
// a lock on an unlinked file would not exclude a process that opens the
// path again.
func lockPath(bundle, snapDir string) string {
	sum := sha256.Sum256([]byte(bundleKey(bundle)))
	dir := snapDir
	if dir == "" {
		dir = filepath.Dir(bundle)
	}
	return filepath.Join(dir, lockPrefix+hex.EncodeToString(sum[:8]))
}

func openLock(bundle, snapDir string) (*os.File, error) {
	p := lockPath(bundle, snapDir)
	if snapDir != "" {
		if err := os.MkdirAll(snapDir, 0o700); err != nil {
			return nil, fmt.Errorf("featureop: bundle lock: %w", err)
		}
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_RDWR|noFollow, 0o600)
	if err != nil {
		return nil, fmt.Errorf("featureop: bundle lock %s: %w", p, err)
	}
	if lockOpened != nil {
		lockOpened(p)
	}
	// The path is checked after the open: what was opened must still be
	// the regular file at the path, or two processes could lock two files.
	fi, ferr := f.Stat()
	li, lerr := os.Lstat(p)
	if ferr != nil || lerr != nil || !li.Mode().IsRegular() || !fi.Mode().IsRegular() || !os.SameFile(fi, li) {
		f.Close()
		return nil, fmt.Errorf("featureop: bundle lock %s is not the regular file that was opened", p)
	}
	return f, nil
}

// lockOpened is nil in production. Tests change the path between the open
// and the check.
var lockOpened func(path string)

// Lock is a held lock on one Cursor install, the .app bundle on macOS and
// the resources/app directory elsewhere. A caller takes it before reading
// cursor-patch.json, so what it decides to write is still true when it
// writes, and hands it to Guard in GuardRequest.Lock.
type Lock struct {
	install string
	bundle  bool
	key     string
	snapDir string
	release func()
}

// installTarget is the bundle that holds app, or app itself without one.
func installTarget(app string) (string, bool) {
	if b, ok := Bundle(app); ok {
		return b, true
	}
	return app, false
}

// LockInstall waits for the lock on the install that holds app, like
// Guard: until ctx ends or the wait passes, then ErrBusy.
func LockInstall(ctx context.Context, app, snapDir string) (*Lock, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	target, bundle := installTarget(app)
	release, err := lockBundle(ctx, target, snapDir)
	if err != nil {
		return nil, err
	}
	return &Lock{install: target, bundle: bundle, key: bundleKey(target), snapDir: snapDir, release: release}, nil
}

// TryLockInstall takes the install lock without waiting. held is true,
// and the lock nil, when another write holds it.
func TryLockInstall(app, snapDir string) (l *Lock, held bool, err error) {
	target, bundle := installTarget(app)
	release, held, err := tryLockBundle(target, snapDir)
	if err != nil || held {
		return nil, held, err
	}
	return &Lock{install: target, bundle: bundle, key: bundleKey(target), snapDir: snapDir, release: release}, false, nil
}

// Release drops the lock. A second call does nothing.
func (l *Lock) Release() {
	if l == nil || l.release == nil {
		return
	}
	l.release()
	l.release = nil
}

// covers reports whether l is held for bundle with snapDir.
func (l *Lock) covers(bundle, snapDir string) bool {
	return l != nil && l.release != nil && l.key == bundleKey(bundle) && filepath.Clean(l.snapDir) == filepath.Clean(snapDir)
}

// SnapshotLeft reports whether a snapshot of the install that holds app
// is left beside its bundle or in snapDir, with this bundle's owner
// marker. It only lists two directories, so a caller can afford it before
// taking the lock to decide whether recovery is needed.
func SnapshotLeft(app, snapDir string) bool {
	target, bundle := installTarget(app)
	if !bundle {
		return false
	}
	want := bundleKey(target)
	for _, dir := range []string{filepath.Dir(target), snapDir} {
		if dir == "" {
			continue
		}
		ents, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range ents {
			if !e.IsDir() || !strings.HasPrefix(e.Name(), ".tether-bundle-snap-") {
				continue
			}
			raw, err := os.ReadFile(filepath.Join(dir, e.Name(), snapOwnerName))
			if err == nil && string(raw) == want {
				return true
			}
		}
	}
	return false
}

// RecoverHeld is Recover for a caller that holds l. An install without a
// bundle has no snapshots.
func RecoverHeld(l *Lock, sides ...string) error {
	if l == nil || l.release == nil {
		return errors.New("featureop: install lock is not held")
	}
	if !l.bundle {
		return nil
	}
	return recoverLocked(l.install, l.snapDir, sides)
}

// lockBundle holds the bundle lock until the returned func runs. It waits
// for another holder until ctx ends or lockWait passes, then is ErrBusy.
func lockBundle(ctx context.Context, bundle, snapDir string) (func(), error) {
	f, err := openLock(bundle, snapDir)
	if err != nil {
		return nil, err
	}
	deadline := time.NewTimer(lockWait)
	defer deadline.Stop()
	for {
		ok, err := tryLock(f)
		if err != nil {
			f.Close()
			return nil, fmt.Errorf("featureop: bundle lock: %w", err)
		}
		if ok {
			return func() { unlock(f); f.Close() }, nil
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, ErrBusy
		case <-deadline.C:
			f.Close()
			return nil, ErrBusy
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// tryLockBundle takes the bundle lock without waiting. held is true, and
// release nil, when another write holds it.
func tryLockBundle(bundle, snapDir string) (release func(), held bool, err error) {
	f, err := openLock(bundle, snapDir)
	if err != nil {
		return nil, false, err
	}
	ok, err := tryLock(f)
	if err != nil {
		f.Close()
		return nil, false, fmt.Errorf("featureop: bundle lock: %w", err)
	}
	if !ok {
		f.Close()
		return nil, true, nil
	}
	return func() { unlock(f); f.Close() }, false, nil
}
