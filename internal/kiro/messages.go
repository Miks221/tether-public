package kiro

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Miks221/tether-public/internal/cursor/db"
)

// maxRecord is the longest messages.jsonl line decoded; longer ones (huge
// tool output) are counted and skipped.
const maxRecord = 32 << 20

const maxSummary = 200

// messages is one parsed messages.jsonl, read forward from where the last
// update stopped. Only complete lines are consumed.
type messages struct {
	mu       sync.Mutex
	path     string
	offset   int64       // bytes consumed
	line     int64       // lines consumed; a bubble's rowid is its line number
	size     int64       // file size at the last update
	file     os.FileInfo // the file read at the last update
	bubbles  []db.Bubble
	tools    map[string]int // toolCallId -> index in bubbles
	turnOpen bool           // the last turn record is a turn_start
	lastTurn LastTurn       // the last turn that ended
	turnErr  TurnError      // the error Kiro showed during the open turn
	open     []openCall     // tool calls of the turn without a tool_result yet, oldest first
}

// openCall is a tool call whose result has not been written.
type openCall struct {
	id, name, summary string
}

// maxOpenCalls bounds the tool calls of a turn kept while their result has
// not come.
const maxOpenCalls = 32

// TurnError is the error Kiro showed in the chat during a turn (its
// displayError): a type word and the one-line message it shows.
type TurnError struct {
	Type    string
	Message string
}

// LastTurn is how a conversation's last finished turn ended.
type LastTurn struct {
	ID    string    // its turnId
	Stop  string    // end_turn | cancelled | error | ...
	Error TurnError // what Kiro showed, when it failed
}

type record struct {
	ID        string `json:"id"`
	Timestamp string `json:"timestamp"`
	Payload   struct {
		Type          string          `json:"type"`
		Content       json.RawMessage `json:"content"`
		OperationType string          `json:"operationType"`
		ToolCallID    string          `json:"toolCallId"`
		ToolName      string          `json:"toolName"`
		Kind          string          `json:"kind"`
		Status        string          `json:"status"`
		Title         string          `json:"title"`
		FilePath      string          `json:"filePath"`
		Success       *bool           `json:"success"`
		TurnID        string          `json:"turnId"`
		StopReason    string          `json:"stopReason"`
		Key           string          `json:"key"`
		Value         json.RawMessage `json:"value"` // session_metadata: any shape, read for displayError only
		Args          struct {
			Command     string `json:"command"`
			Path        string `json:"path"`
			TargetFile  string `json:"targetFile"`
			URL         string `json:"url"`
			Query       string `json:"query"`
			Description string `json:"description"`
		} `json:"args"`
	} `json:"payload"`
}

func (m *messages) update() error {
	fh, st, err := openRegular(m.path)
	if err != nil {
		return fmt.Errorf("kiro: messages: %w", err)
	}
	defer fh.Close()
	if st.Size() < m.size || (m.file != nil && !os.SameFile(m.file, st)) { // replaced or truncated: start over
		m.offset, m.line, m.bubbles, m.tools, m.turnOpen = 0, 0, nil, nil, false
		m.lastTurn, m.turnErr, m.open = LastTurn{}, TurnError{}, nil
	}
	m.size, m.file = st.Size(), st
	if st.Size() == m.offset {
		return nil
	}
	if _, err := fh.Seek(m.offset, io.SeekStart); err != nil {
		return fmt.Errorf("kiro: messages: %w", err)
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
			return fmt.Errorf("kiro: messages: %w", err)
		}
		m.offset += pending
		m.line++
		if pending <= maxRecord {
			m.parse(buf)
		}
		buf, pending = buf[:0], 0
	}
}

