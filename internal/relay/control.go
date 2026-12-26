package relay

// A node's control connection (D2): the relay sends a challenge, the node
// answers with its id, its key and its signature over PrefixRelayNode ‖
// host ‖ "\n" ‖ challenge ‖ "\n" ‖ id, and the relay, once the roster lists
// that node with that key and the signature verifies, sends the control
// secret: the key of the HMAC the node's call backs carry, good for this
// connection only. A node's newer control connection replaces the older
// one. Then the relay sends an open for each client session, and the node
// sends its pairing window and the sessions whose client it authenticated.

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/Miks221/tether-public/internal/identity"
	"github.com/Miks221/tether-public/internal/protocol"
)

// controlVersions are the versions of control messages this relay takes:
// the current one and the one before (D5); there is only v1 so far.
var controlVersions = []int{1}

// control is a node's control connection.
type control struct {
	r      *Relay
	ws     *websocket.Conn
	addr   string // the address it came from
	node   string // its node, once authenticated (before that, the node it claims, for the log)
	secret []byte // its control secret, once authenticated
	// pairingUntil is the end of its node's pairing window, unix seconds
	// (r.mu); 0 while there is none.
	pairingUntil int64

	// sendMu is held from attach until ok is written, and around every
	// later message: the node reads ok first, and once it has, its node is
	// attached.
	sendMu sync.Mutex

	done      chan struct{} // closed once it ends
	endOnce   sync.Once
	closeOnce sync.Once
}

// serveControl serves a node's control connection.
func (r *Relay) serveControl(w http.ResponseWriter, req *http.Request) {
	addr := clientAddr(req)
	ws, err := websocket.Accept(w, req, acceptOptions)
	if err != nil {
		return
	}
	ws.SetReadLimit(maxControlMessage)
	if !r.track() {
		_ = ws.Close(websocket.StatusGoingAway, reasonShutdown)
		return
	}
	defer r.wg.Done()
	c := &control{r: r, ws: ws, addr: addr, done: make(chan struct{})}
	if !r.admitControl(c) {
		r.refused("control connection refused", "too-many-unauthenticated", "addr", addr)
		_ = ws.Close(CloseTooMany, reasonTooMany)
		return
	}
	code, reason, why := c.handshake()
	r.handshakeDone(c)
	if code == 0 {
		code, reason, why = c.attachAndAnswer()
	}
	if code != 0 {
		r.refused("node refused", why, "node", logNode(c.node), "addr", addr)
		c.end()
		// after a timeout this waits for the close the timer started
		_ = ws.Close(websocket.StatusCode(code), reason)
		return
	}
	r.log.Info("node connected", "node", c.node, "addr", addr)
	c.serve()
	r.mu.Lock()
	r.dropControlLocked(c)
	r.mu.Unlock()
	r.log.Info("node disconnected", "node", c.node, "addr", addr)
}

// admitControl takes a slot for a control connection that did not
// authenticate yet.
func (r *Relay) admitControl(c *control) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.handshakes) >= r.l.controlUnauth || r.ctlBy[c.addr] >= r.l.controlSource {
		return false
	}
	r.handshakes[c] = struct{}{}
	r.ctlBy[c.addr]++
	return true
}

// handshakeDone gives back the slot of c's handshake.
func (r *Relay) handshakeDone(c *control) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.handshakes, c)
	if r.ctlBy[c.addr]--; r.ctlBy[c.addr] <= 0 {
		delete(r.ctlBy, c.addr)
	}
}

// handshake sends the challenge and checks the answer. It returns the code
// and reason to close with when the answer does not authenticate a node of
// the roster in time, and why for the log.
func (c *control) handshake() (code int, reason, why string) {
	timer := time.AfterFunc(c.r.t.control, func() { c.stop(CloseTimeout, reasonHandshake) })
	defer timer.Stop()
	challenge := randomHex(32)
	if err := c.send(map[string]any{"v": 1, "challenge": challenge}); err != nil {
		return int(websocket.StatusGoingAway), reasonLost, "lost"
	}
	typ, msg, err := c.ws.Read(context.Background())
	if !timer.Stop() {
		return CloseTimeout, reasonHandshake, "timeout"
	}
	switch {
	case err != nil:
		return int(websocket.StatusGoingAway), reasonLost, "lost"
	case typ != websocket.MessageText:
		return CloseProtocol, reasonProtocol, "not-text"
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(msg, &m) != nil {
		return CloseProtocol, reasonProtocol, "malformed"
	}
	if !knownVersion(m["v"]) {
		return CloseVersion, reasonVersion, "version"
	}
	var node, pubText, sigText string
	if json.Unmarshal(m["node"], &node) != nil || json.Unmarshal(m["pub"], &pubText) != nil || json.Unmarshal(m["sig"], &sigText) != nil {
		return CloseAuth, reasonAuth, "malformed-answer"
	}
	c.node = node
	pub, err := identity.DecodePublic(pubText)
	sig, serr := base64.StdEncoding.DecodeString(sigText)
	listed := c.r.listed(node)
	switch {
	case err != nil || serr != nil:
		return CloseAuth, reasonAuth, "malformed-answer"
	case listed == nil:
		return CloseAuth, reasonAuth, "not-listed"
	case !listed.Equal(pub) || identity.DeviceID(pub) != node:
		return CloseAuth, reasonAuth, "key-mismatch"
	case !identity.Verify(pub, nodeSigningBytes(c.r.host, challenge, node), sig):
		return CloseAuth, reasonAuth, "bad-signature"
	}
	secret := make([]byte, 32)
	_, _ = rand.Read(secret) // never fails (crypto/rand)
	c.secret = secret
	return 0, "", ""
}

// attachAndAnswer makes c its node's control connection and then sends ok
// with the control secret; no open goes out before the ok.
func (c *control) attachAndAnswer() (code int, reason, why string) {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	if !c.r.attach(c) {
		return CloseAuth, reasonNotListed, "not-listed"
	}
	if err := c.write(map[string]any{"v": 1, "ok": true, "control_secret": hex.EncodeToString(c.secret)}); err != nil {
		c.r.mu.Lock()
		c.r.dropControlLocked(c)
		c.r.mu.Unlock()
		return int(websocket.StatusGoingAway), reasonLost, "lost"
	}
	return 0, "", ""
}

// nodeSigningBytes is what a node signs to answer a challenge.
func nodeSigningBytes(host, challenge, node string) []byte {
	return []byte(protocol.PrefixRelayNode + host + "\n" + challenge + "\n" + node)
}

// knownVersion reports whether a message's "v" is one of controlVersions.
func knownVersion(raw json.RawMessage) bool {
	var v int
	return raw != nil && json.Unmarshal(raw, &v) == nil && slices.Contains(controlVersions, v)
}

// listed is node's key in the roster; nil when the roster does not list
// it or is unusable.
func (r *Relay) listed(node string) ed25519.PublicKey {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.roster[node]
}

// attach makes c its node's control connection in place of an older one,
// whose sessions not called back yet are void; false when the node left
// the roster during the handshake or the relay is stopping.
func (r *Relay) attach(c *control) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closing || r.roster[c.node] == nil {
		return false
	}
	if n := r.nodes[c.node]; n != nil && n.ctl != nil {
		old := n.ctl
		r.dropControlLocked(old)
		old.stop(int(websocket.StatusNormalClosure), reasonReplaced)
		r.log.Info("node connection replaced", "node", c.node, "addr", old.addr)
	}
	r.nodeLocked(c.node).ctl = c
	return true
}

