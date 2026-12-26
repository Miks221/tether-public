package relay

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/identity"
	"github.com/Miks221/tether-public/internal/protocol"
)

// testHost is the relay's host name in the tests: what nodes sign.
const testHost = "relay.example.com"

// within bounds every wait of a test on the relay.
const within = 5 * time.Second

// syncBuffer collects the relay's log.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// harness is a relay serving on loopback with a roster file.
type harness struct {
	t      *testing.T
	r      *Relay
	base   string // ws://127.0.0.1:port of the public endpoints
	admin  string // http://127.0.0.1:port of the admin endpoints
	roster string // the roster file
	logs   *syncBuffer
	cancel context.CancelFunc
	done   chan error

	mu    sync.Mutex
	conns []*websocket.Conn // the test's ends, dropped before the relay stops
}

// keep notes a connection of the test's, to drop when the relay stops.
func (h *harness) keep(ws *websocket.Conn) *websocket.Conn {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.conns = append(h.conns, ws)
	return ws
}

// harnessOptions shape a harness: the relay's timings and limits (tune),
// the listener the public endpoints are served on (wrap) and the roster's
// directory (dir; "" makes a temporary one).
type harnessOptions struct {
	tune func(*Relay)
	wrap func(net.Listener) net.Listener
	dir  string
}

// newHarness starts a relay whose roster lists nodes.
func newHarness(t *testing.T, nodes []*identity.Identity, tune func(*Relay)) *harness {
	return startHarness(t, nodes, harnessOptions{tune: tune})
}

func startHarness(t *testing.T, nodes []*identity.Identity, o harnessOptions) *harness {
	t.Helper()
	dir := o.dir
	if dir == "" {
		dir = t.TempDir()
	}
	path := filepath.Join(dir, "relay-nodes")
	writeRoster(t, path, nodes...)
	logs := &syncBuffer{}
	cfg := config.Relay{Listen: "127.0.0.1:0", Admin: "127.0.0.1:0", Host: testHost, Nodes: path}
	r, err := New(cfg, Options{Logger: slog.New(slog.NewJSONHandler(logs, nil))})
	if err != nil {
		t.Fatalf("relay: %v", err)
	}
	if o.tune != nil {
		o.tune(r)
	}
	public, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	admin, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{t: t, r: r, base: "ws://" + public.Addr().String(), admin: "http://" + admin.Addr().String(), roster: path, logs: logs, done: make(chan error, 1)}
	if o.wrap != nil {
		public = o.wrap(public)
	}
	ctx, cancel := context.WithCancel(context.Background())
	h.cancel = cancel
	go func() { h.done <- r.Serve(ctx, public, admin) }()
	t.Cleanup(h.stop)
	return h
}

// validConfig is a relay configuration with an empty roster.
func validConfig(t *testing.T) config.Relay {
	t.Helper()
	path := filepath.Join(t.TempDir(), "relay-nodes")
	writeRoster(t, path)
	return config.Relay{Listen: "127.0.0.1:0", Admin: "127.0.0.1:0", Host: testHost, Nodes: path}
}

// pairingWindow is the end of node's pairing window as the relay holds it.
func (h *harness) pairingWindow(node string) int64 {
	h.r.mu.Lock()
	defer h.r.mu.Unlock()
	if n := h.r.nodes[node]; n != nil && n.ctl != nil {
		return n.ctl.pairingUntil
	}
	return 0
}

// stop ends the relay and waits for it. The test's ends are dropped first,
// so the relay does not wait for close frames nobody reads.
func (h *harness) stop() {
	h.mu.Lock()
	conns := h.conns
	h.conns = nil
	h.mu.Unlock()
	for _, ws := range conns {
		_ = ws.CloseNow()
	}
	h.cancel()
	select {
	case err := <-h.done:
		if err != nil {
			h.t.Errorf("relay: %v", err)
		}
		h.done <- nil
	case <-time.After(30 * time.Second):
		h.t.Error("the relay did not stop")
	}
}

