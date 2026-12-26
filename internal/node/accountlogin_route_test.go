package node

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/accounts"
	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/cursor/molten"
	"github.com/Miks221/tether-public/internal/cursoracct"
	"github.com/Miks221/tether-public/internal/cursorhold"
	"github.com/Miks221/tether-public/internal/protocol"
)

func pinVersion(v string) func(*config.Node) {
	return func(c *config.Node) { c.Cursor.Version = v }
}

// scriptLauncher is a Cursor process the login tests own. It never starts
// a real Cursor.
type scriptLauncher struct {
	mu       sync.Mutex
	running  bool
	opened   []string
	nRestart int
}

func (s *scriptLauncher) Find() (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.running, nil
}

func (s *scriptLauncher) OpenURL(_ context.Context, u string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.opened = append(s.opened, u)
	return nil
}

func (s *scriptLauncher) RestartWith(_ context.Context, between func() error) error {
	s.mu.Lock()
	s.nRestart++
	s.running = false
	s.mu.Unlock()
	err := between()
	s.mu.Lock()
	s.running = true
	s.mu.Unlock()
	return err
}

func (s *scriptLauncher) restarts() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.nRestart
}

func (s *scriptLauncher) urls() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.opened...)
}

func (s *scriptLauncher) setRunning(v bool) {
	s.mu.Lock()
	s.running = v
	s.mu.Unlock()
}

type loginAns struct {
	LoginID string            `json:"login_id"`
	URL     string            `json:"url"`
	Via     string            `json:"via"`
	Switch  string            `json:"switch"`
	State   string            `json:"state"`
	Reason  string            `json:"reason"`
	Error   string            `json:"error"`
	Result  accounts.Switched `json:"result"`
}

func asLogin(t *testing.T, raw any) loginAns {
	t.Helper()
	b, err := json.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	var a loginAns
	if json.Unmarshal(b, &a) != nil {
		t.Fatalf("answer: %s", b)
	}
	return a
}

func startLogin(t *testing.T, n *Node, args string) loginAns {
	t.Helper()
	raw, err := call(t, n, string(capability.AccountLogin), args)
	if err != nil {
		t.Fatal(err)
	}
	return asLogin(t, raw)
}

func waitLogin(t *testing.T, n *Node, id string, wait time.Duration) loginAns {
	t.Helper()
	raw, err := call(t, n, string(capability.AccountLogin), fmt.Sprintf(`{"login_id":%q,"wait_ms":%d}`, id, wait.Milliseconds()))
	if err != nil {
		t.Fatal(err)
	}
	return asLogin(t, raw)
}

func cursorLoginServer(t *testing.T, access, refresh, email string, approved *atomic.Bool) *httptest.Server {
	t.Helper()
	return cursorLoginServerHook(t, access, refresh, email, approved, nil)
}

