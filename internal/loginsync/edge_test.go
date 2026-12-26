package loginsync

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/config"
	_ "github.com/Miks221/tether-public/internal/cursor/adapters/v3_23_12"
)

func TestCursorInvalidSources(t *testing.T) {
	for _, kind := range []string{"absent", "empty", "malformed", "different subjects", "wrong type", "missing exp", "expired refresh", "missing sub"} {
		t.Run(kind, func(t *testing.T) {
			c, m := fixture(t, "cursor")
			if kind != "absent" {
				cursorSource(t, c, "account-FAKE-123456", testNow.Add(time.Hour))
				h, err := sql.Open("sqlite", c.LoginSync.Cursor.DesktopStore)
				if err != nil {
					t.Fatal(err)
				}
				defer h.Close()
				mapping := mustLoginMapping(t, c.Cursor.Version)
				key := mapping.AuthAccessTokenKey
				value := ""
				switch kind {
				case "empty":
				case "malformed":
					value = "token-FAKE-invalid"
				case "different subjects":
					value = fakeJWT("other-FAKE", testNow.Add(time.Hour), "a")
				case "expired refresh":
					key = mapping.AuthRefreshTokenKey
					value = fakeJWT("account-FAKE-123456", testNow.Add(-time.Hour), "r")
				default:
					payload := map[string]any{"type": "session", "exp": testNow.Add(time.Hour).Unix(), "sub": "account-FAKE-123456"}
					if kind == "wrong type" {
						payload["type"] = "access"
					}
					if kind == "missing exp" {
						delete(payload, "exp")
					}
					if kind == "missing sub" {
						delete(payload, "sub")
					}
					value = encodedJWT(payload)
				}
				if _, err = h.Exec("UPDATE ItemTable SET value=? WHERE key=?", value, key); err != nil {
					t.Fatal(err)
				}
			}
			reason := SourceInvalid
			if kind == "absent" || kind == "empty" {
				reason = SourceMissing
			}
			if kind == "expired refresh" {
				reason = SourceExpired
			}
			wantResult(t, m, "cursor", Options{Force: true}, Skipped, reason)
			if _, err := os.Stat(c.LoginSync.Cursor.CLIStore); !os.IsNotExist(err) {
				t.Fatal("invalid source wrote target")
			}
		})
	}
}
func TestCursorMalformedTargetAndModes(t *testing.T) {
	c, m := fixture(t, "cursor")
	cursorSource(t, c, "account-FAKE", testNow.Add(time.Hour))
	if err := os.WriteFile(c.LoginSync.Cursor.CLIStore, []byte("malformed-FAKE"), 0644); err != nil {
		t.Fatal(err)
	}
	wantResult(t, m, "cursor", Options{}, Skipped, TargetUnrecognized)
	wantResult(t, m, "cursor", Options{Force: true}, Written, "")
	for _, p := range []string{c.LoginSync.Cursor.CLIStore, m.statePath()} {
		st, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS != "windows" && st.Mode().Perm() != 0600 {
			t.Fatalf("mode %v", st.Mode())
		}
	}
	files, err := filepath.Glob(filepath.Join(filepath.Dir(c.LoginSync.Cursor.CLIStore), ".*.tmp"))
	if err != nil || len(files) != 0 {
		t.Fatal("temporary files left behind")
	}
}
func TestKiroPolicy(t *testing.T) {
	for _, social := range []bool{false, true} {
		for _, kind := range []string{"refresh", "different", "force", "expired source", "expired target", "unchanged token", "older source", "logout", "dry run"} {
			t.Run(map[bool]string{false: "IdC/", true: "social/"}[social]+kind, func(t *testing.T) {
				c, m := fixture(t, "kiro")
				kiroDB(t, c.LoginSync.Kiro.CLIStore)
				kiroSource(t, c, social, testNow.Add(time.Hour))
				wantResult(t, m, "kiro", Options{}, Written, "")
				h, err := sql.Open("sqlite", c.LoginSync.Kiro.CLIStore)
				if err != nil {
					t.Fatal(err)
				}
				defer h.Close()
				key := idcToken
				if social {
					key = socialToken
				}
				b, err := os.ReadFile(c.LoginSync.Kiro.DesktopStore)
				if err != nil {
					t.Fatal(err)
				}
				var d map[string]any
				if json.Unmarshal(b, &d) != nil {
					t.Fatal("fixture")
				}
				d["accessToken"] = "access-FAKE-2"
				d["expiresAt"] = testNow.Add(2 * time.Hour).Format(time.RFC3339Nano)
				action, reason := Written, ""
				opt := Options{}
				switch kind {
				case "different", "force":
					if social {
						d["profileArn"] = "arn:OTHER-FAKE"
					} else {
						p := filepath.Join(filepath.Dir(c.LoginSync.Kiro.DesktopStore), strings.Repeat("a", 40)+".json")
						writeJSON(t, p, desktopRegistration{ID: "other-FAKE-client", Secret: "secret-FAKE-2", Expires: testNow.Add(24 * time.Hour).Format(time.RFC3339)}) // alloc: fake test fixture
					}
					if kind == "force" {
						opt.Force = true
					} else {
						action = Skipped
						reason = DifferentAccount
					}
				case "expired source":
					d["expiresAt"] = testNow.Add(-time.Hour).Format(time.RFC3339Nano)
					action = Skipped
					reason = SourceExpired
				case "expired target":
					var raw string
					if err = h.QueryRow("SELECT value FROM auth_kv WHERE key=?", key).Scan(&raw); err != nil {
						t.Fatal(err)
					}
					var tok map[string]any
					_ = json.Unmarshal([]byte(raw), &tok)
					tok["expires_at"] = testNow.Add(-time.Hour).Format(time.RFC3339Nano)
					j, _ := json.Marshal(tok)
					if _, err = h.Exec("UPDATE auth_kv SET value=? WHERE key=?", string(j), key); err != nil {
						t.Fatal(err)
					}
				case "unchanged token":
					d["accessToken"] = "access-FAKE-1"
					action = Skipped
					reason = AlreadyWritten
				case "older source":
					d["expiresAt"] = testNow.Add(30 * time.Minute).Format(time.RFC3339Nano)
					action = Skipped
					reason = UpToDate
				case "logout":
					d["accessToken"] = "access-FAKE-1"
					if _, err = h.Exec("DELETE FROM auth_kv WHERE key=?", key); err != nil {
						t.Fatal(err)
					}
					action = Skipped
					reason = AlreadyWritten
				case "dry run":
					opt.DryRun = true
				}
				writeJSON(t, c.LoginSync.Kiro.DesktopStore, d)
				before, _ := os.ReadFile(c.LoginSync.Kiro.CLIStore)
				stateBefore, _ := os.ReadFile(m.statePath())
				wantResult(t, m, "kiro", opt, action, reason)
				if opt.DryRun || action != Written {
					after, _ := os.ReadFile(c.LoginSync.Kiro.CLIStore)
					stateAfter, _ := os.ReadFile(m.statePath())
					if !bytes.Equal(before, after) || !bytes.Equal(stateBefore, stateAfter) {
						t.Fatal("skip or dry run mutated storage")
					}
				}
			})
		}
	}
}
func TestKiroMissingTableAndInvalidSources(t *testing.T) {
	t.Run("missing table", func(t *testing.T) {
		c, m := fixture(t, "kiro")
		kiroSource(t, c, false, testNow.Add(time.Hour))
		h, err := sql.Open("sqlite", c.LoginSync.Kiro.CLIStore)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close()
		if _, err = h.Exec("CREATE TABLE untouched(value TEXT)"); err != nil {
			t.Fatal(err)
		}
		wantResult(t, m, "kiro", Options{}, Error, CLIStoreUninitialized)
		var n int
		if err = h.QueryRow("SELECT count(*) FROM sqlite_master WHERE name='auth_kv'").Scan(&n); err != nil || n != 0 {
			t.Fatal("created auth table")
		}
	})
	for _, kind := range []string{"missing registration", "traversal hash", "invalid expiration", "missing profile", "missing secret", "unknown method", "unknown provider"} {
		t.Run(kind, func(t *testing.T) {
			c, m := fixture(t, "kiro")
			kiroSource(t, c, kind == "missing profile", testNow.Add(time.Hour))
			b, _ := os.ReadFile(c.LoginSync.Kiro.DesktopStore)
			var d map[string]any
			_ = json.Unmarshal(b, &d)
			switch kind {
			case "missing registration":
				if err := os.Remove(filepath.Join(filepath.Dir(c.LoginSync.Kiro.DesktopStore), strings.Repeat("a", 40)+".json")); err != nil {
					t.Fatal(err)
				}
			case "traversal hash":
				d["clientIdHash"] = "../outside"
			case "invalid expiration":
				d["expiresAt"] = "bad"
			case "missing profile":
				delete(d, "profileArn")
			case "missing secret":
				writeJSON(t, filepath.Join(filepath.Dir(c.LoginSync.Kiro.DesktopStore), strings.Repeat("a", 40)+".json"), map[string]string{"clientId": "client-FAKE"})
			case "unknown method":
				d["authMethod"] = "bad"
			case "unknown provider":
				d["provider"] = "bad"
			}
			writeJSON(t, c.LoginSync.Kiro.DesktopStore, d)
			wantResult(t, m, "kiro", Options{Force: true}, Skipped, SourceInvalid)
		})
	}
}
func TestKiroTransactionRollback(t *testing.T) {
	c, m := fixture(t, "kiro")
	kiroDB(t, c.LoginSync.Kiro.CLIStore)
	kiroSource(t, c, false, testNow.Add(time.Hour))
	h, err := sql.Open("sqlite", c.LoginSync.Kiro.CLIStore)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if _, err = h.Exec(`CREATE TRIGGER reject_token BEFORE INSERT ON auth_kv WHEN NEW.key='kirocli:odic:token' BEGIN SELECT RAISE(ABORT,'secret-FAKE-trigger'); END`); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	m.log = slog.New(slog.NewTextHandler(&logs, nil))
	wantResult(t, m, "kiro", Options{}, Error, StoreWriteFailed)
	var n int
	if err = h.QueryRow("SELECT count(*) FROM auth_kv").Scan(&n); err != nil || n != 0 {
		t.Fatal("partial transaction")
	}
	if strings.Contains(logs.String(), "secret-FAKE-trigger") {
		t.Fatal("driver error leaked")
	}
	if _, err = h.Exec("DROP TRIGGER reject_token"); err != nil {
		t.Fatal(err)
	}
	wantResult(t, m, "kiro", Options{}, Written, "")
}
func TestKiroOutputRedactionAndEnterprise(t *testing.T) {
	c, m := fixture(t, "kiro")
	kiroDB(t, c.LoginSync.Kiro.CLIStore)
	kiroSource(t, c, false, testNow.Add(time.Hour))
	b, _ := os.ReadFile(c.LoginSync.Kiro.DesktopStore)
	var d map[string]any
	_ = json.Unmarshal(b, &d)
	d["provider"] = "Enterprise"
	writeJSON(t, c.LoginSync.Kiro.DesktopStore, d)
	var logs bytes.Buffer
	m.log = slog.New(slog.NewTextHandler(&logs, nil))
	wantResult(t, m, "kiro", Options{}, Written, "")
	states := m.Status(context.Background())
	b, _ = json.Marshal(states)
	var text bytes.Buffer
	PrintStatus(&text, states)
	for _, secret := range []string{"access-FAKE-1", "refresh-FAKE-1", "secret-FAKE-1", "client-FAKE-12345678"} {
		for _, out := range []string{string(b), text.String(), logs.String()} {
			if strings.Contains(out, secret) {
				t.Fatal("secret leaked")
			}
		}
	}
	if !strings.Contains(string(b), "enterprise_start_url_unknown") {
		t.Fatal("enterprise warning missing")
	}
}
func TestPlatformPaths(t *testing.T) {
	home, _ := os.UserHomeDir()
	for _, tc := range []struct {
		app, platform, envkey, envvalue, want, kind string
		unsupported                                 bool
	}{
		{"cursor", "windows", "APPDATA", home, filepath.Join(home, "Cursor", "auth.json"), "file", false},
		{"cursor", "linux", "XDG_CONFIG_HOME", home, filepath.Join(home, "cursor", "auth.json"), "file", false},
		{"cursor", "linux", "", "", filepath.Join(home, ".config", "cursor", "auth.json"), "file", false},
		{"cursor", "darwin", "", "", "", "keychain", true},
		{"cursor", "darwin", "AGENT_CLI_CREDENTIAL_STORE", "file", filepath.Join(home, ".cursor", "auth.json"), "file", false},
		{"kiro", "windows", "LOCALAPPDATA", home, filepath.Join(home, "Kiro-Cli", "data.sqlite3"), "sqlite", false},
		{"kiro", "linux", "XDG_DATA_HOME", home, filepath.Join(home, "kiro-cli", "data.sqlite3"), "sqlite", false},
		{"kiro", "linux", "", "", filepath.Join(home, ".local", "share", "kiro-cli", "data.sqlite3"), "sqlite", false},
		{"kiro", "darwin", "", "", "", "sqlite", true},
	} {
		t.Run(tc.app+"/"+tc.platform+"/"+tc.envkey, func(t *testing.T) {
			a := makeApp(tc.app, config.Default(), tc.platform, func(k string) string {
				if k == tc.envkey {
					return tc.envvalue
				}
				return ""
			})
			if a.target != tc.want || a.storeKind != tc.kind || a.unsupported != tc.unsupported {
				t.Fatalf("wrong platform resolution: %+v", a)
			}
			if tc.unsupported && a.hint == "" {
				t.Fatal("missing hint")
			}
		})
	}
	for _, app := range []string{"cursor", "kiro"} {
		c, _ := fixture(t, app)
		a := makeApp(app, c, "darwin", func(string) string { return "" })
		if a.unsupported {
			t.Fatal("explicit store ignored")
		}
	}
}
func TestConcurrentManagersAndTargets(t *testing.T) {
	c, _ := fixture(t, "cursor")
	cursorSource(t, c, "account-FAKE", testNow.Add(time.Hour))
	var wg sync.WaitGroup
	results := make(chan Result, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			m := New(c, nil)
			m.now = func() time.Time { return testNow }
			results <- m.Sync(context.Background(), Options{App: "cursor"})[0]
		}()
	}
	wg.Wait()
	close(results)
	writes := 0
	for r := range results {
		if r.Action == Written {
			writes++
		} else if r.Reason != AlreadyWritten {
			t.Fatalf("unexpected race result %+v", r)
		}
	}
	if writes != 1 {
		t.Fatalf("got %d writes", writes)
	}
	c.LoginSync.Cursor.CLIStore = filepath.Join(filepath.Dir(c.LoginSync.Cursor.CLIStore), "second.json")
	m := New(c, nil)
	m.now = func() time.Time { return testNow }
	wantResult(t, m, "cursor", Options{}, Written, "")
}
func TestNoWritesToDesktopOrCorruptState(t *testing.T) {
	t.Run("desktop target", func(t *testing.T) {
		c, _ := fixture(t, "cursor")
		cursorSource(t, c, "account-FAKE", testNow.Add(time.Hour))
		c.LoginSync.Cursor.CLIStore = c.LoginSync.Cursor.DesktopStore
		m := New(c, nil)
		m.now = func() time.Time { return testNow }
		before, _ := os.ReadFile(c.LoginSync.Cursor.DesktopStore)
		wantResult(t, m, "cursor", Options{}, Error, StoreConflict)
		after, _ := os.ReadFile(c.LoginSync.Cursor.DesktopStore)
		if !bytes.Equal(before, after) {
			t.Fatal("desktop changed")
		}
	})
	t.Run("corrupt journal", func(t *testing.T) {
		c, m := fixture(t, "cursor")
		cursorSource(t, c, "account-FAKE", testNow.Add(time.Hour))
		if err := os.MkdirAll(c.Paths.State, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(m.statePath(), []byte("bad"), 0600); err != nil {
			t.Fatal(err)
		}
		wantResult(t, m, "cursor", Options{}, Error, StateReadFailed)
		if _, err := os.Stat(c.LoginSync.Cursor.CLIStore); !os.IsNotExist(err) {
			t.Fatal("wrote without guard")
		}
	})
}

func TestWriteOnceHistoryAcrossTargetsAndSourceRollback(t *testing.T) {
	c, m := fixture(t, "cursor")
	exp := testNow.Add(time.Hour)
	cursorSource(t, c, "account-FAKE", exp)
	first := c.LoginSync.Cursor.CLIStore
	wantResult(t, m, "cursor", Options{}, Written, "")
	if err := os.Remove(first); err != nil {
		t.Fatal(err)
	}
	c.LoginSync.Cursor.CLIStore = filepath.Join(filepath.Dir(first), "second.json")
	m = New(c, nil)
	m.now = func() time.Time { return testNow }
	wantResult(t, m, "cursor", Options{}, Written, "")
	c.LoginSync.Cursor.CLIStore = first
	m = New(c, nil)
	m.now = func() time.Time { return testNow }
	wantResult(t, m, "cursor", Options{}, Skipped, AlreadyWritten)
	cursorSource(t, c, "account-FAKE", testNow.Add(2*time.Hour))
	wantResult(t, m, "cursor", Options{}, Written, "")
	if err := os.Remove(first); err != nil {
		t.Fatal(err)
	}
	cursorSource(t, c, "account-FAKE", exp)
	wantResult(t, m, "cursor", Options{Force: true}, Skipped, AlreadyWritten)
}
func TestKiroUnchangedTokensDoNotFollowExpiry(t *testing.T) {
	c, m := fixture(t, "kiro")
	kiroDB(t, c.LoginSync.Kiro.CLIStore)
	kiroSource(t, c, true, testNow.Add(time.Hour))
	wantResult(t, m, "kiro", Options{}, Written, "")
	if err := os.Remove(m.statePath()); err != nil {
		t.Fatal(err)
	}
	kiroSource(t, c, true, testNow.Add(2*time.Hour))
	wantResult(t, m, "kiro", Options{}, Skipped, UpToDate)
}
func TestKiroRegisterExpiredAndWriteRecheck(t *testing.T) {
	c, m := fixture(t, "kiro")
	kiroDB(t, c.LoginSync.Kiro.CLIStore)
	kiroSource(t, c, false, testNow.Add(time.Hour))
	reg := filepath.Join(filepath.Dir(c.LoginSync.Kiro.DesktopStore), strings.Repeat("a", 40)+".json")
	writeJSON(t, reg, desktopRegistration{ID: "client-FAKE", Secret: "secret-FAKE", Expires: testNow.Add(-time.Hour).Format(time.RFC3339)}) // alloc: fake test fixture
	wantResult(t, m, "kiro", Options{}, Skipped, SourceExpired)
	kiroSource(t, c, false, testNow.Add(time.Hour))
	s := m.apps[1].store
	source, err := s.ReadDesktop(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err = s.WriteCLI(context.Background(), source, func(credentials) bool { return false }); err != errChanged {
		t.Fatalf("write recheck: %v", err)
	}
	h, err := sql.Open("sqlite", c.LoginSync.Kiro.CLIStore)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	var n int
	if err = h.QueryRow("SELECT count(*) FROM auth_kv").Scan(&n); err != nil || n != 0 {
		t.Fatal("rejected transaction wrote")
	}
}
func TestStatusReadOnlyAndPreview(t *testing.T) {
	c, m := fixture(t, "cursor")
	cursorSource(t, c, "account-FAKE", testNow.Add(time.Hour))
	states := m.Status(context.Background())
	if states[0].Next != Written || !states[0].Desktop.Valid {
		t.Fatalf("preview %+v", states[0])
	}
	if _, err := os.Stat(c.Paths.State); !os.IsNotExist(err) {
		t.Fatal("status created state")
	}
	if _, err := os.Stat(c.LoginSync.Cursor.CLIStore); !os.IsNotExist(err) {
		t.Fatal("status created target")
	}
	wantResult(t, m, "cursor", Options{DryRun: true}, Written, "")
	if _, err := os.Stat(c.Paths.State); !os.IsNotExist(err) {
		t.Fatal("dry run created state")
	}
}

func TestStatusDisabledStillReadsAndUnsupportedStore(t *testing.T) {
	c, m := fixture(t, "cursor")
	cursorSource(t, c, "account-FAKE", testNow.Add(time.Hour))
	c.LoginSync.Cursor.Enabled = false
	m = New(c, nil)
	m.now = func() time.Time { return testNow }
	states := m.Status(context.Background())
	if !states[0].Desktop.Valid || states[0].Enabled || states[0].Next != "skipped:disabled" {
		t.Fatalf("disabled status %+v", states[0])
	}
	c.LoginSync.Cursor.Enabled = true
	c.LoginSync.Cursor.CLIStore = ""
	m = New(c, nil)
	m.now = func() time.Time { return testNow }
	m.apps[0] = makeApp("cursor", c, "darwin", func(string) string { return "" })
	wantResult(t, m, "cursor", Options{Force: true}, Error, UnsupportedStore)
	states = m.Status(context.Background())
	if states[0].CLI.StoreKind != "keychain" || !strings.Contains(states[0].Hint, "AGENT_CLI_CREDENTIAL_STORE=file") {
		t.Fatal("keychain status missing guidance")
	}
}
func TestCancelledSyncDoesNotWrite(t *testing.T) {
	c, m := fixture(t, "cursor")
	cursorSource(t, c, "account-FAKE", testNow.Add(time.Hour))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	m.Sync(ctx, Options{App: "cursor"})
	if _, err := os.Stat(c.LoginSync.Cursor.CLIStore); !os.IsNotExist(err) {
		t.Fatal("cancelled sync wrote target")
	}
}

func TestKiroMixedRowsPreserveValidAccounts(t *testing.T) {
	for _, force := range []bool{false, true} {
		t.Run(map[bool]string{false: "protected", true: "forced"}[force], func(t *testing.T) {
			c, m := fixture(t, "kiro")
			kiroDB(t, c.LoginSync.Kiro.CLIStore)
			kiroSource(t, c, true, testNow.Add(2*time.Hour))
			h, err := sql.Open("sqlite", c.LoginSync.Kiro.CLIStore)
			if err != nil {
				t.Fatal(err)
			}
			defer h.Close()
			tok := cliToken{Access: "access-FAKE-other", Refresh: "refresh-FAKE-other", Expires: testNow.Add(time.Hour).Format(time.RFC3339), Region: "us-east-1", StartURL: builderStart}
			reg := cliRegistration{ID: "client-FAKE-other", Secret: "secret-FAKE-other"} // alloc: fake test fixture
			for key, v := range map[string]any{idcToken: tok, registration: reg, socialToken: cliToken{Access: "access-FAKE-stale", Refresh: "refresh-FAKE-stale", Expires: testNow.Add(-time.Hour).Format(time.RFC3339), Provider: "github", Profile: "arn:FAKE:stale"}} {
				b, _ := json.Marshal(v)
				if _, err = h.Exec("INSERT INTO auth_kv VALUES(?,?)", key, string(b)); err != nil {
					t.Fatal(err)
				}
			}
			action, reason := Skipped, DifferentAccount
			if force {
				action, reason = Written, ""
			}
			wantResult(t, m, "kiro", Options{Force: force}, action, reason)
		})
	}
	t.Run("both expired", func(t *testing.T) {
		c, m := fixture(t, "kiro")
		kiroDB(t, c.LoginSync.Kiro.CLIStore)
		kiroSource(t, c, true, testNow.Add(time.Hour))
		h, err := sql.Open("sqlite", c.LoginSync.Kiro.CLIStore)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close()
		for key, v := range map[string]any{idcToken: cliToken{Access: "access-FAKE-old", Refresh: "refresh-FAKE-old", Expires: testNow.Add(-time.Hour).Format(time.RFC3339), Region: "us-east-1", StartURL: builderStart}, registration: cliRegistration{ID: "client-FAKE-old", Secret: "secret-FAKE-old"}, socialToken: cliToken{Access: "access-FAKE-old2", Refresh: "refresh-FAKE-old2", Expires: testNow.Add(-time.Hour).Format(time.RFC3339), Provider: "github", Profile: "arn:FAKE:old"}} { // alloc: fake test fixture
			b, _ := json.Marshal(v)
			if _, err = h.Exec("INSERT INTO auth_kv VALUES(?,?)", key, string(b)); err != nil {
				t.Fatal(err)
			}
		}
		wantResult(t, m, "kiro", Options{}, Written, "")
	})
}
