package main

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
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
	"github.com/Miks221/tether-public/internal/acctlock"
	"github.com/Miks221/tether-public/internal/acctpool"
	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/cursoracct"
	"github.com/Miks221/tether-public/internal/cursorhold"
	_ "modernc.org/sqlite"
)

func TestLoginFailWording(t *testing.T) {
	same := loginFailLine("Cursor 缓存邮箱要变成另一个账号，这次登录才算完成")
	blank := loginFailLine("没等到新账号邮箱")
	if same == blank || !strings.Contains(same, "另一个账号") || blank != "没等到新账号邮箱" {
		t.Fatalf("wording: %q %q", same, blank)
	}
	if loginFailLine("Cursor 的缓存邮箱仍是旧账号") != same {
		t.Fatal("an old cache-email failure was not the other-account sentence")
	}
}

type localLaunch struct {
	mu       sync.Mutex
	running  bool
	opened   []string
	nRestart int
}

func (s *localLaunch) Find() (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.running, nil
}

func (s *localLaunch) OpenURL(_ context.Context, u string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.opened = append(s.opened, u)
	return nil
}

func (s *localLaunch) RestartWith(_ context.Context, between func() error) error {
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

func (s *localLaunch) restarts() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.nRestart
}

func (s *localLaunch) urls() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.opened...)
}

func localJWT(sub string) string {
	head := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`))
	body := base64.RawURLEncoding.EncodeToString([]byte(`{"type":"session","sub":"` + sub + `","exp":4102444800}`))
	return head + "." + body + ".sig"
}

func localLoginFixture(t *testing.T, email string, running bool) (*accounts.Service, *localLaunch) {
	t.Helper()
	root := t.TempDir()
	cfg := config.Node{}
	cfg.Paths.Config = filepath.Join(root, "cfg")
	cfg.Paths.State = filepath.Join(root, "state")
	cfg.Cursor.StateDB = filepath.Join(root, "state.vscdb")
	cfg.Cursor.Executable = filepath.Join(root, "no-cursor", "Cursor.exe")
	cfg.Cursor.Version = "3.23.12"
	if err := os.MkdirAll(cfg.Paths.Config, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.Paths.State, 0o700); err != nil {
		t.Fatal(err)
	}
	s := accounts.New(cfg)
	if _, err := s.Pool.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	l := &localLaunch{running: running}
	s.Desktop.Launcher = l
	s.Desktop.Version = "3.23.12"
	s.Desktop.DBPath = cfg.Cursor.StateDB
	writeLocalRow(t, cfg.Cursor.StateDB, "r-local-old")
	sub := "auth0|user_local"
	access, refresh := localJWT(sub), localJWT(sub)+"r"
	var approved atomic.Bool
	approved.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/auth/poll":
			_ = json.NewEncoder(w).Encode(map[string]string{"accessToken": access, "refreshToken": refresh})
		case "/auth/full_stripe_profile":
			_, _ = w.Write([]byte(`{"membershipType":"pro"}`))
		case "/aiserver.v1.AuthService/GetEmail":
			_, _ = w.Write([]byte(`{"email":"` + email + `"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	s.Web = &cursoracct.Client{EP: cursoracct.Endpoints{Web: "https://cursor.example", API: srv.URL},
		Sleep: func(ctx context.Context, _ time.Duration) error { return ctx.Err() }}
	return s, l
}

func writeLocalRow(t *testing.T, path, refresh string) {
	t.Helper()
	h, err := sql.Open("sqlite", db.WriteDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if _, err := h.Exec(`CREATE TABLE IF NOT EXISTS ItemTable (key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB)`); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Exec(`INSERT OR REPLACE INTO ItemTable(key, value) VALUES (?, ?)`, "cursorAuth/refreshToken", refresh); err != nil {
		t.Fatal(err)
	}
}

func localRefresh(t *testing.T, path string) string {
	t.Helper()
	h, err := sql.Open("sqlite", db.WriteDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	var v string
	if err := h.QueryRow(`SELECT value FROM ItemTable WHERE key = ?`, "cursorAuth/refreshToken").Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestLocalLoginHeld(t *testing.T) {
	s, l := localLoginFixture(t, "held@example.com", true)
	h, err := cursorhold.New(time.Now(), time.Hour, "db-maintenance")
	if err != nil {
		t.Fatal(err)
	}
	if err := cursorhold.Write(s.HoldPath, h); err != nil {
		t.Fatal(err)
	}
	var out, errb strings.Builder
	code := loginWithoutNode(s, accounts.LoginOptions{}, false, time.Minute, false, &out, &errb)
	text := errb.String()
	if code == 0 || !strings.Contains(text, "unavailable") || !strings.Contains(text, "db-maintenance") || !strings.Contains(text, "生成中计数") {
		t.Fatalf("held: code %d stderr %s", code, text)
	}
	if l.restarts() != 0 || len(l.urls()) != 0 || localRefresh(t, s.Desktop.DBPath) != "r-local-old" {
		t.Fatalf("restarted %d urls %v refresh %s", l.restarts(), l.urls(), localRefresh(t, s.Desktop.DBPath))
	}
}

func TestLocalLoginLockBusy(t *testing.T) {
	s, l := localLoginFixture(t, "locked@example.com", true)
	f, ok, err := acctlock.Try(s.LockPath)
	if err != nil || !ok {
		t.Fatal(err)
	}
	defer acctlock.Release(f)
	var out, errb strings.Builder
	code := loginWithoutNode(s, accounts.LoginOptions{}, false, time.Minute, false, &out, &errb)
	text := errb.String()
	if code == 0 || !strings.Contains(text, "busy") || !strings.Contains(text, "生成中计数") {
		t.Fatalf("lock: code %d stderr %s", code, text)
	}
	if l.restarts() != 0 || len(l.urls()) != 0 || localRefresh(t, s.Desktop.DBPath) != "r-local-old" {
		t.Fatalf("restarted %d urls %v", l.restarts(), l.urls())
	}
	view, err := s.List(context.Background(), acctpool.AppCursor)
	if err != nil || len(view.Entries) != 1 || view.Entries[0].Email != "locked@example.com" {
		t.Fatalf("pool: %+v %v", view.Entries, err)
	}
}

func TestLocalLoginLockExpectMismatch(t *testing.T) {
	s, l := localLoginFixture(t, "locked@example.com", true)
	f, ok, err := acctlock.Try(s.LockPath)
	if err != nil || !ok {
		t.Fatal(err)
	}
	defer acctlock.Release(f)
	before := localRefresh(t, s.Desktop.DBPath)
	var out, errb strings.Builder
	code := loginWithoutNode(s, accounts.LoginOptions{Expect: "other@example.com"}, false, time.Minute, false, &out, &errb)
	text := errb.String()
	if code == 0 || !strings.Contains(text, "换到的不是预期账号") || strings.Contains(text, "login: busy") {
		t.Fatalf("mismatch: code %d stderr %s", code, text)
	}
	if l.restarts() != 0 || localRefresh(t, s.Desktop.DBPath) != before {
		t.Fatalf("desktop changed: restarts %d", l.restarts())
	}
	view, err := s.List(context.Background(), acctpool.AppCursor)
	if err != nil || len(view.Entries) != 0 {
		t.Fatalf("pool: %+v %v", view.Entries, err)
	}
}
