package codex

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/protocol"
)

// maxRecord is the longest rollout line decoded; longer ones (huge command
// output) are counted and skipped.
const maxRecord = 32 << 20

const maxSummary = 200

// maxOpenCalls bounds the tool calls of a turn kept while their output has
// not come.
const maxOpenCalls = 32

// rollout is one parsed rollout file, read forward from where the last
// update stopped. Only complete lines are consumed.
type rollout struct {
	mu          sync.Mutex
	path        string
	offset      int64 // bytes consumed
	line        int64 // lines consumed; a bubble's rowid is its line number
	size        int64 // file size at the last update
	bubbles     []db.Bubble
	generating  bool
	settings    ModelSettings
	turn        string
	endedTurn   string
	failure     *TurnFailure
	readOnly    bool
	pendingWork bool
	ended       string        // how the last turn ended: "completed", "aborted", "error", "" when none has
	resumable   bool          // the last turn stopped midway: aborted, or failed on an error worth a retry
	calls       []rolloutCall // tool calls of the turn whose output line has not come, oldest first
	last        protocol.Activity
	// cites are the web sources of the replies' citation markup; marked are
	// the newest replies holding markup, as written, so a source whose line
	// comes after the reply's still turns into links.
	cites  map[string][]citeLink
	marked []markedBubble
}

// markedBubble is a reply whose text has Codex markup.
type markedBubble struct {
	index     int
	raw       string
	truncated bool
}

// maxMarked bounds the replies kept for a later citation line.
const maxMarked = 16

// rolloutCall is a tool call the rollout recorded before its output.
type rolloutCall struct {
	id   string
	tool protocol.Activity
}

type record struct {
	Type      string  `json:"type"`
	Timestamp string  `json:"timestamp"`
	Payload   payload `json:"payload"`
}

type payload struct {
	Type             string          `json:"type"`
	TurnID           string          `json:"turn_id"`
	Role             string          `json:"role"`
	WillRetry        bool            `json:"willRetry"`
	NativeRetry      bool            `json:"will_retry"`
	LastAgentMessage string          `json:"last_agent_message"`
	CompletedAtMs    int64           `json:"completed_at_ms"`
	Item             json.RawMessage `json:"item"`
	// response_item: a tool call and its output line share call_id
	CallID    string          `json:"call_id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`     // custom_tool_call: the tool's own text
	Arguments json.RawMessage `json:"arguments"` // function_call: a JSON string holding an object
	Action    json.RawMessage `json:"action"`    // local_shell_call, web_search_call
	Status    string          `json:"status"`
	Error     json.RawMessage `json:"error,omitempty"` // task_complete: why the turn stopped
	Content   json.RawMessage `json:"content"`         // response_item message: its parts and their annotations
}

type item struct {
	Type    string `json:"type"`
	ID      string `json:"id"`
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	Command json.RawMessage `json:"command"`
	Status  string          `json:"status"`
	Changes json.RawMessage `json:"changes"`
	Server  string          `json:"server"`
	Tool    string          `json:"tool"`
	Query   string          `json:"query"`
	Path    string          `json:"path"`
	Kind    string          `json:"kind"`
}

