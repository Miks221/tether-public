package node

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/cursor/adapters"
	"github.com/Miks221/tether-public/internal/cursor/adapters/moltenlogin"
)

// moltenFrameMax is the largest /molten-login frame. A larger read drops
// the connection. A larger session.deliver is refused and does not.
const moltenFrameMax = 64 << 10

const (
	// moltenBeginLimit is one begin write plus its reply. login.cjs gives
	// signIn 5s to open a link, then sends refused: no-link. Fifteen seconds
	// is that wait plus margin, the same budget as a bridge call. Past it the
	// engine is not running the protocol.
	moltenBeginLimit = 15 * time.Second
	// moltenPollLimit is one state or cancel write plus its reply. The watch
	// context lasts for the whole login; a silent poll must not wait that out.
	moltenPollLimit = 5 * time.Second
)

// loginFrame is one role's answer. URL is never logged.
type loginFrame struct {
	OK      bool
	URL     string
	Error   string
	Pending bool
}

// moltenBegin is the via: molten entry. The caller stops any previous watch,
// then calls this. A returned link has passed loginLinkProblem, the same
// check a bridge link passes. This is not a pool login. Tracking matches
// watchWindowLogin. Refusal errors start with "refused: ".
func (n *Node) moltenBegin(ctx context.Context) (string, error) {
	start := time.Now()
	rep, err := n.moltenRound(ctx, "engine", "begin", nil)
	ms := time.Since(start).Milliseconds()
	if err != nil {
		n.log.Warn("molten login", "role", "engine", "op", "begin", "result", "closed", "ms", ms)
		return "", errors.New("refused: closed")
	}
	if !rep.OK {
		msg := moltenSafeError(rep.Error, "refused: begin")
		n.log.Warn("molten login", "role", "engine", "op", "begin", "result", msg, "ms", ms)
		return "", errors.New(msg)
	}
	reason := loginLinkProblem(n.loginLinkShape(), rep.URL)
	if reason != "" {
		n.log.Warn("molten login", "role", "engine", "op", "begin", "result", reason, "ms", ms)
		return "", errors.New("refused: " + reason)
	}
	n.log.Info("molten login", "role", "engine", "op", "begin", "result", "ok", "ms", ms)
	return rep.URL, nil
}

func (n *Node) moltenState(ctx context.Context) (bool, error) {
	rep, err := n.moltenCall(ctx, "engine", "state", nil)
	if err != nil {
		return false, err
	}
	// login.cjs sends pending and no error. An error here is a bad poll, not
	// the text to keep: the watch waits and tries again.
	if rep.Error != "" {
		return false, errors.New("refused: state")
	}
	return rep.Pending, nil
}

func (n *Node) moltenCancel(ctx context.Context) error {
	_, err := n.moltenCall(ctx, "engine", "cancel", nil)
	return err
}

func (n *Node) moltenCall(ctx context.Context, role, op string, payload []byte) (loginFrame, error) {
	start := time.Now()
	if !moltenlogin.Allows(role, op) {
		if n.molten != nil {
			n.molten.drop(role)
		}
		n.log.Warn("molten login refused", "role", role, "op", op, "result", "role")
		return loginFrame{}, errors.New("refused: role")
	}
	if len(payload) > moltenFrameMax {
		n.log.Warn("molten login", "role", role, "op", op, "result", "frame", "ms", time.Since(start).Milliseconds())
		return loginFrame{}, errors.New("refused: frame")
	}
	rep, err := n.moltenRound(ctx, role, op, payload)
	ms := time.Since(start).Milliseconds()
	if err != nil {
		n.log.Warn("molten login", "role", role, "op", op, "result", "closed", "ms", ms)
		return loginFrame{}, err
	}
	result := "ok"
	// state replies omit ok; the engine only sends pending. A missing ok is
	// not a failed poll. Other refusals keep only the words login.cjs sends.
	if op != "state" && !rep.OK {
		result = moltenSafeError(rep.Error, "error")
		rep.Error = result
	}
	n.log.Info("molten login", "role", role, "op", op, "result", result, "ms", ms)
	return rep, nil
}

