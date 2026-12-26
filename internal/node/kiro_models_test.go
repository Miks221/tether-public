package node

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/Miks221/tether-public/internal/kiro"
	"github.com/Miks221/tether-public/internal/protocol"
)

const kiroModelToken = "model-window-token-0001"

// fakeKiroModelWindow is a Kiro window whose conversations offer a choice
// of model. calls records the methods it was asked, in order, with the
// params of session/set_config_option.
type fakeKiroModelWindow struct {
	port int

	mu      sync.Mutex
	conns   []*websocket.Conn
	calls   []string
	current string // the model session/load reports
	approve string
	locked  bool
	ignore  bool
	refuse  bool // session/set_config_option answers with an error
}

func startKiroModelWindow(t *testing.T) *fakeKiroModelWindow {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	w := &fakeKiroModelWindow{port: ln.Addr().(*net.TCPAddr).Port, current: "claude-sonnet-4.5"}
	srv := &http.Server{Handler: http.HandlerFunc(w.serve), ReadHeaderTimeout: 5 * time.Second}
	go srv.Serve(ln)
	t.Cleanup(func() {
		srv.Close()
		w.mu.Lock()
		defer w.mu.Unlock()
		for _, c := range w.conns {
			c.CloseNow()
		}
	})
	return w
}

func (w *fakeKiroModelWindow) endpoint(folders ...string) kiro.Endpoint {
	return kiro.Endpoint{Port: w.port, Token: kiroModelToken, WindowID: 7, Folders: folders} // alloc: a made-up test token's name
}

// took returns the calls so far and forgets them.
func (w *fakeKiroModelWindow) took() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	calls := w.calls
	w.calls = nil
	return calls
}

func (w *fakeKiroModelWindow) serve(rw http.ResponseWriter, r *http.Request) {
	c, err := websocket.Accept(rw, r, nil)
	if err != nil {
		return
	}
	defer c.CloseNow()
	if r.URL.Query().Get("token") != kiroModelToken {
		c.Close(4001, "Invalid token")
		return
	}
	w.mu.Lock()
	w.conns = append(w.conns, c)
	w.mu.Unlock()
	for {
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if wsjson.Read(context.Background(), c, &msg) != nil {
			return
		}
		result, failure := w.handle(msg.Method, msg.Params)
		if len(msg.ID) == 0 {
			continue
		}
		reply := map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": result}
		if failure != nil {
			reply = map[string]any{"jsonrpc": "2.0", "id": msg.ID, "error": failure}
		}
		_ = wsjson.Write(context.Background(), c, reply)
	}
}

func (w *fakeKiroModelWindow) handle(method string, params json.RawMessage) (result, failure any) {
	w.mu.Lock()
	defer w.mu.Unlock()
	call := method
	if method == "session/set_config_option" {
		call += " " + string(params)
	}
	w.calls = append(w.calls, call)
	switch method {
	case "initialize":
		return map[string]any{"protocolVersion": 1}, nil
	case "session/list":
		return map[string]any{"sessions": []any{}}, nil
	case "session/load":
		options := []any{
			map[string]any{"id": "mode", "category": "mode", "type": "select", "currentValue": "agent", "options": []any{map[string]any{"value": "agent", "name": "Agent"}}},
			map[string]any{"id": "model", "category": "model", "type": "select", "currentValue": w.current, "options": []any{
				map[string]any{"value": "claude-sonnet-4.5", "name": "Claude Sonnet 4.5"},
				map[string]any{"value": "claude-opus-4.1", "name": "Claude Opus 4.1"},
				map[string]any{"value": "auto", "name": "Auto"},
			}},
		}
		if w.approve != "" {
			options = append(options, map[string]any{"id": "approveForMe", "currentValue": w.approve, "type": "select",
				"options": []any{map[string]string{"value": "off"}, map[string]string{"value": "on"}},
				"_meta":   map[string]any{"kiro": map[string]any{"approveForMe": map[string]bool{"required": w.locked}}}})
		}
		return map[string]any{"configOptions": options}, nil
	case "session/set_config_option":
		if w.refuse {
			return nil, map[string]any{"code": -32602, "message": "model not available"}
		}
		var p struct {
			ID    string `json:"configId"`
			Value string `json:"value"`
		}
		_ = json.Unmarshal(params, &p)
		if p.ID == "approveForMe" {
			if !w.ignore {
				w.approve = p.Value
			}
		} else {
			w.current = p.Value
		}
		return map[string]any{"configOptions": []any{}}, nil
	case "session/prompt":
		return map[string]any{"stopReason": "end_turn"}, nil
	}
	return nil, map[string]any{"code": -32601, "message": "Method not found"}
}

