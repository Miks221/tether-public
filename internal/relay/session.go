package relay

// A client session (D1, D7): the relay numbers it (sid, 128 random bits),
// sends the node's control connection an open, and splices the client's
// connection to the node's call back for that number. A number is good for
// one call back, within 10 seconds of its open, on the control connection
// that sent it; otherwise the client is told the node is offline. Spliced,
// the two legs pass their messages on to each other as they come in, piece
// by piece and of the same type, without reading them; when one leg
// closes, the other closes with the same code and reason. The relay pings
// both legs, and closes a spliced session whose client the node does not
// authenticate within 15 seconds.

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/Miks221/tether-public/internal/protocol"
)

// States of a session.
const (
	waiting = iota // open sent, waiting for the node's call back
	called         // the node called back; its leg is being handed over
	spliced        // both legs; messages flow
	ended          // to close with code and reason
)

// session is a client's session with a node.
type session struct {
	n       int    // its number in the log
	sid     string // its session number, for the node's call back only
	node    string
	ctl     *control // the control connection that sent its open
	addr    string   // the client's address
	mode    string   // "session" or "pairing"
	client  *websocket.Conn
	leg     chan *websocket.Conn // the node's call back, once
	stopped chan struct{}        // closed when it ends
	spare   *spare               // the spare the node's leg is, when the session took one (r.mu)

	// r.mu
	state  int
	authed bool // the node authenticated its client
	code   int  // what its legs close with once it ended
	reason string

	up, down atomic.Int64 // bytes passed on to the node, to the client
}

// serveClient serves a client's connection to node.
func (r *Relay) serveClient(w http.ResponseWriter, req *http.Request, node string) {
	addr := clientAddr(req)
	ws, err := websocket.Accept(w, req, acceptOptions)
	if err != nil {
		return
	}
	ws.SetReadLimit(MaxClientMessage)
	if !r.track() {
		_ = ws.Close(websocket.StatusGoingAway, reasonShutdown)
		return
	}
	defer r.wg.Done()
	mode, ok := clientMode(req.URL.Query())
	if !ok {
		_ = ws.Close(CloseProtocol, reasonMode)
		return
	}
	s, code, reason, why := r.admit(node, mode, addr, ws)
	if s == nil {
		r.refused("session refused", why, "node", logNode(node), "addr", addr)
		_ = ws.Close(websocket.StatusCode(code), reason)
		return
	}
	spared := r.openOnSpare(s)
	r.log.Info("session opened", "session", s.n, "node", node, "addr", addr, "mode", mode, "spare", spared)
	if !spared {
		if err := s.ctl.send(map[string]any{"v": 1, "open": s.sid, "addr": addr, "mode": mode}); err != nil {
			r.end(s, CloseOffline, reasonOffline)
		}
	}
	s.run(r)
	r.release(s)
	r.log.Info("session closed", "session", s.n, "node", node, "addr", addr, "to_node", s.up.Load(), "to_client", s.down.Load(), "code", s.code)
}

// clientMode is the session's mode from the client's URL: a session, or
// with mode=pair a pairing.
func clientMode(q url.Values) (string, bool) {
	m, ok := q["mode"]
	switch {
	case !ok:
		return "session", true
	case len(m) == 1 && m[0] == "pair":
		return "pairing", true
	}
	return "", false
}

