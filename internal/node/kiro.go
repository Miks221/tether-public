package node

// Kiro's agent (Agent Focus). The conversation list and messages come from
// Kiro's session store on disk. Live work goes through each Kiro window's
// agent server (AgentMuxServer), which the node joins as an observer, as
// Agent Focus is itself a client of it. tether's bridge extension in Kiro
// tells the node where those servers listen and starts conversations: it
// connects to GET /kiro-bridge on the loopback entry and runs the handshake
// of Cursor's patch bridge under its own key (kiro-bridge.key): {challenge};
// {hmac, nonce, bridge, hello:{version}}; {ok, proof}; then it sends
// {hello:{folders, version}}, endpoint reports ({op:"endpoints", data}) and
// answers to node requests ({id, op, args} -> {id, ok, result | error}).
// Endpoint tokens stay in memory and out of logs and errors.

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/kiro"
	"github.com/Miks221/tether-public/internal/protocol"
)

const (
	kiroTick          = 2 * time.Second
	kiroDialTimeout   = 10 * time.Second
	kiroCallTimeout   = 15 * time.Second
	kiroCreateTimeout = 20 * time.Second
	kiroStartWait     = 5 * time.Second // after a prompt, for the window to report the turn running
	kiroAskLife       = 5 * time.Minute // Kiro drops an unanswered request then
	kiroRetryMin      = 2 * time.Second
	kiroRetryMax      = time.Minute
	maxKiroWindows    = 64
	maxKiroAsks       = 256
)

// kiroHost is the node's side of Kiro.
type kiroHost struct {
	paths    kiro.Paths
	disabled bool
	reader   *kiro.Reader
	open     func(ctx context.Context, dir string) error // opens a folder in Kiro; tests replace it

	mu      sync.Mutex
	bridges map[int]*kiroBridge
	next    int
	windows map[int]*kiroWindow // by agent server port
	live    map[string]kiroLive // by conversation, as the windows report them
	asks    map[string]kiroAsk  // open approvals and questions, by tool call id
	tombs   map[string]kiroTomb // requests cleared here, by tool call id, until their life is over
	// conversations whose open requests are not all known, by their
	// window's port: its connection ended, or it was already waiting when
	// the window connected (a window that connects is not told the requests
	// already open), or a request did not fit. Known again once the
	// conversation waits on nothing.
	away    map[string]int
	sending map[string]bool     // conversations a send or new conversation is starting in
	stream  map[string]bool     // conversations whose live line comes from session/update, not the jsonl poll
	says    map[string]*kiroSay // a reply still being written, by conversation; the text is not logged
	ended   []string            // conversations whose window stopped reporting them busy, for kiroAutoContinue
	// turn starts and ends for the queue, taken under the same lock
	// (kiroTurnEdgesLocked, hostqueue.go)
	turnEdges []kiroTurnEdge
	// automatic 继续 after a turn failed on the network (kiro_auto.go):
	autoStreak  map[string]int    // by conversation: 继续 sent in a row without a turn that ended well
	autoDone    map[string]string // by conversation: the failed turn last handled
	autoPending map[string]int    // by conversation: automatic 继续 checks under way; a mail wake gives way to them
	// idleHook is told when a conversation may have become free for a mail
	// wake (an automatic 继续 check ended) and, with "", when a window
	// connected; set once before the node starts (mail.go).
	idleHook  func(conv string)
	closed    bool
	runs      sync.WaitGroup // dials, window watchers and turns
	beginBusy func()
	endBusy   func()
}

type kiroBridge struct {
	id      int
	ws      *websocket.Conn
	done    chan struct{} // closed when its read loop has ended
	folders []string      // its window's folders, as last reported; kiroHost.mu
	ports   map[int]bool  // the endpoints it last reported; kiroHost.mu

	mu      sync.Mutex
	seq     int
	pending map[string]chan bridgeReply
}

type kiroWindow struct {
	ep      kiro.Endpoint
	from    map[int]bool // bridges reporting it
	conn    *kiroConn    // the connection being dialled or up; nil without one
	mux     *kiro.Mux    // set once conn is up
	fails   int
	retryAt time.Time
}

// kiroConn is one connection to a window. What it sends counts only while
// it is its window's conn; until its first list has been taken, it is held.
type kiroConn struct {
	ready   bool
	early   []kiro.Incoming
	dropped bool // early overflowed
}

const (
	maxKiroEarly = 256
	maxKiroLive  = 4096
	maxKiroIDs   = 256
)

type kiroLive struct {
	status string
	port   int
}

type kiroAsk struct {
	kiro.Ask
	port int
	at   time.Time
}

// kiroTomb is all that is left of a cleared request.
type kiroTomb struct {
	conv  string
	until time.Time
}

// kiroEvent is an event decided under kiroHost.mu, emitted after it.
type kiroEvent struct {
	conv string
	data map[string]any
}

// kiroSay is the reply text a window has streamed for one conversation.
// sent is what clients were last told; the timer sends the rest after the
// activity gap. The text is not written to the log or the event store.
type kiroSay struct {
	text  string
	trunc bool
	sent  string
	at    time.Time
	timer *time.Timer
}

func newKiroHost(cfg config.Kiro) *kiroHost {
	p := kiro.Discover(cfg.Home, cfg.Executable)
	return &kiroHost{
		paths: p, disabled: cfg.Disabled, reader: kiro.NewReader(p), open: p.OpenFolder,
		bridges: map[int]*kiroBridge{}, windows: map[int]*kiroWindow{}, live: map[string]kiroLive{},
		asks: map[string]kiroAsk{}, tombs: map[string]kiroTomb{}, away: map[string]int{}, sending: map[string]bool{},
		stream: map[string]bool{}, says: map[string]*kiroSay{},
		autoStreak: map[string]int{}, autoDone: map[string]string{}, autoPending: map[string]int{},
	}
}

func (n *Node) registerKiro() {
	n.Handle(string(capability.KiroStatus), n.kiroStatus)
	n.Handle(string(capability.KiroConversationsList), n.kiroList)
	n.Handle(string(capability.KiroConversationRead), n.withOrigin(hostKiro, n.kiroRead))
	n.Handle(string(capability.KiroConversationSend), n.kiroSend)
	n.Handle(string(capability.KiroConversationNew), n.kiroNew)
	n.Handle(string(capability.KiroInterrupt), n.kiroInterrupt)
	n.Handle(string(capability.KiroInteractionRespond), n.kiroRespond)
	n.Handle(string(capability.KiroOpen), n.kiroOpen)
	n.Handle(string(capability.KiroModels), n.kiroModels)
}

var kiroWordPattern = regexp.MustCompile(`^[a-z_]{1,32}$`)

// kiroWord keeps one of Kiro's protocol words (a stop reason, a tool kind)
// for logs and events, "other" for anything else.
func kiroWord(s string) string {
	if kiroWordPattern.MatchString(s) {
		return s
	}
	return "other"
}

func (n *Node) emitKiro(evs []kiroEvent) {
	for _, e := range evs {
		if tc, ok := e.data["ask_cleared"].(string); ok {
			n.askGone(hostKiro, e.conv, tc)
		}
		n.EmitData(protocol.EventConversation, e.conv, e.data)
	}
}

// ---- bridge ----

type kiroHello struct {
	Folders []string `json:"folders"`
	Version string   `json:"version"`
}

func (n *Node) serveKiroBridge(w http.ResponseWriter, r *http.Request) {
	h := n.kiro
	// the bridge runs in Kiro's extension host, which sends no Origin; a
	// request with one comes from a web page and learns nothing more
	if r.Header.Get("Origin") != "" {
		n.log.Warn("kiro bridge refused", "reason", "origin")
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if h.disabled {
		http.Error(w, "kiro disabled", http.StatusServiceUnavailable)
		return
	}
	key, err := config.ReadKeyFile(n.cfg.KiroBridgeKeyPath())
	if err != nil {
		http.Error(w, "kiro bridge not configured", http.StatusServiceUnavailable)
		return
	}
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	ws.SetReadLimit(maxBridgeMessage)
	hello, refused := n.kiroHandshake(r.Context(), ws, key)
	if refused != "" {
		if refused == refusedOutdated {
			n.log.Warn("kiro bridge refused", "reason", refused, "fix", "the bridge in Kiro comes from another tether build: run tether kiro bridge install, then reload the Kiro windows")
		} else {
			n.log.Warn("kiro bridge refused", "reason", refused)
		}
		ws.Close(websocket.StatusPolicyViolation, "unauthorized")
		return
	}
	b := &kiroBridge{ws: ws, done: make(chan struct{}), folders: hello.Folders, ports: map[int]bool{}, pending: map[string]chan bridgeReply{}}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		ws.CloseNow()
		return
	}
	h.next++
	b.id = h.next
	h.bridges[b.id] = b
	h.runs.Add(1)
	h.mu.Unlock()
	defer h.runs.Done()
	n.log.Info("kiro bridge connected", "conn", b.id, "version", logVersion(hello.Version), "folders", len(hello.Folders))
	n.kiroReadLoop(b)
	close(b.done)
	n.kiroEndpoints(b, nil, nil)
	h.mu.Lock()
	delete(h.bridges, b.id)
	h.mu.Unlock()
	ws.CloseNow()
	n.log.Info("kiro bridge disconnected", "conn", b.id)
}

