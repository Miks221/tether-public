package node

// DSH (DeepSeek Harness: DSH Desktop, DSH Desktop Beta, DSH NEXT). List,
// read and send go through tether's bridge inside the running host; while it
// is closed, list and read come from its session files on disk, and a send
// or a new conversation opens it first. The bridge dials GET /dsh-bridge and runs
// the same handshake as Kiro's bridge, under dsh-bridge.key:
// {challenge}; {hmac, nonce, bridge, hello:{version}}; {ok, proof};
// {hello:{version, profile, home, harness_version}}. After that the node
// sends {id, op, args} and the bridge answers {id, ok, result|error}, and
// the bridge pushes {op:"event", data}. Message text stays out of the log.

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/dsh"
	"github.com/Miks221/tether-public/internal/protocol"
	"github.com/Miks221/tether-public/internal/webpush"
)

const (
	dshCallTimeout  = 15 * time.Second
	dshNotRunning   = "DSH is not running"
	dshNotInstalled = "tether's DSH bridge is not installed"
	dshBridgeStale  = "tether's DSH bridge is out of date; restart DSH"
	dshOutdated     = "outdated-bridge"
)

// dshAppUp reports whether the DSH executable is running. It never starts it.
// Tests replace it.
var dshAppUp = dsh.AppRunning

// dshLaunch opens DSH for a send while it is closed; tests replace it. The
// wait is for its bridge to connect, inside the page's minute for a call.
var (
	dshLaunch     = dsh.Launch
	dshLaunchWait = 40 * time.Second
	dshLaunchPoll = 250 * time.Millisecond
)

var (
	dshIDPattern     = regexp.MustCompile(`^session-[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	dshModelPattern  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}/[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	dshEffortPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,31}$`)
	dshProfileWord   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
)

// dshHost is the node's side of one DSH profile.
type dshHost struct {
	disabled bool
	paths    dsh.Paths
	launchMu sync.Mutex // one start of DSH at a time (dshStart)

	mu        sync.Mutex
	bridges   map[int]*dshBridge
	next      int
	current   int
	problem   string
	gen       map[string]bool
	turns     map[string]int // turn starts and ends the bridges reported, per conversation; never reset (markSent)
	asks      map[string]map[string]dsh.Ask
	sending   map[string]bool
	models    *dshModelList
	closed    bool
	beginBusy func()
	endBusy   func()
}

type dshBridge struct {
	id    int
	ws    *websocket.Conn
	done  chan struct{}
	hello dshHello

	mu      sync.Mutex
	seq     int
	pending map[string]chan bridgeReply
}

type dshHello struct {
	Version string `json:"version"`
	Profile string `json:"profile"`
	Home    string `json:"home"`
	Harness string `json:"harness_version"`
	// Images: the bundle's send and new carry pictures (0.3.0 on); an
	// older one would leave them out, so pictures are refused to it.
	Images    bool `json:"images,omitempty"`
	Execution bool `json:"execution,omitempty"`
}

// dshTakesPictures: the connected bridge says it carries pictures.
func (n *Node) dshTakesPictures() bool {
	b := n.dshBridge()
	return b != nil && b.hello.Images
}

// dshPictures is the images field of a send or new: base64 bytes and type.
func dshPictures(files []attachFile) ([]map[string]string, error) {
	raw, err := pictureBytes(files, inlinePictureLimit)
	if err != nil {
		return nil, err
	}
	out := make([]map[string]string, len(files))
	for i, f := range files {
		out[i] = map[string]string{"data": base64.StdEncoding.EncodeToString(raw[i]), "media_type": f.Mime}
	}
	return out, nil
}

type dshModel struct {
	ID            string   `json:"id"`
	Display       string   `json:"display"`
	Efforts       []string `json:"efforts"`
	DefaultEffort string   `json:"default_effort"`
}

type dshModelList struct {
	Models  []dshModel `json:"models"`
	Current *struct {
		ModelID string `json:"model_id"`
		Effort  string `json:"effort,omitempty"`
	} `json:"current,omitempty"`
}

type dshNote struct {
	conv    string
	data    map[string]any
	changed bool
}

func newDSHHost(cfg config.DSH) *dshHost {
	return &dshHost{
		disabled: cfg.Disabled,
		paths:    dsh.Discover(cfg.Home, cfg.Profile, cfg.Executable),
		bridges:  map[int]*dshBridge{},
		gen:      map[string]bool{},
		turns:    map[string]int{},
		asks:     map[string]map[string]dsh.Ask{},
		sending:  map[string]bool{},
	}
}

func (n *Node) registerDSH() {
	n.Handle(string(capability.DSHStatus), n.dshStatus)
	n.Handle(string(capability.DSHConversationsList), n.dshList)
	n.Handle(string(capability.DSHConversationRead), n.withOrigin(hostDSH, n.dshRead))
	n.Handle(string(capability.DSHConversationSend), n.dshSend)
	n.Handle(string(capability.DSHConversationNew), n.dshNew)
	n.Handle(string(capability.DSHInterrupt), n.dshInterrupt)
	n.Handle(string(capability.DSHInteractionRespond), n.dshRespond)
	n.Handle(string(capability.DSHModels), n.dshModels)
}

