package node

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/cursor/adapters"
	"github.com/Miks221/tether-public/internal/cursor/adapters/moltenlogin"
	"github.com/Miks221/tether-public/internal/cursor/molten"
	"github.com/Miks221/tether-public/internal/cursor/patchfile"
)

// TestLoginRouteMoltenEngine: a Molten surface with a handshaked engine
// answers account.login through via molten and tracks the desktop. A host
// connection is not that engine, so the same login falls through to tether.
func TestLoginRouteMoltenEngine(t *testing.T) {
	n, logs := moltenNode(t)
	n.loginEvery = 15 * time.Millisecond
	n.loginGrace = 200 * time.Millisecond
	l := pinRunning(t, n, "3.32.25", true)
	n.setMoltenSurface(molten.SurfaceMolten)
	writeSignin(t, n.cfg.Cursor.StateDB, "auth0|user_old", "old@example.com", "r-molten-old")
	initPool(t, n)
	var approved atomic.Bool
	n.loginWeb = fastCursorWeb(cursorLoginServer(t, sessionJWT("auth0|user_web"), sessionJWT("auth0|user_web")+"r", "web@example.com", &approved))

	key := bytes.Repeat([]byte{0x5a}, 32)
	writeMoltenKey(t, n, key)
	host := dialMolten(t, n, "host", key)
	defer host.Close(websocket.StatusNormalClosure, "")
	got := startLogin(t, n, `{}`)
	if got.Via != "tether" || got.Switch != "restart" || got.Switch == "self" || got.Switch == "hot" || got.Via == "molten" {
		t.Fatalf("engine not connected: %+v", got)
	}

	const (
		link1 = "https://cursor.com/loginDeepControl?challenge=molten1&uuid=m1&mode=login"
		link2 = "https://cursor.com/loginDeepControl?challenge=molten2&uuid=m2&mode=login"
	)
	eng := dialMolten(t, n, "engine", key)
	defer eng.Close(websocket.StatusNormalClosure, "")
	script := &moltenEngScript{link: link1, pending: true}
	go script.serve(eng)

	first := startLogin(t, n, `{}`)
	if first.Via != "molten" || first.Switch != "self" || first.State != "pending" || first.URL != link1 {
		t.Fatalf("molten start: %+v", first)
	}
	waitFor(t, 5*time.Second, func() bool { return script.count("state") >= 1 })

	script.setLink(link2)
	second := startLogin(t, n, `{}`)
	old := waitLogin(t, n, first.LoginID, 5*time.Second)
	if old.State != "failed" || !strings.Contains(old.Error, "newer login") {
		t.Fatalf("replaced: %+v", old)
	}
	if second.Via != "molten" || second.Switch != "self" || second.State != "pending" || second.URL != link2 {
		t.Fatalf("second: %+v", second)
	}
	states := script.count("state")
	waitFor(t, 5*time.Second, func() bool { return script.count("state") > states })
	cancels := script.count("cancel")
	if script.count("begin") < 2 || states < 1 || cancels < 1 || script.has("session.deliver") {
		t.Fatalf("ops: %v", script.opsOf())
	}
	writeSignin(t, n.cfg.Cursor.StateDB, "auth0|user_new", "new@example.com", "r-molten-new")
	script.setPending(false)
	done := waitLogin(t, n, second.LoginID, 5*time.Second)
	if done.State != "done" || done.Via != "molten" || done.Switch != "self" || done.Result.Entry.Email != "new@example.com" || done.Result.Entry.Source != "cursor-link" {
		t.Fatalf("done: %+v", done)
	}
	if len(done.Result.Targets) != 1 || done.Result.Targets[0].Method != "cursor-link" || done.Result.Targets[0].Target != "desktop" {
		t.Fatalf("targets: %+v", done.Result.Targets)
	}
	view, err := n.accounts().List(context.Background(), "cursor")
	if err != nil || len(view.Entries) != 0 {
		t.Fatalf("pool: %+v %v", view.Entries, err)
	}
	if l.restarts() != 0 || len(l.urls()) != 0 {
		t.Fatalf("restarts %d urls %v", l.restarts(), l.urls())
	}
	text := logs.String()
	for _, s := range []string{"molten1", "molten2", "uuid=m1", "uuid=m2"} {
		if strings.Contains(text, s) {
			t.Fatalf("%q reached the log", s)
		}
	}
	if !strings.Contains(text, `"op":"state","result":"ok"`) || strings.Contains(text, `"op":"state","result":"error"`) {
		t.Fatalf("state log: %s", text)
	}
	waitFor(t, 5*time.Second, func() bool { return script.count("cancel") > cancels })
	if script.has("session.deliver") {
		t.Fatal("session.deliver was sent")
	}
}

// TestLoginRouteStaleMoltenCache: cursor.status can still say molten after
// the window has left. The login route recognizes again. A cached molten
// surface with a live reading that is not molten does not ask the engine
// to begin, even when that engine has already finished the handshake.
func TestLoginRouteStaleMoltenCache(t *testing.T) {
	n := startStubbedLoginNode(t)
	n.loginEvery = 15 * time.Millisecond
	pinRunning(t, n, "3.32.25", true)
	writeSignin(t, n.cfg.Cursor.StateDB, "auth0|user_old", "old@example.com", "r-stale-old")
	initPool(t, n)
	n.loginWeb = fastCursorWeb(cursorLoginServer(t, sessionJWT("auth0|user_stale"), sessionJWT("auth0|user_stale")+"r", "stale@example.com", nil))
	key := bytes.Repeat([]byte{0x5b}, 32)
	writeMoltenKey(t, n, key)
	eng := dialMolten(t, n, "engine", key)
	defer eng.Close(websocket.StatusNormalClosure, "")
	const link = "https://cursor.com/loginDeepControl?challenge=stale&uuid=st1&mode=login"
	script := &moltenEngScript{link: link, pending: true}
	go script.serve(eng)
	waitFor(t, 8*time.Second, func() bool {
		e := n.mx
		e.mu.Lock()
		defer e.mu.Unlock()
		return e.surfSet && !e.pinned && e.surf != molten.SurfaceMolten
	})
	if !n.moltenLoginReady() {
		t.Fatal("engine handshake was not ready")
	}
	e := n.mx
	e.mu.Lock()
	e.surf = molten.SurfaceMolten
	e.surfSet = true
	e.pinned = false
	e.mu.Unlock()
	if n.moltenSurface() != molten.SurfaceMolten {
		t.Fatalf("cache %s", n.moltenSurface())
	}
	got := startLogin(t, n, `{}`)
	if got.Via == "molten" || got.Switch == "self" || got.Via != "tether" || got.Switch != "restart" {
		t.Fatalf("stale cache: %+v", got)
	}
	if script.has("begin") {
		t.Fatal("engine begin was sent from a stale molten cache")
	}
}

