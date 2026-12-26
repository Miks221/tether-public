package loginsync

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/cursor/adapters"
	"github.com/Miks221/tether-public/internal/cursor/db"
)

func mustLoginMapping(t *testing.T, version string) db.Mapping {
	t.Helper()
	a, ok := adapters.For(version)
	if !ok || a.LoginMapping == nil {
		t.Fatal("missing login mapping")
	}
	return a.LoginMapping()
}

type fixedSourceCursor struct {
	*cursorStore
	source credentials
}

func (s *fixedSourceCursor) ReadDesktop(context.Context) (credentials, error) { return s.source, nil }

func TestJournalBoundedAndLogoutProtected(t *testing.T) {
	c, m := fixture(t, "cursor")
	s := &fixedSourceCursor{cursorStore: m.apps[0].store.(*cursorStore)}
	m.apps[0].store = s
	var previous credentials
	for i := 0; i < 300; i++ {
		exp := testNow.Add(time.Duration(i+1) * time.Hour)
		s.source = cursorCredentials(fakeJWT("account-FAKE", exp, "access"), fakeJWT("account-FAKE", exp, "refresh"))
		wantResult(t, m, "cursor", Options{}, Written, "")
		if i == 298 {
			previous = s.source
		}
		raw, err := os.ReadFile(m.statePath())
		if err != nil {
			t.Fatal(err)
		}
		// A generous bound independent of refresh count, including long temp paths.
		if len(raw) > 256*(2*len(c.LoginSync.Cursor.CLIStore)+512) {
			t.Fatalf("journal grew to %d bytes", len(raw))
		}
		j, err := loadJournal(m.statePath())
		if err != nil {
			t.Fatal(err)
		}
		if len(j["cursor"].Written)+1 > 256 {
			t.Fatal("receipt cap exceeded")
		}
		if !j["cursor"].Expires.Equal(exp) {
			t.Fatal("source expiry not recorded")
		}
	}
	j, err := loadJournal(m.statePath())
	if err != nil {
		t.Fatal(err)
	}
	if len(j["cursor"].Written) != 255 {
		t.Fatal("expected 256 total receipts")
	}
	if err = os.Remove(c.LoginSync.Cursor.CLIStore); err != nil {
		t.Fatal(err)
	}
	wantResult(t, m, "cursor", Options{Force: true}, Skipped, AlreadyWritten)
	s.source = previous
	wantResult(t, m, "cursor", Options{Force: true}, Skipped, AlreadyWritten)
	if _, err = os.Stat(c.LoginSync.Cursor.CLIStore); !os.IsNotExist(err) {
		t.Fatal("logout overwritten")
	}
}

func TestJournalExpiryAndLegacyRecords(t *testing.T) {
	p := filepath.Join(t.TempDir(), "journal.json")
	legacy := []byte(`{"cursor":{"last_source_sha256":"FAKE-legacy","target":"FAKE-target","at":"2026-10-25T08:00:00Z"}}`)
	if err := os.WriteFile(p, legacy, 0600); err != nil {
		t.Fatal(err)
	}
	j, err := loadJournal(p)
	if err != nil {
		t.Fatal(err)
	}
	r := j["cursor"]
	r.Written = []receipt{
		{Hash: "FAKE-expired", Target: "FAKE-target", At: testNow, Expires: testNow.Add(-25 * time.Hour)},
		{Hash: "FAKE-boundary", Target: "FAKE-target", At: testNow, Expires: testNow.Add(-24 * time.Hour)},
		{Hash: "FAKE-valid", Target: "FAKE-target", At: testNow, Expires: testNow.Add(time.Hour)},
	}
	j["cursor"] = r
	j["kiro"] = record{Hash: "FAKE-expired-latest", At: testNow, Expires: testNow.Add(-25 * time.Hour)}
	if err = saveJournal(p, j, testNow); err != nil {
		t.Fatal(err)
	}
	j, err = loadJournal(p)
	if err != nil {
		t.Fatal(err)
	}
	for _, hash := range []string{"FAKE-legacy", "FAKE-boundary", "FAKE-valid"} {
		if !j["cursor"].contains(hash, "FAKE-target") {
			t.Fatalf("lost %s", hash)
		}
	}
	if j["cursor"].contains("FAKE-expired", "FAKE-target") {
		t.Fatal("expired receipt retained")
	}
	if _, ok := j["kiro"]; ok {
		t.Fatal("expired current record retained")
	}
	// Unknown expiry does not exempt migrated records from the cap.
	r = record{}
	for i := 0; i < 300; i++ {
		r.Written = append(r.Written, receipt{Hash: fmt.Sprintf("FAKE-%03d", i), At: testNow.Add(time.Duration(i) * time.Second)})
	}
	j = journal{"cursor": r, "kiro": r}
	pruneJournal(j, testNow)
	for _, r = range j {
		if len(r.Written) != 255 || r.Hash != "FAKE-299" || r.Written[0].Hash != "FAKE-044" {
			t.Fatal("legacy count/order")
		}
	}
}

