package node

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/protocol"
	"github.com/coder/websocket"
)

type terminalsEvent struct {
	Type      string           `json:"type"`
	Terminals []CursorTerminal `json:"terminals"`
}

func nextTerminals(t *testing.T, s *Sub) (terminalsEvent, protocol.Event) {
	t.Helper()
	deadline := time.After(time.Second)
	for {
		select {
		case ev, ok := <-s.Events():
			if !ok {
				t.Fatal("subscription closed")
			}
			var d terminalsEvent
			if ev.Type == protocol.EventConversation && json.Unmarshal(ev.Data, &d) == nil && d.Type == "cursor_terminals" {
				return d, ev
			}
		case <-deadline:
			t.Fatal("no cursor_terminals event within 1s")
		}
	}
}

// A terminal a window reports reaches the clients watching its
// conversation when it starts and when it ends, without going into the
// event store; a closed window takes its terminals with it.
func TestCursorTerminalsFollowTheWindow(t *testing.T) {
	n := startBridgeNode(t)
	sub := n.Hub.Subscribe(64)
	defer sub.Close()
	sub.Watch("c2", true)
	sub.Watch("c3", true)
	fb := glassBridge(t, n, nil)
	serving := BridgeState{Active: "c-front", InputReady: true, Focused: true, Glass: true, GlassReady: true, Terminals: []CursorTerminal{
		{Conversation: "c2", ID: "tc-serve", StartedAt: 1700000000000, Args: map[string]string{"commandDescription": "Run the node\nlocally", "command": "go run ./cmd/tether node"}},
	}}
	fb.send(serving)
	ev, raw := nextTerminals(t, sub)
	want := CursorTerminal{Conversation: "c2", ID: "tc-serve", Description: "Run the node locally", Command: "go run ./cmd/tether node", StartedAt: 1700000000000}
	if raw.Conversation != "c2" || len(ev.Terminals) != 1 || ev.Terminals[0].Description != want.Description || ev.Terminals[0].Command != want.Command || ev.Terminals[0].StartedAt != want.StartedAt || ev.Terminals[0].ID != want.ID || ev.Terminals[0].Args != nil {
		t.Fatalf("%s %+v", raw.Conversation, ev)
	}
	if got := n.cursorTerminals("c2"); len(got) != 1 || got[0].Command != want.Command {
		t.Fatalf("terminals %+v", got)
	}
	if got := n.cursorTerminals("c-front"); len(got) != 0 {
		t.Fatalf("c-front's terminals %+v", got)
	}
	for _, e := range n.Events.Recent("c2", 30) {
		if strings.Contains(string(e.Data), "cursor_terminals") || strings.Contains(string(e.Data), "go run") {
			t.Fatalf("stored: %s", e.Data)
		}
	}
	// a report that does not say (the script could not read them) keeps them
	serving.Terminals = nil
	serving.InputReady = false
	fb.send(serving)
	waitFor(t, time.Second, func() bool { w := n.br.list(); return len(w) == 1 && !w[0].snapshot().InputReady })
	if got := n.cursorTerminals("c2"); len(got) != 1 {
		t.Fatalf("a report that did not say dropped them: %+v", got)
	}
	serving.Terminals = []CursorTerminal{}
	fb.send(serving)
	if ev, raw := nextTerminals(t, sub); raw.Conversation != "c2" || ev.Terminals == nil || len(ev.Terminals) != 0 {
		t.Fatalf("ended: %s %+v", raw.Conversation, ev)
	}
	serving.Terminals = []CursorTerminal{{Conversation: "c3", Args: map[string]string{"command": "npm run dev"}}}
	fb.send(serving)
	nextTerminals(t, sub)
	fb.c.Close(websocket.StatusNormalClosure, "")
	if ev, raw := nextTerminals(t, sub); raw.Conversation != "c3" || len(ev.Terminals) != 0 {
		t.Fatalf("window gone: %s %+v", raw.Conversation, ev)
	}
}

// What the node takes from a report is bounded and well formed: a command
// each, on one line, cut at its bound.
func TestCursorTerminalsOfBoundsTheReport(t *testing.T) {
	in := []CursorTerminal{
		{Conversation: "../x", Args: map[string]string{"command": "ls"}},
		{Conversation: "c1", Args: map[string]string{"description": "no command"}},
		{Conversation: "c1", ID: "bad\x01id", Args: map[string]string{"command": "ls"}},
		{Conversation: "c1", ID: "tc1", StartedAt: -5, Args: map[string]string{"description": "Long", "commandDescription": "ignored", "command": strings.Repeat("y", maxTerminalText+40)}},
	}
	out := cursorTerminalsOf(in)
	if len(out) != 1 || out[0].ID != "tc1" || out[0].Description != "Long" || len([]rune(out[0].Command)) != maxTerminalText || out[0].StartedAt != 0 || out[0].Args != nil {
		t.Fatalf("%+v", out)
	}
	many := make([]CursorTerminal, maxCursorTerminals+4)
	for i := range many {
		many[i] = CursorTerminal{Conversation: "c1", Args: map[string]string{"command": "ls"}}
	}
	if got := len(cursorTerminalsOf(many)); got != maxCursorTerminals {
		t.Fatalf("terminals %d", got)
	}
}
