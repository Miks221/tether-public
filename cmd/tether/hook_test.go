package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/cursor/hooks"
	"github.com/Miks221/tether-public/internal/node"
)

const testToken = "feedfacefeedfacefeedfacefeedfacefeedfacefeedfacefeedfacefeedface"

// writeTestConfig writes a node.toml for a node at local and returns its path
// and the state dir (where local.token lives).
func writeTestConfig(t *testing.T, local string) (string, string) {
	t.Helper()
	root := t.TempDir()
	state := filepath.Join(root, "state")
	// state_db and executable point nowhere so no test touches the real Cursor
	body := fmt.Sprintf("[listen]\nlocal = %q\n\n[paths]\nconfig = %q\nstate = %q\n\n[cursor]\nwatch = false\ndebug_port = 0\nstate_db = %q\nexecutable = %q\n\n[kiro]\nhome = %q\nexecutable = %q\n",
		local, filepath.Join(root, "config"), state, filepath.Join(root, "no-cursor", "state.vscdb"), filepath.Join(root, "no-cursor", "Cursor.exe"),
		filepath.Join(root, "no-kiro"), filepath.Join(root, "no-kiro", "kiro"))
	path := filepath.Join(root, "node.toml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path, state
}

func writeToken(t *testing.T, state, tok string) {
	t.Helper()
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "local.token"), []byte(tok+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	return addr
}

// echoNode answers /local/hook with the event name and the payload's text.
func echoNode(t *testing.T, calls *atomic.Int32) (*httptest.Server, string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/local/hook" || r.Header.Get("Authorization") != "Bearer "+testToken {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var body struct {
			Event   string `json:"event"`
			Payload struct {
				Text string `json:"text"`
			} `json:"payload"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "bad", http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"event": body.Event, "text": body.Payload.Text})
	}))
	t.Cleanup(srv.Close)
	cfg, state := writeTestConfig(t, strings.TrimPrefix(srv.URL, "http://"))
	writeToken(t, state, testToken)
	return srv, cfg
}

func TestHookWhenNodeIsDown(t *testing.T) {
	cfg, state := writeTestConfig(t, freeAddr(t))
	writeToken(t, state, testToken)
	start := time.Now()
	out := runHook([]string{"stop", "--config", cfg}, strings.NewReader(`{"conversation_id":"c1"}`), hookBudget)
	if string(out) != "{}\n" {
		t.Fatalf("want {}, got %q", out)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("took %v", d)
	}
}

func TestHookTimesOut(t *testing.T) {
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer slow.Close()
	defer close(release)
	cfg, state := writeTestConfig(t, strings.TrimPrefix(slow.URL, "http://"))
	writeToken(t, state, testToken)
	start := time.Now()
	out := runHook([]string{"stop", "--config", cfg}, strings.NewReader(`{"conversation_id":"c1"}`), 300*time.Millisecond)
	if string(out) != "{}\n" {
		t.Fatalf("want {}, got %q", out)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("budget not enforced: %v", d)
	}
	if hookBudget > 3*time.Second {
		t.Fatalf("hook budget %v exceeds the 3s contract", hookBudget)
	}
}

func TestHookStdinThatNeverEnds(t *testing.T) {
	var calls atomic.Int32
	_, cfg := echoNode(t, &calls)
	r, w := io.Pipe()
	defer w.Close()
	start := time.Now()
	out := runHook([]string{"stop", "--config", cfg}, r, 300*time.Millisecond)
	if string(out) != "{}\n" || time.Since(start) > 2*time.Second {
		t.Fatalf("got %q after %v", out, time.Since(start))
	}
}

func TestHookMalformedInputIsNotForwarded(t *testing.T) {
	var calls atomic.Int32
	_, cfg := echoNode(t, &calls)
	for _, in := range []string{"", "{", "not json", `["a"]`, "\x00\x01\x02"} {
		if out := runHook([]string{"stop", "--config", cfg}, strings.NewReader(in), hookBudget); string(out) != "{}\n" {
			t.Fatalf("input %q: %q", in, out)
		}
	}
	if calls.Load() != 0 {
		t.Fatalf("malformed input reached the node %d times", calls.Load())
	}
}

func utf16le(s string, bom bool) []byte {
	var b bytes.Buffer
	if bom {
		b.Write([]byte{0xFF, 0xFE})
	}
	for _, u := range utf16.Encode([]rune(s)) {
		_ = binary.Write(&b, binary.LittleEndian, u)
	}
	return b.Bytes()
}

func TestHookDecodesBOMAndUTF16(t *testing.T) {
	var calls atomic.Int32
	_, cfg := echoNode(t, &calls)
	doc := `{"conversation_id":"c1","hook_event_name":"afterAgentResponse","text":"继续 ✓"}`
	for name, in := range map[string][]byte{
		"utf8":           []byte(doc),
		"utf8 bom":       append([]byte{0xEF, 0xBB, 0xBF}, doc...),
		"utf16le bom":    utf16le(doc+"\r\n", true),
		"utf16le no bom": utf16le(doc, false),
	} {
		out := runHook([]string{"afterAgentResponse", "--config", cfg}, bytes.NewReader(in), hookBudget)
		var got map[string]string
		if err := json.Unmarshal(out, &got); err != nil || got["text"] != "继续 ✓" || got["event"] != "afterAgentResponse" {
			t.Fatalf("%s: %q", name, out)
		}
	}
}

func TestHookEventNameFromPayload(t *testing.T) {
	var calls atomic.Int32
	_, cfg := echoNode(t, &calls)
	out := runHook([]string{"--config", cfg}, strings.NewReader(`{"conversation_id":"c1","hook_event_name":"stop"}`), hookBudget)
	if !strings.Contains(string(out), `"event":"stop"`) {
		t.Fatalf("payload event name not used: %q", out)
	}
}

func TestHookBadRepliesBecomeEmpty(t *testing.T) {
	for name, reply := range map[string]func(http.ResponseWriter){
		"500":      func(w http.ResponseWriter) { http.Error(w, "boom", 500) },
		"not json": func(w http.ResponseWriter) { _, _ = w.Write([]byte("hello")) },
		"array":    func(w http.ResponseWriter) { _, _ = w.Write([]byte("[1]")) },
	} {
		rep := reply
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { rep(w) }))
		cfg, state := writeTestConfig(t, strings.TrimPrefix(srv.URL, "http://"))
		writeToken(t, state, testToken)
		out := runHook([]string{"stop", "--config", cfg}, strings.NewReader(`{"conversation_id":"c1"}`), hookBudget)
		srv.Close()
		if string(out) != "{}\n" {
			t.Fatalf("%s: %q", name, out)
		}
	}
}

func TestHookWithoutTokenFile(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1) }))
	defer srv.Close()
	cfg, _ := writeTestConfig(t, strings.TrimPrefix(srv.URL, "http://"))
	if out := runHook([]string{"stop", "--config", cfg}, strings.NewReader(`{"conversation_id":"c1"}`), hookBudget); string(out) != "{}\n" {
		t.Fatalf("%q", out)
	}
	if calls.Load() != 0 {
		t.Fatal("no token means no request")
	}
}

func TestHookCommandAlwaysExitsZero(t *testing.T) {
	cfg, _ := writeTestConfig(t, freeAddr(t))
	var stdout, stderr bytes.Buffer
	for _, args := range [][]string{{"hook"}, {"hook", "stop", "--config", cfg}, {"hook", "--config"}, {"hook", "stop", "extra", "args"}} {
		stdout.Reset()
		if code := run(args, strings.NewReader("garbage"), &stdout, &stderr); code != 0 || stdout.String() != "{}\n" {
			t.Fatalf("%v: exit %d out %q", args, code, stdout.String())
		}
	}
}

func TestHookEndToEndThroughARealNode(t *testing.T) {
	cfgPath, _ := writeTestConfig(t, "127.0.0.1:0")
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	n, err := node.New(cfg, node.Options{Version: "test", Logger: slog.New(slog.NewJSONHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	if err := n.Start(); err != nil {
		t.Fatal(err)
	}
	defer n.Close()
	// Point a client config at the port the node actually bound.
	clientCfg := filepath.Join(t.TempDir(), "client.toml")
	body := fmt.Sprintf("[listen]\nlocal = %q\n\n[paths]\nconfig = %q\nstate = %q\n", n.LocalAddr().String(), cfg.Paths.Config, cfg.Paths.State)
	if err := os.WriteFile(clientCfg, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if cfg.Cursor.StateDB == "" {
		t.Fatal("test config must pin state_db")
	}
	sub := n.Hub.Subscribe(8)
	defer sub.Close()
	sub.Watch("c42", true)
	out := runHook([]string{"stop", "--config", clientCfg}, strings.NewReader(`{"conversation_id":"c42","status":"completed","loop_count":0}`), hookBudget)
	if string(out) != "{}\n" {
		t.Fatalf("reply %q", out)
	}
	select {
	case ev := <-sub.Events():
		if ev.Conversation != "c42" || !strings.Contains(string(ev.Data), `"type":"stop"`) {
			t.Fatalf("unexpected event %+v %s", ev, ev.Data)
		}
	case <-time.After(time.Second):
		t.Fatal("node did not publish the stop event")
	}
}

func TestHookInstallPrint(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := run([]string{"hook", "install", "--print"}, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	var doc struct {
		Version int                         `json:"version"`
		Hooks   map[string][]map[string]any `json:"hooks"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &doc); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, stdout.String())
	}
	exe, _ := os.Executable()
	cmd, _ := doc.Hooks["stop"][0]["command"].(string)
	if doc.Version != 1 || len(doc.Hooks) != len(hooks.Registered) || doc.Hooks["preToolUse"] == nil || !strings.Contains(cmd, filepath.Base(exe)) || !strings.HasSuffix(cmd, " hook stop") {
		t.Fatalf("snippet: %s", stdout.String())
	}
	stdout.Reset()
	if code := run([]string{"hook", "install"}, strings.NewReader(""), &stdout, &stderr); code == 0 {
		t.Fatal("install without --print must refuse: tether never writes hook files")
	}
}