func (m *messages) parse(line []byte) {
	var rec record
	if json.Unmarshal(line, &rec) != nil {
		return
	}
	p := rec.Payload
	at := int64(0)
	if t, err := time.Parse(time.RFC3339Nano, rec.Timestamp); err == nil {
		at = t.UnixMilli()
	}
	b := db.Bubble{ID: rec.ID, RowID: m.line, CreatedAt: at}
	switch p.Type {
	case "turn_start", "turn_end":
		m.turnOpen = p.Type == "turn_start"
		m.open = nil
		if p.Type == "turn_start" {
			m.turnErr = TurnError{}
		} else {
			m.lastTurn = LastTurn{ID: p.TurnID, Stop: p.StopReason, Error: m.turnErr}
			m.turnErr = TurnError{}
		}
	case "session_metadata":
		var v struct {
			Message   string `json:"message"`
			ErrorType string `json:"errorType"`
		}
		if p.Key == "displayError" && json.Unmarshal(p.Value, &v) == nil && (v.Message != "" || v.ErrorType != "") {
			msg, _ := clip(oneLine(v.Message), 300)
			typ, _ := clip(oneLine(v.ErrorType), 64)
			m.turnErr = TurnError{Type: typ, Message: msg}
		}
	case "user", "assistant":
		if p.Type == "assistant" && p.OperationType == "Reasoning" {
			return
		}
		var text string
		if json.Unmarshal(p.Content, &text) != nil || strings.TrimSpace(text) == "" {
			return
		}
		b.Role = p.Type
		b.Text, b.Truncated = clip(text, db.MaxBubbleText)
		m.bubbles = append(m.bubbles, b)
	case "tool_call":
		name := p.ToolName
		if name == "" {
			name = p.Kind
		}
		s, _ := clip(oneLine(toolSummary(p.Kind, p.Title, p.FilePath, p.Args.Command, p.Args.Path, p.Args.TargetFile, p.Args.URL, p.Args.Query)), maxSummary)
		b.Role, b.Tool = "tool", &db.ToolCall{Name: name, Summary: s, Status: p.Status}
		if p.ToolCallID != "" {
			if m.tools == nil {
				m.tools = map[string]int{}
			}
			m.tools[p.ToolCallID] = len(m.bubbles)
			running := s
			if d := strings.TrimSpace(p.Args.Description); d != "" {
				running, _ = clip(oneLine(d), maxSummary)
			}
			m.endCall(p.ToolCallID)
			if len(m.open) >= maxOpenCalls {
				m.open = m.open[1:]
			}
			m.open = append(m.open, openCall{id: p.ToolCallID, name: name, summary: running})
		}
		m.bubbles = append(m.bubbles, b)
	case "tool_result":
		if i, ok := m.tools[p.ToolCallID]; ok && p.Success != nil && !*p.Success {
			m.bubbles[i].Tool.Status = "failed"
		}
		m.endCall(p.ToolCallID)
	}
}

// endCall drops a tool call from those still running.
func (m *messages) endCall(id string) {
	m.open = slices.DeleteFunc(m.open, func(c openCall) bool { return c.id == id })
}

// toolSummary names what a tool call worked on: the command, the file, the
// URL or the query; file contents and tool output are never included.
func toolSummary(kind, title, filePath, command, path, target, url, query string) string {
	file := func(ps ...string) string {
		for _, p := range ps {
			if p != "" {
				// A path from a Windows tool still uses backslashes when this
				// node is on Unix; Base only splits the separator of this OS.
				return filepath.Base(filepath.FromSlash(strings.ReplaceAll(p, `\`, "/")))
			}
		}
		return title
	}
	switch kind {
	case "execute":
		if command != "" {
			return command
		}
	case "read", "edit", "delete":
		return file(filePath, path, target)
	case "fetch":
		if url != "" {
			return url
		}
	case "search":
		if query != "" {
			return query
		}
		return file(path)
	}
	return title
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

// window pages bubbles the way Cursor's history does: AfterRowID reads
// forward, BeforeRowID pages back, neither returns the latest page.
func window(all []db.Bubble, opt db.ReadOptions) db.Page {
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
