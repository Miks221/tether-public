package web

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Miks221/tether-public/internal/e2e"
	"github.com/Miks221/tether-public/internal/identity"
	"github.com/Miks221/tether-public/internal/protocol"
)

// e2eVectors is what TestBrowserE2EVectors reads of
// internal/e2e/testdata/vectors.json.
type e2eVectors struct {
	Request struct {
		SigningBytes string `json:"signing_bytes"`
	} `json:"request"`
	Handshake struct {
		NodeID                string `json:"node_id"`
		NodePublicKey         string `json:"node_public_key"`
		NodeEphemeralPublic   string `json:"node_ephemeral_public"`
		DeviceID              string `json:"device_id"`
		ClientEphemeralPublic string `json:"client_ephemeral_public"`
		C1                    string `json:"c1"`
		H1                    string `json:"h1"`
		SharedSecret          string `json:"shared_secret"`
		H2                    string `json:"h2"`
		Keys                  string `json:"keys"`
		Frames                []struct {
			Plaintext string `json:"plaintext"`
			Frame     string `json:"frame"`
		} `json:"frames"`
	} `json:"handshake"`
	Negative struct {
		LowOrderPoints []string `json:"low_order_points"`
		NodeHellos     []struct {
			Name string `json:"name"`
		} `json:"node_hellos"`
		Frames []struct {
			Name string `json:"name"`
		} `json:"frames"`
	} `json:"negative"`
	Pairing struct {
		Proofs []struct {
			Proof string `json:"proof"`
		} `json:"proofs"`
		Links    []pairLinkResult `json:"links"`
		BadLinks []struct {
			Name string `json:"name"`
		} `json:"bad_links"`
	} `json:"pairing"`
	Share struct {
		Proofs []struct {
			Proof string `json:"proof"`
		} `json:"proofs"`
		Links    []shareLinkResult `json:"links"`
		BadLinks []struct {
			Name string `json:"name"`
		} `json:"bad_links"`
	} `json:"share"`
}

// pairLinkResult is what a pairing link carries, as the vectors have it
// and as relay.js reads it.
type pairLinkResult struct {
	NodeID        string `json:"node_id"`
	NodePublicKey string `json:"node_public_key"`
	Secret        string `json:"secret"`
	Expiry        int64  `json:"expiry"`
	Name          string `json:"name"`
	Fingerprint   string `json:"fingerprint"`
}

type shareLinkResult struct {
	NodeID        string `json:"node_id"`
	NodePublicKey string `json:"node_public_key"`
	Share         string `json:"share"`
	Secret        string `json:"secret"`
	Expiry        int64  `json:"expiry"`
	Name          string `json:"name"`
	Fingerprint   string `json:"fingerprint"`
}

// refusal is how e2e.js reported a step that should fail.
type refusal struct {
	Refused     bool   `json:"refused"`
	Error       string `json:"error"`
	Code        int    `json:"code"`
	Name        string `json:"name"`
	NaclAccepts bool   `json:"nacl_accepts"`
}

// sealNumber is what e2e.js's seal did with frame number N.
type sealNumber struct {
	N       string `json:"n"`
	Refused bool   `json:"refused"`
	Error   string `json:"error"`
	Code    int    `json:"code"`
}

// runNodeScript runs testdata/<script> under Node.js with tweetnacl and
// e2e.js, then args; it returns what the script printed.
func runNodeScript(t *testing.T, script string, args ...string) []byte {
	t.Helper()
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed; the JS end-to-end checks run where it is")
	}
	abs := func(parts ...string) string {
		p, err := filepath.Abs(filepath.Join(parts...))
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, nodeBin, append([]string{abs("testdata", script),
		abs("app", "vendor", "tweetnacl-1.0.3", "nacl-fast.min.js"), abs("app", "e2e.js")}, args...)...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("node %s: %v\n%s", script, err, stderr.String())
	}
	return out
}

