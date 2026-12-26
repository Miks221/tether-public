package node

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/acctpool"
	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/cursor/adapters"
	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/cursoracct"
	"github.com/Miks221/tether-public/internal/cursorhold"
	"github.com/Miks221/tether-public/internal/protocol"
	"github.com/Miks221/tether-public/internal/usage"
)

func TestUsageGetCache(t *testing.T) {
	var mu sync.Mutex
	cur := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return cur
	}
	advance := func(d time.Duration) {
		mu.Lock()
		cur = cur.Add(d)
		mu.Unlock()
	}
	cfg := testConfig(t)
	logs := &syncBuffer{}
	n, err := New(cfg, Options{Version: "test", Logger: slog.New(slog.NewJSONHandler(logs, nil)), Now: clock})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(n.Close)
	if !capability.DefaultSet()[capability.UsageGet] {
		t.Fatal("usage.get is not in the default set")
	}
	var calls atomic.Int32
	n.setUsageFetcher("cursor", func(context.Context) usage.Report {
		n := calls.Add(1)
		if n == 3 {
			return usage.Report{App: "cursor", Account: "owner@example.com", Error: usage.ErrNetwork, Reason: usage.ReasonEncrypted}
		}
		p := 12.0
		return usage.Report{App: "cursor", Account: "owner@example.com", Plan: "Live", Source: usage.SourceOfficial, Meters: []usage.Meter{{ID: "total", Label: "总计", Percent: &p}}}
	})
	got := usageReport(t, n, `{"app":"cursor"}`)
	if calls.Load() != 1 || got.Plan != "Live" || got.Error != "" {
		t.Fatalf("first %+v calls %d", got, calls.Load())
	}
	got = usageReport(t, n, `{"app":"cursor"}`)
	if calls.Load() != 1 {
		t.Fatalf("fresh cache fetched again: %d", calls.Load())
	}
	got = usageReport(t, n, `{"app":"cursor","refresh":true}`)
	if calls.Load() != 1 {
		t.Fatalf("refresh inside 30s fetched: %d", calls.Load())
	}
	advance(31 * time.Second)
	got = usageReport(t, n, `{"app":"cursor"}`)
	if calls.Load() != 1 || got.Plan != "Live" {
		t.Fatalf("still fresh at 31s: calls %d %+v", calls.Load(), got)
	}
	got = usageReport(t, n, `{"app":"cursor","refresh":true}`)
	if calls.Load() != 2 || got.Plan != "Live" {
		t.Fatalf("refresh after 30s: calls %d %+v", calls.Load(), got)
	}
	advance(31 * time.Second)
	got = usageReport(t, n, `{"app":"cursor","refresh":true}`)
	wantAt := time.Date(2026, 11, 29, 12, 0, 31, 0, time.UTC)
	if calls.Load() != 3 || got.Plan != "Live" || got.Error != usage.ErrNetwork || got.Reason != usage.ReasonEncrypted || len(got.Meters) != 1 || !got.FetchedAt.Equal(wantAt) {
		t.Fatalf("stale on error: calls %d plan %s err %s reason %s meters %d at %s", calls.Load(), got.Plan, got.Error, got.Reason, len(got.Meters), got.FetchedAt.Format(time.RFC3339))
	}
	if _, err := call(t, n, "usage.get", `{"app":"nope"}`); code(err) != protocol.CodeBadRequest {
		t.Fatalf("bad app: %v", err)
	}
	fi, err := os.Stat(n.cfg.UsageCachePath())
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm()&0o077 != 0 {
		t.Fatalf("cache mode %o", fi.Mode().Perm())
	}
	b, _ := os.ReadFile(n.cfg.UsageCachePath())
	if !strings.Contains(string(b), "Live") || strings.Contains(logs.String(), "Live") {
		t.Fatalf("cache or log shape")
	}

	release := make(chan struct{})
	entered := make(chan struct{}, 1)
	var flight atomic.Int32
	n.setUsageFetcher("kiro", func(context.Context) usage.Report {
		if flight.Add(1) == 1 {
			entered <- struct{}{}
			<-release
		}
		return usage.Report{App: "kiro", Plan: "Once", Source: usage.SourceOfficial}
	})
	var wg sync.WaitGroup
	errCh := make(chan error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		if _, err := n.Do(context.Background(), Caller{}, "usage.get", json.RawMessage(`{"app":"kiro","refresh":true}`)); err != nil {
			errCh <- err
		}
	}()
	<-entered
	go func() {
		defer wg.Done()
		if _, err := n.Do(context.Background(), Caller{}, "usage.get", json.RawMessage(`{"app":"kiro","refresh":true}`)); err != nil {
			errCh <- err
		}
	}()
	time.Sleep(50 * time.Millisecond)
	if flight.Load() != 1 {
		t.Fatalf("single-flight %d", flight.Load())
	}
	close(release)
	wg.Wait()
	select {
	case err := <-errCh:
		t.Fatal(err)
	default:
	}
}