func (n *Node) serveDSHBridge(w http.ResponseWriter, r *http.Request) {
	h := n.dsh
	if r.Header.Get("Origin") != "" {
		n.log.Warn("dsh bridge refused", "reason", "origin")
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if h.disabled {
		http.Error(w, "dsh disabled", http.StatusServiceUnavailable)
		return
	}
	key, err := config.ReadKeyFile(n.cfg.DSHBridgeKeyPath())
	if err != nil {
		http.Error(w, "dsh bridge not configured", http.StatusServiceUnavailable)
		return
	}
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	ws.SetReadLimit(maxBridgeMessage)
	hello, refused := n.dshHandshake(r.Context(), ws, key)
	if refused != "" {
		reason := refused
		if reason == refusedOutdated {
			reason = dshOutdated
		}
		n.log.Warn("dsh bridge refused", "reason", reason)
		h.mu.Lock()
		if h.current == 0 {
			h.problem = reason
		}
		h.mu.Unlock()
		ws.Close(websocket.StatusPolicyViolation, "unauthorized")
		return
	}
	b := &dshBridge{ws: ws, done: make(chan struct{}), hello: hello, pending: map[string]chan bridgeReply{}}
	var old *websocket.Conn
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		ws.CloseNow()
		return
	}
	h.next++
	b.id = h.next
	if prev := h.bridges[h.current]; prev != nil {
		old = prev.ws
	}
	h.bridges[b.id] = b
	h.current = b.id
	h.problem = ""
	h.mu.Unlock()
	if old != nil {
		old.CloseNow()
	}
	n.log.Info("dsh bridge connected", "conn", b.id, "version", logVersion(hello.Version), "profile", hello.Profile, "harness", logVersion(hello.Harness))
	n.dshReadLoop(b)
	close(b.done)
	var stale []dshNote
	h.mu.Lock()
	if h.current == b.id {
		h.current = 0
		// as for a dropped Kiro window: what it said is no longer known
		for id, on := range h.gen {
			if on {
				stale = append(stale, dshNote{conv: id, data: map[string]any{"type": "dsh", "generating": false}})
			}
		}
		clear(h.gen)
	}
	delete(h.bridges, b.id)
	h.mu.Unlock()
	n.emitDSH(stale)
	b.mu.Lock()
	for id, ch := range b.pending {
		delete(b.pending, id)
		close(ch)
	}
	b.mu.Unlock()
	ws.CloseNow()
	n.log.Info("dsh bridge disconnected", "conn", b.id)
}

func (n *Node) dshHandshake(ctx context.Context, ws *websocket.Conn, key []byte) (dshHello, string) {
	ctx, cancel := context.WithTimeout(ctx, bridgeAuthTimeout)
	defer cancel()
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return dshHello{}, refusedAuth
	}
	challenge := hex.EncodeToString(raw)
	if err := wsjson.Write(ctx, ws, map[string]string{"challenge": challenge}); err != nil {
		return dshHello{}, refusedAuth
	}
	var resp struct {
		HMAC   string `json:"hmac"`
		Nonce  string `json:"nonce"`
		Bridge int    `json:"bridge"`
	}
	if err := wsjson.Read(ctx, ws, &resp); err != nil {
		return dshHello{}, refusedAuth
	}
	got, err := hex.DecodeString(resp.HMAC)
	if err != nil || !hmac.Equal(got, bridgeMAC(key, challenge)) {
		return dshHello{}, refusedAuth
	}
	if resp.Bridge != dsh.BridgeProtocol {
		return dshHello{}, refusedOutdated
	}
	if !hex64.MatchString(resp.Nonce) {
		return dshHello{}, refusedAuth
	}
	proof := hex.EncodeToString(bridgeMAC(key, nodeProofPrefix+resp.Nonce+"|"+challenge))
	if err := wsjson.Write(ctx, ws, map[string]any{"ok": true, "proof": proof}); err != nil {
		return dshHello{}, refusedAuth
	}
	nctx, ncancel := context.WithTimeout(n.ctx, bridgeNameTimeout)
	defer ncancel()
	var named struct {
		Hello *dshHello `json:"hello"`
	}
	if err := wsjson.Read(nctx, ws, &named); err != nil || named.Hello == nil || !validDSHHello(*named.Hello) {
		return dshHello{}, refusedUnnamed
	}
	return *named.Hello, ""
}

func validDSHHello(h dshHello) bool {
	if !versionPattern.MatchString(h.Version) || !dshProfileWord.MatchString(h.Profile) {
		return false
	}
	if h.Harness != "" && !versionPattern.MatchString(h.Harness) {
		return false
	}
	if h.Home == "" {
		return true
	}
	if strings.ContainsAny(h.Home, "\r\n") || len(h.Home) > 512 || !filepath.IsAbs(h.Home) {
		return false
	}
	return true
}

func (n *Node) dshReadLoop(b *dshBridge) {
	for {
		var msg struct {
			ID     string          `json:"id"`
			OK     bool            `json:"ok"`
			Result json.RawMessage `json:"result"`
			Error  string          `json:"error"`
			Op     string          `json:"op"`
			Data   json.RawMessage `json:"data"`
		}
		if err := wsjson.Read(n.ctx, b.ws, &msg); err != nil {
			return
		}
		switch {
		case msg.Op == "event":
			n.dshApply(msg.Data)
		case msg.ID != "":
			reply := bridgeReply{OK: msg.OK, Result: msg.Result, Error: dshWord(msg.Error)}
			b.mu.Lock()
			ch := b.pending[msg.ID]
			b.mu.Unlock()
			if ch != nil {
				select {
				case ch <- reply:
				default:
				}
			}
		}
	}
}

func (b *dshBridge) call(ctx context.Context, op string, args any) (json.RawMessage, error) {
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
	ctx, cancel := context.WithTimeout(ctx, dshCallTimeout)
	defer cancel()
	if err := wsjson.Write(ctx, b.ws, map[string]any{"id": id, "op": op, "args": args}); err != nil {
		return nil, err
	}
	select {
	case r, ok := <-ch:
		if !ok {
			return nil, &errBridge{reason: "disconnected"}
		}
		if !r.OK {
			return nil, &errBridge{reason: dshWord(r.Error)}
		}
		return r.Result, nil
	case <-b.done:
		return nil, &errBridge{reason: "disconnected"}
	case <-ctx.Done():
		return nil, errBridgeTimeout
	}
}

func (n *Node) dshBridge() *dshBridge {
	h := n.dsh
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil
	}
	return h.bridges[h.current]
}

