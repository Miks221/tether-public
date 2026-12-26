// Package relay is tether's public relay (tether relay; design D1, D2, D5,
// D7, D10, D11). Nodes keep a control connection to it; a client's
// connection for a node is spliced, message by message, to a connection
// the node calls back with for that session. The relay reads no message:
// the client and the node run the end-to-end layer over the spliced
// connections, and the relay links neither that layer (internal/e2e) nor
// the node's authorization (internal/capability) nor the node
// (internal/node).
//
// Public endpoints, on a unix socket or a loopback address only (the TLS
// front on the relay host, nginx on 443, brings the public name in):
//
//	WSS /relay/v1/node                     a node's control connection
//	WSS /relay/v1/node/session/<sid>       a node's call back for session sid, with
//	                                       Authorization: Bearer hex(HMAC-SHA256(control secret, PrefixRelayDial ‖ sid))
//	WSS /relay/v1/node/spare/<node id>     a node's spare connection, kept open ahead of a client, with
//	                                       Authorization: Bearer hex(HMAC-SHA256(control secret, PrefixRelaySpare ‖ node id))
//	WSS /relay/v1/c/<node id>[?mode=pair]  a client's connection to a node
//	GET /relay/v1/pairable                 {"nodes":[{"id","key"}]}: connected nodes whose pairing window is open
//
//	GET /, /config.json, /sw.js, /manifest.webmanifest, /app/*
//	                                       the PWA (package web) on the relay's origin
//
// Every other path answers 404 there; /healthz and the counts are on the
// admin address, another loopback address.
//
// A control connection carries text messages of JSON, each with "v":1:
//
//	relay→node  {"v":1,"challenge":"<32 random bytes, hex>"}
//	node→relay  {"v":1,"node":id,"pub":base64,"sig":base64}
//	            sig = Ed25519(node key, PrefixRelayNode ‖ host ‖ "\n" ‖ challenge ‖ "\n" ‖ id)
//	relay→node  {"v":1,"ok":true,"control_secret":"<32 random bytes, hex>"}
//	relay→node  {"v":1,"open":sid,"addr":"<client address>","mode":"session"|"pairing"}
//	node→relay  {"v":1,"pairing_until":<unix seconds>}  0 closes the node's pairing window
//	node→relay  {"v":1,"authed":sid}                     the node authenticated the session's client
//
// A node may also keep up to two spare connections open (an old node keeps
// none, and an old relay answers 404 to the endpoint). A client's session
// takes a spare when there is one: the relay sends the open on the spare
// itself, as a text message, and splices it at once, so the client does not
// wait for the node to dial. A node that is not there when the open is
// written is dealt with as before, by an open on the control connection.
//
//	relay→node  {"v":1,"open":sid,"addr":"<client address>","mode":"session"|"pairing"}   on a spare, once
//
// The relay logs node ids, client addresses, byte counts and connection
// events only: no message, control secret, Authorization header,
// challenge, signature, pairing value or session number (sessions are
// numbered in the log instead). It writes no file but its unix socket.
package relay

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/protocol"
	"github.com/Miks221/tether-public/internal/unixsock"
	"github.com/Miks221/tether-public/web"
)

// Close codes the relay closes a connection with; the 44xx ones mean what
// they mean in the end-to-end layer. A leg of a spliced session that
// closes passes its own code and reason on to the other leg instead.
const (
	// CloseProtocol: a message out of the control protocol, or a client
	// connection for a mode the relay does not know.
	CloseProtocol = 4400
	// CloseAuth: an answer to the challenge that does not authenticate a
	// node of the roster, a node that left the roster, or a pairing session
	// outside the node's pairing window.
	CloseAuth = 4401
	// CloseOffline, reason "node-offline": the node is not in the roster or
	// not connected, did not call back within 10 seconds, or was cut.
	CloseOffline = 4404
	// CloseTimeout: a control connection did not authenticate within 10
	// seconds, or the node did not authenticate a spliced session's client
	// within 15.
	CloseTimeout = 4408
	// CloseVersion: a control message of a version this relay does not
	// speak.
	CloseVersion = protocol.CloseVersion
	// CloseTooMany: over a limit (D7).
	CloseTooMany = 4429
)