func TestCursorUnrecognizedTargets(t *testing.T) {
	for _, raw := range []string{
		"FAKE malformed", "[]", "null", `"FAKE-string"`,
		`{"accessToken":"FAKE-opaque","refreshToken":"FAKE-refresh"}`,
		`{"accessToken":"FAKE-opaque"}`, `{"refreshToken":"FAKE-opaque"}`,
		`{"accessToken":123,"refreshToken":{}}`,
	} {
		t.Run(raw, func(t *testing.T) {
			c, m := fixture(t, "cursor")
			cursorSource(t, c, "account-FAKE", testNow.Add(time.Hour))
			if err := os.WriteFile(c.LoginSync.Cursor.CLIStore, []byte(raw), 0600); err != nil {
				t.Fatal(err)
			}
			wantResult(t, m, "cursor", Options{}, Skipped, TargetUnrecognized)
			after, err := os.ReadFile(c.LoginSync.Cursor.CLIStore)
			if err != nil || string(after) != raw {
				t.Fatal("unknown target overwritten")
			}
			wantResult(t, m, "cursor", Options{Force: true}, Written, "")
		})
	}
}

func TestCursorEmptyTargetAndIndentation(t *testing.T) {
	for _, raw := range []string{`{}`, `{"accessToken":"","refreshToken":"","apiKey":"FAKE-api"}`} {
		t.Run(raw, func(t *testing.T) {
			c, m := fixture(t, "cursor")
			a, r := cursorSource(t, c, "account-FAKE", testNow.Add(time.Hour))
			if err := os.WriteFile(c.LoginSync.Cursor.CLIStore, []byte(raw), 0600); err != nil {
				t.Fatal(err)
			}
			wantResult(t, m, "cursor", Options{}, Written, "")
			want := "{\n  \"accessToken\": \"" + a + "\",\n"
			if strings.Contains(raw, "apiKey") {
				want += "  \"apiKey\": \"FAKE-api\",\n"
			}
			want += "  \"refreshToken\": \"" + r + "\"\n}"
			got, err := os.ReadFile(c.LoginSync.Cursor.CLIStore)
			if err != nil || string(got) != want {
				t.Fatalf("JSON is not exactly two-space indented: err=%v", err)
			}
		})
	}
}

func TestKiroUnrecognizedTargetsAndSelection(t *testing.T) {
	for _, key := range []string{idcToken, socialToken} {
		for _, raw := range []string{"FAKE malformed", "null", "[]", `{}`, `{"access_token":"FAKE-access","refresh_token":"FAKE-refresh","expires_at":"2026-10-28T08:00:00Z"}`} {
			t.Run(key+raw, func(t *testing.T) {
				c, m := fixture(t, "kiro")
				kiroDB(t, c.LoginSync.Kiro.CLIStore)
				kiroSource(t, c, true, testNow.Add(time.Hour))
				h, err := sql.Open("sqlite", c.LoginSync.Kiro.CLIStore)
				if err != nil {
					t.Fatal(err)
				}
				defer h.Close()
				if _, err = h.Exec("INSERT INTO auth_kv VALUES(?,?)", key, raw); err != nil {
					t.Fatal(err)
				}
				wantResult(t, m, "kiro", Options{}, Skipped, TargetUnrecognized)
				var after string
				if err = h.QueryRow("SELECT value FROM auth_kv WHERE key=?", key).Scan(&after); err != nil || after != raw {
					t.Fatal("unknown row overwritten")
				}
				wantResult(t, m, "kiro", Options{Force: true}, Written, "")
			})
		}
	}
	source := credentials{present: true, identity: "FAKE-source", expires: testNow.Add(time.Hour)}
	unknown := credentials{present: true, problem: TargetUnrecognized}
	other := credentials{present: true, identity: "FAKE-other", expires: testNow.Add(time.Hour)}
	for _, candidates := range [][]credentials{{source, unknown}, {unknown, source}, {unknown, other}, {other, unknown}} {
		target := candidates[0]
		target.alternatives = candidates[1:]
		got := targetFor(source, target, testNow)
		if candidates[0].identity == other.identity || candidates[1].identity == other.identity {
			if got.identity != other.identity {
				t.Fatal("other account not protected first")
			}
		} else if got.problem != TargetUnrecognized {
			t.Fatal("unrecognized alternative not protected")
		}
	}
}

