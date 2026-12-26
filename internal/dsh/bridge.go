package dsh

import (
	"bytes"
	"crypto/rand"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"

	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/fsutil"
)

//go:embed bridge/package.json bridge/index.js bridge/cordis.patch.yml
var bridgeFiles embed.FS

// PackageName is the profile dependency and the node_modules directory.
const PackageName = "tether-dsh-bridge"

// BridgeProtocol is the handshake this build's bridge speaks.
const BridgeProtocol = 1

// ProfileName is the default DSH profile.
const ProfileName = "desktop"

// packageBackup is the one-time copy of a profile package.json, beside it.
const packageBackup = "package.json.bak"

var profileNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// loopbackURL is the only address the bridge will dial.
var loopbackURL = regexp.MustCompile(`^ws://(127\.0\.0\.1|\[::1\]):[0-9]{1,5}/dsh-bridge$`)

// Product is one DSH shell. Stable and next both keep data in .dsh; beta
// uses .dsh-beta. The executable defaults are per OS, not per product:
// Windows ships DSH NEXT, macOS ships DSH Desktop.
type Product struct {
	ID   string
	Home string // directory name under the user home
}

// Products is the shell table. Home is a directory name, not a path.
func Products() []Product {
	return []Product{
		{ID: "stable", Home: ".dsh"},
		{ID: "beta", Home: ".dsh-beta"},
		{ID: "next", Home: ".dsh"},
	}
}

// DefaultExecutable is the shell tether names when [dsh] executable is empty.
// It is not started. An unknown OS has no default.
func DefaultExecutable(goos string) string {
	switch goos {
	case "windows":
		base := os.Getenv("LOCALAPPDATA")
		if base == "" {
			if home, err := os.UserHomeDir(); err == nil {
				base = filepath.Join(home, "AppData", "Local")
			}
		}
		if base == "" {
			return ""
		}
		return filepath.Join(base, "Programs", "DSH NEXT", "DSH NEXT.exe")
	case "darwin":
		return "/Applications/DSH Desktop.app"
	default:
		return ""
	}
}

// Paths is where this computer keeps one DSH profile.
type Paths struct {
	Home       string
	Profile    string
	Executable string
}

// Discover fills the defaults: home ~/.dsh, profile desktop, and the OS
// executable. A set value is kept. Nothing is launched.
func Discover(home, profile, executable string) Paths {
	if home == "" {
		if h, err := os.UserHomeDir(); err == nil {
			home = filepath.Join(h, ".dsh")
		}
	}
	if profile == "" {
		profile = ProfileName
	}
	if executable == "" {
		executable = DefaultExecutable(runtime.GOOS)
	}
	return Paths{Home: home, Profile: profile, Executable: executable}
}

// BridgeVersion is the version of the embedded bundle.
func BridgeVersion() string {
	raw, _ := bridgeFiles.ReadFile("bridge/package.json")
	var p struct {
		Version string `json:"version"`
	}
	_ = json.Unmarshal(raw, &p)
	return p.Version
}

// bundleFiles are the files of the bundle that come from this build.
var bundleFiles = []string{"package.json", "index.js", "cordis.patch.yml"}

// BundleStatus is what is installed of tether's bridge bundle.
type BundleStatus struct {
	Dir       string `json:"dir"`                 // <config>/dsh-bridge
	Installed string `json:"installed,omitempty"` // the installed bundle's version; "" when there is none
	Current   string `json:"current"`             // this build's
	State     string `json:"state"`               // current | out-of-date | not-installed
}

// CheckBundle compares the installed bundle with this build's, file by
// file; it only reads. A bundle from an earlier build (one that does not
// tell the node what a conversation is doing, for one) is out of date until
// tether dsh bridge install runs again and DSH restarts.
func CheckBundle(cfg config.Node) BundleStatus {
	dir := filepath.Join(cfg.Paths.Config, "dsh-bridge")
	st := BundleStatus{Dir: dir, Current: BridgeVersion(), State: "current"}
	raw, err := os.ReadFile(filepath.Join(dir, "package.json"))
	if err != nil {
		st.State = "not-installed"
		return st
	}
	var p struct {
		Version string `json:"version"`
	}
	if json.Unmarshal(raw, &p) == nil && bundleVersion.MatchString(p.Version) {
		st.Installed = p.Version
	} else {
		st.Installed = "unknown"
	}
	for _, name := range bundleFiles {
		want, _ := bridgeFiles.ReadFile("bridge/" + name)
		got, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || !bytes.Equal(got, want) {
			st.State = "out-of-date"
		}
	}
	return st
}

