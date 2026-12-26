// Package moltendb reads the sessions an agent-host daemon keeps under its
// root directory, strictly read-only:
//
//	<root>/sessions/<id>/meta.json       the session's list record
//	<root>/sessions/<id>/session.sqlite  its turns and content blocks
//	<root>/projects/*/agent-transcripts/<id>/<id>.jsonl  a transcript, the fallback
//
// The package holds no daemon-specific names: the tables, key prefixes,
// protobuf field numbers, tool kinds and record fields come from a Layout the
// caller (a version adapter) gives. Results have the shapes of package db, so
// a conversation reads the same whichever store it came from.
//
// Only user text, assistant text and one-line tool summaries leave it:
// reasoning, tool-result bytes, attached context and file contents are never
// decoded into results. A tool result's case number can mark the call as
// refused. Nothing it reads goes to a log.
package moltendb

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
)

// Layout is where one daemon version keeps a session.
type Layout struct {
	// RecordTable holds the session's records (its manifest), BlockTable its
	// turn index and content blocks; both are key/value tables of
	// session.sqlite. They may be the same table.
	RecordTable string
	BlockTable  string
	TurnPrefix  string // key prefix of the turn index; a key is it and a 12-digit sequence, its value a 32-byte block id
	BlobPrefix  string // key prefix of a content block; the rest of the key is the block id in lowercase hex
	// ManifestKey is the session's JSON record of list heads, in
	// RecordTable. ManifestVersionPath is the path in it to its version,
	// which must be ManifestVersion; ManifestTurns the path to the turn
	// count (the next sequence).
	ManifestKey         string
	ManifestVersionPath []string
	ManifestVersion     int
	ManifestTurns       []string
	// RootBlob is the path in the manifest to the hex id of the session's
	// root block. LastTurn is the JSON field of that block naming a turn
	// the index may not have copied yet. Empty RootBlob: that block is not
	// read.
	RootBlob   []string
	LastTurn   string
	Turn       TurnFields
	Tools      map[int]Tool // the kinds of a tool call, by their field number in it
	Meta       MetaFields
	MetaSchema int    // the schema version meta.json must carry
	ShellTool  string // tool name the line of a shell turn shows
	// HeldTurn is a turn the daemon has accepted and not dispatched, in
	// BlockTable. Zero Prefix: this version has none.
	HeldTurn HeldTurn
	// SessionListKey is a RecordTable key whose JSON carries what Cursor
	// shows in the sidebar (title, updatedAtMs, pins, unread). Empty if
	// this version does not store one. ListingModel is an optional string
	// field of that JSON naming the model of the session, when the store
	// has one.
	SessionListKey string
	ListingModel   string
}

// HeldTurn is the key and the protobuf fields of a held turn. The key is
// Prefix and the turn id. The value is a request; Action is the field that
// holds the action, UserAction the user-message case of that action, and
// UserMessage the field of that case that holds the user message. The text
// is Turn.UserText of that message.
type HeldTurn struct {
	Prefix                          string
	Action, UserAction, UserMessage int
}

// TurnFields are the protobuf field numbers of a turn block and of the
// blocks it names. A field holding a block holds its 32-byte id, or the
// block itself. A number marked optional may be 0: not read.
type TurnFields struct {
	Agent        int // the turn is an agent turn (a message)
	AgentUser    int // in it: the user message block
	AgentSteps   int // in it: one step block, repeated
	Shell        int // the turn is a shell turn (a message)
	ShellCommand int // in it: the command block
	CommandText  int // in the command block: the command line

	UserText int // in a user message: what the person typed
	UserID   int // optional: its id
	UserAt   int // optional: when it was sent, unix ms

	Assistant     int // a step that is an assistant message
	AssistantText int // in it: the text
	AssistantAt   int // optional: in it, unix ms
	ToolCall      int // a step that is a tool call; its kind is the field of it Tools names
	ToolCallAt    int // optional: in the tool call, unix ms
	ToolArgs      int // in the message of a tool's kind: its arguments
	ToolResult    int // optional: in that message, the result; 0 means it is not read
}