func TestSharedCLITargetRejected(t *testing.T) {
	c, _ := fixture(t, "cursor")
	cursorSource(t, c, "FAKE-account", testNow.Add(time.Hour))
	kiroSource(t, c, true, testNow.Add(time.Hour))
	c.LoginSync.Kiro.Enabled = true
	c.LoginSync.Kiro.CLIStore = c.LoginSync.Cursor.CLIStore
	before := []byte("FAKE-shared-target")
	if err := os.WriteFile(c.LoginSync.Cursor.CLIStore, before, 0600); err != nil {
		t.Fatal(err)
	}
	m := New(c, nil)
	m.now = func() time.Time { return testNow }
	for _, force := range []bool{false, true} {
		for _, r := range m.Sync(context.Background(), Options{Force: force}) {
			if r.Action != Error || r.Reason != StoreConflict {
				t.Fatalf("conflict: %+v", r)
			}
		}
	}
	after, err := os.ReadFile(c.LoginSync.Cursor.CLIStore)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("shared target changed")
	}
}

func TestCursorWriteDetectsConcurrentChanges(t *testing.T) {
	for _, mode := range []string{"replace", "create", "delete", "empty-created"} {
		t.Run(mode, func(t *testing.T) {
			c, m := fixture(t, "cursor")
			a, r := cursorSource(t, c, "FAKE-account", testNow.Add(time.Hour))
			s := m.apps[0].store.(*cursorStore)
			if mode == "replace" || mode == "delete" {
				writeJSON(t, c.LoginSync.Cursor.CLIStore, map[string]string{"apiKey": "FAKE-original"})
			}
			replacement := []byte(`{"apiKey":"FAKE-concurrent"}`)
			err := s.WriteCLI(context.Background(), cursorCredentials(a, r), func(credentials) bool {
				var err error
				if mode == "delete" {
					err = os.Remove(s.target)
				} else {
					if mode == "empty-created" {
						replacement = []byte{}
					}
					err = os.WriteFile(s.target, replacement, 0600)
				}
				if err != nil {
					t.Fatal(err)
				}
				return true
			})
			if !errors.Is(err, errChanged) {
				t.Fatalf("want errChanged, got %v", err)
			}
			got, err := os.ReadFile(s.target)
			if mode == "delete" {
				if !os.IsNotExist(err) {
					t.Fatal("deletion undone")
				}
			} else if err != nil || !bytes.Equal(got, replacement) {
				t.Fatal("concurrent bytes overwritten")
			}
		})
	}
}

