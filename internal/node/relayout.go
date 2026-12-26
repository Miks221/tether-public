package node

// The relay entry (node.toml [relay]; design D1, D2, D7, D11). The node
// listens on nothing for it: it keeps a control connection out to the
// relay, proves who it is by signing the relay's challenge, and for every
// session the relay opens calls back with the HMAC of the session number
// under the control secret. On that call back it runs the end-to-end
// handshake (internal/e2e) as the node, and a session-mode session then
// runs on the same session code as the tailnet entry (session.go), bound to
// the device C2 authenticated. A lost control connection is retried with a
// jittered backoff that never waits more than relayBackoffMax.

import (
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/coder/websocket"

	"github.com/Miks221/tether-public/internal/e2e"
	"github.com/Miks221/tether-public/internal/identity"
	"github.com/Miks221/tether-public/internal/protocol"
)

const (
	entryRelay = "relay" // the relay entry, as sessions and limits name it

	defaultRelayBackoffMin = time.Second
	relayBackoffMax        = 60 * time.Second // the longest wait between attempts, jitter included
	defaultRelayPing       = 30 * time.Second // between pings of the control connection
	relayDialTimeout       = 10 * time.Second // to connect, and for the relay's challenge and answer
	relayControlLimit      = 4 << 10          // a control message from the relay
	relaySendTimeout       = 10 * time.Second
	// relayMaxCallBacks bounds the call backs in flight, refusals
	// included, so that a relay that sends opens without end cannot
	// make the node open connections without end; further opens are
	// dropped, and the relay tells their clients the node is offline.
	relayMaxCallBacks = 16
	// Spare connections: the node keeps relaySpares open to the relay
	// ahead of any client, so that a client's session need not wait for a
	// call back. Dialing another after trouble waits relaySpareDelay,
	// doubled up to relaySpareDelayMax while spares keep failing; a spare
	// that lasted relaySpareLife idle was no failure.
	relaySpares        = 2
	relaySpareDelay    = time.Second
	relaySpareDelayMax = 30 * time.Second
	relaySpareLife     = 30 * time.Second
)

// RelayStatus is cursor.status's relay: whether node.toml sets a relay,
// whether the node is connected to it, since when (unix milliseconds) it
// has been connected or not, why the last attempt or connection failed,
// and the configured relay URL.
type RelayStatus struct {
	Configured bool   `json:"configured"`
	Connected  bool   `json:"connected"`
	Since      int64  `json:"since,omitempty"`
	LastError  string `json:"last_error,omitempty"`
	URL        string `json:"url,omitempty"`
}

// relayOut is the node's side of the relay.
type relayOut struct {
	n    *Node
	id   *identity.Identity
	host string // [relay] url's host: what the node signs, whatever the relay says
	base string // where it dials: wss://host; tests point it elsewhere
	name string // the node's name in N2

	backoffMin time.Duration
	ping       time.Duration // also how long a connection must last to reset the backoff
	calls      chan struct{} // call backs in flight, up to relayMaxCallBacks
	wakeOnce   sync.Once
	wake       chan struct{} // relay.reconnect: skip the backoff sleep and start it over
	spares     int           // spare connections to keep open

	pairMu       sync.Mutex // around reading pairingUntil and telling the relay, so the last value told is the latest
	mu           sync.Mutex
	connected    bool
	since        time.Time
	lastErr      string
	ctl          *websocket.Conn // the authenticated control connection; nil while there is none
	pairingUntil int64           // the pairing window to tell the relay, unix seconds; 0: none
}

func newRelayOut(n *Node, id *identity.Identity, base string) *relayOut {
	host := n.cfg.Relay.Host()
	if base == "" {
		base = "wss://" + host
	}
	return &relayOut{n: n, id: id, host: host, base: strings.TrimSuffix(base, "/"), name: n.cfg.Relay.DisplayName(),
		backoffMin: defaultRelayBackoffMin, ping: defaultRelayPing, calls: make(chan struct{}, relayMaxCallBacks),
		wake: make(chan struct{}, 1), spares: relaySpares, since: n.now()}
}

// status is cursor.status's relay.
func (o *relayOut) status() RelayStatus {
	o.mu.Lock()
	defer o.mu.Unlock()
	st := RelayStatus{Configured: true, Connected: o.connected, Since: o.since.UnixMilli(), LastError: o.lastErr}
	if o.n != nil {
		st.URL = o.n.cfg.Relay.URL
	}
	return st
}

