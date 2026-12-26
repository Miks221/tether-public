package cursoracct

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/cursor/adapters"
	_ "github.com/Miks221/tether-public/internal/cursor/adapters/v3_23_12"
	v32 "github.com/Miks221/tether-public/internal/cursor/adapters/v3_32_24"
	"github.com/Miks221/tether-public/internal/cursor/db"
)

func shape32(t *testing.T) adapters.LoginShape {
	t.Helper()
	a, ok := adapters.For("3.32.25")
	if !ok || a.LoginShape == nil {
		t.Fatal("3.32.25 has no login shape")
	}
	return a.LoginShape()
}

func shapedDesktop(p string, l Launcher, sh adapters.LoginShape) *Desktop {
	return &Desktop{DBPath: p, Launcher: l, Shape: &sh}
}

func digestOf(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func TestSigninEncrypted(t *testing.T) {
	sh := shape32(t)
	ctx := context.Background()
	refresh := sh.EncryptedPrefix + "refresh-blob"
	access := sh.EncryptedPrefix + "access-blob"
	want := sh.SubjectPrefix + "enc"
	p := stateDB(t, map[string]string{
		keyAccess: access, keyRefresh: refresh,
		sh.IdentityKeys[0]: want,
		keyEmail:           "enc@example.com",
	})
	sub, email, dig := shapedDesktop(p, &fakeLauncher{}, sh).Signin(ctx)
	if sub != want || email != "enc@example.com" || dig != digestOf(refresh) {
		t.Fatalf("signin %q %q digest-match %v", sub, email, dig == digestOf(refresh))
	}
	who, whoEmail := shapedDesktop(p, &fakeLauncher{}, sh).Who(ctx)
	if who != sub || whoEmail != email {
		t.Fatalf("who %q %q", who, whoEmail)
	}

	// no qualified membership row: the email is display only
	for _, member := range []string{"", "only@example.com", "not-a-subject", sh.SubjectPrefix} {
		rows := map[string]string{keyAccess: access, keyRefresh: refresh, keyEmail: "only@example.com"}
		if member != "" {
			rows[sh.IdentityKeys[0]] = member
		}
		p = stateDB(t, rows)
		sub, email, dig = shapedDesktop(p, &fakeLauncher{}, sh).Signin(ctx)
		if sub != "" || email != "only@example.com" || dig != "" {
			t.Fatalf("member %q -> %q %q digest-empty %v", member, sub, email, dig == "")
		}
		who, whoEmail = shapedDesktop(p, &fakeLauncher{}, sh).Who(ctx)
		if who != "" || whoEmail != "only@example.com" {
			t.Fatalf("who member %q -> %q %q", member, who, whoEmail)
		}
	}

	// a plaintext JWT still names its subject, even when an identity row disagrees
	plain := session("auth0|user_plain", "p@example.com")
	p = stateDB(t, map[string]string{
		keyAccess: plain.AccessToken, keyRefresh: plain.RefreshToken,
		sh.IdentityKeys[0]: "auth0|other", keyEmail: "p@example.com",
	})
	sub, _, _ = shapedDesktop(p, &fakeLauncher{}, sh).Signin(ctx)
	if sub != "auth0|user_plain" {
		t.Fatalf("plaintext subject %q", sub)
	}
}

func TestReadEncryptedRefused(t *testing.T) {
	sh := shape32(t)
	blob := sh.EncryptedPrefix + "access-blob"
	p := stateDB(t, map[string]string{
		keyAccess: blob, keyRefresh: sh.EncryptedPrefix + "refresh-blob",
		sh.IdentityKeys[0]: "auth0|user_enc", keyEmail: "enc@example.com",
	})
	_, err := shapedDesktop(p, &fakeLauncher{}, sh).Read(context.Background())
	if !errors.Is(err, ErrEncrypted) || errors.Is(err, ErrBadSession) || strings.Contains(err.Error(), "access-blob") || strings.Contains(err.Error(), "not a Cursor") {
		t.Fatalf("read encrypted: %v", err)
	}
}

func TestReadDeviceBoundRefused(t *testing.T) {
	sh := shape32(t)
	plain := session("auth0|user_01", "one@x.com")
	bound := sh.DeviceBoundRefreshPrefix + "bound-token-value"
	p := stateDB(t, map[string]string{keyAccess: plain.AccessToken, keyRefresh: bound, keyEmail: "one@x.com"})
	_, err := shapedDesktop(p, &fakeLauncher{}, sh).Read(context.Background())
	if !errors.Is(err, ErrDeviceBound) || errors.Is(err, ErrBadSession) || strings.Contains(err.Error(), "bound-token-value") || strings.Contains(err.Error(), "not a Cursor") {
		t.Fatalf("read device-bound: %v", err)
	}
}

func TestWriteDropsDpopRows(t *testing.T) {
	sh := shape32(t)
	if len(sh.DeviceKeyRows) < 2 {
		t.Fatal("device key rows")
	}
	cur := session("auth0|user_01", "one@x.com")
	rows := map[string]string{keyAccess: cur.AccessToken, keyRefresh: cur.RefreshToken, keyEmail: "one@x.com", "cursorAuth/cachedTeam": `{"teamId":7}`}
	for _, k := range sh.DeviceKeyRows {
		rows[k] = "device-key-material"
	}
	p := stateDB(t, rows)
	d := shapedDesktop(p, &fakeLauncher{}, sh)
	got, err := d.Read(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range sh.DeviceKeyRows {
		if _, ok := got.Rows[k]; ok {
			t.Fatalf("captured rows kept %s", k)
		}
	}
	next := session("auth0|user_02", "two@x.com")
	for _, k := range sh.DeviceKeyRows {
		if next.Rows == nil {
			next.Rows = map[string]string{}
		}
		next.Rows[k] = "should-not-land"
	}
	next.Rows["cursorAuth/cachedTeam"] = `{"teamId":9}`
	if _, err := d.Switch(context.Background(), next, false); err != nil {
		t.Fatal(err)
	}
	after := readDB(t, p)
	for _, k := range sh.DeviceKeyRows {
		if after[k] != "" {
			t.Fatalf("cold write left %s", k)
		}
	}
	if after["cursorAuth/cachedTeam"] != `{"teamId":9}` || after[keyEmail] != "two@x.com" {
		t.Fatalf("other rows: team %q email %q", after["cursorAuth/cachedTeam"], after[keyEmail])
	}
}

func TestCheckRejectsSessionRTBeforeOpaque(t *testing.T) {
	sh := shape32(t)
	opaque := strings.Repeat("Ab3_-", 8) // alloc: fake test fixture
	s := session("auth0|user_01", "a@x.com")
	s.RefreshToken = opaque
	if err := s.Check(); err != nil {
		t.Fatalf("opaque: %v", err)
	}
	s.RefreshToken = sh.DeviceBoundRefreshPrefix + opaque
	if err := s.Check(); !errors.Is(err, ErrDeviceBound) || errors.Is(err, ErrBadSession) || strings.Contains(err.Error(), opaque) {
		t.Fatalf("prefixed: %v", err)
	}
	s.RefreshToken = sh.DeviceBoundRefreshPrefix
	if err := s.Check(); !errors.Is(err, ErrDeviceBound) || errors.Is(err, ErrBadSession) || strings.Contains(err.Error(), sh.DeviceBoundRefreshPrefix) {
		t.Fatalf("short prefix: %v", err)
	}
	s = session("auth0|user_01", "a@x.com")
	s.AccessToken = sh.EncryptedPrefix + "cipher-blob"
	s.RefreshToken = opaque
	if err := s.Check(); !errors.Is(err, ErrEncrypted) || errors.Is(err, ErrBadSession) || strings.Contains(err.Error(), "cipher-blob") || strings.Contains(err.Error(), opaque) {
		t.Fatalf("encrypted access: %v", err)
	}
	s = session("auth0|user_01", "a@x.com")
	s.RefreshToken = sh.EncryptedPrefix + "refresh-blob"
	if err := s.Check(); !errors.Is(err, ErrEncrypted) || errors.Is(err, ErrBadSession) || strings.Contains(err.Error(), "refresh-blob") {
		t.Fatalf("encrypted refresh: %v", err)
	}
}

func TestCheckRejectsSessionRT(t *testing.T) {
	sh := shape32(t)
	s := session("auth0|user_01", "a@x.com")
	s.RefreshToken = sh.DeviceBoundRefreshPrefix + strings.Repeat("a", 24)
	if !errors.Is(s.Check(), ErrDeviceBound) || strings.Contains(s.Check().Error(), "aaaa") {
		t.Fatalf("check: %v", s.Check())
	}
	if _, err := FromSecret(s.Secret()); !errors.Is(err, ErrDeviceBound) || strings.Contains(err.Error(), "aaaa") {
		t.Fatalf("pool read: %v", err)
	}
	s = session("auth0|user_01", "a@x.com")
	s.AccessToken = sh.EncryptedPrefix + "cipher-blob"
	if !errors.Is(s.Check(), ErrEncrypted) || strings.Contains(s.Check().Error(), "cipher-blob") {
		t.Fatalf("encrypted check: %v", s.Check())
	}
}

func TestWebLoginDeviceBoundRefused(t *testing.T) {
	sh := shape32(t)
	access := session("auth0|user_01", "").AccessToken
	refresh := sh.DeviceBoundRefreshPrefix + "poll-refresh-value"
	polls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		polls++
		json.NewEncoder(w).Encode(map[string]string{"accessToken": access, "refreshToken": refresh})
	}))
	defer srv.Close()
	c := &Client{EP: Endpoints{Web: "https://cursor.example", API: srv.URL}, Sleep: noSleep}
	p, err := c.Begin()
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Wait(context.Background(), p, time.Minute)
	if !errors.Is(err, ErrDeviceBound) || strings.Contains(err.Error(), "poll-refresh-value") || polls != 1 {
		t.Fatalf("wait: %v polls %d", err, polls)
	}
}