func (f *rollout) update() error {
	fh, err := os.Open(f.path)
	if err != nil {
		return fmt.Errorf("codex: rollout: %w", err)
	}
	defer fh.Close()
	st, err := fh.Stat()
	if err != nil {
		return fmt.Errorf("codex: rollout: %w", err)
	}
	if st.Size() < f.size { // replaced or truncated: start over
		f.offset, f.line, f.bubbles, f.generating, f.turn, f.ended, f.resumable = 0, 0, nil, false, "", "", false
		f.calls, f.last = nil, protocol.Activity{}
		f.endedTurn, f.pendingWork = "", false
		f.settings = ModelSettings{}
		f.failure, f.readOnly = nil, false
		f.cites, f.marked = nil, nil
	}
	f.size = st.Size()
	if st.Size() == f.offset {
		return nil
	}
	if _, err := fh.Seek(f.offset, io.SeekStart); err != nil {
		return fmt.Errorf("codex: rollout: %w", err)
	}
	br := bufio.NewReaderSize(fh, 64<<10)
	var buf []byte
	var pending int64 // bytes of the line being read
	for {
		chunk, err := br.ReadSlice('\n')
		pending += int64(len(chunk))
		if pending <= maxRecord {
			buf = append(buf, chunk...)
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) {
			return nil // the rest is a line still being written
		}
		if err != nil {
			return fmt.Errorf("codex: rollout: %w", err)
		}
		f.offset += pending
		f.line++
		if pending <= maxRecord {
			f.parse(buf)
		}
		buf, pending = buf[:0], 0
	}
}

var (
	markEvent = []byte(`"event_msg"`)
	markItem  = []byte(`"response_item"`)
)

// markOther are the line kinds that carry no news of what the agent does.
var markOther = [][]byte{[]byte(`"session_meta"`), []byte(`"turn_context"`)}

func (f *rollout) parse(line []byte) {
	if bytes.Contains(line, []byte(`"turn_context"`)) {
		var ctx struct {
			Type    string `json:"type"`
			Payload struct {
				TurnID  string `json:"turn_id"`
				Model   string `json:"model"`
				Effort  string `json:"effort"`
				Sandbox struct {
					Type string `json:"type"`
				} `json:"sandbox_policy"`
			} `json:"payload"`
		}
		if json.Unmarshal(line, &ctx) == nil && ctx.Type == "turn_context" {
			f.settings = ModelSettings{Model: ctx.Payload.Model, Effort: ctx.Payload.Effort}
			f.readOnly = !f.generating || f.turn != ctx.Payload.TurnID || (ctx.Payload.Sandbox.Type != "workspace-write" && ctx.Payload.Sandbox.Type != "danger-full-access")
			f.failure = nil
			return
		}
	}
	if !bytes.Contains(line, markEvent) && !bytes.Contains(line, markItem) {
		if !slices.ContainsFunc(markOther, func(m []byte) bool { return bytes.Contains(line, m) }) {
			f.last = protocol.Activity{Kind: protocol.ActivityWorking} // a kind of line this reader does not know
		}
		return
	}
	var rec record
	if json.Unmarshal(line, &rec) != nil {
		return
	}
	if rec.Type == "response_item" {
		if rec.Payload.Role == "user" {
			f.failure = nil
		}
		f.responseItem(rec.Payload)
		return
	}
	if rec.Type != "event_msg" {
		if !slices.ContainsFunc(markOther, func(m []byte) bool { return bytes.Equal(m, []byte(`"`+rec.Type+`"`)) }) {
			f.last = protocol.Activity{Kind: protocol.ActivityWorking}
		}
		return
	}
	switch rec.Payload.Type {
	case "user_message", "thread_rolled_back":
		f.failure = nil
	case "task_started":
		f.readOnly = true
		f.failure = nil
		f.endedTurn, f.pendingWork = "", false
		f.generating, f.turn, f.ended, f.resumable = true, rec.Payload.TurnID, "", false
		f.calls, f.last = nil, protocol.Activity{}
	case "task_complete", "turn_aborted":
		if f.turn == "" || rec.Payload.TurnID == "" || rec.Payload.TurnID == f.turn {
			if rec.Payload.Type == "turn_aborted" || rec.Payload.TurnID != f.endedTurn {
				f.failure = nil
			}
			if f.generating && f.turn != "" && rec.Payload.TurnID == f.turn && rec.Payload.Type == "task_complete" && !rec.Payload.WillRetry && !rec.Payload.NativeRetry {
				at, _ := time.Parse(time.RFC3339Nano, rec.Timestamp)
				f.failure = failureOf(rec.Payload.Error, at)
			}
			f.endedTurn = rec.Payload.TurnID
			if f.endedTurn == "" {
				f.endedTurn = f.turn
			}
			if rec.Payload.LastAgentMessage != "" {
				f.pendingWork = explicitContinuation(rec.Payload.LastAgentMessage)
			}
			f.generating, f.turn = false, ""
			f.calls, f.last = nil, protocol.Activity{}
			f.ended = "completed"
			if rec.Payload.Type == "turn_aborted" {
				f.ended = "aborted"
			}
			f.resumable = f.ended == "aborted" || retryableEnd(rec.Payload.Error)
			// An error on the end line is the turn's own notice. The text is
			// kept for the conversation; it is not logged.
			if msg := turnError(rec.Payload.Error); msg != "" {
				f.ended = "error"
				f.notice(msg, rec.Timestamp)
			} else if turnFailed(rec.Payload.Error) {
				f.ended = "error"
			}
		}
	case "item_completed":
		var it item
		if json.Unmarshal(rec.Payload.Item, &it) != nil {
			return
		}
		at := rec.Payload.CompletedAtMs
		if at == 0 {
			if t, err := time.Parse(time.RFC3339Nano, rec.Timestamp); err == nil {
				at = t.UnixMilli()
			}
		}
		if b, ok := bubble(it, f.line, at); ok {
			if b.Role == "user" {
				f.failure = nil
			}
			if b.Role == "assistant" {
				f.pendingWork = explicitContinuation(b.Text)
			}
			if b.Role == "assistant" && hasMarkup(b.Text) {
				f.marked = append(f.marked, markedBubble{index: len(f.bubbles), raw: b.Text, truncated: b.Truncated})
				if len(f.marked) > maxMarked {
					f.marked = f.marked[1:]
				}
				b.Text, b.Truncated = f.rendered(b.Text, b.Truncated)
			}
			f.bubbles = append(f.bubbles, b)
		}
	}
}

