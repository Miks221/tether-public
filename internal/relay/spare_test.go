package relay

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Miks221/tether-public/internal/identity"
	"github.com/Miks221/tether-public/internal/protocol"
)

// spareBearer is the Authorization header of a node's spare connection.
func spareBearer(secret []byte, node string) string {
	m := hmac.New(sha256.New, secret)
	m.Write([]byte(protocol.PrefixRelaySpare + node))
	return "Bearer " + hex.EncodeToString(m.Sum(nil))
}

// fakeSpare is a node's spare connection: it reads the open the relay
// writes on it, and nothing after that.
type fakeSpare struct {
	h     *harness
	ws    *websocket.Conn
	opens chan openMsg
	ended chan error // how the wait for the open ended, when it did not bring one
	pings atomic.Int32
	mute  atomic.Bool
}

// spareDial dials a spare for node with an Authorization header.
func (h *harness) spareDial(node string, authorization string, sp *fakeSpare) (*websocket.Conn, int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), within)
	defer cancel()
	opts := &websocket.DialOptions{HTTPHeader: http.Header{}}
	if authorization != "" {
		opts.HTTPHeader.Set("Authorization", authorization)
	}
	if sp != nil {
		opts.OnPingReceived = func(context.Context, []byte) bool {
			sp.pings.Add(1)
			return !sp.mute.Load()
		}
	}
	ws, resp, err := websocket.Dial(ctx, h.base+"/relay/v1/node/spare/"+node, opts)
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

// spare dials a spare of n's with its secret and starts waiting for the
// open; the test fails if the relay does not take it.
func (n *fakeNode) spare() *fakeSpare {
	n.h.t.Helper()
	sp := &fakeSpare{h: n.h, opens: make(chan openMsg, 1), ended: make(chan error, 1)}
	ws, status, err := n.h.spareDial(n.id.ID(), spareBearer(n.secret, n.id.ID()), sp)
	if err != nil {
		n.h.t.Fatalf("spare: HTTP %d: %v", status, err)
	}
	sp.ws = ws
	go func() {
		typ, msg, err := ws.Read(context.Background())
		var o openMsg
		if err != nil {
			sp.ended <- err
			return
		}
		if typ != websocket.MessageText || json.Unmarshal(msg, &o) != nil || o.Open == "" {
			sp.ended <- context.Canceled
			return
		}
		sp.opens <- o
	}()
	eventually(n.h.t, "the relay holds the spare", func() bool { return n.h.spares(n.id.ID()) > 0 })
	return sp
}

// open waits for the open the relay writes on the spare.
func (sp *fakeSpare) open() openMsg {
	sp.h.t.Helper()
	select {
	case o := <-sp.opens:
		return o
	case err := <-sp.ended:
		sp.h.t.Fatalf("the spare ended: %v", err)
	case <-time.After(within):
		sp.h.t.Fatal("no open on the spare")
	}
	return openMsg{}
}

// closed waits for the spare to end and returns its close.
func (sp *fakeSpare) closed() (websocket.StatusCode, string) {
	sp.h.t.Helper()
	select {
	case err := <-sp.ended:
		return closeOf(err)
	case <-time.After(within):
		sp.h.t.Fatal("the spare is still open")
	}
	return 0, ""
}

// spares is how many spare connections the relay holds for node.
func (h *harness) spares(node string) int {
	h.r.mu.Lock()
	defer h.r.mu.Unlock()
	if n := h.r.nodes[node]; n != nil {
		return len(n.spares)
	}
	return 0
}