// writeRoster writes a roster file that lists nodes.
func writeRoster(t *testing.T, path string, nodes ...*identity.Identity) {
	t.Helper()
	var b strings.Builder
	b.WriteString("# nodes allowed to connect\n\n")
	for i, n := range nodes {
		fmt.Fprintf(&b, "%s %s node %d\n", n.ID(), identity.EncodePublic(n.Public()), i)
	}
	writeFile(t, path, b.String())
}

// writeFile replaces path's content the way an editor saving it would.
func writeFile(t *testing.T, path, content string) {
	t.Helper()
	tmp := path + ".new"
	if err := os.WriteFile(tmp, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

func newIdentity(t *testing.T) *identity.Identity {
	t.Helper()
	id, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func identities(t *testing.T, n int) []*identity.Identity {
	t.Helper()
	out := make([]*identity.Identity, n)
	for i := range out {
		out[i] = newIdentity(t)
	}
	return out
}

// get fetches url and returns its status and body.
func get(t *testing.T, url string) (int, string) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

// --- the node's side -------------------------------------------------------

// openMsg is the relay's open for a client session.
type openMsg struct {
	V    int    `json:"v"`
	Open string `json:"open"`
	Addr string `json:"addr"`
	Mode string `json:"mode"`
}

// fakeNode is a node's control connection to the relay.
type fakeNode struct {
	h      *harness
	id     *identity.Identity
	ws     *websocket.Conn
	secret []byte
	opens  chan openMsg
	ended  chan error // the error the control connection ended with
	pings  atomic.Int32
	mute   atomic.Bool // stop answering pings
}

// signChallenge is a node's answer to the relay's challenge: its id, key
// and signature over PrefixRelayNode ‖ host ‖ "\n" ‖ challenge ‖ "\n" ‖ id.
func signChallenge(id *identity.Identity, host, challenge string) map[string]any {
	sig := id.Sign([]byte(protocol.PrefixRelayNode + host + "\n" + challenge + "\n" + id.ID()))
	return map[string]any{"v": 1, "node": id.ID(), "pub": identity.EncodePublic(id.Public()), "sig": base64.StdEncoding.EncodeToString(sig)}
}

// node connects id's control connection from 198.51.100.200 and
// authenticates it; the test fails if the relay does not accept it.
func (h *harness) node(id *identity.Identity) *fakeNode {
	h.t.Helper()
	n, err := h.tryNode(id, "198.51.100.200", func(challenge string) any { return signChallenge(id, testHost, challenge) })
	if err != nil {
		h.t.Fatalf("node %s: %v", id.ID(), err)
	}
	return n
}

// controlDial opens a control connection from addr.
func (h *harness) controlDial(addr string, n *fakeNode) (*websocket.Conn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), within)
	defer cancel()
	opts := &websocket.DialOptions{HTTPHeader: http.Header{}}
	if addr != "" {
		opts.HTTPHeader.Set("CF-Connecting-IP", addr)
	}
	if n != nil {
		opts.OnPingReceived = func(context.Context, []byte) bool {
			n.pings.Add(1)
			return !n.mute.Load()
		}
	}
	ws, _, err := websocket.Dial(ctx, h.base+"/relay/v1/node", opts)
	if err != nil {
		return nil, err
	}
	return h.keep(ws), nil
}

// tryNode connects a control connection from addr and answers the
// challenge with answer's message. It returns the error the relay closed
// the connection with when it did not accept the answer.
func (h *harness) tryNode(id *identity.Identity, addr string, answer func(challenge string) any) (*fakeNode, error) {
	n := &fakeNode{h: h, id: id, opens: make(chan openMsg, 64), ended: make(chan error, 1)}
	ws, err := h.controlDial(addr, n)
	if err != nil {
		return nil, err
	}
	n.ws = ws
	ctx, cancel := context.WithTimeout(context.Background(), within)
	defer cancel()
	var hello struct {
		V         int    `json:"v"`
		Challenge string `json:"challenge"`
	}
	if err := readJSON(ctx, ws, &hello); err != nil {
		return nil, err
	}
	if hello.V != 1 || len(hello.Challenge) != 64 {
		return nil, fmt.Errorf("not a challenge: %+v", hello)
	}
	if _, err := hex.DecodeString(hello.Challenge); err != nil {
		return nil, fmt.Errorf("challenge is not hex: %q", hello.Challenge)
	}
	if err := writeJSON(ctx, ws, answer(hello.Challenge)); err != nil {
		return nil, err
	}
	var ok struct {
		V      int    `json:"v"`
		OK     bool   `json:"ok"`
		Secret string `json:"control_secret"`
	}
	if err := readJSON(ctx, ws, &ok); err != nil {
		return nil, err
	}
	secret, err := hex.DecodeString(ok.Secret)
	if ok.V != 1 || !ok.OK || err != nil || len(secret) != 32 {
		return nil, fmt.Errorf("not an ok: %+v", ok)
	}
	n.secret = secret
	go n.readLoop()
	return n, nil
}

func (n *fakeNode) readLoop() {
	for {
		typ, msg, err := n.ws.Read(context.Background())
		if err != nil {
			n.ended <- err
			return
		}
		var o openMsg
		if typ != websocket.MessageText || json.Unmarshal(msg, &o) != nil || o.Open == "" {
			n.ended <- fmt.Errorf("unexpected control message %q", msg)
			return
		}
		n.opens <- o
	}
}

// send sends a control message.
func (n *fakeNode) send(v any) {
	n.h.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), within)
	defer cancel()
	if err := writeJSON(ctx, n.ws, v); err != nil {
		n.h.t.Fatalf("control message: %v", err)
	}
}

