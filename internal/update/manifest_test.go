package update

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
)

func testKey(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return pub, priv
}

func testManifest(serial int64, files map[string]File) Manifest {
	if files == nil {
		files = map[string]File{
			"linux-amd64": {Name: "tether-linux-amd64", Size: 4, SHA256: strings.Repeat("ab", 32)},
		}
	}
	return Manifest{Schema: 1, Product: "tether", Version: "0.9.0", Serial: serial, Published: "2026-11-29T14:00:00Z", Files: files}
}

func signRaw(t *testing.T, priv ed25519.PrivateKey, m Manifest) (raw, sig []byte) {
	t.Helper()
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	sig = []byte(base64.StdEncoding.EncodeToString(ed25519.Sign(priv, raw)) + "\n")
	return raw, sig
}

func TestManifestVerifyAcceptsASignedRelease(t *testing.T) {
	pub, priv := testKey(t)
	raw, sig := signRaw(t, priv, testManifest(5, nil))
	got, err := Verify(raw, sig, []ed25519.PublicKey{pub})
	if err != nil || got.Serial != 5 || got.Version != "0.9.0" || got.Product != "tether" {
		t.Fatalf("verify: %+v %v", got, err)
	}
	other, _ := testKey(t)
	if _, err := Verify(raw, sig, []ed25519.PublicKey{other}); WordOf(err) != "bad-signature" {
		t.Fatalf("other key: %v", err)
	}
	prev := publisherKeys
	t.Cleanup(func() { publisherKeys = prev })
	SetPublisherKeys(base64.StdEncoding.EncodeToString(pub))
	if !HasKeys() || len(PublisherKeys()) != 1 {
		t.Fatal("publisher key did not parse")
	}
	SetPublisherKeys("")
	if HasKeys() {
		t.Fatal("empty keys must not update")
	}
	SetSerial("")
	if CurrentSerial() != 0 {
		t.Fatal("empty serial")
	}
	SetSerial("2026112901")
	if CurrentSerial() != 2026112901 {
		t.Fatal(CurrentSerial())
	}
	SetSerial("nope")
	if CurrentSerial() != 0 {
		t.Fatal("bad serial")
	}
}

func TestManifestRejects(t *testing.T) {
	pub, priv := testKey(t)
	keys := []ed25519.PublicKey{pub}
	base := testManifest(5, nil)
	raw, sig := signRaw(t, priv, base)
	if _, err := Verify(raw, []byte("not-base64"), keys); WordOf(err) != "bad-signature" {
		t.Fatalf("sig: %v", err)
	}
	if _, err := Verify([]byte(strings.Replace(string(raw), `"serial":5`, `"serial":6`, 1)), sig, keys); WordOf(err) != "bad-signature" {
		t.Fatalf("tamper: %v", err)
	}
	cases := []struct {
		name string
		edit func(*Manifest)
	}{
		{"schema", func(m *Manifest) { m.Schema = 2 }},
		{"product", func(m *Manifest) { m.Product = "other" }},
		{"version", func(m *Manifest) { m.Version = "../x" }},
		{"serial", func(m *Manifest) { m.Serial = -1 }},
		{"slash", func(m *Manifest) {
			m.Files["linux-amd64"] = File{Name: "a/tether-linux-amd64", Size: 4, SHA256: strings.Repeat("ab", 32)}
		}},
		{"dotdot", func(m *Manifest) {
			m.Files["linux-amd64"] = File{Name: "tether-..-amd64", Size: 4, SHA256: strings.Repeat("ab", 32)}
		}},
		{"size0", func(m *Manifest) {
			m.Files["linux-amd64"] = File{Name: "tether-linux-amd64", Size: 0, SHA256: strings.Repeat("ab", 32)}
		}},
		{"huge", func(m *Manifest) {
			m.Files["linux-amd64"] = File{Name: "tether-linux-amd64", Size: maxFileSize + 1, SHA256: strings.Repeat("ab", 32)}
		}},
		{"sha", func(m *Manifest) {
			m.Files["linux-amd64"] = File{Name: "tether-linux-amd64", Size: 4, SHA256: strings.Repeat("AB", 32)}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m := base
			m.Files = map[string]File{}
			for k, v := range base.Files {
				m.Files[k] = v
			}
			c.edit(&m)
			raw, sig := signRaw(t, priv, m)
			if _, err := Verify(raw, sig, keys); WordOf(err) != "bad-signature" {
				t.Fatalf("got %v", err)
			}
		})
	}
	signedGarbage := ed25519.Sign(priv, []byte("{"))
	if _, err := Verify([]byte("{"), []byte(base64.StdEncoding.EncodeToString(signedGarbage)), keys); WordOf(err) != "bad-signature" {
		t.Fatalf("garbage: %v", err)
	}
}