// startStubbedLoginNode is a 3.32.25 node whose Cursor process control is a
// stopped stand-in before the molten watcher starts, so recognition does
// not look at a real Cursor.
func startStubbedLoginNode(t *testing.T) *Node {
	t.Helper()
	cfg := testConfig(t)
	cfg.Cursor.Version = "3.32.25"
	if err := os.MkdirAll(cfg.Paths.Config, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg.BridgeKeyPath(), []byte(bridgeKeyHex+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	n, err := New(cfg, Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeNode(t, n) })
	n.SetCursor(&moltenCursor{})
	n.dispatchSettle = 0
	if err := n.Start(); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestLoginRouteOneWindow: one computer watches one pending window login.
// A molten watch and a cursor watch replace each other. After the desktop
// changes, only the login that is still pending can finish.
func TestLoginRouteOneWindow(t *testing.T) {
	const (
		moltenLink = "https://cursor.com/loginDeepControl?challenge=frommolten&uuid=fm1&mode=login"
		cursorLink = "https://cursor.com/loginDeepControl?challenge=fromcursor&uuid=fc1&mode=login"
	)
	t.Run("molten-then-cursor", func(t *testing.T) {
		n, eng, script := startMoltenRoute(t)
		defer eng.Close(websocket.StatusNormalClosure, "")
		script.setLink(moltenLink)
		go script.serve(eng)
		first := startLogin(t, n, `{}`)
		if first.Via != "molten" || first.Switch != "self" || first.URL != moltenLink {
			t.Fatalf("molten: %+v", first)
		}
		waitFor(t, 5*time.Second, func() bool { return script.count("state") >= 1 })
		var pending atomic.Bool
		pending.Store(true)
		replyLink(t, n, cursorLink, &pending)
		second := startLogin(t, n, `{}`)
		old := waitLogin(t, n, first.LoginID, 5*time.Second)
		if old.State != "failed" || !strings.Contains(old.Error, "newer login") {
			t.Fatalf("replaced: %+v", old)
		}
		if second.Via != "cursor" || second.Switch != "self" || second.State != "pending" || second.URL != cursorLink {
			t.Fatalf("cursor: %+v", second)
		}
		writeSignin(t, n.cfg.Cursor.StateDB, "auth0|user_new", "new@example.com", "r-one-new")
		done := waitLogin(t, n, second.LoginID, 5*time.Second)
		if done.State != "done" || done.Via != "cursor" || done.Result.Entry.Email != "new@example.com" {
			t.Fatalf("done: %+v", done)
		}
		still := waitLogin(t, n, first.LoginID, 0)
		if still.State != "failed" || !strings.Contains(still.Error, "newer login") {
			t.Fatalf("old after desktop: %+v", still)
		}
	})
	t.Run("cursor-then-molten", func(t *testing.T) {
		n, eng, script := startMoltenRoute(t)
		defer eng.Close(websocket.StatusNormalClosure, "")
		script.setLink(moltenLink)
		go script.serve(eng)
		var link atomic.Value
		link.Store(cursorLink)
		fb := sideWindow(t, n, 1)
		fb.mu.Lock()
		fb.concurrent = true
		fb.reply = func(op string, _ json.RawMessage) (any, string) {
			switch op {
			case "login_link":
				u, _ := link.Load().(string)
				if u == "" {
					return nil, "refused: no-session"
				}
				return map[string]string{"url": u}, ""
			case "login_state":
				return map[string]bool{"pending": true}, ""
			}
			return map[string]bool{"done": true}, ""
		}
		fb.mu.Unlock()
		waitFor(t, 5*time.Second, func() bool { return len(n.br.list()) == 1 })
		first := startLogin(t, n, `{}`)
		if first.Via != "cursor" || first.Switch != "self" || first.URL != cursorLink {
			t.Fatalf("cursor: %+v", first)
		}
		waitFor(t, 5*time.Second, func() bool {
			for _, op := range fb.opList() {
				if strings.HasPrefix(op, "login_state") {
					return true
				}
			}
			return false
		})
		link.Store("")
		second := startLogin(t, n, `{}`)
		old := waitLogin(t, n, first.LoginID, 5*time.Second)
		if old.State != "failed" || !strings.Contains(old.Error, "newer login") {
			t.Fatalf("replaced: %+v", old)
		}
		if second.Via != "molten" || second.Switch != "self" || second.State != "pending" || second.URL != moltenLink {
			t.Fatalf("molten: %+v", second)
		}
		waitFor(t, 5*time.Second, func() bool { return script.count("state") >= 1 })
		writeSignin(t, n.cfg.Cursor.StateDB, "auth0|user_new", "new@example.com", "r-one-new")
		done := waitLogin(t, n, second.LoginID, 5*time.Second)
		if done.State != "done" || done.Via != "molten" || done.Result.Entry.Email != "new@example.com" {
			t.Fatalf("done: %+v", done)
		}
		still := waitLogin(t, n, first.LoginID, 0)
		if still.State != "failed" || !strings.Contains(still.Error, "newer login") {
			t.Fatalf("old after desktop: %+v", still)
		}
	})
}

func startMoltenRoute(t *testing.T) (*Node, *websocket.Conn, *moltenEngScript) {
	t.Helper()
	n, _ := moltenNode(t)
	n.loginEvery = 15 * time.Millisecond
	n.loginGrace = 200 * time.Millisecond
	pinRunning(t, n, "3.32.25", true)
	n.setMoltenSurface(molten.SurfaceMolten)
	writeSignin(t, n.cfg.Cursor.StateDB, "auth0|user_old", "old@example.com", "r-one-old")
	initPool(t, n)
	var approved atomic.Bool
	n.loginWeb = fastCursorWeb(cursorLoginServer(t, sessionJWT("auth0|user_one"), sessionJWT("auth0|user_one")+"r", "one@example.com", &approved))
	key := bytes.Repeat([]byte{0x61}, 32)
	writeMoltenKey(t, n, key)
	eng := dialMolten(t, n, "engine", key)
	return n, eng, &moltenEngScript{pending: true}
}

// TestMoltenLoginBeginAllowlist: a molten link is refused by the same check
// as a bridge link, the refusal is logged without the link, and the engine
// is told to cancel.
func TestMoltenLoginBeginAllowlist(t *testing.T) {
	n, logs := moltenNode(t)
	pinRunning(t, n, "3.32.25", true)
	n.setMoltenSurface(molten.SurfaceMolten)
	initPool(t, n)
	var approved atomic.Bool
	n.loginWeb = fastCursorWeb(cursorLoginServer(t, sessionJWT("auth0|user_bad"), sessionJWT("auth0|user_bad")+"r", "bad@example.com", &approved))
	key := bytes.Repeat([]byte{0x5c}, 32)
	writeMoltenKey(t, n, key)
	eng := dialMolten(t, n, "engine", key)
	defer eng.Close(websocket.StatusNormalClosure, "")
	script := &moltenEngScript{pending: true}
	go script.serve(eng)
	bad := []struct{ raw, reason, secret string }{
		{"https://cursor.com/loginDeepControl/../account?x=dotdot", "路径不符", "dotdot"},
		{"https://cursor.com/loginDeepControl/%2e%2e/account?x=pct2e", "路径不符", "pct2e"},
		{"https://cursor.com/loginDeepControl%2faccount?x=pct2f", "路径不符", "pct2f"},
		{"https://cursor.com/loginDeepControl\\..\\account?x=bslash", "路径不符", "bslash"},
		{"https://cursor.com/loginDeepControl?" + strings.Repeat("a", 4100) + "toolongsecret", "路径不符", "toolongsecret"},
	}
	for _, c := range bad {
		script.setLink(c.raw)
		begins := script.count("begin")
		_, err := call(t, n, string(capability.AccountLogin), `{}`)
		if err == nil || !strings.Contains(err.Error(), "the login link was not made") || strings.Contains(err.Error(), c.secret) {
			t.Fatalf("%s: %v", c.secret, err)
		}
		text := logs.String()
		if !strings.Contains(text, c.reason) || strings.Contains(text, c.secret) {
			t.Fatalf("log for %s missing %s or containing the link: %s", c.secret, c.reason, text)
		}
		ops := script.opsOf()
		if script.count("begin") != begins+1 || len(ops) == 0 || ops[len(ops)-1] != "cancel" {
			t.Fatalf("ops after %s: %v", c.secret, ops)
		}
	}
	const good = "https://cursor.com/loginDeepControl?challenge=allowkeep&uuid=ak1&mode=login"
	script.setLink(good)
	got := startLogin(t, n, `{}`)
	if got.Via != "molten" || got.Switch != "self" || got.URL != good {
		t.Fatalf("good: %+v", got)
	}
	if strings.Contains(logs.String(), "allowkeep") || strings.Contains(logs.String(), "toolongsecret") || strings.Contains(logs.String(), "dotdot") {
		t.Fatal("a login link was logged")
	}
}

// TestLoginRouteStaleWindow: the route and the begin share one lock. If the
// engine or the bridge leaves in between, the login already being watched
// is not replaced.
func TestLoginRouteStaleWindow(t *testing.T) {
	const (
		moltenLink = "https://cursor.com/loginDeepControl?challenge=stalemolten&uuid=sm1&mode=login"
		cursorLink = "https://cursor.com/loginDeepControl?challenge=stalecursor&uuid=sc1&mode=login"
	)
	t.Run("engine-drops", func(t *testing.T) {
		n, eng, script := startMoltenRoute(t)
		defer eng.Close(websocket.StatusNormalClosure, "")
		script.setLink(moltenLink)
		go script.serve(eng)
		var link atomic.Value
		link.Store(cursorLink)
		var pending atomic.Bool
		pending.Store(true)
		fb := sideWindow(t, n, 1)
		fb.mu.Lock()
		fb.concurrent = true
		fb.reply = func(op string, _ json.RawMessage) (any, string) {
			switch op {
			case "login_link":
				u, _ := link.Load().(string)
				if u == "" {
					return nil, "refused: no-session"
				}
				return map[string]string{"url": u}, ""
			case "login_state":
				return map[string]bool{"pending": pending.Load()}, ""
			}
			return map[string]bool{"done": true}, ""
		}
		fb.mu.Unlock()
		waitFor(t, 5*time.Second, func() bool { return len(n.br.list()) == 1 })
		first := startLogin(t, n, `{}`)
		if first.Via != "cursor" || first.State != "pending" || first.URL != cursorLink {
			t.Fatalf("cursor: %+v", first)
		}
		waitFor(t, 5*time.Second, func() bool {
			for _, op := range fb.opList() {
				if strings.HasPrefix(op, "login_state") {
					return true
				}
			}
			return false
		})
		link.Store("")
		n.loginWindowHook = func() { n.molten.drop("engine") }
		_, err := call(t, n, string(capability.AccountLogin), `{}`)
		if err == nil || !strings.Contains(err.Error(), "the login link was not made") {
			t.Fatalf("second: %v", err)
		}
		still := waitLogin(t, n, first.LoginID, 0)
		if still.State != "pending" || strings.Contains(still.Error, "newer login") {
			t.Fatalf("bridge login was replaced: %+v", still)
		}
		writeSignin(t, n.cfg.Cursor.StateDB, "auth0|user_new", "new@example.com", "r-stale-new")
		pending.Store(false)
		done := waitLogin(t, n, first.LoginID, 5*time.Second)
		if done.State != "done" || done.Via != "cursor" || done.Result.Entry.Email != "new@example.com" {
			t.Fatalf("done: %+v", done)
		}
	})
	t.Run("bridge-drops", func(t *testing.T) {
		n, eng, script := startMoltenRoute(t)
		defer eng.Close(websocket.StatusNormalClosure, "")
		script.setLink(moltenLink)
		go script.serve(eng)
		first := startLogin(t, n, `{}`)
		if first.Via != "molten" || first.State != "pending" || first.URL != moltenLink {
			t.Fatalf("molten: %+v", first)
		}
		waitFor(t, 5*time.Second, func() bool { return script.count("state") >= 1 })
		fb := sideWindow(t, n, 1)
		fb.mu.Lock()
		fb.concurrent = true
		fb.reply = func(op string, _ json.RawMessage) (any, string) {
			if op == "login_link" {
				return map[string]string{"url": cursorLink}, ""
			}
			if op == "login_state" {
				return map[string]bool{"pending": true}, ""
			}
			return map[string]bool{"done": true}, ""
		}
		fb.mu.Unlock()
		waitFor(t, 5*time.Second, func() bool { return len(n.br.list()) == 1 })
		cancels := script.count("cancel")
		n.loginWindowHook = func() {
			fb.c.CloseNow()
			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) && len(n.br.list()) != 0 {
				time.Sleep(5 * time.Millisecond)
			}
		}
		_, err := call(t, n, string(capability.AccountLogin), `{}`)
		if err == nil || !strings.Contains(err.Error(), "Cursor window that made the link closed") {
			t.Fatalf("second: %v", err)
		}
		if script.count("cancel") != cancels {
			t.Fatalf("cancel %d to %d", cancels, script.count("cancel"))
		}
		still := waitLogin(t, n, first.LoginID, 0)
		if still.State != "pending" || strings.Contains(still.Error, "newer login") {
			t.Fatalf("molten login was replaced: %+v", still)
		}
		writeSignin(t, n.cfg.Cursor.StateDB, "auth0|user_new", "new@example.com", "r-stale-new")
		script.setPending(false)
		done := waitLogin(t, n, first.LoginID, 5*time.Second)
		if done.State != "done" || done.Via != "molten" || done.Result.Entry.Email != "new@example.com" {
			t.Fatalf("done: %+v", done)
		}
	})
}

// TestLoginReplacedSkipsMismatch: a replaced window login keeps that result
// when the desktop later shows another email. It does not take reason
// mismatch and does not push.
func TestLoginReplacedSkipsMismatch(t *testing.T) {
	t.Run("cursor", func(t *testing.T) {
		n, _ := startBridgeNodeLogs(t, pinVersion("3.32.25"))
		n.loginEvery = 15 * time.Millisecond
		writeSignin(t, n.cfg.Cursor.StateDB, "auth0|user_old", "old@example.com", "r-mm-old")
		const link = "https://cursor.com/loginDeepControl?challenge=repcursor&uuid=rc1&mode=login"
		var pending atomic.Bool
		pending.Store(true)
		replyLink(t, n, link, &pending)
		inbox := armLoginPush(t, n)
		entered := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		n.loginExpectHook = func(context.Context) {
			once.Do(func() { close(entered) })
			<-release
		}
		first := startLogin(t, n, `{"expect":"want@example.com"}`)
		if first.Via != "cursor" || first.State != "pending" {
			t.Fatalf("start: %+v", first)
		}
		writeSignin(t, n.cfg.Cursor.StateDB, "auth0|user_other", "other@example.com", "r-mm-other")
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("watch did not see the other email")
		}
		second := startLogin(t, n, `{}`)
		if second.Via != "cursor" || second.State != "pending" || second.LoginID == first.LoginID {
			t.Fatalf("second: %+v", second)
		}
		n.loginExpectHook = nil
		close(release)
		noPush(t, inbox, 0)
		old := waitLogin(t, n, first.LoginID, 0)
		if old.State != "failed" || old.Reason == "mismatch" || old.Reason != "" || !strings.Contains(old.Error, "newer login") {
			t.Fatalf("replaced: %+v", old)
		}
	})
	t.Run("molten", func(t *testing.T) {
		n, eng, script := startMoltenRoute(t)
		defer eng.Close(websocket.StatusNormalClosure, "")
		script.setLink("https://cursor.com/loginDeepControl?challenge=repmolten&uuid=rm1&mode=login")
		go script.serve(eng)
		inbox := armLoginPush(t, n)
		entered := make(chan struct{})
		var once sync.Once
		n.loginExpectHook = func(ctx context.Context) {
			once.Do(func() { close(entered) })
			<-ctx.Done()
		}
		first := startLogin(t, n, `{"expect":"want@example.com"}`)
		if first.Via != "molten" || first.State != "pending" {
			t.Fatalf("start: %+v", first)
		}
		waitFor(t, 5*time.Second, func() bool { return script.count("state") >= 1 })
		writeSignin(t, n.cfg.Cursor.StateDB, "auth0|user_other", "other@example.com", "r-mm-other")
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("watch did not see the other email")
		}
		second := startLogin(t, n, `{}`)
		if second.Via != "molten" || second.State != "pending" || second.LoginID == first.LoginID {
			t.Fatalf("second: %+v", second)
		}
		n.loginExpectHook = nil
		noPush(t, inbox, 0)
		old := waitLogin(t, n, first.LoginID, 0)
		if old.State != "failed" || old.Reason == "mismatch" || old.Reason != "" || !strings.Contains(old.Error, "newer login") {
			t.Fatalf("replaced: %+v", old)
		}
	})
}

