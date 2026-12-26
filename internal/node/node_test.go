package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/protocol"
)

// syncBuffer is a goroutine-safe log sink.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func testConfig(t *testing.T) config.Node {
	t.Helper()
	root := t.TempDir()
	cfg := config.Default()
	cfg.Paths.Config = filepath.Join(root, "config")
	cfg.Paths.State = filepath.Join(root, "state")
	cfg.Listen.Local = "127.0.0.1:0"
	cfg.Cursor.Watch = false
	// never fall back to the real state.vscdb or the real Cursor in tests
	cfg.Cursor.StateDB = filepath.Join(root, "no-cursor", "state.vscdb")
	cfg.Cursor.Executable = filepath.Join(root, "no-cursor", "Cursor.exe")
	cfg.Claude.Home = filepath.Join(root, "no-claude")
	cfg.Claude.Executable = filepath.Join(root, "no-claude", "claude")
	cfg.Claude.Magpie = filepath.Join(root, "no-claude", "magpie")
	cfg.Codex.Home = filepath.Join(root, "no-codex")
	cfg.Kiro.Home = filepath.Join(root, "no-kiro")
	cfg.Kiro.Executable = filepath.Join(root, "no-kiro", "kiro")
	cfg.DSH.Home = filepath.Join(root, "no-dsh")
	cfg.DSH.Executable = filepath.Join(root, "no-dsh", "DSH.exe")
	cfg.Antigravity.DataDir = filepath.Join(root, "no-antigravity")
	return cfg
}

func newTestNode(t *testing.T) (*Node, *syncBuffer) {
	t.Helper()
	logs := &syncBuffer{}
	n, err := New(testConfig(t), Options{Version: "test", Logger: slog.New(slog.NewJSONHandler(logs, nil))})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(n.Close)
	return n, logs
}

func next(t *testing.T, s *Sub) protocol.Event {
	t.Helper()
	select {
	case ev, ok := <-s.Events():
		if !ok {
			t.Fatal("subscription closed")
		}
		return ev
	case <-time.After(time.Second):
		t.Fatal("no event within 1s")
	}
	return protocol.Event{}
}

func noEvent(t *testing.T, s *Sub) {
	t.Helper()
	select {
	case ev := <-s.Events():
		t.Fatalf("unexpected event %s %s", ev.Type, ev.Data)
	case <-time.After(50 * time.Millisecond):
	}
}

func hook(t *testing.T, n *Node, event, payload string) string {
	t.Helper()
	out, err := n.Hook(context.Background(), event, json.RawMessage(payload))
	if err != nil {
		t.Fatalf("hook %s: %v", event, err)
	}
	return string(out)
}

func TestStopReachesSubscribersOnlyChangedReachesEveryone(t *testing.T) {
	n, _ := newTestNode(t)
	watcher, other := n.Hub.Subscribe(16), n.Hub.Subscribe(16)
	defer watcher.Close()
	defer other.Close()
	watcher.Watch("c1", true)

	if out := hook(t, n, "stop", `{"conversation_id":"c1","status":"completed","loop_count":0}`); out != "{}" {
		t.Fatalf("default stop reply must be {}, got %s", out)
	}
	ev := next(t, watcher)
	if ev.Type != protocol.EventConversation || ev.Conversation != "c1" || !strings.Contains(string(ev.Data), `"status":"completed"`) {
		t.Fatalf("watcher got %+v %s", ev, ev.Data)
	}
	if ev := next(t, watcher); ev.Type != protocol.EventConversationsChanged {
		t.Fatalf("watcher second event %s", ev.Type)
	}
	if ev := next(t, other); ev.Type != protocol.EventConversationsChanged {
		t.Fatalf("non-subscriber must only see conversations.changed, got %s", ev.Type)
	}
	noEvent(t, other)
}

func TestAllFiveHooksBecomeStoredEvents(t *testing.T) {
	n, _ := newTestNode(t)
	for _, h := range []struct{ event, payload string }{
		{"sessionStart", `{"session_id":"c1","workspace_roots":["/c:/w"]}`},
		{"afterAgentThought", `{"conversation_id":"c1","text":"t"}`},
		{"postToolUse", `{"conversation_id":"c1","tool_name":"Read","tool_input":{"file_path":"/w/a.go"}}`},
		{"afterAgentResponse", `{"conversation_id":"c1","text":"r"}`},
		{"stop", `{"conversation_id":"c1","status":"completed"}`},
	} {
		hook(t, n, h.event, h.payload)
		if h.event == "postToolUse" && !n.Generating("c1") {
			t.Fatal("progress hooks must mark the conversation as generating")
		}
	}
	if n.Generating("c1") {
		t.Fatal("stop must clear generating")
	}
	var types []string
	for _, ev := range n.Events.Recent("c1", 0) {
		var d struct {
			Type string `json:"type"`
		}
		_ = json.Unmarshal(ev.Data, &d)
		types = append(types, d.Type)
	}
	if strings.Join(types, ",") != "thought,tool,response,stop" {
		t.Fatalf("stored conversation events: %v", types)
	}
	// sessionStart, the turn starting (the first busy hook) and stop
	if got := len(n.Events.Recent("", 0)); got != 3 {
		t.Fatalf("node stream must hold the three conversations.changed, got %d", got)
	}
	if n.Workspace("c1") == "" {
		t.Fatal("workspace from sessionStart not remembered")
	}
}

