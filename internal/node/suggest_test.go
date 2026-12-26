package node

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/identity"
	"github.com/Miks221/tether-public/internal/protocol"
	"github.com/Miks221/tether-public/internal/suggest"
)

func testSuggestNode(t *testing.T, mods ...func(*config.Node)) (*Node, *syncBuffer) {
	t.Helper()
	cfg := testConfig(t)
	if err := os.MkdirAll(cfg.Paths.Config, 0o700); err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(cfg.Paths.Config, "model.key")
	if err := os.WriteFile(keyPath, []byte("sk-fixture"), 0o600); err != nil { // alloc: fake test fixture
		t.Fatal(err)
	}
	cfg.Models = []config.Model{{Name: "ds", BaseURL: "https://127.0.0.1:9/v1", KeyFile: keyPath, Default: true}}
	cfg.Suggest = config.Suggest{Enable: true, ModelID: "deepseek-flash"}
	for _, m := range mods {
		m(&cfg)
	}
	logs := &syncBuffer{}
	n, err := New(cfg, Options{Version: "test", Logger: slog.New(slog.NewJSONHandler(logs, nil))})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(n.Close)
	return n, logs
}

func suggestHist() *fakeHistory {
	return &fakeHistory{page: db.Page{Bubbles: []db.Bubble{
		{ID: "u1", RowID: 1, Role: "user", Text: "question"},
		{ID: "a1", RowID: 2, Role: "assistant", Text: "answer here"},
	}}}
}

func doSuggest(t *testing.T, n *Node, c Caller, host, id string) suggestReply {
	t.Helper()
	raw, _ := json.Marshal(map[string]string{"host": host, "id": id})
	res, err := n.Do(context.Background(), c, string(capability.ReplySuggest), raw)
	if err != nil {
		t.Fatal(err)
	}
	return res.(suggestReply)
}

func TestReplySuggestReturnsReplies(t *testing.T) {
	n, _ := testSuggestNode(t)
	n.SetHistory(suggestHist())
	n.suggestCall = func(context.Context, suggest.Input) ([]string, error) {
		return []string{"选 A", "继续改"}, nil
	}
	out := doSuggest(t, n, Caller{}, hostCursor, "c1")
	if len(out.Replies) != 2 || out.Replies[0] != "选 A" {
		t.Fatalf("%+v", out)
	}
}

func TestReplySuggestNoReadSkipsCache(t *testing.T) {
	n, _ := testSuggestNode(t)
	n.SetHistory(suggestHist())
	var calls atomic.Int32
	n.suggestCall = func(context.Context, suggest.Input) ([]string, error) {
		calls.Add(1)
		return []string{"cached"}, nil
	}
	_ = doSuggest(t, n, Caller{}, hostCursor, "c1")
	if calls.Load() != 1 {
		t.Fatalf("warm cache calls %d", calls.Load())
	}
	id, _ := identity.Generate()
	grants := capability.DefaultSet()
	delete(grants, capability.ConversationRead)
	if _, err := n.rem.roster.Add("noread", id.Public(), grants, time.Now()); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]string{"host": hostCursor, "id": "c1"})
	res, err := n.Do(context.Background(), Caller{Remote: true, Device: id.ID()}, string(capability.ReplySuggest), raw)
	if err != nil {
		t.Fatal(err)
	}
	out := res.(suggestReply)
	if out.Reason != "no_read" || len(out.Replies) != 0 || out.Cached {
		t.Fatalf("%+v", out)
	}
	if calls.Load() != 1 {
		t.Fatal("model called again")
	}
}

func TestReplySuggestGuestRefused(t *testing.T) {
	n, _ := testSuggestNode(t)
	_, err := n.Do(context.Background(), Caller{Share: "sh1"}, string(capability.ReplySuggest), json.RawMessage(`{"host":"cursor","id":"c1"}`))
	if code(err) != protocol.CodeUnauthorized {
		t.Fatal(err)
	}
}

