// Package passkey lets a passkey (WebAuthn, ES256) approve new devices: the
// node keeps the public keys of the passkeys its owner registered
// (passkeys.json, 0600), and a device pairing over the relay may prove,
// instead of a link secret, that one of them signed for its device key.
//
// The passkey approves a device key once; the device then signs every
// request with its own key as any paired device does, so each device is
// still revoked on its own. The assertion's challenge binds the device key
// and a time (Challenge), not the handshake, so one Face ID pairs the same
// new device with every node that trusts the passkey; the device's own
// signature over the handshake proves it holds that key.
package passkey

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Miks221/tether-public/internal/fsutil"
)

// ProofPrefix marks a pairing proof that is a passkey assertion rather
// than a link secret's HMAC (which is hex).
const ProofPrefix = "pk1."

// Window is how far a pairing assertion's time may be from the node's.
const Window = 5 * time.Minute

// MaxCredentials bounds the passkeys a node keeps.
const MaxCredentials = 32

const (
	challengePrefix = "tether-passkey-pair-v1\n"
	maxName         = 64
	maxCredID       = 1023
	maxProof        = 3 << 10
	maxClientData   = 1 << 10
	maxAuthData     = 1 << 10
	maxSig          = 80
	maxFile         = 1 << 20
	flagUP          = 0x01
	flagUV          = 0x04
)

