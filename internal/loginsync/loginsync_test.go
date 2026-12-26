package loginsync

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/cursor/adapters"
	_ "github.com/Miks221/tether-public/internal/cursor/adapters/v3_23_12"
	"github.com/Miks221/tether-public/internal/cursor/db"
	_ "modernc.org/sqlite"
)

var testNow = time.Date(2026, 10, 27, 8, 0, 0, 0, time.UTC)

func encodedJWT(payload any) string {
	b, _ := json.Marshal(payload)
	return base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"FAKE"}`)) + "." + base64.RawURLEncoding.EncodeToString(b) + ".FAKE-signature"
}
func fakeJWT(sub string, exp time.Time, marker string) string {
	b, _ := json.Marshal(map[string]any{"type": "session", "sub": sub, "exp": exp.Unix(), "fake": marker})
	return base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"FAKE"}`)) + "." + base64.RawURLEncoding.EncodeToString(b) + ".FAKE-signature"
}
func writeJSON(t *testing.T, p string, v any) {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(p, b, 0600); err != nil {
		t.Fatal(err)
	}
}
func fixture(t *testing.T, app string) (config.Node, *Manager) {
	t.Helper()
	root := t.TempDir()
	c := config.Default()
	c.Paths.State = filepath.Join(root, "state")
	c.Cursor.Version = "3.23.12"
	c.LoginSync.Cursor = config.LoginSyncApp{Enabled: app == "cursor", DesktopStore: filepath.Join(root, "desktop.db"), CLIStore: filepath.Join(root, "auth.json")}
	c.LoginSync.Kiro = config.LoginSyncApp{Enabled: app == "kiro", DesktopStore: filepath.Join(root, "desktop.json"), CLIStore: filepath.Join(root, "data.sqlite3")}
	m := New(c, nil)
	m.now = func() time.Time { return testNow }
	return c, m
}
func cursorSource(t *testing.T, c config.Node, sub string, exp time.Time) (string, string) {
	t.Helper()
	p := c.LoginSync.Cursor.DesktopStore
	h, err := sql.Open("sqlite", p)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if _, err = h.Exec("CREATE TABLE IF NOT EXISTS ItemTable(key TEXT PRIMARY KEY,value BLOB)"); err != nil {
		t.Fatal(err)
	}
	a, r := fakeJWT(sub, exp, "access"), fakeJWT(sub, exp, "refresh")
	aMapping, ok := adapters.For(c.Cursor.Version)
	if !ok || aMapping.LoginMapping == nil {
		t.Fatal("missing login mapping")
	}
	m := aMapping.LoginMapping()
	for k, v := range map[string]string{m.AuthAccessTokenKey: a, m.AuthRefreshTokenKey: r, m.AuthEmailKey: "arbitrary@example.com"} {
		if _, err = h.Exec("INSERT OR REPLACE INTO ItemTable VALUES(?,?)", k, v); err != nil {
			t.Fatal(err)
		}
	}
	return a, r
}
func kiroSource(t *testing.T, c config.Node, social bool, exp time.Time) {
	t.Helper()
	d := map[string]any{"accessToken": "access-FAKE-1", "refreshToken": "refresh-FAKE-1", "expiresAt": exp.Format(time.RFC3339Nano), "authMethod": "IdC", "provider": "BuilderId", "clientIdHash": strings.Repeat("a", 40)}
	if social {
		d["authMethod"] = "social"
		d["provider"] = "Github"
		d["profileArn"] = "arn:FAKE:profile:123456789"
	} else {
		writeJSON(t, filepath.Join(filepath.Dir(c.LoginSync.Kiro.DesktopStore), strings.Repeat("a", 40)+".json"), map[string]any{"clientId": "client-FAKE-12345678", "clientSecret": "secret-FAKE-1", "expiresAt": testNow.Add(24 * time.Hour).Format(time.RFC3339Nano)})
	}
	writeJSON(t, c.LoginSync.Kiro.DesktopStore, d)
}
func kiroDB(t *testing.T, p string) {
	t.Helper()
	h, err := sql.Open("sqlite", p)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if _, err = h.Exec("CREATE TABLE auth_kv(key TEXT PRIMARY KEY,value TEXT)"); err != nil {
		t.Fatal(err)
	}
}
func wantResult(t *testing.T, m *Manager, app string, opt Options, action, reason string) Result {
	t.Helper()
	opt.App = app
	r := m.Sync(context.Background(), opt)
	if len(r) != 1 || r[0].Action != action || r[0].Reason != reason {
		t.Fatalf("want %s:%s got %+v", action, reason, r)
	}
	return r[0]
}
func TestCursorPolicy(t *testing.T) {
	for _, tc := range []struct {
		name, targetSub      string
		source, target       time.Duration
		force, disabled, dry bool
		action, reason       string
	}{
		{name: "missing", source: 2 * time.Hour, action: "written"},
		{name: "refresh", source: 2 * time.Hour, target: time.Hour, targetSub: "account-FAKE-123456", action: "written"},
		{name: "different", source: 2 * time.Hour, target: time.Hour, targetSub: "other-FAKE-123456", action: "skipped", reason: "different_account"},
		{name: "force", source: 2 * time.Hour, target: time.Hour, targetSub: "other-FAKE-123456", force: true, action: "written"},
		{name: "expired source", source: -time.Hour, action: "skipped", reason: "source_expired"},
		{name: "disabled", source: 2 * time.Hour, disabled: true, action: "skipped", reason: "disabled"},
		{name: "dry run", source: 2 * time.Hour, dry: true, action: "written"},
		{name: "older source", source: time.Hour, target: 2 * time.Hour, targetSub: "account-FAKE-123456", action: "skipped", reason: "up_to_date"},
		{name: "expired target", source: time.Hour, target: -time.Hour, targetSub: "other-FAKE-123456", action: "written"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, m := fixture(t, "cursor")
			a, _ := cursorSource(t, c, "account-FAKE-123456", testNow.Add(tc.source))
			if tc.targetSub != "" {
				writeJSON(t, c.LoginSync.Cursor.CLIStore, map[string]any{"accessToken": fakeJWT(tc.targetSub, testNow.Add(tc.target), "a"), "refreshToken": fakeJWT(tc.targetSub, testNow.Add(tc.target), "r")})
			}
			if tc.disabled {
				c.LoginSync.Cursor.Enabled = false
				m = New(c, nil)
				m.now = func() time.Time { return testNow }
			}
			before, _ := os.ReadFile(c.LoginSync.Cursor.CLIStore)
			srcBefore, _ := os.ReadFile(c.LoginSync.Cursor.DesktopStore)
			r := wantResult(t, m, "cursor", Options{DryRun: tc.dry, Force: tc.force}, tc.action, tc.reason)
			if r.DryRun != tc.dry {
				t.Fatal("dry run flag")
			}
			after, _ := os.ReadFile(c.LoginSync.Cursor.CLIStore)
			if tc.dry || tc.action != "written" {
				if !bytes.Equal(before, after) {
					t.Fatal("unexpected target write")
				}
				if _, err := os.Stat(c.Paths.State); !os.IsNotExist(err) {
					t.Fatal("unexpected state write")
				}
			} else if !bytes.Contains(after, []byte(a)) {
				t.Fatal("target not updated")
			}
			srcAfter, _ := os.ReadFile(c.LoginSync.Cursor.DesktopStore)
			if !bytes.Equal(srcBefore, srcAfter) {
				t.Fatal("desktop changed")
			}
		})
	}
}
func TestCursorPreserveLogoutAndNoSecrets(t *testing.T) {
	c, m := fixture(t, "cursor")
	a, r := cursorSource(t, c, "account-FAKE-123456", testNow.Add(time.Hour))
	writeJSON(t, c.LoginSync.Cursor.CLIStore, map[string]any{"apiKey": "api-FAKE-1", "bedrockCredentials": map[string]string{"value": "bedrock-FAKE-1"}})
	var logs bytes.Buffer
	m.log = slog.New(slog.NewTextHandler(&logs, nil))
	wantResult(t, m, "cursor", Options{}, "written", "")
	raw, err := os.ReadFile(c.LoginSync.Cursor.CLIStore)
	if err != nil {
		t.Fatal(err)
	}
	var value map[string]any
	if err = json.Unmarshal(raw, &value); err != nil || value["apiKey"] != "api-FAKE-1" || value["bedrockCredentials"] == nil {
		t.Fatal("extra fields lost")
	}
	states := m.Status(context.Background())
	j, _ := json.Marshal(states)
	var text bytes.Buffer
	PrintStatus(&text, states)
	for _, secret := range []string{a, r, "api-FAKE-1", "bedrock-FAKE-1", "arbitrary@example.com", "account-FAKE-123456"} {
		for _, out := range []string{logs.String(), string(j), text.String()} {
			if strings.Contains(out, secret) {
				t.Fatal("secret in output")
			}
		}
	}
	if !strings.Contains(string(j), "ar***@example.com") {
		t.Fatal("email not masked")
	}
	if err = os.Remove(c.LoginSync.Cursor.CLIStore); err != nil {
		t.Fatal(err)
	}
	// Recreate the manager: the write-once guard survives process restarts.
	m = New(c, nil)
	m.now = func() time.Time { return testNow }
	wantResult(t, m, "cursor", Options{Force: true}, "skipped", "already_written")
	if _, err = os.Stat(c.LoginSync.Cursor.CLIStore); !os.IsNotExist(err) {
		t.Fatal("logout overwritten")
	}
}
func TestKiroFormatsAndStoreInitialization(t *testing.T) {
	for _, social := range []bool{false, true} {
		t.Run(map[bool]string{false: "IdC", true: "social"}[social], func(t *testing.T) {
			c, m := fixture(t, "kiro")
			kiroSource(t, c, social, testNow.Add(time.Hour))
			wantResult(t, m, "kiro", Options{}, "error", "cli_store_uninitialized")
			if _, err := os.Stat(c.LoginSync.Kiro.CLIStore); !os.IsNotExist(err) {
				t.Fatal("created database")
			}
			kiroDB(t, c.LoginSync.Kiro.CLIStore)
			h, err := sql.Open("sqlite", c.LoginSync.Kiro.CLIStore)
			if err != nil {
				t.Fatal(err)
			}
			defer h.Close()
			for _, key := range []string{"kirocli:odic:token", "kirocli:social:token", "codewhisperer:odic:token"} {
				if _, err = h.Exec("INSERT INTO auth_kv VALUES(?,?)", key, `{}`); err != nil {
					t.Fatal(err)
				}
			}
			wantResult(t, m, "kiro", Options{}, Skipped, TargetUnrecognized)
			wantResult(t, m, "kiro", Options{Force: true}, "written", "")
			key := "kirocli:odic:token"
			if social {
				key = "kirocli:social:token"
			}
			var raw string
			if err = h.QueryRow("SELECT value FROM auth_kv WHERE key=?", key).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			var v map[string]any
			if err = json.Unmarshal([]byte(raw), &v); err != nil {
				t.Fatal(err)
			}
			if v["access_token"] != "access-FAKE-1" || v["refresh_token"] != "refresh-FAKE-1" || v["expires_at"] == nil {
				t.Fatal("wrong token schema")
			}
			if social && v["provider"] != "github" {
				t.Fatal("provider must be lowercase")
			}
			if !social && (v["oauth_flow"] != "Pkce" || v["start_url"] != "https://view.awsapps.com/start") {
				t.Fatal("wrong IdC schema")
			}
			var count int
			if err = h.QueryRow("SELECT count(*) FROM auth_kv WHERE key IN ('kirocli:odic:token','kirocli:social:token','codewhisperer:odic:token')").Scan(&count); err != nil || count != 1 {
				t.Fatal("conflicting token rows")
			}
			if !social {
				if err = h.QueryRow("SELECT value FROM auth_kv WHERE key='kirocli:odic:device-registration'").Scan(&raw); err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(raw, "client_secret_expires_at") {
					t.Fatal("registration schema")
				}
			}
		})
	}
}
func TestCursorAuthReaderIsReadOnly(t *testing.T) {
	c, _ := fixture(t, "cursor")
	cursorSource(t, c, "sub-FAKE", testNow.Add(time.Hour))
	r, err := db.Open(c.LoginSync.Cursor.DesktopStore, mustLoginMapping(t, c.Cursor.Version), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err = r.ReadAuth(context.Background()); err != nil {
		t.Fatal(err)
	}
	h, err := sql.Open("sqlite", db.DSN(c.LoginSync.Cursor.DesktopStore))
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if _, err = h.Exec("DELETE FROM ItemTable"); err == nil {
		t.Fatal("read-only DSN allowed write")
	}
}
