package mail

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

var update = flag.Bool("update", false, "rewrite the golden files")

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type entryRig struct {
	*rig
	srv  *httptest.Server
	logs *syncBuf
	tok  map[string]string // machine → watch token
}

func newEntryRig(t *testing.T) *entryRig {
	t.Helper()
	r := cloudSeat(t)
	logs := &syncBuf{}
	e := NewEntry(r.s, "test", slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	srv := httptest.NewServer(e)
	t.Cleanup(srv.Close)
	er := &entryRig{rig: r, srv: srv, logs: logs, tok: map[string]string{}}
	// replace the machines' tokens with ones the test knows
	for _, m := range []string{"mac", "omen"} {
		ms, _ := r.s.WatchList()
		var seats []string
		for _, x := range ms {
			if x.Machine == m {
				seats = x.Seats
			}
		}
		if err := r.s.WatchRemove(m); err != nil {
			t.Fatal(err)
		}
		tok, _ := NewKey(WatchPrefix)
		if err := r.s.WatchAdd(m, KeyHash(tok), seats); err != nil {
			t.Fatal(err)
		}
		er.tok[m] = tok
	}
	return er
}

type keyTransport struct {
	key    string
	header string
}

func (k keyTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	if k.header == "x-api-key" {
		r.Header.Set("X-Api-Key", k.key)
	} else {
		r.Header.Set("Authorization", "Bearer "+k.key)
	}
	return http.DefaultTransport.RoundTrip(r)
}

func (er *entryRig) session(t *testing.T, key string) *mcp.ClientSession {
	t.Helper()
	c := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	tr := &mcp.StreamableClientTransport{Endpoint: er.srv.URL + "/mcp", HTTPClient: &http.Client{Transport: keyTransport{key: key}}, DisableStandaloneSSE: true}
	s, err := c.Connect(context.Background(), tr, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func callTool(t *testing.T, s *mcp.ClientSession, name string, args any) (string, bool) {
	t.Helper()
	res, err := s.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	var text strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			text.WriteString(tc.Text)
		}
	}
	return text.String(), res.IsError
}

func TestMailToolsGolden(t *testing.T) {
	er := newEntryRig(t)
	s := er.session(t, er.keys["grok"])
	res, err := s.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Tools) != len(Tools) {
		t.Fatalf("%d tools", len(res.Tools))
	}
	for i, tool := range res.Tools {
		d := Tools[i]
		got, _ := json.Marshal(tool.InputSchema)
		if tool.Name != d.Name || tool.Description != d.Description || !jsonEqual(t, got, d.InputSchema) {
			t.Fatalf("tool %d: %s %q %s", i, tool.Name, tool.Description, got)
		}
	}
	golden := filepath.Join("testdata", "tools.golden.json")
	raw, _ := json.MarshalIndent(Tools, "", "  ")
	raw = append(raw, '\n')
	if *update {
		os.MkdirAll("testdata", 0o755)
		if err := os.WriteFile(golden, raw, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil || !bytes.Equal(want, raw) {
		t.Fatalf("tools differ from %s (run go test -update after checking the change): %v", golden, err)
	}
	for _, n := range ToolNames() {
		for _, banned := range []string{"add", "grant", "release", "remove", "revoke", "rekey", "admin"} {
			if strings.Contains(n, banned) {
				t.Fatalf("an admin tool %s", n)
			}
		}
	}
}

func jsonEqual(t *testing.T, a, b []byte) bool {
	t.Helper()
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return false
	}
	xa, _ := json.Marshal(x)
	ya, _ := json.Marshal(y)
	return bytes.Equal(xa, ya)
}

func TestSendRejectsFromField(t *testing.T) {
	er := newEntryRig(t)
	er.grant("grok", "kiro-mac")
	s := er.session(t, er.keys["grok"])
	text, isErr := callTool(t, s, "send", map[string]any{"to": "kiro-mac", "from": "kiro-mac", "body": "hi"})
	if !isErr || !strings.HasPrefix(text, CodeBadRequest+":") || strings.Contains(text, "kiro-mac") {
		t.Fatalf("send with from: %v %q", isErr, text)
	}
	if er.count() != 0 {
		t.Fatal("stored")
	}
	text, isErr = callTool(t, s, "send", map[string]any{"to": "kiro-mac", "subject": "s", "body": "hi"})
	if isErr {
		t.Fatalf("send: %s", text)
	}
	var res SendResult
	if json.Unmarshal([]byte(text), &res) != nil || !ValidMessageID(res.ID) || res.Hop != 1 {
		t.Fatalf("send result: %s", text)
	}
	if rec := er.record(res.ID); rec.From != "grok" {
		t.Fatalf("from: %s", rec.From)
	}
}

func TestToolArgsValidated(t *testing.T) {
	er := newEntryRig(t)
	s := er.session(t, er.keys["grok"])
	for name, args := range map[string]any{
		"inbox":  map[string]any{"limit": 99},
		"thread": map[string]any{"id": 12345},
		"ack":    map[string]any{"ids": []string{}},
		"whoami": map[string]any{"verbose": "SECRET-VALUE"},
	} {
		text, isErr := callTool(t, s, name, args)
		if !isErr || !strings.HasPrefix(text, CodeBadRequest+":") || strings.Contains(text, "SECRET-VALUE") || strings.Contains(text, "99") {
			t.Fatalf("%s: %v %q", name, isErr, text)
		}
	}
	text, isErr := callTool(t, s, "whoami", nil)
	if isErr || !strings.Contains(text, `"name":"grok"`) {
		t.Fatalf("whoami: %s", text)
	}
}

func TestRekeyEndsWaitAndOldKey(t *testing.T) {
	er := newEntryRig(t)
	old := er.keys["grok"]
	s := er.session(t, old)
	done := make(chan string, 1)
	go func() {
		text, _ := callTool(t, s, "inbox", map[string]any{"wait": 30})
		done <- text
	}()
	time.Sleep(200 * time.Millisecond)
	fresh, _ := NewKey(KeyPrefix)
	if err := er.s.Rekey("grok", KeyHash(fresh)); err != nil {
		t.Fatal(err)
	}
	select {
	case text := <-done:
		if !strings.HasPrefix(text, CodeNotAllowed) {
			t.Fatalf("the wait ended with %q", text)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the wait on the old key did not end")
	}
	if code := postRaw(t, er, "/mcp", old, whoamiCall, nil); code != http.StatusUnauthorized {
		t.Fatalf("the old key: %d", code)
	}
	ns := er.session(t, fresh)
	if text, isErr := callTool(t, ns, "whoami", nil); isErr || !strings.Contains(text, "grok") {
		t.Fatalf("the new key: %s", text)
	}
	// a call that got past the entry with the old key just before the
	// rekey hands nothing over and stores nothing
	if _, err := er.s.Inbox(context.Background(), "grok", KeyHash(old), 20, 0); !errors.Is(err, ErrRevoked) {
		t.Fatalf("inbox with the replaced key: %v", err)
	}
	if _, err := er.s.SendAs("grok", KeyHash(old), SendInput{To: "kiro-mac", Body: "x"}); !errors.Is(err, ErrRevoked) {
		t.Fatalf("send with the replaced key: %v", err)
	}
	if _, _, err := er.s.AckAs("grok", KeyHash(old), []string{"m_00000000000000000000000001"}); !errors.Is(err, ErrRevoked) {
		t.Fatalf("ack with the replaced key: %v", err)
	}
	if _, err := er.s.Inbox(context.Background(), "grok", KeyHash(fresh), 20, 0); err != nil {
		t.Fatalf("inbox with the new key: %v", err)
	}
}

// TestSDKLogsQuiet: the SDK's per-request session lines stay out of the
// mailbox's log; successful calls write nothing.
func TestSDKLogsQuiet(t *testing.T) {
	er := newEntryRig(t)
	s := er.session(t, er.keys["grok"])
	before := er.logs.String()
	for i := 0; i < 3; i++ {
		if text, isErr := callTool(t, s, "whoami", nil); isErr {
			t.Fatalf("whoami: %s", text)
		}
	}
	if after := er.logs.String(); after != before {
		t.Fatalf("log lines for successful calls:\n%s", strings.TrimPrefix(after, before))
	}
}

const whoamiCall = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"whoami","arguments":{}}}`

// postRaw posts body to path with key as the bearer (and extra headers).
func postRaw(t *testing.T, er *entryRig, path, key, body string, hdr map[string]string) int {
	t.Helper()
	code, _ := postRawBody(t, er, path, key, body, hdr)
	return code
}

func postRawBody(t *testing.T, er *entryRig, path, key, body string, hdr map[string]string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, er.srv.URL+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

func TestEntryAuthRefusals(t *testing.T) {
	er := newEntryRig(t)
	good := er.keys["grok"]
	removed := er.keys["muse"]
	er.s.Remove("muse")
	wrong, _ := NewKey(KeyPrefix)
	cases := map[string]struct {
		path, key string
		hdr       map[string]string
	}{
		"no key":          {"/mcp", "", nil},
		"wrong key":       {"/mcp", wrong, nil},
		"removed key":     {"/mcp", removed, nil},
		"query string":    {"/mcp?key=x", good, nil},
		"two keys":        {"/mcp", good, map[string]string{"X-Api-Key": wrong}},
		"watch token":     {"/mcp", er.tok["mac"], nil},
		"key on watch":    {"/mail/v1/mark", good, nil},
		"key, wrong verb": {"/mail/v1/watch", good, nil}, // POST to watch: the key is refused before the method
		"not a key":       {"/mcp", "hello", nil},
		"x-api-key wrong": {"/mcp", "", map[string]string{"X-Api-Key": wrong}},
	}
	var body string
	for name, c := range cases {
		code, b := postRawBody(t, er, c.path, c.key, whoamiCall, c.hdr)
		if code != http.StatusUnauthorized {
			t.Fatalf("%s: %d %s", name, code, b)
		}
		if body == "" {
			body = b
		}
		if b != body {
			t.Fatalf("%s: a different body %q", name, b)
		}
	}
	// the right key in X-Api-Key alone works
	if code, b := postRawBody(t, er, "/mcp", "", whoamiCall, map[string]string{"X-Api-Key": good, "Accept": "application/json"}); code != http.StatusOK || !strings.Contains(b, "grok") {
		t.Fatalf("x-api-key: %d %s", code, b)
	}
	// the scheme in any case
	if code, b := postRawBody(t, er, "/mcp", "", whoamiCall, map[string]string{"Authorization": "bearer " + good, "Accept": "application/json"}); code != http.StatusOK || !strings.Contains(b, "grok") {
		t.Fatalf("a lower-case scheme: %d %s", code, b)
	}
	// a watch token with the wrong method gets 405 (after the token is checked)
	if code := postRaw(t, er, "/mail/v1/watch", er.tok["mac"], "{}", nil); code != http.StatusMethodNotAllowed {
		t.Fatalf("POST to watch with a token: %d", code)
	}
	for _, k := range []string{good, removed, wrong, er.tok["mac"]} {
		if strings.Contains(er.logs.String(), k) {
			t.Fatal("a key reached the log")
		}
	}
}

func TestMailProtocolVersions(t *testing.T) {
	er := newEntryRig(t)
	key := er.keys["grok"]
	for _, v := range []string{"2026-07-28", "2025-11-25", "2025-06-18", "2025-03-26", ""} {
		hdr := map[string]string{"Accept": "application/json, text/event-stream"}
		if v != "" {
			hdr["MCP-Protocol-Version"] = v
		}
		body := whoamiCall
		if v == "2026-07-28" {
			hdr["Mcp-Method"], hdr["Mcp-Name"] = "tools/call", "whoami"
			body = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"whoami","arguments":{},"_meta":{` +
				`"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}`
		}
		code, b := postRawBody(t, er, "/mcp", key, body, hdr)
		if code != http.StatusOK || !strings.Contains(b, `\"name\":\"grok\"`) {
			t.Fatalf("version %q: %d %s", v, code, b)
		}
	}
}

func TestToolWaitEndsOnDisconnect(t *testing.T) {
	er := newEntryRig(t)
	er.grant("muse", "grok")
	key := er.keys["grok"]
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, er.srv.URL+"/mcp",
		strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"inbox","arguments":{"wait":50}}}`))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	done := make(chan struct{})
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			resp.Body.Close()
		}
		close(done)
	}()
	waitUntil(t, "the wait started", func() bool { return er.s.waiting("grok", "inbox") })
	cancel()
	<-done
	waitUntil(t, "the wait ended on the server", func() bool {
		er.s.nmu.Lock()
		defer er.s.nmu.Unlock()
		e := er.s.waits[waitKey{"grok", "inbox"}]
		return e == nil || e.active == 0
	})
	m := er.send("muse", SendInput{To: "grok"})
	if got := er.inbox("grok").Messages; len(got) != 1 || got[0].ID != m.ID {
		t.Fatalf("mail after a client left: %+v", got)
	}
}

func waitUntil(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out: %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
