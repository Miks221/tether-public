package dsh

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/Miks221/tether-public/internal/cursor/db"
)

func TestProjectMapsDSHEvents(t *testing.T) {
	raw, err := os.ReadFile("testdata/session.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Events []Event `json:"events"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	got := Project(doc.Events)
	if got.Generating || got.Reason != "completed" || got.Title != "Build" {
		t.Fatalf("fold: generating %v reason %q title %q", got.Generating, got.Reason, got.Title)
	}
	if len(got.Bubbles) != 4 {
		t.Fatalf("bubbles: %d", len(got.Bubbles))
	}
	want := []db.Bubble{
		{ID: "u1", RowID: 0, Role: "user", Text: "hello", CreatedAt: 1000},
		{ID: "a1", RowID: 2, Role: "assistant", Text: "hi there", CreatedAt: 1200},
		{ID: "c1", RowID: 3, Role: "tool", CreatedAt: 1300, Tool: &db.ToolCall{Name: "execute", Summary: "go test", Status: "failed"}},
		{ID: "qcall", RowID: 7, Role: "tool", CreatedAt: 1700, Tool: &db.ToolCall{Name: "ask_user_question", Summary: "Pick a color?"}},
	}
	for i, b := range want {
		g := got.Bubbles[i]
		if g.ID != b.ID || g.RowID != b.RowID || g.Role != b.Role || g.Text != b.Text || g.CreatedAt != b.CreatedAt {
			t.Fatalf("bubble %d: %+v", i, g)
		}
		if (g.Tool == nil) != (b.Tool == nil) || (g.Tool != nil && *g.Tool != *b.Tool) {
			t.Fatalf("tool %d: %+v", i, g.Tool)
		}
	}
	blob, _ := json.Marshal(got)
	for _, hidden := range []string{"thinking", "boom"} {
		if strings.Contains(string(blob), hidden) {
			t.Fatalf("projection kept %q", hidden)
		}
	}
	if len(got.Asks) != 1 || got.Asks[0].ToolCallID != "qcall" || got.Asks[0].Kind != "question" || got.Asks[0].Title != "Pick a color?" {
		t.Fatalf("ask: %+v", got.Asks)
	}
	if len(got.Asks[0].Options) != 2 || got.Asks[0].Options[0].Name != "Red" || got.Asks[0].Questions[0].ID != "q1" {
		t.Fatalf("ask options: %+v", got.Asks[0])
	}
	page := Page(got.Bubbles, db.ReadOptions{AfterRowID: 2, Limit: 50})
	if len(page.Bubbles) != 2 || page.Bubbles[0].RowID != 3 || page.NextAfterRowID != 7 {
		t.Fatalf("page: %+v", page)
	}
}

func TestProjectSkipsInjectedUserMessages(t *testing.T) {
	raw, _ := json.Marshal([]Event{
		{Type: "user/message", Seq: 1, Time: 1, Data: json.RawMessage(`{"id":"i","content":[{"type":"text","text":"catalog"}],"source":{"kind":"skill-catalog"}}`)},
		{Type: "user/message", Seq: 2, Time: 2, Data: json.RawMessage(`{"id":"u","content":[{"type":"text","text":"hello"}],"source":{"kind":"user"}}`)},
	})
	var events []Event
	if err := json.Unmarshal(raw, &events); err != nil {
		t.Fatal(err)
	}
	got := Project(events)
	if len(got.Bubbles) != 1 || got.Bubbles[0].Text != "hello" || got.Bubbles[0].Role != "user" {
		t.Fatalf("%+v", got.Bubbles)
	}
}

func TestQuestionTitleIsCapped(t *testing.T) {
	long := strings.Repeat("问", 400)
	raw, _ := json.Marshal(map[string]any{
		"callId": "q", "name": "ask_user_question",
		"arguments": map[string]any{"questions": []any{map[string]any{"id": "q1", "question": long}}},
	})
	got := Project([]Event{{Type: "tool/call", Seq: 1, Time: 1, Data: raw}})
	if len(got.Asks) != 1 || got.Asks[0].Oversize || got.Asks[0].Title != long {
		t.Fatalf("title len %d oversize %v", len(got.Asks[0].Title), got.Asks[0].Oversize)
	}
}
