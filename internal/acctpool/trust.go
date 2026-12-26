package acctpool

import (
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/Miks221/tether-public/internal/fsutil"
	"github.com/Miks221/tether-public/internal/identity"
)

// A computer's trust file (<config>/account-trust.json, 0600) is where its
// trust in the roster starts: the computers it trusts on its owner's word
// (by a join code, or `tether account computers trust`), the join codes it
// gave out and nobody used yet, and, on a computer that just joined, the
// code it joined with until the issuer vouches for it.

// TrustFileName is the trust file in the config directory.
const TrustFileName = "account-trust.json"

const (
	maxPending = 8
	pendingTTL = 24 * time.Hour
	nonceSize  = 16
)

// PendingTTL is how long a join code stays good for.
const PendingTTL = pendingTTL

// TrustFile is the content of the trust file.
type TrustFile struct {
	Computers []TrustedComputer `json:"computers"`
	Pending   []PendingJoin     `json:"pending,omitempty"`
	Joined    *Joined           `json:"joined,omitempty"`
}

// TrustedComputer is one computer trusted here directly.
type TrustedComputer struct {
	ID    string    `json:"id"`
	Key   string    `json:"key"` // base64 Ed25519
	Added time.Time `json:"added"`
	Via   string    `json:"via"` // join | joined | owner
}

// PendingJoin is a join code this computer gave out.
type PendingJoin struct {
	Nonce   string    `json:"nonce"` // base64
	Created time.Time `json:"created"`
}

// Joined is the code this computer joined with: its issuer and nonce.
type Joined struct {
	Issuer string `json:"issuer"`
	Nonce  string `json:"nonce"`
}

// LoadTrust reads a trust file; a missing one is empty.
func LoadTrust(path string) (TrustFile, error) {
	var t TrustFile
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return t, nil
	}
	if err != nil {
		return t, err
	}
	if json.Unmarshal(b, &t) != nil {
		return TrustFile{}, errors.New("acctpool: " + filepath.Base(path) + " is damaged")
	}
	return t, nil
}

// SaveTrust writes a trust file (0600).
func SaveTrust(path string, t TrustFile) error {
	if t.Computers == nil {
		t.Computers = []TrustedComputer{}
	}
	b, err := json.MarshalIndent(t, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(path, append(b, '\n'), 0o600)
}

// UpdateTrust reads the trust file, lets fn change it and writes it back
// when fn reports a change, holding a lock beside it (<path>.lock) the
// whole time, so the node and the CLI never write over each other's change
// (a join code used up, then written back as unused).
func UpdateTrust(path string, fn func(*TrustFile) (bool, error)) (TrustFile, error) {
	var t TrustFile
	err := withFileLock(path, func() error {
		var err error
		if t, err = LoadTrust(path); err != nil {
			return err
		}
		changed, err := fn(&t)
		if err != nil || !changed {
			return err
		}
		return SaveTrust(path, t)
	})
	return t, err
}

// withFileLock runs fn holding the lock file beside path (<path>.lock),
// which every process of this user takes before writing path.
func withFileLock(path string, fn func() error) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	lf, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lf.Close()
	if err := lockFile(lf); err != nil {
		return err
	}
	defer unlockFile(lf)
	return fn()
}

// IDs lists the computers trusted directly.
func (t TrustFile) IDs() []string {
	out := make([]string, 0, len(t.Computers))
	for _, c := range t.Computers {
		out = append(out, c.ID)
	}
	return out
}

// Has reports whether id is trusted directly.
func (t TrustFile) Has(id string) bool {
	for _, c := range t.Computers {
		if c.ID == id {
			return true
		}
	}
	return false
}

// Add trusts a computer directly; false when it is already, or its key does
// not give its id.
func (t *TrustFile) Add(id, key, via string, now time.Time) bool {
	if t.Has(id) || !keyMatches(id, key) {
		return false
	}
	t.Computers = append(t.Computers, TrustedComputer{ID: id, Key: key, Added: now.UTC(), Via: via})
	return true
}

// Drop stops trusting a computer directly; false when it was not.
func (t *TrustFile) Drop(id string) bool {
	for i, c := range t.Computers {
		if c.ID == id {
			t.Computers = append(t.Computers[:i], t.Computers[i+1:]...)
			return true
		}
	}
	return false
}