func TestKiroDSNs(t *testing.T) {
	p := filepath.Join(t.TempDir(), "FAKE space # ? % 数据.sqlite3")
	read, write := kiroDSN(p, false), kiroDSN(p, true)
	if strings.Contains(read, "rwc") || strings.Contains(write, "rwc") || !strings.Contains(write, "?mode=rw&") || !strings.Contains(read, "?mode=ro&") || !strings.Contains(read, "query_only(1)") || strings.Contains(write, "query_only") {
		t.Fatal("unsafe DSN")
	}
	if strings.ContainsAny(strings.Split(read, "?")[0], " #") || !strings.Contains(read, "%23") || !strings.Contains(read, "%3F") || !strings.Contains(read, "%25") {
		t.Fatal("URI not escaped")
	}
	// Windows forbids '?' in filenames; keep it in the URI-only assertion.
	p = filepath.Join(t.TempDir(), "FAKE space # % 数据.sqlite3")
	write = kiroDSN(p, true)
	created, err := sql.Open("sqlite", strings.Split(write, "?")[0])
	if err != nil {
		t.Fatal(err)
	}
	if _, err = created.Exec("CREATE TABLE auth_kv(key TEXT PRIMARY KEY,value TEXT)"); err != nil {
		created.Close()
		t.Fatal(err)
	}
	if err = created.Close(); err != nil {
		t.Fatal(err)
	}
	for _, w := range []bool{false, true} {
		h, err := openKiro(context.Background(), p, w)
		if err != nil {
			t.Fatal(err)
		}
		_, err = h.Exec("INSERT INTO auth_kv VALUES('FAKE-key','FAKE-value')")
		h.Close()
		if (err == nil) != w {
			t.Fatalf("write permission %t: %v", w, err)
		}
	}
}

func TestUnknownCursorMapping(t *testing.T) {
	c, _ := fixture(t, "cursor")
	c.Cursor.Version = "FAKE-unsupported-version"
	m := New(c, nil)
	m.now = func() time.Time { return testNow }
	wantResult(t, m, "cursor", Options{Force: true}, Error, UnsupportedStore)
	st := m.Status(context.Background())[0]
	if st.Next != "error:unsupported_store" || !strings.Contains(st.Hint, "cursor version FAKE-unsupported-version has no login mapping") {
		t.Fatalf("status %+v", st)
	}
	source, err := m.apps[0].store.ReadDesktop(context.Background())
	if err != nil || source.problem != UnsupportedStore {
		t.Fatal("unsupported source misclassified")
	}
	if _, err = os.Stat(c.Paths.State); !os.IsNotExist(err) {
		t.Fatal("unsupported version wrote state")
	}
	c.Cursor.Version = ""
	m = New(c, nil)
	m.now = func() time.Time { return testNow }
	if m.apps[0].unsupported {
		t.Fatal("default mapping unavailable")
	}
}

func TestHashedIdentityAndLogoutHint(t *testing.T) {
	c, m := fixture(t, "cursor")
	sub := "auth0|user-FAKE-source"
	other := "auth0|user-FAKE-target"
	_, r := cursorSource(t, c, sub, testNow.Add(time.Hour))
	writeJSON(t, c.LoginSync.Cursor.CLIStore, map[string]string{"accessToken": fakeJWT(other, testNow.Add(time.Hour), "a"), "refreshToken": fakeJWT(other, testNow.Add(time.Hour), "r")})
	st := m.Status(context.Background())[0]
	hash := sha256.Sum256([]byte(sub))
	if st.Next != "skipped:different_account" || st.Desktop.Identity == st.CLI.Identity || !strings.Contains(st.Desktop.Identity, hex.EncodeToString(hash[:4])) {
		t.Fatalf("identity status %+v", st)
	}
	b, _ := json.Marshal(st)
	if strings.Contains(string(b), sub) || strings.Contains(string(b), other) {
		t.Fatal("raw subject leaked")
	}
	for _, identity := range []credentials{{kind: "idc", clientID: "FAKE-client"}, {kind: "social", profile: "arn:FAKE:profile"}} {
		if len(masked(identity)) != 8 {
			t.Fatal("identity digest length")
		}
	}
	if err := os.Remove(c.LoginSync.Cursor.CLIStore); err != nil {
		t.Fatal(err)
	}
	wantResult(t, m, "cursor", Options{}, Written, "")
	if m.Status(context.Background())[0].Hint != "" {
		t.Fatal("logout hint while token is present")
	}
	for _, missing := range []bool{false, true} {
		if missing {
			if err := os.Remove(c.LoginSync.Cursor.CLIStore); err != nil {
				t.Fatal(err)
			}
		} else {
			writeJSON(t, c.LoginSync.Cursor.CLIStore, map[string]string{"accessToken": fakeJWT(sub, testNow.Add(-time.Hour), "old"), "refreshToken": r})
		}
		st = m.Status(context.Background())[0]
		if st.Next != "skipped:already_written" || !strings.Contains(st.Hint, "logged out or the previous write did not finish") {
			t.Fatalf("missing logout hint %+v", st)
		}
	}
}