func armLoginPush(t *testing.T, n *Node) *pushInbox {
	t.Helper()
	inbox := newPushInbox(t)
	phone := pairConfirmDevice(t, n, capability.DefaultSet())
	pushTo(t, n, inbox, inbox.sub(phone.Device, "/p"))
	return inbox
}

// TestMoltenLoginErrorRedacted: an engine error that carries a link is logged
// and returned as a fixed refusal. A refusal the script actually sends is kept.
func TestMoltenLoginErrorRedacted(t *testing.T) {
	n, logs := moltenNode(t)
	pinRunning(t, n, "3.32.25", true)
	n.setMoltenSurface(molten.SurfaceMolten)
	initPool(t, n)
	var approved atomic.Bool
	n.loginWeb = fastCursorWeb(cursorLoginServer(t, sessionJWT("auth0|user_red"), sessionJWT("auth0|user_red")+"r", "red@example.com", &approved))
	key := bytes.Repeat([]byte{0x5d}, 32)
	writeMoltenKey(t, n, key)
	eng := dialMolten(t, n, "engine", key)
	defer eng.Close(websocket.StatusNormalClosure, "")
	const leak = "https://cursor.com/loginDeepControl?leak=linksecret"
	script := &moltenEngScript{pending: true, beginErr: "see " + leak, cancelErr: "see " + leak}
	go script.serve(eng)
	_, err := call(t, n, string(capability.AccountLogin), `{}`)
	if err == nil || !strings.Contains(err.Error(), "the login link was not made") || strings.Contains(err.Error(), "linksecret") || strings.Contains(err.Error(), "https://") {
		t.Fatalf("begin: %v", err)
	}
	text := logs.String()
	if strings.Contains(text, "linksecret") || strings.Contains(text, leak) || !strings.Contains(text, `"result":"refused: begin"`) {
		t.Fatalf("log: %s", text)
	}
	if !strings.Contains(text, `"op":"cancel","result":"error"`) {
		t.Fatalf("cancel log: %s", text)
	}
	script.setBeginErr("refused: xai")
	script.setCancelErr("")
	_, err = call(t, n, string(capability.AccountLogin), `{}`)
	if err == nil || !strings.Contains(err.Error(), "xAI") || strings.Contains(err.Error(), "linksecret") {
		t.Fatalf("xai: %v", err)
	}
	if strings.Contains(logs.String(), "linksecret") || !strings.Contains(logs.String(), `"result":"refused: xai"`) {
		t.Fatal("xai refusal was rewritten or the link came back")
	}
}

