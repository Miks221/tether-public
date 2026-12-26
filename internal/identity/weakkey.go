package identity

import (
	"crypto/ed25519"
	"encoding/hex"
	"slices"
)

// smallOrder is y, the encoding of a point without the sign of its x, for
// the eight points of small order on edwards25519: 0 (order 4), 1 (the
// identity), p−1 (order 2) and the two of order 8. Their other encodings
// have y = p or p+1, which are not canonical.
var smallOrder = func() [][32]byte {
	var ys [][32]byte
	for _, h := range []string{
		"0000000000000000000000000000000000000000000000000000000000000000",
		"0100000000000000000000000000000000000000000000000000000000000000",
		"ecffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff7f",
		"26e8958fc2b227b045c3f489f2ef98f0d5dfac05d3c63339b13802886d53fc05",
		"c7176a703d4dd84fba3c0b760d10670f2a2053fa2c39ccc64ec7fd7792ac037a",
	} {
		var y [32]byte
		if _, err := hex.Decode(y[:], []byte(h)); err != nil {
			panic(err)
		}
		ys = append(ys, y)
	}
	return ys
}()

// WeakKey reports whether a signature with pub can verify without its
// private key: pub is a point of small order (crypto/ed25519 takes such
// keys, and under the identity one signature verifies for any message),
// or an encoding that is not canonical (y ≥ p = 2^255 − 19), which
// crypto/ed25519 also takes and whose device id is not the key's. No such
// key is paired, through any entry.
func WeakKey(pub ed25519.PublicKey) bool {
	if len(pub) != ed25519.PublicKeySize {
		return true
	}
	y := [32]byte(pub)
	y[31] &= 0x7f
	// y ≥ p: 0x7f, thirty 0xff and at least 0xed, little-endian
	high := y[31] == 0x7f && y[0] >= 0xed
	for _, b := range y[1:31] {
		high = high && b == 0xff
	}
	return high || slices.Contains(smallOrder, y)
}
