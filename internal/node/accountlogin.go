package node

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Miks221/tether-public/internal/accounts"
	"github.com/Miks221/tether-public/internal/acctlock"
	"github.com/Miks221/tether-public/internal/acctpool"
	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/cursor/adapters"
	"github.com/Miks221/tether-public/internal/cursor/molten"
	"github.com/Miks221/tether-public/internal/cursoracct"
	"github.com/Miks221/tether-public/internal/protocol"
	"github.com/Miks221/tether-public/internal/webpush"
)

const (
	loginLimit   = 10 * time.Minute // how long Cursor's page waits for the approval
	loginKeep    = 10 * time.Minute // a settled login's answer stays readable this long
	loginWaiting = 4                // logins waiting for approval at once
	loginMaxWait = 55 * time.Second

	windowLoginLimit = 15 * time.Minute // Cursor's own pending sign-in lives this long
	windowLoginGrace = 10 * time.Second // after Cursor drops it, how long the new tokens may take to land

	loginNeedOther   = "Cursor 缓存邮箱要变成另一个账号，这次登录才算完成"
	loginNoNewEmail  = "没等到新账号邮箱"
	loginNodeStopped = "the node stopped before the login was approved"
	loginReplaced    = "a newer login link replaced this one"
)

// webLogin is one Cursor web login started for a caller: the URL went back
// to it, the PKCE verifier stays here (via "tether"), or a Cursor window
// made the link and signs itself in (via "cursor"). switch is self, restart
// or cold. This action never hot-switches and never starts session.deliver.
type webLogin struct {
	id           string
	owner        string // the remote device that started it; "" for this computer
	via          string // tether | cursor | molten
	sw           string // self | restart | cold
	expect       string
	askedRestart bool
	askedTargets []string
	expires      time.Time
	done         chan struct{}
	stop         context.CancelFunc
	left         chan struct{} // molten watch closes this on the way out; nil otherwise

	// set once, under logins.mu, in the same critical section that closes done
	state  string // pending | done | failed | expired
	reason string // busy | mismatch | ""
	result *accounts.Switched
	errMsg string
	ended  time.Time
}

// errLoginBusy: a restart would cut a conversation that is generating, or
// other tether work. The new session is in the pool; the desktop is not restarted.
var errLoginBusy = errors.New("login busy")

type webLogins struct {
	mu sync.Mutex
	m  map[string]*webLogin
}

func (l *webLogins) prune(now time.Time) {
	for id, w := range l.m {
		select {
		case <-w.done:
			if now.Sub(w.ended) > loginKeep {
				delete(l.m, id)
			}
		default:
		}
	}
}

func (l *webLogins) waiting() int {
	k := 0
	for _, w := range l.m {
		select {
		case <-w.done:
		default:
			k++
		}
	}
	return k
}

func loginOwner(c Caller) string {
	if c.Remote {
		return c.Device
	}
	return ""
}