// TestMoltenLoginStateErrorWaits: a bad state poll keeps the login pending.
// Dropping the engine fails it.
func TestMoltenLoginStateErrorWaits(t *testing.T) {
	n, eng, script := startMoltenRoute(t)
	defer eng.Close(websocket.StatusNormalClosure, "")
	script.setLink("https://cursor.com/loginDeepControl?challenge=statewait&uuid=sw1&mode=login")
	go script.serve(eng)
	got := startLogin(t, n, `{}`)
	if got.Via != "molten" || got.State != "pending" {
		t.Fatalf("start: %+v", got)
	}
	waitFor(t, 5*time.Second, func() bool { return script.count("state") >= 1 })
	script.setStateErr("transient-poll")
	base := script.count("state")
	waitFor(t, 2*time.Second, func() bool { return script.count("state") >= base+3 })
	still := waitLogin(t, n, got.LoginID, 0)
	if still.State != "pending" {
		t.Fatalf("state error ended the login: %+v", still)
	}
	n.molten.drop("engine")
	failed := waitLogin(t, n, got.LoginID, 5*time.Second)
	if failed.State != "failed" || !strings.Contains(failed.Error, "Molten engine") {
		t.Fatalf("engine drop: %+v", failed)
	}
}

// TestMoltenLoginBeginTimeoutReleases: an engine that accepts begin and never
// answers fails the login within the round-trip budget and releases the lock.
// The role is dropped, so the next login can take the tether path.
func TestMoltenLoginBeginTimeoutReleases(t *testing.T) {
	n, eng, script := startMoltenRoute(t)
	defer eng.Close(websocket.StatusNormalClosure, "")
	script.setHang("begin")
	go script.serve(eng)
	n.moltenBeginWait = 40 * time.Millisecond
	started := time.Now()
	_, err := call(t, n, string(capability.AccountLogin), `{}`)
	elapsed := time.Since(started)
	if err == nil || !strings.Contains(err.Error(), "the login link was not made") {
		t.Fatalf("begin: %v", err)
	}
	if elapsed > time.Second {
		t.Fatalf("begin held the lock for %s", elapsed)
	}
	if script.count("begin") < 1 {
		t.Fatal("engine was not asked")
	}
	if moltenUp(t, n, "engine") {
		t.Fatal("a silent begin left the engine role up")
	}
	next := time.Now()
	got := startLogin(t, n, `{}`)
	if got.Via != "tether" || got.Switch != "restart" || time.Since(next) > time.Second {
		t.Fatalf("next %+v after %s", got, time.Since(next))
	}
}