func explicitContinuation(text string) bool {
	next := false
	for line := range strings.SplitSeq(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if next {
			return strings.HasPrefix(line, "待完成：")
		}
		next = line == "Next:"
	}
	return false
}

// rendered is a reply's text with its markup turned into Markdown.
func (f *rollout) rendered(raw string, truncated bool) (string, bool) {
	text, cut := clip(renderMarkup(raw, f.cites), db.MaxBubbleText)
	return text, truncated || cut
}

// cite keeps the web sources of a message's citation markup and re-renders
// the replies already read that carry it.
func (f *rollout) cite(content json.RawMessage) {
	var parts []struct {
		Type        string          `json:"type"`
		Text        string          `json:"text"`
		Annotations json.RawMessage `json:"annotations"`
	}
	if !bytes.Contains(content, []byte("url_citation")) || json.Unmarshal(content, &parts) != nil {
		return
	}
	before := len(f.cites)
	for _, p := range parts {
		if p.Type == "output_text" && len(p.Annotations) > 2 {
			if f.cites == nil {
				f.cites = map[string][]citeLink{}
			}
			citations(p.Text, p.Annotations, f.cites)
		}
	}
	if len(f.cites) == before {
		return
	}
	for _, m := range f.marked {
		if m.index < len(f.bubbles) {
			b := &f.bubbles[m.index]
			b.Text, b.Truncated = f.rendered(m.raw, m.truncated)
		}
	}
}

func hasMarkup(s string) bool {
	return strings.ContainsAny(s, string([]rune{markOpen, markClose, markSep}))
}

