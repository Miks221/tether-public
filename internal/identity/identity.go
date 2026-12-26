// Package identity holds the per-device Ed25519 key pair, request signing and
// the one-time pairing codes used to enrol a new client device.
package identity

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"sync"
	"time"
)

var (
	ErrPairingInvalid = errors.New("identity: pairing code invalid, expired or already used")
	ErrCorrupt        = errors.New("identity: key file is corrupt")
)

// Identity is a device key pair. The private key never leaves this process
// except through Save (mode 0600).
type Identity struct {
	pub  ed25519.PublicKey
	priv ed25519.PrivateKey
}

// Generate creates a fresh Ed25519 identity.
func Generate() (*Identity, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	return &Identity{pub: pub, priv: priv}, nil
}

// Public returns the public key.
func (id *Identity) Public() ed25519.PublicKey { return id.pub }

// ID is the stable device identifier: "dev_" + base32(sha256(pub)[:15]).
func (id *Identity) ID() string { return DeviceID(id.pub) }

// DeviceID derives the device identifier for any public key.
func DeviceID(pub ed25519.PublicKey) string {
	sum := sha256.Sum256(pub)
	return "dev_" + base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(sum[:15])
}

// Sign signs msg with the device private key.
func (id *Identity) Sign(msg []byte) []byte { return ed25519.Sign(id.priv, msg) }

// Verify checks sig over msg against pub. Malformed keys never panic.
func Verify(pub ed25519.PublicKey, msg, sig []byte) bool {
	if len(pub) != ed25519.PublicKeySize || len(sig) != ed25519.SignatureSize {
		return false
	}
	return ed25519.Verify(pub, msg, sig)
}

// EncodePublic / DecodePublic are the textual forms used in rosters and frames.
func EncodePublic(pub ed25519.PublicKey) string { return base64.StdEncoding.EncodeToString(pub) }

func DecodePublic(s string) (ed25519.PublicKey, error) {
	raw, err := base64.StdEncoding.DecodeString(s)
	if err != nil || len(raw) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("identity: bad public key")
	}
	return ed25519.PublicKey(raw), nil
}

type keyFile struct {
	Version int    `json:"version"`
	Public  string `json:"public"`
	Private string `json:"private"`
}

// Save writes the identity to path with mode 0600 (directory 0700), atomically.
func Save(path string, id *Identity) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	body, err := json.MarshalIndent(keyFile{
		Version: 1,
		Public:  EncodePublic(id.pub),
		Private: base64.StdEncoding.EncodeToString(id.priv.Seed()),
	}, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(body, '\n'), 0o600); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

// Load reads an identity written by Save and checks the pair is consistent.
func Load(path string) (*Identity, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var kf keyFile
	if err := json.Unmarshal(raw, &kf); err != nil || kf.Version != 1 {
		return nil, ErrCorrupt
	}
	seed, err := base64.StdEncoding.DecodeString(kf.Private)
	if err != nil || len(seed) != ed25519.SeedSize {
		return nil, ErrCorrupt
	}
	priv := ed25519.NewKeyFromSeed(seed)
	pub, err := DecodePublic(kf.Public)
	if err != nil || !pub.Equal(priv.Public()) {
		return nil, ErrCorrupt
	}
	return &Identity{pub: pub, priv: priv}, nil
}

// LoadOrGenerate returns the identity at path, creating it when absent.
func LoadOrGenerate(path string) (*Identity, bool, error) {
	id, err := Load(path)
	if err == nil {
		return id, false, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, false, err
	}
	id, err = Generate()
	if err != nil {
		return nil, false, err
	}
	return id, true, Save(path, id)
}

// Pairer issues one-time numeric pairing codes with a fixed lifetime.
type Pairer struct {
	mu    sync.Mutex
	ttl   time.Duration
	now   func() time.Time
	codes map[string]time.Time // code -> expiry
}

// NewPairer creates a pairer; ttl <= 0 means the 5 minute default.
func NewPairer(ttl time.Duration) *Pairer {
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	return &Pairer{ttl: ttl, now: time.Now, codes: map[string]time.Time{}}
}

// Issue returns a new 8-digit code and its expiry.
func (p *Pairer) Issue() (string, time.Time, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.prune()
	for range 16 {
		n, err := rand.Int(rand.Reader, big.NewInt(100_000_000))
		if err != nil {
			return "", time.Time{}, err
		}
		code := fmt.Sprintf("%08d", n.Int64())
		if _, dup := p.codes[code]; dup {
			continue
		}
		exp := p.now().Add(p.ttl)
		p.codes[code] = exp
		return code, exp, nil
	}
	return "", time.Time{}, errors.New("identity: could not allocate a unique pairing code")
}

// Redeem consumes a code. A code works exactly once and only before expiry.
func (p *Pairer) Redeem(code string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	exp, ok := p.codes[code]
	if !ok {
		return ErrPairingInvalid
	}
	delete(p.codes, code)
	if !p.now().Before(exp) {
		return ErrPairingInvalid
	}
	return nil
}

func (p *Pairer) prune() {
	now := p.now()
	for c, exp := range p.codes {
		if !now.Before(exp) {
			delete(p.codes, c)
		}
	}
}
