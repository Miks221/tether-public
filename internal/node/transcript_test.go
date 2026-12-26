package node

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConversationReadOfACitationReturnsTextOnly(t *testing.T) {
	n, logs := newTestNode(t)
	root := t.TempDir()
	n.SetTranscriptRoot(root)
	id := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	dir := filepath.Join(root, "desk", "agent-transcripts", id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	body := "{\"role\":\"user\",\"message\":{\"content\":[{\"type\":\"text\",\"text\":\"列出角色\"}]}}\n" +
		"{\"role\":\"assistant\",\"message\":{\"content\":[{\"type\":\"text\",\"text\":\"列表在这里\"},{\"type\":\"tool_use\",\"name\":\"Shell\",\"input\":{\"command\":\"go test ./internal/node\"}}]}}\n"
	if err := os.WriteFile(filepath.Join(dir, id+".jsonl"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := call(t, n, "conversation.read", `{"transcript":"`+id+`"}`)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(got)
	if !strings.Contains(string(raw), "列出角色") || !strings.Contains(string(raw), "列表在这里") || strings.Contains(string(raw), "go test") {
		t.Fatalf("preview: %s", raw)
	}
	if strings.Contains(logs.String(), "列出角色") || strings.Contains(logs.String(), "go test") {
		t.Fatalf("the preview was written to the log:\n%s", logs.String())
	}
	if _, err := call(t, n, "conversation.read", `{"id":"c1","transcript":"`+id+`"}`); code(err) != "bad_request" {
		t.Fatalf("two reads at once: %v", err)
	}
	if _, err := call(t, n, "conversation.read", `{"transcript":"../`+id+`"}`); code(err) != "bad_request" {
		t.Fatalf("a path was accepted: %v", err)
	}
}