// kiroHandshake runs the challenge; "" when the bridge is in. As with
// Cursor's bridge, the key is checked before the protocol, and only a key
// holder gets the node's proof.
func (n *Node) kiroHandshake(ctx context.Context, ws *websocket.Conn, key []byte) (kiroHello, string) {
	ctx, cancel := context.WithTimeout(ctx, bridgeAuthTimeout)
	defer cancel()
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return kiroHello{}, refusedAuth
	}
	challenge := hex.EncodeToString(raw)
	if err := wsjson.Write(ctx, ws, map[string]string{"challenge": challenge}); err != nil {
		return kiroHello{}, refusedAuth
	}
	var resp struct {
		HMAC   string `json:"hmac"`
		Nonce  string `json:"nonce"`
		Bridge int    `json:"bridge"`
	}
	if err := wsjson.Read(ctx, ws, &resp); err != nil {
		return kiroHello{}, refusedAuth
	}
	got, err := hex.DecodeString(resp.HMAC)
	if err != nil || !hmac.Equal(got, bridgeMAC(key, challenge)) {
		return kiroHello{}, refusedAuth
	}
	if resp.Bridge != kiro.BridgeProtocol {
		return kiroHello{}, refusedOutdated
	}
	if !hex64.MatchString(resp.Nonce) {
		return kiroHello{}, refusedAuth
	}
	proof := hex.EncodeToString(bridgeMAC(key, nodeProofPrefix+resp.Nonce+"|"+challenge))
	if err := wsjson.Write(ctx, ws, map[string]any{"ok": true, "proof": proof}); err != nil {
		return kiroHello{}, refusedAuth
	}
	nctx, ncancel := context.WithTimeout(n.ctx, bridgeNameTimeout)
	defer ncancel()
	var named struct {
		Hello *kiroHello `json:"hello"`
	}
	if err := wsjson.Read(nctx, ws, &named); err != nil || named.Hello == nil {
		return kiroHello{}, refusedUnnamed
	}
	hello := *named.Hello
	if !kiro.ValidFolders(hello.Folders) {
		return kiroHello{}, refusedUnnamed
	}
	return hello, ""
}

func (n *Node) kiroReadLoop(b *kiroBridge) {
	for {
		var msg struct {
			ID      string          `json:"id"`
			OK      bool            `json:"ok"`
			Result  json.RawMessage `json:"result"`
			Error   string          `json:"error"`
			Op      string          `json:"op"`
			Data    json.RawMessage `json:"data"`
			Folders []string        `json:"folders"`
		}
		if err := wsjson.Read(n.ctx, b.ws, &msg); err != nil {
			return
		}
		switch {
		case msg.Op == "endpoints":
			var eps []kiro.Endpoint
			if json.Unmarshal(msg.Data, &eps) == nil {
				folders := msg.Folders
				if !kiro.ValidFolders(folders) {
					folders = []string{} // a bad report claims no folder, not the last one
				}
				n.kiroEndpoints(b, eps, folders)
			}
		case msg.ID != "":
			b.mu.Lock()
			ch := b.pending[msg.ID]
			b.mu.Unlock()
			if ch != nil {
				select {
				case ch <- bridgeReply{OK: msg.OK, Result: msg.Result, Error: msg.Error}:
				default: // a second answer to one request
				}
			}
		}
	}
}

// call sends one request to a bridge and waits for its answer.
func (b *kiroBridge) call(ctx context.Context, op string, args any, timeout time.Duration) (json.RawMessage, error) {
	if args == nil {
		args = map[string]any{}
	}
	ch := make(chan bridgeReply, 1)
	b.mu.Lock()
	b.seq++
	id := strconv.Itoa(b.seq)
	b.pending[id] = ch
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		delete(b.pending, id)
		b.mu.Unlock()
	}()
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := wsjson.Write(ctx, b.ws, map[string]any{"id": id, "op": op, "args": args}); err != nil {
		return nil, err
	}
	select {
	case r := <-ch:
		if !r.OK {
			return nil, &errBridge{reason: "failed"}
		}
		return r.Result, nil
	case <-b.done:
		return nil, &errBridge{reason: "disconnected"}
	case <-ctx.Done():
		return nil, errBridgeTimeout
	}
}

// ---- windows ----

// kiroEndpoints records what bridge b reports (nil once it has left), and
// its window's folders when given. Every bridge may report every window, so
// windows are kept by port; one that no bridge reports any longer is closed
// and forgotten.
func (n *Node) kiroEndpoints(b *kiroBridge, eps []kiro.Endpoint, folders []string) {
	h := n.kiro
	var gone []*kiro.Mux
	var evs []kiroEvent
	h.mu.Lock()
	if folders != nil {
		b.folders = folders
	}
	seen := map[int]bool{}
	for _, ep := range eps {
		if len(seen) >= maxKiroWindows || !ep.Valid() || seen[ep.Port] {
			continue
		}
		seen[ep.Port] = true
		w := h.windows[ep.Port]
		if w != nil && w.ep.Token != ep.Token { // another window on the port
			m, e := h.dropLocked(ep.Port)
			gone, evs, w = append(gone, m), append(evs, e...), nil
		}
		if w == nil {
			w = &kiroWindow{from: map[int]bool{}}
			h.windows[ep.Port] = w
		}
		w.ep = ep
		w.from[b.id] = true
	}
	for port := range b.ports {
		if w := h.windows[port]; w != nil && !seen[port] {
			delete(w.from, b.id)
			if len(w.from) == 0 {
				m, e := h.dropLocked(port)
				gone, evs = append(gone, m), append(evs, e...)
			}
		}
	}
	b.ports = seen
	h.mu.Unlock()
	for _, m := range gone {
		if m != nil {
			m.Close()
		}
	}
	n.emitKiro(evs)
	n.noteHost(hostKiro)
	n.kiroDialDue()
}

// dropLocked forgets a window and what it reported; it returns its
// connection for the caller to close.
func (h *kiroHost) dropLocked(port int) (*kiro.Mux, []kiroEvent) {
	w := h.windows[port]
	if w == nil {
		return nil, nil
	}
	delete(h.windows, port)
	h.backLocked(port) // its requests went with it
	return w.mux, h.forgetPortLocked(port)
}

// awayLocked marks the conversations window port reported as away.
func (h *kiroHost) awayLocked(port int) {
	for id, l := range h.live {
		if l.port == port {
			h.away[id] = port
		}
	}
	for _, a := range h.asks {
		if a.port == port {
			h.away[a.Session] = port
		}
	}
}

// backLocked: window port told its requests again, or is gone for good.
func (h *kiroHost) backLocked(port int) {
	for id, p := range h.away {
		if p == port {
			delete(h.away, id)
		}
	}
}

// connectedLocked marks the conversations of a window that just connected
// whose open requests it was not told: it is not told the requests already
// open, and its list and what came while it was taken are in no known
// order, so either one waiting (or something dropped) leaves them unknown.
func (h *kiroHost) connectedLocked(port int, list []kiro.LiveSession, dropped bool) {
	for _, s := range list {
		if l, ok := h.live[s.ID]; ok && (kiro.Waiting(s.Status) || kiro.Waiting(l.status) || dropped) {
			h.away[s.ID] = port
		}
	}
}

// forgetPortLocked drops the live statuses and open requests a window
// reported.
func (h *kiroHost) forgetPortLocked(port int) []kiroEvent {
	var evs []kiroEvent
	for id, l := range h.live {
		if l.port == port {
			delete(h.live, id)
			if kiro.Busy(l.status) || kiro.Waiting(l.status) {
				evs = append(evs, kiroEvent{id, map[string]any{"type": "kiro", "generating": false, "status": ""}})
			}
		}
	}
	for tc, a := range h.asks {
		if a.port == port {
			delete(h.asks, tc)
			evs = append(evs, kiroEvent{a.Session, map[string]any{"type": "kiro", "ask_cleared": tc}})
		}
	}
	return evs
}