// e2e.js makes the vectors' bytes from their seeds and refuses the negative
// ones, as internal/e2e does (TestE2EVectors); its seal takes no frame
// number past the last. relay.js makes the pairing proofs and reads the
// pairing links (whole, or their fragment) as internal/identity does, the
// fingerprint included, and refuses the bad ones.
func TestBrowserE2EVectors(t *testing.T) {
	path := filepath.Join("..", "internal", "e2e", "testdata", "vectors.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var v e2eVectors
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	sign, _ := filepath.Abs(filepath.Join("app", "sign.js"))
	relayJS, _ := filepath.Abs(filepath.Join("app", "relay.js"))
	vectorsPath, _ := filepath.Abs(path)
	var got struct {
		Request struct {
			SigningBytes string `json:"signing_bytes"`
			Verifies     bool   `json:"verifies"`
		} `json:"request"`
		Handshake struct {
			ClientEphemeralPublic string `json:"client_ephemeral_public"`
			C1                    string `json:"c1"`
			Node                  struct {
				ID  string `json:"id"`
				Key string `json:"key"`
				Eph string `json:"eph"`
			} `json:"node"`
			H1           string `json:"h1"`
			SharedSecret string `json:"shared_secret"`
			H2           string `json:"h2"`
			Keys         string `json:"keys"`
			NodeID       string `json:"node_id"`
			DeviceID     string `json:"device_id"`
			Frames       []struct {
				Sealed string `json:"sealed"`
				Opened string `json:"opened"`
			} `json:"frames"`
			C2 struct {
				Device   string   `json:"device"`
				Keys     []string `json:"keys"`
				Verifies bool     `json:"verifies"`
			} `json:"c2"`
		} `json:"handshake"`
		Negative struct {
			LowOrder    [][]refusal  `json:"low_order"`
			NodeHellos  []refusal    `json:"node_hellos"`
			Frames      []refusal    `json:"frames"`
			TooBig      []refusal    `json:"too_big"`
			SealNumbers []sealNumber `json:"seal_numbers"`
		} `json:"negative"`
		Pairing struct {
			Proofs []string `json:"proofs"`
			Links  []struct {
				pairLinkResult
				FragmentToo bool   `json:"fragment_too"`
				Error       string `json:"error"`
			} `json:"links"`
			BadLinks []refusal `json:"bad_links"`
		} `json:"pairing"`
		Share struct {
			Proofs []string `json:"proofs"`
			Links  []struct {
				shareLinkResult
				FragmentToo bool   `json:"fragment_too"`
				Error       string `json:"error"`
			} `json:"links"`
			BadLinks []refusal `json:"bad_links"`
		} `json:"share"`
	}
	out := runNodeScript(t, "e2e_vectors.mjs", sign, vectorsPath, relayJS)
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("output %s: %v", out, err)
	}
	if got.Request.SigningBytes != v.Request.SigningBytes || !got.Request.Verifies {
		t.Fatalf("request signing bytes %s", got.Request.SigningBytes)
	}
	h, g := v.Handshake, got.Handshake
	for name, pair := range map[string][2]string{
		"client ephemeral key": {g.ClientEphemeralPublic, h.ClientEphemeralPublic},
		"C1":                   {g.C1, h.C1},
		"N1 node id":           {g.Node.ID, h.NodeID},
		"N1 node key":          {g.Node.Key, h.NodePublicKey},
		"N1 ephemeral key":     {g.Node.Eph, h.NodeEphemeralPublic},
		"h1":                   {g.H1, h.H1},
		"shared secret":        {g.SharedSecret, h.SharedSecret},
		"h2":                   {g.H2, h.H2},
		"keys":                 {g.Keys, h.Keys},
		"node id of its key":   {g.NodeID, h.NodeID},
		"device id of its key": {g.DeviceID, h.DeviceID},
		"C2 device":            {g.C2.Device, h.DeviceID},
	} {
		if pair[0] != pair[1] {
			t.Fatalf("%s: e2e.js %s, vectors %s", name, pair[0], pair[1])
		}
	}
	if len(g.Frames) != len(h.Frames) || len(h.Frames) != 4 {
		t.Fatalf("%d frames", len(g.Frames))
	}
	for i, f := range h.Frames {
		if g.Frames[i].Sealed != f.Frame || g.Frames[i].Opened != f.Plaintext {
			t.Fatalf("frame %d: sealed %s, opened %q", i, g.Frames[i].Sealed, g.Frames[i].Opened)
		}
	}
	if !g.C2.Verifies || !slices.Equal(g.C2.Keys, []string{"device", "sig"}) {
		t.Fatalf("the C2 e2e.js makes: %+v", g.C2)
	}

	n := got.Negative
	if len(n.LowOrder) != len(v.Negative.LowOrderPoints) || len(n.NodeHellos) != len(v.Negative.NodeHellos) || len(n.Frames) != len(v.Negative.Frames) || len(n.TooBig) != 2 || len(n.SealNumbers) != 5 {
		t.Fatalf("negative results %+v", n)
	}
	for i, sides := range n.LowOrder {
		for _, r := range sides {
			if !r.Refused || r.Error != "E2EError" || r.Code != e2e.CloseProtocol {
				t.Fatalf("low-order point %s: %+v", v.Negative.LowOrderPoints[i], r)
			}
		}
	}
	for i, r := range n.NodeHellos {
		name := v.Negative.NodeHellos[i].Name
		class, code := "NodeKeyError", e2e.CloseAuth // as TestE2EVectors has them
		if name == "low-order ephemeral key" || name == "one byte short" {
			class, code = "E2EError", e2e.CloseProtocol
		}
		if !r.Refused || r.Error != class || r.Code != code {
			t.Fatalf("N1 %q: %+v", name, r)
		}
		if name == "signature with S + L" && !r.NaclAccepts {
			t.Fatal("tweetnacl alone refuses S + L: the vector does not try the S < L check")
		}
	}
	for i, r := range n.Frames {
		if !r.Refused || r.Error != "E2EError" || r.Code != e2e.CloseProtocol {
			t.Fatalf("frame %q: %+v", v.Negative.Frames[i].Name, r)
		}
	}
	for _, r := range n.TooBig {
		if !r.Refused || r.Error != "E2EError" || r.Code != e2e.CloseTooBig {
			t.Fatalf("frame over the limit: %+v", r)
		}
	}
	for _, r := range n.SealNumbers {
		switch r.N {
		case "4294967295":
			if r.Refused {
				t.Fatalf("seal refuses the last frame number: %+v", r)
			}
		case "4294967296", "4294967297":
			if !r.Refused || r.Error != "E2EError" || r.Code != e2e.CloseNormal {
				t.Fatalf("seal at frame %s: %+v", r.N, r)
			}
		default:
			if !r.Refused || r.Error != "RangeError" {
				t.Fatalf("seal at frame %s: %+v", r.N, r)
			}
		}
	}

	p, gp := v.Pairing, got.Pairing
	if len(p.Proofs) < 2 || len(p.Links) < 2 || len(p.BadLinks) < 10 {
		t.Fatalf("the vectors hold %d proofs, %d links and %d bad links", len(p.Proofs), len(p.Links), len(p.BadLinks))
	}
	if len(gp.Proofs) != len(p.Proofs) || len(gp.Links) != len(p.Links) || len(gp.BadLinks) != len(p.BadLinks) {
		t.Fatalf("relay.js pairing results %+v", gp)
	}
	for i, want := range p.Proofs {
		if gp.Proofs[i] != want.Proof {
			t.Fatalf("pairing proof %d: relay.js %s, vectors %s", i, gp.Proofs[i], want.Proof)
		}
	}
	for i, want := range p.Links {
		if g := gp.Links[i]; g.Error != "" || g.pairLinkResult != want || !g.FragmentToo {
			t.Fatalf("pairing link %d: relay.js %+v, vectors %+v", i, g, want)
		}
	}
	for i, r := range gp.BadLinks {
		if !r.Refused || r.Error != "Error" {
			t.Fatalf("bad link %q: %+v", p.BadLinks[i].Name, r)
		}
	}

	sh, gsh := v.Share, got.Share
	if len(sh.Proofs) < 2 || len(sh.Links) < 2 || len(sh.BadLinks) < 8 {
		t.Fatalf("the vectors hold %d share proofs, %d links and %d bad links", len(sh.Proofs), len(sh.Links), len(sh.BadLinks))
	}
	if len(gsh.Proofs) != len(sh.Proofs) || len(gsh.Links) != len(sh.Links) || len(gsh.BadLinks) != len(sh.BadLinks) {
		t.Fatalf("share.js results %+v", gsh)
	}
	for i, want := range sh.Proofs {
		if gsh.Proofs[i] != want.Proof {
			t.Fatalf("share proof %d: share.js %s, vectors %s", i, gsh.Proofs[i], want.Proof)
		}
	}
	for i, want := range sh.Links {
		if g := gsh.Links[i]; g.Error != "" || g.shareLinkResult != want || !g.FragmentToo {
			t.Fatalf("share link %d: share.js %+v, vectors %+v", i, g, want)
		}
	}
	for i, r := range gsh.BadLinks {
		if !r.Refused || r.Error != "Error" {
			t.Fatalf("bad share link %q: %+v", sh.BadLinks[i].Name, r)
		}
	}
}