// TestMoltenLoginBeginTimeoutKeepsReplacement: the old begin's deadline and
// a new engine overlap. The deadline case admits the replacement before
// closing, which is the window where a role-name drop would take the new
// connection. The replacement stays, and the engine is still ready.
func TestMoltenLoginBeginTimeoutKeepsReplacement(t *testing.T) {
	n, eng, script := startMoltenRoute(t)
	defer eng.Close(websocket.StatusNormalClosure, "")
	script.setHang("begin")
	go script.serve(eng)
	n.moltenBeginWait = 40 * time.Millisecond
	key := readMoltenKey(t, n)
	n.molten.mu.Lock()
	old := n.molten.by["engine"]
	n.molten.mu.Unlock()
	var kept *moltenConn
	var dialErr error
	n.moltenBeginTimeoutHook = func() {
		ws, err := openMolten(t, n, "engine", key)
		if err != nil {
			dialErr = err
			return
		}
		go answerMolten(t, ws)
		// The client ack can return before the server admits. Wait for the
		// new connection, then the deadline path closes only the old one.
		deadline := time.Now().Add(2 * time.Second)
		for {
			n.molten.mu.Lock()
			kept = n.molten.by["engine"]
			n.molten.mu.Unlock()
			if kept != nil && kept != old {
				return
			}
			if time.Now().After(deadline) {
				dialErr = errString("replacement was not admitted")
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	_, err := call(t, n, string(capability.AccountLogin), `{}`)
	if dialErr != nil {
		t.Fatal(dialErr)
	}
	if err == nil || !strings.Contains(err.Error(), "the login link was not made") {
		t.Fatalf("begin: %v", err)
	}
	if script.count("begin") < 1 {
		t.Fatal("engine was not asked")
	}
	n.molten.mu.Lock()
	still := n.molten.by["engine"]
	n.molten.mu.Unlock()
	if kept == nil || kept == old || still != kept {
		t.Fatalf("replacement lost: old %p kept %p still %p", old, kept, still)
	}
	if !n.moltenLoginReady() || !moltenUp(t, n, "engine") {
		t.Fatal("replacement engine is not ready")
	}
}

// TestMoltenLoginStateTimeoutExpires: a connected engine that never answers
// state does not hold the watch open. The login expires on its own deadline.
func TestMoltenLoginStateTimeoutExpires(t *testing.T) {
	n, eng, script := startMoltenRoute(t)
	defer eng.Close(websocket.StatusNormalClosure, "")
	script.setLink("https://cursor.com/loginDeepControl?challenge=statehang&uuid=sh1&mode=login")
	script.setHang("state")
	n.loginEvery = 20 * time.Millisecond
	n.loginWindow = 200 * time.Millisecond
	n.moltenPollWait = 40 * time.Millisecond
	go script.serve(eng)
	started := time.Now()
	got := startLogin(t, n, `{}`)
	if got.Via != "molten" || got.State != "pending" {
		t.Fatalf("start: %+v", got)
	}
	done := waitLogin(t, n, got.LoginID, 3*time.Second)
	if done.State != "expired" || !strings.Contains(done.Error, "nobody approved the login in time") {
		t.Fatalf("expire: %+v after %s", done, time.Since(started))
	}
	if time.Since(started) > 3*time.Second {
		t.Fatalf("expiry waited %s", time.Since(started))
	}
	if !moltenUp(t, n, "engine") {
		t.Fatal("a silent state poll dropped the engine")
	}
}

func TestMoltenLoginOriginRefused(t *testing.T) {
	n, logs := moltenNode(t)
	addr := n.LocalAddr().String()
	req, err := http.NewRequest(http.MethodGet, "http://"+addr+"/molten-login", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = "evil.example"
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("host status %d", resp.StatusCode)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, ores, err := websocket.Dial(ctx, "ws://"+addr+"/molten-login", &websocket.DialOptions{
		HTTPHeader: http.Header{"Origin": {"https://evil.example"}},
	})
	if err == nil {
		t.Fatal("origin was accepted")
	}
	if ores != nil && ores.StatusCode != http.StatusForbidden {
		t.Fatalf("origin status %d", ores.StatusCode)
	}
	if ores != nil {
		ores.Body.Close()
	}
	if strings.Contains(logs.String(), "evil.example") || strings.Contains(logs.String(), "https://evil.example") {
		t.Fatal("origin or host was logged")
	}
}

func TestMoltenLoginHandshakeRejects(t *testing.T) {
	n, logs := moltenNode(t)
	key := bytes.Repeat([]byte{0x42}, 32)
	writeMoltenKey(t, n, key)
	if proof := moltenHello(t, n, bytes.Repeat([]byte{0x99}, 32), "engine", adapters.MoltenLoginProtocol, false); proof {
		t.Fatal("wrong key received a proof")
	}
	if proof := moltenHello(t, n, key, "engine", 99, true); proof {
		t.Fatal("wrong protocol received a proof")
	}
	if strings.Contains(logs.String(), "begin") {
		t.Fatal("begin was sent before mutual proof")
	}
	if strings.Contains(logs.String(), hex.EncodeToString(key)) {
		t.Fatal("log contains the key")
	}
}

func TestMoltenLoginMacBindsRole(t *testing.T) {
	n, _ := moltenNode(t)
	key := bytes.Repeat([]byte{0x24}, 32)
	writeMoltenKey(t, n, key)
	if moltenHelloSwapped(t, n, key, "engine", "host") {
		t.Fatal("an engine mac was accepted as host")
	}
	if moltenHelloSwapped(t, n, key, "workbench", "engine") {
		t.Fatal("a workbench mac was accepted as engine")
	}
}

func TestMoltenLoginRoleAllowlist(t *testing.T) {
	n, logs := moltenNode(t)
	key := bytes.Repeat([]byte{0x31}, 32)
	writeMoltenKey(t, n, key)
	engine := dialMolten(t, n, "engine", key)
	defer engine.Close(websocket.StatusNormalClosure, "")
	marker := []byte(`{"marker":"SHOULD-NOT-LOG"}`)
	if _, err := n.moltenCall(context.Background(), "engine", "session.deliver", marker); err == nil {
		t.Fatal("engine accepted session.deliver")
	}
	if moltenUp(t, n, "engine") {
		t.Fatal("engine stayed up after a refused op")
	}
	host := dialMolten(t, n, "host", key)
	defer host.Close(websocket.StatusNormalClosure, "")
	go answerMolten(t, host)
	big := bytes.Repeat([]byte{1}, 70<<10)
	if _, err := n.moltenCall(context.Background(), "host", "session.deliver", big); err == nil {
		t.Fatal("oversized deliver was sent")
	}
	if !moltenUp(t, n, "host") {
		t.Fatal("oversized deliver dropped the host")
	}
	if _, err := n.moltenCall(context.Background(), "host", "begin", nil); err == nil {
		t.Fatal("host accepted begin")
	}
	if moltenUp(t, n, "host") {
		t.Fatal("host stayed up after begin")
	}
	wb := dialMolten(t, n, "workbench", key)
	defer wb.Close(websocket.StatusNormalClosure, "")
	if _, err := n.moltenCall(context.Background(), "workbench", "begin", nil); err == nil {
		t.Fatal("workbench accepted begin")
	}
	blob := logs.String()
	if !strings.Contains(blob, "engine") || !strings.Contains(blob, "session.deliver") {
		t.Fatal("refusal was not logged with role and op")
	}
	if strings.Contains(blob, "SHOULD-NOT-LOG") {
		t.Fatal("payload was logged")
	}
	st := statusOf(t, n)
	for _, role := range []string{"engine", "host", "workbench"} {
		if _, ok := st.MoltenLogin[role]; !ok {
			t.Fatalf("molten_login missing %s: %+v", role, st.MoltenLogin)
		}
	}
}

func TestMoltenLoginReplacesPending(t *testing.T) {
	n, _ := moltenNode(t)
	key := bytes.Repeat([]byte{0x17}, 32)
	writeMoltenKey(t, n, key)
	first := dialMolten(t, n, "engine", key)
	defer first.Close(websocket.StatusNormalClosure, "")
	errCh := make(chan error, 1)
	go func() {
		_, err := n.moltenCall(context.Background(), "engine", "begin", nil)
		errCh <- err
	}()
	waitForFrame(t, first)
	second := dialMolten(t, n, "engine", key)
	defer second.Close(websocket.StatusNormalClosure, "")
	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("begin on the replaced connection succeeded")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("begin on the old connection is still pending")
	}
	if !moltenUp(t, n, "engine") {
		t.Fatal("replacement connection is not current")
	}
	go answerBegin(t, second, "https://cursor.com/loginDeepControl?challenge=c&uuid=u&mode=login", "")
	link, err := n.moltenBegin(context.Background())
	if err != nil || !strings.Contains(link, "/loginDeepControl") {
		t.Fatalf("new begin %q %v", link, err)
	}
}

func TestMoltenLoginLinkAllowlist(t *testing.T) {
	n, logs := moltenNode(t)
	key := bytes.Repeat([]byte{0x18}, 32)
	writeMoltenKey(t, n, key)
	bad := "https://evil.example/loginDeepControl?challenge=c"
	ws := dialMolten(t, n, "engine", key)
	defer ws.Close(websocket.StatusNormalClosure, "")
	go answerBegin(t, ws, bad, "")
	if _, err := n.moltenBegin(context.Background()); err == nil || !strings.Contains(err.Error(), "主机不符") {
		t.Fatalf("bad host %v", err)
	}
	if strings.Contains(logs.String(), "evil.example") || strings.Contains(logs.String(), bad) {
		t.Fatal("refused link was logged")
	}
	ws.Close(websocket.StatusNormalClosure, "")
	waitMolten(t, n, "engine", false)
	ws2 := dialMolten(t, n, "engine", key)
	defer ws2.Close(websocket.StatusNormalClosure, "")
	go answerBegin(t, ws2, "https://cursor.com/elsewhere", "")
	if _, err := n.moltenBegin(context.Background()); err == nil || !strings.Contains(err.Error(), "路径不符") {
		t.Fatalf("bad path %v", err)
	}
	ws2.Close(websocket.StatusNormalClosure, "")
	waitMolten(t, n, "engine", false)
	good := "https://cursor.com/loginDeepControl?challenge=abc&uuid=u1&mode=login"
	ws3 := dialMolten(t, n, "engine", key)
	defer ws3.Close(websocket.StatusNormalClosure, "")
	go answerBegin(t, ws3, good, "")
	link, err := n.moltenBegin(context.Background())
	if err != nil || link != good {
		t.Fatalf("good link %q %v", link, err)
	}
	if strings.Contains(logs.String(), "loginDeepControl") || strings.Contains(logs.String(), "challenge=abc") {
		t.Fatal("accepted link was logged")
	}
}

func TestMoltenLoginKeyRotates(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("feature resign tests run on darwin")
	}
	script := &signScript{matches: 1}
	var stamped []byte
	sum := featureSum(featureEngineBody())
	feat := adapters.Feature{
		Name:  "molten-login",
		Files: []string{featureEngineRel},
		Builds: map[string]map[string]string{
			"3.32.24": {featureEngineRel: sum},
			"3.32.25": {featureEngineRel: sum},
		},
		Anchor: func(string, []byte) int { return 1 },
		Bind: func(url string, key []byte) {
			stamped = append([]byte(nil), key...)
		},
		Transform: func(rel string, original []byte) ([]byte, error) {
			if len(stamped) != 32 {
				return nil, errMoltenTestUnbound
			}
			return append(append([]byte{}, original...), stamped...), nil
		},
	}
	n, _, _, app := startFeatureNode(t, script.Run)
	n.setFeatureHooks(&featureHooks{
		catalog: func(string) []adapters.Feature { return []adapters.Feature{feat} },
		run:     script.Run,
		goos:    "darwin",
	})
	saveIdentity(t, n, fixtureIdentity, nil)
	callFeature(t, n, `{"name":"molten-login","on":true}`)
	first := readMoltenKey(t, n)
	if len(stamped) != 32 || !bytes.Equal(stamped, first) {
		t.Fatal("script key and key file diverged")
	}
	body := engineNow(t, app)
	orig := featureEngineBody()
	if len(body) != len(orig)+len(first) || !bytes.HasSuffix([]byte(body), first) {
		t.Fatal("engine was written without the key")
	}
	fi, err := os.Stat(n.cfg.MoltenLoginKeyPath())
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("key mode %v %v", fi, err)
	}
	held := dialMolten(t, n, "engine", first)
	defer held.Close(websocket.StatusNormalClosure, "")
	callFeature(t, n, `{"name":"molten-login","on":true}`)
	second := readMoltenKey(t, n)
	if bytes.Equal(first, second) {
		t.Fatal("explicit apply did not rotate the key")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var msg map[string]any
	if err := wsjson.Read(ctx, held, &msg); err == nil {
		t.Fatal("old connection survived rotation")
	}
	if moltenHello(t, n, first, "engine", adapters.MoltenLoginProtocol, false) {
		t.Fatal("old key still completes the handshake")
	}
	_ = dialMolten(t, n, "engine", second)
	callFeature(t, n, `{"name":"molten-login","on":false}`)
	if _, err := os.Stat(n.cfg.MoltenLoginKeyPath()); !os.IsNotExist(err) {
		t.Fatalf("key remains after both features are off: %v", err)
	}
}

const loginScriptRel = "molten/dist/engine/tether-molten-login.cjs"

// Turning the 扩展能力 switch off removes the login key and the engine
// script with the rest of the rebuild; the tick stays for later.
func TestExtensionOffDropsMoltenLoginKey(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("feature resign tests run on darwin")
	}
	script := &signScript{matches: 1}
	sum := featureSum(featureEngineBody())
	feat := adapters.Feature{
		Name:  "molten-login",
		Files: []string{featureEngineRel},
		Builds: map[string]map[string]string{
			"3.32.24": {featureEngineRel: sum},
			"3.32.25": {featureEngineRel: sum},
		},
		Anchor:   func(string, []byte) int { return 1 },
		Bind:     func(string, []byte) {},
		NewFiles: []adapters.NewFile{{Rel: loginScriptRel, Mode: 0o600}},
		Transform: func(rel string, original []byte) ([]byte, error) {
			if rel == loginScriptRel {
				return []byte("//fixture\n"), nil
			}
			return append(append([]byte{}, original...), []byte("/*fixture*/\n")...), nil
		},
	}
	n, _, _, app := startFeatureNode(t, script.Run)
	n.setFeatureHooks(&featureHooks{
		catalog: func(string) []adapters.Feature { return []adapters.Feature{feat} },
		run:     script.Run,
		goos:    "darwin",
	})
	saveIdentity(t, n, fixtureIdentity, nil)
	callFeature(t, n, `{"name":"molten-login","on":true}`)
	readMoltenKey(t, n)
	scriptPath := filepath.Join(app, filepath.FromSlash(loginScriptRel))
	if _, err := os.Stat(scriptPath); err != nil {
		t.Fatalf("engine script: %v", err)
	}
	callFeature(t, n, `{"name":"extension","on":false}`)
	if _, err := os.Stat(n.cfg.MoltenLoginKeyPath()); !os.IsNotExist(err) {
		t.Fatalf("key remains after the switch is off: %v", err)
	}
	if _, err := os.Stat(scriptPath); !os.IsNotExist(err) {
		t.Fatalf("engine script remains after the switch is off: %v", err)
	}
	if strings.Contains(engineNow(t, app), "/*fixture*/") {
		t.Fatal("engine still patched")
	}
	if f, _ := patchfile.Load(n.cfg.CursorPatchPath()); f.Extension || !f.Has("molten-login") {
		t.Fatalf("switch file %+v", f)
	}
}

// callFeature retries while checkAdapter holds patchMu. cursor.patch.feature
// uses TryLock and answers unavailable: busy; the product does not queue
// the write. A short retry waits for that check to drop the lock. The
// rotation itself is not changed.
func callFeature(t *testing.T, n *Node, args string) {
	t.Helper()
	const tries = 8
	var err error
	for range tries {
		_, err = call(t, n, "cursor.patch.feature", args)
		if err == nil {
			return
		}
		if code(err) != "unavailable" || !strings.Contains(err.Error(), "busy") {
			t.Fatal(err)
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal(err)
}

var errMoltenTestUnbound = errString("unbound")

type errString string

func (e errString) Error() string { return string(e) }

func moltenNode(t *testing.T) (*Node, *syncBuffer) {
	t.Helper()
	n, logs := startBridgeNodeLogs(t, func(c *config.Node) {
		c.Cursor.Version = "3.32.25"
	})
	return n, logs
}

func writeMoltenKey(t *testing.T, n *Node, key []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(n.cfg.MoltenLoginKeyPath()), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(n.cfg.MoltenLoginKeyPath(), []byte(hex.EncodeToString(key)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readMoltenKey(t *testing.T, n *Node) []byte {
	t.Helper()
	key, err := config.ReadKeyFile(n.cfg.MoltenLoginKeyPath())
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func moltenUp(t *testing.T, n *Node, role string) bool {
	t.Helper()
	return statusOf(t, n).MoltenLogin[role]
}

func statusOf(t *testing.T, n *Node) CursorStatus {
	t.Helper()
	got, err := call(t, n, "cursor.status", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	st, ok := got.(CursorStatus)
	if !ok {
		t.Fatalf("status %T", got)
	}
	return st
}

// openMolten dials a role and returns after admit. It does not call
// t.Fatal: a begin-timeout hook runs while moltenLoginMu is held.
func openMolten(t *testing.T, n *Node, role string, key []byte) (*websocket.Conn, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "ws://"+n.LocalAddr().String()+"/molten-login", nil)
	if err != nil {
		return nil, err
	}
	if err := greetMolten(ctx, ws, key, role); err != nil {
		ws.Close(websocket.StatusNormalClosure, "")
		return nil, err
	}
	t.Cleanup(func() { ws.Close(websocket.StatusNormalClosure, "") })
	return ws, nil
}

func greetMolten(ctx context.Context, ws *websocket.Conn, key []byte, role string) error {
	var chal struct {
		Challenge string `json:"challenge"`
		Proof     string `json:"proof"`
		Op        string `json:"op"`
	}
	if err := wsjson.Read(ctx, ws, &chal); err != nil {
		return err
	}
	if chal.Proof != "" || chal.Op != "" || len(chal.Challenge) != 64 {
		return errString("handshake challenge")
	}
	nonceRaw := make([]byte, 32)
	if _, err := rand.Read(nonceRaw); err != nil {
		return err
	}
	nonce := hex.EncodeToString(nonceRaw)
	sum := moltenlogin.ClientSum(key, adapters.MoltenLoginProtocol, role, chal.Challenge)
	if err := wsjson.Write(ctx, ws, map[string]any{
		"hmac": hex.EncodeToString(sum), "nonce": nonce,
		"protocol": adapters.MoltenLoginProtocol, "role": role,
	}); err != nil {
		return err
	}
	var proof struct {
		OK    bool   `json:"ok"`
		Proof string `json:"proof"`
		Op    string `json:"op"`
	}
	if err := wsjson.Read(ctx, ws, &proof); err != nil {
		return err
	}
	if proof.Op != "" || !proof.OK || proof.Proof == "" {
		return errString("handshake proof")
	}
	got, err := hex.DecodeString(proof.Proof)
	if err != nil || !hmac.Equal(got, moltenlogin.NodeSum(key, adapters.MoltenLoginProtocol, role, chal.Challenge, nonce)) {
		return errString("handshake proof")
	}
	if err := wsjson.Write(ctx, ws, map[string]any{"ok": true}); err != nil {
		return err
	}
	return nil
}

func dialMolten(t *testing.T, n *Node, role string, key []byte) *websocket.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "ws://"+n.LocalAddr().String()+"/molten-login", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ws.Close(websocket.StatusNormalClosure, "") })
	if !finishHello(t, ws, key, role, adapters.MoltenLoginProtocol, role, adapters.MoltenLoginProtocol) {
		t.Fatal("handshake")
	}
	waitMolten(t, n, role, true)
	return ws
}

func waitMolten(t *testing.T, n *Node, role string, up bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for moltenUp(t, n, role) != up && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if moltenUp(t, n, role) != up {
		t.Fatalf("role %s up=%v", role, moltenUp(t, n, role))
	}
}

// moltenHello reports whether the server sent a proof. claimRole is what the
// mac is computed over; when forge is false the mac is garbage.
func moltenHello(t *testing.T, n *Node, key []byte, role string, protocol int, real bool) bool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "ws://"+n.LocalAddr().String()+"/molten-login", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close(websocket.StatusNormalClosure, "")
	macRole, macProto := role, protocol
	if !real {
		key = bytes.Repeat([]byte{0x01}, 32)
	}
	return finishHello(t, ws, key, role, protocol, macRole, macProto)
}

func moltenHelloSwapped(t *testing.T, n *Node, key []byte, macRole, sentRole string) bool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "ws://"+n.LocalAddr().String()+"/molten-login", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close(websocket.StatusNormalClosure, "")
	return finishHello(t, ws, key, sentRole, adapters.MoltenLoginProtocol, macRole, adapters.MoltenLoginProtocol)
}

func finishHello(t *testing.T, ws *websocket.Conn, key []byte, role string, protocol int, macRole string, macProto int) bool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var chal struct {
		Challenge string `json:"challenge"`
		Proof     string `json:"proof"`
		Op        string `json:"op"`
	}
	if err := wsjson.Read(ctx, ws, &chal); err != nil {
		t.Fatal(err)
	}
	if chal.Proof != "" || chal.Op != "" || len(chal.Challenge) != 64 {
		t.Fatalf("first frame %+v", chal)
	}
	nonceRaw := make([]byte, 32)
	if _, err := rand.Read(nonceRaw); err != nil {
		t.Fatal(err)
	}
	sum := moltenlogin.ClientSum(key, macProto, macRole, chal.Challenge)
	if err := wsjson.Write(ctx, ws, map[string]any{
		"hmac": hex.EncodeToString(sum), "nonce": hex.EncodeToString(nonceRaw),
		"protocol": protocol, "role": role,
	}); err != nil {
		t.Fatal(err)
	}
	var proof struct {
		OK    bool   `json:"ok"`
		Proof string `json:"proof"`
		Op    string `json:"op"`
	}
	err := wsjson.Read(ctx, ws, &proof)
	if err != nil || proof.Proof == "" {
		return false
	}
	if proof.Op != "" || !proof.OK {
		t.Fatalf("proof frame %+v", proof)
	}
	got, err := hex.DecodeString(proof.Proof)
	if err != nil || !hmac.Equal(got, moltenlogin.NodeSum(key, protocol, role, chal.Challenge, hex.EncodeToString(nonceRaw))) {
		t.Fatal("server proof does not match the claimed role and protocol")
	}
	if err := wsjson.Write(ctx, ws, map[string]any{"ok": true}); err != nil {
		t.Fatal(err)
	}
	return true
}

func waitForFrame(t *testing.T, ws *websocket.Conn) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var msg map[string]any
	if err := wsjson.Read(ctx, ws, &msg); err != nil {
		t.Fatal(err)
	}
	if msg["op"] != "begin" {
		t.Fatalf("frame %v", msg["op"])
	}
}

