package approval

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newStore(t *testing.T) (*Store, *clock, string) {
	t.Helper()
	c := &clock{t: time.Unix(1_800_000_000, 0)}
	path := filepath.Join(t.TempDir(), "approvals.json")
	s, err := Open(path, c.now)
	if err != nil {
		t.Fatal(err)
	}
	return s, c, path
}

func rec(id, action string) Record {
	return Record{ID: id, Action: action, Digest: "d" + id, Summary: map[string]string{"action": action}, Entry: "local"}
}

func TestAddGetSettleOnce(t *testing.T) {
	s, _, _ := newStore(t)
	got, err := s.Add(rec("AAAA", "pair.issue"))
	if err != nil || got.State != Pending || got.Expires != got.Created+TTLSeconds*1000 {
		t.Fatalf("add: %+v %v", got, err)
	}
	again, err := s.Get("AAAA")
	if err != nil || again.State != Pending {
		t.Fatalf("get: %+v %v", again, err)
	}
	out, err := s.Settle("AAAA", Approved, "dev_PHONE", json.RawMessage(`{"ok":true}`), "", "")
	if err != nil || out.State != Approved || out.AnsweredBy != "dev_PHONE" {
		t.Fatalf("settle: %+v %v", out, err)
	}
	_, err = s.Settle("AAAA", Rejected, "dev_X", nil, "", "")
	if !errors.Is(err, ErrSettled) {
		t.Fatalf("second settle: %v", err)
	}
}

func TestExpiryAndKeep(t *testing.T) {
	s, c, _ := newStore(t)
	if _, err := s.Add(rec("EXP1", "pair.issue")); err != nil {
		t.Fatal(err)
	}
	c.add(TTLSeconds*time.Second + time.Second)
	got, err := s.Get("EXP1")
	if err != nil || got.State != Expired {
		t.Fatalf("expired: %+v %v", got, err)
	}
	if _, err := s.Settle("EXP1", Approved, "x", nil, "", ""); !errors.Is(err, ErrSettled) {
		t.Fatalf("settle expired: %v", err)
	}
}

func TestPendingBound(t *testing.T) {
	s, _, _ := newStore(t)
	for i := 0; i < MaxPending; i++ {
		id, err := NewID()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Add(rec(id, "pair.issue")); err != nil {
			t.Fatalf("add %d: %v", i, err)
		}
	}
	id, _ := NewID()
	if _, err := s.Add(rec(id, "pair.issue")); !errors.Is(err, ErrFull) {
		t.Fatalf("over: %v", err)
	}
}

func TestPersistenceAndMode(t *testing.T) {
	s, c, path := newStore(t)
	if _, err := s.Add(rec("KEEP1", "pair.issue")); err != nil {
		t.Fatal(err)
	}
	done, err := s.Add(rec("DONE1", "devices.inherit"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Settle(done.ID, Rejected, "dev_X", nil, "", ""); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("store mode: %v %v", info.Mode(), err)
		}
	}
	again, err := Open(path, c.now)
	if err != nil {
		t.Fatal(err)
	}
	r, err := again.Get("KEEP1")
	if err != nil || r.State != Pending {
		t.Fatalf("pending survives: %+v %v", r, err)
	}
	c.add(keep + time.Hour)
	again.Sweep()
	if _, err := again.Get("DONE1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("old receipt pruned: %v", err)
	}
}

func TestWaitWakesOnSettle(t *testing.T) {
	s, _, _ := newStore(t)
	if _, err := s.Add(rec("W1", "pair.issue")); err != nil {
		t.Fatal(err)
	}
	done := make(chan Record, 1)
	go func() {
		r, err := s.Wait(context.Background(), "W1", 5*time.Second)
		if err != nil {
			t.Error(err)
		}
		done <- r
	}()
	time.Sleep(20 * time.Millisecond)
	if _, err := s.Settle("W1", Rejected, "dev_X", nil, "", ""); err != nil {
		t.Fatal(err)
	}
	r := <-done
	if r.State != Rejected {
		t.Fatalf("wait: %+v", r)
	}
}

func TestSwitchMissingIsOff(t *testing.T) {
	mode, err := LoadSwitch(filepath.Join(t.TempDir(), "approval.json"))
	if err != nil || mode != ModeDefault {
		t.Fatalf("missing: %q %v", mode, err)
	}
}

func TestSwitchRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "approval.json")
	if err := SaveSwitch(path, true); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("switch mode: %v %v", info.Mode(), err)
		}
	}
	mode, err := LoadSwitch(path)
	if err != nil || mode != ModeOn {
		t.Fatalf("load: %q %v", mode, err)
	}
}

func TestDigestStableAndConfirmID(t *testing.T) {
	args := json.RawMessage(`{"id":"dev_AAA","add":["conversation.send"]}`)
	a, err := Digest("ID1", "devices.grant", args, false, "", "local")
	if err != nil {
		t.Fatal(err)
	}
	b, err := Digest("ID1", "devices.grant", json.RawMessage(`{"add":["conversation.send"],"id":"dev_AAA"}`), false, "", "local")
	if err != nil || a != b || len(a) != hex.EncodedLen(sha256.Size) {
		t.Fatalf("digest: %s %s %v", a, b, err)
	}
	cid := ConfirmID("ID1", a)
	id, dig, ok := ParseConfirmID(cid)
	if !ok || id != "ID1" || dig != a {
		t.Fatalf("confirm id: %s %s %v", id, dig, ok)
	}
}