// wsConn is a WebSocket as an e2e.Conn.
type wsConn struct{ c *websocket.Conn }

func (w wsConn) Read(ctx context.Context) (bool, []byte, error) {
	typ, msg, err := w.c.Read(ctx)
	return typ == websocket.MessageBinary, msg, err
}

func (w wsConn) Write(ctx context.Context, msg []byte) error {
	return w.c.Write(ctx, websocket.MessageBinary, msg)
}

func (w wsConn) Close(code int, reason string) error {
	return w.c.Close(websocket.StatusCode(code), reason)
}

// clientRun is one connection of testdata/e2e_client.mjs.
type clientRun struct {
	URL         string       `json:"url"`
	NodeID      string       `json:"node_id"`
	NodeKey     string       `json:"node_key"`
	Mode        string       `json:"mode,omitempty"`          // "pairing"; session mode otherwise
	PairSecret  string       `json:"pair_secret,omitempty"`   // hex, for the pairing's proof
	TimeoutMS   int          `json:"timeout_ms,omitempty"`    // the handshake's; 10 s otherwise
	SignDelayMS int          `json:"sign_delay_ms,omitempty"` // before each signature of the device
	FailWrite   int          `json:"fail_write,omitempty"`    // the write, counted from 1 with C1, that fails
	EarlySend   string       `json:"early_send,omitempty"`    // a text sent from connect's early callback: after C2, before N2
	SettleMS    int          `json:"settle_ms,omitempty"`     // how long to wait before counting the writes
	Steps       []clientStep `json:"steps,omitempty"`
}

// clientStep is one thing e2e.js does with the session: send a text, send
// SendBytes bytes of pattern, receive a frame, or wait SleepMS (a wait has
// no result).
type clientStep struct {
	Send      string `json:"send,omitempty"`
	SendBytes int    `json:"send_bytes,omitempty"`
	Receive   bool   `json:"receive,omitempty"`
	SleepMS   int    `json:"sleep_ms,omitempty"`
}

// clientResult is what came of a clientRun: the handshake's outcome, then
// each step's.
type clientResult struct {
	Connected bool         `json:"connected"`
	NodeName  string       `json:"node_name"`
	Error     string       `json:"error"`
	Code      int          `json:"code"`
	Steps     []stepResult `json:"steps"`
	Writes    int          `json:"writes"`
	// what the pairing callback made of h2; nil when it was not called
	Pairing *struct {
		H2    string `json:"h2"`
		Proof string `json:"proof"`
	} `json:"pairing"`
	// what came of early_send; nil when the early callback was not called
	Early *struct {
		Sent  bool   `json:"sent"`
		Error string `json:"error"`
		Code  int    `json:"code"`
	} `json:"early"`
}

// stepResult is what came of a clientStep: a received frame's length and
// hex SHA-256, or the error.
type stepResult struct {
	OK     bool   `json:"ok"`
	Len    int    `json:"len"`
	SHA256 string `json:"sha256"`
	Error  string `json:"error"`
	Code   int    `json:"code"`
}

// runClient connects e2e.js to each run's node, in order, as the device
// of seed.
func runClient(t *testing.T, seed []byte, runs []clientRun) []clientResult {
	t.Helper()
	spec, _ := json.Marshal(map[string]any{"device_seed": hex.EncodeToString(seed), "runs": runs})
	path := filepath.Join(t.TempDir(), "spec.json")
	if err := os.WriteFile(path, spec, 0o600); err != nil {
		t.Fatal(err)
	}
	out := runNodeScript(t, "e2e_client.mjs", path)
	var results []clientResult
	if err := json.Unmarshal(out, &results); err != nil || len(results) != len(runs) {
		t.Fatalf("output %.2000s: %v", out, err)
	}
	return results
}

func newIdentity(t *testing.T) *identity.Identity {
	t.Helper()
	id, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func newSeed(t *testing.T) []byte {
	t.Helper()
	seed := make([]byte, 32)
	if _, err := rand.Read(seed); err != nil {
		t.Fatal(err)
	}
	return seed
}

func wsURL(srv *httptest.Server, path string) string {
	return "ws" + strings.TrimPrefix(srv.URL, "http") + path
}

// pattern is n bytes whose i-th is i mod 251, as e2e_client.mjs sends.
func pattern(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i % 251)
	}
	return b
}

