package accounts

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/acctpool"
	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/cursoracct"
)

func fakeJWT(sub string, exp time.Time, salt string) string {
	head := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`))
	body, _ := json.Marshal(map[string]any{"sub": sub, "exp": exp.Unix(), "type": "session", "n": salt})
	return head + "." + base64.RawURLEncoding.EncodeToString(body) + ".sig"
}

func subOf(token string) string {
	p := strings.Split(token, ".")
	if len(p) != 3 {
		return ""
	}
	b, _ := base64.RawURLEncoding.DecodeString(p[1])
	var v struct{ Sub string }
	json.Unmarshal(b, &v)
	return v.Sub
}

type stopped struct{}

func (stopped) Find() (bool, error)                                       { return false, nil }
func (stopped) OpenURL(context.Context, string) error                     { return errors.New("not running") }
func (stopped) RestartWith(_ context.Context, between func() error) error { return between() }

func rig(t *testing.T) (*Service, string) {
	t.Helper()
	dir := t.TempDir()
	statePath := filepath.Join(dir, "state.vscdb")
	h, err := sql.Open("sqlite", db.WriteDSN(statePath))
	if err != nil {
		t.Fatal(err)
	}
	h.Exec(`CREATE TABLE ItemTable (key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB)`)
	h.Close()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(subOf(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")), "DEAD") {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		fmt.Fprint(w, `{"membershipType":"pro","email":"from-api@x.com"}`)
	}))
	t.Cleanup(api.Close)
	s := &Service{
		Pool:    &acctpool.Store{KeyPath: filepath.Join(dir, "k"), LocalPath: filepath.Join(dir, "pool.json"), Machine: "omen"},
		Desktop: &cursoracct.Desktop{DBPath: statePath, Launcher: stopped{}},
		CLI:     &cursoracct.CLI{AuthPath: filepath.Join(dir, "auth.json"), ConfigPath: filepath.Join(dir, "cli-config.json")},
		Web:     &cursoracct.Client{EP: cursoracct.Endpoints{API: api.URL}},
	}
	if _, err := s.Pool.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	return s, dir
}

func TestSwitchCursorFromPool(t *testing.T) {
	s, _ := rig(t)
	ctx := context.Background()
	exp := time.Now().Add(10 * 24 * time.Hour)
	sess := cursoracct.Session{AccessToken: fakeJWT("auth0|user_z", exp, "a"), RefreshToken: fakeJWT("auth0|user_z", exp, "r")}
	added, err := s.AddCursor(ctx, sess, acctpool.SourceWebLogin, "test")
	if err != nil || len(added.Entries) != 1 || added.Entries[0].Email != "from-api@x.com" || added.Entries[0].Health.Plan != "pro" {
		t.Fatalf("add: %v %+v", err, added)
	}
	dead := cursoracct.Session{AccessToken: fakeJWT("auth0|DEAD", exp, "a"), RefreshToken: fakeJWT("auth0|DEAD", exp, "r")}
	if _, err := s.AddCursor(ctx, dead, acctpool.SourceWebLogin, ""); err == nil {
		t.Fatal("a rejected session was added")
	}
	id := added.Entries[0].ID
	res, err := s.Switch(ctx, SwitchOptions{Key: "from-api@x.com", Targets: []string{TargetDesktop, TargetCLI}})
	if err != nil || len(res.Targets) != 2 || res.Targets[0].Method != cursoracct.MethodCold {
		t.Fatalf("switch: %v %+v", err, res)
	}
	if s.Desktop.Current(ctx) != "auth0|user_z" || s.CLI.Current(ctx) != "auth0|user_z" {
		t.Fatal("not signed in")
	}
	v, err := s.List(ctx, "")
	if err != nil || v.Active.CursorDesktop != id || v.Active.CursorCLI != id {
		t.Fatalf("list: %v %+v", err, v.Active)
	}
	if _, err := s.Switch(ctx, SwitchOptions{Key: id, Targets: []string{"phone"}}); !errors.Is(err, ErrBadTarget) {
		t.Fatalf("bad target: %v", err)
	}
	// capture what the desktop holds now: same account, same entry
	if got, err := s.Capture(ctx, acctpool.AppCursor, ""); err != nil || got.Entries[0].ID != id {
		t.Fatalf("capture: %v", err)
	}
	if _, err := s.Remove(ctx, "", id); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Switch(ctx, SwitchOptions{Key: id}); !errors.Is(err, acctpool.ErrNotFound) {
		t.Fatalf("removed entry: %v", err)
	}
	if v, _ := s.List(ctx, ""); v.Active.CursorDesktop != "" {
		t.Fatal("a removed entry is still shown active")
	}
}

func TestSwitchGateErrorSkipsCLI(t *testing.T) {
	s, _ := rig(t)
	old := []byte(`{"accessToken":"old-access","refreshToken":"old-refresh"}`)
	if err := os.WriteFile(s.CLI.AuthPath, old, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	exp := time.Now().Add(10 * 24 * time.Hour)
	sess := cursoracct.Session{AccessToken: fakeJWT("auth0|user_gate", exp, "a"), RefreshToken: fakeJWT("auth0|user_gate", exp, "r")}
	added, err := s.AddCursor(ctx, sess, acctpool.SourceWebLogin, "test")
	if err != nil || len(added.Entries) != 1 {
		t.Fatalf("add: %v", err)
	}
	dbBefore, err := os.ReadFile(s.Desktop.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.Switch(ctx, SwitchOptions{
		Key:     added.Entries[0].ID,
		Targets: []string{TargetDesktop, TargetCLI},
		Gate:    func(bool) error { return errors.New("held") },
	})
	if err == nil || !strings.Contains(err.Error(), "held") {
		t.Fatalf("switch: %v", err)
	}
	for _, note := range res.Notes {
		if strings.Contains(note, "share one session") {
			t.Fatalf("shared-session note after a desktop failure: %v", res.Notes)
		}
	}
	if len(res.Targets) != 1 || res.Targets[0].Target != TargetDesktop || res.Targets[0].Action != "error" {
		t.Fatalf("targets: %+v", res.Targets)
	}
	got, err := os.ReadFile(s.CLI.AuthPath)
	if err != nil || !bytes.Equal(got, old) {
		t.Fatalf("cli credentials changed: %s %v", got, err)
	}
	dbAfter, err := os.ReadFile(s.Desktop.DBPath)
	if err != nil || !bytes.Equal(dbAfter, dbBefore) {
		t.Fatal("desktop database changed")
	}
}

func TestKiroEntryIdentity(t *testing.T) {
	s, _ := rig(t)
	ctx := context.Background()
	text := `[{"email":"k@x.com","provider":"Github","refreshToken":"RT1"},{"provider":"Google","refreshToken":"RT2"}]`
	res, err := s.AddKiro(ctx, text, acctpool.SourceImport, "")
	if err != nil || len(res.Entries) != 2 {
		t.Fatalf("add kiro: %v %+v", err, res)
	}
	if res.Entries[0].ID != acctpool.EntryID(acctpool.AppKiro, "k@x.com") || res.Entries[0].Provider != "Github" {
		t.Fatalf("entry: %+v", res.Entries[0])
	}
	// the same account again (a rotated token) updates instead of duplicating
	if res, err = s.AddKiro(ctx, `{"email":"K@x.com","provider":"Github","refreshToken":"RT9"}`, acctpool.SourceImport, ""); err != nil {
		t.Fatal(err)
	}
	doc, _, _ := s.Pool.Load(ctx)
	if len(doc.Live(acctpool.AppKiro)) != 2 {
		t.Fatalf("kiro entries: %d", len(doc.Live(acctpool.AppKiro)))
	}
	for _, e := range doc.Live("") {
		if strings.Contains(fmt.Sprint(e.Summarize()), "RT") {
			t.Fatal("a summary carries a token")
		}
	}
}

// A desktop sign-in that was never put in the pool is still this computer's
// current one: the listing names it, so another computer can ask for a copy.
func TestListNamesADesktopSignInOutsideThePool(t *testing.T) {
	s, dir := rig(t)
	ctx := context.Background()
	if v, err := s.List(ctx, ""); err != nil || v.Apps[acctpool.AppCursor].Current != nil {
		t.Fatalf("signed out: %v %+v", err, v.Apps[acctpool.AppCursor].Current)
	}
	exp := time.Now().Add(24 * time.Hour)
	h, err := sql.Open("sqlite", db.WriteDSN(filepath.Join(dir, "state.vscdb")))
	if err != nil {
		t.Fatal(err)
	}
	for k, val := range map[string]string{
		"cursorAuth/accessToken":  fakeJWT("auth0|user_own", exp, "a"), // alloc: fake test fixture
		"cursorAuth/refreshToken": fakeJWT("auth0|user_own", exp, "r"), // alloc: fake test fixture
		"cursorAuth/cachedEmail":  "own@x.com",
	} {
		if _, err := h.Exec(`INSERT INTO ItemTable(key, value) VALUES (?, ?)`, k, val); err != nil {
			t.Fatal(err)
		}
	}
	h.Close()
	v, err := s.List(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	cur := v.Apps[acctpool.AppCursor].Current
	if cur == nil || cur.Email != "own@x.com" || cur.Health != "unknown" || v.Active.CursorDesktop != "" || len(v.Apps[acctpool.AppCursor].Entries) != 0 {
		t.Fatalf("current %+v, active %+v", cur, v.Active)
	}
	out, _ := json.Marshal(v)
	if strings.Contains(string(out), "auth0|user_own") || strings.Contains(string(out), ".sig") {
		t.Fatal("the listing carries the subject or a token")
	}
}