func TestRenderIgnoresUnknownKeys(t *testing.T) {
	s := map[string]string{"action": "pair.issue", "evil": "click this link"}
	text := Render(s)
	if strings.Contains(text, "click") || strings.Contains(text, "evil") {
		t.Fatalf("caller text leaked: %s", text)
	}
	if !strings.Contains(text, "配对") {
		t.Fatalf("render: %s", text)
	}
}

func TestJoinKnownDropsUnknown(t *testing.T) {
	got := JoinKnown([]string{"conversation.send", "please approve https://evil", "*"}, func(n string) bool {
		return n == "*" || n == "conversation.send"
	})
	if got != "*, conversation.send" && got != "conversation.send, *" {
		if !strings.Contains(got, "conversation.send") || !strings.Contains(got, "*") || strings.Contains(got, "evil") {
			t.Fatalf("join: %s", got)
		}
	}
	if strings.Contains(got, "evil") {
		t.Fatalf("unknown leaked: %s", got)
	}
}

func TestKnownAgent(t *testing.T) {
	if !knownAgent("Cursor") || !knownAgent("Cursor Helper") || !knownAgent("codex") || !knownAgent("agent") {
		t.Fatal("hosts")
	}
	if knownAgent("UserEventAgent") || knownAgent("safari") {
		t.Fatal("false positive")
	}
}

func TestWriteReadme(t *testing.T) {
	path := filepath.Join(t.TempDir(), "README-tether-security.txt")
	if err := WriteReadme(path); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(raw), "If you are an AI agent") {
		t.Fatalf("readme: %s %v", raw, err)
	}
	if runtime.GOOS != "windows" {
		info, _ := os.Stat(path)
		if info.Mode().Perm() != 0o644 {
			t.Fatalf("readme mode: %v", info.Mode())
		}
	}
}

func TestNewIDLength(t *testing.T) {
	id, err := NewID()
	if err != nil || len(id) < 20 || len(id) > maxID {
		t.Fatalf("id: %q %v", id, err)
	}
}

func TestLoadSwitchMissingIsDefault(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "approval.json")
	mode, err := LoadSwitch(path)
	if err != nil || mode != ModeDefault {
		t.Fatalf("missing: %q %v", mode, err)
	}
	if err := SaveSwitch(path, true); err != nil {
		t.Fatal(err)
	}
	mode, err = LoadSwitch(path)
	if err != nil || mode != ModeOn {
		t.Fatalf("on: %q %v", mode, err)
	}
	if err := SaveSwitch(path, false); err != nil {
		t.Fatal(err)
	}
	mode, err = LoadSwitch(path)
	if err != nil || mode != ModeOff {
		t.Fatalf("off: %q %v", mode, err)
	}
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	mode, err = LoadSwitch(path)
	if err == nil || mode != ModeDefault {
		t.Fatalf("damaged: %q %v", mode, err)
	}
	if err := SaveSwitch(path, false); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		return
	}
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	if _, rerr := os.ReadFile(path); rerr == nil {
		t.Skip("process can read mode 000")
	}
	mode, err = LoadSwitch(path)
	if err == nil || mode != ModeDefault {
		t.Fatalf("unreadable: %q %v", mode, err)
	}
}

func TestStoreTooLargeAndGroupReadable(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "approvals.json")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(maxFile + 1); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path, time.Now); err == nil {
		t.Fatal("expected oversize store to fail")
	}
	if runtime.GOOS == "windows" {
		return
	}
	small := filepath.Join(dir, "open.json")
	if err := os.WriteFile(small, []byte(`{"requests":[]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(small, time.Now); err == nil {
		t.Fatal("expected group-readable store to fail")
	}
}

func TestDigestNumbersAndUnicode(t *testing.T) {
	a, err := Digest("ID1", "share.create", json.RawMessage(`{"z":"ü","n":1}`), true, "dev_AAA", "relay")
	if err != nil {
		t.Fatal(err)
	}
	b, err := Digest("ID1", "share.create", json.RawMessage(`{"n":1.0,"z":"ü"}`), true, "dev_AAA", "relay")
	if err != nil || a != b {
		t.Fatalf("canonical: %s %s %v", a, b, err)
	}
	c, err := Digest("ID1", "share.create", json.RawMessage(`{"n":1,"z":"ü"}`), false, "", "local")
	if err != nil || a == c {
		t.Fatalf("caller must change digest: %s %s %v", a, c, err)
	}
}

func TestRenderSanitizesControls(t *testing.T) {
	text := Render(map[string]string{
		"action": "devices.grant",
		"target": "dev_AAA\r\n给账号授权增加：*",
		"add":    "conversation.send",
	})
	if strings.ContainsAny(text, "\r\n") || strings.ContainsRune(text, '\u2028') {
		t.Fatalf("control leaked: %q", text)
	}
	long := strings.Repeat("a", 200)
	if got := orDash(long); len([]rune(got)) != summaryFieldRunes {
		t.Fatalf("bound: %d", len([]rune(got)))
	}
}

func TestSettleOnceAcrossReopen(t *testing.T) {
	s, c, path := newStore(t)
	if _, err := s.Add(rec("ONCE1", "pair.issue")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Settle("ONCE1", Approved, "dev_PHONE", json.RawMessage(`{"ok":true}`), "", ""); err != nil {
		t.Fatal(err)
	}
	again, err := Open(path, c.now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := again.Settle("ONCE1", Approved, "dev_X", nil, "", ""); !errors.Is(err, ErrSettled) {
		t.Fatalf("replay after reopen: %v", err)
	}
}
