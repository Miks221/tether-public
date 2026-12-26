package mail

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type proxyRig struct {
	er    *entryRig
	srv   *httptest.Server
	in    *io.PipeWriter
	lines chan map[string]any
	calls atomic.Int32 // tools/call requests that reached the mailbox
	down  atomic.Bool
	done  chan error
}

func startProxy(t *testing.T, seat string) *proxyRig {
	t.Helper()
	er := newEntryRig(t)
	pr := &proxyRig{er: er, lines: make(chan map[string]any, 64), done: make(chan error, 1)}
	entry := er.srv.Config.Handler
	pr.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if pr.down.Load() {
			panic(http.ErrAbortHandler)
		}
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), `"tools/call"`) {
			pr.calls.Add(1)
		}
		r.Body = io.NopCloser(strings.NewReader(string(body)))
		entry.ServeHTTP(w, r)
	}))
	t.Cleanup(pr.srv.Close)
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	pr.in = inW
	p := &Proxy{URL: pr.srv.URL, Key: er.keys[seat], Version: "test"}
	go func() {
		pr.done <- p.Run(context.Background(), inR, outW)
		outW.Close()
	}()
	go func() {
		sc := bufio.NewScanner(outR)
		sc.Buffer(make([]byte, 1<<20), 4<<20)
		for sc.Scan() {
			var m map[string]any
			json.Unmarshal(sc.Bytes(), &m)
			pr.lines <- m
		}
		close(pr.lines)
	}()
	t.Cleanup(func() { inW.Close(); <-pr.done })
	return pr
}

func (pr *proxyRig) send(t *testing.T, msg string) {
	t.Helper()
	if _, err := io.WriteString(pr.in, msg+"\n"); err != nil {
		t.Fatal(err)
	}
}

func (pr *proxyRig) next(t *testing.T) map[string]any {
	t.Helper()
	select {
	case m := <-pr.lines:
		return m
	case <-time.After(10 * time.Second):
		t.Fatal("no answer from the proxy")
	}
	return nil
}

func (pr *proxyRig) quiet(t *testing.T, d time.Duration) {
	t.Helper()
	select {
	case m := <-pr.lines:
		t.Fatalf("unexpected output: %v", m)
	case <-time.After(d):
	}
}

func resultText(m map[string]any) (string, bool) {
	res, _ := m["result"].(map[string]any)
	isErr, _ := res["isError"].(bool)
	var b strings.Builder
	content, _ := res["content"].([]any)
	for _, c := range content {
		if cm, ok := c.(map[string]any); ok {
			s, _ := cm["text"].(string)
			b.WriteString(s)
		}
	}
	return b.String(), isErr
}