func answerBegin(t *testing.T, ws *websocket.Conn, link, errText string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var msg struct {
		ID int    `json:"id"`
		Op string `json:"op"`
	}
	if err := wsjson.Read(ctx, ws, &msg); err != nil {
		return
	}
	body := map[string]any{"id": msg.ID, "op": "begin", "ok": errText == "", "url": link}
	if errText != "" {
		body["error"] = errText
		body["ok"] = false
	}
	_ = wsjson.Write(ctx, ws, body)
}

func answerMolten(t *testing.T, ws *websocket.Conn) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	for {
		var msg struct {
			ID int    `json:"id"`
			Op string `json:"op"`
		}
		if err := wsjson.Read(ctx, ws, &msg); err != nil {
			return
		}
		if msg.Op == "" {
			continue
		}
		_ = wsjson.Write(ctx, ws, map[string]any{"id": msg.ID, "op": msg.Op, "ok": true})
	}
}

func TestMoltenLoginFrameLimitDrops(t *testing.T) {
	n, _ := moltenNode(t)
	key := bytes.Repeat([]byte{0x44}, 32)
	writeMoltenKey(t, n, key)
	ws := dialMolten(t, n, "engine", key)
	defer ws.Close(websocket.StatusNormalClosure, "")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	big := bytes.Repeat([]byte("a"), 70<<10)
	_ = ws.Write(ctx, websocket.MessageText, big)
	deadline := time.Now().Add(2 * time.Second)
	for moltenUp(t, n, "engine") && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if moltenUp(t, n, "engine") {
		t.Fatal("oversized frame left the connection up")
	}
}

