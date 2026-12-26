package e2e

import (
	"bytes"
	"slices"
	"testing"
)

// The handshake's parsers never panic, take only well-formed messages and
// refuse over-long ones: C1 is 54 bytes, N1 at most maxN1, C2 and N2 at
// most maxHello. What C1 and N1 take, they give back byte for byte.
func FuzzHandshakeMessages(f *testing.F) {
	v := loadVectors(f)
	h := v.Handshake
	f.Add(unhex(f, h.C1))
	f.Add(unhex(f, h.N1))
	f.Add([]byte(h.C2Plaintext))
	f.Add([]byte(h.N2Plaintext))
	f.Add([]byte(`{"pair":{"pub":"a","name":"b","key_storage":"exportable","proof":"c","sig":"d"}}`))
	f.Add([]byte(`{"ok":false,"error":{"code":"unauthorized"}}`))
	f.Add(append(unhex(f, h.C1), 0))
	f.Add(bytes.Repeat([]byte{0xff}, maxN1+1))
	f.Add(append([]byte(`{"device":"d","sig":"`), append(bytes.Repeat([]byte("A"), maxHello), '"', '}')...))
	// fits, but not once json.Marshal has escaped every > as \u003e
	f.Add(append([]byte(`{"device":"d","sig":"`), append(bytes.Repeat([]byte(">"), maxHello-30), '"', '}')...))
	f.Fuzz(func(t *testing.T, msg []byte) {
		if m, _, err := parseC1(msg); err == nil {
			if len(msg) != c1Size || !bytes.Equal(marshalC1(m.mode, m.eph, m.random), msg) {
				t.Fatalf("C1 %x taken as %+v", msg, m)
			}
		}
		if m, err := parseN1(msg); err == nil {
			if len(msg) > maxN1 || !bytes.Equal(cat(m.unsigned, m.sig), msg) || !bytes.Equal(marshalN1(m.node, m.key, m.eph), m.unsigned) {
				t.Fatalf("N1 %x taken as %+v", msg, m)
			}
		}
		for _, mode := range []Mode{ModeSession, ModePairing} {
			c2, err := parseC2(mode, msg)
			if err != nil {
				continue
			}
			if len(msg) > maxHello {
				t.Fatalf("a C2 of %d bytes was taken", len(msg))
			}
			p := c2.Pairing
			ok := mode == ModeSession && c2.Device != "" && c2.Sig != "" && p == nil ||
				mode == ModePairing && c2.Device == "" && c2.Sig == "" && p != nil && !slices.Contains([]string{p.Pub, p.Name, p.KeyStorage, p.Proof, p.Sig}, "")
			if !ok {
				t.Fatalf("C2 %q taken in mode %d as %+v", msg, mode, c2)
			}
			again, err := marshalC2(c2)
			if err != nil {
				t.Fatal(err)
			}
			if len(again) > maxHello {
				continue // escaping made it longer than a C2 may be
			}
			if back, err := parseC2(mode, again); err != nil || back.Device != c2.Device || back.Sig != c2.Sig || (p != nil && *back.Pairing != *p) {
				t.Fatalf("C2 %q does not survive a round trip: %s %v", msg, again, err)
			}
		}
		if _, err := parseN2(msg); err == nil && len(msg) > maxHello {
			t.Fatalf("an N2 of %d bytes was taken", len(msg))
		}
	})
}