// The reasons the relay closes with; fixed texts, which other ends show.
const (
	reasonOffline   = "node-offline"
	reasonAuth      = "relay: authentication failed"
	reasonNotListed = "relay: the node is not in the roster"
	reasonPairing   = "relay: the node's pairing window is closed"
	reasonTooMany   = "relay: too many connections; try again later"
	reasonProtocol  = "relay: bad control message"
	reasonMode      = "relay: unknown mode"
	reasonVersion   = "relay: control message version not supported"
	reasonHandshake = "relay: the node did not authenticate in time"
	reasonAuthWait  = "relay: the session was not authenticated in time"
	reasonReplaced  = "relay: replaced by a newer connection"
	reasonPing      = "relay: no answer to ping"
	reasonLost      = "relay: the other leg was lost"
	reasonTooBig    = "relay: message too big"
	reasonShutdown  = "relay: shutting down"
)

const (
	// MaxClientMessage and MaxNodeMessage are the read limits of a client's
	// leg and of a node's call back: the end-to-end layer's frame limit each
	// way (1 MiB from a client, 16 MiB from a node) and 64 bytes, as
	// e2e.MaxClientMessage and e2e.MaxNodeMessage (a test holds them equal).
	MaxClientMessage = 1<<20 + 64
	MaxNodeMessage   = 16<<20 + 64
	// maxControlMessage bounds a control message: the largest, a node's
	// answer to the challenge, takes under 300 bytes.
	maxControlMessage = 4 << 10
	// copyBuffer is the piece a message is passed on in.
	copyBuffer = 32 << 10
)

// Limits (D7). A client's address is what CF-Connecting-IP says, IPv6 cut
// to its /64.
const (
	maxSessions        = 512 // sessions in all, in any state
	maxUnauthPerSource = 4   // sessions from one address whose client no node authenticated yet
	maxNewPerSource    = 20  // sessions one address opens in a minute
	maxUnauthPerNode   = 8   // sessions of one node whose client it did not authenticate yet
	maxAuthedPerNode   = 32  // sessions of one node whose client it authenticated
	maxSparesPerNode   = 2   // connections a node keeps open ahead of a client
	// Control connections that did not authenticate yet: a node connects
	// once and again after a restart, a few of them may sit behind one
	// address (computers at home), and a handshake takes 10 seconds at most;
	// 4 per address and 16 in all leave room for every node of a roster
	// while nobody can hold the handshakes up.
	maxControlPerSource = 4
	maxControlUnauth    = 16
	// maxSources bounds the addresses whose recent sessions are kept before
	// the ones without any in the last minute are dropped.
	maxSources = 4096
)

// timings of a relay; tests shorten them.
type timings struct {
	control     time.Duration // a control connection's handshake
	callback    time.Duration // a session's wait for the node's call back, after open
	auth        time.Duration // a spliced session's wait for authed
	pingEvery   time.Duration // between pings of every connection
	pingTimeout time.Duration // a ping's wait for its pong
	roster      time.Duration // between checks of the roster file
	send        time.Duration // writing a control message
}

var defaultTimings = timings{
	control: 10 * time.Second, callback: 10 * time.Second, auth: 15 * time.Second,
	pingEvery: 30 * time.Second, pingTimeout: 15 * time.Second, roster: 2 * time.Second, send: 10 * time.Second,
}

// limits of a relay (D7); tests lower them.
type limits struct {
	sessions      int // sessions in all
	sourceUnauth  int // unauthenticated sessions per address
	sourceRate    int // new sessions per address and minute
	nodeUnauth    int // unauthenticated sessions per node
	nodeAuthed    int // authenticated sessions per node
	controlUnauth int // unauthenticated control connections in all
	controlSource int // unauthenticated control connections per address
	nodeSpares    int // spare connections per node
}

var defaultLimits = limits{
	sessions: maxSessions, sourceUnauth: maxUnauthPerSource, sourceRate: maxNewPerSource,
	nodeUnauth: maxUnauthPerNode, nodeAuthed: maxAuthedPerNode, controlUnauth: maxControlUnauth, controlSource: maxControlPerSource,
	nodeSpares: maxSparesPerNode,
}

