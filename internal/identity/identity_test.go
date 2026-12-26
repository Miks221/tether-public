package identity

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestSaveLoadRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "identity.json")
	id, created, err := LoadOrGenerate(path)
	if err != nil || !created {
		t.Fatalf("first LoadOrGenerate: created=%v err=%v", created, err)
	}
	again, created, err := LoadOrGenerate(path)
	if err != nil || created {
		t.Fatalf("second LoadOrGenerate: created=%v err=%v", created, err)
	}
	if again.ID() != id.ID() || !again.Public().Equal(id.Public()) {
		t.Fatal("loaded identity differs from generated one")
	}
	if !strings.HasPrefix(id.ID(), "dev_") || len(id.ID()) != 4+24 {
		t.Fatalf("unexpected device id %q", id.ID())
	}
	if runtime.GOOS != "windows" {
		st, _ := os.Stat(path)
		if st.Mode().Perm() != 0o600 {
			t.Fatalf("key file mode = %o, want 600", st.Mode().Perm())
		}
		dst, _ := os.Stat(filepath.Dir(path))
		if dst.Mode().Perm() != 0o700 {
			t.Fatalf("key dir mode = %o, want 700", dst.Mode().Perm())
		}
	}
	msg := []byte("hello")
	sig := id.Sign(msg)
	if !Verify(again.Public(), msg, sig) {
		t.Fatal("signature from saved identity does not verify after reload")
	}
	if Verify(again.Public(), []byte("tampered"), sig) || Verify(nil, msg, sig) || Verify(again.Public(), msg, sig[:10]) {
		t.Fatal("verify accepted bad input")
	}
}

func TestLoadRejectsCorruptFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "identity.json")
	for _, body := range []string{"{}", `{"version":1,"public":"x","private":"y"}`, "not json"} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(path); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("body %q: want ErrCorrupt, got %v", body, err)
		}
	}
	// a mismatched pair (public key of another identity) is also corrupt
	a, _ := Generate()
	b, _ := Generate()
	if err := Save(path, a); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	swapped := strings.Replace(string(raw), EncodePublic(a.Public()), EncodePublic(b.Public()), 1)
	_ = os.WriteFile(path, []byte(swapped), 0o600)
	if _, err := Load(path); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("mismatched pair: want ErrCorrupt, got %v", err)
	}
}

func TestPublicKeyTextForm(t *testing.T) {
	id, _ := Generate()
	pub, err := DecodePublic(EncodePublic(id.Public()))
	if err != nil || !pub.Equal(id.Public()) {
		t.Fatalf("public key text round trip failed: %v", err)
	}
	if _, err := DecodePublic("QUJD"); err == nil {
		t.Fatal("short key accepted")
	}
	if DeviceID(pub) != id.ID() {
		t.Fatal("DeviceID must match Identity.ID")
	}
}

func TestPairingCodeSingleUseAndExpiry(t *testing.T) {
	p := NewPairer(5 * time.Minute)
	now := time.Date(2026, 10, 20, 16, 0, 0, 0, time.UTC)
	p.now = func() time.Time { return now }

	code, exp, err := p.Issue()
	if err != nil || len(code) != 8 || !exp.Equal(now.Add(5*time.Minute)) {
		t.Fatalf("issue: code=%q exp=%v err=%v", code, exp, err)
	}
	if err := p.Redeem("00000000"); !errors.Is(err, ErrPairingInvalid) && code != "00000000" {
		t.Fatalf("unknown code accepted: %v", err)
	}
	if err := p.Redeem(code); err != nil {
		t.Fatalf("first redeem failed: %v", err)
	}
	if err := p.Redeem(code); !errors.Is(err, ErrPairingInvalid) {
		t.Fatalf("second redeem must fail, got %v", err)
	}

	code2, _, _ := p.Issue()
	now = now.Add(5 * time.Minute) // exactly at expiry is already invalid
	if err := p.Redeem(code2); !errors.Is(err, ErrPairingInvalid) {
		t.Fatalf("expired code accepted: %v", err)
	}
	if len(p.codes) != 0 {
		t.Fatalf("expired codes must be pruned, %d left", len(p.codes))
	}
}