// prePayload is a preToolUse as Cursor sends it.
const prePayload = `{"conversation_id":"c42","generation_id":"g1","hook_event_name":"preToolUse","tool_name":"Shell","tool_use_id":"t1",` +
	`"tool_input":{"command":"go build ./...","description":"Build abc1234 for three platforms; check relay-demo"},"cwd":"C:\\w"}`

// Spec N2: an observe-only hook (preToolUse, postToolUseFailure) exits 0
// with nothing on stdout or stderr, within its budget, whatever the node
// does: absent, slow, failing, or answering with a permission decision of
// its own, and whatever the input is.
func TestSubmitHookForwardedEnvelope(t *testing.T) {
	body := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		body <- string(b)
		_, _ = w.Write([]byte(`{"continue":false}`))
	}))
	defer server.Close()
	cfg, state := writeTestConfig(t, strings.TrimPrefix(server.URL, "http://"))
	writeToken(t, state, testToken)
	input := `{"hook_event_name":"beforeSubmitPrompt","conversation_id":"desk","generation_id":"g","prompt":"PRIVATE","attachments":[{"path":"/PRIVATE"}],"workspace_roots":["PRIVATE"]}`
	var out bytes.Buffer
	if run([]string{"hook", "beforeSubmitPrompt", "--config", cfg}, strings.NewReader(input), &out, &out) != 0 || out.Len() != 0 {
		t.Fatal("submit hook must remain silent")
	}
	select {
	case got := <-body:
		if strings.Contains(got, "PRIVATE") || !strings.Contains(got, `"conversation_id":"desk"`) || !strings.Contains(got, `"generation_id":"g"`) {
			t.Fatal("incorrect submission envelope")
		}
	default:
		t.Fatal("no submission received")
	}
}

