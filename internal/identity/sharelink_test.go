package identity

import (
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"strings"
	"testing"
	"time"
)

func TestShareLink(t *testing.T) {
	node, err := Generate()
	if err != nil {
		t.Fatal(err)
	}
	secret := bytes.Repeat([]byte{0x11}, 16)
	exp := time.Unix(2_000_000_000, 0)
	l := ShareLink{Node: node.ID(), Key: node.Public(), Share: "shareid012345", Secret: secret, Expiry: exp, Name: "书房"}
	link := l.URL("relay.example.com")
	if !strings.HasPrefix(link, "https://relay.example.com/#share=") {
		t.Fatalf("url %s", link)
	}
	host, got, err := ParseShareLink(link)
	if err != nil || host != "relay.example.com" || got.Node != l.Node || got.Share != l.Share || !bytes.Equal(got.Secret, secret) || !got.Expiry.Equal(exp) || got.Name != l.Name || !bytes.Equal(got.Key, node.Public()) {
		t.Fatalf("parse: host %s %+v %v", host, got, err)
	}
	if again := got.URL("relay.example.com"); again != link {
		t.Fatalf("round trip %s", again)
	}
	never := ShareLink{Node: node.ID(), Key: node.Public(), Share: "nevershare001", Secret: secret, Name: "laptop"}
	if _, n, err := ParseShareLink(never.URL("relay.example.com")); err != nil || !n.Expiry.IsZero() {
		t.Fatalf("never: %+v %v", n, err)
	}
	withMode := ShareLink{Node: node.ID(), Key: node.Public(), Share: "modeshare0001", Secret: secret, Name: "书房", Mode: "approve"}
	if _, gotMode, err := ParseShareLink(withMode.URL("relay.example.com")); err != nil || gotMode.Mode != "approve" {
		t.Fatalf("mode: %+v %v", gotMode, err)
	}

	guest, err := Generate()
	if err != nil {
		t.Fatal(err)
	}
	h2 := bytes.Repeat([]byte{0x22}, 32)
	proof := ShareProof(l.Share, secret, h2, guest.Public())
	if !strings.HasPrefix(proof, ShareProofPrefix) {
		t.Fatalf("proof prefix %s", proof)
	}
	id, mac, err := ParseShareProof(proof)
	if err != nil || id != l.Share || !ShareMACEqual(secret, h2, guest.Public(), mac) {
		t.Fatalf("proof: %s %v %v", id, ShareMACEqual(secret, h2, guest.Public(), mac), err)
	}
	if ShareMACEqual(bytes.Repeat([]byte{0x33}, 16), h2, guest.Public(), mac) {
		t.Fatal("a different secret verified")
	}
	if _, _, err := ParseShareProof("pk1.aaaa"); err == nil {
		t.Fatal("a passkey proof parsed as a share proof")
	}

	expired := ShareLink{Node: node.ID(), Key: node.Public(), Share: l.Share, Secret: secret, Expiry: time.Unix(1, 0), Name: "laptop"}
	if _, _, err := ParseShareLink(expired.URL("relay.example.com")); err == nil {
		t.Fatal("an expired link parsed")
	}
	for _, s := range []string{
		"http://relay.example.com/#share=x",
		"https://relay.example.com:8443/#share=x",
		"https://relay.example.com/#pair=x",
		l.URL("relay.example.com")[:len("https://relay.example.com/#share=")] + "***",
	} {
		if _, _, err := ParseShareLink(s); err == nil {
			t.Fatalf("took %s", s)
		}
	}
}

func TestShareProofDoesNotPrefixPairingOrPasskey(t *testing.T) {
	if strings.HasPrefix(ShareProofPrefix, "pk1.") || strings.HasPrefix("pk1.", ShareProofPrefix) {
		t.Fatal("share and passkey proof prefixes overlap")
	}
	pub := make(ed25519.PublicKey, ed25519.PublicKeySize)
	proof := ShareProof("id", bytes.Repeat([]byte{1}, 16), bytes.Repeat([]byte{2}, 32), pub)
	if _, err := hex.DecodeString(proof); err == nil {
		t.Fatal("a share proof decoded as a pairing hex HMAC")
	}
}