const (
	refusalLogEvery = 10 * time.Second // a kind of refusal is logged once in this
	shutdownWait    = 15 * time.Second // for connections to close when the relay stops
)

// acceptOptions are every endpoint's: no compression; the default origin
// check stays (a browser's page must come from the relay's own host).
var acceptOptions = &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled}

// Options are what New takes besides relay.toml.
type Options struct {
	Logger *slog.Logger // nil: nothing is logged
}

// Relay holds the roster, the nodes' control connections and the sessions.
type Relay struct {
	cfg  config.Relay
	host string // cfg.Host in lower case: what nodes sign
	page http.Handler
	log  *slog.Logger
	t    timings
	l    limits
	now  func() time.Time // for the minute of new sessions and the pairing windows

	mu         sync.Mutex
	roster     map[string]ed25519.PublicKey // nil while the roster file is unusable
	rosterRead bool                         // the roster file was checked once
	stamp      string                       // modification time and size of the roster file as last read
	nodes      map[string]*nodeState        // nodes with a control connection or sessions
	sessions   map[string]*session          // by session number, until they end
	all        int                          // sessions
	unauthBy   map[string]int               // unauthenticated sessions by address
	recentBy   map[string][]time.Time       // session starts in the last minute by address
	handshakes map[*control]struct{}        // control connections not authenticated yet
	ctlBy      map[string]int               // the same, counted by address
	seq        int                          // sessions so far: their numbers in the log
	refusals   map[string]time.Time         // when each kind of refusal was last logged
	closing    bool
	wg         sync.WaitGroup // the connections being served
}

// nodeState is a node's control connection and sessions.
type nodeState struct {
	ctl      *control // its authenticated control connection; nil while it has none
	sessions map[*session]struct{}
	unauth   int      // its sessions whose client it did not authenticate yet
	authed   int      // the others
	spares   []*spare // its spare connections no session took yet
}

// New returns a relay for cfg, its roster read once.
func New(cfg config.Relay, opts Options) (*Relay, error) {
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("relay: %w", err)
	}
	log := opts.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	r := &Relay{
		cfg: cfg, host: strings.ToLower(cfg.Host), page: web.RelayHandler(cfg.Host), log: log, t: defaultTimings, l: defaultLimits, now: time.Now,
		nodes: map[string]*nodeState{}, sessions: map[string]*session{}, unauthBy: map[string]int{},
		recentBy: map[string][]time.Time{}, handshakes: map[*control]struct{}{}, ctlBy: map[string]int{}, refusals: map[string]time.Time{},
	}
	r.checkRoster()
	return r, nil
}

// Run listens on cfg.Listen and cfg.Admin and serves until ctx ends.
func (r *Relay) Run(ctx context.Context) error {
	public, err := listenPublic(r.cfg)
	if err != nil {
		return err
	}
	admin, err := net.Listen("tcp", r.cfg.Admin)
	if err != nil {
		public.Close()
		return fmt.Errorf("relay: admin listener %s: %w", r.cfg.Admin, err)
	}
	return r.Serve(ctx, public, admin)
}

// Serve serves the public endpoints on public and the admin ones on admin
// until ctx ends (or a listener fails), then closes both listeners and
// every connection.
func (r *Relay) Serve(ctx context.Context, public, admin net.Listener) error {
	errLog := slog.NewLogLogger(r.log.Handler(), slog.LevelWarn)
	pub := &http.Server{Handler: http.HandlerFunc(r.route), ReadHeaderTimeout: 10 * time.Second, ErrorLog: errLog}
	adm := &http.Server{Handler: r.admin(), ReadHeaderTimeout: 10 * time.Second, ErrorLog: errLog}
	watch, stopWatch := context.WithCancel(ctx)
	defer stopWatch()
	go r.watchRoster(watch)
	failed := make(chan error, 2)
	go func() { failed <- pub.Serve(public) }()
	go func() { failed <- adm.Serve(admin) }()
	r.log.Info("relay listening", "addr", public.Addr().String(), "admin", admin.Addr().String())
	var err error
	select {
	case <-ctx.Done():
	case err = <-failed:
	}
	_ = pub.Close()
	_ = adm.Close()
	r.shutdown()
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("relay: %w", err)
	}
	return nil
}