// open waits for the relay's next open.
func (n *fakeNode) open() openMsg {
	n.h.t.Helper()
	select {
	case o := <-n.opens:
		return o
	case err := <-n.ended:
		n.h.t.Fatalf("the control connection ended: %v", err)
	case <-time.After(within):
		n.h.t.Fatal("no open from the relay")
	}
	return openMsg{}
}

// noOpen checks that no open comes for a while.
func (n *fakeNode) noOpen(wait time.Duration) {
	n.h.t.Helper()
	select {
	case o := <-n.opens:
		n.h.t.Fatalf("the node got an open: %+v", o)
	case <-time.After(wait):
	}
}

// closed waits for the control connection to end and returns its close.
func (n *fakeNode) closed() (websocket.StatusCode, string) {
	n.h.t.Helper()
	select {
	case err := <-n.ended:
		return closeOf(err)
	case <-time.After(within):
		n.h.t.Fatal("the control connection is still open")
	}
	return 0, ""
}

// bearer is the Authorization header of a call back for sid, with secret.
func bearer(secret []byte, sid string) string {
	m := hmac.New(sha256.New, secret)
	m.Write([]byte(protocol.PrefixRelayDial + sid))
	return "Bearer " + hex.EncodeToString(m.Sum(nil))
}

// callBack dials the call back for sid with an Authorization header.
func (h *harness) callBack(sid, authorization string) (*websocket.Conn, int, error) {
	return h.callBackWith(sid, authorization, &websocket.DialOptions{})
}

// callBackWith is callBack with dial options of the test's.
func (h *harness) callBackWith(sid, authorization string, opts *websocket.DialOptions) (*websocket.Conn, int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), within)
	defer cancel()
	opts.HTTPHeader = http.Header{}
	if authorization != "" {
		opts.HTTPHeader.Set("Authorization", authorization)
	}
	ws, resp, err := websocket.Dial(ctx, h.base+"/relay/v1/node/session/"+sid, opts)
	status := 0
	if resp != nil {
		status = resp.StatusCode
	}
	if err == nil {
		ws.SetReadLimit(-1)
		h.keep(ws)
	}
	return ws, status, err
}

// call calls back for sid with n's secret; the test fails if the relay
// does not take it.
func (n *fakeNode) call(sid string) *websocket.Conn {
	n.h.t.Helper()
	ws, status, err := n.h.callBack(sid, bearer(n.secret, sid))
	if err != nil {
		n.h.t.Fatalf("call back: HTTP %d: %v", status, err)
	}
	return ws
}

// --- the client's side -----------------------------------------------------

// client opens a client connection to node from addr ("" sends no
// CF-Connecting-IP); query is added to the URL as it is.
func (h *harness) client(node, query, addr string) *websocket.Conn {
	h.t.Helper()
	return h.clientWith(node, query, addr, &websocket.DialOptions{})
}