// admit opens a session for a client of node at addr within the limits
// (D7), or returns the code and reason to refuse it with and why for the
// log. Refused for a limit of addr's, the attempt does not count as one of
// its new sessions; refused because the node is offline, or outside its
// pairing window, it does.
func (r *Relay) admit(node, mode, addr string, ws *websocket.Conn) (*session, int, string, string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	recent := r.recentLocked(addr, now)
	switch {
	case r.closing:
		return nil, int(websocket.StatusGoingAway), reasonShutdown, "shutdown"
	case r.all >= r.l.sessions:
		return nil, CloseTooMany, reasonTooMany, "too-many-sessions"
	case r.unauthBy[addr] >= r.l.sourceUnauth:
		return nil, CloseTooMany, reasonTooMany, "too-many-unauthenticated-from-source"
	case len(recent) >= r.l.sourceRate:
		return nil, CloseTooMany, reasonTooMany, "too-many-new-from-source"
	}
	r.recentBy[addr] = append(recent, now)
	n := r.nodes[node]
	switch {
	// not in the roster and not connected look the same to a client
	case r.roster[node] == nil || n == nil || n.ctl == nil || n.ctl.ended():
		return nil, CloseOffline, reasonOffline, "node-offline"
	case mode == "pairing" && now.Unix() >= n.ctl.pairingUntil:
		return nil, CloseAuth, reasonPairing, "pairing-window-closed"
	case n.unauth >= r.l.nodeUnauth:
		return nil, CloseTooMany, reasonTooMany, "too-many-unauthenticated-for-node"
	}
	sid := randomHex(16)
	for r.sessions[sid] != nil {
		sid = randomHex(16)
	}
	r.seq++
	s := &session{n: r.seq, sid: sid, node: node, ctl: n.ctl, addr: addr, mode: mode, client: ws,
		leg: make(chan *websocket.Conn, 1), stopped: make(chan struct{})}
	r.sessions[sid] = s
	n.sessions[s] = struct{}{}
	r.all++
	n.unauth++
	r.unauthBy[addr]++
	return s, 0, "", ""
}

// recentLocked is addr's session starts within the minute before now.
func (r *Relay) recentLocked(addr string, now time.Time) []time.Time {
	list := r.recentBy[addr]
	for len(list) > 0 && now.Sub(list[0]) >= time.Minute {
		list = list[1:]
	}
	if len(r.recentBy) > maxSources {
		for a, l := range r.recentBy {
			if len(l) == 0 || now.Sub(l[len(l)-1]) >= time.Minute {
				delete(r.recentBy, a)
			}
		}
	}
	return list
}

// release gives back what an ended session held.
func (r *Relay) release(s *session) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.endLocked(s, CloseOffline, reasonOffline) // already ended: a no-op
	delete(r.sessions, s.sid)
	r.all--
	n := r.nodes[s.node]
	if s.authed {
		n.authed--
	} else {
		n.unauth--
		r.unauthDoneLocked(s.addr)
	}
	delete(n.sessions, s)
	r.forgetLocked(s.node)
}

// unauthDoneLocked takes an unauthenticated session off addr's count.
func (r *Relay) unauthDoneLocked(addr string) {
	if r.unauthBy[addr]--; r.unauthBy[addr] <= 0 {
		delete(r.unauthBy, addr)
	}
}

// endLocked ends s with code and reason (the first end counts): its
// goroutine closes its legs with them.
func (r *Relay) endLocked(s *session, code int, reason string) {
	if s.state == ended {
		return
	}
	s.state = ended
	s.code, s.reason = code, reason
	close(s.stopped)
}

func (r *Relay) end(s *session, code int, reason string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.endLocked(s, code, reason)
}

// authenticated moves a spliced session of c's node into the node's pool
// of authenticated sessions: the node authenticated its client (D7). A
// node whose pool is full has the session closed instead.
func (r *Relay) authenticated(c *control, sid string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.sessions[sid]
	if s == nil || s.node != c.node || s.state != spliced || s.authed {
		return
	}
	n := r.nodes[s.node]
	if n.authed >= r.l.nodeAuthed {
		r.endLocked(s, CloseTooMany, reasonTooMany)
		return
	}
	s.authed = true
	n.unauth--
	n.authed++
	r.unauthDoneLocked(s.addr)
}