// route serves the public endpoints.
func (r *Relay) route(w http.ResponseWriter, req *http.Request) {
	path := req.URL.Path
	if path == "/relay/v1/node" {
		r.serveControl(w, req)
		return
	}
	if sid, ok := strings.CutPrefix(path, "/relay/v1/node/session/"); ok {
		r.serveCallBack(w, req, sid)
		return
	}
	if node, ok := strings.CutPrefix(path, "/relay/v1/node/spare/"); ok {
		r.serveSpare(w, req, node)
		return
	}
	if node, ok := strings.CutPrefix(path, "/relay/v1/c/"); ok && node != "" {
		r.serveClient(w, req, node)
		return
	}
	if path == "/relay/v1/pairable" && req.Method == http.MethodGet {
		r.servePairable(w)
		return
	}
	if strings.HasPrefix(path, "/relay/") {
		http.NotFound(w, req)
		return
	}
	r.page.ServeHTTP(w, req)
}

// servePairable lists the nodes that take pairing sessions now: in the
// roster, connected, pairing window open. Ids and public keys only (what a
// pairing link carries); the page pins the key it pairs with, and the
// node's N1 must be signed by it. The relay serves the page itself, so
// trusting it for this list adds no trust the page did not already need.
func (r *Relay) servePairable(w http.ResponseWriter) {
	now := r.now().Unix()
	type entry struct {
		ID  string `json:"id"`
		Key string `json:"key"`
	}
	out := []entry{}
	r.mu.Lock()
	for id, n := range r.nodes {
		pub := r.roster[id]
		if pub == nil || n.ctl == nil || n.ctl.ended() || now >= n.ctl.pairingUntil {
			continue
		}
		out = append(out, entry{ID: id, Key: base64.StdEncoding.EncodeToString(pub)})
	}
	r.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	w.Header().Set("Cache-Control", "no-store")
	respondJSON(w, http.StatusOK, map[string]any{"nodes": out})
}

// admin serves /healthz (503 while the roster is unusable) and the counts.
func (r *Relay) admin() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		r.mu.Lock()
		ok := r.roster != nil
		r.mu.Unlock()
		status := http.StatusOK
		if !ok {
			status = http.StatusServiceUnavailable
		}
		respondJSON(w, status, map[string]bool{"ok": ok})
	})
	mux.HandleFunc("GET /counts", func(w http.ResponseWriter, _ *http.Request) { respondJSON(w, http.StatusOK, r.counts()) })
	return mux
}

// counts are the admin endpoint's numbers, nothing else.
type counts struct {
	NodesListed     int `json:"nodes_listed"`
	NodesConnected  int `json:"nodes_connected"`
	ControlsPending int `json:"controls_unauthenticated"`
	SessionsWaiting int `json:"sessions_waiting"` // open sent, no call back yet
	SessionsUnauth  int `json:"sessions_unauthenticated"`
	SessionsAuthed  int `json:"sessions_authenticated"`
	Sessions        int `json:"sessions"`
	Spares          int `json:"spares"` // spare connections no session took yet
}

func (r *Relay) counts() counts {
	r.mu.Lock()
	defer r.mu.Unlock()
	c := counts{NodesListed: len(r.roster), ControlsPending: len(r.handshakes), Sessions: r.all}
	for _, n := range r.nodes {
		if n.ctl != nil {
			c.NodesConnected++
		}
		c.SessionsUnauth += n.unauth
		c.SessionsAuthed += n.authed
		c.Spares += len(n.spares)
	}
	for _, s := range r.sessions {
		if s.state == waiting {
			c.SessionsWaiting++
		}
	}
	return c
}

func respondJSON(w http.ResponseWriter, status int, v any) {
	body, _ := json.Marshal(v)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(append(body, '\n'))
}

// track counts a connection the relay serves until it stops; false once
// it is stopping.
func (r *Relay) track() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closing {
		return false
	}
	r.wg.Add(1)
	return true
}

