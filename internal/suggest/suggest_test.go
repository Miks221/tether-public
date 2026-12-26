package suggest

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"
)

func TestBuildPrompt(t *testing.T) {
	longUser := strings.Repeat("用", 900)
	longAsst := strings.Repeat("答", 2000)
	p, ok := BuildPrompt("标题", []Bubble{
		{Role: "tool", Text: "ignored"},
		{Role: "user", Text: longUser, Context: "secret"},
		{Role: "assistant", Text: longAsst},
	})
	if !ok {
		t.Fatal("expected ok")
	}
	if strings.Contains(p.User, "secret") || strings.Contains(p.User, "tool") {
		t.Fatal("must not include context or tools")
	}
	if utf8.RuneCountInString(p.User) > maxExcerpt+maxTitle+20 {
		t.Fatalf("excerpt too long: %d", utf8.RuneCountInString(p.User))
	}
	if !strings.Contains(p.User, "答") {
		t.Fatal("assistant excerpt missing")
	}
	_, ok = BuildPrompt("x", []Bubble{{Role: "user", Text: "only user"}})
	if ok {
		t.Fatal("last must be assistant")
	}
}

func TestPromptInstructions(t *testing.T) {
	for _, instruction := range []string{
		"JSON", "30", "不同回应方向", "至少给 2 条", "前两条", "肯定/同意", "否定/拒绝",
		"不能代替否定方向", "不强塞 yes/no", "不同意图", "不必凑满四条", "正文只作参考",
	} {
		if !strings.Contains(systemPrompt, instruction) {
			t.Errorf("system prompt missing %q", instruction)
		}
	}
}

func TestSuggestionChoicesReachModelAndKeepBothDirections(t *testing.T) {
	for _, scenario := range []struct {
		name    string
		user    string
		last    string
		replies []string
	}{
		{"confirmation", "检查发布条件", "检查通过，要现在发布吗？", []string{"现在发布", "先不发布"}},
		{"negative question", "看看旧界面", "旧界面不保留了吗？", []string{"保留旧界面", "不保留旧界面"}},
		{"english", "Check the rollout", "Should I deploy now?", []string{"Deploy now", "Do not deploy"}},
		{"alternatives", "调整布局", "桌面用方案 A 还是方案 B？", []string{"桌面用方案 A", "桌面用方案 B"}},
		{"open question", "检查包含日期列和备注列的表格", "表格已整理，接下来需要调整哪一列？", []string{"缩窄备注列", "把日期列放到最前面"}},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			prompt, ok := BuildPrompt("选择回复", []Bubble{
				{Role: "user", Text: scenario.user},
				{Role: "assistant", Text: scenario.last},
			})
			if !ok {
				t.Fatal("prompt missing")
			}
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				var body chatRequest
				if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
					t.Error(err)
					writer.WriteHeader(http.StatusBadRequest)
					return
				}
				if len(body.Messages) != 2 || body.Messages[0].Role != "system" || body.Messages[0].Content != systemPrompt ||
					body.Messages[1].Role != "user" || !strings.Contains(body.Messages[1].Content, scenario.last) {
					t.Errorf("unexpected prompt: %+v", body.Messages)
				}
				content, err := json.Marshal(map[string]any{"replies": scenario.replies})
				if err != nil {
					t.Error(err)
					return
				}
				json.NewEncoder(writer).Encode(map[string]any{
					"choices": []any{map[string]any{"message": map[string]string{"content": string(content)}}},
				})
			}))
			defer server.Close()
			replies, err := Generate(context.Background(), Input{
				BaseURL: server.URL, ModelID: "fixture", KeyFile: testKey(t), System: prompt.System, User: prompt.User,
			})
			if err != nil || len(replies) != 2 || replies[0] != scenario.replies[0] || replies[1] != scenario.replies[1] {
				t.Fatalf("want %q, got %q, error %v", scenario.replies, replies, err)
			}
		})
	}
}

func TestCleanReplies(t *testing.T) {
	raw := `{"replies":["ok","ok","","` + strings.Repeat("长", 100) + `","` + "\u202e\u200bok2" + `","c","d","e"]}`
	got := CleanReplies(raw)
	if len(got) != 4 {
		t.Fatalf("want 4, got %v", got)
	}
	if len([]rune(got[1])) > maxReplyRune {
		t.Fatalf("truncated: %d", len([]rune(got[1])))
	}
	for _, s := range got {
		for _, r := range s {
			if unicode.Is(unicode.Cc, r) || unicode.Is(unicode.Cf, r) {
				t.Fatalf("invisible %q in %q", r, s)
			}
		}
	}
	arr := CleanReplies(`["a","b"]`)
	if len(arr) != 2 || arr[0] != "a" {
		t.Fatalf("array: %v", arr)
	}
}