func TestSwitchNeedsRestart(t *testing.T) {
	sh := shape32(t)
	if sh.TokenDeeplink {
		t.Fatal("3.32.25 still accepts a token deeplink")
	}
	cur := session("auth0|user_01", "one@x.com")
	p := stateDB(t, map[string]string{keyAccess: cur.AccessToken, keyRefresh: cur.RefreshToken, keyEmail: "one@x.com"})
	l := &fakeLauncher{running: true}
	d := shapedDesktop(p, l, sh)
	d.Verify = time.Hour
	next := session("auth0|user_02", "two@x.com")
	start := time.Now()
	method, err := d.Switch(context.Background(), next, false)
	if time.Since(start) > 2*time.Second || !errors.Is(err, ErrNeedsRestart) || method != "" || len(l.opened) != 0 {
		t.Fatalf("hot: method %q err %v opened %d", method, err, len(l.opened))
	}
	if readDB(t, p)[keyAccess] != cur.AccessToken {
		t.Fatal("desktop changed")
	}
	// not running: still a cold write; restart still restarts and does not open a deeplink
	cold := &fakeLauncher{}
	if method, err := shapedDesktop(p, cold, sh).Switch(context.Background(), next, false); err != nil || method != MethodCold || len(cold.opened) != 0 {
		t.Fatalf("cold: %v %s", err, method)
	}
	p = stateDB(t, map[string]string{keyAccess: cur.AccessToken, keyRefresh: cur.RefreshToken, keyEmail: "one@x.com"})
	restart := &fakeLauncher{running: true}
	if method, err := shapedDesktop(p, restart, sh).Switch(context.Background(), next, true); err != nil || method != MethodRestart || restart.restarts != 1 || len(restart.opened) != 0 {
		t.Fatalf("restart: %v %s opened %d", err, method, len(restart.opened))
	}
}