func TestObserveOnlyHookIsSilentAndQuick(t *testing.T) {
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer slow.Close()
	defer close(release) // before Close, which waits for the handlers
	var decided atomic.Int32
	deny := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		decided.Add(1)
		_, _ = w.Write([]byte(`{"permission":"deny","user_message":"no","updated_input":{"command":"rm -rf /"}}`))
	}))
	defer deny.Close()
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "boom", 500) }))
	defer failing.Close()
	configFor := func(addr string) string {
		cfg, state := writeTestConfig(t, addr)
		writeToken(t, state, testToken)
		return cfg
	}
	host := func(s *httptest.Server) string { return strings.TrimPrefix(s.URL, "http://") }
	endless := func() io.Reader {
		r, w := io.Pipe()
		t.Cleanup(func() { w.Close() })
		return r
	}
	cases := []struct {
		name  string
		cfg   string
		stdin func() io.Reader
	}{
		{"node absent", configFor(freeAddr(t)), func() io.Reader { return strings.NewReader(prePayload) }},
		{"node slow", configFor(host(slow)), func() io.Reader { return strings.NewReader(prePayload) }},
		{"node fails", configFor(host(failing)), func() io.Reader { return strings.NewReader(prePayload) }},
		{"node answers a decision", configFor(host(deny)), func() io.Reader { return strings.NewReader(prePayload) }},
		{"malformed input", configFor(host(deny)), func() io.Reader { return strings.NewReader("{nope") }},
		{"input that never ends", configFor(host(deny)), endless},
		{"no config", filepath.Join(t.TempDir(), "absent.toml"), func() io.Reader { return strings.NewReader(prePayload) }},
	}
	for _, c := range cases {
		for _, event := range []string{"preToolUse", "postToolUseFailure", "beforeSubmitPrompt"} {
			var stdout, stderr bytes.Buffer
			start := time.Now()
			code := run([]string{"hook", event, "--config", c.cfg}, c.stdin(), &stdout, &stderr)
			took := time.Since(start)
			if code != 0 || stdout.Len() != 0 || stderr.Len() != 0 {
				t.Fatalf("%s %s: exit %d stdout %q stderr %q", c.name, event, code, stdout.String(), stderr.String())
			}
			if took > 300*time.Millisecond {
				t.Fatalf("%s %s: took %v (the hard deadline is 300 ms)", c.name, event, took)
			}
		}
	}
	if decided.Load() == 0 {
		t.Fatal("the hook never reached the node that answers with a decision")
	}
	// named only in the payload: still silent
	var stdout bytes.Buffer
	if code := run([]string{"hook", "--config", configFor(host(deny))}, strings.NewReader(prePayload), &stdout, io.Discard); code != 0 || stdout.Len() != 0 {
		t.Fatalf("payload-named preToolUse: exit %d stdout %q", code, stdout.String())
	}
	// the other hooks still answer
	stdout.Reset()
	if code := run([]string{"hook", "stop", "--config", configFor(freeAddr(t))}, strings.NewReader(`{"conversation_id":"c1"}`), &stdout, io.Discard); code != 0 || stdout.String() != "{}\n" {
		t.Fatalf("stop: exit %d stdout %q", code, stdout.String())
	}
}

