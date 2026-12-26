package kiro

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Miks221/tether-public/internal/cursor/db"
)

const progSess = "sess_00000000-0000-4000-8000-0000000000b1"

func progressUpdate(t *testing.T, update any) Incoming {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"sessionId": progSess, "update": update})
	if err != nil {
		t.Fatal(err)
	}
	return Incoming{Method: "session/update", Params: raw}
}

func TestParseProgressThoughtToolAndReply(t *testing.T) {
	thought, ok := ParseProgress(progressUpdate(t, map[string]any{
		"sessionUpdate": "agent_thought_chunk",
		"content":       map[string]any{"type": "text", "text": "secret-thought"},
	}))
	if !ok || thought.What != ProgressThinking || thought.Session != progSess || thought.Text != "" {
		t.Fatalf("thought %+v %v", thought, ok)
	}

	reply, ok := ParseProgress(progressUpdate(t, map[string]any{
		"sessionUpdate": "agent_message_chunk",
		"content":       map[string]any{"type": "text", "text": "hello"},
	}))
	if !ok || reply.What != ProgressReply || reply.Text != "hello" {
		t.Fatalf("reply %+v %v", reply, ok)
	}
	parts, ok := ParseProgress(progressUpdate(t, map[string]any{
		"sessionUpdate": "agent_message_chunk",
		"content": []any{
			map[string]any{"type": "text", "text": "one"},
			map[string]any{"type": "image", "text": "nope"},
			map[string]any{"type": "text", "text": "two"},
		},
	}))
	if !ok || parts.Text != "onetwo" {
		t.Fatalf("parts %+v %v", parts, ok)
	}
	if _, ok := ParseProgress(progressUpdate(t, map[string]any{
		"sessionUpdate": "agent_message_chunk",
		"content":       map[string]any{"type": "text", "text": ""},
	})); ok {
		t.Fatal("an empty reply is not progress")
	}

	body := "SECRETFILEBODY"
	tool, ok := ParseProgress(progressUpdate(t, map[string]any{
		"sessionUpdate": "tool_call",
		"toolCallId":    "tc-live",
		"name":          "read_file",
		"kind":          "read",
		"status":        "in_progress",
		"title":         "Read README",
		"locations":     []any{map[string]any{"path": `C:\secret\README.md`}},
		"rawInput":      map[string]any{"path": `C:\secret\README.md`, "content": body},
		"rawOutput":     map[string]any{"text": body},
	}))
	if !ok || tool.What != ProgressTool || tool.ToolID != "tc-live" || tool.Name != "read_file" || tool.Status != "in_progress" || tool.Summary != "README.md" {
		t.Fatalf("tool %+v %v", tool, ok)
	}
	if strings.Contains(tool.Summary, body) || strings.Contains(tool.Name, body) {
		t.Fatal("file contents leaked into the tool line")
	}

	described, ok := ParseProgress(progressUpdate(t, map[string]any{
		"sessionUpdate": "tool_call",
		"toolCallId":    "tc-run",
		"name":          "execute_pwsh",
		"kind":          "execute",
		"status":        "",
		"rawInput":      map[string]any{"command": "go test ./...", "description": "Run the tests"},
	}))
	if !ok || described.Name != "execute_pwsh" || described.Summary != "Run the tests" || described.Status != "" {
		t.Fatalf("described %+v %v", described, ok)
	}

	done, ok := ParseProgress(progressUpdate(t, map[string]any{
		"sessionUpdate": "tool_call_update",
		"toolCallId":    "tc-live",
		"status":        "completed",
		"kind":          "read",
	}))
	if !ok || done.Status != "completed" || done.Name != "read" {
		t.Fatalf("done %+v %v", done, ok)
	}

	think, ok := ParseProgress(progressUpdate(t, map[string]any{
		"sessionUpdate": "tool_call",
		"toolCallId":    "tc-think",
		"kind":          "think",
		"status":        "in_progress",
	}))
	if !ok || think.What != ProgressThinking {
		t.Fatalf("think %+v %v", think, ok)
	}
}

func TestParseProgressIgnoresTheRest(t *testing.T) {
	if _, ok := ParseProgress(Incoming{Method: "session/request_permission", Params: []byte(`{"sessionId":"` + progSess + `"}`)}); ok {
		t.Fatal("an approval is not progress")
	}
	if _, ok := ParseProgress(progressUpdate(t, map[string]any{"sessionUpdate": "plan"})); ok {
		t.Fatal("a plan is not the live line")
	}
	raw, _ := json.Marshal(map[string]any{"sessionId": "not-a-session", "update": map[string]any{"sessionUpdate": "agent_thought_chunk"}})
	if _, ok := ParseProgress(Incoming{Method: "session/update", Params: raw}); ok {
		t.Fatal("a bad session id was kept")
	}
	if _, ok := ParseProgress(progressUpdate(t, map[string]any{"sessionUpdate": "tool_call", "toolCallId": "bad id"})); ok {
		t.Fatal("a bad tool id was kept")
	}
}

func TestJoinReplyStopsAtTheBubbleCap(t *testing.T) {
	got, trunc := JoinReply("ab", false, "cd", 3)
	if got != "abc" || !trunc {
		t.Fatalf("clip %q %v", got, trunc)
	}
	got, trunc = JoinReply(got, trunc, "ef", 3)
	if got != "abc" || !trunc {
		t.Fatalf("held %q %v", got, trunc)
	}
	long := strings.Repeat("名", db.MaxBubbleText)
	got, trunc = JoinReply("", false, long+"extra", db.MaxBubbleText)
	if !trunc || len(got) > db.MaxBubbleText || !strings.HasPrefix(got, "名") {
		t.Fatalf("cap len %d trunc %v", len(got), trunc)
	}
}