func TestASpareTakesTheSessionsOpen(t *testing.T) {
	id := newIdentity(t)
	h := newHarness(t, []*identity.Identity{id}, nil)
	n := h.node(id)
	sp := n.spare()
	c := h.client(id.ID(), "", "203.0.113.1")
	o := sp.open()
	if len(o.Open) != 32 || strings.Trim(o.Open, "0123456789abcdef") != "" || o.Addr != "203.0.113.1" || o.Mode != "session" || o.V != 1 {
		t.Fatalf("open: %+v", o)
	}
	n.noOpen(200 * time.Millisecond) // nothing on the control connection: the spare was the open
	eventually(t, "the session is spliced", func() bool {
		h.r.mu.Lock()
		defer h.r.mu.Unlock()
		s := h.r.sessions[o.Open]
		return s != nil && s.state == spliced && s.spare != nil
	})
	if got := h.spares(id.ID()); got != 0 {
		t.Fatalf("the relay still holds %d spares", got)
	}
	n.send(map[string]any{"v": 1, "authed": o.Open})
	eventually(t, "the node authenticated the client", func() bool {
		h.r.mu.Lock()
		defer h.r.mu.Unlock()
		return h.r.sessions[o.Open].authed
	})
	p := pair{client: c, node: sp.ws, open: o}
	roundTrip(t, p, "through a spare")
	roundTrip(t, p, "and again")
	if !strings.Contains(h.logs.String(), `"spare":true`) {
		t.Fatal("the log does not say the session took a spare")
	}
}

func TestAPairingSessionTakesASpareToo(t *testing.T) {
	id := newIdentity(t)
	h := newHarness(t, []*identity.Identity{id}, nil)
	n := h.node(id)
	n.send(map[string]any{"v": 1, "pairing_until": time.Now().Add(time.Minute).Unix()})
	eventually(t, "the pairing window is open", func() bool { return h.pairingWindow(id.ID()) > 0 })
	sp := n.spare()
	c := h.client(id.ID(), "mode=pair", "203.0.113.1")
	o := sp.open()
	if o.Mode != "pairing" {
		t.Fatalf("open: %+v", o)
	}
	eventually(t, "the session is spliced", func() bool {
		h.r.mu.Lock()
		defer h.r.mu.Unlock()
		s := h.r.sessions[o.Open]
		return s != nil && s.state == spliced
	})
	roundTrip(t, pair{client: c, node: sp.ws, open: o}, "pairing")
}

func TestASpareServesOneSessionAndTheNextOpensOnTheControlConnection(t *testing.T) {
	id := newIdentity(t)
	h := newHarness(t, []*identity.Identity{id}, nil)
	n := h.node(id)
	sp := n.spare()
	h.client(id.ID(), "", "203.0.113.1")
	first := sp.open()
	// a second client finds no spare: the open comes on the control connection, as before
	h.client(id.ID(), "", "203.0.113.2")
	second := n.open()
	if second.Open == first.Open {
		t.Fatal("two sessions got the same number")
	}
	roundTrip(t, pair{client: h.client(id.ID(), "", "203.0.113.3"), node: n.call(n.open().Open)}, "a call back still works")
}

func TestTwoSparesServeTwoClients(t *testing.T) {
	id := newIdentity(t)
	h := newHarness(t, []*identity.Identity{id}, nil)
	n := h.node(id)
	a := n.spare()
	b := n.spare()
	eventually(t, "two spares", func() bool { return h.spares(id.ID()) == 2 })
	ca := h.client(id.ID(), "", "203.0.113.1")
	cb := h.client(id.ID(), "", "203.0.113.2")
	oa, ob := a.open(), b.open()
	if oa.Open == ob.Open {
		t.Fatal("two sessions got the same number")
	}
	roundTrip(t, pair{client: ca, node: a.ws, open: oa}, "first")
	roundTrip(t, pair{client: cb, node: b.ws, open: ob}, "second")
	n.noOpen(100 * time.Millisecond)
}