// responseItem follows what the agent does from the response items: a tool
// call runs until the output line with its call_id comes (one that names no
// call_id, until the next line); reasoning as the newest item is thinking;
// anything else is working.
func (f *rollout) responseItem(p payload) {
	if p.Type == "message" {
		f.cite(p.Content)
	}
	working := protocol.Activity{Kind: protocol.ActivityWorking}
	switch t := p.Type; {
	case t == "reasoning":
		f.last = protocol.Activity{Kind: protocol.ActivityThinking}
	case strings.HasSuffix(t, "_call_output"):
		f.calls = slices.DeleteFunc(f.calls, func(c rolloutCall) bool { return c.id == p.CallID })
		f.last = working
	case strings.HasSuffix(t, "_call"):
		tool := protocol.Activity{Kind: protocol.ActivityTool, Name: callName(p), Summary: callSummary(p)}
		switch {
		case p.CallID != "":
			f.calls = slices.DeleteFunc(f.calls, func(c rolloutCall) bool { return c.id == p.CallID })
			if len(f.calls) >= maxOpenCalls {
				f.calls = f.calls[1:]
			}
			f.calls = append(f.calls, rolloutCall{id: p.CallID, tool: tool})
			f.last = working
		case callDone[p.Status]:
			f.last = working
		default:
			f.last = tool
		}
	default:
		f.last = working
	}
}

// activity is what the agent does now: the newest tool call without its
// output, else what the newest item says; nil between turns.
func (f *rollout) activity() *protocol.Activity {
	if !f.generating {
		return nil
	}
	a := protocol.Activity{Kind: protocol.ActivityWorking}
	switch {
	case len(f.calls) > 0:
		a = f.calls[len(f.calls)-1].tool
	case f.last.Kind != "":
		a = f.last
	}
	return &a
}

// callDone are the statuses of a call that names no call_id and has ended.
var callDone = map[string]bool{"completed": true, "failed": true, "incomplete": true, "cancelled": true}

func callName(p payload) string {
	name := p.Name
	if name == "" {
		name = strings.TrimSuffix(p.Type, "_call")
	}
	name, _ = clip(oneLine(name), 64)
	return name
}

// callSummary says what a call works on, from its input, as tool rows do: a
// description when it carries one, else the command, the query, the file or
// the URL; a patch is the names of its files. An input of any other shape
// says nothing, and output is never read.
func callSummary(p payload) string {
	var s string
	switch {
	case len(p.Arguments) > 0:
		s = argsSummary(jsonObject(p.Arguments))
	case len(p.Input) > 0:
		var text string
		if json.Unmarshal(p.Input, &text) == nil {
			s = patchFiles(text)
		} else {
			s = argsSummary(jsonObject(p.Input))
		}
	case len(p.Action) > 0:
		s = argsSummary(jsonObject(p.Action))
	}
	s, _ = clip(oneLine(s), maxSummary)
	return s
}

// jsonObject decodes raw as an object, or as a string holding one.
func jsonObject(raw json.RawMessage) map[string]any {
	var m map[string]any
	if json.Unmarshal(raw, &m) == nil {
		return m
	}
	var s string
	if json.Unmarshal(raw, &s) == nil && json.Unmarshal([]byte(s), &m) == nil {
		return m
	}
	return nil
}

var argKeys = []string{"description", "command", "cmd", "query", "path", "file_path", "filePath", "url", "pattern"}

func argsSummary(m map[string]any) string {
	for _, k := range argKeys {
		switch v := m[k].(type) {
		case string:
			if strings.TrimSpace(v) != "" {
				return v
			}
		case []any: // an argv
			var parts []string
			for _, x := range v {
				if s, ok := x.(string); ok {
					parts = append(parts, s)
				}
			}
			if len(parts) > 0 {
				return strings.Join(parts, " ")
			}
		}
	}
	if in, ok := m["input"].(string); ok {
		return patchFiles(in)
	}
	return ""
}

// patchFiles names the files a patch in apply_patch's format adds, updates
// or deletes (base names, as a FileChange row shows them); "" for any other
// text.
func patchFiles(text string) string {
	var names []string
	for line := range strings.Lines(text) {
		line = strings.TrimSpace(line)
		for _, head := range []string{"*** Add File: ", "*** Update File: ", "*** Delete File: "} {
			if rest, ok := strings.CutPrefix(line, head); ok && strings.TrimSpace(rest) != "" {
				if name := filepath.Base(filepath.FromSlash(strings.TrimSpace(rest))); !slices.Contains(names, name) {
					names = append(names, name)
				}
			}
		}
	}
	if len(names) > 3 {
		return strings.Join(names[:3], ", ") + fmt.Sprintf(" +%d", len(names)-3)
	}
	return strings.Join(names, ", ")
}