// accountLogin starts a Cursor web login ({app?, targets?, restart?, note?, expect?})
// or reads one ({login_id, wait_ms?}). Once the browser approves, the new
// session goes into the pool and this computer switches to it, without
// signing the current account out. The URL carries no secret; tokens never
// reach the caller or the log. The route is chosen before approval and is
// never a hot deeplink, even when token-deliver's role is online.
func (n *Node) accountLogin(ctx context.Context, c Caller, args json.RawMessage) (any, error) {
	var a struct {
		App     string   `json:"app,omitempty"`
		Targets []string `json:"targets,omitempty"`
		Restart bool     `json:"restart,omitempty"`
		Note    string   `json:"note,omitempty"`
		Expect  string   `json:"expect,omitempty"`
		LoginID string   `json:"login_id,omitempty"`
		WaitMS  int64    `json:"wait_ms,omitempty"`
	}
	dec := json.NewDecoder(bytes.NewReader(args))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&a); err != nil {
		return nil, protocol.NewError(protocol.CodeBadRequest, "account.login takes {app?, targets?, restart?, note?, expect?} or {login_id, wait_ms?}")
	}
	if a.LoginID != "" {
		if a.App != "" || len(a.Targets) > 0 || a.Restart || a.Note != "" || a.Expect != "" {
			return nil, protocol.NewError(protocol.CodeBadRequest, "login_id reads a login; it does not start one")
		}
		return n.readLogin(ctx, c, a.LoginID, time.Duration(a.WaitMS)*time.Millisecond)
	}
	if a.WaitMS != 0 {
		return nil, protocol.NewError(protocol.CodeBadRequest, "wait_ms needs login_id")
	}
	if a.App != "" && a.App != acctpool.AppCursor {
		return nil, protocol.NewError(protocol.CodeUnsupported, "only cursor signs in through a login link")
	}
	o := accounts.LoginOptions{Targets: a.Targets, Restart: a.Restart, Note: a.Note, Expect: a.Expect}
	if accounts.CheckCursorTargets(o.Targets) != nil {
		return nil, protocol.NewError(protocol.CodeBadRequest, "targets are desktop and cli")
	}
	if len(o.Note) > 200 || strings.ContainsAny(o.Note, "\r\n") {
		return nil, protocol.NewError(protocol.CodeBadRequest, "note is at most 200 characters")
	}
	if !validLoginExpect(o.Expect) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "expect is an email of at most 254 characters")
	}
	if err := n.cursorHeldError(); err != nil {
		return nil, err
	}
	if err := n.loginRoom(); err != nil {
		return nil, err
	}
	// The route and the begin that stops the previous watch share this lock,
	// so a cursor or molten choice is still the one that starts. A tether
	// choice releases the lock and continues below. The bridge round trip
	// uses ctx; watches do not take this lock.
	n.moltenLoginMu.Lock()
	via, sw, link, conn, err := n.loginRoute(ctx, o)
	if err != nil {
		n.moltenLoginMu.Unlock()
		return nil, err
	}
	if via == "cursor" || via == "molten" {
		if n.loginWindowHook != nil {
			hook := n.loginWindowHook
			n.loginWindowHook = nil
			hook()
		}
		var out any
		if via == "molten" {
			out, err = n.beginMoltenLogin(ctx, c, o, sw)
		} else {
			out, err = n.beginCursorLogin(ctx, c, o, sw, link, conn)
		}
		n.moltenLoginMu.Unlock()
		return out, err
	}
	n.moltenLoginMu.Unlock()
	if _, err := acctpool.LoadKey(accounts.PoolStore(n.cfg).KeyPath); err != nil {
		return nil, accountError(err)
	}
	s := n.loginService()
	p, err := s.Web.Begin()
	if err != nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "the login link was not made")
	}
	w, err := n.addLogin(c, "tether", sw, o.Expect, loginLimit, nil)
	if err != nil {
		return nil, err
	}
	noteLoginAsk(w, o)
	n.bg.Add(1)
	go n.runLogin(w, s, p, o)
	n.log.Info("account login started", "login", w.id, "via", w.via, "switch", w.sw)
	return loginStarted(w, p.URL), nil
}

func validLoginExpect(s string) bool {
	if s == "" {
		return true
	}
	if len(s) > 254 || strings.ContainsAny(s, " \t\r\n") {
		return false
	}
	at := strings.IndexByte(s, '@')
	return at > 0 && at < len(s)-1 && strings.Count(s, "@") == 1
}

func loginTouchesDesktop(targets []string) bool {
	if len(targets) == 0 {
		return true
	}
	return slices.Contains(targets, accounts.TargetDesktop)
}

// loginSkipsWindow is the tether-only route: an explicit restart, a CLI
// target, or a login that does not touch the desktop.
func loginSkipsWindow(o accounts.LoginOptions) bool {
	if o.Restart || slices.Contains(o.Targets, accounts.TargetCLI) {
		return true
	}
	return !loginTouchesDesktop(o.Targets)
}

func loginStarted(w *webLogin, link string) map[string]any {
	return map[string]any{
		"login_id": w.id, "url": link, "expires": w.expires.UnixMilli(),
		"state": "pending", "via": w.via, "switch": w.sw,
	}
}

// loginRoute picks how this login will change the desktop, before anyone
// approves it. The caller holds moltenLoginMu. A window that can hand out
// an allowed link signs itself in.
// Otherwise a Molten desktop whose engine role has finished the handshake
// signs itself in. The surface is recognized now, the same way a send, an
// answer and a stop are. The cached surface is not enough: a recognition
// that is not molten, including one that did not run, does not ask the
// engine to begin. Otherwise a running desktop is restarted and a stopped
// one is written cold. Hot deeplinks and session.deliver are not options.
func (n *Node) loginRoute(ctx context.Context, o accounts.LoginOptions) (via, sw, link string, conn *bridgeConn, err error) {
	if !loginSkipsWindow(o) {
		link, conn, err = n.cursorLoginLink(ctx)
		if err != nil {
			return "", "", "", nil, err
		}
		if link != "" {
			return "cursor", "self", link, conn, nil
		}
		if n.recognizeMolten().Surface() == molten.SurfaceMolten && n.moltenLoginReady() {
			return "molten", "self", "", nil, nil
		}
	}
	running, err := n.desktopProcessRunning()
	if err != nil {
		return "", "", "", nil, protocol.NewError(protocol.CodeUnavailable, "Cursor's process could not be checked")
	}
	sw = "cold"
	if loginTouchesDesktop(o.Targets) && running {
		sw = "restart"
	}
	return "tether", sw, "", nil, nil
}