func (n *Node) dshCall(ctx context.Context, op string, args any) (json.RawMessage, error) {
	b := n.dshBridge()
	if b == nil {
		return nil, &errBridge{reason: "disconnected"}
	}
	return b.call(ctx, op, args)
}

func (n *Node) dshReady() error {
	if n.dsh.disabled {
		return protocol.NewError(protocol.CodeUnsupported, "DSH is disabled in node.toml")
	}
	if n.dshBridge() == nil {
		return n.dshDownError()
	}
	return nil
}

// dshStart is dshReady for a send or a new conversation: when the bridge is
// down because DSH is not running, it opens DSH in the background and waits
// for its bridge. A missing or stale bridge bundle is reported as before,
// since starting DSH would not connect it.
func (n *Node) dshStart(ctx context.Context) error {
	if n.dshReady() == nil {
		return nil
	}
	if err := n.dshStartable(); err != nil {
		return err
	}
	h := n.dsh
	h.launchMu.Lock()
	defer h.launchMu.Unlock()
	if n.dshBridge() != nil {
		return nil
	}
	if err := dshLaunch(h.paths.Executable); err != nil {
		n.log.Warn("dsh start failed", "err", err.Error())
		return protocol.NewError(protocol.CodeUnavailable, "could not start DSH")
	}
	n.log.Info("dsh started")
	wait, cancel := context.WithTimeout(ctx, dshLaunchWait)
	defer cancel()
	t := time.NewTicker(dshLaunchPoll)
	defer t.Stop()
	for n.dshBridge() == nil {
		select {
		case <-wait.Done():
			n.log.Warn("dsh did not connect after start")
			return protocol.NewError(protocol.CodeUnavailable, "DSH did not start in time")
		case <-t.C:
		}
	}
	return nil
}

// dshStartable is dshReady that lets through a DSH that is only not running,
// so a send can check its request before dshStart opens DSH for it.
func (n *Node) dshStartable() error {
	err := n.dshReady()
	if err != nil && !n.dsh.disabled && n.dshDownReason() == dshNotRunning {
		return nil
	}
	return err
}

// dshDownError says which of the three disconnected cases it is. A bundle
// that is not this build's, or a current bundle the running process has not
// loaded, needs a restart before the bridge can connect.
func (n *Node) dshDownError() error {
	return protocol.NewError(protocol.CodeUnavailable, "%s", n.dshDownReason())
}

func (n *Node) dshDownReason() string {
	switch dsh.CheckBundle(n.cfg).State {
	case "not-installed":
		return dshNotInstalled
	case "out-of-date":
		return dshBridgeStale
	}
	exe := ""
	if n.dsh != nil {
		exe = n.dsh.paths.Executable
	}
	if !dshAppUp(exe) {
		return dshNotRunning
	}
	return dshBridgeStale
}

func (n *Node) closeDSH() {
	h := n.dsh
	if h == nil {
		return
	}
	h.mu.Lock()
	h.closed = true
	bridges := h.bridges
	h.bridges = map[int]*dshBridge{}
	h.current = 0
	h.mu.Unlock()
	for _, b := range bridges {
		b.ws.CloseNow()
	}
}

func dshWord(s string) string {
	switch s {
	case "not_found", "busy", "bad_request", "unsupported", "failed", "disconnected", "not_continued", "pictures_refused", "preset_refused":
		return s
	default:
		if s == "" {
			return "failed"
		}
		return "failed"
	}
}

func (n *Node) dshApply(raw json.RawMessage) {
	var head struct {
		Kind       string   `json:"kind"`
		ID         string   `json:"id"`
		Title      string   `json:"title"`
		Workspace  string   `json:"workspace"`
		Updated    int64    `json:"updated_at"`
		Generating bool     `json:"generating"`
		Reason     string   `json:"reason"`
		Ask        *dsh.Ask `json:"ask"`
		ToolCall   string   `json:"tool_call_id"`
	}
	if json.Unmarshal(raw, &head) != nil || !dshIDPattern.MatchString(head.ID) {
		return
	}
	if n.dshActivity(head.Kind, head.ID, raw) {
		return
	}
	turn := head.Kind == "generating"
	if turn && !head.Generating {
		n.hq.endSeen(head.ID) // before the flag says idle: judged below (hostqueue.go)
	}
	h := n.dsh
	var notes []dshNote
	var gone []string // the cards of a conversation that was disposed
	newAsk, ended := "", false
	h.mu.Lock()
	switch head.Kind {
	case "created":
		h.gen[head.ID] = head.Generating
		notes = append(notes, dshNote{conv: head.ID, changed: true})
	case "disposed":
		delete(h.gen, head.ID)
		for id := range h.asks[head.ID] {
			gone = append(gone, id)
		}
		delete(h.asks, head.ID)
		n.forgetOrigin(hostDSH, head.ID)
		notes = append(notes, dshNote{conv: head.ID, changed: true})
	case "generating":
		ended = h.gen[head.ID] && !head.Generating // a bridge's hello repeats every idle session's last end
		h.gen[head.ID] = head.Generating
		h.turns[head.ID]++
		data := map[string]any{"type": "dsh", "generating": head.Generating}
		if !head.Generating {
			data["action"] = "turn_ended"
			if head.Reason != "" {
				data["reason"] = dshWordReason(head.Reason)
			}
		}
		notes = append(notes, dshNote{conv: head.ID, data: data})
	case "title":
		title, _ := clipText(head.Title, dsh.MaxDetail)
		notes = append(notes, dshNote{conv: head.ID, changed: true, data: map[string]any{"type": "dsh", "title": title}})
	case "ask":
		if head.Ask != nil && head.Ask.ToolCallID != "" && head.Ask.Kind == "question" {
			if h.asks[head.ID] == nil {
				h.asks[head.ID] = map[string]dsh.Ask{}
			}
			shown := boundDSHAsk(safeDSHAsk(head.ID, *head.Ask))
			if _, had := h.asks[head.ID][shown.ToolCallID]; !had {
				newAsk = shown.ToolCallID
			}
			h.asks[head.ID][shown.ToolCallID] = shown
			pub := shown
			pub.Questions = nil
			notes = append(notes, dshNote{conv: head.ID, data: map[string]any{"type": "dsh", "ask": pub}})
		}
	case "ask_cleared":
		if head.ToolCall != "" {
			shown := safeAskID(hostDSH, head.ID, head.ToolCall)
			if m := h.asks[head.ID]; m != nil {
				delete(m, shown)
			}
			notes = append(notes, dshNote{conv: head.ID, data: map[string]any{"type": "dsh", "ask_cleared": shown}})
		}
	}
	h.mu.Unlock()
	for _, id := range gone {
		n.askGone(hostDSH, head.ID, id)
	}
	n.emitDSH(notes)
	if newAsk != "" {
		n.askRoute(hostDSH, head.ID, newAsk, "")
	}
	switch {
	case turn && head.Generating:
		n.hq.turnBegan(head.ID, n.now())
	case turn:
		switch {
		case !ended, head.Reason == "aborted", head.Reason == "interrupted":
		case head.Reason == "error", head.Reason == "blocked":
			n.convPush(webpush.KindError, hostDSH, head.ID, "")
		default:
			n.convPush(webpush.KindDone, hostDSH, head.ID, "")
		}
		n.hostEnd(hostDSH, head.ID, queueHosts[hostDSH].stopped(head.Reason))
	}
}