// A failed read that names another account drops the previous account's
// plan and meters. A stale Cursor report needs a confirmed same owner.
func TestUsageAccountSwitchDropsKept(t *testing.T) {
	cur := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	n, err := New(testConfig(t), Options{Version: "test", Now: func() time.Time { return cur }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(n.Close)
	var next usage.Report
	n.setUsageFetcher("cursor", func(context.Context) usage.Report { return next })
	p := 12.0
	good := usage.Report{App: "cursor", Account: "old@example.com", Plan: "Pro", Source: usage.SourceOfficial, Meters: []usage.Meter{{ID: "total", Label: "总计", Percent: &p}}}
	fail := func(email string) usage.Report {
		return usage.Report{App: "cursor", Account: email, Error: usage.ErrUnavailable, Reason: usage.ReasonEncrypted}
	}
	step := func(r usage.Report) usage.Report {
		next = r
		cur = cur.Add(31 * time.Second)
		return usageReport(t, n, `{"app":"cursor","refresh":true}`)
	}
	step(good)
	if got := step(fail("old@example.com")); got.Plan != "Pro" || len(got.Meters) != 1 || got.Reason != usage.ReasonEncrypted {
		t.Fatalf("same account: %+v", got)
	}
	if got := step(fail("")); got.Plan != "" || len(got.Meters) != 0 || got.Account != "" {
		t.Fatal("unknown login retained the previous account's usage")
	}
	step(good)
	if got := step(fail("olive@example.com")); got.Plan != "" || len(got.Meters) != 0 || got.Account != usage.Sanitize(good).Account {
		t.Fatal("different accounts with the same masked address shared a report")
	}
	step(good)
	got := step(fail("new@t2.example.com"))
	if got.Plan != "" || len(got.Meters) != 0 || got.Account == "" || got.Account == usage.Sanitize(good).Account || got.Reason != usage.ReasonEncrypted || !got.FetchedAt.Equal(cur) {
		t.Fatalf("other account: %+v", got)
	}
}

func TestUsageDesktopSwitchInvalidatesOnlyCursor(t *testing.T) {
	n, _ := newTestNode(t)
	pinRunning(t, n, "3.32.25", false)
	id := putCursor(t, n, "auth0|user_usage", "new@example.com")
	writeSignin(t, n.cfg.Cursor.StateDB, "auth0|user_previous", "old@example.com", "synthetic")
	var calls atomic.Int32
	n.setUsageFetcher("cursor", func(context.Context) usage.Report {
		if calls.Add(1) == 1 {
			return usage.Report{Plan: "Previous", Account: "old@example.com"}
		}
		return usage.Report{Plan: "Next", Account: "new@example.com"}
	})
	n.setUsageFetcher("kiro", func(context.Context) usage.Report { return usage.Report{Plan: "Other"} })
	n.usageOne("kiro", false)
	n.usageOne("cursor", false)
	if _, err := call(t, n, "account.switch", `{"key":"`+id+`","targets":["cli"]}`); err != nil {
		t.Fatal(err)
	}
	if _, err := call(t, n, "account.switch", `{"key":"missing"}`); err == nil {
		t.Fatal("unexpected success")
	}
	if got := n.usageOne("cursor", false); got.Plan != "Previous" || calls.Load() != 1 {
		t.Fatal("CLI-only or failed switch cleared desktop usage")
	}
	if _, err := call(t, n, "account.switch", `{"key":"`+id+`"}`); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(n.cfg.UsageCachePath())
	if err != nil || strings.Contains(string(data), "Previous") || !strings.Contains(string(data), "Other") || calls.Load() != 1 {
		t.Fatal("desktop switch did not invalidate only Cursor or made an unrequested call")
	}
	if got := n.usageOne("cursor", false); got.Plan != "Next" || calls.Load() != 2 {
		t.Fatal("new login reused the old throttle")
	}
}

// A restart can fail after the new desktop login was already committed.
type failedRelaunch struct{ *scriptLauncher }

func (l failedRelaunch) RestartWith(_ context.Context, between func() error) error {
	if err := between(); err != nil {
		return err
	}
	return context.Canceled
}

func TestUsageFailedRelaunchDropsOldLogin(t *testing.T) {
	n, _ := newTestNode(t)
	n.loginLauncher = failedRelaunch{pinRunning(t, n, "3.32.25", true)}
	id := putCursor(t, n, "auth0|user_usage", "new@example.com")
	writeSignin(t, n.cfg.Cursor.StateDB, "auth0|user_previous", "old@example.com", "synthetic")
	n.setUsageFetcher("cursor", func(context.Context) usage.Report { return usage.Report{Plan: "Previous", Account: "old@example.com"} })
	n.usageOne("cursor", false)
	res, err := call(t, n, "account.switch", `{"key":"`+id+`","restart":true}`)
	body, marshalErr := json.Marshal(res)
	if err != nil || marshalErr != nil || !strings.Contains(string(body), `"action":"error"`) {
		t.Fatal("expected a per-target relaunch failure")
	}
	n.setUsageFetcher("cursor", func(context.Context) usage.Report { return usage.Report{Plan: "Current", Account: "new@example.com"} })
	if n.usageOne("cursor", false).Plan != "Current" {
		t.Fatal("restart failure kept the old cache after a successful desktop write")
	}
}

func TestUsageRestartVerifiesCursorAgain(t *testing.T) {
	n, _ := newTestNode(t)
	n.setUsageFetcher("cursor", func(context.Context) usage.Report { return usage.Report{Account: "old@example.com", Plan: "Previous"} })
	n.setUsageFetcher("kiro", func(context.Context) usage.Report { return usage.Report{Plan: "Other"} })
	n.usageOne("cursor", false)
	n.usageOne("kiro", false)
	n.usageMu.Lock()
	n.usageSlots = nil
	n.usageMu.Unlock()
	n.loadUsage()
	n.setUsageFetcher("cursor", func(context.Context) usage.Report { return usage.Report{Error: usage.ErrNotLoggedIn} })
	n.setUsageFetcher("kiro", func(context.Context) usage.Report { return usage.Report{Plan: "Unexpected"} })
	if got := n.usageOne("cursor", false); got.Error != usage.ErrNotLoggedIn || got.Plan != "" || n.usageOne("kiro", false).Plan != "Other" {
		t.Fatal("restart reused an unverified Cursor report or dropped another app")
	}
}

func TestUsageLateReadCannotRestorePreviousLogin(t *testing.T) {
	n, _ := newTestNode(t)
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	defer once.Do(func() { close(release) })
	n.setUsageFetcher("cursor", func(context.Context) usage.Report {
		close(started)
		<-release
		return usage.Report{Account: "old@example.com", Plan: "Previous"}
	})
	late := make(chan usage.Report, 1)
	go func() { late <- n.usageOne("cursor", false) }()
	<-started
	w := &webLogin{done: make(chan struct{})}
	n.endLogin(w, "done", windowSwitched(signin{email: "new@example.com"}), "", "")
	n.setUsageFetcher("cursor", func(context.Context) usage.Report { return usage.Report{Account: "new@example.com", Plan: "Current"} })
	if got := n.usageOne("cursor", false); got.Plan != "Current" {
		t.Fatal("new login waited for the old flight")
	}
	once.Do(func() { close(release) })
	if got := <-late; got.App != "cursor" || got.Plan != "Current" || n.usageOne("cursor", false).Plan != "Current" {
		t.Fatal("late flight returned or restored the old login")
	}
	data, err := os.ReadFile(n.cfg.UsageCachePath())
	if err != nil || strings.Contains(string(data), "Previous") || strings.Contains(string(data), "new@example.com") || !strings.Contains(string(data), "Current") {
		t.Fatal("on-disk report is stale or not masked")
	}
}

func TestUsageNoSecretsInCache(t *testing.T) {
	const secret = "SUPER-SECRET-ACCESS-TOKEN" // alloc: fake test fixture
	const tooltip = "SECRET-TOOLTIP-must-not-leak"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+secret {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		switch {
		case strings.Contains(r.URL.Path, "GetCurrentPeriodUsage"):
			w.Write([]byte(`{"billingCycleEnd":"1767225600000","planUsage":{"totalPercentUsed":4.55,"totalSpend":100,"limit":200},"displayMessage":"` + tooltip + `"}`))
		case strings.Contains(r.URL.Path, "GetPlanInfo"):
			w.Write([]byte(`{"planInfo":{"planName":"Team"}}`))
		default:
			w.Write([]byte(`{"activeGrants":[{"remainingCents":"200000"}]}`))
		}
	}))
	defer srv.Close()
	n, logs := newTestNode(t)
	n.setUsageFetcher("cursor", func(ctx context.Context) usage.Report {
		return usage.Cursor{BaseURL: srv.URL, Token: func(context.Context) (string, string, string) {
			return secret, "person@example.com", ""
		}}.Fetch(ctx)
	})
	got := usageReport(t, n, `{"app":"cursor","refresh":true}`)
	raw, _ := json.Marshal(got)
	blob := string(raw) + logs.String()
	b, _ := os.ReadFile(n.cfg.UsageCachePath())
	blob += string(b)
	for _, bad := range []string{secret, tooltip, "person@example.com"} {
		if strings.Contains(blob, bad) {
			t.Fatalf("kept %q", bad)
		}
	}
	if !strings.Contains(string(b), "pe***@example.com") || got.Account != "pe***@example.com" {
		t.Fatal("masked account missing")
	}

	cfg := testConfig(t)
	if err := os.MkdirAll(cfg.Paths.State, 0o700); err != nil {
		t.Fatal(err)
	}
	loose := `{"apps":{"cursor":{"app":"cursor","account":"person@example.com","plan":"SecretPlan","fetched_at":"2026-11-29T12:00:00Z","source":"official"}}}`
	if err := os.WriteFile(cfg.UsageCachePath(), []byte(loose), 0o644); err != nil {
		t.Fatal(err)
	}
	logs = &syncBuffer{}
	n, err := New(cfg, Options{Version: "test", Logger: slog.New(slog.NewJSONHandler(logs, nil))})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(n.Close)
	body, _ := os.ReadFile(cfg.UsageCachePath())
	if runtime.GOOS != "windows" {
		if strings.Contains(string(body), "person@example.com") || strings.Contains(string(body), "SecretPlan") {
			t.Fatal("group-readable cache was loaded")
		}
		fi, err := os.Stat(cfg.UsageCachePath())
		if err != nil || fi.Mode().Perm()&0o077 != 0 {
			t.Fatalf("rewritten mode %v %v", fi, err)
		}
	}
}

