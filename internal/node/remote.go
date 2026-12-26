package node

// The tailnet entry (listen.tailnet, HTTPS/WSS with the tailscale cert):
//
//	POST /pair  {code, public_key, name} -> {device_id, grants, node_id}; no
//	            signature, 5 attempts per source IP per minute, then locked
//	            for 5 minutes
//	GET  /ws    client hello -> node hello (version negotiated, the node's
//	            id) -> signed req frames for that id answered by res frames;
//	            events are pushed once the connection subscribed
//	            (conversation.subscribe). A client that only speaks protocol
//	            v1, by its hello or a request, is closed with the reason.
//	GET  /, /sw.js, /manifest.webmanifest, /app/*   the PWA (package web)
//
// Every req goes through capability.Verifier (roster -> signature -> time
// window -> nonce -> capability). Any failure answers unauthorized with no
// detail; the reason goes to the node log only.
//
// Each /ws connection is a session (session.go) on a wsTransport. Session
// slots and pairing attempts count per entry and source address (peerKey).

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/coder/websocket"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/identity"
	"github.com/Miks221/tether-public/internal/protocol"
	"github.com/Miks221/tether-public/web"
)

const (
	remoteReadLimit     = 1 << 20
	remoteHelloTimeout  = 10 * time.Second
	defaultRemotePing   = 30 * time.Second // between a session's revocation checks and pings
	remoteInFlight      = 8                // concurrent requests per session
	remoteSubBuffer     = 256              // events queued per session before it is dropped
	remoteMaxConns      = 256              // concurrent sessions in all; more are answered 503
	remoteMaxUnverified = 64               // of them without a verified request yet, all sources together
	remotePerSource     = 4                // of them without a verified request yet, per entry and source address
	remoteMaxRefused    = 3                // refused requests before a session is closed
	refusalLogEvery     = 10 * time.Second
	defaultRemoteIdle   = 15 * time.Second // the PWA subscribes right after hello
	replayEvents        = 30               // recent events of a conversation sent on subscribe
	pairPerMinute       = 5
	pairLockout         = 5 * time.Minute
	maxPairBody         = 4 << 10
	defaultTailnetRetry = 10 * time.Second
	actionPairIssue     = "pair.issue"
	entryTailnet        = "tailnet" // this entry, as sessions and limits name it
)

// remote holds the remote entries' state: roster, nonces, pairing codes,
// limits.
type remote struct {
	n       *Node
	id      *identity.Identity // the node's key: N1 and the relay's challenge
	self    string             // node device id, sent in hello
	roster  *capability.Roster
	verify  *capability.Verifier
	pairer  *identity.Pairer
	links   *identity.LinkPairer // relay pairing link secrets
	paired  pairNotes            // devices paired, either entry, for pair.wait
	limiter *pairLimiter
	static  http.Handler // the PWA

	limits     connLimits // session slots
	retiredLog sourceLog  // clients of a retired protocol version, once per source and minute
}

// peerKey is what per-source limits count under: the entry and the source
// address on it, so the sources of one entry never use up another's room.
func peerKey(entry, source string) string { return entry + " " + source }

// connLimits counts sessions. A session counts as unverified, under its key
// (peerKey) and in total, until a request verifies on it or its transport
// authenticates its device; after that only the overall cap applies. A peer
// that cannot sign holds at most remotePerSource slots per key, so it
// cannot crowd out paired devices.
type connLimits struct {
	mu         sync.Mutex
	total      int
	unverified int
	perSource  map[string]int
	loggedAt   time.Time // last refusal written to the log
}

// admit takes an unverified slot for key; reason names the limit that
// refused it.
func (l *connLimits) admit(key string) (ok bool, reason string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	switch {
	case l.total >= remoteMaxConns:
		return false, "too-many-connections"
	case l.unverified >= remoteMaxUnverified:
		return false, "too-many-unverified"
	case l.perSource[key] >= remotePerSource:
		return false, "too-many-from-source"
	}
	if l.perSource == nil {
		l.perSource = map[string]int{}
	}
	l.total++
	l.unverified++
	l.perSource[key]++
	return true, ""
}