// kiroDialDue connects to the windows without a connection whose retry
// time has come.
func (n *Node) kiroDialDue() {
	h := n.kiro
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	now := n.now()
	for port, w := range h.windows {
		if w.conn != nil || now.Before(w.retryAt) {
			continue
		}
		c := &kiroConn{}
		w.conn = c
		h.runs.Add(1)
		go n.kiroDial(port, w, c, w.ep)
	}
}

// kiroDial connects c to window w and takes its conversation list; the
// result counts only while w is still the window on port and c its conn.
func (n *Node) kiroDial(port int, w *kiroWindow, c *kiroConn, ep kiro.Endpoint) {
	h := n.kiro
	defer h.runs.Done()
	ctx, cancel := context.WithTimeout(n.ctx, kiroDialTimeout)
	defer cancel()
	m, err := kiro.DialMux(ctx, ep, n.version, func(in kiro.Incoming) { n.kiroIncoming(port, w, c, in) })
	var list []kiro.LiveSession
	if err == nil {
		if list, err = m.List(ctx, ep.Folders); err != nil {
			m.Close()
		}
	}
	h.mu.Lock()
	if h.closed || h.windows[port] != w || w.conn != c {
		h.mu.Unlock()
		if err == nil {
			m.Close()
		}
		return
	}
	if err != nil {
		w.conn = nil
		w.fails++
		w.retryAt = n.now().Add(min(kiroRetryMin<<min(w.fails-1, 5), kiroRetryMax))
		first := w.fails == 1
		h.mu.Unlock()
		if first {
			n.log.Warn("kiro window unreachable", "window", ep, "err", logReason(err.Error()))
		}
		return
	}
	w.mux, w.fails, c.ready = m, 0, true
	var evs []kiroEvent
	var ids []string
	var asks []kiro.Ask
	for _, s := range list {
		if e, changed := h.setLiveLocked(s, port); changed {
			evs, ids = append(evs, e...), addKiroID(ids, s.ID)
		}
	}
	for _, in := range c.early {
		e, i, a := h.applyLocked(port, in, n.now())
		evs, asks = append(evs, e...), append(asks, a...)
		for _, id := range i {
			ids = addKiroID(ids, id)
		}
	}
	held := append([]kiro.Incoming(nil), c.early...)
	c.early = nil
	h.backLocked(port)
	h.connectedLocked(port, list, c.dropped)
	h.runs.Add(1)
	ended := h.takeEndedLocked()
	turnEnds := n.kiroTurnEdgesLocked()
	hook := h.idleHook
	h.mu.Unlock()
	go func() {
		defer h.runs.Done()
		<-m.Done()
		n.kiroClosed(port, m)
	}()
	n.log.Info("kiro window connected", "window", ep, "conversations", len(list))
	n.kiroFlush(evs, ids, asks)
	for _, in := range held {
		n.kiroProgress(in)
	}
	n.kiroAutoCheck(ended)
	n.kiroQueueEnds(turnEnds)
	if hook != nil {
		hook("") // a window connected: a mail wake that waited for it looks again
	}
}

// kiroClosed: a window's connection ended (the window closed or reloaded);
// it is dialled again while a bridge still reports it.
func (n *Node) kiroClosed(port int, m *kiro.Mux) {
	h := n.kiro
	h.mu.Lock()
	w := h.windows[port]
	if w == nil || w.mux != m {
		h.mu.Unlock()
		return
	}
	w.mux, w.conn, w.retryAt = nil, nil, n.now().Add(kiroRetryMin)
	ep := w.ep
	h.awayLocked(port)
	evs := h.forgetPortLocked(port)
	h.mu.Unlock()
	n.log.Info("kiro window disconnected", "window", ep)
	n.emitKiro(evs)
	n.noteHost(hostKiro)
}

func addKiroID(ids []string, id string) []string {
	if len(ids) >= maxKiroIDs || slices.Contains(ids, id) {
		return ids
	}
	return append(ids, id)
}

// setLiveLocked records a conversation's status; changed when it differs
// from what the node knew.
func (h *kiroHost) setLiveLocked(s kiro.LiveSession, port int) ([]kiroEvent, bool) {
	prev, had := h.live[s.ID]
	if !had && len(h.live) >= maxKiroLive {
		return nil, false
	}
	h.live[s.ID] = kiroLive{status: s.Status, port: port}
	if !kiro.Waiting(s.Status) {
		delete(h.away, s.ID)
	}
	if had && kiro.Busy(prev.status) && !kiro.Busy(s.Status) {
		h.ended = append(h.ended, s.ID) // a turn may have just ended: kiroAutoContinue looks at how
		delete(h.stream, s.ID)          // the next turn may have to fall back to the jsonl again
	}
	if kiro.Busy(s.Status) && !(had && kiro.Busy(prev.status)) {
		h.dropSayLocked(s.ID) // the previous reply is done; a new turn starts its own
	}
	if busy := kiro.Busy(s.Status); busy && !(had && kiro.Busy(prev.status)) || !busy && had && prev.status != s.Status {
		h.turnEdges = append(h.turnEdges, kiroTurnEdge{s.ID, busy})
	}
	var evs []kiroEvent
	// the wait is over, its requests answered (in Kiro or here)
	if waited := had && kiro.Waiting(prev.status); !kiro.Busy(s.Status) && !kiro.Waiting(s.Status) || waited && kiro.Busy(s.Status) {
		evs = h.clearAsksLocked(s.ID)
	}
	if had && prev.status == s.Status {
		return evs, len(evs) > 0
	}
	evs = append(evs, kiroEvent{s.ID, map[string]any{"type": "kiro", "generating": kiro.Busy(s.Status), "status": s.Status}})
	return evs, true
}

func (h *kiroHost) clearAsksLocked(conv string) []kiroEvent {
	var evs []kiroEvent
	for tc, a := range h.asks {
		if a.Session == conv {
			h.buryLocked(a)
			evs = append(evs, kiroEvent{conv, map[string]any{"type": "kiro", "ask_cleared": tc}})
		}
	}
	return evs
}

// buryLocked drops an open request that was answered, its wait over or
// expired, and leaves a tomb until its life is over: a late answer to it is
// resolved even while its window is away. When the tombs are full the one
// ending first goes; a late answer to it is then resolved only while the
// node knows every request its conversation waits on, else told to read
// again.
func (h *kiroHost) buryLocked(a kiroAsk) {
	delete(h.asks, a.ToolCallID)
	if len(h.tombs) >= maxKiroAsks {
		first := ""
		for tc, t := range h.tombs {
			if first == "" || t.until.Before(h.tombs[first].until) {
				first = tc
			}
		}
		delete(h.tombs, first)
	}
	h.tombs[a.ToolCallID] = kiroTomb{conv: a.Session, until: a.at.Add(kiroAskLife)}
}

// kiroIncoming takes what connection c of window w sends every client. It
// runs on the connection's read loop and must not wait on it. A connection
// that is no longer its window's counts for nothing; until its first list
// has been taken, what it sends is held.
func (n *Node) kiroIncoming(port int, w *kiroWindow, c *kiroConn, in kiro.Incoming) {
	h := n.kiro
	h.mu.Lock()
	if h.windows[port] != w || w.conn != c {
		h.mu.Unlock()
		return
	}
	if !c.ready {
		first := false
		if len(c.early) < maxKiroEarly {
			c.early = append(c.early, in)
		} else if !c.dropped {
			c.dropped, first = true, true
		}
		h.mu.Unlock()
		if first {
			n.log.Warn("kiro window sent too much while connecting; a status may lag until it changes again", "port", port)
		}
		return
	}
	evs, ids, asks := h.applyLocked(port, in, n.now())
	ended := h.takeEndedLocked()
	turnEnds := n.kiroTurnEdgesLocked()
	h.mu.Unlock()
	n.kiroFlush(evs, ids, asks)
	n.kiroProgress(in)
	n.kiroAutoCheck(ended)
	n.kiroQueueEnds(turnEnds)
}

