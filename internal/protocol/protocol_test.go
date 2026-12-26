package protocol

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestRoundTripAllKinds(t *testing.T) {
	frames := []any{
		NewHello("dev_a", "tether/test"),
		NewNodeHello("dev_n", "tether/test"),
		Request{Kind: KindReq, V: Version, Node: "dev_n", ID: "r1", TS: 1700000000000, Nonce: "nonce-roundtrip-01", Device: "dev_a", Action: "conversations.list", Args: json.RawMessage(`{"limit":5}`), Sig: "c2ln"},
		Response{Kind: KindRes, ID: "r1", OK: true, Result: json.RawMessage(`[]`)},
		ErrResponse("r2", CodeUnauthorized, ""),
		Event{Kind: KindEvent, Type: "queue.changed", Conversation: "c1", TS: 1, Data: json.RawMessage(`{"n":1}`)},
	}
	for _, f := range frames {
		enc, err := Encode(f)
		if err != nil {
			t.Fatalf("encode %T: %v", f, err)
		}
		if !bytes.HasSuffix(enc, []byte("\n")) {
			t.Fatalf("frame must end with newline: %q", enc)
		}
		dec, err := Decode(enc)
		if err != nil {
			t.Fatalf("decode %T: %v", f, err)
		}
		a, _ := json.Marshal(f)
		b, _ := json.Marshal(dec)
		if !bytes.Equal(a, b) {
			t.Fatalf("round trip mismatch for %T:\n%s\n%s", f, a, b)
		}
	}
}

func TestDecodeRejectsUnknownKind(t *testing.T) {
	if _, err := Decode([]byte(`{"kind":"nope"}`)); !errors.Is(err, ErrUnknownKind) {
		t.Fatalf("want ErrUnknownKind, got %v", err)
	}
	if _, err := Decode([]byte(`not json`)); err == nil {
		t.Fatal("want error for invalid json")
	}
}

func TestNegotiate(t *testing.T) {
	v, err := Negotiate([]int{1, 2, 3}, []int{2, 3, 7})
	if err != nil || v != 3 {
		t.Fatalf("want 3, got %d %v", v, err)
	}
	if _, err := Negotiate([]int{1}, []int{2}); !errors.Is(err, ErrNoCommonVer) {
		t.Fatalf("want ErrNoCommonVer, got %v", err)
	}
}

func TestSigningBytesIndependentOfArgFormatting(t *testing.T) {
	base := Request{Kind: KindReq, V: Version, Node: "n", ID: "r1", TS: 10, Nonce: "nonce-signing-0001", Device: "d", Action: "a"}
	a, b := base, base
	a.Args = json.RawMessage(`{"x":1,"y":[1,2]}`)
	b.Args = json.RawMessage("{ \"y\": [1, 2],\n \"x\": 1 }")
	if !bytes.Equal(a.SigningBytes(), b.SigningBytes()) {
		t.Fatal("same args in different formatting must sign identically")
	}
	c := base
	c.Args = json.RawMessage(`{"x":2}`)
	if bytes.Equal(a.SigningBytes(), c.SigningBytes()) {
		t.Fatal("different args must change the signed bytes")
	}
	d := a
	d.Sig = "anything"
	if !bytes.Equal(a.SigningBytes(), d.SigningBytes()) {
		t.Fatal("signature field must not be part of the signed bytes")
	}
	e := a
	e.Action = "b"
	if bytes.Equal(a.SigningBytes(), e.SigningBytes()) {
		t.Fatal("action must be covered by the signature")
	}
}

// Spec: 转投别的 node — the signed bytes name the node a request is for, so
// a request signed for one node does not verify on another.
func TestSigningBytesNameTheNode(t *testing.T) {
	args := `{"id":"c1","text":"hi"}`
	req := Request{Kind: KindReq, V: Version, Node: "dev_NODEA", ID: "r1", TS: 1700000000000, Nonce: "nonce-signing-0002", Device: "dev_PHONE", Action: "conversation.send", Args: json.RawMessage(args)}
	sum := sha256.Sum256([]byte(args))
	want := "tether-req-v2\ndev_NODEA\nr1\n1700000000000\nnonce-signing-0002\ndev_PHONE\nconversation.send\n" + hex.EncodeToString(sum[:])
	if got := string(req.SigningBytes()); got != want {
		t.Fatalf("signing bytes\n got %q\nwant %q", got, want)
	}
	other := req
	other.Node = "dev_NODEB"
	if bytes.Equal(req.SigningBytes(), other.SigningBytes()) {
		t.Fatal("a request for another node must sign other bytes")
	}
}

