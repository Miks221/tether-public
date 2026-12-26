package node

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/e2e"
	"github.com/Miks221/tether-public/internal/identity"
	"github.com/Miks221/tether-public/internal/passkey"
	"github.com/Miks221/tether-public/internal/protocol"
)

type testPasskey struct {
	key *ecdsa.PrivateKey
	id  string
	spk string
}

func newTestPasskey(t *testing.T) *testPasskey {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	spki, _ := x509.MarshalPKIXPublicKey(&k.PublicKey)
	raw := make([]byte, 16)
	_, _ = rand.Read(raw)
	return &testPasskey{key: k, id: base64.RawURLEncoding.EncodeToString(raw), spk: base64.RawURLEncoding.EncodeToString(spki)}
}

func (p *testPasskey) proof(t *testing.T, devicePub []byte, host string) string {
	t.Helper()
	ts := time.Now().UnixMilli()
	cd, _ := json.Marshal(map[string]any{"type": "webauthn.get", "challenge": base64.RawURLEncoding.EncodeToString(passkey.Challenge(devicePub, ts)), "origin": "https://" + host})
	rp := sha256.Sum256([]byte(host))
	auth := append(rp[:], 0x05, 0, 0, 0, 0)
	h := sha256.Sum256(cd)
	d := sha256.Sum256(append(append([]byte{}, auth...), h[:]...))
	sig, err := ecdsa.SignASN1(rand.Reader, p.key, d[:])
	if err != nil {
		t.Fatal(err)
	}
	b := base64.RawURLEncoding.EncodeToString
	return passkey.Assertion{Cred: p.id, AuthData: b(auth), ClientData: b(cd), Sig: b(sig), TS: ts}.Proof()
}

// pairWithProof runs a pairing-mode handshake to the node through rel with
// a proof made by mk for the new device.
var pairSrc = 30

func pairWithProof(t *testing.T, rel *testRelay, n *Node, dev *identity.Identity, mk func(pub []byte) string) error {
	pairSrc++
	src := fmt.Sprintf("198.51.100.%d", pairSrc)
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "ws://"+rel.addr+"/relay/v1/c/"+n.rem.self+"?mode=pair",
		&websocket.DialOptions{HTTPHeader: http.Header{"CF-Connecting-IP": {src}}})
	if err != nil {
		return err
	}
	defer ws.CloseNow()
	ws.SetReadLimit(e2e.MaxNodeMessage)
	s, err := e2e.Dial(ctx, relayConn{ws}, e2e.Client{Mode: e2e.ModePairing, NodeID: n.rem.self, NodeKey: n.rem.id.Public(), Pairing: func(h2 []byte) (*e2e.Pairing, error) {
		return &e2e.Pairing{
			Pub: identity.EncodePublic(dev.Public()), Name: "ipad", KeyStorage: capability.KeyNonExportable,
			Proof: mk(dev.Public()),
			Sig:   base64.StdEncoding.EncodeToString(dev.Sign(append([]byte(protocol.PrefixE2EClient), h2...))),
		}, nil
	}})
	if err != nil {
		return err
	}
	s.Close(e2e.CloseNormal, "")
	return nil
}

