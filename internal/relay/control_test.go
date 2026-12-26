package relay

import (
	"context"
	"encoding/base64"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Miks221/tether-public/internal/identity"
)

func TestUnlistedNodeIsRefused(t *testing.T) {
	listed, stranger := newIdentity(t), newIdentity(t)
	h := newHarness(t, []*identity.Identity{listed}, nil)
	// the stranger signs correctly, but the roster does not list it
	_, err := h.tryNode(stranger, "198.51.100.9", func(c string) any { return signChallenge(stranger, testHost, c) })
	if code, _ := closeOf(err); code != CloseAuth {
		t.Fatalf("an unlisted node: %v", err)
	}
	// it gets no session: its clients are told it is offline, exactly as for
	// a listed node that is not connected
	for _, id := range []string{stranger.ID(), listed.ID(), "dev_AAAAAAAAAAAAAAAAAAAAAAAA", "not-a-node"} {
		refusedWith(t, h.client(id, "", "203.0.113.1"), CloseOffline, "node-offline")
	}
	n := h.node(listed)
	refusedWith(t, h.client(stranger.ID(), "", "203.0.113.1"), CloseOffline, "node-offline")
	n.noOpen(100 * time.Millisecond)
}

func TestNodeAuthenticationIsChecked(t *testing.T) {
	id, other := newIdentity(t), newIdentity(t)
	h := newHarness(t, []*identity.Identity{id, other}, func(r *Relay) { r.t.control = time.Second })
	sig := func(m map[string]any, f func(string) string) map[string]any {
		m["sig"] = f(m["sig"].(string))
		return m
	}
	cases := map[string]struct {
		answer func(challenge string) any
		code   websocket.StatusCode
	}{
		"another host": {func(c string) any { return signChallenge(id, "other.example.com", c) }, CloseAuth},
		"another challenge": {func(c string) any {
			return signChallenge(id, testHost, strings.Repeat("0", 64))
		}, CloseAuth},
		"another node's key": {func(c string) any {
			m := signChallenge(id, testHost, c)
			m["pub"] = identity.EncodePublic(other.Public())
			return m
		}, CloseAuth},
		"another node's id": {func(c string) any {
			m := signChallenge(id, testHost, c)
			m["node"] = other.ID()
			return m
		}, CloseAuth},
		"signed by another node": {func(c string) any {
			m := signChallenge(other, testHost, c)
			m["node"], m["pub"] = id.ID(), identity.EncodePublic(id.Public())
			return m
		}, CloseAuth},
		"bad signature": {func(c string) any {
			return sig(signChallenge(id, testHost, c), func(s string) string {
				raw, _ := base64.StdEncoding.DecodeString(s)
				raw[0] ^= 1
				return base64.StdEncoding.EncodeToString(raw)
			})
		}, CloseAuth},
		"signature not base64": {func(c string) any {
			return sig(signChallenge(id, testHost, c), func(string) string { return "%%%" })
		}, CloseAuth},
		"no signature": {func(c string) any {
			m := signChallenge(id, testHost, c)
			delete(m, "sig")
			return m
		}, CloseAuth},
		"other version": {func(c string) any {
			m := signChallenge(id, testHost, c)
			m["v"] = 2
			return m
		}, CloseVersion},
		"no version": {func(c string) any {
			m := signChallenge(id, testHost, c)
			delete(m, "v")
			return m
		}, CloseVersion},
		"not json": {func(string) any { return "not an object" }, CloseProtocol},
	}
	for name, c := range cases {
		_, err := h.tryNode(id, "198.51.100.9", c.answer)
		if code, _ := closeOf(err); code != c.code {
			t.Fatalf("%s: %v, want %d", name, err, c.code)
		}
	}
	// no answer at all: closed when the handshake's time is up
	ws, err := h.controlDial("198.51.100.9", nil)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	refusedWith(t, ws, CloseTimeout, "")
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("the handshake's timeout took %v", d)
	}
	// unknown members are ignored; the right answer is taken
	n, err := h.tryNode(id, "198.51.100.9", func(c string) any {
		m := signChallenge(id, testHost, c)
		m["later"] = "ignored"
		return m
	})
	if err != nil {
		t.Fatalf("the right answer with an unknown member: %v", err)
	}
	roundTrip(t, h.splice(n, "203.0.113.1"), "after authentication")
}

func TestDefaultTimingsAndLimits(t *testing.T) {
	r, err := New(validConfig(t), Options{})
	if err != nil {
		t.Fatal(err)
	}
	if r.t.control != 10*time.Second || r.t.callback != 10*time.Second || r.t.auth != 15*time.Second ||
		r.t.pingEvery != 30*time.Second || r.t.roster != 2*time.Second {
		t.Fatalf("timings: %+v", r.t)
	}
	if r.l.sourceUnauth != 4 || r.l.sourceRate != 20 || r.l.nodeUnauth != 8 || r.l.nodeAuthed != 32 || r.l.sessions != 512 {
		t.Fatalf("limits: %+v", r.l)
	}
}

