package codex

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestRolloutCitationMarkup(t *testing.T) {
	const reply = `成立。\ue200cite\ue202turn1view3\ue202turn1view0\ue201 下一句\ue200visualize\ue202{\"path\":\"/tmp/v/a b.html\",\"mode\":\"wide\"}\ue201\ue200image_group\ue202{}\ue201`
	lines := []string{
		event("task_started", `,"turn_id":"t1"`),
		completed(`{"type":"AgentMessage","id":"m1","content":[{"type":"Text","text":"` + reply + `"}],"phase":"final_answer"}`),
	}
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	writeLines(t, path, lines, "")
	f := &rollout{path: path}
	if err := f.update(); err != nil {
		t.Fatal(err)
	}
	// the sources come on a later line: until then the citation is dropped
	if got := f.bubbles[0].Text; got != "成立。 下一句[a b.html](/tmp/v/a%20b.html)" {
		t.Fatalf("before the sources %q", got)
	}
	lines = append(lines, `{"timestamp":"2026-10-23T06:31:58.259Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"`+reply+`","annotations":[`+
		`{"type":"url_citation","start_index":3,"end_index":31,"title":"Add [DingTalk] provider","url":"https://docs.example.com/docs/a_(b)"},`+
		`{"type":"url_citation","start_index":3,"end_index":31,"title":"","url":"https://example.com/x"},`+
		`{"type":"url_citation","start_index":3,"end_index":31,"title":"bad","url":"javascript:alert(1)"},`+
		`{"type":"url_citation","start_index":40,"end_index":44,"title":"elsewhere","url":"https://other.example/"}]}]}}`)
	writeLines(t, path, lines, "")
	if err := f.update(); err != nil {
		t.Fatal(err)
	}
	want := "成立。 [Add (DingTalk) provider](https://docs.example.com/docs/a_%28b%29) [example.com](https://example.com/x) 下一句[a b.html](/tmp/v/a%20b.html)"
	if got := f.bubbles[0].Text; got != want {
		t.Fatalf("with the sources\n got %q\nwant %q", got, want)
	}
	if strings.ContainsAny(f.bubbles[0].Text, "\ue200\ue201\ue202") {
		t.Fatal("markup left in the text")
	}
}

func TestRenderMarkupLeftOpen(t *testing.T) {
	if got := renderMarkup("a\ue200cite\ue202turn1", nil); got != "acite"+"turn1" {
		t.Fatalf("open markup %q", got)
	}
	if got := renderMarkup("plain", nil); got != "plain" {
		t.Fatalf("plain %q", got)
	}
}