func TestMailProxyInitializeAndTools(t *testing.T) {
	pr := startProxy(t, "kiro-mac")
	for _, c := range [][2]string{{"2025-06-18", "2025-06-18"}, {legacyVersion, "2026-07-28"}, {legacyVersion, "1999-01-01"}} {
		want, asked := c[0], c[1]
		pr.send(t, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"`+asked+`","capabilities":{},"clientInfo":{"name":"kiro","version":"1"}}}`)
		m := pr.next(t)
		res, _ := m["result"].(map[string]any)
		info, _ := res["serverInfo"].(map[string]any)
		if res["protocolVersion"] != want || info["name"] != ServerName {
			t.Fatalf("initialize %s: %v", asked, m)
		}
	}
	pr.send(t, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	pr.quiet(t, 100*time.Millisecond)
	pr.send(t, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	local := pr.next(t)
	// the same as the mailbox's own list
	s := pr.er.session(t, pr.er.keys["kiro-mac"])
	remote, err := s.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	lraw, _ := json.Marshal(local["result"].(map[string]any)["tools"])
	rraw, _ := json.Marshal(remote.Tools)
	if !jsonEqual(t, lraw, rraw) {
		t.Fatalf("the proxy's tools differ from the mailbox's:\n%s\n%s", lraw, rraw)
	}
	if pr.calls.Load() != 0 {
		t.Fatal("initialize or tools/list reached the mailbox")
	}
	pr.send(t, `[{"jsonrpc":"2.0","id":3,"method":"ping"}]`)
	if m := pr.next(t); m["error"] == nil {
		t.Fatalf("a batch: %v", m)
	}
	pr.send(t, `{"jsonrpc":"2.0","id":4,"method":"sampling/createMessage"}`)
	if m := pr.next(t); m["error"].(map[string]any)["code"] != float64(-32601) {
		t.Fatalf("an unknown method: %v", m)
	}
	pr.send(t, `{"jsonrpc":"2.0","id":5,"method":"resources/list"}`)
	if m := pr.next(t); m["result"] == nil {
		t.Fatalf("resources/list: %v", m)
	}
}

func TestMailProxyForwardsCalls(t *testing.T) {
	pr := startProxy(t, "kiro-mac")
	pr.send(t, `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"whoami","arguments":{}}}`)
	m := pr.next(t)
	text, isErr := resultText(m)
	if isErr || !strings.Contains(text, `"name":"kiro-mac"`) || m["id"] != float64(7) {
		t.Fatalf("whoami through the proxy: %v", m)
	}
	// the per-request protocol carries its version in _meta
	pr.send(t, `{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"whoami","arguments":{},"_meta":{`+
		`"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}`)
	if text, isErr := resultText(pr.next(t)); isErr || !strings.Contains(text, "kiro-mac") {
		t.Fatalf("2026-07-28 through the proxy: %s", text)
	}
	pr.send(t, `{"jsonrpc":"2.0","id":9,"method":"ping"}`)
	if m := pr.next(t); m["result"] == nil {
		t.Fatalf("ping: %v", m)
	}
}

func TestMailProxyLocalSecretCheck(t *testing.T) {
	pr := startProxy(t, "kiro-mac")
	pr.er.grant("kiro-mac", "grok")
	before := pr.calls.Load()
	tok := secretSamples()["aws_access_key"]
	pr.send(t, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"send","arguments":{"to":"grok","body":"the key is `+tok+`"}}}`)
	text, isErr := resultText(pr.next(t))
	if !isErr || !strings.HasPrefix(text, CodeRefusedSecret+":") || strings.Contains(text, tok) {
		t.Fatalf("a send with a key: %v %q", isErr, text)
	}
	if pr.calls.Load() != before {
		t.Fatal("the send reached the mailbox")
	}
	if pr.er.count() != 0 {
		t.Fatal("stored")
	}
}

func TestMailProxyMailboxDown(t *testing.T) {
	pr := startProxy(t, "kiro-mac")
	pr.down.Store(true)
	pr.send(t, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"inbox","arguments":{}}}`)
	m := pr.next(t)
	if m["error"] == nil {
		t.Fatalf("with the mailbox down: %v", m)
	}
	pr.down.Store(false)
	pr.send(t, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"inbox","arguments":{}}}`)
	if text, isErr := resultText(pr.next(t)); isErr || !strings.Contains(text, `"messages"`) {
		t.Fatalf("after the mailbox came back: %q", text)
	}
}

func TestMailProxyCancel(t *testing.T) {
	pr := startProxy(t, "grok")
	pr.send(t, `{"jsonrpc":"2.0","id":"w1","method":"tools/call","params":{"name":"inbox","arguments":{"wait":30}}}`)
	waitUntil(t, "the wait reached the mailbox", func() bool { return pr.er.s.waiting("grok", "inbox") })
	pr.send(t, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"w1"}}`)
	waitUntil(t, "the wait ended", func() bool {
		pr.er.s.nmu.Lock()
		defer pr.er.s.nmu.Unlock()
		e := pr.er.s.waits[waitKey{"grok", "inbox"}]
		return e == nil || e.active == 0
	})
	pr.quiet(t, 200*time.Millisecond)
}

// TestMailProxyAnswersOnOneLine: an answer with newlines in it still goes
// back to the host as one line.
func TestMailProxyAnswersOnOneLine(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, "{\n  \"jsonrpc\": \"2.0\",\n  \"id\": 1,\n  \"result\": {}\n}\n")
	}))
	defer srv.Close()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	p := &Proxy{URL: srv.URL, Key: "k", Version: "test"}
	done := make(chan error, 1)
	go func() {
		done <- p.Run(context.Background(), inR, outW)
		outW.Close()
	}()
	io.WriteString(inW, `{"jsonrpc":"2.0","id":1,"method":"ping"}`+"\n")
	line, err := bufio.NewReader(outR).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if json.Unmarshal([]byte(line), &m) != nil || m["result"] == nil || m["id"] != float64(1) {
		t.Fatalf("not one line of JSON: %q", line)
	}
	inW.Close()
	<-done
}

// TestMailProxyStdinCloseCancels: when the host closes stdin, a call still
// waiting at the mailbox is cancelled.
func TestMailProxyStdinCloseCancels(t *testing.T) {
	pr := startProxy(t, "grok")
	pr.send(t, `{"jsonrpc":"2.0","id":"w1","method":"tools/call","params":{"name":"inbox","arguments":{"wait":30}}}`)
	waitUntil(t, "the wait reached the mailbox", func() bool { return pr.er.s.waiting("grok", "inbox") })
	pr.in.Close()
	waitUntil(t, "the wait ended with stdin", func() bool {
		pr.er.s.nmu.Lock()
		defer pr.er.s.nmu.Unlock()
		e := pr.er.s.waits[waitKey{"grok", "inbox"}]
		return e == nil || e.active == 0
	})
}

