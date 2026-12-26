package node

// The patch bridge: the script injected into each Cursor window connects to
// GET /bridge on the loopback entry and both sides prove they hold the
// bridge key. The node sends {challenge}; the script has 2 seconds to answer
// {hmac: HMAC-SHA256(bridge key, challenge), nonce, bridge, hello:{version}}
// or the connection is closed; bridge is the script's handshake number, and
// a key holder with another one is refused as an outdated script. The node acknowledges with {ok, proof, labels}:
// proof is HMAC-SHA256(bridge key, "tether-node|" + nonce + "|" + challenge),
// which the script checks before it names its window, runs an op or reports
// anything; labels are the button labels its card table knows. A script only
// ever MACs a bare 64-hex challenge and every proof input starts with
// "tether-node|", so neither side can be used to compute the other's answer.
// Then the script sends {hello:{workspace, window_id, version}} and reports
// UI state ({op:"state", data}) and answers node requests ({id, op, args} ->
// {id, ok, result | error}). Several windows may be connected at once.

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/cursor/adapters"
	"github.com/Miks221/tether-public/internal/cursor/hooks"
	"github.com/Miks221/tether-public/internal/protocol"
)

const (
	bridgeProtocol    = adapters.BridgeProtocol // the handshake the scripts of this build speak
	bridgeAuthTimeout = 2 * time.Second
	bridgeNameTimeout = 3 * time.Second // for the window's hello after the proof
	bridgeCallTimeout = 15 * time.Second
	// bridgeSendTimeout covers the script's send in a composer bar: up to 1 s
	// for the text to show and 5 s for the bar to take it, up to 3 s for the
	// bar to settle, then once more the same
	bridgeSendTimeout = 25 * time.Second
	// bridgeNewChatTimeout covers the script's 10 s wait for the New Agent
	// button, 5 s for the new composer, 3 s for it to settle and the send;
	// in an agent window the script answers within 40 s of starting, having
	// waited for Cursor to make the agent
	bridgeNewChatTimeout = 45 * time.Second
	bridgeOpenTimeout    = 6 * time.Second
	maxBridgeMessage     = 1 << 20
	continueText         = "继续"
	// nodeProofPrefix starts everything the node MACs for a script
	nodeProofPrefix = "tether-node|"
)

// hex64 is the form of a challenge and of a script's nonce.
var hex64 = regexp.MustCompile(`^[0-9a-f]{64}$`)

// BridgeHello describes the window a script runs in.
type BridgeHello struct {
	Workspace string `json:"workspace"` // folder URI path ("/C:/Users/me/proj"), "" for an empty window
	WindowID  int    `json:"window_id"`
	Version   string `json:"version"`
	// MainPID and MainStart (Unix ms) name the Cursor main process the window
	// belongs to, as Cursor tells the window: a restarted Cursor numbers its
	// windows again and may get the same process id, and these tell them
	// apart. 0 from a script that does not report them.
	MainPID   int   `json:"main_pid,omitempty"`
	MainStart int64 `json:"main_start,omitempty"`
}

// cursorInstance is one run of Cursor's main process.
type cursorInstance struct {
	PID   int
	Start int64
}

func (h BridgeHello) instance() cursorInstance { return cursorInstance{h.MainPID, h.MainStart} }

// BridgeState is one UI report from a window.
type BridgeState struct {
	Active         string `json:"active_conversation,omitempty"`
	ComposerStatus string `json:"composer_status,omitempty"`
	Generating     bool   `json:"generating"`
	InputReady     bool   `json:"input_ready"`
	Focused        bool   `json:"focused"`
	Cards          []Card `json:"cards,omitempty"`
	Glass          bool   `json:"glass,omitempty"`       // an agent window: every project's agents, none tied to its folder
	GlassReady     bool   `json:"glass_ready,omitempty"` // the agent window's services answer (not so while it starts)
	// CardsIncomplete: the script left cards out to stay within its bounds,
	// so a card missing from this report may still be on screen.
	CardsIncomplete bool `json:"cards_incomplete,omitempty"`
	// Asks: questions the window's agents wait on (agent windows only).
	Asks []CursorAsk `json:"asks,omitempty"`
	// AsksAside: this report left asks off because they would not fit beside
	// the rest of the frame. They arrive on op "asks", and a report with
	// this set does not clear the questions the window already reported.
	AsksAside bool `json:"asks_aside,omitempty"`
	// Terminals: shell calls its conversations left running in the
	// background (cursorterm.go). A report without the field (null) does
	// not say, and the window keeps what it said last; [] is none.
	Terminals []CursorTerminal `json:"terminals"`
	// Queued: Cursor's own send-queue items of the loaded conversations
	// (cursorqueued.go). A report without the field (null) does not say,
	// and the window keeps what it said last; [] is none.
	Queued []CursorQueued `json:"queued"`
	// Running: the conversations Cursor runs in the window, in front or
	// not; nil when the script cannot say (or is older than this field).
	// RunningIncomplete: more run than it names. Both are taken out of the
	// state the node keeps (runs.go).
	Running           *[]RunningConv `json:"running,omitempty"`
	RunningIncomplete bool           `json:"running_incomplete,omitempty"`
	// Stopped: the loaded conversations that stand on an abnormal end;
	// Statuses: the in-memory status of each loaded one (stops.go). Both nil
	// from a script that does not say; both are taken out of the state the
	// node keeps.
	Stopped  *[]StoppedConv    `json:"stopped,omitempty"`
	Statuses map[string]string `json:"statuses,omitempty"`
	// Sidebar: what the agent window's sidebar shows of each agent
	// (cursorsidebar.go); nil from a script that does not say.
	// SidebarIncomplete: it shows more than the report names. Both are taken
	// out of the state the node keeps.
	Sidebar           map[string]string `json:"sidebar,omitempty"`
	SidebarIncomplete bool              `json:"sidebar_incomplete,omitempty"`
	// ActiveSubagent: the agent in front is another agent's subagent.
	ActiveSubagent bool `json:"active_subagent,omitempty"`
	// Creating: an agent window is building a conversation. Older scripts
	// omit it; the node also counts its own new-chat call.
	Creating bool `json:"creating,omitempty"`
	// SubagentModelsAll: the window's subagent models switch (subagents.go);
	// nil while the script has not put it in (or cannot).
	SubagentModelsAll *bool `json:"subagent_models_all,omitempty"`
	// Images: the script's submit and new chat take pictures (images); an
	// older script would leave them out, so a send with pictures is refused
	// to a window that does not say so.
	Images bool `json:"images,omitempty"`
}