// sum is the hex SHA-256 of b.
func sum(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// e2e.js completes the handshake with a Go node over a real WebSocket, and
// the two exchange frames both ways: small, long, and of exactly their
// direction's limit, with the node's connection reading up to
// e2e.MaxClientMessage (D1); one byte over the limit is refused before it is
// sent, and the session goes on.
func TestBrowserE2EHandshakesWithAGoNode(t *testing.T) {
	node := newIdentity(t)
	seed := newSeed(t)
	devicePub := ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey)
	long := strings.Repeat("长消息 ", 50000)
	up := []string{`{"kind":"hello","versions":[2]}`, long}
	down := [][]byte{[]byte(`{"kind":"hello","versions":[2],"node":"` + node.ID() + `"}`), []byte(long + "!"), pattern(e2e.MaxNodeFrame)}
	type served struct {
		device string
		got    [][]byte
		err    error
	}
	done := make(chan served, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			done <- served{err: err}
			return
		}
		ws.SetReadLimit(e2e.MaxClientMessage)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		s, err := e2e.Accept(ctx, wsConn{ws}, e2e.Node{Identity: node, Name: "laptop", Mode: e2e.ModeSession, Device: func(id string) ed25519.PublicKey {
			if id == identity.DeviceID(devicePub) {
				return devicePub
			}
			return nil
		}})
		if err != nil {
			done <- served{err: err}
			return
		}
		var got [][]byte
		for range len(up) + 1 {
			p, err := s.Read(ctx)
			if err != nil {
				done <- served{got: got, err: err}
				return
			}
			got = append(got, p)
		}
		for _, m := range down {
			if err := s.Write(ctx, m); err != nil {
				done <- served{got: got, err: err}
				return
			}
		}
		_, _ = s.Read(ctx) // until the client closes
		done <- served{device: s.Device(), got: got}
	}))
	defer srv.Close()
	steps := []clientStep{{SendBytes: e2e.MaxClientFrame + 1}, {Send: up[0]}, {Send: up[1]}, {SendBytes: e2e.MaxClientFrame}}
	for range down {
		steps = append(steps, clientStep{Receive: true})
	}
	res := runClient(t, seed, []clientRun{{URL: wsURL(srv, "/"), NodeID: node.ID(), NodeKey: hex.EncodeToString(node.Public()), Steps: steps}})[0]
	s := <-done
	want := [][]byte{[]byte(up[0]), []byte(up[1]), pattern(e2e.MaxClientFrame)}
	if s.err != nil || s.device != identity.DeviceID(devicePub) || !slices.EqualFunc(s.got, want, bytes.Equal) {
		t.Fatalf("node side: device %q, %d frames, %v", s.device, len(s.got), s.err)
	}
	if !res.Connected || res.NodeName != "laptop" || res.Writes != 2+len(want) || len(res.Steps) != len(steps) {
		t.Fatalf("client side: connected %v, node %q, %d writes, %d steps, %s %d", res.Connected, res.NodeName, res.Writes, len(res.Steps), res.Error, res.Code)
	}
	if r := res.Steps[0]; r.OK || r.Error != "E2EError" || r.Code != e2e.CloseTooBig {
		t.Fatalf("a frame over the limit: %+v", r)
	}
	for i, r := range res.Steps[1:4] {
		if !r.OK {
			t.Fatalf("frame %d to the node: %+v", i, r)
		}
	}
	for i, m := range down {
		if r := res.Steps[4+i]; !r.OK || r.Len != len(m) || r.SHA256 != sum(m) {
			t.Fatalf("frame %d to the client: %+v", i, r)
		}
	}
}

// D1 — over a real WebSocket whose ends read up to the limits internal/e2e
// exports, a frame of exactly its direction's plaintext limit gets through
// both ways: the node's end reads up to e2e.MaxClientMessage, the client's
// end (a CLI through the relay) up to e2e.MaxNodeMessage.
func TestE2EReadLimitsTakeFramesAtTheLimit(t *testing.T) {
	node, device := newIdentity(t), newIdentity(t)
	up, down := pattern(e2e.MaxClientFrame), pattern(e2e.MaxNodeFrame)
	served := make(chan error, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			served <- err
			return
		}
		defer ws.CloseNow()
		ws.SetReadLimit(e2e.MaxClientMessage)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		s, err := e2e.Accept(ctx, wsConn{ws}, e2e.Node{Identity: node, Name: "laptop", Mode: e2e.ModeSession, Device: func(id string) ed25519.PublicKey {
			if id == device.ID() {
				return device.Public()
			}
			return nil
		}})
		if err != nil {
			served <- err
			return
		}
		p, err := s.Read(ctx)
		switch {
		case err != nil:
		case !bytes.Equal(p, up):
			err = errors.New("the client's frame arrived changed")
		default:
			err = s.Write(ctx, down)
		}
		served <- err
		_, _ = s.Read(ctx) // until the client closes
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, wsURL(srv, "/"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	ws.SetReadLimit(e2e.MaxNodeMessage)
	s, err := e2e.Dial(ctx, wsConn{ws}, e2e.Client{Mode: e2e.ModeSession, NodeID: node.ID(), NodeKey: node.Public(), Device: device})
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}
	if err := s.Write(ctx, up); err != nil {
		t.Fatalf("the client's frame: %v", err)
	}
	p, readErr := s.Read(ctx)
	if err := <-served; err != nil {
		t.Fatalf("node side: %v (client side: %v)", err, readErr)
	}
	if readErr != nil || !bytes.Equal(p, down) {
		t.Fatalf("the node's frame: %d bytes, %v", len(p), readErr)
	}
	s.Close(e2e.CloseNormal, "done")
}

// unsignedN1 is an N1 for c1 up to its signature, naming id and key and
// carrying eph, and its h1.
func unsignedN1(c1 []byte, id string, key ed25519.PublicKey, eph []byte) (unsigned, h1 []byte) {
	unsigned = append([]byte{byte(len(id))}, id...)
	unsigned = append(unsigned, key...)
	unsigned = append(unsigned, eph...)
	s := sha256.Sum256(append(slices.Clone(c1), unsigned...))
	return unsigned, s[:]
}

// signedN1 is an N1 for c1 that names id and key, carries eph and is signed
// by signer; sig, when set, changes the signature.
func signedN1(c1 []byte, id string, key ed25519.PublicKey, eph []byte, signer *identity.Identity, sig func([]byte) []byte) []byte {
	unsigned, h1 := unsignedN1(c1, id, key, eph)
	s := signer.Sign(append([]byte(protocol.PrefixE2ENode), h1...))
	if sig != nil {
		s = sig(s)
	}
	return append(unsigned, s...)
}

// plusL is a signature (R, S) as (R, S + L): tweetnacl alone takes it.
func plusL(sig []byte) []byte {
	l, _ := new(big.Int).SetString("7237005577332262213973186563042994240857116359379907606001950938285454250989", 10)
	s := slices.Clone(sig[32:])
	slices.Reverse(s)
	total := new(big.Int).Add(new(big.Int).SetBytes(s), l).FillBytes(make([]byte, 32))
	slices.Reverse(total)
	return append(slices.Clone(sig[:32]), total...)
}

// answered is what a cheating node saw of a client after its N1: the
// messages that followed and the code the client closed with.
type answered struct {
	more int
	code websocket.StatusCode
}

// cheatingNodes serves, at /<name>, a node that answers C1 with the N1
// variants[name] makes of it and reports what the client did next.
func cheatingNodes(t *testing.T, variants map[string]func(c1 []byte) []byte) (*httptest.Server, map[string]chan answered) {
	t.Helper()
	seen := map[string]chan answered{}
	for name := range variants {
		seen[name] = make(chan answered, 1)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/")
		n1, ok := variants[name]
		if !ok {
			http.NotFound(w, r)
			return
		}
		ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer ws.CloseNow()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_, c1, err := ws.Read(ctx)
		if err != nil || ws.Write(ctx, websocket.MessageBinary, n1(c1)) != nil {
			seen[name] <- answered{more: -1}
			return
		}
		a := answered{}
		for {
			if _, _, err := ws.Read(ctx); err != nil {
				a.code = websocket.CloseStatus(err)
				break
			}
			a.more++
		}
		seen[name] <- a
	}))
	return srv, seen
}