// Every signed or MACed byte string starts with the prefix of its purpose,
// and no prefix starts another, so bytes made for one purpose never pass for
// another (the node's key signs requests as this computer's CLI too).
func TestSigningPrefixesAreNotPrefixesOfEachOther(t *testing.T) {
	prefixes := []string{PrefixRequest, PrefixRelayNode, PrefixRelayDial, PrefixRelaySpare, PrefixE2ENode, PrefixE2EClient, PrefixPair, PrefixShare}
	want := []string{"tether-req-v2\n", "tether-relay-node-v1\n", "tether-relay-dial-v1\n", "tether-relay-spare-v1\n", "tether-e2e-v1/node\n", "tether-e2e-v1/client\n", "tether-pair-v1\n", "tether-share-v1\n"}
	if !slices.Equal(prefixes, want) {
		t.Fatalf("prefixes %q, want %q", prefixes, want)
	}
	for i, a := range prefixes {
		for j, b := range prefixes {
			if i != j && strings.HasPrefix(b, a) {
				t.Errorf("%q starts %q", a, b)
			}
		}
	}
	req := Request{Kind: KindReq, V: Version, Node: "dev_NODEA", ID: "r1", TS: 1, Nonce: "nonce-signing-0003", Device: "dev_PHONE", Action: "cursor.status"}
	if !bytes.HasPrefix(req.SigningBytes(), []byte(PrefixRequest)) {
		t.Fatalf("request bytes %q do not start with %q", req.SigningBytes(), PrefixRequest)
	}
}

// Only v1 is retired, whatever Version is: from v2 on, a node of version N
// also speaks N-1, so a newer node does not refuse the pages and CLIs of
// the version before.
func TestOnlyV1IsRetired(t *testing.T) {
	if !Retired(1) {
		t.Fatal("v1 must be retired")
	}
	for _, v := range []int{0, 2, Version, Version + 1} {
		if Retired(v) {
			t.Fatalf("Retired(%d) = true", v)
		}
	}
	if RetiredReason != "protocol: this node speaks v2; reload the page or update tether" {
		t.Fatalf("reason %q", RetiredReason)
	}
}

func TestValidate(t *testing.T) {
	good := Request{Kind: KindReq, V: Version, Node: "n", ID: "r", TS: 1, Nonce: "0123456789abcdef0123456789abcdef", Device: "d", Action: "a"}
	if err := good.Validate(); err != nil {
		t.Fatalf("valid request rejected: %v", err)
	}
	for _, nonce := range []string{strings.Repeat("a", 16), strings.Repeat("Z", 64), "AZaz09_-AZaz09_-"} {
		r := good
		r.Nonce = nonce
		if err := r.Validate(); err != nil {
			t.Fatalf("nonce %q rejected: %v", nonce, err)
		}
	}
	for name, mutate := range map[string]func(*Request){
		"kind":         func(r *Request) { r.Kind = KindRes },
		"node":         func(r *Request) { r.Node = "" },
		"id":           func(r *Request) { r.ID = "" },
		"nonce":        func(r *Request) { r.Nonce = "" },
		"short nonce":  func(r *Request) { r.Nonce = strings.Repeat("a", 15) },
		"long nonce":   func(r *Request) { r.Nonce = strings.Repeat("a", 65) },
		"nonce space":  func(r *Request) { r.Nonce = "0123456789 abcdef" },
		"nonce line":   func(r *Request) { r.Nonce = "0123456789abcdef\nforged 2099" },
		"nonce colon":  func(r *Request) { r.Nonce = "0123456789:abcdef" },
		"nonce letter": func(r *Request) { r.Nonce = "0123456789abcdeé" },
		"ts":           func(r *Request) { r.TS = 0 },
		"ver":          func(r *Request) { r.V = 99 },
		"v1":           func(r *Request) { r.V = 1 },
		"args":         func(r *Request) { r.Args = json.RawMessage(`{bad`) },
	} {
		r := good
		mutate(&r)
		if err := r.Validate(); err == nil {
			t.Fatalf("%s: invalid request accepted", name)
		}
	}
	bad := good
	bad.Nonce = "short"
	if err := bad.Validate(); !errors.Is(err, ErrBadNonce) {
		t.Fatalf("short nonce: want ErrBadNonce, got %v", err)
	}
}

func TestOKResponse(t *testing.T) {
	res, err := OKResponse("r1", map[string]int{"n": 2})
	if err != nil || !res.OK || res.ID != "r1" || string(res.Result) != `{"n":2}` {
		t.Fatalf("unexpected response %+v %v", res, err)
	}
}
