package rpc

import (
	"encoding/json"
	"strconv"
	"strings"

	"github.com/Miks221/tether-public/internal/cursor/hooks"
)

// ProgressFields is optional. Only registered tool variants and their
// named arguments can contribute a summary. No result or reasoning field
// is part of this layout.
type ProgressFields struct {
	Completed, Thinking, Thought                    string
	SummaryStarted, SummaryCompleted, StepCompleted string
	CallID, Call, ToolID, Args                      string
	TaskID, WaitMS                                  string
	Tools                                           map[string]LiveTool
}

type LiveTool struct {
	Name, First, Second string
	Wait                bool
}

func (p ProgressFields) validate(seen map[string]bool, bad func(string, ...any) error) error {
	fields := []string{p.Completed, p.Thinking, p.Thought, p.SummaryStarted, p.SummaryCompleted, p.StepCompleted, p.CallID, p.Call, p.ToolID, p.Args, p.TaskID, p.WaitMS}
	if p.Tools == nil && strings.Join(fields, "") == "" {
		return nil
	}
	for _, field := range fields {
		if !reField.MatchString(field) || seen[field] {
			return bad("attach progress field")
		}
		seen[field] = true
	}
	if len(p.Tools) == 0 || len(p.Tools) > maxTable {
		return bad("attach progress tools")
	}
	for key, t := range p.Tools {
		if !reField.MatchString(key) || key == p.ToolID || !reMethod.MatchString(t.Name) ||
			t.First != "" && !reField.MatchString(t.First) ||
			t.Second != "" && (!reField.MatchString(t.Second) || t.First == "" || t.Second == t.First) ||
			t.Wait && t.First != "" {
			return bad("attach progress tool")
		}
	}
	return nil
}

type ProgressKind uint8

const (
	ToolPartial ProgressKind = iota + 1
	ToolStarted
	ToolCompleted
	ThinkingStarted
	ThinkingCompleted
	SummaryStarted
	SummaryCompleted
	StepCompleted
)

// Progress carries no argument fragments. CallID joins starts to ends in
// memory only. Only Name and Summary are for display.
type Progress struct {
	Kind                  ProgressKind
	CallID, Name, Summary string
}

func progressID(raw json.RawMessage) string {
	var id string
	if len(raw) > 1024 || json.Unmarshal(raw, &id) != nil || len(id) > 256 {
		return ""
	}
	return strings.TrimSpace(id)
}

func (p ProgressFields) tool(raw json.RawMessage, kind ProgressKind) *Progress {
	var update, call map[string]json.RawMessage
	if p.Completed == "" || json.Unmarshal(raw, &update) != nil {
		return nil
	}
	id := progressID(update[p.CallID])
	if kind == ToolCompleted && id != "" {
		return &Progress{Kind: kind, CallID: id}
	}
	if json.Unmarshal(update[p.Call], &call) != nil {
		return nil
	}
	if id == "" {
		id = progressID(call[p.ToolID])
	}
	if id == "" {
		return nil // cannot retire this call reliably
	}
	ev := &Progress{Kind: kind, CallID: id}
	if kind == ToolCompleted {
		return ev
	}
	var spec LiveTool
	var body json.RawMessage
	for field, value := range call {
		if t, ok := p.Tools[field]; ok && attachPresent(value) {
			if body != nil {
				return nil // ambiguous oneof
			}
			spec, body = t, value
		}
	}
	var tool, args map[string]json.RawMessage
	if json.Unmarshal(body, &tool) != nil {
		return nil
	}
	ev.Name = spec.Name
	if kind == ToolPartial || (!spec.Wait && spec.First == "") || json.Unmarshal(tool[p.Args], &args) != nil {
		return ev
	}
	if spec.Wait {
		ev.Summary = waitSummary(args[p.TaskID], args[p.WaitMS])
		return ev
	}
	for _, key := range []string{spec.First, spec.Second} {
		var s string
		if key != "" && json.Unmarshal(args[key], &s) == nil && strings.TrimSpace(s) != "" {
			ev.Summary = hooks.ToolSummary(map[string]any{"description": s})
			break
		}
	}
	return ev
}

// Keep a human-readable upper bound, not an estimate of remaining time.
// The task identifier and any output-matching expression stay private.
func waitSummary(task, timeout json.RawMessage) string {
	target := "task"
	if id := progressID(task); id != "" {
		target = "agent"
		if strings.Trim(id, "0123456789") == "" {
			target = "shell"
		}
	}
	value, _ := jsonText(timeout)
	if ms, err := strconv.ParseUint(value, 10, 32); err == nil && ms > 0 {
		target += " (up to " + strconv.FormatUint((ms+999)/1000, 10) + "s)"
	}
	return target
}