func TestNewControlConnectionReplacesTheOld(t *testing.T) {
	id := newIdentity(t)
	h := newHarness(t, []*identity.Identity{id}, nil)
	old := h.node(id)
	spliced := h.splice(old, "203.0.113.1")
	waiting := h.client(id.ID(), "", "203.0.113.2")
	sid := old.open().Open
	fresh := h.node(id)
	// the old connection's session numbers that were not called back are
	// void at once, not only once its close handshake is over
	start := time.Now()
	refusedWith(t, waiting, CloseOffline, "node-offline")
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("the waiting client learnt after %v", d)
	}
	if code, reason := old.closed(); code != websocket.StatusNormalClosure || !strings.Contains(reason, "replaced") {
		t.Fatalf("the old control connection: %d %q", code, reason)
	}
	for _, secret := range [][]byte{old.secret, fresh.secret} {
		if _, status, err := h.callBack(sid, bearer(secret, sid)); err == nil || status != 401 {
			t.Fatalf("a void session number was called back: HTTP %d %v", status, err)
		}
	}
	// a spliced session is not touched
	roundTrip(t, spliced, "after the replacement")
	// the new connection's session numbers take only its own secret
	c := h.client(id.ID(), "", "203.0.113.3")
	o := fresh.open()
	if _, status, err := h.callBack(o.Open, bearer(old.secret, o.Open)); err == nil || status != 401 {
		t.Fatalf("the old secret called back a new session: HTTP %d %v", status, err)
	}
	roundTrip(t, pair{client: c, node: fresh.call(o.Open), open: o}, "on the new connection")
}

func TestPairingModeOutsideTheWindowIsRefused(t *testing.T) {
	id := newIdentity(t)
	now := time.Now()
	h := newHarness(t, []*identity.Identity{id}, nil)
	n := h.node(id)
	refused := func(what string) {
		t.Helper()
		refusedWith(t, h.client(id.ID(), "mode=pair", "203.0.113.1"), CloseAuth, "")
		n.noOpen(100 * time.Millisecond)
	}
	refused("no window")
	window := func(until int64) {
		t.Helper()
		n.send(map[string]any{"v": 1, "pairing_until": until})
		eventually(t, "the relay has the pairing window", func() bool { return h.pairingWindow(id.ID()) == until })
	}
	window(now.Add(5 * time.Minute).Unix())
	c := h.client(id.ID(), "mode=pair", "203.0.113.1")
	if o := n.open(); o.Mode != "pairing" || o.Addr != "203.0.113.1" || o.V != 1 || len(o.Open) != 32 {
		t.Fatalf("open of a pairing session: %+v", o)
	}
	c.CloseNow()
	window(0)
	refused("window closed")
	window(now.Add(-time.Second).Unix())
	refused("window past")
	// sessions do not need a window
	h.client(id.ID(), "", "203.0.113.1")
	if o := n.open(); o.Mode != "session" {
		t.Fatalf("open of a session: %+v", o)
	}
	// and a mode the relay does not know is refused
	refusedWith(t, h.client(id.ID(), "mode=other", "203.0.113.1"), CloseProtocol, "")
	n.noOpen(100 * time.Millisecond)
}

func TestControlMessagesAfterAuthentication(t *testing.T) {
	id := newIdentity(t)
	h := newHarness(t, []*identity.Identity{id}, nil)
	n := h.node(id)
	// unknown members and messages are ignored
	n.send(map[string]any{"v": 1, "later": true})
	n.send(map[string]any{"v": 1, "authed": "0123456789abcdef0123456789abcdef"})
	roundTrip(t, h.splice(n, "203.0.113.1"), "after unknown members")
	ctx, cancel := context.WithTimeout(context.Background(), within)
	defer cancel()
	cases := []struct {
		name string
		typ  websocket.MessageType
		msg  string
		code websocket.StatusCode
	}{
		{"other version", websocket.MessageText, `{"v":2,"pairing_until":0}`, CloseVersion},
		{"no version", websocket.MessageText, `{"pairing_until":0}`, CloseVersion},
		{"not json", websocket.MessageText, `pairing`, CloseProtocol},
		{"binary", websocket.MessageBinary, `{"v":1}`, CloseProtocol},
		{"bad pairing_until", websocket.MessageText, `{"v":1,"pairing_until":"soon"}`, CloseProtocol},
		{"negative pairing_until", websocket.MessageText, `{"v":1,"pairing_until":-1}`, CloseProtocol},
		{"bad authed", websocket.MessageText, `{"v":1,"authed":7}`, CloseProtocol},
		{"too long", websocket.MessageText, `{"v":1,"pad":"` + strings.Repeat("x", 8<<10) + `"}`, websocket.StatusMessageTooBig},
	}
	for _, c := range cases {
		n := h.node(id)
		if err := n.ws.Write(ctx, c.typ, []byte(c.msg)); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		code, reason := n.closed()
		if code == -1 && c.code == websocket.StatusMessageTooBig && runtime.GOOS == "windows" {
			// Windows resets a connection closed with data unread, and the
			// reset drops the close frame the node had not read yet
			eventually(t, "the node is cut", func() bool { return h.r.counts().NodesConnected == 0 })
			continue
		}
		if code != c.code {
			t.Fatalf("%s: closed with %d %q, want %d", c.name, code, reason, c.code)
		}
	}
}
