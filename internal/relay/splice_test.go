package relay

import (
	"context"
	"fmt"
	"io"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Miks221/tether-public/internal/e2e"
	"github.com/Miks221/tether-public/internal/identity"
)

// pinged is a leg that counts the relay's pings and can stop answering
// them.
type pinged struct {
	pings atomic.Int32
	mute  atomic.Bool
}

func (p *pinged) options() *websocket.DialOptions {
	return &websocket.DialOptions{OnPingReceived: func(context.Context, []byte) bool {
		p.pings.Add(1)
		return !p.mute.Load()
	}}
}

// drain reads ws until it closes (pings are answered while a read is
// under way) and sends the error it closed with.
func drain(ws *websocket.Conn) chan error {
	out := make(chan error, 1)
	go func() {
		for {
			if _, _, err := ws.Read(context.Background()); err != nil {
				out <- err
				return
			}
		}
	}()
	return out
}

func closedWith(t *testing.T, ended chan error) (websocket.StatusCode, string) {
	t.Helper()
	select {
	case err := <-ended:
		return closeOf(err)
	case <-time.After(within):
		t.Fatal("still open")
	}
	return 0, ""
}

func TestRelayPingsBothLegs(t *testing.T) {
	id := newIdentity(t)
	h := newHarness(t, []*identity.Identity{id}, func(r *Relay) {
		r.t.pingEvery = 50 * time.Millisecond
		r.t.pingTimeout = 300 * time.Millisecond
	})
	n := h.node(id)
	var client, node pinged
	c := h.clientWith(id.ID(), "", "203.0.113.1", client.options())
	o := n.open()
	leg, _, err := h.callBackWith(o.Open, bearer(n.secret, o.Open), node.options())
	if err != nil {
		t.Fatal(err)
	}
	n.send(map[string]any{"v": 1, "authed": o.Open})
	clientEnded, nodeEnded := drain(c), drain(leg)
	eventually(t, "both legs and the control connection are pinged", func() bool {
		return client.pings.Load() >= 3 && node.pings.Load() >= 3 && n.pings.Load() >= 3
	})
	// a leg that stops answering ends the session, both legs with the same
	// code and reason
	client.mute.Store(true)
	if code, reason := closedWith(t, nodeEnded); code != websocket.StatusGoingAway || reason != reasonPing {
		t.Fatalf("the node's leg after the client stopped answering pings: %d %q", code, reason)
	}
	if code, _ := closedWith(t, clientEnded); code != websocket.StatusGoingAway {
		t.Fatalf("the client's leg: %d", code)
	}
	// so does a control connection
	n.mute.Store(true)
	if code, reason := n.closed(); code != websocket.StatusGoingAway || reason != reasonPing {
		t.Fatalf("the control connection after it stopped answering pings: %d %q", code, reason)
	}
}

