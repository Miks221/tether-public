package identity

import (
	"crypto/ecdh"
	"crypto/rand"
	"math/big"
	"slices"
	"testing"
)

func littleEndian(n *big.Int) []byte {
	b := n.FillBytes(make([]byte, 32))
	slices.Reverse(b)
	return b
}

// WeakKey refuses every encoding of the eight points of small order and
// every encoding that is not canonical, and takes the keys devices make.
func TestWeakKeys(t *testing.T) {
	p := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 255), big.NewInt(19))
	one := big.NewInt(1)
	withSign := func(y []byte) [][]byte {
		signed := slices.Clone(y)
		signed[31] |= 0x80
		return [][]byte{slices.Clone(y), signed}
	}
	var weak [][]byte
	for _, y := range smallOrder {
		weak = append(weak, withSign(y[:])...)
		// y is a point of small order: but for the identity (y = 1), its
		// Montgomery u = (1+y)/(1−y) makes X25519 all zero
		be := slices.Clone(y[:])
		slices.Reverse(be)
		yi := new(big.Int).SetBytes(be)
		if yi.Cmp(one) == 0 {
			continue
		}
		den := new(big.Int).Mod(new(big.Int).Sub(one, yi), p)
		u := new(big.Int).Mul(new(big.Int).Add(one, yi), new(big.Int).ModInverse(den, p))
		pub, err := ecdh.X25519().NewPublicKey(littleEndian(u.Mod(u, p)))
		if err != nil {
			t.Fatal(err)
		}
		priv, err := ecdh.X25519().GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := priv.ECDH(pub); err == nil {
			t.Fatalf("y %x is not of a point of small order", y)
		}
	}
	for _, y := range []*big.Int{p, new(big.Int).Add(p, one), new(big.Int).Sub(new(big.Int).Lsh(one, 255), one)} {
		weak = append(weak, withSign(littleEndian(y))...)
	}
	for _, k := range weak {
		if !WeakKey(k) {
			t.Fatalf("WeakKey takes %x", k)
		}
	}
	if WeakKey(littleEndian(new(big.Int).Sub(p, big.NewInt(2)))) {
		t.Fatal("WeakKey refuses p − 2, which is canonical and not of small order")
	}
	for range 50 {
		id, err := Generate()
		if err != nil {
			t.Fatal(err)
		}
		if WeakKey(id.Public()) {
			t.Fatalf("WeakKey refuses %x", id.Public())
		}
	}
}