var bundleVersion = regexp.MustCompile(`^[0-9A-Za-z.\-]{1,32}$`)

// BridgeConfig is what the installed bundle reads. The key itself stays in
// keyFile, outside the package. Profile is the profile this install was for;
// the bridge reports it when the host does not run in a profile directory.
type BridgeConfig struct {
	URL     string `json:"url"`
	KeyFile string `json:"keyFile"`
	Profile string `json:"profile"`
}

// ProfileDir is <home>/profiles/<profile>. The name is one path segment.
func ProfileDir(home, profile string) (string, error) {
	if home == "" || !filepath.IsAbs(home) {
		return "", fmt.Errorf("dsh: home must be an absolute path")
	}
	if !profileNamePattern.MatchString(profile) {
		return "", fmt.Errorf("dsh: profile must be a name such as desktop")
	}
	return filepath.Join(home, "profiles", profile), nil
}

// Install writes the bundle to <config>/dsh-bridge with tether.json, points
// the profile's package.json at that directory, and links it into the
// profile's node_modules. It does not run pnpm and does not start DSH.
// A second install changes nothing that already matches.
func Install(cfg config.Node, home, profile string) error {
	dir, err := ProfileDir(home, profile)
	if err != nil {
		return err
	}
	pkgJSON := filepath.Join(dir, "package.json")
	fi, err := os.Lstat(pkgJSON)
	if err != nil {
		return fmt.Errorf("dsh: %s: %w", pkgJSON, err)
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("dsh: %s is not a regular file", pkgJSON)
	}
	url := "ws://" + cfg.Listen.Local + "/dsh-bridge"
	if !loopbackURL.MatchString(url) {
		return fmt.Errorf("dsh: listen.local %q is not a loopback bridge address", cfg.Listen.Local)
	}
	keyPath, err := ensureKey(cfg.DSHBridgeKeyPath())
	if err != nil {
		return err
	}
	dest := filepath.Join(cfg.Paths.Config, "dsh-bridge")
	if err := writeBundle(dest, BridgeConfig{URL: url, KeyFile: keyPath, Profile: profile}); err != nil {
		return err
	}
	if err := linkPackage(filepath.Join(dir, "node_modules", PackageName), dest); err != nil {
		return err
	}
	raw, err := os.ReadFile(pkgJSON)
	if err != nil {
		return err
	}
	dep := "file:" + dest
	edited, err := editProfile(raw, dep, true)
	if err != nil {
		return err
	}
	if bytes.Equal(raw, edited) {
		return nil
	}
	bak := filepath.Join(dir, packageBackup)
	if _, err := os.Lstat(bak); err != nil {
		if !os.IsNotExist(err) {
			return err
		}
		if err := fsutil.WriteFileAtomic(bak, raw, fi.Mode().Perm()); err != nil {
			return fmt.Errorf("dsh: package.json backup: %w", err)
		}
	}
	if err := fsutil.WriteFileAtomic(pkgJSON, edited, fi.Mode().Perm()); err != nil {
		return err
	}
	return nil
}

// UninstallResult says whether package.json.bak was left in place.
type UninstallResult struct {
	BackupKept bool
}

// Uninstall removes the dependency, the bundle entry and the node_modules
// link, then the package directory tether wrote. package.json.bak is removed
// when it is byte-identical to the restored package.json, and kept otherwise.
// A second call is a no-op when those are already gone.
func Uninstall(cfg config.Node, home, profile string) (UninstallResult, error) {
	dir, err := ProfileDir(home, profile)
	if err != nil {
		return UninstallResult{}, err
	}
	var kept bool
	pkgJSON := filepath.Join(dir, "package.json")
	if fi, err := os.Lstat(pkgJSON); err == nil && fi.Mode().IsRegular() {
		raw, err := os.ReadFile(pkgJSON)
		if err != nil {
			return UninstallResult{}, err
		}
		edited, err := editProfile(raw, "", false)
		if err != nil {
			return UninstallResult{}, err
		}
		restored := raw
		if !bytes.Equal(raw, edited) {
			if err := fsutil.WriteFileAtomic(pkgJSON, edited, fi.Mode().Perm()); err != nil {
				return UninstallResult{}, err
			}
			restored = edited
		}
		kept, err = releasePackageBackup(filepath.Join(dir, packageBackup), restored)
		if err != nil {
			return UninstallResult{}, err
		}
	} else if err != nil && !os.IsNotExist(err) {
		return UninstallResult{}, err
	}
	link := filepath.Join(dir, "node_modules", PackageName)
	if err := removeLink(link); err != nil {
		return UninstallResult{}, err
	}
	dest := filepath.Join(cfg.Paths.Config, "dsh-bridge")
	if err := os.RemoveAll(dest); err != nil && !os.IsNotExist(err) {
		return UninstallResult{}, err
	}
	return UninstallResult{BackupKept: kept}, nil
}