// wakeCh is the reconnect signal. Constructing a relayOut without
// newRelayOut used to allocate it lazily inside run, which races with
// wakeReconnect.
func (o *relayOut) wakeCh() chan struct{} {
	o.wakeOnce.Do(func() {
		if o.wake == nil {
			o.wake = make(chan struct{}, 1)
		}
	})
	return o.wake
}

// drainWake drops one buffered reconnect. A wake during dial or while the
// control connection is up must not skip the backoff after a later drop.
func (o *relayOut) drainWake() {
	if o == nil {
		return
	}
	select {
	case <-o.wakeCh():
	default:
	}
}

// run keeps a control connection to the relay until ctx ends. The backoff
// starts over only after a connection that lasted a ping period, so two
// processes of one node that keep replacing each other at the relay back
// off too.
func (o *relayOut) run(ctx context.Context) {
	wake := o.wakeCh()
	delay := o.backoffMin
	for {
		lasted, err := o.connect(ctx)
		if ctx.Err() != nil {
			return
		}
		o.down(err)
		stable := lasted >= o.ping
		if stable {
			delay = o.backoffMin
		}
		timer := time.NewTimer(jitter(delay))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-wake:
			// relay.reconnect: drop this wait and start the backoff over.
			timer.Stop()
			delay = o.backoffMin
			continue
		case <-timer.C:
		}
		if !stable {
			delay = nextBackoff(delay)
		}
	}
}

// wakeReconnect skips the backoff sleep. A second call before run notices
// the first does not block: the buffer holds one wake.
func (o *relayOut) wakeReconnect() {
	if o == nil {
		return
	}
	select {
	case o.wakeCh() <- struct{}{}:
	default:
	}
}

// relayReconnect is the local-only action relay.reconnect.
func (n *Node) relayReconnect(context.Context, Caller, json.RawMessage) (any, error) {
	o := n.relayNow()
	if o == nil {
		return map[string]any{"ok": false, "reason": "no relay configured"}, nil
	}
	o.wakeReconnect()
	return map[string]any{"ok": true}, nil
}

// nextBackoff doubles d up to relayBackoffMax.
func nextBackoff(d time.Duration) time.Duration {
	return min(2*d, relayBackoffMax)
}

// jitter is a wait between half of d and d.
func jitter(d time.Duration) time.Duration {
	half := d / 2
	if half <= 0 {
		return d
	}
	return half + rand.N(d-half+1)
}

// connect dials the relay, authenticates, and serves the control
// connection until it ends; lasted is how long it was authenticated.
func (o *relayOut) connect(ctx context.Context) (lasted time.Duration, err error) {
	dctx, cancel := context.WithTimeout(ctx, relayDialTimeout)
	ws, resp, err := websocket.Dial(dctx, o.base+"/relay/v1/node", &websocket.DialOptions{CompressionMode: websocket.CompressionDisabled})
	cancel()
	if err != nil {
		if resp != nil {
			return 0, fmt.Errorf("the relay answered HTTP %d", resp.StatusCode)
		}
		return 0, errors.New("cannot reach the relay")
	}
	defer ws.CloseNow()
	ws.SetReadLimit(relayControlLimit)
	secret, err := o.authenticate(ctx, ws)
	if err != nil {
		return 0, err
	}
	o.drainWake()
	start := time.Now()
	o.n.log.Info("relay connected", "host", o.host)
	o.up(ws)
	defer func() {
		o.clear(ws)
		o.drainWake()
	}()
	done := make(chan struct{})
	defer close(done)
	go o.keepAlive(ctx, ws, done)
	idle, stopSpares := context.WithCancel(ctx) // the spares last as long as this connection
	defer stopSpares()
	go o.keepSpares(idle, ctx, ws, secret)
	if o.n.pk != nil && o.n.pk.Len() > 0 {
		// computed afresh: the window told last may have run out while away
		o.updatePairingWindow(ctx)
	} else {
		o.pairMu.Lock()
		o.mu.Lock()
		until := o.pairingUntil
		o.mu.Unlock()
		if until > o.n.now().Unix() {
			_ = o.send(ctx, ws, map[string]any{"v": 1, "pairing_until": until})
		}
		o.pairMu.Unlock()
	}
	for {
		typ, msg, err := ws.Read(ctx)
		if err != nil {
			return time.Since(start), closeError(err)
		}
		if typ != websocket.MessageText {
			continue
		}
		sid, addr, mode, ok := parseOpen(msg)
		if !ok {
			continue
		}
		select {
		case o.calls <- struct{}{}:
			go o.serve(ctx, ws, secret, sid, addr, mode, nil)
		default:
			if o.n.rem.limits.shouldLog(o.n.now()) {
				o.n.log.Warn("relay open dropped", "reason", "too-many-call-backs", "source", addr)
			}
		}
	}
}