func TestReadKeyFile(t *testing.T) {
	dir := t.TempDir()
	ok := filepath.Join(dir, "ok")
	if err := os.WriteFile(ok, []byte("  key-line  \n"), 0o600); err != nil { // alloc: fake test fixture
		t.Fatal(err)
	}
	k, err := ReadKeyFile(ok)
	if err != nil || k != "key-line" {
		t.Fatalf("ok: %q %v", k, err)
	}
	miss := filepath.Join(dir, "miss")
	if _, err := ReadKeyFile(miss); err == nil {
		t.Fatal("missing file")
	}
	if runtime.GOOS != "windows" {
		open := filepath.Join(dir, "open")
		if err := os.WriteFile(open, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadKeyFile(open); err == nil {
			t.Fatal("644 must refuse")
		}
	}
}

func TestReadKeyFileRefusesLinkAndLarge(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	dir := t.TempDir()
	real := filepath.Join(dir, "real")
	if err := os.WriteFile(real, []byte("key-line"), 0o600); err != nil { // alloc: fake test fixture
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadKeyFile(link); err == nil {
		t.Fatal("a link must be refused")
	}
	big := filepath.Join(dir, "big")
	if err := os.WriteFile(big, []byte(strings.Repeat("k", maxKeyFile+1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadKeyFile(big); err == nil {
		t.Fatal("an oversized key file must be refused")
	}
}

func TestCleanRepliesLineSeparators(t *testing.T) {
	got := CleanReplies(`["a\u2028b\u2029c\u0085d"]`)
	if len(got) != 1 || got[0] != "a b c d" {
		t.Fatalf("got %q", got)
	}
}

func TestClipAssistantLength(t *testing.T) {
	got := clipAssistant(strings.Repeat("答", 2000))
	if n := utf8.RuneCountInString(got); n != maxAssistant {
		t.Fatalf("clipped to %d runes, want %d", n, maxAssistant)
	}
}

func testKey(t *testing.T) string {
	t.Helper()
	key := filepath.Join(t.TempDir(), "k")
	if err := os.WriteFile(key, []byte("sk-test"), 0o600); err != nil { // alloc: fake test fixture
		t.Fatal(err)
	}
	return key
}

func TestClientErrorCarriesNoBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte("upstream-secret-detail"))
	}))
	defer srv.Close()
	_, err := Generate(context.Background(), Input{BaseURL: srv.URL, ModelID: "m", KeyFile: testKey(t), System: "s", User: "u"})
	if err == nil || strings.Contains(err.Error(), "upstream-secret-detail") || !errors.Is(err, ErrUnavailable) {
		t.Fatalf("err %v", err)
	}
}

func TestClientRefusesLargeBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(strings.Repeat(" ", maxBody+10)))
	}))
	defer srv.Close()
	_, err := Generate(context.Background(), Input{BaseURL: srv.URL, ModelID: "m", KeyFile: testKey(t), System: "s", User: "u"})
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("err %v", err)
	}
}

func TestClientEmptyChoices(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"choices":[]}`))
	}))
	defer srv.Close()
	_, err := Generate(context.Background(), Input{BaseURL: srv.URL, ModelID: "m", KeyFile: testKey(t), System: "s", User: "u"})
	if !errors.Is(err, ErrUnparsed) {
		t.Fatalf("err %v", err)
	}
}

func TestClientIgnoresEnvironmentProxy(t *testing.T) {
	tr, ok := newClient().Transport.(*http.Transport)
	if !ok || tr.Proxy != nil || !tr.DisableKeepAlives {
		t.Fatalf("transport %+v", tr)
	}
}

func TestClientRefusesRedirect(t *testing.T) {
	var second atomic.Int32
	trap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		second.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer trap.Close()
	redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", trap.URL)
		w.WriteHeader(http.StatusTemporaryRedirect)
	}))
	defer redir.Close()
	key := filepath.Join(t.TempDir(), "k")
	if err := os.WriteFile(key, []byte("sk-test"), 0o600); err != nil { // alloc: fake test fixture
		t.Fatal(err)
	}
	_, err := Generate(context.Background(), Input{
		BaseURL: redir.URL, ModelID: "m", KeyFile: key,
		System: "s", User: "u",
	})
	if err == nil {
		t.Fatal("expected error")
	}
	if second.Load() != 0 {
		t.Fatal("redirect target must not be called")
	}
}

func TestClientTimeout(t *testing.T) {
	old := requestTimeout
	requestTimeout = 50 * time.Millisecond
	t.Cleanup(func() { requestTimeout = old })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(200 * time.Millisecond)
		w.Write([]byte(`{"choices":[{"message":{"content":"{\"replies\":[\"a\"]}"}}]}`))
	}))
	defer srv.Close()
	key := filepath.Join(t.TempDir(), "k")
	if err := os.WriteFile(key, []byte("sk-test"), 0o600); err != nil { // alloc: fake test fixture
		t.Fatal(err)
	}
	_, err := Generate(context.Background(), Input{
		BaseURL: srv.URL, ModelID: "m", KeyFile: key,
		System: "s", User: "u",
	})
	if err == nil {
		t.Fatal("timeout expected")
	}
}

func TestClientNoThinking(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewDecoder(r.Body).Decode(&body)
		w.Write([]byte(`{"choices":[{"message":{"content":"{\"replies\":[\"hi\"]}"}}]}`))
	}))
	defer srv.Close()
	key := filepath.Join(t.TempDir(), "k")
	os.WriteFile(key, []byte("sk-test"), 0o600) // alloc: fake test fixture
	out, err := Generate(context.Background(), Input{
		BaseURL: srv.URL, ModelID: "m", KeyFile: key, NoThinking: true,
		System: "s", User: `{"replies":[]}`,
	})
	if err != nil || len(out) != 1 {
		t.Fatalf("got %v %v", out, err)
	}
	th, _ := body["thinking"].(map[string]any)
	if th["type"] != "disabled" {
		t.Fatalf("thinking %+v", body["thinking"])
	}
}
