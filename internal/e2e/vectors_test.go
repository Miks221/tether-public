package e2e

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/identity"
	"github.com/Miks221/tether-public/internal/protocol"
)

var update = flag.Bool("update", false, "write testdata/vectors.json from the fixed seeds")

const vectorsFile = "testdata/vectors.json"

// vectors is testdata/vectors.json: what design D3 makes of fixed seeds,
// for this package (TestE2EVectors) and web/app/e2e.js
// (TestBrowserE2EVectors). Byte strings are hex. makeVectors writes it out
// from D3 with the standard library only, apart from the package's code;
// signatures in it are only checked to verify, never compared.
type vectors struct {
	About     string          `json:"about"`
	Request   requestVector   `json:"request"`
	Handshake handshakeVector `json:"handshake"`
	Negative  negativeVectors `json:"negative"`
	Pairing   pairingVectors  `json:"pairing"`
	Share     shareVectors    `json:"share"`
}

// pairingVectors are D6's pairing proofs and links (internal/identity).
type pairingVectors struct {
	Proofs   []pairProofVector `json:"proofs"`
	Links    []pairLinkVector  `json:"links"`
	BadLinks []badLinkVector   `json:"bad_links"` // links a device refuses
}

type pairProofVector struct {
	Secret          string `json:"secret"`
	H2              string `json:"h2"`
	DevicePublicKey string `json:"device_public_key"`
	Proof           string `json:"proof"` // hex HMAC-SHA256(secret, PrefixPair ‖ h2 ‖ device key)
}

type pairLinkVector struct {
	Link          string `json:"link"`
	Host          string `json:"host"`
	NodeID        string `json:"node_id"`
	NodePublicKey string `json:"node_public_key"`
	Secret        string `json:"secret"`
	Expiry        int64  `json:"expiry"` // unix seconds
	Name          string `json:"name"`
	Fingerprint   string `json:"fingerprint"` // of the node's key
}

type badLinkVector struct {
	Name string `json:"name"`
	Link string `json:"link"`
}

// shareVectors are conversation-share proofs and links (internal/identity).
type shareVectors struct {
	Proofs   []shareProofVector `json:"proofs"`
	Links    []shareLinkVector  `json:"links"`
	BadLinks []badLinkVector    `json:"bad_links"`
}

type shareProofVector struct {
	Share           string `json:"share"`
	Secret          string `json:"secret"`
	H2              string `json:"h2"`
	DevicePublicKey string `json:"device_public_key"`
	Proof           string `json:"proof"` // sh1. + base64url(JSON{i,m})
}

type shareLinkVector struct {
	Link          string `json:"link"`
	Host          string `json:"host"`
	NodeID        string `json:"node_id"`
	NodePublicKey string `json:"node_public_key"`
	Share         string `json:"share"`
	Secret        string `json:"secret"`
	Expiry        int64  `json:"expiry"`
	Name          string `json:"name"`
	Fingerprint   string `json:"fingerprint"`
}

type requestVector struct {
	DevicePublicKey string          `json:"device_public_key"`
	Request         json.RawMessage `json:"request"`       // a signed v2 request as sent
	SigningBytes    string          `json:"signing_bytes"` // what its signature covers
}

type handshakeVector struct {
	Mode                  int           `json:"mode"`
	NodeSeed              string        `json:"node_seed"`
	NodePublicKey         string        `json:"node_public_key"`
	NodeID                string        `json:"node_id"`
	NodeName              string        `json:"node_name"`
	DeviceSeed            string        `json:"device_seed"`
	DevicePublicKey       string        `json:"device_public_key"`
	DeviceID              string        `json:"device_id"`
	ClientEphemeralSecret string        `json:"client_ephemeral_secret"`
	ClientEphemeralPublic string        `json:"client_ephemeral_public"`
	ClientRandom          string        `json:"client_random"`
	NodeEphemeralSecret   string        `json:"node_ephemeral_secret"`
	NodeEphemeralPublic   string        `json:"node_ephemeral_public"`
	C1                    string        `json:"c1"`
	N1                    string        `json:"n1"`
	H1                    string        `json:"h1"`
	SharedSecret          string        `json:"shared_secret"`
	H2                    string        `json:"h2"`
	Keys                  string        `json:"keys"` // the HKDF output: client→node key, node→client key
	C2Plaintext           string        `json:"c2_plaintext"`
	C2                    string        `json:"c2"`
	N2Plaintext           string        `json:"n2_plaintext"`
	N2                    string        `json:"n2"`
	Frames                []frameVector `json:"frames"` // counters 0 (C2, N2) and 1 of each direction
}

type frameVector struct {
	Name      string `json:"name,omitempty"`
	Direction int    `json:"direction"` // 1 client→node, 2 node→client
	Counter   uint64 `json:"counter"`
	Plaintext string `json:"plaintext,omitempty"`
	Frame     string `json:"frame"`
}