// Tool is one kind of tool call.
type Tool struct {
	Name string // what its line shows
	// Summary are fields of its arguments tried in order: the first that
	// holds text, squashed to its first line, is the line's summary.
	Summary []int
	// Fail are field numbers of the result message that mean the call did
	// not succeed. The bytes of the result are not decoded.
	Fail []int
}

// MetaFields are the JSON names of meta.json's fields. A name marked
// optional may be empty: the version has no such field.
type MetaFields struct {
	Schema     string // number
	ID         string // string, equal to the directory name
	Title      string
	Workspaces string // array of paths; the first is the session's workspace
	CreatedMs  string // unix ms
	UpdatedMs  string // optional: unix ms of the last change, when there was one
	Unread     string // optional: bool
	Archived   string // optional: truthy when archived
	Parent     string // optional: truthy on a subagent's session
	SideChat   string // optional: truthy on a side chat
}

// turnDigits is the length of a turn key's sequence.
const turnDigits = 12

// Bounds of a layout's tool table.
const (
	maxTools       = 256
	maxToolSummary = 8
	maxToolName    = 64 // runes
)

var tableName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)

func fieldOK(n int) bool {
	return n >= int(protowire.MinValidNumber) && n <= int(protowire.MaxValidNumber)
}

// distinct reports whether the non-zero numbers differ.
func distinct(ns ...int) bool {
	seen := map[int]bool{}
	for _, n := range ns {
		if n == 0 {
			continue
		}
		if seen[n] {
			return false
		}
		seen[n] = true
	}
	return true
}

// Validate reports a layout this package cannot use.
func (l Layout) Validate() error {
	if !tableName.MatchString(l.RecordTable) || !tableName.MatchString(l.BlockTable) {
		return errors.New("moltendb: layout: bad table name")
	}
	if l.TurnPrefix == "" || l.BlobPrefix == "" || l.ManifestKey == "" || len(l.ManifestTurns) == 0 || len(l.ManifestVersionPath) == 0 {
		return errors.New("moltendb: layout: key missing")
	}
	if len(l.RootBlob) == 0 != (l.LastTurn == "") || (l.LastTurn != "" && !heldPrefix.MatchString(l.LastTurn)) {
		return errors.New("moltendb: layout: root turn")
	}
	for _, k := range l.RootBlob {
		if k == "" {
			return errors.New("moltendb: layout: root turn")
		}
	}
	if strings.HasPrefix(l.TurnPrefix, l.BlobPrefix) || strings.HasPrefix(l.BlobPrefix, l.TurnPrefix) {
		return errors.New("moltendb: layout: key prefixes overlap")
	}
	f := l.Turn
	for _, n := range []int{f.Agent, f.AgentUser, f.AgentSteps, f.Shell, f.ShellCommand, f.CommandText,
		f.UserText, f.Assistant, f.AssistantText, f.ToolCall, f.ToolArgs} {
		if !fieldOK(n) {
			return fmt.Errorf("moltendb: layout: field number %d out of range", n)
		}
	}
	for _, n := range []int{f.UserID, f.UserAt, f.AssistantAt, f.ToolCallAt, f.ToolResult} {
		if n != 0 && !fieldOK(n) {
			return fmt.Errorf("moltendb: layout: field number %d out of range", n)
		}
	}
	if f.ToolResult != 0 && !distinct(f.ToolArgs, f.ToolResult) {
		return errors.New("moltendb: layout: tool result field collides")
	}
	if l.ListingModel != "" && !tableName.MatchString(l.ListingModel) {
		return errors.New("moltendb: layout: listing model field")
	}
	if !distinct(f.Agent, f.Shell) || !distinct(f.AgentUser, f.AgentSteps) || !distinct(f.Assistant, f.ToolCall) ||
		!distinct(f.UserText, f.UserID, f.UserAt) || !distinct(f.AssistantText, f.AssistantAt) {
		return errors.New("moltendb: layout: field numbers collide")
	}
	if len(l.Tools) == 0 || len(l.Tools) > maxTools {
		return errors.New("moltendb: layout: tool table empty or too large")
	}
	for n, t := range l.Tools {
		if !fieldOK(n) || n == f.ToolCallAt {
			return fmt.Errorf("moltendb: layout: tool field number %d", n)
		}
		if strings.TrimSpace(t.Name) == "" || len([]rune(t.Name)) > maxToolName || len(t.Summary) > maxToolSummary || len(t.Fail) > maxToolSummary {
			return fmt.Errorf("moltendb: layout: tool %d", n)
		}
		for _, a := range t.Summary {
			if !fieldOK(a) {
				return fmt.Errorf("moltendb: layout: tool %d: argument field %d", n, a)
			}
		}
		if len(t.Fail) > 0 && f.ToolResult == 0 {
			return fmt.Errorf("moltendb: layout: tool %d: failure cases without a result", n)
		}
		for _, a := range t.Fail {
			if !fieldOK(a) {
				return fmt.Errorf("moltendb: layout: tool %d: result field %d", n, a)
			}
		}
	}
	m := l.Meta
	for _, s := range []string{m.Schema, m.ID, m.Title, m.Workspaces, m.CreatedMs} {
		if s == "" {
			return errors.New("moltendb: layout: meta field missing")
		}
	}
	if l.ShellTool == "" {
		return errors.New("moltendb: layout: shell tool name missing")
	}
	return l.validateHeld()
}