// moltenLoginReady is the engine role after its handshake. The hub records
// that role only once the connection is admitted, and drops it when the
// connection closes. Without it, a Molten desktop falls through to tether.
func (n *Node) moltenLoginReady() bool {
	return n.moltenRoles()["engine"]
}

// beginCursorLogin watches a link a Cursor window already handed out. The
// caller holds moltenLoginMu. The window must still be connected: if it
// left after the route was chosen, the previous watch stays. Otherwise that
// watch is stopped, and its desktop is read, before this watch starts, so
// an earlier approval is not this login's success.
func (n *Node) beginCursorLogin(ctx context.Context, c Caller, o accounts.LoginOptions, sw, link string, conn *bridgeConn) (any, error) {
	if conn == nil || n.br == nil || !slices.Contains(n.br.list(), conn) {
		return nil, protocol.NewError(protocol.CodeUnavailable, "the Cursor window that made the link closed; make a new link")
	}
	n.stopWindowWatches()
	s := n.loginService()
	before := desktopSignin(ctx, s.Desktop)
	wctx, cancel := context.WithTimeout(n.ctx, n.windowLoginFor()+time.Minute)
	w, err := n.addLogin(c, "cursor", sw, o.Expect, n.windowLoginFor(), cancel)
	if err != nil {
		cancel()
		return nil, err
	}
	noteLoginAsk(w, o)
	n.bg.Add(1)
	go n.watchWindowLogin(wctx, w, conn, s.Desktop, before)
	n.log.Info("account login started", "login", w.id, "via", w.via, "switch", w.sw)
	return loginStarted(w, link), nil
}

// beginMoltenLogin asks the engine for a link and watches the desktop the
// way a Cursor window login does. The caller holds moltenLoginMu. The engine
// must still be up: if it left after the route was chosen, the previous
// watch stays. Otherwise that watch is stopped, and the engine is told to
// drop that pending, before begin. A failed begin drops the pending again:
// the engine may have armed it, and a cancel when it did not is harmless.
// The link moltenBegin returns has already passed the same check as a bridge
// link. This login is not added to the pool.
func (n *Node) beginMoltenLogin(ctx context.Context, c Caller, o accounts.LoginOptions, sw string) (any, error) {
	if !n.moltenLoginReady() {
		return nil, protocol.NewError(protocol.CodeUnavailable, "the login link was not made")
	}
	n.stopWindowWatches()
	link, err := n.moltenBegin(ctx)
	if err != nil {
		n.moltenStopTracking()
		return nil, moltenBeginError(err)
	}
	s := n.loginService()
	before := desktopSignin(ctx, s.Desktop)
	wctx, cancel := context.WithTimeout(n.ctx, n.windowLoginFor()+time.Minute)
	w, err := n.addLogin(c, "molten", sw, o.Expect, n.windowLoginFor(), cancel)
	if err != nil {
		cancel()
		n.moltenStopTracking()
		return nil, err
	}
	w.left = make(chan struct{})
	noteLoginAsk(w, o)
	n.bg.Add(1)
	go n.watchMoltenLogin(wctx, w, s.Desktop, before)
	n.log.Info("account login started", "login", w.id, "via", w.via, "switch", w.sw)
	return loginStarted(w, link), nil
}

func moltenBeginError(err error) error {
	if strings.HasPrefix(err.Error(), "refused: xai") {
		return protocol.NewError(protocol.CodeUnavailable, "this Cursor signs in through xAI; a Cursor login link cannot switch it")
	}
	return protocol.NewError(protocol.CodeUnavailable, "the login link was not made")
}

// stopWindowWatches ends every cursor and molten login still being watched.
// One computer observes one pending window login. The caller holds
// moltenLoginMu, and a watch goroutine must not take that lock: molten
// watches are waited out here, then the engine is told to drop its pending,
// so that cancel cannot land after the next begin.
func (n *Node) stopWindowWatches() {
	n.logins.mu.Lock()
	now := n.now()
	var stops []context.CancelFunc
	var lefts []<-chan struct{}
	for _, old := range n.logins.m {
		if old.via != "cursor" && old.via != "molten" {
			continue
		}
		if old.via == "molten" && old.left != nil {
			lefts = append(lefts, old.left)
		}
		if old.endLocked("failed", nil, loginReplaced, now) && old.stop != nil {
			stops = append(stops, old.stop)
		}
	}
	n.logins.mu.Unlock()
	for _, stop := range stops {
		stop()
	}
	for _, ch := range lefts {
		<-ch
	}
	n.moltenStopTracking()
}

func (n *Node) moltenStopTracking() {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = n.moltenCancel(ctx)
}

