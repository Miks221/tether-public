package relay

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Miks221/tether-public/internal/e2e"
	"github.com/Miks221/tether-public/internal/identity"
	"github.com/Miks221/tether-public/internal/protocol"
)

// recorder keeps every byte each connection of a listener carried.
type recorder struct {
	net.Listener
	mu    sync.Mutex
	conns []*recorded
}

// recorded is one connection's bytes: what the relay read (in) and what it
// wrote (out).
type recorded struct {
	net.Conn
	mu      sync.Mutex
	in, out bytes.Buffer
}

func (r *recorder) Accept() (net.Conn, error) {
	c, err := r.Listener.Accept()
	if err != nil {
		return nil, err
	}
	rc := &recorded{Conn: c}
	r.mu.Lock()
	r.conns = append(r.conns, rc)
	r.mu.Unlock()
	return rc, nil
}

func (c *recorded) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.mu.Lock()
	c.in.Write(p[:n])
	c.mu.Unlock()
	return n, err
}

func (c *recorded) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	c.mu.Lock()
	c.out.Write(p[:n])
	c.mu.Unlock()
	return n, err
}

// kind is what a recorded connection was for, from its request line.
func (c *recorded) kind() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	line, _, _ := strings.Cut(c.in.String(), "\r\n")
	switch {
	case strings.HasPrefix(line, "GET /relay/v1/node/session/"):
		return "call back"
	case strings.HasPrefix(line, "GET /relay/v1/node "):
		return "control"
	case strings.HasPrefix(line, "GET /relay/v1/c/"):
		return "client"
	}
	return line
}

func (c *recorded) bytes() (in, out []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return bytes.Clone(c.in.Bytes()), bytes.Clone(c.out.Bytes())
}

// wsConn is a WebSocket as the end-to-end layer's connection.
type wsConn struct{ ws *websocket.Conn }

func (c wsConn) Read(ctx context.Context) (bool, []byte, error) {
	typ, msg, err := c.ws.Read(ctx)
	return typ == websocket.MessageBinary, msg, err
}

func (c wsConn) Write(ctx context.Context, msg []byte) error {
	return c.ws.Write(ctx, websocket.MessageBinary, msg)
}

func (c wsConn) Close(code int, reason string) error {
	return c.ws.Close(websocket.StatusCode(code), reason)
}

// canaryRun is what real end-to-end sessions through the relay left: the
// relay's log, every byte its public listener carried, and the values that
// must not show in them.
type canaryRun struct {
	logs   string
	rec    *recorder
	dir    string   // where the relay ran: its working directory, home and temp
	before []string // what dir held before
	// canaries: message text and a pairing device's name; in no byte the
	// relay carries in the clear
	canaries []string
	// controlSecret goes to the node on its control connection only;
	// dialAuth are the call backs' Authorization values, which only come in
	// on call backs; sids only go out on the control connection and come
	// in on call backs
	controlSecret string
	dialAuth      []string
	sids          []string
	// secrets must not show in the log: all of the above, the challenges
	// and their signatures, and the pairing's values
	secrets []string
}