// authenticate answers the relay's challenge (D2) and returns the control
// secret it sends back.
func (o *relayOut) authenticate(ctx context.Context, ws *websocket.Conn) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, relayDialTimeout)
	defer cancel()
	var hello struct {
		V         int    `json:"v"`
		Challenge string `json:"challenge"`
	}
	if err := readControl(ctx, ws, &hello); err != nil {
		return nil, err
	}
	if hello.V != 1 || !isHex(hello.Challenge, 64) {
		ws.Close(websocket.StatusPolicyViolation, "bad challenge")
		return nil, errors.New("the relay sent a malformed challenge")
	}
	msg := []byte(protocol.PrefixRelayNode + o.host + "\n" + hello.Challenge + "\n" + o.id.ID())
	answer := map[string]any{"v": 1, "node": o.id.ID(), "pub": identity.EncodePublic(o.id.Public()),
		"sig": base64.StdEncoding.EncodeToString(o.id.Sign(msg))}
	if err := o.send(ctx, ws, answer); err != nil {
		return nil, errors.New("connection lost while authenticating")
	}
	var ok struct {
		V      int    `json:"v"`
		OK     bool   `json:"ok"`
		Secret string `json:"control_secret"`
	}
	if err := readControl(ctx, ws, &ok); err != nil {
		return nil, err
	}
	secret, err := hex.DecodeString(ok.Secret)
	if ok.V != 1 || !ok.OK || err != nil || len(secret) != 32 {
		ws.Close(websocket.StatusPolicyViolation, "bad answer")
		return nil, errors.New("the relay sent a malformed answer")
	}
	return secret, nil
}

// readControl reads one control message into v; a close from the relay
// comes back as its code and reason.
func readControl(ctx context.Context, ws *websocket.Conn, v any) error {
	typ, msg, err := ws.Read(ctx)
	if err != nil {
		return closeError(err)
	}
	if typ != websocket.MessageText || json.Unmarshal(msg, v) != nil {
		ws.Close(websocket.StatusPolicyViolation, "bad control message")
		return errors.New("the relay sent a malformed control message")
	}
	return nil
}

// closeError says how a connection to the relay ended: the code and the
// reason the relay closed it with (shown in cursor.status and the log, so
// only printable text and cut short), or that it was lost.
func closeError(err error) error {
	var ce websocket.CloseError
	if !errors.As(err, &ce) {
		return errors.New("connection lost")
	}
	reason := strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return -1
	}, ce.Reason)
	if len(reason) > 80 {
		reason = strings.ToValidUTF8(reason[:80], "")
	}
	return fmt.Errorf("closed by the relay: %d %s", int(ce.Code), reason)
}

// parseOpen reads an open: a session number of the relay's form, the
// client's address and the session's mode. Anything else is not an open.
func parseOpen(msg []byte) (sid, addr string, mode e2e.Mode, ok bool) {
	var m struct {
		V    int    `json:"v"`
		Open string `json:"open"`
		Addr string `json:"addr"`
		Mode string `json:"mode"`
	}
	if json.Unmarshal(msg, &m) != nil || m.V != 1 || !isHex(m.Open, 32) || strings.ToLower(m.Open) != m.Open {
		return "", "", 0, false
	}
	switch m.Mode {
	case "session":
		mode = e2e.ModeSession
	case "pairing":
		mode = e2e.ModePairing
	default:
		return "", "", 0, false
	}
	return m.Open, relaySource(m.Addr), mode, true
}

// relaySource is the client's address as the relay gives it: an IP
// address, an IPv6 /64, or "unknown" for anything else. Limits count under
// it and the log shows it.
func relaySource(addr string) string {
	if ip, err := netip.ParseAddr(addr); err == nil {
		return ip.String()
	}
	if p, err := netip.ParsePrefix(addr); err == nil {
		return p.String()
	}
	return "unknown"
}