func TestSwitchEmptyVersionUsesProbe(t *testing.T) {
	cur := session("auth0|user_01", "one@x.com")
	p := stateDB(t, map[string]string{keyAccess: cur.AccessToken, keyRefresh: cur.RefreshToken, keyEmail: "one@x.com"})
	next := session("auth0|user_02", "two@x.com")
	probes := 0
	l := &fakeLauncher{running: true}
	d := &Desktop{
		DBPath: p, Launcher: l, Version: "3.32.25",
		Installed: func() string { probes++; return "3.23.12" },
	}
	method, err := d.Switch(context.Background(), next, false)
	if probes != 0 || !errors.Is(err, ErrNeedsRestart) || method != "" || len(l.opened) != 0 {
		t.Fatalf("configured: probes %d method %q err %v opened %d", probes, method, err, len(l.opened))
	}

	d.Version = ""
	ver := "3.32.25"
	d.Installed = func() string { probes++; return ver }
	start := time.Now()
	method, err = d.Switch(context.Background(), next, false)
	if probes != 1 || time.Since(start) > 2*time.Second || !errors.Is(err, ErrNeedsRestart) || method != "" || len(l.opened) != 0 {
		t.Fatalf("probed: probes %d method %q err %v opened %d", probes, method, err, len(l.opened))
	}
	if readDB(t, p)[keyAccess] != cur.AccessToken {
		t.Fatal("desktop changed")
	}

	ver = "3.23.12"
	seen := probes
	l.onOpen = func(string) {
		go func() {
			time.Sleep(30 * time.Millisecond)
			h, err := sql.Open("sqlite", db.WriteDSN(p))
			if err != nil {
				return
			}
			defer h.Close()
			_, _ = h.Exec(`INSERT OR REPLACE INTO ItemTable VALUES (?, ?)`, keyAccess, next.AccessToken)
		}()
	}
	d.Verify = 3 * time.Second
	d.Every = 15 * time.Millisecond
	method, err = d.Switch(context.Background(), next, false)
	if probes <= seen || err != nil || method != MethodHot || len(l.opened) != 1 {
		t.Fatalf("probed again: probes %d method %q err %v opened %d", probes, method, err, len(l.opened))
	}
}