// applyLocked records a window's status change or request.
func (h *kiroHost) applyLocked(port int, in kiro.Incoming, now time.Time) (evs []kiroEvent, ids []string, asks []kiro.Ask) {
	if a, ok := kiro.ParseAsk(in); ok {
		if _, had := h.asks[a.ToolCallID]; !had && len(h.asks) >= maxKiroAsks {
			if _, ok := h.live[a.Session]; ok || len(h.away) < maxKiroLive {
				h.away[a.Session] = port
			}
			return nil, nil, nil
		}
		h.asks[a.ToolCallID] = kiroAsk{Ask: a, port: port, at: now}
		return nil, nil, []kiro.Ask{a}
	}
	if in.Method != "_kiro/sessions/changed" {
		return nil, nil, nil
	}
	up, del := kiro.SessionsChanged(in.Params)
	for _, s := range up {
		e, _ := h.setLiveLocked(s, port)
		evs, ids = append(evs, e...), addKiroID(ids, s.ID)
	}
	for _, id := range del {
		if l, ok := h.live[id]; ok && l.port == port {
			delete(h.live, id)
			if kiro.Busy(l.status) || kiro.Waiting(l.status) {
				evs = append(evs, kiroEvent{id, map[string]any{"type": "kiro", "generating": false, "status": ""}})
			}
		}
		delete(h.stream, id)
		delete(h.away, id)
		h.dropSayLocked(id)
		evs, ids = append(evs, h.clearAsksLocked(id)...), addKiroID(ids, id)
	}
	return evs, ids, asks
}

// kiroFlush emits what applyLocked decided.
func (n *Node) kiroFlush(evs []kiroEvent, ids []string, asks []kiro.Ask) {
	for _, a := range asks {
		n.log.Info("kiro asks", "conversation", a.Session, "kind", a.Kind, "tool", kiroWord(a.Tool))
		n.EmitData(protocol.EventConversation, a.Session, map[string]any{"type": "kiro", "ask": a})
		n.askRoute(hostKiro, a.Session, a.ToolCallID, "")
	}
	n.emitKiro(evs)
	if len(ids) > 0 {
		n.EmitData(protocol.EventConversationsChanged, "", map[string]any{"ids": ids, "host": "kiro"})
	}
	n.noteHost(hostKiro, ids...)
}

// streamed: this conversation's live line comes from the window's
// session/update, so the jsonl poll must not replace it.
func (h *kiroHost) streamed(id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.stream[id]
}

// dropSayLocked forgets a reply, including one waiting out the gap. h.mu held.
func (h *kiroHost) dropSayLocked(id string) {
	if s := h.says[id]; s != nil && s.timer != nil {
		s.timer.Stop()
	}
	delete(h.says, id)
}

// kiroProgress applies one session/update: a thought, a tool that is still
// running, or the reply as it is written. The jsonl poll does not run for
// that conversation until the turn ends. Reply text is published to
// watchers and is not stored or logged.
func (n *Node) kiroProgress(in kiro.Incoming) {
	p, ok := kiro.ParseProgress(in)
	if !ok {
		return
	}
	h := n.kiro
	h.mu.Lock()
	st := h.live[p.Session].status
	over := st != "" && !kiro.Busy(st) && !kiro.Waiting(st)
	if !over {
		h.stream[p.Session] = true
	}
	asking := false
	for _, a := range h.asks {
		if a.Session == p.Session {
			asking = true
			break
		}
	}
	h.mu.Unlock()
	if over {
		if p.What == kiro.ProgressReply {
			n.noteReply(p.Session, p.Text)
		}
		return
	}
	if asking && p.What != kiro.ProgressTool {
		if p.What == kiro.ProgressReply {
			n.noteReply(p.Session, p.Text)
		}
		return
	}
	switch p.What {
	case kiro.ProgressThinking:
		n.thinkingSaid(hostKiro, p.Session, true)
	case kiro.ProgressTool:
		if p.Status == "completed" || p.Status == "failed" {
			n.toolFinished(hostKiro, p.Session, p.ToolID)
			return
		}
		n.toolStarted(hostKiro, p.Session, p.ToolID, protocol.Activity{
			Kind: protocol.ActivityTool, Name: p.Name, Summary: p.Summary,
		})
	case kiro.ProgressReply:
		n.activityQuiet(hostKiro, p.Session)
		n.noteReply(p.Session, p.Text)
	}
}

// noteReply keeps the reply so far and tells watchers, at most once per
// activity gap; the first chunk goes at once and the last one waits out
// the gap.
func (n *Node) noteReply(id, delta string) {
	if delta == "" {
		return
	}
	h := n.kiro
	h.mu.Lock()
	s := h.says[id]
	if s == nil {
		s = &kiroSay{}
		h.says[id] = s
	}
	s.text, s.trunc = kiro.JoinReply(s.text, s.trunc, delta, db.MaxBubbleText)
	if s.text == s.sent {
		h.mu.Unlock()
		return
	}
	if s.timer != nil {
		h.mu.Unlock()
		return
	}
	if s.sent != "" {
		if wait := activityGap - time.Since(s.at); wait > 0 {
			s.timer = time.AfterFunc(wait, func() { n.flushReply(id) })
			h.mu.Unlock()
			return
		}
	}
	text, trunc := s.text, s.trunc
	s.sent, s.at = s.text, time.Now()
	h.mu.Unlock()
	n.publishKiro(id, text, trunc)
}

// flushReply sends the reply once the gap since the last one has passed.
func (n *Node) flushReply(id string) {
	h := n.kiro
	h.mu.Lock()
	s := h.says[id]
	if s == nil {
		h.mu.Unlock()
		return
	}
	s.timer = nil
	if n.ctx.Err() != nil || s.text == s.sent {
		h.mu.Unlock()
		return
	}
	text, trunc := s.text, s.trunc
	s.sent, s.at = s.text, time.Now()
	h.mu.Unlock()
	n.publishKiro(id, text, trunc)
}

// publishKiro tells watchers the reply so far. It is not stored: a read
// carries the same text until the history has it.
func (n *Node) publishKiro(id, text string, trunc bool) {
	data := map[string]any{"type": "kiro", "reply": text}
	if trunc {
		data["reply_truncated"] = true
	}
	ev, err := protocol.NewEvent(protocol.EventConversation, id, n.now().UnixMilli(), data)
	if err != nil {
		return
	}
	n.Hub.Publish(ev)
}

// kiroReply is the reply the window has streamed when the history does not
// already contain that text. Once a bubble has it, the copy is dropped.
func (n *Node) kiroReply(id string, bubbles []db.Bubble) (string, bool) {
	h := n.kiro
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.says[id]
	if s == nil || s.text == "" {
		return "", false
	}
	for _, b := range bubbles {
		if b.Role == "assistant" && b.Text == s.text {
			if s.timer != nil {
				s.timer.Stop()
			}
			delete(h.says, id)
			return "", false
		}
	}
	return s.text, s.trunc
}

// watchKiro dials windows due for it and drops requests Kiro has given up on.
func (n *Node) watchKiro() {
	defer n.bg.Done()
	t := time.NewTicker(kiroTick)
	defer t.Stop()
	for {
		select {
		case <-n.ctx.Done():
			return
		case <-t.C:
			n.kiroDialDue()
			n.kiroExpire()
			n.kiroActivities()
		}
	}
}

func (n *Node) kiroExpire() {
	h := n.kiro
	var evs []kiroEvent
	h.mu.Lock()
	for tc, a := range h.asks {
		if n.now().Sub(a.at) >= kiroAskLife {
			h.buryLocked(a)
			evs = append(evs, kiroEvent{a.Session, map[string]any{"type": "kiro", "ask_cleared": tc}})
		}
	}
	for tc, t := range h.tombs {
		if !n.now().Before(t.until) {
			delete(h.tombs, tc)
		}
	}
	h.mu.Unlock()
	n.emitKiro(evs)
	n.noteHost(hostKiro)
}

// kiroActivityOf reads what a Kiro conversation does from its messages;
// tests replace it.
var kiroActivityOf = func(r *kiro.Reader, id string) (protocol.Activity, error) { return r.Activity(id) }

// kiroActivities reads, for each conversation a window reports working and
// that waits for no answer, the end of its messages.jsonl: the newest tool
// call without a result is the tool that runs, else it works. A conversation
// whose window is sending session/update is left alone: that stream is the
// live line, and this poll would replace it with working until the file
// catches up. Conversations that do not work are not read.
func (n *Node) kiroActivities() {
	h := n.kiro
	h.mu.Lock()
	var busy []string
	for id, l := range h.live {
		if kiro.Busy(l.status) {
			busy = append(busy, id)
		}
	}
	h.mu.Unlock()
	if len(busy) == 0 {
		return
	}
	r, err := n.kiroReader()
	if err != nil {
		return
	}
	for _, id := range busy {
		if h.asking(id) {
			continue
		}
		a, err := kiroActivityOf(r, id)
		if err != nil {
			a = activityWorking
		}
		if !kiro.Busy(h.status(id)) || h.asking(id) || h.streamed(id) {
			continue // it stopped, asks, or the window's own updates own the line
		}
		n.setActivity(hostKiro, id, &a)
	}
}

