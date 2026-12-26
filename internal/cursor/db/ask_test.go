package db

import (
	"context"
	"encoding/json"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

func askBubble(former map[string]any) []byte {
	raw, _ := json.Marshal(map[string]any{
		"bubbleId": "b1", "type": 2, "text": "", "createdAt": 1,
		"toolFormerData": former,
	})
	return raw
}

func askParams(questions []map[string]any, title string) string {
	doc := map[string]any{"questions": questions}
	if title != "" {
		doc["title"] = title
	}
	raw, _ := json.Marshal(doc)
	return string(raw)
}

func q(id, prompt string, opts ...[2]string) map[string]any {
	options := make([]map[string]any, 0, len(opts))
	for _, o := range opts {
		options = append(options, map[string]any{"id": o[0], "label": o[1]})
	}
	return map[string]any{"id": id, "prompt": prompt, "options": options}
}

func qm(id, prompt string, opts ...[2]string) map[string]any {
	m := q(id, prompt, opts...)
	m["allowMultiple"] = true
	return m
}

func former(status, params string, extra map[string]any) map[string]any {
	out := map[string]any{"name": askToolName, "params": params, "status": status, "toolCallId": "tc1"}
	for k, v := range extra {
		out[k] = v
	}
	return out
}

func mustAsk(t *testing.T, f map[string]any) *AskRecord {
	t.Helper()
	b, ok := decodeBubble(1, askBubble(f))
	if !ok || b.Tool == nil || b.Tool.Ask == nil {
		t.Fatalf("no ask: ok=%v tool=%+v", ok, b.Tool)
	}
	if b.Role != "tool" || b.Tool.Name != askToolName {
		t.Fatalf("row: %+v", b)
	}
	return b.Tool.Ask
}

func mustPlain(t *testing.T, f map[string]any) {
	t.Helper()
	b, ok := decodeBubble(1, askBubble(f))
	if !ok || b.Tool == nil {
		t.Fatalf("not a tool row: ok=%v tool=%+v", ok, b.Tool)
	}
	if b.Tool.Ask != nil {
		t.Fatalf("unexpected ask: %+v", b.Tool.Ask)
	}
}

func TestDecodeAskAnsweredSingle(t *testing.T) {
	p := askParams([]map[string]any{q("q1", "Which one?", [2]string{"a", "Alpha"}, [2]string{"b", "Beta"})}, "Pick")
	got := mustAsk(t, former("completed", p, map[string]any{
		"userDecision": "accepted",
		"result":       `{"answers":[{"questionId":"q1","selectedOptionIds":["b"]}]}`,
	}))
	want := &AskRecord{ID: "tc1", Title: "Pick", Questions: []AskAnswered{{Prompt: "Which one?", Answers: []string{"Beta"}}}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
}

func TestDecodeAskAnsweredMultiAndOther(t *testing.T) {
	p := askParams([]map[string]any{
		q("q1", "One?", [2]string{"a", "A"}, [2]string{"b", "B"}),
		qm("q2", "Many?", [2]string{"x", "X"}, [2]string{"y", "Y"}, [2]string{"z", "Z"}),
	}, "")
	got := mustAsk(t, former("completed", p, map[string]any{
		"result": `{"answers":[{"questionId":"q1","selectedOptionIds":["a"]},{"questionId":"q2","selectedOptionIds":["z","x","__freeform_other__"],"freeformText":"my own"}]}`,
	}))
	want := &AskRecord{ID: "tc1", Questions: []AskAnswered{
		{Prompt: "One?", Answers: []string{"A"}},
		{Prompt: "Many?", Answers: []string{"X", "Z"}, Other: "my own"},
	}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
}

func TestDecodeAskDropsUnknownOptionIDs(t *testing.T) {
	p := askParams([]map[string]any{q("q1", "Q", [2]string{"a", "A"})}, "")
	got := mustAsk(t, former("completed", p, map[string]any{
		"result": `{"answers":[{"questionId":"q1","selectedOptionIds":["nope","a"]}]}`,
	}))
	if !reflect.DeepEqual(got.Questions[0].Answers, []string{"A"}) {
		t.Fatalf("answers %+v", got.Questions[0].Answers)
	}
}

func TestDecodeAskIgnoresSelectionsUnlessSubmitted(t *testing.T) {
	p := askParams([]map[string]any{q("q1", "Q", [2]string{"a", "A"})}, "")
	got := mustAsk(t, former("completed", p, map[string]any{
		"additionalData": map[string]any{
			"status":            "completed",
			"currentSelections": map[string]any{"q1": []any{"a"}},
		},
	}))
	if !got.Skipped || got.Questions[0].Answers != nil || got.Questions[0].Other != "" {
		t.Fatalf("used selections without submitted: %+v", got)
	}
}

func TestDecodeAskFallsBackToSubmittedSelections(t *testing.T) {
	p := askParams([]map[string]any{q("q1", "Q", [2]string{"a", "A"}, [2]string{"b", "B"})}, "")
	got := mustAsk(t, former("completed", p, map[string]any{
		"additionalData": map[string]any{
			"status":            "submitted",
			"currentSelections": map[string]any{"q1": []any{"b", askOtherID}},
			"freeformTexts":     map[string]any{"q1": "typed"},
		},
	}))
	want := []AskAnswered{{Prompt: "Q", Answers: []string{"B"}, Other: "typed"}}
	if !reflect.DeepEqual(got.Questions, want) {
		t.Fatalf("got %+v", got.Questions)
	}
}

func TestDecodeAskPendingHasNoAsk(t *testing.T) {
	p := askParams([]map[string]any{q("q1", "Q", [2]string{"a", "A"})}, "")
	mustPlain(t, former("pending", p, map[string]any{
		"additionalData": map[string]any{"status": "pending"},
	}))
	mustPlain(t, former("completed", p, map[string]any{
		"additionalData": map[string]any{"status": "pending", "currentSelections": map[string]any{"q1": []any{"a"}}},
	}))
	mustPlain(t, former("in_progress", p, nil))
}

func TestDecodeAskSkipped(t *testing.T) {
	p := askParams([]map[string]any{q("q1", "Skip me?", [2]string{"a", "A"})}, "T")
	got := mustAsk(t, former("completed", p, map[string]any{"userDecision": "rejected"}))
	if !got.Skipped || got.Title != "T" || len(got.Questions) != 1 || got.Questions[0].Prompt != "Skip me?" || got.Questions[0].Answers != nil {
		t.Fatalf("skipped: %+v", got)
	}
	got = mustAsk(t, former("completed", p, nil))
	if !got.Skipped || got.Questions[0].Prompt != "Skip me?" {
		t.Fatalf("finished with no answers: %+v", got)
	}
}

func TestDecodeAskMalformedParamsIsPlainRow(t *testing.T) {
	mustPlain(t, former("completed", "{", map[string]any{"userDecision": "accepted"}))
	mustPlain(t, former("completed", `"not-object"`, nil))
	mustPlain(t, former("completed", `{"title":"x"}`, map[string]any{"userDecision": "accepted"}))
	mustPlain(t, map[string]any{"name": "read_file", "params": `{"path":"a.go"}`, "status": "completed"})
}

func TestDecodeAskParamsTooLarge(t *testing.T) {
	huge := `{"questions":[{"id":"q1","prompt":"` + strings.Repeat("x", maxAskParams) + `","options":[{"id":"a","label":"A"}]}]}`
	got := mustAsk(t, former("completed", huge, map[string]any{
		"result": `{"answers":[{"questionId":"q1","selectedOptionIds":["a"]}]}`,
	}))
	raw, _ := json.Marshal(got)
	if !got.Oversize || got.Title != "" || len(got.Questions) != 0 || strings.Contains(string(raw), "xxx") {
		t.Fatalf("huge params %s", raw)
	}
}

func TestDecodeAskKeepsLongText(t *testing.T) {
	longPrompt := strings.Repeat("p", 20000)
	longTitle := strings.Repeat("t", 20000)
	p := askParams([]map[string]any{q("q1", longPrompt, [2]string{"a", strings.Repeat("A", 2000)})}, longTitle)
	got := mustAsk(t, former("completed", p, map[string]any{
		"result": `{"answers":[{"questionId":"q1","selectedOptionIds":["a"]}]}`,
	}))
	if got.Oversize || got.Truncated || got.Title != longTitle || got.Questions[0].Prompt != longPrompt || got.Questions[0].Answers[0] != strings.Repeat("A", 2000) {
		t.Fatalf("cut: title %d prompt %d oversize %v", len(got.Title), len(got.Questions[0].Prompt), got.Oversize)
	}

	opts := make([][2]string, 40)
	for i := range opts {
		opts[i] = [2]string{"o" + strconv.Itoa(i), "label " + strconv.Itoa(i)}
	}
	got = mustAsk(t, former("completed", askParams([]map[string]any{q("q1", "Q", opts...)}, ""), map[string]any{
		"result": `{"answers":[{"questionId":"q1","selectedOptionIds":["o39"]}]}`,
	}))
	if got.Oversize || len(got.Questions) != 1 || got.Questions[0].Answers[0] != "label 39" {
		t.Fatalf("40 options %+v", got)
	}

	qs := make([]map[string]any, 30)
	for i := range qs {
		qs[i] = q("q"+strconv.Itoa(i), "Qn"+strconv.Itoa(i), [2]string{"a", "A"})
	}
	got = mustAsk(t, former("completed", askParams(qs, ""), map[string]any{
		"result": `{"answers":[{"questionId":"q0","selectedOptionIds":["a"]}]}`,
	}))
	if got.Oversize || got.Truncated || len(got.Questions) != 30 || got.Questions[29].Prompt != "Qn29" {
		t.Fatalf("questions: n=%d oversize=%v", len(got.Questions), got.Oversize)
	}
}

func TestDecodeAskOddQuestionEntries(t *testing.T) {
	p := `{"questions":[1,null,"x",{"id":"q1","prompt":"Q","options":["bad",{"id":"a","label":"A"},{"id":1}]},{"prompt":"no id"}]}`
	got := mustAsk(t, former("completed", p, map[string]any{
		"result": `{"answers":[{"questionId":"q1","selectedOptionIds":["a","nope"]}]}`,
	}))
	if got.Questions[0].Prompt != "Q" || !reflect.DeepEqual(got.Questions[0].Answers, []string{"A"}) {
		t.Fatalf("odd JSON: %+v", got)
	}
}

func TestDecodeAskUTF16Supplementary(t *testing.T) {
	const emoji = "😀" // one rune, two UTF-16 units
	prompt := strings.Repeat(emoji, 20)
	p := askParams([]map[string]any{q("q1", prompt, [2]string{"a", "A"})}, "")
	got := mustAsk(t, former("completed", p, map[string]any{
		"result": `{"answers":[{"questionId":"q1","selectedOptionIds":["a"]}]}`,
	}))
	if got.Truncated || got.Oversize || got.Questions[0].Prompt != prompt {
		t.Fatalf("emoji changed: %q oversize=%v", got.Questions[0].Prompt, got.Oversize)
	}
}

func TestDecodeAskTotalBudget(t *testing.T) {
	qs := make([]map[string]any, 20)
	for i := range qs {
		qs[i] = q("q"+strconv.Itoa(i), strings.Repeat("x", 2000), [2]string{"a", "A"})
	}
	got := mustAsk(t, former("completed", askParams(qs, ""), map[string]any{
		"result": `{"answers":[{"questionId":"q0","selectedOptionIds":["a"]}]}`,
	}))
	n := len(got.Title)
	for _, q := range got.Questions {
		n += len(q.Prompt) + len(q.Other)
		for _, a := range q.Answers {
			n += len(a)
		}
	}
	if got.Truncated || got.Oversize || n > maxAskForm || len(got.Questions) != 20 || got.Questions[19].Prompt != strings.Repeat("x", 2000) {
		t.Fatalf("budget: bytes=%d oversize=%v questions=%d", n, got.Oversize, len(got.Questions))
	}
}

func TestDecodeAskOversizeDropsTheText(t *testing.T) {
	qs := make([]map[string]any, maxAskQuestions+1)
	for i := range qs {
		qs[i] = q("q"+strconv.Itoa(i), "secret-prompt", [2]string{"a", "secret-label"})
	}
	got := mustAsk(t, former("completed", askParams(qs, "secret-title"), map[string]any{
		"result": `{"answers":[{"questionId":"q0","selectedOptionIds":["a"]}]}`,
	}))
	raw, _ := json.Marshal(got)
	if !got.Oversize || got.Title != "" || len(got.Questions) != 0 || strings.Contains(string(raw), "secret") {
		t.Fatalf("oversize %s", raw)
	}
}

func TestDecodeAskHugeAdditionalDataIsPlain(t *testing.T) {
	p := askParams([]map[string]any{q("q1", "Q", [2]string{"a", "A"})}, "")
	mustPlain(t, former("completed", p, map[string]any{
		"additionalData": map[string]any{"status": "pending", "pad": strings.Repeat("x", maxAskParams)},
	}))
}

func TestDecodeAskIgnoresHugeResult(t *testing.T) {
	p := askParams([]map[string]any{q("q1", "Q", [2]string{"a", "A"})}, "")
	got := mustAsk(t, former("completed", p, map[string]any{
		"result": `{"answers":[{"questionId":"q1","selectedOptionIds":["a"],"freeformText":"` + strings.Repeat("x", maxAskParams) + `"}]}`,
	}))
	raw, _ := json.Marshal(got)
	if !got.Oversize || got.Title != "" || len(got.Questions) != 0 || strings.Contains(string(raw), "\"Q\"") {
		t.Fatalf("huge result %s", raw)
	}
}

func TestDecodeAskParamsAsObject(t *testing.T) {
	got := mustAsk(t, map[string]any{
		"name": "ask_question", "status": "completed", "toolCallId": "tc-obj",
		"params": map[string]any{"title": "T", "questions": []any{q("q1", "Q", [2]string{"a", "A"})}},
		"result": map[string]any{"answers": []any{map[string]any{"questionId": "q1", "selectedOptionIds": []any{"a"}}}},
	})
	if got.ID != "tc-obj" || got.Title != "T" || !reflect.DeepEqual(got.Questions[0].Answers, []string{"A"}) {
		t.Fatalf("object params: %+v", got)
	}
}

func TestReadAskQuestionOnFinishedCall(t *testing.T) {
	f := newFixture(t)
	f.composer(t, "c1", "One", "", 1_000, "completed", 2, false)
	f.user(t, "c1", "b1", "synthetic question one", base)
	p := askParams([]map[string]any{q("q1", "Which?", [2]string{"a", "Alpha"})}, "Pick")
	f.put(t, "bubbleId:c1:b2", map[string]any{
		"_v": 3, "bubbleId": "b2", "type": 2, "text": "", "capabilityType": 15,
		"toolFormerData": map[string]any{
			"name": askToolName, "params": p, "status": "completed", "toolCallId": "tc-read",
			"result": `{"answers":[{"questionId":"q1","selectedOptionIds":["a"]}]}`,
		},
		"createdAt": base.Add(time.Second).UTC().Format("2006-01-02T15:04:05.000Z"),
	})
	r := openReader(t, f.path)
	page, err := r.Read(context.Background(), "c1", ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Bubbles) != 2 || page.Bubbles[1].Tool == nil || page.Bubbles[1].Tool.Ask == nil {
		t.Fatalf("page: %+v", page.Bubbles)
	}
	ask := page.Bubbles[1].Tool.Ask
	if ask.ID != "tc-read" || ask.Title != "Pick" || ask.Questions[0].Answers[0] != "Alpha" {
		t.Fatalf("ask: %+v", ask)
	}
}
