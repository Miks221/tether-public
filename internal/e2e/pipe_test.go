package e2e

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/identity"
)

// message is one message on a pipe.
type message struct {
	binary bool
	data   []byte
}

// closing is how a pipe was closed: by which end, with which code and
// reason.
type closing struct {
	by     int // the end that closed it first: 0 or 1
	code   int
	reason string
}

// pipeClosed is what reads and writes return once the pipe is closed.
type pipeClosed struct{ closing }

func (e *pipeClosed) Error() string {
	return fmt.Sprintf("pipe closed by end %d: %d %s", e.by, e.code, e.reason)
}

// pipe is an in-memory message connection between two ends, like a
// WebSocket: what one end writes the other reads, in order; a close shows
// at the other end once it has read what was written before it, and at
// once at the end that closed it.
type pipe struct {
	mu    sync.Mutex
	queue [2][]message // what each end has still to read
	sent  [2][]message // what each end wrote
	end   *closing
	wake  [2]chan struct{}
}

// pipeEnd is one end of a pipe: a Conn.
type pipeEnd struct {
	p    *pipe
	side int
}

func newPipe() (*pipeEnd, *pipeEnd) {
	p := &pipe{wake: [2]chan struct{}{make(chan struct{}, 1), make(chan struct{}, 1)}}
	return &pipeEnd{p, 0}, &pipeEnd{p, 1}
}

func (e *pipeEnd) Read(ctx context.Context) (bool, []byte, error) {
	for {
		e.p.mu.Lock()
		c := e.p.end
		if c != nil && c.by == e.side {
			e.p.mu.Unlock()
			return false, nil, &pipeClosed{*c}
		}
		if q := e.p.queue[e.side]; len(q) > 0 {
			e.p.queue[e.side] = q[1:]
			e.p.mu.Unlock()
			return q[0].binary, q[0].data, nil
		}
		if c != nil {
			e.p.mu.Unlock()
			return false, nil, &pipeClosed{*c}
		}
		wake := e.p.wake[e.side]
		e.p.mu.Unlock()
		select {
		case <-wake:
		case <-ctx.Done():
			return false, nil, ctx.Err()
		}
	}
}

func (e *pipeEnd) Write(_ context.Context, msg []byte) error { return e.send(message{true, msg}) }

// send writes m, binary or text.
func (e *pipeEnd) send(m message) error {
	e.p.mu.Lock()
	defer e.p.mu.Unlock()
	if e.p.end != nil {
		return &pipeClosed{*e.p.end}
	}
	m.data = append([]byte(nil), m.data...)
	other := 1 - e.side
	e.p.queue[other] = append(e.p.queue[other], m)
	e.p.sent[e.side] = append(e.p.sent[e.side], m)
	poke(e.p.wake[other])
	return nil
}

func (e *pipeEnd) Close(code int, reason string) error {
	e.p.mu.Lock()
	defer e.p.mu.Unlock()
	if e.p.end == nil {
		e.p.end = &closing{by: e.side, code: code, reason: reason}
		poke(e.p.wake[0])
		poke(e.p.wake[1])
	}
	return nil
}

func poke(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}

// closedHere returns the code this end closed the pipe with; false when the
// pipe is open or the other end closed it first.
func (e *pipeEnd) closedHere() (int, bool) {
	e.p.mu.Lock()
	defer e.p.mu.Unlock()
	if e.p.end == nil || e.p.end.by != e.side {
		return 0, false
	}
	return e.p.end.code, true
}

// written returns what this end has written.
func (e *pipeEnd) written() []message {
	e.p.mu.Lock()
	defer e.p.mu.Unlock()
	return append([]message(nil), e.p.sent[e.side]...)
}

// hook gets the i-th message of its way (counted from 0: C1 or N1) and
// returns what the relay passes on instead.
type hook func(r *relayStub, i int, m message) []message

// relayStub sits between a client's pipe and a node's pipe and passes the
// messages on through a hook per way, like a relay splicing two
// WebSockets (D1), one that may change, drop, repeat, hold back or make up
// messages: a malicious relay. A close of one leg closes the other with the
// same code and reason.
type relayStub struct {
	client, node *pipeEnd // the relay's ends of the two legs
	wg           sync.WaitGroup
}