// closeKiro runs once the node's context has ended.
func (n *Node) closeKiro() {
	h := n.kiro
	h.mu.Lock()
	h.closed = true
	var muxes []*kiro.Mux
	for _, w := range h.windows {
		if w.mux != nil {
			muxes = append(muxes, w.mux)
		}
	}
	for _, b := range h.bridges {
		b.ws.CloseNow()
	}
	h.mu.Unlock()
	for _, m := range muxes {
		m.Close()
	}
	done := make(chan struct{})
	go func() { h.runs.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		n.log.Warn("kiro connections did not end in time")
	}
}

// ---- actions ----

func (n *Node) kiroReader() (*kiro.Reader, error) {
	h := n.kiro
	if h.disabled {
		return nil, protocol.NewError(protocol.CodeUnsupported, "Kiro is disabled in node.toml")
	}
	if !h.paths.Installed() {
		return nil, protocol.NewError(protocol.CodeUnavailable, "Kiro has not run for this user on this computer")
	}
	return h.reader, nil
}

func (n *Node) kiroSessionError(what string, err error) error {
	switch {
	case errors.Is(err, kiro.ErrBadID):
		return protocol.NewError(protocol.CodeBadRequest, "invalid Kiro conversation id")
	case errors.Is(err, kiro.ErrNotFound):
		return protocol.NewError(protocol.CodeBadRequest, "no such Kiro conversation")
	}
	n.log.Warn(what+" failed", "err", logReason(err.Error()))
	return protocol.NewError(protocol.CodeUnavailable, "Kiro history unavailable")
}

// kiroMuxError maps a failure of a window's agent server; sent reports that
// the request may have reached it, so a lost answer leaves its fate unknown.
func (n *Node) kiroMuxError(what, id string, err error, sent bool) error {
	var re *kiro.RPCError
	switch {
	case errors.Is(err, kiro.ErrUnsupported):
		return protocol.NewError(protocol.CodeUnavailable, "%v", err)
	case errors.As(err, &re):
		n.log.Warn(what+" refused", "conversation", id, "code", re.Code)
		return protocol.NewError(protocol.CodeUnavailable, "Kiro refused: %s", logReason(re.Message))
	case sent && (errors.Is(err, kiro.ErrMuxClosed) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)):
		return protocol.NewError(protocol.CodeUnavailable, "the Kiro window closed or did not answer, and the message may have gone out; look at the conversation before sending it again")
	}
	n.log.Warn(what+" failed", "conversation", id, "err", logReason(err.Error()))
	return protocol.NewError(protocol.CodeUnavailable, "could not reach the Kiro window")
}

func (n *Node) kiroStatus(_ context.Context, _ Caller, _ json.RawMessage) (any, error) {
	h := n.kiro
	_, kerr := os.Stat(n.cfg.KiroBridgeKeyPath())
	out := map[string]any{"enabled": !h.disabled, "installed": h.paths.Installed(), "cli": h.paths.Executable != "", "bridge_key": kerr == nil}
	if h.disabled {
		return out, nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	connected, busy := 0, 0
	for _, w := range h.windows {
		if w.mux != nil {
			connected++
		}
	}
	for _, l := range h.live {
		if kiro.Busy(l.status) {
			busy++
		}
	}
	out["bridges"], out["windows"], out["connected"] = len(h.bridges), len(h.windows), connected
	out["generating"], out["open_requests"] = busy, len(h.asks)
	return out, nil
}

func (n *Node) kiroList(_ context.Context, _ Caller, args json.RawMessage) (any, error) {
	var a struct {
		Limit     int    `json:"limit"`
		Workspace string `json:"workspace"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if a.Workspace != "" && !localAbs(a.Workspace) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "workspace must be an absolute local path")
	}
	r, err := n.kiroReader()
	if err != nil {
		return nil, err
	}
	sessions, err := r.Sessions(a.Limit, a.Workspace)
	if err != nil {
		n.log.Warn("kiro list failed", "err", logReason(err.Error()))
		return nil, protocol.NewError(protocol.CodeUnavailable, "Kiro history unavailable")
	}
	list := make([]db.Conversation, 0, len(sessions))
	h := n.kiro
	h.mu.Lock()
	for _, s := range sessions {
		c := db.Conversation{ID: s.ID, Title: s.Title, Workspace: s.Workspace, UpdatedAt: s.UpdatedAt, Status: "completed"}
		if kiro.Busy(h.live[s.ID].status) {
			c.Generating, c.Status = true, "generating"
		}
		list = append(list, c)
	}
	h.mu.Unlock()
	for i := range list {
		c := &list[i]
		c.Asking = h.asking(c.ID)
		c.Activity = n.rowActivity(hostKiro, c.ID, c.Generating && !c.Asking)
	}
	return list, nil
}

type kiroPage struct {
	db.Page
	Generating bool       `json:"generating"`
	Status     string     `json:"status,omitempty"` // as the window reports it; "" when no connected window has it
	Asks       []kiro.Ask `json:"asks"`
}

// kiroReadReply is kiro.conversation.read's answer: the page, what the
// conversation does now (null: nothing), and a reply the window is still
// writing when the file does not have it yet.
type kiroReadReply struct {
	kiroPage
	Activity       *protocol.Activity `json:"activity"`
	Reply          string             `json:"reply,omitempty"`
	ReplyTruncated bool               `json:"reply_truncated,omitempty"`
}

func (n *Node) kiroRead(_ context.Context, _ Caller, args json.RawMessage) (any, error) {
	var a struct {
		ID          string `json:"id"`
		AfterRowID  int64  `json:"after_rowid"`
		BeforeRowID int64  `json:"before_rowid"`
		Limit       int    `json:"limit"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	r, err := n.kiroReader()
	if err != nil {
		return nil, err
	}
	page, err := r.Read(a.ID, db.ReadOptions{AfterRowID: a.AfterRowID, BeforeRowID: a.BeforeRowID, Limit: a.Limit})
	if err != nil {
		return nil, n.kiroSessionError("kiro read", err)
	}
	out := kiroPage{Page: page, Asks: n.kiroAsks(a.ID)}
	h := n.kiro
	h.mu.Lock()
	out.Status = h.live[a.ID].status
	h.mu.Unlock()
	out.Generating = kiro.Busy(out.Status)
	reply, trunc := n.kiroReply(a.ID, page.Bubbles)
	return kiroReadReply{kiroPage: out, Activity: n.activityOf(hostKiro, a.ID), Reply: reply, ReplyTruncated: trunc}, nil
}

// kiroAsks are a conversation's open requests, oldest first.
func (n *Node) kiroAsks(conv string) []kiro.Ask {
	h := n.kiro
	h.mu.Lock()
	var open []kiroAsk
	for _, a := range h.asks {
		if a.Session == conv {
			open = append(open, a)
		}
	}
	h.mu.Unlock()
	slices.SortFunc(open, func(x, y kiroAsk) int { return x.at.Compare(y.at) })
	out := make([]kiro.Ask, 0, len(open))
	for _, a := range open {
		out = append(out, a.Ask)
	}
	return out
}

// kiroWindowFor is the connected window for a conversation: the one that
// reported it, else one with its folder open.
func (n *Node) kiroWindowFor(id, folder string) (*kiro.Mux, kiro.Endpoint, string) {
	h := n.kiro
	type cand struct {
		port int
		mux  *kiro.Mux
		ep   kiro.Endpoint
	}
	var cands []cand
	h.mu.Lock()
	l, ok := h.live[id]
	if w := h.windows[l.port]; ok && w != nil && w.mux != nil {
		mux, ep := w.mux, w.ep // read under the lock: kiroClosed clears them
		h.mu.Unlock()
		return mux, ep, l.status
	}
	for port, w := range h.windows {
		if w.mux != nil {
			cands = append(cands, cand{port, w.mux, w.ep})
		}
	}
	h.mu.Unlock()
	if folder == "" {
		return nil, kiro.Endpoint{}, ""
	}
	slices.SortFunc(cands, func(a, b cand) int { return a.port - b.port })
	for _, c := range cands {
		if slices.ContainsFunc(c.ep.Folders, func(f string) bool { return kiro.SameFolder(f, folder) }) {
			return c.mux, c.ep, ""
		}
	}
	return nil, kiro.Endpoint{}, ""
}

// kiroClaim marks a conversation as having a turn being started by tether.
func (h *kiroHost) claim(id string) bool {
	h.mu.Lock()
	if h.closed || h.sending[id] {
		h.mu.Unlock()
		return false
	}
	h.sending[id] = true
	h.runs.Add(1)
	begin := h.beginBusy
	h.mu.Unlock()
	if begin != nil {
		begin()
	}
	return true
}

func (h *kiroHost) release(id string) {
	h.mu.Lock()
	held := h.sending[id]
	delete(h.sending, id)
	end := h.endBusy
	h.mu.Unlock()
	if held && end != nil {
		end()
	}
	h.runs.Done()
}

func (h *kiroHost) status(id string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.live[id].status
}

// kiroMidTurn: a turn of conversation id is under way. Kiro reports the
// agent working, or waiting on the user before the turn has ended (on an
// approval or a question, whether or not the node saw the request); a wait
// after the turn ended is for a reply in the chat. A turn record the node
// cannot read counts as open.
func (n *Node) kiroMidTurn(r *kiro.Reader, id string) bool {
	s := n.kiro.status(id)
	if kiro.Busy(s) {
		return true
	}
	if !kiro.Waiting(s) {
		return false
	}
	open, err := r.TurnOpen(id)
	return open || err != nil
}

// kiroStart loads a claimed conversation in the window and starts the
// turn, which runs on after the action has answered; the claim is released
// when it ends (or right away when it could not start). A model, when
// given, is picked for the conversation first; if that fails, nothing is
// sent. It waits up to kiroStartWait for the window to report the turn
// running.
func (n *Node) kiroStart(ctx context.Context, m *kiro.Mux, ep kiro.Endpoint, id, text, model string, pics []kiro.Picture) (map[string]any, error) {
	return n.kiroStartWith(ctx, m, ep, id, text, model, pics, nil, "native")
}

// errKiroStillWanted: kiroStartIf's check, run once the conversation is
// loaded, said not to send after all; nothing was sent.
var errKiroStillWanted = errors.New("kiro: no longer wanted")

// kiroStartIf is kiroStart that, when still is set, asks it again right
// before the prompt goes out (loading can take a while).
func (n *Node) kiroStartIf(ctx context.Context, m *kiro.Mux, ep kiro.Endpoint, id, text string, still func() bool) (map[string]any, error) {
	return n.kiroStartWith(ctx, m, ep, id, text, "", nil, still, "native")
}

func kiroSetExecution(ctx context.Context, mux *kiro.Mux, ep kiro.Endpoint, id, mode string, opts []kiro.ConfigOption) error {
	wanted := map[string]string{"manual": "off", "files": "files", "auto": "on"}[mode]
	unavailable := protocol.NewError(protocol.CodeUnsupported, "Kiro cannot confirm this Approve for me setting; nothing was sent")
	for _, option := range opts {
		if option.ID != "approveForMe" {
			continue
		}
		if wanted == "" || !slices.ContainsFunc(option.Values, func(value kiro.ConfigValue) bool { return value.Value == wanted }) {
			return unavailable
		}
		if option.Current == wanted {
			return nil
		}
		if option.ApprovalRequired {
			return unavailable
		}
		ctx, cancel := context.WithTimeout(ctx, kiroCallTimeout)
		defer cancel()
		if err := mux.SetConfigOption(ctx, id, option.ID, wanted); err != nil {
			return unavailable
		}
		updated, err := mux.Load(ctx, id, ep.Folders)
		if err == nil && slices.ContainsFunc(updated, func(current kiro.ConfigOption) bool { return current.ID == option.ID && current.Current == wanted }) {
			return nil
		}
		return unavailable
	}
	return unavailable
}

func (n *Node) kiroStartWith(ctx context.Context, m *kiro.Mux, ep kiro.Endpoint, id, text, model string, pics []kiro.Picture, still func() bool, execution string) (map[string]any, error) {
	h := n.kiro
	if len(pics) > 0 && !m.Image() {
		n.kiroUnclaimed(id)
		return nil, errAttachUnsupported
	}
	lctx, cancel := context.WithTimeout(ctx, kiroCallTimeout)
	opts, err := m.Load(lctx, id, ep.Folders)
	cancel()
	if err != nil {
		n.kiroUnclaimed(id)
		return nil, n.kiroMuxError("kiro load", id, err, false)
	}
	if model != "" {
		if err := n.kiroSetModel(ctx, m, id, model, opts); err != nil {
			n.kiroUnclaimed(id)
			return nil, err
		}
	}
	if execution != "native" {
		if err := kiroSetExecution(ctx, m, ep, id, execution, opts); err != nil {
			n.kiroUnclaimed(id)
			return nil, err
		}
	}
	if still != nil && !still() {
		n.kiroUnclaimed(id)
		return nil, errKiroStillWanted
	}
	res := make(chan error, 1)
	start := &promptStart{}
	go func() {
		stop, err := m.Prompt(n.ctx, id, text, pics...)
		early := err != nil && start.refuse() // failed before "sent": the delivery failed, no turn ran
		res <- err
		ev := map[string]any{"type": "kiro", "action": "turn_ended", "stop_reason": kiroWord(stop)}
		if err != nil {
			ev["action"] = "turn_failed"
		}
		n.log.Info("kiro turn ended", "conversation", id, "ok", err == nil, "stop_reason", kiroWord(stop))
		n.EmitData(protocol.EventConversation, id, ev)
		if early {
			n.kiroUnclaimed(id)
			return
		}
		n.kiroPromptEnded(id, stop, err)
		h.release(id)
	}()
	sent := func(out map[string]any) (map[string]any, error) {
		if start.ack() {
			return out, nil
		}
		return nil, n.kiroMuxError("kiro prompt", id, <-res, true)
	}
	deadline := time.NewTimer(kiroStartWait)
	defer deadline.Stop()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case err := <-res:
			if err != nil {
				return nil, n.kiroMuxError("kiro prompt", id, err, true)
			}
			return map[string]any{"sent": true, "finished": true}, nil
		case <-tick.C:
			if kiro.Busy(h.status(id)) {
				return sent(map[string]any{"sent": true})
			}
		case <-deadline.C:
			return sent(map[string]any{"sent": true})
		case <-ctx.Done():
			return sent(map[string]any{"sent": true})
		}
	}
}