func TestUsageHoldDoesNotReadToken(t *testing.T) {
	cfg := testConfig(t)
	writeStateDB(t, cfg.Cursor.StateDB, conv1)
	h, err := sql.Open("sqlite", db.WriteDSN(cfg.Cursor.StateDB))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.Exec(`INSERT INTO ItemTable VALUES (?, ?), (?, ?)`, "cursorAuth/accessToken", "CURSOR-TOKEN-must-not-leak", "cursorAuth/cachedEmail", "person@example.com"); err != nil {
		h.Close()
		t.Fatal(err)
	}
	h.Close()
	n, _ := newTestNode(t)
	n.cfg.Cursor.StateDB = cfg.Cursor.StateDB
	hold, err := cursorhold.New(n.now(), time.Hour, "vacuum")
	if err != nil {
		t.Fatal(err)
	}
	n.mu.Lock()
	n.cursorHold = hold
	n.mu.Unlock()
	n.setUsageFetcher("cursor", func(context.Context) usage.Report {
		t.Error("fetcher ran during a hold")
		return usage.Report{}
	})
	access, _, fault := n.cursorAccess(context.Background())
	if access != "" || fault != usage.ErrUnavailable {
		t.Fatalf("hold fault %q token-present %v", fault, access != "")
	}
	got := usageReport(t, n, `{"app":"cursor","refresh":true}`)
	if got.Error != usage.ErrUnavailable {
		t.Fatalf("report %s", got.Error)
	}
}