// moltenEngScript is the engine side of a molten login: it records each op
// and answers begin with the current link and state with the current pending.
// beginErr and cancelErr stand in for a refusal. stateErr is a bad poll
// (login.cjs sends pending only); the watch should keep waiting.
type moltenEngScript struct {
	mu        sync.Mutex
	ops       []string
	link      string
	pending   bool
	beginErr  string
	cancelErr string
	stateErr  string
	hang      string // "begin" or "state": record the op and do not answer
}

func (e *moltenEngScript) setLink(link string) {
	e.mu.Lock()
	e.link = link
	e.mu.Unlock()
}

func (e *moltenEngScript) setPending(v bool) {
	e.mu.Lock()
	e.pending = v
	e.mu.Unlock()
}

func (e *moltenEngScript) setBeginErr(v string) {
	e.mu.Lock()
	e.beginErr = v
	e.mu.Unlock()
}

func (e *moltenEngScript) setCancelErr(v string) {
	e.mu.Lock()
	e.cancelErr = v
	e.mu.Unlock()
}

func (e *moltenEngScript) setStateErr(v string) {
	e.mu.Lock()
	e.stateErr = v
	e.mu.Unlock()
}

func (e *moltenEngScript) setHang(op string) {
	e.mu.Lock()
	e.hang = op
	e.mu.Unlock()
}