func TestMacCursorHintIncludesExplicitStore(t *testing.T) {
	a := makeApp("cursor", config.Default(), "darwin", func(string) string { return "" })
	if !a.unsupported || !strings.Contains(a.hint, "or set login_sync.cursor.cli_store") {
		t.Fatal("missing explicit-store guidance")
	}
}

type loopMemoryStore struct {
	source, target credentials
	reads, writes  int
	cancel         context.CancelFunc
}

func (s *loopMemoryStore) ReadDesktop(context.Context) (credentials, error) {
	s.reads++
	if s.reads >= 5 {
		s.cancel()
	}
	return s.source, nil
}

func (s *loopMemoryStore) ReadCLI(context.Context) (credentials, error) { return s.target, nil }

func (s *loopMemoryStore) WriteCLI(_ context.Context, source credentials, allow func(credentials) bool) error {
	if !allow(s.target) {
		return errChanged
	}
	s.target = source
	s.writes++
	return nil
}

func TestLoopWritesAndSuppressesStableSkips(t *testing.T) {
	c, _ := fixture(t, "kiro")
	var logs bytes.Buffer
	m := New(c, slog.New(slog.NewTextHandler(&logs, nil)))
	m.now = func() time.Time { return testNow }
	disabled := &countingApp{}
	m.apps[0].store = disabled
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	store := &loopMemoryStore{source: credentials{present: true, access: "FAKE-access-loop", refresh: "FAKE-refresh-loop", identity: "FAKE-loop", expires: testNow.Add(time.Hour)}, cancel: cancel}
	m.apps[1].store = store
	m.runEvery(ctx, time.Millisecond)
	if disabled.reads.Load() != 0 {
		t.Fatal("disabled app read by loop")
	}
	if store.writes != 1 || store.reads < 5 || store.target.access != store.source.access {
		t.Fatal("loop did not write once and repeat")
	}
	output := logs.String()
	if strings.Count(output, "action=written") != 1 || strings.Count(output, "action=skipped") != 1 || strings.Count(output, "login_sync") != 2 || strings.Contains(output, "app=cursor") {
		t.Fatalf("unexpected loop log: %s", output)
	}
	results := m.Sync(context.Background(), Options{})
	if len(results) != 2 || results[0].Reason != Disabled || results[1].Reason != AlreadyWritten {
		t.Fatalf("one-shot results %+v", results)
	}
}

func TestSkipLoggingTracksActionAndReason(t *testing.T) {
	_, m := fixture(t, "cursor")
	var logs bytes.Buffer
	m.log = slog.New(slog.NewTextHandler(&logs, nil))
	for _, r := range []Result{
		{App: "cursor", Action: Skipped, Reason: SourceMissing},
		{App: "cursor", Action: Skipped, Reason: SourceMissing},
		{App: "cursor", Action: Skipped, Reason: SourceExpired},
		{App: "cursor", Action: Skipped, Reason: SourceExpired},
		{App: "cursor", Action: Written}, {App: "cursor", Action: Written},
		{App: "cursor", Action: Skipped, Reason: SourceExpired},
		{App: "cursor", Action: Skipped, Reason: SourceExpired},
		{App: "kiro", Action: Skipped, Reason: SourceExpired},
	} {
		m.logResult(r)
	}
	if strings.Count(logs.String(), "login_sync") != 6 || strings.Count(logs.String(), "action=written") != 2 {
		t.Fatalf("dedup failed: %s", logs.String())
	}
}

func TestOnlyKiroEnabledLeavesCursorUnchanged(t *testing.T) {
	c, m := fixture(t, "kiro")
	kiroSource(t, c, true, testNow.Add(time.Hour))
	kiroDB(t, c.LoginSync.Kiro.CLIStore)
	before := []byte("FAKE Cursor bytes must remain exact")
	if err := os.WriteFile(c.LoginSync.Cursor.CLIStore, before, 0600); err != nil {
		t.Fatal(err)
	}
	results := m.Sync(context.Background(), Options{})
	if len(results) != 2 || results[0].Reason != Disabled || results[1].Action != Written {
		t.Fatalf("wrong results: %+v", results)
	}
	after, err := os.ReadFile(c.LoginSync.Cursor.CLIStore)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("disabled Cursor changed")
	}
}

