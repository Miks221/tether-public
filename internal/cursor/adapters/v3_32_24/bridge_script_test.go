package v3_32_24

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/Miks221/tether-public/internal/cursor/adapters"
	loginproto "github.com/Miks221/tether-public/internal/cursor/adapters/moltenlogin"
)

// These tests run the rendered bridge script under Node.js against a
// loopback test server that plays the node (testdata/bridge_harness.mjs
// stands in for the renderer globals).

var scriptKey = bytes.Repeat([]byte{0x3c}, 32)

var lowerHex64 = regexp.MustCompile(`^[0-9a-f]{64}$`)

// scriptMAC is hex HMAC-SHA256 under the test key.
func scriptMAC(msg string) string {
	mac := hmac.New(sha256.New, scriptKey)
	mac.Write([]byte(msg))
	return hex.EncodeToString(mac.Sum(nil))
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// scriptRun is one Node.js process running the bridge.
type scriptRun struct {
	conns  chan *websocket.Conn
	exited chan struct{}
	out    *lockedBuffer
}

// runScript renders the bridge for a test server on 127.0.0.1, starts it
// with a harness DOM (empty, composer, aislash, ...: see the harness) and
// hands over each connection the script opens. The process is killed when
// the test ends.
func runScript(t *testing.T, dom string) *scriptRun {
	t.Helper()
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node.js not installed")
	}
	harness, err := filepath.Abs(filepath.Join("testdata", "bridge_harness.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	r := &scriptRun{conns: make(chan *websocket.Conn), exited: make(chan struct{}), out: &lockedBuffer{}}
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		c, err := websocket.Accept(w, req, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer c.CloseNow()
		select {
		case r.conns <- c:
			<-release
		case <-release:
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	script, err := render(adapters.ApplyOptions{BridgeURL: "ws" + strings.TrimPrefix(srv.URL, "http") + "/bridge", Key: scriptKey})
	if err != nil {
		t.Fatal(err)
	}
	scriptPath := filepath.Join(t.TempDir(), "tether-bridge.mjs")
	if err := os.WriteFile(scriptPath, script, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	cmd := exec.CommandContext(ctx, nodeBin, harness, scriptPath, dom)
	cmd.Stdout, cmd.Stderr = r.out, r.out
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatal(err)
	}
	go func() {
		_ = cmd.Wait()
		close(r.exited)
	}()
	t.Cleanup(func() {
		cancel() // kills the process
		<-r.exited
		if t.Failed() {
			t.Logf("node output:\n%s", r.out.String())
		}
	})
	return r
}

func (r *scriptRun) accept(t *testing.T) *websocket.Conn {
	t.Helper()
	select {
	case c := <-r.conns:
		return c
	case <-r.exited:
		t.Fatalf("node exited before the script connected:\n%s", r.out.String())
	case <-time.After(10 * time.Second):
		t.Fatal("the script did not connect within 10 s")
	}
	return nil
}

type scriptAnswer struct {
	HMAC   string `json:"hmac"`
	Nonce  string `json:"nonce"`
	Bridge int    `json:"bridge"`
	Hello  struct {
		Workspace string `json:"workspace"`
		WindowID  int    `json:"window_id"`
		Version   string `json:"version"`
		MainPID   int    `json:"main_pid"`
		MainStart int64  `json:"main_start"`
	} `json:"hello"`
}

// challenge sends a fresh challenge; the answer must carry the key's HMAC of
// it and a 64-hex nonce.
func challenge(t *testing.T, ctx context.Context, c *websocket.Conn) (string, scriptAnswer) {
	t.Helper()
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	ch := hex.EncodeToString(raw)
	if err := wsjson.Write(ctx, c, map[string]string{"challenge": ch}); err != nil {
		t.Fatal(err)
	}
	var ans scriptAnswer
	if err := wsjson.Read(ctx, c, &ans); err != nil {
		t.Fatalf("no answer to the challenge: %v", err)
	}
	if ans.HMAC != scriptMAC(ch) || !lowerHex64.MatchString(ans.Nonce) {
		t.Fatalf("answer: hmac right %v, nonce %q", ans.HMAC == scriptMAC(ch), ans.Nonce)
	}
	// before the node's proof the script tells nothing about its window
	if ans.Hello.Workspace != "" || ans.Hello.WindowID != 0 || ans.Hello.Version != Version {
		t.Fatalf("the answer names the window before the proof: %+v", ans.Hello)
	}
	if ans.Bridge != adapters.BridgeProtocol {
		t.Fatalf("bridge protocol %d, want %d (the node checks adapters.BridgeProtocol)", ans.Bridge, adapters.BridgeProtocol)
	}
	return ch, ans
}

// authenticate completes the handshake the way the node does and returns
// the window's hello, which the script sends only after the proof.
func authenticate(t *testing.T, ctx context.Context, c *websocket.Conn) scriptAnswer {
	t.Helper()
	ch, ans := challenge(t, ctx, c)
	ack := map[string]any{"ok": true, "proof": scriptMAC("tether-node|" + ans.Nonce + "|" + ch), "labels": []string{"Run", "Accept"}}
	if err := wsjson.Write(ctx, c, ack); err != nil {
		t.Fatal(err)
	}
	var named scriptAnswer
	if err := wsjson.Read(ctx, c, &named); err != nil {
		t.Fatalf("no hello after the proof: %v", err)
	}
	if named.HMAC != "" || named.Nonce != "" {
		t.Fatalf("the first frame after the proof must be the hello alone: %+v", named)
	}
	return named
}

// framesUntilClose collects what the script sends until it closes the
// socket, which it must do within limit.
func framesUntilClose(t *testing.T, c *websocket.Conn, limit time.Duration) []string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	var frames []string
	for {
		_, data, err := c.Read(ctx)
		if err != nil {
			if ctx.Err() != nil {
				t.Fatalf("the script kept the socket open for %v (frames %q)", limit, frames)
			}
			return frames
		}
		frames = append(frames, string(data))
	}
}

// nextFrame returns the first frame match accepts, skipping the others.
func nextFrame(t *testing.T, ctx context.Context, c *websocket.Conn, what string, match func(map[string]any) bool) map[string]any {
	t.Helper()
	for {
		var m map[string]any
		if err := wsjson.Read(ctx, c, &m); err != nil {
			t.Fatalf("waiting for %s: %v", what, err)
		}
		if match(m) {
			return m
		}
	}
}

// A peer on the node's port that cannot prove the key gets the answer to its
// challenge and nothing else: no op is run or answered, no state is
// reported, and the script closes the socket.
func TestBridgeScriptIgnoresAnImpostorNode(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("Node.js not installed")
	}
	otherNonce := strings.Repeat("ab", 32)
	for name, ack := range map[string]func(nonce, challenge string) map[string]any{
		"no proof": func(string, string) map[string]any {
			return map[string]any{"ok": true, "labels": []string{"Run"}}
		},
		"own answer as proof": func(_, ch string) map[string]any {
			return map[string]any{"ok": true, "proof": scriptMAC(ch), "labels": []string{"Run"}}
		},
		"proof for another nonce": func(_, ch string) map[string]any {
			return map[string]any{"ok": true, "proof": scriptMAC("tether-node|" + otherNonce + "|" + ch), "labels": []string{"Run"}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := runScript(t, "empty").accept(t)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			ch, ans := challenge(t, ctx, c)
			_ = wsjson.Write(ctx, c, ack(ans.Nonce, ch))
			_ = wsjson.Write(ctx, c, map[string]any{"id": "1", "op": "status"})
			_ = wsjson.Write(ctx, c, map[string]any{"id": "2", "op": "send", "args": map[string]string{"text": "x"}})
			if frames := framesUntilClose(t, c, 5*time.Second); len(frames) != 0 {
				t.Fatalf("the script answered an impostor: %q", frames)
			}
		})
	}
	t.Run("malformed challenge", func(t *testing.T) {
		t.Parallel()
		c := runScript(t, "empty").accept(t)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = wsjson.Write(ctx, c, map[string]string{"challenge": strings.Repeat("AB", 32)})
		_ = wsjson.Write(ctx, c, map[string]any{"id": "1", "op": "status"})
		if frames := framesUntilClose(t, c, 5*time.Second); len(frames) != 0 {
			t.Fatalf("the script answered a malformed challenge: %q", frames)
		}
	})
	t.Run("silent peer", func(t *testing.T) {
		t.Parallel()
		c := runScript(t, "empty").accept(t)
		start := time.Now()
		frames := framesUntilClose(t, c, 9*time.Second)
		if len(frames) != 0 || time.Since(start) < 4*time.Second {
			t.Fatalf("closed after %v with %q; want about 5 s and nothing sent", time.Since(start), frames)
		}
	})
}

// A node that proves the key gets state reports and answers to its ops.
func TestBridgeScriptServesTheNode(t *testing.T) {
	t.Parallel()
	c := runScript(t, "empty").accept(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ans := authenticate(t, ctx, c)
	if ans.Hello.WindowID != 7 || ans.Hello.Workspace != "/w/proj" || ans.Hello.Version != Version || ans.Hello.MainPID != 4242 || ans.Hello.MainStart != 1761700000123 {
		t.Fatalf("hello %+v", ans.Hello)
	}
	nextFrame(t, ctx, c, "a state report", func(m map[string]any) bool { return m["op"] == "state" })
	if err := wsjson.Write(ctx, c, map[string]any{"id": "1", "op": "status"}); err != nil {
		t.Fatal(err)
	}
	reply := nextFrame(t, ctx, c, "the status answer", func(m map[string]any) bool { return m["id"] == "1" })
	if reply["ok"] != true || reply["result"] == nil {
		t.Fatalf("status answer %v", reply)
	}
}

// send names its conversation: the script types only into that composer and
// answers not-found while another one is in front.
func TestBridgeScriptSendChecksTheConversation(t *testing.T) {
	t.Parallel()
	c := runScript(t, "composer").accept(t) // composer c1 in front, generating
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	authenticate(t, ctx, c)
	for i, tc := range []struct{ conv, want string }{
		{"c-other", "not-found"},
		{"c1", "busy"}, // the right composer: the script goes on and finds it generating
		{"", "busy"},
	} {
		id := strconv.Itoa(i + 1)
		args := map[string]string{"conversation": tc.conv, "text": "x"}
		if err := wsjson.Write(ctx, c, map[string]any{"id": id, "op": "send", "args": args}); err != nil {
			t.Fatal(err)
		}
		reply := nextFrame(t, ctx, c, "send answer "+id, func(m map[string]any) bool { return m["id"] == id })
		if reply["ok"] != false || reply["error"] != tc.want {
			t.Fatalf("send to %q: %v, want %s", tc.conv, reply, tc.want)
		}
	}
}

// A window that has just opened connects before Cursor renders its agent
// panel: new_chat waits for the New Agent button, sends in the composer the
// click brings up rather than the one the panel restored, and answers
// not-found only once no button showed up in time.
func TestBridgeScriptNewChatWaitsForTheButton(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("Node.js not installed")
	}
	newChat := func(t *testing.T, dom string) (map[string]any, time.Duration) {
		t.Helper()
		c := runScript(t, dom).accept(t)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		authenticate(t, ctx, c)
		start := time.Now()
		if err := wsjson.Write(ctx, c, map[string]any{"id": "1", "op": "new_chat", "args": map[string]string{"text": "draft the README"}}); err != nil {
			t.Fatal(err)
		}
		reply := nextFrame(t, ctx, c, "the new_chat answer", func(m map[string]any) bool { return m["id"] == "1" })
		return reply, time.Since(start)
	}
	t.Run("button renders late", func(t *testing.T) {
		t.Parallel()
		reply, _ := newChat(t, "new-agent-late")
		res, _ := reply["result"].(map[string]any)
		if reply["ok"] != true || res["sent"] != true || res["conversation"] != "c-new" {
			t.Fatalf("new_chat: %v, want the text sent in the new composer c-new", reply)
		}
	})
	t.Run("no button", func(t *testing.T) {
		t.Parallel()
		reply, took := newChat(t, "no-new-agent")
		if reply["ok"] != false || reply["error"] != "not-found" {
			t.Fatalf("new_chat: %v, want not-found", reply)
		}
		// the harness clock runs 20 times fast: the 10 s wait takes 0.5 s
		if took < 250*time.Millisecond {
			t.Fatalf("not-found after %v: the script must wait for the button first", took)
		}
	})
}

// call sends op and returns the script's answer to it.
func call(t *testing.T, ctx context.Context, c *websocket.Conn, id, op string, args any) map[string]any {
	t.Helper()
	msg := map[string]any{"id": id, "op": op}
	if args != nil {
		msg["args"] = args
	}
	if err := wsjson.Write(ctx, c, msg); err != nil {
		t.Fatal(err)
	}
	return nextFrame(t, ctx, c, op+" answer "+id, func(m map[string]any) bool { return m["id"] == id })
}

// harnessEvent is a line the harness's fakes print: an editor state set in a
// composer bar's input, a message submitted from it, a model picked, or a
// message to Cursor's main process.
type harnessEvent struct {
	Harness  string          `json:"harness"` // set | submit | pick | ipc
	Composer string          `json:"composer"`
	ID       string          `json:"id,omitempty"`
	State    json.RawMessage `json:"state,omitempty"`
	Text     string          `json:"text,omitempty"`
	Model    string          `json:"model,omitempty"`
	Channel  string          `json:"channel,omitempty"`
	Command  string          `json:"command,omitempty"`
	Folder   string          `json:"folder,omitempty"`
	Label    string          `json:"label,omitempty"`
	Params   json.RawMessage `json:"parameters,omitempty"`
	Pictures json.RawMessage `json:"pictures,omitempty"`
}

func (r *scriptRun) harnessEvents() []harnessEvent {
	var out []harnessEvent
	for _, line := range strings.Split(r.out.String(), "\n") {
		var ev harnessEvent
		if line = strings.TrimSpace(line); strings.HasPrefix(line, `{"harness":`) && json.Unmarshal([]byte(line), &ev) == nil {
			out = append(out, ev)
		}
	}
	return out
}

// wantEvents fails unless the harness reports exactly these events in this
// order, a set event's state compared as JSON. It waits up to 3 s for them
// and 200 ms more for any that should not come.
func wantEvents(t *testing.T, r *scriptRun, want ...harnessEvent) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for len(r.harnessEvents()) < len(want) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond)
	got := r.harnessEvents()
	same := len(got) == len(want)
	for i := 0; same && i < len(want); i++ {
		g, w := got[i], want[i]
		same = g.Harness == w.Harness && g.Composer == w.Composer && g.ID == w.ID && g.Text == w.Text && g.Model == w.Model && g.Channel == w.Channel &&
			g.Command == w.Command && g.Folder == w.Folder && sameJSON(g.State, w.State) &&
			(len(w.Params) == 0 || sameJSON(g.Params, w.Params)) && sameJSON(g.Pictures, w.Pictures)
	}
	if !same {
		gotJSON, _ := json.Marshal(got)
		wantJSON, _ := json.Marshal(want)
		t.Fatalf("harness events\n%s\nwant\n%s", gotJSON, wantJSON)
	}
}

// sameJSON reports whether a and b hold the same JSON value; two empty ones
// count as the same.
func sameJSON(a, b []byte) bool {
	if len(a) == 0 || len(b) == 0 {
		return len(a) == len(b)
	}
	var x, y any
	return json.Unmarshal(a, &x) == nil && json.Unmarshal(b, &y) == nil && reflect.DeepEqual(x, y)
}

// lexicalDoc is the editor state the script must set: one paragraph of text
// nodes, a "\n" part standing for a linebreak node, in the shape Cursor
// 3.32.24's Lexical editor accepted on the real UI.
func lexicalDoc(parts ...string) json.RawMessage {
	nodes := make([]string, 0, len(parts))
	for _, p := range parts {
		if p == "\n" {
			nodes = append(nodes, `{"type":"linebreak","version":1}`)
			continue
		}
		text, _ := json.Marshal(p)
		nodes = append(nodes, `{"detail":0,"format":0,"mode":"normal","style":"","text":`+string(text)+`,"type":"text","version":1}`)
	}
	return json.RawMessage(`{"root":{"children":[{"children":[` + strings.Join(nodes, ",") +
		`],"direction":"ltr","format":"","indent":0,"type":"paragraph","version":1}],"direction":"ltr","format":"","indent":0,"type":"root","version":1}}`)
}

