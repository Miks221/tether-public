package identity

// One-conversation share links over the relay. The node hands out a link
// that pins its key and carries a 128-bit secret in the URL fragment; a
// guest proves it holds the secret with an HMAC over the handshake's h2
// and its own key (prefix sh1.), inside the end-to-end channel, so the
// relay never sees anything it could use. The guest key is stored under
// the share, never in the device roster.

import (
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"time"

	"github.com/Miks221/tether-public/internal/protocol"
)

// ShareProofPrefix marks a pairing-mode proof that is a share secret's
// HMAC rather than a pairing link's hex HMAC or a passkey assertion.
const ShareProofPrefix = "sh1."

const shareSecretSize = 16

// ShareLink is what a conversation-share link carries.
type ShareLink struct {
	Node   string            // the node's id
	Key    ed25519.PublicKey // the node's key, pinned by the guest
	Share  string            // the share's id
	Secret []byte            // the 128-bit secret
	Expiry time.Time         // whole seconds; zero means never
	Name   string            // the node's display name
	Mode   string            // send | approve | read; empty on old links
}

type sharePayload struct {
	V      int    `json:"v"`
	Node   string `json:"n"`
	Key    string `json:"k"`
	Share  string `json:"i"`
	Secret string `json:"s"`
	Expiry int64  `json:"e"`
	Name   string `json:"nm"`
	Mode   string `json:"m,omitempty"`
}

type shareProofJSON struct {
	ID  string `json:"i"`
	MAC string `json:"m"`
}

// URL is the link on the relay's host: the content travels in the URL
// fragment, which browsers do not send to the server.
func (l ShareLink) URL(host string) string {
	exp := int64(0)
	if !l.Expiry.IsZero() {
		exp = l.Expiry.Unix()
	}
	mode := l.Mode
	if mode != "send" && mode != "approve" && mode != "read" {
		mode = ""
	}
	raw, _ := json.Marshal(sharePayload{V: 1, Node: l.Node, Key: EncodePublic(l.Key),
		Share: l.Share, Secret: base64.RawURLEncoding.EncodeToString(l.Secret), Expiry: exp, Name: l.Name, Mode: mode})
	return "https://" + host + "/#share=" + base64.RawURLEncoding.EncodeToString(raw)
}

// ParseShareLink reads a link as URL makes it and returns the relay's host
// and what the link carries. The node's id must be the id of the key, the
// secret 128 bits, v 1, and a positive expiry must still be in the future.
func ParseShareLink(s string) (string, ShareLink, error) {
	bad := func(why string) (string, ShareLink, error) {
		return "", ShareLink{}, errors.New("identity: share link " + why)
	}
	u, err := url.Parse(strings.TrimSpace(s))
	if err != nil || u.Scheme != "https" || u.Host == "" || u.Port() != "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" {
		return bad("is not an https link to the relay")
	}
	enc, ok := strings.CutPrefix(u.Fragment, "share=")
	if !ok {
		return bad("has no share")
	}
	raw, err := base64.RawURLEncoding.DecodeString(enc)
	if err != nil {
		return bad("is damaged")
	}
	var p sharePayload
	if json.Unmarshal(raw, &p) != nil {
		return bad("is damaged")
	}
	if p.V != 1 {
		return bad("is not version 1")
	}
	if p.Share == "" {
		return bad("names no share")
	}
	key, err := DecodePublic(p.Key)
	if err != nil || DeviceID(key) != p.Node {
		return bad("names a node its key does not match")
	}
	secret, err := base64.RawURLEncoding.DecodeString(p.Secret)
	if err != nil || len(secret) != shareSecretSize {
		return bad("carries no valid secret")
	}
	if p.Expiry < 0 {
		return bad("has no valid expiry")
	}
	if p.Expiry > 0 && time.Now().Unix() >= p.Expiry {
		return bad("has expired")
	}
	if !validPairName(p.Name) {
		return bad("has no valid name")
	}
	var exp time.Time
	if p.Expiry > 0 {
		exp = time.Unix(p.Expiry, 0)
	}
	mode := p.Mode
	if mode != "send" && mode != "approve" && mode != "read" {
		mode = ""
	}
	return strings.ToLower(u.Hostname()), ShareLink{Node: p.Node, Key: key, Share: p.Share, Secret: secret, Expiry: exp, Name: p.Name, Mode: mode}, nil
}

// ShareProof is the proof of a share's secret for a handshake's h2 and the
// guest's key: sh1. + base64url(JSON{i, m}) where m is standard base64 of
// HMAC-SHA256(secret, PrefixShare ‖ h2 ‖ key).
func ShareProof(shareID string, secret, h2 []byte, pub ed25519.PublicKey) string {
	raw, _ := json.Marshal(shareProofJSON{ID: shareID, MAC: base64.StdEncoding.EncodeToString(shareMAC(secret, h2, pub))})
	return ShareProofPrefix + base64.RawURLEncoding.EncodeToString(raw)
}

// ParseShareProof reads a pairing-mode proof that starts with ShareProofPrefix.
func ParseShareProof(proof string) (shareID string, mac []byte, err error) {
	body, ok := strings.CutPrefix(proof, ShareProofPrefix)
	if !ok {
		return "", nil, errors.New("identity: not a share proof")
	}
	raw, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil {
		return "", nil, errors.New("identity: share proof is damaged")
	}
	var p shareProofJSON
	if json.Unmarshal(raw, &p) != nil || p.ID == "" {
		return "", nil, errors.New("identity: share proof is damaged")
	}
	mac, err = base64.StdEncoding.DecodeString(p.MAC)
	if err != nil || len(mac) != sha256.Size {
		return "", nil, errors.New("identity: share proof is damaged")
	}
	return p.ID, mac, nil
}

// ShareMACEqual reports whether mac is HMAC-SHA256(secret, PrefixShare ‖ h2 ‖ pub).
func ShareMACEqual(secret, h2 []byte, pub ed25519.PublicKey, mac []byte) bool {
	return hmac.Equal(mac, shareMAC(secret, h2, pub))
}

func shareMAC(secret, h2 []byte, pub ed25519.PublicKey) []byte {
	m := hmac.New(sha256.New, secret)
	m.Write([]byte(protocol.PrefixShare))
	m.Write(h2)
	m.Write(pub)
	return m.Sum(nil)
}
