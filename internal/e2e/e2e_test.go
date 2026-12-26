package e2e

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/identity"
	"github.com/Miks221/tether-public/internal/protocol"
)

// What the two ends say once the session is up: the frames of the session
// layer, whatever they are.
var (
	up   = []string{`{"kind":"hello","versions":[2]}`, `{"kind":"req","id":"r1"}`, `{"kind":"req","id":"r2"}`}
	down = []string{`{"kind":"hello","versions":[2],"node":"n"}`, `{"kind":"res","id":"r1","ok":true}`, `{"kind":"event","event":"queue.changed"}`}
)

// closedWith fails unless end closed its pipe first, with one of codes.
func closedWith(t *testing.T, what string, end *pipeEnd, codes ...int) {
	t.Helper()
	code, ok := end.closedHere()
	if !ok || !slices.Contains(codes, code) {
		t.Fatalf("%s: closed by this end %v, code %d; want one of %v", what, ok, code, codes)
	}
}

// freshKey is a valid X25519 public key.
func freshKey(t *testing.T) []byte {
	t.Helper()
	k, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return k.PublicKey().Bytes()
}

// forgeN1 is the N1 for c1 that names id and key, carries the ephemeral
// key eph and is signed by signer: what a node, or a relay playing one,
// answers. It is written out here, apart from the package's own code.
func forgeN1(c1 []byte, id string, key ed25519.PublicKey, eph []byte, signer *identity.Identity) []byte {
	unsigned := append([]byte{byte(len(id))}, id...)
	unsigned = append(unsigned, key...)
	unsigned = append(unsigned, eph...)
	h1 := sha256.Sum256(append(append([]byte(nil), c1...), unsigned...))
	return append(unsigned, signer.Sign(append([]byte(protocol.PrefixE2ENode), h1[:]...))...)
}

// answerAs is a hook for the way to the node that keeps C1 from it and
// answers the client with the N1 that n1 makes of it: a relay that plays
// the node.
func answerAs(n1 func(c1 []byte) []byte) hook {
	return func(r *relayStub, i int, m message) []message {
		if i == 0 {
			_ = r.client.send(message{true, n1(m.data)})
			return nil
		}
		return []message{m}
	}
}

// handClient plays a client by hand on conn: C1 for mode, then, once N1
// checks out against f.node, c2(h2) as the plaintext of C2. It returns the
// client's two directions.
func handClient(t *testing.T, conn Conn, f *fixture, mode Mode, c2 func(h2 []byte) []byte) (send, recv *direction) {
	t.Helper()
	ctx := context.Background()
	eph, err := newEphemeral(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	random := make([]byte, 16)
	_, _ = rand.Read(random)
	c1 := marshalC1(mode, eph.PublicKey().Bytes(), random)
	if err := conn.Write(ctx, c1); err != nil {
		t.Fatal(err)
	}
	_, raw, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("no N1: %v", err)
	}
	n1, err := parseN1(raw)
	if err != nil {
		t.Fatal(err)
	}
	cfg := Client{NodeID: f.node.ID(), NodeKey: f.node.Public()}
	h1, err := cfg.checkN1(c1, n1)
	if err != nil {
		t.Fatal(err)
	}
	ss, err := sharedSecret(eph, n1.eph)
	if err != nil {
		t.Fatal(err)
	}
	h2 := hashOf(h1, n1.sig)
	c2n, n2c, err := sessionKeys(ss, h2)
	if err != nil {
		t.Fatal(err)
	}
	send, _ = newDirection(c2n, dirClientToNode, MaxClientFrame)
	recv, _ = newDirection(n2c, dirNodeToClient, MaxNodeFrame)
	frame, err := send.seal(c2(h2))
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Write(ctx, frame); err != nil {
		t.Fatal(err)
	}
	return send, recv
}

// sessionC2 is a session-mode C2 naming device, signed by signer over msg.
func sessionC2(device string, signer *identity.Identity, msg []byte) []byte {
	return []byte(`{"device":"` + device + `","sig":"` + base64.StdEncoding.EncodeToString(signer.Sign(msg)) + `"}`)
}

// sessionPair is a client's and a node's session on the two ends of a
// pipe, with fixed keys and no handshake.
func sessionPair(t *testing.T) (cs, ns *Session, ce, ne *pipeEnd, c2n, n2c []byte) {
	t.Helper()
	c2n, n2c = bytes.Repeat([]byte{1}, 32), bytes.Repeat([]byte{2}, 32)
	ce, ne = newPipe()
	cs, err := newSession(ce, c2n, n2c, true)
	if err != nil {
		t.Fatal(err)
	}
	ns, err = newSession(ne, c2n, n2c, false)
	if err != nil {
		t.Fatal(err)
	}
	return cs, ns, ce, ne, c2n, n2c
}

// Spec: 端到端会话 — through an honest relay the session carries frames both
// ways, each end knows the other, and the relay sees neither the frames nor
// the device.
func TestSessionCarriesFramesBothWays(t *testing.T) {
	f := newFixture(t)
	r := converse(t, f.client(), f.nodeSide(f.node), nil, nil, up, down)
	if r.dialErr != nil || r.acceptErr != nil {
		t.Fatalf("handshake: %v / %v", r.dialErr, r.acceptErr)
	}
	if !slices.Equal(r.nodeGot, up) || !slices.Equal(r.clientGot, down) {
		t.Fatalf("node got %q, client got %q", r.nodeGot, r.clientGot)
	}
	if r.nodeSession.Device() != f.device.ID() || r.clientSession.NodeName() != "laptop" {
		t.Fatalf("device %q, node name %q", r.nodeSession.Device(), r.clientSession.NodeName())
	}
	for _, m := range append(r.client.written(), r.node.written()...) {
		if !m.binary {
			t.Fatal("a text message on the wire")
		}
		for _, p := range append(slices.Clone(up), append(down, f.device.ID(), "laptop")...) {
			if bytes.Contains(m.data, []byte(p)) {
				t.Fatalf("the relay saw %q in the clear", p)
			}
		}
	}
	if n := len(r.client.written()); n != 2+len(up) {
		t.Fatalf("the client wrote %d messages", n)
	}
}