// verified moves one of key's sessions out of the unverified counts.
func (l *connLimits) verified(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.unverified--
	l.dropSourceLocked(key)
}

// release frees the slot of a session that ended.
func (l *connLimits) release(key string, verified bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.total--
	if !verified {
		l.unverified--
		l.dropSourceLocked(key)
	}
}

func (l *connLimits) dropSourceLocked(key string) {
	if l.perSource[key]--; l.perSource[key] <= 0 {
		delete(l.perSource, key)
	}
}

// shouldLog rate-limits refusal lines to one per refusalLogEvery.
func (l *connLimits) shouldLog(now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if now.Sub(l.loggedAt) < refusalLogEvery {
		return false
	}
	l.loggedAt = now
	return true
}

// sourceLog lets a log line through once per every for each key (peerKey).
type sourceLog struct {
	every time.Duration

	mu   sync.Mutex
	last map[string]time.Time // key -> its last line
}

// allow reports whether the line for key may be written at now.
func (l *sourceLog) allow(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if at, ok := l.last[key]; ok && now.Sub(at) < l.every {
		return false
	}
	if l.last == nil {
		l.last = map[string]time.Time{}
	}
	l.last[key] = now
	if len(l.last) > 1024 {
		for k, at := range l.last {
			if now.Sub(at) >= l.every {
				delete(l.last, k)
			}
		}
	}
	return true
}

func newRemote(n *Node) (*remote, error) {
	self, _, err := identity.LoadOrGenerate(n.cfg.IdentityPath())
	if err != nil {
		return nil, fmt.Errorf("node: identity: %w", err)
	}
	roster, err := capability.LoadRoster(n.cfg.DevicesPath())
	if err != nil {
		return nil, fmt.Errorf("node: devices: %w", err)
	}
	nonces, err := capability.NewNonceStore(n.cfg.NoncesPath(), 10*time.Minute, n.now())
	if err != nil {
		return nil, fmt.Errorf("node: nonces: %w", err)
	}
	return &remote{
		n: n, id: self, self: self.ID(), roster: roster, pairer: identity.NewPairer(0), links: identity.NewLinkPairer(0), limiter: newPairLimiter(n.now),
		verify:     &capability.Verifier{Roster: roster, Nonces: nonces, Node: self.ID(), Now: n.now},
		static:     web.Handler(),
		retiredLog: sourceLog{every: time.Minute},
	}, nil
}

func (n *Node) registerRemote() {
	n.Handle(string(capability.ConversationSubscribe), n.conversationSubscribe)
	n.HandleLocal(actionPairIssue, n.pairIssue)
	n.HandleLocal(actionPairWait, n.pairWait)
	n.registerDevices()
}

// pairIssue makes a one-time pairing code (5 minutes) for `tether pair`,
// and with a relay configured a pairing link for it (relaypair.go), or
// link_error saying why there is none. issued_at is pair.wait's after.
func (n *Node) pairIssue(ctx context.Context, _ Caller, _ json.RawMessage) (any, error) {
	issued := n.now()
	code, exp, err := n.rem.pairer.Issue()
	if err != nil {
		n.log.Error("pairing code", "err", err.Error())
		return nil, protocol.NewError(protocol.CodeInternal, "could not issue a pairing code")
	}
	n.log.Info("pairing code issued", "expires", exp.UTC().Format(time.RFC3339))
	out := map[string]any{"code": code, "expires_at": exp.UnixMilli(), "issued_at": issued.UnixMilli()}
	if n.relayNow() != nil {
		n.pairLink(ctx, out)
	}
	return out, nil
}

