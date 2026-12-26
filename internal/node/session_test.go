package node

// The session layer on a transport in memory: what a relay session relies
// on (a device its transport authenticated, the wait for a verified request
// from where the transport says) and what every session keeps (a revoked
// device's session ends at the next event or ping).

import (
	"context"
	"encoding/json"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/identity"
	"github.com/Miks221/tether-public/internal/protocol"
)

// memTransport is a session transport in memory; the test plays the
// client. Close keeps the code and reason a WebSocket close frame would
// carry to the client.
type memTransport struct {
	toNode   chan []byte
	toClient chan []byte
	pings    atomic.Int32

	once   sync.Once
	done   chan struct{}
	code   websocket.StatusCode // set before done is closed
	reason string
}

var _ transport = (*memTransport)(nil)

func newMemTransport() *memTransport {
	return &memTransport{toNode: make(chan []byte, 16), toClient: make(chan []byte, 256), done: make(chan struct{})}
}

func (m *memTransport) Read(ctx context.Context) ([]byte, error) {
	select {
	case frame := <-m.toNode:
		return frame, nil
	case <-m.done:
		return nil, net.ErrClosed
	case <-ctx.Done():
		m.CloseNow() // as a WebSocket does when a read's context ends
		return nil, ctx.Err()
	}
}

func (m *memTransport) Write(ctx context.Context, frame []byte) error {
	select {
	case <-m.done:
		return net.ErrClosed
	default:
	}
	select {
	case m.toClient <- frame:
		return nil
	case <-m.done:
		return net.ErrClosed
	case <-ctx.Done():
		m.CloseNow()
		return ctx.Err()
	}
}

func (m *memTransport) Ping(context.Context) error {
	select {
	case <-m.done:
		return net.ErrClosed
	default:
	}
	m.pings.Add(1)
	return nil
}

func (m *memTransport) Close(code websocket.StatusCode, reason string) { m.end(code, reason) }

func (m *memTransport) CloseNow() { m.end(websocket.StatusAbnormalClosure, "") }

func (m *memTransport) end(code websocket.StatusCode, reason string) {
	m.once.Do(func() {
		m.code, m.reason = code, reason
		close(m.done)
	})
}

// send writes v to the session as the client.
func (m *memTransport) send(t *testing.T, v any) {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case m.toNode <- raw:
	case <-m.done:
		t.Fatalf("the session ended before %s", raw)
	}
}

// next returns the next frame the session wrote, waiting up to limit;
// false once the session ended and every frame it wrote before was read.
func (m *memTransport) next(t *testing.T, limit time.Duration) (map[string]json.RawMessage, bool) {
	t.Helper()
	decode := func(raw []byte) map[string]json.RawMessage {
		var f map[string]json.RawMessage
		if err := json.Unmarshal(raw, &f); err != nil {
			t.Fatalf("frame %q: %v", raw, err)
		}
		return f
	}
	select {
	case raw := <-m.toClient:
		return decode(raw), true
	case <-m.done:
	case <-time.After(limit):
		t.Fatalf("no frame from the session within %v", limit)
	}
	select {
	case raw := <-m.toClient:
		return decode(raw), true
	default:
		return nil, false
	}
}

// do sends req and returns its response; other frames are dropped.
func (m *memTransport) do(t *testing.T, req protocol.Request) protocol.Response {
	t.Helper()
	m.send(t, req)
	for {
		f, ok := m.next(t, 5*time.Second)
		if !ok {
			t.Fatalf("the session ended without answering %s", req.Action)
		}
		if string(f["kind"]) != `"res"` {
			continue
		}
		var res protocol.Response
		raw, _ := json.Marshal(f)
		_ = json.Unmarshal(raw, &res)
		if res.ID == req.ID {
			return res
		}
	}
}

// ended waits up to limit for the session to end and returns its close code
// and reason with the frames it wrote that were not read yet.
func (m *memTransport) ended(t *testing.T, limit time.Duration) (websocket.StatusCode, string, []string) {
	t.Helper()
	select {
	case <-m.done:
	case <-time.After(limit):
		t.Fatalf("the session is still open after %v", limit)
	}
	var rest []string
	for {
		select {
		case raw := <-m.toClient:
			rest = append(rest, string(raw))
		default:
			return m.code, m.reason, rest
		}
	}
}