func isHex(s string, n int) bool {
	if len(s) != n {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// up records ws as the control connection.
func (o *relayOut) up(ws *websocket.Conn) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.ctl, o.connected, o.since, o.lastErr = ws, true, o.n.now(), ""
}

// clear drops ws as the control connection.
func (o *relayOut) clear(ws *websocket.Conn) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.ctl == ws {
		o.ctl = nil
	}
}

// down records that the node is not connected, and why.
func (o *relayOut) down(err error) {
	why := "connection lost"
	if err != nil {
		why = err.Error()
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	// logged before the status changes: whoever sees it disconnected finds
	// the line
	if o.connected {
		o.n.log.Warn("relay disconnected", "host", o.host, "reason", why)
		o.since = o.n.now()
	} else {
		o.n.log.Debug("relay not reached", "host", o.host, "reason", why)
	}
	o.connected, o.lastErr = false, why
}

// keepAlive pings the control connection every o.ping until done; a ping
// without its pong closes it, and run connects again.
func (o *relayOut) keepAlive(ctx context.Context, ws *websocket.Conn, done <-chan struct{}) {
	t := time.NewTicker(o.ping)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-done:
			return
		case <-t.C:
			pctx, cancel := context.WithTimeout(ctx, relayDialTimeout)
			err := ws.Ping(pctx)
			cancel()
			if err != nil {
				_ = ws.CloseNow()
				return
			}
		}
	}
}

// send writes a control message on ws.
func (o *relayOut) send(ctx context.Context, ws *websocket.Conn, v any) error {
	msg, err := json.Marshal(v)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, relaySendTimeout)
	defer cancel()
	return ws.Write(ctx, websocket.MessageText, msg)
}

// setPairingWindow tells the relay until when (unix seconds; 0 closes it)
// it may take pairing-mode sessions for this node, now and after every
// reconnect.
func (o *relayOut) setPairingWindow(ctx context.Context, until int64) {
	o.pairMu.Lock()
	defer o.pairMu.Unlock()
	o.tellPairingWindowLocked(ctx, until)
}

// tellPairingWindowLocked is setPairingWindow with pairMu held.
func (o *relayOut) tellPairingWindowLocked(ctx context.Context, until int64) {
	o.mu.Lock()
	o.pairingUntil = until
	ws := o.ctl
	o.mu.Unlock()
	if ws != nil {
		_ = o.send(ctx, ws, map[string]any{"v": 1, "pairing_until": until})
	}
}

// serve calls back for session sid that the relay opened on the control
// connection ctl (or, with leg, serves the spare connection the relay
// opened it on), runs the node's side of the end-to-end handshake on it,
// and serves a session-mode session as the tailnet entry does. Sessions
// count per entry and client address (peerKey) like the tailnet entry's;
// over a limit the connection is closed with 4429, which the relay passes
// on to the client.
func (o *relayOut) serve(ctx context.Context, ctl *websocket.Conn, secret []byte, sid, addr string, mode e2e.Mode, leg *websocket.Conn) {
	// the call back's place in o.calls, held up to the handshake's end
	release := sync.OnceFunc(func() { <-o.calls })
	defer release()
	r := o.n.rem
	key := peerKey(entryRelay, addr)
	if mode == e2e.ModePairing {
		if ok, lockedNow := r.limiter.allow(key); !ok {
			if lockedNow {
				o.n.log.Warn("pairing locked", "entry", entryRelay, "source", addr, "minutes", int(pairLockout/time.Minute))
			}
			o.refuse(ctx, secret, sid, leg, "too many pairing attempts; try again later")
			return
		}
	}
	if ok, reason := r.limits.admit(key); !ok {
		if r.limits.shouldLog(o.n.now()) {
			o.n.log.Warn("remote connection refused", "entry", entryRelay, "reason", reason, "source", addr)
		}
		o.refuse(ctx, secret, sid, leg, "too many connections; try again later")
		return
	}
	served := false
	defer func() {
		if !served {
			r.limits.release(key, false)
		}
	}()
	ws := leg
	if ws == nil {
		var err error
		if ws, err = o.dial(ctx, secret, sid); err != nil {
			o.n.log.Warn("relay call back failed", "source", addr)
			return
		}
	}
	ws.SetReadLimit(e2e.MaxClientMessage)
	hctx, cancel := context.WithTimeout(ctx, e2e.HandshakeTimeout)
	pair := func(h2 []byte, p *e2e.Pairing) error { return o.pair(h2, p, addr) }
	s, err := e2e.Accept(hctx, relayConn{ws}, e2e.Node{Identity: o.id, Name: o.name, Mode: mode, Device: o.deviceKey, Pair: pair})
	cancel()
	if err != nil {
		_ = ws.CloseNow()
		o.n.log.Warn("relay session refused", "reason", handshakeFailure(err), "source", addr)
		return
	}
	if err := o.send(ctx, ctl, map[string]any{"v": 1, "authed": sid}); err != nil {
		s.Close(e2e.CloseNormal, "")
		_ = ws.CloseNow()
		return
	}
	if mode == e2e.ModePairing {
		// a pairing session ends with its N2; the device opens a session
		// to use the node (D6)
		s.Close(e2e.CloseNormal, "")
		_ = ws.CloseNow()
		return
	}
	served = true
	release()
	o.n.log.Info("relay session", "device", s.Device(), "source", addr, "spare", leg != nil)
	r.serveSession(e2eTransport{s: s, ws: ws}, sessionSpec{entry: entryRelay, source: addr, device: s.Device(), idleFrom: o.n.now()})
}