// watchMoltenLogin follows a sign-in the engine started. The desktop checks
// match watchWindowLogin. A dropped engine connection fails the login. The
// result is the window shape (method cursor-link) and is not a pool login.
func (n *Node) watchMoltenLogin(ctx context.Context, w *webLogin, d *cursoracct.Desktop, before signin) {
	defer n.bg.Done()
	defer close(w.left)
	defer w.stop()
	defer n.moltenWatchStopped(w)
	t := time.NewTicker(n.loginTick())
	defer t.Stop()
	finish := func(state string, res *accounts.Switched, msg, reason string) {
		n.endLogin(w, state, res, msg, reason)
	}
	tryFinish := func(now signin) bool {
		now, ready, stale, stopped := n.windowReady(ctx, d, before, now)
		if stopped {
			finish("failed", nil, loginNodeStopped, "")
			return true
		}
		if stale {
			msg := loginNeedOther
			if now.email == "" {
				msg = loginNoNewEmail
			}
			finish("failed", nil, msg, "")
			return true
		}
		if !ready {
			return false
		}
		if w.expect != "" && now.email != w.expect {
			n.failWindowExpect(ctx, w, now)
			return true
		}
		finish("done", windowSwitched(now), "", "")
		return true
	}
	engineClosed := func() {
		finish("failed", nil, "the Molten engine that made the link closed; make a new link", "")
	}
	for {
		select {
		case <-ctx.Done():
			finish("failed", nil, loginNodeStopped, "")
			return
		case <-w.done:
			return
		case <-t.C:
		}
		if now := desktopSignin(ctx, d); now.sub != before.sub && tryFinish(now) {
			return
		}
		if !n.moltenLoginReady() {
			engineClosed()
			return
		}
		pending, err := n.moltenState(ctx)
		// A dropped engine is moltenLoginReady, above. A state that fails
		// while the engine is still up is the same as the bridge: keep
		// waiting until the login expires.
		if err != nil || pending {
			if ctx.Err() != nil {
				finish("failed", nil, loginNodeStopped, "")
				return
			}
			if n.now().After(w.expires) {
				finish("expired", nil, "nobody approved the login in time", "")
				return
			}
			continue
		}
		grace := time.NewTimer(n.windowGrace())
		for {
			if tryFinish(desktopSignin(ctx, d)) {
				grace.Stop()
				return
			}
			select {
			case <-ctx.Done():
				grace.Stop()
				finish("failed", nil, loginNodeStopped, "")
				return
			case <-w.done:
				grace.Stop()
				return
			case <-grace.C:
				finish("failed", nil, "Cursor ended the sign-in without a new account (expired, refused, or replaced by another sign-in)", "")
				return
			case <-t.C:
			}
		}
	}
}

// moltenWatchStopped tells the engine to stop tracking, unless a newer begin
// already took over this login. The caller defers it before close(w.left),
// so the next begin waits until this cancel has finished.
func (n *Node) moltenWatchStopped(w *webLogin) {
	n.logins.mu.Lock()
	replaced := w.state == "failed" && w.errMsg == loginReplaced
	n.logins.mu.Unlock()
	if !replaced {
		n.moltenStopTracking()
	}
}

func (n *Node) desktopProcessRunning() (bool, error) {
	d := n.loginService().Desktop
	if d == nil || d.Launcher == nil {
		return false, nil
	}
	return d.Launcher.Find()
}

func (n *Node) loginLinkShape() adapters.LoginShape {
	v := ""
	if d := n.loginService().Desktop; d != nil {
		v = strings.TrimSpace(d.Version)
		if v == "" && d.Installed != nil {
			v = strings.TrimSpace(d.Installed())
		}
	}
	return cursoracct.ShapeFor(v)
}

func (n *Node) loginRoom() error {
	n.logins.mu.Lock()
	defer n.logins.mu.Unlock()
	n.logins.prune(n.now())
	if n.logins.waiting() >= loginWaiting {
		return protocol.NewError(protocol.CodeUnavailable, "too many logins are waiting for approval on this computer")
	}
	return nil
}

// addLogin records a new pending login. A new cursor or molten login has
// already stopped the window watch it replaces (stopWindowWatches).
func (n *Node) addLogin(c Caller, via, sw, expect string, limit time.Duration, stop context.CancelFunc) (*webLogin, error) {
	id, err := loginID()
	if err != nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "the login link was not made")
	}
	now := n.now()
	w := &webLogin{id: id, owner: loginOwner(c), via: via, sw: sw, expect: expect, expires: now.Add(limit), done: make(chan struct{}), stop: stop, state: "pending"}
	n.logins.mu.Lock()
	defer n.logins.mu.Unlock()
	n.logins.prune(now)
	if n.logins.waiting() >= loginWaiting {
		return nil, protocol.NewError(protocol.CodeUnavailable, "too many logins are waiting for approval on this computer")
	}
	if n.logins.m == nil {
		n.logins.m = map[string]*webLogin{}
	}
	n.logins.m[id] = w
	return w, nil
}