// moltenSafeError keeps a refusal login.cjs actually sends. Any other text,
// including one that carries a link, becomes fallback.
func moltenSafeError(msg, fallback string) string {
	switch msg {
	case "refused: xai", "refused: no-session", "refused: no-link",
		"refused: sign-in", "refused: replaced", "refused: no-engine":
		return msg
	default:
		return fallback
	}
}

func (n *Node) moltenRound(ctx context.Context, role, op string, payload []byte) (loginFrame, error) {
	if n.molten == nil {
		return loginFrame{}, errors.New("refused: closed")
	}
	return n.molten.roundTrip(ctx, role, op, payload)
}

func (n *Node) moltenRoles() map[string]bool {
	if n == nil || n.molten == nil {
		return map[string]bool{"engine": false, "host": false, "workbench": false}
	}
	return n.molten.roles()
}

func (n *Node) dropMolten() {
	if n != nil && n.molten != nil {
		n.molten.dropAll()
	}
}

func (n *Node) moltenURL() string {
	addr := n.cfg.Listen.Local
	if n.localLn != nil {
		addr = n.localLn.Addr().String()
	}
	return "ws://" + addr + "/molten-login"
}

func (n *Node) stageLogin(in adapters.Installer, version string, opt *adapters.RebuildOptions, explicit bool) (moltenlogin.Plan, error) {
	var listed []adapters.Feature
	if p, ok := in.(featurePreview); ok && in != nil {
		listed, _ = p.PreviewFeatures(version, n.featureOS(), opt.Features)
	}
	plan, err := moltenlogin.Prepare(n.cfg.MoltenLoginKeyPath(), explicit, moltenlogin.Applies(listed), n.plannedFeatureNames())
	if err != nil {
		return plan, err
	}
	moltenlogin.Stamp(opt.Features, n.moltenURL(), plan.Key)
	if len(plan.Key) == 32 {
		opt.MoltenURL = n.moltenURL()
		opt.MoltenKey = append([]byte(nil), plan.Key...)
	}
	return plan, nil
}

func (n *Node) serveMoltenLogin(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Origin") != "" {
		n.log.Warn("molten login refused", "result", "origin")
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if n.molten == nil {
		http.Error(w, "molten login not configured", http.StatusServiceUnavailable)
		return
	}
	gen := n.molten.generation()
	key, err := config.ReadKeyFile(n.cfg.MoltenLoginKeyPath())
	if err != nil {
		http.Error(w, "molten login not configured", http.StatusServiceUnavailable)
		return
	}
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}
	role, ok := n.moltenHandshake(r.Context(), ws, key)
	if !ok {
		_ = ws.Close(websocket.StatusPolicyViolation, "")
		return
	}
	key2, err := config.ReadKeyFile(n.cfg.MoltenLoginKeyPath())
	if err != nil || !hmac.Equal(key, key2) {
		_ = ws.Close(websocket.StatusPolicyViolation, "")
		return
	}
	c := &moltenConn{h: n.molten, role: role, ws: ws, done: make(chan struct{}), wait: map[int]chan loginFrame{}}
	if !n.molten.admit(c, gen) {
		_ = ws.Close(websocket.StatusPolicyViolation, "")
		return
	}
	go n.moltenRead(c)
}