func (n *Node) emitDSH(notes []dshNote) {
	var changed []string
	for _, note := range notes {
		if tc, ok := note.data["ask_cleared"].(string); ok {
			n.askGone(hostDSH, note.conv, tc)
		}
		if note.data != nil {
			n.EmitData(protocol.EventConversation, note.conv, note.data)
		}
		if note.changed && note.conv != "" {
			changed = append(changed, note.conv)
		}
	}
	if len(changed) > 0 {
		n.EmitData(protocol.EventConversationsChanged, "", map[string]any{"ids": changed, "host": "dsh"})
	}
	n.noteHost(hostDSH, changed...)
}

// dshActivity takes what the bridge says a conversation does: a tool call
// started (tool) or has its result (tool_result), or the model reasons or
// writes (phase). It reports whether kind was one of these. A bridge from
// before them says none of it, and a working conversation is then working.
// They count only while the conversation works and waits for no answer.
func (n *Node) dshActivity(kind, id string, raw json.RawMessage) bool {
	switch kind {
	case "tool", "tool_result", "phase":
	default:
		return false
	}
	var ev struct {
		CallID  string `json:"call_id"`
		Name    string `json:"name"`
		Summary string `json:"summary"`
		Phase   string `json:"phase"`
	}
	if json.Unmarshal(raw, &ev) != nil || kind != "phase" && (ev.CallID == "" || len(ev.CallID) > 128) {
		return true
	}
	if gen, asking := n.dsh.busy(id); !gen || asking {
		return true
	}
	switch kind {
	case "tool":
		name, _ := clipText(ev.Name, 64)
		summary, _ := clipText(ev.Summary, dshMaxSummary)
		if name == "" {
			name = "tool"
		}
		n.toolStarted(hostDSH, id, ev.CallID, protocol.Activity{Kind: protocol.ActivityTool, Name: name, Summary: summary})
	case "tool_result":
		n.toolEnded(hostDSH, id, ev.CallID)
	default:
		n.thinkingSaid(hostDSH, id, ev.Phase == "thinking")
	}
	return true
}

// dshMaxSummary is the cap of a tool summary, as the bridge and the rows
// clip it.
const dshMaxSummary = 200

func dshWordReason(s string) string {
	if kiroWordPattern.MatchString(s) {
		return s
	}
	return "other"
}

// safeDSHAsk shows a stand-in for a bridge id that does not fit
// askIDPattern and keeps the bridge's id for the answer.
func safeDSHAsk(conv string, a dsh.Ask) dsh.Ask {
	if id := safeAskID(hostDSH, conv, a.ToolCallID); id != a.ToolCallID {
		a.Orig, a.ToolCallID = a.ToolCallID, id
	}
	return a
}

// boundDSHAsk leaves a question whole. Past the form budget it is an oversize
// shell: no title, detail or options.
func boundDSHAsk(a dsh.Ask) dsh.Ask {
	shell := dsh.Ask{ToolCallID: a.ToolCallID, Orig: a.Orig, Kind: a.Kind, Tool: a.Tool, Oversize: true, Options: []dsh.Option{}}
	if a.Oversize {
		return shell
	}
	n := len(a.Title) + len(a.Detail)
	for _, o := range a.Options {
		n += len(o.Name)
	}
	if n > maxAskForm {
		return shell
	}
	return a
}

func clipText(s string, n int) (string, bool) {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) <= n {
		return s, false
	}
	cut := n
	for cut > 0 && s[cut]&0xC0 == 0x80 {
		cut--
	}
	return s[:cut], true
}

func (n *Node) dshErr(what, id string, err error) error {
	var eb *errBridge
	switch {
	case errors.Is(err, errBridgeTimeout):
		n.log.Warn(what+" timed out", "conversation", id)
		return protocol.NewError(protocol.CodeUnavailable, "DSH did not answer in time")
	case errors.As(err, &eb):
		switch eb.reason {
		case "not_found":
			return protocol.NewError(protocol.CodeBadRequest, "no such DSH conversation")
		case "busy":
			return protocol.NewError(protocol.CodeUnavailable, "DSH is still working on this conversation; send again when it has finished")
		case "bad_request":
			return protocol.NewError(protocol.CodeBadRequest, "DSH refused the request; nothing was sent")
		case "not_continued":
			return protocol.NewError(protocol.CodeBadRequest, "DSH has not continued this question; nothing was sent")
		case "pictures_refused":
			return protocol.NewError(protocol.CodeUnsupported, "DSH did not take the pictures (the selected model may take no images); nothing was sent")
		case "preset_refused":
			return protocol.NewError(protocol.CodeUnsupported, "DSH cannot confirm the selected permission preset; nothing was sent")
		case "disconnected":
			return n.dshDownError()
		default:
			n.log.Warn(what+" failed", "conversation", id, "reason", "failed")
			return protocol.NewError(protocol.CodeUnavailable, "DSH did not accept the request")
		}
	default:
		n.log.Warn(what+" failed", "conversation", id, "reason", "failed")
		return n.dshDownError()
	}
}

