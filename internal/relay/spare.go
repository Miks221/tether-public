package relay

// Spare connections. A node may keep a couple of connections open to the
// relay ahead of any client (/relay/v1/node/spare/<node id>), proved with
// the control secret as a call back is. A client's session takes one when
// there is one: the relay writes the open on it and splices it, so the
// client does not wait for the node to dial back (a TLS and a WebSocket
// handshake, a few round trips). Without a spare, or when the spare turns
// out to be dead as the open is written, the session is opened on the
// control connection as before.
//
// A spare is idle: the relay pings it and reads nothing from it but what
// the node's own connection layer answers, so a node that speaks before it
// was opened is closed. Once a session took it, the goroutine that waits
// on it is the one that reads the node's leg for the session.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"time"

	"github.com/coder/websocket"

	"github.com/Miks221/tether-public/internal/protocol"
)

// spare is a node's spare connection.
type spare struct {
	ws   *websocket.Conn
	ctl  *control // the control connection it was made for
	node string

	taken    chan struct{}      // closed when a session picked it (its pings stop)
	handoff  chan [2]*spliceLeg // the session's legs: the node's, then the client's
	finished chan struct{}      // closed when its goroutine is done

	// r.mu
	gone bool     // it ended, or was closed by the relay
	live bool     // a session took it and the open was written
	s    *session // that session
}

// heldMessage is a message a reader was handed but did not read yet.
type heldMessage struct {
	typ websocket.MessageType
	rd  io.Reader
}

// validSpare checks a spare's Authorization header: "Bearer " and the hex
// HMAC-SHA256 of PrefixRelaySpare ‖ node id under the control secret.
func validSpare(secret []byte, node, authorization string) bool {
	return validMAC(secret, protocol.PrefixRelaySpare, node, authorization)
}

