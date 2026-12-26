package dsh

import (
	"encoding/json"
	"strings"

	"github.com/Miks221/tether-public/internal/cursor/db"
)

// Tool summaries stop at 200 bytes and session titles at 500. A question
// keeps its text up to the same outer bound as a Cursor ask; past that the
// form is oversize and carries none of it.
const (
	maxDetail = 500
	// MaxDetail is the session-title cap.
	MaxDetail       = maxDetail
	maxSummary      = 200
	askFormMax      = 96 << 10
	askQuestionsMax = 128
	askOptionsMax   = 256
)

// Ask is one question DSH is waiting on. The page renders kind "question".
type Ask struct {
	ToolCallID string   `json:"tool_call_id"`
	Kind       string   `json:"kind"`
	Tool       string   `json:"tool,omitempty"`
	Title      string   `json:"title"`
	Detail     string   `json:"detail,omitempty"`
	Oversize   bool     `json:"oversize,omitempty"`
	Options    []Option `json:"options"`
	// Questions keeps each part's id and option labels so an answer can be
	// built without another read. The page does not show this field.
	Questions []Question `json:"questions,omitempty"`
	// Orig is the bridge's id when the node shows a stand-in in ToolCallID.
	Orig string `json:"-"`
}

// Option is a suggested answer. The page fills the reply from Name.
type Option struct {
	Name string `json:"name"`
}

// Question is one part of an ask_user_question call.
type Question struct {
	ID      string   `json:"id"`
	Options []string `json:"options"`
}

// qpart is a question while it is being folded. Text becomes the card title
// and is not repeated on Question.
type qpart struct {
	id      string
	text    string
	options []string
}

// Event is one DSH session-log record. Data is the raw payload.
type Event struct {
	Type      string          `json:"type"`
	Seq       int64           `json:"seq"`
	Time      int64           `json:"time"`
	Data      json.RawMessage `json:"data"`
	Ignorable bool            `json:"ignorable,omitempty"`
}

// Projection is a session log folded into tether's conversation shape.
type Projection struct {
	Bubbles    []db.Bubble
	Generating bool
	Reason     string
	Asks       []Ask
	Title      string
}

type block struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type dshMessage struct {
	ID      string  `json:"id"`
	Content []block `json:"content"`
	Source  struct {
		Kind   string `json:"kind"`
		CallID string `json:"callId"`
	} `json:"source"`
}

