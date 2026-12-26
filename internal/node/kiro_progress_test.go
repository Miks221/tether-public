package node

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/kiro"
	"github.com/Miks221/tether-public/internal/kiro/kirotest"
	"github.com/Miks221/tether-public/internal/protocol"
)

// The window's session/update is the live line: a thought, then the tool
// while it runs, and the reply as it is written. The jsonl poll must not
// replace that with working, and none of the text is logged.
func TestKiroProgressFollowsTheWindow(t *testing.T) {
	const (
		thought = "secret-thought-body"
		file    = "SECRETFILEBODY"
		reply   = "synthetic-reply-body"
	)
	prev := kiroActivityOf
	kiroActivityOf = func(*kiro.Reader, string) (protocol.Activity, error) {
		return activityWorking, nil
	}
	t.Cleanup(func() { kiroActivityOf = prev })

	ws := t.TempDir()
	home := kiroTestHome(t, ws)
	n, logs := startKiroNode(t, home)
	srv := kirotest.Start(t, kiroToken)
	sub := n.Hub.Subscribe(64)
	sub.Watch(kiroSess, true)
	replies := make(chan string, 4)
	go func() {
		for ev := range sub.Events() {
			var d map[string]any
			if json.Unmarshal(ev.Data, &d) != nil {
				continue
			}
			if s, _ := d["reply"].(string); s != "" {
				replies <- s
			}
		}
	}()
	dialKiroBridge(t, n, []string{ws}, srv.Endpoint(1, ws))
	kiroWait(t, "the window connected", func() bool { return kiroConnected(n) == 1 })

	srv.Notify("_kiro/sessions/changed", map[string]any{
		"upserted": []map[string]any{{"sessionId": kiroSess, "status": "in_progress"}},
		"deleted":  []string{},
	})
	kiroWait(t, "the turn is running", func() bool { return n.kiro.status(kiroSess) == "in_progress" })

	update := func(u map[string]any) {
		t.Helper()
		srv.Notify("session/update", map[string]any{"sessionId": kiroSess, "update": u})
	}
	update(map[string]any{
		"sessionUpdate": "agent_thought_chunk",
		"content":       map[string]any{"type": "text", "text": thought},
	})
	kiroWait(t, "thinking", func() bool {
		a := n.activityOf(hostKiro, kiroSess)
		return a != nil && a.Kind == protocol.ActivityThinking
	})

	update(map[string]any{
		"sessionUpdate": "tool_call",
		"toolCallId":    "tc-live",
		"name":          "read_file",
		"kind":          "read",
		"status":        "in_progress",
		"title":         "Read README",
		"locations":     []any{map[string]any{"path": `C:\secret\README.md`}},
		"rawInput":      map[string]any{"path": `C:\secret\README.md`, "content": file},
		"rawOutput":     map[string]any{"text": file},
	})
	kiroWait(t, "the tool", func() bool {
		a := n.activityOf(hostKiro, kiroSess)
		return a != nil && a.Kind == protocol.ActivityTool && a.Name == "read_file" && a.Summary == "README.md"
	})
	n.kiroActivities()
	if a := n.activityOf(hostKiro, kiroSess); a == nil || a.Kind != protocol.ActivityTool || a.Summary != "README.md" {
		t.Fatalf("the poll replaced the tool: %+v", a)
	}

	update(map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "tc-live", "kind": "read", "status": "completed"})
	kiroWait(t, "the tool ended", func() bool {
		a := n.activityOf(hostKiro, kiroSess)
		return a != nil && a.Kind == protocol.ActivityWorking
	})
	update(map[string]any{
		"sessionUpdate": "agent_message_chunk",
		"content":       map[string]any{"type": "text", "text": reply},
	})
	kiroWait(t, "the line goes while the reply is written", func() bool {
		return n.activityOf(hostKiro, kiroSess) == nil
	})
	n.kiroActivities()
	if a := n.activityOf(hostKiro, kiroSess); a != nil {
		t.Fatalf("the poll put a line back under the reply: %+v", a)
	}
	select {
	case got := <-replies:
		if got != reply {
			t.Fatalf("reply %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the reply was not published")
	}

	res, err := doCodex(t, n, "kiro.conversation.read", map[string]any{"id": kiroSess})
	if err != nil || !strings.Contains(string(res), `"reply":"`+reply+`"`) {
		t.Fatalf("read %s %v", res, err)
	}
	kiroLine(t, home, map[string]any{"type": "assistant", "operationType": "Say", "content": reply})
	res, err = doCodex(t, n, "kiro.conversation.read", map[string]any{"id": kiroSess})
	if err != nil || strings.Contains(string(res), `"reply"`) {
		t.Fatalf("read after the file caught up %s %v", res, err)
	}
	if !strings.Contains(string(res), reply) {
		t.Fatalf("the saved reply is missing: %s", res)
	}
	for _, secret := range []string{thought, file, reply, kiroToken} {
		if strings.Contains(logs.String(), secret) {
			t.Fatalf("node.log holds a secret")
		}
	}
}