// conversationSubscribe turns delivery of a conversation's events on or off
// for the calling connection; recent events of the conversation come first.
// Without an id it only starts the node-wide events (interrupts, approval
// requests, conversations.changed, cursor.*).
func (n *Node) conversationSubscribe(_ context.Context, c Caller, args json.RawMessage) (any, error) {
	var a struct {
		ID string `json:"id"`
		On *bool  `json:"on"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if a.ID != "" && !validConv(a.ID) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "invalid conversation id")
	}
	if c.Sub == nil {
		return nil, protocol.NewError(protocol.CodeUnsupported, "subscriptions need a /ws connection")
	}
	s := c.Sub()
	if s == nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "connection is closing")
	}
	on := a.On == nil || *a.On
	switch {
	case a.ID == "":
	case on:
		n.Events.Recent(a.ID, 1) // loads the ring from disk outside the hub lock
		n.Hub.WatchWithReplay(s, a.ID, func() []protocol.Event {
			return append(n.Events.Recent(a.ID, replayEvents), n.activityReplay(a.ID)...)
		})
	default:
		s.Watch(a.ID, false)
	}
	return map[string]bool{"ok": true}, nil
}

func (r *remote) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	switch {
	case req.URL.Path == "/pair":
		r.pair(w, req)
	case req.URL.Path == "/ws":
		r.serveWS(w, req)
	case r.static != nil:
		r.static.ServeHTTP(w, req)
	default:
		http.NotFound(w, req)
	}
}

// --- pairing ---------------------------------------------------------------

var pairCode = regexp.MustCompile(`^[0-9]{8}$`)

func (r *remote) pair(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	src := sourceIP(req)
	ok, lockedNow := r.limiter.allow(peerKey(entryTailnet, src))
	if lockedNow {
		r.n.log.Warn("pairing locked", "source", src, "minutes", int(pairLockout/time.Minute))
	}
	if !ok {
		writeError(w, http.StatusTooManyRequests, protocol.NewError(protocol.CodeUnauthorized, "too many attempts; try again later"))
		return
	}
	var body struct {
		Code      string `json:"code"`
		PublicKey string `json:"public_key"`
		Name      string `json:"name"`
		Kind      string `json:"kind"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, maxPairBody)).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, protocol.NewError(protocol.CodeBadRequest, "body must be {code, public_key, name}"))
		return
	}
	pub, err := identity.DecodePublic(body.PublicKey)
	if err != nil || identity.WeakKey(pub) {
		writeError(w, http.StatusBadRequest, protocol.NewError(protocol.CodeBadRequest, "public_key must be a base64 Ed25519 key"))
		return
	}
	name, ok := deviceName(body.Name)
	if !ok {
		writeError(w, http.StatusBadRequest, protocol.NewError(protocol.CodeBadRequest, "name must be at most 64 visible characters"))
		return
	}
	kind, ok := pairKind(body.Kind)
	if !ok {
		writeError(w, http.StatusBadRequest, protocol.NewError(protocol.CodeBadRequest, "kind must be phone or cli"))
		return
	}
	// key, name and kind are checked first so a malformed request does not burn the code
	if !pairCode.MatchString(body.Code) || r.pairer.Redeem(body.Code) != nil {
		writeError(w, http.StatusForbidden, &protocol.Error{Code: protocol.CodeUnauthorized})
		return
	}
	dev, err := r.roster.AddPaired(name, pub, "", kind, r.n.now())
	if err != nil {
		r.n.log.Error("pairing: roster not saved", "err", err.Error())
		writeError(w, http.StatusInternalServerError, &protocol.Error{Code: protocol.CodeInternal})
		return
	}
	r.n.log.Info("device paired", "device", dev.ID, "source", src)
	r.paired.add(pairedDevice{ID: dev.ID, Name: dev.Name, KeyStorage: capability.KeyExportable, Entry: entryTailnet, At: dev.PairedAt})
	r.n.acct.publishDevice(dev)
	writeJSONStatus(w, http.StatusOK, map[string]any{"device_id": dev.ID, "grants": dev.Grants, "inherit": dev.Inherit, "node_id": r.self})
}