func (n *Node) moltenHandshake(ctx context.Context, ws *websocket.Conn, key []byte) (string, bool) {
	ctx, cancel := context.WithTimeout(ctx, bridgeAuthTimeout)
	defer cancel()
	ws.SetReadLimit(moltenFrameMax)
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		n.log.Warn("molten login refused", "result", "handshake")
		return "", false
	}
	challenge := hex.EncodeToString(raw)
	if err := wsjson.Write(ctx, ws, map[string]string{"challenge": challenge}); err != nil {
		n.log.Warn("molten login refused", "result", "handshake")
		return "", false
	}
	var resp struct {
		HMAC     string `json:"hmac"`
		Nonce    string `json:"nonce"`
		Protocol int    `json:"protocol"`
		Role     string `json:"role"`
		Op       string `json:"op"`
	}
	if err := wsjson.Read(ctx, ws, &resp); err != nil || resp.Op != "" {
		n.log.Warn("molten login refused", "result", "handshake")
		return "", false
	}
	got, err := hex.DecodeString(resp.HMAC)
	if err != nil || !hmac.Equal(got, moltenlogin.ClientSum(key, resp.Protocol, resp.Role, challenge)) {
		n.log.Warn("molten login refused", "result", "handshake")
		return "", false
	}
	if resp.Protocol != adapters.MoltenLoginProtocol || !moltenlogin.KnownRole(resp.Role) || !hex64.MatchString(resp.Nonce) {
		n.log.Warn("molten login refused", "result", "handshake")
		return "", false
	}
	proof := hex.EncodeToString(moltenlogin.NodeSum(key, resp.Protocol, resp.Role, challenge, resp.Nonce))
	if err := wsjson.Write(ctx, ws, map[string]any{"ok": true, "proof": proof}); err != nil {
		n.log.Warn("molten login refused", "result", "handshake")
		return "", false
	}
	var ack struct {
		OK bool   `json:"ok"`
		Op string `json:"op"`
	}
	if err := wsjson.Read(ctx, ws, &ack); err != nil || !ack.OK || ack.Op != "" {
		n.log.Warn("molten login refused", "result", "handshake")
		return "", false
	}
	return resp.Role, true
}

func (n *Node) moltenRead(c *moltenConn) {
	defer c.close()
	for {
		var msg struct {
			ID      int    `json:"id"`
			Op      string `json:"op"`
			OK      bool   `json:"ok"`
			URL     string `json:"url"`
			Error   string `json:"error"`
			Pending *bool  `json:"pending"`
		}
		if err := wsjson.Read(n.ctx, c.ws, &msg); err != nil {
			return
		}
		if msg.Op != "" && !moltenlogin.Allows(c.role, msg.Op) {
			n.log.Warn("molten login refused", "role", c.role, "op", msg.Op, "result", "role")
			return
		}
		rep := loginFrame{OK: msg.OK, URL: msg.URL, Error: msg.Error}
		if msg.Pending != nil {
			rep.Pending = *msg.Pending
		}
		c.mu.Lock()
		ch := c.wait[msg.ID]
		c.mu.Unlock()
		if ch != nil {
			select {
			case ch <- rep:
			default:
			}
		}
	}
}

type moltenHub struct {
	n   *Node
	mu  sync.Mutex
	by  map[string]*moltenConn
	gen int
}

type moltenConn struct {
	h    *moltenHub
	role string
	ws   *websocket.Conn
	done chan struct{}
	once sync.Once
	mu   sync.Mutex
	seq  int
	wait map[int]chan loginFrame
}

func newMoltenHub(n *Node) *moltenHub {
	return &moltenHub{n: n, by: map[string]*moltenConn{}}
}

func (h *moltenHub) generation() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.gen
}

func (h *moltenHub) roles() map[string]bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return map[string]bool{
		"engine":    h.by["engine"] != nil,
		"host":      h.by["host"] != nil,
		"workbench": h.by["workbench"] != nil,
	}
}

func (h *moltenHub) admit(c *moltenConn, gen int) bool {
	h.mu.Lock()
	if h.gen != gen {
		h.mu.Unlock()
		return false
	}
	old := h.by[c.role]
	h.by[c.role] = c
	h.mu.Unlock()
	if old != nil && old != c {
		old.close()
	}
	return true
}

// drop closes the connection registered for role at this moment. A round
// trip that already holds its moltenConn closes that value instead. Looking
// the role up again would close a replacement admitted while the round trip
// was still waiting.
func (h *moltenHub) drop(role string) {
	h.mu.Lock()
	c := h.by[role]
	h.mu.Unlock()
	if c != nil {
		c.close()
	}
}