func TestBadHookPayloadNeverBlocks(t *testing.T) {
	n, _ := newTestNode(t)
	for _, p := range []string{`{`, `{"status":"completed"}`, `[]`} {
		if out := hook(t, n, "stop", p); out != "{}" {
			t.Fatalf("payload %q: reply %s", p, out)
		}
	}
	if out := hook(t, n, "beforeReadFile", `{"conversation_id":"c1"}`); out != "{}" {
		t.Fatalf("unregistered hook reply %s", out)
	}
	if len(n.Events.Recent("c1", 0)) != 0 {
		t.Fatal("rejected hooks must not create events")
	}
}

func TestLogsCarryNoMessageTextOrToken(t *testing.T) {
	n, logs := newTestNode(t)
	if err := n.Start(); err != nil {
		t.Fatal(err)
	}
	canary := "PRIVATE-MESSAGE-TEXT-42"
	hook(t, n, "afterAgentResponse", `{"conversation_id":"c1","text":"`+canary+`"}`)
	hook(t, n, "afterAgentThought", `{"conversation_id":"c1","text":"`+canary+`"}`)
	hook(t, n, "postToolUse", `{"conversation_id":"c1","tool_name":"Shell","tool_input":{"command":"echo `+canary+`"}}`)
	hook(t, n, "stop", `{"conversation_id":"c1","status":"error","user_email":"`+canary+`@example.com"}`)
	hook(t, n, "stop", `{"text":"`+canary+`"`)
	out := logs.String()
	if out == "" {
		t.Fatal("expected some log lines")
	}
	if strings.Contains(out, canary) || strings.Contains(out, n.Token()) {
		t.Fatalf("log leaked message text or the loopback credential\n%s", out)
	}
}

func TestStartWritesTokenAndCloseRemovesIt(t *testing.T) {
	n, _ := newTestNode(t)
	if err := n.Start(); err != nil {
		t.Fatal(err)
	}
	path := n.cfg.LocalTokenPath()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if tok := strings.TrimSpace(string(raw)); len(tok) != 64 || tok != n.Token() {
		t.Fatalf("token file must hold the 32-byte hex token")
	}
	if n.LocalAddr() == nil {
		t.Fatal("local listener not bound")
	}
	n.Close()
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("token file must be removed on close: %v", err)
	}
}

func TestUnknownAndUnwiredActions(t *testing.T) {
	n, _ := newTestNode(t)
	_, err := n.Do(context.Background(), Caller{}, "no.such.action", nil)
	var pe *protocol.Error
	if !errors.As(err, &pe) || pe.Code != protocol.CodeBadRequest {
		t.Fatalf("unknown action: %v", err)
	}
}

func TestHeartbeatAndRestartEvent(t *testing.T) {
	cfg := testConfig(t)
	n, err := New(cfg, Options{Restarted: "stale"})
	if err != nil {
		t.Fatal(err)
	}
	defer n.Close()
	n.heartbeatEvery = 20 * time.Millisecond
	if err := n.Start(); err != nil {
		t.Fatal(err)
	}
	read := func() (beat struct {
		PID int    `json:"pid"`
		At  string `json:"at"`
	}) {
		raw, err := os.ReadFile(cfg.HeartbeatPath())
		if err == nil {
			_ = json.Unmarshal(raw, &beat)
		}
		return beat
	}
	first := read()
	if first.PID != os.Getpid() || first.At == "" {
		t.Fatalf("heartbeat must be written at start: %+v", first)
	}
	deadline := time.Now().Add(2 * time.Second)
	for read().At == first.At && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if read().At == first.At {
		t.Fatal("heartbeat not refreshed")
	}
	var found bool
	for _, ev := range n.Events.Recent("", 0) {
		if ev.Type == protocol.EventNodeRestarted && strings.Contains(string(ev.Data), `"reason":"stale"`) {
			found = true
		}
	}
	if !found {
		t.Fatal("node.restarted not recorded")
	}
}

// A full disk is stood in for by a state directory the node cannot write:
// the heartbeat's mtime still moves, so the daemon does not see a hung node.
func TestHeartbeatTouchedWhenItCannotBeWritten(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a directory the test user cannot write")
	}
	cfg := testConfig(t)
	n, err := New(cfg, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer n.Close()
	path := cfg.HeartbeatPath()
	n.writeHeartbeat()
	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(path, past, past); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(path)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	n.writeHeartbeat()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !fi.ModTime().After(past.Add(time.Minute)) {
		t.Fatalf("heartbeat mtime %v did not move", fi.ModTime())
	}
	if !n.heartbeatFails {
		t.Fatal("the failed write was not noted")
	}
	_ = os.Chmod(dir, 0o700)
	n.writeHeartbeat()
	if n.heartbeatFails {
		t.Fatal("a written heartbeat did not clear the failure")
	}
}

func TestHealth(t *testing.T) {
	n, _ := newTestNode(t)
	h := n.Health()
	if !h.OK || h.Version != "test" || h.Protocol != protocol.Version || h.UptimeS < 0 {
		t.Fatalf("health %+v", h)
	}
}

func TestSlowSubscriberIsDropped(t *testing.T) {
	h := NewHub()
	s := h.Subscribe(1)
	for i := 0; i < 3; i++ {
		h.Publish(protocol.Event{Kind: protocol.KindEvent, Type: protocol.EventConversationsChanged})
	}
	<-s.Events()
	if _, ok := <-s.Events(); ok {
		t.Fatal("a subscriber that cannot keep up must be closed, not block publishers")
	}
	s.Close() // closing twice is harmless
	if h.Len() != 0 {
		t.Fatal("dropped subscriber still registered")
	}
}
