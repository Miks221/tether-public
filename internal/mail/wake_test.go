package mail

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/config"
)

type hookServer struct {
	srv   *httptest.Server
	mu    sync.Mutex
	got   []map[string]any
	auth  []string
	code  int
	delay time.Duration
}

func newHookServer(t *testing.T) *hookServer {
	h := &hookServer{code: 200}
	h.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		h.mu.Lock()
		h.got = append(h.got, body)
		h.auth = append(h.auth, r.Header.Get("Authorization"))
		code, delay := h.code, h.delay
		h.mu.Unlock()
		if delay > 0 {
			time.Sleep(delay)
		}
		w.WriteHeader(code)
	}))
	t.Cleanup(h.srv.Close)
	return h
}

func (h *hookServer) calls() []map[string]any {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]map[string]any(nil), h.got...)
}

type logLines struct {
	mu    sync.Mutex
	lines []string
}

func (l *logLines) logf(msg string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, msg+" "+fmt.Sprint(args...))
}

func (l *logLines) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

func wakeRig(t *testing.T, edit ...func(*config.MailboxLimits, *config.MailboxStore)) (*rig, *hookServer, *Waker, *logLines) {
	t.Helper()
	r := cloudSeat(t, edit...)
	r.grant("kiro-mac", "grok")
	h := newHookServer(t)
	logs := &logLines{}
	client := h.srv.Client()
	client.Timeout = 2 * time.Second
	w := NewWaker(r.s, []Webhook{{Participant: "grok", URL: h.srv.URL + "/hooks/secret-path", Bearer: "bearer-value"}}, client, logs.logf)
	r.s.hasWeb = w.Has
	return r, h, w, logs
}

func TestWebhookBodyOnlyIDs(t *testing.T) {
	r, h, w, logs := wakeRig(t)
	m := r.send("kiro-mac", SendInput{To: "grok", Subject: "机密主题", Body: "机密正文"})
	w.Once(context.Background())
	calls := h.calls()
	if len(calls) != 1 {
		t.Fatalf("calls: %v", calls)
	}
	body := calls[0]
	if len(body) != 3 || body["event"] != "tether.mail" || body["pending"] != float64(1) {
		t.Fatalf("body: %v", body)
	}
	if idl, _ := body["ids"].([]any); len(idl) != 1 || idl[0] != m.ID {
		t.Fatalf("ids: %v", body["ids"])
	}
	if h.auth[0] != "Bearer bearer-value" {
		t.Fatalf("auth: %q", h.auth[0])
	}
	if l := logs.String(); strings.Contains(l, "secret-path") || strings.Contains(l, "bearer-value") || strings.Contains(l, "机密") || !strings.Contains(l, "127.0.0.1") {
		t.Fatalf("logs: %s", l)
	}
	if p, _ := r.s.Peers("kiro-mac"); len(p) != 1 || p[0].Wake != "webhook" || !p[0].Wakeable {
		t.Fatalf("peers: %+v", p)
	}
}

func TestWebhookNoRetry(t *testing.T) {
	r, h, w, logs := wakeRig(t)
	h.code = 500
	start := time.Now()
	m := r.send("kiro-mac", SendInput{To: "grok"})
	if time.Since(start) > time.Second {
		t.Fatal("send waited on the webhook")
	}
	w.Once(context.Background())
	w.Once(context.Background())
	if n := len(h.calls()); n != 1 {
		t.Fatalf("calls after a 500: %d", n)
	}
	if got := r.inbox("grok").Messages; len(got) != 1 || got[0].ID != m.ID {
		t.Fatalf("the mail is still there to take: %+v", got)
	}
	if !strings.Contains(logs.String(), "status_5xx") {
		t.Fatalf("logs: %s", logs.String())
	}
	// a timeout is sent once too
	h.mu.Lock()
	h.code, h.delay = 200, 500*time.Millisecond
	h.mu.Unlock()
	w.client = func(Webhook) *http.Client {
		c := h.srv.Client()
		c.Timeout = 100 * time.Millisecond
		return c
	}
	r.send("kiro-mac", SendInput{To: "grok"})
	w.Once(context.Background())
	w.Once(context.Background())
	if n := len(h.calls()); n != 2 {
		t.Fatalf("calls after a timeout: %d", n)
	}
	if !strings.Contains(logs.String(), "timeout") {
		t.Fatalf("logs: %s", logs.String())
	}
}

