package e2e

import (
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"
	"unicode/utf8"

	"github.com/Miks221/tether-public/internal/identity"
	"github.com/Miks221/tether-public/internal/protocol"
)

const (
	magic      = "TE2E"
	version    = 0x01
	keySize    = 32
	randomSize = 16
	sigSize    = ed25519.SignatureSize
	c1Size     = len(magic) + 2 + keySize + randomSize // 54
	maxN1      = 1 + 255 + 2*keySize + sigSize
	maxHello   = 4 << 10 // plaintext of C2 and N2
	keysInfo   = "tether-e2e-v1 keys"
)

// Client is what the client's side of a handshake needs: the node it means
// to reach, as pinned when the device paired with it (or as a pairing link
// names it), and how it proves who it is.
type Client struct {
	Mode    Mode
	NodeID  string
	NodeKey ed25519.PublicKey
	// Device signs C2 in session mode.
	Device *identity.Identity
	// Pairing makes C2 in pairing mode from h2, which the link secret's
	// proof covers and the new device's key signs (D6).
	Pairing func(h2 []byte) (*Pairing, error)

	rand io.Reader // nil: crypto/rand; tests repeat a handshake on fixed keys
}

// Node is what the node's side of a handshake needs.
type Node struct {
	Identity *identity.Identity // signs N1; its id is the node's
	Name     string             // the node's display name, in N2
	// Mode is the mode the relay opened the session for (its open.mode); a
	// C1 for the other one is refused before N1.
	Mode Mode
	// Device returns the key of a paired device, nil for any other id. A
	// session-mode C2 is accepted when its device has a key here and its
	// signature over PrefixE2EClient ‖ h2 verifies with that key.
	Device func(id string) ed25519.PublicKey
	// Pair decides on a pairing-mode C2 once its signature over
	// PrefixE2EClient ‖ h2 verified with the key it carries: the proof of
	// the link secret, the enrolment (D6). An error refuses it; its text
	// goes into Accept's error, so it names no secret.
	Pair func(h2 []byte, p *Pairing) error

	rand io.Reader // nil: crypto/rand
}

// clientProof is C2, the client's first frame: in session mode the device
// and its signature, in pairing mode the pairing.
type clientProof struct {
	Device  string   // session mode: the device's id
	Sig     string   // session mode: base64 Ed25519(device key, PrefixE2EClient ‖ h2)
	Pairing *Pairing // pairing mode
}

// Pairing is C2 of a pairing-mode handshake (D6), as its fields travel.
type Pairing struct {
	Pub        string `json:"pub"`         // the device's Ed25519 key, base64
	Name       string `json:"name"`        // the device's name
	KeyStorage string `json:"key_storage"` // how the device keeps its key: "non-exportable" or "exportable"
	Proof      string `json:"proof"`       // hex HMAC-SHA256(link secret, PrefixPair ‖ h2 ‖ device key)
	Sig        string `json:"sig"`         // base64 Ed25519(device key, PrefixE2EClient ‖ h2)
}

// Dial runs the client's side of a handshake on c and returns the session.
// N1 must name the pinned node with its pinned key and carry its signature
// before anything but C1 goes out: otherwise Dial closes c with CloseAuth
// and returns ErrNodeKey. Every other failure closes c too.
func Dial(ctx context.Context, c Conn, cfg Client) (*Session, error) {
	h := startHandshake(c)
	if err := cfg.check(); err != nil {
		return h.fail(CloseNormal, err)
	}
	r := randomness(cfg.rand)
	eph, err := newEphemeral(r)
	if err != nil {
		return h.fail(CloseNormal, err)
	}
	random := make([]byte, randomSize)
	if _, err := io.ReadFull(r, random); err != nil {
		return h.fail(CloseNormal, fmt.Errorf("e2e: client random: %w", err))
	}
	c1 := marshalC1(cfg.Mode, eph.PublicKey().Bytes(), random)
	if err := h.g.Write(ctx, c1); err != nil {
		return h.fail(CloseNormal, fmt.Errorf("e2e: sending C1: %w", err))
	}
	raw, code, err := h.read(ctx, "N1")
	if err != nil {
		return h.fail(code, err)
	}
	n1, err := parseN1(raw)
	if err != nil {
		return h.fail(CloseProtocol, err)
	}
	h1, err := cfg.checkN1(c1, n1)
	if err != nil {
		return h.fail(CloseAuth, err)
	}
	ss, err := sharedSecret(eph, n1.eph)
	if err != nil {
		return h.fail(CloseProtocol, err)
	}
	h2 := hashOf(h1, n1.sig)
	s, err := keyedSession(h.g, ss, h2, true)
	if err != nil {
		return h.fail(CloseNormal, err)
	}
	c2, err := cfg.c2(h2)
	if err != nil {
		return h.fail(CloseNormal, err)
	}
	frame, err := s.send.seal(c2)
	if err != nil {
		return h.fail(CloseNormal, err)
	}
	if err := h.g.Write(ctx, frame); err != nil {
		return h.fail(CloseNormal, fmt.Errorf("e2e: sending C2: %w", err))
	}
	if raw, code, err = h.read(ctx, "N2"); err != nil {
		return h.fail(code, err)
	}
	plain, code, err := s.recv.open(raw)
	if err != nil {
		return h.fail(code, err)
	}
	w, err := parseN2(plain)
	switch {
	case err != nil:
		return h.fail(CloseProtocol, err)
	case !w.OK:
		return h.fail(CloseAuth, ErrRefused)
	case w.Node != cfg.NodeID:
		return h.fail(CloseProtocol, fmt.Errorf("%w: N2 names another node", ErrProtocol))
	}
	if err := h.done(); err != nil {
		return nil, err
	}
	s.node = w.Name
	return s, nil
}