func startRelay(client, node *pipeEnd, toNode, toClient hook) *relayStub {
	r := &relayStub{client: client, node: node}
	r.wg.Add(2)
	go r.pass(client, node, toNode)
	go r.pass(node, client, toClient)
	return r
}

func (r *relayStub) pass(from, to *pipeEnd, h hook) {
	defer r.wg.Done()
	for i := 0; ; i++ {
		binary, data, err := from.Read(context.Background())
		if err != nil {
			code, reason := 1001, "relay: leg lost"
			var pc *pipeClosed
			if errors.As(err, &pc) {
				code, reason = pc.code, pc.reason
			}
			_ = to.Close(code, reason)
			return
		}
		out := []message{{binary, data}}
		if h != nil {
			out = h(r, i, message{binary, data})
		}
		for _, m := range out {
			_ = to.send(m)
		}
	}
}

// cut closes both legs, as a relay that goes away does.
func (r *relayStub) cut() {
	_ = r.client.Close(1001, "relay: going away")
	_ = r.node.Close(1001, "relay: going away")
}

// at returns a hook that hands the i-th message to f and passes every other
// one on.
func at(i int, f func(m message) []message) hook {
	return func(_ *relayStub, j int, m message) []message {
		if j == i {
			return f(m)
		}
		return []message{m}
	}
}

// fixture is a node, another node, a device paired with both, and a
// stranger.
type fixture struct {
	node, other, device, stranger *identity.Identity
	lookups                       atomic.Int32 // C2s whose device a node looked up
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{}
	for _, p := range []**identity.Identity{&f.node, &f.other, &f.device, &f.stranger} {
		id, err := identity.Generate()
		if err != nil {
			t.Fatal(err)
		}
		*p = id
	}
	return f
}

// client is the device's side of a session with f.node.
func (f *fixture) client() Client {
	return Client{Mode: ModeSession, NodeID: f.node.ID(), NodeKey: f.node.Public(), Device: f.device}
}

// nodeSide is the side of a session of node id, whose roster holds the
// device.
func (f *fixture) nodeSide(id *identity.Identity) Node {
	return Node{Identity: id, Name: "laptop", Mode: ModeSession, Device: func(dev string) ed25519.PublicKey {
		f.lookups.Add(1)
		if dev == f.device.ID() {
			return f.device.Public()
		}
		return nil
	}}
}

// run is the outcome of one session through a relay stub: the client sends
// up, the node reads that many frames and sends down, the client reads
// that many.
type run struct {
	dialErr, acceptErr         error
	clientSession, nodeSession *Session
	nodeGot, clientGot         []string
	nodeErr, clientErr         error // the read that ended a side's frames early
	client, node               *pipeEnd
}

func converse(t *testing.T, c Client, n Node, toNode, toClient hook, up, down []string) *run {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	clientEnd, relayClient := newPipe()
	relayNode, nodeEnd := newPipe()
	relay := startRelay(relayClient, relayNode, toNode, toClient)
	r := &run{client: clientEnd, node: nodeEnd}
	done := make(chan struct{})
	go func() {
		defer close(done)
		s, err := Accept(ctx, nodeEnd, n)
		if r.acceptErr, r.nodeSession = err, s; err != nil {
			return
		}
		for range up {
			p, err := s.Read(ctx)
			if err != nil {
				r.nodeErr = err
				return
			}
			r.nodeGot = append(r.nodeGot, string(p))
		}
		for _, f := range down {
			if err := s.Write(ctx, []byte(f)); err != nil {
				return
			}
		}
	}()
	s, err := Dial(ctx, clientEnd, c)
	if r.dialErr, r.clientSession = err, s; err == nil {
		for _, f := range up {
			if err := s.Write(ctx, []byte(f)); err != nil {
				break
			}
		}
		for range down {
			p, err := s.Read(ctx)
			if err != nil {
				r.clientErr = err
				break
			}
			r.clientGot = append(r.clientGot, string(p))
		}
	}
	<-done
	if ctx.Err() != nil {
		t.Fatal("the session did not end in time")
	}
	_ = clientEnd.Close(1000, "")
	_ = nodeEnd.Close(1000, "")
	relay.wg.Wait()
	return r
}

// clientSent is what the client wrote: C1, then C2 and its frames.
func (r *run) clientSent() []message { return r.client.written() }
