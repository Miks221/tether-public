package kiro_test

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/kiro"
	"github.com/Miks221/tether-public/internal/kiro/kirotest"
)

const (
	token = "0f8e7d6c-5b4a-4938-8271-605f4e3d2c1b" // alloc: made up
	sess  = "sess_00000000-0000-4000-8000-00000000000a"
)

type inbox struct {
	mu  sync.Mutex
	got []kiro.Incoming
}

func (b *inbox) add(in kiro.Incoming) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.got = append(b.got, in)
}

func (b *inbox) wait(t *testing.T, method string) kiro.Incoming {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		b.mu.Lock()
		for i, in := range b.got {
			if in.Method == method {
				b.got = append(b.got[:i], b.got[i+1:]...)
				b.mu.Unlock()
				return in
			}
		}
		b.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("no %s", method)
	return kiro.Incoming{}
}

func dial(t *testing.T, s *kirotest.Server, box *inbox) *kiro.Mux {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	m, err := kiro.DialMux(ctx, s.Endpoint(1, t.TempDir()), "test", box.add)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	return m
}

func TestMuxObserverRunsAndStopsATurn(t *testing.T) {
	s := kirotest.Start(t, token)
	s.SetSessions(map[string]any{"sessionId": sess, "title": "one", "updatedAt": "2026-10-23T08:00:00.000Z", "_meta": map[string]any{"kiro": map[string]any{"status": "idle"}}},
		map[string]any{"sessionId": "bogus"})
	box := &inbox{}
	m := dial(t, s, box)
	if c := s.Clients(); c["observer"] != 1 || c["primary"] != 0 {
		t.Fatalf("roles %v", c)
	}
	ctx := context.Background()
	list, err := m.List(ctx, []string{"/w"})
	if err != nil || len(list) != 1 || list[0].ID != sess || list[0].Status != "idle" || list[0].UpdatedAt == 0 {
		t.Fatalf("list %+v %v", list, err)
	}
	if opts, err := m.Load(ctx, sess, []string{"/w", "/x"}); err != nil || len(opts) != 0 {
		t.Fatalf("load: %v %v", opts, err)
	}
	load := s.WaitCall(t, "session/load")
	var lp struct {
		SessionID string   `json:"sessionId"`
		Cwd       string   `json:"cwd"`
		Extra     []string `json:"additionalDirectories"`
		Meta      struct {
			Kiro struct {
				NoReplay bool `json:"noReplay"`
			} `json:"kiro"`
		} `json:"_meta"`
	}
	json.Unmarshal(load.Params, &lp)
	if lp.SessionID != sess || lp.Cwd != "/w" || len(lp.Extra) != 1 || !lp.Meta.Kiro.NoReplay {
		t.Fatalf("load params %s", load.Params)
	}

	s.Prompt = func(id, text string, cancel <-chan struct{}) string {
		select {
		case <-cancel:
			return "cancelled"
		case <-time.After(5 * time.Second):
			return "end_turn"
		}
	}
	done := make(chan string, 1)
	go func() {
		stop, err := m.Prompt(ctx, sess, "hello")
		if err != nil {
			stop = err.Error()
		}
		done <- stop
	}()
	up, _ := kiro.SessionsChanged(box.wait(t, "_kiro/sessions/changed").Params)
	if len(up) != 1 || up[0].ID != sess || !kiro.Busy(up[0].Status) {
		t.Fatalf("changed %+v", up)
	}
	if err := m.Cancel(ctx, sess); err != nil {
		t.Fatal(err)
	}
	select {
	case stop := <-done:
		if stop != "cancelled" {
			t.Fatalf("stop reason %q", stop)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cancel did not end the turn")
	}
	up, _ = kiro.SessionsChanged(box.wait(t, "_kiro/sessions/changed").Params)
	if len(up) != 1 || kiro.Busy(up[0].Status) {
		t.Fatalf("after the turn %+v", up)
	}
	var prompt struct {
		Prompt []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"prompt"`
	}
	json.Unmarshal(s.WaitCall(t, "session/prompt").Params, &prompt)
	if len(prompt.Prompt) != 1 || prompt.Prompt[0].Type != "text" || prompt.Prompt[0].Text != "hello" {
		t.Fatalf("prompt %+v", prompt)
	}
}

func TestMuxAsksAndAnswers(t *testing.T) {
	s := kirotest.Start(t, token)
	box := &inbox{}
	m := dial(t, s, box)
	s.Ask("session/request_permission", "tc1", map[string]any{
		"sessionId": sess,
		"toolCall": map[string]any{"toolCallId": "tc1", "title": "Run command", "kind": "execute",
			"rawInput": map[string]any{"command": "rm -rf build", "newStr": "FILE-CONTENT"}, "content": []any{map[string]any{"text": "TOOL-OUTPUT"}}},
		"options": []any{map[string]any{"optionId": "allow", "name": "Allow", "kind": "allow_once"}, map[string]any{"optionId": "reject", "name": "Reject", "kind": "reject_once"}},
	})
	in := box.wait(t, "session/request_permission")
	ask, ok := kiro.ParseAsk(in)
	if !ok || ask.Session != sess || ask.ToolCallID != "tc1" || ask.Kind != "permission" || ask.Tool != "execute" || ask.Detail != "rm -rf build" || len(ask.Options) != 2 || ask.Options[0].ID != "allow" {
		t.Fatalf("ask %+v %v", ask, ok)
	}
	raw, _ := json.Marshal(ask)
	if strings.Contains(string(raw), "FILE-CONTENT") || strings.Contains(string(raw), "TOOL-OUTPUT") || strings.Contains(string(raw), sess) {
		t.Fatalf("ask carries content: %s", raw)
	}
	ctx := context.Background()
	if err := m.AnswerPermission(ctx, "tc1", "allow"); err != nil {
		t.Fatal(err)
	}
	if err := m.AnswerPermission(ctx, "tc1", "allow"); !errors.Is(err, kiro.ErrResolved) {
		t.Fatalf("second answer: %v", err)
	}

	s.Ask("_kiro/userInput", "tc2", map[string]any{"sessionId": sess, "toolCallId": "tc2", "question": "Which one?", "options": []any{map[string]any{"title": "A"}, map[string]any{"title": "B"}}})
	q, ok := kiro.ParseAsk(box.wait(t, "_kiro/userInput"))
	if !ok || q.Kind != "question" || q.Title != "Which one?" || len(q.Options) != 2 || q.Options[1].Name != "B" {
		t.Fatalf("question %+v %v", q, ok)
	}
	if err := m.AnswerInput(ctx, "tc2", "A", false); err != nil {
		t.Fatal(err)
	}
	var ap struct {
		Action string `json:"action"`
		Answer string `json:"answer"`
	}
	calls := s.Calls()
	json.Unmarshal(calls[len(calls)-1].Params, &ap)
	if ap.Action != "answered" || ap.Answer != "A" {
		t.Fatalf("answer params %+v", ap)
	}
	if _, ok := kiro.ParseAsk(kiro.Incoming{Method: "session/request_permission", Params: in.Params}); ok {
		t.Fatal("a notification was read as an ask")
	}
}

func TestParseAskQuestionIsNotCut(t *testing.T) {
	long := strings.Repeat("问", 2000)
	opts := make([]any, 40)
	for i := range opts {
		opts[i] = map[string]any{"title": "option-" + strings.Repeat("L", 30)}
	}
	params, _ := json.Marshal(map[string]any{
		"sessionId": sess, "toolCallId": "tc-long", "question": long, "options": opts,
	})
	ask, ok := kiro.ParseAsk(kiro.Incoming{Method: "_kiro/userInput", Request: true, Params: params})
	if !ok || ask.Oversize || ask.Title != long || len(ask.Options) != 40 || ask.Options[39].Name != "option-"+strings.Repeat("L", 30) {
		t.Fatalf("long ok %v oversize %v title %d opts %d", ok, ask.Oversize, len(ask.Title), len(ask.Options))
	}
	huge := strings.Repeat("x", 100000)
	params, _ = json.Marshal(map[string]any{
		"sessionId": sess, "toolCallId": "tc-huge", "question": huge,
		"options": []any{map[string]any{"title": "secret-option"}},
	})
	ask, ok = kiro.ParseAsk(kiro.Incoming{Method: "_kiro/userInput", Request: true, Params: params})
	raw, _ := json.Marshal(ask)
	if !ok || !ask.Oversize || ask.Title != "" || len(ask.Options) != 0 || strings.Contains(string(raw), "secret") || strings.Contains(string(raw), "xxx") {
		t.Fatalf("oversize %s", raw)
	}
}

// A permission whose title or command was cut says so; one that fits whole
// does not.
func TestKiroAskShortened(t *testing.T) {
	perm := func(title, command string) kiro.Ask {
		t.Helper()
		params, _ := json.Marshal(map[string]any{
			"sessionId": sess,
			"toolCall":  map[string]any{"toolCallId": "tc-cut", "title": title, "kind": "execute", "rawInput": map[string]any{"command": command}},
			"options":   []any{map[string]any{"optionId": "allow", "name": "Allow", "kind": "allow_once"}},
		})
		ask, ok := kiro.ParseAsk(kiro.Incoming{Method: "session/request_permission", Request: true, Params: params})
		if !ok {
			t.Fatal("not read as an ask")
		}
		return ask
	}
	long := strings.Repeat("a", 800)
	for name, tc := range map[string]struct {
		title, command string
		cut            bool
	}{
		"whole":        {"Run command", "go test ./...", false},
		"long title":   {long, "ls", true},
		"long command": {"Run command", long, true},
		"both":         {long, long, true},
	} {
		if got := perm(tc.title, tc.command).Shortened; got != tc.cut {
			t.Errorf("%s: shortened %v, want %v", name, got, tc.cut)
		}
	}
	params, _ := json.Marshal(map[string]any{"sessionId": sess, "toolCallId": "tc-q", "question": long})
	q, ok := kiro.ParseAsk(kiro.Incoming{Method: "_kiro/userInput", Request: true, Params: params})
	if !ok || q.Shortened {
		t.Fatalf("a question is never cut: %+v", q)
	}
}

func TestMuxSetsAConfigOption(t *testing.T) {
	s := kirotest.Start(t, token)
	m := dial(t, s, &inbox{})
	// the fake window knows no such method: what it was asked is what counts
	err := m.SetConfigOption(context.Background(), sess, "model", "claude-opus-4.1")
	var re *kiro.RPCError
	if !errors.As(err, &re) || re.Code != -32601 {
		t.Fatalf("got %v", err)
	}
	var p map[string]string
	if err := json.Unmarshal(s.WaitCall(t, "session/set_config_option").Params, &p); err != nil {
		t.Fatal(err)
	}
	if len(p) != 3 || p["sessionId"] != sess || p["configId"] != "model" || p["value"] != "claude-opus-4.1" {
		t.Fatalf("params %v", p)
	}
}

func TestMuxKeepsTheTokenOutOfErrors(t *testing.T) {
	s := kirotest.Start(t, token)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	wrong := s.Endpoint(1)
	wrong.Token = "11111111-2222-4333-8444-555555555555" // alloc: made up
	if _, err := kiro.DialMux(ctx, wrong, "test", nil); err == nil || strings.Contains(err.Error(), wrong.Token) {
		t.Fatalf("wrong token: %v", err)
	}
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	gone := kiro.Endpoint{Port: port, Token: token} // alloc: made up
	if _, err := kiro.DialMux(ctx, gone, "test", nil); err == nil || strings.Contains(err.Error(), token) {
		t.Fatalf("closed port: %v", err)
	}
}

func TestMuxCallsEndWhenTheWindowCloses(t *testing.T) {
	s := kirotest.Start(t, token)
	s.Prompt = func(string, string, <-chan struct{}) string { time.Sleep(10 * time.Second); return "end_turn" }
	m := dial(t, s, &inbox{})
	done := make(chan error, 1)
	go func() { _, err := m.Prompt(context.Background(), sess, "x"); done <- err }()
	s.WaitCall(t, "session/prompt")
	s.Close()
	select {
	case err := <-done:
		if !errors.Is(err, kiro.ErrMuxClosed) {
			t.Fatalf("prompt after close: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("prompt kept waiting on a closed window")
	}
	<-m.Done()
}

func TestEndpointValid(t *testing.T) {
	ok := kiro.Endpoint{Port: 61115, Token: token, Folders: []string{absFolder(t)}}
	if !ok.Valid() {
		t.Fatal("a good endpoint was refused")
	}
	for name, e := range map[string]kiro.Endpoint{
		"privileged port": {Port: 80, Token: token},    // alloc: made up
		"port too big":    {Port: 70000, Token: token}, // alloc: made up
		"short token":     {Port: 61115, Token: "abc"},
		"token with ?":    {Port: 61115, Token: token + "?x"},
		"relative folder": {Port: 61115, Token: token, Folders: []string{"proj"}},
		"newline folder":  {Port: 61115, Token: token, Folders: []string{absFolder(t) + "\n"}},
	} {
		if e.Valid() {
			t.Errorf("%s accepted", name)
		}
	}
	var b strings.Builder
	slog.New(slog.NewTextHandler(&b, nil)).Info("endpoint", "ep", ok)
	if strings.Contains(b.String(), token) || !strings.Contains(b.String(), "61115") {
		t.Fatalf("endpoint log: %s", b.String())
	}
}

func absFolder(t *testing.T) string { return t.TempDir() }

// A process holding a window's port cannot send the node anywhere else.
func TestMuxFollowsNoRedirect(t *testing.T) {
	var hits atomic.Int32
	elsewhere := kirotest.Start(t, token)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	other := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }), ReadHeaderTimeout: time.Second}
	go other.Serve(ln)
	t.Cleanup(func() { other.Close() })
	trap, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	target := "http://" + ln.Addr().String() + "/?token=" + token
	redirect := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target, http.StatusFound)
	}), ReadHeaderTimeout: time.Second}
	go redirect.Serve(trap)
	t.Cleanup(func() { redirect.Close() })
	ep := elsewhere.Endpoint(1)
	ep.Port = trap.Addr().(*net.TCPAddr).Port
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if m, err := kiro.DialMux(ctx, ep, "test", nil); err == nil {
		m.Close()
		t.Fatal("a redirecting port was taken for a window")
	}
	if hits.Load() != 0 {
		t.Fatal("the dial followed the redirect")
	}
}