// Accept runs the node's side of a handshake on c and returns the session,
// bound to the device C2 authenticated. Every failure closes c: a C1 for
// another mode than cfg.Mode with CloseAuth before N1 goes out, a C2 the
// node does not accept with CloseAuth after an N2 that says so.
//
// A pairing-mode session is only the pairing's (D6): once Accept returns,
// the caller closes it without serving anything on it, and the new device
// opens a session-mode session to use the node.
func Accept(ctx context.Context, c Conn, cfg Node) (*Session, error) {
	h := startHandshake(c)
	if err := cfg.check(); err != nil {
		return h.fail(CloseNormal, err)
	}
	raw, code, err := h.read(ctx, "C1")
	if err != nil {
		return h.fail(code, err)
	}
	c1, code, err := parseC1(raw)
	if err != nil {
		return h.fail(code, err)
	}
	if c1.mode != cfg.Mode {
		return h.fail(CloseAuth, ErrMode)
	}
	eph, err := newEphemeral(randomness(cfg.rand))
	if err != nil {
		return h.fail(CloseNormal, err)
	}
	ss, err := sharedSecret(eph, c1.eph)
	if err != nil {
		return h.fail(CloseProtocol, err)
	}
	n1 := signN1(cfg.Identity, raw, eph.PublicKey().Bytes())
	if err := h.g.Write(ctx, n1); err != nil {
		return h.fail(CloseNormal, fmt.Errorf("e2e: sending N1: %w", err))
	}
	unsigned, sig := n1[:len(n1)-sigSize], n1[len(n1)-sigSize:]
	h2 := hashOf(hashOf(raw, unsigned), sig)
	s, err := keyedSession(h.g, ss, h2, false)
	if err != nil {
		return h.fail(CloseNormal, err)
	}
	if raw, code, err = h.read(ctx, "C2"); err != nil {
		return h.fail(code, err)
	}
	plain, code, err := s.recv.open(raw)
	if err != nil {
		return h.fail(code, err)
	}
	c2, err := parseC2(cfg.Mode, plain)
	if err != nil {
		return h.fail(CloseProtocol, err)
	}
	device, err := cfg.admit(h2, c2)
	if err != nil {
		if frame, serr := s.send.seal(marshalN2Refused()); serr == nil {
			_ = h.g.Write(ctx, frame)
		}
		return h.fail(CloseAuth, err)
	}
	frame, err := s.send.seal(marshalN2(cfg.Identity.ID(), cfg.Name))
	if err != nil {
		return h.fail(CloseNormal, err)
	}
	if err := h.g.Write(ctx, frame); err != nil {
		return h.fail(CloseNormal, fmt.Errorf("e2e: sending N2: %w", err))
	}
	if err := h.done(); err != nil {
		return nil, err
	}
	s.device = device
	return s, nil
}

// handshake is a handshake under way on g: g closes with CloseTimeout once
// handshakeTimeout has passed.
type handshake struct {
	g     *guard
	timer *time.Timer
}

func startHandshake(c Conn) *handshake {
	g := &guard{Conn: c}
	return &handshake{g: g, timer: time.AfterFunc(handshakeTimeout, func() { g.end(CloseTimeout) })}
}