func cursorLoginServerHook(t *testing.T, access, refresh, email string, approved *atomic.Bool, onCheck func()) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/auth/poll":
			if approved != nil && !approved.Load() {
				http.NotFound(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"accessToken": access, "refreshToken": refresh})
		case "/auth/full_stripe_profile":
			if onCheck != nil {
				onCheck()
			}
			_, _ = w.Write([]byte(`{"membershipType":"pro"}`))
		case "/aiserver.v1.AuthService/GetEmail":
			_, _ = w.Write([]byte(`{"email":"` + email + `"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func fastCursorWeb(srv *httptest.Server) *cursoracct.Client {
	return &cursoracct.Client{EP: cursoracct.Endpoints{Web: "https://cursor.example", API: srv.URL},
		Sleep: func(ctx context.Context, _ time.Duration) error { return ctx.Err() }}
}

func pinRunning(t *testing.T, n *Node, version string, running bool) *scriptLauncher {
	t.Helper()
	// Watchers copy cfg after Start. Writing Version again is a race; a test
	// that needs one sets it in the config before the node starts.
	if n.cfg.Cursor.Version != version {
		n.cfg.Cursor.Version = version
	}
	l := &scriptLauncher{running: running}
	n.loginLauncher = l
	return l
}

func initPool(t *testing.T, n *Node) {
	t.Helper()
	if _, err := accounts.New(n.cfg).Pool.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func putCursor(t *testing.T, n *Node, sub, email string) string {
	t.Helper()
	initPool(t, n)
	access, refresh := sessionJWT(sub), sessionJWT(sub)+"r"
	srv := cursorLoginServer(t, access, refresh, email, nil)
	s := accounts.New(n.cfg)
	s.Web = fastCursorWeb(srv)
	added, err := s.AddCursor(context.Background(), cursoracct.Session{AccessToken: access, RefreshToken: refresh}, "test", "")
	if err != nil || len(added.Entries) != 1 || added.Entries[0].Email != email {
		t.Fatalf("pool: %+v %v", added, err)
	}
	return added.Entries[0].ID
}

func writeRows(t *testing.T, path string, rows map[string]string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	h, err := sql.Open("sqlite", db.WriteDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if _, err := h.Exec(`CREATE TABLE IF NOT EXISTS ItemTable (key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB)`); err != nil {
		t.Fatal(err)
	}
	for k, v := range rows {
		if _, err := h.Exec(`INSERT OR REPLACE INTO ItemTable(key, value) VALUES (?, ?)`, k, v); err != nil {
			t.Fatal(err)
		}
	}
}

func itemValue(t *testing.T, path, key string) string {
	t.Helper()
	h, err := sql.Open("sqlite", db.WriteDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	var v string
	if err := h.QueryRow(`SELECT CAST(value AS TEXT) FROM ItemTable WHERE key = ?`, key).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func replyLink(t *testing.T, n *Node, link string, pending *atomic.Bool) {
	t.Helper()
	fb := sideWindow(t, n, 1)
	fb.mu.Lock()
	fb.reply = func(op string, _ json.RawMessage) (any, string) {
		switch op {
		case "login_link":
			return map[string]string{"url": link}, ""
		case "login_state":
			return map[string]bool{"pending": pending.Load()}, ""
		}
		return map[string]bool{"done": true}, ""
	}
	fb.mu.Unlock()
	waitFor(t, 5*time.Second, func() bool { return len(n.br.list()) == 1 })
}

func TestLoginRouteBridge(t *testing.T) {
	n, _ := startBridgeNodeLogs(t, pinVersion("3.32.25"))
	n.loginEvery = 20 * time.Millisecond
	writeSignin(t, n.cfg.Cursor.StateDB, "auth0|user_old", "old@example.com", "r-old")
	const link = "https://cursor.com/loginDeepControl?challenge=c&uuid=u&mode=login"
	var pending atomic.Bool
	pending.Store(true)
	replyLink(t, n, link, &pending)
	got := startLogin(t, n, `{}`)
	if got.URL != link || got.Via != "cursor" || got.Switch != "self" || got.State != "pending" {
		t.Fatalf("bridge route: %+v", got)
	}
}

func TestLoginRouteMoltenRestart(t *testing.T) {
	n, _ := newTestNode(t)
	pinRunning(t, n, "3.32.25", true)
	n.setMoltenSurface(molten.SurfaceMolten)
	if n.moltenSurface() != molten.SurfaceMolten {
		t.Fatalf("surface %s", n.moltenSurface())
	}
	initPool(t, n)
	n.loginWeb = fastCursorWeb(cursorLoginServer(t, sessionJWT("auth0|user_m"), sessionJWT("auth0|user_m")+"r", "m@example.com", nil))
	got := startLogin(t, n, `{}`)
	if got.Via != "tether" || got.Switch != "restart" || got.Via == "molten" || got.Switch == "hot" || got.Switch == "self" {
		t.Fatalf("molten without an engine: %+v", got)
	}
	if !strings.Contains(got.URL, "/loginDeepControl?") {
		t.Fatalf("url: %s", got.URL)
	}
}

func TestLoginRouteXAIRefused(t *testing.T) {
	n, logs := startBridgeNodeLogs(t)
	fb := sideWindow(t, n, 1)
	fb.mu.Lock()
	fb.reply = func(op string, _ json.RawMessage) (any, string) {
		if op == "login_link" {
			return nil, "refused: xai sign-in"
		}
		return map[string]bool{"done": true}, ""
	}
	fb.mu.Unlock()
	waitFor(t, 5*time.Second, func() bool { return len(n.br.list()) == 1 })
	initPool(t, n)
	_, err := call(t, n, string(capability.AccountLogin), `{}`)
	if code(err) != protocol.CodeUnavailable || !strings.Contains(err.Error(), "xAI") || strings.Contains(err.Error(), "http") {
		t.Fatalf("xai: %v", err)
	}
	if strings.Contains(logs.String(), "loginDeepControl") {
		t.Fatal("xAI refusal fell back to a web link")
	}
}

func TestLoginNeverHot(t *testing.T) {
	n, _ := newTestNode(t)
	l := pinRunning(t, n, "3.23.12", true)
	initPool(t, n)
	sub := "auth0|user_hot"
	access, refresh := sessionJWT(sub), sessionJWT(sub)+"r"
	var approved atomic.Bool
	n.loginWeb = fastCursorWeb(cursorLoginServer(t, access, refresh, "hot@example.com", &approved))
	writeSignin(t, n.cfg.Cursor.StateDB, "auth0|user_old", "old@example.com", "r-old-hot-value")
	got := startLogin(t, n, `{}`)
	if got.Via != "tether" || got.Switch != "restart" || got.Switch == "hot" {
		t.Fatalf("start: %+v", got)
	}
	approved.Store(true)
	r := waitLogin(t, n, got.LoginID, 10*time.Second)
	if r.State != "done" || len(r.Result.Targets) != 1 || r.Result.Targets[0].Method != "restart" {
		t.Fatalf("result: %+v", r)
	}
	if len(l.urls()) != 0 || l.restarts() != 1 {
		t.Fatalf("urls %d restarts %d", len(l.urls()), l.restarts())
	}
}

func TestLoginRestartBusy(t *testing.T) {
	n, _ := newTestNode(t)
	l := pinRunning(t, n, "3.32.25", true)
	initPool(t, n)
	sub := "auth0|user_busy"
	access, refresh := sessionJWT(sub), sessionJWT(sub)+"r"
	var approved atomic.Bool
	n.loginWeb = fastCursorWeb(cursorLoginServer(t, access, refresh, "busy@example.com", &approved))
	writeSignin(t, n.cfg.Cursor.StateDB, "auth0|user_old", "old@example.com", "r-busy-old-value")
	n.mu.Lock()
	n.generating["c"] = true
	n.mu.Unlock()
	got := startLogin(t, n, `{}`)
	if got.Switch != "restart" || got.Via != "tether" {
		t.Fatalf("start: %+v", got)
	}
	approved.Store(true)
	r := waitLogin(t, n, got.LoginID, 10*time.Second)
	if r.State != "failed" || r.Reason != "busy" {
		t.Fatalf("busy: %+v", r)
	}
	if l.restarts() != 0 || len(l.urls()) != 0 {
		t.Fatalf("restarted while busy: %d urls %d", l.restarts(), len(l.urls()))
	}
	if itemValue(t, n.cfg.Cursor.StateDB, "cursorAuth/refreshToken") != "r-busy-old-value" {
		t.Fatal("desktop changed while busy")
	}
}

func TestLoginRestartIdle(t *testing.T) {
	n, _ := newTestNode(t)
	l := pinRunning(t, n, "3.32.25", true)
	initPool(t, n)
	sub := "auth0|user_idle"
	access, refresh := sessionJWT(sub), sessionJWT(sub)+"r"
	var approved atomic.Bool
	n.loginWeb = fastCursorWeb(cursorLoginServer(t, access, refresh, "idle@example.com", &approved))
	writeSignin(t, n.cfg.Cursor.StateDB, "auth0|user_old", "old@example.com", "r-idle-old-value")
	got := startLogin(t, n, `{}`)
	if got.Via != "tether" || got.Switch != "restart" {
		t.Fatalf("start: %+v", got)
	}
	approved.Store(true)
	r := waitLogin(t, n, got.LoginID, 10*time.Second)
	if r.State != "done" || r.Result.Entry.Email != "idle@example.com" || len(r.Result.Targets) != 1 || r.Result.Targets[0].Method != "restart" {
		t.Fatalf("idle: %+v", r)
	}
	if l.restarts() != 1 || len(l.urls()) != 0 {
		t.Fatalf("restarts %d urls %d", l.restarts(), len(l.urls()))
	}
	if itemValue(t, n.cfg.Cursor.StateDB, "cursorAuth/refreshToken") != refresh {
		t.Fatal("restart did not write the new refresh token")
	}
}

func TestWindowLoginEncryptedDone(t *testing.T) {
	n, _ := startBridgeNodeLogs(t, pinVersion("3.32.25"))
	n.loginEvery = 20 * time.Millisecond
	sh := cursoracct.ShapeFor("3.32.25")
	if sh.EncryptedPrefix == "" || len(sh.IdentityKeys) != 1 || sh.SubjectPrefix == "" {
		t.Fatal("shape")
	}
	const link = "https://cursor.com/loginDeepControl?challenge=enc&uuid=enc&mode=login"
	var pending atomic.Bool
	pending.Store(true)
	replyLink(t, n, link, &pending)
	writeRows(t, n.cfg.Cursor.StateDB, map[string]string{
		"cursorAuth/accessToken":  sh.EncryptedPrefix + "a-old",
		"cursorAuth/refreshToken": sh.EncryptedPrefix + "r-old",
		"cursorAuth/cachedEmail":  "old@example.com",
		sh.IdentityKeys[0]:        sh.SubjectPrefix + "old",
	})
	got := startLogin(t, n, `{}`)
	if got.Via != "cursor" || got.Switch != "self" {
		t.Fatalf("start: %+v", got)
	}
	writeRows(t, n.cfg.Cursor.StateDB, map[string]string{
		"cursorAuth/accessToken":  sh.EncryptedPrefix + "a-new",
		"cursorAuth/refreshToken": sh.EncryptedPrefix + "r-new",
		"cursorAuth/cachedEmail":  "new@example.com",
		sh.IdentityKeys[0]:        sh.SubjectPrefix + "new",
	})
	r := waitLogin(t, n, got.LoginID, 5*time.Second)
	if r.State != "done" || r.Switch != "self" || r.Result.Entry.Email != "new@example.com" || r.Result.Targets[0].Method != "cursor-link" {
		t.Fatalf("encrypted: %+v", r)
	}
}

func TestLoginExpectMismatch(t *testing.T) {
	n, logs := startBridgeNodeLogs(t, pinVersion("3.32.25"))
	n.loginEvery = 20 * time.Millisecond
	const (
		link = "https://cursor.com/loginDeepControl?challenge=mm&uuid=mm&mode=login"
		oldE = "old@example.com"
		newE = "new@example.com"
	)
	var pending atomic.Bool
	pending.Store(true)
	replyLink(t, n, link, &pending)
	writeSignin(t, n.cfg.Cursor.StateDB, "auth0|user_old", oldE, "r-old")
	inbox := newPushInbox(t)
	phone := pairConfirmDevice(t, n, capability.DefaultSet())
	pushTo(t, n, inbox, inbox.sub(phone.Device, "/p"))
	got := startLogin(t, n, `{"expect":"`+oldE+`"}`)
	if got.Switch != "self" || got.Via != "cursor" {
		t.Fatalf("start: %+v", got)
	}
	writeSignin(t, n.cfg.Cursor.StateDB, "auth0|user_new", newE, "r-new")
	before := itemValue(t, n.cfg.Cursor.StateDB, "cursorAuth/refreshToken")
	r := waitLogin(t, n, got.LoginID, 5*time.Second)
	if r.State != "failed" || r.Reason != "mismatch" || !strings.Contains(r.Error, "桌面已是批准者的号") || !strings.Contains(r.Error, "换到的不是预期账号") {
		t.Fatalf("mismatch: %+v", r)
	}
	if itemValue(t, n.cfg.Cursor.StateDB, "cursorAuth/refreshToken") != before {
		t.Fatal("mismatch rewrote the desktop")
	}
	pushes := inbox.waitPushes(t, 1)
	b, _ := json.Marshal(pushes[0].msg)
	if pushes[0].msg.Reason != "account" || pushes[0].msg.Type != "error" || pushes[0].msg.Title != "换到的不是预期账号" || strings.Contains(string(b), oldE) || strings.Contains(string(b), newE) {
		t.Fatalf("push: %s", b)
	}
	if strings.Contains(logs.String(), oldE) || strings.Contains(logs.String(), newE) || strings.Contains(logs.String(), link) {
		t.Fatal("email or link in the log")
	}
}

func TestLoginExpectStaleEmail(t *testing.T) {
	n, _ := startBridgeNodeLogs(t, pinVersion("3.32.25"))
	n.loginEvery = 20 * time.Millisecond
	n.loginGrace = 40 * time.Millisecond
	const link = "https://cursor.com/loginDeepControl?challenge=stale&uuid=stale&mode=login"
	var pending atomic.Bool
	pending.Store(true)
	replyLink(t, n, link, &pending)
	writeSignin(t, n.cfg.Cursor.StateDB, "auth0|user_old", "old@example.com", "r-stale-old")
	got := startLogin(t, n, `{"expect":"new@example.com"}`)
	if got.Switch != "self" {
		t.Fatalf("start: %+v", got)
	}
	writeSignin(t, n.cfg.Cursor.StateDB, "auth0|user_new", "old@example.com", "r-stale-new")
	r := waitLogin(t, n, got.LoginID, 2*time.Second)
	if r.State != "failed" || r.Reason == "mismatch" || r.State == "done" || strings.Contains(r.Error, "old@example.com") {
		t.Fatalf("stale: %+v", r)
	}
}

func TestLoginIdentityKeyAloneNotDone(t *testing.T) {
	n, _ := startBridgeNodeLogs(t, pinVersion("3.32.25"))
	n.loginEvery = 20 * time.Millisecond
	sh := cursoracct.ShapeFor("3.32.25")
	const link = "https://cursor.com/loginDeepControl?challenge=id&uuid=id&mode=login"
	var pending atomic.Bool
	pending.Store(true)
	replyLink(t, n, link, &pending)
	refresh := sh.EncryptedPrefix + "r-same"
	writeRows(t, n.cfg.Cursor.StateDB, map[string]string{
		"cursorAuth/accessToken":  sh.EncryptedPrefix + "a-one",
		"cursorAuth/refreshToken": refresh,
		"cursorAuth/cachedEmail":  "one@example.com",
		sh.IdentityKeys[0]:        sh.SubjectPrefix + "one",
	})
	got := startLogin(t, n, `{}`)
	writeRows(t, n.cfg.Cursor.StateDB, map[string]string{
		"cursorAuth/accessToken":  sh.EncryptedPrefix + "a-two",
		"cursorAuth/refreshToken": refresh,
		"cursorAuth/cachedEmail":  "two@example.com",
		sh.IdentityKeys[0]:        sh.SubjectPrefix + "two",
	})
	r := waitLogin(t, n, got.LoginID, 800*time.Millisecond)
	if r.State == "done" {
		t.Fatalf("identity key alone finished the login: %+v", r)
	}
}

func TestAccountSwitchNeedsRestart(t *testing.T) {
	n, _ := newTestNode(t)
	l := pinRunning(t, n, "3.32.25", true)
	id := putCursor(t, n, "auth0|user_pool", "pool@example.com")
	writeSignin(t, n.cfg.Cursor.StateDB, "auth0|user_desk", "desk@example.com", "r-desk-stays")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	start := time.Now()
	_, err := n.Do(ctx, Caller{}, string(capability.AccountSwitch), json.RawMessage(`{"key":"`+id+`","app":"cursor"}`))
	if time.Since(start) > 2*time.Second || code(err) != protocol.CodeUnavailable || !strings.Contains(err.Error(), "needs-restart") {
		t.Fatalf("switch: %v after %s", err, time.Since(start))
	}
	if l.restarts() != 0 || len(l.urls()) != 0 {
		t.Fatalf("switch restarted or opened a link: %d %d", l.restarts(), len(l.urls()))
	}
	if itemValue(t, n.cfg.Cursor.StateDB, "cursorAuth/refreshToken") != "r-desk-stays" {
		t.Fatal("desktop changed")
	}
}

func TestLoginLinkHostAllowlist(t *testing.T) {
	n, logs := startBridgeNodeLogs(t, pinVersion("3.32.25"))
	sh := cursoracct.ShapeFor("3.32.25")
	if sh.LoginHost != "cursor.com" || sh.LoginPath != "/loginDeepControl" {
		t.Fatalf("allowlist pin: host %q path %q", sh.LoginHost, sh.LoginPath)
	}
	fb := sideWindow(t, n, 1)
	var url string
	fb.mu.Lock()
	fb.reply = func(op string, _ json.RawMessage) (any, string) {
		if op == "login_link" {
			return map[string]string{"url": url}, ""
		}
		return map[string]bool{"pending": true}, ""
	}
	fb.mu.Unlock()
	waitFor(t, 5*time.Second, func() bool { return len(n.br.list()) == 1 })
	bad := []struct{ raw, reason, secret string }{
		{"https://evil.example/loginDeepControl?x=1", "主机不符", "evil.example"},
		{"https://user:pw@cursor.com/loginDeepControl?x=1", "主机不符", "user:pw"},
		{"https://cursor.com/settings?x=secretpath", "路径不符", "secretpath"},
		{"https://cursor.com/loginDeepControl?x=1\nb", "路径不符", "loginDeepControl?x=1"},
		{"https://cursor.com/loginDeepControlXYZ?x=pathbypass1", "路径不符", "pathbypass1"},
		{"https://cursor.com/loginDeepControl/../settings?x=pathbypass2", "路径不符", "pathbypass2"},
		{"https://cursor.com/loginDeepControl/%2e%2e/settings?x=pathbypass3", "路径不符", "pathbypass3"},
		{"https://cursor.com/loginDeepControl%2f%2e%2e%2fsettings?x=pathbypass4", "路径不符", "pathbypass4"},
		{"https://cursor.com/loginDeepControl\\..\\settings?x=pathbypass5", "路径不符", "pathbypass5"},
	}
	for _, c := range bad {
		url = c.raw
		_, err := call(t, n, string(capability.AccountLogin), `{}`)
		if err == nil || strings.Contains(err.Error(), c.secret) || strings.Contains(err.Error(), c.raw) {
			t.Fatalf("bad link %s: %v", c.reason, err)
		}
		if !strings.Contains(logs.String(), c.reason) || strings.Contains(logs.String(), c.secret) {
			t.Fatalf("log for %s: %s", c.reason, logs.String())
		}
	}
	const good = "https://cursor.com/loginDeepControl?challenge=ok"
	url = good
	initPool(t, n)
	got := startLogin(t, n, `{}`)
	if got.URL != good || got.Via != "cursor" || got.Switch != "self" {
		t.Fatalf("good: %+v", got)
	}
	url = "https://cursor.com:443/loginDeepControl?challenge=port"
	got = startLogin(t, n, `{}`)
	if got.URL != url || got.Switch != "self" {
		t.Fatalf("port 443: %+v", got)
	}
	if strings.Contains(logs.String(), good) || strings.Contains(logs.String(), "challenge=port") || strings.Contains(logs.String(), "evil.example") {
		t.Fatal("a login link was logged")
	}
}

func TestLoginLogsNoLink(t *testing.T) {
	n, logs := startBridgeNodeLogs(t, pinVersion("3.32.25"))
	n.loginEvery = 20 * time.Millisecond
	const link = "https://cursor.com/loginDeepControl?challenge=logsecret&uuid=loguuid&mode=login"
	var pending atomic.Bool
	pending.Store(true)
	replyLink(t, n, link, &pending)
	writeSignin(t, n.cfg.Cursor.StateDB, "auth0|user_old", "old@example.com", "r-log-old")
	got := startLogin(t, n, `{}`)
	if got.Switch != "self" {
		t.Fatalf("start: %+v", got)
	}
	writeSignin(t, n.cfg.Cursor.StateDB, "auth0|user_new", "new@example.com", "r-log-new")
	r := waitLogin(t, n, got.LoginID, 5*time.Second)
	if r.State != "done" {
		t.Fatalf("done: %+v", r)
	}
	text := logs.String()
	if !strings.Contains(text, `"switch":"self"`) || !strings.Contains(text, `"via":"cursor"`) {
		t.Fatalf("log missing route: %s", text)
	}
	for _, s := range []string{"loginDeepControl", "logsecret", "loguuid", "r-log-old", "r-log-new", sessionJWT("auth0|user_new")} {
		if strings.Contains(text, s) {
			t.Fatalf("%q reached the log", s)
		}
	}
	if n.Events != nil {
		for _, ev := range n.Events.Recent("", 40) {
			b, _ := json.Marshal(ev)
			if strings.Contains(string(b), "loginDeepControl") || strings.Contains(string(b), "logsecret") {
				t.Fatalf("event has the link: %s", b)
			}
		}
	}
}

func TestWindowLoginSameEmailNotDone(t *testing.T) {
	n, _ := startBridgeNodeLogs(t, pinVersion("3.32.25"))
	n.loginEvery = 15 * time.Millisecond
	n.loginGrace = 40 * time.Millisecond
	const link = "https://cursor.com/loginDeepControl?challenge=same&uuid=same&mode=login"
	var pending atomic.Bool
	pending.Store(true)
	replyLink(t, n, link, &pending)
	writeSignin(t, n.cfg.Cursor.StateDB, "auth0|user_same", "same@example.com", "r-same-old")
	got := startLogin(t, n, `{"expect":"same@example.com"}`)
	if got.Via != "cursor" || got.Switch != "self" {
		t.Fatalf("start: %+v", got)
	}
	writeSignin(t, n.cfg.Cursor.StateDB, "auth0|user_same", "same@example.com", "r-same-new")
	pending.Store(false)
	r := waitLogin(t, n, got.LoginID, 2*time.Second)
	if r.State != "failed" || r.Reason == "mismatch" || r.Error != "Cursor 缓存邮箱要变成另一个账号，这次登录才算完成" || strings.Contains(r.Error, "same@example.com") {
		t.Fatalf("same email: %+v", r)
	}
}

func TestWindowLoginBlankEmailWaits(t *testing.T) {
	n, _ := startBridgeNodeLogs(t, pinVersion("3.32.25"))
	n.loginEvery = 15 * time.Millisecond
	n.loginGrace = time.Second
	const link = "https://cursor.com/loginDeepControl?challenge=blank&uuid=blank&mode=login"
	var pending atomic.Bool
	pending.Store(true)
	replyLink(t, n, link, &pending)
	writeSignin(t, n.cfg.Cursor.StateDB, "auth0|user_old", "", "r-blank-old")
	got := startLogin(t, n, `{"expect":"new@example.com"}`)
	writeSignin(t, n.cfg.Cursor.StateDB, "auth0|user_new", "", "r-blank-new")
	time.Sleep(80 * time.Millisecond)
	early := waitLogin(t, n, got.LoginID, 0)
	if early.State != "pending" || early.Reason == "mismatch" {
		t.Fatalf("judged before the email: %+v", early)
	}
	writeSignin(t, n.cfg.Cursor.StateDB, "auth0|user_new", "new@example.com", "r-blank-new")
	r := waitLogin(t, n, got.LoginID, 2*time.Second)
	if r.State != "done" || r.Result.Entry.Email != "new@example.com" || r.Reason == "mismatch" {
		t.Fatalf("after email: %+v", r)
	}
}

func TestWindowLoginBlankEmailTimesOut(t *testing.T) {
	n, _ := startBridgeNodeLogs(t, pinVersion("3.32.25"))
	n.loginEvery = 15 * time.Millisecond
	n.loginGrace = 40 * time.Millisecond
	const link = "https://cursor.com/loginDeepControl?challenge=gone&uuid=gone&mode=login"
	var pending atomic.Bool
	pending.Store(true)
	replyLink(t, n, link, &pending)
	writeSignin(t, n.cfg.Cursor.StateDB, "auth0|user_old", "", "r-gone-old")
	got := startLogin(t, n, `{"expect":"new@example.com"}`)
	writeSignin(t, n.cfg.Cursor.StateDB, "auth0|user_new", "", "r-gone-new")
	r := waitLogin(t, n, got.LoginID, 2*time.Second)
	if r.State != "failed" || r.Reason == "mismatch" || r.Error != "没等到新账号邮箱" || strings.Contains(r.Error, "@") {
		t.Fatalf("blank email: %+v", r)
	}
}

func TestLoginEmptyAllowlistFallsBack(t *testing.T) {
	for _, ver := range []string{"3.23.12", "9.9.9"} {
		t.Run(ver, func(t *testing.T) {
			n, logs := startBridgeNodeLogs(t, pinVersion(ver))
			const bridge = "https://anywhere.example/not-a-login?k=emptyshape"
			var pending atomic.Bool
			pending.Store(true)
			replyLink(t, n, bridge, &pending)
			initPool(t, n)
			n.loginWeb = fastCursorWeb(cursorLoginServer(t, sessionJWT("auth0|user_fb"), sessionJWT("auth0|user_fb")+"r", "fb@example.com", nil))
			got := startLogin(t, n, `{}`)
			if got.Via != "tether" || got.Switch == "self" || strings.Contains(got.URL, "emptyshape") || strings.Contains(got.URL, "anywhere.example") {
				t.Fatalf("fallback: %+v", got)
			}
			if !strings.Contains(logs.String(), "主机不符") || strings.Contains(logs.String(), "emptyshape") || strings.Contains(logs.String(), "anywhere.example") {
				t.Fatalf("log: %s", logs.String())
			}
		})
	}
}

func TestLoginWriteRestartsWhenCursorStarts(t *testing.T) {
	for _, ver := range []string{"3.23.12", "3.32.24"} {
		t.Run(ver, func(t *testing.T) {
			n, _ := newTestNode(t)
			l := pinRunning(t, n, ver, false)
			initPool(t, n)
			sub := "auth0|user_late"
			access, refresh := sessionJWT(sub), sessionJWT(sub)+"r"
			var approved atomic.Bool
			n.loginWeb = fastCursorWeb(cursorLoginServer(t, access, refresh, "late@example.com", &approved))
			writeSignin(t, n.cfg.Cursor.StateDB, "auth0|user_old", "old@example.com", "r-late-old")
			got := startLogin(t, n, `{}`)
			if got.Via != "tether" || got.Switch != "cold" {
				t.Fatalf("start: %+v", got)
			}
			l.setRunning(true)
			approved.Store(true)
			r := waitLogin(t, n, got.LoginID, 10*time.Second)
			if r.State != "done" || len(r.Result.Targets) != 1 || r.Result.Targets[0].Method != "restart" {
				t.Fatalf("write: %+v", r)
			}
			if len(l.urls()) != 0 || l.restarts() != 1 {
				t.Fatalf("restarts %d urls %v", l.restarts(), l.urls())
			}
		})
	}
}

func TestLoginHoldReason(t *testing.T) {
	n, _ := newTestNode(t)
	pinRunning(t, n, "3.32.25", false)
	initPool(t, n)
	sub := "auth0|user_hold"
	access, refresh := sessionJWT(sub), sessionJWT(sub)+"r"
	var approved atomic.Bool
	n.loginWeb = fastCursorWeb(cursorLoginServer(t, access, refresh, "hold@example.com", &approved))
	writeSignin(t, n.cfg.Cursor.StateDB, "auth0|user_old", "old@example.com", "r-hold-old")
	got := startLogin(t, n, `{}`)
	if got.State != "pending" || got.Via != "tether" {
		t.Fatalf("start: %+v", got)
	}
	h, err := cursorhold.New(n.now(), time.Hour, "db-maintenance")
	if err != nil {
		t.Fatal(err)
	}
	n.mu.Lock()
	n.cursorHold = h
	n.mu.Unlock()
	approved.Store(true)
	r := waitLogin(t, n, got.LoginID, 10*time.Second)
	if r.State != "failed" || r.Reason != "unavailable" || !strings.Contains(r.Error, "db-maintenance") {
		t.Fatalf("hold: %+v", r)
	}
	view, err := n.accounts().List(context.Background(), "cursor")
	if err != nil || len(view.Entries) != 1 || view.Entries[0].Email != "hold@example.com" {
		t.Fatalf("pool: %+v %v", view.Entries, err)
	}
}

func TestLoginDuringCheckRestarts(t *testing.T) {
	for _, ver := range []string{"3.23.12", "3.32.24"} {
		t.Run(ver, func(t *testing.T) {
			n, _ := newTestNode(t)
			l := pinRunning(t, n, ver, false)
			initPool(t, n)
			sub := "auth0|user_check"
			access, refresh := sessionJWT(sub), sessionJWT(sub)+"r"
			var approved atomic.Bool
			n.loginWeb = fastCursorWeb(cursorLoginServerHook(t, access, refresh, "check@example.com", &approved, func() {
				l.setRunning(true)
			}))
			writeSignin(t, n.cfg.Cursor.StateDB, "auth0|user_old", "old@example.com", "r-check-old")
			got := startLogin(t, n, `{}`)
			if got.Via != "tether" || got.Switch != "cold" {
				t.Fatalf("start: %+v", got)
			}
			approved.Store(true)
			r := waitLogin(t, n, got.LoginID, 10*time.Second)
			if r.State != "done" || r.Switch != "restart" || len(r.Result.Targets) != 1 || r.Result.Targets[0].Method != "restart" {
				t.Fatalf("write: %+v", r)
			}
			if len(l.urls()) != 0 || l.restarts() != 1 {
				t.Fatalf("restarts %d urls %v", l.restarts(), l.urls())
			}
		})
	}
}

func TestLoginDuringCheckBusy(t *testing.T) {
	n, _ := newTestNode(t)
	l := pinRunning(t, n, "3.23.12", false)
	initPool(t, n)
	sub := "auth0|user_checkbusy"
	access, refresh := sessionJWT(sub), sessionJWT(sub)+"r"
	var approved atomic.Bool
	n.loginWeb = fastCursorWeb(cursorLoginServerHook(t, access, refresh, "checkbusy@example.com", &approved, func() {
		l.setRunning(true)
		n.mu.Lock()
		n.generating["c"] = true
		n.mu.Unlock()
	}))
	writeSignin(t, n.cfg.Cursor.StateDB, "auth0|user_old", "old@example.com", "r-checkbusy-old")
	got := startLogin(t, n, `{}`)
	if got.Switch != "cold" {
		t.Fatalf("start: %+v", got)
	}
	approved.Store(true)
	r := waitLogin(t, n, got.LoginID, 10*time.Second)
	if r.State != "failed" || r.Reason != "busy" {
		t.Fatalf("busy: %+v", r)
	}
	if l.restarts() != 0 || len(l.urls()) != 0 {
		t.Fatalf("restarted while the check window was generating: %d urls %v", l.restarts(), l.urls())
	}
	if itemValue(t, n.cfg.Cursor.StateDB, "cursorAuth/refreshToken") != "r-checkbusy-old" {
		t.Fatal("desktop changed while busy")
	}
	view, err := n.accounts().List(context.Background(), "cursor")
	if err != nil || len(view.Entries) != 1 || view.Entries[0].Email != "checkbusy@example.com" {
		t.Fatalf("pool: %+v %v", view.Entries, err)
	}
}

func TestWindowLoginEmptySubjectDone(t *testing.T) {
	n, _ := startBridgeNodeLogs(t, pinVersion("3.32.25"))
	n.loginEvery = 15 * time.Millisecond
	n.loginGrace = 40 * time.Millisecond
	const link = "https://cursor.com/loginDeepControl?challenge=nosub&uuid=nosub&mode=login"
	var pending atomic.Bool
	pending.Store(true)
	replyLink(t, n, link, &pending)
	writeRows(t, n.cfg.Cursor.StateDB, map[string]string{
		"cursorAuth/refreshToken": "r-nosub-old",
		"cursorAuth/cachedEmail":  "old@example.com",
	})
	got := startLogin(t, n, `{}`)
	if got.Via != "cursor" || got.Switch != "self" {
		t.Fatalf("start: %+v", got)
	}
	writeRows(t, n.cfg.Cursor.StateDB, map[string]string{
		"cursorAuth/refreshToken": "r-nosub-new",
		"cursorAuth/cachedEmail":  "new@example.com",
	})
	pending.Store(false)
	r := waitLogin(t, n, got.LoginID, 2*time.Second)
	if r.State != "done" || r.Result.Entry.Email != "new@example.com" {
		t.Fatalf("empty subject: %+v", r)
	}
}

func TestWindowLoginIdentityKeyAloneNotDone(t *testing.T) {
	n, _ := startBridgeNodeLogs(t, pinVersion("3.32.25"))
	n.loginEvery = 15 * time.Millisecond
	n.loginGrace = 40 * time.Millisecond
	const link = "https://cursor.com/loginDeepControl?challenge=idonly&uuid=idonly&mode=login"
	var pending atomic.Bool
	pending.Store(true)
	replyLink(t, n, link, &pending)
	writeRows(t, n.cfg.Cursor.StateDB, map[string]string{
		"cursorAuth/refreshToken": "r-idonly",
		"cursorAuth/cachedEmail":  "same@example.com",
	})
	got := startLogin(t, n, `{}`)
	writeRows(t, n.cfg.Cursor.StateDB, map[string]string{
		"cursorAuth/accessToken":  sessionJWT("auth0|user_idonly"),
		"cursorAuth/refreshToken": "r-idonly",
		"cursorAuth/cachedEmail":  "same@example.com",
	})
	pending.Store(false)
	r := waitLogin(t, n, got.LoginID, 2*time.Second)
	if r.State == "done" || strings.Contains(r.Error, "另一个账号") {
		t.Fatalf("identity key alone: %+v", r)
	}
}

func TestWindowLoginStoppedWhileWaiting(t *testing.T) {
	n, _ := startBridgeNodeLogs(t, pinVersion("3.32.25"))
	n.loginEvery = 15 * time.Millisecond
	n.loginGrace = 2 * time.Second
	const link = "https://cursor.com/loginDeepControl?challenge=stop&uuid=stop&mode=login"
	var pending atomic.Bool
	pending.Store(true)
	replyLink(t, n, link, &pending)
	writeSignin(t, n.cfg.Cursor.StateDB, "auth0|user_old", "old@example.com", "r-stop-old")
	got := startLogin(t, n, `{}`)
	writeSignin(t, n.cfg.Cursor.StateDB, "auth0|user_new", "old@example.com", "r-stop-new")
	pending.Store(false)
	time.Sleep(150 * time.Millisecond)
	n.cancel()
	var r loginAns
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		r = waitLogin(t, n, got.LoginID, 0)
		if r.State != "pending" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if r.State != "failed" || r.Error != "the node stopped before the login was approved" || strings.Contains(r.Error, "缓存邮箱") || strings.Contains(r.Error, "另一个账号") {
		t.Fatalf("cancelled: %+v", r)
	}
}