func TestASpareNeedsTheControlSecret(t *testing.T) {
	id, other := newIdentity(t), newIdentity(t)
	h := newHarness(t, []*identity.Identity{id, other}, nil)
	n, m := h.node(id), h.node(other)
	good := spareBearer(n.secret, id.ID())
	for name, auth := range map[string]string{
		"none":                "",
		"another node's":      spareBearer(m.secret, id.ID()),
		"for another node":    spareBearer(n.secret, other.ID()),
		"a call back's proof": bearer(n.secret, id.ID()),
		"not bearer":          strings.Replace(good, "Bearer", "Basic", 1),
		"not hex":             "Bearer " + strings.Repeat("z", 64),
		"short":               good[:40],
		"the secret itself":   "Bearer " + hex.EncodeToString(n.secret),
		"trailing":            good + "00",
		"keyed by the hex":    spareBearer([]byte(hex.EncodeToString(n.secret)), id.ID()),
	} {
		if _, status, err := h.spareDial(id.ID(), auth, nil); err == nil || status != http.StatusUnauthorized {
			t.Fatalf("%s: HTTP %d %v", name, status, err)
		}
	}
	if got := h.spares(id.ID()); got != 0 {
		t.Fatalf("the relay holds %d spares after refusals", got)
	}
	// a node with no control connection is refused, whatever proof it brings
	ghost := newIdentity(t)
	if _, status, err := h.spareDial(ghost.ID(), spareBearer(n.secret, ghost.ID()), nil); err == nil || status != http.StatusUnauthorized {
		t.Fatalf("a node without a control connection: HTTP %d %v", status, err)
	}
	// and a proof that is right is taken
	n.spare()
}

func TestANodeKeepsAtMostItsSpares(t *testing.T) {
	id := newIdentity(t)
	h := newHarness(t, []*identity.Identity{id}, func(r *Relay) { r.l.nodeSpares = 2 })
	n := h.node(id)
	n.spare()
	n.spare()
	if _, status, err := h.spareDial(id.ID(), spareBearer(n.secret, id.ID()), nil); err == nil || status != http.StatusTooManyRequests {
		t.Fatalf("a third spare: HTTP %d %v", status, err)
	}
	if got := h.spares(id.ID()); got != 2 {
		t.Fatalf("the relay holds %d spares", got)
	}
}

func TestADeadSpareIsDroppedAndTheOpenGoesToTheControlConnection(t *testing.T) {
	id := newIdentity(t)
	h := newHarness(t, []*identity.Identity{id}, nil)
	n := h.node(id)
	sp := n.spare()
	_ = sp.ws.CloseNow()
	eventually(t, "the relay lets the spare go", func() bool { return h.spares(id.ID()) == 0 })
	h.client(id.ID(), "", "203.0.113.1")
	n.open()
}

func TestASpareThatSpeaksFirstIsClosed(t *testing.T) {
	id := newIdentity(t)
	h := newHarness(t, []*identity.Identity{id}, nil)
	n := h.node(id)
	// not through spare(): its reader would take the close
	ws, status, err := h.spareDial(id.ID(), spareBearer(n.secret, id.ID()), nil)
	if err != nil {
		t.Fatalf("spare: HTTP %d: %v", status, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), within)
	defer cancel()
	if err := ws.Write(ctx, websocket.MessageBinary, []byte("before the open")); err != nil {
		t.Fatal(err)
	}
	refusedWith(t, ws, CloseProtocol, reasonProtocol)
	eventually(t, "the relay lets the spare go", func() bool { return h.spares(id.ID()) == 0 })
}

func TestSparesEndWithTheirControlConnection(t *testing.T) {
	id := newIdentity(t)
	h := newHarness(t, []*identity.Identity{id}, nil)
	n := h.node(id)
	sp := n.spare()
	n.ws.CloseNow()
	if code, _ := sp.closed(); code != websocket.StatusGoingAway {
		t.Fatalf("the spare closed with %d", code)
	}
	eventually(t, "the relay lets the spare go", func() bool { return h.spares(id.ID()) == 0 })
	// a new control connection starts with none, and a spare made for the old one is not taken for it
	n2 := h.node(id)
	h.client(id.ID(), "", "203.0.113.1")
	n2.open()
}

func TestASpareOfAReplacedControlConnectionIsClosed(t *testing.T) {
	id := newIdentity(t)
	h := newHarness(t, []*identity.Identity{id}, nil)
	n := h.node(id)
	sp := n.spare()
	h.node(id) // a newer control connection replaces the first
	sp.closed()
	if got := h.spares(id.ID()); got != 0 {
		t.Fatalf("the relay holds %d spares of the replaced connection", got)
	}
}