// read returns the next message, which must be binary, or the code to
// close with.
func (h *handshake) read(ctx context.Context, what string) ([]byte, int, error) {
	binary, msg, err := h.g.Read(ctx)
	switch {
	case err != nil:
		return nil, CloseNormal, fmt.Errorf("e2e: waiting for %s: %w", what, err)
	case !binary:
		return nil, CloseProtocol, fmt.Errorf("%w: %s came as a text message", ErrProtocol, what)
	}
	return msg, 0, nil
}

// fail closes the connection with code and returns err, or ErrTimeout when
// the time had run out first.
func (h *handshake) fail(code int, err error) (*Session, error) {
	h.timer.Stop()
	h.g.end(code)
	if h.g.closedWith() == CloseTimeout {
		return nil, ErrTimeout
	}
	return nil, err
}

// done ends a handshake that went through, unless its time ran out.
func (h *handshake) done() error {
	if !h.timer.Stop() {
		return ErrTimeout
	}
	return nil
}

func randomness(r io.Reader) io.Reader {
	if r == nil {
		return rand.Reader
	}
	return r
}

func (cfg *Client) check() error {
	switch {
	case cfg.NodeID == "" || len(cfg.NodeKey) != ed25519.PublicKeySize:
		return errors.New("e2e: no node pinned to dial")
	case cfg.Mode == ModeSession && cfg.Device == nil:
		return errors.New("e2e: no device to sign C2")
	case cfg.Mode == ModePairing && cfg.Pairing == nil:
		return errors.New("e2e: no pairing to send")
	case cfg.Mode != ModeSession && cfg.Mode != ModePairing:
		return fmt.Errorf("e2e: unknown mode %d", cfg.Mode)
	}
	return nil
}

func (cfg *Node) check() error {
	switch {
	case cfg.Identity == nil:
		return errors.New("e2e: no node identity")
	case len(marshalN2(cfg.Identity.ID(), cfg.Name)) > maxHello:
		return errors.New("e2e: the node's name does not fit in N2")
	case cfg.Mode == ModeSession && cfg.Device == nil:
		return errors.New("e2e: no devices to check C2 against")
	case cfg.Mode == ModePairing && cfg.Pair == nil:
		return errors.New("e2e: nothing to decide on a pairing")
	case cfg.Mode != ModeSession && cfg.Mode != ModePairing:
		return fmt.Errorf("e2e: unknown mode %d", cfg.Mode)
	}
	return nil
}

// checkN1 checks N1 against the pinned node and returns h1: its id is the
// id of its key, both are the pinned ones, and its signature over h1
// verifies with that key (crypto/ed25519 refuses S ≥ L, as e2e.js does).
func (cfg *Client) checkN1(c1 []byte, m *nodeHello) ([]byte, error) {
	h1 := hashOf(c1, m.unsigned)
	if m.node != identity.DeviceID(m.key) || m.node != cfg.NodeID || !m.key.Equal(cfg.NodeKey) || !identity.Verify(m.key, nodeSigningBytes(h1), m.sig) {
		return nil, ErrNodeKey
	}
	return h1, nil
}

// c2 is the plaintext of the client's C2 for h2.
func (cfg *Client) c2(h2 []byte) ([]byte, error) {
	if cfg.Mode == ModePairing {
		p, err := cfg.Pairing(h2)
		if err != nil {
			return nil, fmt.Errorf("e2e: pairing: %w", err)
		}
		if p == nil {
			return nil, errors.New("e2e: pairing: nothing to send")
		}
		return marshalC2(&clientProof{Pairing: p})
	}
	sig := cfg.Device.Sign(clientSigningBytes(h2))
	return marshalC2(&clientProof{Device: cfg.Device.ID(), Sig: base64.StdEncoding.EncodeToString(sig)})
}

// admit decides on C2 and returns the device the session is then for.
func (cfg *Node) admit(h2 []byte, c2 *clientProof) (string, error) {
	if cfg.Mode == ModePairing {
		pub, err := identity.DecodePublic(c2.Pairing.Pub)
		if err != nil {
			return "", fmt.Errorf("%w: the pairing's key is not an Ed25519 key", ErrRefused)
		}
		if identity.WeakKey(pub) {
			return "", fmt.Errorf("%w: the pairing's key is of small order or not canonically encoded", ErrRefused)
		}
		if !verifyClient(pub, h2, c2.Pairing.Sig) {
			return "", fmt.Errorf("%w: the pairing's signature does not verify", ErrRefused)
		}
		if err := cfg.Pair(h2, c2.Pairing); err != nil {
			return "", fmt.Errorf("%w: %w", ErrRefused, err)
		}
		return identity.DeviceID(pub), nil
	}
	pub := cfg.Device(c2.Device)
	if len(pub) != ed25519.PublicKeySize || identity.DeviceID(pub) != c2.Device {
		return "", fmt.Errorf("%w: the device is not paired", ErrRefused)
	}
	if !verifyClient(pub, h2, c2.Sig) {
		return "", fmt.Errorf("%w: the device's signature does not verify", ErrRefused)
	}
	return c2.Device, nil
}