// bubble maps one completed item; reasoning, compaction and other internal
// items are left out.
func bubble(it item, row, at int64) (db.Bubble, bool) {
	b := db.Bubble{ID: it.ID, RowID: row, CreatedAt: at}
	tool := func(name, summary string) (db.Bubble, bool) {
		s, _ := clip(oneLine(summary), maxSummary)
		b.Role, b.Tool = "tool", &db.ToolCall{Name: name, Summary: s, Status: it.Status}
		return b, true
	}
	switch it.Type {
	case "UserMessage", "AgentMessage":
		var parts []string
		for _, c := range it.Content {
			if strings.EqualFold(c.Type, "text") && c.Text != "" {
				parts = append(parts, c.Text)
			}
		}
		if len(parts) == 0 {
			return b, false
		}
		b.Role = "user"
		if it.Type == "AgentMessage" {
			b.Role = "assistant"
		}
		b.Text, b.Truncated = clip(strings.Join(parts, "\n\n"), db.MaxBubbleText)
		return b, true
	case "CommandExecution":
		return tool("shell", commandText(it.Command))
	case "FileChange":
		return tool("edit", changedFiles(it.Changes))
	case "McpToolCall":
		return tool(strings.Trim(it.Server+"."+it.Tool, "."), "")
	case "WebSearch":
		return tool("web_search", it.Query)
	case "ImageView":
		return tool("view_image", filepath.Base(it.Path))
	case "SubAgentActivity":
		return tool("subagent", it.Kind)
	}
	return b, false
}

func commandText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var argv []string
	if json.Unmarshal(raw, &argv) == nil {
		return strings.Join(argv, " ")
	}
	return ""
}

// changedFiles names the files of a FileChange item: a map keyed by path,
// or a list of objects with a path.
func changedFiles(raw json.RawMessage) string {
	var names []string
	var byPath map[string]json.RawMessage
	if json.Unmarshal(raw, &byPath) == nil {
		for p := range byPath {
			names = append(names, filepath.Base(p))
		}
	} else {
		var list []struct {
			Path string `json:"path"`
		}
		if json.Unmarshal(raw, &list) == nil {
			for _, c := range list {
				if c.Path != "" {
					names = append(names, filepath.Base(c.Path))
				}
			}
		}
	}
	sort.Strings(names)
	if len(names) > 3 {
		return strings.Join(names[:3], ", ") + fmt.Sprintf(" +%d", len(names)-3)
	}
	return strings.Join(names, ", ")
}

// notice appends the turn's own error as a card the conversation keeps.
// The text is the message Codex wrote; nothing here is logged.
func (f *rollout) notice(msg, timestamp string) {
	at := int64(0)
	if t, err := time.Parse(time.RFC3339Nano, timestamp); err == nil {
		at = t.UnixMilli()
	}
	text, trunc := clip(msg, db.MaxBubbleText)
	f.bubbles = append(f.bubbles, db.Bubble{
		ID:        fmt.Sprintf("notice-%d", f.line),
		RowID:     f.line,
		Role:      "notice",
		Text:      text,
		Truncated: trunc,
		CreatedAt: at,
	})
}

// turnError is the message on a turn's end, or empty when that end has none.
func turnError(raw json.RawMessage) string {
	if !turnFailed(raw) {
		return ""
	}
	var e struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(raw, &e) != nil {
		return ""
	}
	return strings.TrimSpace(e.Message)
}

// turnFailed reports that a turn's end carried an error object.
func turnFailed(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	return len(raw) > 0 && !bytes.Equal(raw, []byte("null"))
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