// stopCase is a cheating node's answer to C1 and the node the client has
// pinned.
type stopCase struct {
	n1   func(c1 []byte) []byte
	mode string             // "pairing"; session mode otherwise
	pin  *identity.Identity // the pinned node id and key; nil: pinID and pinKey
	// pins whose id and key are different nodes'
	pinID  string
	pinKey ed25519.PublicKey
}

// checkStops runs e2e.js against each case's cheating node and checks it
// stopped after C1 with an error of class and close code, without making a
// pairing.
func checkStops(t *testing.T, cases map[string]stopCase, class string, code int) {
	t.Helper()
	variants := map[string]func([]byte) []byte{}
	for name, c := range cases {
		variants[name] = c.n1
	}
	srv, seen := cheatingNodes(t, variants)
	defer srv.Close()
	var names []string
	var runs []clientRun
	for name, c := range cases {
		id, key := c.pinID, c.pinKey
		if c.pin != nil {
			id, key = c.pin.ID(), c.pin.Public()
		}
		names = append(names, name)
		runs = append(runs, clientRun{URL: wsURL(srv, "/"+name), NodeID: id, NodeKey: hex.EncodeToString(key), Mode: c.mode,
			PairSecret: hex.EncodeToString(newSeed(t)[:16]), Steps: []clientStep{{Send: "never"}}})
	}
	for i, res := range runClient(t, newSeed(t), runs) {
		a := <-seen[names[i]]
		if res.Connected || res.Error != class || res.Code != code || res.Writes != 1 || res.Pairing != nil {
			t.Fatalf("%s: e2e.js %+v", names[i], res)
		}
		if a.more != 0 || int(a.code) != code {
			t.Fatalf("%s: the node saw %d more messages, then close %d", names[i], a.more, a.code)
		}
	}
}

// Spec: relay 换掉 node 公钥 / 公钥不符 — e2e.js stops before C2 when N1 is
// not the pinned node's: another node, the node's id with another key, the
// node's N1 with its key replaced, the node's id and key with a signature
// by another key or without the prefix, a signature with S + L, the node
// itself under a pin whose key, or id, is another node's, or under a pin
// whose id is not its key's; at pairing too, against the link's key.
func TestBrowserE2EStopsOnKeyMismatch(t *testing.T) {
	node, other := newIdentity(t), newIdentity(t)
	eph := x25519Public(t)
	keyAt := 1 + len(node.ID())
	honest := func(c1 []byte) []byte { return signedN1(c1, node.ID(), node.Public(), eph, node, nil) }
	otherKey := func(c1 []byte) []byte { return signedN1(c1, node.ID(), other.Public(), eph, other, nil) }
	checkStops(t, map[string]stopCase{
		"another-node":        {n1: func(c1 []byte) []byte { return signedN1(c1, other.ID(), other.Public(), eph, other, nil) }, pin: node},
		"pinned-id-other-key": {n1: otherKey, pin: node},
		"key-replaced": {n1: func(c1 []byte) []byte {
			n1 := honest(c1)
			copy(n1[keyAt:], other.Public())
			return n1
		}, pin: node},
		"signed-by-another-key": {n1: func(c1 []byte) []byte { return signedN1(c1, node.ID(), node.Public(), eph, other, nil) }, pin: node},
		"signed-without-the-prefix": {n1: func(c1 []byte) []byte {
			unsigned, h1 := unsignedN1(c1, node.ID(), node.Public(), eph)
			return append(unsigned, node.Sign(h1)...)
		}, pin: node},
		"s-plus-l":               {n1: func(c1 []byte) []byte { return signedN1(c1, node.ID(), node.Public(), eph, node, plusL) }, pin: node},
		"pinned-key-is-other":    {n1: honest, pinID: node.ID(), pinKey: other.Public()},
		"pinned-id-is-other":     {n1: honest, pinID: other.ID(), pinKey: node.Public()},
		"pinned-id-not-its-keys": {n1: otherKey, pinID: node.ID(), pinKey: other.Public()},
		"pairing-key-replaced":   {n1: otherKey, pin: node, mode: "pairing"},
	}, "NodeKeyError", e2e.CloseAuth)
}

// D3 step 5 — e2e.js stops before C2 when the node's ephemeral key is of
// low order, however well N1 is signed: the shared secret is all zero.
func TestBrowserE2EStopsOnALowOrderNodeKey(t *testing.T) {
	node := newIdentity(t)
	highBitZero := make([]byte, 32)
	highBitZero[31] = 0x80
	order8, _ := hex.DecodeString("e0eb7a7c3b41b8ae1656e3faf19fc46ada098deb9c32b1fd866205165f49b800")
	cases := map[string]stopCase{}
	for name, point := range map[string][]byte{"zero": make([]byte, 32), "zero-high-bit": highBitZero, "order-8": order8} {
		cases[name] = stopCase{n1: func(c1 []byte) []byte { return signedN1(c1, node.ID(), node.Public(), point, node, nil) }, pin: node}
	}
	checkStops(t, cases, "E2EError", e2e.CloseProtocol)
}

func x25519Public(t *testing.T) []byte {
	t.Helper()
	k, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return k.PublicKey().Bytes()
}