func (n *Node) dshStatus(_ context.Context, _ Caller, _ json.RawMessage) (any, error) {
	h := n.dsh
	_, kerr := os.Stat(n.cfg.DSHBridgeKeyPath())
	h.mu.Lock()
	b := h.bridges[h.current]
	problem := h.problem
	genN, askN := 0, 0
	for _, on := range h.gen {
		if on {
			genN++
		}
	}
	for _, m := range h.asks {
		askN += len(m)
	}
	h.mu.Unlock()
	out := map[string]any{
		"enabled":    !h.disabled,
		"bridge_key": kerr == nil,
		"connected":  b != nil,
		"profile":    h.paths.Profile,
		"home":       h.paths.Home,
		"executable": h.paths.Executable,
		"generating": genN,
		"questions":  askN,
	}
	if b == nil && problem != "" {
		out["problem"] = problem
	}
	if b != nil {
		out["version"] = b.hello.Version
		out["execution_supported"] = b.hello.Execution
		if b.hello.Harness != "" {
			out["harness_version"] = b.hello.Harness
		}
		if b.hello.Profile != "" {
			out["profile"] = b.hello.Profile
		}
		if b.hello.Home != "" {
			out["home"] = b.hello.Home
		}
	}
	return out, nil
}

// dshOffline: no bridge is connected and this computer keeps DSH's sessions
// on disk, so list and read come from there (internal/dsh/offline.go).
func (n *Node) dshOffline() bool {
	if n.dsh.disabled || n.dshBridge() != nil {
		return false
	}
	fi, err := os.Stat(filepath.Join(n.dsh.paths.Home, "sessions"))
	return err == nil && fi.IsDir()
}

func sameDSHDir(a, b string) bool {
	a, b = filepath.Clean(a), filepath.Clean(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

func (n *Node) dshList(ctx context.Context, _ Caller, args json.RawMessage) (any, error) {
	down := n.dshReady()
	if down != nil && !n.dshOffline() {
		return nil, down
	}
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
	if a.Limit <= 0 {
		a.Limit = db.DefaultLimit
	}
	if a.Limit > db.MaxLimit {
		a.Limit = db.MaxLimit
	}
	if down != nil {
		rows := dsh.OfflineList(n.dsh.paths.Home, a.Workspace, a.Limit, dshIDPattern.MatchString, sameDSHDir)
		out := make([]map[string]any, 0, len(rows))
		for _, row := range rows {
			out = append(out, map[string]any{
				"id": row.ID, "title": row.Title, "workspace": row.Workspace, "updated_at": row.UpdatedAt,
				"generating": false, "asking": false, "offline": true,
			})
		}
		return out, nil
	}
	raw, err := n.dshCall(ctx, "list", map[string]any{"limit": a.Limit, "workspace": a.Workspace})
	if err != nil {
		return nil, n.dshErr("dsh list", "", err)
	}
	var rows []struct {
		ID         string `json:"id"`
		Title      string `json:"title"`
		Workspace  string `json:"workspace"`
		UpdatedAt  int64  `json:"updated_at"`
		Generating bool   `json:"generating"`
	}
	if json.Unmarshal(raw, &rows) != nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "DSH returned an unreadable list")
	}
	h := n.dsh
	h.mu.Lock()
	out := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		if !dshIDPattern.MatchString(row.ID) {
			continue
		}
		h.gen[row.ID] = row.Generating
		title, _ := clipText(row.Title, dsh.MaxDetail)
		out = append(out, map[string]any{
			"id": row.ID, "title": title, "workspace": row.Workspace, "updated_at": row.UpdatedAt, "generating": row.Generating,
		})
	}
	h.mu.Unlock()
	n.noteHost(hostDSH) // what the list corrected is news to the other clients' lists
	for _, row := range out {
		id, _ := row["id"].(string)
		gen, asking := h.busy(id)
		row["asking"] = asking
		if a := n.rowActivity(hostDSH, id, gen && !asking); a != nil {
			row["activity"] = a
		}
	}
	return out, nil
}

type dshPage struct {
	db.Page
	Generating bool               `json:"generating"`
	Asks       []dsh.Ask          `json:"asks,omitempty"`
	Title      string             `json:"title,omitempty"`
	Activity   *protocol.Activity `json:"activity"` // what it does now; null: nothing
	Offline    bool               `json:"offline"`  // read from disk while DSH is closed
}