// startSession runs a session on a memTransport as an entry does: a slot
// first, which the session gives back when it ends; then the hellos, the
// test playing the client.
func startSession(t *testing.T, n *Node, spec sessionSpec) *memTransport {
	t.Helper()
	if ok, why := n.rem.limits.admit(peerKey(spec.entry, spec.source)); !ok {
		t.Fatalf("no slot: %s", why)
	}
	m := newMemTransport()
	done := make(chan struct{})
	go func() {
		defer close(done)
		n.rem.serveSession(m, spec)
	}()
	t.Cleanup(func() {
		m.CloseNow()
		<-done
	})
	m.send(t, protocol.Hello{Kind: protocol.KindHello, Versions: []int{protocol.Version}, Software: "test"})
	if f, ok := m.next(t, 5*time.Second); !ok || string(f["kind"]) != `"hello"` || string(f["node"]) != `"`+n.rem.self+`"` {
		t.Fatalf("node hello: %v", f)
	}
	return m
}

// rosterDevice adds a new identity to n's roster with the default grants,
// as pairing does.
func rosterDevice(t *testing.T, n *Node) *identity.Identity {
	t.Helper()
	id, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := n.rem.roster.Add("test device", id.Public(), capability.DefaultSet(), time.Now()); err != nil {
		t.Fatal(err)
	}
	return id
}

// slots is what n's limits count: sessions in all, and those without a
// verified request yet.
func slots(n *Node) (total, unverified int) {
	n.rem.limits.mu.Lock()
	defer n.rem.limits.mu.Unlock()
	return n.rem.limits.total, n.rem.limits.unverified
}

// A session whose transport authenticated its device (a relay session past
// its end-to-end handshake) is that device's from the start: it leaves the
// unverified counts at once, and a request another device signed, even a
// paired one, is refused and ends the session. A session bound by its first
// verified request (the tailnet entry's) refuses such a request and stays.
func TestSessionBoundByItsTransportEndsOnAnotherDevice(t *testing.T) {
	n, logs := startBridgeNodeLogs(t)
	phone, other := rosterDevice(t, n), rosterDevice(t, n)
	hook(t, n, "afterAgentThought", `{"conversation_id":"c1","generation_id":"g1","text":"t"}`) // a send would queue

	m := startSession(t, n, sessionSpec{entry: "memory", source: "client-1", device: phone.ID()})
	if total, unverified := slots(n); total != 1 || unverified != 0 {
		t.Fatalf("a session bound by its transport counts %d in all, %d unverified", total, unverified)
	}
	if res := m.do(t, signed(n, phone, "cursor.status", `{}`)); !res.OK {
		t.Fatalf("the session's device: %+v", res)
	}
	refused(t, m.do(t, signed(n, other, "conversation.send", `{"id":"c1","text":"from another device"}`)))
	if code, reason, _ := m.ended(t, 3*time.Second); code != websocket.StatusPolicyViolation || reason != "device mismatch" {
		t.Fatalf("closed with %d %q", code, reason)
	}
	if !strings.Contains(logs.String(), `"reason":"device-mismatch"`) {
		t.Fatalf("log: %s", logs.String())
	}
	if got := queueTexts(t, n, "c1"); got != "" {
		t.Fatalf("the other device's request ran: queue %q", got)
	}
	waitFor(t, 3*time.Second, func() bool { total, _ := slots(n); return total == 0 })

	m = startSession(t, n, sessionSpec{entry: "memory", source: "client-2"})
	if total, unverified := slots(n); total != 1 || unverified != 1 {
		t.Fatalf("a session without a verified request counts %d in all, %d unverified", total, unverified)
	}
	if res := m.do(t, signed(n, phone, "cursor.status", `{}`)); !res.OK {
		t.Fatalf("first request: %+v", res)
	}
	refused(t, m.do(t, signed(n, other, "cursor.status", `{}`)))
	if res := m.do(t, signed(n, phone, "cursor.status", `{}`)); !res.OK {
		t.Fatalf("after another device's request: %+v", res)
	}
}