// The usage report reaches the same hub the host adapter does: its discovery
// file is under <data_dir>/daemon.
func TestUsageAntigravityFindsTheHub(t *testing.T) {
	stubAGProcess(t)
	dataDir := t.TempDir()
	_, port := newFakeAGHub(t, agToken)
	writeAGHub(t, dataDir, port, agToken)
	n, _ := agNode(t, dataDir)
	got := usageReport(t, n, `{"app":"antigravity","refresh":true}`)
	if got.Error != "" || got.Plan != "Synth" || len(got.Meters) != 1 || got.Account == "" || got.Account == "someone@x.com" {
		t.Fatalf("report %+v", got)
	}
}

func TestUsageAntigravityNotRunning(t *testing.T) {
	n, _ := newTestNode(t)
	got := usageReport(t, n, `{"app":"antigravity","refresh":true}`)
	if got.Error != usage.ErrUnavailable || got.Reason != usage.ReasonNotRunning {
		t.Fatalf("error %s reason %s", got.Error, got.Reason)
	}
}

func TestUsagePoolTokenFallback(t *testing.T) {
	const email = "Person@Example.com"
	enc, boundRefresh := loginShapeFixture(t)
	n, logs := newTestNode(t)
	writeStateDB(t, n.cfg.Cursor.StateDB, "conv")
	h, err := sql.Open("sqlite", db.WriteDSN(n.cfg.Cursor.StateDB))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.Exec(`INSERT INTO ItemTable VALUES (?, ?), (?, ?), (?, ?)`,
		"cursorAuth/accessToken", enc,
		"cursorAuth/refreshToken", enc,
		"cursorAuth/cachedEmail", email); err != nil {
		h.Close()
		t.Fatal(err)
	}
	h.Close()

	validSub := "auth0|user_pooltoken1"
	valid := cursoracct.Session{AccessToken: sessionJWT(validSub), RefreshToken: sessionJWT(validSub), Email: "person@example.com"}
	if err := valid.Check(); err != nil {
		t.Fatal("fixture")
	}
	expiredSub := "auth0|user_expired01"
	expired := cursoracct.Session{AccessToken: sessionJWTExp(expiredSub, 1600000000), RefreshToken: sessionJWTExp(expiredSub, 1600000000), Email: email}
	bound := cursoracct.Session{AccessToken: sessionJWT("auth0|user_devicebound1"), RefreshToken: boundRefresh, Email: email}
	otherSub := "auth0|user_othermail1"
	other := cursoracct.Session{AccessToken: sessionJWT(otherSub), RefreshToken: sessionJWT(otherSub), Email: "other@example.com"}
	now := time.Now()
	key, err := acctpool.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	writePool(t, n, key, []acctpool.Entry{
		poolEntry(other.Email, other, now),
		poolEntry(email, expired, now.Add(-time.Minute)),
		poolEntry(email, bound, now.Add(-time.Hour)),
		poolEntry("", valid, now.Add(-2*time.Hour)),
	})

	var call struct {
		periodBearer bool
		cookieOK     bool
		summaryAuth  bool
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "GetCurrentPeriodUsage"):
			call.periodBearer = r.Header.Get("Authorization") == "Bearer "+valid.AccessToken
			if !call.periodBearer {
				http.Error(w, "no", http.StatusUnauthorized)
				return
			}
			w.Write([]byte(`{"planUsage":{"totalSpend":500,"bonusSpend":0,"limit":2000,"totalPercentUsed":4}}`))
		case strings.HasSuffix(r.URL.Path, "api/usage-summary"):
			call.summaryAuth = r.Header.Get("Authorization") != ""
			cookie := r.Header.Get("Cookie")
			call.cookieOK = strings.HasPrefix(cookie, "WorkosCursorSessionToken=") && strings.Contains(cookie, "user_pooltoken1%3A%3A") && strings.HasSuffix(cookie, valid.AccessToken)
			w.Write([]byte(`{"individualUsage":{"plan":{"breakdown":{"included":500,"bonus":0,"total":500},"limit":2000},"onDemand":{"enabled":false,"used":0,"limit":null}}}`))
		default:
			w.Write([]byte(`{}`))
		}
	}))
	t.Cleanup(srv.Close)
	rep := usage.Cursor{BaseURL: srv.URL, Token: n.cursorAccess}.Fetch(context.Background())
	raw, _ := json.Marshal(rep)
	if strings.Contains(string(raw), valid.AccessToken) || strings.Contains(string(raw), enc) || strings.Contains(logs.String(), valid.AccessToken) || strings.Contains(logs.String(), enc) {
		t.Fatal("a token reached the report or the log")
	}
	if !call.periodBearer || !call.cookieOK || call.summaryAuth || rep.Error != "" || rep.Account != "Pe***@Example.com" {
		t.Fatalf("auth period=%v cookie=%v summaryAuth=%v err=%s account=%s", call.periodBearer, call.cookieOK, call.summaryAuth, rep.Error, rep.Account)
	}
	var spend usage.Meter
	for _, m := range rep.Meters {
		if m.ID == "spend" {
			spend = m
		}
	}
	if spend.Used == nil || *spend.Used != 5 || spend.Limit == nil || *spend.Limit != 20 {
		t.Fatalf("spend %+v", spend)
	}

	writePool(t, n, key, []acctpool.Entry{poolEntry(other.Email, other, now)})
	asked := false
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = true
		http.Error(w, "no", http.StatusUnauthorized)
	}))
	t.Cleanup(srv2.Close)
	rep = usage.Cursor{BaseURL: srv2.URL, Token: n.cursorAccess}.Fetch(context.Background())
	raw, _ = json.Marshal(rep)
	if asked || strings.Contains(string(raw), enc) || rep.Error != usage.ErrUnavailable || rep.Reason != usage.ReasonEncrypted || rep.Account != "Pe***@Example.com" {
		t.Fatalf("asked=%v err=%s reason=%s account=%s", asked, rep.Error, rep.Reason, rep.Account)
	}
}