// verifyClient checks a base64 signature over PrefixE2EClient ‖ h2.
func verifyClient(pub ed25519.PublicKey, h2 []byte, sig string) bool {
	raw, err := base64.StdEncoding.DecodeString(sig)
	return err == nil && identity.Verify(pub, clientSigningBytes(h2), raw)
}

func nodeSigningBytes(h1 []byte) []byte   { return append([]byte(protocol.PrefixE2ENode), h1...) }
func clientSigningBytes(h2 []byte) []byte { return append([]byte(protocol.PrefixE2EClient), h2...) }

func hashOf(parts ...[]byte) []byte {
	h := sha256.New()
	for _, p := range parts {
		h.Write(p)
	}
	return h.Sum(nil)
}

// newEphemeral is an X25519 key from 32 bytes of r.
func newEphemeral(r io.Reader) (*ecdh.PrivateKey, error) {
	secret := make([]byte, keySize)
	if _, err := io.ReadFull(r, secret); err != nil {
		return nil, fmt.Errorf("e2e: ephemeral key: %w", err)
	}
	return ecdh.X25519().NewPrivateKey(secret)
}

// sharedSecret is X25519 of priv and the other end's ephemeral key. A key of
// low order makes it all zero, which crypto/ecdh refuses.
func sharedSecret(priv *ecdh.PrivateKey, peer []byte) ([]byte, error) {
	pub, err := ecdh.X25519().NewPublicKey(peer)
	if err != nil {
		return nil, fmt.Errorf("%w: an ephemeral key of %d bytes", ErrProtocol, len(peer))
	}
	ss, err := priv.ECDH(pub)
	if err != nil {
		return nil, fmt.Errorf("%w: an ephemeral key of low order", ErrProtocol)
	}
	return ss, nil
}

// sessionKeys splits HKDF-SHA256(ss, salt h2, info keysInfo) into the
// client→node key and the node→client key.
func sessionKeys(ss, h2 []byte) (c2n, n2c []byte, err error) {
	okm, err := hkdf.Key(sha256.New, ss, h2, keysInfo, 2*keySize)
	if err != nil {
		return nil, nil, fmt.Errorf("e2e: session keys: %w", err)
	}
	return okm[:keySize], okm[keySize:], nil
}

func keyedSession(g *guard, ss, h2 []byte, client bool) (*Session, error) {
	c2n, n2c, err := sessionKeys(ss, h2)
	if err != nil {
		return nil, err
	}
	return newSession(g, c2n, n2c, client)
}

// clientHello is a parsed C1.
type clientHello struct {
	mode        Mode
	eph, random []byte
}

func marshalC1(mode Mode, eph, random []byte) []byte {
	b := make([]byte, 0, c1Size)
	b = append(b, magic...)
	b = append(b, version, byte(mode))
	b = append(b, eph...)
	return append(b, random...)
}

// parseC1 reads C1, or says which code to close with.
func parseC1(b []byte) (*clientHello, int, error) {
	switch {
	case len(b) < len(magic)+2 || string(b[:len(magic)]) != magic:
		return nil, CloseProtocol, fmt.Errorf("%w: C1 is not a tether handshake", ErrProtocol)
	case b[len(magic)] != version:
		return nil, CloseVersion, fmt.Errorf("%w: C1 is of handshake version %d", ErrProtocol, b[len(magic)])
	case len(b) != c1Size:
		return nil, CloseProtocol, fmt.Errorf("%w: C1 of %d bytes", ErrProtocol, len(b))
	}
	mode := Mode(b[len(magic)+1])
	if mode != ModeSession && mode != ModePairing {
		return nil, CloseProtocol, fmt.Errorf("%w: C1 of mode %d", ErrProtocol, mode)
	}
	at := len(magic) + 2
	return &clientHello{mode: mode, eph: b[at : at+keySize], random: b[at+keySize:]}, 0, nil
}

// nodeHello is a parsed N1.
type nodeHello struct {
	node     string
	key      ed25519.PublicKey
	eph, sig []byte
	unsigned []byte // what h1 covers of it
}

