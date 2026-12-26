package transcript

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const citeID = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"

func writeTranscript(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestPreviewShowsTextAndLeavesToolArgumentsOut(t *testing.T) {
	root := t.TempDir()
	body := `{"role":"user","message":{"content":[{"type":"text","text":"列出角色"}]}}
{"role":"assistant","message":{"content":[{"type":"text","text":"列表在这里"},{"type":"tool_use","name":"Shell","input":{"command":"go test ./internal/node"}}]}}
{"type":"turn_ended","status":"success"}
`
	writeTranscript(t, filepath.Join(root, "desk", "agent-transcripts", citeID, citeID+".jsonl"), body)
	got, err := Read(context.Background(), root, citeID)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Found || got.Cut || len(got.Lines) != 2 {
		t.Fatalf("preview: %+v", got)
	}
	if got.Lines[0].Role != "user" || got.Lines[0].Text != "列出角色" || got.Lines[1].Text != "列表在这里" {
		t.Fatalf("lines: %+v", got.Lines)
	}
	if strings.Contains(mustJSON(t, got), "go test") {
		t.Fatal("a tool argument reached the preview")
	}
}

func TestPreviewReadsASubagentAndKeepsTheOpeningRequest(t *testing.T) {
	root := t.TempDir()
	parent := "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	var b strings.Builder
	b.WriteString(`{"role":"user","message":{"content":[{"type":"text","text":"开头的要求"}]}}` + "\n")
	for i := range 12 {
		b.WriteString(`{"role":"assistant","message":{"content":[{"type":"text","text":"第` + string(rune('a'+i)) + `段"}]}}` + "\n")
	}
	writeTranscript(t, filepath.Join(root, "desk", "agent-transcripts", parent, "subagents", citeID+".jsonl"), b.String())
	got, err := Read(context.Background(), root, citeID)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Found || !got.Cut {
		t.Fatalf("preview: %+v", got)
	}
	if got.Lines[0].Text != "开头的要求" {
		t.Fatalf("the opening request was dropped: %+v", got.Lines)
	}
	if len(got.Lines) != maxTail+1 || !got.Gap {
		t.Fatalf("%d lines (gap %v), want the opening one plus %d and the gap between", len(got.Lines), got.Gap, maxTail)
	}
}

// A user line is split as the thread splits a user message, and every line
// keeps its paragraphs and markdown.
func TestPreviewSplitsTheRequestAndKeepsMarkdown(t *testing.T) {
	root := t.TempDir()
	body := `{"role":"user","message":{"content":[{"type":"text","text":"<timestamp>Tuesday 4:13 PM</timestamp>\n<user_query>只读梳理\n\n- 一\n- 二</user_query>"}]}}
{"role":"assistant","message":{"content":[{"type":"text","text":"## 结论\n\n\n\n**队列**在 ` + "`internal/queue`" + `。\n\n- 一\n- 二"}]}}
`
	writeTranscript(t, filepath.Join(root, "desk", "agent-transcripts", citeID, citeID+".jsonl"), body)
	got, err := Read(context.Background(), root, citeID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Lines) != 2 || got.Gap || got.Cut {
		t.Fatalf("preview: %+v", got)
	}
	if u := got.Lines[0]; u.Text != "只读梳理\n\n- 一\n- 二" || u.Context != "Tuesday 4:13 PM" {
		t.Fatalf("request: %+v", u)
	}
	if a := got.Lines[1]; a.Text != "## 结论\n\n**队列**在 `internal/queue`。\n\n- 一\n- 二" || a.Context != "" {
		t.Fatalf("reply: %+v", a)
	}
}

func TestPreviewPrefersTheAgentsOwnFile(t *testing.T) {
	root := t.TempDir()
	own := filepath.Join(root, "desk", "agent-transcripts", citeID, citeID+".jsonl")
	other := filepath.Join(root, "desk", "agent-transcripts", "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", "subagents", citeID+".jsonl")
	writeTranscript(t, own, `{"role":"user","message":{"content":[{"type":"text","text":"自己的"}]}}`+"\n")
	writeTranscript(t, other, `{"role":"user","message":{"content":[{"type":"text","text":"别人的"}]}}`+"\n")
	got, err := Read(context.Background(), root, citeID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Lines) != 1 || got.Lines[0].Text != "自己的" {
		t.Fatalf("lines: %+v", got.Lines)
	}
}

func TestPreviewRejectsAnIdThatCouldBeAPath(t *testing.T) {
	root := t.TempDir()
	for _, id := range []string{"", "../" + citeID, citeID + ".jsonl", "AAAAAAAA-AAAA-4AAA-8AAA-AAAAAAAAAAAA", citeID + "/x"} {
		if _, err := Read(context.Background(), root, id); err != ErrBadID {
			t.Fatalf("%q: %v", id, err)
		}
	}
	if got, err := Read(context.Background(), root, citeID); err != nil || got.Found {
		t.Fatalf("missing: %+v %v", got, err)
	}
}

func TestPreviewIgnoresATranscriptLinkedFromOutside(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	real := filepath.Join(outside, citeID+".jsonl")
	writeTranscript(t, real, `{"role":"user","message":{"content":[{"type":"text","text":"外面的"}]}}`+"\n")
	link := filepath.Join(root, "desk", "agent-transcripts", citeID, citeID+".jsonl")
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, link); err != nil {
		t.Skip("symlinks are not available here")
	}
	got, err := Read(context.Background(), root, citeID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Found {
		t.Fatal("a link that leaves the tree was read")
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