// TestMailProxyStopsOnCancel: Run ends with its context (a signal) even
// while the host keeps stdin open.
func TestMailProxyStopsOnCancel(t *testing.T) {
	inR, inW := io.Pipe()
	defer inW.Close()
	ctx, cancel := context.WithCancel(context.Background())
	p := &Proxy{URL: "https://mail.example.invalid", Key: "k", Version: "test"}
	done := make(chan error, 1)
	go func() { done <- p.Run(ctx, inR, io.Discard) }()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not end with its context while stdin stayed open")
	}
}

// proxyOnce runs a proxy against a mailbox answering with handler and
// returns a function that sends one line and reads the proxy's answer.
func proxyOnce(t *testing.T, handler http.HandlerFunc) func(line string) map[string]any {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	p := &Proxy{URL: srv.URL, Key: "k", Version: "test"}
	done := make(chan error, 1)
	go func() {
		done <- p.Run(context.Background(), inR, outW)
		outW.Close()
	}()
	t.Cleanup(func() { inW.Close(); <-done })
	rd := bufio.NewReader(outR)
	return func(line string) map[string]any {
		t.Helper()
		io.WriteString(inW, line+"\n")
		out, err := rd.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(out), &m); err != nil {
			t.Fatalf("not JSON: %q", out)
		}
		return m
	}
}

// proxyError: m is the proxy's own -32000 error, not something passed on.
func proxyError(m map[string]any) bool {
	e, _ := m["error"].(map[string]any)
	return m["method"] == nil && m["result"] == nil && e != nil && e["code"] == float64(-32000)
}

// TestMailProxyChecksAnswers: only the response to the call goes back to
// the host; a request, a notification or another call's response from the
// mailbox does not.
func TestMailProxyChecksAnswers(t *testing.T) {
	answer := make(chan string, 1)
	call := proxyOnce(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, <-answer)
	})
	for _, c := range []struct {
		answer string
		ok     bool
	}{
		{`{"jsonrpc":"2.0","id":1,"result":{}}`, true},
		{`{"jsonrpc":"2.0","id":2,"result":{"x":1}}`, true}, // written back with the host's id
		{`{"jsonrpc":"2.0","id":1,"error":{"code":-32602,"message":"bad"}}`, true},
		{`{"jsonrpc":"2.0","id":null,"result":{}}`, false},
		{`{"jsonrpc":"2.0","result":{}}`, false},
		{`{"jsonrpc":"2.0","id":1,"method":"sampling/createMessage","params":{}}`, false},
		{`{"jsonrpc":"2.0","method":"notifications/tools/list_changed"}`, false},
		{`{"jsonrpc":"2.0","id":1,"result":{},"error":{"code":1,"message":"x"}}`, false},
		{`{"jsonrpc":"2.0","id":1,"result":{},"method":"elicitation/create","Method":null}`, false},
		{`{"jsonrpc":"2.0","id":1,"result":{},"Result":{}}`, false},
		{`{"jsonrpc":"2.0","id":1,"result":{},"result":{"y":2}}`, false},
		{`{"jsonrpc":"1.0","id":1,"result":{}}`, false},
		{`{"jsonrpc":"2.0","id":1,"error":null}`, false},
		{`{"jsonrpc":"2.0","id":1,"error":"failed"}`, false},
		{`{"jsonrpc":"2.0","id":1,"result":null}`, false},
		{`{"jsonrpc":"2.0","id":1,"result":[1]}`, false},
		{`[{"jsonrpc":"2.0","id":1,"result":{}}]`, false},
	} {
		answer <- c.answer
		m := call(`{"jsonrpc":"2.0","id":1,"method":"ping"}`)
		if c.ok == proxyError(m) || m["id"] != float64(1) || len(m) != 3 {
			t.Fatalf("%s → %v", c.answer, m)
		}
	}
	// a string id comes back as the host sent it
	answer <- `{"jsonrpc":"2.0","id":"x<1>","result":{}}`
	if m := call(`{"jsonrpc":"2.0","id":"a\u003cb","method":"ping"}`); m["id"] != "a<b" || proxyError(m) {
		t.Fatalf("string id: %v", m)
	}
}

// TestMailProxyNoRedirect: a redirect from the mailbox is not followed.
func TestMailProxyNoRedirect(t *testing.T) {
	var followed atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { followed.Store(true) }))
	defer target.Close()
	call := proxyOnce(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/mcp", http.StatusTemporaryRedirect)
	})
	m := call(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"whoami","arguments":{}}}`)
	if !proxyError(m) || followed.Load() {
		t.Fatalf("redirect: %v, followed %v", m, followed.Load())
	}
}

func TestCheckProxyURL(t *testing.T) {
	for _, ok := range []string{"https://mail.example.com", "http://127.0.0.1:8080", "http://localhost:1"} {
		if CheckProxyURL(ok) != nil {
			t.Fatalf("%s refused", ok)
		}
	}
	for _, bad := range []string{"http://mail.example.com", "ftp://x", "https://user@x", "mail.example.com"} {
		if CheckProxyURL(bad) == nil {
			t.Fatalf("%s accepted", bad)
		}
	}
}
