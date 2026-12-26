package relay

import (
	"context"
	"encoding/hex"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Miks221/tether-public/internal/identity"
)

func TestClientOfAnOfflineNodeGets4404(t *testing.T) {
	listed := newIdentity(t)
	h := newHarness(t, []*identity.Identity{listed}, nil)
	// listed but not connected
	refusedWith(t, h.client(listed.ID(), "", "203.0.113.1"), CloseOffline, "node-offline")
	// connected, then its control connection ends: waiting clients are told
	// at once, later ones are refused
	n := h.node(listed)
	c := h.client(listed.ID(), "", "203.0.113.1")
	n.open()
	n.ws.CloseNow()
	refusedWith(t, c, CloseOffline, "node-offline")
	eventually(t, "the node is offline", func() bool {
		code, _ := readClose(t, h.client(listed.ID(), "", "203.0.113.1"))
		return code == CloseOffline
	})
}

func TestSessionNumberExpires(t *testing.T) {
	id := newIdentity(t)
	h := newHarness(t, []*identity.Identity{id}, func(r *Relay) { r.t.callback = 300 * time.Millisecond })
	n := h.node(id)
	c := h.client(id.ID(), "", "203.0.113.1")
	sid := n.open().Open
	start := time.Now()
	refusedWith(t, c, CloseOffline, "node-offline")
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("the wait for the call back took %v", d)
	}
	if _, status, err := h.callBack(sid, bearer(n.secret, sid)); err == nil || status != http.StatusUnauthorized {
		t.Fatalf("a call back after the wait: HTTP %d %v", status, err)
	}
}

func TestSessionNumberIsSingleUse(t *testing.T) {
	id := newIdentity(t)
	h := newHarness(t, []*identity.Identity{id}, nil)
	n := h.node(id)
	c := h.client(id.ID(), "", "203.0.113.1")
	o := n.open()
	if len(o.Open) != 32 || strings.Trim(o.Open, "0123456789abcdef") != "" || o.Addr != "203.0.113.1" || o.Mode != "session" {
		t.Fatalf("open: %+v", o)
	}
	leg := n.call(o.Open)
	if _, status, err := h.callBack(o.Open, bearer(n.secret, o.Open)); err == nil || status != http.StatusUnauthorized {
		t.Fatalf("a second call back with the same number: HTTP %d %v", status, err)
	}
	roundTrip(t, pair{client: c, node: leg, open: o}, "after the second call back")
	// numbers differ from session to session
	h.client(id.ID(), "", "203.0.113.2")
	if o2 := n.open(); o2.Open == o.Open {
		t.Fatal("two sessions got the same number")
	}
	// a number nobody issued, or not of the form, is refused
	for _, sid := range []string{"0123456789abcdef0123456789abcdef", "xyz", strings.Repeat("A", 32), ""} {
		if _, status, err := h.callBack(sid, bearer(n.secret, sid)); err == nil || status != http.StatusUnauthorized {
			t.Fatalf("call back %q: HTTP %d %v", sid, status, err)
		}
	}
}

func TestCallBackNeedsTheControlSecret(t *testing.T) {
	id, other := newIdentity(t), newIdentity(t)
	h := newHarness(t, []*identity.Identity{id, other}, nil)
	n, m := h.node(id), h.node(other)
	c := h.client(id.ID(), "", "203.0.113.1")
	sid := n.open().Open
	for name, auth := range map[string]string{
		"none":               "",
		"another node's":     bearer(m.secret, sid),
		"for another number": bearer(n.secret, strings.Repeat("0", 32)),
		"not bearer":         strings.Replace(bearer(n.secret, sid), "Bearer", "Basic", 1),
		"not hex":            "Bearer " + strings.Repeat("z", 64),
		"short":              bearer(n.secret, sid)[:40],
		"the secret itself":  "Bearer " + hex.EncodeToString(n.secret),
		"trailing":           bearer(n.secret, sid) + "00",
		// the HMAC key is the secret's 32 bytes, not its hex text
		"keyed by the hex": bearer([]byte(hex.EncodeToString(n.secret)), sid),
	} {
		if _, status, err := h.callBack(sid, auth); err == nil || status != http.StatusUnauthorized {
			t.Fatalf("%s: HTTP %d %v", name, status, err)
		}
	}
	// refused call backs do not use the number up
	roundTrip(t, pair{client: c, node: n.call(sid)}, "after refused call backs")
}

func TestCloseCodesPassBetweenLegs(t *testing.T) {
	id := newIdentity(t)
	h := newHarness(t, []*identity.Identity{id}, nil)
	n := h.node(id)
	const v1 = "protocol: this node speaks v2; reload the page or update tether"
	cases := []struct {
		name   string
		end    func(p pair)
		other  func(p pair) *websocket.Conn
		code   websocket.StatusCode
		reason string
	}{
		{"client closes", func(p pair) { p.client.Close(4000, "client says bye") }, nodeLeg, 4000, "client says bye"},
		{"node refuses the version", func(p pair) { p.node.Close(4409, v1) }, clientLeg, 4409, v1},
		{"node refuses the device", func(p pair) { p.node.Close(4401, "e2e: authentication failed") }, clientLeg, 4401, "e2e: authentication failed"},
		{"normal", func(p pair) { p.node.Close(websocket.StatusNormalClosure, "") }, clientLeg, websocket.StatusNormalClosure, ""},
		// a close frame without a code cannot be passed on as it is (1005)
		{"no code", func(p pair) { p.client.Close(websocket.StatusNoStatusRcvd, "") }, nodeLeg, websocket.StatusNormalClosure, ""},
		// nor a connection that ends without a close frame (1006)
		{"client drops", func(p pair) { p.client.CloseNow() }, nodeLeg, websocket.StatusGoingAway, reasonLost},
		{"node drops", func(p pair) { p.node.CloseNow() }, clientLeg, websocket.StatusGoingAway, reasonLost},
	}
	for _, c := range cases {
		p := h.splice(n, "203.0.113.1")
		n.send(map[string]any{"v": 1, "authed": p.open.Open})
		roundTrip(t, p, c.name)
		go c.end(p)
		got, reason := readClose(t, c.other(p))
		if got != c.code || reason != c.reason {
			t.Fatalf("%s: the other leg closed with %d %q, want %d %q", c.name, got, reason, c.code, c.reason)
		}
	}
	// a message over its leg's limit ends the session: both legs learn it
	// with 1009
	p := h.splice(n, "203.0.113.1")
	ctx, cancel := context.WithTimeout(context.Background(), within)
	defer cancel()
	go func() { _ = p.client.Write(ctx, websocket.MessageBinary, make([]byte, MaxClientMessage+1)) }()
	if code, _ := readClose(t, p.node); code != websocket.StatusMessageTooBig {
		t.Fatalf("the node's leg of an oversized message: %d", code)
	}
	if code, _ := readClose(t, p.client); code != websocket.StatusMessageTooBig {
		t.Fatalf("the client's leg of an oversized message: %d", code)
	}
}

func nodeLeg(p pair) *websocket.Conn   { return p.node }
func clientLeg(p pair) *websocket.Conn { return p.client }
