package adapters

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"

	"github.com/Miks221/tether-public/internal/fsutil"
)

// ApplyFresh applies the patch with a newly generated bridge key and saves
// that key to keyPath (hex, mode 0600). The key is written next to keyPath
// before the install is touched and renamed into place once the install
// carries it, so a full disk or a read-only directory refuses the apply
// instead of leaving a script whose key nobody has. The command line and
// the node's cursor.patch both go through here, so the key is rotated on
// every apply whoever asks for it.
func ApplyFresh(in Installer, bridgeURL, keyPath string) (Report, error) {
	return ApplyFreshOptions(context.Background(), in, bridgeURL, keyPath, RebuildOptions{})
}

// ApplyFreshOptions is ApplyFresh with patch units. The new key is written
// beside keyPath before Rebuild and renamed into place only after Rebuild
// returns nil, so a failed rebuild leaves the previous bridge.key. Explicit
// is forced on: this is cursor patch apply, and it rotates the key.
// ApplyFreshHeld leaves the rename to the caller.
func ApplyFreshOptions(ctx context.Context, in Installer, bridgeURL, keyPath string, opt RebuildOptions) (Report, error) {
	rep, _, err := applyFresh(ctx, in, bridgeURL, keyPath, opt, false)
	return rep, err
}

// ApplyFreshHeld writes the new key and rebuilds, then leaves bridge.key
// unchanged. Commit renames the key after a resign has succeeded. Abort
// deletes the temporary key. A failed rebuild does both itself.
func ApplyFreshHeld(ctx context.Context, in Installer, bridgeURL, keyPath string, opt RebuildOptions) (Report, *PendingKey, error) {
	return applyFresh(ctx, in, bridgeURL, keyPath, opt, true)
}

// PendingKey is a new bridge key sitting beside the real one. Commit
// renames it into place. Abort deletes it, or puts the previous key back
// if Commit already ran. Release forgets the previous key after the rename
// is final. The previous key is held in memory only, so no copy of it is
// left on disk; a caller that must undo the rename after a crash keeps
// bridge.key in its own snapshot.
type PendingKey struct {
	tmp, dest       string
	prev            []byte
	hadPrev         bool
	armed, promoted bool
}

// Commit renames the temporary key onto bridge.key. The previous bytes are
// kept in memory until Release or Abort.
func (p *PendingKey) Commit() error {
	if p == nil || !p.armed || p.promoted {
		return nil
	}
	prev, err := os.ReadFile(p.dest)
	switch {
	case err == nil:
		p.prev, p.hadPrev = prev, true
	case os.IsNotExist(err):
		p.prev, p.hadPrev = nil, false
	default:
		return fmt.Errorf("bridge key not saved (%v); run apply again", err)
	}
	if err := os.Rename(p.tmp, p.dest); err != nil {
		_ = os.Remove(p.tmp)
		p.prev, p.hadPrev = nil, false
		p.armed = false
		return fmt.Errorf("bridge key not saved (%v); run apply again", err)
	}
	p.promoted = true
	return nil
}

// Abort deletes an uncommitted key, or restores the previous bridge.key.
func (p *PendingKey) Abort() {
	if p == nil || !p.armed {
		return
	}
	if p.promoted {
		if p.hadPrev {
			_ = fsutil.WriteFileAtomic(p.dest, p.prev, 0o600)
		} else {
			_ = os.Remove(p.dest)
		}
		p.prev, p.hadPrev = nil, false
		p.promoted = false
		p.armed = false
		return
	}
	_ = os.Remove(p.tmp)
	p.armed = false
}

// Release forgets the previous key. Abort does nothing after this.
func (p *PendingKey) Release() {
	if p == nil {
		return
	}
	p.prev, p.hadPrev = nil, false
	p.armed = false
}

func applyFresh(ctx context.Context, in Installer, bridgeURL, keyPath string, opt RebuildOptions, hold bool) (Report, *PendingKey, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return Report{}, nil, fmt.Errorf("bridge key: %w", err)
	}
	dir := filepath.Dir(keyPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return Report{}, nil, fmt.Errorf("bridge key: %w", err)
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(keyPath)+".*.tmp")
	if err != nil {
		return Report{}, nil, fmt.Errorf("bridge key: %w", err)
	}
	name := tmp.Name()
	keep := false
	defer func() {
		if !keep {
			_ = os.Remove(name)
		}
	}()
	_, werr := tmp.Write([]byte(hex.EncodeToString(key) + "\n"))
	if cerr := tmp.Close(); werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Chmod(name, 0o600)
	}
	if werr != nil {
		return Report{}, nil, fmt.Errorf("bridge key not written, nothing patched: %w", werr)
	}
	opt.BridgeURL = bridgeURL
	opt.Key = key
	opt.Explicit = true
	rep, err := in.Rebuild(ctx, opt)
	if err != nil {
		return rep, nil, err
	}
	if hold {
		keep = true
		return rep, &PendingKey{tmp: name, dest: keyPath, armed: true}, nil
	}
	if err := os.Rename(name, keyPath); err != nil {
		return rep, nil, fmt.Errorf("bridge key not saved (%v); run apply again", err)
	}
	keep = true
	return rep, nil, nil
}