func TestReplySuggestBadArgs(t *testing.T) {
	n, _ := testSuggestNode(t)
	for _, args := range []string{`{"host":"nope","id":"x"}`, `{"host":"cursor","id":""}`} {
		_, err := call(t, n, string(capability.ReplySuggest), args)
		if code(err) != protocol.CodeBadRequest {
			t.Fatalf("%s: %v", args, err)
		}
	}
}

func TestReplySuggestOff(t *testing.T) {
	cfg := testConfig(t)
	cfg.Suggest.Enable = false
	cfg.Models = []config.Model{{Name: "x", BaseURL: "https://a/v1", KeyFile: filepath.Join(t.TempDir(), "missing")}}
	n, err := New(cfg, Options{Version: "test"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(n.Close)
	var called bool
	n.suggestCall = func(context.Context, suggest.Input) ([]string, error) {
		called = true
		return nil, nil
	}
	_, err = call(t, n, string(capability.ReplySuggest), `{"host":"cursor","id":"c1"}`)
	if code(err) != protocol.CodeUnsupported {
		t.Fatal(err)
	}
	if called {
		t.Fatal("model hook ran")
	}
}

func TestReplySuggestHostOff(t *testing.T) {
	n, _ := testSuggestNode(t, func(c *config.Node) { c.Suggest.Hosts = []string{"codex"} })
	out := doSuggest(t, n, Caller{}, hostCursor, "c1")
	if out.Reason != "host_off" || len(out.Replies) != 0 {
		t.Fatalf("%+v", out)
	}
}

func TestReplySuggestBusy(t *testing.T) {
	n, _ := testSuggestNode(t)
	n.SetHistory(suggestHist())
	n.suggestCall = func(context.Context, suggest.Input) ([]string, error) {
		t.Fatal("read must not run")
		return nil, nil
	}
	n.mu.Lock()
	n.generating["c1"] = true
	n.mu.Unlock()
	out := doSuggest(t, n, Caller{}, hostCursor, "c1")
	if !out.Busy || len(out.Replies) != 0 {
		t.Fatalf("%+v", out)
	}
}

func TestReplySuggestCacheAndNewReply(t *testing.T) {
	n, _ := testSuggestNode(t)
	h := suggestHist()
	n.SetHistory(h)
	var calls atomic.Int32
	n.suggestCall = func(context.Context, suggest.Input) ([]string, error) {
		calls.Add(1)
		return []string{"one"}, nil
	}
	if out := doSuggest(t, n, Caller{}, hostCursor, "c1"); out.Cached || out.Replies[0] != "one" {
		t.Fatalf("first %+v", out)
	}
	if out := doSuggest(t, n, Caller{}, hostCursor, "c1"); !out.Cached {
		t.Fatalf("second should hit cache %+v", out)
	}
	if calls.Load() != 1 {
		t.Fatalf("calls %d", calls.Load())
	}
	h.page.Bubbles = append(h.page.Bubbles, db.Bubble{ID: "u2", RowID: 3, Role: "user", Text: "more"})
	h.page.Bubbles = append(h.page.Bubbles, db.Bubble{ID: "a2", RowID: 4, Role: "assistant", Text: "new tail"})
	if out := doSuggest(t, n, Caller{}, hostCursor, "c1"); out.Cached {
		t.Fatalf("new assistant should miss cache %+v", out)
	}
	if calls.Load() != 2 {
		t.Fatalf("calls %d", calls.Load())
	}
}

func TestReplySuggestSingleFlight(t *testing.T) {
	n, _ := testSuggestNode(t)
	n.SetHistory(suggestHist())
	var calls atomic.Int32
	n.suggestCall = func(ctx context.Context, in suggest.Input) ([]string, error) {
		calls.Add(1)
		time.Sleep(80 * time.Millisecond)
		return []string{"shared"}, nil
	}
	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out := doSuggest(t, n, Caller{}, hostCursor, "c1")
			if out.Replies[0] != "shared" {
				t.Errorf("%+v", out)
			}
		}()
	}
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("calls %d", calls.Load())
	}
}

