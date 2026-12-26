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
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/accounts"
	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/cursoracct"
	"github.com/Miks221/tether-public/internal/protocol"
)

func TestAccountLoginOnByDefaultAndChecksArgs(t *testing.T) {
	if !capability.DefaultSet()[capability.AccountLogin] {
		t.Fatal("account.login is on by default")
	}
	n, _ := newTestNode(t)
	for _, args := range []string{`{"app":"kiro"}`, `{"targets":["phone"]}`, `{"extra":1}`, `{"wait_ms":5}`, `{"login_id":"x","note":"n"}`} {
		if _, err := call(t, n, string(capability.AccountLogin), args); code(err) != protocol.CodeBadRequest && code(err) != protocol.CodeUnsupported {
			t.Fatalf("%s: %v", args, err)
		}
	}
	if _, err := call(t, n, string(capability.AccountLogin), `{}`); code(err) != protocol.CodeUnavailable || !strings.Contains(err.Error(), "account pool") {
		t.Fatalf("login without a pool: %v", err)
	}
	if _, err := call(t, n, string(capability.AccountLogin), `{"login_id":"login_nope"}`); code(err) != protocol.CodeBadRequest {
		t.Fatalf("unknown login: %v", err)
	}
}

func TestAccountLoginSignsInOnceApproved(t *testing.T) {
	n, logs := newTestNode(t)
	if _, err := accounts.New(n.cfg).Pool.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	access, refresh := sessionJWT("auth0|user_login"), sessionJWT("auth0|user_login")+"r"
	var approved atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/auth/poll":
			if !approved.Load() {
				http.NotFound(w, r)
				return
			}
			json.NewEncoder(w).Encode(map[string]string{"accessToken": access, "refreshToken": refresh})
		case "/auth/full_stripe_profile":
			w.Write([]byte(`{"membershipType":"pro"}`))
		case "/aiserver.v1.AuthService/GetEmail":
			w.Write([]byte(`{"email":"login@example.com"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	n.loginWeb = &cursoracct.Client{EP: cursoracct.Endpoints{Web: "https://cursor.example", API: srv.URL},
		Sleep: func(ctx context.Context, _ time.Duration) error { return ctx.Err() }}

	dev := Caller{Remote: true, Device: "dev_A", Entry: entryRelay}
	raw, err := n.Do(context.Background(), dev, string(capability.AccountLogin), json.RawMessage(`{"targets":["cli"]}`))
	if err != nil {
		t.Fatal(err)
	}
	got := raw.(map[string]any)
	id, _ := got["login_id"].(string)
	link, _ := got["url"].(string)
	if !strings.HasPrefix(id, "login_") || !strings.HasPrefix(link, "https://cursor.example/loginDeepControl?") || got["state"] != "pending" {
		t.Fatalf("start: %v", got)
	}
	other := Caller{Remote: true, Device: "dev_B", Entry: entryRelay}
	if _, err := n.Do(context.Background(), other, string(capability.AccountLogin), json.RawMessage(`{"login_id":"`+id+`"}`)); code(err) != protocol.CodeBadRequest {
		t.Fatalf("another device read the login: %v", err)
	}
	approved.Store(true)
	raw, err = n.Do(context.Background(), dev, string(capability.AccountLogin), json.RawMessage(`{"login_id":"`+id+`","wait_ms":10000}`))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(raw)
	var r struct {
		State  string            `json:"state"`
		Error  string            `json:"error"`
		Result accounts.Switched `json:"result"`
	}
	json.Unmarshal(b, &r)
	if r.State != "done" || r.Result.Entry.Email != "login@example.com" || len(r.Result.Targets) != 1 || r.Result.Targets[0].Target != "cli" {
		t.Fatalf("result: %s", b)
	}
	for _, secret := range []string{access, refresh} {
		if strings.Contains(string(b), secret) || strings.Contains(logs.String(), secret) {
			t.Fatal("a token reached the answer or the log")
		}
	}
	if strings.Contains(logs.String(), "loginDeepControl") {
		t.Fatal("the login link was logged")
	}
}

// writeSignin puts a desktop sign-in into the test's state.vscdb.
func writeSignin(t *testing.T, path, sub, email, refresh string) {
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
	for k, v := range map[string]string{"cursorAuth/accessToken": sessionJWT(sub), "cursorAuth/refreshToken": refresh, "cursorAuth/cachedEmail": email} {
		if _, err := h.Exec(`INSERT OR REPLACE INTO ItemTable(key, value) VALUES (?, ?)`, k, v); err != nil {
			t.Fatal(err)
		}
	}
}

type loginRead struct {
	State  string            `json:"state"`
	Reason string            `json:"reason"`
	Error  string            `json:"error"`
	Result accounts.Switched `json:"result"`
}

func readLoginAs(t *testing.T, n *Node, c Caller, id string, wait time.Duration) loginRead {
	t.Helper()
	raw, err := n.Do(context.Background(), c, string(capability.AccountLogin), json.RawMessage(fmt.Sprintf(`{"login_id":%q,"wait_ms":%d}`, id, wait.Milliseconds())))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(raw)
	var r loginRead
	json.Unmarshal(b, &r)
	return r
}

// Spec: with a Cursor window that can, the link is Cursor's own; the node
// only watches the desktop sign-in change, needs no pool, and ends a
// window login a newer one replaced.
func TestAccountLoginThroughCursorWindow(t *testing.T) {
	n, logs := startBridgeNodeLogs(t, func(c *config.Node) { c.Cursor.Version = "3.32.25" })
	n.loginEvery = 20 * time.Millisecond
	n.loginGrace = 40 * time.Millisecond
	writeSignin(t, n.cfg.Cursor.StateDB, "auth0|user_old", "old@example.com", "r-old")
	const link = "https://cursor.com/loginDeepControl?challenge=c&uuid=u&mode=login&supportsSelectedTeamLogin=true"
	var pending atomic.Bool
	pending.Store(true)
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
	dev := Caller{Remote: true, Device: "dev_A", Entry: entryRelay}
	start := func() string {
		t.Helper()
		raw, err := n.Do(context.Background(), dev, string(capability.AccountLogin), json.RawMessage(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		got := raw.(map[string]any)
		if got["url"] != link || got["via"] != "cursor" || got["state"] != "pending" {
			t.Fatalf("start: %v", got)
		}
		return got["login_id"].(string)
	}

	first := start()
	second := start()
	if r := readLoginAs(t, n, dev, first, 0); r.State != "failed" || !strings.Contains(r.Error, "newer") {
		t.Fatalf("replaced login: %+v", r)
	}
	if r := readLoginAs(t, n, dev, second, 100*time.Millisecond); r.State != "pending" {
		t.Fatalf("still waiting: %+v", r)
	}
	writeSignin(t, n.cfg.Cursor.StateDB, "auth0|user_new", "new@example.com", "r-new")
	r := readLoginAs(t, n, dev, second, 5*time.Second)
	if r.State != "done" || r.Result.Entry.Email != "new@example.com" || len(r.Result.Targets) != 1 || r.Result.Targets[0].Target != accounts.TargetDesktop || r.Result.Targets[0].Method != "cursor-link" {
		t.Fatalf("result: %+v", r)
	}

	// the same account again: a new refresh token with the same email is not done
	third := start()
	writeSignin(t, n.cfg.Cursor.StateDB, "auth0|user_new", "new@example.com", "r-new-2")
	pending.Store(false)
	if r := readLoginAs(t, n, dev, third, 5*time.Second); r.State != "failed" || r.Reason == "mismatch" || strings.Contains(r.Error, "new@example.com") {
		t.Fatalf("same account: %+v", r)
	}

	// the CLI target is not the window's: tether's own login, which needs the pool
	before := len(fb.opList())
	if _, err := n.Do(context.Background(), dev, string(capability.AccountLogin), json.RawMessage(`{"targets":["cli"]}`)); code(err) != protocol.CodeUnavailable || !strings.Contains(err.Error(), "account pool") {
		t.Fatalf("cli login: %v", err)
	}
	if ops := fb.opList()[before:]; slices.ContainsFunc(ops, func(op string) bool { return strings.HasPrefix(op, "login_link") }) {
		t.Fatalf("a cli login asked the window: %v", ops)
	}
	for _, s := range []string{"loginDeepControl", "r-old", "r-new", sessionJWT("auth0|user_new")} {
		if strings.Contains(logs.String(), s) {
			t.Fatalf("%q reached the log", s)
		}
	}
}

// Spec: a Cursor in xAI identity mode is refused plainly; a window without
// the call falls back to tether's own login.
func TestAccountLoginWindowRefusesAndFallsBack(t *testing.T) {
	n := startBridgeNode(t)
	fb := sideWindow(t, n, 1)
	answer := "refused: xai sign-in"
	fb.mu.Lock()
	fb.reply = func(op string, _ json.RawMessage) (any, string) {
		if op == "login_link" {
			return nil, answer
		}
		return map[string]bool{"done": true}, ""
	}
	fb.mu.Unlock()
	waitFor(t, 5*time.Second, func() bool { return len(n.br.list()) == 1 })
	if _, err := call(t, n, string(capability.AccountLogin), `{}`); code(err) != protocol.CodeUnavailable || !strings.Contains(err.Error(), "xAI") {
		t.Fatalf("xai: %v", err)
	}
	fb.mu.Lock()
	answer = "unsupported"
	fb.mu.Unlock()
	if _, err := call(t, n, string(capability.AccountLogin), `{}`); code(err) != protocol.CodeUnavailable || !strings.Contains(err.Error(), "account pool") {
		t.Fatalf("fallback: %v", err)
	}
}
