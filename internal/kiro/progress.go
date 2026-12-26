package kiro

import (
	"encoding/json"
	"strings"

	"github.com/Miks221/tether-public/internal/cursor/db"
)

// What a session/update tells the phone. Kiro writes a tool into
// messages.jsonl only once it has finished, so the live line has to come
// from these updates while the tool still runs.
const (
	ProgressThinking = "thinking"
	ProgressTool     = "tool"
	ProgressReply    = "reply"
)

// Progress is one session/update the phone can show. A reply's text is the
// only body kept, and only so the phone can show it growing; thought text,
// file contents and tool output are dropped.
type Progress struct {
	Session string
	What    string // ProgressThinking, ProgressTool, ProgressReply
	ToolID  string
	Name    string
	Summary string
	Status  string // pending, in_progress, completed, failed; empty means it is running
	Text    string // a reply chunk; never a thought
}

// ParseProgress reads a session/update notification. Other methods, and
// updates that are not a thought, a tool call or a reply, are ignored.
func ParseProgress(in Incoming) (Progress, bool) {
	if in.Method != "session/update" || len(in.Params) == 0 {
		return Progress{}, false
	}
	var p struct {
		SessionID string `json:"sessionId"`
		Update    struct {
			SessionUpdate string          `json:"sessionUpdate"`
			Content       json.RawMessage `json:"content"`
			ToolCallID    string          `json:"toolCallId"`
			Title         string          `json:"title"`
			Name          string          `json:"name"`
			Kind          string          `json:"kind"`
			Status        string          `json:"status"`
			Locations     []struct {
				Path string `json:"path"`
			} `json:"locations"`
			RawInput struct {
				Command     string `json:"command"`
				Path        string `json:"path"`
				TargetFile  string `json:"targetFile"`
				URL         string `json:"url"`
				Query       string `json:"query"`
				Description string `json:"description"`
			} `json:"rawInput"`
		} `json:"update"`
	}
	if json.Unmarshal(in.Params, &p) != nil || !ValidID(p.SessionID) {
		return Progress{}, false
	}
	u := p.Update
	switch u.SessionUpdate {
	case "agent_thought_chunk":
		return Progress{Session: p.SessionID, What: ProgressThinking}, true
	case "agent_message_chunk":
		text := chunkText(u.Content)
		if text == "" {
			return Progress{}, false
		}
		text, _ = clip(text, db.MaxBubbleText)
		return Progress{Session: p.SessionID, What: ProgressReply, Text: text}, true
	case "tool_call", "tool_call_update":
		if u.Kind == "think" {
			return Progress{Session: p.SessionID, What: ProgressThinking}, true
		}
		if !toolCallPattern.MatchString(u.ToolCallID) {
			return Progress{}, false
		}
		name := u.Name
		if name == "" {
			name = u.Kind
		}
		name, _ = clip(oneLine(name), maxWord)
		if name == "" {
			name = "tool"
		}
		file := ""
		if len(u.Locations) > 0 {
			file = u.Locations[0].Path
		}
		summary := oneLine(toolSummary(u.Kind, u.Title, file, u.RawInput.Command, u.RawInput.Path, u.RawInput.TargetFile, u.RawInput.URL, u.RawInput.Query))
		if d := oneLine(u.RawInput.Description); d != "" {
			summary = d // the same line the jsonl open call shows while it runs
		}
		summary, _ = clip(summary, maxSummary)
		status, _ := clip(oneLine(u.Status), maxWord)
		return Progress{Session: p.SessionID, What: ProgressTool, ToolID: u.ToolCallID, Name: name, Summary: summary, Status: status}, true
	default:
		return Progress{}, false
	}
}

// chunkText is the text of a reply or thought chunk. Images and other
// parts are skipped. Thought callers drop the text.
func chunkText(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var one struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &one) == nil && (one.Type == "" || one.Type == "text") && one.Text != "" {
		return one.Text
	}
	var many []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &many) != nil {
		return ""
	}
	var b strings.Builder
	for _, c := range many {
		if c.Type == "" || c.Type == "text" {
			b.WriteString(c.Text)
		}
	}
	return b.String()
}

// JoinReply appends a reply chunk to what the phone has already, and stops
// at max bytes. trunc is set once the reply no longer fits.
func JoinReply(have string, trunc bool, delta string, max int) (string, bool) {
	if trunc || delta == "" || max <= 0 {
		return have, trunc || max <= 0 && delta != ""
	}
	if len(have) >= max {
		return have, true
	}
	next := have + delta
	if len(next) <= max {
		return next, false
	}
	cut, _ := clip(next, max)
	return cut, true
}