// kiroSetModel picks the model of a loaded conversation, as Agent Focus's
// picker does, unless it already has it; opts are the settings the load
// reported. A model the conversation does not offer is refused.
func (n *Node) kiroSetModel(ctx context.Context, m *kiro.Mux, id, model string, opts []kiro.ConfigOption) error {
	o, ok := kiro.ModelOption(opts)
	switch {
	case !ok:
		return protocol.NewError(protocol.CodeBadRequest, "this Kiro does not offer tether a choice of model; send without one; nothing was sent")
	case o.Current == model:
		return nil
	case !slices.ContainsFunc(o.Values, func(v kiro.ConfigValue) bool { return v.Value == model }):
		return protocol.NewError(protocol.CodeBadRequest, "unknown model for this Kiro conversation (kiro.models lists them); nothing was sent")
	}
	ctx, cancel := context.WithTimeout(ctx, kiroCallTimeout)
	defer cancel()
	err := m.SetConfigOption(ctx, id, o.ID, model)
	var re *kiro.RPCError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &re):
		n.log.Warn("kiro model refused", "conversation", id, "code", re.Code)
		return protocol.NewError(protocol.CodeUnavailable, "Kiro did not take the model (%s); nothing was sent", logReason(re.Message))
	}
	n.log.Warn("kiro model failed", "conversation", id, "err", logReason(err.Error()))
	return protocol.NewError(protocol.CodeUnavailable, "could not set the model in the Kiro window; nothing was sent")
}

func checkKiroModel(model string) error {
	if model != "" && !kiro.ValidConfigValue(model) {
		return protocol.NewError(protocol.CodeBadRequest, "model must be a model id as kiro.models lists it")
	}
	return nil
}