// sealFrame is p as frame n of direction dir under key, as D3 writes it.
func sealFrame(key []byte, dir byte, n uint64, p []byte) []byte {
	block, err := aes.NewCipher(key)
	if err != nil {
		panic(err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		panic(err)
	}
	nonce := make([]byte, 12)
	binary.BigEndian.PutUint64(nonce[4:], n)
	return gcm.Seal(nil, nonce, p, append([]byte("tether-e2e-v1"), dir))
}

// nodeScript is how a node played by hand goes on after an honest N1: once
// C2 is in, it answers, after wait, with n2 as the plaintext of N2 (with
// none it says nothing more), then sends what after makes with the next
// frames' seal; with close, it then closes the connection with that code.
type nodeScript struct {
	n2    string
	wait  time.Duration
	after func(seal func(p []byte) []byte) (isBinary bool, msg []byte)
	close websocket.StatusCode
}

// heard is what a node played by hand heard from the client after its N1:
// how many messages, and the code the client closed with.
type heard struct {
	messages int
	code     websocket.StatusCode
}

// handNodes serves, at /<name>, node played by hand: it answers C1 with an
// honest N1 and goes on as scripts[name] says.
func handNodes(t *testing.T, node *identity.Identity, scripts map[string]nodeScript) (*httptest.Server, map[string]chan heard) {
	t.Helper()
	seen := map[string]chan heard{}
	for name := range scripts {
		seen[name] = make(chan heard, 1)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/")
		script, ok := scripts[name]
		if !ok {
			http.NotFound(w, r)
			return
		}
		ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer ws.CloseNow()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		h := heard{messages: -1}
		defer func() { seen[name] <- h }()
		_, c1, err := ws.Read(ctx)
		if err != nil || len(c1) != 54 {
			return
		}
		eph, err := ecdh.X25519().GenerateKey(rand.Reader)
		if err != nil {
			return
		}
		peer, err := ecdh.X25519().NewPublicKey(c1[6:38])
		if err != nil {
			return
		}
		ss, err := eph.ECDH(peer)
		if err != nil {
			return
		}
		n1 := signedN1(c1, node.ID(), node.Public(), eph.PublicKey().Bytes(), node, nil)
		_, h1 := unsignedN1(c1, node.ID(), node.Public(), eph.PublicKey().Bytes())
		h2 := sha256.Sum256(append(h1, n1[len(n1)-64:]...))
		keys, err := hkdf.Key(sha256.New, ss, h2[:], "tether-e2e-v1 keys", 64)
		if err != nil || ws.Write(ctx, websocket.MessageBinary, n1) != nil {
			return
		}
		var next uint64
		seal := func(p []byte) []byte {
			f := sealFrame(keys[32:], 0x02, next, p)
			next++
			return f
		}
		h.messages = 0
		for {
			if _, _, err := ws.Read(ctx); err != nil {
				h.code = websocket.CloseStatus(err)
				return
			}
			h.messages++
			if h.messages != 1 || script.n2 == "" {
				continue
			}
			time.Sleep(script.wait)
			_ = ws.Write(ctx, websocket.MessageBinary, seal([]byte(script.n2)))
			if script.after != nil {
				typ := websocket.MessageText
				isBinary, msg := script.after(seal)
				if isBinary {
					typ = websocket.MessageBinary
				}
				_ = ws.Write(ctx, typ, msg)
			}
			if script.close != 0 {
				_ = ws.Close(script.close, "test: the node went away")
				return
			}
		}
	}))
	return srv, seen
}

// D3 steps 7 and 8 — past an N1 that checks out, e2e.js closes with the
// code internal/e2e uses when N2 refuses the device or names another node,
// when no N2 comes in time, when the device's signature takes longer than
// the handshake may (C2 then never goes out), when a frame is changed or
// comes as a text message, and when a write fails; after that the session
// sends nothing more. When the node ends the connection, the session ends
// with it: sends and receives fail with ClosedError and its code.
func TestBrowserE2EClosesOnFailures(t *testing.T) {
	node, other := newIdentity(t), newIdentity(t)
	welcome := `{"ok":true,"node":"` + node.ID() + `","name":"laptop"}`
	event := []byte(`{"kind":"event","event":"queue.changed"}`)
	readThenSend := []clientStep{{Receive: true}, {Send: "after"}}
	closed := stepResult{Error: "E2EError", Code: e2e.CloseNormal} // a step on a closed session
	gone := stepResult{Error: "ClosedError", Code: 4404}           // a step after the node closed with 4404
	cases := map[string]struct {
		script nodeScript
		run    clientRun
		class  string // the handshake's error; "" when it went through
		code   int
		steps  []stepResult
		writes int
		heard  int // messages the node heard after N1
		closed int // the code the client closed with
	}{
		"refused": {script: nodeScript{n2: `{"ok":false,"error":{"code":"unauthorized"}}`},
			class: "RefusedError", code: e2e.CloseAuth, writes: 2, heard: 1, closed: e2e.CloseAuth},
		"another-node": {script: nodeScript{n2: `{"ok":true,"node":"` + other.ID() + `","name":"laptop"}`},
			class: "E2EError", code: e2e.CloseProtocol, writes: 2, heard: 1, closed: e2e.CloseProtocol},
		"no-n2": {run: clientRun{TimeoutMS: 1000},
			class: "E2EError", code: e2e.CloseTimeout, writes: 2, heard: 1, closed: e2e.CloseTimeout},
		"slow-signature": {script: nodeScript{n2: welcome}, run: clientRun{TimeoutMS: 1000, SignDelayMS: 2500, SettleMS: 2000},
			class: "E2EError", code: e2e.CloseTimeout, writes: 1, heard: 0, closed: e2e.CloseTimeout},
		"changed-frame": {script: nodeScript{n2: welcome, after: func(seal func([]byte) []byte) (bool, []byte) {
			f := seal(event)
			f[len(f)/2] ^= 0x01
			return true, f
		}}, run: clientRun{Steps: readThenSend},
			steps: []stepResult{{Error: "E2EError", Code: e2e.CloseProtocol}, closed}, writes: 2, heard: 1, closed: e2e.CloseProtocol},
		// as base64: a text message that is not UTF-8 ends the connection
		// before it reaches e2e.js
		"text-frame": {script: nodeScript{n2: welcome, after: func(seal func([]byte) []byte) (bool, []byte) {
			return false, []byte(base64.StdEncoding.EncodeToString(seal(event)))
		}},
			run:   clientRun{Steps: readThenSend},
			steps: []stepResult{{Error: "E2EError", Code: e2e.CloseProtocol}, closed}, writes: 2, heard: 1, closed: e2e.CloseProtocol},
		"failed-write": {script: nodeScript{n2: welcome}, run: clientRun{FailWrite: 3, Steps: []clientStep{{Send: "lost"}, {Send: "after"}}},
			steps: []stepResult{{Error: "Error"}, closed}, writes: 3, heard: 1, closed: e2e.CloseNormal},
		// the connection ends under a session: a send fails with the end's
		// code and reason instead of going nowhere, and so does every step
		// after, whichever comes first
		"gone-then-send": {script: nodeScript{n2: welcome, close: 4404}, run: clientRun{Steps: []clientStep{{SleepMS: 500}, {Send: "lost"}, {Receive: true}, {Send: "after"}}},
			steps: []stepResult{gone, gone, gone}, writes: 3, heard: 1},
		"gone-while-receiving": {script: nodeScript{n2: welcome, close: 4404}, run: clientRun{Steps: []clientStep{{Receive: true}, {Send: "after"}, {Receive: true}}},
			steps: []stepResult{gone, gone, gone}, writes: 2, heard: 1},
	}
	scripts := map[string]nodeScript{}
	for name, c := range cases {
		scripts[name] = c.script
	}
	srv, seen := handNodes(t, node, scripts)
	defer srv.Close()
	var names []string
	var runs []clientRun
	for name, c := range cases {
		run := c.run
		run.URL, run.NodeID, run.NodeKey = wsURL(srv, "/"+name), node.ID(), hex.EncodeToString(node.Public())
		names = append(names, name)
		runs = append(runs, run)
	}
	for i, res := range runClient(t, newSeed(t), runs) {
		c, h := cases[names[i]], <-seen[names[i]]
		if res.Connected != (c.class == "") || res.Error != c.class || res.Code != c.code || res.Writes != c.writes || len(res.Steps) != len(c.steps) {
			t.Fatalf("%s: e2e.js %+v", names[i], res)
		}
		for j, want := range c.steps {
			if got := res.Steps[j]; got.OK || got.Error != want.Error || got.Code != want.Code {
				t.Fatalf("%s: step %d %+v, want %+v", names[i], j, got, want)
			}
		}
		if h.messages != c.heard || int(h.code) != c.closed {
			t.Fatalf("%s: the node heard %d messages, then close %d", names[i], h.messages, h.code)
		}
	}
}