// pairKind accepts the kind a pairing request may name. A phone or a browser
// is stored as phone. cli is stored as cli. An empty kind is how a command-line
// client pairs, and how a device paired before this field did: nothing is stored.
func pairKind(s string) (string, bool) {
	switch strings.TrimSpace(s) {
	case "":
		return "", true
	case "cli":
		return capability.KindCLI, true
	case "phone", "browser":
		return capability.KindPhone, true
	default:
		return "", false
	}
}

func deviceName(s string) (string, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "device", true
	}
	if !utf8.ValidString(s) || utf8.RuneCountInString(s) > 64 {
		return "", false
	}
	for _, c := range s {
		if unicode.IsControl(c) {
			return "", false
		}
	}
	return s, true
}

func sourceIP(req *http.Request) string {
	host, _, err := net.SplitHostPort(req.RemoteAddr)
	if err != nil {
		return req.RemoteAddr
	}
	return host
}

// pairLimiter allows pairPerMinute attempts per source (peerKey) in any
// minute; the attempt after that locks the source for pairLockout.
type pairLimiter struct {
	mu     sync.Mutex
	now    func() time.Time
	tries  map[string][]time.Time
	locked map[string]time.Time // source -> end of lock
}

func newPairLimiter(now func() time.Time) *pairLimiter {
	return &pairLimiter{now: now, tries: map[string][]time.Time{}, locked: map[string]time.Time{}}
}

// allow records one attempt; lockedNow is true for the attempt that starts
// a lock (the only one logged).
func (l *pairLimiter) allow(src string) (ok, lockedNow bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if until, locked := l.locked[src]; locked {
		if now.Before(until) {
			return false, false
		}
		delete(l.locked, src)
	}
	var recent []time.Time
	for _, at := range l.tries[src] {
		if now.Sub(at) < time.Minute {
			recent = append(recent, at)
		}
	}
	if len(recent) >= pairPerMinute {
		delete(l.tries, src)
		l.locked[src] = now.Add(pairLockout)
		return false, true
	}
	l.tries[src] = append(recent, now)
	if len(l.tries) > 1024 {
		for s, list := range l.tries {
			if len(list) == 0 || now.Sub(list[len(list)-1]) >= time.Minute {
				delete(l.tries, s)
			}
		}
	}
	return true, false
}

func writeError(w http.ResponseWriter, status int, e *protocol.Error) {
	writeJSONStatus(w, status, map[string]any{"error": e})
}