func (e *moltenEngScript) count(op string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := 0
	for _, o := range e.ops {
		if o == op {
			n++
		}
	}
	return n
}

func (e *moltenEngScript) has(op string) bool {
	return e.count(op) > 0
}

func (e *moltenEngScript) opsOf() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.ops...)
}

func (e *moltenEngScript) serve(ws *websocket.Conn) {
	for {
		var msg struct {
			ID int    `json:"id"`
			Op string `json:"op"`
		}
		if err := wsjson.Read(context.Background(), ws, &msg); err != nil {
			return
		}
		if msg.Op == "" {
			continue
		}
		e.mu.Lock()
		e.ops = append(e.ops, msg.Op)
		link, pending := e.link, e.pending
		beginErr, cancelErr, stateErr := e.beginErr, e.cancelErr, e.stateErr
		hang := e.hang
		e.mu.Unlock()
		if msg.Op == hang && (hang == "begin" || hang == "state") {
			return
		}
		// begin and cancel carry ok, the same as login.cjs. state sends pending only.
		body := map[string]any{"id": msg.ID, "op": msg.Op}
		switch msg.Op {
		case "begin":
			if beginErr != "" {
				body["ok"] = false
				body["error"] = beginErr
			} else {
				body["ok"] = true
				body["url"] = link
			}
		case "cancel":
			if cancelErr != "" {
				body["ok"] = false
				body["error"] = cancelErr
			} else {
				body["ok"] = true
			}
		case "state":
			if stateErr != "" {
				body["error"] = stateErr
			} else {
				body["pending"] = pending
			}
		default:
			body["ok"] = true
		}
		if err := wsjson.Write(context.Background(), ws, body); err != nil {
			return
		}
	}
}
