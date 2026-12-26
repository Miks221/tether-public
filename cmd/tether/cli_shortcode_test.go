package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/Miks221/tether-public/internal/shortcode"
)

func TestCLISendShortcode(t *testing.T) {
	if _, ok := shortcode.Parse("g47xhf"); !ok {
		t.Fatal("shortcode table is not loaded")
	}
	var mu sync.Mutex
	var calls []modelCall
	catalog := `{"conversation":"c1","models":[` +
		`{"id":"grok-4.7","display":"Grok 4.7","efforts":["low","high","xhigh"],"default_effort":"high","effort_param":"reasoning_effort","fast":true},` +
		`{"id":"claude-opus-5-5","display":"Claude Opus 5.5","efforts":["low","medium","high"],"default_effort":"high","fast":false}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/local/rpc" || r.Header.Get("Authorization") != "Bearer "+testToken {
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		var got modelCall
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		mu.Lock()
		calls = append(calls, got)
		mu.Unlock()
		body := `{"sent":true}`
		if got.Action == "cursor.models" {
			body = catalog
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":` + body + `}`))
	}))
	defer srv.Close()
	cfg, state := writeTestConfig(t, strings.TrimPrefix(srv.URL, "http://"))
	writeToken(t, state, testToken)
	runSend := func(args ...string) (int, string, string, []modelCall) {
		t.Helper()
		mu.Lock()
		calls = nil
		mu.Unlock()
		var out, errOut bytes.Buffer
		code := run(append([]string{"send", "--config", cfg}, args...), strings.NewReader(""), &out, &errOut)
		mu.Lock()
		defer mu.Unlock()
		return code, out.String(), errOut.String(), append([]modelCall(nil), calls...)
	}
	models := modelCall{Action: "cursor.models", Args: map[string]any{"id": "c1"}}
	check := func(name string, code int, out, errOut string, got []modelCall, want ...modelCall) {
		t.Helper()
		if code != 0 || !strings.Contains(out, "sent") || !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: exit %d\ncalls %#v\n%s%s", name, code, got, out, errOut)
		}
	}

	code, out, errOut, got := runSend("--conversation", "c1", "g47xhf", "看下日志")
	fast := true
	check("g47xhf", code, out, errOut, got, models, modelCall{Action: "conversation.send", Args: map[string]any{
		"id": "c1", "text": "看下日志", "model": "grok-4.7", "effort": "xhigh", "fast": fast,
	}})

	code, out, errOut, got = runSend("--conversation", "c1", "o55", "hi")
	check("o55", code, out, errOut, got, models, modelCall{Action: "conversation.send", Args: map[string]any{
		"id": "c1", "text": "hi", "model": "claude-opus-5-5", "effort": "high",
	}})

	code, out, errOut, got = runSend("--conversation", "c1", "h264", "编码")
	check("not a code", code, out, errOut, got, modelCall{Action: "conversation.send", Args: map[string]any{
		"id": "c1", "text": "h264 编码",
	}})

	code, out, errOut, got = runSend("--conversation", "c1", "g99", "hi")
	check("unknown version", code, out, errOut, got, models, modelCall{Action: "conversation.send", Args: map[string]any{
		"id": "c1", "text": "g99 hi",
	}})

	code, out, errOut, got = runSend("--conversation", "c1", "approve", "g47xhf", "发给他")
	check("approve first", code, out, errOut, got, models, modelCall{Action: "conversation.send", Args: map[string]any{
		"id": "c1", "text": "approve 发给他", "model": "grok-4.7", "effort": "xhigh", "fast": fast,
	}})

	code, out, errOut, got = runSend("--conversation", "c1", "g47xhf", "approve")
	check("code first", code, out, errOut, got, models, modelCall{Action: "conversation.send", Args: map[string]any{
		"id": "c1", "text": "approve", "model": "grok-4.7", "effort": "xhigh", "fast": fast,
	}})

	code, out, errOut, got = runSend("--conversation", "c1", "--no-shortcode", "g47xhf", "hi")
	check("no-shortcode", code, out, errOut, got, modelCall{Action: "conversation.send", Args: map[string]any{
		"id": "c1", "text": "g47xhf hi",
	}})

	code, _, errOut, got = runSend("--conversation", "c1", "--model", "grok-4.7", "g47xhf", "hi")
	if code != 2 || !strings.Contains(errOut, "--no-shortcode") || len(got) != 0 {
		t.Fatalf("flag and shortcode: exit %d calls %#v %s", code, got, errOut)
	}
}
