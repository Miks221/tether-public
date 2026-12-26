package identity

// Pairing over the relay (design D6). The node hands out a link that pins
// its key and carries a one-time secret of 128 bits; the new device proves
// it holds the secret with an HMAC over the handshake's h2 and its own key,
// inside the end-to-end channel, so the relay never sees anything it could
// use.

import (
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Miks221/tether-public/internal/protocol"
)

const (
	pairSecretSize = 16 // 128 bits
	// MaxPairName is the longest display name a pairing link carries, in
	// characters.
	MaxPairName = 64
)

// PairLink is what a relay pairing link carries.
type PairLink struct {
	Node   string            // the node's id
	Key    ed25519.PublicKey // the node's key, pinned by the device
	Secret []byte            // the one-time secret
	Expiry time.Time         // whole seconds
	Name   string            // the node's display name
}

type pairPayload struct {
	Node   string `json:"n"`
	Key    string `json:"k"`
	Secret string `json:"s"`
	Expiry int64  `json:"e"`
	Name   string `json:"nm"`
}

// URL is the link on the relay's host: the content travels in the URL
// fragment, which browsers do not send to the server.
func (l PairLink) URL(host string) string {
	raw, _ := json.Marshal(pairPayload{Node: l.Node, Key: EncodePublic(l.Key),
		Secret: base64.RawURLEncoding.EncodeToString(l.Secret), Expiry: l.Expiry.Unix(), Name: l.Name})
	return "https://" + host + "/#pair=" + base64.RawURLEncoding.EncodeToString(raw)
}

// ParsePairLink reads a link as URL makes it and returns the relay's host
// and what the link carries. The node's id must be the id of the key, the
// secret 128 bits and the name printable.
func ParsePairLink(s string) (string, PairLink, error) {
	bad := func(why string) (string, PairLink, error) {
		return "", PairLink{}, errors.New("identity: pairing link " + why)
	}
	u, err := url.Parse(strings.TrimSpace(s))
	if err != nil || u.Scheme != "https" || u.Host == "" || u.Port() != "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" {
		return bad("is not an https link to the relay")
	}
	enc, ok := strings.CutPrefix(u.Fragment, "pair=")
	if !ok {
		return bad("has no pairing")
	}
	raw, err := base64.RawURLEncoding.DecodeString(enc)
	if err != nil {
		return bad("is damaged")
	}
	var p pairPayload
	if json.Unmarshal(raw, &p) != nil {
		return bad("is damaged")
	}
	key, err := DecodePublic(p.Key)
	if err != nil || DeviceID(key) != p.Node {
		return bad("names a node its key does not match")
	}
	secret, err := base64.RawURLEncoding.DecodeString(p.Secret)
	if err != nil || len(secret) != pairSecretSize {
		return bad("carries no valid secret")
	}
	if p.Expiry <= 0 {
		return bad("has no expiry")
	}
	if !validPairName(p.Name) {
		return bad("has no valid name")
	}
	return strings.ToLower(u.Hostname()), PairLink{Node: p.Node, Key: key, Secret: secret, Expiry: time.Unix(p.Expiry, 0), Name: p.Name}, nil
}

func validPairName(s string) bool {
	if s == "" || !utf8.ValidString(s) || utf8.RuneCountInString(s) > MaxPairName {
		return false
	}
	for _, r := range s {
		if !unicode.IsPrint(r) {
			return false
		}
	}
	return true
}

// Fingerprint is a key's fingerprint for people to compare: the first 16
// characters of base32(sha256(key)), in groups of four.
func Fingerprint(pub ed25519.PublicKey) string {
	sum := sha256.Sum256(pub)
	s := base32.StdEncoding.EncodeToString(sum[:])[:16]
	return s[0:4] + "-" + s[4:8] + "-" + s[8:12] + "-" + s[12:16]
}

// PairProof is the proof of a link's secret for a handshake's h2 and the new
// device's key: hex HMAC-SHA256(secret, PrefixPair ‖ h2 ‖ key).
func PairProof(secret, h2 []byte, pub ed25519.PublicKey) string {
	m := hmac.New(sha256.New, secret)
	m.Write([]byte(protocol.PrefixPair))
	m.Write(h2)
	m.Write(pub)
	return hex.EncodeToString(m.Sum(nil))
}

// LinkPairer issues pairing link secrets: 128 random bits each, valid for
// a fixed time, usable once, kept only in memory.
type LinkPairer struct {
	mu   sync.Mutex
	ttl  time.Duration
	now  func() time.Time
	live map[string]time.Time // secret -> expiry
}

// NewLinkPairer creates a link pairer; ttl <= 0 means 5 minutes.
func NewLinkPairer(ttl time.Duration) *LinkPairer {
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	return &LinkPairer{ttl: ttl, now: time.Now, live: map[string]time.Time{}}
}

// Issue returns a new secret and its expiry (whole seconds, as the link
// carries it).
func (p *LinkPairer) Issue() ([]byte, time.Time, error) {
	secret := make([]byte, pairSecretSize)
	if _, err := rand.Read(secret); err != nil {
		return nil, time.Time{}, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.prune()
	exp := p.now().Add(p.ttl).Truncate(time.Second)
	p.live[string(secret)] = exp
	return secret, exp, nil
}

// Redeem consumes the live secret that proof (PairProof) was made with for
// h2 and pub. Any other proof leaves every secret as it was.
func (p *LinkPairer) Redeem(h2 []byte, pub ed25519.PublicKey, proof string) error {
	got, err := hex.DecodeString(proof)
	if err != nil || len(got) != sha256.Size {
		return ErrPairingInvalid
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.prune()
	for secret := range p.live {
		want, _ := hex.DecodeString(PairProof([]byte(secret), h2, pub))
		if hmac.Equal(got, want) {
			delete(p.live, secret)
			return nil
		}
	}
	return ErrPairingInvalid
}

// Until is the latest expiry of the live secrets; zero when none is live.
func (p *LinkPairer) Until() time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.prune()
	var until time.Time
	for _, exp := range p.live {
		if exp.After(until) {
			until = exp
		}
	}
	return until
}

func (p *LinkPairer) prune() {
	now := p.now()
	for s, exp := range p.live {
		if !now.Before(exp) {
			delete(p.live, s)
		}
	}
}