func TestPasskeyPairsOverRelay(t *testing.T) {
	n, logs, rel, _ := startRelayNode(t)
	pk := newTestPasskey(t)
	phone := pairConfirmDevice(t, n, capability.DefaultSet())
	ctx := context.Background()
	reg := `{"id":"` + pk.id + `","key":"` + pk.spk + `","name":"1Password"}`
	if capability.DefaultSet()[capability.PasskeyRegister] {
		t.Fatal("passkey.register must not be granted by default") // grants are checked before Do, by the verifier
	}
	if _, err := n.Do(ctx, phone, string(capability.PasskeyRegister), json.RawMessage(`{"id":"short","key":"x","name":"n"}`)); !isCode(err, protocol.CodeBadRequest) {
		t.Fatalf("bad key: %v", err)
	}
	res, err := n.Do(ctx, phone, string(capability.PasskeyRegister), json.RawMessage(reg))
	if err != nil || res.(map[string]any)["already"] != false {
		t.Fatalf("register: %v %v", res, err)
	}
	waitUntil(t, "the pairing window opens", 5*time.Second, func() bool { return pairableHas(t, rel, n.rem.self) })

	sub := n.Hub.Subscribe(16)
	dev, _ := identity.Generate()
	if err := pairWithProof(t, rel, n, dev, func(pub []byte) string { return pk.proof(t, pub, relayTestHost) }); err != nil {
		t.Fatalf("passkey pairing: %v", err)
	}
	for ev := next(t, sub); ev.Type != eventDevicePaired; ev = next(t, sub) {
	}
	d := n.rem.roster.Get(dev.ID())
	if d == nil || d.Name != "ipad" || d.Inherit || d.Has(capability.FSFind) {
		t.Fatalf("a passkey pairing holds its own default grants, not the account's: %+v", d)
	}
	for _, g := range d.Grants {
		if g == capability.ConfirmAnswer || g == capability.PasskeyRegister {
			t.Fatalf("a passkey pairing gets the default grants only: %v", d.Grants)
		}
	}
	// the same approval again: fine, nothing new, name and grants as they were
	if _, err := n.rem.roster.SetGrants(dev.ID(), []capability.Action{capability.FSFind}, nil); err != nil {
		t.Fatal(err)
	}
	if err := pairWithProof(t, rel, n, dev, func(pub []byte) string { return pk.proof(t, pub, relayTestHost) }); err != nil {
		t.Fatalf("again: %v", err)
	}
	if again := n.rem.roster.Get(dev.ID()); again == nil || again.Name != "ipad" || len(again.Grants) != len(d.Grants)+1 {
		t.Fatalf("a second approval changed the device: %+v", again)
	}

	other, _ := identity.Generate()
	stranger := newTestPasskey(t)
	cases := map[string]func(pub []byte) string{
		"unknown passkey":       func(pub []byte) string { return stranger.proof(t, pub, relayTestHost) },
		"for another device":    func(_ []byte) string { return pk.proof(t, dev.Public(), relayTestHost) },
		"for another relay":     func(pub []byte) string { return pk.proof(t, pub, "evil.example.com") },
		"garbage passkey proof": func(_ []byte) string { return passkey.ProofPrefix + "@@" },
	}
	for name, mk := range cases {
		if err := pairWithProof(t, rel, n, other, mk); !errors.Is(err, e2e.ErrRefused) {
			t.Errorf("%s: %v", name, err)
		}
		if n.rem.roster.Get(other.ID()) != nil {
			t.Fatalf("%s paired", name)
		}
	}
	if strings.Contains(logs.String(), pk.spk) || strings.Contains(logs.String(), pk.id) {
		t.Fatal("logs carry the passkey")
	}

	list, err := n.Do(ctx, Caller{}, actionPasskeyList, nil)
	if err != nil {
		t.Fatal(err)
	}
	line := list.([]map[string]any)[0]["line"].(string)
	if _, err := n.Do(ctx, phone, actionPasskeyList, nil); !isCode(err, protocol.CodeUnauthorized) {
		t.Fatal("passkey.list is local only")
	}
	if _, err := n.Do(ctx, Caller{}, actionPasskeyRevoke, json.RawMessage(`{"id":"`+pk.id+`"}`)); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the pairing window closes", 5*time.Second, func() bool { return !pairableHas(t, rel, n.rem.self) })
	if _, err := n.Do(ctx, Caller{}, actionPasskeyAdd, json.RawMessage(`{"line":`+jsonQuote(line)+`}`)); err != nil {
		t.Fatalf("add a line: %v", err)
	}
	waitUntil(t, "the pairing window opens again", 5*time.Second, func() bool { return pairableHas(t, rel, n.rem.self) })
}

func jsonQuote(s string) string { b, _ := json.Marshal(s); return string(b) }

func pairableHas(t *testing.T, rel *testRelay, id string) bool {
	t.Helper()
	res, err := http.Get("http://" + rel.addr + "/relay/v1/pairable")
	if err != nil {
		return false
	}
	defer res.Body.Close()
	var body struct {
		Nodes []struct {
			ID string `json:"id"`
		} `json:"nodes"`
	}
	_ = json.NewDecoder(res.Body).Decode(&body)
	for _, n := range body.Nodes {
		if n.ID == id {
			return true
		}
	}
	return false
}