func loginShapeFixture(t *testing.T) (enc, boundRefresh string) {
	t.Helper()
	a, ok := adapters.For("3.32.25")
	if !ok || a.LoginShape == nil {
		t.Fatal("login shape")
	}
	sh := a.LoginShape()
	if sh.EncryptedPrefix == "" || sh.DeviceBoundRefreshPrefix == "" {
		t.Fatal("login shape prefixes")
	}
	return sh.EncryptedPrefix + "not-a-real-token", sh.DeviceBoundRefreshPrefix + strings.Repeat("a", 24)
}

func sessionJWTExp(sub string, exp int64) string {
	head := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`))
	body := base64.RawURLEncoding.EncodeToString([]byte(`{"type":"session","sub":"` + sub + `","exp":` + strconv.FormatInt(exp, 10) + `}`))
	return head + "." + body + ".sig"
}

func poolEntry(email string, s cursoracct.Session, at time.Time) acctpool.Entry {
	return acctpool.Entry{
		ID:        acctpool.EntryID(acctpool.AppCursor, s.Subject()),
		App:       acctpool.AppCursor,
		Email:     email,
		Source:    acctpool.SourceToken,
		Secret:    s.Secret(),
		UpdatedAt: at,
	}
}

func writePool(t *testing.T, n *Node, key acctpool.Key, entries []acctpool.Entry) {
	t.Helper()
	if err := acctpool.SaveKey(filepath.Join(n.cfg.Paths.Config, "account-pool.key"), key); err != nil {
		t.Fatal(err)
	}
	sealed, err := acctpool.Seal(key, acctpool.Doc{Entries: entries})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(map[string]any{"rev": 1, "data": sealed})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(n.cfg.Paths.Config, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(n.cfg.Paths.Config, "account-pool.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func usageReport(t *testing.T, n *Node, args string) usage.Report {
	t.Helper()
	res, err := call(t, n, "usage.get", args)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(res)
	var rep usage.Report
	if json.Unmarshal(b, &rep) != nil {
		t.Fatalf("decode %s", b)
	}
	return rep
}
