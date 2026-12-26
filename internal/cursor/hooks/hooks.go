// Package hooks turns Cursor hook payloads into tether's unified events and
// renders the hook entries a user adds to their own hooks.json. tether never
// writes any host's hooks file itself.
package hooks

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/Miks221/tether-public/internal/protocol"
)

// Hook names tether listens to.
const (
	BeforeSubmitPrompt = "beforeSubmitPrompt"
	SessionStart       = "sessionStart"
	AfterAgentThought  = "afterAgentThought"
	AfterAgentResponse = "afterAgentResponse"
	PreToolUse         = "preToolUse"
	PostToolUse        = "postToolUse"
	PostToolUseFailure = "postToolUseFailure"
	Stop               = "stop"
)

// Registered is the set of hooks `tether hook install --print` emits.
var Registered = []string{SessionStart, AfterAgentThought, AfterAgentResponse, PreToolUse, PostToolUse, PostToolUseFailure, Stop, BeforeSubmitPrompt}

// ObserveOnly reports whether tether only watches a hook: it answers
// nothing at all, so it can never change what Cursor decides (preToolUse is
// a permission hook: any output there takes part in allowing the tool).
func ObserveOnly(event string) bool {
	return event == BeforeSubmitPrompt || event == PreToolUse || event == PostToolUseFailure
}

// ObserveTimeout is the timeout (seconds) of an observe-only entry: Cursor
// waits for it before the tool runs, and gives up on it after this.
const ObserveTimeout = 1

const (
	MaxText    = 32 << 10 // bytes of thought / response text carried by one event
	MaxSummary = 160      // runes of a tool summary
)

// Turn is what a hook says about the conversation's generation state.
type Turn int

const (
	TurnNone Turn = iota // no information (sessionStart, unknown hooks)
	TurnBusy             // the agent is producing output
	TurnIdle             // the agent loop ended
)

// Result is one parsed hook invocation.
type Result struct {
	Hook         string
	Known        bool // one of Registered
	Conversation string
	Generation   string
	ToolUseID    string
	Workspace    string // first workspace root, OS-native path
	Turn         Turn
	StopStatus   string // stop: completed | aborted | error
	LoopCount    int
	Events       []protocol.Event
	// Activity is what a busy hook says the conversation does now: the tool
	// about to run (preToolUse), else working.
	Activity *protocol.Activity
}

// Data shapes of conversation.event (data.type selects the shape).
type (
	Text struct {
		Type       string `json:"type"` // thought | response
		Generation string `json:"generation,omitempty"`
		Text       string `json:"text"`
		Truncated  bool   `json:"truncated,omitempty"`
		DurationMS int64  `json:"duration_ms,omitempty"`
	}
	Tool struct {
		Type       string `json:"type"` // tool
		Generation string `json:"generation,omitempty"`
		Name       string `json:"name"`
		Summary    string `json:"summary,omitempty"`
		DurationMS int64  `json:"duration_ms,omitempty"`
	}
	StopData struct {
		Type             string `json:"type"` // stop
		Generation       string `json:"generation,omitempty"`
		Status           string `json:"status"`
		LoopCount        int    `json:"loop_count"`
		Model            string `json:"model,omitempty"`
		InputTokens      int64  `json:"input_tokens"`
		OutputTokens     int64  `json:"output_tokens"`
		CacheReadTokens  int64  `json:"cache_read_tokens"`
		CacheWriteTokens int64  `json:"cache_write_tokens"`
	}
	// Changed is the data of conversations.changed.
	Changed struct {
		IDs []string `json:"ids"`
	}
)

// ErrNoConversation: a registered hook arrived without a conversation id.
var ErrNoConversation = errors.New("hooks: payload has no conversation_id")