func TestKiroBusyWriteRollsBackReservation(t *testing.T) {
	c, m := fixture(t, "kiro")
	kiroSource(t, c, true, testNow.Add(time.Hour))
	kiroDB(t, c.LoginSync.Kiro.CLIStore)
	h, err := openKiro(context.Background(), c.LoginSync.Kiro.CLIStore, true)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	conn, err := h.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err = conn.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	defer conn.ExecContext(context.Background(), "ROLLBACK")
	wantResult(t, m, "kiro", Options{}, Error, StoreWriteFailed)
	j, err := loadJournal(m.statePath())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := j["kiro"]; ok {
		t.Fatal("failed write retained reservation")
	}
	if _, err = conn.ExecContext(context.Background(), "ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	wantResult(t, m, "kiro", Options{}, Written, "")
}

type concurrentCursor struct {
	*cursorStore
	beforeWrite func()
}

func (s *concurrentCursor) WriteCLI(ctx context.Context, source credentials, allow func(credentials) bool) error {
	return s.cursorStore.WriteCLI(ctx, source, func(current credentials) bool { allowed := allow(current); s.beforeWrite(); return allowed })
}

func TestCursorManagerRechecksAfterChangedWrite(t *testing.T) {
	c, m := fixture(t, "cursor")
	cursorSource(t, c, "FAKE-source", testNow.Add(time.Hour))
	s := &concurrentCursor{cursorStore: m.apps[0].store.(*cursorStore), beforeWrite: func() {
		writeJSON(t, c.LoginSync.Cursor.CLIStore, map[string]string{"accessToken": fakeJWT("FAKE-other", testNow.Add(time.Hour), "a"), "refreshToken": fakeJWT("FAKE-other", testNow.Add(time.Hour), "r")})
	}}
	m.apps[0].store = s
	wantResult(t, m, "cursor", Options{}, Skipped, DifferentAccount)
	j, err := loadJournal(m.statePath())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := j["cursor"]; ok {
		t.Fatal("changed write retained reservation")
	}
	current, err := s.ReadCLI(context.Background())
	if err != nil || current.identity != "FAKE-other" {
		t.Fatal("concurrent account overwritten")
	}
}

func TestKiroExplicitEmptyTokens(t *testing.T) {
	for _, social := range []bool{false, true} {
		for _, kind := range []string{"both empty", "access missing", "refresh missing", "access null", "refresh null", "partial"} {
			t.Run(fmt.Sprintf("social=%t/%s", social, kind), func(t *testing.T) {
				c, m := fixture(t, "kiro")
				kiroDB(t, c.LoginSync.Kiro.CLIStore)
				kiroSource(t, c, social, testNow.Add(time.Hour))
				h, err := sql.Open("sqlite", c.LoginSync.Kiro.CLIStore)
				if err != nil {
					t.Fatal(err)
				}
				defer h.Close()
				token := map[string]any{"access_token": "", "refresh_token": "", "expires_at": testNow.Add(time.Hour).Format(time.RFC3339), "region": "us-east-1", "start_url": builderStart, "provider": "github", "profile_arn": "arn:FAKE:empty"}
				switch kind {
				case "access missing":
					delete(token, "access_token")
				case "refresh missing":
					delete(token, "refresh_token")
				case "access null":
					token["access_token"] = nil
				case "refresh null":
					token["refresh_token"] = nil
				case "partial":
					token["access_token"] = "FAKE-nonempty"
				}
				key := socialToken
				if !social {
					key = idcToken
					reg, _ := json.Marshal(cliRegistration{ID: "client-FAKE-empty", Secret: "secret-FAKE-empty"}) // alloc: fake test fixture
					if _, err = h.Exec("INSERT INTO auth_kv VALUES(?,?)", registration, string(reg)); err != nil {
						t.Fatal(err)
					}
				}
				raw, _ := json.Marshal(token)
				if _, err = h.Exec("INSERT INTO auth_kv VALUES(?,?)", key, string(raw)); err != nil {
					t.Fatal(err)
				}
				action, reason := Skipped, TargetUnrecognized
				if kind == "both empty" {
					action, reason = Written, ""
				}
				wantResult(t, m, "kiro", Options{}, action, reason)
			})
		}
	}
}