// serveSpare serves a node's spare connection: the node's control
// connection must be there and its Authorization the HMAC of the node's id
// under that connection's secret. Anything else is refused with 401 before
// the upgrade, a node that has its spares already with 429.
func (r *Relay) serveSpare(w http.ResponseWriter, req *http.Request, node string) {
	r.mu.Lock()
	n := r.nodes[node]
	var ctl *control
	if n != nil && n.ctl != nil && !n.ctl.ended() {
		ctl = n.ctl
	}
	ok := validNodeID(node) && ctl != nil && !r.closing && validSpare(ctl.secret, node, req.Header.Get("Authorization"))
	full := ok && len(n.spares) >= r.l.nodeSpares
	r.mu.Unlock()
	if !ok {
		r.refused("spare refused", "spare-unproven", "addr", clientAddr(req))
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if full {
		http.Error(w, "too many spares", http.StatusTooManyRequests)
		return
	}
	ws, err := websocket.Accept(w, req, acceptOptions)
	if err != nil {
		return
	}
	ws.SetReadLimit(MaxNodeMessage)
	if !r.track() {
		_ = ws.Close(websocket.StatusGoingAway, reasonShutdown)
		return
	}
	defer r.wg.Done()
	sp := &spare{ws: ws, ctl: ctl, node: node, taken: make(chan struct{}), handoff: make(chan [2]*spliceLeg, 1), finished: make(chan struct{})}
	r.mu.Lock()
	n = r.nodes[node]
	if r.closing || n == nil || n.ctl != ctl || ctl.ended() || len(n.spares) >= r.l.nodeSpares {
		r.mu.Unlock()
		_ = ws.Close(websocket.StatusCode(CloseOffline), reasonOffline)
		return
	}
	n.spares = append(n.spares, sp)
	r.mu.Unlock()
	defer close(sp.finished)
	go sp.keepAlive(r)
	sp.run(r)
}

// run reads the spare until it ends or its session ends. The first thing
// a node says on it may come only after the open was written to it.
func (sp *spare) run(r *Relay) {
	typ, rd, err := sp.ws.Reader(context.Background())
	r.mu.Lock()
	s, live := sp.s, sp.live
	if err != nil || !live {
		sp.gone = true
		r.removeSpareLocked(sp)
	}
	r.mu.Unlock()
	if err != nil {
		if live {
			code, reason := closeFor(err)
			r.end(s, code, reason)
		}
		_ = sp.ws.CloseNow()
		return
	}
	if !live {
		_ = sp.ws.Close(CloseProtocol, reasonProtocol)
		return
	}
	legs := <-sp.handoff
	s.pass(r, legs[0], legs[1], &s.down, &heldMessage{typ, rd})
}

// keepAlive pings the spare until a session takes it or it ends; a ping
// without its pong in r.t.pingTimeout closes it.
func (sp *spare) keepAlive(r *Relay) {
	t := time.NewTicker(r.t.pingEvery)
	defer t.Stop()
	for {
		select {
		case <-sp.finished:
			return
		case <-sp.taken:
			return
		case <-t.C:
			if !ping(sp.ws, r.t.pingTimeout) {
				_ = sp.ws.CloseNow()
				return
			}
		}
	}
}

// openOnSpare gives s one of its node's spares, if there is a live one,
// and writes the open on it; true when that took the place of the open on
// the control connection. A spare that cannot be written is closed and the
// next one tried.
func (r *Relay) openOnSpare(s *session) bool {
	meta, err := json.Marshal(map[string]any{"v": 1, "open": s.sid, "addr": s.addr, "mode": s.mode})
	if err != nil {
		return false
	}
	for {
		r.mu.Lock()
		sp := r.takeSpareLocked(s)
		r.mu.Unlock()
		if sp == nil {
			return false
		}
		close(sp.taken)
		ctx, cancel := context.WithTimeout(context.Background(), r.t.send)
		err := sp.ws.Write(ctx, websocket.MessageText, meta)
		cancel()
		r.mu.Lock()
		if err != nil {
			sp.gone = true
			r.mu.Unlock()
			_ = sp.ws.CloseNow()
			continue
		}
		if s.state != waiting {
			// the session ended while the open was being written: the spare has nobody to serve
			sp.gone = true
			r.mu.Unlock()
			_ = sp.ws.CloseNow()
			return true
		}
		sp.live, sp.s = true, s
		s.spare = sp
		s.state = called
		s.leg <- sp.ws
		r.mu.Unlock()
		return true
	}
}

// takeSpareLocked takes the first spare of s's node that was made for the
// control connection s was opened on.
func (r *Relay) takeSpareLocked(s *session) *spare {
	n := r.nodes[s.node]
	if n == nil || n.ctl != s.ctl || s.ctl.ended() {
		return nil
	}
	for i, sp := range n.spares {
		if sp.ctl == s.ctl && !sp.gone {
			n.spares = append(n.spares[:i:i], n.spares[i+1:]...)
			return sp
		}
	}
	return nil
}

// removeSpareLocked takes sp off its node's list.
func (r *Relay) removeSpareLocked(sp *spare) {
	n := r.nodes[sp.node]
	if n == nil {
		return
	}
	for i, x := range n.spares {
		if x == sp {
			n.spares = append(n.spares[:i:i], n.spares[i+1:]...)
			return
		}
	}
}

// dropSparesLocked closes n's spares made for ctl (all of them when ctl is
// nil) with code and reason, in the background.
func (r *Relay) dropSparesLocked(n *nodeState, ctl *control, code int, reason string) {
	keep := n.spares[:0:0]
	for _, sp := range n.spares {
		if ctl != nil && sp.ctl != ctl {
			keep = append(keep, sp)
			continue
		}
		sp.gone = true
		go func() { _ = sp.ws.Close(websocket.StatusCode(code), reason) }()
	}
	n.spares = keep
}

// spareOf is the spare s took, if it took one.
func (s *session) spareOf(r *Relay) *spare {
	r.mu.Lock()
	defer r.mu.Unlock()
	return s.spare
}
