package relay

import (
	"context"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Miks221/tether-public/internal/identity"
)

func TestClientAddress(t *testing.T) {
	for in, want := range map[string]string{
		"203.0.113.9":             "203.0.113.9",
		" 203.0.113.9 ":           "203.0.113.9",
		"::ffff:203.0.113.9":      "203.0.113.9",
		"2001:db8:1:2::1":         "2001:db8:1:2::/64",
		"2001:db8:1:2:ffff:1:2:3": "2001:db8:1:2::/64",
		"2001:DB8:1:2::1":         "2001:db8:1:2::/64",
		"fe80::1%eth0":            "fe80::/64",
		"":                        "unknown",
		"not an address":          "unknown",
		"203.0.113.9:443":         "unknown",
		"203.0.113.9, 192.0.2.1":  "unknown",
	} {
		req, _ := http.NewRequest(http.MethodGet, "http://relay/", nil)
		if in != "" {
			req.Header.Set("CF-Connecting-IP", in)
		}
		if got := clientAddr(req); got != want {
			t.Fatalf("CF-Connecting-IP %q: %q, want %q", in, got, want)
		}
	}
}

func TestOneSourceCannotCrowdOutOthers(t *testing.T) {
	t.Run("one address", func(t *testing.T) {
		id := newIdentity(t)
		h := newHarness(t, []*identity.Identity{id}, nil)
		n := h.node(id)
		n.send(map[string]any{"v": 1, "pairing_until": time.Now().Add(5 * time.Minute).Unix()})
		eventually(t, "the pairing window is open", func() bool { return h.pairingWindow(id.ID()) != 0 })
		// unauthenticated sessions and pairings that go nowhere, until refused
		for i := range maxUnauthPerSource {
			query := ""
			if i%2 == 1 {
				query = "mode=pair"
			}
			h.client(id.ID(), query, "198.51.100.1")
			n.open()
		}
		refusedWith(t, h.client(id.ID(), "", "198.51.100.1"), CloseTooMany, "")
		refusedWith(t, h.client(id.ID(), "mode=pair", "198.51.100.1"), CloseTooMany, "")
		n.noOpen(100 * time.Millisecond)
		// a paired device elsewhere connects, a new device elsewhere pairs
		roundTrip(t, h.splice(n, "203.0.113.1"), "another address")
		h.client(id.ID(), "mode=pair", "203.0.113.2")
		if o := n.open(); o.Mode != "pairing" || o.Addr != "203.0.113.2" {
			t.Fatalf("a pairing from another address: %+v", o)
		}
	})
	t.Run("one IPv6 /64", func(t *testing.T) {
		id := newIdentity(t)
		h := newHarness(t, []*identity.Identity{id}, nil)
		n := h.node(id)
		for i := range maxUnauthPerSource {
			h.client(id.ID(), "", fmt.Sprintf("2001:db8:1:2::%x", i+1))
			if o := n.open(); o.Addr != "2001:db8:1:2::/64" {
				t.Fatalf("the node is told the /64: %+v", o)
			}
		}
		refusedWith(t, h.client(id.ID(), "", "2001:db8:1:2:ffff:ffff:ffff:ffff"), CloseTooMany, "")
		h.client(id.ID(), "", "2001:db8:1:3::1")
		if o := n.open(); o.Addr != "2001:db8:1:3::/64" {
			t.Fatalf("another /64: %+v", o)
		}
	})
	t.Run("IPv4 in IPv6", func(t *testing.T) {
		id := newIdentity(t)
		h := newHarness(t, []*identity.Identity{id}, nil)
		n := h.node(id)
		for range maxUnauthPerSource {
			h.client(id.ID(), "", "::ffff:198.51.100.1")
			if o := n.open(); o.Addr != "198.51.100.1" {
				t.Fatalf("the node is told the IPv4 address: %+v", o)
			}
		}
		refusedWith(t, h.client(id.ID(), "", "198.51.100.1"), CloseTooMany, "")
	})
	t.Run("no address", func(t *testing.T) {
		id := newIdentity(t)
		h := newHarness(t, []*identity.Identity{id}, nil)
		n := h.node(id)
		for range maxUnauthPerSource {
			h.client(id.ID(), "", "")
			if o := n.open(); o.Addr != "unknown" {
				t.Fatalf("no CF-Connecting-IP: %+v", o)
			}
		}
		refusedWith(t, h.client(id.ID(), "", ""), CloseTooMany, "")
		h.client(id.ID(), "", "203.0.113.1")
		n.open()
	})
	t.Run("one node's unauthenticated sessions", func(t *testing.T) {
		a, b := newIdentity(t), newIdentity(t)
		h := newHarness(t, []*identity.Identity{a, b}, nil)
		na, nb := h.node(a), h.node(b)
		for i := range maxUnauthPerNode {
			h.client(a.ID(), "", fmt.Sprintf("198.51.100.%d", i+1))
			na.open()
		}
		refusedWith(t, h.client(a.ID(), "", "203.0.113.1"), CloseTooMany, "")
		h.client(b.ID(), "", "203.0.113.1")
		nb.open()
	})
	t.Run("authenticated sessions leave the pools", func(t *testing.T) {
		id := newIdentity(t)
		h := newHarness(t, []*identity.Identity{id}, nil)
		n := h.node(id)
		var pairs []pair
		for range maxUnauthPerSource {
			pairs = append(pairs, h.splice(n, "198.51.100.1"))
		}
		refusedWith(t, h.client(id.ID(), "", "198.51.100.1"), CloseTooMany, "")
		n.send(map[string]any{"v": 1, "authed": pairs[0].open.Open})
		eventually(t, "the authed session left the address's pool", func() bool {
			c := h.client(id.ID(), "", "198.51.100.1")
			select {
			case <-n.opens:
				return true
			case <-time.After(100 * time.Millisecond):
				c.CloseNow()
				return false
			}
		})
		roundTrip(t, pairs[0], "authed")
	})
	t.Run("15 seconds to authenticate", func(t *testing.T) {
		id := newIdentity(t)
		h := newHarness(t, []*identity.Identity{id}, func(r *Relay) { r.t.auth = 500 * time.Millisecond })
		n := h.node(id)
		authed := h.splice(n, "198.51.100.1")
		n.send(map[string]any{"v": 1, "authed": authed.open.Open})
		idle := h.splice(n, "198.51.100.2")
		start := time.Now()
		clientEnded, nodeEnded := drain(idle.client), drain(idle.node)
		for _, ended := range []chan error{clientEnded, nodeEnded} {
			if code, _ := closedWith(t, ended); code != CloseTimeout {
				t.Fatalf("a session not authenticated in time: %d", code)
			}
		}
		if d := time.Since(start); d > 3*time.Second {
			t.Fatalf("closed after %v", d)
		}
		time.Sleep(500 * time.Millisecond)
		roundTrip(t, authed, "past the time to authenticate")
	})
	t.Run("new sessions per minute", func(t *testing.T) {
		id := newIdentity(t)
		var offset atomic.Int64
		start := time.Now()
		h := newHarness(t, []*identity.Identity{id}, func(r *Relay) {
			r.now = func() time.Time { return start.Add(time.Duration(offset.Load())) }
		})
		n := h.node(id)
		for range maxNewPerSource {
			p := h.splice(n, "198.51.100.1")
			n.send(map[string]any{"v": 1, "authed": p.open.Open})
			// only the rate may refuse the next client, not an authed the
			// relay has yet to read
			eventually(t, "the session is authenticated", func() bool { return h.r.counts().SessionsUnauth == 0 })
			p.client.CloseNow()
		}
		refusedWith(t, h.client(id.ID(), "", "198.51.100.1"), CloseTooMany, "")
		h.client(id.ID(), "", "203.0.113.1")
		n.open()
		offset.Store(int64(61 * time.Second))
		h.client(id.ID(), "", "198.51.100.1")
		n.open()
	})
	t.Run("authenticated sessions per node", func(t *testing.T) {
		id := newIdentity(t)
		h := newHarness(t, []*identity.Identity{id}, func(r *Relay) { r.l.nodeAuthed = 2 })
		n := h.node(id)
		var pairs []pair
		for i := range 3 {
			p := h.splice(n, fmt.Sprintf("198.51.100.%d", i+1))
			n.send(map[string]any{"v": 1, "authed": p.open.Open})
			pairs = append(pairs, p)
		}
		refusedWith(t, pairs[2].client, CloseTooMany, "")
		roundTrip(t, pairs[0], "within the pool")
	})
	t.Run("sessions in all", func(t *testing.T) {
		a, b := newIdentity(t), newIdentity(t)
		h := newHarness(t, []*identity.Identity{a, b}, func(r *Relay) { r.l.sessions = 3 })
		na, nb := h.node(a), h.node(b)
		for i := range 3 {
			h.client(a.ID(), "", fmt.Sprintf("198.51.100.%d", i+1))
			na.open()
		}
		refusedWith(t, h.client(b.ID(), "", "203.0.113.1"), CloseTooMany, "")
		nb.noOpen(100 * time.Millisecond)
	})
	t.Run("control connections", func(t *testing.T) {
		id := newIdentity(t)
		h := newHarness(t, []*identity.Identity{id}, func(r *Relay) { r.l.controlUnauth = maxControlPerSource + 2 })
		var held []*websocket.Conn
		// challenged opens a control connection from addr that does not
		// answer: true when the relay sent a challenge, false when it
		// refused the connection
		challenged := func(addr string) bool {
			t.Helper()
			ws, err := h.controlDial(addr, nil)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), within)
			defer cancel()
			if _, _, err := ws.Read(ctx); err != nil {
				if code, _ := closeOf(err); code != CloseTooMany {
					t.Fatalf("control connection from %s: %v", addr, err)
				}
				return false
			}
			held = append(held, ws)
			return true
		}
		for i := range maxControlPerSource {
			if !challenged("198.51.100.1") {
				t.Fatalf("control connection %d refused", i)
			}
		}
		if challenged("198.51.100.1") {
			t.Fatal("one address held more unauthenticated control connections than allowed")
		}
		if !challenged("198.51.100.2") || !challenged("198.51.100.3") {
			t.Fatal("another address was refused")
		}
		if challenged("198.51.100.4") {
			t.Fatal("more unauthenticated control connections than allowed in all")
		}
		held[0].CloseNow()
		eventually(t, "a closed control connection gives its slot back", func() bool { return challenged("198.51.100.4") })
		for _, ws := range held {
			ws.CloseNow()
		}
		eventually(t, "a node authenticates once there is room", func() bool {
			n, err := h.tryNode(id, "198.51.100.1", func(c string) any { return signChallenge(id, testHost, c) })
			if err == nil {
				n.ws.CloseNow()
			}
			return err == nil
		})
	})
}