// marshalN1 is N1 up to its signature; node is 1 to 255 bytes.
func marshalN1(node string, key ed25519.PublicKey, eph []byte) []byte {
	b := make([]byte, 0, 1+len(node)+2*keySize+sigSize)
	b = append(b, byte(len(node)))
	b = append(b, node...)
	b = append(b, key...)
	return append(b, eph...)
}

// signN1 is the node's N1 for C1 c1, with its ephemeral key eph.
func signN1(id *identity.Identity, c1, eph []byte) []byte {
	unsigned := marshalN1(id.ID(), id.Public(), eph)
	return append(unsigned, id.Sign(nodeSigningBytes(hashOf(c1, unsigned)))...)
}

func parseN1(b []byte) (*nodeHello, error) {
	if len(b) == 0 || b[0] == 0 || len(b) != 1+int(b[0])+2*keySize+sigSize {
		return nil, fmt.Errorf("%w: N1 of %d bytes", ErrProtocol, len(b))
	}
	at := 1 + int(b[0])
	if !utf8.Valid(b[1:at]) {
		return nil, fmt.Errorf("%w: N1's node id is not UTF-8", ErrProtocol)
	}
	return &nodeHello{
		node: string(b[1:at]), key: ed25519.PublicKey(b[at : at+keySize]), eph: b[at+keySize : at+2*keySize],
		sig: b[at+2*keySize:], unsigned: b[:at+2*keySize],
	}, nil
}

func marshalC2(c *clientProof) ([]byte, error) {
	if c.Pairing != nil {
		return json.Marshal(struct {
			Pair *Pairing `json:"pair"`
		}{c.Pairing})
	}
	return json.Marshal(struct {
		Device string `json:"device"`
		Sig    string `json:"sig"`
	}{c.Device, c.Sig})
}

// parseC2 reads C2 of a session in mode: exactly the members of the mode's
// shape, each a non-empty string.
func parseC2(mode Mode, b []byte) (*clientProof, error) {
	bad := fmt.Errorf("%w: C2 is not of the mode's shape", ErrProtocol)
	if len(b) > maxHello {
		return nil, bad
	}
	if mode == ModeSession {
		v, ok := stringMembers(b, "device", "sig")
		if !ok {
			return nil, bad
		}
		return &clientProof{Device: v[0], Sig: v[1]}, nil
	}
	var top map[string]json.RawMessage
	if json.Unmarshal(b, &top) != nil || len(top) != 1 || top["pair"] == nil {
		return nil, bad
	}
	v, ok := stringMembers(top["pair"], "pub", "name", "key_storage", "proof", "sig")
	if !ok {
		return nil, bad
	}
	return &clientProof{Pairing: &Pairing{Pub: v[0], Name: v[1], KeyStorage: v[2], Proof: v[3], Sig: v[4]}}, nil
}

// stringMembers reads b as a JSON object with the members names and no
// others, each a non-empty string, and returns them in that order.
func stringMembers(b []byte, names ...string) ([]string, bool) {
	var obj map[string]json.RawMessage
	if json.Unmarshal(b, &obj) != nil || len(obj) != len(names) {
		return nil, false
	}
	out := make([]string, len(names))
	for i, n := range names {
		raw, ok := obj[n]
		if !ok || json.Unmarshal(raw, &out[i]) != nil || out[i] == "" {
			return nil, false
		}
	}
	return out, true
}

// welcome is a parsed N2.
type welcome struct {
	OK   bool
	Node string
	Name string
}

func marshalN2(node, name string) []byte {
	b, _ := json.Marshal(struct {
		OK   bool   `json:"ok"`
		Node string `json:"node"`
		Name string `json:"name"`
	}{true, node, name})
	return b
}

// marshalN2Refused is N2 for a C2 the node does not accept: a bare
// unauthorized, whatever the reason.
func marshalN2Refused() []byte {
	b, _ := json.Marshal(struct {
		OK    bool            `json:"ok"`
		Error *protocol.Error `json:"error"`
	}{false, &protocol.Error{Code: protocol.CodeUnauthorized}})
	return b
}

func parseN2(b []byte) (*welcome, error) {
	var w struct {
		OK   *bool  `json:"ok"`
		Node string `json:"node"`
		Name string `json:"name"`
	}
	if len(b) > maxHello || json.Unmarshal(b, &w) != nil || w.OK == nil || *w.OK && w.Node == "" {
		return nil, fmt.Errorf("%w: N2 is not a node's answer", ErrProtocol)
	}
	return &welcome{OK: *w.OK, Node: w.Node, Name: w.Name}, nil
}