func (n *Node) dshRead(ctx context.Context, _ Caller, args json.RawMessage) (any, error) {
	down := n.dshReady()
	if down != nil && !n.dshOffline() {
		return nil, down
	}
	var a struct {
		ID          string `json:"id"`
		AfterSeq    int64  `json:"after_seq"`
		AfterRowID  int64  `json:"after_rowid"`
		BeforeRowID int64  `json:"before_rowid"`
		Limit       int    `json:"limit"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if !dshIDPattern.MatchString(a.ID) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "invalid DSH conversation id")
	}
	after := a.AfterSeq
	if after == 0 {
		after = a.AfterRowID
	}
	if a.Limit <= 0 {
		a.Limit = db.DefaultLimit
	}
	if a.Limit > db.MaxLimit {
		a.Limit = db.MaxLimit
	}
	if down != nil {
		p, err := dsh.OfflineProject(n.dsh.paths.Home, a.ID)
		if err != nil {
			n.log.Warn("dsh offline read failed", "conversation", a.ID)
			return nil, protocol.NewError(protocol.CodeUnavailable, "DSH history unavailable")
		}
		page := dsh.Page(p.Bubbles, db.ReadOptions{AfterRowID: after, BeforeRowID: a.BeforeRowID, Limit: a.Limit})
		return dshPage{Page: page, Title: p.Title, Offline: true}, nil
	}
	raw, err := n.dshCall(ctx, "read", map[string]any{"id": a.ID, "after_seq": after, "before_rowid": a.BeforeRowID, "limit": a.Limit})
	if err != nil {
		return nil, n.dshErr("dsh read", a.ID, err)
	}
	var page dshPage
	if json.Unmarshal(raw, &page) != nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "DSH returned an unreadable conversation")
	}
	if page.Bubbles == nil {
		page.Bubbles = []db.Bubble{}
	}
	for i := range page.Asks {
		page.Asks[i] = boundDSHAsk(safeDSHAsk(a.ID, page.Asks[i]))
		page.Asks[i].Questions = nil
	}
	n.dsh.mu.Lock()
	n.dsh.gen[a.ID] = page.Generating
	m := map[string]dsh.Ask{}
	for _, ask := range page.Asks {
		if ask.ToolCallID != "" {
			m[ask.ToolCallID] = ask
		}
	}
	n.dsh.asks[a.ID] = m
	n.dsh.mu.Unlock()
	n.noteHost(hostDSH)
	page.Activity = n.activityOf(hostDSH, a.ID)
	return page, nil
}

func (n *Node) dshCatalog(ctx context.Context) (*dshModelList, error) {
	n.dsh.mu.Lock()
	if n.dsh.models != nil {
		c := n.dsh.models
		n.dsh.mu.Unlock()
		return c, nil
	}
	n.dsh.mu.Unlock()
	return n.dshFetchModels(ctx, "")
}

func (n *Node) dshFetchModels(ctx context.Context, id string) (*dshModelList, error) {
	args := map[string]any{}
	if id != "" {
		args["id"] = id
	}
	raw, err := n.dshCall(ctx, "models", args)
	if err != nil {
		return nil, n.dshErr("dsh models", id, err)
	}
	var list dshModelList
	if json.Unmarshal(raw, &list) != nil || list.Models == nil {
		list.Models = []dshModel{}
	}
	clean := make([]dshModel, 0, len(list.Models))
	for _, m := range list.Models {
		if !dshModelPattern.MatchString(m.ID) {
			continue
		}
		var efforts []string
		for _, e := range m.Efforts {
			if dshEffortPattern.MatchString(e) {
				efforts = append(efforts, e)
			}
		}
		if efforts == nil {
			efforts = []string{}
		}
		m.Efforts = efforts
		if !dshEffortPattern.MatchString(m.DefaultEffort) {
			m.DefaultEffort = ""
		}
		clean = append(clean, m)
		if len(clean) == 200 {
			break
		}
	}
	list.Models = clean
	if list.Current != nil && !dshModelPattern.MatchString(list.Current.ModelID) {
		list.Current = nil
	}
	n.dsh.mu.Lock()
	n.dsh.models = &list
	n.dsh.mu.Unlock()
	return &list, nil
}

// dshCheckModel refuses a model or effort that the last models result does
// not list. An empty pair is the profile default and is not a choice.
// modelOut is the provider/model to send. An effort named alone goes with
// the model conversation id uses now (the profile default for a new one,
// id ""): that is read afresh, the kept list says what another conversation
// uses.
func (n *Node) dshCheckModel(ctx context.Context, id, model, effort string) (modelOut, effortOut string, err error) {
	if model == "" && effort == "" {
		return "", "", nil
	}
	if model != "" && !dshModelPattern.MatchString(model) {
		return "", "", protocol.NewError(protocol.CodeBadRequest, "unknown model; nothing was sent")
	}
	if effort != "" && !dshEffortPattern.MatchString(effort) {
		return "", "", protocol.NewError(protocol.CodeBadRequest, "unknown effort; nothing was sent")
	}
	var cat *dshModelList
	if model == "" {
		cat, err = n.dshFetchModels(ctx, id)
	} else {
		cat, err = n.dshCatalog(ctx)
	}
	if err != nil {
		return "", "", err
	}
	use := model
	if use == "" && cat.Current != nil {
		use = cat.Current.ModelID
	}
	var found *dshModel
	for i := range cat.Models {
		if cat.Models[i].ID == use {
			found = &cat.Models[i]
			break
		}
	}
	if found == nil {
		return "", "", protocol.NewError(protocol.CodeBadRequest, "unknown model; nothing was sent")
	}
	if effort != "" {
		ok := false
		for _, e := range found.Efforts {
			if e == effort {
				ok = true
				break
			}
		}
		if !ok {
			return "", "", protocol.NewError(protocol.CodeBadRequest, "unknown effort; nothing was sent")
		}
	}
	if model == "" {
		return use, effort, nil
	}
	return model, effort, nil
}

func (h *dshHost) busy(id string) (generating, asking bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.gen[id], len(h.asks[id]) > 0
}

func (h *dshHost) claim(id string) bool {
	h.mu.Lock()
	if h.sending[id] {
		h.mu.Unlock()
		return false
	}
	h.sending[id] = true
	begin := h.beginBusy
	h.mu.Unlock()
	if begin != nil {
		begin()
	}
	return true
}

func (h *dshHost) release(id string) {
	h.mu.Lock()
	held := h.sending[id]
	delete(h.sending, id)
	end := h.endBusy
	h.mu.Unlock()
	if held && end != nil {
		end()
	}
}

// turnsOf is how many turn starts and ends the bridges have reported for
// conversation id; a send reads it before it goes out (markSent).
func (h *dshHost) turnsOf(id string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.turns[id]
}

// markSent records that the bridge took a send to conversation id, or a new
// conversation's first message: it generates until the bridge says the turn
// ended. When the bridge has reported a turn of id starting or ending since
// the send went out (turns is what turnsOf gave before it; 0 for a new
// conversation), that report stands: a turn can start and end before the
// node handles the reply. It returns whether id generates now.
func (h *dshHost) markSent(id string, turns int) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.turns[id] == turns {
		h.gen[id] = true
	}
	return h.gen[id]
}

// dshSend sends a message to a conversation through the bridge. While it is
// generating or waiting on a question, a delivery to it is in flight, or
// others already wait, the message joins its queue (hostqueue.go); a
// client's send lets a held queue go on.
func (n *Node) dshSend(ctx context.Context, c Caller, args json.RawMessage) (any, error) {
	if err := n.dshStartable(); err != nil {
		return nil, err
	}
	var a struct {
		ID          string   `json:"id"`
		Text        string   `json:"text"`
		Model       string   `json:"model"`
		Effort      string   `json:"effort"`
		Attachments []string `json:"attachments,omitempty"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if !dshIDPattern.MatchString(a.ID) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "invalid DSH conversation id")
	}
	if !promptText(a.Text) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "text must be non-empty, at most 64 KiB")
	}
	if err := n.dshStart(ctx); err != nil {
		return nil, err
	}
	files, err := n.sendPictures(c, hostDSH, a.Attachments)
	if err != nil {
		return nil, err
	}
	if len(files) > 0 && !n.dshTakesPictures() {
		return nil, attachRefused("DSH")
	}
	if err := pictureTotal(files, inlinePictureLimit); err != nil {
		return nil, err
	}
	model, effort, err := n.dshCheckModel(ctx, a.ID, strings.TrimSpace(a.Model), strings.TrimSpace(a.Effort))
	if err != nil {
		return nil, err
	}
	n.clientSend(a.ID)
	done, _, err := n.lineUp(ctx, a.ID)
	if err != nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "send: an earlier send to this conversation has not settled")
	}
	defer done()
	queued := func(kick bool) (any, error) {
		return n.hostEnqueue(hostDSH, a.ID, a.Text, strings.TrimSpace(a.Model), strings.TrimSpace(a.Effort), sendSource(c), c.Share, nil, pictureIDs(files), kick)
	}
	gen, asking := n.dsh.busy(a.ID)
	if busy := gen || asking || n.dsh.claimed(a.ID); busy || n.Queue.Len(a.ID) > 0 {
		return queued(!busy)
	}
	if !n.dsh.claim(a.ID) {
		return queued(false)
	}
	defer n.dsh.release(a.ID)
	req := map[string]any{"id": a.ID, "text": a.Text}
	if model != "" {
		req["model"] = model
	}
	if effort != "" {
		req["effort"] = effort
	}
	if len(files) > 0 {
		pics, err := dshPictures(files)
		if errors.Is(err, errAttachmentGone) {
			return nil, protocol.NewError(protocol.CodeBadRequest, "an attached picture is gone; attach it again")
		}
		if err != nil {
			return nil, err
		}
		req["images"] = pics
	}
	turns := n.dsh.turnsOf(a.ID)
	if _, err := n.dshCall(ctx, "send", req); err != nil {
		if eb := (*errBridge)(nil); errors.As(err, &eb) && eb.reason == "busy" {
			return queued(false) // the bridge saw the turn the node had not heard of yet
		}
		return nil, n.dshErr("dsh send", a.ID, err)
	}
	gen = n.dsh.markSent(a.ID, turns)
	n.log.Info("dsh message sent", "conversation", a.ID, "text_bytes", len(a.Text), "pictures", len(files))
	n.emitDSH([]dshNote{{conv: a.ID, data: map[string]any{"type": "dsh", "generating": gen, "action": "sent"}}})
	return map[string]any{"sent": true}, nil
}