// kiroFree waits until no send through tether holds the conversation.
func kiroFree(t *testing.T, n *Node, id string) {
	t.Helper()
	kiroWait(t, "the conversation free", func() bool {
		n.kiro.mu.Lock()
		defer n.kiro.mu.Unlock()
		return !n.kiro.sending[id]
	})
}

func kiroSetModelCall(id, model string) string {
	return `session/set_config_option {"configId":"model","sessionId":"` + id + `","value":"` + model + `"}`
}

// TestKiroSendPicksTheModel: a model the conversation does not have is set
// after the load and before the prompt; one it does not offer, or one the
// window refuses, sends nothing.
func TestKiroSendPicksTheModel(t *testing.T) {
	ws := t.TempDir()
	n, logs := startKiroNode(t, kiroTestHome(t, ws))
	win := startKiroModelWindow(t)
	dialKiroBridge(t, n, []string{ws}, win.endpoint(ws))
	kiroWait(t, "the window connected", func() bool { return kiroConnected(n) == 1 })
	win.took()
	send := func(model string) (json.RawMessage, error) {
		t.Helper()
		defer kiroFree(t, n, kiroSess)
		return doCodex(t, n, "kiro.conversation.send", map[string]any{"id": kiroSess, "text": "run the tests", "model": model})
	}

	_, err := send("has space")
	wantCode(t, err, protocol.CodeBadRequest, "model must")
	_, err = send("gpt-6-astra")
	wantCode(t, err, protocol.CodeBadRequest, "unknown model")
	if calls := win.took(); !reflect.DeepEqual(calls, []string{"session/load"}) {
		t.Fatalf("unknown model: %q", calls)
	}

	if res, err := send("claude-sonnet-4.5"); err != nil || !strings.Contains(string(res), `"sent":true`) {
		t.Fatalf("send %s %v", res, err)
	}
	if calls := win.took(); !reflect.DeepEqual(calls, []string{"session/load", "session/prompt"}) {
		t.Fatalf("the model it has: %q", calls)
	}
	if _, err := send("claude-opus-4.1"); err != nil {
		t.Fatal(err)
	}
	want := []string{"session/load", kiroSetModelCall(kiroSess, "claude-opus-4.1"), "session/prompt"}
	if calls := win.took(); !reflect.DeepEqual(calls, want) {
		t.Fatalf("calls %q\nwant %q", calls, want)
	}
	if _, err := send(""); err != nil {
		t.Fatal(err)
	}
	if calls := win.took(); !reflect.DeepEqual(calls, []string{"session/load", "session/prompt"}) {
		t.Fatalf("no model: %q", calls)
	}

	win.mu.Lock()
	win.refuse = true
	win.mu.Unlock()
	_, err = send("auto")
	wantCode(t, err, protocol.CodeUnavailable, "nothing was sent")
	if calls := win.took(); len(calls) != 2 || calls[1] != kiroSetModelCall(kiroSess, "auto") {
		t.Fatalf("refused: %q", calls)
	}
	for _, secret := range []string{kiroModelToken, "run the tests"} {
		if strings.Contains(logs.String(), secret) {
			t.Fatalf("node.log holds %q", secret)
		}
	}
}

