package passkey

import (
	"encoding/hex"
	"testing"
)

func TestJSChallenge(t *testing.T) {
	pub := make([]byte, 32)
	for i := range pub {
		pub[i] = byte(i)
	}
	if got := hex.EncodeToString(Challenge(pub, 1793163985123)); got != "c3a8db8ccc226ce4a91a575b1249377af8e0876e2effef57bec0f4c22b2b6f4b" {
		t.Fatal(got)
	}
}