func (h *moltenHub) dropAll() {
	h.mu.Lock()
	h.gen++
	all := make([]*moltenConn, 0, len(h.by))
	for _, c := range h.by {
		all = append(all, c)
	}
	h.by = map[string]*moltenConn{}
	h.mu.Unlock()
	for _, c := range all {
		c.close()
	}
}

func (h *moltenHub) roundTrip(ctx context.Context, role, op string, payload []byte) (loginFrame, error) {
	h.mu.Lock()
	c := h.by[role]
	h.mu.Unlock()
	if c == nil {
		return loginFrame{}, errors.New("refused: closed")
	}
	return c.roundTrip(ctx, op, payload)
}

// moltenRoundLimit is how long one op may spend writing and waiting. A
// shorter parent deadline wins. Tests set moltenBeginWait and moltenPollWait.
func (n *Node) moltenRoundLimit(op string) time.Duration {
	if op == "begin" {
		if n != nil && n.moltenBeginWait > 0 {
			return n.moltenBeginWait
		}
		return moltenBeginLimit
	}
	if n != nil && n.moltenPollWait > 0 {
		return n.moltenPollWait
	}
	return moltenPollLimit
}

func (c *moltenConn) roundLimit(op string) time.Duration {
	if c.h != nil {
		return c.h.n.moltenRoundLimit(op)
	}
	if op == "begin" {
		return moltenBeginLimit
	}
	return moltenPollLimit
}

func (c *moltenConn) roundTrip(ctx context.Context, op string, payload []byte) (loginFrame, error) {
	parent := ctx
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, c.roundLimit(op))
	defer cancel()
	c.mu.Lock()
	c.seq++
	id := c.seq
	ch := make(chan loginFrame, 1)
	if c.wait == nil {
		c.wait = map[int]chan loginFrame{}
	}
	c.wait[id] = ch
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.wait, id)
		c.mu.Unlock()
	}()
	msg := map[string]any{"id": id, "op": op}
	if len(payload) > 0 {
		msg["payload"] = json.RawMessage(payload)
	}
	if err := wsjson.Write(ctx, c.ws, msg); err != nil {
		return c.roundFailed(parent, op, err)
	}
	select {
	case rep := <-ch:
		return rep, nil
	case <-c.done:
		return loginFrame{}, errors.New("refused: closed")
	case <-ctx.Done():
		return c.roundFailed(parent, op, ctx.Err())
	}
}

// roundFailed maps our own deadline to refused: closed. The parent's cancel
// or deadline is returned as-is. A silent begin closes the connection that
// sent it. login.cjs always answers within 5s, so that socket is not a live
// engine, and leaving it ready would hold moltenLoginMu on every later
// login. Closing by role would take whatever is in the hub now, including
// an engine admitted after this begin started. close unlinks the role only
// when the hub still points at this connection. A silent state or cancel is
// not closed; the watch keeps polling until the login expires.
func (c *moltenConn) roundFailed(parent context.Context, op string, err error) (loginFrame, error) {
	if parent.Err() != nil {
		return loginFrame{}, parent.Err()
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		return loginFrame{}, err
	}
	if op == "begin" {
		if c.h != nil && c.h.n != nil && c.h.n.moltenBeginTimeoutHook != nil {
			hook := c.h.n.moltenBeginTimeoutHook
			c.h.n.moltenBeginTimeoutHook = nil
			hook()
		}
		c.close()
	}
	return loginFrame{}, errors.New("refused: closed")
}

func (c *moltenConn) close() {
	c.once.Do(func() {
		close(c.done)
		// Unlink before the socket close. Close waits out a handshake, and a
		// peer that just wrote a frame over the limit is not reading, so the
		// role would stay occupied until that wait ended.
		if c.h != nil {
			c.h.mu.Lock()
			if c.h.by[c.role] == c {
				delete(c.h.by, c.role)
			}
			c.h.mu.Unlock()
		}
		_ = c.ws.CloseNow()
	})
}