func TestReplySuggestRateLimit(t *testing.T) {
	n, _ := testSuggestNode(t)
	n.SetHistory(suggestHist())
	now := n.now()
	n.suggests.init()
	for i := 0; i < suggestPerHour; i++ {
		n.suggests.at = append(n.suggests.at, now)
	}
	var calls atomic.Int32
	n.suggestCall = func(context.Context, suggest.Input) ([]string, error) {
		calls.Add(1)
		return nil, suggest.ErrUnavailable
	}
	_, err := call(t, n, string(capability.ReplySuggest), `{"host":"cursor","id":"rate-new"}`)
	if code(err) != protocol.CodeUnavailable {
		t.Fatal(err)
	}
	if calls.Load() != 0 {
		t.Fatal("model called over limit")
	}
	// negative cache on another key after a failure
	n.suggests.at = nil
	n.suggestCall = func(context.Context, suggest.Input) ([]string, error) {
		calls.Add(1)
		return nil, suggest.ErrUnavailable
	}
	id := "neg-key"
	_, _ = call(t, n, string(capability.ReplySuggest), `{"host":"cursor","id":"`+id+`"}`)
	if calls.Load() != 1 {
		t.Fatalf("first %d", calls.Load())
	}
	_, err = call(t, n, string(capability.ReplySuggest), `{"host":"cursor","id":"`+id+`"}`)
	if code(err) != protocol.CodeUnavailable {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Fatal("negative cache should block second call")
	}
}

func TestReplySuggestSendsOnlyExcerpt(t *testing.T) {
	n, _ := testSuggestNode(t)
	n.SetHistory(&fakeHistory{page: db.Page{Bubbles: []db.Bubble{
		{ID: "u1", RowID: 1, Role: "user", Text: "改一下按钮", Context: "CONTEXT-ATTACHED-FILE"},
		{ID: "t1", RowID: 2, Role: "tool", Text: "TOOL-OUTPUT-LINES"},
		{ID: "a1", RowID: 3, Role: "assistant", Text: strings.Repeat("答", 3000)},
	}}})
	var got suggest.Input
	n.suggestCall = func(_ context.Context, in suggest.Input) ([]string, error) {
		got = in
		return []string{"好"}, nil
	}
	_ = doSuggest(t, n, Caller{}, hostCursor, "c1")
	if strings.Contains(got.User, "CONTEXT-ATTACHED-FILE") || strings.Contains(got.User, "TOOL-OUTPUT-LINES") {
		t.Fatalf("excerpt carries more than message text: %.200s", got.User)
	}
	if !strings.Contains(got.User, "改一下按钮") || strings.Count(got.User, "答") > 1500 {
		t.Fatalf("excerpt %d runes", len([]rune(got.User)))
	}
}

func TestReplySuggestBusyReadsNothing(t *testing.T) {
	n, _ := testSuggestNode(t)
	h := suggestHist()
	n.SetHistory(h)
	n.mu.Lock()
	n.generating["c1"] = true
	n.mu.Unlock()
	_ = doSuggest(t, n, Caller{}, hostCursor, "c1")
	h.calls.Lock()
	defer h.calls.Unlock()
	if h.gotID != "" {
		t.Fatalf("page read for %q while busy", h.gotID)
	}
}

func TestReplySuggestDailyCap(t *testing.T) {
	n, _ := testSuggestNode(t)
	n.SetHistory(suggestHist())
	now := n.now()
	n.suggests.init()
	for i := 0; i < suggestPerDay; i++ {
		n.suggests.at = append(n.suggests.at, now.Add(-2*time.Hour))
	}
	n.suggestCall = func(context.Context, suggest.Input) ([]string, error) {
		t.Fatal("model called over the daily cap")
		return nil, nil
	}
	if _, err := call(t, n, string(capability.ReplySuggest), `{"host":"cursor","id":"c1"}`); code(err) != protocol.CodeUnavailable {
		t.Fatal(err)
	}
}