func (n *Node) dshNew(ctx context.Context, c Caller, args json.RawMessage) (any, error) {
	if err := n.dshStartable(); err != nil {
		return nil, err
	}
	var a struct {
		Workspace   string   `json:"workspace"`
		Cwd         string   `json:"cwd"`
		Prompt      string   `json:"prompt"`
		Text        string   `json:"text"`
		Model       string   `json:"model"`
		Effort      string   `json:"effort"`
		Attachments []string `json:"attachments,omitempty"`
		From        string   `json:"from,omitempty"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	from, err := n.parseOrigin(c, a.From)
	if err != nil {
		return nil, err
	}
	cwd := a.Workspace
	if cwd == "" {
		cwd = a.Cwd
	}
	text := a.Prompt
	if text == "" {
		text = a.Text
	}
	if !localAbs(cwd) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "workspace must be an absolute local path")
	}
	if !promptText(text) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "text must be non-empty, at most 64 KiB")
	}
	if err := n.dshStart(ctx); err != nil {
		return nil, err
	}
	files, err := n.sendPictures(c, hostDSH, a.Attachments)
	if err != nil {
		return nil, err
	}
	if len(files) > 0 && !n.dshTakesPictures() {
		return nil, attachRefused("DSH")
	}
	model, effort, err := n.dshCheckModel(ctx, "", strings.TrimSpace(a.Model), strings.TrimSpace(a.Effort))
	if err != nil {
		return nil, err
	}
	req := map[string]any{"cwd": cwd, "text": text}
	if model != "" {
		req["model"] = model
	}
	if effort != "" {
		req["effort"] = effort
	}
	if len(files) > 0 {
		pics, err := dshPictures(files)
		if errors.Is(err, errAttachmentGone) {
			return nil, protocol.NewError(protocol.CodeBadRequest, "an attached picture is gone; attach it again")
		}
		if err != nil {
			return nil, err
		}
		req["images"] = pics
	}
	bridge := n.dshBridge()
	if bridge == nil {
		return nil, n.dshDownError()
	}
	if len(files) > 0 && !bridge.hello.Images {
		return nil, attachRefused("DSH")
	}
	if mode := n.executionMode(hostDSH); mode != "native" {
		if !bridge.hello.Execution {
			return nil, protocol.NewError(protocol.CodeUnsupported, "DSH needs a bridge with permission presets; nothing was sent")
		}
		req["execution"] = mode
	}
	made := n.pendOrigin(hostDSH, from)
	defer made.end()
	n.beginBusy()
	raw, err := bridge.call(ctx, "new", req)
	n.endBusy()
	if err != nil {
		return nil, n.dshErr("dsh new", "", err)
	}
	var res struct {
		Conversation string `json:"conversation"`
	}
	if json.Unmarshal(raw, &res) != nil || !dshIDPattern.MatchString(res.Conversation) {
		return nil, protocol.NewError(protocol.CodeUnavailable, "DSH did not return a conversation id")
	}
	// DSH creates the conversation and sends its first message in one call:
	// cards that came meanwhile waited on pendOrigin for this
	made.keep(res.Conversation, cwd)
	gen := n.dsh.markSent(res.Conversation, 0)
	n.log.Info("dsh conversation started", "conversation", res.Conversation, "text_bytes", len(text))
	n.emitDSH([]dshNote{
		{conv: res.Conversation, changed: true, data: map[string]any{"type": "dsh", "generating": gen, "action": "sent"}},
	})
	return map[string]any{"conversation": res.Conversation}, nil
}

func (n *Node) dshInterrupt(ctx context.Context, _ Caller, args json.RawMessage) (any, error) {
	if err := n.dshReady(); err != nil {
		return nil, err
	}
	var a struct {
		ID string `json:"id"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if !dshIDPattern.MatchString(a.ID) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "invalid DSH conversation id")
	}
	if _, err := n.dshCall(ctx, "interrupt", map[string]any{"id": a.ID}); err != nil {
		return nil, n.dshErr("dsh interrupt", a.ID, err)
	}
	gen, asking := n.dsh.busy(a.ID)
	n.hostInterrupted(a.ID, gen || asking)
	n.log.Info("dsh interrupt", "conversation", a.ID)
	return map[string]any{"stopped": true}, nil
}

