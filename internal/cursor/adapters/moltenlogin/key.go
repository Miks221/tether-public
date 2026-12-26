package moltenlogin

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/cursor/adapters"
	"github.com/Miks221/tether-public/internal/fsutil"
)

// Plan is the key change for one rebuild. The file is written in the
// caller's commit, after the install snapshot, and only when this rebuild
// actually rewrites a keyed feature.
type Plan struct {
	Key    []byte
	Write  bool
	Delete bool
}

// Prepare chooses the key. explicit rotates; a non-explicit rebuild reuses
// the file. apply is false when the feature will not be written
// (unsupported build, or a test feature that does not bind a key).
func Prepare(path string, explicit, apply bool, names []string) (Plan, error) {
	on := false
	for _, name := range names {
		if Keyed(name) {
			on = true
			break
		}
	}
	if !on {
		if _, err := os.Stat(path); err == nil {
			return Plan{Delete: true}, nil
		}
		return Plan{}, nil
	}
	if !apply {
		return Plan{}, nil
	}
	if !explicit {
		key, err := config.ReadKeyFile(path)
		if err != nil {
			return Plan{}, fmt.Errorf("molten-login: %w", err)
		}
		return Plan{Key: key}, nil
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return Plan{}, err
	}
	return Plan{Key: key, Write: true}, nil
}

// Stamp gives each keyed feature the URL and key this rebuild will embed.
func Stamp(features []adapters.Feature, url string, key []byte) {
	if len(key) != 32 || url == "" {
		return
	}
	for i := range features {
		if features[i].Bind != nil && Keyed(features[i].Name) {
			features[i].Bind(url, append([]byte(nil), key...))
		}
	}
}

// Applies reports whether the preview will rewrite a feature that embeds the key.
func Applies(features []adapters.Feature) bool {
	for _, f := range features {
		if f.Bind != nil && Keyed(f.Name) {
			return true
		}
	}
	return false
}

// Apply writes or removes the key file. A no-op plan leaves the file alone.
func (p Plan) Apply(path string) error {
	if p.Delete {
		err := os.Remove(path)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if !p.Write {
		return nil
	}
	return writeKey(path, p.Key)
}

func writeKey(path string, key []byte) error {
	dir := filepath.Dir(path)
	before, existed := os.FileMode(0o700), false
	if fi, err := os.Stat(dir); err == nil {
		before, existed = fi.Mode().Perm(), true
	}
	if err := fsutil.WriteFileAtomic(path, []byte(hex.EncodeToString(key)+"\n"), 0o600); err != nil {
		return err
	}
	if runtime.GOOS == "windows" {
		return nil
	}
	fi, err := os.Stat(path)
	if err != nil || fi.Mode().Perm() != 0o600 {
		_ = os.Remove(path)
		return errors.New("molten-login.key mode is not 0600")
	}
	parent, err := os.Stat(dir)
	if err != nil {
		_ = os.Remove(path)
		return err
	}
	base := before
	if !existed {
		base = 0o700
	}
	if (parent.Mode().Perm()&0o077)&^(base&0o077) != 0 {
		_ = os.Remove(path)
		return errors.New("molten-login.key parent mode widened")
	}
	return nil
}