// Project folds events the way the bridge does: user and assistant text,
// reasoning left out, tool calls as tool rows. Question cards are
// ask_user_question calls that no later result or reply has settled.
func Project(events []Event) Projection {
	var out Projection
	tools := map[string]int{}
	asks := map[string]Ask{}
	var order []string
	for _, ev := range events {
		if ev.Ignorable {
			continue
		}
		switch ev.Type {
		case "turn/start":
			out.Generating = true
		case "turn/end":
			out.Generating = false
			var data struct {
				Reason struct {
					Kind string `json:"kind"`
				} `json:"reason"`
			}
			_ = json.Unmarshal(ev.Data, &data)
			out.Reason = data.Reason.Kind
		case "session/title":
			var data struct {
				Title string `json:"title"`
			}
			if json.Unmarshal(ev.Data, &data) == nil && data.Title != "" {
				out.Title, _ = clip(oneLine(data.Title), maxDetail)
			}
		case "user/message":
			var msg dshMessage
			if json.Unmarshal(ev.Data, &msg) != nil {
				continue
			}
			if msg.Source.Kind == "user-question-reply" {
				if msg.Source.CallID != "" {
					delete(asks, msg.Source.CallID)
				}
				continue
			}
			// Harness injections (instructions, skill catalog, runtime context)
			// are user-role rows with their own source kind. Only the person's
			// messages are the conversation.
			if msg.Source.Kind != "" && msg.Source.Kind != "user" {
				continue
			}
			text := textOf(msg.Content)
			if strings.TrimSpace(text) == "" {
				continue
			}
			b := db.Bubble{ID: first(msg.ID, ev.Seq), RowID: ev.Seq, Role: "user", CreatedAt: ev.Time}
			b.Text, b.Truncated = clip(text, db.MaxBubbleText)
			out.Bubbles = append(out.Bubbles, b)
		case "assistant/message":
			var wrap struct {
				Message dshMessage `json:"message"`
			}
			if json.Unmarshal(ev.Data, &wrap) != nil {
				continue
			}
			msg := wrap.Message
			if msg.Content == nil {
				_ = json.Unmarshal(ev.Data, &msg)
			}
			text := textOf(msg.Content)
			if strings.TrimSpace(text) == "" {
				continue
			}
			b := db.Bubble{ID: first(msg.ID, ev.Seq), RowID: ev.Seq, Role: "assistant", CreatedAt: ev.Time}
			b.Text, b.Truncated = clip(text, db.MaxBubbleText)
			out.Bubbles = append(out.Bubbles, b)
		case "tool/call":
			var data struct {
				CallID    string          `json:"callId"`
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
			}
			if json.Unmarshal(ev.Data, &data) != nil {
				continue
			}
			name := data.Name
			if name == "" {
				name = "tool"
			}
			summary, _ := clip(oneLine(summaryOf(name, data.Arguments)), maxSummary)
			b := db.Bubble{ID: first(data.CallID, ev.Seq), RowID: ev.Seq, Role: "tool", CreatedAt: ev.Time, Tool: &db.ToolCall{Name: name, Summary: summary}}
			if data.CallID != "" {
				tools[data.CallID] = len(out.Bubbles)
			}
			out.Bubbles = append(out.Bubbles, b)
			if name == "ask_user_question" && data.CallID != "" {
				parts, over := questionsOf(data.Arguments)
				if ask, ok := askOf(data.CallID, parts, over); ok {
					if _, seen := asks[data.CallID]; !seen {
						order = append(order, data.CallID)
					}
					asks[data.CallID] = ask
				}
			}
		case "tool/result":
			var data struct {
				Message struct {
					ToolCallID string  `json:"toolCallId"`
					IsError    bool    `json:"isError"`
					Content    []block `json:"content"`
				} `json:"message"`
			}
			if json.Unmarshal(ev.Data, &data) != nil {
				continue
			}
			call := data.Message.ToolCallID
			if i, ok := tools[call]; ok && out.Bubbles[i].Tool != nil {
				if data.Message.IsError {
					out.Bubbles[i].Tool.Status = "failed"
				} else if !pending(data.Message.Content) {
					out.Bubbles[i].Tool.Status = "done"
				}
			}
			if call != "" && !pending(data.Message.Content) {
				delete(asks, call)
			}
		}
	}
	for _, id := range order {
		if a, ok := asks[id]; ok {
			out.Asks = append(out.Asks, a)
		}
	}
	if out.Bubbles == nil {
		out.Bubbles = []db.Bubble{}
	}
	if out.Asks == nil {
		out.Asks = []Ask{}
	}
	return out
}

// Page windows bubbles the way Kiro's reader does. AfterRowID is the event
// seq the caller already has (the bridge's after_seq).
func Page(all []db.Bubble, opt db.ReadOptions) db.Page {
	limit := opt.Limit
	if limit <= 0 {
		limit = db.DefaultLimit
	}
	if limit > db.MaxLimit {
		limit = db.MaxLimit
	}
	page := db.Page{Bubbles: []db.Bubble{}, NextAfterRowID: opt.AfterRowID}
	if opt.AfterRowID > 0 {
		for _, b := range all {
			if b.RowID > opt.AfterRowID {
				page.Bubbles = append(page.Bubbles, b)
				if len(page.Bubbles) == limit {
					break
				}
			}
		}
		if n := len(page.Bubbles); n > 0 {
			page.NextAfterRowID = page.Bubbles[n-1].RowID
		}
		return page
	}
	end := len(all)
	if opt.BeforeRowID > 0 {
		end = 0
		for end < len(all) && all[end].RowID < opt.BeforeRowID {
			end++
		}
	}
	start := max(end-limit, 0)
	page.Bubbles = append(page.Bubbles, all[start:end]...)
	if n := len(page.Bubbles); n > 0 {
		page.NextBeforeRowID = page.Bubbles[0].RowID
		if opt.BeforeRowID == 0 {
			page.NextAfterRowID = page.Bubbles[n-1].RowID
		}
	}
	return page
}

