// Package update is tether's signed self-update: a release manifest, the
// check against mirrors and the origin, and the swap of this binary.
// It does not import the node, the capability table or the config loader.
package update

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"regexp"
	"runtime"
	"strconv"
	"strings"
)

// ExitRestart is the node's exit code when a new binary is in place and
// the process should be replaced. The daemon treats it as a handoff, not
// a crash.
const ExitRestart = 78

// publisherKeys, Serial and defaultURL are set with -ldflags -X.
// publisherKeys is a comma-separated list of standard-base64 ed25519
// public keys. Empty means this build does not update itself; the release
// build fills in the publisher key. Serial 0 (the default) treats any
// formal release as newer. defaultURL is the origin the config uses when
// [update] url is empty.
var (
	publisherKeys = ""
	Serial        = ""
	defaultURL    = "https://github.com/Miks221/tether-public/releases/latest/download/"
)

// SetPublisherKeys replaces the compiled-in keys. Tests restore the
// previous value.
func SetPublisherKeys(s string) { publisherKeys = s }

// SetSerial replaces the compiled-in serial string. Tests restore it.
func SetSerial(s string) { Serial = s }

// DefaultURL is the origin used when the config names none.
func DefaultURL() string { return defaultURL }

// Platform is this process's goos-goarch, the manifest file key.
func Platform() string { return runtime.GOOS + "-" + runtime.GOARCH }

// CurrentSerial is this build's monotonic serial. Unset, empty or not a
// non-negative integer reads as 0.
func CurrentSerial() int64 {
	n, err := strconv.ParseInt(strings.TrimSpace(Serial), 10, 64)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// PublisherKeys parses publisherKeys. A token that is not a 32-byte key
// is left out.
func PublisherKeys() []ed25519.PublicKey {
	var out []ed25519.PublicKey
	for _, p := range strings.Split(publisherKeys, ",") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		b, err := base64.StdEncoding.DecodeString(p)
		if err != nil || len(b) != ed25519.PublicKeySize {
			continue
		}
		out = append(out, ed25519.PublicKey(b))
	}
	return out
}

// HasKeys reports whether this build can check a signature.
func HasKeys() bool { return len(PublisherKeys()) > 0 }

const maxFileSize = 200 << 20 // 200 MiB

// Manifest is a signed release list. The signature covers the raw JSON
// bytes, so a later re-encode is a different document.
type Manifest struct {
	Schema    int             `json:"schema"`
	Product   string          `json:"product"`
	Version   string          `json:"version"`
	Serial    int64           `json:"serial"`
	Published string          `json:"published,omitempty"`
	Files     map[string]File `json:"files"`
}

// File is one platform's binary.
type File struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// Failure is an update error whose text is one fixed word.
type Failure struct{ Word string }

func (f *Failure) Error() string { return f.Word }

func fail(word string) error { return &Failure{Word: word} }

// WordOf returns the fixed word of an update error, or "".
func WordOf(err error) string {
	var f *Failure
	if errors.As(err, &f) {
		return f.Word
	}
	return ""
}

var (
	errBadSig     = fail("bad-signature")
	errStale      = fail("stale")
	errNoBuild    = fail("no-build-for-platform")
	errNetwork    = fail("network")
	errDown       = fail("bad-download")
	errSign       = fail("codesign")
	errProbe      = fail("probe")
	errUnreadable = fail("unreadable")

	sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)
	versionOK = regexp.MustCompile(`^[A-Za-z0-9._+-]{1,64}$`)
	platKey   = regexp.MustCompile(`^[a-z0-9]+-[a-z0-9]+$`)
)

// Verify checks sig (one line of standard base64) against raw with keys,
// then parses raw. The signature is checked before any parse.
func Verify(raw, sigRaw []byte, keys []ed25519.PublicKey) (Manifest, error) {
	sig, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(sigRaw)))
	if err != nil || len(sig) != ed25519.SignatureSize {
		return Manifest{}, errBadSig
	}
	ok := false
	for _, k := range keys {
		if len(k) == ed25519.PublicKeySize && ed25519.Verify(k, raw, sig) {
			ok = true
			break
		}
	}
	if !ok {
		return Manifest{}, errBadSig
	}
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return Manifest{}, errBadSig
	}
	if err := m.check(); err != nil {
		return Manifest{}, err
	}
	return m, nil
}

func (m Manifest) check() error {
	if m.Schema != 1 || m.Product != "tether" || !versionOK.MatchString(m.Version) || m.Serial < 0 {
		return errBadSig
	}
	if m.Files == nil {
		return errBadSig
	}
	for key, f := range m.Files {
		if !platKey.MatchString(key) || !validName(key, f.Name) || f.Size <= 0 || f.Size > maxFileSize || !sha256Hex.MatchString(f.SHA256) {
			return errBadSig
		}
	}
	return nil
}

// validName: the file is tether-<platform> or tether-<platform>.exe, and
// the name has no directory in it.
func validName(key, name string) bool {
	if name == "" || strings.ContainsAny(name, `/\`) || strings.Contains(name, "..") {
		return false
	}
	return name == "tether-"+key || name == "tether-"+key+".exe"
}

// ForPlatform returns the file for goos-goarch, or no-build-for-platform.
func (m Manifest) ForPlatform(platform string) (File, error) {
	f, ok := m.Files[platform]
	if !ok {
		return File{}, errNoBuild
	}
	return f, nil
}