// bridgeImage is a picture a Glass submit or new chat carries: an uploaded
// file and its size, which Cursor reads from the path when it sends.
type bridgeImage struct {
	Path   string `json:"path"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
}

func bridgeImages(files []attachFile) []bridgeImage {
	if len(files) == 0 {
		return nil
	}
	out := make([]bridgeImage, len(files))
	for i, f := range files {
		out[i] = bridgeImage{Path: f.Path, Width: f.Width, Height: f.Height}
	}
	return out
}

// takesPictures: an agent window whose script carries pictures.
func (st BridgeState) takesPictures() bool { return st.Glass && st.Images }

// cursorTakesPictures reports whether a Cursor send can carry pictures: a
// connected agent window says its script does, or no window is connected
// to say otherwise (the send then waits for one).
func (n *Node) cursorTakesPictures() bool {
	conns := n.br.list()
	if len(conns) == 0 {
		return true
	}
	for _, c := range conns {
		if c.snapshot().takesPictures() {
			return true
		}
	}
	return false
}

// Card is an error card, dialog or approval request found in the UI. Class
// is assigned by the node from the adapter's table.
type Card struct {
	ID           string   `json:"id"`
	Conversation string   `json:"conversation,omitempty"` // composer the card sits in; "" for window-level ones
	Class        string   `json:"class,omitempty"`
	Text         string   `json:"text"`
	Buttons      []string `json:"buttons"`
	Private      bool     `json:"private,omitempty"`   // the box is in or around an editor or messages
	Truncated    bool     `json:"truncated,omitempty"` // the script cut the text at its bound
}

// errBridge is a refusal reported by the script (not-found, busy, ...).
// Reasons starting with "failed:" come after the script has acted on the UI.
type errBridge struct{ reason string }

func (e *errBridge) Error() string { return "bridge: " + e.reason }

// bridgeBusy: the script refused because the conversation is generating.
func bridgeBusy(err error) bool {
	var eb *errBridge
	return errors.As(err, &eb) && eb.reason == "busy"
}

// bridgeDraft: the script refused, before acting, to start a new agent over
// a draft that holds text.
func bridgeDraft(err error) bool {
	var eb *errBridge
	return errors.As(err, &eb) && eb.reason == "draft"
}

// bridgeCreating: the script refused, before acting, because Cursor is
// still making a new agent in the window.
func bridgeCreating(err error) bool {
	var eb *errBridge
	return errors.As(err, &eb) && eb.reason == "creating"
}

var (
	errNoBridge      = errors.New("bridge: no Cursor window connected")
	errBridgeTimeout = errors.New("bridge: no answer in time")
	// errSendUnanswered: the send op itself got no answer in time, so the
	// script may have typed and submitted the message all the same
	errSendUnanswered = fmt.Errorf("%w to send (the message may have gone out)", errBridgeTimeout)
	// errMoltenExit: the op would act on a Molten conversation, or on one
	// that cannot be told while Molten sessions exist; nothing was sent
	errMoltenExit = errors.New("bridge: refused for a Molten conversation")
)

type bridgeReply struct {
	OK     bool
	Result json.RawMessage
	Error  string
}

type bridgeConn struct {
	id        int
	ws        *websocket.Conn
	hello     BridgeHello
	table     cardTable
	turnEnd   func(composerStatus string) string // the adapter's reading of how a turn ended; nil without one
	workspace string                             // OS path of hello.Workspace

	screen sync.Mutex // held while a send has the window's screen, and by goBack

	mu        sync.Mutex
	state     BridgeState
	seen      time.Time
	seq       int
	pending   map[string]chan bridgeReply
	terms     map[string]*modelTermsPending // one policy decision per visible agreement
	reloading bool                          // took cursor.reload; its script answers busy to everything else meanwhile
	typing    int                           // sends typed into the window so far; a goBack stands down for a later one
	goingBack string                        // the conversation the latest send's goBack is to open again, until it has
}

func (c *bridgeConn) snapshot() BridgeState {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.state
}

// bridges is the set of connected windows.
type bridges struct {
	n     *Node
	mu    sync.Mutex
	conns map[int]*bridgeConn
	next  int
}

func newBridges(n *Node) *bridges { return &bridges{n: n, conns: map[int]*bridgeConn{}} }

// Connected reports whether at least one window is connected.
func (b *bridges) Connected() bool { return b.count() > 0 }

// creating reports whether a connected window says it is building a
// conversation. A script that does not send the field never says yes.
func (b *bridges) creating() bool {
	if b == nil {
		return false
	}
	for _, c := range b.list() {
		if c.snapshot().Creating {
			return true
		}
	}
	return false
}

func (b *bridges) count() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.conns)
}

func (b *bridges) list() []*bridgeConn {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]*bridgeConn, 0, len(b.conns))
	for _, c := range b.conns {
		out = append(out, c)
	}
	return out
}

func (b *bridges) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	log := b.n.log
	key, err := config.ReadKeyFile(b.n.cfg.BridgeKeyPath())
	if err != nil {
		http.Error(w, "bridge not configured", http.StatusServiceUnavailable)
		return
	}
	// the script runs in a vscode-file://vscode-app page; anything that
	// presents another Origin is a browser page and is refused
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{OriginPatterns: []string{"vscode-app"}})
	if err != nil {
		log.Warn("bridge refused", "reason", "origin")
		return
	}
	ws.SetReadLimit(maxBridgeMessage)
	hello, table, refused := b.handshake(r.Context(), ws, key)
	if refused != "" {
		if refused == refusedOutdated {
			log.Warn("bridge refused", "reason", refused, "fix", "the patched Cursor runs a bridge script from another tether build: run tether cursor patch apply, then reload the Cursor window")
		} else {
			log.Warn("bridge refused", "reason", refused)
		}
		ws.Close(websocket.StatusPolicyViolation, "unauthorized")
		return
	}
	if !table.known {
		log.Warn("bridge version has no card table; its cards stay unknown", "version", logVersion(hello.Version))
	}
	c := &bridgeConn{ws: ws, hello: hello, table: table, workspace: hooks.NormalizeRoot(hello.Workspace), pending: map[string]chan bridgeReply{}}
	if a, ok := adapters.For(hello.Version); ok {
		c.turnEnd = a.TurnEnd
	}
	b.mu.Lock()
	b.next++
	c.id = b.next
	b.conns[c.id] = c
	// Under b.mu, so no window registers in between: clicks recorded for a
	// run of Cursor none of whose windows is connected now go.
	b.n.dropTermsAttempts(b.instancesLocked())
	b.mu.Unlock()
	b.n.windowCame(c)
	log.Info("bridge connected", "window", hello.WindowID, "main_pid", hello.MainPID, "conn", c.id)
	b.n.recheckAdapter() // a window that connects has usually just been patched or reloaded
	b.readLoop(c)
	// drop what the window reported before it leaves the set, so a caller
	// that sees no window also sees none of its state
	b.forget(c)
	b.mu.Lock()
	delete(b.conns, c.id)
	b.mu.Unlock()
	ws.CloseNow()
	log.Info("bridge disconnected", "window", hello.WindowID, "conn", c.id)
}

// Reasons a bridge connection is refused (node.log only).
const (
	refusedAuth     = "auth"            // no answer, wrong key, malformed nonce
	refusedOutdated = "outdated-script" // holds the key, but speaks another bridge protocol
	refusedUnnamed  = "no-window-hello" // proved the key, then never named its window
)

// handshake runs the challenge and returns the refusal reason, "" when the
// window is in. The key is checked first, so only a key holder can reach
// the protocol check; only a script that answered with the key gets the
// node's proof for its nonce. The acknowledgement also carries the button
// labels the script should scan for, from the card table of its version.
func (b *bridges) handshake(ctx context.Context, ws *websocket.Conn, key []byte) (BridgeHello, cardTable, string) {
	ctx, cancel := context.WithTimeout(ctx, bridgeAuthTimeout)
	defer cancel()
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return BridgeHello{}, cardTable{}, refusedAuth
	}
	challenge := hex.EncodeToString(raw)
	if err := wsjson.Write(ctx, ws, map[string]string{"challenge": challenge}); err != nil {
		return BridgeHello{}, cardTable{}, refusedAuth
	}
	var resp struct {
		HMAC   string `json:"hmac"`
		Nonce  string `json:"nonce"`
		Bridge int    `json:"bridge"` // bridge protocol of the script
		Hello  struct {
			Version string `json:"version"`
		} `json:"hello"`
	}
	if err := wsjson.Read(ctx, ws, &resp); err != nil {
		return BridgeHello{}, cardTable{}, refusedAuth
	}
	got, err := hex.DecodeString(resp.HMAC)
	if err != nil || !hmac.Equal(got, bridgeMAC(key, challenge)) {
		return BridgeHello{}, cardTable{}, refusedAuth
	}
	if resp.Bridge != bridgeProtocol {
		return BridgeHello{}, cardTable{}, refusedOutdated
	}
	if !hex64.MatchString(resp.Nonce) {
		return BridgeHello{}, cardTable{}, refusedAuth
	}
	table := b.n.cardTable(resp.Hello.Version)
	proof := hex.EncodeToString(bridgeMAC(key, nodeProofPrefix+resp.Nonce+"|"+challenge))
	if err := wsjson.Write(ctx, ws, map[string]any{"ok": true, "proof": proof, "labels": table.labels}); err != nil {
		return BridgeHello{}, cardTable{}, refusedAuth
	}
	// the script names its window and folder only after checking the proof
	nctx, ncancel := context.WithTimeout(b.n.ctx, bridgeNameTimeout)
	defer ncancel()
	var named struct {
		Hello *BridgeHello `json:"hello"`
	}
	if err := wsjson.Read(nctx, ws, &named); err != nil || named.Hello == nil {
		return BridgeHello{}, cardTable{}, refusedUnnamed
	}
	hello := *named.Hello
	hello.Version = resp.Hello.Version // the table was chosen by this one
	return hello, table, ""
}

// bridgeMAC is HMAC-SHA256 of msg under the bridge key.
func bridgeMAC(key []byte, msg string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(msg))
	return mac.Sum(nil)
}

var versionPattern = regexp.MustCompile(`^[0-9A-Za-z.\-]{1,32}$`)

func logVersion(v string) string {
	if versionPattern.MatchString(v) {
		return v
	}
	return "invalid"
}

func (b *bridges) readLoop(c *bridgeConn) {
	for {
		var msg struct {
			ID     string          `json:"id"`
			OK     bool            `json:"ok"`
			Result json.RawMessage `json:"result"`
			Error  string          `json:"error"`
			Op     string          `json:"op"`
			Data   json.RawMessage `json:"data"`
		}
		if err := wsjson.Read(b.n.ctx, c.ws, &msg); err != nil {
			return
		}
		switch {
		case msg.Op == "state":
			var st BridgeState
			if json.Unmarshal(msg.Data, &st) == nil {
				b.onState(c, st)
			}
		case msg.Op == "asks":
			var asks []CursorAsk
			if json.Unmarshal(msg.Data, &asks) == nil {
				b.onAsksReport(c, asks)
			}
		case msg.ID != "":
			c.mu.Lock()
			ch := c.pending[msg.ID]
			c.mu.Unlock()
			if ch != nil {
				ch <- bridgeReply{OK: msg.OK, Result: msg.Result, Error: msg.Error}
			}
		}
	}
}

// onAsksReport is a window's questions when they do not fit beside the rest
// of a state report. It replaces what that window last reported.
func (b *bridges) onAsksReport(c *bridgeConn, asks []CursorAsk) {
	asks = cursorAsksOf(asks)
	c.mu.Lock()
	prev := c.state
	st := prev
	st.Asks = asks
	st.AsksAside = false
	c.state, c.seen = st, b.n.now()
	c.mu.Unlock()
	b.n.onAsks(c, prev, st)
}

// onState records a window's report and feeds it to the node: what runs in
// the window (noteRuns), generating / idle per conversation, the
// conversation in front, and a ui event when anything visible changed. A
// report that shows how a turn the node saw running ended holds the queue
// when it was stopped by hand and lets it go when it completed
// (observeTurn); then cards that need a person hold their queue, all before
// the idle report can release it.
func (b *bridges) onState(c *bridgeConn, st BridgeState) {
	n := b.n
	for i := range st.Cards {
		st.Cards[i].Class = c.table.rule(st.Cards[i]).Class
	}
	aside := st.AsksAside
	if !aside {
		st.Asks = cursorAsksOf(st.Asks)
	}
	saidTerminals := st.Terminals != nil
	st.Terminals = cursorTerminalsOf(st.Terminals)
	saidQueued := st.Queued != nil
	st.Queued = cursorQueuedOf(st.Queued)
	runs, cut := runningOf(st)
	stops, statuses := stoppedOf(st), statusesOf(st)
	side, sideCut := sidebarOf(st)
	st.Running, st.RunningIncomplete, st.Stopped, st.Statuses = nil, false, nil, nil
	st.Sidebar, st.SidebarIncomplete = nil, false
	shownStopped := c.turnEnd != nil && c.turnEnd(st.ComposerStatus) == adapters.TurnStopped
	n.noteSidebar(c, side, sideCut, st.Active, shownStopped) // first: a window that says it takes the done pushes over
	n.noteRuns(c, runs, cut)
	n.noteStops(c, stops, statuses)
	c.mu.Lock()
	prev := c.state
	if aside {
		st.Asks = prev.Asks
	}
	if !saidTerminals {
		st.Terminals = prev.Terminals
	}
	if !saidQueued {
		st.Queued = prev.Queued
	}
	if st.CardsIncomplete {
		// A card the script left out may still be on screen: kept as last
		// seen until a complete report, it neither lets its queue go nor
		// counts as new when it is reported again.
		st.Cards = withUnreported(prev.Cards, st.Cards)
	}
	c.state, c.seen = st, n.now()
	external := n.trackModelTermsLocked(c, st)
	c.mu.Unlock()
	for _, p := range external {
		n.emitInterrupt(p.conv, interruptEvent{Type: eventInterrupt, Class: adapters.ClassModelTerms, Action: "externally-handled", Reason: "已由外部处理", CardID: p.card.ID})
	}
	if prev.Active != "" && prev.Active != st.Active {
		n.forgetUI(prev.Active)
	}
	if st.Focused || b.count() == 1 {
		n.mu.Lock()
		n.uiActive = st.Active
		n.mu.Unlock()
	}
	running, end := st.Generating, ""
	if c.turnEnd != nil {
		switch s := c.turnEnd(st.ComposerStatus); s {
		case adapters.TurnRunning:
			running = true
		case adapters.TurnStopped, adapters.TurnCompleted:
			end = s
		}
	}
	if st.Active != "" {
		n.observeTurn(st.Active, running, end)
	}
	n.holdCards(prev, st)
	n.onAsks(c, prev, st)
	n.onTerminals(prev, st)
	n.onQueued(prev, st)
	if st.Active != "" {
		n.observeIdle(st.Active, st.Generating, running)
	}
	if !reflect.DeepEqual(prev, st) {
		n.EmitData(protocol.EventConversation, st.Active, map[string]any{
			"type": "ui", "generating": st.Generating, "input_ready": st.InputReady, "composer_status": st.ComposerStatus, "cards": clientCards(st.Cards),
		})
	}
	n.onCards(c, prev, st)
	n.subagentsReconcile(c, st)
	n.arObserve()
	n.noteHost(hostCursor) // a window is how the node knows a turn runs where no hook reports it
}

// withUnreported is cards followed by the cards in before that it does not
// name and that a rule claims (an unknown card holds no queue and gets no
// click). Nothing is dropped to make room: a run of cut reports keeps every
// claimed card it has seen until a complete report.
func withUnreported(before, cards []Card) []Card {
	named := make(map[string]bool, len(cards))
	for _, k := range cards {
		named[k.ID] = true
	}
	out := append(make([]Card, 0, len(cards)+len(before)), cards...)
	for _, k := range before {
		if !named[k.ID] && k.Class != adapters.ClassUnknown {
			out = append(out, k)
		}
	}
	return out
}

// instancesLocked names the runs of Cursor that have a window connected.
// The caller holds b.mu.
func (b *bridges) instancesLocked() map[cursorInstance]bool {
	out := make(map[cursorInstance]bool, 1)
	for _, c := range b.conns {
		out[c.hello.instance()] = true
	}
	return out
}

// forget drops what a closed window told the node.
func (b *bridges) forget(c *bridgeConn) {
	st := c.snapshot()
	b.n.forgetModelTerms(c)
	b.n.holdCards(st, BridgeState{}) // its cards are no longer shown
	c.mu.Lock()
	c.state.Asks, c.state.Terminals, c.state.Queued = nil, nil, nil
	c.mu.Unlock()
	b.n.onAsks(c, st, BridgeState{})
	b.n.onTerminals(st, BridgeState{})
	b.n.onQueued(st, BridgeState{})
	b.n.windowGone(c)
	if st.Active == "" {
		b.n.noteHost(hostCursor) // what ran in it no longer counts
		return
	}
	b.n.forgetUI(st.Active)
	b.n.mu.Lock()
	if b.n.uiActive == st.Active {
		b.n.uiActive = ""
	}
	b.n.mu.Unlock()
	b.n.noteHost(hostCursor)
}

// call sends one request to a window and waits for its answer.
func (b *bridges) call(ctx context.Context, c *bridgeConn, op string, args any, timeout time.Duration) (json.RawMessage, error) {
	if args == nil {
		args = map[string]any{}
	}
	if b.n.bridgeExitRefused(c, op, args) {
		return nil, errMoltenExit
	}
	ch := make(chan bridgeReply, 1)
	c.mu.Lock()
	c.seq++
	id := strconv.Itoa(c.seq)
	c.pending[id] = ch
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
	}()
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := wsjson.Write(ctx, c.ws, map[string]any{"id": id, "op": op, "args": args}); err != nil {
		return nil, fmt.Errorf("bridge: write %s: %w", op, err)
	}
	select {
	case r := <-ch:
		if !r.OK {
			reason := r.Error
			if reason == "" {
				reason = "failed"
			}
			return nil, &errBridge{reason: reason}
		}
		return r.Result, nil
	case <-ctx.Done():
		return nil, errBridgeTimeout
	}
}

// pick chooses the window for a conversation: the one showing it, else an
// agent (Glass) window, which can open any agent; among equals the focused
// one, then the most recently connected.
func (b *bridges) pick(conv string) *bridgeConn {
	if conv != "" && b.n.owned(conv) {
		return nil
	}
	var best *bridgeConn
	bestRank := -1
	for _, c := range b.list() {
		st := c.snapshot()
		rank := 0
		if conv != "" && st.Active == conv {
			rank += 4
		}
		if st.Glass {
			rank += 2
		}
		if st.Focused {
			rank++
		}
		if rank > bestRank || (rank == bestRank && c.id > best.id) {
			best, bestRank = c, rank
		}
	}
	return best
}

// focused returns the unique window that currently reports focus.
func (b *bridges) focused() *bridgeConn {
	var front *bridgeConn
	for _, c := range b.list() {
		if !c.snapshot().Focused {
			continue
		}
		if front != nil {
			return nil
		}
		front = c
	}
	return front
}

func (b *bridges) isFront(c *bridgeConn, conv string) bool {
	return b.focused() == c && c.snapshot().Active == conv
}

// glass is the agent window pick would choose, or nil without one.
func (b *bridges) glass() *bridgeConn {
	if c := b.pick(""); c != nil && c.snapshot().Glass {
		return c
	}
	return nil
}

// forWorkspace returns the window that has the folder open.
func (b *bridges) forWorkspace(path string) *bridgeConn {
	want := normWorkspace(path)
	for _, c := range b.list() {
		if want != "" && normWorkspace(c.workspace) == want {
			return c
		}
	}
	return nil
}

// fileURI is the file URI of an absolute local path: /a/b or C:\a\b.
func fileURI(p string) string {
	p = filepath.ToSlash(filepath.Clean(p))
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return (&url.URL{Scheme: "file", Path: p}).String()
}

func normWorkspace(p string) string {
	p = strings.TrimRight(strings.ReplaceAll(strings.TrimSpace(p), `\`, "/"), "/")
	if len(p) > 1 && p[1] == ':' {
		p = strings.ToLower(p)
	}
	return p
}

// focus makes conv the conversation in front of window c.
func (b *bridges) focus(ctx context.Context, c *bridgeConn, conv string) error {
	if c.snapshot().Active == conv {
		return nil
	}
	if _, err := b.call(ctx, c, "open_conversation", map[string]string{"id": conv}, bridgeCallTimeout); err != nil {
		return err
	}
	deadline := time.Now().Add(bridgeOpenTimeout)
	for c.snapshot().Active != conv {
		if time.Now().After(deadline) {
			return &errBridge{reason: "conversation did not open"}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	return nil
}

// Send implements Sender. An agent (Glass) window takes the message for any
// of its agents without the screen (the submit op); otherwise, or with a
// script that has no submit, the conversation is brought to the front of
// the window, the composer filled and submitted, and the conversation that
// was in front opened again. The op names its conversation; the script
// answers not-found rather than type into another composer that came to the
// front in the meantime. A send op without an answer in time is
// errSendUnanswered (a timeout while opening the conversation typed
// nothing). model, when given, is the model of the turn and stays the
// conversation's. effort, when given, is that model's reasoning effort.
// The node's own sends (继续, retries) come this way and never reach a
// Molten conversation.
func (b *bridges) Send(ctx context.Context, conv, text, model, effort string) error {
	if conv != "" && b.n.owned(conv) {
		return errMoltenExit
	}
	return b.sendTurn(ctx, conv, text, model, effort, nil, nil)
}

// sendTurn is Send that may also set Fast and carry pictures. fast nil
// leaves the parameter as it is. Only a user's send calls it directly; that
// is the one way into a Molten conversation (sendOwned).
func (b *bridges) sendTurn(ctx context.Context, conv, text, model, effort string, fast *bool, images []bridgeImage) error {
	if conv != "" && b.n.owned(conv) {
		return b.sendOwned(ctx, conv, text, model, effort, fast, images)
	}
	c := b.pick(conv)
	if c == nil {
		return errNoBridge
	}
	_, err := b.sendTo(ctx, c, conv, text, model, effort, fast, false, false, images)
	return err
}

// sendOwned delivers an owned conversation only through a Glass window's
// submit, and only when glassSubmitOK allows it. Typing into a composer is
// not that path.
func (b *bridges) sendOwned(ctx context.Context, conv, text, model, effort string, fast *bool, images []bridgeImage) error {
	if !b.n.glassSubmitOK(conv) {
		return errNoBridge
	}
	c := b.glass()
	if c == nil {
		return errNoBridge
	}
	if len(images) > 0 && !c.snapshot().takesPictures() {
		return errAttachUnsupported
	}
	_, err := b.submit(ctx, c, conv, text, model, effort, fast, false, images)
	if bridgeUnsupported(err) {
		if len(images) > 0 {
			return errAttachUnsupported
		}
		return errNoBridge
	}
	return err
}

// follow is how a new message goes out while conv is generating: "steer"
// when Cursor would insert it into the running turn, "queue" otherwise.
// An older script, or a window that is not an agent window, is "queue".
// Only return the actual connection for a bridge that supports queue-only submit.
// A recycled or older window must never interpret the flag as a normal send.
func (b *bridges) follow(ctx context.Context, conv string) (string, *bridgeConn, error) {
	c := b.pick(conv)
	if c == nil || !c.snapshot().Glass {
		return "queue", nil, nil
	}
	raw, err := b.call(ctx, c, "follow", map[string]string{"conversation": conv}, 5*time.Second)
	if bridgeUnsupported(err) || errors.Is(err, errNoBridge) {
		return "queue", nil, nil
	}
	if err != nil {
		return "queue", nil, err
	}
	var r struct {
		Mode   string `json:"mode"`
		Native bool   `json:"native_queue"`
	}
	if json.Unmarshal(raw, &r) != nil || (r.Mode != "steer" && r.Mode != "queue") {
		return "queue", nil, nil
	}
	if !r.Native || r.Mode != "queue" {
		c = nil
	}
	return r.Mode, c, nil
}

// Only an explicit pre-submit refusal permits local fallback. A lost answer
// can mean the item is already on the desktop; never schedule a second copy.
func (b *bridges) enqueueGlass(ctx context.Context, c *bridgeConn, conv, text, model, effort string, fast *bool) (map[string]any, error) {
	args := map[string]any{"conversation": conv, "text": text, "model_id": model, "effort": effort, "enqueue": true}
	if fast != nil {
		args["fast"] = *fast
	}
	raw, err := b.call(ctx, c, "submit", args, bridgeSendTimeout)
	if err != nil {
		var eb *errBridge
		if errors.As(err, &eb) && eb.reason != "failed: unconfirmed" || errors.Is(err, errMoltenExit) {
			return nil, err
		}
		return nil, errSendUnanswered
	}
	var row struct {
		ID       string `json:"item_id"`
		Position int    `json:"position"`
	}
	if json.Unmarshal(raw, &row) != nil || !queuedID.MatchString(row.ID) || row.Position < 1 || row.Position > maxCursorQueuedConv {
		return nil, errSendUnanswered
	}
	return cursorQueuedReply(row.ID, row.Position), nil
}

func cursorQueuedReply(id string, position int) map[string]any {
	return map[string]any{"queued": true, "cursor_queue": true, "item_id": id, "position": position}
}

// sendTo sends through window c. Pictures go only through an agent
// window's submit, never typed: a window or script that cannot carry them
// is errAttachUnsupported, and nothing is sent.
func (b *bridges) sendTo(ctx context.Context, c *bridgeConn, conv, text, model, effort string, fast *bool, requireFocus, now bool, images []bridgeImage) (string, error) {
	if requireFocus && !b.isFront(c, conv) {
		return "", &errBridge{reason: "not-focused"}
	}
	if len(images) > 0 {
		if conv == "" || !c.snapshot().takesPictures() {
			return "", errAttachUnsupported
		}
		how, err := b.submit(ctx, c, conv, text, model, effort, fast, now, images)
		if bridgeUnsupported(err) {
			return "", errAttachUnsupported
		}
		return how, err
	}
	if conv != "" && c.snapshot().Glass {
		how, err := b.submit(ctx, c, conv, text, model, effort, fast, now, nil)
		if !bridgeUnsupported(err) {
			return how, err
		}
	}
	c.screen.Lock()
	defer c.screen.Unlock()
	c.mu.Lock()
	c.typing++
	typing := c.typing
	earlier := c.goingBack // a send just before this one has not gone back yet: go back where it would have
	c.goingBack = ""
	active := c.state.Active
	c.mu.Unlock()
	back := ""
	if !requireFocus && conv != "" {
		if active != conv {
			back = active
			if earlier != "" {
				back = earlier
			}
		}
		if back == conv {
			back = ""
		}
		if err := b.focus(ctx, c, conv); err != nil {
			return "", err
		}
	}
	if model != "" || effort != "" || fast != nil {
		setArgs := map[string]string{"model_id": model, "conversation": conv}
		if effort != "" {
			setArgs["effort"] = effort
		}
		putFast(setArgs, fast)
		if _, err := b.call(ctx, c, "set_model", setArgs, bridgeCallTimeout); err != nil {
			return "", err
		}
	}
	args := map[string]any{"conversation": conv, "text": text}
	if requireFocus {
		args["require_focus"] = true
	}
	_, err := b.call(ctx, c, "send", args, bridgeSendTimeout)
	if errors.Is(err, errBridgeTimeout) {
		return "", errSendUnanswered
	}
	if err == nil && back != "" {
		c.mu.Lock()
		if c.typing == typing {
			c.goingBack = back
		}
		c.mu.Unlock()
		go b.goBack(c, conv, back, typing)
	}
	if err != nil {
		return "", err
	}
	return "sent", nil
}

// submit sends text to conv through its agent, the window's screen left as
// it is. now asks the script to send while the turn runs: steer into it, or
// send the queued follow-up at once, whichever that conversation does. A
// script that cannot is "unsupported" (nothing was sent). The how it answers
// is "steer", "queue" or "sent".
func (b *bridges) submit(ctx context.Context, c *bridgeConn, conv, text, model, effort string, fast *bool, now bool, images []bridgeImage) (string, error) {
	args := map[string]string{"conversation": conv, "text": text}
	if model != "" {
		args["model_id"] = model
	}
	if effort != "" {
		args["effort"] = effort
	}
	putFast(args, fast)
	payload := map[string]any{}
	for k, v := range args {
		payload[k] = v
	}
	if now {
		payload["now"] = true
	}
	if len(images) > 0 {
		payload["images"] = images
	}
	raw, err := b.call(ctx, c, "submit", payload, bridgeSendTimeout)
	var eb *errBridge
	if errors.Is(err, errBridgeTimeout) || (errors.As(err, &eb) && eb.reason == "failed: unconfirmed") {
		return "", errSendUnanswered
	}
	if err != nil {
		return "", err
	}
	var r struct {
		How string `json:"how"`
	}
	if json.Unmarshal(raw, &r) != nil || (r.How != "steer" && r.How != "queue" && r.How != "sent") {
		r.How = "sent"
	}
	return r.How, nil
}

// goBackAfter is how long a window that was brought a conversation to send
// to keeps it in front before the one it showed before comes back.
const goBackAfter = 1500 * time.Millisecond

// goBack opens back again in window c once the send to conv has settled,
// unless someone has opened another conversation there meanwhile or
// another send to the window has begun (typing is this send's count).
func (b *bridges) goBack(c *bridgeConn, conv, back string, typing int) {
	select {
	case <-b.n.ctx.Done():
		return
	case <-time.After(goBackAfter):
	}
	c.screen.Lock()
	defer c.screen.Unlock()
	c.mu.Lock()
	stale := c.typing != typing
	if !stale {
		c.goingBack = ""
	}
	moved := c.state.Active != conv
	c.mu.Unlock()
	if stale || moved {
		return
	}
	ctx, cancel := context.WithTimeout(b.n.ctx, bridgeCallTimeout)
	defer cancel()
	if _, err := b.call(ctx, c, "open_conversation", map[string]string{"id": back}, bridgeCallTimeout); err != nil {
		b.n.log.Info("bridge: could not open the earlier conversation again", "err", err.Error())
	}
}

// bridgeRefused: the script turned the request down for good (a model it
// will not pick, say); nothing was sent.
func bridgeRefused(err error) bool {
	var eb *errBridge
	return errors.As(err, &eb) && strings.HasPrefix(eb.reason, "refused:")
}

// bridgeUnsupported: the script has no such op (an older one).
func bridgeUnsupported(err error) bool {
	var eb *errBridge
	return errors.As(err, &eb) && eb.reason == "unsupported"
}

// newChat asks an agent window to start a new agent (in the workspace, when
// given) with text, else the classic window for the workspace (or the one
// pick chooses); it returns the new conversation id when the script knows
// it. model, when given, is set on the new agent before the prompt goes
// out (agent windows only).
func (b *bridges) newChat(ctx context.Context, workspace, text, model, effort string, fast *bool, images []bridgeImage) (string, error) {
	strs := map[string]string{"text": text}
	if model != "" {
		strs["model_id"] = model
	}
	if effort != "" {
		strs["effort"] = effort
	}
	putFast(strs, fast)
	args := map[string]any{}
	for k, v := range strs {
		args[k] = v
	}
	c := b.glass()
	if len(images) > 0 {
		// before anything is pressed: only an agent window's script that says so carries pictures
		if c == nil || !c.snapshot().takesPictures() {
			return "", errAttachUnsupported
		}
		args["images"] = images
	}
	switch {
	case c != nil && workspace != "":
		args["folder"] = fileURI(workspace)
	case c == nil && workspace != "":
		c = b.forWorkspace(workspace)
	case c == nil:
		c = b.pick("")
	}
	if c == nil {
		return "", errNoBridge
	}
	if !c.snapshot().Glass && b.n.moltenPresent() {
		return "", errMoltenExit
	}
	raw, err := b.call(ctx, c, "new_chat", args, bridgeNewChatTimeout)
	if err != nil {
		return "", err
	}
	var res struct {
		Conversation string `json:"conversation"`
	}
	_ = json.Unmarshal(raw, &res)
	return res.Conversation, nil
}

// waitGlass waits for an agent window to connect and report its services
// ready: a window that has just opened connects before its agent panel.
func (b *bridges) waitGlass(ctx context.Context, limit time.Duration) bool {
	deadline := time.Now().Add(limit)
	for c := b.glass(); c == nil || !c.snapshot().GlassReady; c = b.glass() {
		if time.Now().After(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(100 * time.Millisecond):
		}
	}
	return true
}

// bridgeError maps a bridge failure to the client-facing error.
func bridgeError(what string, err error) error {
	var eb *errBridge
	switch {
	case errors.Is(err, errNoBridge):
		return protocol.NewError(protocol.CodeUnavailable, "Cursor bridge not connected")
	case errors.Is(err, errMoltenExit):
		return protocol.NewError(protocol.CodeUnavailable, "%s: that conversation belongs to Molten; nothing was sent", what)
	case bridgeDraft(err):
		return protocol.NewError(protocol.CodeUnavailable, "%s: the agent in front holds an unsent draft; send or clear it first", what)
	case bridgeCreating(err):
		return protocol.NewError(protocol.CodeUnavailable, "%s: Cursor is still making a new agent in this window; try again in a few seconds", what)
	case errors.As(err, &eb):
		return protocol.NewError(protocol.CodeUnavailable, "%s: %s", what, eb.reason)
	case errors.Is(err, errBridgeTimeout):
		return protocol.NewError(protocol.CodeUnavailable, "%s: Cursor did not answer in time", what)
	}
	return protocol.NewError(protocol.CodeUnavailable, "%s failed: %v", what, err)
}