// connect's early callback (the page's hello goes out with C2): a frame
// sent from it is frame 1, which a Go node reads first after the
// handshake, before what the session sends later; it is never sent before
// C2 (early comes after checkN1 and the C2 write); and when N2 then
// refuses the device or never comes, the handshake fails as without early,
// the node has heard C2 and that one frame only, and the connection closes
// with the failure's code.
func TestBrowserE2ESendsAfterC2BeforeN2(t *testing.T) {
	node := newIdentity(t)
	seed := newSeed(t)
	devicePub := ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey)
	type served struct {
		got []string
		err error
	}
	done := make(chan served, 1)
	accepting := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			done <- served{err: err}
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		s, err := e2e.Accept(ctx, wsConn{ws}, e2e.Node{Identity: node, Name: "laptop", Mode: e2e.ModeSession, Device: func(id string) ed25519.PublicKey {
			if id == identity.DeviceID(devicePub) {
				return devicePub
			}
			return nil
		}})
		if err != nil {
			done <- served{err: err}
			return
		}
		var got []string
		for range 2 {
			p, err := s.Read(ctx)
			if err != nil {
				done <- served{got: got, err: err}
				return
			}
			got = append(got, string(p))
		}
		_, _ = s.Read(ctx) // until the client closes
		done <- served{got: got}
	}))
	defer accepting.Close()
	res := runClient(t, seed, []clientRun{{URL: wsURL(accepting, "/"), NodeID: node.ID(), NodeKey: hex.EncodeToString(node.Public()), EarlySend: "early hello", Steps: []clientStep{{Send: "after"}}}})[0]
	s := <-done
	if s.err != nil || !slices.Equal(s.got, []string{"early hello", "after"}) {
		t.Fatalf("node side: %q, %v", s.got, s.err)
	}
	if !res.Connected || res.NodeName != "laptop" || res.Writes != 4 || res.Early == nil || !res.Early.Sent || len(res.Steps) != 1 || !res.Steps[0].OK {
		t.Fatalf("client side: %+v early %+v", res, res.Early)
	}

	// the refusal waits a moment so that the early frame is in before the
	// connection closes (the page's hello is in flight with N2 either way)
	srv, seen := handNodes(t, node, map[string]nodeScript{
		"refused":        {n2: `{"ok":false,"error":{"code":"unauthorized"}}`, wait: 300 * time.Millisecond},
		"no-n2":          {},
		"slow-signature": {n2: `{"ok":true,"node":"` + node.ID() + `","name":"laptop"}`},
	})
	defer srv.Close()
	key := hex.EncodeToString(node.Public())
	runs := []clientRun{
		{URL: wsURL(srv, "/refused"), NodeID: node.ID(), NodeKey: key, EarlySend: "early hello", Steps: []clientStep{{Send: "after"}}},
		{URL: wsURL(srv, "/no-n2"), NodeID: node.ID(), NodeKey: key, EarlySend: "early hello", TimeoutMS: 1000, Steps: []clientStep{{Send: "after"}}},
		// the signature outlasts the handshake: C2 never goes out, and
		// neither does the early frame
		{URL: wsURL(srv, "/slow-signature"), NodeID: node.ID(), NodeKey: key, EarlySend: "early hello", TimeoutMS: 1000, SignDelayMS: 2500, SettleMS: 2000},
	}
	want := []struct {
		name   string
		class  string
		code   int
		writes int
		early  bool // the early frame went out
		heard  int  // messages the node heard after N1
	}{
		{"refused", "RefusedError", e2e.CloseAuth, 3, true, 2},
		{"no-n2", "E2EError", e2e.CloseTimeout, 3, true, 2},
		{"slow-signature", "E2EError", e2e.CloseTimeout, 1, false, 0},
	}
	for i, res := range runClient(t, newSeed(t), runs) {
		w := want[i]
		h := <-seen[w.name]
		early := res.Early != nil && res.Early.Sent
		if res.Connected || res.Error != w.class || res.Code != w.code || res.Writes != w.writes || len(res.Steps) != 0 || early != w.early || (res.Early != nil) != w.early {
			t.Fatalf("%s: e2e.js %+v early %+v", w.name, res, res.Early)
		}
		if h.messages != w.heard || int(h.code) != w.code {
			t.Fatalf("%s: the node heard %d messages after N1, then close %d", w.name, h.messages, h.code)
		}
	}
}