// NewPending draws a nonce for a join code and records it.
func (t *TrustFile) NewPending(now time.Time) ([]byte, error) {
	nonce := make([]byte, nonceSize)
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	t.prune(now)
	if len(t.Pending) >= maxPending {
		t.Pending = t.Pending[len(t.Pending)-maxPending+1:]
	}
	t.Pending = append(t.Pending, PendingJoin{Nonce: base64.StdEncoding.EncodeToString(nonce), Created: now.UTC()})
	return nonce, nil
}

func (t *TrustFile) prune(now time.Time) {
	kept := t.Pending[:0]
	for _, p := range t.Pending {
		if now.Sub(p.Created) < pendingTTL {
			kept = append(kept, p)
		}
	}
	t.Pending = kept
}

// Redeem finds the pending code whose proof c carries and uses it up; true
// when c proved one.
func (t *TrustFile) Redeem(self string, c Computer, now time.Time) bool {
	if c.Join == nil || c.Join.Issuer != self {
		return false
	}
	t.prune(now)
	for i, p := range t.Pending {
		nonce, err := base64.StdEncoding.DecodeString(p.Nonce)
		if err != nil {
			continue
		}
		if hmac.Equal([]byte(JoinMAC(nonce, c.ID, c.PublicKey)), []byte(c.Join.MAC)) {
			t.Pending = append(t.Pending[:i], t.Pending[i+1:]...)
			return true
		}
	}
	return false
}

// Proof is the join proof this computer publishes while its issuer has not
// vouched for it yet; nil when it did not join with a code that names one.
func (t TrustFile) Proof(id, key string) *JoinProof {
	if t.Joined == nil {
		return nil
	}
	nonce, err := base64.StdEncoding.DecodeString(t.Joined.Nonce)
	if err != nil {
		return nil
	}
	return &JoinProof{Issuer: t.Joined.Issuer, MAC: JoinMAC(nonce, id, key)}
}

// JoinMAC is hex HMAC-SHA256(nonce, "tether-join-v1\n" ‖ id ‖ "\n" ‖ key).
func JoinMAC(nonce []byte, id, key string) string {
	m := hmac.New(sha256.New, nonce)
	m.Write([]byte("tether-join-v1\n" + id + "\n" + key))
	return hex.EncodeToString(m.Sum(nil))
}

// Join codes. A tpk2 code carries, besides the pool key, the issuing
// computer's node key and a nonce: the computer that joins with it trusts
// the issuer, and proves the nonce to it so the issuer trusts it back.

const joinCodePrefix = "tpk2."

// JoinIssuer is what a tpk2 code says of its issuer.
type JoinIssuer struct {
	ID    string
	Key   ed25519.PublicKey
	Nonce []byte
}

// JoinCode is the tpk2 code for k from issuer with nonce.
func JoinCode(k Key, issuer ed25519.PublicKey, nonce []byte) string {
	b := make([]byte, 0, len(k)+len(issuer)+len(nonce))
	b = append(append(append(b, k[:]...), issuer...), nonce...)
	return joinCodePrefix + base64.RawURLEncoding.EncodeToString(b)
}

// ParseJoinCode reads a tpk2 or a tpk1 code; the issuer is nil for tpk1.
func ParseJoinCode(text string) (Key, *JoinIssuer, error) {
	var k Key
	if rest, ok := codeBody(text, joinCodePrefix); ok {
		b, err := base64.RawURLEncoding.DecodeString(rest)
		if err != nil || len(b) != len(k)+ed25519.PublicKeySize+nonceSize {
			return k, nil, ErrBadKeyCode
		}
		copy(k[:], b)
		pub := ed25519.PublicKey(append([]byte{}, b[len(k):len(k)+ed25519.PublicKeySize]...))
		if identity.WeakKey(pub) {
			return k, nil, ErrBadKeyCode
		}
		return k, &JoinIssuer{ID: identity.DeviceID(pub), Key: pub, Nonce: append([]byte{}, b[len(k)+ed25519.PublicKeySize:]...)}, nil
	}
	k, err := ParseKeyCode(text)
	return k, nil, err
}