func noteLoginAsk(w *webLogin, o accounts.LoginOptions) {
	w.askedRestart = o.Restart
	w.askedTargets = append([]string(nil), o.Targets...)
}

// endLocked settles w once (n.logins.mu held); false if it already was.
func (w *webLogin) endLocked(state string, res *accounts.Switched, msg string, now time.Time) bool {
	select {
	case <-w.done:
		return false
	default:
	}
	w.state, w.result, w.errMsg, w.ended = state, res, msg, now
	close(w.done)
	return true
}

func (n *Node) endLogin(w *webLogin, state string, res *accounts.Switched, msg, reason string) bool {
	// A window authenticates itself without going through Service.Switch.
	// Invalidate even on an expectation mismatch: the desktop did change.
	if res != nil && desktopMethod(*res) == "cursor-link" {
		n.invalidateCursorUsage()
	}
	n.logins.mu.Lock()
	defer n.logins.mu.Unlock()
	if !w.endLocked(state, res, msg, n.now()) {
		return false
	}
	if reason != "" {
		w.reason = reason
	}
	n.log.Info("account login ended", "login", w.id, "via", w.via, "switch", w.sw, "state", state)
	if res != nil && res.Entry.ID != "" {
		n.log.Info("account login signed in", "login", w.id, "entry", res.Entry.ID)
	}
	return true
}

// cursorLoginLink asks a Cursor window for its own sign-in link
// (login_link). "" with no error when no window can; the windows that cannot
// fall back to tether's web login.
func (n *Node) cursorLoginLink(ctx context.Context) (string, *bridgeConn, error) {
	sh := n.loginLinkShape()
	for _, c := range n.br.list() {
		raw, err := n.br.call(ctx, c, "login_link", nil, bridgeCallTimeout)
		if err != nil {
			var be *errBridge
			if errors.As(err, &be) && strings.HasPrefix(be.reason, "refused: xai") {
				return "", nil, protocol.NewError(protocol.CodeUnavailable, "this Cursor signs in through xAI; a Cursor login link cannot switch it")
			}
			n.log.Debug("cursor login link", "window", c.id, "err", err.Error())
			continue
		}
		var r struct {
			URL string `json:"url"`
		}
		if json.Unmarshal(raw, &r) != nil {
			n.log.Info("account login link refused", "reason", "路径不符")
			continue
		}
		if problem := loginLinkProblem(sh, r.URL); problem != "" {
			n.log.Info("account login link refused", "reason", problem)
			continue
		}
		return r.URL, c, nil
	}
	return "", nil, nil
}

// loginLinkProblem is "" when raw may be shown to the owner. An empty
// allowlist refuses every link, so the login uses tether's own page.
// The words are the only thing logged.
func loginLinkProblem(sh adapters.LoginShape, raw string) string {
	if raw == "" || len(raw) > 4096 || strings.ContainsAny(raw, " \t\r\n") {
		return "路径不符"
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" {
		return "主机不符"
	}
	if u.User != nil {
		return "主机不符"
	}
	if p := u.Port(); p != "" && p != "443" {
		return "主机不符"
	}
	if sh.LoginHost == "" || sh.LoginPath == "" {
		return "主机不符"
	}
	if u.Hostname() != sh.LoginHost {
		return "主机不符"
	}
	if loginPathRefused(u, sh.LoginPath) {
		return "路径不符"
	}
	return ""
}