// serveCallBack serves a node's call back for session sid: its
// Authorization must be the HMAC of sid with the control secret of the
// connection that sent the open, and sid waiting for it. Anything else is
// refused with 401 before the upgrade, whatever was wrong, and leaves sid
// as it was.
func (r *Relay) serveCallBack(w http.ResponseWriter, req *http.Request, sid string) {
	r.mu.Lock()
	s := r.sessions[sid]
	ok := validSID(sid) && s != nil && s.state == waiting && !s.ctl.ended() && validDial(s.ctl.secret, sid, req.Header.Get("Authorization"))
	if ok {
		s.state = called
	}
	r.mu.Unlock()
	if !ok {
		r.refused("call back refused", "unknown-or-unproven", "addr", clientAddr(req))
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	ws, err := websocket.Accept(w, req, acceptOptions)
	if err != nil {
		r.end(s, CloseOffline, reasonOffline)
		return
	}
	ws.SetReadLimit(MaxNodeMessage)
	r.mu.Lock()
	gone := s.state == ended
	if !gone {
		s.leg <- ws // buffered: the one call back that got here
	}
	r.mu.Unlock()
	if gone {
		_ = ws.Close(websocket.StatusCode(s.code), s.reason)
	}
}

// validSID: 32 lowercase hex digits, as the relay makes them.
func validSID(sid string) bool {
	if len(sid) != 32 {
		return false
	}
	return strings.Trim(sid, "0123456789abcdef") == ""
}

// validDial checks a call back's Authorization: "Bearer " and the hex
// HMAC-SHA256 of PrefixRelayDial ‖ sid under the 32 bytes of the control
// secret, compared in constant time.
func validDial(secret []byte, sid, authorization string) bool {
	return validMAC(secret, protocol.PrefixRelayDial, sid, authorization)
}

// validMAC checks an Authorization header: "Bearer " and the hex
// HMAC-SHA256 of prefix ‖ id under secret.
func validMAC(secret []byte, prefix, id, authorization string) bool {
	token, ok := strings.CutPrefix(authorization, "Bearer ")
	if !ok || len(secret) == 0 {
		return false
	}
	got, err := hex.DecodeString(token)
	if err != nil || len(got) != sha256.Size {
		return false
	}
	m := hmac.New(sha256.New, secret)
	m.Write([]byte(prefix))
	m.Write([]byte(id))
	return hmac.Equal(got, m.Sum(nil))
}

// run waits for the node's call back and splices it to the client's leg,
// until the session ends; both legs are closed when it returns.
func (s *session) run(r *Relay) {
	timer := time.NewTimer(r.t.callback)
	defer timer.Stop()
	for {
		select {
		case leg := <-s.leg:
			r.mu.Lock()
			ok := s.state == called
			if ok {
				s.state = spliced
			}
			r.mu.Unlock()
			if ok {
				s.splice(r, leg, s.spareOf(r))
			} else {
				closeLegs(s.code, s.reason, s.client, leg)
			}
			return
		case <-s.stopped:
			var leg *websocket.Conn
			select {
			case leg = <-s.leg: // handed over as the session ended
			default:
			}
			closeLegs(s.code, s.reason, s.client, leg)
			return
		case <-timer.C:
			r.mu.Lock()
			if s.state == waiting {
				r.endLocked(s, CloseOffline, reasonOffline)
			}
			r.mu.Unlock()
		}
	}
}

// spliceLeg is one connection of a spliced session.
type spliceLeg struct {
	ws *websocket.Conn
	// receiving: a message from it is being passed on. Its pings wait:
	// the pong would come after the message (coder/websocket gives up
	// sending a pong after 5 seconds), and the message shows it is there.
	receiving atomic.Bool
}

// splice passes the two legs' messages on to each other until the session
// ends, then closes both with its code and reason.
func (s *session) splice(r *Relay, node *websocket.Conn, sp *spare) {
	r.log.Info("session spliced", "session", s.n)
	auth := time.AfterFunc(r.t.auth, func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if s.state == spliced && !s.authed {
			r.endLocked(s, CloseTimeout, reasonAuthWait)
		}
	})
	defer auth.Stop()
	client, nodeLeg := &spliceLeg{ws: s.client}, &spliceLeg{ws: node}
	var wg sync.WaitGroup
	wg.Add(3)
	go func() { defer wg.Done(); s.pass(r, client, nodeLeg, &s.up, nil) }()
	go func() { defer wg.Done(); s.keepAlive(r, client) }()
	go func() { defer wg.Done(); s.keepAlive(r, nodeLeg) }()
	if sp == nil {
		wg.Add(1)
		go func() { defer wg.Done(); s.pass(r, nodeLeg, client, &s.down, nil) }()
	} else {
		// the spare's own reader is the one reading the node's leg: it takes the two legs from here
		sp.handoff <- [2]*spliceLeg{nodeLeg, client}
	}
	<-s.stopped
	closeLegs(s.code, s.reason, s.client, node)
	wg.Wait()
	if sp != nil {
		<-sp.finished
	}
}