func TestWebhookCoalesce(t *testing.T) {
	r, h, w, _ := wakeRig(t)
	r.send("kiro-mac", SendInput{To: "grok"})
	w.Once(context.Background())
	for i := 0; i < 4; i++ {
		r.send("kiro-mac", SendInput{To: "grok"})
	}
	w.Once(context.Background())
	if n := len(h.calls()); n != 1 {
		t.Fatalf("woken again before taking: %d", n)
	}
	r.c.add(10 * time.Minute)
	w.Once(context.Background())
	calls := h.calls()
	if len(calls) != 2 {
		t.Fatalf("the second wake: %d", len(calls))
	}
	if idl, _ := calls[1]["ids"].([]any); len(idl) != 5 {
		t.Fatalf("the second wake names %v", calls[1]["ids"])
	}
	r.c.add(10 * time.Minute)
	w.Once(context.Background())
	if n := len(h.calls()); n != 2 {
		t.Fatalf("a third wake: %d", n)
	}
	// taking the mail ends the wait; mail back from a lapsed lease wakes nobody
	r.inbox("grok")
	r.c.add(11 * time.Minute)
	w.Once(context.Background())
	if n := len(h.calls()); n != 2 {
		t.Fatalf("mail back from a lease woke grok: %d", n)
	}
	// new mail after inbox wakes again
	r.send("kiro-mac", SendInput{To: "grok"})
	w.Once(context.Background())
	if n := len(h.calls()); n != 3 {
		t.Fatalf("new mail after inbox: %d", n)
	}
}

// TestWakeResetsOnEmptyInbox: looking at the inbox starts the wake over
// even when there is nothing to take (D10).
func TestWakeResetsOnEmptyInbox(t *testing.T) {
	r, h, w, _ := wakeRig(t)
	m := r.send("kiro-mac", SendInput{To: "grok"})
	w.Once(context.Background())
	if got := r.thread("grok", m.Thread); !has(got, m.ID) { // taken without inbox
		t.Fatalf("thread: %v", ids(got))
	}
	if got := r.inbox("grok").Messages; len(got) != 0 {
		t.Fatalf("inbox: %v", got)
	}
	r.send("kiro-mac", SendInput{To: "grok"})
	w.Once(context.Background())
	if n := len(h.calls()); n != 2 {
		t.Fatalf("new mail after an empty inbox: %d wakes", n)
	}
}

func TestWebhookDailyQuota(t *testing.T) {
	r, h, w, _ := wakeRig(t, func(l *config.MailboxLimits, _ *config.MailboxStore) { l.WakesPerDay = 2 })
	r.send("kiro-mac", SendInput{To: "grok"})
	w.Once(context.Background())
	r.inbox("grok")
	r.send("kiro-mac", SendInput{To: "grok"})
	w.Once(context.Background())
	r.inbox("grok")
	r.send("kiro-mac", SendInput{To: "grok"})
	w.Once(context.Background())
	if n := len(h.calls()); n != 2 {
		t.Fatalf("wakes past the quota: %d", n)
	}
	st, err := r.s.Status()
	if err != nil || len(st.Wakes) != 1 || !st.Wakes[0].QuotaFull || st.Wakes[0].WakesToday != 2 {
		t.Fatalf("status: %+v %v", st, err)
	}
	if p, _ := r.s.Peers("kiro-mac"); len(p) != 1 || p[0].Wakeable {
		t.Fatalf("still wakeable: %+v", p)
	}
}

func TestLoadWebhooks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("webhook credentials are checked by file mode; the mailbox runs on Linux and macOS")
	}
	dir := t.TempDir()
	p := filepath.Join(dir, "grok-webhook")
	if err := os.WriteFile(p, []byte(`{"url":"https://example.invalid/hook","bearer":"b"}`), 0o640); err != nil {
		t.Fatal(err)
	}
	cfg := []config.MailboxWebhook{{Participant: "grok", Credential: "grok-webhook"}}
	if _, err := LoadWebhooks(cfg, dir); err == nil {
		t.Fatal("a group-readable credential was accepted")
	}
	os.Chmod(p, 0o400)
	hooks, err := LoadWebhooks(cfg, dir)
	if err != nil || len(hooks) != 1 || hooks[0].URL != "https://example.invalid/hook" {
		t.Fatalf("load: %+v %v", hooks, err)
	}
	os.Chmod(p, 0o600)
	os.WriteFile(p, []byte(`{"url":"http://example.invalid/hook"}`), 0o600)
	if _, err := LoadWebhooks(cfg, dir); err == nil {
		t.Fatal("an http webhook was accepted")
	}
	if _, err := LoadWebhooks(cfg, ""); err == nil {
		t.Fatal("no credentials directory was accepted")
	}
}