// runCanaries starts a relay in a read-only directory, connects a node
// that runs the end-to-end layer, has a paired device send a message with
// canary text and get one back, and pairs a new device with a link secret
// through the relay.
func runCanaries(t *testing.T) *canaryRun {
	dir := t.TempDir()
	node, device, newcomer := newIdentity(t), newIdentity(t), newIdentity(t)
	out := &canaryRun{dir: dir, canaries: []string{"canary-up-" + rand16(t), "canary-down-" + rand16(t), "canary-name-" + rand16(t)}}
	rec := &recorder{}
	h := startHarness(t, []*identity.Identity{node}, harnessOptions{dir: dir, wrap: func(ln net.Listener) net.Listener {
		rec.Listener = ln
		return rec
	}})
	out.rec = rec
	out.before = listDir(t, dir)
	if runtime.GOOS != "windows" { // a directory's mode does not keep files from being created in it on Windows
		if err := os.Chmod(dir, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	}
	t.Chdir(dir)
	for _, env := range []string{"HOME", "USERPROFILE", "TMPDIR", "TMP", "TEMP", "XDG_CONFIG_HOME", "XDG_STATE_HOME"} {
		t.Setenv(env, dir)
	}

	// the node's control connection, its challenge and signature kept; and
	// an answer the relay refuses
	n, err := h.tryNode(node, "198.51.100.200", func(c string) any {
		m := signChallenge(node, testHost, c)
		out.secrets = append(out.secrets, c, m["sig"].(string))
		return m
	})
	if err != nil {
		t.Fatal(err)
	}
	out.controlSecret = hex.EncodeToString(n.secret)
	_, _ = h.tryNode(node, "198.51.100.200", func(c string) any {
		m := signChallenge(node, "other.example.com", c)
		out.secrets = append(out.secrets, c, m["sig"].(string))
		return m
	})

	ctx, cancel := context.WithTimeout(context.Background(), 2*within)
	defer cancel()
	// serve calls back for sid and runs the node's side of the session on
	// it: in session mode it reads the request and answers with a canary
	serve := func(sid string, mode e2e.Mode, pairing func([]byte, *e2e.Pairing) error) chan error {
		auth := bearer(n.secret, sid)
		out.sids = append(out.sids, sid)
		out.dialAuth = append(out.dialAuth, strings.TrimPrefix(auth, "Bearer "))
		ws, status, err := h.callBack(sid, auth)
		if err != nil {
			t.Fatalf("call back: HTTP %d %v", status, err)
		}
		ws.SetReadLimit(e2e.MaxClientMessage)
		done := make(chan error, 1)
		go func() {
			s, err := e2e.Accept(ctx, wsConn{ws}, e2e.Node{Identity: node, Name: "desk", Mode: mode, Pair: pairing,
				Device: func(id string) ed25519.PublicKey {
					if id == device.ID() {
						return device.Public()
					}
					return nil
				}})
			if err != nil {
				done <- err
				return
			}
			if err := writeJSON(ctx, n.ws, map[string]any{"v": 1, "authed": sid}); err != nil {
				done <- err
				return
			}
			if mode == e2e.ModePairing {
				s.Close(e2e.CloseNormal, "")
				done <- nil
				return
			}
			got, err := s.Read(ctx)
			if err != nil || !bytes.Contains(got, []byte(out.canaries[0])) {
				done <- errors.Join(errors.New("the node did not get the canary"), err)
				return
			}
			res, _ := json.Marshal(protocol.Response{Kind: protocol.KindRes, ID: "r1", OK: true, Result: json.RawMessage(`{"text":"` + out.canaries[1] + `"}`)})
			done <- s.Write(ctx, res)
		}()
		return done
	}

	// a paired device's session
	c := h.client(node.ID(), "", "203.0.113.1")
	c.SetReadLimit(e2e.MaxNodeMessage)
	served := serve(n.open().Open, e2e.ModeSession, nil)
	s, err := e2e.Dial(ctx, wsConn{c}, e2e.Client{Mode: e2e.ModeSession, NodeID: node.ID(), NodeKey: node.Public(), Device: device})
	if err != nil {
		t.Fatalf("dial through the relay: %v", err)
	}
	req, _ := json.Marshal(protocol.Request{Kind: protocol.KindReq, V: protocol.Version, Node: node.ID(), ID: "r1", Action: "conversation.send",
		Args: json.RawMessage(`{"text":"` + out.canaries[0] + `"}`)})
	if err := s.Write(ctx, req); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Read(ctx); err != nil || !bytes.Contains(got, []byte(out.canaries[1])) {
		t.Fatalf("the client did not get the canary back: %v", err)
	}
	if err := <-served; err != nil {
		t.Fatalf("node: %v", err)
	}
	s.Close(e2e.CloseNormal, "")

	// a new device pairs with a link secret
	link := []byte("link-secret-" + rand16(t))
	until := time.Now().Add(5 * time.Minute).Unix()
	out.secrets = append(out.secrets, string(link), hex.EncodeToString(link), base64.RawURLEncoding.EncodeToString(link),
		strconv.FormatInt(until, 10), "pairing_until")
	n.send(map[string]any{"v": 1, "pairing_until": until})
	eventually(t, "the pairing window is open", func() bool { return h.pairingWindow(node.ID()) == until })
	proof := func(h2 []byte, pub ed25519.PublicKey) string {
		m := hmac.New(sha256.New, link)
		m.Write([]byte(protocol.PrefixPair))
		m.Write(h2)
		m.Write(pub)
		return hex.EncodeToString(m.Sum(nil))
	}
	pc := h.client(node.ID(), "mode=pair", "203.0.113.2")
	paired := serve(n.open().Open, e2e.ModePairing, func(h2 []byte, p *e2e.Pairing) error {
		pub, err := identity.DecodePublic(p.Pub)
		if err != nil || !hmac.Equal([]byte(p.Proof), []byte(proof(h2, pub))) || p.Name != out.canaries[2] {
			return errors.New("bad proof")
		}
		return nil
	})
	ps, err := e2e.Dial(ctx, wsConn{pc}, e2e.Client{Mode: e2e.ModePairing, NodeID: node.ID(), NodeKey: node.Public(),
		Pairing: func(h2 []byte) (*e2e.Pairing, error) {
			p := proof(h2, newcomer.Public())
			out.secrets = append(out.secrets, p)
			sig := newcomer.Sign(append([]byte(protocol.PrefixE2EClient), h2...))
			return &e2e.Pairing{Pub: identity.EncodePublic(newcomer.Public()), Name: out.canaries[2], KeyStorage: "exportable",
				Proof: p, Sig: base64.StdEncoding.EncodeToString(sig)}, nil
		}})
	if err != nil {
		t.Fatalf("pairing through the relay: %v", err)
	}
	if err := <-paired; err != nil {
		t.Fatalf("pairing on the node: %v", err)
	}
	ps.Close(e2e.CloseNormal, "")
	n.send(map[string]any{"v": 1, "pairing_until": 0})

	// a call back with a wrong header is refused; it must not be logged
	// either
	wrong := bearer([]byte("not the control secret of anyone"), strings.Repeat("0", 32))
	if _, status, err := h.callBack(strings.Repeat("0", 32), wrong); err == nil || status != 401 {
		t.Fatalf("a wrong call back: HTTP %d %v", status, err)
	}
	out.dialAuth = append(out.dialAuth, strings.TrimPrefix(wrong, "Bearer "))

	_ = n.ws.Close(websocket.StatusNormalClosure, "")
	h.stop()
	out.logs = h.logs.String()
	out.secrets = append(out.secrets, out.controlSecret)
	out.secrets = append(out.secrets, out.dialAuth...)
	out.secrets = append(out.secrets, out.sids...)
	return out
}

func rand16(t *testing.T) string {
	t.Helper()
	return hex.EncodeToString(newIdentity(t).Public()[:16])
}

func listDir(t *testing.T, dir string) []string {
	t.Helper()
	var names []string
	err := filepath.WalkDir(dir, func(path string, _ os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		names = append(names, path)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return names
}

func TestRelayCarriesNoPlaintext(t *testing.T) {
	run := runCanaries(t)
	if after := listDir(t, run.dir); !slices.Equal(after, run.before) {
		t.Fatalf("the relay left files where it ran: %v, before %v", after, run.before)
	}
	run.rec.mu.Lock()
	conns := slices.Clone(run.rec.conns)
	run.rec.mu.Unlock()
	kinds := map[string]int{}
	for _, c := range conns {
		kind := c.kind()
		kinds[kind]++
		in, out := c.bytes()
		all := append(slices.Clone(in), out...)
		for _, canary := range run.canaries {
			if bytes.Contains(all, []byte(canary)) {
				t.Fatalf("a %s connection carried the canary %q", kind, canary)
			}
		}
		// the control secret goes out on the control connection only
		if bytes.Contains(in, []byte(run.controlSecret)) || kind != "control" && bytes.Contains(out, []byte(run.controlSecret)) {
			t.Fatalf("a %s connection carried the control secret", kind)
		}
		// call backs' headers and session numbers reach no client
		for _, v := range append(slices.Clone(run.dialAuth), run.sids...) {
			if bytes.Contains(out, []byte(v)) && kind != "control" || kind == "client" && bytes.Contains(all, []byte(v)) {
				t.Fatalf("a %s connection carried a call back's value", kind)
			}
		}
		if kind == "client" && bytes.Contains(bytes.ToLower(all), []byte("authorization")) {
			t.Fatal("a client's connection carried an Authorization header")
		}
	}
	if kinds["control"] < 2 || kinds["call back"] < 3 || kinds["client"] < 2 {
		t.Fatalf("the run did not go through the relay: %v", kinds)
	}
}

func TestRelayLogsCarryNoSecrets(t *testing.T) {
	run := runCanaries(t)
	if !strings.Contains(run.logs, "node connected") || !strings.Contains(run.logs, "session closed") {
		t.Fatalf("the relay logged no connection events:\n%s", run.logs)
	}
	for _, s := range append(slices.Clone(run.canaries), run.secrets...) {
		if s != "" && strings.Contains(run.logs, s) {
			t.Fatalf("the relay's log carries %q:\n%s", s, run.logs)
		}
	}
	for _, word := range []string{"bearer", "control_secret", "challenge", "authorization", "sig\""} {
		if strings.Contains(strings.ToLower(run.logs), word) {
			t.Fatalf("the relay's log mentions %q:\n%s", word, run.logs)
		}
	}
}