// Frames up to their direction's plaintext limit go through, empty ones
// too; one byte more is refused before anything is sent, and the session
// goes on.
func TestFramesUpToTheirDirectionsLimit(t *testing.T) {
	f := newFixture(t)
	bigUp, bigDown := strings.Repeat("u", MaxClientFrame), strings.Repeat("d", MaxNodeFrame)
	r := converse(t, f.client(), f.nodeSide(f.node), nil, nil, []string{bigUp, ""}, []string{bigDown, ""})
	if len(r.nodeGot) != 2 || r.nodeGot[0] != bigUp || r.nodeGot[1] != "" || len(r.clientGot) != 2 || r.clientGot[0] != bigDown || r.clientGot[1] != "" {
		t.Fatalf("frames at the limits: %v %v %v %v", r.dialErr, r.acceptErr, r.nodeErr, r.clientErr)
	}
	cs, ns, ce, ne, _, _ := sessionPair(t)
	ctx := context.Background()
	if err := cs.Write(ctx, make([]byte, MaxClientFrame+1)); !errors.Is(err, ErrTooBig) {
		t.Fatalf("client over the limit: %v", err)
	}
	if err := ns.Write(ctx, make([]byte, MaxNodeFrame+1)); !errors.Is(err, ErrTooBig) {
		t.Fatalf("node over the limit: %v", err)
	}
	if len(ce.written()) != 0 || len(ne.written()) != 0 {
		t.Fatal("a frame over the limit went out")
	}
	if err := cs.Write(ctx, []byte("after")); err != nil {
		t.Fatal(err)
	}
	if p, err := ns.Read(ctx); err != nil || string(p) != "after" {
		t.Fatalf("the session did not go on: %q %v", p, err)
	}
}

// A frame whose plaintext is over its direction's limit closes the session
// with CloseTooBig before it is decrypted; short ones and text messages with
// CloseProtocol.
func TestOversizedShortOrTextFramesCloseTheSession(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		toNode bool
		msg    func(c2n, n2c []byte) message
		code   int
	}{
		{"client to node over 1 MiB", true, func(c2n, _ []byte) message {
			return message{true, sealFor(c2n, dirClientToNode, 0, make([]byte, MaxClientFrame+1))}
		}, CloseTooBig},
		{"node to client over 16 MiB", false, func(_, n2c []byte) message {
			return message{true, sealFor(n2c, dirNodeToClient, 0, make([]byte, MaxNodeFrame+1))}
		}, CloseTooBig},
		// a frame that would decrypt, sent as a text message
		{"client to node text", true, func(c2n, _ []byte) message {
			return message{false, sealFor(c2n, dirClientToNode, 0, []byte("{}"))}
		}, CloseProtocol},
		{"node to client text", false, func(_, n2c []byte) message {
			return message{false, sealFor(n2c, dirNodeToClient, 0, []byte("{}"))}
		}, CloseProtocol},
	} {
		cs, ns, ce, ne, c2n, n2c := sessionPair(t)
		m := tc.msg(c2n, n2c)
		reader, readerEnd, writerEnd := ns, ne, ce
		if !tc.toNode {
			reader, readerEnd, writerEnd = cs, ce, ne
		}
		if err := writerEnd.send(m); err != nil {
			t.Fatal(err)
		}
		if p, err := reader.Read(ctx); err == nil || p != nil {
			t.Fatalf("%s: read %d bytes", tc.name, len(p))
		}
		closedWith(t, tc.name, readerEnd, tc.code)
	}
	for n := 0; n < TagSize; n++ {
		for _, toNode := range []bool{true, false} {
			cs, ns, ce, ne, _, _ := sessionPair(t)
			reader, readerEnd, writerEnd := ns, ne, ce
			if !toNode {
				reader, readerEnd, writerEnd = cs, ce, ne
			}
			_ = writerEnd.Write(ctx, make([]byte, n))
			if _, err := reader.Read(ctx); !errors.Is(err, ErrProtocol) {
				t.Fatalf("%d-byte frame: %v", n, err)
			}
			closedWith(t, fmt.Sprintf("%d-byte frame", n), readerEnd, CloseProtocol)
		}
	}
}

// Each direction stops at maxFrames frames: the sender closes the session
// instead of sending one more, and a receiver closes it when one more comes.
func TestFrameNumbersRunOut(t *testing.T) {
	defer func(m uint64) { maxFrames = m }(maxFrames)
	maxFrames = 3
	ctx := context.Background()
	cs, ns, ce, _, _, _ := sessionPair(t)
	for i := range 3 {
		if err := cs.Write(ctx, []byte{byte(i)}); err != nil {
			t.Fatalf("frame %d: %v", i, err)
		}
	}
	if err := cs.Write(ctx, []byte("one more")); !errors.Is(err, ErrExhausted) {
		t.Fatalf("frame past the limit: %v", err)
	}
	closedWith(t, "sender", ce, CloseNormal)
	for i := range 3 {
		if p, err := ns.Read(ctx); err != nil || !bytes.Equal(p, []byte{byte(i)}) {
			t.Fatalf("frame %d: %q %v", i, p, err)
		}
	}
	if _, err := ns.Read(ctx); err == nil {
		t.Fatal("read past the close")
	}

	_, ns, ce, ne, c2n, _ := sessionPair(t)
	for i := range 4 {
		_ = ce.Write(ctx, sealFor(c2n, dirClientToNode, uint64(i), []byte{byte(i)}))
	}
	for i := range 3 {
		if _, err := ns.Read(ctx); err != nil {
			t.Fatalf("frame %d: %v", i, err)
		}
	}
	if p, err := ns.Read(ctx); !errors.Is(err, ErrProtocol) || p != nil {
		t.Fatalf("frame past the limit was read: %q %v", p, err)
	}
	closedWith(t, "receiver", ne, CloseProtocol)
}