// Parse reads one hook payload. event may be empty, in which case the
// payload's hook_event_name is used. Hooks outside Registered parse to a
// Result with Known=false and no events.
func Parse(event string, payload []byte, now time.Time) (Result, error) {
	var m map[string]any
	dec := json.NewDecoder(bytes.NewReader(payload))
	dec.UseNumber()
	if err := dec.Decode(&m); err != nil {
		return Result{Hook: event}, fmt.Errorf("hooks: decode payload: %w", err)
	}
	if event == "" {
		event = str(m, "hook_event_name")
	}
	r := Result{Hook: event}
	switch event {
	case BeforeSubmitPrompt, SessionStart, AfterAgentThought, AfterAgentResponse, PreToolUse, PostToolUse, PostToolUseFailure, Stop:
		r.Known = true
	default:
		return r, nil
	}
	r.Conversation = str(m, "conversation_id")
	if r.Conversation == "" {
		r.Conversation = str(m, "session_id")
	}
	if r.Conversation == "" {
		return r, ErrNoConversation
	}
	r.Generation = str(m, "generation_id")
	if event == BeforeSubmitPrompt {
		return r, nil
	}
	r.ToolUseID = str(m, "tool_use_id")
	if roots := strs(m, "workspace_roots"); len(roots) > 0 {
		r.Workspace = NormalizeRoot(roots[0])
	}
	ts := now.UnixMilli()
	add := func(typ, conv string, data any) error {
		ev, err := protocol.NewEvent(typ, conv, ts, data)
		if err != nil {
			return err
		}
		r.Events = append(r.Events, ev)
		return nil
	}
	changed := Changed{IDs: []string{r.Conversation}}
	working := &protocol.Activity{Kind: protocol.ActivityWorking}
	var err error
	switch event {
	case SessionStart:
		err = add(protocol.EventConversationsChanged, "", changed)
	case PreToolUse:
		r.Turn = TurnBusy
		r.Activity = &protocol.Activity{Kind: protocol.ActivityTool, Name: squash(str(m, "tool_name")), Summary: toolSummary(m["tool_input"])}
	case PostToolUseFailure:
		r.Turn, r.Activity = TurnBusy, working
	case AfterAgentThought, AfterAgentResponse:
		r.Turn, r.Activity = TurnBusy, working
		typ := "thought"
		if event == AfterAgentResponse {
			typ = "response"
		}
		text, cut := clip(str(m, "text"), MaxText)
		err = add(protocol.EventConversation, r.Conversation, Text{Type: typ, Generation: r.Generation, Text: text, Truncated: cut, DurationMS: integer(m, "duration_ms")})
	case PostToolUse:
		r.Turn, r.Activity = TurnBusy, working
		d := integer(m, "duration")
		if d == 0 {
			d = integer(m, "duration_ms")
		}
		err = add(protocol.EventConversation, r.Conversation, Tool{Type: "tool", Generation: r.Generation, Name: str(m, "tool_name"), Summary: toolSummary(m["tool_input"]), DurationMS: d})
	case Stop:
		r.Turn = TurnIdle
		r.StopStatus = str(m, "status")
		r.LoopCount = int(integer(m, "loop_count"))
		err = add(protocol.EventConversation, r.Conversation, StopData{
			Type: "stop", Generation: r.Generation, Status: r.StopStatus, LoopCount: r.LoopCount, Model: str(m, "model"),
			InputTokens: integer(m, "input_tokens"), OutputTokens: integer(m, "output_tokens"),
			CacheReadTokens: integer(m, "cache_read_tokens"), CacheWriteTokens: integer(m, "cache_write_tokens"),
		})
		if err == nil {
			err = add(protocol.EventConversationsChanged, "", changed)
		}
	}
	return r, err
}

// NormalizeRoot turns a hook workspace root ("/c:/Users/me/proj", file URIs)
// into an OS-native path.
func NormalizeRoot(p string) string {
	if p == "" {
		return ""
	}
	if strings.HasPrefix(p, "file://") {
		if u, err := url.Parse(p); err == nil {
			p = u.Path
		}
	}
	if len(p) >= 3 && p[0] == '/' && isLetter(p[1]) && p[2] == ':' {
		p = p[1:]
	}
	if len(p) >= 2 && isLetter(p[0]) && p[1] == ':' {
		p = strings.ToUpper(p[:1]) + p[1:]
	}
	return filepath.Clean(filepath.FromSlash(p))
}