// kiroModels lists the models a conversation can run on and the one it has,
// as the window that has it reports them when loading it.
func (n *Node) kiroModels(ctx context.Context, _ Caller, args json.RawMessage) (any, error) {
	var a struct {
		ID string `json:"id"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	r, err := n.kiroReader()
	if err != nil {
		return nil, err
	}
	s, err := r.Session(a.ID)
	if err != nil {
		return nil, n.kiroSessionError("kiro models", err)
	}
	m, ep, _ := n.kiroWindowFor(s.ID, s.Workspace)
	if m == nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "no Kiro window with tether's bridge has this conversation's project open; open the project in Kiro")
	}
	if n.kiroMidTurn(r, s.ID) {
		return nil, protocol.NewError(protocol.CodeUnavailable, "Kiro is still working on this conversation; its models can be listed once the turn has ended")
	}
	ctx, cancel := context.WithTimeout(ctx, kiroCallTimeout)
	defer cancel()
	opts, err := m.Load(ctx, s.ID, ep.Folders)
	if err != nil {
		return nil, n.kiroMuxError("kiro models", s.ID, err, false)
	}
	out := map[string]any{}
	models := []map[string]string{}
	if o, ok := kiro.ModelOption(opts); ok {
		for _, v := range o.Values {
			models = append(models, map[string]string{"id": v.Value, "display": v.Name})
		}
		if o.Current != "" {
			out["current"] = map[string]string{"model_id": o.Current}
		}
	}
	out["models"] = models
	return out, nil
}

// kiroSend sends a message to a conversation through the window that has
// it, as if typed in Agent Focus. While a turn is under way (or waits on an
// approval or a question), a delivery to it is in flight, or others already
// wait, the message joins its queue (hostqueue.go); a client's send lets a
// held queue go on.
func (n *Node) kiroSend(ctx context.Context, c Caller, args json.RawMessage) (any, error) {
	var a struct {
		ID          string   `json:"id"`
		Text        string   `json:"text"`
		Model       string   `json:"model"` // optional: the model of this turn and the ones after it
		Attachments []string `json:"attachments,omitempty"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if !promptText(a.Text) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "text must be non-empty, at most 64 KiB")
	}
	if err := checkKiroModel(a.Model); err != nil {
		return nil, err
	}
	files, err := n.sendPictures(c, hostKiro, a.Attachments)
	if err != nil {
		return nil, err
	}
	ids := pictureIDs(files)
	r, err := n.kiroReader()
	if err != nil {
		return nil, err
	}
	s, err := r.Session(a.ID)
	if err != nil {
		return nil, n.kiroSessionError("kiro send", err)
	}
	m, ep, _ := n.kiroWindowFor(s.ID, s.Workspace)
	if m == nil && n.Queue.Len(s.ID) == 0 {
		return nil, protocol.NewError(protocol.CodeUnavailable, "no Kiro window with tether's bridge has this conversation's project open; open the project in Kiro")
	}
	if len(files) > 0 && m != nil && !m.Image() {
		return nil, attachRefused("Kiro")
	}
	if err := pictureTotal(files, inlinePictureLimit); err != nil {
		return nil, err
	}
	n.clientSend(s.ID)
	done, _, err := n.lineUp(ctx, s.ID)
	if err != nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "send: an earlier send to this conversation has not settled")
	}
	defer done()
	busy := m != nil && (n.kiro.claimed(s.ID) || n.kiro.asking(s.ID) || n.kiroMidTurn(r, s.ID))
	if busy || n.Queue.Len(s.ID) > 0 {
		return n.hostEnqueue(hostKiro, s.ID, a.Text, a.Model, "", sendSource(c), c.Share, nil, ids, !busy)
	}
	if !n.kiro.claim(s.ID) {
		return n.hostEnqueue(hostKiro, s.ID, a.Text, a.Model, "", sendSource(c), c.Share, nil, ids, false)
	}
	pics, err := kiroPictures(files)
	if err != nil {
		n.kiroUnclaimed(s.ID)
		if errors.Is(err, errAttachmentGone) {
			return nil, protocol.NewError(protocol.CodeBadRequest, "an attached picture is gone; attach it again")
		}
		return nil, err
	}
	out, err := n.kiroStart(ctx, m, ep, s.ID, a.Text, a.Model, pics)
	if errors.Is(err, errAttachUnsupported) {
		return nil, attachRefused("Kiro")
	}
	if err == nil {
		n.log.Info("kiro message sent", "conversation", s.ID, "text_bytes", len(a.Text), "pictures", len(pics))
		n.kiro.resetAuto(s.ID) // someone went on by hand: automatic 继续 counts afresh
	}
	return out, err
}

// inlinePictureLimit bounds the pictures of one message to a host that
// takes their bytes in the request (Kiro, DSH), together.
const inlinePictureLimit = 32 << 20

// kiroPictures reads files for a Kiro prompt.
func kiroPictures(files []attachFile) ([]kiro.Picture, error) {
	raw, err := pictureBytes(files, inlinePictureLimit)
	if err != nil {
		return nil, err
	}
	out := make([]kiro.Picture, len(files))
	for i, f := range files {
		out[i] = kiro.Picture{Mime: f.Mime, Data: raw[i]}
	}
	return out, nil
}

// kiroTakesPictures: a connected Kiro window's agent says it takes pictures.
func (n *Node) kiroTakesPictures() bool {
	h := n.kiro
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, w := range h.windows {
		if w.mux != nil && w.mux.Image() {
			return true
		}
	}
	return false
}