// refuse closes the session's connection with 4429 and reason: leg, when
// the relay opened the session on a spare, else a call back for sid made
// only for that.
func (o *relayOut) refuse(ctx context.Context, secret []byte, sid string, leg *websocket.Conn, reason string) {
	if leg == nil {
		var err error
		if leg, err = o.dial(ctx, secret, sid); err != nil {
			return
		}
	}
	_ = leg.Close(websocket.StatusCode(4429), reason)
}

// keepSpares keeps o.spares spare connections open to the relay (see
// package relay) until idle ends, which it does with the control
// connection ctl. A relay that does not know them (it answers 404) gets no
// more tries on this connection. A spare the relay opened a session on is
// served as a call back is, under ctx.
func (o *relayOut) keepSpares(idle, ctx context.Context, ctl *websocket.Conn, secret []byte) {
	if o.spares <= 0 {
		return
	}
	ended := make(chan bool, o.spares) // a spare ended: whether that was no failure
	live, delay := 0, relaySpareDelay
	wait := func() bool {
		select {
		case <-idle.Done():
			return false
		case <-time.After(jitter(delay)):
		}
		delay = min(2*delay, relaySpareDelayMax)
		return true
	}
	for {
		for live < o.spares {
			ws, status, err := o.dialSpare(idle, secret)
			if idle.Err() != nil {
				return
			}
			if err != nil {
				if status == http.StatusNotFound {
					o.n.log.Debug("relay keeps no spare connections", "host", o.host)
					return
				}
				if !wait() {
					return
				}
				continue
			}
			live++
			go func() {
				var once sync.Once
				o.serveSpare(idle, ctx, ctl, secret, ws, func(fine bool) { once.Do(func() { ended <- fine }) })
			}()
		}
		select {
		case <-idle.Done():
			return
		case fine := <-ended:
			live--
			if fine {
				delay = relaySpareDelay
			} else if !wait() {
				return
			}
		}
	}
}

// dialSpare opens a spare connection with the HMAC of PrefixRelaySpare ‖
// the node's id under the control secret; status is the relay's HTTP
// answer when it refused the upgrade.
func (o *relayOut) dialSpare(ctx context.Context, secret []byte) (*websocket.Conn, int, error) {
	m := hmac.New(sha256.New, secret)
	m.Write([]byte(protocol.PrefixRelaySpare))
	m.Write([]byte(o.id.ID()))
	header := http.Header{"Authorization": {"Bearer " + hex.EncodeToString(m.Sum(nil))}}
	dctx, cancel := context.WithTimeout(ctx, relayDialTimeout)
	defer cancel()
	ws, resp, err := websocket.Dial(dctx, o.base+"/relay/v1/node/spare/"+o.id.ID(),
		&websocket.DialOptions{HTTPHeader: header, CompressionMode: websocket.CompressionDisabled})
	status := 0
	if resp != nil {
		status = resp.StatusCode
	}
	return ws, status, err
}