func TestCloseCodesPassOverASpare(t *testing.T) {
	id := newIdentity(t)
	h := newHarness(t, []*identity.Identity{id}, nil)
	n := h.node(id)
	const v1 = "protocol: this node speaks v2; reload the page or update tether"
	cases := []struct {
		name   string
		end    func(c *websocket.Conn, sp *websocket.Conn)
		other  func(c *websocket.Conn, sp *websocket.Conn) *websocket.Conn
		code   websocket.StatusCode
		reason string
	}{
		{"client closes", func(c, _ *websocket.Conn) { c.Close(4000, "client says bye") }, func(_, sp *websocket.Conn) *websocket.Conn { return sp }, 4000, "client says bye"},
		{"node refuses the version", func(_, sp *websocket.Conn) { sp.Close(4409, v1) }, func(c, _ *websocket.Conn) *websocket.Conn { return c }, 4409, v1},
		{"node refuses with 4429", func(_, sp *websocket.Conn) { sp.Close(4429, "too many connections; try again later") }, func(c, _ *websocket.Conn) *websocket.Conn { return c }, 4429, "too many connections; try again later"},
		{"client drops", func(c, _ *websocket.Conn) { c.CloseNow() }, func(_, sp *websocket.Conn) *websocket.Conn { return sp }, websocket.StatusGoingAway, reasonLost},
		{"node drops", func(_, sp *websocket.Conn) { sp.CloseNow() }, func(c, _ *websocket.Conn) *websocket.Conn { return c }, websocket.StatusGoingAway, reasonLost},
	}
	for _, c := range cases {
		sp := n.spare()
		client := h.client(id.ID(), "", "203.0.113.1")
		o := sp.open()
		n.send(map[string]any{"v": 1, "authed": o.Open})
		eventually(t, "spliced", func() bool {
			h.r.mu.Lock()
			defer h.r.mu.Unlock()
			s := h.r.sessions[o.Open]
			return s != nil && s.state == spliced
		})
		roundTrip(t, pair{client: client, node: sp.ws, open: o}, c.name)
		go c.end(client, sp.ws)
		got, reason := readClose(t, c.other(client, sp.ws))
		if got != c.code || reason != c.reason {
			t.Fatalf("%s: the other leg closed with %d %q, want %d %q", c.name, got, reason, c.code, c.reason)
		}
	}
	// the sessions are gone from the relay: nothing is left held
	eventually(t, "the sessions end", func() bool {
		h.r.mu.Lock()
		defer h.r.mu.Unlock()
		return len(h.r.sessions) == 0 && h.r.all == 0
	})
}

func TestAnIdleSpareIsPingedAndAMuteOneDropped(t *testing.T) {
	id := newIdentity(t)
	h := newHarness(t, []*identity.Identity{id}, func(r *Relay) {
		r.t.pingEvery = 100 * time.Millisecond
		r.t.pingTimeout = 150 * time.Millisecond
	})
	n := h.node(id)
	sp := n.spare()
	time.Sleep(600 * time.Millisecond)
	if sp.pings.Load() < 2 {
		t.Fatalf("the relay pinged the idle spare %d times", sp.pings.Load())
	}
	if h.spares(id.ID()) != 1 {
		t.Fatal("an idle spare that answers was let go")
	}
	sp.mute.Store(true)
	eventually(t, "the relay lets the mute spare go", func() bool { return h.spares(id.ID()) == 0 })
}

func TestShutdownClosesSpares(t *testing.T) {
	id := newIdentity(t)
	h := newHarness(t, []*identity.Identity{id}, nil)
	n := h.node(id)
	sp := n.spare()
	h.cancel()
	if code, reason := sp.closed(); code != websocket.StatusGoingAway {
		t.Fatalf("the spare closed with %d %q", code, reason)
	}
}

func TestASessionOfAnEndedControlConnectionDoesNotTakeASpare(t *testing.T) {
	id := newIdentity(t)
	h := newHarness(t, []*identity.Identity{id}, nil)
	n := h.node(id)
	n.spare()
	n.ws.CloseNow()
	eventually(t, "the node is offline", func() bool {
		code, _ := readClose(t, h.client(id.ID(), "", "203.0.113.1"))
		return code == CloseOffline
	})
}
