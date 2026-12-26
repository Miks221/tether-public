package identity

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base32"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"
)

func newLinkPairerAt(now *time.Time) *LinkPairer {
	p := NewLinkPairer(0)
	p.now = func() time.Time { return *now }
	return p
}

func proofOf(secret, h2 []byte, dev *Identity) string {
	m := hmac.New(sha256.New, secret)
	m.Write([]byte("tether-pair-v1\n"))
	m.Write(h2)
	m.Write(dev.Public())
	return hex.EncodeToString(m.Sum(nil))
}

func TestPairingLinkSecretSingleUseAndExpiry(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	p := newLinkPairerAt(&now)
	dev, _ := Generate()
	h2 := bytes.Repeat([]byte{7}, 32)

	secret, exp, err := p.Issue()
	if err != nil || len(secret) != 16 || !exp.Equal(now.Add(5*time.Minute)) {
		t.Fatalf("issue: %d bytes, expiry %v, %v", len(secret), exp, err)
	}
	if !p.Until().Equal(exp) {
		t.Fatalf("until %v, want %v", p.Until(), exp)
	}
	// a proof under another secret, over another h2 or for another key does not redeem it
	other, _ := Generate()
	for name, proof := range map[string]string{
		"other secret": proofOf(bytes.Repeat([]byte{1}, 16), h2, dev),
		"other h2":     proofOf(secret, bytes.Repeat([]byte{8}, 32), dev),
		"other key":    proofOf(secret, h2, other),
		"not hex":      "zz",
		"empty":        "",
	} {
		if err := p.Redeem(h2, dev.Public(), proof); !errors.Is(err, ErrPairingInvalid) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if err := p.Redeem(h2, dev.Public(), strings.ToUpper(proofOf(secret, h2, dev))); err != nil {
		t.Fatalf("redeem: %v", err)
	}
	if err := p.Redeem(h2, dev.Public(), proofOf(secret, h2, dev)); !errors.Is(err, ErrPairingInvalid) {
		t.Fatalf("a second use: %v", err)
	}
	if !p.Until().IsZero() {
		t.Fatalf("no secret is live, until %v", p.Until())
	}

	// expiry: valid just before, refused at the expiry
	late, _, _ := p.Issue()
	now = now.Add(5*time.Minute - time.Second)
	early, earlyExp, _ := p.Issue()
	now = now.Add(time.Second)
	if err := p.Redeem(h2, dev.Public(), proofOf(late, h2, dev)); !errors.Is(err, ErrPairingInvalid) {
		t.Fatalf("an expired secret: %v", err)
	}
	if !p.Until().Equal(earlyExp) {
		t.Fatalf("until %v, want the live secret's %v", p.Until(), earlyExp)
	}
	if err := p.Redeem(h2, dev.Public(), proofOf(early, h2, dev)); err != nil {
		t.Fatalf("a live secret next to an expired one: %v", err)
	}
	if bytes.Equal(late, early) {
		t.Fatal("two secrets alike")
	}
}

func TestPairLinkRoundTrip(t *testing.T) {
	node, _ := Generate()
	l := PairLink{Node: node.ID(), Key: node.Public(), Secret: bytes.Repeat([]byte{0xfb}, 16), Expiry: time.Unix(1_800_000_300, 0), Name: "desk 台式机"}
	u := l.URL("tether.example.com")
	if !strings.HasPrefix(u, "https://tether.example.com/#pair=") || strings.ContainsAny(strings.TrimPrefix(u, "https://tether.example.com/#pair="), "+/=") {
		t.Fatalf("link %s", u)
	}
	host, got, err := ParsePairLink(" " + u + "\n")
	if err != nil || host != "tether.example.com" || got.Node != l.Node || !got.Key.Equal(l.Key) ||
		!bytes.Equal(got.Secret, l.Secret) || !got.Expiry.Equal(l.Expiry) || got.Name != l.Name {
		t.Fatalf("parsed %q %+v %v", host, got, err)
	}
	// the fields as D6 names them
	raw, _ := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(u, "https://tether.example.com/#pair="))
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil || len(m) != 5 || m["n"] != l.Node || m["k"] != EncodePublic(l.Key) ||
		m["s"] != base64.RawURLEncoding.EncodeToString(l.Secret) || m["e"] != float64(1_800_000_300) || m["nm"] != l.Name {
		t.Fatalf("payload %s", raw)
	}
}

func TestParsePairLinkRefusesBadLinks(t *testing.T) {
	node, _ := Generate()
	other, _ := Generate()
	good := PairLink{Node: node.ID(), Key: node.Public(), Secret: bytes.Repeat([]byte{1}, 16), Expiry: time.Unix(1_800_000_300, 0), Name: "desk"}
	payload := func(m map[string]any) string {
		raw, _ := json.Marshal(m)
		return "https://tether.example.com/#pair=" + base64.RawURLEncoding.EncodeToString(raw)
	}
	fields := func() map[string]any {
		return map[string]any{"n": good.Node, "k": EncodePublic(good.Key), "s": base64.RawURLEncoding.EncodeToString(good.Secret), "e": 1_800_000_300, "nm": "desk"}
	}
	with := func(k string, v any) string {
		m := fields()
		if v == nil {
			delete(m, k)
		} else {
			m[k] = v
		}
		return payload(m)
	}
	for name, link := range map[string]string{
		"http":           strings.Replace(good.URL("tether.example.com"), "https://", "http://", 1),
		"no fragment":    "https://tether.example.com/",
		"other fragment": "https://tether.example.com/#x=1",
		"path":           strings.Replace(good.URL("tether.example.com"), "/#", "/app/#", 1),
		"port":           strings.Replace(good.URL("tether.example.com"), ".com/", ".com:8443/", 1),
		"user":           strings.Replace(good.URL("tether.example.com"), "https://", "https://a@", 1),
		"not base64":     "https://tether.example.com/#pair=!!",
		"not json":       "https://tether.example.com/#pair=" + base64.RawURLEncoding.EncodeToString([]byte("pair")),
		"id of another":  with("n", other.ID()),
		"bad key":        with("k", "AAAA"),
		"short secret":   with("s", base64.RawURLEncoding.EncodeToString([]byte("short"))),
		"no expiry":      with("e", nil),
		"no name":        with("nm", ""),
		"long name":      with("nm", strings.Repeat("n", 65)),
		"control name":   with("nm", "desk\x1b[2J"),
	} {
		if _, _, err := ParsePairLink(link); err == nil {
			t.Errorf("%s: accepted %s", name, link)
		}
	}
}

func TestFingerprintIsSixteenBase32CharactersInFours(t *testing.T) {
	id, _ := Generate()
	fp := Fingerprint(id.Public())
	if !regexp.MustCompile(`^[A-Z2-7]{4}-[A-Z2-7]{4}-[A-Z2-7]{4}-[A-Z2-7]{4}$`).MatchString(fp) {
		t.Fatalf("fingerprint %q", fp)
	}
	sum := sha256.Sum256(id.Public())
	if want := strings.ReplaceAll(fp, "-", ""); !strings.HasPrefix(base32.StdEncoding.EncodeToString(sum[:]), want) {
		t.Fatalf("fingerprint %q is not the start of base32(sha256(key))", fp)
	}
}