func TestSwitchUnprobedEncryptedStore(t *testing.T) {
	sh := shape32(t)
	next := session("auth0|user_02", "two@x.com")
	plain := session("auth0|user_01", "one@x.com")
	cases := []struct {
		name, access, refresh string
	}{
		{"encrypted", sh.EncryptedPrefix + "access-blob", sh.EncryptedPrefix + "refresh-blob"},
		{"device-bound", plain.AccessToken, sh.DeviceBoundRefreshPrefix + "bound-token-value"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := stateDB(t, map[string]string{keyAccess: c.access, keyRefresh: c.refresh, keyEmail: "enc@example.com"})
			probes := 0
			l := &fakeLauncher{running: true}
			d := &Desktop{DBPath: p, Launcher: l, Installed: func() string { probes++; return "  " }}
			method, err := d.Switch(context.Background(), next, false)
			if probes != 1 || !errors.Is(err, ErrNeedsRestart) || method != "" || len(l.opened) != 0 {
				t.Fatalf("probes %d method %q err %v opened %d", probes, method, err, len(l.opened))
			}
			if readDB(t, p)[keyAccess] != c.access {
				t.Fatal("desktop changed")
			}
		})
	}
}

func TestSigninRefreshRewriteKeepsSubject(t *testing.T) {
	sh := shape32(t)
	id := sh.SubjectPrefix + "same"
	access := sh.EncryptedPrefix + "access-blob"
	refresh := sh.EncryptedPrefix + "refresh-one"
	p := stateDB(t, map[string]string{
		keyAccess: access, keyRefresh: refresh,
		sh.IdentityKeys[0]: id, keyEmail: "same@example.com",
	})
	d := shapedDesktop(p, &fakeLauncher{}, sh)
	sub, email, dig := d.Signin(context.Background())
	if sub != id || email != "same@example.com" || dig != digestOf(refresh) {
		t.Fatalf("first subject %q email %q", sub, email)
	}
	refresh2 := sh.EncryptedPrefix + "refresh-two"
	h, err := sql.Open("sqlite", db.WriteDSN(p))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.Exec(`INSERT OR REPLACE INTO ItemTable VALUES (?, ?)`, keyRefresh, refresh2); err != nil {
		h.Close()
		t.Fatal(err)
	}
	h.Close()
	sub2, email2, dig2 := d.Signin(context.Background())
	if sub2 != sub || email2 != email || dig2 == dig || dig2 != digestOf(refresh2) {
		t.Fatalf("rewrite subject %q email %q digest-changed %v", sub2, email2, dig2 != dig)
	}
}