// releasePackageBackup deletes package.json.bak when it matches the restored
// file byte for byte. A different backup is left for the caller to mention.
func releasePackageBackup(bak string, restored []byte) (bool, error) {
	body, err := os.ReadFile(bak)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	if bytes.Equal(body, restored) {
		if err := os.Remove(bak); err != nil && !os.IsNotExist(err) {
			return false, err
		}
		return false, nil
	}
	return true, nil
}

// UninstallNote is the line tether prints after a successful uninstall.
func UninstallNote(profile string, kept bool) string {
	if kept {
		return fmt.Sprintf("removed tether's bridge from profile %s; kept package.json.bak because it differs from the restored package.json; restart DSH to unload it", profile)
	}
	return fmt.Sprintf("removed tether's bridge from profile %s; restart DSH to unload it", profile)
}

func ensureKey(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if _, err := config.ReadKeyFile(abs); err == nil {
		if runtime.GOOS != "windows" {
			if err := os.Chmod(abs, 0o600); err != nil {
				return "", err
			}
		}
		return abs, nil
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o700); err != nil {
		return "", err
	}
	if err := fsutil.WriteFileAtomic(abs, []byte(hex.EncodeToString(key)+"\n"), 0o600); err != nil {
		return "", fmt.Errorf("dsh: bridge key not written, nothing installed: %w", err)
	}
	return abs, nil
}

func writeBundle(dest string, cfg BridgeConfig) error {
	if err := os.MkdirAll(dest, 0o700); err != nil {
		return err
	}
	entries := []struct {
		name string
		mode os.FileMode
	}{
		{"bridge/package.json", 0o644},
		{"bridge/index.js", 0o644},
		{"bridge/cordis.patch.yml", 0o644},
	}
	for _, e := range entries {
		raw, err := bridgeFiles.ReadFile(e.name)
		if err != nil {
			return err
		}
		if err := fsutil.WriteFileAtomic(filepath.Join(dest, filepath.Base(e.name)), raw, e.mode); err != nil {
			return err
		}
	}
	raw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	return fsutil.WriteFileAtomic(filepath.Join(dest, "tether.json"), raw, 0o600)
}

func linkPackage(link, target string) error {
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		return err
	}
	if fi, err := os.Lstat(link); err == nil {
		if fi.Mode()&os.ModeSymlink == 0 && fi.IsDir() {
			// A real directory is not ours to replace.
			if sameLink(link, target) {
				return nil
			}
			return fmt.Errorf("dsh: %s exists and is not a link to the bridge", link)
		}
		if sameLink(link, target) {
			return nil
		}
		if err := os.Remove(link); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	return linkDir(link, target)
}

func removeLink(link string) error {
	fi, err := os.Lstat(link)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if fi.Mode()&os.ModeSymlink == 0 && fi.IsDir() {
		return fmt.Errorf("dsh: %s is a directory, not the bridge link", link)
	}
	return os.Remove(link)
}

// sameLink reports whether link already names target. A junction that
// EvalSymlinks cannot see still counts when a file written in target is
// readable through link.
func sameLink(link, target string) bool {
	marker := filepath.Join(target, ".tether-link")
	body := []byte("tether-dsh-bridge")
	if err := os.WriteFile(marker, body, 0o600); err != nil {
		return false
	}
	defer os.Remove(marker)
	got, err := os.ReadFile(filepath.Join(link, ".tether-link"))
	return err == nil && string(got) == string(body)
}