// buffers are the pieces messages are passed on in.
var buffers = sync.Pool{New: func() any { b := make([]byte, copyBuffer); return &b }}

// pass passes from's messages on to to, each as it comes in and piece by
// piece, of the same type, until one of the two fails; the session then
// ends with what closeFor makes of it.
func (s *session) pass(r *Relay, from, to *spliceLeg, count *atomic.Int64, first *heldMessage) {
	buf := buffers.Get().(*[]byte)
	defer buffers.Put(buf)
	for {
		var (
			typ websocket.MessageType
			msg io.Reader
			err error
		)
		if first != nil {
			typ, msg, first = first.typ, first.rd, nil
		} else {
			typ, msg, err = from.ws.Reader(context.Background())
		}
		if err != nil {
			code, reason := closeFor(err)
			r.end(s, code, reason)
			return
		}
		from.receiving.Store(true)
		w, err := to.ws.Writer(context.Background(), typ)
		if err != nil {
			r.end(s, int(websocket.StatusGoingAway), reasonLost)
			return
		}
		n, rerr, werr := copyMessage(w, msg, *buf)
		count.Add(n)
		if rerr != nil {
			code, reason := closeFor(rerr)
			r.end(s, code, reason)
			return
		}
		if werr == nil {
			werr = w.Close()
		}
		if werr != nil {
			r.end(s, int(websocket.StatusGoingAway), reasonLost)
			return
		}
		from.receiving.Store(false)
	}
}

// copyMessage copies a message from r to w through buf, one write per
// read, and says which side failed.
func copyMessage(w io.Writer, r io.Reader, buf []byte) (n int64, rerr, werr error) {
	for {
		nr, err := r.Read(buf)
		if nr > 0 {
			nw, ew := w.Write(buf[:nr])
			n += int64(nw)
			if ew == nil && nw != nr {
				ew = io.ErrShortWrite
			}
			if ew != nil {
				return n, nil, ew
			}
		}
		if errors.Is(err, io.EOF) {
			return n, nil, nil
		}
		if err != nil {
			return n, err, nil
		}
	}
}

// closeFor is what the other leg closes with once a leg's read failed: the
// code and reason the leg closed with. Codes that cannot be sent stand for
// themselves by fixed others: 1000 for a close without a code (1005), 1001
// with reasonLost for a connection that ended without a close (1006); a
// message over the leg's read limit is 1009.
func closeFor(err error) (int, string) {
	var ce websocket.CloseError
	switch {
	case errors.As(err, &ce) && ce.Code == websocket.StatusNoStatusRcvd:
		return int(websocket.StatusNormalClosure), ""
	case errors.As(err, &ce):
		return int(ce.Code), ce.Reason
	case errors.Is(err, websocket.ErrMessageTooBig):
		return int(websocket.StatusMessageTooBig), reasonTooBig
	}
	return int(websocket.StatusGoingAway), reasonLost
}

// keepAlive pings l every r.t.pingEvery while the session lasts, except
// while a message from it is being passed on; a ping without its pong in
// r.t.pingTimeout ends the session.
func (s *session) keepAlive(r *Relay, l *spliceLeg) {
	t := time.NewTicker(r.t.pingEvery)
	defer t.Stop()
	for {
		select {
		case <-s.stopped:
			return
		case <-t.C:
			if l.receiving.Load() {
				continue
			}
			if !ping(l.ws, r.t.pingTimeout) {
				r.end(s, int(websocket.StatusGoingAway), reasonPing)
				return
			}
		}
	}
}

// closeLegs closes the connections that are there with code and reason,
// all at once, and waits for them.
func closeLegs(code int, reason string, legs ...*websocket.Conn) {
	var wg sync.WaitGroup
	for _, ws := range legs {
		if ws == nil {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = ws.Close(websocket.StatusCode(code), reason)
		}()
	}
	wg.Wait()
}