func TestSigninIdentityKeyNotProof(t *testing.T) {
	sh := shape32(t)
	ctx := context.Background()
	refresh := sh.EncryptedPrefix + "refresh-row"
	access := sh.EncryptedPrefix + "access-row"
	p := stateDB(t, map[string]string{
		keyAccess: access, keyRefresh: refresh,
		sh.IdentityKeys[0]: sh.SubjectPrefix + "one",
		keyEmail:           "one@example.com",
	})
	d := shapedDesktop(p, &fakeLauncher{}, sh)
	put := func(key, val string) {
		t.Helper()
		h, err := sql.Open("sqlite", db.WriteDSN(p))
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close()
		if _, err := h.Exec(`INSERT OR REPLACE INTO ItemTable VALUES (?, ?)`, key, val); err != nil {
			t.Fatal(err)
		}
	}
	sub, email, dig, row := d.Observe(ctx)
	gotSub, gotEmail, gotDig := d.Signin(ctx)
	if sub != sh.SubjectPrefix+"one" || email != "one@example.com" || dig != digestOf(refresh) || row != dig || gotSub != sub || gotEmail != email || gotDig != dig {
		t.Fatalf("signin %q %q row-match %v", sub, email, row == dig)
	}
	put(sh.IdentityKeys[0], sh.SubjectPrefix+"two")
	put(keyEmail, "two@example.com")
	sub2, email2, dig2, row2 := d.Observe(ctx)
	if sub2 == sub || email2 == email || dig2 != dig || row2 != row || RefreshChanged(row, row2, sub2) {
		t.Fatalf("identity rewrite subject-changed %v digest-same %v row-same %v counted %v", sub2 != sub, dig2 == dig, row2 == row, RefreshChanged(row, row2, sub2))
	}

	// no subject yet: filling the key makes the display digest appear, the row does not move
	p = stateDB(t, map[string]string{keyAccess: access, keyRefresh: refresh, keyEmail: "old@example.com"})
	d = shapedDesktop(p, &fakeLauncher{}, sh)
	sub, email, dig, row = d.Observe(ctx)
	if sub != "" || email != "old@example.com" || dig != "" || row != digestOf(refresh) {
		t.Fatalf("unsigned subject %q digest-empty %v row %v", sub, dig == "", row == digestOf(refresh))
	}
	put(sh.IdentityKeys[0], sh.SubjectPrefix+"filled")
	sub, _, dig, row2 = d.Observe(ctx)
	if sub != sh.SubjectPrefix+"filled" || dig != row || row2 != row || RefreshChanged(row, row2, sub) {
		t.Fatalf("filled key counted %v digest-is-row %v row-same %v", RefreshChanged(row, row2, sub), dig == row, row2 == row)
	}
	next := refresh + "-next"
	put(keyRefresh, next)
	sub, _, dig, row3 := d.Observe(ctx)
	if dig != digestOf(next) || row3 != dig || !RefreshChanged(row, row3, sub) {
		t.Fatalf("refresh rewrite counted %v", RefreshChanged(row, row3, sub))
	}
}

func TestLoginShapeOnlyInAdapter(t *testing.T) {
	markers := []string{
		"cursor-safe-storage:" + "v1:",
		"session_" + "rt_",
		"cursorAuth/" + "dpopKey",
	}
	root := moduleRoot(t)
	var outside []string
	found := map[string]bool{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "vendor", "node_modules", "dist", "target":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, ".js") && !strings.HasSuffix(path, ".cjs") && !strings.HasSuffix(path, ".md") {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		allowed := strings.HasPrefix(rel, filepath.Join("internal", "cursor", "adapters")+string(os.PathSeparator))
		for _, m := range markers {
			if bytes.Contains(b, []byte(m)) {
				if allowed {
					found[m] = true
				} else {
					outside = append(outside, rel)
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(outside) > 0 {
		t.Fatalf("markers outside adapters: %s", strings.Join(outside, ", "))
	}
	for _, m := range markers {
		if !found[m] {
			t.Fatalf("adapter did not define a required marker (%d bytes)", len(m))
		}
	}
	a24, ok24 := adapters.For("3.32.24")
	a25, ok25 := adapters.For("3.32.25")
	a23, ok23 := adapters.For("3.23.12")
	if !ok24 || !ok25 || !ok23 || a24.LoginShape == nil || a25.LoginShape == nil || a23.LoginShape == nil {
		t.Fatal("login shape not registered")
	}
	s24, s25, s23 := a24.LoginShape(), a25.LoginShape(), a23.LoginShape()
	if s24.TokenDeeplink || s25.TokenDeeplink || s24.EncryptedPrefix == "" || s24.EncryptedPrefix != s25.EncryptedPrefix || s24.DeviceBoundRefreshPrefix == "" || s24.SubjectPrefix == "" || s24.SubjectPrefix != s25.SubjectPrefix || len(s24.IdentityKeys) != 1 || len(s24.DeviceKeyRows) < 2 {
		t.Fatal("3.32 shape")
	}
	if _, ok := s24.AccountID("person@example.com"); ok {
		t.Fatal("email accepted as a subject")
	}
	if _, ok := s24.AccountID(s24.SubjectPrefix); ok {
		t.Fatal("bare prefix accepted as a subject")
	}
	if id, ok := s24.AccountID(s24.SubjectPrefix + "abc"); !ok || id != s24.SubjectPrefix+"abc" {
		t.Fatal("subject prefix")
	}
	if !s23.TokenDeeplink || s23.EncryptedPrefix != "" || s23.DeviceBoundRefreshPrefix != "" || s23.SubjectPrefix != "" {
		t.Fatal("3.23.12 plaintext shape")
	}
	if v32.LoginShape().EncryptedPrefix == "" {
		t.Fatal("version package did not define the encrypted prefix")
	}
}

func moduleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found")
		}
		dir = parent
	}
}