// kiroWakeIfIdle sends text to conversation id the way kiroSend does, but
// only while the conversation is idle: a window with tether's bridge has it,
// the window reports it neither working nor waiting on the user, no other
// send through tether is starting in it and no automatic 继续 is being
// decided for it. The same is checked again once the conversation is loaded,
// right before the prompt goes out. It neither queues nor resets the
// automatic 继续 count. sent is false when the conversation was not idle;
// err is set only when sending was tried and failed.
func (n *Node) kiroWakeIfIdle(ctx context.Context, id, text string) (sent bool, err error) {
	r, err := n.kiroReader()
	if err != nil {
		return false, err
	}
	s, err := r.Session(id)
	if err != nil {
		return false, n.kiroSessionError("kiro wake", err)
	}
	m, ep, _ := n.kiroWindowFor(s.ID, s.Workspace)
	if m == nil {
		return false, nil
	}
	idle := func() bool {
		st := n.kiro.status(s.ID)
		return !kiro.Busy(st) && !kiro.Waiting(st) && !n.kiroMidTurn(r, s.ID) && !n.kiro.autoPendingFor(s.ID)
	}
	if !idle() || !n.kiro.claim(s.ID) {
		return false, nil
	}
	if _, err := n.kiroStartIf(ctx, m, ep, s.ID, text, idle); err != nil {
		if errors.Is(err, errKiroStillWanted) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// kiroNew starts a conversation in a project a Kiro window has open, through
// that window's bridge, sends the prompt and shows the conversation there.
// Kiro offers models per conversation, so a chosen one is checked only once
// the conversation exists; refused, it stays empty and is not shown.
func (n *Node) kiroNew(ctx context.Context, c Caller, args json.RawMessage) (any, error) {
	var a struct {
		Workspace   string   `json:"workspace"`
		Prompt      string   `json:"prompt"`
		Model       string   `json:"model"` // optional: picked before the first prompt
		Attachments []string `json:"attachments,omitempty"`
		From        string   `json:"from,omitempty"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if !promptText(a.Prompt) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "prompt required (at most 64 KiB)")
	}
	if err := checkKiroModel(a.Model); err != nil {
		return nil, err
	}
	from, err := n.parseOrigin(c, a.From)
	if err != nil {
		return nil, err
	}
	files, err := n.sendPictures(c, hostKiro, a.Attachments)
	if err != nil {
		return nil, err
	}
	ws, err := n.projectFolder(a.Workspace, "Kiro", n.kiro.paths.Home)
	if err != nil {
		return nil, err
	}
	if _, err := n.kiroReader(); err != nil {
		return nil, err
	}
	b, m, ep, err := n.kiroNewTarget(ws)
	if err != nil {
		return nil, err
	}
	if len(files) > 0 && !m.Image() {
		return nil, attachRefused("Kiro")
	}
	pics, err := kiroPictures(files)
	if errors.Is(err, errAttachmentGone) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "an attached picture is gone; attach it again")
	}
	if err != nil {
		return nil, err
	}
	n.beginBusy()
	raw, err := b.call(ctx, "sessions.create", nil, kiroCreateTimeout)
	n.endBusy()
	if err != nil {
		n.log.Warn("kiro new failed", "err", logReason(err.Error()))
		if errors.Is(err, errBridgeTimeout) {
			return nil, protocol.NewError(protocol.CodeUnavailable, "Kiro did not answer in time")
		}
		return nil, protocol.NewError(protocol.CodeUnavailable, "Kiro could not start a conversation")
	}
	var res struct {
		SessionID string `json:"session_id"`
	}
	if json.Unmarshal(raw, &res) != nil || !kiro.ValidID(res.SessionID) {
		return nil, protocol.NewError(protocol.CodeUnavailable, "Kiro did not report the new conversation")
	}
	id := res.SessionID
	if !n.kiro.claim(id) {
		return nil, protocol.NewError(protocol.CodeUnavailable, "the node is stopping")
	}
	n.keepOrigin(hostKiro, id, ws, from)
	out, err := n.kiroStartWith(ctx, m, ep, id, a.Prompt, a.Model, pics, nil, n.executionMode(hostKiro))
	if errors.Is(err, errAttachUnsupported) {
		return nil, attachRefused("Kiro")
	}
	if err != nil {
		return nil, err
	}
	if _, err := b.call(ctx, "sessions.show", map[string]string{"id": id}, kiroCallTimeout); err != nil {
		n.log.Warn("kiro show failed", "conversation", id, "err", logReason(err.Error()))
	}
	n.log.Info("kiro conversation started", "conversation", id, "workspace", workspaceName(ws), "prompt_bytes", len(a.Prompt))
	n.EmitData(protocol.EventConversationsChanged, "", map[string]any{"ids": []string{id}, "host": "kiro"})
	out["conversation"] = id
	return out, nil
}

// kiroNewTarget is where a new conversation in folder starts: the one
// bridge and the one connected window that have exactly that folder open,
// so the conversation is created and run in the same window and works in
// the folder that was checked. The bridge cannot name its window, so two
// windows on the folder are refused rather than guessed between.
func (n *Node) kiroNewTarget(folder string) (*kiroBridge, *kiro.Mux, kiro.Endpoint, error) {
	only := func(fs []string) bool { return len(fs) == 1 && kiro.SameFolder(fs[0], folder) }
	type win struct {
		mux *kiro.Mux
		ep  kiro.Endpoint
	}
	h := n.kiro
	h.mu.Lock()
	var bridges []*kiroBridge
	bridgeFolders := map[*kiroBridge][]string{}
	for _, b := range h.bridges {
		bridges = append(bridges, b)
		bridgeFolders[b] = b.folders
	}
	var wins []win
	for _, w := range h.windows {
		if w.mux != nil {
			wins = append(wins, win{w.mux, w.ep})
		}
	}
	h.mu.Unlock()
	var b *kiroBridge
	nb := 0
	for _, c := range bridges {
		if only(bridgeFolders[c]) {
			b, nb = c, nb+1
		}
	}
	var target win
	nw := 0
	for _, w := range wins {
		if only(w.ep.Folders) {
			target, nw = w, nw+1
		}
	}
	switch {
	case nb == 0 || nw == 0:
		return nil, nil, kiro.Endpoint{}, protocol.NewError(protocol.CodeUnavailable, "open this folder, and only it, in a Kiro window first (with tether's bridge installed): tether starts Kiro conversations only in a project Kiro has open")
	case nb > 1 || nw > 1:
		return nil, nil, kiro.Endpoint{}, protocol.NewError(protocol.CodeUnavailable, "more than one Kiro window has this folder open; close the others first")
	}
	return b, target.mux, target.ep, nil
}

func (n *Node) kiroInterrupt(ctx context.Context, _ Caller, args json.RawMessage) (any, error) {
	var a struct {
		ID string `json:"id"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if !kiro.ValidID(a.ID) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "invalid Kiro conversation id")
	}
	m, _, status := n.kiroWindowFor(a.ID, "")
	if m == nil || !kiro.Busy(status) && !kiro.Waiting(status) {
		return map[string]any{"stopped": false}, nil
	}
	if !kiro.Busy(status) {
		r, err := n.kiroReader()
		if err != nil {
			return nil, err
		}
		if !n.kiroMidTurn(r, a.ID) {
			return map[string]any{"stopped": false}, nil
		}
	}
	ctx, cancel := context.WithTimeout(ctx, kiroCallTimeout)
	defer cancel()
	if err := m.Cancel(ctx, a.ID); err != nil {
		return nil, n.kiroMuxError("kiro interrupt", a.ID, err, false)
	}
	n.hostInterrupted(a.ID, true)
	n.log.Info("kiro turn interrupted", "conversation", a.ID)
	return map[string]any{"stopped": true}, nil
}

// kiroRespond answers an approval request with one of its options, or a
// question with text (or dismisses it).
func (n *Node) kiroRespond(ctx context.Context, _ Caller, args json.RawMessage) (any, error) {
	var a struct {
		ID         string `json:"id"`
		ToolCallID string `json:"tool_call_id"`
		OptionID   string `json:"option_id"`
		Answer     string `json:"answer"`
		Dismiss    bool   `json:"dismiss"`
		Agent      string `json:"agent,omitempty"`
		Token      string `json:"token,omitempty"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if a.ID == "" || a.ToolCallID == "" {
		return nil, protocol.NewError(protocol.CodeBadRequest, "id and tool_call_id required")
	}
	h := n.kiro
	h.mu.Lock()
	ask, ok := h.asks[a.ToolCallID]
	var m *kiro.Mux
	if w := h.windows[ask.port]; ok && w != nil {
		m = w.mux
	}
	tomb, buried := h.tombs[a.ToolCallID]
	buried = buried && tomb.conv == a.ID && n.now().Before(tomb.until)
	// the conversation's window, as it reports the conversation or its
	// other requests, is connected and has told every request it waits on
	l, live := h.live[a.ID]
	for _, o := range h.asks {
		if !live && o.Session == a.ID {
			l, live = kiroLive{port: o.port}, true
		}
	}
	w := h.windows[l.port]
	_, away := h.away[a.ID]
	known := live && !away && w != nil && w.mux != nil && w.conn != nil && w.conn.ready
	h.mu.Unlock()
	if !ok {
		if buried || known {
			// cleared here, or the window that would have it does not
			return resolvedReply(), nil
		}
		return nil, protocol.NewError(protocol.CodeUnavailable, "the Kiro window of this conversation is not connected, or the conversation waits on a request this node was not told; read it again once it no longer waits")
	}
	if ask.Session != a.ID {
		return nil, protocol.NewError(protocol.CodeBadRequest, "no such open request in this Kiro conversation")
	}
	once := true // an option that is not offered is refused below
	if i := slices.IndexFunc(ask.Options, func(o kiro.Option) bool { return o.ID == a.OptionID }); i >= 0 && ask.Kind == kiro.AskPermission {
		once = ask.Options[i].Kind == "allow_once" || ask.Options[i].Kind == "reject_once"
	}
	info := kiroAskInfo(ask.Ask)
	if err := n.checkAgentAnswer(ctx, hostKiro, a.ID, ask.ToolCallID, info, cardDigest(ask.Ask), a.Agent, a.Token, once); err != nil {
		return nil, err
	}
	trace := n.agentTrace(hostKiro, a.ID, ask.ToolCallID, info, a.Agent, a.Token)
	switch ask.Kind {
	case kiro.AskPermission:
		i := slices.IndexFunc(ask.Options, func(o kiro.Option) bool { return o.ID == a.OptionID })
		if a.Answer != "" || a.Dismiss || i < 0 {
			return nil, protocol.NewError(protocol.CodeBadRequest, "an approval request takes one of its option ids")
		}
		if ask.Shortened && !strings.HasPrefix(ask.Options[i].Kind, "reject") {
			return nil, protocol.NewError(protocol.CodeBadRequest, "this request was cut to fit; it can only be refused here")
		}
	default:
		if a.OptionID != "" || a.Dismiss == promptText(a.Answer) {
			return nil, protocol.NewError(protocol.CodeBadRequest, "a question takes an answer (at most 64 KiB) or dismiss")
		}
	}
	if m == nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "the Kiro window that asked is not connected")
	}
	ctx, cancel := context.WithTimeout(ctx, kiroCallTimeout)
	defer cancel()
	var err error
	if ask.Kind == kiro.AskPermission {
		err = m.AnswerPermission(ctx, ask.ToolCallID, a.OptionID)
	} else {
		err = m.AnswerInput(ctx, ask.ToolCallID, a.Answer, a.Dismiss)
	}
	if err != nil && !errors.Is(err, kiro.ErrResolved) {
		return nil, n.kiroMuxError("kiro respond", a.ID, err, false)
	}
	h.mu.Lock()
	if cur, ok := h.asks[ask.ToolCallID]; ok {
		h.buryLocked(cur)
	}
	h.mu.Unlock()
	n.emitKiro([]kiroEvent{{a.ID, map[string]any{"type": "kiro", "ask_cleared": ask.ToolCallID}}})
	n.noteHost(hostKiro)
	if err != nil {
		return map[string]any{"answered": false, "resolved": true}, nil
	}
	decision := "answer"
	switch {
	case ask.Kind == kiro.AskPermission:
		decision = "allow"
		for _, o := range ask.Options {
			if o.ID == a.OptionID && strings.HasPrefix(o.Kind, "reject") {
				decision = "reject"
			}
		}
	case a.Dismiss:
		decision = "skip"
	}
	trace(decision)
	n.log.Info("kiro request answered", "conversation", a.ID, "kind", ask.Kind, "dismissed", a.Dismiss)
	return map[string]any{"answered": true}, nil
}