// DecodeInput normalises hook stdin to UTF-8 JSON: it strips a UTF-8 BOM,
// converts UTF-16 (with or without BOM) and trims whitespace. It reports
// false unless the result is a single valid JSON object.
func DecodeInput(raw []byte) ([]byte, bool) {
	switch {
	case bytes.HasPrefix(raw, []byte{0xEF, 0xBB, 0xBF}):
		raw = raw[3:]
	case bytes.HasPrefix(raw, []byte{0xFF, 0xFE}):
		raw = fromUTF16(raw[2:], binary.LittleEndian)
	case bytes.HasPrefix(raw, []byte{0xFE, 0xFF}):
		raw = fromUTF16(raw[2:], binary.BigEndian)
	case len(raw) >= 2 && raw[0] != 0 && raw[1] == 0:
		raw = fromUTF16(raw, binary.LittleEndian)
	case len(raw) >= 2 && raw[0] == 0 && raw[1] != 0:
		raw = fromUTF16(raw, binary.BigEndian)
	}
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '{' || !json.Valid(raw) {
		return nil, false
	}
	return raw, true
}

// InstallSnippet renders the hooks.json fragment for the registered hooks.
// exe should be the absolute path of the tether binary.
func InstallSnippet(exe, configPath string) ([]byte, error) {
	type entry struct {
		Command string `json:"command"`
		Timeout int    `json:"timeout"`
	}
	all := map[string][]entry{}
	for _, name := range Registered {
		cmd := shellQuote(exe) + " hook " + name
		if configPath != "" {
			cmd += " --config " + shellQuote(configPath)
		}
		timeout := 5
		if ObserveOnly(name) {
			timeout = ObserveTimeout
		}
		all[name] = []entry{{Command: cmd, Timeout: timeout}}
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(map[string]any{"version": 1, "hooks": all}); err != nil {
		return nil, fmt.Errorf("hooks: render snippet: %w", err)
	}
	return b.Bytes(), nil
}

func shellQuote(s string) string {
	if strings.ContainsAny(s, " \t&()[]{}^=;!'+,`~$%") {
		return `"` + s + `"`
	}
	return s
}

// summaryKeys are tried in order: a description the agent wrote for people
// (a shell call's; Cursor stores it as commandDescription) says more than
// the command it describes.
var summaryKeys = []string{
	"description", "commandDescription", "command", "file_path", "filePath", "target_file", "targetFile", "path", "relative_workspace_path", "relativeWorkspacePath",
	"query", "pattern", "glob_pattern", "globPattern", "search_term", "searchTerm", "url",
}

// ToolSummary picks the most telling argument of a tool call (a map or its
// JSON string form) and squashes it to one short line. Tool output is never
// part of a summary.
func ToolSummary(input any) string { return toolSummary(input) }

func toolSummary(input any) string {
	switch v := input.(type) {
	case string:
		var inner map[string]any
		if json.Unmarshal([]byte(v), &inner) == nil {
			return toolSummary(inner)
		}
		return squash(v)
	case map[string]any:
		for _, k := range summaryKeys {
			if s, ok := v[k].(string); ok && strings.TrimSpace(s) != "" {
				return squash(s)
			}
		}
	}
	return ""
}

func squash(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) <= MaxSummary {
		return s
	}
	return string([]rune(s)[:MaxSummary-1]) + "…"
}

func clip(s string, max int) (string, bool) {
	if len(s) <= max {
		return s, false
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut], true
}

func fromUTF16(b []byte, order binary.ByteOrder) []byte {
	if len(b)%2 == 1 {
		b = b[:len(b)-1]
	}
	u := make([]uint16, len(b)/2)
	for i := range u {
		u[i] = order.Uint16(b[2*i:])
	}
	return []byte(string(utf16.Decode(u)))
}

func isLetter(c byte) bool { return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') }

func str(m map[string]any, key string) string {
	s, _ := m[key].(string)
	return s
}

func strs(m map[string]any, key string) []string {
	list, _ := m[key].([]any)
	out := make([]string, 0, len(list))
	for _, v := range list {
		if s, ok := v.(string); ok && s != "" {
			out = append(out, s)
		}
	}
	return out
}

func integer(m map[string]any, key string) int64 {
	switch v := m[key].(type) {
	case json.Number:
		if i, err := v.Int64(); err == nil {
			return i
		}
		if f, err := v.Float64(); err == nil {
			return int64(f)
		}
	case float64:
		return int64(v)
	}
	return 0
}
