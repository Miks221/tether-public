package cursoracct

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/cursor/db"
)

func fakeJWT(sub string, exp time.Time, salt string) string {
	head := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`))
	body, _ := json.Marshal(map[string]any{"sub": sub, "exp": exp.Unix(), "type": "session", "n": salt})
	return head + "." + base64.RawURLEncoding.EncodeToString(body) + ".sig"
}

func session(sub, email string) Session {
	exp := time.Now().Add(30 * 24 * time.Hour)
	return Session{AccessToken: fakeJWT(sub, exp.Add(-29*24*time.Hour), "a"), RefreshToken: fakeJWT(sub, exp, "r"), Email: email}
}

// Spec: Cursor 3.32 signs in with an opaque refresh token; the session is
// still taken, with no expiry anyone can tell, and a malformed one is not.
func TestSessionOpaqueRefresh(t *testing.T) {
	s := session("auth0|user_01", "")
	s.RefreshToken = strings.Repeat("Ab3_-", 10) // alloc: fake test fixture
	if s.Check() != nil || s.Subject() != "auth0|user_01" || !s.Expires().IsZero() {
		t.Fatalf("opaque refresh: %v %v", s.Check(), s.Expires())
	}
	for _, bad := range []string{"short", "has space in it and is long enough", strings.Repeat("a", 5000)} {
		s.RefreshToken = bad
		if s.Check() == nil {
			t.Fatalf("took %q", bad[:5])
		}
	}
}

func TestSessionClaims(t *testing.T) {
	s := session("auth0|user_01", "a@x.com")
	if s.Check() != nil || s.Subject() != "auth0|user_01" || UserID(s.Subject()) != "user_01" {
		t.Fatal("claims")
	}
	if !s.Expires().After(s.AccessExpires()) {
		t.Fatal("the session lives as long as its refresh token")
	}
	bad := Session{AccessToken: s.AccessToken, RefreshToken: fakeJWT("auth0|user_02", time.Now().Add(time.Hour), "r")}
	if !errors.Is(bad.Check(), ErrBadSession) {
		t.Fatal("tokens of two users accepted")
	}
	if _, err := FromSecret(json.RawMessage(`{"accessToken":"x","refreshToken":"y"}`)); err == nil {
		t.Fatal("garbage secret accepted")
	}
	s.Rows = map[string]string{"cursorAuth/cachedTeam": `{"teamId":42}`}
	back, err := FromSecret(s.Secret())
	if err != nil || back.teamID() != 42 {
		t.Fatalf("secret round trip: %v", err)
	}
	u, _ := url.Parse(Deeplink(back))
	q := u.Query()
	if u.Scheme != "cursor" || u.Host != "cursorAuth" || q.Get("route") != "login" || q.Get("accessToken") != s.AccessToken ||
		q.Get("refreshToken") != s.RefreshToken || q.Get("selectedTeamId") != "42" {
		t.Fatalf("deeplink: %s", u)
	}
}

func noSleep(context.Context, time.Duration) error { return nil }

func TestWebLoginPollsUntilApproved(t *testing.T) {
	want := session("auth0|user_01", "")
	var mu sync.Mutex
	polls := 0
	var challenge string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path != "/auth/poll" {
			http.NotFound(w, r)
			return
		}
		sum := sha256.Sum256([]byte(r.URL.Query().Get("verifier")))
		if base64.RawURLEncoding.EncodeToString(sum[:]) != challenge {
			http.Error(w, "bad verifier", http.StatusBadRequest)
			return
		}
		if polls++; polls < 3 {
			http.NotFound(w, r)
			return
		}
		json.NewEncoder(w).Encode(map[string]string{"accessToken": want.AccessToken, "refreshToken": want.RefreshToken, "authId": "x"})
	}))
	defer srv.Close()
	c := &Client{EP: Endpoints{Web: "https://cursor.example", API: srv.URL}, Sleep: noSleep}
	p, err := c.Begin()
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(p.URL)
	mu.Lock()
	challenge = u.Query().Get("challenge")
	mu.Unlock()
	if u.Path != "/loginDeepControl" || u.Query().Get("redirectTarget") != "cli" || strings.Contains(p.URL, p.verifier) {
		t.Fatalf("login url: %s", p.URL)
	}
	got, err := c.Wait(context.Background(), p, time.Minute)
	if err != nil || got.Subject() != "auth0|user_01" || polls != 3 {
		t.Fatalf("wait: %v polls %d", err, polls)
	}
}

func TestCheck(t *testing.T) {
	good, dead := session("auth0|user_01", ""), session("auth0|user_02", "")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+good.AccessToken {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/auth/full_stripe_profile":
			fmt.Fprint(w, `{"membershipType":"pro"}`)
		case "/aiserver.v1.AuthService/GetEmail":
			fmt.Fprint(w, `{"email":"one@x.com"}`)
		}
	}))
	defer srv.Close()
	c := &Client{EP: Endpoints{API: srv.URL}}
	if h := c.Check(context.Background(), good); h.Status != "ok" || h.Membership != "pro" || h.Email != "one@x.com" {
		t.Fatalf("good: %+v", h)
	}
	if h := c.Check(context.Background(), dead); h.Status != "rejected" {
		t.Fatalf("dead: %+v", h)
	}
	old := Session{AccessToken: fakeJWT("auth0|u", time.Now().Add(-time.Hour), "a"), RefreshToken: fakeJWT("auth0|u", time.Now().Add(-time.Minute), "r")}
	if h := c.Check(context.Background(), old); h.Status != "expired" {
		t.Fatalf("old: %+v", h)
	}
}

func stateDB(t *testing.T, rows map[string]string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "state.vscdb")
	h, err := sql.Open("sqlite", db.WriteDSN(p))
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if _, err := h.Exec(`CREATE TABLE ItemTable (key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB)`); err != nil {
		t.Fatal(err)
	}
	for k, v := range rows {
		if _, err := h.Exec(`INSERT INTO ItemTable VALUES (?, ?)`, k, v); err != nil {
			t.Fatal(err)
		}
	}
	return p
}

func readDB(t *testing.T, p string) map[string]string {
	t.Helper()
	h, err := sql.Open("sqlite", db.DSN(p))
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	rows, err := h.Query(`SELECT key, value FROM ItemTable`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k, v string
		rows.Scan(&k, &v)
		out[k] = v
	}
	return out
}

type fakeLauncher struct {
	running  bool
	onOpen   func(u string)
	opened   []string
	restarts int
}

func (f *fakeLauncher) Find() (bool, error) { return f.running, nil }
func (f *fakeLauncher) OpenURL(_ context.Context, u string) error {
	f.opened = append(f.opened, u)
	if f.onOpen != nil {
		f.onOpen(u)
	}
	return nil
}
func (f *fakeLauncher) RestartWith(_ context.Context, between func() error) error {
	f.restarts++
	return between()
}

func TestDesktopReadAndColdWrite(t *testing.T) {
	cur := session("auth0|user_01", "one@x.com")
	p := stateDB(t, map[string]string{
		keyAccess: cur.AccessToken, keyRefresh: cur.RefreshToken, keyEmail: "one@x.com",
		"cursorAuth/cachedTeam": `{"teamId":7}`, "cursorAuth/onboardingDate": "2026-01-01", "other/key": "kept",
	})
	l := &fakeLauncher{}
	d := &Desktop{DBPath: p, Launcher: l}
	got, err := d.Read(context.Background())
	if err != nil || got.Subject() != "auth0|user_01" || got.Email != "one@x.com" || got.Rows["cursorAuth/cachedTeam"] == "" {
		t.Fatalf("read: %v %+v", err, got.Rows)
	}
	if _, ok := got.Rows[keyAccess]; ok {
		t.Fatal("tokens duplicated into rows")
	}

	// a web-login session has no rows: the old account's rows go, the rest stays
	next := session("auth0|user_02", "two@x.com")
	next.Membership = "pro"
	method, err := d.Switch(context.Background(), next, false)
	if err != nil || method != MethodCold || len(l.opened) != 0 {
		t.Fatalf("cold: %v %s", err, method)
	}
	rows := readDB(t, p)
	if rows[keyAccess] != next.AccessToken || rows[keyEmail] != "two@x.com" || rows[keyPlan] != "pro" ||
		rows["cursorAuth/cachedTeam"] != "" || rows["cursorAuth/onboardingDate"] != "2026-01-01" || rows["other/key"] != "kept" {
		t.Fatalf("after cold write: %v", rows)
	}
	// a captured session brings its rows back
	method, err = d.Switch(context.Background(), got, false)
	rows = readDB(t, p)
	if err != nil || rows["cursorAuth/cachedTeam"] != `{"teamId":7}` || rows[keyEmail] != "one@x.com" || d.Current(context.Background()) != "auth0|user_01" {
		t.Fatalf("captured back: %v %v", err, rows)
	}
}

func TestDesktopHotSwitch(t *testing.T) {
	cur := session("auth0|user_01", "one@x.com")
	p := stateDB(t, map[string]string{keyAccess: cur.AccessToken, keyRefresh: cur.RefreshToken, keyEmail: "one@x.com"})
	next := session("auth0|user_02", "two@x.com")
	// Cursor takes the deeplink and stores a freshly refreshed token of the same user
	l := &fakeLauncher{running: true, onOpen: func(u string) {
		go func() {
			time.Sleep(50 * time.Millisecond)
			h, _ := sql.Open("sqlite", db.WriteDSN(p))
			defer h.Close()
			h.Exec(`INSERT OR REPLACE INTO ItemTable VALUES (?, ?)`, keyAccess, fakeJWT("auth0|user_02", time.Now().Add(time.Hour), "renewed"))
		}()
	}}
	d := &Desktop{DBPath: p, Launcher: l, Verify: 3 * time.Second, Every: 20 * time.Millisecond}
	method, err := d.Switch(context.Background(), next, false)
	if err != nil || method != MethodHot || len(l.opened) != 1 || !strings.HasPrefix(l.opened[0], "cursor://cursorAuth?") {
		t.Fatalf("hot: %v %s %d", err, method, len(l.opened))
	}
	if readDB(t, p)[keyEmail] != "two@x.com" {
		t.Fatal("cachedEmail not kept in step")
	}
	// nothing takes the deeplink: a timeout that says how to go on
	l.onOpen = nil
	d.Verify = 200 * time.Millisecond
	if _, err := d.Switch(context.Background(), cur, false); !errors.Is(err, ErrHotSwitchTimeout) {
		t.Fatalf("timeout: %v", err)
	}
	// restart writes while Cursor is closed
	method, err = d.Switch(context.Background(), cur, true)
	if err != nil || method != MethodRestart || l.restarts != 1 || d.Current(context.Background()) != "auth0|user_01" {
		t.Fatalf("restart: %v %s", err, method)
	}
}

func TestCLIFileStore(t *testing.T) {
	dir := t.TempDir()
	c := &CLI{AuthPath: filepath.Join(dir, "auth.json"), ConfigPath: filepath.Join(dir, "cli-config.json")}
	os.WriteFile(c.AuthPath, []byte(`{"accessToken":"old","refreshToken":"old","apiKey":"keep"}`), 0o600)
	os.WriteFile(c.ConfigPath, []byte(`{"model":"auto","authInfo":{"email":"old@x","authId":"auth0|old","extra":1}}`), 0o600)
	s := session("auth0|user_02", "two@x.com")
	if err := c.Write(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	if c.Current(context.Background()) != "auth0|user_02" {
		t.Fatal("not signed in")
	}
	var auth map[string]any
	b, _ := os.ReadFile(c.AuthPath)
	json.Unmarshal(b, &auth)
	if auth["apiKey"] != "keep" {
		t.Fatalf("auth.json lost a field: %s", b)
	}
	var cfg struct {
		Model    string         `json:"model"`
		AuthInfo map[string]any `json:"authInfo"`
	}
	b, _ = os.ReadFile(c.ConfigPath)
	json.Unmarshal(b, &cfg)
	if cfg.Model != "auto" || cfg.AuthInfo["email"] != "two@x.com" || cfg.AuthInfo["authId"] != "auth0|user_02" || cfg.AuthInfo["extra"] == nil {
		t.Fatalf("cli-config: %s", b)
	}
	if got, err := c.Read(context.Background()); err != nil || got.AccessToken != s.AccessToken || got.RefreshToken != s.RefreshToken {
		t.Fatalf("read back: %v", err)
	}
	os.WriteFile(c.AuthPath, []byte(`not json`), 0o600)
	if _, err := c.Read(context.Background()); !errors.Is(err, ErrNoCLILogin) {
		t.Fatalf("unreadable auth.json: %v", err)
	}
	if err := c.Write(context.Background(), s); err == nil {
		t.Fatal("an unreadable auth.json was overwritten")
	}
}

func TestCLIKeychainKeepsTokensOutOfArguments(t *testing.T) {
	s := session("auth0|user_03", "")
	store := map[string]string{}
	c := &CLI{Keychain: true, ConfigPath: filepath.Join(t.TempDir(), "absent.json")}
	c.security = func(_ context.Context, stdin string, args ...string) ([]byte, error) {
		for _, a := range args {
			if strings.Contains(a, s.AccessToken) || strings.Contains(a, s.RefreshToken) {
				t.Fatal("a token in security's arguments")
			}
		}
		switch args[0] {
		case "-i":
			for _, line := range strings.Split(strings.TrimSpace(stdin), "\n") {
				f := strings.Fields(line)
				store[f[3]] = f[len(f)-1]
			}
			return nil, nil
		case "find-generic-password":
			return []byte(store[args[2]] + "\n"), nil
		}
		return nil, errors.New("unexpected")
	}
	if err := c.Write(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	if store[kcAccess] != s.AccessToken || store[kcRefresh] != s.RefreshToken {
		t.Fatal("keychain items")
	}
	got, err := c.Read(context.Background())
	if err != nil || got.AccessToken != s.AccessToken || got.RefreshToken != s.RefreshToken {
		t.Fatalf("read back: %v", err)
	}
	delete(store, kcRefresh)
	c.security = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		if v, ok := store[args[2]]; ok {
			return []byte(v), nil
		}
		return nil, errors.New("not found")
	}
	if _, err := c.Read(context.Background()); !errors.Is(err, ErrNoCLILogin) {
		t.Fatalf("half a sign-in: %v", err)
	}
}