// shutdown ends every control connection and session and waits a while
// for them to close.
func (r *Relay) shutdown() {
	r.mu.Lock()
	r.closing = true
	for c := range r.handshakes {
		c.stop(int(websocket.StatusGoingAway), reasonShutdown)
	}
	for _, n := range r.nodes {
		if n.ctl != nil {
			n.ctl.stop(int(websocket.StatusGoingAway), reasonShutdown)
		}
		r.dropSparesLocked(n, nil, int(websocket.StatusGoingAway), reasonShutdown)
		for s := range n.sessions {
			r.endLocked(s, int(websocket.StatusGoingAway), reasonShutdown)
		}
	}
	r.mu.Unlock()
	done := make(chan struct{})
	go func() {
		r.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(shutdownWait):
		r.log.Warn("connections still closing as the relay stops")
	}
}

// nodeLocked is node's state, made when it has none.
func (r *Relay) nodeLocked(node string) *nodeState {
	n := r.nodes[node]
	if n == nil {
		n = &nodeState{sessions: map[*session]struct{}{}}
		r.nodes[node] = n
	}
	return n
}

// forgetLocked drops node's state once it has no control connection and
// no session.
func (r *Relay) forgetLocked(node string) {
	if n := r.nodes[node]; n != nil && n.ctl == nil && len(n.sessions) == 0 {
		delete(r.nodes, node)
	}
}

// refused logs a refusal, each kind at most once per refusalLogEvery, so a
// flood of them does not flood the log.
func (r *Relay) refused(msg, why string, args ...any) {
	now := time.Now()
	r.mu.Lock()
	last, seen := r.refusals[why]
	ok := !seen || now.Sub(last) >= refusalLogEvery
	if ok {
		r.refusals[why] = now
	}
	r.mu.Unlock()
	if ok {
		r.log.Warn(msg, append([]any{"reason", why}, args...)...)
	}
}

// clientAddr is the client's address as the TLS front gives it in
// CF-Connecting-IP (nginx overwrites it with the peer address; cloudflared
// filled it the same way), an IPv6 one cut to its /64: what the limits count
// under and what the node is told. The relay only listens on loopback or a
// unix socket, where that front is what connects, so the header is taken as
// it comes; a missing or malformed one is "unknown".
func clientAddr(req *http.Request) string {
	ip, err := netip.ParseAddr(strings.TrimSpace(req.Header.Get("CF-Connecting-IP")))
	if err != nil {
		return "unknown"
	}
	ip = ip.Unmap().WithZone("")
	if ip.Is4() {
		return ip.String()
	}
	p, err := ip.Prefix(64)
	if err != nil {
		return "unknown"
	}
	return p.String()
}

// validNodeID: the form of a node id, "dev_" and 24 base32 characters.
func validNodeID(id string) bool {
	rest, ok := strings.CutPrefix(id, "dev_")
	if !ok || len(rest) != 24 {
		return false
	}
	for i := 0; i < len(rest); i++ {
		if c := rest[i]; !(c >= 'A' && c <= 'Z' || c >= '2' && c <= '7') {
			return false
		}
	}
	return true
}

// logNode is a node id fit for the log: one that is not of the form is
// "invalid".
func logNode(id string) string {
	if validNodeID(id) {
		return id
	}
	return "invalid"
}

// randomHex is n random bytes in hex.
func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b) // never fails (crypto/rand)
	return hex.EncodeToString(b)
}

// listenPublic listens on cfg.Listen: a unix socket (mode 0660, for nginx's
// group) or a loopback address. A socket a relay that died left behind is
// replaced; one in use, or anything that is not a socket, is refused.
func listenPublic(cfg config.Relay) (net.Listener, error) {
	if path, ok := cfg.UnixSocket(); ok {
		ln, err := unixsock.Listen(path, 0o660)
		if err != nil {
			return nil, fmt.Errorf("relay: %w", err)
		}
		return ln, nil
	}
	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return nil, fmt.Errorf("relay: listen on %s: %w", cfg.Listen, err)
	}
	return ln, nil
}