// A window on a folder shows the agent beside the editor: its composer is a
// composer bar whose input is a Lexical editor, with no prompt input and no
// send button. send replaces the draft through the editor, presses Enter and
// answers once the bar has taken the message; another conversation in front
// is not-found and a generating bar busy, with nothing typed.
func TestBridgeScriptSendsInAComposerBar(t *testing.T) {
	t.Parallel()
	r := runScript(t, "aislash") // composer bar b1 in front, idle, a draft in its input
	c := r.accept(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	authenticate(t, ctx, c)
	reply := call(t, ctx, c, "1", "status", nil)
	st, _ := reply["result"].(map[string]any)
	if reply["ok"] != true || st["active_conversation"] != "b1" || st["input_ready"] != true || st["generating"] != false || st["composer_status"] != "cancelled" {
		t.Fatalf("status %v, want b1 in front, ready and idle", reply)
	}
	reply = call(t, ctx, c, "2", "send", map[string]string{"conversation": "c-other", "text": "x"})
	if reply["ok"] != false || reply["error"] != "not-found" {
		t.Fatalf("send to c-other: %v, want not-found", reply)
	}
	reply = call(t, ctx, c, "3", "send", map[string]string{"conversation": "b1", "text": "hello there"})
	if res, _ := reply["result"].(map[string]any); reply["ok"] != true || res["sent"] != true || res["conversation"] != "b1" {
		t.Fatalf("send to b1: %v, want sent", reply)
	}
	reply = call(t, ctx, c, "4", "send", map[string]string{"conversation": "b1", "text": "x"})
	if reply["ok"] != false || reply["error"] != "busy" {
		t.Fatalf("send while b1 generates: %v, want busy", reply)
	}
	wantEvents(t, r,
		harnessEvent{Harness: "set", Composer: "b1", State: lexicalDoc("hello there")},
		harnessEvent{Harness: "submit", Composer: "b1", Text: "hello there"},
	)
}

// Lexical text nodes hold no line break: the lines of a message, \r\n ones
// included, become text nodes joined by linebreak nodes.
func TestBridgeScriptComposerBarLineBreaks(t *testing.T) {
	t.Parallel()
	r := runScript(t, "aislash")
	c := r.accept(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	authenticate(t, ctx, c)
	reply := call(t, ctx, c, "1", "send", map[string]string{"conversation": "b1", "text": "first line\r\nsecond line\n\nlast line"})
	if reply["ok"] != true {
		t.Fatalf("send: %v, want sent", reply)
	}
	wantEvents(t, r,
		harnessEvent{Harness: "set", Composer: "b1", State: lexicalDoc("first line", "\n", "second line", "\n", "\n", "last line")},
		harnessEvent{Harness: "submit", Composer: "b1", Text: "first line\nsecond line\n\nlast line"},
	)
}

// new_chat in a window on a folder: the New Agent button brings up a new
// composer bar and the text goes there, not into the bar that had focus.
func TestBridgeScriptNewChatInAComposerBar(t *testing.T) {
	t.Parallel()
	r := runScript(t, "aislash-new-agent") // composer bar b-old in front, holding the focus
	c := r.accept(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	authenticate(t, ctx, c)
	reply := call(t, ctx, c, "1", "new_chat", map[string]string{"text": "draft the README"})
	if res, _ := reply["result"].(map[string]any); reply["ok"] != true || res["sent"] != true || res["conversation"] != "b-new" {
		t.Fatalf("new_chat: %v, want the text sent in the new composer bar b-new", reply)
	}
	wantEvents(t, r,
		harnessEvent{Harness: "set", Composer: "b-new", State: lexicalDoc("draft the README")},
		harnessEvent{Harness: "submit", Composer: "b-new", Text: "draft the README"},
	)
}

// A window that has just opened re-initialises the composer bar New Agent
// brings up: its first input ignores Enter and is swapped for a fresh, empty
// one, wiping what was typed. new_chat still sends the message exactly once:
// it lets the new bar settle before typing, and types once more into the new
// input when the swap comes after its Enter.
func TestBridgeScriptNewChatInAColdComposerBar(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("Node.js not installed")
	}
	t.Parallel() // several seconds: the late swap waits out a full send attempt
	for name, tc := range map[string]struct {
		dom  string
		sets int // editor states set; a second one is the retry
	}{
		"swapped before typing": {"aislash-cold", 1},
		"swapped after Enter":   {"aislash-cold-late", 2},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := runScript(t, tc.dom)
			c := r.accept(t)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			authenticate(t, ctx, c)
			reply := call(t, ctx, c, "1", "new_chat", map[string]string{"text": "draft the README"})
			if res, _ := reply["result"].(map[string]any); reply["ok"] != true || res["sent"] != true || res["conversation"] != "b-new" {
				t.Fatalf("new_chat: %v, want the text sent in the new composer bar b-new", reply)
			}
			var want []harnessEvent
			for range tc.sets {
				want = append(want, harnessEvent{Harness: "set", Composer: "b-new", State: lexicalDoc("draft the README")})
			}
			wantEvents(t, r, append(want, harnessEvent{Harness: "submit", Composer: "b-new", Text: "draft the README"})...)
		})
	}
}

// A bar that takes Enter but shows it (generating, no longer empty) only
// after the script's 5 s wait, its input cleared at once or still holding
// the text until then, never gets the message twice: the script looks again
// while the bar settles and answers sent without typing or pressing Enter
// again.
func TestBridgeScriptComposerBarTakesTheMessageLate(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("Node.js not installed")
	}
	t.Parallel() // over 5 s: the take shows after the script's first wait
	for name, dom := range map[string]string{
		"input cleared at once": "aislash-late-cleared",
		"text kept until shown": "aislash-late-kept",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := runScript(t, dom) // b1 in front, empty and idle
			c := r.accept(t)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			authenticate(t, ctx, c)
			start := time.Now()
			reply := call(t, ctx, c, "1", "send", map[string]string{"conversation": "b1", "text": "hello"})
			if res, _ := reply["result"].(map[string]any); reply["ok"] != true || res["sent"] != true {
				t.Fatalf("send: %v, want sent", reply)
			}
			if took := time.Since(start); took < 5*time.Second {
				t.Fatalf("answered after %v, before b1 showed the message", took)
			}
			wantEvents(t, r,
				harnessEvent{Harness: "set", Composer: "b1", State: lexicalDoc("hello")},
				harnessEvent{Harness: "submit", Composer: "b1", Text: "hello"},
			)
		})
	}
}

// A composer bar the script cannot drive is refused, never guessed at: an
// input without a Lexical editor is not ready and not-found, and a message
// the bar does not take within 5 s fails.
func TestBridgeScriptComposerBarRefusals(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("Node.js not installed")
	}
	t.Run("no Lexical editor", func(t *testing.T) {
		t.Parallel()
		c := runScript(t, "aislash-no-editor").accept(t)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		authenticate(t, ctx, c)
		reply := call(t, ctx, c, "1", "status", nil)
		if st, _ := reply["result"].(map[string]any); st["active_conversation"] != "b1" || st["input_ready"] != false {
			t.Fatalf("status %v, want b1 in front and not ready", reply)
		}
		reply = call(t, ctx, c, "2", "send", map[string]string{"conversation": "b1", "text": "x"})
		if reply["ok"] != false || reply["error"] != "not-found" {
			t.Fatalf("send: %v, want not-found", reply)
		}
	})
	t.Run("Enter not taken", func(t *testing.T) {
		t.Parallel()
		r := runScript(t, "aislash-stuck") // b1 ignores Enter; the clock runs 20 times fast
		c := r.accept(t)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		authenticate(t, ctx, c)
		reply := call(t, ctx, c, "1", "send", map[string]string{"conversation": "b1", "text": "hello"})
		if reply["ok"] != false || reply["error"] != "failed: send did not take" {
			t.Fatalf("send: %v, want failed: send did not take", reply)
		}
		wantEvents(t, r, harnessEvent{Harness: "set", Composer: "b1", State: lexicalDoc("hello")})
	})
}