// A device that leaves the roster loses its session at the next event,
// before the event goes out, or at the next ping when no event comes: on a
// session its first verified request bound and on one its transport bound.
func TestSessionOfARevokedDeviceEndsAtTheNextEventOrPing(t *testing.T) {
	t.Run("event", func(t *testing.T) {
		n, logs := startBridgeNodeLogs(t)
		n.remotePing = time.Hour // only the event can end it
		phone := rosterDevice(t, n)
		m := startSession(t, n, sessionSpec{entry: "memory", source: "client-1"})
		if res := m.do(t, signed(n, phone, "conversation.subscribe", `{"id":"c1","on":true}`)); !res.OK {
			t.Fatalf("subscribe: %+v", res)
		}
		hook(t, n, "afterAgentThought", `{"conversation_id":"c1","text":"before the revoke"}`)
		for {
			f, ok := m.next(t, 3*time.Second)
			if !ok {
				t.Fatal("the session ended before the revoke")
			}
			if strings.Contains(string(f["data"]), "before the revoke") {
				break
			}
		}
		if err := n.rem.roster.Revoke(phone.ID()); err != nil {
			t.Fatal(err)
		}
		const canary = "EVENT-AFTER-THE-REVOKE"
		hook(t, n, "afterAgentThought", `{"conversation_id":"c1","text":"`+canary+`"}`)
		code, reason, rest := m.ended(t, 3*time.Second)
		if code != websocket.StatusPolicyViolation || reason != "device revoked" {
			t.Fatalf("closed with %d %q", code, reason)
		}
		for _, f := range rest {
			if strings.Contains(f, canary) {
				t.Fatal("an event reached the revoked device")
			}
		}
		if p := m.pings.Load(); p != 0 {
			t.Fatalf("%d pings", p)
		}
		if !strings.Contains(logs.String(), `"reason":"device-revoked"`) {
			t.Fatalf("log: %s", logs.String())
		}
	})
	t.Run("ping", func(t *testing.T) {
		n, logs := startBridgeNodeLogs(t)
		n.remotePing = 20 * time.Millisecond
		phone := rosterDevice(t, n)
		m := startSession(t, n, sessionSpec{entry: "memory", source: "client-1", device: phone.ID()})
		waitFor(t, 3*time.Second, func() bool { return m.pings.Load() >= 2 }) // a paired device's session is pinged
		if err := n.rem.roster.Revoke(phone.ID()); err != nil {
			t.Fatal(err)
		}
		if code, reason, _ := m.ended(t, 3*time.Second); code != websocket.StatusPolicyViolation || reason != "device revoked" {
			t.Fatalf("closed with %d %q", code, reason)
		}
		if !strings.Contains(logs.String(), `"reason":"device-revoked"`) {
			t.Fatalf("log: %s", logs.String())
		}
	})
}

// The wait for a verified request runs from where the transport says (a
// relay session: the end of its end-to-end handshake, before the hellos),
// and a session whose transport authenticated its device still needs one.
func TestSessionWaitsForAVerifiedRequestFromWhereItsTransportSays(t *testing.T) {
	n, logs := startBridgeNodeLogs(t)
	n.remoteIdle = 2 * time.Second
	phone := rosterDevice(t, n)
	m := startSession(t, n, sessionSpec{entry: "memory", source: "client-1", device: phone.ID(), idleFrom: n.now().Add(-1800 * time.Millisecond)})
	if code, reason, _ := m.ended(t, time.Second); code != websocket.StatusPolicyViolation || reason != "no verified request" {
		t.Fatalf("closed with %d %q", code, reason)
	}
	if !strings.Contains(logs.String(), `"reason":"no-verified-request"`) {
		t.Fatalf("log: %s", logs.String())
	}

	m = startSession(t, n, sessionSpec{entry: "memory", source: "client-1", device: phone.ID(), idleFrom: n.now()})
	if res := m.do(t, signed(n, phone, "cursor.status", `{}`)); !res.OK {
		t.Fatalf("verified request: %+v", res)
	}
	time.Sleep(n.remoteIdle + 300*time.Millisecond)
	if res := m.do(t, signed(n, phone, "cursor.status", `{}`)); !res.OK {
		t.Fatalf("past the wait: %+v", res)
	}
}