func (n *Node) dshRespond(ctx context.Context, _ Caller, args json.RawMessage) (any, error) {
	if err := n.dshReady(); err != nil {
		return nil, err
	}
	var a struct {
		ID       string          `json:"id"`
		ToolCall string          `json:"tool_call_id"`
		Answer   string          `json:"answer"`
		Text     string          `json:"text"`
		OptionID string          `json:"option_id"`
		Dismiss  bool            `json:"dismiss"`
		Answers  json.RawMessage `json:"answers"`
		Agent    string          `json:"agent,omitempty"`
		Token    string          `json:"token,omitempty"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if !dshIDPattern.MatchString(a.ID) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "invalid DSH conversation id")
	}
	if a.ToolCall == "" || len(a.ToolCall) > 128 {
		return nil, protocol.NewError(protocol.CodeBadRequest, "tool_call_id required")
	}
	hostID := a.ToolCall
	n.dsh.mu.Lock()
	k, open := n.dsh.asks[a.ID][a.ToolCall]
	if open && k.Orig != "" {
		hostID = k.Orig
	}
	n.dsh.mu.Unlock()
	if !open && (a.Agent != "" || a.Token != "") {
		// an agent's answer goes no further than the card it read
		_, ok, settled := n.settleOrigin(ctx, hostDSH, a.ID, originPendWait)
		if ok {
			return resolvedReply(), nil
		}
		if !settled {
			return nil, errOriginUnsettled
		}
	}
	if err := n.checkAgentAnswer(ctx, hostDSH, a.ID, a.ToolCall, askInfo{host: hostDSH}, "", a.Agent, a.Token, true); err != nil {
		return nil, err
	}
	if a.Dismiss {
		return nil, protocol.NewError(protocol.CodeBadRequest, "DSH questions are answered, not dismissed; nothing was sent")
	}
	req := map[string]any{"id": a.ID, "tool_call_id": hostID}
	if len(a.Answers) > 0 && string(a.Answers) != "null" {
		req["answers"] = json.RawMessage(a.Answers)
	} else {
		text := a.Answer
		if text == "" {
			text = a.Text
		}
		if text == "" {
			text = a.OptionID
		}
		if strings.TrimSpace(text) == "" || len(text) > 64<<10 {
			return nil, protocol.NewError(protocol.CodeBadRequest, "answer must be non-empty text; nothing was sent")
		}
		req["text"] = text
	}
	raw, err := n.dshCall(ctx, "answer", req)
	if err != nil {
		return nil, n.dshErr("dsh answer", a.ID, err)
	}
	var res struct {
		Resolved bool `json:"resolved"`
		Answered bool `json:"answered"`
	}
	_ = json.Unmarshal(raw, &res)
	if res.Resolved {
		n.dsh.mu.Lock()
		if m := n.dsh.asks[a.ID]; m != nil {
			delete(m, a.ToolCall)
		}
		n.dsh.mu.Unlock()
		n.emitDSH([]dshNote{{conv: a.ID, data: map[string]any{"type": "dsh", "ask_cleared": a.ToolCall}}})
	}
	n.log.Info("dsh answer", "conversation", a.ID, "resolved", res.Resolved)
	return map[string]any{"resolved": res.Resolved, "answered": res.Answered}, nil
}

func (n *Node) dshModels(ctx context.Context, _ Caller, args json.RawMessage) (any, error) {
	if err := n.dshReady(); err != nil {
		return nil, err
	}
	var a struct {
		ID string `json:"id"`
	}
	if len(args) > 0 && string(args) != "null" {
		if err := decodeArgs(args, &a); err != nil {
			return nil, err
		}
	}
	if a.ID != "" && !dshIDPattern.MatchString(a.ID) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "invalid DSH conversation id")
	}
	list, err := n.dshFetchModels(ctx, a.ID)
	if err != nil {
		return nil, err
	}
	return list, nil
}