// dropControlLocked ends c's part: it is no longer its node's control
// connection, and the sessions it opened that were not called back are
// void (their clients are told the node is offline).
func (r *Relay) dropControlLocked(c *control) {
	c.end()
	n := r.nodes[c.node]
	if n == nil {
		return
	}
	if n.ctl == c {
		n.ctl = nil
	}
	r.dropSparesLocked(n, c, int(websocket.StatusGoingAway), reasonLost)
	for s := range n.sessions {
		if s.ctl == c && s.state == waiting {
			r.endLocked(s, CloseOffline, reasonOffline)
		}
	}
	r.forgetLocked(c.node)
}

// serve reads the node's control messages until the connection ends; it
// pings the node meanwhile.
func (c *control) serve() {
	go c.keepAlive()
	for {
		typ, msg, err := c.ws.Read(context.Background())
		if err != nil {
			c.end()
			_ = c.ws.CloseNow()
			return
		}
		if typ != websocket.MessageText {
			c.stop(CloseProtocol, reasonProtocol)
			return
		}
		if code, reason := c.handle(msg); code != 0 {
			c.stop(code, reason)
			return
		}
	}
}

// handle applies a control message of the node's; a code other than 0
// closes the connection. Members it does not know are ignored.
func (c *control) handle(msg []byte) (int, string) {
	var m map[string]json.RawMessage
	if json.Unmarshal(msg, &m) != nil {
		return CloseProtocol, reasonProtocol
	}
	if !knownVersion(m["v"]) {
		return CloseVersion, reasonVersion
	}
	if raw, ok := m["pairing_until"]; ok {
		var until int64
		if json.Unmarshal(raw, &until) != nil || until < 0 {
			return CloseProtocol, reasonProtocol
		}
		c.r.mu.Lock()
		c.pairingUntil = until
		c.r.mu.Unlock()
	}
	if raw, ok := m["authed"]; ok {
		var sid string
		if json.Unmarshal(raw, &sid) != nil {
			return CloseProtocol, reasonProtocol
		}
		c.r.authenticated(c, sid)
	}
	return 0, ""
}

// keepAlive pings the node every r.t.pingEvery; a ping without its pong in
// r.t.pingTimeout closes the connection.
func (c *control) keepAlive() {
	t := time.NewTicker(c.r.t.pingEvery)
	defer t.Stop()
	for {
		select {
		case <-c.done:
			return
		case <-t.C:
			if !ping(c.ws, c.r.t.pingTimeout) {
				c.stop(int(websocket.StatusGoingAway), reasonPing)
				return
			}
		}
	}
}

// send writes a control message.
func (c *control) send(v any) error {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	return c.write(v)
}

// write sends v; the caller holds sendMu.
func (c *control) write(v any) error {
	msg, err := json.Marshal(v)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), c.r.t.send)
	defer cancel()
	return c.ws.Write(ctx, websocket.MessageText, msg)
}

// end marks c as ended: it opens no session any more.
func (c *control) end() { c.endOnce.Do(func() { close(c.done) }) }

// ended reports whether c ended.
func (c *control) ended() bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}

// stop ends c and closes it with code and reason, in the background (the
// close handshake may take seconds); the first close counts.
func (c *control) stop(code int, reason string) {
	c.end()
	c.closeOnce.Do(func() {
		go func() { _ = c.ws.Close(websocket.StatusCode(code), reason) }()
	})
}

// ping sends ws a ping and waits for its pong.
func ping(ws *websocket.Conn, timeout time.Duration) bool {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return ws.Ping(ctx) == nil
}