func TestKiroModels(t *testing.T) {
	ws := t.TempDir()
	n, _ := startKiroNode(t, kiroTestHome(t, ws))
	_, err := doCodex(t, n, "kiro.models", map[string]any{"id": kiroSess})
	wantCode(t, err, protocol.CodeUnavailable, "no Kiro window")

	win := startKiroModelWindow(t)
	dialKiroBridge(t, n, []string{ws}, win.endpoint(ws))
	kiroWait(t, "the window connected", func() bool { return kiroConnected(n) == 1 })
	res, err := doCodex(t, n, "kiro.models", map[string]any{"id": kiroSess})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"current":{"model_id":"claude-sonnet-4.5"},"models":[{"display":"Claude Sonnet 4.5","id":"claude-sonnet-4.5"},` +
		`{"display":"Claude Opus 4.1","id":"claude-opus-4.1"},{"display":"Auto","id":"auto"}]}`
	if string(res) != want {
		t.Fatalf("models\n got %s\nwant %s", res, want)
	}
	for _, bad := range []map[string]any{{}, {"id": "sess_nope"}} {
		_, err = doCodex(t, n, "kiro.models", bad)
		wantCode(t, err, protocol.CodeBadRequest, "invalid Kiro conversation id")
	}
}

// TestKiroNewPicksTheModel: the model is picked in the new conversation
// before its first prompt; one it does not offer leaves it empty and
// unshown.
func TestKiroNewPicksTheModel(t *testing.T) {
	user := t.TempDir()
	t.Setenv("HOME", user)
	t.Setenv("USERPROFILE", user)
	ws, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	n, _ := startKiroNode(t, kiroTestHome(t, ws))
	win := startKiroModelWindow(t)
	b := dialKiroBridge(t, n, []string{ws}, win.endpoint(ws))
	b.mu.Lock()
	b.reply = func(op string, _ json.RawMessage) (any, bool) {
		if op == "sessions.create" {
			return map[string]string{"session_id": kiroNewID}, true
		}
		return map[string]any{}, true
	}
	b.mu.Unlock()
	kiroWait(t, "the window connected", func() bool { return kiroConnected(n) == 1 })
	win.took()
	create := func(model string) (json.RawMessage, error) {
		t.Helper()
		defer kiroFree(t, n, kiroNewID)
		return doCodex(t, n, "kiro.conversation.new", map[string]any{"workspace": ws, "prompt": "add a test", "model": model})
	}

	_, err = create("has space")
	wantCode(t, err, protocol.CodeBadRequest, "model must")
	if ops := b.seen(); len(ops) != 0 {
		t.Fatalf("a refused model reached the bridge: %q", ops)
	}
	res, err := create("claude-opus-4.1")
	if err != nil || !strings.Contains(string(res), `"conversation":"`+kiroNewID+`"`) {
		t.Fatalf("new %s %v", res, err)
	}
	want := []string{"session/load", kiroSetModelCall(kiroNewID, "claude-opus-4.1"), "session/prompt"}
	if calls := win.took(); !reflect.DeepEqual(calls, want) {
		t.Fatalf("calls %q\nwant %q", calls, want)
	}
	if ops := b.seen(); len(ops) != 2 || !strings.HasPrefix(ops[1], "sessions.show") {
		t.Fatalf("bridge %q", ops)
	}

	_, err = create("gpt-6-astra")
	wantCode(t, err, protocol.CodeBadRequest, "unknown model")
	if calls := win.took(); !reflect.DeepEqual(calls, []string{"session/load"}) {
		t.Fatalf("unknown model: %q", calls)
	}
	if ops := b.seen(); len(ops) != 3 || ops[2] != "sessions.create {}" {
		t.Fatalf("an unsent conversation was shown: %q", ops)
	}
	if _, err := call(t, n, "execution.set", `{"host":"kiro","mode":"auto"}`); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		current                 string
		locked, ignore, success bool
	}{
		{"", false, false, false}, {"off", true, false, false}, {"off", false, true, false}, {"off", false, false, true},
	} {
		win.mu.Lock()
		win.approve, win.locked, win.ignore = test.current, test.locked, test.ignore
		win.mu.Unlock()
		_, err := create("")
		calls := win.took()
		if (err == nil) != test.success || (calls[len(calls)-1] == "session/prompt") != test.success {
			t.Fatalf("%+v: %v %v", test, err, calls)
		}
		if test.locked && len(calls) != 1 {
			t.Fatal("overwrote required setting")
		}
		if test.success && (len(calls) != 4 || !strings.Contains(calls[1], `"configId":"approveForMe"`) || calls[2] != "session/load") {
			t.Fatal(calls)
		}
	}
}