type negativeVectors struct {
	LowOrderPoints []string      `json:"low_order_points"` // X25519 with any secret is all zero
	NodeHellos     []n1Vector    `json:"node_hellos"`      // N1s for the handshake's C1 the client refuses
	Frames         []frameVector `json:"frames"`           // frames the receiver refuses at that counter
}

type n1Vector struct {
	Name string `json:"name"`
	N1   string `json:"n1"`
}

func loadVectors(t testing.TB) *vectors {
	t.Helper()
	raw, err := os.ReadFile(vectorsFile)
	if err != nil {
		t.Fatal(err)
	}
	var v vectors
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	return &v
}

func unhex(t testing.TB, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

var hx = hex.EncodeToString

func cat(parts ...[]byte) []byte { return bytes.Join(parts, nil) }

func sha(parts ...[]byte) []byte {
	s := sha256.Sum256(cat(parts...))
	return s[:]
}

// seed is the fixed 32-byte seed called label.
func seed(label string) []byte { return sha([]byte("tether-e2e-vectors " + label)) }

func aeadFor(key []byte) cipher.AEAD {
	b, err := aes.NewCipher(key)
	if err != nil {
		panic(err)
	}
	a, err := cipher.NewGCM(b)
	if err != nil {
		panic(err)
	}
	return a
}

func nonceFor(n uint64) []byte {
	nonce := make([]byte, 12)
	binary.BigEndian.PutUint64(nonce[4:], n)
	return nonce
}

// sealFor seals p as frame n of direction dir under key, as D3 writes it.
func sealFor(key []byte, dir byte, n uint64, p []byte) []byte {
	return aeadFor(key).Seal(nil, nonceFor(n), p, cat([]byte("tether-e2e-v1"), []byte{dir}))
}

func x25519Key(t testing.TB, secret []byte) *ecdh.PrivateKey {
	t.Helper()
	k, err := ecdh.X25519().NewPrivateKey(secret)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// plusL adds the group order L to the scalar S of a signature (R, S): the
// same signature to an Ed25519 check that does not ask S < L.
func plusL(sig []byte) []byte {
	l, _ := new(big.Int).SetString("7237005577332262213973186563042994240857116359379907606001950938285454250989", 10)
	s := slices.Clone(sig[32:])
	slices.Reverse(s)
	sum := new(big.Int).Add(new(big.Int).SetBytes(s), l).FillBytes(make([]byte, 32))
	slices.Reverse(sum)
	return cat(sig[:32], sum)
}

// littleEndian is n as 32 little-endian bytes.
func littleEndian(n *big.Int) []byte {
	b := n.FillBytes(make([]byte, 32))
	slices.Reverse(b)
	return b
}

// identityFromSeed is the device identity of an Ed25519 seed, through the
// key file identity.Load reads.
func identityFromSeed(t testing.TB, s []byte) *identity.Identity {
	t.Helper()
	key := ed25519.NewKeyFromSeed(s)
	body, _ := json.Marshal(map[string]any{
		"version": 1,
		"public":  base64.StdEncoding.EncodeToString(key.Public().(ed25519.PublicKey)),
		"private": base64.StdEncoding.EncodeToString(s),
	})
	path := filepath.Join(t.TempDir(), "identity.json")
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	id, err := identity.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// makeVectors writes D3 out for the fixed seeds.
func makeVectors(t *testing.T) *vectors {
	t.Helper()
	node := ed25519.NewKeyFromSeed(seed("node"))
	nodePub := node.Public().(ed25519.PublicKey)
	nodeID := identity.DeviceID(nodePub)
	device := ed25519.NewKeyFromSeed(seed("device"))
	devicePub := device.Public().(ed25519.PublicKey)
	deviceID := identity.DeviceID(devicePub)
	other := ed25519.NewKeyFromSeed(seed("other node"))
	otherPub := other.Public().(ed25519.PublicKey)
	otherID := identity.DeviceID(otherPub)
	cEph, nEph := x25519Key(t, seed("client ephemeral")), x25519Key(t, seed("node ephemeral"))
	otherEph := x25519Key(t, seed("other node ephemeral")).PublicKey().Bytes()
	random := seed("client random")[:16]
	nodePrefix, clientPrefix := []byte("tether-e2e-v1/node\n"), []byte("tether-e2e-v1/client\n")

	// a v2 request signed by the device, with internal/protocol's bytes
	req := protocol.Request{Kind: protocol.KindReq, V: 2, Node: nodeID, ID: "r-vector-1", TS: 1800000000000, Nonce: "vector-nonce-0123456789abcdef",
		Device: deviceID, Action: "conversation.send", Args: json.RawMessage(`{"id":"c1","text":"继续 <b>&amp;</b> \u2028 😀","n":[1,2.5,-3]}`)}
	req.Sig = base64.StdEncoding.EncodeToString(ed25519.Sign(device, req.SigningBytes()))
	rawReq, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}

	c1 := cat([]byte("TE2E"), []byte{0x01, 0x00}, cEph.PublicKey().Bytes(), random)
	n1Of := func(id string, key ed25519.PublicKey, eph []byte, signer ed25519.PrivateKey) []byte {
		unsigned := cat([]byte{byte(len(id))}, []byte(id), key, eph)
		return cat(unsigned, ed25519.Sign(signer, cat(nodePrefix, sha(c1, unsigned))))
	}
	n1 := n1Of(nodeID, nodePub, nEph.PublicKey().Bytes(), node)
	unsigned, sig := n1[:len(n1)-64], n1[len(n1)-64:]
	h1 := sha(c1, unsigned)
	ss, err := cEph.ECDH(nEph.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	h2 := sha(h1, sig)
	keys, err := hkdf.Key(sha256.New, ss, h2, "tether-e2e-v1 keys", 64)
	if err != nil {
		t.Fatal(err)
	}
	c2n, n2c := keys[:32], keys[32:]
	c2Text := `{"device":"` + deviceID + `","sig":"` + base64.StdEncoding.EncodeToString(ed25519.Sign(device, cat(clientPrefix, h2))) + `"}`
	n2Text := `{"ok":true,"node":"` + nodeID + `","name":"laptop"}`
	c2, n2 := sealFor(c2n, 1, 0, []byte(c2Text)), sealFor(n2c, 2, 0, []byte(n2Text))
	up1 := `{"kind":"hello","versions":[2],"device":"` + deviceID + `","software":"tether/web"}`
	down1 := `{"kind":"hello","versions":[2],"node":"` + nodeID + `","software":"tether/test"}`
	upFrame1 := sealFor(c2n, 1, 1, []byte(up1))

	p := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 255), big.NewInt(19))
	one := big.NewInt(1)
	highBit := func(b []byte) []byte { b = slices.Clone(b); b[31] |= 0x80; return b }
	lowOrder := [][]byte{
		littleEndian(big.NewInt(0)),
		littleEndian(one),
		unhex(t, "e0eb7a7c3b41b8ae1656e3faf19fc46ada098deb9c32b1fd866205165f49b800"), // order 8
		unhex(t, "5f9c95bca3508c24b1d0b1559c83ef5b04445cc4581c8e86d8224eddd09f1157"), // order 8
		littleEndian(new(big.Int).Sub(p, one)),
		littleEndian(p),
		littleEndian(new(big.Int).Add(p, one)),
		highBit(littleEndian(big.NewInt(0))),
		highBit(littleEndian(one)),
	}
	var points []string
	for _, pt := range lowOrder {
		pub, err := ecdh.X25519().NewPublicKey(pt)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := cEph.ECDH(pub); err == nil {
			t.Fatalf("%x is not of low order", pt)
		}
		points = append(points, hx(pt))
	}

	sPlusL := cat(unsigned, plusL(sig))
	if len(sPlusL) != len(n1) || !ed25519.Verify(nodePub, cat(nodePrefix, h1), sig) || ed25519.Verify(nodePub, cat(nodePrefix, h1), plusL(sig)) {
		t.Fatal("S + L: Go must take the signature and refuse it with S + L")
	}
	keySwapped := slices.Clone(n1)
	copy(keySwapped[1+len(nodeID):], otherPub)
	flipped := slices.Clone(n2)
	flipped[len(flipped)-1] ^= 0x01

	// pairing (D6): proofs, links and the node key's fingerprint
	proofOf := func(secret, h2 []byte, pub ed25519.PublicKey) string {
		m := hmac.New(sha256.New, secret)
		m.Write(cat([]byte("tether-pair-v1\n"), h2, pub))
		return hx(m.Sum(nil))
	}
	secret1, secret2 := seed("pair secret 1")[:16], seed("pair secret 2")[:16]
	otherH2 := seed("another h2")
	b64u := base64.RawURLEncoding.EncodeToString
	payload := func(id string, key ed25519.PublicKey, secret []byte, exp int64, name string) string {
		raw, _ := json.Marshal(name)
		return b64u([]byte(`{"n":"` + id + `","k":"` + base64.StdEncoding.EncodeToString(key) + `","s":"` + b64u(secret) +
			`","e":` + strconv.FormatInt(exp, 10) + `,"nm":` + string(raw) + `}`))
	}
	fingerprint := func(key ed25519.PublicKey) string {
		s := base32.StdEncoding.EncodeToString(sha(key))[:16]
		return s[:4] + "-" + s[4:8] + "-" + s[8:12] + "-" + s[12:]
	}
	const host, exp = "relay.example.com", int64(1800000300)
	linkOf := func(p string) string { return "https://" + host + "/#pair=" + p }
	good := payload(nodeID, nodePub, secret1, exp, "laptop")
	pairing := pairingVectors{
		Proofs: []pairProofVector{
			{Secret: hx(secret1), H2: hx(h2), DevicePublicKey: hx(devicePub), Proof: proofOf(secret1, h2, devicePub)},
			{Secret: hx(secret2), H2: hx(otherH2), DevicePublicKey: hx(devicePub), Proof: proofOf(secret2, otherH2, devicePub)},
		},
		Links: []pairLinkVector{
			{Link: linkOf(good), Host: host, NodeID: nodeID, NodePublicKey: hx(nodePub), Secret: hx(secret1), Expiry: exp, Name: "laptop", Fingerprint: fingerprint(nodePub)},
			{Link: linkOf(payload(otherID, otherPub, secret2, exp+60, "书房的电脑 · 2")), Host: host, NodeID: otherID, NodePublicKey: hx(otherPub),
				Secret: hx(secret2), Expiry: exp + 60, Name: "书房的电脑 · 2", Fingerprint: fingerprint(otherPub)},
		},
		BadLinks: []badLinkVector{
			{"http", "http://" + host + "/#pair=" + good},
			{"a port", "https://" + host + ":8443/#pair=" + good},
			{"user info", "https://u@" + host + "/#pair=" + good},
			{"a path", "https://" + host + "/app/#pair=" + good},
			{"a query", "https://" + host + "/?x=1#pair=" + good},
			{"no pairing", "https://" + host + "/#" + good},
			{"not base64url", linkOf("***")},
			{"not JSON", linkOf(b64u([]byte("laptop")))},
			{"the id of another key", linkOf(payload(otherID, nodePub, secret1, exp, "laptop"))},
			{"a secret of 15 bytes", linkOf(payload(nodeID, nodePub, secret1[:15], exp, "laptop"))},
			{"no expiry", linkOf(payload(nodeID, nodePub, secret1, 0, "laptop"))},
			{"no name", linkOf(payload(nodeID, nodePub, secret1, exp, ""))},
			{"a control character in the name", linkOf(payload(nodeID, nodePub, secret1, exp, "lap\u0007top"))},
			{"a name of 65 characters", linkOf(payload(nodeID, nodePub, secret1, exp, strings.Repeat("名", 65)))},
		},
	}

	shareID1, shareID2 := "sharevec000001", "sharevec000002"
	shareSecret1, shareSecret2 := seed("share secret 1")[:16], seed("share secret 2")[:16]
	shareVec := func(id string, key ed25519.PublicKey, share string, secret []byte, expAt time.Time, name string) shareLinkVector {
		l := identity.ShareLink{Node: id, Key: key, Share: share, Secret: secret, Expiry: expAt, Name: name}
		e := int64(0)
		if !expAt.IsZero() {
			e = expAt.Unix()
		}
		return shareLinkVector{Link: l.URL(host), Host: host, NodeID: id, NodePublicKey: hx(key), Share: share, Secret: hx(secret), Expiry: e, Name: name, Fingerprint: fingerprint(key)}
	}
	shareGood := shareVec(nodeID, nodePub, shareID1, shareSecret1, time.Unix(exp, 0), "laptop")
	shareFrag := shareGood.Link[strings.Index(shareGood.Link, "#share=")+len("#share="):]
	sharing := shareVectors{
		Proofs: []shareProofVector{
			{Share: shareID1, Secret: hx(shareSecret1), H2: hx(h2), DevicePublicKey: hx(devicePub), Proof: identity.ShareProof(shareID1, shareSecret1, h2, devicePub)},
			{Share: shareID2, Secret: hx(shareSecret2), H2: hx(otherH2), DevicePublicKey: hx(devicePub), Proof: identity.ShareProof(shareID2, shareSecret2, otherH2, devicePub)},
		},
		Links: []shareLinkVector{
			shareGood,
			shareVec(otherID, otherPub, shareID2, shareSecret2, time.Time{}, "书房的电脑 · 2"),
		},
		BadLinks: []badLinkVector{
			{"http", "http://" + host + "/#share=" + shareFrag},
			{"a port", "https://" + host + ":8443/#share=" + shareFrag},
			{"no share", "https://" + host + "/#" + shareFrag},
			{"pairing fragment", "https://" + host + "/#pair=" + shareFrag},
			{"not base64url", "https://" + host + "/#share=***"},
			{"the id of another key", identity.ShareLink{Node: otherID, Key: nodePub, Share: shareID1, Secret: shareSecret1, Expiry: time.Unix(exp, 0), Name: "laptop"}.URL(host)}, // alloc: test vector variable, not a secret value
			{"a secret of 15 bytes", identity.ShareLink{Node: nodeID, Key: nodePub, Share: shareID1, Secret: shareSecret1[:15], Expiry: time.Unix(exp, 0), Name: "laptop"}.URL(host)},
			{"expired", identity.ShareLink{Node: nodeID, Key: nodePub, Share: shareID1, Secret: shareSecret1, Expiry: time.Unix(1, 0), Name: "laptop"}.URL(host)}, // alloc: test vector variable, not a secret value
			{"no name", identity.ShareLink{Node: nodeID, Key: nodePub, Share: shareID1, Secret: shareSecret1, Expiry: time.Unix(exp, 0), Name: ""}.URL(host)},     // alloc: test vector variable, not a secret value
		},
	}

	return &vectors{
		About: "tether end-to-end session (design D3) for fixed seeds; written by go test ./internal/e2e -run TestE2EVectors -update",
		Request: requestVector{
			DevicePublicKey: hx(devicePub),
			Request:         rawReq,
			SigningBytes:    hx(req.SigningBytes()),
		},
		Handshake: handshakeVector{
			Mode:     0,
			NodeSeed: hx(seed("node")), NodePublicKey: hx(nodePub), NodeID: nodeID, NodeName: "laptop",
			DeviceSeed: hx(seed("device")), DevicePublicKey: hx(devicePub), DeviceID: deviceID,
			ClientEphemeralSecret: hx(seed("client ephemeral")), ClientEphemeralPublic: hx(cEph.PublicKey().Bytes()),
			ClientRandom:        hx(random),
			NodeEphemeralSecret: hx(seed("node ephemeral")), NodeEphemeralPublic: hx(nEph.PublicKey().Bytes()),
			C1: hx(c1), N1: hx(n1), H1: hx(h1), SharedSecret: hx(ss), H2: hx(h2), Keys: hx(keys),
			C2Plaintext: c2Text, C2: hx(c2), N2Plaintext: n2Text, N2: hx(n2),
			Frames: []frameVector{
				{Direction: 1, Counter: 0, Plaintext: c2Text, Frame: hx(c2)},
				{Direction: 1, Counter: 1, Plaintext: up1, Frame: hx(upFrame1)},
				{Direction: 2, Counter: 0, Plaintext: n2Text, Frame: hx(n2)},
				{Direction: 2, Counter: 1, Plaintext: down1, Frame: hx(sealFor(n2c, 2, 1, []byte(down1)))},
			},
		},
		Negative: negativeVectors{
			LowOrderPoints: points,
			NodeHellos: []n1Vector{
				{"signature with S + L", hx(sPlusL)},
				{"node key swapped", hx(keySwapped)},
				{"another node", hx(n1Of(otherID, otherPub, otherEph, other))},
				{"the node's id with another key", hx(n1Of(nodeID, otherPub, otherEph, other))},
				// the node's id, key and ephemeral key: only the signature
				// check refuses these two
				{"the node's id and key signed by another key", hx(n1Of(nodeID, nodePub, nEph.PublicKey().Bytes(), other))},
				{"signed without the prefix", hx(cat(unsigned, ed25519.Sign(node, h1)))},
				{"low-order ephemeral key", hx(n1Of(nodeID, nodePub, make([]byte, 32), node))},
				{"one byte short", hx(n1[:len(n1)-1])},
			},
			Frames: []frameVector{
				{Name: "additional data changed", Direction: 1, Counter: 0, Frame: hx(aeadFor(c2n).Seal(nil, nonceFor(0), []byte(c2Text), cat([]byte("tether-e2e-v2"), []byte{1})))},
				{Name: "direction byte changed", Direction: 1, Counter: 0, Frame: hx(aeadFor(c2n).Seal(nil, nonceFor(0), []byte(c2Text), cat([]byte("tether-e2e-v1"), []byte{2})))},
				{Name: "the node's frame reflected", Direction: 1, Counter: 0, Frame: hx(n2)},
				{Name: "counter ahead", Direction: 1, Counter: 0, Frame: hx(upFrame1)},
				{Name: "counter behind", Direction: 2, Counter: 1, Frame: hx(n2)},
				{Name: "a bit flipped", Direction: 2, Counter: 0, Frame: hx(flipped)},
				{Name: "a byte short", Direction: 2, Counter: 0, Frame: hx(n2[:len(n2)-1])},
				{Name: "15 bytes", Direction: 1, Counter: 0, Frame: hx(c2[:15])},
				{Name: "empty", Direction: 1, Counter: 0, Frame: ""},
			},
		},
		Pairing: pairing,
		Share:   sharing,
	}
}

func writeVectors(t *testing.T, v *vectors) {
	t.Helper()
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(vectorsFile, append(raw, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}

// keyFor is the key of direction dir (1 client→node, 2 node→client).
func keyFor(t testing.TB, h handshakeVector, dir int) []byte {
	keys := unhex(t, h.Keys)
	if dir == 1 {
		return keys[:32]
	}
	return keys[32:]
}

// directionFor is the package's direction dir for the vectors' keys, at
// frame number n.
func directionFor(t *testing.T, h handshakeVector, dir int, n uint64) *direction {
	t.Helper()
	b, limit := dirClientToNode, MaxClientFrame
	if dir == 2 {
		b, limit = dirNodeToClient, MaxNodeFrame
	}
	d, err := newDirection(keyFor(t, h, dir), b, limit)
	if err != nil {
		t.Fatal(err)
	}
	d.next = n
	return d
}

// The package makes the vectors' bytes from their seeds, and refuses the
// negative ones; TestBrowserE2EVectors holds web/app/e2e.js to the same
// file.
func TestE2EVectors(t *testing.T) {
	if *update {
		writeVectors(t, makeVectors(t))
	}
	v := loadVectors(t)
	h := v.Handshake
	nodePub, devicePub := ed25519.PublicKey(unhex(t, h.NodePublicKey)), ed25519.PublicKey(unhex(t, h.DevicePublicKey))
	c1, n1 := unhex(t, h.C1), unhex(t, h.N1)
	unsigned, sig := n1[:len(n1)-64], n1[len(n1)-64:]
	pins := Client{NodeID: h.NodeID, NodeKey: nodePub}

	t.Run("request", func(t *testing.T) {
		var req protocol.Request
		if err := json.Unmarshal(v.Request.Request, &req); err != nil {
			t.Fatal(err)
		}
		reqSig, _ := base64.StdEncoding.DecodeString(req.Sig)
		if hx(req.SigningBytes()) != v.Request.SigningBytes || !identity.Verify(ed25519.PublicKey(unhex(t, v.Request.DevicePublicKey)), req.SigningBytes(), reqSig) {
			t.Fatalf("signing bytes %q", req.SigningBytes())
		}
	})

	t.Run("C1", func(t *testing.T) {
		eph, err := newEphemeral(bytes.NewReader(unhex(t, h.ClientEphemeralSecret)))
		if err != nil || hx(eph.PublicKey().Bytes()) != h.ClientEphemeralPublic {
			t.Fatalf("ephemeral key: %v", err)
		}
		if got := marshalC1(ModeSession, eph.PublicKey().Bytes(), unhex(t, h.ClientRandom)); hx(got) != h.C1 {
			t.Fatalf("C1 %x", got)
		}
		m, _, err := parseC1(c1)
		if err != nil || m.mode != ModeSession || hx(m.eph) != h.ClientEphemeralPublic || hx(m.random) != h.ClientRandom {
			t.Fatalf("parsed C1 %+v %v", m, err)
		}
	})

	t.Run("N1", func(t *testing.T) {
		nEph := x25519Key(t, unhex(t, h.NodeEphemeralSecret))
		if got := marshalN1(h.NodeID, nodePub, nEph.PublicKey().Bytes()); !bytes.Equal(got, unsigned) {
			t.Fatalf("N1 without its signature %x", got)
		}
		m, err := parseN1(n1)
		if err != nil || m.node != h.NodeID || !m.key.Equal(nodePub) || hx(m.eph) != h.NodeEphemeralPublic || !bytes.Equal(m.sig, sig) || !bytes.Equal(m.unsigned, unsigned) {
			t.Fatalf("parsed N1 %+v %v", m, err)
		}
		if hx(hashOf(c1, unsigned)) != h.H1 {
			t.Fatal("h1")
		}
		if h1, err := pins.checkN1(c1, m); err != nil || hx(h1) != h.H1 {
			t.Fatalf("the client refuses the node's N1: %v", err)
		}
		node := identityFromSeed(t, unhex(t, h.NodeSeed))
		mine := signN1(node, c1, nEph.PublicKey().Bytes())
		if !bytes.Equal(mine[:len(mine)-64], unsigned) || !ed25519.Verify(nodePub, cat([]byte(protocol.PrefixE2ENode), unhex(t, h.H1)), mine[len(mine)-64:]) {
			t.Fatal("the node's own N1")
		}
	})

	t.Run("keys", func(t *testing.T) {
		cEph, nEph := x25519Key(t, unhex(t, h.ClientEphemeralSecret)), x25519Key(t, unhex(t, h.NodeEphemeralSecret))
		for _, side := range []struct {
			priv *ecdh.PrivateKey
			peer string
		}{{cEph, h.NodeEphemeralPublic}, {nEph, h.ClientEphemeralPublic}} {
			if ss, err := sharedSecret(side.priv, unhex(t, side.peer)); err != nil || hx(ss) != h.SharedSecret {
				t.Fatalf("shared secret %x %v", ss, err)
			}
		}
		if hx(hashOf(unhex(t, h.H1), sig)) != h.H2 {
			t.Fatal("h2")
		}
		c2n, n2c, err := sessionKeys(unhex(t, h.SharedSecret), unhex(t, h.H2))
		if err != nil || hx(c2n)+hx(n2c) != h.Keys {
			t.Fatalf("keys %x %x %v", c2n, n2c, err)
		}
	})

	t.Run("frames", func(t *testing.T) {
		for _, fv := range h.Frames {
			sealed, err := directionFor(t, h, fv.Direction, fv.Counter).seal([]byte(fv.Plaintext))
			if err != nil || hx(sealed) != fv.Frame {
				t.Fatalf("direction %d frame %d sealed %x %v", fv.Direction, fv.Counter, sealed, err)
			}
			opened, _, err := directionFor(t, h, fv.Direction, fv.Counter).open(unhex(t, fv.Frame))
			if err != nil || string(opened) != fv.Plaintext {
				t.Fatalf("direction %d frame %d opened %q %v", fv.Direction, fv.Counter, opened, err)
			}
		}
	})

	t.Run("C2 and N2", func(t *testing.T) {
		h2 := unhex(t, h.H2)
		opened, _, err := directionFor(t, h, 1, 0).open(unhex(t, h.C2))
		if err != nil || string(opened) != h.C2Plaintext {
			t.Fatalf("C2 opened %q %v", opened, err)
		}
		device := identityFromSeed(t, unhex(t, h.DeviceSeed))
		mine, err := (&Client{Mode: ModeSession, Device: device}).c2(h2)
		if err != nil {
			t.Fatal(err)
		}
		for _, text := range [][]byte{opened, mine} {
			c2, err := parseC2(ModeSession, text)
			if err != nil || c2.Device != h.DeviceID {
				t.Fatalf("C2 %s: %v", text, err)
			}
			c2sig, _ := base64.StdEncoding.DecodeString(c2.Sig)
			if !ed25519.Verify(devicePub, clientSigningBytes(h2), c2sig) || !bytes.Equal(clientSigningBytes(h2), cat([]byte(protocol.PrefixE2EClient), h2)) {
				t.Fatalf("C2 %s: the signature does not verify", text)
			}
		}
		if got := marshalN2(h.NodeID, h.NodeName); string(got) != h.N2Plaintext {
			t.Fatalf("N2 %s", got)
		}
		opened, _, err = directionFor(t, h, 2, 0).open(unhex(t, h.N2))
		if err != nil || string(opened) != h.N2Plaintext {
			t.Fatalf("N2 opened %q %v", opened, err)
		}
		if w, err := parseN2(opened); err != nil || !w.OK || w.Node != h.NodeID || w.Name != h.NodeName {
			t.Fatalf("N2 parsed %+v %v", w, err)
		}
	})

	// The whole handshake on the fixed seeds puts C1 and N1 on the wire as
	// the vectors have them; C2 and N2 open with the keys of that very
	// transcript.
	t.Run("handshake", func(t *testing.T) {
		node, device := identityFromSeed(t, unhex(t, h.NodeSeed)), identityFromSeed(t, unhex(t, h.DeviceSeed))
		client := Client{Mode: ModeSession, NodeID: h.NodeID, NodeKey: nodePub, Device: device,
			rand: bytes.NewReader(cat(unhex(t, h.ClientEphemeralSecret), unhex(t, h.ClientRandom)))}
		side := Node{Identity: node, Name: h.NodeName, Mode: ModeSession, rand: bytes.NewReader(unhex(t, h.NodeEphemeralSecret)),
			Device: func(id string) ed25519.PublicKey {
				if id == h.DeviceID {
					return devicePub
				}
				return nil
			}}
		r := converse(t, client, side, nil, nil, nil, nil)
		if r.dialErr != nil || r.acceptErr != nil {
			t.Fatalf("handshake: %v / %v", r.dialErr, r.acceptErr)
		}
		up, down := r.client.written(), r.node.written()
		if len(up) != 2 || len(down) != 2 || hx(up[0].data) != h.C1 || !bytes.Equal(down[0].data[:len(down[0].data)-64], unsigned) {
			t.Fatalf("the handshake's C1 and N1 are not the vectors'")
		}
		runSig := down[0].data[len(down[0].data)-64:]
		if !ed25519.Verify(nodePub, cat([]byte(protocol.PrefixE2ENode), unhex(t, h.H1)), runSig) {
			t.Fatal("N1's signature")
		}
		keys, _ := hkdf.Key(sha256.New, unhex(t, h.SharedSecret), sha(unhex(t, h.H1), runSig), "tether-e2e-v1 keys", 64)
		c2, err := aeadFor(keys[:32]).Open(nil, nonceFor(0), up[1].data, cat([]byte("tether-e2e-v1"), []byte{1}))
		if err != nil {
			t.Fatalf("C2 does not open: %v", err)
		}
		if m, err := parseC2(ModeSession, c2); err != nil || m.Device != h.DeviceID {
			t.Fatalf("C2 %s", c2)
		}
		n2, err := aeadFor(keys[32:]).Open(nil, nonceFor(0), down[1].data, cat([]byte("tether-e2e-v1"), []byte{2}))
		if err != nil || string(n2) != h.N2Plaintext {
			t.Fatalf("N2 %q %v", n2, err)
		}
	})

	t.Run("refused", func(t *testing.T) {
		cEph, nEph := x25519Key(t, unhex(t, h.ClientEphemeralSecret)), x25519Key(t, unhex(t, h.NodeEphemeralSecret))
		for _, p := range v.Negative.LowOrderPoints {
			if _, err := sharedSecret(cEph, unhex(t, p)); err == nil {
				t.Fatalf("the client takes %s", p)
			}
			if _, err := sharedSecret(nEph, unhex(t, p)); err == nil {
				t.Fatalf("the node takes %s", p)
			}
		}
		for _, bad := range v.Negative.NodeHellos {
			m, err := parseN1(unhex(t, bad.N1))
			if err == nil {
				_, err = pins.checkN1(c1, m)
			}
			if err == nil {
				_, err = sharedSecret(cEph, m.eph)
			}
			want := ErrNodeKey // as TestBrowserE2EVectors has them
			if bad.Name == "low-order ephemeral key" || bad.Name == "one byte short" {
				want = ErrProtocol
			}
			if !errors.Is(err, want) {
				t.Fatalf("N1 %q: %v, want %v", bad.Name, err, want)
			}
		}
		for _, bad := range v.Negative.Frames {
			if p, code, err := directionFor(t, h, bad.Direction, bad.Counter).open(unhex(t, bad.Frame)); err == nil || p != nil || code != CloseProtocol {
				t.Fatalf("frame %q: %q, close %d, %v", bad.Name, p, code, err)
			}
		}
		if len(v.Negative.LowOrderPoints) < 7 || len(v.Negative.NodeHellos) < 8 || len(v.Negative.Frames) < 9 {
			t.Fatal("negative vectors missing")
		}
	})

	t.Run("pairing", func(t *testing.T) {
		pg := v.Pairing
		for _, pv := range pg.Proofs {
			if got := identity.PairProof(unhex(t, pv.Secret), unhex(t, pv.H2), unhex(t, pv.DevicePublicKey)); got != pv.Proof {
				t.Fatalf("proof %s, want %s", got, pv.Proof)
			}
		}
		for _, lv := range pg.Links {
			host, l, err := identity.ParsePairLink(lv.Link)
			if err != nil || host != lv.Host || l.Node != lv.NodeID || hx(l.Key) != lv.NodePublicKey || hx(l.Secret) != lv.Secret ||
				l.Expiry.Unix() != lv.Expiry || l.Name != lv.Name {
				t.Fatalf("link %s: %s %+v %v", lv.Link, host, l, err)
			}
			if got := l.URL(host); got != lv.Link {
				t.Fatalf("link made again: %s", got)
			}
			if got := identity.Fingerprint(l.Key); got != lv.Fingerprint {
				t.Fatalf("fingerprint %s, want %s", got, lv.Fingerprint)
			}
		}
		for _, bad := range pg.BadLinks {
			if _, _, err := identity.ParsePairLink(bad.Link); err == nil {
				t.Fatalf("link with %s taken", bad.Name)
			}
		}
		if len(pg.Proofs) < 2 || len(pg.Links) < 2 || len(pg.BadLinks) < 14 {
			t.Fatal("pairing vectors missing")
		}
	})

	t.Run("share", func(t *testing.T) {
		sg := v.Share
		for _, pv := range sg.Proofs {
			if got := identity.ShareProof(pv.Share, unhex(t, pv.Secret), unhex(t, pv.H2), unhex(t, pv.DevicePublicKey)); got != pv.Proof {
				t.Fatalf("proof %s, want %s", got, pv.Proof)
			}
		}
		for _, lv := range sg.Links {
			host, l, err := identity.ParseShareLink(lv.Link)
			exp := time.Time{}
			if lv.Expiry > 0 {
				exp = time.Unix(lv.Expiry, 0)
			}
			if err != nil || host != lv.Host || l.Node != lv.NodeID || hx(l.Key) != lv.NodePublicKey || l.Share != lv.Share || hx(l.Secret) != lv.Secret ||
				!l.Expiry.Equal(exp) || l.Name != lv.Name {
				t.Fatalf("link %s: %s %+v %v", lv.Link, host, l, err)
			}
			if got := l.URL(host); got != lv.Link {
				t.Fatalf("link made again: %s", got)
			}
			if got := identity.Fingerprint(l.Key); got != lv.Fingerprint {
				t.Fatalf("fingerprint %s, want %s", got, lv.Fingerprint)
			}
		}
		for _, bad := range sg.BadLinks {
			if _, _, err := identity.ParseShareLink(bad.Link); err == nil {
				t.Fatalf("link with %s taken", bad.Name)
			}
		}
		if len(sg.Proofs) < 2 || len(sg.Links) < 2 || len(sg.BadLinks) < 8 {
			t.Fatal("share vectors missing")
		}
	})
}