var heldPrefix = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9:._-]{0,63}$`)

func (l Layout) validateHeld() error {
	h := l.HeldTurn
	if h.Prefix == "" {
		if h.Action != 0 || h.UserAction != 0 || h.UserMessage != 0 {
			return errors.New("moltendb: layout: held turn fields without a prefix")
		}
		return nil
	}
	if !heldPrefix.MatchString(h.Prefix) {
		return errors.New("moltendb: layout: held turn prefix")
	}
	for _, n := range []int{h.Action, h.UserAction, h.UserMessage} {
		if !fieldOK(n) {
			return fmt.Errorf("moltendb: layout: held turn field %d", n)
		}
	}
	if strings.HasPrefix(h.Prefix, l.TurnPrefix) || strings.HasPrefix(l.TurnPrefix, h.Prefix) ||
		strings.HasPrefix(h.Prefix, l.BlobPrefix) || strings.HasPrefix(l.BlobPrefix, h.Prefix) {
		return errors.New("moltendb: layout: key prefixes overlap")
	}
	return nil
}

// limits bound what one Reader reads. Tests shrink them.
type limits struct {
	metaFile   int64         // meta.json
	value      int64         // one value of session.sqlite
	budget     int64         // blocks decoded by one Read
	steps      int           // steps decoded per turn
	turnLines  int           // lines per turn; the rowid space of a turn is 1024
	turnKeys   int           // turn index entries read per session
	dirs       int           // session directories scanned
	dbFile     int64         // session.sqlite
	transcript int64         // a transcript file
	projects   int           // project directories looked through for a transcript
	open       int           // session databases open at once, in use or not
	wait       time.Duration // longest wait for a place when all are in use
	idle       time.Duration // an unused session database is closed after this
	query      time.Duration // one statement
}

func defaultLimits() limits {
	return limits{
		metaFile:   64 << 10,
		value:      8 << 20,
		budget:     32 << 20,
		steps:      256,
		turnLines:  1022,
		turnKeys:   200000,
		dirs:       10000,
		dbFile:     4 << 30,
		transcript: 64 << 20,
		projects:   4096,
		open:       16,
		wait:       5 * time.Second,
		idle:       5 * time.Second,
		query:      5 * time.Second,
	}
}

// rowsPerTurn spaces the rowids of consecutive turns: a turn's lines are
// seq*1024 + 1 + line (no line is rowid 0, which a read takes for "unset"),
// and the mark of what it left out is seq*1024 + 1023.
const rowsPerTurn = 1024