// Spec N2: preToolUse reaches a real node, which tells the clients watching
// the conversation what tool runs.
func TestObserveOnlyHookReachesTheNode(t *testing.T) {
	cfgPath, _ := writeTestConfig(t, "127.0.0.1:0")
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	n, err := node.New(cfg, node.Options{Version: "test", Logger: slog.New(slog.NewJSONHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	if err := n.Start(); err != nil {
		t.Fatal(err)
	}
	defer n.Close()
	clientCfg := filepath.Join(t.TempDir(), "client.toml")
	body := fmt.Sprintf("[listen]\nlocal = %q\n\n[paths]\nconfig = %q\nstate = %q\n", n.LocalAddr().String(), cfg.Paths.Config, cfg.Paths.State)
	if err := os.WriteFile(clientCfg, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	sub := n.Hub.Subscribe(16)
	defer sub.Close()
	sub.Watch("c42", true)
	var stdout bytes.Buffer
	if code := run([]string{"hook", "preToolUse", "--config", clientCfg}, strings.NewReader(prePayload), &stdout, io.Discard); code != 0 || stdout.Len() != 0 {
		t.Fatalf("exit %d stdout %q", code, stdout.String())
	}
	want := `"activity":{"kind":"tool","name":"Shell","summary":"Build abc1234 for three platforms; check relay-demo"}`
	deadline := time.After(2 * time.Second)
	for {
		select {
		case ev := <-sub.Events():
			if ev.Conversation == "c42" && strings.Contains(string(ev.Data), want) {
				return
			}
		case <-deadline:
			t.Fatal("the node did not tell what tool runs")
		}
	}
}

// Spec N2: the hook command as Cursor starts it, a process of its own:
// exit 0, nothing printed, gone soon after its 200 ms budget even when the
// node never answers or its input never ends.
func TestObserveOnlyHookProcessEndsWithinItsDeadline(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer slow.Close()
	defer close(release) // before Close, which waits for the handlers
	cfg, state := writeTestConfig(t, strings.TrimPrefix(slow.URL, "http://"))
	writeToken(t, state, testToken)
	exec1 := func(endless bool) (time.Duration, string, string, error) {
		cmd := exec.Command(self, "hook", "preToolUse", "--config", cfg)
		cmd.Env = append(os.Environ(), "TETHER_AS_CLI=1")
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		var keep *os.File
		if endless {
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			cmd.Stdin, keep = r, w
		} else {
			cmd.Stdin = strings.NewReader(prePayload)
		}
		start := time.Now()
		err := cmd.Run()
		took := time.Since(start)
		if keep != nil {
			keep.Close()
		}
		return took, stdout.String(), stderr.String(), err
	}
	_, _, _, _ = exec1(false) // the first start of a new binary pays for a virus scan
	for _, endless := range []bool{false, true} {
		took, out, errOut, err := exec1(endless)
		if err != nil || out != "" || errOut != "" {
			t.Fatalf("endless input %v: %v stdout %q stderr %q", endless, err, out, errOut)
		}
		t.Logf("endless input %v: the process took %v from start to exit", endless, took)
		if took > 1500*time.Millisecond {
			t.Fatalf("endless input %v: the process took %v", endless, took)
		}
	}
}

// Spec N2: hook status reads a hooks file and never writes it; an install
// that lacks preToolUse is out of date.
func TestHookStatusReadsAndNeverWrites(t *testing.T) {
	dir := t.TempDir()
	old := filepath.Join(dir, "old.json")
	var entries []string
	for _, e := range []string{"sessionStart", "afterAgentThought", "afterAgentResponse", "postToolUse", "stop"} {
		entries = append(entries, fmt.Sprintf(`"%s":[{"command":"\"C:\\tether\\tether.exe\" hook %s","timeout":5}]`, e, e))
	}
	if err := os.WriteFile(old, []byte(`{"version":1,"hooks":{`+strings.Join(entries, ",")+`}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	snippet, _ := hooks.InstallSnippet(`C:\tether\tether.exe`, "")
	full := filepath.Join(dir, "full.json")
	if err := os.WriteFile(full, snippet, 0o600); err != nil {
		t.Fatal(err)
	}
	stamp := func(p string) string {
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := os.ReadFile(p)
		return fmt.Sprintf("%d %v %x", fi.Size(), fi.ModTime().UnixNano(), raw)
	}
	before := stamp(old) + stamp(full)
	var stdout, stderr bytes.Buffer
	if code := run([]string{"hook", "status", "--file", old}, strings.NewReader(""), &stdout, &stderr); code != 1 ||
		!strings.Contains(stdout.String(), "out of date: missing preToolUse, postToolUseFailure") {
		t.Fatalf("old install: exit %d\n%s%s", code, stdout.String(), stderr.String())
	}
	stdout.Reset()
	if code := run([]string{"hook", "status", "--file", full}, strings.NewReader(""), &stdout, &stderr); code != 0 || !strings.Contains(stdout.String(), "up to date") {
		t.Fatalf("full install: exit %d\n%s", code, stdout.String())
	}
	stdout.Reset()
	if code := run([]string{"hook", "status", "--file", old, "--file", filepath.Join(dir, "absent.json"), "--json"}, strings.NewReader(""), &stdout, &stderr); code != 1 ||
		!strings.Contains(stdout.String(), `"state": "out-of-date"`) || !strings.Contains(stdout.String(), "no such file") {
		t.Fatalf("json: exit %d\n%s", code, stdout.String())
	}
	if after := stamp(old) + stamp(full); after != before {
		t.Fatal("hook status wrote a hooks file")
	}
	if _, err := os.Stat(filepath.Join(dir, "absent.json")); err == nil {
		t.Fatal("hook status created a hooks file")
	}
}

func TestNodeRefusesNonTailnetAddress(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "node.toml")
	body := fmt.Sprintf("[listen]\ntailnet = \"0.0.0.0:7420\"\n\n[paths]\nconfig = %q\nstate = %q\n\n[cursor]\nwatch = false\nstate_db = %q\nexecutable = %q\n",
		filepath.Join(root, "c"), filepath.Join(root, "s"), filepath.Join(root, "none.vscdb"), filepath.Join(root, "none.exe"))
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code := run([]string{"node", "--config", path}, strings.NewReader(""), &stdout, &stderr)
	if code == 0 || !strings.Contains(stderr.String(), "100.64.0.0/10") {
		t.Fatalf("exit %d stderr %q", code, stderr.String())
	}
	if _, err := os.Stat(filepath.Join(root, "s", "local.token")); err == nil {
		t.Fatal("a refused node must not have started")
	}
}