func textOf(content []block) string {
	var parts []string
	for _, b := range content {
		if b.Type == "reasoning" || b.Type == "tool-call" {
			continue
		}
		if b.Type == "text" && strings.TrimSpace(b.Text) != "" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func pending(content []block) bool {
	for _, b := range content {
		if b.Type != "text" || b.Text == "" {
			continue
		}
		var v struct {
			Pending bool `json:"pending"`
		}
		if json.Unmarshal([]byte(b.Text), &v) == nil && v.Pending {
			return true
		}
		return false
	}
	return false
}

func summaryOf(name string, raw json.RawMessage) string {
	o := parseArgs(raw)
	if name == "ask_user_question" {
		if qs, ok := o["questions"].([]any); ok && len(qs) > 0 {
			if q, ok := qs[0].(map[string]any); ok {
				if s, ok := q["question"].(string); ok && s != "" {
					return oneLine(s)
				}
			}
		}
	}
	for _, k := range []string{"command", "cmd", "path", "file", "filePath", "file_path", "target", "targetFile", "url", "query"} {
		if s, ok := o[k].(string); ok && s != "" {
			return oneLine(s)
		}
	}
	if name == "" {
		return "tool"
	}
	return name
}

func questionsOf(raw json.RawMessage) ([]qpart, bool) {
	o := parseArgs(raw)
	qs, _ := o["questions"].([]any)
	var out []qpart
	for _, item := range qs {
		q, ok := item.(map[string]any)
		if !ok {
			continue
		}
		id, _ := q["id"].(string)
		question, _ := q["question"].(string)
		if id == "" || question == "" {
			continue
		}
		var labels []string
		if opts, ok := q["options"].([]any); ok {
			for _, opt := range opts {
				m, ok := opt.(map[string]any)
				if !ok {
					continue
				}
				label, _ := m["label"].(string)
				if label == "" {
					continue
				}
				labels = append(labels, label)
				if len(labels) > askOptionsMax {
					return nil, true
				}
			}
		}
		if labels == nil {
			labels = []string{}
		}
		out = append(out, qpart{id: id, text: question, options: labels})
		if len(out) > askQuestionsMax {
			return nil, true
		}
	}
	return out, false
}

func askOf(callID string, questions []qpart, over bool) (Ask, bool) {
	if callID == "" {
		return Ask{}, false
	}
	shell := Ask{ToolCallID: callID, Kind: "question", Tool: "ask_user_question", Oversize: true, Options: []Option{}}
	if over {
		return shell, true
	}
	if len(questions) == 0 {
		return Ask{}, false
	}
	title := questions[0].text
	var rest []string
	n := len(title)
	for _, label := range questions[0].options {
		n += len(label)
	}
	for _, q := range questions[1:] {
		rest = append(rest, q.text)
		n += len(q.text)
		for _, label := range q.options {
			rest = append(rest, label)
			n += len(label)
		}
	}
	if n > askFormMax {
		return shell, true
	}
	ask := Ask{
		ToolCallID: callID,
		Kind:       "question",
		Tool:       "ask_user_question",
		Title:      title,
		Options:    []Option{},
	}
	for _, label := range questions[0].options {
		ask.Options = append(ask.Options, Option{Name: label})
	}
	if len(rest) > 0 {
		ask.Detail = strings.Join(rest, " ")
	}
	for _, q := range questions {
		ask.Questions = append(ask.Questions, Question{ID: q.id, Options: q.options})
	}
	return ask, true
}

func parseArgs(raw json.RawMessage) map[string]any {
	if len(raw) == 0 {
		return nil
	}
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return nil
	}
	if s, ok := v.(string); ok {
		if json.Unmarshal([]byte(s), &v) != nil {
			return nil
		}
	}
	m, _ := v.(map[string]any)
	return m
}

func first(id string, seq int64) string {
	if id != "" {
		return id
	}
	return jsonNumber(seq)
}

func jsonNumber(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

func clip(s string, n int) (string, bool) {
	if len(s) <= n {
		return s, false
	}
	cut := n
	for cut > 0 && s[cut]&0xC0 == 0x80 {
		cut--
	}
	return s[:cut], true
}