func TestReplySuggestExpiresAndEvicts(t *testing.T) {
	n, _ := testSuggestNode(t)
	h := suggestHist()
	n.SetHistory(h)
	clock := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	n.now = func() time.Time { mu.Lock(); defer mu.Unlock(); return clock }
	var calls atomic.Int32
	n.suggestCall = func(context.Context, suggest.Input) ([]string, error) {
		calls.Add(1)
		return []string{"x"}, nil
	}
	_ = doSuggest(t, n, Caller{}, hostCursor, "c1")
	mu.Lock()
	clock = clock.Add(suggestTTL)
	mu.Unlock()
	if out := doSuggest(t, n, Caller{}, hostCursor, "c1"); out.Cached || calls.Load() != 2 {
		t.Fatalf("an hour-old entry served: %+v calls %d", out, calls.Load())
	}
	n.suggests.mu.Lock()
	for i := 0; i < suggestMaxEntries+10; i++ {
		n.suggests.mem[strconv.Itoa(i)] = suggestSlot{replies: []string{"y"}, until: clock.Add(time.Hour), saved: clock.Add(time.Duration(i) * time.Second)}
	}
	n.suggests.evict()
	_, oldest := n.suggests.mem["0"]
	_, newest := n.suggests.mem[strconv.Itoa(suggestMaxEntries+9)]
	size := len(n.suggests.mem)
	n.suggests.mu.Unlock()
	if size != suggestMaxEntries || oldest || !newest {
		t.Fatalf("size %d oldest kept %v newest kept %v", size, oldest, newest)
	}
}

func TestReplySuggestAskerLeaving(t *testing.T) {
	n, _ := testSuggestNode(t)
	n.SetHistory(suggestHist())
	release := make(chan struct{})
	var sawCancel atomic.Bool
	n.suggestCall = func(ctx context.Context, _ suggest.Input) ([]string, error) {
		<-release
		sawCancel.Store(ctx.Err() != nil)
		return []string{"留给别的设备"}, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = n.Do(ctx, Caller{}, string(capability.ReplySuggest), json.RawMessage(`{"host":"cursor","id":"c1"}`))
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	close(release)
	<-done
	if sawCancel.Load() {
		t.Fatal("the model call was cancelled with its asker")
	}
	out := doSuggest(t, n, Caller{}, hostCursor, "c1")
	if !out.Cached || len(out.Replies) != 1 {
		t.Fatalf("next device %+v", out)
	}
}

func TestReplySuggestUnparsedStaysEmpty(t *testing.T) {
	n, _ := testSuggestNode(t)
	n.SetHistory(suggestHist())
	var calls atomic.Int32
	n.suggestCall = func(context.Context, suggest.Input) ([]string, error) {
		calls.Add(1)
		return []string{}, nil
	}
	for i := 0; i < 2; i++ {
		if out := doSuggest(t, n, Caller{}, hostCursor, "c1"); len(out.Replies) != 0 || out.Cached {
			t.Fatalf("try %d %+v", i, out)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("calls %d", calls.Load())
	}
}

func TestReplySuggestLogsNoContent(t *testing.T) {
	n, logs := testSuggestNode(t)
	n.SetHistory(suggestHist())
	const secret = "TITLE-SECRET-MESSAGE" // alloc: fake test fixture
	n.suggestCall = func(context.Context, suggest.Input) ([]string, error) {
		return []string{secret}, nil
	}
	_ = doSuggest(t, n, Caller{}, hostCursor, "c1")
	body := logs.String()
	if strings.Contains(body, secret) || strings.Contains(body, "question") || strings.Contains(body, "answer") {
		t.Fatalf("log leaked content: %s", body)
	}
	if !strings.Contains(body, "reply suggest") {
		t.Fatalf("missing log line: %s", body)
	}
}