// Frames written from several goroutines at once arrive in the order of
// their numbers.
func TestConcurrentWritesKeepTheirOrder(t *testing.T) {
	cs, ns, _, _, _, _ := sessionPair(t)
	ctx := context.Background()
	const writers, each = 8, 50
	errs := make(chan error, writers)
	for w := range writers {
		go func() {
			for i := range each {
				if err := ns.Write(ctx, []byte(fmt.Sprintf("%d/%d", w, i))); err != nil {
					errs <- err
					return
				}
			}
			errs <- nil
		}()
	}
	for range writers {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	for i := range writers * each {
		if _, err := cs.Read(ctx); err != nil {
			t.Fatalf("frame %d: %v", i, err)
		}
	}
}

// Spec: 篡改 — whatever byte of whatever message the relay changes, the
// session ends: the receiver of a changed frame closes the session and never
// hands it over, and a changed handshake never authenticates the client.
func TestTamperedFrameClosesTheSession(t *testing.T) {
	f := newFixture(t)
	clean := converse(t, f.client(), f.nodeSide(f.node), nil, nil, up, down)
	if clean.dialErr != nil || clean.acceptErr != nil {
		t.Fatalf("handshake: %v / %v", clean.dialErr, clean.acceptErr)
	}
	for _, way := range []struct {
		name   string
		toNode bool
		msgs   []message
	}{{"client to node", true, clean.client.written()}, {"node to client", false, clean.node.written()}} {
		for i, m := range way.msgs {
			for j := range m.data {
				flip := at(i, func(m message) []message {
					d := slices.Clone(m.data)
					d[j] ^= 0x01
					return []message{{m.binary, d}}
				})
				toNode, toClient := flip, hook(nil)
				if !way.toNode {
					toNode, toClient = nil, flip
				}
				f.lookups.Store(0)
				r := converse(t, f.client(), f.nodeSide(f.node), toNode, toClient, up, down)
				checkTampered(t, fmt.Sprintf("%s message %d byte %d", way.name, i, j), f, r, way.toNode, i)
			}
		}
	}
}

// checkTampered checks a session whose i-th message of one way the relay
// changed: 0 is C1 or N1, 1 is C2 or N2, then the frames.
func checkTampered(t *testing.T, what string, f *fixture, r *run, toNode bool, i int) {
	t.Helper()
	switch {
	case toNode && i == 0: // C1: the node refuses it, or signs a transcript the client does not have
		if r.dialErr == nil || len(r.clientSent()) != 1 || f.lookups.Load() != 0 || len(r.nodeGot) != 0 {
			t.Fatalf("%s: dial %v, client sent %d, lookups %d", what, r.dialErr, len(r.clientSent()), f.lookups.Load())
		}
	case toNode && i == 1: // C2
		closedWith(t, what, r.node, CloseProtocol)
		if r.acceptErr == nil || r.dialErr == nil || f.lookups.Load() != 0 {
			t.Fatalf("%s: accept %v, dial %v, lookups %d", what, r.acceptErr, r.dialErr, f.lookups.Load())
		}
	case toNode:
		closedWith(t, what, r.node, CloseProtocol)
		if !slices.Equal(r.nodeGot, up[:i-2]) || r.nodeErr == nil {
			t.Fatalf("%s: node got %q (%v)", what, r.nodeGot, r.nodeErr)
		}
	case i == 0: // N1
		closedWith(t, what, r.client, CloseProtocol, CloseAuth)
		if r.dialErr == nil || len(r.clientSent()) != 1 || f.lookups.Load() != 0 {
			t.Fatalf("%s: dial %v, client sent %d", what, r.dialErr, len(r.clientSent()))
		}
	case i == 1: // N2
		closedWith(t, what, r.client, CloseProtocol)
		if r.dialErr == nil || len(r.nodeGot) != 0 {
			t.Fatalf("%s: dial %v, node got %q", what, r.dialErr, r.nodeGot)
		}
	default:
		closedWith(t, what, r.client, CloseProtocol)
		if !slices.Equal(r.clientGot, down[:i-2]) || r.clientErr == nil || !slices.Equal(r.nodeGot, up) {
			t.Fatalf("%s: client got %q (%v)", what, r.clientGot, r.clientErr)
		}
	}
}

// twice is a hook that passes message i on two times.
func twice(i int) hook { return at(i, func(m message) []message { return []message{m, m} }) }

// swapped is a hook that passes message i on after message i+1.
func swapped(i int) hook {
	var held message
	return func(_ *relayStub, j int, m message) []message {
		switch j {
		case i:
			held = m
			return nil
		case i + 1:
			return []message{m, held}
		}
		return []message{m}
	}
}

// Spec: 重放与乱序 — a message the relay passes on twice, two frames it
// swaps, or a frame of another session close the session at the receiver;
// nothing is handed over twice or out of order.
func TestReplayedOrReorderedFrameClosesTheSession(t *testing.T) {
	f := newFixture(t)
	// on the way to the node: C1, C2 and every frame but the last (the
	// node reads no further)
	for i := 0; i < 2+len(up)-1; i++ {
		f.lookups.Store(0)
		r := converse(t, f.client(), f.nodeSide(f.node), twice(i), nil, up, down)
		what := fmt.Sprintf("client message %d twice", i)
		closedWith(t, what, r.node, CloseProtocol)
		switch i {
		case 0: // C1 where C2 belongs
			if r.dialErr == nil || f.lookups.Load() != 0 {
				t.Fatalf("%s: dial %v, lookups %d", what, r.dialErr, f.lookups.Load())
			}
		case 1: // C2 where the first frame belongs
			if r.acceptErr != nil || len(r.nodeGot) != 0 {
				t.Fatalf("%s: accept %v, node got %q", what, r.acceptErr, r.nodeGot)
			}
		default:
			if !slices.Equal(r.nodeGot, up[:i-1]) {
				t.Fatalf("%s: node got %q", what, r.nodeGot)
			}
		}
	}
	for i := 0; i < 2+len(down)-1; i++ {
		r := converse(t, f.client(), f.nodeSide(f.node), nil, twice(i), up, down)
		what := fmt.Sprintf("node message %d twice", i)
		closedWith(t, what, r.client, CloseProtocol)
		switch i {
		case 0: // N1 where N2 belongs
			if r.dialErr == nil {
				t.Fatalf("%s: dial succeeded", what)
			}
		case 1: // N2 where the first frame belongs
			if r.dialErr != nil || len(r.clientGot) != 0 {
				t.Fatalf("%s: dial %v, client got %q", what, r.dialErr, r.clientGot)
			}
		default:
			if !slices.Equal(r.clientGot, down[:i-1]) {
				t.Fatalf("%s: client got %q", what, r.clientGot)
			}
		}
	}
	for k := 0; k+1 < len(up); k++ {
		r := converse(t, f.client(), f.nodeSide(f.node), swapped(2+k), nil, up, down)
		closedWith(t, fmt.Sprintf("client frames %d and %d swapped", k, k+1), r.node, CloseProtocol)
		if !slices.Equal(r.nodeGot, up[:k]) {
			t.Fatalf("frames %d and %d swapped: node got %q", k, k+1, r.nodeGot)
		}
	}
	for k := 0; k+1 < len(down); k++ {
		r := converse(t, f.client(), f.nodeSide(f.node), nil, swapped(2+k), up, down)
		closedWith(t, fmt.Sprintf("node frames %d and %d swapped", k, k+1), r.client, CloseProtocol)
		if !slices.Equal(r.clientGot, down[:k]) {
			t.Fatalf("frames %d and %d swapped: client got %q", k, k+1, r.clientGot)
		}
	}
	earlier := converse(t, f.client(), f.nodeSide(f.node), nil, nil, up, down)
	old := earlier.client.written()[2]
	r := converse(t, f.client(), f.nodeSide(f.node), at(2, func(message) []message { return []message{old} }), nil, up, down)
	closedWith(t, "a frame of an earlier session", r.node, CloseProtocol)
	if len(r.nodeGot) != 0 {
		t.Fatalf("a frame of an earlier session was handed over: %q", r.nodeGot)
	}
}

// Spec: 改投别的 node — a session meant for one node that the relay splices
// to another fails the client's check of N1: the client sends nothing after
// C1, so the other node gets no C2 and runs nothing.
func TestSessionSplicedToAnotherNodeFails(t *testing.T) {
	f := newFixture(t)
	keyAt := 1 + len(f.node.ID())
	pairingClient := Client{Mode: ModePairing, NodeID: f.node.ID(), NodeKey: f.node.Public(), Pairing: func([]byte) (*Pairing, error) {
		t.Error("the client paired with another node")
		return nil, errors.New("no")
	}}
	var paired bool
	pairingOther := Node{Identity: f.other, Name: "other", Mode: ModePairing, Pair: func([]byte, *Pairing) error { paired = true; return nil }}
	for _, tc := range []struct {
		name     string
		client   Client
		node     Node
		toClient hook
	}{
		{"another node answers", f.client(), f.nodeSide(f.other), nil},
		{"another node answers under this node's id and key", f.client(), f.nodeSide(f.other), at(0, func(m message) []message {
			d := slices.Clone(m.data)
			copy(d[1:], f.node.ID())
			copy(d[keyAt:], f.node.Public())
			return []message{{true, d}}
		})},
		{"another node answers a pairing", pairingClient, pairingOther, nil},
	} {
		f.lookups.Store(0)
		r := converse(t, tc.client, tc.node, nil, tc.toClient, up, down)
		if !errors.Is(r.dialErr, ErrNodeKey) {
			t.Fatalf("%s: dial %v", tc.name, r.dialErr)
		}
		closedWith(t, tc.name, r.client, CloseAuth)
		if len(r.clientSent()) != 1 || r.acceptErr == nil || f.lookups.Load() != 0 || paired || len(r.nodeGot) != 0 {
			t.Fatalf("%s: client sent %d, accept %v, lookups %d, paired %v", tc.name, len(r.clientSent()), r.acceptErr, f.lookups.Load(), paired)
		}
	}
}

// Spec: relay 换掉 node 公钥 — an N1 whose key is not the one pinned for the
// node (at pairing: the link's) stops the client before C2, whether the
// relay swaps the key in the node's N1 or answers by itself.
func TestClientStopsWhenTheNodeKeyDiffers(t *testing.T) {
	f := newFixture(t)
	keyAt := 1 + len(f.node.ID())
	eph := freshKey(t)
	pairing := Client{Mode: ModePairing, NodeID: f.node.ID(), NodeKey: f.node.Public(), Pairing: func([]byte) (*Pairing, error) {
		t.Error("the client paired with the relay")
		return nil, errors.New("no")
	}}
	pairingNode := f.nodeSide(f.node)
	pairingNode.Mode = ModePairing
	pairingNode.Pair = func([]byte, *Pairing) error {
		t.Error("the node took a pairing through the relay")
		return nil
	}
	for _, tc := range []struct {
		name             string
		client           Client
		node             Node
		toNode, toClient hook
	}{
		{"the node's N1 with another key", f.client(), f.nodeSide(f.node), nil, at(0, func(m message) []message {
			d := slices.Clone(m.data)
			copy(d[keyAt:], f.stranger.Public())
			return []message{{true, d}}
		})},
		{"the relay answers as itself", f.client(), f.nodeSide(f.node), answerAs(func(c1 []byte) []byte {
			return forgeN1(c1, f.stranger.ID(), f.stranger.Public(), eph, f.stranger)
		}), nil},
		{"the relay answers with the node's id and its own key", f.client(), f.nodeSide(f.node), answerAs(func(c1 []byte) []byte {
			return forgeN1(c1, f.node.ID(), f.stranger.Public(), eph, f.stranger)
		}), nil},
		{"the relay answers with the node's id and key and signs itself", f.client(), f.nodeSide(f.node), answerAs(func(c1 []byte) []byte {
			return forgeN1(c1, f.node.ID(), f.node.Public(), eph, f.stranger)
		}), nil},
		{"the relay answers a pairing as itself", pairing, pairingNode, answerAs(func(c1 []byte) []byte {
			return forgeN1(c1, f.stranger.ID(), f.stranger.Public(), eph, f.stranger)
		}), nil},
		// each pin on its own: the node answers as itself, but the pin of
		// its key, or of its id, is another node's
		{"the pinned key is another node's", Client{Mode: ModeSession, NodeID: f.node.ID(), NodeKey: f.other.Public(), Device: f.device}, f.nodeSide(f.node), nil, nil},
		{"the pinned id is another node's", Client{Mode: ModeSession, NodeID: f.other.ID(), NodeKey: f.node.Public(), Device: f.device}, f.nodeSide(f.node), nil, nil},
		// a pin whose id and key are two nodes' (a link or a saved node
		// gone wrong) and an N1 that names both, signed by that key: only
		// "the id is its key's" refuses it
		{"the pinned id is not the pinned key's", Client{Mode: ModeSession, NodeID: f.node.ID(), NodeKey: f.stranger.Public(), Device: f.device}, f.nodeSide(f.node), answerAs(func(c1 []byte) []byte {
			return forgeN1(c1, f.node.ID(), f.stranger.Public(), eph, f.stranger)
		}), nil},
	} {
		f.lookups.Store(0)
		r := converse(t, tc.client, tc.node, tc.toNode, tc.toClient, up, down)
		if !errors.Is(r.dialErr, ErrNodeKey) {
			t.Fatalf("%s: dial %v", tc.name, r.dialErr)
		}
		closedWith(t, tc.name, r.client, CloseAuth)
		if len(r.clientSent()) != 1 || r.acceptErr == nil || f.lookups.Load() != 0 || len(r.nodeGot) != 0 {
			t.Fatalf("%s: client sent %d, accept %v, lookups %d", tc.name, len(r.clientSent()), r.acceptErr, f.lookups.Load())
		}
	}
}

// Spec: 端到端会话 — the relay dropping the last frames and going away
// cannot be told apart from the connection ending there: what arrived
// before is right, then the connection is closed.
func TestTruncatedSessionEndsAfterWhatArrived(t *testing.T) {
	f := newFixture(t)
	// passes messages 0..keep-1, drops the rest and goes away at the last
	cutAfter := func(keep, last int) hook {
		return func(r *relayStub, i int, m message) []message {
			if i < keep {
				return []message{m}
			}
			if i == last {
				r.cut()
			}
			return nil
		}
	}
	for _, toNode := range []bool{true, false} {
		a, b := cutAfter(3, 2+len(up)-1), hook(nil)
		if !toNode {
			a, b = nil, cutAfter(3, 2+len(down)-1)
		}
		r := converse(t, f.client(), f.nodeSide(f.node), a, b, up, down)
		got, err, want := r.nodeGot, r.nodeErr, up[:1]
		if !toNode {
			got, err, want = r.clientGot, r.clientErr, down[:1]
		}
		var pc *pipeClosed
		if !slices.Equal(got, want) || !errors.As(err, &pc) || pc.code != 1001 {
			t.Fatalf("cut toward the node %v: got %q, then %v", toNode, got, err)
		}
	}
}

// Spec: 端到端会话 — the handshake has 10 seconds (handshakeTimeout); one
// that takes longer is closed with CloseTimeout, at whichever step.
func TestHandshakeTimesOut(t *testing.T) {
	defer func(d time.Duration) { handshakeTimeout = d }(handshakeTimeout)
	handshakeTimeout = 200 * time.Millisecond
	f := newFixture(t)
	ctx := context.Background()
	start := time.Now()
	_, nodeEnd := newPipe()
	if _, err := Accept(ctx, nodeEnd, f.nodeSide(f.node)); !errors.Is(err, ErrTimeout) {
		t.Fatalf("no C1: %v", err)
	}
	closedWith(t, "no C1", nodeEnd, CloseTimeout)
	clientEnd, _ := newPipe()
	if _, err := Dial(ctx, clientEnd, f.client()); !errors.Is(err, ErrTimeout) {
		t.Fatalf("no N1: %v", err)
	}
	closedWith(t, "no N1", clientEnd, CloseTimeout)
	if time.Since(start) > 5*time.Second {
		t.Fatalf("timeouts took %v", time.Since(start))
	}
	// C1 and nothing more
	clientEnd, nodeEnd = newPipe()
	_ = clientEnd.Write(ctx, marshalC1(ModeSession, freshKey(t), make([]byte, 16)))
	if _, err := Accept(ctx, nodeEnd, f.nodeSide(f.node)); !errors.Is(err, ErrTimeout) {
		t.Fatalf("no C2: %v", err)
	}
	closedWith(t, "no C2", nodeEnd, CloseTimeout)
	// N1 and nothing more: the client sends C2 and waits for N2 in vain
	clientEnd, nodeEnd = newPipe()
	eph := freshKey(t)
	go func() {
		_, c1, err := nodeEnd.Read(ctx)
		if err == nil {
			_ = nodeEnd.Write(ctx, forgeN1(c1, f.node.ID(), f.node.Public(), eph, f.node))
		}
	}()
	if _, err := Dial(ctx, clientEnd, f.client()); !errors.Is(err, ErrTimeout) {
		t.Fatalf("no N2: %v", err)
	}
	closedWith(t, "no N2", clientEnd, CloseTimeout)
	if n := len(clientEnd.written()); n != 2 {
		t.Fatalf("the client wrote %d messages", n)
	}
}

// Spec: 端到端会话 — a text message or an extra message in the handshake
// closes it: whatever comes where C2 or N2 belongs is read as that frame.
func TestHandshakeRefusesTextAndExtraMessages(t *testing.T) {
	f := newFixture(t)
	text := func(m message) []message { return []message{{false, m.data}} }
	junk := message{true, bytes.Repeat([]byte{0x5a}, 40)}
	extra := func(m message) []message { return []message{m, junk} }
	for _, tc := range []struct {
		name             string
		toNode, toClient hook
		check            func(r *run) bool
	}{
		{"C1 as text", at(0, text), nil, func(r *run) bool {
			code, _ := r.node.closedHere()
			return code == CloseProtocol && r.dialErr != nil
		}},
		{"N1 as text", nil, at(0, text), func(r *run) bool {
			code, _ := r.client.closedHere()
			return code == CloseProtocol && len(r.clientSent()) == 1
		}},
		{"a message after C1", at(0, extra), nil, func(r *run) bool {
			code, _ := r.node.closedHere()
			return code == CloseProtocol && f.lookups.Load() == 0 && r.dialErr != nil
		}},
		{"a message after N1", nil, at(0, extra), func(r *run) bool {
			code, _ := r.client.closedHere()
			return code == CloseProtocol && r.dialErr != nil
		}},
		{"a message after C2", at(1, extra), nil, func(r *run) bool {
			code, _ := r.node.closedHere()
			return code == CloseProtocol && len(r.nodeGot) == 0
		}},
		{"a message after N2", nil, at(1, extra), func(r *run) bool {
			code, _ := r.client.closedHere()
			return code == CloseProtocol && r.dialErr == nil && len(r.clientGot) == 0
		}},
	} {
		f.lookups.Store(0)
		r := converse(t, f.client(), f.nodeSide(f.node), tc.toNode, tc.toClient, up, down)
		if !tc.check(r) {
			t.Fatalf("%s: dial %v, accept %v, node got %q, client got %q", tc.name, r.dialErr, r.acceptErr, r.nodeGot, r.clientGot)
		}
	}
}

// D3 step 2 — the node takes C1 only for the mode the session was opened
// for (the relay's open.mode): another mode closes it with CloseAuth before
// N1. An unknown mode, version or magic is CloseProtocol, or CloseVersion.
func TestC1MustBeForTheSessionsMode(t *testing.T) {
	f := newFixture(t)
	pairing := f.client()
	pairing.Mode, pairing.Device = ModePairing, nil
	pairing.Pairing = func([]byte) (*Pairing, error) { return nil, errors.New("not reached") }
	pairingNode := f.nodeSide(f.node)
	pairingNode.Mode = ModePairing
	pairingNode.Pair = func([]byte, *Pairing) error {
		t.Error("the node took a pairing")
		return nil
	}
	rewrite := func(at, b int) hook {
		return func(_ *relayStub, i int, m message) []message {
			if i == 0 {
				d := slices.Clone(m.data)
				d[at] = byte(b)
				return []message{{true, d}}
			}
			return []message{m}
		}
	}
	resize := func(n int) hook {
		return func(_ *relayStub, i int, m message) []message {
			if i == 0 {
				d := append(slices.Clone(m.data), 0)
				return []message{{true, d[:n]}}
			}
			return []message{m}
		}
	}
	for _, tc := range []struct {
		name   string
		client Client
		node   Node
		toNode hook
		code   int
	}{
		{"pairing C1 for a session", pairing, f.nodeSide(f.node), nil, CloseAuth},
		{"session C1 for a pairing", f.client(), pairingNode, nil, CloseAuth},
		{"unknown mode", f.client(), f.nodeSide(f.node), rewrite(5, 2), CloseProtocol},
		{"unknown version", f.client(), f.nodeSide(f.node), rewrite(4, 2), CloseVersion},
		{"not TE2E", f.client(), f.nodeSide(f.node), rewrite(0, 'X'), CloseProtocol},
		{"53 bytes", f.client(), f.nodeSide(f.node), resize(53), CloseProtocol},
		{"55 bytes", f.client(), f.nodeSide(f.node), resize(55), CloseProtocol},
	} {
		r := converse(t, tc.client, tc.node, tc.toNode, nil, nil, nil)
		closedWith(t, tc.name, r.node, tc.code)
		if r.dialErr == nil || r.acceptErr == nil || len(r.node.written()) != 0 {
			t.Fatalf("%s: dial %v, accept %v, node wrote %d", tc.name, r.dialErr, r.acceptErr, len(r.node.written()))
		}
	}
}

// D3 step 6 — a C2 whose shape is not its mode's closes the handshake with
// CloseProtocol: nothing of it is looked up or answered.
func TestC2MustHaveTheShapeOfTheMode(t *testing.T) {
	f := newFixture(t)
	dev := f.device.ID()
	sig := base64.StdEncoding.EncodeToString(make([]byte, 64))
	pair := `{"pub":"` + identity.EncodePublic(f.device.Public()) + `","name":"phone","key_storage":"exportable","proof":"00","sig":"` + sig + `"}`
	var paired bool
	pairingNode := Node{Identity: f.node, Mode: ModePairing, Pair: func([]byte, *Pairing) error { paired = true; return nil }}
	for _, tc := range []struct {
		mode Mode
		c2   string
	}{
		{ModeSession, `{"pair":` + pair + `}`},
		{ModeSession, `{"device":"` + dev + `","sig":"` + sig + `","pair":` + pair + `}`},
		{ModeSession, `{"device":"` + dev + `","sig":"` + sig + `","extra":1}`},
		{ModeSession, `{"device":"` + dev + `"}`},
		{ModeSession, `{"device":"` + dev + `","sig":64}`},
		{ModeSession, `{"device":"","sig":"` + sig + `"}`},
		{ModeSession, `["` + dev + `"]`},
		{ModeSession, `null`},
		{ModeSession, `not json`},
		{ModeSession, `{"device":"` + dev + `","sig":"` + sig + `"} {}`},
		{ModeSession, `{"device":"` + dev + `","sig":"` + strings.Repeat("A", maxHello) + `"}`},
		{ModePairing, `{"device":"` + dev + `","sig":"` + sig + `"}`},
		{ModePairing, `{"pair":` + strings.Replace(pair, `"proof":"00",`, ``, 1) + `}`},
		{ModePairing, `{"pair":` + strings.Replace(pair, `"proof":"00"`, `"proof":"00","x":"y"`, 1) + `}`},
		{ModePairing, `{"pair":"` + dev + `"}`},
	} {
		f.lookups.Store(0)
		clientEnd, nodeEnd := newPipe()
		cfg := f.nodeSide(f.node)
		if tc.mode == ModePairing {
			cfg = pairingNode
		}
		done := make(chan error, 1)
		go func() { _, err := Accept(context.Background(), nodeEnd, cfg); done <- err }()
		handClient(t, clientEnd, f, tc.mode, func([]byte) []byte { return []byte(tc.c2) })
		if err := <-done; err == nil {
			t.Fatalf("%s: accepted", tc.c2)
		}
		closedWith(t, tc.c2, nodeEnd, CloseProtocol)
		if len(nodeEnd.written()) != 1 || f.lookups.Load() != 0 || paired {
			t.Fatalf("%s: node wrote %d, lookups %d, paired %v", tc.c2, len(nodeEnd.written()), f.lookups.Load(), paired)
		}
	}
}

// D3 step 7 — the node accepts a session-mode C2 only from a paired device
// whose key signed h2 behind PrefixE2EClient; otherwise it answers N2 with
// an error and closes with CloseAuth.
func TestNodeRefusesAnUnpairedOrForgedDevice(t *testing.T) {
	f := newFixture(t)
	stranger := f.client()
	stranger.Device = f.stranger
	prefixed := func(h2 []byte) []byte { return append([]byte(protocol.PrefixE2EClient), h2...) }
	r := converse(t, stranger, f.nodeSide(f.node), nil, nil, up, down)
	if !errors.Is(r.dialErr, ErrRefused) || !errors.Is(r.acceptErr, ErrRefused) {
		t.Fatalf("unpaired device: dial %v, accept %v", r.dialErr, r.acceptErr)
	}
	closedWith(t, "unpaired device", r.node, CloseAuth)
	if len(r.node.written()) != 2 || len(r.nodeGot) != 0 {
		t.Fatalf("unpaired device: the node wrote %d messages", len(r.node.written()))
	}
	// a device whose roster entry holds another device's key
	misfiled := f.nodeSide(f.node)
	misfiled.Device = func(string) ed25519.PublicKey { return f.stranger.Public() }
	clientEnd, nodeEnd := newPipe()
	done := make(chan error, 1)
	go func() { _, err := Accept(context.Background(), nodeEnd, misfiled); done <- err }()
	handClient(t, clientEnd, f, ModeSession, func(h2 []byte) []byte { return sessionC2(f.device.ID(), f.stranger, prefixed(h2)) })
	if err := <-done; !errors.Is(err, ErrRefused) {
		t.Fatalf("a roster key that is not the device's: accept %v", err)
	}
	for name, c2 := range map[string]func(h2 []byte) []byte{
		"signed by another key":  func(h2 []byte) []byte { return sessionC2(f.device.ID(), f.stranger, prefixed(h2)) },
		"signed over another h2": func([]byte) []byte { return sessionC2(f.device.ID(), f.device, prefixed(make([]byte, 32))) },
		"signed without the prefix": func(h2 []byte) []byte {
			return sessionC2(f.device.ID(), f.device, h2)
		},
		"signed for the node's handshake": func(h2 []byte) []byte {
			return sessionC2(f.device.ID(), f.device, append([]byte(protocol.PrefixE2ENode), h2...))
		},
		"a signature that is not base64": func([]byte) []byte { return []byte(`{"device":"` + f.device.ID() + `","sig":"%%"}`) },
	} {
		clientEnd, nodeEnd := newPipe()
		done := make(chan error, 1)
		go func() { _, err := Accept(context.Background(), nodeEnd, f.nodeSide(f.node)); done <- err }()
		_, recv := handClient(t, clientEnd, f, ModeSession, c2)
		if err := <-done; !errors.Is(err, ErrRefused) {
			t.Fatalf("%s: accept %v", name, err)
		}
		closedWith(t, name, nodeEnd, CloseAuth)
		_, frame, err := clientEnd.Read(context.Background())
		if err != nil {
			t.Fatalf("%s: no N2: %v", name, err)
		}
		plain, _, err := recv.open(frame)
		if err != nil || string(plain) != `{"ok":false,"error":{"code":"unauthorized"}}` {
			t.Fatalf("%s: N2 %q %v", name, plain, err)
		}
	}
}

// A node name that would make N2 longer than a client takes is refused
// before the handshake, not by every client at N2.
func TestNodeNameMustFitInN2(t *testing.T) {
	f := newFixture(t)
	n := f.nodeSide(f.node)
	n.Name = strings.Repeat("<", maxHello/6)
	_, nodeEnd := newPipe()
	if _, err := Accept(context.Background(), nodeEnd, n); err == nil || errors.Is(err, ErrTimeout) {
		t.Fatalf("accept with a name of %d bytes: %v", len(n.Name), err)
	}
	if len(nodeEnd.written()) != 0 {
		t.Fatal("the node answered")
	}
}

// D3 step 7 — the client takes N2 only as the pinned node's answer: one
// that is not a node's answer, or that names another node, closes the
// handshake with CloseProtocol.
func TestClientChecksN2(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	for _, n2 := range []string{
		`{"ok":true,"node":"` + f.other.ID() + `","name":"laptop"}`,
		`{"ok":true,"name":"laptop"}`,
		`{"node":"` + f.node.ID() + `"}`,
		`["ok"]`,
		`{"ok":true,"node":"` + f.node.ID() + `","name":"` + strings.Repeat("n", maxHello) + `"}`,
	} {
		clientEnd, nodeEnd := newPipe()
		eph, _ := newEphemeral(rand.Reader)
		go func() {
			_, c1, err := nodeEnd.Read(ctx)
			if err != nil {
				return
			}
			m, _, _ := parseC1(c1)
			n1 := signN1(f.node, c1, eph.PublicKey().Bytes())
			ss, _ := sharedSecret(eph, m.eph)
			_, n2c, _ := sessionKeys(ss, hashOf(hashOf(c1, n1[:len(n1)-64]), n1[len(n1)-64:]))
			_ = nodeEnd.Write(ctx, n1)
			if _, _, err := nodeEnd.Read(ctx); err == nil {
				_ = nodeEnd.Write(ctx, sealFor(n2c, dirNodeToClient, 0, []byte(n2)))
			}
		}()
		if _, err := Dial(ctx, clientEnd, f.client()); !errors.Is(err, ErrProtocol) {
			t.Fatalf("N2 %.60s: %v", n2, err)
		}
		closedWith(t, n2, clientEnd, CloseProtocol)
	}
}

// D6 — in pairing mode both sides get h2: the client's callback builds C2
// from it, the node's decides on it once the new key's signature over h2
// verified; the session is then the new device's.
func TestPairingModeHandsH2ToBothSides(t *testing.T) {
	f := newFixture(t)
	newDevice, _ := identity.Generate()
	var clientH2, nodeH2 []byte
	var got Pairing
	client := Client{Mode: ModePairing, NodeID: f.node.ID(), NodeKey: f.node.Public(), Pairing: func(h2 []byte) (*Pairing, error) {
		clientH2 = slices.Clone(h2)
		return &Pairing{
			Pub: identity.EncodePublic(newDevice.Public()), Name: "iPhone", KeyStorage: "non-exportable", Proof: "ab",
			Sig: base64.StdEncoding.EncodeToString(newDevice.Sign(append([]byte(protocol.PrefixE2EClient), h2...))),
		}, nil
	}}
	refuse := false
	node := Node{Identity: f.node, Name: "laptop", Mode: ModePairing, Pair: func(h2 []byte, p *Pairing) error {
		nodeH2, got = slices.Clone(h2), *p
		if refuse {
			return errors.New("link used")
		}
		return nil
	}}
	r := converse(t, client, node, nil, nil, nil, nil)
	if r.dialErr != nil || r.acceptErr != nil {
		t.Fatalf("pairing: %v / %v", r.dialErr, r.acceptErr)
	}
	if len(clientH2) != 32 || !bytes.Equal(clientH2, nodeH2) || got.Name != "iPhone" || got.KeyStorage != "non-exportable" || got.Proof != "ab" {
		t.Fatalf("h2 %x / %x, pairing %+v", clientH2, nodeH2, got)
	}
	if r.nodeSession.Device() != newDevice.ID() || r.clientSession.NodeName() != "laptop" {
		t.Fatalf("device %q, node %q", r.nodeSession.Device(), r.clientSession.NodeName())
	}
	refuse = true
	r = converse(t, client, node, nil, nil, nil, nil)
	if !errors.Is(r.dialErr, ErrRefused) || !errors.Is(r.acceptErr, ErrRefused) {
		t.Fatalf("refused pairing: %v / %v", r.dialErr, r.acceptErr)
	}
	closedWith(t, "refused pairing", r.node, CloseAuth)
	refuse, nodeH2 = false, nil
	forged := client
	forged.Pairing = func(h2 []byte) (*Pairing, error) {
		p, err := client.Pairing(h2)
		p.Sig = base64.StdEncoding.EncodeToString(f.stranger.Sign(append([]byte(protocol.PrefixE2EClient), h2...)))
		return p, err
	}
	r = converse(t, forged, node, nil, nil, nil, nil)
	if !errors.Is(r.acceptErr, ErrRefused) || nodeH2 != nil {
		t.Fatalf("pairing signed by another key: accept %v, decided %v", r.acceptErr, nodeH2 != nil)
	}
}

// D3 step 5 — an ephemeral key of low order makes the shared secret all
// zero: the node closes the handshake before N1, the client before C2.
func TestLowOrderEphemeralKeysEndTheHandshake(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	points := loadVectors(t).Negative.LowOrderPoints
	if len(points) < 7 {
		t.Fatalf("only %d low-order points", len(points))
	}
	for _, p := range points {
		point := unhex(t, p)
		clientEnd, nodeEnd := newPipe()
		done := make(chan error, 1)
		go func() { _, err := Accept(ctx, nodeEnd, f.nodeSide(f.node)); done <- err }()
		_ = clientEnd.Write(ctx, marshalC1(ModeSession, point, make([]byte, 16)))
		if err := <-done; err == nil {
			t.Fatalf("node took the client key %s", p)
		}
		closedWith(t, "client key "+p, nodeEnd, CloseProtocol)
		if len(nodeEnd.written()) != 0 {
			t.Fatalf("node answered the client key %s", p)
		}

		clientEnd, nodeEnd = newPipe()
		go func() {
			if _, c1, err := nodeEnd.Read(ctx); err == nil {
				_ = nodeEnd.Write(ctx, forgeN1(c1, f.node.ID(), f.node.Public(), point, f.node))
			}
		}()
		if _, err := Dial(ctx, clientEnd, f.client()); !errors.Is(err, ErrProtocol) {
			t.Fatalf("client took the node key %s: %v", p, err)
		}
		closedWith(t, "node key "+p, clientEnd, CloseProtocol)
		if len(clientEnd.written()) != 1 {
			t.Fatalf("client answered the node key %s", p)
		}
	}
}

// failingConn is a pipe end whose next Write fails once fail is set.
type failingConn struct {
	*pipeEnd
	fail atomic.Bool
}

func (c *failingConn) Write(ctx context.Context, msg []byte) error {
	if c.fail.Swap(false) {
		return errors.New("connection lost")
	}
	return c.pipeEnd.Write(ctx, msg)
}

// A write that fails closes the session with CloseNormal: whether its frame
// went out is not known, so no frame can be numbered after it.
func TestFailedWriteClosesTheSession(t *testing.T) {
	ctx := context.Background()
	c2n, n2c := bytes.Repeat([]byte{1}, 32), bytes.Repeat([]byte{2}, 32)
	ce, ne := newPipe()
	conn := &failingConn{pipeEnd: ce}
	cs, err := newSession(conn, c2n, n2c, true)
	if err != nil {
		t.Fatal(err)
	}
	ns, err := newSession(ne, c2n, n2c, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := cs.Write(ctx, []byte("first")); err != nil {
		t.Fatal(err)
	}
	conn.fail.Store(true)
	if err := cs.Write(ctx, []byte("lost")); err == nil || errors.Is(err, ErrClosed) {
		t.Fatalf("the failed write: %v", err)
	}
	closedWith(t, "a failed write", ce, CloseNormal)
	if err := cs.Write(ctx, []byte("after")); !errors.Is(err, ErrClosed) {
		t.Fatalf("a write after the failed one: %v", err)
	}
	if n := len(ce.written()); n != 1 {
		t.Fatalf("%d frames went out", n)
	}
	if p, err := ns.Read(ctx); err != nil || string(p) != "first" {
		t.Fatalf("the frame before: %q %v", p, err)
	}
	var pc *pipeClosed
	if _, err := ns.Read(ctx); !errors.As(err, &pc) || pc.code != CloseNormal {
		t.Fatalf("the node saw %v", err)
	}
}

// D6 — a pairing whose key is of small order, or not canonically encoded,
// is refused before the node decides on it: under such a key a signature
// verifies without any private key (under the identity, R = B and S = 1
// verify for every message), so its signature proves nothing.
func TestPairingRefusesAWeakKey(t *testing.T) {
	f := newFixture(t)
	forged := append(append([]byte{0x58}, bytes.Repeat([]byte{0x66}, 31)...), 1) // R = B, then S = 1
	forged = append(forged, make([]byte, 31)...)
	for name, pub := range map[string][]byte{
		"the identity":                  append([]byte{1}, make([]byte, 31)...),
		"the identity encoded as p + 1": append(append([]byte{0xee}, bytes.Repeat([]byte{0xff}, 30)...), 0x7f),
	} {
		if !identity.Verify(pub, []byte("whatever message"), forged) {
			t.Fatalf("%s: crypto/ed25519 refuses R = B, S = 1 now; the test no longer tries the node's own check", name)
		}
		decided := false
		client := Client{Mode: ModePairing, NodeID: f.node.ID(), NodeKey: f.node.Public(), Pairing: func([]byte) (*Pairing, error) {
			return &Pairing{Pub: identity.EncodePublic(pub), Name: "phone", KeyStorage: "exportable", Proof: "ab", Sig: base64.StdEncoding.EncodeToString(forged)}, nil
		}}
		node := Node{Identity: f.node, Name: "laptop", Mode: ModePairing, Pair: func([]byte, *Pairing) error { decided = true; return nil }}
		r := converse(t, client, node, nil, nil, nil, nil)
		if !errors.Is(r.acceptErr, ErrRefused) || !errors.Is(r.dialErr, ErrRefused) || decided {
			t.Fatalf("%s: accept %v, dial %v, decided %v", name, r.acceptErr, r.dialErr, decided)
		}
		closedWith(t, name, r.node, CloseAuth)
	}
}