// clientWith is client with dial options of the test's.
func (h *harness) clientWith(node, query, addr string, opts *websocket.DialOptions) *websocket.Conn {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), within)
	defer cancel()
	opts.HTTPHeader = http.Header{}
	if addr != "" {
		opts.HTTPHeader.Set("CF-Connecting-IP", addr)
	}
	u := h.base + "/relay/v1/c/" + node
	if query != "" {
		u += "?" + query
	}
	ws, _, err := websocket.Dial(ctx, u, opts)
	if err != nil {
		h.t.Fatalf("client: %v", err)
	}
	ws.SetReadLimit(-1)
	return h.keep(ws)
}

// pair is one spliced session: the client's leg and the node's.
type pair struct {
	client, node *websocket.Conn
	open         openMsg
}

// splice connects a client from addr to n and n's call back, and returns
// once the relay has spliced the two (an authed before that is ignored).
func (h *harness) splice(n *fakeNode, addr string) pair {
	h.t.Helper()
	c := h.client(n.id.ID(), "", addr)
	o := n.open()
	p := pair{client: c, node: n.call(o.Open), open: o}
	eventually(h.t, "the session is spliced", func() bool {
		h.r.mu.Lock()
		defer h.r.mu.Unlock()
		s := h.r.sessions[o.Open]
		return s != nil && s.state == spliced
	})
	return p
}

// roundTrip checks that a message goes each way through p.
func roundTrip(t *testing.T, p pair, text string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), within)
	defer cancel()
	if err := p.client.Write(ctx, websocket.MessageBinary, []byte("up "+text)); err != nil {
		t.Fatalf("client write: %v", err)
	}
	if typ, msg, err := p.node.Read(ctx); err != nil || typ != websocket.MessageBinary || string(msg) != "up "+text {
		t.Fatalf("node read: %v %v %q", typ, err, msg)
	}
	if err := p.node.Write(ctx, websocket.MessageText, []byte("down "+text)); err != nil {
		t.Fatalf("node write: %v", err)
	}
	if typ, msg, err := p.client.Read(ctx); err != nil || typ != websocket.MessageText || string(msg) != "down "+text {
		t.Fatalf("client read: %v %v %q", typ, err, msg)
	}
}

// refusedWith reads ws until it closes and checks its close code (and the
// reason when it is not "").
func refusedWith(t *testing.T, ws *websocket.Conn, code websocket.StatusCode, reason string) {
	t.Helper()
	got, why := readClose(t, ws)
	if got != code || reason != "" && why != reason {
		t.Fatalf("closed with %d %q, want %d %q", got, why, code, reason)
	}
}

// readClose reads ws until it closes and returns its close code and
// reason.
func readClose(t *testing.T, ws *websocket.Conn) (websocket.StatusCode, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), within)
	defer cancel()
	for {
		_, _, err := ws.Read(ctx)
		if err != nil {
			if ctx.Err() != nil {
				t.Fatal("the connection is still open")
			}
			return closeOf(err)
		}
	}
}

// stillOpen checks that ws gets no close for a while.
func stillOpen(t *testing.T, ws *websocket.Conn, wait time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	_, msg, err := ws.Read(ctx)
	if err == nil {
		t.Fatalf("unexpected message %q", msg)
	}
	if ctx.Err() == nil {
		code, reason := closeOf(err)
		t.Fatalf("closed with %d %q", code, reason)
	}
}

// closeOf is the close code and reason an error of a read carries; -1 for
// a connection that ended without a close frame.
func closeOf(err error) (websocket.StatusCode, string) {
	var ce websocket.CloseError
	if errors.As(err, &ce) {
		return ce.Code, ce.Reason
	}
	return -1, err.Error()
}

func readJSON(ctx context.Context, ws *websocket.Conn, v any) error {
	typ, msg, err := ws.Read(ctx)
	if err != nil {
		return err
	}
	if typ != websocket.MessageText {
		return fmt.Errorf("a binary control message")
	}
	return json.Unmarshal(msg, v)
}

func writeJSON(ctx context.Context, ws *websocket.Conn, v any) error {
	msg, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return ws.Write(ctx, websocket.MessageText, msg)
}

// eventually polls cond until it holds or within passes.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not within %s", what, within)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
