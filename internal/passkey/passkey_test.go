package passkey

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

const host = "relay.example.com"

// authenticator plays a passkey for the tests.
type authenticator struct {
	key  *ecdsa.PrivateKey
	cred Credential
}

func newAuthenticator(t *testing.T) *authenticator {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	spki, _ := x509.MarshalPKIXPublicKey(&k.PublicKey)
	id := make([]byte, 16)
	_, _ = rand.Read(id)
	return &authenticator{key: k, cred: Credential{ID: b64u.EncodeToString(id), Key: b64u.EncodeToString(spki), Name: "1Password", Added: 1, By: "dev_x"}}
}

// assert signs like a browser would; mutate edits the parts first.
func (a *authenticator) assert(t *testing.T, devicePub []byte, ts int64, mutate func(cd map[string]any, auth []byte) []byte) Assertion {
	t.Helper()
	cd := map[string]any{"type": "webauthn.get", "challenge": b64u.EncodeToString(Challenge(devicePub, ts)), "origin": "https://" + host, "crossOrigin": false}
	rp := sha256.Sum256([]byte(host))
	auth := append(rp[:], flagUP|flagUV, 0, 0, 0, 0)
	if mutate != nil {
		auth = mutate(cd, auth)
	}
	client, _ := json.Marshal(cd)
	h := sha256.Sum256(client)
	digest := sha256.Sum256(append(append([]byte{}, auth...), h[:]...))
	sig, err := ecdsa.SignASN1(rand.Reader, a.key, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	return Assertion{Cred: a.cred.ID, AuthData: b64u.EncodeToString(auth), ClientData: b64u.EncodeToString(client), Sig: b64u.EncodeToString(sig), TS: ts}
}

func store(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "passkeys.json")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	return s, path
}

func TestVerify(t *testing.T) {
	s, _ := store(t)
	a := newAuthenticator(t)
	if _, err := s.Add(a.cred); err != nil {
		t.Fatal(err)
	}
	dev := make([]byte, 32)
	_, _ = rand.Read(dev)
	now := time.UnixMilli(1_800_000_000_000)
	ts := now.UnixMilli() - 1000
	good := a.assert(t, dev, ts, nil)
	parsed, err := ParseProof(good.Proof())
	if err != nil || parsed != good {
		t.Fatalf("proof round trip: %v", err)
	}
	if c, err := s.Verify(good, dev, host, now); err != nil || c.ID != a.cred.ID {
		t.Fatalf("good assertion: %v", err)
	}
	other := make([]byte, 32)
	cases := map[string]func() (Assertion, []byte, string, time.Time){
		"other device": func() (Assertion, []byte, string, time.Time) { return good, other, host, now },
		"other host":   func() (Assertion, []byte, string, time.Time) { return good, dev, "evil.example.com", now },
		"too old":      func() (Assertion, []byte, string, time.Time) { return good, dev, host, now.Add(Window + time.Second) },
		"from future": func() (Assertion, []byte, string, time.Time) {
			return good, dev, host, now.Add(-Window - 2*time.Second)
		},
		"ts tampered": func() (Assertion, []byte, string, time.Time) { g := good; g.TS++; return g, dev, host, now },
		"unknown cred": func() (Assertion, []byte, string, time.Time) {
			g := good
			g.Cred = strings.Repeat("A", 22)
			return g, dev, host, now
		},
		"no UP": func() (Assertion, []byte, string, time.Time) {
			return a.assert(t, dev, ts, func(_ map[string]any, auth []byte) []byte { auth[32] = flagUV; return auth }), dev, host, now
		},
		"no UV": func() (Assertion, []byte, string, time.Time) {
			return a.assert(t, dev, ts, func(_ map[string]any, auth []byte) []byte { auth[32] = flagUP; return auth }), dev, host, now
		},
		"create type": func() (Assertion, []byte, string, time.Time) {
			return a.assert(t, dev, ts, func(cd map[string]any, auth []byte) []byte { cd["type"] = "webauthn.create"; return auth }), dev, host, now
		},
		"other origin": func() (Assertion, []byte, string, time.Time) {
			return a.assert(t, dev, ts, func(cd map[string]any, auth []byte) []byte { cd["origin"] = "https://evil.example.com"; return auth }), dev, host, now
		},
		"cross origin": func() (Assertion, []byte, string, time.Time) {
			return a.assert(t, dev, ts, func(cd map[string]any, auth []byte) []byte { cd["crossOrigin"] = true; return auth }), dev, host, now
		},
		"other rp": func() (Assertion, []byte, string, time.Time) {
			return a.assert(t, dev, ts, func(_ map[string]any, auth []byte) []byte { auth[0] ^= 1; return auth }), dev, host, now
		},
		"other key": func() (Assertion, []byte, string, time.Time) {
			b := newAuthenticator(t)
			g := b.assert(t, dev, ts, nil)
			g.Cred = a.cred.ID
			return g, dev, host, now
		},
	}
	for name, mk := range cases {
		as, d, h, at := mk()
		if _, err := s.Verify(as, d, h, at); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := s.Verify(Assertion{Cred: "nope"}, dev, host, now); !errors.Is(err, ErrUnknown) {
		t.Fatalf("unknown: %v", err)
	}
}

func TestStoreAndLines(t *testing.T) {
	s, path := store(t)
	a := newAuthenticator(t)
	if added, err := s.Add(a.cred); err != nil || !added {
		t.Fatal(added, err)
	}
	if added, err := s.Add(a.cred); err != nil || added {
		t.Fatal("same id twice must keep the first", added, err)
	}
	if runtime.GOOS != "windows" {
		if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
			t.Fatalf("mode %v", info.Mode())
		}
	}
	c, err := ParseLine(a.cred.Line())
	if err != nil || c.ID != a.cred.ID || c.Key != a.cred.Key || c.Name != a.cred.Name {
		t.Fatalf("line: %+v %v", c, err)
	}
	for _, bad := range []string{"x", a.cred.ID + "\tAAAA\tname", "short\t" + a.cred.Key + "\tn", a.cred.ID + "\t" + a.cred.Key + "\t"} {
		if _, err := ParseLine(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	again, err := Open(path)
	if err != nil || again.Len() != 1 {
		t.Fatalf("reopen: %v", err)
	}
	if ok, err := again.Remove(a.cred.ID); err != nil || !ok || again.Len() != 0 {
		t.Fatalf("remove: %v %v", ok, err)
	}
	if _, err := ParseProof("deadbeef"); err == nil {
		t.Fatal("a link proof is not a passkey proof")
	}
}