func writeJSONStatus(w http.ResponseWriter, status int, v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		status, raw = http.StatusInternalServerError, []byte(`{"error":{"code":"internal"}}`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(append(raw, '\n'))
}

// --- /ws -------------------------------------------------------------------

var deviceIDPattern = regexp.MustCompile(`^dev_[A-Z2-7]{24}$`)

func logDevice(id string) string {
	if deviceIDPattern.MatchString(id) {
		return id
	}
	return "invalid"
}

// serveWS takes a slot for the source address, upgrades, and runs a session
// on the WebSocket.
func (r *remote) serveWS(w http.ResponseWriter, req *http.Request) {
	src := sourceIP(req)
	key := peerKey(entryTailnet, src)
	if ok, reason := r.limits.admit(key); !ok {
		if r.limits.shouldLog(r.n.now()) {
			r.n.log.Warn("remote connection refused", "reason", reason, "source", src)
		}
		writeError(w, http.StatusServiceUnavailable, protocol.NewError(protocol.CodeUnavailable, "too many connections; try again later"))
		return
	}
	// same-origin browsers (the PWA) and non-browser clients only
	ws, err := websocket.Accept(w, req, nil)
	if err != nil {
		r.limits.release(key, false)
		return
	}
	ws.SetReadLimit(remoteReadLimit)
	r.serveSession(wsTransport{ws}, sessionSpec{entry: entryTailnet, source: src})
}

// wsTransport is the tailnet entry's transport: the /ws WebSocket, one text
// message of JSON per frame.
type wsTransport struct{ ws *websocket.Conn }

func (w wsTransport) Read(ctx context.Context) ([]byte, error) {
	_, frame, err := w.ws.Read(ctx)
	return frame, err
}

func (w wsTransport) Write(ctx context.Context, frame []byte) error {
	return w.ws.Write(ctx, websocket.MessageText, frame)
}

func (w wsTransport) Ping(ctx context.Context) error { return w.ws.Ping(ctx) }

func (w wsTransport) Close(code websocket.StatusCode, reason string) { _ = w.ws.Close(code, reason) }

func (w wsTransport) CloseNow() { _ = w.ws.CloseNow() }

// --- listener --------------------------------------------------------------

// serveTailnet binds listen.tailnet, retrying while the address is not up
// yet (Tailscale starting after the node), and serves the remote entry.
func (n *Node) serveTailnet() {
	addr := n.cfg.Listen.Tailnet
	warned := false
	for {
		ln, err := net.Listen("tcp", addr)
		if err == nil {
			if err := n.serveRemote(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				n.log.Error("tailnet entry stopped", "err", err.Error())
			}
			return
		}
		if !warned {
			n.log.Warn("tailnet address not available yet; retrying", "addr", addr, "err", err.Error())
			warned = true
		}
		select {
		case <-n.ctx.Done():
			return
		case <-time.After(n.tailnetRetry):
		}
	}
}

// serveRemote serves the remote entry on ln: TLS with listen.tls_cert /
// tls_key when they are set, plain HTTP with a warning otherwise.
func (n *Node) serveRemote(ln net.Listener) error {
	srv := &http.Server{Handler: n.rem, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}
	if !n.addServer(srv) {
		ln.Close()
		return http.ErrServerClosed
	}
	if n.cfg.Listen.TLSCert == "" {
		n.log.Warn("tailnet entry serves plain HTTP; set listen.tls_cert and listen.tls_key (tailscale cert) for HTTPS", "addr", ln.Addr().String())
		return srv.Serve(ln)
	}
	certs := &certFiles{cert: n.cfg.Listen.TLSCert, key: n.cfg.Listen.TLSKey}
	if _, err := certs.get(nil); err != nil {
		ln.Close()
		n.log.Error("tailnet entry not started: TLS certificate", "err", err.Error())
		return err
	}
	srv.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: certs.get}
	n.log.Info("tailnet entry", "addr", ln.Addr().String(), "tls", true)
	return srv.ServeTLS(ln, "", "")
}

// addServer registers srv for Close; false once the node is closing.
func (n *Node) addServer(srv *http.Server) bool {
	n.srvMu.Lock()
	defer n.srvMu.Unlock()
	if n.ctx.Err() != nil {
		return false
	}
	n.servers = append(n.servers, srv)
	return true
}

// certFiles reloads the key pair when either file changes, so a renewed
// `tailscale cert` takes effect without a restart.
type certFiles struct {
	cert, key string

	mu      sync.Mutex
	stamp   string
	current *tls.Certificate
}

func (c *certFiles) get(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	stamp, err := fileStamp(c.cert, c.key)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.current != nil && stamp == c.stamp {
		return c.current, nil
	}
	pair, err := tls.LoadX509KeyPair(c.cert, c.key)
	if err != nil {
		if c.current != nil {
			return c.current, nil // keep serving the last good pair while files are being replaced
		}
		return nil, err
	}
	c.current, c.stamp = &pair, stamp
	return c.current, nil
}

func fileStamp(paths ...string) (string, error) {
	var b strings.Builder
	for _, p := range paths {
		fi, err := os.Stat(p)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&b, "%d:%d;", fi.ModTime().UnixNano(), fi.Size())
	}
	return b.String(), nil
}