// loginPathRefused reports a path that is not exactly the registered login
// page. Dot segments, encoded dots, encoded slashes and backslashes are
// refused. The query and the fragment are not part of the path.
func loginPathRefused(u *url.URL, want string) bool {
	escaped := u.EscapedPath()
	decoded := u.Path
	if decoded == "" {
		decoded = escaped
	}
	if strings.Contains(escaped, `\`) || strings.Contains(decoded, `\`) {
		return true
	}
	low := strings.ToLower(escaped)
	if strings.Contains(low, "%5c") || strings.Contains(low, "%2f") || strings.Contains(low, "%2e") {
		return true
	}
	if pathDot(decoded) || pathDot(escaped) {
		return true
	}
	if path.Clean(decoded) != decoded {
		return true
	}
	return decoded != want
}

func pathDot(p string) bool {
	for _, seg := range strings.Split(p, "/") {
		if seg == "." || seg == ".." {
			return true
		}
	}
	return false
}

type signin struct{ sub, email, row string }

func desktopSignin(ctx context.Context, d *cursoracct.Desktop) signin {
	if d == nil {
		return signin{}
	}
	sub, email, _, row := d.Observe(ctx)
	return signin{sub, email, row}
}

// watchWindowLogin follows a sign-in a Cursor window keeps. Done when the
// refresh-token row's bytes change and the cached email is a new non-empty
// address. The identity key does not finish it. An email that is still the
// old one, or still empty, is not done.
func (n *Node) watchWindowLogin(ctx context.Context, w *webLogin, conn *bridgeConn, d *cursoracct.Desktop, before signin) {
	defer n.bg.Done()
	defer w.stop()
	t := time.NewTicker(n.loginTick())
	defer t.Stop()
	finish := func(state string, res *accounts.Switched, msg, reason string) {
		n.endLogin(w, state, res, msg, reason)
	}
	tryFinish := func(now signin) bool {
		now, ready, stale, stopped := n.windowReady(ctx, d, before, now)
		if stopped {
			finish("failed", nil, loginNodeStopped, "")
			return true
		}
		if stale {
			msg := loginNeedOther
			if now.email == "" {
				msg = loginNoNewEmail
			}
			finish("failed", nil, msg, "")
			return true
		}
		if !ready {
			return false
		}
		if w.expect != "" && now.email != w.expect {
			n.failWindowExpect(ctx, w, now)
			return true
		}
		finish("done", windowSwitched(now), "", "")
		return true
	}
	for {
		select {
		case <-ctx.Done():
			finish("failed", nil, loginNodeStopped, "")
			return
		case <-w.done:
			return
		case <-t.C:
		}
		if now := desktopSignin(ctx, d); now.sub != before.sub && tryFinish(now) {
			return
		}
		if !slices.Contains(n.br.list(), conn) {
			finish("failed", nil, "the Cursor window that made the link closed; make a new link", "")
			return
		}
		raw, err := n.br.call(ctx, conn, "login_state", nil, bridgeCallTimeout)
		var st struct {
			Pending bool `json:"pending"`
		}
		if err != nil || json.Unmarshal(raw, &st) != nil || st.Pending {
			if n.now().After(w.expires) {
				finish("expired", nil, "nobody approved the login in time", "")
				return
			}
			continue
		}
		grace := time.NewTimer(n.windowGrace())
		for {
			if tryFinish(desktopSignin(ctx, d)) {
				grace.Stop()
				return
			}
			select {
			case <-ctx.Done():
				grace.Stop()
				finish("failed", nil, loginNodeStopped, "")
				return
			case <-grace.C:
				finish("failed", nil, "Cursor ended the sign-in without a new account (expired, refused, or replaced by another sign-in)", "")
				return
			case <-t.C:
			}
		}
	}
}

// windowReady is ready when the refresh-token row changed and the cached
// email is non-empty and no longer the previous one. The subject may be
// empty. An email that is still the old value, or still empty, waits out
// the grace. Timeout is stale: failed, not a match against the old email.
// The identity key alone never makes ready true. A cancelled wait is the
// last bool, and is not a stale email.
func (n *Node) windowReady(ctx context.Context, d *cursoracct.Desktop, before, now signin) (signin, bool, bool, bool) {
	if !refreshMoved(before, now) {
		return now, false, false, false
	}
	if emailLeft(before.email, now.email) {
		return now, true, false, false
	}
	var stopped bool
	now, stopped = n.awaitNewEmail(ctx, d, before, now)
	if stopped {
		return now, false, false, true
	}
	if !refreshMoved(before, now) || !emailLeft(before.email, now.email) {
		return now, false, true, false
	}
	return now, true, false, false
}

// refreshMoved is a new refresh-token row. The subject may stay empty.
// A change of only the identity key leaves the row in place and is not moved.
func refreshMoved(before, now signin) bool {
	return now.row != "" && now.row != before.row
}

func emailLeft(before, now string) bool {
	return now != "" && now != before
}

// awaitNewEmail waits for Cursor to cache an email that is not the previous
// one. The previous email is never treated as the new account.
func (n *Node) awaitNewEmail(ctx context.Context, d *cursoracct.Desktop, before, now signin) (signin, bool) {
	if emailLeft(before.email, now.email) {
		return now, false
	}
	deadline := n.now().Add(n.windowGrace())
	tick := time.NewTicker(n.loginTick())
	defer tick.Stop()
	for {
		if s := desktopSignin(ctx, d); refreshMoved(before, s) && emailLeft(before.email, s.email) {
			return s, false
		}
		if ctx.Err() != nil {
			return desktopSignin(ctx, d), true
		}
		if !n.now().Before(deadline) {
			return desktopSignin(ctx, d), false
		}
		select {
		case <-ctx.Done():
			return desktopSignin(ctx, d), true
		case <-tick.C:
		}
	}
}

func (n *Node) windowGrace() time.Duration {
	if n.loginGrace > 0 {
		return n.loginGrace
	}
	return windowLoginGrace
}

func (n *Node) windowLoginFor() time.Duration {
	if n.loginWindow > 0 {
		return n.loginWindow
	}
	return windowLoginLimit
}

func windowSwitched(s signin) *accounts.Switched {
	return &accounts.Switched{
		Entry:   acctpool.Summary{App: acctpool.AppCursor, Email: s.email, Source: "cursor-link"},
		Targets: []accounts.TargetResult{{Target: accounts.TargetDesktop, Action: "written", Method: "cursor-link"}},
		Notes:   []string{"Cursor signed itself in with its own device key; this sign-in stays on this computer and is not added to the pool"},
	}
}

func (n *Node) loginTick() time.Duration {
	if n.loginEvery > 0 {
		return n.loginEvery
	}
	return time.Second
}

// loginService is the pool service with the test's login endpoints, if any.
func (n *Node) loginService() *accounts.Service {
	s := n.accounts()
	if n.loginWeb != nil {
		s.Web = n.loginWeb
	}
	return s
}

func loginID() (string, error) {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "login_" + hex.EncodeToString(b[:]), nil
}

func (n *Node) runLogin(w *webLogin, s *accounts.Service, p cursoracct.Pending, o accounts.LoginOptions) {
	defer n.bg.Done()
	ctx, cancel := context.WithTimeout(n.ctx, loginLimit+2*time.Minute)
	defer cancel()
	var (
		res *accounts.Switched
		err error
	)
	sess, err := s.Web.Wait(ctx, p, loginLimit)
	if err == nil {
		res, err = n.signInLogin(ctx, s, sess, o, w)
	}
	state, msg, reason := "done", "", ""
	switch {
	case errors.Is(err, cursoracct.ErrLoginTimeout):
		state, msg = "expired", "nobody approved the login in time"
	case errors.Is(err, errLoginBusy):
		state, msg, reason = "failed", "busy", "busy"
	case errors.Is(err, accounts.ErrExpectMismatch):
		state, msg, reason = "failed", "换到的不是预期账号", "mismatch"
	case loginUnavailable(err):
		state, msg, reason = "failed", loginErrText(err), "unavailable"
	case ctx.Err() != nil && err != nil:
		state, msg = "failed", loginNodeStopped
	case err != nil:
		state, msg = "failed", loginErrText(err)
	}
	n.endLogin(w, state, res, msg, reason)
}

// signInLogin takes the account lock (waiting for another switch to end)
// and signs this computer in with the approved session. A restart that would
// cut generation or other tether work only keeps the session in the pool.
// The lock itself is not that work. The desktop is not written when the
// email is not the expected one.
func (n *Node) signInLogin(ctx context.Context, s *accounts.Service, sess cursoracct.Session, o accounts.LoginOptions, w *webLogin) (*accounts.Switched, error) {
	t := time.NewTicker(500 * time.Millisecond)
	defer t.Stop()
	for !holdAccountAt(acctlock.Path(n.cfg.Paths.State)) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-t.C:
		}
	}
	defer releaseAccount()
	// Restart is fixed for a desktop login. Not running writes cold;
	// running restarts. The deeplink is not used. Busy and the hold are
	// judged on the Find inside Switch, which is the same observation
	// as the write. The gate is this call's; it is not left on Desktop.
	// A hold here is after the session is in the pool: unavailable, no restart.
	var gate func(bool) error
	if s.Desktop != nil && loginTouchesDesktop(o.Targets) {
		gate = func(running bool) error {
			if err := n.cursorHeldError(); err != nil {
				return err
			}
			if running && n.loginBusy() {
				return errLoginBusy
			}
			sw := "cold"
			if running {
				sw = "restart"
			}
			n.noteLoginRoute(w, sw)
			return nil
		}
	}
	added, err := s.AddCursor(ctx, sess, acctpool.SourceWebLogin, o.Note)
	if err != nil {
		return nil, err
	}
	if len(added.Entries) == 0 {
		return nil, errors.New("accounts: the sign-in was not kept")
	}
	if o.Expect != "" && added.Entries[0].Email != o.Expect {
		if w != nil {
			n.pushAccountMismatch(w.id)
		}
		return nil, accounts.ErrExpectMismatch
	}
	if gate == nil {
		if err := n.cursorHeldError(); err != nil {
			return nil, err
		}
	}
	if loginTouchesDesktop(o.Targets) {
		o.Restart = true
	}
	res, err := s.Switch(ctx, accounts.SwitchOptions{App: acctpool.AppCursor, Key: added.Entries[0].ID, Targets: o.Targets, Restart: o.Restart, Gate: gate})
	if errors.Is(err, errLoginBusy) || loginUnavailable(err) {
		return nil, err
	}
	if err != nil && desktopMethod(res) == "" {
		return nil, protocol.NewError(protocol.CodeUnavailable, "Cursor's process could not be checked")
	}
	if err != nil && len(res.Targets) == 0 {
		return nil, err
	}
	return &res, nil
}

func desktopMethod(res accounts.Switched) string {
	for _, t := range res.Targets {
		if t.Target == accounts.TargetDesktop {
			return t.Method
		}
	}
	return ""
}

// noteLoginRoute records the route from the same Find as the write, while
// the login is still open. Not running is cold, so a restart announcement
// does not stay on the page. Running is restart. Busy and hold return first.
func (n *Node) noteLoginRoute(w *webLogin, sw string) {
	if w == nil || sw == "" {
		return
	}
	n.logins.mu.Lock()
	defer n.logins.mu.Unlock()
	select {
	case <-w.done:
	default:
		w.sw = sw
	}
}

// loginBusy is generation or tether's own in-flight work, not the account
// lock the caller of signInLogin is already holding.
func (n *Node) loginBusy() bool {
	n.mu.Lock()
	hard := n.busyOps > 0 || n.creates > 0
	n.mu.Unlock()
	if n.patching.Load() > 0 {
		hard = true
	}
	if n.hq != nil && n.hq.inFlight() {
		hard = true
	}
	if n.br != nil && n.br.creating() {
		hard = true
	}
	if n.plugins != nil && n.plugins.Busy() {
		hard = true
	}
	if hard {
		return true
	}
	sum := n.hostSummary()
	for _, id := range hostIDs {
		if sum[id].Generating > 0 {
			return true
		}
	}
	return false
}

// failWindowExpect settles a window login whose desktop is not the expected
// account. The mismatch reason and the push happen only when this call is
// the one that settles it. A login already replaced keeps that result.
func (n *Node) failWindowExpect(ctx context.Context, w *webLogin, now signin) {
	if n.loginExpectHook != nil {
		n.loginExpectHook(ctx)
	}
	if n.endLogin(w, "failed", windowSwitched(now), "桌面已是批准者的号，换到的不是预期账号", "mismatch") {
		n.pushAccountMismatch(w.id)
	}
}

// pushAccountMismatch tells paired phones the desktop is not the expected
// account. The payload has no email.
func (n *Node) pushAccountMismatch(loginID string) {
	if n.cf == nil || n.cf.sender() == nil || n.rem == nil || n.ctx.Err() != nil {
		return
	}
	msg := webpush.Message{
		Type:     webpush.KindError,
		ID:       "account:" + loginID,
		Host:     hostCursor,
		Title:    "换到的不是预期账号",
		Reason:   "account",
		Computer: n.cfg.Relay.DisplayName(),
		Node:     n.rem.id.ID(),
	}
	select {
	case n.cf.queue <- msg:
	default:
		n.log.Warn("push queue full; account mismatch dropped", "login", loginID)
	}
}

func loginUnavailable(err error) bool {
	var pe *protocol.Error
	return errors.As(err, &pe) && pe.Code == protocol.CodeUnavailable
}

func loginErrText(err error) string {
	var pe *protocol.Error
	if errors.As(err, &pe) {
		return pe.Message
	}
	if errors.As(accountError(err), &pe) {
		return pe.Message
	}
	return "the sign-in failed"
}

func (n *Node) readLogin(ctx context.Context, c Caller, id string, wait time.Duration) (any, error) {
	if wait < 0 || wait > loginMaxWait {
		return nil, protocol.NewError(protocol.CodeBadRequest, "wait_ms is 0 to 55000")
	}
	n.logins.mu.Lock()
	n.logins.prune(n.now())
	w := n.logins.m[id]
	n.logins.mu.Unlock()
	if w == nil || (c.Remote && w.owner != c.Device) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "no such login")
	}
	if wait > 0 {
		t := time.NewTimer(wait)
		defer t.Stop()
		select {
		case <-w.done:
		case <-t.C:
		case <-ctx.Done():
		case <-n.ctx.Done():
		}
	}
	n.logins.mu.Lock()
	defer n.logins.mu.Unlock()
	out := map[string]any{
		"login_id": w.id, "state": w.state, "expires": w.expires.UnixMilli(),
		"via": w.via, "switch": w.sw,
	}
	if w.reason != "" {
		out["reason"] = w.reason
	}
	if w.result != nil {
		out["result"] = w.result
	}
	if w.errMsg != "" {
		out["error"] = w.errMsg
	}
	return out, nil
}

func (n *Node) registerAccountLogin() {
	n.Handle(string(capability.AccountLogin), n.accountLogin)
}