// A leg that is sending a message is not pinged: its pong would wait behind
// the message (coder/websocket gives up on a pong after 5 seconds), and the
// message itself shows the leg is there.
func TestRelayHoldsPingsWhileALegSends(t *testing.T) {
	id := newIdentity(t)
	h := newHarness(t, []*identity.Identity{id}, func(r *Relay) {
		r.t.pingEvery = 50 * time.Millisecond
		r.t.pingTimeout = 200 * time.Millisecond
	})
	n := h.node(id)
	var client pinged
	c := h.clientWith(id.ID(), "", "203.0.113.1", client.options())
	o := n.open()
	leg := n.call(o.Open)
	n.send(map[string]any{"v": 1, "authed": o.Open})
	clientEnded := drain(c)
	started, got := make(chan struct{}), make(chan int64, 1)
	go func() {
		_, r, err := leg.Reader(context.Background())
		close(started)
		if err != nil {
			got <- -1
			return
		}
		m, _ := io.Copy(io.Discard, r)
		got <- m
	}()
	const pieces, piece = 24, 8 << 10
	sending := make(chan error, 1)
	go func() {
		w, err := c.Writer(context.Background(), websocket.MessageBinary)
		if err != nil {
			sending <- err
			return
		}
		for range pieces { // more than a second's worth of message, past several ping timeouts
			if _, err := w.Write(make([]byte, piece)); err != nil {
				sending <- err
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		sending <- w.Close()
	}()
	// the relay is reading the client's message once the node's leg has it;
	// a ping sent just before that has been answered a moment later
	<-started
	time.Sleep(100 * time.Millisecond)
	client.mute.Store(true)
	if err := <-sending; err != nil {
		t.Fatalf("the session ended while the client was sending: %v", err)
	}
	if m := <-got; m != pieces*piece {
		t.Fatalf("the node got %d bytes of the message", m)
	}
	// once the message is through, the muted leg is pinged again and ends
	if code, reason := closedWith(t, clientEnded); code != websocket.StatusGoingAway || reason != reasonPing {
		t.Fatalf("the muted client after its message: %d %q", code, reason)
	}
}

// liveHeap is the bytes of live heap objects in this process.
func liveHeap() uint64 {
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.HeapAlloc
}

// patterned checks that a stream is chunk repeated and counts its bytes,
// also into progress when it is set.
type patterned struct {
	chunk    []byte
	n        int64
	bad      bool
	progress *atomic.Int64
}

func (p *patterned) Write(b []byte) (int, error) {
	for i, c := range b {
		if c != p.chunk[(p.n+int64(i))%int64(len(p.chunk))] {
			p.bad = true
		}
	}
	p.n += int64(len(b))
	if p.progress != nil {
		p.progress.Store(p.n)
	}
	return len(b), nil
}

func TestRelayStreamsLargeMessagesWithoutBuffering(t *testing.T) {
	const streams, size = 8, e2e.MaxNodeFrame // a page of history each
	const half = size / 2
	// The bound on what the relay may hold while 8 messages of 16 MiB are
	// under way: a relay that held them until they are complete would hold
	// the 8 MiB sent of each when they pause halfway; one that streams them
	// holds a 32 KiB buffer per direction of a session and what
	// coder/websocket keeps per connection, together well under 1 MiB here.
	// 8 MiB, all eight halves' worth of one of them, leaves room for the
	// test's own goroutines and still fails a relay that holds even one.
	const bound = half
	id := newIdentity(t)
	h := newHarness(t, []*identity.Identity{id}, nil)
	n := h.node(id)
	pairs := make([]pair, streams)
	for i := range pairs {
		pairs[i] = h.splice(n, fmt.Sprintf("203.0.113.%d", i+1))
		n.send(map[string]any{"v": 1, "authed": pairs[i].open.Open})
	}
	chunk := make([]byte, 32<<10)
	for i := range chunk {
		chunk[i] = byte(i % 251)
	}
	base := liveHeap()
	// each node sends half of its message, waits, then sends the rest
	release := make(chan struct{})
	senders := make(chan error, streams)
	for _, p := range pairs {
		go func() {
			w, err := p.node.Writer(context.Background(), websocket.MessageBinary)
			if err != nil {
				senders <- err
				return
			}
			for m := 0; m < size; m += len(chunk) {
				if m == half {
					<-release
				}
				if _, err := w.Write(chunk); err != nil {
					senders <- err
					return
				}
			}
			senders <- w.Close()
		}()
	}
	received := make([]atomic.Int64, streams)
	results := make(chan *patterned, streams)
	for i, p := range pairs {
		go func() {
			out := &patterned{chunk: chunk, progress: &received[i]}
			typ, r, err := p.client.Reader(context.Background())
			if err != nil || typ != websocket.MessageBinary {
				out.bad = true
				results <- out
				return
			}
			if _, err := io.CopyBuffer(out, r, make([]byte, 32<<10)); err != nil {
				out.bad = true
			}
			results <- out
		}()
	}
	// streamed, what the nodes sent of their messages reaches the clients
	// while the messages are not complete; held, none of it would
	deadline := time.Now().Add(10 * time.Second)
	for i := range received {
		for received[i].Load() < half-(1<<20) {
			if time.Now().After(deadline) {
				t.Fatalf("a client got %d KiB of a message whose first 8 MiB were sent, the live heap grew by %d MiB: the relay holds messages back",
					received[i].Load()>>10, (int64(liveHeap())-int64(base))>>20)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	peak := liveHeap()
	close(release)
	var mu sync.Mutex
	stop := make(chan struct{})
	sampled := make(chan struct{})
	go func() {
		defer close(sampled)
		for {
			select {
			case <-stop:
				return
			case <-time.After(100 * time.Millisecond):
				live := liveHeap()
				mu.Lock()
				peak = max(peak, live)
				mu.Unlock()
			}
		}
	}()
	for range streams {
		select {
		case out := <-results:
			if out.bad || out.n != size {
				t.Fatalf("a client got %d bytes, intact: %v", out.n, !out.bad)
			}
		case <-time.After(60 * time.Second):
			t.Fatal("the messages did not arrive")
		}
	}
	close(stop)
	<-sampled
	for range streams {
		if err := <-senders; err != nil {
			t.Fatalf("sender: %v", err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	grew := int64(peak) - int64(base)
	t.Logf("live heap grew by %d KiB at most (bound %d KiB)", grew>>10, bound>>10)
	if grew > bound {
		t.Fatalf("the relay held %d MiB while 8 messages of 16 MiB were under way: it must stream them", grew>>20)
	}
}

func TestRelayReadLimitsMatchTheE2EFrames(t *testing.T) {
	if MaxClientMessage != e2e.MaxClientMessage || MaxNodeMessage != e2e.MaxNodeMessage {
		t.Fatalf("read limits %d and %d, the end-to-end layer's %d and %d", MaxClientMessage, MaxNodeMessage, e2e.MaxClientMessage, e2e.MaxNodeMessage)
	}
	id := newIdentity(t)
	h := newHarness(t, []*identity.Identity{id}, nil)
	n := h.node(id)
	// stream sends a message of size bytes from one leg and returns what the
	// other leg read of it, or the error it closed with
	stream := func(from, to *websocket.Conn, size int) (int64, error) {
		go func() {
			w, err := from.Writer(context.Background(), websocket.MessageBinary)
			if err != nil {
				return
			}
			piece := make([]byte, 64<<10)
			for left := size; left > 0; left -= len(piece) {
				if _, err := w.Write(piece[:min(left, len(piece))]); err != nil {
					return
				}
			}
			_ = w.Close()
		}()
		_, r, err := to.Reader(context.Background())
		if err != nil {
			return 0, err
		}
		return io.Copy(io.Discard, r)
	}
	p := h.splice(n, "203.0.113.1")
	if got, err := stream(p.client, p.node, MaxClientMessage); err != nil || got != MaxClientMessage {
		t.Fatalf("a client's message at its limit: %d %v", got, err)
	}
	if got, err := stream(p.node, p.client, MaxNodeMessage); err != nil || got != MaxNodeMessage {
		t.Fatalf("a node's message at its limit: %d %v", got, err)
	}
	roundTrip(t, p, "after messages at the limits")
	q := h.splice(n, "203.0.113.2")
	_, err := stream(q.node, q.client, MaxNodeMessage+1)
	if code, _ := closeOf(err); code != websocket.StatusMessageTooBig {
		t.Fatalf("a node's message one byte over: %v", err)
	}
	if code, _ := readClose(t, q.node); code != websocket.StatusMessageTooBig {
		t.Fatalf("the node's leg of an oversized message: %d", code)
	}
}