var (
	b64u          = base64.RawURLEncoding
	credIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{16,}$`)
)

// Errors.
var (
	ErrUnknown = errors.New("passkey: not a registered passkey")
	ErrInvalid = errors.New("passkey: invalid")
)

// Credential is one registered passkey.
type Credential struct {
	ID    string `json:"id"`    // the credential id, base64url without padding
	Key   string `json:"key"`   // its public key, SPKI DER, base64url without padding
	Name  string `json:"name"`  // what the owner calls it
	Added int64  `json:"added"` // unix ms
	By    string `json:"by"`    // the device that registered it, or "local"
}

// PublicKey parses the credential's key: P-256 only.
func (c Credential) PublicKey() (*ecdsa.PublicKey, error) {
	raw, err := b64u.DecodeString(c.Key)
	if err != nil {
		return nil, fmt.Errorf("%w: key is not base64url", ErrInvalid)
	}
	k, err := x509.ParsePKIXPublicKey(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: key is not SPKI", ErrInvalid)
	}
	pub, ok := k.(*ecdsa.PublicKey)
	if !ok || pub.Curve != elliptic.P256() {
		return nil, fmt.Errorf("%w: key is not P-256", ErrInvalid)
	}
	return pub, nil
}

// Check validates the fields a caller supplies.
func (c Credential) Check() error {
	if len(c.ID) > maxCredID || !credIDPattern.MatchString(c.ID) {
		return fmt.Errorf("%w: credential id", ErrInvalid)
	}
	if c.Name == "" || len(c.Name) > maxName || !utf8.ValidString(c.Name) || strings.ContainsAny(c.Name, "\t\n\r") {
		return fmt.Errorf("%w: name", ErrInvalid)
	}
	_, err := c.PublicKey()
	return err
}

// Line is the credential as one line for `tether passkey add` on another
// node: id, key and name separated by tabs.
func (c Credential) Line() string { return c.ID + "\t" + c.Key + "\t" + c.Name }

// ParseLine reads Line's output.
func ParseLine(s string) (Credential, error) {
	parts := strings.SplitN(strings.TrimSpace(s), "\t", 3)
	if len(parts) != 3 {
		return Credential{}, fmt.Errorf("%w: a line is id, key and name separated by tabs", ErrInvalid)
	}
	c := Credential{ID: parts[0], Key: parts[1], Name: parts[2]}
	return c, c.Check()
}

// Store is the node's registered passkeys.
type Store struct {
	path string
	mu   sync.Mutex
	list []Credential
}

// Open loads path (missing = none).
func Open(path string) (*Store, error) {
	s := &Store{path: path}
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, fmt.Errorf("passkey: stat store: %w", err)
	}
	if info.Size() > maxFile {
		return nil, fmt.Errorf("passkey: store larger than %d bytes", maxFile)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o022 != 0 {
		return nil, fmt.Errorf("passkey: %s is writable by others (mode %v); chmod 600 it", path, info.Mode().Perm())
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("passkey: read store: %w", err)
	}
	if err := json.Unmarshal(raw, &s.list); err != nil {
		return nil, fmt.Errorf("passkey: parse store: %w", err)
	}
	return s, nil
}

// Add registers c; the same id again keeps the first and reports false.
func (s *Store) Add(c Credential) (bool, error) {
	if err := c.Check(); err != nil {
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, old := range s.list {
		if old.ID == c.ID {
			return false, nil
		}
	}
	if len(s.list) >= MaxCredentials {
		return false, fmt.Errorf("%w: already %d passkeys; revoke one first", ErrInvalid, MaxCredentials)
	}
	return true, s.saveLocked(append(append([]Credential{}, s.list...), c))
}

// Remove drops the credential with id; false when there was none.
func (s *Store) Remove(id string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var keep []Credential
	for _, c := range s.list {
		if c.ID != id {
			keep = append(keep, c)
		}
	}
	if len(keep) == len(s.list) {
		return false, nil
	}
	return true, s.saveLocked(keep)
}

// List returns the credentials, oldest first.
func (s *Store) List() []Credential {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := append([]Credential(nil), s.list...)
	sort.SliceStable(out, func(i, j int) bool { return out[i].Added < out[j].Added })
	return out
}

// Len counts the credentials.
func (s *Store) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.list)
}

func (s *Store) get(id string) (Credential, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.list {
		if c.ID == id {
			return c, true
		}
	}
	return Credential{}, false
}

func (s *Store) saveLocked(list []Credential) error {
	if list == nil {
		list = []Credential{}
	}
	raw, err := json.Marshal(list)
	if err != nil {
		return fmt.Errorf("passkey: encode store: %w", err)
	}
	if err := fsutil.WriteFileAtomic(s.path, raw, 0o600); err != nil {
		return fmt.Errorf("passkey: save store: %w", err)
	}
	s.list = list
	return nil
}

// Challenge is what a pairing assertion signs: the new device's Ed25519 key
// and the time (unix ms) the page asked at.
func Challenge(devicePub []byte, ts int64) []byte {
	var t [8]byte
	binary.BigEndian.PutUint64(t[:], uint64(ts))
	h := sha256.New()
	h.Write([]byte(challengePrefix))
	h.Write(devicePub)
	h.Write(t[:])
	return h.Sum(nil)
}

// Assertion is a WebAuthn assertion as it travels in a pairing proof.
type Assertion struct {
	Cred       string `json:"c"` // credential id, base64url
	AuthData   string `json:"a"` // authenticatorData, base64url
	ClientData string `json:"d"` // clientDataJSON, base64url
	Sig        string `json:"s"` // ASN.1 ECDSA signature, base64url
	TS         int64  `json:"t"` // what Challenge took, unix ms
}

// ParseProof reads a pairing proof that starts with ProofPrefix.
func ParseProof(proof string) (Assertion, error) {
	body, ok := strings.CutPrefix(proof, ProofPrefix)
	if !ok || len(proof) > maxProof {
		return Assertion{}, fmt.Errorf("%w: not a passkey proof", ErrInvalid)
	}
	raw, err := b64u.DecodeString(body)
	if err != nil {
		return Assertion{}, fmt.Errorf("%w: proof is not base64url", ErrInvalid)
	}
	var a Assertion
	if err := json.Unmarshal(raw, &a); err != nil {
		return Assertion{}, fmt.Errorf("%w: proof is not JSON", ErrInvalid)
	}
	return a, nil
}

// Proof is the inverse of ParseProof (for tests and other clients).
func (a Assertion) Proof() string {
	raw, _ := json.Marshal(a)
	return ProofPrefix + b64u.EncodeToString(raw)
}

// Verify checks a pairing assertion for devicePub against the registered
// passkeys: a known credential, signed over authenticatorData ‖
// SHA-256(clientDataJSON), for this relay host as RP id and https origin,
// user present and verified, of type webauthn.get, over Challenge(devicePub,
// TS) with TS within Window of now. It returns the credential.
func (s *Store) Verify(a Assertion, devicePub []byte, host string, now time.Time) (Credential, error) {
	c, ok := s.get(a.Cred)
	if !ok {
		return Credential{}, ErrUnknown
	}
	if d := now.Sub(time.UnixMilli(a.TS)); d > Window || d < -Window {
		return Credential{}, fmt.Errorf("%w: the assertion's time is off", ErrInvalid)
	}
	pub, err := c.PublicKey()
	if err != nil {
		return Credential{}, err
	}
	auth, err1 := b64u.DecodeString(a.AuthData)
	client, err2 := b64u.DecodeString(a.ClientData)
	sig, err3 := b64u.DecodeString(a.Sig)
	if err1 != nil || err2 != nil || err3 != nil || len(auth) < 37 || len(auth) > maxAuthData || len(client) > maxClientData || len(sig) > maxSig {
		return Credential{}, fmt.Errorf("%w: assertion fields", ErrInvalid)
	}
	rp := sha256.Sum256([]byte(host))
	if string(auth[:32]) != string(rp[:]) {
		return Credential{}, fmt.Errorf("%w: another RP", ErrInvalid)
	}
	if auth[32]&flagUP == 0 || auth[32]&flagUV == 0 {
		return Credential{}, fmt.Errorf("%w: user not present and verified", ErrInvalid)
	}
	var cd struct {
		Type        string `json:"type"`
		Challenge   string `json:"challenge"`
		Origin      string `json:"origin"`
		CrossOrigin bool   `json:"crossOrigin"`
	}
	if err := json.Unmarshal(client, &cd); err != nil {
		return Credential{}, fmt.Errorf("%w: client data", ErrInvalid)
	}
	want := b64u.EncodeToString(Challenge(devicePub, a.TS))
	if cd.Type != "webauthn.get" || strings.TrimRight(cd.Challenge, "=") != want || cd.Origin != "https://"+host || cd.CrossOrigin {
		return Credential{}, fmt.Errorf("%w: client data does not match", ErrInvalid)
	}
	cdHash := sha256.Sum256(client)
	digest := sha256.Sum256(append(append([]byte{}, auth...), cdHash[:]...))
	if !ecdsa.VerifyASN1(pub, digest[:], sig) {
		return Credential{}, fmt.Errorf("%w: signature", ErrInvalid)
	}
	return c, nil
}