// models reads the picker of the composer in front; set_model picks through
// it and answers once the pick shows. A Max-only model, one that asks for a
// confirmation, an unknown one and another conversation are refused with
// nothing picked; a pick that does not show fails.
func TestBridgeScriptModels(t *testing.T) {
	t.Parallel()
	r := runScript(t, "picker") // composer c1 in front, idle, on gpt-5
	c := r.accept(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	authenticate(t, ctx, c)
	reply := call(t, ctx, c, "1", "models", nil)
	res, _ := reply["result"].(map[string]any)
	cur, _ := res["current"].(map[string]any)
	models, _ := res["models"].([]any)
	if reply["ok"] != true || res["conversation"] != "c1" || cur["model_id"] != "gpt-5" || cur["display"] != "GPT-5" || cur["auto"] != false || cur["effort"] != "" || len(models) != 4 {
		t.Fatalf("models: %v", reply)
	}
	if m0, _ := models[0].(map[string]any); m0["default_effort"] != "" || len(m0["efforts"].([]any)) != 0 {
		t.Fatalf("a classic model has no effort: %v", m0)
	}
	if m, _ := models[1].(map[string]any); m["id"] != "opus-max" || m["max_only"] != true {
		t.Fatalf("a Max-only model: %v", m)
	}
	if m, _ := models[2].(map[string]any); m["display"] != "asks-first" || m["needs_confirmation"] != true {
		t.Fatalf("a model without a display name: %v", m)
	}
	if reply := call(t, ctx, c, "1b", "models", map[string]string{"conversation": "c-other"}); reply["ok"] != false || reply["error"] != "not-found" {
		t.Fatalf("models of a conversation not in front: %v", reply)
	}
	for i, tc := range []struct {
		args map[string]string
		want string
	}{
		{map[string]string{"conversation": "c-other", "model_id": "gpt-5"}, "not-found"},
		{map[string]string{"model_id": "gpt-5", "effort": "high"}, "refused: no effort choice"},
		{map[string]string{"model_id": "opus-max"}, "refused: max-only"},
		{map[string]string{"model_id": "asks-first"}, "refused: needs confirmation"},
		{map[string]string{"model_id": "nope"}, "not-found"},
	} {
		id := strconv.Itoa(i + 10)
		if reply := call(t, ctx, c, id, "set_model", tc.args); reply["ok"] != false || reply["error"] != tc.want {
			t.Fatalf("set_model %v: %v, want %s", tc.args, reply, tc.want)
		}
	}
	reply = call(t, ctx, c, "2", "set_model", map[string]string{"conversation": "c1", "model_id": "default"})
	if res, _ := reply["result"].(map[string]any); reply["ok"] != true || res["model_id"] != "default" || res["conversation"] != "c1" {
		t.Fatalf("set_model Auto: %v", reply)
	}
	reply = call(t, ctx, c, "3", "models", map[string]string{"conversation": "c1"})
	if res, _ := reply["result"].(map[string]any); res["current"].(map[string]any)["auto"] != true {
		t.Fatalf("models after Auto: %v", reply)
	}
	if reply := call(t, ctx, c, "4", "set_model", map[string]string{"model_id": "stuck"}); reply["ok"] != false || reply["error"] != "failed: model did not take" {
		t.Fatalf("set_model stuck: %v", reply)
	}
	wantEvents(t, r, harnessEvent{Harness: "pick", Model: "auto"}, harnessEvent{Harness: "pick", Model: "stuck"})
}

// React may replace the composer for the new model: the pick still counts
// once the new composer of the same conversation shows it.
func TestBridgeScriptModelPickSurvivesARemount(t *testing.T) {
	t.Parallel()
	r := runScript(t, "picker-remount")
	c := r.accept(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	authenticate(t, ctx, c)
	reply := call(t, ctx, c, "1", "set_model", map[string]string{"conversation": "c1", "model_id": "default"})
	if res, _ := reply["result"].(map[string]any); reply["ok"] != true || res["model_id"] != "default" {
		t.Fatalf("set_model across a remount: %v", reply)
	}
	reply = call(t, ctx, c, "2", "set_model", map[string]string{"conversation": "c1", "model_id": "gpt-5"})
	if reply["ok"] != true {
		t.Fatalf("a second pick on the new composer: %v", reply)
	}
	wantEvents(t, r, harnessEvent{Harness: "pick", Model: "auto"}, harnessEvent{Harness: "pick", Model: "gpt-5"})
}

// A new agent page holds no composer, only a prompt input, its model button
// found through the label: models and a pick go to that input, under no
// conversation. A named conversation is not there; two such inputs are no
// guess.
func TestBridgeScriptModelsOnANewAgentPage(t *testing.T) {
	t.Parallel()
	r := runScript(t, "picker-new-agent")
	c := r.accept(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	authenticate(t, ctx, c)
	reply := call(t, ctx, c, "1", "models", nil)
	res, _ := reply["result"].(map[string]any)
	if cur, _ := res["current"].(map[string]any); reply["ok"] != true || res["conversation"] != "" || cur["model_id"] != "grok" {
		t.Fatalf("models on a new agent page: %v", reply)
	}
	if reply := call(t, ctx, c, "2", "models", map[string]string{"conversation": "c1"}); reply["ok"] != false || reply["error"] != "not-found" {
		t.Fatalf("models of a conversation on a new agent page: %v", reply)
	}
	reply = call(t, ctx, c, "3", "set_model", map[string]string{"model_id": "default"})
	if res, _ := reply["result"].(map[string]any); reply["ok"] != true || res["model_id"] != "default" || res["conversation"] != "" {
		t.Fatalf("set_model Auto on a new agent page: %v", reply)
	}
	wantEvents(t, r, harnessEvent{Harness: "pick", Model: "auto"})

	r = runScript(t, "picker-two-loose")
	c = r.accept(t)
	authenticate(t, ctx, c)
	if reply := call(t, ctx, c, "1", "models", nil); reply["ok"] != false || reply["error"] != "not-found" {
		t.Fatalf("models with two loose prompt inputs: %v", reply)
	}
	wantEvents(t, r)
}

// inspect counts what the selectors find and reads the picker's shape.
func TestBridgeScriptInspect(t *testing.T) {
	t.Parallel()
	r := runScript(t, "picker-new-agent")
	c := r.accept(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	authenticate(t, ctx, c)
	reply := call(t, ctx, c, "1", "inspect", nil)
	var res struct {
		Counts map[string]struct {
			All     int `json:"all"`
			Visible int `json:"visible"`
		} `json:"counts"`
		Front        any        `json:"front"`
		LoosePrompts [][]string `json:"loose_prompts"`
		Picker       *struct {
			Models  int    `json:"models"`
			Current string `json:"current"`
			Auto    bool   `json:"auto"`
		} `json:"picker"`
	}
	raw, _ := json.Marshal(reply["result"])
	if err := json.Unmarshal(raw, &res); err != nil || reply["ok"] != true {
		t.Fatalf("inspect: %v (%v)", reply, err)
	}
	if res.Counts["prompt"].Visible != 1 || res.Counts["composer"].All != 0 || res.Front != nil || len(res.LoosePrompts) != 1 {
		t.Fatalf("inspect counts: %s", raw)
	}
	if res.Picker == nil || res.Picker.Models != 4 || res.Picker.Current != "grok" || res.Picker.Auto {
		t.Fatalf("inspect picker: %s", raw)
	}
	wantEvents(t, r)

	// a draft in the input stays out of the answer
	r = runScript(t, "aislash")
	c = r.accept(t)
	authenticate(t, ctx, c)
	reply = call(t, ctx, c, "1", "inspect", nil)
	raw, _ = json.Marshal(reply["result"])
	front, _ := reply["result"].(map[string]any)["front"].(map[string]any)
	if reply["ok"] != true || front["has_id"] != true || front["status"] != "cancelled" || strings.Contains(string(raw), "old draft") {
		t.Fatalf("inspect with a draft: %s", raw)
	}
	wantEvents(t, r)
}

// A probe that would come out far too big is cut short, and says so, well
// under the bridge's message limit.
func TestBridgeScriptProbeStaysSmall(t *testing.T) {
	t.Parallel()
	r := runScript(t, "probe-huge")
	c := r.accept(t)
	c.SetReadLimit(1 << 20)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	authenticate(t, ctx, c)
	reply := call(t, ctx, c, "1", "inspect", map[string]any{"selector": ".huge", "fiber": 60})
	raw, _ := json.Marshal(reply["result"])
	res, _ := reply["result"].(map[string]any)
	if reply["ok"] != true || res["truncated"] != true || res["count"] != float64(3) || len(raw) > 600<<10 || len(raw) < 100<<10 {
		t.Fatalf("huge probe: ok %v, truncated %v, count %v, %d bytes", reply["ok"], res["truncated"], res["count"], len(raw))
	}
}

// In a Glass (agent) window the conversation in front, its status, opening
// one, new agents and reloads go through Cursor's services; text goes in
// through the agent's one prompt.
func TestBridgeScriptGlass(t *testing.T) {
	t.Parallel()
	r := runScript(t, "glass")
	c := r.accept(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	authenticate(t, ctx, c)
	reply := call(t, ctx, c, "1", "status", nil)
	st, _ := reply["result"].(map[string]any)
	if st["active_conversation"] != "a1" || st["glass"] != true || st["glass_ready"] != true || st["generating"] != false || st["input_ready"] != true || st["composer_status"] != "completed" {
		t.Fatalf("status: %v", reply)
	}
	if reply := call(t, ctx, c, "2", "send", map[string]any{"text": "hi", "conversation": "a2"}); reply["error"] != "not-found" {
		t.Fatalf("a send to an agent not in front: %v", reply)
	}
	if reply := call(t, ctx, c, "3", "open_conversation", map[string]any{"id": "zz"}); reply["error"] != "not-found" {
		t.Fatalf("an unknown agent: %v", reply)
	}
	if reply := call(t, ctx, c, "4", "open_conversation", map[string]any{"id": "a2"}); reply["ok"] != true {
		t.Fatalf("open: %v", reply)
	}
	// paragraphs read back with the editor's own separators still match
	if reply := call(t, ctx, c, "5", "send", map[string]any{"text": "hello\n\nworld", "conversation": "a2"}); reply["ok"] != true {
		t.Fatalf("send: %v", reply)
	}
	reply = call(t, ctx, c, "6", "new_chat", map[string]any{"text": "start", "folder": "file:///w/proj"})
	if res, _ := reply["result"].(map[string]any); reply["ok"] != true || res["conversation"] != "a-new" {
		t.Fatalf("new chat: %v", reply)
	}
	if reply := call(t, ctx, c, "7", "new_agent", map[string]any{"folder": "/not/a/uri"}); reply["error"] != "not-found" {
		t.Fatalf("a folder that is no file URI: %v", reply)
	}
	if reply := call(t, ctx, c, "8", "reload", nil); reply["error"] != "busy" {
		t.Fatalf("reload while a-new generates: %v", reply)
	}
	wantEvents(t, r,
		harnessEvent{Harness: "open", Composer: "a2"},
		harnessEvent{Harness: "submit", Composer: "a2", Text: "hello\n\nworld"},
		harnessEvent{Harness: "command", Command: "glass.newAgent", Folder: "file:///w/proj"},
		harnessEvent{Harness: "submit", Composer: "empty-state-draft", Text: "start"},
	)
}

// A Glass window reloads through Cursor's host service, and not while any
// of its agents runs, in front or not.
func TestBridgeScriptGlassReload(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		dom  string
		want harnessEvent
	}{{"glass-busy", harnessEvent{}}, {"glass", harnessEvent{Harness: "host-reload"}}} {
		r := runScript(t, tc.dom)
		c := r.accept(t)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		authenticate(t, ctx, c)
		reply := call(t, ctx, c, "1", "reload", nil)
		cancel()
		if tc.want.Harness == "" {
			if reply["error"] != "busy" {
				t.Fatalf("%s: %v", tc.dom, reply)
			}
			wantEvents(t, r)
			continue
		}
		if reply["ok"] != true {
			t.Fatalf("%s: %v", tc.dom, reply)
		}
		wantEvents(t, r, tc.want)
	}
}

// A new agent page that already holds someone's draft is not typed over.
func TestBridgeScriptGlassKeepsADraft(t *testing.T) {
	t.Parallel()
	r := runScript(t, "glass-draft")
	c := r.accept(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	authenticate(t, ctx, c)
	if reply := call(t, ctx, c, "1", "status", nil); reply["result"].(map[string]any)["active_conversation"] != "" {
		t.Fatalf("a draft is no conversation: %v", reply)
	}
	if reply := call(t, ctx, c, "2", "new_chat", map[string]any{"text": "start"}); reply["error"] != "draft" {
		t.Fatalf("new chat over a draft: %v", reply)
	}
	if reply := call(t, ctx, c, "3", "new_agent", map[string]any{"folder": "file:///w/proj"}); reply["error"] != "draft" {
		t.Fatalf("new agent over a draft: %v", reply)
	}
	wantEvents(t, r)
}

// An empty new agent page in front may be the one New Agent hands back:
// the prompt goes out from it, unless a folder was asked for, which the
// reused draft may not have taken.
func TestBridgeScriptGlassReusesAnEmptyDraft(t *testing.T) {
	t.Parallel()
	r := runScript(t, "glass-empty-draft")
	c := r.accept(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	authenticate(t, ctx, c)
	reply := call(t, ctx, c, "1", "new_chat", map[string]any{"text": "start", "folder": "file:///w/proj"})
	if reply["error"] != "failed: Cursor kept the open draft, its folder unconfirmed" {
		t.Fatalf("new chat in a folder on an empty draft: %v", reply)
	}
	reply = call(t, ctx, c, "2", "new_chat", map[string]any{"text": "start"})
	if res, _ := reply["result"].(map[string]any); reply["ok"] != true || res["conversation"] != "a-new" {
		t.Fatalf("new chat on an empty draft: %v", reply)
	}
	wantEvents(t, r,
		harnessEvent{Harness: "command", Command: "glass.newAgent", Folder: "file:///w/proj"},
		harnessEvent{Harness: "command", Command: "glass.newAgent"},
		harnessEvent{Harness: "submit", Composer: "empty-state-draft", Text: "start"},
	)
}

// While Cursor makes the new agent, nothing else changes the agent in front
// and the window does not reload; an agent opened meanwhile is not taken
// for the new one.
func TestBridgeScriptGlassHoldsWhileCreating(t *testing.T) {
	t.Parallel()
	r := runScript(t, "glass")
	c := r.accept(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	authenticate(t, ctx, c)
	if err := wsjson.Write(ctx, c, map[string]any{"id": "1", "op": "new_chat", "args": map[string]any{"text": "start"}}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	if reply := call(t, ctx, c, "2", "send", map[string]any{"text": "hi", "conversation": "a1"}); reply["error"] != "creating" {
		t.Fatalf("send while creating: %v", reply)
	}
	if reply := call(t, ctx, c, "3", "open_conversation", map[string]any{"id": "a2"}); reply["error"] != "creating" {
		t.Fatalf("open while creating: %v", reply)
	}
	if reply := call(t, ctx, c, "4", "reload", nil); reply["error"] != "busy" {
		t.Fatalf("reload while creating: %v", reply)
	}
	reply := nextFrame(t, ctx, c, "new_chat answer 1", func(m map[string]any) bool { return m["id"] == "1" })
	if res, _ := reply["result"].(map[string]any); reply["ok"] != true || res["conversation"] != "a-new" {
		t.Fatalf("new chat: %v", reply)
	}
	if reply := call(t, ctx, c, "5", "open_conversation", map[string]any{"id": "a2"}); reply["ok"] != true {
		t.Fatalf("open once made: %v", reply)
	}
	wantEvents(t, r,
		harnessEvent{Harness: "command", Command: "glass.newAgent"},
		harnessEvent{Harness: "submit", Composer: "empty-state-draft", Text: "start"},
		harnessEvent{Harness: "open", Composer: "a2"},
	)

	r = runScript(t, "glass-stray")
	c = r.accept(t)
	authenticate(t, ctx, c)
	reply = call(t, ctx, c, "1", "new_chat", map[string]any{"text": "start"})
	if res, _ := reply["result"].(map[string]any); reply["ok"] != true || res["conversation"] != "a-new" {
		t.Fatalf("new chat with another agent opened meanwhile: %v", reply)
	}
}

// A card outside any composer belongs to the agent in front; the id the
// status names is the one a click finds.
func TestBridgeScriptGlassClicksACard(t *testing.T) {
	t.Parallel()
	r := runScript(t, "glass-card")
	c := r.accept(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	authenticate(t, ctx, c)
	reply := call(t, ctx, c, "1", "status", nil)
	cards, _ := reply["result"].(map[string]any)["cards"].([]any)
	if len(cards) != 1 {
		t.Fatalf("cards: %v", reply)
	}
	card := cards[0].(map[string]any)
	if card["conversation"] != "a1" {
		t.Fatalf("card owner: %v", card)
	}
	if reply := call(t, ctx, c, "2", "click", map[string]any{"card_id": card["id"], "label": "Run"}); reply["ok"] != true {
		t.Fatalf("click: %v", reply)
	}
	wantEvents(t, r, harnessEvent{Harness: "click", Label: "Run"})
}

// What the script cannot read in a Glass window counts against acting: a
// loaded agents list without ids is generating, a window whose services
// are out of reach shows no conversation and does nothing.
func TestBridgeScriptGlassFailsClosed(t *testing.T) {
	t.Parallel()
	r := runScript(t, "glass-unlisted")
	c := r.accept(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	authenticate(t, ctx, c)
	if reply := call(t, ctx, c, "1", "reload", nil); reply["error"] != "busy" {
		t.Fatalf("reload with an unreadable agents list: %v", reply)
	}
	wantEvents(t, r)

	r = runScript(t, "glass-no-services")
	c = r.accept(t)
	authenticate(t, ctx, c)
	reply := call(t, ctx, c, "1", "status", nil)
	if st, _ := reply["result"].(map[string]any); st["glass"] != true || st["glass_ready"] != false || st["active_conversation"] != "" || st["input_ready"] != false {
		t.Fatalf("status without services: %v", reply)
	}
	for i, op := range []struct {
		name string
		args map[string]any
	}{
		{"send", map[string]any{"text": "hi"}},
		{"open_conversation", map[string]any{"id": "a1"}},
		{"new_chat", map[string]any{"text": "hi"}},
		{"new_agent", map[string]any{"folder": "file:///w/proj"}},
		{"models", nil},
	} {
		if reply := call(t, ctx, c, strconv.Itoa(i+2), op.name, op.args); reply["error"] != "not-found" {
			t.Fatalf("%s without services: %v", op.name, reply)
		}
	}
	if reply := call(t, ctx, c, "9", "reload", nil); reply["error"] != "busy" {
		t.Fatalf("reload without services: %v", reply)
	}
	wantEvents(t, r)
}

// Only a local path is a folder, and a draft id is no conversation.
func TestBridgeScriptGlassRefusesOddArgs(t *testing.T) {
	t.Parallel()
	r := runScript(t, "glass")
	c := r.accept(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	authenticate(t, ctx, c)
	for i, folder := range []string{"file:////host/share", "file:///%2Fetc", "file:///%5chost", `file:///\\host`, "/w/proj"} {
		if reply := call(t, ctx, c, strconv.Itoa(i+1), "new_agent", map[string]any{"folder": folder}); reply["error"] != "not-found" {
			t.Fatalf("folder %q: %v", folder, reply)
		}
	}
	if reply := call(t, ctx, c, "9", "open_conversation", map[string]any{"id": "empty-state-draft"}); reply["error"] != "not-found" {
		t.Fatalf("open a draft: %v", reply)
	}
	wantEvents(t, r)
}

// submit sends to an agent not in front through its agent reference, the
// screen untouched; a model Cursor would ask about is refused before
// anything goes out, and an agent that runs is busy.
func TestBridgeScriptGlassSubmitsInTheBackground(t *testing.T) {
	t.Parallel()
	r := runScript(t, "glass")
	c := r.accept(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	authenticate(t, ctx, c)
	for i, tc := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"text": "hi", "conversation": "a2", "model_id": "opus-max"}, "refused: max-only"},
		{map[string]any{"text": "hi", "conversation": "a2", "model_id": "needs-ok"}, "refused: needs confirmation"},
		{map[string]any{"text": "hi", "conversation": "a2", "model_id": "nope"}, "refused: unknown model"},
		{map[string]any{"text": "hi", "conversation": "zz"}, "not-found"},
		{map[string]any{"text": "hi", "conversation": "empty-state-draft"}, "not-found"},
		{map[string]any{"text": "", "conversation": "a2"}, "not-found"},
	} {
		if reply := call(t, ctx, c, "r"+strconv.Itoa(i), "submit", tc.args); reply["error"] != tc.want {
			t.Fatalf("submit %v: %v", tc.args, reply)
		}
	}
	reply := call(t, ctx, c, "1", "submit", map[string]any{"text": "go on", "conversation": "a2", "model_id": "gpt-5"})
	if res, _ := reply["result"].(map[string]any); reply["ok"] != true || res["conversation"] != "a2" {
		t.Fatalf("submit: %v", reply)
	}
	if reply := call(t, ctx, c, "2", "submit", map[string]any{"text": "again", "conversation": "a2"}); reply["error"] != "busy" {
		t.Fatalf("submit while a2 runs: %v", reply)
	}
	st := call(t, ctx, c, "3", "status", nil)["result"].(map[string]any)
	if st["active_conversation"] != "a1" {
		t.Fatalf("the agent in front changed: %v", st)
	}
	models := call(t, ctx, c, "4", "models", map[string]any{"conversation": "a2"})["result"].(map[string]any)
	if cur, _ := models["current"].(map[string]any); models["conversation"] != "a2" || cur["model_id"] != "gpt-5" || len(models["models"].([]any)) != 9 {
		t.Fatalf("models of a2: %v", models)
	}
	wantEvents(t, r,
		harnessEvent{Harness: "agent-submit", Composer: "a2", Text: "go on", Model: "gpt-5"},
		harnessEvent{Harness: "dispose", Composer: "a2"},
	)
}

// Pictures go with a background submit in the message's context, the way
// Cursor's composer records a picture: the conversation's own context, its
// pictures replaced by the node's (path, size, a fresh uuid, loadedAt). An
// agent window says it carries them; bad pictures are refused first.
func TestBridgeScriptGlassSubmitCarriesPictures(t *testing.T) {
	t.Parallel()
	r := runScript(t, "glass")
	c := r.accept(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	authenticate(t, ctx, c)
	st := call(t, ctx, c, "0", "status", nil)["result"].(map[string]any)
	if st["images"] != true {
		t.Fatalf("an agent window must say it carries pictures: %v", st)
	}
	for i, bad := range []any{
		"x",
		[]any{map[string]any{"path": "relative.png", "width": 1, "height": 1}},
		[]any{map[string]any{"path": "/a.png", "width": -1, "height": 1}},
		[]any{map[string]any{"path": "/a.png", "width": 1.5, "height": 1}},
		[]any{1, 2, 3, 4, 5, 6, 7, 8, 9},
	} {
		if reply := call(t, ctx, c, "bad"+strconv.Itoa(i), "submit", map[string]any{"text": "look", "conversation": "a2", "images": bad}); reply["error"] != "refused: bad pictures" {
			t.Fatalf("submit with %v: %v", bad, reply)
		}
	}
	pics := []any{
		map[string]any{"path": "/state/uploads/cursor/a2/1.png", "width": 640, "height": 480},
		map[string]any{"path": `C:\state\uploads\cursor\a2\2.jpg`, "width": 3, "height": 2},
	}
	reply := call(t, ctx, c, "1", "submit", map[string]any{"text": "look at these", "conversation": "a2", "images": pics})
	if res, _ := reply["result"].(map[string]any); reply["ok"] != true || res["conversation"] != "a2" {
		t.Fatalf("submit with pictures: %v", reply)
	}
	wantEvents(t, r,
		harnessEvent{Harness: "agent-submit", Composer: "a2", Text: "look at these", Pictures: json.RawMessage(`[
			{"path":"/state/uploads/cursor/a2/1.png","width":640,"height":480,"uuid":true,"loaded":true,"kept":true},
			{"path":"C:\\state\\uploads\\cursor\\a2\\2.jpg","width":3,"height":2,"uuid":true,"loaded":true,"kept":true}]`)},
		harnessEvent{Harness: "dispose", Composer: "a2"},
	)
}

// A new agent with pictures gets them on its draft through Cursor's
// composer context service before the prompt is typed and sent.
func TestBridgeScriptGlassNewChatAttachesPictures(t *testing.T) {
	t.Parallel()
	r := runScript(t, "glass")
	c := r.accept(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	authenticate(t, ctx, c)
	if reply := call(t, ctx, c, "bad", "new_chat", map[string]any{"text": "start", "images": []any{map[string]any{"path": "", "width": 1, "height": 1}}}); reply["error"] != "refused: bad pictures" {
		t.Fatalf("new chat with a bad picture: %v", reply)
	}
	reply := call(t, ctx, c, "1", "new_chat", map[string]any{"text": "start", "images": []any{map[string]any{"path": "/state/uploads/cursor/new/1.webp", "width": 20, "height": 10}}})
	if reply["ok"] != true {
		t.Fatalf("new chat with a picture: %v", reply)
	}
	got := r.harnessEvents()
	attach, submit := -1, -1
	for i, ev := range got {
		switch {
		case ev.Harness == "attach" && ev.Composer == "empty-state-draft" && ev.Text == "/state/uploads/cursor/new/1.webp" && sameJSON(ev.Params, []byte(`{"width":20,"height":10,"uuid":true,"loaded":true}`)):
			attach = i
		case ev.Harness == "submit" && ev.Text == "start":
			submit = i
		}
	}
	if attach < 0 || submit < 0 || attach > submit {
		gotJSON, _ := json.Marshal(got)
		t.Fatalf("the picture must be on the draft before the prompt goes: %s", gotJSON)
	}
}

func TestBridgeScriptQueueOnlyLeavesNativeRow(t *testing.T) {
	t.Parallel()
	r := runScript(t, "glass-queue")
	c := r.accept(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	authenticate(t, ctx, c)
	follow := call(t, ctx, c, "follow", "follow", map[string]any{"conversation": "a2"})
	if res, _ := follow["result"].(map[string]any); res["native_queue"] != true {
		t.Fatalf("follow: %v", follow)
	}
	reply := call(t, ctx, c, "queued", "submit", map[string]any{"conversation": "a2", "enqueue": true, "text": "later"})
	row, _ := reply["result"].(map[string]any)
	if reply["ok"] != true || row["item_id"] == "" || row["position"] != float64(1) {
		t.Fatalf("queue: %v", reply)
	}
	wantEvents(t, r, harnessEvent{Harness: "dispose", Composer: "a2"}, harnessEvent{Harness: "agent-submit", Composer: "a2", Text: "later"}, harnessEvent{Harness: "dispose", Composer: "a2"})
	removed := call(t, ctx, c, "cancel", "queue_remove", map[string]any{"conversation": "a2", "item_id": row["item_id"]})
	if removed["ok"] != true {
		t.Fatalf("cancel: %v", removed)
	}
}

// A message sent while a turn runs goes out the way the desktop would:
// steer inserts it into the turn, queue sends the waiting item at once.
// Without now, a running turn is still busy.
func TestBridgeScriptSendsNowBySteeringOrQueue(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ dom, how, event string }{
		{"glass-steer", "steer", "promote"},
		{"glass-queue", "queue", "queue-now"},
	} {
		t.Run(tc.dom, func(t *testing.T) {
			t.Parallel()
			r := runScript(t, tc.dom)
			c := r.accept(t)
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			authenticate(t, ctx, c)
			if reply := call(t, ctx, c, "busy", "submit", map[string]any{"text": "no", "conversation": "a2"}); reply["error"] != "busy" {
				t.Fatalf("submit while running: %v", reply)
			}
			follow := call(t, ctx, c, "follow", "follow", map[string]any{"conversation": "a2"})
			if res, _ := follow["result"].(map[string]any); follow["ok"] != true || res["mode"] != tc.how {
				t.Fatalf("follow: %v", follow)
			}
			reply := call(t, ctx, c, "now", "submit", map[string]any{"text": "go now", "conversation": "a2", "now": true})
			res, _ := reply["result"].(map[string]any)
			if reply["ok"] != true || res["sent"] != true || res["how"] != tc.how || res["conversation"] != "a2" {
				t.Fatalf("submit now: %v", reply)
			}
			wantEvents(t, r,
				harnessEvent{Harness: "dispose", Composer: "a2"},
				harnessEvent{Harness: "agent-submit", Composer: "a2", Text: "go now"},
				harnessEvent{Harness: tc.event, Composer: "a2", Text: "go now"},
				harnessEvent{Harness: "dispose", Composer: "a2"},
			)
		})
	}
}

// An agent that never tells it took the message answers "failed:
// unconfirmed", never a plain error the node would retry.
func TestBridgeScriptGlassSubmitUnconfirmed(t *testing.T) {
	t.Parallel()
	r := runScript(t, "glass-slow-agent")
	c := r.accept(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	authenticate(t, ctx, c)
	if reply := call(t, ctx, c, "1", "submit", map[string]any{"text": "hi", "conversation": "a2"}); reply["error"] != "failed: unconfirmed" {
		t.Fatalf("submit: %v", reply)
	}
	wantEvents(t, r, harnessEvent{Harness: "agent-submit", Composer: "a2", Text: "hi"})
}

// set_model in an agent window sets the model of the named conversation,
// not in front, and of nothing else; a new chat takes its model on the new
// draft before the prompt is typed.
func TestBridgeScriptGlassModels(t *testing.T) {
	t.Parallel()
	r := runScript(t, "glass")
	c := r.accept(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	authenticate(t, ctx, c)
	reply := call(t, ctx, c, "1", "set_model", map[string]any{"model_id": "gpt-5", "conversation": "a2"})
	if res, _ := reply["result"].(map[string]any); reply["ok"] != true || res["conversation"] != "a2" || res["model_id"] != "gpt-5" {
		t.Fatalf("set_model: %v", reply)
	}
	if reply := call(t, ctx, c, "2", "set_model", map[string]any{"model_id": "opus-max", "conversation": "a2"}); reply["error"] != "refused: max-only" {
		t.Fatalf("a Max-only model: %v", reply)
	}
	if reply := call(t, ctx, c, "3", "new_chat", map[string]any{"text": "start", "model_id": "needs-ok"}); reply["error"] != "refused: needs confirmation" {
		t.Fatalf("new chat with a model that asks: %v", reply)
	}
	reply = call(t, ctx, c, "4", "new_chat", map[string]any{"text": "start", "model_id": "gpt-5"})
	if res, _ := reply["result"].(map[string]any); reply["ok"] != true || res["conversation"] != "a-new" {
		t.Fatalf("new chat with a model: %v", reply)
	}
	wantEvents(t, r,
		harnessEvent{Harness: "model", Composer: "a2", Model: "gpt-5"},
		harnessEvent{Harness: "command", Command: "glass.newAgent"},
		harnessEvent{Harness: "model", Composer: "empty-state-draft", Model: "gpt-5"},
		harnessEvent{Harness: "submit", Composer: "empty-state-draft", Text: "start"},
	)
}

// A fresh Glass draft has no active agent id, and the composer service does
// not resolve one. The model is set on getEmptyStateDraft's handle, which
// is what Cursor's picker writes. With no such reference and no composer
// handle, the prompt is not sent.
func TestBridgeScriptGlassBlankDraftModel(t *testing.T) {
	t.Parallel()
	r := runScript(t, "glass-blank-draft")
	c := r.accept(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	authenticate(t, ctx, c)
	const (
		xhighIn  = `[{"id":"context","value":"256k"},{"id":"fast","value":false},{"id":"reasoning_effort","value":"xhigh"}]`
		xhighOut = `[{"id":"context","value":"256k"},{"id":"reasoning_effort","value":"xhigh"},{"id":"fast","value":false}]`
	)
	reply := call(t, ctx, c, "1", "new_chat", map[string]any{"text": "start", "model_id": "grok-synth", "effort": "xhigh"})
	if res, _ := reply["result"].(map[string]any); reply["ok"] != true || res["conversation"] != "a-new" {
		t.Fatalf("new chat: %v", reply)
	}
	wantEvents(t, r,
		harnessEvent{Harness: "resolve", Model: "grok-synth", Params: json.RawMessage(xhighIn)},
		harnessEvent{Harness: "command", Command: "glass.newAgent"},
		harnessEvent{Harness: "model", Composer: "empty-state-draft", Model: "grok-synth", Params: json.RawMessage(xhighOut)},
		harnessEvent{Harness: "submit", Composer: "", Text: "start"},
	)
}

// The draft id is empty-state-draft but the composer service will not load
// it. The empty-state reference still takes the model.
func TestBridgeScriptGlassOrphanDraftModel(t *testing.T) {
	t.Parallel()
	r := runScript(t, "glass-orphan-draft")
	c := r.accept(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	authenticate(t, ctx, c)
	reply := call(t, ctx, c, "1", "new_chat", map[string]any{"text": "start", "model_id": "gpt-5"})
	if res, _ := reply["result"].(map[string]any); reply["ok"] != true || res["conversation"] != "a-new" {
		t.Fatalf("new chat: %v", reply)
	}
	wantEvents(t, r,
		harnessEvent{Harness: "command", Command: "glass.newAgent"},
		harnessEvent{Harness: "model", Composer: "empty-state-draft", Model: "gpt-5"},
		harnessEvent{Harness: "submit", Composer: "empty-state-draft", Text: "start"},
	)
}

// A named draft the composer service does not load is that agent reference.
func TestBridgeScriptGlassNamedDraftModel(t *testing.T) {
	t.Parallel()
	r := runScript(t, "glass-named-draft")
	c := r.accept(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	authenticate(t, ctx, c)
	reply := call(t, ctx, c, "1", "new_chat", map[string]any{"text": "start", "model_id": "gpt-5"})
	if res, _ := reply["result"].(map[string]any); reply["ok"] != true || res["conversation"] != "a-new" {
		t.Fatalf("new chat: %v", reply)
	}
	wantEvents(t, r,
		harnessEvent{Harness: "command", Command: "glass.newAgent"},
		harnessEvent{Harness: "model", Composer: "draft-9", Model: "gpt-5"},
		harnessEvent{Harness: "dispose", Composer: "draft-9"},
		harnessEvent{Harness: "submit", Composer: "draft-9", Text: "start"},
	)
}

func TestBridgeScriptGlassBlankDraftRefuses(t *testing.T) {
	t.Parallel()
	r := runScript(t, "glass-blank-refuse")
	c := r.accept(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	authenticate(t, ctx, c)
	reply := call(t, ctx, c, "1", "new_chat", map[string]any{"text": "start", "model_id": "gpt-5"})
	if reply["error"] != "failed: could not set the model" {
		t.Fatalf("new chat: %v", reply)
	}
	wantEvents(t, r, harnessEvent{Harness: "command", Command: "glass.newAgent"})
}

// stringList is a JSON array of strings as the script returns one.
func stringList(t *testing.T, v any) []string {
	t.Helper()
	raw, ok := v.([]any)
	if !ok {
		t.Fatalf("not a list: %#v", v)
	}
	out := make([]string, len(raw))
	for i, item := range raw {
		s, ok := item.(string)
		if !ok {
			t.Fatalf("not a string: %#v", item)
		}
		out[i] = s
	}
	return out
}

// Glass lists each model's non-Max efforts and applies a chosen one. An
// empty effort still sends parameters []. The global parameter preferences
// are never written, a new chat with an effort included.
func TestBridgeScriptGlassEffort(t *testing.T) {
	t.Parallel()
	r := runScript(t, "glass")
	c := r.accept(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	authenticate(t, ctx, c)

	reply := call(t, ctx, c, "list", "models", map[string]any{"conversation": "a2"})
	res, _ := reply["result"].(map[string]any)
	models, _ := res["models"].([]any)
	cur, _ := res["current"].(map[string]any)
	if reply["ok"] != true || len(models) != 9 || cur["effort"] != "" {
		t.Fatalf("models: %v", reply)
	}
	byID := map[string]map[string]any{}
	for _, item := range models {
		m := item.(map[string]any)
		byID[m["id"].(string)] = m
	}
	if !slices.Equal(stringList(t, byID["grok-synth"]["efforts"]), []string{"low", "medium", "high", "xhigh"}) || byID["grok-synth"]["default_effort"] != "high" || byID["grok-synth"]["fast"] != true || byID["grok-synth"]["default_fast"] != true {
		t.Fatalf("grok-synth: %v", byID["grok-synth"])
	}
	if _, ok := byID["claude-synth"]["fast"]; ok {
		t.Fatalf("claude-synth Fast exists only on Max: %v", byID["claude-synth"])
	}
	if byID["composer-synth"]["fast"] != true || byID["composer-synth"]["default_fast"] != false {
		t.Fatalf("composer-synth: %v", byID["composer-synth"])
	}
	if !slices.Equal(stringList(t, byID["claude-synth"]["efforts"]), []string{"low", "medium", "high"}) || byID["claude-synth"]["default_effort"] != "medium" {
		t.Fatalf("claude-synth: %v", byID["claude-synth"])
	}
	for _, id := range []string{"default", "gpt-5", "composer-synth"} {
		if byID[id]["default_effort"] != "" || len(stringList(t, byID[id]["efforts"])) != 0 {
			t.Fatalf("%s should have no effort: %v", id, byID[id])
		}
	}

	for i, tc := range []struct {
		op   string
		args map[string]any
		want string
	}{
		{"submit", map[string]any{"text": "hi", "conversation": "a2", "model_id": "claude-synth", "effort": "xhigh"}, "refused: effort needs max"},
		{"submit", map[string]any{"text": "hi", "conversation": "a2", "model_id": "claude-synth", "effort": "max"}, "refused: effort needs max"},
		{"submit", map[string]any{"text": "hi", "conversation": "a2", "model_id": "gpt-5", "effort": "high"}, "refused: no effort choice"},
		{"submit", map[string]any{"text": "hi", "conversation": "a2", "model_id": "composer-synth", "effort": "low"}, "refused: no effort choice"},
		{"submit", map[string]any{"text": "hi", "conversation": "a2", "model_id": "grok-synth", "effort": "nope"}, "refused: unknown effort"},
		{"new_chat", map[string]any{"text": "start", "model_id": "claude-synth", "effort": "xhigh"}, "refused: effort needs max"},
	} {
		if reply := call(t, ctx, c, "r"+strconv.Itoa(i), tc.op, tc.args); reply["error"] != tc.want {
			t.Fatalf("%s %v: %v", tc.op, tc.args, reply)
		}
	}
	if ev := r.harnessEvents(); len(ev) != 0 {
		raw, _ := json.Marshal(ev)
		t.Fatalf("a refusal changed Cursor: %s", raw)
	}

	// empty effort is today's config: parameters [], and no preference write
	reply = call(t, ctx, c, "empty", "set_model", map[string]any{"conversation": "a2", "model_id": "grok-synth"})
	if reply["ok"] != true {
		t.Fatalf("set without effort: %v", reply)
	}
	listed := call(t, ctx, c, "listed", "models", map[string]any{"conversation": "a2"})["result"].(map[string]any)
	if cur, _ := listed["current"].(map[string]any); cur["model_id"] != "grok-synth" || cur["effort"] != "low" || cur["fast"] != false {
		t.Fatalf("effort falls back to preferences: %v", listed["current"])
	}

	reply = call(t, ctx, c, "high", "set_model", map[string]any{"conversation": "a2", "model_id": "grok-synth", "effort": "high"})
	if reply["ok"] != true {
		t.Fatalf("set high: %v", reply)
	}
	reply = call(t, ctx, c, "high-again", "set_model", map[string]any{"conversation": "a2", "model_id": "grok-synth", "effort": "high"})
	if reply["ok"] != true {
		t.Fatalf("set the same effort: %v", reply)
	}
	reply = call(t, ctx, c, "low", "set_model", map[string]any{"conversation": "a2", "model_id": "grok-synth", "effort": "low"})
	if reply["ok"] != true {
		t.Fatalf("set a different effort: %v", reply)
	}
	listed = call(t, ctx, c, "after-low", "models", map[string]any{"conversation": "a2"})["result"].(map[string]any)
	if cur, _ := listed["current"].(map[string]any); cur["effort"] != "low" {
		t.Fatalf("conversation effort: %v", listed["current"])
	}

	reply = call(t, ctx, c, "new", "new_chat", map[string]any{"text": "start", "model_id": "grok-synth", "effort": "xhigh"})
	if res, _ := reply["result"].(map[string]any); reply["ok"] != true || res["conversation"] != "a-new" {
		t.Fatalf("new chat with an effort: %v", reply)
	}
	reply = call(t, ctx, c, "send", "submit", map[string]any{"text": "go on", "conversation": "a1", "model_id": "grok-synth", "effort": "medium"})
	if reply["ok"] != true {
		t.Fatalf("submit with an effort: %v", reply)
	}

	const (
		highIn    = `[{"id":"context","value":"256k"},{"id":"fast","value":false},{"id":"reasoning_effort","value":"high"}]`
		highOut   = `[{"id":"context","value":"256k"},{"id":"reasoning_effort","value":"high"},{"id":"fast","value":true}]`
		lowIn     = `[{"id":"context","value":"256k"},{"id":"fast","value":false},{"id":"reasoning_effort","value":"low"}]`
		lowOut    = `[{"id":"context","value":"256k"},{"id":"reasoning_effort","value":"low"},{"id":"fast","value":false}]`
		xhighIn   = `[{"id":"context","value":"256k"},{"id":"fast","value":false},{"id":"reasoning_effort","value":"xhigh"}]`
		xhighOut  = `[{"id":"context","value":"256k"},{"id":"reasoning_effort","value":"xhigh"},{"id":"fast","value":false}]`
		mediumIn  = `[{"id":"context","value":"256k"},{"id":"fast","value":false},{"id":"reasoning_effort","value":"medium"}]`
		mediumOut = `[{"id":"context","value":"256k"},{"id":"reasoning_effort","value":"medium"},{"id":"fast","value":false}]`
	)
	wantEvents(t, r,
		harnessEvent{Harness: "model", Composer: "a2", Model: "grok-synth", Params: json.RawMessage(`[]`)},
		harnessEvent{Harness: "resolve", Model: "grok-synth", Params: json.RawMessage(highIn)},
		harnessEvent{Harness: "model", Composer: "a2", Model: "grok-synth", Params: json.RawMessage(highOut)},
		harnessEvent{Harness: "resolve", Model: "grok-synth", Params: json.RawMessage(highIn)},
		harnessEvent{Harness: "resolve", Model: "grok-synth", Params: json.RawMessage(lowIn)},
		harnessEvent{Harness: "model", Composer: "a2", Model: "grok-synth", Params: json.RawMessage(lowOut)},
		harnessEvent{Harness: "resolve", Model: "grok-synth", Params: json.RawMessage(xhighIn)},
		harnessEvent{Harness: "command", Command: "glass.newAgent"},
		harnessEvent{Harness: "model", Composer: "empty-state-draft", Model: "grok-synth", Params: json.RawMessage(xhighOut)},
		harnessEvent{Harness: "submit", Composer: "empty-state-draft", Text: "start"},
		harnessEvent{Harness: "resolve", Model: "grok-synth", Params: json.RawMessage(mediumIn)},
		harnessEvent{Harness: "agent-submit", Composer: "a1", Text: "go on", Model: "grok-synth", Params: json.RawMessage(mediumOut)},
		harnessEvent{Harness: "dispose", Composer: "a1"},
	)
}

// Fast is a switch on models that can turn it on without Max. Naming it
// replaces that parameter; leaving it out keeps the saved value. A value the
// non-Max variants cannot keep, or one that exists only on Max, is refused.
func TestBridgeScriptGlassFast(t *testing.T) {
	t.Parallel()
	r := runScript(t, "glass")
	c := r.accept(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	authenticate(t, ctx, c)

	reply := call(t, ctx, c, "fast-on", "set_model", map[string]any{"conversation": "a2", "model_id": "grok-synth", "effort": "high", "fast": true})
	if reply["ok"] != true {
		t.Fatalf("set fast: %v", reply)
	}
	reply = call(t, ctx, c, "fast-off", "set_model", map[string]any{"conversation": "a2", "model_id": "grok-synth", "effort": "high", "fast": false})
	if reply["error"] != "refused: fast not available at this effort" {
		t.Fatalf("fast off at high: %v", reply)
	}
	reply = call(t, ctx, c, "claude-fast", "set_model", map[string]any{"conversation": "a2", "model_id": "claude-synth", "fast": true})
	if reply["error"] != "refused: fast needs max" {
		t.Fatalf("claude fast: %v", reply)
	}
	reply = call(t, ctx, c, "composer-fast", "set_model", map[string]any{"conversation": "a2", "model_id": "composer-synth", "fast": true})
	if reply["ok"] != true {
		t.Fatalf("composer fast: %v", reply)
	}
	listed := call(t, ctx, c, "listed", "models", map[string]any{"conversation": "a2"})["result"].(map[string]any)
	if cur, _ := listed["current"].(map[string]any); cur["model_id"] != "composer-synth" || cur["fast"] != true {
		t.Fatalf("current fast: %v", listed["current"])
	}
	wantEvents(t, r,
		harnessEvent{Harness: "resolve", Model: "grok-synth", Params: json.RawMessage(`[{"id":"context","value":"256k"},{"id":"fast","value":true},{"id":"reasoning_effort","value":"high"}]`)},
		harnessEvent{Harness: "model", Composer: "a2", Model: "grok-synth", Params: json.RawMessage(`[{"id":"context","value":"256k"},{"id":"reasoning_effort","value":"high"},{"id":"fast","value":true}]`)},
		harnessEvent{Harness: "resolve", Model: "grok-synth", Params: json.RawMessage(`[{"id":"context","value":"256k"},{"id":"fast","value":false},{"id":"reasoning_effort","value":"high"}]`)},
		harnessEvent{Harness: "resolve", Model: "composer-synth", Params: json.RawMessage(`[{"id":"fast","value":true}]`)},
		harnessEvent{Harness: "model", Composer: "a2", Model: "composer-synth", Params: json.RawMessage(`[{"id":"fast","value":true}]`)},
	)
}

// Cursor writes Fast as the strings "true" and "false", and some models name
// the same switch speed ("fast" / "default"). Both are a Fast choice.
func TestBridgeScriptGlassFastWords(t *testing.T) {
	t.Parallel()
	r := runScript(t, "glass")
	c := r.accept(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	authenticate(t, ctx, c)

	reply := call(t, ctx, c, "list", "models", map[string]any{"conversation": "a2"})
	res, _ := reply["result"].(map[string]any)
	byID := map[string]map[string]any{}
	for _, item := range res["models"].([]any) {
		m := item.(map[string]any)
		byID[m["id"].(string)] = m
	}
	if byID["grok-text"]["fast"] != true || byID["grok-text"]["default_fast"] != true {
		t.Fatalf("grok-text: %v", byID["grok-text"])
	}
	if byID["grok-speed"]["fast"] != true || byID["grok-speed"]["default_fast"] != false {
		t.Fatalf("grok-speed: %v", byID["grok-speed"])
	}

	reply = call(t, ctx, c, "text-on", "set_model", map[string]any{"conversation": "a2", "model_id": "grok-text", "effort": "high", "fast": true})
	if reply["ok"] != true {
		t.Fatalf("string fast on: %v", reply)
	}
	reply = call(t, ctx, c, "text-off", "set_model", map[string]any{"conversation": "a2", "model_id": "grok-text", "effort": "high", "fast": false})
	if reply["ok"] != true {
		t.Fatalf("string fast off: %v", reply)
	}
	reply = call(t, ctx, c, "speed-on", "set_model", map[string]any{"conversation": "a2", "model_id": "grok-speed", "effort": "high", "fast": true})
	if reply["ok"] != true {
		t.Fatalf("speed fast on: %v", reply)
	}
	listed := call(t, ctx, c, "listed", "models", map[string]any{"conversation": "a2"})["result"].(map[string]any)
	if cur, _ := listed["current"].(map[string]any); cur["model_id"] != "grok-speed" || cur["fast"] != true || cur["effort"] != "high" {
		t.Fatalf("current speed: %v", listed["current"])
	}
	wantEvents(t, r,
		harnessEvent{Harness: "resolve", Model: "grok-text", Params: json.RawMessage(`[{"id":"fast","value":"true"},{"id":"reasoning_effort","value":"high"}]`)},
		harnessEvent{Harness: "model", Composer: "a2", Model: "grok-text", Params: json.RawMessage(`[{"id":"reasoning_effort","value":"high"},{"id":"fast","value":"true"}]`)},
		harnessEvent{Harness: "resolve", Model: "grok-text", Params: json.RawMessage(`[{"id":"fast","value":"false"},{"id":"reasoning_effort","value":"high"}]`)},
		harnessEvent{Harness: "model", Composer: "a2", Model: "grok-text", Params: json.RawMessage(`[{"id":"reasoning_effort","value":"high"},{"id":"fast","value":"false"}]`)},
		harnessEvent{Harness: "resolve", Model: "grok-speed", Params: json.RawMessage(`[{"id":"speed","value":"fast"},{"id":"reasoning_effort","value":"high"}]`)},
		harnessEvent{Harness: "model", Composer: "a2", Model: "grok-speed", Params: json.RawMessage(`[{"id":"reasoning_effort","value":"high"},{"id":"speed","value":"fast"}]`)},
	)
}

// A question an agent waits on goes out in the state; it is answered only
// whole and as asked, and holds the conversation (busy) until then.
func TestBridgeScriptGlassAsks(t *testing.T) {
	t.Parallel()
	r := runScript(t, "glass-ask")
	c := r.accept(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	authenticate(t, ctx, c)
	st := call(t, ctx, c, "1", "status", nil)["result"].(map[string]any)
	asks, _ := st["asks"].([]any)
	if len(asks) != 1 {
		t.Fatalf("asks: %v", st)
	}
	ask := asks[0].(map[string]any)
	qs, _ := ask["questions"].([]any)
	if ask["conversation"] != "a2" || ask["tool_call_id"] != "tc1" || ask["title"] != "Pick a plan" || len(qs) != 2 || qs[1].(map[string]any)["allow_multiple"] != true {
		t.Fatalf("ask: %v", ask)
	}
	if reply := call(t, ctx, c, "2", "submit", map[string]any{"text": "hi", "conversation": "a2"}); reply["error"] != "busy" {
		t.Fatalf("submit while a2 asks: %v", reply)
	}
	base := map[string]any{"conversation": "a2", "tool_call_id": "tc1"}
	with := func(kv map[string]any) map[string]any {
		out := map[string]any{}
		for k, v := range base {
			out[k] = v
		}
		for k, v := range kv {
			out[k] = v
		}
		return out
	}
	for i, tc := range []struct {
		args map[string]any
		want string
	}{
		{with(map[string]any{"answers": map[string]any{"q1": []string{"o1"}}}), "refused: unanswered"},
		{with(map[string]any{"answers": map[string]any{"q1": []string{"o1", "o2"}, "q2": []string{"m1"}}}), "refused: one answer only"},
		{with(map[string]any{"answers": map[string]any{"q1": []string{"o9"}, "q2": []string{"m1"}}}), "refused: unknown option"},
		{with(map[string]any{"answers": map[string]any{"q1": []string{"o1"}, "q2": []string{"m1"}, "q9": []string{"x"}}}), "refused: unknown question"},
		{with(map[string]any{"answers": map[string]any{"q1": []string{"o1"}, "q2": []string{"m1"}}, "other": map[string]any{"q1": "my way"}}), "refused: one answer only"},
		{map[string]any{"conversation": "a1", "tool_call_id": "tc1", "skip": true}, "gone"},
		{map[string]any{"conversation": "a2", "tool_call_id": "tc9", "skip": true}, "gone"},
	} {
		if reply := call(t, ctx, c, "r"+strconv.Itoa(i), "answer_question", tc.args); reply["error"] != tc.want {
			t.Fatalf("answer %v: %v", tc.args, reply)
		}
	}
	reply := call(t, ctx, c, "3", "answer_question", with(map[string]any{
		"answers": map[string]any{"q1": []string{"o2"}, "q2": []string{"m1", "m3"}},
		"other":   map[string]any{"q2": "and D"},
	}))
	if reply["ok"] != true {
		t.Fatalf("answer: %v", reply)
	}
	if reply := call(t, ctx, c, "3b", "submit", map[string]any{"text": "hi", "conversation": "a2"}); reply["error"] != "busy" {
		t.Fatalf("submit right after answer: %v", reply)
	}
	if reply := call(t, ctx, c, "4", "answer_question", with(map[string]any{"skip": true})); reply["error"] != "gone" {
		t.Fatalf("answer twice: %v", reply)
	}
	st = call(t, ctx, c, "5", "status", nil)["result"].(map[string]any)
	if _, ok := st["asks"]; ok {
		t.Fatalf("answered ask still reported: %v", st)
	}
	wantEvents(t, r, harnessEvent{
		Harness:  "answer",
		Composer: "a2",
		State:    json.RawMessage(`{"selections":{"q1":["o2"],"q2":["m1","m3","__freeform_other__"]},"texts":{"q2":"and D"}}`),
	})

	r = runScript(t, "glass-ask")
	c = r.accept(t)
	authenticate(t, ctx, c)
	if reply := call(t, ctx, c, "1", "answer_question", with(map[string]any{"skip": true})); reply["ok"] != true {
		t.Fatalf("skip: %v", reply)
	}
	if reply := call(t, ctx, c, "1b", "submit", map[string]any{"text": "hi", "conversation": "a2"}); reply["error"] != "busy" {
		t.Fatalf("submit right after skip: %v", reply)
	}
	wantEvents(t, r, harnessEvent{Harness: "skip", Composer: "a2"})
	if reply := call(t, ctx, c, "1n", "submit", map[string]any{"text": "hi", "conversation": "a2", "now": true}); reply["error"] != "busy" {
		t.Fatalf("now-submit right after skip: %v", reply)
	}
	if reply := call(t, ctx, c, "1a", "submit", map[string]any{"text": "hi", "conversation": "a1"}); reply["ok"] != true {
		t.Fatalf("submit on another conversation after skip: %v", reply)
	}
}

// After an accepted answer the form is gone and the composer is not yet
// generating: submit stays busy until the window has seen it generating
// (and then until that turn ends).
func TestBridgeScriptSubmitStaysBusyAfterAsk(t *testing.T) {
	t.Parallel()
	r := runScript(t, "glass-ask")
	c := r.accept(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	authenticate(t, ctx, c)
	base := map[string]any{"conversation": "a2", "tool_call_id": "tc1"}
	with := func(kv map[string]any) map[string]any {
		out := map[string]any{}
		for k, v := range base {
			out[k] = v
		}
		for k, v := range kv {
			out[k] = v
		}
		return out
	}
	if reply := call(t, ctx, c, "1", "answer_question", with(map[string]any{
		"answers": map[string]any{"q1": []string{"o2"}, "q2": []string{"m1"}},
	})); reply["ok"] != true {
		t.Fatalf("answer: %v", reply)
	}
	if reply := call(t, ctx, c, "2", "submit", map[string]any{"text": "hi", "conversation": "a2"}); reply["error"] != "busy" {
		t.Fatalf("submit before generating: %v", reply)
	}
	if reply := call(t, ctx, c, "2n", "submit", map[string]any{"text": "hi", "conversation": "a2", "now": true}); reply["error"] != "busy" {
		t.Fatalf("now-submit during hold: %v", reply)
	}
	if reply := call(t, ctx, c, "2a", "submit", map[string]any{"text": "hi", "conversation": "a1"}); reply["ok"] != true {
		t.Fatalf("submit on another conversation during hold: %v", reply)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		reply := call(t, ctx, c, "w", "submit", map[string]any{"text": "hi", "conversation": "a2"})
		if reply["ok"] == true {
			break
		}
		if reply["error"] != "busy" {
			t.Fatalf("submit while holding: %v", reply)
		}
		if time.Now().After(deadline) {
			t.Fatalf("submit still busy after generating should have ended: %v", reply)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// A probe reports what a selector finds and the React props above it:
// names, booleans, ids, short enums; text only as its type.
func TestBridgeScriptProbe(t *testing.T) {
	t.Parallel()
	r := runScript(t, "picker")
	c := r.accept(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	authenticate(t, ctx, c)
	trigger := ".ui-model-picker__trigger, .ui-model-picker__trigger-text, .vscode-model-picker__trigger-text"
	reply := call(t, ctx, c, "1", "inspect", map[string]any{"selector": trigger, "fiber": 3})
	raw, _ := json.Marshal(reply["result"])
	var res struct {
		Count int `json:"count"`
		Nodes []struct {
			Fiber []struct {
				Props       map[string]any      `json:"props"`
				Value       map[string]any      `json:"value"`
				ValueObject map[string]any      `json:"value_objects"`
				Methods     map[string][]string `json:"methods"`
			} `json:"fiber"`
		} `json:"nodes"`
	}
	if err := json.Unmarshal(raw, &res); err != nil || reply["ok"] != true || res.Count != 1 || len(res.Nodes) != 1 || len(res.Nodes[0].Fiber) != 2 {
		t.Fatalf("probe: %s (%v)", raw, err)
	}
	props, provider := res.Nodes[0].Fiber[0].Props, res.Nodes[0].Fiber[1]
	for k, want := range map[string]any{
		"composerId": "0746307f-2c9d-4e37-911d-0debe9a1e730", "isRunning": false, "variant": "primary",
		"label": "<string>", "title": "<string>", "hint": "<string>", "mode": "<undefined>", "agents": "<object>", "gone": "<throws>", "byPath": "<object>",
	} {
		if props[k] != want {
			t.Fatalf("probe props %s = %v, want %v: %s", k, props[k], want, raw)
		}
	}
	if got := res.Nodes[0].Fiber[0].Methods["agents"]; !slices.Equal(got, []string{"open", "send"}) {
		t.Fatalf("probe methods: %s", raw)
	}
	state, _ := provider.ValueObject["state"].([]any)
	if provider.Value["models"] != "<array 4>" || provider.Value["selectModel"] != "<function>" || !slices.Contains(state, any("selections")) ||
		provider.ValueObject["byPath"] != "<map 3>" || provider.Value["history"] != "<throws>" {
		t.Fatalf("probe provider: %s", raw)
	}
	for _, text := range []string{"secret", "login", "GPT-5", "hunter2", "Users", "中文"} {
		if strings.Contains(string(raw), text) {
			t.Fatalf("probe leaks %q: %s", text, raw)
		}
	}
	if reply := call(t, ctx, c, "2", "inspect", map[string]any{"selector": "[[["}); reply["ok"] != false || reply["error"] != "bad selector" {
		t.Fatalf("a bad selector: %v", reply)
	}
	wantEvents(t, r)
}

// reload asks Cursor's main process to reload the window, after answering,
// and refuses every op from then on; never while a conversation is
// generating.
func TestBridgeScriptReload(t *testing.T) {
	t.Parallel()
	r := runScript(t, "picker")
	c := r.accept(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	authenticate(t, ctx, c)
	if reply := call(t, ctx, c, "1", "reload", nil); reply["ok"] != true {
		t.Fatalf("reload: %v", reply)
	}
	if reply := call(t, ctx, c, "2", "models", nil); reply["ok"] != false || reply["error"] != "busy" {
		t.Fatalf("an op after the reload: %v, want busy", reply)
	}
	wantEvents(t, r, harnessEvent{Harness: "ipc", Channel: "vscode:reloadWindow"})

	r = runScript(t, "picker-generating")
	c = r.accept(t)
	authenticate(t, ctx, c)
	if reply := call(t, ctx, c, "1", "reload", nil); reply["ok"] != false || reply["error"] != "busy" {
		t.Fatalf("reload while generating: %v, want busy", reply)
	}
	wantEvents(t, r)
}

func TestBridgeScriptModelsWhileGenerating(t *testing.T) {
	t.Parallel()
	r := runScript(t, "picker-generating")
	c := r.accept(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	authenticate(t, ctx, c)
	if reply := call(t, ctx, c, "1", "models", nil); reply["ok"] != true {
		t.Fatalf("models while generating: %v", reply)
	}
	if reply := call(t, ctx, c, "2", "set_model", map[string]string{"model_id": "default"}); reply["ok"] != false || reply["error"] != "busy" {
		t.Fatalf("set_model while generating: %v, want busy", reply)
	}
	wantEvents(t, r)
}

func TestBridgeScriptPickerButtonAndLabelAndNewComposer(t *testing.T) {
	t.Parallel()
	for _, dom := range []string{"picker-both", "picker-wrap"} {
		t.Run(dom, func(t *testing.T) {
			r := runScript(t, dom)
			c := r.accept(t)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			authenticate(t, ctx, c)
			reply := call(t, ctx, c, "1", "set_model", map[string]string{"model_id": "default"})
			if result, _ := reply["result"].(map[string]any); reply["ok"] != true || result["model_id"] != "default" {
				t.Fatalf("%s: %v", dom, reply)
			}
			wantEvents(t, r, harnessEvent{Harness: "pick", Model: "auto"})
		})
	}
}

func TestBridgeScriptImplicitMutationsNeedFocus(t *testing.T) {
	t.Parallel()
	r := runScript(t, "picker-unfocused")
	c := r.accept(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	authenticate(t, ctx, c)
	for _, op := range []string{"send", "set_model"} {
		reply := call(t, ctx, c, op, op, map[string]string{"model_id": "default", "text": "hello"})
		if reply["error"] != "not-focused" {
			t.Fatalf("%s: %v", op, reply)
		}
	}
	for _, op := range []string{"send", "click"} {
		reply := call(t, ctx, c, "guard-"+op, op, map[string]any{"conversation": "c1", "text": "hello", "card_id": "card", "label": "Accept", "require_focus": true})
		if reply["error"] != "not-focused" {
			t.Fatalf("guarded %s: %v", op, reply)
		}
	}
	wantEvents(t, r)
}

func TestBridgeScriptGlassCreationGraceAndThrownCommand(t *testing.T) {
	t.Parallel()
	for _, dom := range []string{"glass-create-grace", "glass-new-throws"} {
		t.Run(dom, func(t *testing.T) {
			r := runScript(t, dom)
			c := r.accept(t)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			authenticate(t, ctx, c)
			reply := call(t, ctx, c, "new", "new_chat", map[string]string{"text": "start"})
			if dom == "glass-new-throws" {
				if reply["ok"] != false {
					t.Fatalf("throw: %v", reply)
				}
			} else {
				if result, _ := reply["result"].(map[string]any); reply["ok"] != true || result["conversation"] != "" {
					t.Fatalf("missing new id: %v", reply)
				}
				if reply := call(t, ctx, c, "held", "open_conversation", map[string]string{"id": "a2"}); reply["error"] != "creating" {
					t.Fatalf("grace not held: %v", reply)
				}
				time.Sleep(400 * time.Millisecond)
			}
			if reply := call(t, ctx, c, "open", "open_conversation", map[string]string{"id": "a2"}); reply["ok"] != true {
				t.Fatalf("creation guard not cleared: %v", reply)
			}
		})
	}
}

// A standalone dialog keeps its whole explanation up to 4000 characters; a
// card in or around an editor or messages is still reported (approvals and
// error cards sit in the message list), marked private and cut at 600 as before.
func TestBridgeScriptCardTextBoundsAndPrivateMark(t *testing.T) {
	t.Parallel()
	for _, dom := range []string{"glass-long-card", "glass-huge-card", "glass-private-card", "glass-message-card", "glass-many-cards", "glass-same-prefix", "glass-many-buttons", "glass-terms-then-many"} {
		t.Run(dom, func(t *testing.T) {
			r := runScript(t, dom)
			c := r.accept(t)
			c.SetReadLimit(1 << 20) // the node's limit for a bridge frame
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			authenticate(t, ctx, c)
			reply := call(t, ctx, c, "1", "status", nil)
			result := reply["result"].(map[string]any)
			cards, _ := result["cards"].([]any)
			incomplete, _ := result["cards_incomplete"].(bool)
			if want := dom == "glass-many-cards"; incomplete != want {
				t.Fatalf("cards_incomplete = %v, want %v", incomplete, want)
			}
			switch dom {
			case "glass-many-cards":
				// 80 escaped-heavy cards: the count and the JSON budget both
				// hold, and the report says it left cards out.
				raw, _ := json.Marshal(cards)
				if len(cards) == 0 || len(cards) > 64 || len(raw) > 768*1024 {
					t.Fatalf("report not bounded: %d cards, %d bytes", len(cards), len(raw))
				}
				return
			case "glass-same-prefix":
				// Two approvals equal for their first 4000 characters keep two
				// ids, and a click on the second lands on the second.
				if len(cards) != 2 || cards[0].(map[string]any)["id"] == cards[1].(map[string]any)["id"] {
					t.Fatalf("cut cards share an id: %v", cards)
				}
				if reply := call(t, ctx, c, "2", "click", map[string]any{"card_id": cards[1].(map[string]any)["id"], "label": "Accept"}); reply["ok"] != true {
					t.Fatalf("click: %v", reply)
				}
				wantEvents(t, r, harnessEvent{Harness: "click", Label: "Accept", Text: "card 1"})
				return
			case "glass-terms-then-many":
				// The card is reported alone; once cards in front of it use up
				// the budget the report leaves it out, and a click by its id
				// still finds it.
				if len(cards) != 1 {
					t.Fatalf("cards %v", reply)
				}
				id := cards[0].(map[string]any)["id"]
				time.Sleep(2 * time.Second)
				later := call(t, ctx, c, "2", "status", nil)["result"].(map[string]any)
				for _, k := range later["cards"].([]any) {
					if k.(map[string]any)["id"] == id {
						t.Fatalf("the card is still in the cut report: %v", later)
					}
				}
				if later["cards_incomplete"] != true {
					t.Fatalf("cut report not marked: %v", later["cards_incomplete"])
				}
				if reply := call(t, ctx, c, "3", "click", map[string]any{"card_id": id, "label": "Accept"}); reply["ok"] != true {
					t.Fatalf("click: %v", reply)
				}
				wantEvents(t, r, harnessEvent{Harness: "click", Label: "Accept", Text: "card 11"})
				return
			case "glass-many-buttons":
				// Every distinct label of a box goes out, however many buttons
				// repeat one; the last button still takes its click.
				if len(cards) != 1 {
					t.Fatalf("cards %v", reply)
				}
				card := cards[0].(map[string]any)
				if buttons, _ := card["buttons"].([]any); len(buttons) != 2 || buttons[0] != "Accept" || buttons[1] != "Run" {
					t.Fatalf("labels: %v", card["buttons"])
				}
				if reply := call(t, ctx, c, "2", "click", map[string]any{"card_id": card["id"], "label": "Run"}); reply["ok"] != true {
					t.Fatalf("click: %v", reply)
				}
				wantEvents(t, r, harnessEvent{Harness: "click", Label: "Run", Text: "button 19"})
				return
			}
			if len(cards) != 1 {
				t.Fatalf("cards %v", reply)
			}
			card := cards[0].(map[string]any)
			text, _ := card["text"].(string)
			private, _ := card["private"].(bool)
			truncated, _ := card["truncated"].(bool)
			switch dom {
			case "glass-long-card":
				if private || truncated || len(text) < 1000 || !strings.HasSuffix(text, "END OF TERMS") {
					t.Fatalf("sample cut short or marked: private=%v truncated=%v %s", private, truncated, text)
				}
			case "glass-huge-card":
				if private || !truncated || len([]rune(text)) != 4000 {
					t.Fatalf("huge card not bounded: private=%v truncated=%v len=%d", private, truncated, len([]rune(text)))
				}
			default:
				if !private || !truncated || len([]rune(text)) > 600 {
					t.Fatalf("private card not marked and bounded: private=%v truncated=%v len=%d", private, truncated, len([]rune(text)))
				}
			}
		})
	}
}

// runningRun is one entry of a state report's running list.
type runningRun struct {
	Conversation string `json:"conversation"`
	Tool         *struct {
		Name string            `json:"name"`
		Args map[string]string `json:"args"`
	} `json:"tool"`
}

// stateFrame waits for the next state report and returns it raw.
func stateFrame(t *testing.T, ctx context.Context, c *websocket.Conn) []byte {
	t.Helper()
	for {
		_, raw, err := c.Read(ctx)
		if err != nil {
			t.Fatalf("waiting for a state report: %v", err)
		}
		var m struct {
			Op string `json:"op"`
		}
		if json.Unmarshal(raw, &m) == nil && m.Op == "state" {
			return raw
		}
	}
}

// running decodes the running list of a state report; ok is false when the
// report leaves it out.
func running(t *testing.T, raw []byte) (runs []runningRun, incomplete, ok bool) {
	t.Helper()
	var m struct {
		Data struct {
			Running    *[]runningRun `json:"running"`
			Incomplete bool          `json:"running_incomplete"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("state report %s: %v", raw, err)
	}
	if m.Data.Running == nil {
		return nil, m.Data.Incomplete, false
	}
	return *m.Data.Running, m.Data.Incomplete, true
}

// A state report names every conversation Cursor runs in the window, in
// front or not, drafts aside, in id order, and for each the tool call in
// progress: its name and, of its arguments, only the ones the node's
// summary reads (a shell call's description among them, the parameters'
// commandDescription where the call has none, cut at 300), never its
// output or a file's content. The status answer says the same.
// A report goes out again only when something changed, however Cursor
// orders its list.
func TestBridgeScriptReportsWhatRuns(t *testing.T) {
	t.Parallel()
	c := runScript(t, "glass-running").accept(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	authenticate(t, ctx, c)
	raw := stateFrame(t, ctx, c)
	runs, incomplete, ok := running(t, raw)
	if !ok || incomplete {
		t.Fatalf("running %v incomplete %v in %s", ok, incomplete, raw)
	}
	type want struct {
		conv, tool string
		args       map[string]string
	}
	wants := []want{
		{"a2", "run_terminal_command_v2", map[string]string{"description": "Build abc1234 for three platforms", "command": "go build ./... && scp tether relay-demo:"}},
		{"a3", "", nil},
		{"a5", "edit_file_v2", map[string]string{"path": ("/w/" + strings.Repeat("p", 397))[:300]}},
		{"a6", "", nil},
		{"a7", "glob_file_search", map[string]string{"globPattern": "**/*.go"}},
		{"a8", "run_terminal_command_v2", map[string]string{"commandDescription": "Tidy the relay's logs", "command": "journalctl --vacuum-time=7d"}},
	}
	if len(runs) != len(wants) {
		t.Fatalf("running %+v, want %d conversations", runs, len(wants))
	}
	for i, w := range wants {
		r := runs[i]
		name := ""
		var args map[string]string
		if r.Tool != nil {
			name, args = r.Tool.Name, r.Tool.Args
		}
		if r.Conversation != w.conv || name != w.tool || !reflect.DeepEqual(args, w.args) {
			t.Fatalf("running[%d] %s %q %v, want %s %q %v", i, r.Conversation, name, args, w.conv, w.tool, w.args)
		}
	}
	for _, leak := range []string{"SYNTHETIC-TOOL-OUTPUT", "SYNTHETIC-FILE-CONTENT", "/w/proj", "workingDirectory", "draft-7", "skip this id", "draft queued", "qi-draft"} {
		if strings.Contains(string(raw), leak) {
			t.Fatalf("the report carries %q: %s", leak, raw)
		}
	}
	// the terminals: a4's server, idle as a4 is; not the one that ended,
	// nor a6's task left running in the background
	var terms struct {
		Data struct {
			Terminals  *[]map[string]any `json:"terminals"`
			Incomplete bool              `json:"terminals_incomplete"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &terms); err != nil || terms.Data.Terminals == nil || terms.Data.Incomplete {
		t.Fatalf("terminals in %s: %v", raw, err)
	}
	wantTerms := []map[string]any{{
		"conversation": "a4",
		"id":           "tc-serve",
		"args":         map[string]any{"commandDescription": "Run the node locally", "command": "go run ./cmd/tether node"},
		"started_at":   float64(time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC).UnixMilli()),
	}}
	if !reflect.DeepEqual(*terms.Data.Terminals, wantTerms) {
		t.Fatalf("terminals %v, want %v", *terms.Data.Terminals, wantTerms)
	}
	var queued struct {
		Data struct {
			Queued     *[]map[string]any `json:"queued"`
			Incomplete bool              `json:"queued_incomplete"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &queued); err != nil || queued.Data.Queued == nil || queued.Data.Incomplete {
		t.Fatalf("queued in %s: %v", raw, err)
	}
	wantQueued := []map[string]any{
		{"conversation": "a4", "id": "qi-a4", "text": "queued locally", "model": "gpt-5"},
		{"conversation": "a4", "id": "qi-long", "text": strings.Repeat("x", 300)},
		{"conversation": "a4", "id": "qi-obj", "text": "obj model"},
	}
	if !reflect.DeepEqual(*queued.Data.Queued, wantQueued) {
		t.Fatalf("queued %v, want %v", *queued.Data.Queued, wantQueued)
	}
	reply := call(t, ctx, c, "1", "status", nil)
	answer, _ := json.Marshal(map[string]any{"data": reply["result"]})
	if got, _, ok := running(t, answer); reply["ok"] != true || !ok || !reflect.DeepEqual(got, runs) {
		t.Fatalf("status %v", reply)
	}
	raw = stateFrame(t, ctx, c) // the report every answered op is followed by
	// nothing changes: no report before the keepalive, 1.5 s after the last
	// (a read whose context ends closes the socket: a reader of its own)
	reports := make(chan []byte, 8)
	go func() {
		for {
			_, frame, err := c.Read(ctx)
			if err != nil {
				return
			}
			if strings.Contains(string(frame), `"op":"state"`) {
				reports <- frame
			}
		}
	}()
	select {
	case again := <-reports:
		t.Fatalf("a report again with nothing changed:\n%s\nafter\n%s", again, raw)
	case <-time.After(1200 * time.Millisecond):
	}
}

// Past 32 conversations that run, a report names the first 32 and says it
// left some out.
func TestBridgeScriptCapsWhatRuns(t *testing.T) {
	t.Parallel()
	c := runScript(t, "glass-running-many").accept(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	authenticate(t, ctx, c)
	raw := stateFrame(t, ctx, c)
	runs, incomplete, ok := running(t, raw)
	if !ok || !incomplete || len(runs) != 32 || runs[0].Conversation != "c00" || runs[31].Conversation != "c31" {
		t.Fatalf("running %d (ok %v, incomplete %v): %s", len(runs), ok, incomplete, raw)
	}
}

// Past 32 of Cursor's own queued messages, a report names the first 32 and
// says it left some out; a ninth in one conversation is dropped too.
func TestBridgeScriptCapsQueued(t *testing.T) {
	t.Parallel()
	c := runScript(t, "glass-queued-many").accept(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	authenticate(t, ctx, c)
	raw := stateFrame(t, ctx, c)
	var queued struct {
		Data struct {
			Queued     *[]map[string]any `json:"queued"`
			Incomplete bool              `json:"queued_incomplete"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &queued); err != nil || queued.Data.Queued == nil || !queued.Data.Incomplete || len(*queued.Data.Queued) != 32 {
		t.Fatalf("queued in %s: %v", raw, err)
	}
	first, last := (*queued.Data.Queued)[0], (*queued.Data.Queued)[31]
	if first["conversation"] != "q0" || first["id"] != "q0-0" || last["conversation"] != "q3" || last["id"] != "q3-7" {
		t.Fatalf("queued bounds %v … %v", first, last)
	}
}

// sidebarOf decodes the sidebar of a state report; ok is false when the
// report leaves it out.
func sidebarOf(t *testing.T, raw []byte) (sidebar map[string]string, incomplete, ok bool) {
	t.Helper()
	var m struct {
		Data struct {
			Sidebar    *map[string]string `json:"sidebar"`
			Incomplete bool               `json:"sidebar_incomplete"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("state report %s: %v", raw, err)
	}
	if m.Data.Sidebar == nil {
		return nil, m.Data.Incomplete, false
	}
	return *m.Data.Sidebar, m.Data.Incomplete, true
}

// A report says what the agent window's sidebar shows for each of this
// computer's agents: running, attention, error, or unread (done and not
// looked at); a read one, drafts, archived agents, subagents, other sources
// and ids that are none are left out, and no name goes. A header turning
// unread reports again soon. mark_read reads the blue dot away as selecting
// the agent does, and leaves one that is read alone.
func TestBridgeScriptReportsTheSidebar(t *testing.T) {
	t.Parallel()
	r := runScript(t, "glass-sidebar")
	c := r.accept(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	authenticate(t, ctx, c)
	raw := stateFrame(t, ctx, c)
	sb, incomplete, ok := sidebarOf(t, raw)
	want := map[string]string{"a1": "unread", "a2": "running", "a3": "attention", "a4": "error"}
	if !ok || incomplete || !reflect.DeepEqual(sb, want) {
		t.Fatalf("sidebar %v (incomplete %v, ok %v) in %s, want %v", sb, incomplete, ok, raw, want)
	}
	if strings.Contains(string(raw), "SYNTHETIC-AGENT-NAME") {
		t.Fatalf("the report carries an agent's name: %s", raw)
	}
	for {
		sb, _, _ = sidebarOf(t, stateFrame(t, ctx, c))
		if sb["a2"] == "unread" {
			break
		}
	}
	for _, tc := range []struct{ id, want string }{{"draft-3", "not-found"}, {"a9", "not-found"}, {"bad id", "not-found"}} {
		reply := call(t, ctx, c, "x-"+tc.id, "mark_read", map[string]string{"conversation": tc.id})
		if reply["ok"] != false || reply["error"] != tc.want {
			t.Fatalf("mark_read %s: %v, want %s", tc.id, reply, tc.want)
		}
	}
	reply := call(t, ctx, c, "1", "mark_read", map[string]string{"conversation": "a5"})
	if res, _ := reply["result"].(map[string]any); reply["ok"] != true || res["read"] != false {
		t.Fatalf("mark_read a5: %v, want ok and nothing to read", reply)
	}
	reply = call(t, ctx, c, "2", "mark_read", map[string]string{"conversation": "a1"})
	if res, _ := reply["result"].(map[string]any); reply["ok"] != true || res["read"] != true {
		t.Fatalf("mark_read a1: %v, want read", reply)
	}
	wantEvents(t, r, harnessEvent{Harness: "mark-read", Composer: "a1"})
	for {
		sb, _, _ = sidebarOf(t, stateFrame(t, ctx, c))
		if _, still := sb["a1"]; !still {
			break
		}
	}
	reply = call(t, ctx, c, "3", "status", nil)
	st, _ := reply["result"].(map[string]any)
	if got, _ := st["sidebar"].(map[string]any); got["a2"] != "unread" || got["a1"] != nil {
		t.Fatalf("status sidebar %v, want a2 unread and a1 read", st["sidebar"])
	}
}

// A window with more agents marked than a report carries says it cut the
// list; one whose services have no agent list, or a classic window, leaves
// the sidebar out, and mark_read there is unsupported.
func TestBridgeScriptSidebarBounds(t *testing.T) {
	t.Parallel()
	t.Run("many", func(t *testing.T) {
		t.Parallel()
		c := runScript(t, "glass-sidebar-many").accept(t)
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		authenticate(t, ctx, c)
		sb, incomplete, ok := sidebarOf(t, stateFrame(t, ctx, c))
		if !ok || !incomplete || len(sb) != 128 || sb["u000"] != "unread" || sb["u127"] != "unread" || sb["u128"] != "" {
			t.Fatalf("sidebar of %d (incomplete %v, ok %v), want the first 128 by id and incomplete", len(sb), incomplete, ok)
		}
	})
	for _, dom := range []string{"glass", "composer"} {
		t.Run(dom, func(t *testing.T) {
			t.Parallel()
			c := runScript(t, dom).accept(t)
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			authenticate(t, ctx, c)
			raw := stateFrame(t, ctx, c)
			if _, _, ok := sidebarOf(t, raw); ok {
				t.Fatalf("a window that cannot say reports a sidebar: %s", raw)
			}
			reply := call(t, ctx, c, "1", "mark_read", map[string]string{"conversation": "a1"})
			if reply["ok"] != false || reply["error"] != "unsupported" {
				t.Fatalf("mark_read: %v, want unsupported", reply)
			}
		})
	}
}

// Where Cursor's services cannot say what runs (the loaded list throws, a
// classic window without them) the report leaves the list out rather than
// say nothing runs; the rest of the report stands.
func TestBridgeScriptLeavesOutWhatItCannotRead(t *testing.T) {
	t.Parallel()
	for dom, check := range map[string]func(st map[string]any) bool{
		"glass-running-unreadable": func(st map[string]any) bool { return st["glass_ready"] == true && st["active_conversation"] == "a1" },
		"composer":                 func(st map[string]any) bool { return st["active_conversation"] == "c1" && st["generating"] == true },
	} {
		t.Run(dom, func(t *testing.T) {
			t.Parallel()
			c := runScript(t, dom).accept(t)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			authenticate(t, ctx, c)
			raw := stateFrame(t, ctx, c)
			if _, _, ok := running(t, raw); ok {
				t.Fatalf("a report says what runs where it cannot read it: %s", raw)
			}
			reply := call(t, ctx, c, "1", "status", nil)
			st, _ := reply["result"].(map[string]any)
			_, stops := st["stopped"]
			_, statuses := st["statuses"]
			_, queued := st["queued"]
			if _, said := st["running"]; said || stops || statuses || queued || !check(st) {
				t.Fatalf("status %v", reply)
			}
		})
	}
}

// queue_remove drops a Cursor-own item the agent still holds, answers gone
// when it does not, and always disposes the handle; a classic window is
// not-found.
func TestBridgeScriptRemovesQueued(t *testing.T) {
	t.Parallel()
	r := runScript(t, "glass-running")
	c := r.accept(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	authenticate(t, ctx, c)
	_ = stateFrame(t, ctx, c)
	ok := call(t, ctx, c, "1", "queue_remove", map[string]any{"conversation": "a4", "item_id": "qi-a4"})
	if res, _ := ok["result"].(map[string]any); ok["ok"] != true || res["ok"] != true {
		t.Fatalf("remove: %v", ok)
	}
	if reply := call(t, ctx, c, "2", "queue_remove", map[string]any{"conversation": "a4", "item_id": "qi-gone"}); reply["error"] != "gone" {
		t.Fatalf("gone: %v", reply)
	}
	if reply := call(t, ctx, c, "3", "queue_remove", map[string]any{"conversation": "a4", "item_id": "qi bad"}); reply["error"] != "gone" {
		t.Fatalf("bad id: %v", reply)
	}
	if reply := call(t, ctx, c, "4", "queue_remove", map[string]any{"conversation": "draft-7", "item_id": "qi-draft"}); reply["error"] != "not-found" {
		t.Fatalf("draft: %v", reply)
	}
	wantEvents(t, r,
		harnessEvent{Harness: "queue-remove", Composer: "a4", ID: "qi-a4"},
		harnessEvent{Harness: "dispose", Composer: "a4"},
		harnessEvent{Harness: "dispose", Composer: "a4"},
	)

	t.Run("classic", func(t *testing.T) {
		t.Parallel()
		c := runScript(t, "composer").accept(t)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		authenticate(t, ctx, c)
		if reply := call(t, ctx, c, "1", "queue_remove", map[string]any{"conversation": "c1", "item_id": "qi-1"}); reply["error"] != "not-found" {
			t.Fatalf("classic: %v", reply)
		}
	})
}

// A Glass window whose agents have no queue methods (an older Cursor) leaves
// queued out of the report and answers unsupported, without throwing.
func TestBridgeScriptQueueAPIMissing(t *testing.T) {
	t.Parallel()
	c := runScript(t, "glass-no-queue-api").accept(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	authenticate(t, ctx, c)
	raw := stateFrame(t, ctx, c)
	var queued struct {
		Data struct {
			Queued *[]map[string]any `json:"queued"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &queued); err != nil || queued.Data.Queued != nil {
		t.Fatalf("queued in %s: %v", raw, err)
	}
	if reply := call(t, ctx, c, "1", "queue_remove", map[string]any{"conversation": "a1", "item_id": "qi-1"}); reply["error"] != "unsupported" {
		t.Fatalf("remove: %v", reply)
	}
}

// stoppedEntry is one entry of a state report's stopped list.
type stoppedEntry struct {
	Conversation string `json:"conversation"`
	Status       string `json:"status"`
	AbortReason  string `json:"abort_reason"`
	Shape        string `json:"shape"`
	Steps        int    `json:"steps"`
	LastAt       int64  `json:"last_at"`
	Background   bool   `json:"background"`
	Error        *struct {
		Kind          *int     `json:"kind"`
		Code          string   `json:"code"`
		Retryable     bool     `json:"retryable"`
		ResumeOnRetry bool     `json:"resume_on_retry"`
		Buttons       []string `json:"buttons"`
		PutBack       bool     `json:"put_back"`
		Detail        string   `json:"detail"`
		Restored      string   `json:"restored"`
	} `json:"error"`
}

// stopped decodes the stopped list and the statuses of a state report (or
// of a status answer wrapped as {"data": ...}); ok is false when the
// report leaves them out.
func stopped(t *testing.T, raw []byte) (list []stoppedEntry, statuses map[string]string, ok bool) {
	t.Helper()
	var m struct {
		Data struct {
			Stopped  *[]stoppedEntry   `json:"stopped"`
			Statuses map[string]string `json:"statuses"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("state report %s: %v", raw, err)
	}
	if m.Data.Stopped == nil {
		return nil, m.Data.Statuses, false
	}
	return *m.Data.Stopped, m.Data.Statuses, true
}

// An agent window reports the loaded conversations that stood on a stop,
// newest first. The report carries no message body. A put-back also carries
// the draft Cursor put back into the composer. An error Cursor keeps (its kind, the
// transport's code, whether Cursor retries or resumes it, its buttons' ids;
// put_back where the failed message went back into the input box), the
// background task's failed wake-up, a turn whose last step is a tool call,
// thinking or nothing after the user's message (midturn), and a user's
// message with nothing after it (unanswered); one with a task still running
// in the background says so. A stop by hand is listed as shape hand, with
// the composer draft when Cursor left one. Left out: drafts, subagents,
// what runs, what waits on an approval, closing answers (one with a notice
// Cursor offers no resume for, such as a model switch, among them), stops
// older than two hours. The statuses name every loaded conversation but drafts.
func TestBridgeScriptReportsWhatStopped(t *testing.T) {
	t.Parallel()
	c := runScript(t, "glass-stopped").accept(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	authenticate(t, ctx, c)
	raw := stateFrame(t, ctx, c)
	list, statuses, ok := stopped(t, raw)
	if !ok {
		t.Fatalf("no stopped list in %s", raw)
	}
	var order []string
	byID := map[string]stoppedEntry{}
	for _, s := range list {
		order = append(order, s.Conversation)
		byID[s.Conversation] = s
	}
	if got := strings.Join(order, " "); got != "s-hook s-wake s-wake2 s-bg s-hand s-err s-mid s-think s-blank s-unans s-back" {
		t.Fatalf("stopped, newest first: %s\n%s", got, raw)
	}
	if byID["s-hand"].Shape != "hand" || byID["s-hand"].AbortReason != "user" || byID["s-hand"].Error != nil {
		t.Fatalf("s-hand %+v", byID["s-hand"])
	}
	for id, want := range map[string]struct{ shape, status, reason string }{
		"s-mid": {"midturn", "completed", ""}, "s-think": {"midturn", "completed", ""}, "s-blank": {"midturn", "aborted", "error"},
		"s-unans": {"unanswered", "completed", ""}, "s-err": {"error", "aborted", "error"}, "s-back": {"error", "aborted", "error"},
		"s-hook": {"error", "aborted", "error"},
		"s-wake": {"error", "aborted", "error"}, "s-bg": {"midturn", "completed", ""},
	} {
		s := byID[id]
		if s.Shape != want.shape || s.Status != want.status || s.AbortReason != want.reason || s.LastAt <= 0 || s.Background != (id == "s-bg") {
			t.Fatalf("%s: %+v", id, s)
		}
		if (s.Error != nil) != (want.shape == "error") {
			t.Fatalf("%s: error %+v", id, s.Error)
		}
	}
	if s := byID["s-mid"]; s.Steps != 2 {
		t.Fatalf("s-mid steps %d", s.Steps)
	}
	if e := byID["s-err"].Error; e.Kind == nil || *e.Kind != 41 || e.Code != "resource_exhausted" || !e.Retryable || !e.ResumeOnRetry || e.PutBack || e.Detail != "SYNTHETIC-DETAIL" || strings.Join(e.Buttons, ",") != "resume" {
		t.Fatalf("s-err error %+v", e)
	}
	if e := byID["s-back"].Error; e.Kind == nil || *e.Kind != 59 || e.ResumeOnRetry || !e.PutBack || e.Detail != "SYNTHETIC-TITLE" || e.Restored != "PUT-BACK-DRAFT" || len(e.Buttons) != 0 {
		t.Fatalf("s-back error %+v", e)
	}
	if e := byID["s-err"].Error; e.Restored != "" {
		t.Fatalf("s-err restored %q", e.Restored)
	}
	if e := byID["s-hook"].Error; e.Kind == nil || *e.Kind != 53 || e.ResumeOnRetry || e.PutBack || e.Detail != "SYNTHETIC-HOOK-MESSAGE" {
		t.Fatalf("s-hook error %+v", e)
	}
	if e := byID["s-wake"].Error; e.Kind != nil || e.Retryable || e.ResumeOnRetry || e.PutBack || e.Detail != "Error resuming chat" || strings.Join(e.Buttons, ",") != "retry-background-completion" {
		t.Fatalf("s-wake error %+v", e)
	}
	for _, leak := range []string{"SYNTHETIC-MESSAGE", "SYNTHETIC-STACK", "SYNTHETIC-WAKE-MESSAGE", "SYNTHETIC-NOTE", "SYNTHETIC-MODEL", "SYNTHETIC-ANSWER", "SYNTHETIC-THOUGHT", "SYNTHETIC-TYPE", "/w/", "draft-3", "callback", "label"} {
		if strings.Contains(string(raw), leak) {
			t.Fatalf("the report carries %q: %s", leak, raw)
		}
	}
	for _, out := range []string{"a1", "s-note", "task-1", "s-child", "s-old", "s-waits", "s-run", "draft-3"} {
		if _, listed := byID[out]; listed {
			t.Fatalf("%s must not be listed: %v", out, order)
		}
	}
	if statuses["a1"] != "completed" || statuses["s-run"] != "generating" || statuses["s-hand"] != "aborted" || statuses["task-1"] != "completed" {
		t.Fatalf("statuses %v", statuses)
	}
	if _, ok := statuses["draft-3"]; ok {
		t.Fatalf("a draft's status is reported: %v", statuses)
	}
	reply := call(t, ctx, c, "1", "status", nil)
	answer, _ := json.Marshal(map[string]any{"data": reply["result"]})
	if got, _, ok := stopped(t, answer); reply["ok"] != true || !ok || !reflect.DeepEqual(got, list) {
		t.Fatalf("status %v", reply)
	}
}

// Past 16 stopped conversations a report names the 16 newest.
func TestBridgeScriptCapsWhatStopped(t *testing.T) {
	t.Parallel()
	c := runScript(t, "glass-stopped-many").accept(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	authenticate(t, ctx, c)
	list, _, ok := stopped(t, stateFrame(t, ctx, c))
	if !ok || len(list) != 16 || list[0].Conversation != "m19" || list[15].Conversation != "m04" {
		t.Fatalf("stopped %d (ok %v): %+v", len(list), ok, list)
	}
}

// Cursor stores a conversation without its abort reason: one that came back
// from storage aborted may have been stopped by hand and is left out; one
// this window saw run and then stop with no reason is reported.
func TestBridgeScriptLeavesOutAStopRestoredFromStorage(t *testing.T) {
	t.Parallel()
	c := runScript(t, "glass-stopped-restored").accept(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	authenticate(t, ctx, c)
	deadline := time.Now().Add(5 * time.Second)
	for {
		raw := stateFrame(t, ctx, c)
		list, statuses, ok := stopped(t, raw)
		if !ok || statuses["s-restored"] != "aborted" || slices.ContainsFunc(list, func(s stoppedEntry) bool { return s.Conversation == "s-restored" }) {
			t.Fatalf("the restored stop must stay out: %s", raw)
		}
		if len(list) == 1 && list[0].Conversation == "s-cut" {
			if s := list[0]; s.Shape != "midturn" || s.Status != "aborted" || s.AbortReason != "" || s.Steps != 2 {
				t.Fatalf("s-cut %+v", s)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("s-cut never listed after it stopped: %s", raw)
		}
	}
}

// A report every half second reads a conversation's messages again only
// when its status, its messages or its error changed: once each for a stop
// and once for its terminals, and again for the one that got a message.
func TestBridgeScriptLooksAgainOnlyAtWhatChanged(t *testing.T) {
	t.Parallel()
	r := runScript(t, "glass-stopped-walks")
	c := r.accept(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	authenticate(t, ctx, c)
	stateFrame(t, ctx, c)
	deadline := time.Now().Add(5 * time.Second)
	for {
		list, _, _ := stopped(t, stateFrame(t, ctx, c))
		if i := slices.IndexFunc(list, func(s stoppedEntry) bool { return s.Conversation == "s-mid" }); i >= 0 && list[i].Steps == 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("s-mid's new message never showed in a report")
		}
	}
	time.Sleep(1200 * time.Millisecond) // two more reports, nothing changed
	walks := map[string]int{}
	for _, ev := range r.harnessEvents() {
		if ev.Harness == "walk" {
			walks[ev.Composer]++
		}
	}
	// a stop and the terminals each read the messages once; subagents and
	// tasks only for their terminals
	for id, want := range map[string]int{"a1": 2, "s-mid": 4, "s-err": 2, "s-unans": 2, "s-back": 2, "s-hook": 2, "s-wake": 2, "s-bg": 2, "s-old": 2, "s-hand": 2, "task-1": 1, "s-child": 1, "draft-3": 0} {
		if walks[id] != want {
			t.Fatalf("%s read %d times, want %d (all %v)", id, walks[id], want, walks)
		}
	}
}

// resume does what Cursor's own button does: the agent's resume() for an
// error Cursor resumes, the button's call for a background task's failed
// wake-up (Cursor's agent service where the callback is gone); never for
// another stop, never while the conversation runs or asks, and the agent
// in front stays.
func TestBridgeScriptResumesWhatCursorWould(t *testing.T) {
	t.Parallel()
	r := runScript(t, "glass-stopped")
	c := r.accept(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	authenticate(t, ctx, c)
	for i, tc := range []struct{ conv, want string }{
		{"s-run", "busy"}, {"s-mid", "not-stopped"}, {"s-back", "not-stopped"}, {"s-unans", "not-stopped"},
		{"zz", "not-found"}, {"draft-3", "not-found"}, {"", "not-found"},
	} {
		if reply := call(t, ctx, c, "r"+strconv.Itoa(i), "resume", map[string]any{"conversation": tc.conv}); reply["error"] != tc.want {
			t.Fatalf("resume %q: %v", tc.conv, reply)
		}
	}
	for i, tc := range []struct{ conv, how string }{{"s-err", "resume"}, {"s-wake", "retry-background-completion"}, {"s-wake2", "retry-background-completion"}} {
		reply := call(t, ctx, c, "ok"+strconv.Itoa(i), "resume", map[string]any{"conversation": tc.conv})
		if res, _ := reply["result"].(map[string]any); reply["ok"] != true || res["ok"] != true || res["how"] != tc.how {
			t.Fatalf("resume %s: %v", tc.conv, reply)
		}
	}
	st := call(t, ctx, c, "s", "status", nil)["result"].(map[string]any)
	if st["active_conversation"] != "a1" {
		t.Fatalf("the agent in front changed: %v", st)
	}
	deadline := time.Now().Add(3 * time.Second)
	var kinds []string
	for time.Now().Before(deadline) {
		kinds = kinds[:0]
		for _, ev := range r.harnessEvents() {
			kinds = append(kinds, ev.Harness+":"+ev.Composer+":"+ev.Text)
		}
		if slices.Contains(kinds, "dispose:s-err:") {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	for _, want := range []string{"resume:s-err:", "wake:s-wake:", "retry-background:s-wake2:b-wake2", "dispose:s-err:"} {
		if !slices.Contains(kinds, want) {
			t.Fatalf("harness events %v, want %s", kinds, want)
		}
	}
	for _, k := range kinds {
		if strings.HasPrefix(k, "callback:") || strings.HasPrefix(k, "open:") || strings.HasPrefix(k, "resume:s-mid") {
			t.Fatalf("harness events %v: %s must not happen", kinds, k)
		}
	}

	r = runScript(t, "glass-ask")
	c = r.accept(t)
	authenticate(t, ctx, c)
	if reply := call(t, ctx, c, "1", "resume", map[string]any{"conversation": "a2"}); reply["error"] != "busy" {
		t.Fatalf("resume while a2 asks: %v", reply)
	}
}

// The state names an agent in front that is another's subagent.
func TestBridgeScriptNamesASubagentInFront(t *testing.T) {
	t.Parallel()
	c := runScript(t, "glass-subagent-front").accept(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	authenticate(t, ctx, c)
	st := call(t, ctx, c, "1", "status", nil)["result"].(map[string]any)
	if st["active_conversation"] != "task-7" || st["active_subagent"] != true {
		t.Fatalf("status %v", st)
	}
	c = runScript(t, "glass").accept(t)
	authenticate(t, ctx, c)
	st = call(t, ctx, c, "1", "status", nil)["result"].(map[string]any)
	if _, said := st["active_subagent"]; said {
		t.Fatalf("status %v", st)
	}
}

// subagentTurn is a turn the harness ran through one of Cursor's paths with
// the subagent models it carried.
type subagentTurn struct {
	Path   string   `json:"path"`
	Max    bool     `json:"max"`
	Models []string `json:"models"`
	Typed  bool     `json:"typed"`
	Same   bool     `json:"same"`
}

// harnessLines answers the harness lines of kind, in order.
func harnessLines[T any](r *scriptRun, kind string) []T {
	var out []T
	prefix := `{"harness":"` + kind + `"`
	for _, line := range strings.Split(r.out.String(), "\n") {
		var v T
		if line = strings.TrimSpace(line); strings.HasPrefix(line, prefix) && json.Unmarshal([]byte(line), &v) == nil {
			out = append(out, v)
		}
	}
	return out
}

// nextTurn waits for a turn on path (and max) that ran after the first
// skip turns of the harness.
func nextTurn(t *testing.T, r *scriptRun, skip int, path string, max bool) subagentTurn {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		turns := harnessLines[subagentTurn](r, "turn")
		for i := skip; i < len(turns); i++ {
			if turns[i].Path == path && turns[i].Max == max {
				return turns[i]
			}
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatalf("no %s turn (max %v) after %d", path, max, skip)
	return subagentTurn{}
}

func wraps(r *scriptRun) []string {
	var names []string
	for _, w := range harnessLines[struct {
		Name string `json:"name"`
	}](r, "wrap") {
		names = append(names, w.Name)
	}
	return names
}

func stateOf(t *testing.T, ctx context.Context, c *websocket.Conn, id string) map[string]any {
	t.Helper()
	return call(t, ctx, c, id, "status", nil)["result"].(map[string]any)
}

var (
	cursorSubagents    = []string{"sub-fast|false|effort=high,fast=false", "sub-plain|false|", "sub-maxonly|false|"}
	cursorSubagentsMax = []string{"sub-fast|true|effort=xhigh,fast=false", "sub-plain|true|", "sub-maxonly|true|context=1m"}
	// every non-Max variant of the models Cursor listed; not the one the
	// team blocked, the one that asks first, the same one twice, sub-off
	expandedSubagents = append(slices.Clone(cursorSubagents), "sub-fast|false|effort=low,fast=false", "sub-fast|false|effort=high,fast=true")
	// a Max turn: every variant, Max ones included
	expandedSubagentsMax = append(slices.Clone(cursorSubagentsMax), "sub-fast|true|effort=low,fast=false", "sub-fast|true|effort=high,fast=false", "sub-fast|true|effort=high,fast=true")
)

func wantTurn(t *testing.T, got subagentTurn, models []string, same bool) {
	t.Helper()
	if !slices.Equal(got.Models, models) || !got.Typed || got.Same != same {
		t.Fatalf("%s turn (max %v): %v typed %v same %v\nwant %v same %v", got.Path, got.Max, got.Models, got.Typed, got.Same, models, same)
	}
}

// Spec: the subagent models switch. Off, Cursor's list goes out as Cursor
// made it and nothing of Cursor is wrapped; on, every path that carries the
// run options (the client, the agent host's executeTurn and turn prewarm)
// offers every non-Max variant of the models Cursor listed (all variants on
// a Max turn), Cursor's own entries first, as Cursor's message class. The
// wraps go in once, across ops and reconnects, and off passes through.
func TestBridgeScriptSubagentModels(t *testing.T) {
	t.Parallel()
	r := runScript(t, "glass-subagents-host")
	c := r.accept(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	authenticate(t, ctx, c)
	if st := stateOf(t, ctx, c, "1"); st["subagent_models_all"] != nil {
		t.Fatalf("a window never asked reports the switch: %v", st)
	}
	wantTurn(t, nextTurn(t, r, 0, "client", false), cursorSubagents, true)
	if reply := call(t, ctx, c, "2", "subagent_models", map[string]any{"all": false}); fmt.Sprint(reply["result"]) != "map[all:false supported:true]" {
		t.Fatalf("off: %v", reply)
	}
	if w := wraps(r); len(w) != 0 {
		t.Fatalf("off wrapped %v", w)
	}
	if reply := call(t, ctx, c, "3", "subagent_models", map[string]any{"all": "yes"}); reply["error"] != "bad args" {
		t.Fatalf("odd args: %v", reply)
	}
	if reply := call(t, ctx, c, "4", "subagent_models", map[string]any{"all": true}); fmt.Sprint(reply["result"]) != "map[all:true supported:true]" {
		t.Fatalf("on: %v", reply)
	}
	skip := len(harnessLines[subagentTurn](r, "turn"))
	wantTurn(t, nextTurn(t, r, skip, "client", false), expandedSubagents, false)
	wantTurn(t, nextTurn(t, r, skip, "client", true), expandedSubagentsMax, false)
	wantTurn(t, nextTurn(t, r, skip, "host", false), expandedSubagents, false)
	wantTurn(t, nextTurn(t, r, skip, "seed", false), expandedSubagents, false)
	if st := stateOf(t, ctx, c, "5"); st["subagent_models_all"] != true {
		t.Fatalf("state once on: %v", st)
	}

	call(t, ctx, c, "6", "subagent_models", map[string]any{"all": true})
	call(t, ctx, c, "7", "subagent_models", map[string]any{"all": false})
	skip = len(harnessLines[subagentTurn](r, "turn"))
	wantTurn(t, nextTurn(t, r, skip, "client", false), cursorSubagents, true)
	wantTurn(t, nextTurn(t, r, skip, "host", false), cursorSubagents, true)
	wantTurn(t, nextTurn(t, r, skip, "seed", false), cursorSubagents, true)
	if st := stateOf(t, ctx, c, "8"); st["subagent_models_all"] != false {
		t.Fatalf("state once off: %v", st)
	}

	// a reconnect keeps the wraps (and the switch) of the page
	call(t, ctx, c, "9", "subagent_models", map[string]any{"all": true})
	_ = c.Close(websocket.StatusNormalClosure, "")
	c = r.accept(t)
	authenticate(t, ctx, c)
	if st := stateOf(t, ctx, c, "1"); st["subagent_models_all"] != true {
		t.Fatalf("state after a reconnect: %v", st)
	}
	call(t, ctx, c, "2", "subagent_models", map[string]any{"all": true})
	skip = len(harnessLines[subagentTurn](r, "turn"))
	wantTurn(t, nextTurn(t, r, skip, "client", false), expandedSubagents, false)
	if w := wraps(r); !slices.Equal(w, []string{"run", "executeTurn", "seedTurnPrewarm"}) {
		t.Fatalf("wraps %v, want each once", w)
	}
}

// The legacy agent host runs its turns through the client alone; at most 64
// entries go out; a window whose agent host cannot be read, or whose list
// is not Cursor's message class, is left as it is.
func TestBridgeScriptSubagentModelsElsewhere(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	r := runScript(t, "glass-subagents-legacy")
	c := r.accept(t)
	authenticate(t, ctx, c)
	if reply := call(t, ctx, c, "1", "subagent_models", map[string]any{"all": true}); fmt.Sprint(reply["result"]) != "map[all:true supported:true]" {
		t.Fatalf("legacy: %v", reply)
	}
	wantTurn(t, nextTurn(t, r, len(harnessLines[subagentTurn](r, "turn")), "client", false), expandedSubagents, false)
	if w := wraps(r); !slices.Equal(w, []string{"run"}) {
		t.Fatalf("legacy wraps %v", w)
	}

	r = runScript(t, "glass-subagents-many")
	c = r.accept(t)
	authenticate(t, ctx, c)
	call(t, ctx, c, "1", "subagent_models", map[string]any{"all": true})
	got := nextTurn(t, r, len(harnessLines[subagentTurn](r, "turn")), "client", false)
	seen := map[string]bool{}
	for _, m := range got.Models {
		if seen[m] {
			t.Fatalf("%s twice in %v", m, got.Models)
		}
		seen[m] = true
	}
	if len(got.Models) != 64 || got.Models[0] != "sub-many-0|false|effort=e0" || got.Models[12] != "sub-many-0|false|effort=e1" || !got.Typed {
		t.Fatalf("many: %d %v", len(got.Models), got.Models)
	}

	for _, dom := range []string{"glass-subagents-no-host", "glass-no-services"} {
		r = runScript(t, dom)
		c = r.accept(t)
		authenticate(t, ctx, c)
		if reply := call(t, ctx, c, "1", "subagent_models", map[string]any{"all": true}); fmt.Sprint(reply["result"]) != "map[all:false supported:false]" {
			t.Fatalf("%s: %v", dom, reply)
		}
		if st := stateOf(t, ctx, c, "2"); st["subagent_models_all"] != nil {
			t.Fatalf("%s state: %v", dom, st)
		}
		if w := wraps(r); len(w) != 0 {
			t.Fatalf("%s wrapped %v", dom, w)
		}
		if dom == "glass-subagents-no-host" {
			wantTurn(t, nextTurn(t, r, 0, "client", false), cursorSubagents, true)
		}
	}

	r = runScript(t, "glass-subagents-plain")
	c = r.accept(t)
	authenticate(t, ctx, c)
	call(t, ctx, c, "1", "subagent_models", map[string]any{"all": true})
	got = nextTurn(t, r, len(harnessLines[subagentTurn](r, "turn")), "client", false)
	if !slices.Equal(got.Models, cursorSubagents) || !got.Same {
		t.Fatalf("plain objects: %+v", got)
	}
}

func TestWorkbenchTokenDelivered(t *testing.T) {
	r := runDeliver(t, "deliver", true)
	hello := deliverHello(t, r.take(t, "bridge", 10*time.Second))
	if hello["token_deliver"] != true {
		t.Fatalf("hello %+v", hello)
	}
	ws := r.take(t, "molten", 10*time.Second)
	if err := moltenReady(t, ws, deliverKey, "workbench"); err != nil {
		t.Fatal(err)
	}
	plain := workbenchSend(t, ws, map[string]any{"access": "fake-access", "refresh": "fake-refresh"})
	if !plain.OK {
		t.Fatalf("tokens only %+v", plain)
	}
	time.Sleep(100 * time.Millisecond)
	if len(r.harness("email")) != 0 {
		t.Fatalf("email written without an email field %#v", r.harness("email"))
	}
	rep := workbenchSend(t, ws, map[string]any{"access": "fake-access", "refresh": "fake-refresh", "email": "new@example.com", "signUpType": "Google"})
	if !rep.OK || rep.Error != "" {
		t.Fatalf("%+v", rep)
	}
	ev := r.awaitHarness("store", 2)
	if len(ev) != 2 || ev[0]["access"] != "fake-access" || ev[0]["refresh"] != "fake-refresh" {
		t.Fatalf("store %#v", ev)
	}
	em := r.awaitHarness("email", 1)
	if len(em) != 1 || em[0]["email"] != "new@example.com" || em[0]["signUpType"] != "Google" {
		t.Fatalf("email %#v", em)
	}
	rm := r.awaitHarness("dpop-remove", 2)
	if len(rm) != 2 || rm[0]["key"] != "cursorAuth/dpopKey" {
		t.Fatalf("remove %#v", rm)
	}
}

func TestWorkbenchDeliverAfterStoreStillOk(t *testing.T) {
	for _, dom := range []string{"deliver-email-throws", "deliver-remove-throws"} {
		t.Run(dom, func(t *testing.T) {
			r := runDeliver(t, dom, true)
			_ = deliverHello(t, r.take(t, "bridge", 10*time.Second))
			ws := r.take(t, "molten", 10*time.Second)
			if err := moltenReady(t, ws, deliverKey, "workbench"); err != nil {
				t.Fatal(err)
			}
			rep := workbenchSend(t, ws, map[string]any{
				"access": "fake-access", "refresh": "fake-refresh",
				"email": "new@example.com", "signUpType": "Google",
			})
			if !rep.OK || !strings.Contains(rep.Raw, `"partial":true`) {
				t.Fatalf("%s %+v", dom, rep)
			}
			ev := r.awaitHarness("store", 1)
			if len(ev) != 1 || ev[0]["access"] != "fake-access" {
				t.Fatalf("store %#v", ev)
			}
			if dom == "deliver-email-throws" {
				em := r.awaitHarness("email", 1)
				if len(em) != 1 || em[0]["email"] != "new@example.com" {
					t.Fatalf("email %#v", em)
				}
			}
			if dom == "deliver-remove-throws" {
				rm := r.awaitHarness("dpop-remove", 1)
				if len(rm) != 1 {
					t.Fatalf("remove %#v", rm)
				}
			}
		})
	}
}

func TestWorkbenchTokenDeliverRejected(t *testing.T) {
	off := runDeliver(t, "deliver", false)
	hello := deliverHello(t, off.take(t, "bridge", 10*time.Second))
	if _, ok := hello["token_deliver"]; ok {
		t.Fatalf("hello %+v", hello)
	}
	if c := off.take(t, "molten", 400*time.Millisecond); c != nil {
		t.Fatal("gate off still dialed /molten-login")
	}
	if !bytes.Contains(off.script, []byte("const TOKEN_DELIVER = false;")) || !bytes.Contains(off.script, []byte(`const MOLTEN_LOGIN_KEY = "";`)) {
		t.Fatal("rendered gate")
	}

	rt := runDeliver(t, "deliver", true)
	_ = deliverHello(t, rt.take(t, "bridge", 10*time.Second))
	rep := workbenchDeliver(t, rt.take(t, "molten", 10*time.Second), deliverKey, "fake-access", LoginShape().DeviceBoundRefreshPrefix+strings.Repeat("a", 24))
	if rep.OK || !strings.Contains(rep.Error, "refused:") || len(rt.harness("store")) != 0 {
		t.Fatalf("device-bound refresh %+v", rep)
	}
	enc := runDeliver(t, "deliver", true)
	_ = deliverHello(t, enc.take(t, "bridge", 10*time.Second))
	rep = workbenchDeliver(t, enc.take(t, "molten", 10*time.Second), deliverKey, LoginShape().EncryptedPrefix+"abc", "fake-refresh")
	if rep.OK || !strings.Contains(rep.Error, "refused:") || len(enc.harness("store")) != 0 {
		t.Fatalf("encrypted %+v", rep)
	}

	nostore := runDeliver(t, "deliver-no-store", true)
	_ = deliverHello(t, nostore.take(t, "bridge", 10*time.Second))
	rep = workbenchDeliver(t, nostore.take(t, "molten", 10*time.Second), deliverKey, "fake-access", "fake-refresh")
	if rep.OK || !strings.Contains(rep.Error, "refused:") || len(nostore.harness("store")) != 0 {
		t.Fatalf("no writer %+v", rep)
	}
}

var deliverKey = bytes.Repeat([]byte{0x11}, 32)

type deliverScript struct {
	bridge chan *websocket.Conn
	molten chan *websocket.Conn
	exited chan struct{}
	out    *lockedBuffer
	script []byte
}

func runDeliver(t *testing.T, dom string, on bool) *deliverScript {
	t.Helper()
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node.js not installed")
	}
	harness, err := filepath.Abs(filepath.Join("testdata", "bridge_harness.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	r := &deliverScript{
		bridge: make(chan *websocket.Conn),
		molten: make(chan *websocket.Conn),
		exited: make(chan struct{}),
		out:    &lockedBuffer{},
	}
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		ch := r.bridge
		switch req.URL.Path {
		case "/bridge":
		case "/molten-login":
			ch = r.molten
		default:
			http.NotFound(w, req)
			return
		}
		c, err := websocket.Accept(w, req, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer c.CloseNow()
		select {
		case ch <- c:
			<-release
		case <-release:
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	base := "ws" + strings.TrimPrefix(srv.URL, "http")
	opt := adapters.ApplyOptions{BridgeURL: base + "/bridge", Key: scriptKey}
	if on {
		opt.TokenDeliver = true
		opt.MoltenLoginURL = base + "/molten-login"
		opt.MoltenLoginKey = deliverKey
	}
	script, err := render(opt)
	if err != nil {
		t.Fatal(err)
	}
	r.script = script
	scriptPath := filepath.Join(t.TempDir(), "tether-bridge.mjs")
	if err := os.WriteFile(scriptPath, script, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	cmd := exec.CommandContext(ctx, nodeBin, harness, scriptPath, dom)
	cmd.Stdout, cmd.Stderr = r.out, r.out
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatal(err)
	}
	go func() {
		_ = cmd.Wait()
		close(r.exited)
	}()
	t.Cleanup(func() {
		cancel()
		<-r.exited
		if t.Failed() {
			t.Logf("node output:\n%s", r.out.String())
		}
	})
	return r
}

func (r *deliverScript) take(t *testing.T, which string, limit time.Duration) *websocket.Conn {
	t.Helper()
	ch := r.bridge
	if which == "molten" {
		ch = r.molten
	}
	select {
	case c := <-ch:
		return c
	case <-r.exited:
		t.Fatalf("node exited before %s connected:\n%s", which, r.out.String())
	case <-time.After(limit):
		return nil
	}
	return nil
}

func (r *deliverScript) awaitHarness(kind string, n int) []map[string]any {
	deadline := time.Now().Add(2 * time.Second)
	ev := r.harness(kind)
	for len(ev) < n && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
		ev = r.harness(kind)
	}
	return ev
}

func (r *deliverScript) harness(kind string) []map[string]any {
	var out []map[string]any
	for _, line := range strings.Split(r.out.String(), "\n") {
		line = strings.TrimSpace(line)
		if !strings.Contains(line, `"harness"`) {
			continue
		}
		var m map[string]any
		if json.Unmarshal([]byte(line), &m) != nil || m["harness"] != kind {
			continue
		}
		out = append(out, m)
	}
	return out
}

func deliverHello(t *testing.T, c *websocket.Conn) map[string]any {
	t.Helper()
	if c == nil {
		t.Fatal("no bridge connection")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	ch, ans := challenge(t, ctx, c)
	ack := map[string]any{"ok": true, "proof": scriptMAC("tether-node|" + ans.Nonce + "|" + ch), "labels": []string{"Run", "Accept"}}
	if err := wsjson.Write(ctx, c, ack); err != nil {
		t.Fatal(err)
	}
	var frame map[string]any
	if err := wsjson.Read(ctx, c, &frame); err != nil {
		t.Fatal(err)
	}
	hello, _ := frame["hello"].(map[string]any)
	if hello == nil {
		t.Fatalf("hello frame %#v", frame)
	}
	return hello
}

func workbenchDeliver(t *testing.T, ws *websocket.Conn, key []byte, access, refresh string) hostReply {
	t.Helper()
	if err := moltenReady(t, ws, key, "workbench"); err != nil {
		t.Fatal(err)
	}
	return workbenchSend(t, ws, map[string]any{"access": access, "refresh": refresh})
}

func moltenReady(t *testing.T, ws *websocket.Conn, key []byte, role string) error {
	t.Helper()
	if ws == nil {
		return errors.New("no molten connection")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return err
	}
	challenge := hex.EncodeToString(raw)
	if err := wsjson.Write(ctx, ws, map[string]string{"challenge": challenge}); err != nil {
		return err
	}
	var hello struct {
		HMAC     string `json:"hmac"`
		Nonce    string `json:"nonce"`
		Protocol int    `json:"protocol"`
		Role     string `json:"role"`
	}
	if err := wsjson.Read(ctx, ws, &hello); err != nil {
		return err
	}
	if hello.Role != role || hello.Protocol != adapters.MoltenLoginProtocol {
		return fmt.Errorf("hello %+v", hello)
	}
	mac, err := hex.DecodeString(hello.HMAC)
	if err != nil || !hmac.Equal(mac, loginproto.ClientSum(key, hello.Protocol, hello.Role, challenge)) {
		return errors.New("client mac")
	}
	proof := hex.EncodeToString(loginproto.NodeSum(key, hello.Protocol, hello.Role, challenge, hello.Nonce))
	if err := wsjson.Write(ctx, ws, map[string]any{"ok": true, "proof": proof}); err != nil {
		return err
	}
	var ack struct {
		OK bool `json:"ok"`
	}
	if err := wsjson.Read(ctx, ws, &ack); err != nil || !ack.OK {
		return fmt.Errorf("ack %v %+v", err, ack)
	}
	return nil
}

func workbenchSend(t *testing.T, ws *websocket.Conn, payload map[string]any) hostReply {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	if err := wsjson.Write(ctx, ws, map[string]any{
		"id": 1, "op": "session.deliver", "payload": payload,
	}); err != nil {
		t.Fatal(err)
	}
	_, data, err := ws.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var rep struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if json.Unmarshal(data, &rep) != nil {
		t.Fatalf("reply %s", data)
	}
	return hostReply{OK: rep.OK, Error: rep.Error, Raw: string(data)}
}
