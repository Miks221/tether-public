package rpc

import (
	"strings"
	"testing"
)

func progressClient() *Client {
	c := settledClient()
	c.cfg.Profile.Attach.Progress = ProgressFields{
		Completed: "toolCallCompleted", Thinking: "thinkingDelta", Thought: "thinkingCompleted",
		SummaryStarted: "summaryStarted", SummaryCompleted: "summaryCompleted", StepCompleted: "stepCompleted",
		CallID: "callId", Call: "toolCall", ToolID: "toolCallId", Args: "args",
		TaskID: "taskId", WaitMS: "blockUntilMs",
		Tools: map[string]LiveTool{
			"shellToolCall": {Name: "Shell", First: "description", Second: "command"},
			"editToolCall":  {Name: "Edit", First: "path"},
			"awaitToolCall": {Name: "Await", Wait: true},
		},
	}
	return c
}

func TestAttachProgress(t *testing.T) {
	c := progressClient()
	long := strings.Repeat("测", 200)
	for _, tt := range []struct {
		update   string
		boundary bool
		want     Progress
	}{
		{`"summaryStarted":{}`, false, Progress{Kind: SummaryStarted}},
		{`"summaryCompleted":{"hookMessage":"PRIVATE"}`, false, Progress{Kind: SummaryCompleted}},
		{`"stepCompleted":{"stepId":"9"}`, false, Progress{Kind: StepCompleted}},
		{`"thinkingDelta":{"text":"PRIVATE"}`, false, Progress{Kind: ThinkingStarted}},
		{`"thinkingCompleted":{"signature":"PRIVATE"}`, false, Progress{Kind: ThinkingCompleted}},
		{`"partialToolCall":{"callId":"a","argsTextDelta":"PRIVATE","toolCall":{"shellToolCall":{"args":{"command":"PRIVATE"}}}}`, true, Progress{ToolPartial, "a", "Shell", ""}},
		{`"toolCallStarted":{"callId":"a","toolCall":{"shellToolCall":{"args":{"command":"PRIVATE","description":"  test\n  packages "},"result":"PRIVATE"}}}`, true, Progress{ToolStarted, "a", "Shell", "test packages"}},
		{`"toolCallStarted":{"callId":"b","toolCall":{"shellToolCall":{"args":{"command":"go test","description":" "}}}}`, true, Progress{ToolStarted, "b", "Shell", "go test"}},
		{`"toolCallStarted":{"toolCall":{"toolCallId":"c","editToolCall":{"args":{"path":"` + long + `","text":"PRIVATE","description":"PRIVATE"}}}}`, true, Progress{ToolStarted, "c", "Edit", strings.Repeat("测", 159) + "…"}},
		{`"toolCallStarted":{"callId":"d","toolCall":{"awaitToolCall":{"args":{"taskId":"12345","blockUntilMs":240000,"regex":"PRIVATE"}}}}`, true, Progress{ToolStarted, "d", "Await", "shell (up to 240s)"}},
		{`"toolCallStarted":{"callId":"e","toolCall":{"awaitToolCall":{"args":{"taskId":"PRIVATE","blockUntilMs":"1001"}}}}`, true, Progress{ToolStarted, "e", "Await", "agent (up to 2s)"}},
		{`"toolCallStarted":{"callId":"f","toolCall":{"awaitToolCall":{"args":{"blockUntilMs":-1}}}}`, true, Progress{ToolStarted, "f", "Await", "task"}},
		{`"toolCallCompleted":{"callId":"d","toolCall":{"awaitToolCall":{"result":"PRIVATE"}}}`, false, Progress{Kind: ToolCompleted, CallID: "d"}},
		{`"toolCallCompleted":{"toolCall":{"toolCallId":"a"}}`, false, Progress{Kind: ToolCompleted, CallID: "a"}},
	} {
		ev, ok := c.attachEvent([]byte(`{"interactionUpdate":{` + tt.update + `}}`))
		if !ok || ev.Progress == nil || *ev.Progress != tt.want || ev.Boundary != tt.boundary || ev.Text != "" {
			t.Errorf("want %+v boundary=%v; got %+v boundary=%v", tt.want, tt.boundary, ev.Progress, ev.Boundary)
		}
	}
	for _, raw := range []string{
		`{"toolCall":{"shellToolCall":{"args":{"command":"PRIVATE"}}}}`,
		`{"callId":"x","toolCall":{"unknown":{"args":{"path":"PRIVATE"}}}}`,
		`{"callId":"x","toolCall":{"shellToolCall":{},"editToolCall":{}}}`,
		`{"callId":"x","toolCall":{"shellToolCall":"PRIVATE"}}`,
	} {
		ev, ok := c.attachEvent([]byte(`{"interactionUpdate":{"toolCallStarted":` + raw + `}}`))
		if !ok || ev != (TextEvent{Boundary: true}) {
			t.Errorf("unrecognized call was more than a boundary: %+v", ev)
		}
	}
}

func TestAttachProgressLayout(t *testing.T) {
	profile := progressClient().cfg.Profile
	bad := func(s string, args ...any) error { return ErrBadProfile }
	if err := profile.validateAttach(bad); err != nil {
		t.Fatal(err)
	}
	cloned := profile.clone()
	delete(profile.Attach.Progress.Tools, "awaitToolCall")
	if len(cloned.Attach.Progress.Tools) != 3 {
		t.Fatal("profile shares live tool map")
	}
	for _, change := range []func(*ProgressFields){
		func(p *ProgressFields) { p.Completed = "textDelta" },
		func(p *ProgressFields) { p.Args = "" },
		func(p *ProgressFields) { p.StepCompleted = p.Thinking },
		func(p *ProgressFields) { p.Tools["malformed"] = LiveTool{Name: "Bad", First: "a.b"} },
	} {
		p := cloned.clone()
		change(&p.Attach.Progress)
		if p.validateAttach(bad) == nil {
			t.Fatal("accepted malformed progress layout")
		}
	}
}