// serveSpare waits for the open the relay writes on a spare, which comes
// when a client's session takes it, and serves the session on it. report
// says, once and as soon as the spare is taken or gone (not when the
// session it served ends), whether that was no failure: it was taken, or it
// lasted a while before the connection went.
func (o *relayOut) serveSpare(idle, ctx context.Context, ctl *websocket.Conn, secret []byte, ws *websocket.Conn, report func(fine bool)) {
	start := time.Now()
	ws.SetReadLimit(relayControlLimit)
	typ, msg, err := ws.Read(idle) // the relay pings it meanwhile; this read answers
	if err != nil {
		_ = ws.CloseNow()
		report(time.Since(start) >= relaySpareLife)
		return
	}
	sid, addr, mode, ok := parseOpen(msg)
	if typ != websocket.MessageText || !ok {
		_ = ws.Close(websocket.StatusPolicyViolation, "bad open")
		report(false)
		return
	}
	report(true) // taken: the next spare is dialed while this one serves
	select {
	case o.calls <- struct{}{}:
		o.serve(ctx, ctl, secret, sid, addr, mode, ws)
	default:
		if o.n.rem.limits.shouldLog(o.n.now()) {
			o.n.log.Warn("relay open dropped", "reason", "too-many-call-backs", "source", addr)
		}
		_ = ws.Close(websocket.StatusCode(4429), "too many connections; try again later")
	}
}

// dial calls back for session sid with the HMAC of PrefixRelayDial ‖ sid
// under the control secret.
func (o *relayOut) dial(ctx context.Context, secret []byte, sid string) (*websocket.Conn, error) {
	m := hmac.New(sha256.New, secret)
	m.Write([]byte(protocol.PrefixRelayDial))
	m.Write([]byte(sid))
	header := http.Header{"Authorization": {"Bearer " + hex.EncodeToString(m.Sum(nil))}}
	dctx, cancel := context.WithTimeout(ctx, relayDialTimeout)
	defer cancel()
	ws, _, err := websocket.Dial(dctx, o.base+"/relay/v1/node/session/"+sid,
		&websocket.DialOptions{HTTPHeader: header, CompressionMode: websocket.CompressionDisabled})
	return ws, err
}

// deviceKey is a paired device's key, nil for any other id. A device this
// computer does not know may be one the account roster just gained: that
// starts a sync (roster.go), and the page tries again.
func (o *relayOut) deviceKey(id string) ed25519.PublicKey {
	d := o.n.rem.roster.Get(id)
	if d == nil {
		if o.n.shares != nil {
			if pub := o.n.shares.guestPub(id); len(pub) != 0 {
				return pub
			}
		}
		o.n.acct.syncForMiss(id)
		return nil
	}
	pub, err := identity.DecodePublic(d.PublicKey)
	if err != nil {
		return nil
	}
	return pub
}

// handshakeFailure names why a handshake failed, for the log; nothing the
// client sent.
func handshakeFailure(err error) string {
	switch {
	case errors.Is(err, e2e.ErrRefused):
		return "device-refused"
	case errors.Is(err, e2e.ErrMode):
		return "mode-mismatch"
	case errors.Is(err, e2e.ErrTimeout):
		return "timeout"
	case errors.Is(err, e2e.ErrProtocol):
		return "protocol"
	}
	return "failed"
}

// relayConn is a call back as the end-to-end layer's connection.
type relayConn struct{ ws *websocket.Conn }

func (c relayConn) Read(ctx context.Context) (bool, []byte, error) {
	typ, msg, err := c.ws.Read(ctx)
	return typ == websocket.MessageBinary, msg, err
}

func (c relayConn) Write(ctx context.Context, msg []byte) error {
	return c.ws.Write(ctx, websocket.MessageBinary, msg)
}

func (c relayConn) Close(code int, reason string) error {
	return c.ws.Close(websocket.StatusCode(code), reason)
}

// e2eTransport is the relay entry's transport: one protocol frame per
// end-to-end frame on the call back.
type e2eTransport struct {
	s  *e2e.Session
	ws *websocket.Conn
}

func (t e2eTransport) Read(ctx context.Context) ([]byte, error) { return t.s.Read(ctx) }

func (t e2eTransport) Write(ctx context.Context, frame []byte) error { return t.s.Write(ctx, frame) }

func (t e2eTransport) Ping(ctx context.Context) error { return t.ws.Ping(ctx) }

func (t e2eTransport) Close(code websocket.StatusCode, reason string) { t.s.Close(int(code), reason) }

func (t e2eTransport) CloseNow() { _ = t.ws.CloseNow() }