// D6 — e2e.js pairs with a Go node in pairing mode: both ends have the same
// h2, the node takes the pairing's signature with the key it carries and
// the proof of the link secret, and the session is then the new device's;
// a proof made with another secret is refused (RefusedError).
func TestBrowserE2EPairsWithAGoNode(t *testing.T) {
	node := newIdentity(t)
	seed := newSeed(t)
	devicePub := ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey)
	secret, wrong := newSeed(t)[:16], newSeed(t)[:16]
	type paired struct {
		device string
		h2     []byte
		p      e2e.Pairing
		err    error
	}
	done := map[string]chan paired{"/link": make(chan paired, 1), "/wrong-proof": make(chan paired, 1)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		result, ok := done[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			result <- paired{err: err}
			return
		}
		defer ws.CloseNow()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		var got paired
		s, err := e2e.Accept(ctx, wsConn{ws}, e2e.Node{Identity: node, Name: "laptop", Mode: e2e.ModePairing, Pair: func(h2 []byte, p *e2e.Pairing) error {
			got.h2, got.p = slices.Clone(h2), *p
			pub, err := identity.DecodePublic(p.Pub)
			if err != nil {
				return err
			}
			mac := hmac.New(sha256.New, secret)
			mac.Write([]byte(protocol.PrefixPair))
			mac.Write(h2)
			mac.Write(pub)
			if proof, err := hex.DecodeString(p.Proof); err != nil || !hmac.Equal(proof, mac.Sum(nil)) {
				return errors.New("the proof does not verify")
			}
			return nil
		}})
		if err != nil {
			got.err = err
			result <- got
			return
		}
		got.device = s.Device()
		s.Close(e2e.CloseNormal, "paired") // D6: the pairing's session ends at N2
		result <- got
	}))
	defer srv.Close()
	run := func(path string, secret []byte) clientRun {
		return clientRun{URL: wsURL(srv, path), NodeID: node.ID(), NodeKey: hex.EncodeToString(node.Public()), Mode: "pairing", PairSecret: hex.EncodeToString(secret)}
	}
	results := runClient(t, seed, []clientRun{run("/link", secret), run("/wrong-proof", wrong)})
	res, got := results[0], <-done["/link"]
	if !res.Connected || res.NodeName != "laptop" || res.Writes != 2 || res.Pairing == nil {
		t.Fatalf("pairing: e2e.js %+v", res)
	}
	if got.err != nil || got.device != identity.DeviceID(devicePub) || hex.EncodeToString(got.h2) != res.Pairing.H2 || got.p.Proof != res.Pairing.Proof ||
		got.p.Pub != base64.StdEncoding.EncodeToString(devicePub) || got.p.Name != "phone" || got.p.KeyStorage != "exportable" {
		t.Fatalf("pairing: the node got device %q, h2 %x, %+v, %v", got.device, got.h2, got.p, got.err)
	}
	res, got = results[1], <-done["/wrong-proof"]
	if res.Connected || res.Error != "RefusedError" || res.Code != e2e.CloseAuth || res.Writes != 2 || !errors.Is(got.err, e2e.ErrRefused) {
		t.Fatalf("a proof made with the wrong pairing key: e2e.js %+v, node %v", res, got.err)
	}
}

// D9 — what the page says when a connection through the relay ends
// (relay.js classify): a stop for a key, a refusal or a version it cannot
// fix by reconnecting; the computer offline for 4404 and for a handshake
// that timed out before N1; the relay out of reach when nothing at all came
// in; a dropped connection otherwise.
func TestPWAClassifiesRelayEnds(t *testing.T) {
	type end struct {
		Error    string `json:"error"`
		Code     int    `json:"code"`
		Received int    `json:"received"`
	}
	type verdict struct {
		Stop  string `json:"stop,omitempty"`
		State string `json:"state,omitempty"`
	}
	cases := []struct {
		name string
		end  end
		want verdict
	}{
		{"the node's key is not the pinned one", end{"NodeKeyError", e2e.CloseAuth, 1}, verdict{Stop: "key"}},
		{"the node refused the device", end{"RefusedError", e2e.CloseAuth, 1}, verdict{Stop: "refused"}},
		{"4404 node-offline", end{"ClosedError", 4404, 0}, verdict{State: "offline"}},
		{"4404 after messages", end{"ClosedError", 4404, 3}, verdict{State: "offline"}},
		{"4409 version", end{"ClosedError", e2e.CloseVersion, 1}, verdict{Stop: "version"}},
		{"4429 over a limit", end{"ClosedError", 4429, 0}, verdict{State: "busy"}},
		{"4401 outside the pairing window", end{"ClosedError", 4401, 0}, verdict{Stop: "refused"}},
		{"1006 before anything came", end{"ClosedError", 1006, 0}, verdict{State: "unreachable"}},
		{"1006 after messages", end{"ClosedError", 1006, 4}, verdict{State: "dropped"}},
		{"1000 after messages", end{"ClosedError", e2e.CloseNormal, 4}, verdict{State: "dropped"}},
		{"4400 from the e2e layer", end{"ClosedError", e2e.CloseProtocol, 2}, verdict{State: "dropped"}},
		{"4413 from the e2e layer", end{"ClosedError", e2e.CloseTooBig, 2}, verdict{State: "dropped"}},
		{"a handshake timeout before N1", end{"E2EError", e2e.CloseTimeout, 0}, verdict{State: "offline"}},
		{"a handshake timeout after N1", end{"E2EError", e2e.CloseTimeout, 1}, verdict{State: "dropped"}},
		{"a socket error before it opened", end{"Error", 0, 0}, verdict{State: "unreachable"}},
		{"no error at all, after messages", end{"", 0, 2}, verdict{State: "dropped"}},
	}
	ends := make([]end, len(cases))
	for i, c := range cases {
		ends[i] = c.end
	}
	raw, err := json.Marshal(ends)
	if err != nil {
		t.Fatal(err)
	}
	relayJS, err := filepath.Abs(filepath.Join("app", "relay.js"))
	if err != nil {
		t.Fatal(err)
	}
	var got []verdict
	if err := json.Unmarshal(runNodeScript(t, "relay_states.mjs", relayJS, string(raw)), &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != len(cases) {
		t.Fatalf("%d verdicts for %d cases", len(got), len(cases))
	}
	for i, c := range cases {
		if got[i] != c.want {
			t.Errorf("%s: the page makes %+v of it, want %+v", c.name, got[i], c.want)
		}
	}
}
