// Package moltentest builds synthetic daemon roots for the tests of package
// moltendb: made-up content laid out the way a daemon lays out its sessions.
//
// Cursor33225 is the layout the agent-host daemon of Cursor 3.32.25 writes,
// as its version adapter gives it; Synthetic is a made-up one with other
// names and numbers, so a test can show the reader holds none of them.
package moltentest

import (
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"

	"github.com/Miks221/tether-public/internal/cursor/moltendb"

	_ "modernc.org/sqlite"
)

// Spec is a layout and what a sample writes besides: fields and keys the
// reader never reads, so a test can show they stay out.
type Spec struct {
	moltendb.Layout
	UserContext  int    // in a user message: the attached context
	UserState    int    // in a user message: the id of a JSON block of the model's prompt
	Thinking     int    // a step that is reasoning
	ToolResult   int    // in the message of a tool's kind: its result
	ToolCallID   int    // in a tool call: its id
	ShellOutput  int    // in a shell turn: its output block
	PromptPrefix string // the prompt index: the prefix and a 12-digit sequence, its value a block id
	OwnerKey     string // record: the owning client, a JSON string
	ListingKey   string // record: what the list shows, {title, updatedAtMs?}
}

// Cursor33225 is the layout of Cursor 3.32.25's agent-host daemon. Field
// numbers are those of its agent.v1 messages: ConversationTurnStructure,
// AgentConversationTurnStructure, ShellConversationTurnStructure,
// ShellCommand, UserMessage, ConversationStep, AssistantMessage, ToolCall and
// the tool calls' args messages.
func Cursor33225() Spec {
	return Spec{
		Layout: moltendb.Layout{
			RecordTable:         "ItemTable",
			BlockTable:          "cursorDiskKV",
			TurnPrefix:          "agentHost:turns:",
			BlobPrefix:          "agentKv:blob:",
			ManifestKey:         "agentHost:sessionManifest",
			ManifestVersionPath: []string{"manifestVersion"},
			ManifestVersion:     2,
			ManifestTurns:       []string{"listHeads", "turns"},
			RootBlob:            []string{"latestRootBlobIdHex"},
			LastTurn:            "lastTurn",
			Turn: moltendb.TurnFields{
				Agent: 1, AgentUser: 1, AgentSteps: 2, Shell: 2, ShellCommand: 1, CommandText: 1,
				UserText: 1, UserID: 2, UserAt: 25,
				Assistant: 1, AssistantText: 1, AssistantAt: 2,
				ToolCall: 2, ToolCallAt: 59, ToolArgs: 1, ToolResult: 2,
			},
			Tools: map[int]moltendb.Tool{
				1:  {Name: "Shell", Summary: []int{15, 1}, Fail: []int{2, 3, 4, 5, 7}}, // description, command; result is not success
				3:  {Name: "Delete", Summary: []int{1}, Fail: []int{2, 3, 4, 5, 6, 7}}, // path
				4:  {Name: "Glob", Summary: []int{2, 1}},                               // glob_pattern, target_directory
				5:  {Name: "Grep", Summary: []int{1, 2}},                               // pattern, path
				8:  {Name: "Read", Summary: []int{1}},                                  // path
				12: {Name: "Edit", Summary: []int{1}, Fail: []int{2, 3, 4, 6, 7}},      // path; write denied is not success
				13: {Name: "LS", Summary: []int{1}},                                    // path
				14: {Name: "ReadLints", Summary: []int{1}},                             // paths
				15: {Name: "CallMcpTool", Summary: []int{5, 1}},
				16: {Name: "SemanticSearch", Summary: []int{1}}, // query
				18: {Name: "WebSearch", Summary: []int{1}},      // search_term
				19: {Name: "Task", Summary: []int{1}},           // description
				23: {Name: "AskQuestion"},
				24: {Name: "Fetch", Summary: []int{1}},             // url
				25: {Name: "SwitchMode", Summary: []int{1}},        // target_mode_id
				37: {Name: "WebFetch", Summary: []int{1}},          // url
				44: {Name: "GetMcpTools", Summary: []int{2, 3, 1}}, // tool_name, pattern, server
				70: {Name: "CreateGoal"},
			},
			Meta: moltendb.MetaFields{
				Schema: "schemaVersion", ID: "sessionId", Title: "title", Workspaces: "workspacePaths",
				CreatedMs: "createdAtMs", UpdatedMs: "updatedAtMs", Unread: "isUnread", Archived: "isArchived",
			},
			MetaSchema:     1,
			ShellTool:      "Shell",
			HeldTurn:       moltendb.HeldTurn{Prefix: "agentHost:heldTurn:", Action: 2, UserAction: 1, UserMessage: 1},
			SessionListKey: "agentHost:listingProjection",
			ListingModel:   "modelId",
		},
		UserContext:  3,  // selected_context
		UserState:    10, // conversation_state_blob_id
		Thinking:     3,  // thinking_message
		ToolResult:   2,  // result
		ToolCallID:   57, // tool_call_id
		ShellOutput:  2,  // shell_output
		PromptPrefix: "agentHost:prompt:",
		OwnerKey:     "agentHost:owningClientInstanceId",
		ListingKey:   "agentHost:listingProjection",
	}
}

// Synthetic is a made-up layout: no name or number of it is Cursor's.
func Synthetic() Spec {
	return Spec{
		Layout: moltendb.Layout{
			RecordTable:         "records",
			BlockTable:          "blocks",
			TurnPrefix:          "t:turn:",
			BlobPrefix:          "t:blob:",
			ManifestKey:         "t:manifest",
			ManifestVersionPath: []string{"v"},
			ManifestVersion:     7,
			ManifestTurns:       []string{"heads", "count"},
			Turn: moltendb.TurnFields{
				Agent: 3, AgentUser: 5, AgentSteps: 6, Shell: 4, ShellCommand: 2, CommandText: 7,
				UserText: 2, UserID: 9, UserAt: 11,
				Assistant: 4, AssistantText: 3, AssistantAt: 8,
				ToolCall: 6, ToolCallAt: 12, ToolArgs: 3,
			},
			Tools: map[int]moltendb.Tool{9: {Name: "sh-tool", Summary: []int{2, 4}}},
			Meta: moltendb.MetaFields{
				Schema: "v", ID: "sid", Title: "name", Workspaces: "roots", CreatedMs: "ctime", UpdatedMs: "mtime",
				Unread: "fresh", Archived: "gone", Parent: "up", SideChat: "aside",
			},
			MetaSchema: 7,
			ShellTool:  "sh",
		},
		UserContext: 13, UserState: 14, Thinking: 7, ToolResult: 5, ToolCallID: 10, ShellOutput: 8,
		PromptPrefix: "t:prompt:",
	}
}

// Layout is the layout every sample uses unless a test picks another.
func Layout() moltendb.Layout { return Cursor33225().Layout }

// Msg is a user message.
type Msg struct {
	ID   string
	Text string
	At   int64 // unix ms; 0 writes none
}

// UserAt is when every sample's user message was sent, and AssistantAt when
// its assistant messages and tool calls started.
const (
	UserAt      = 1700000000000
	AssistantAt = 1700000000500
)

func User(text string) *Msg { return &Msg{Text: text, At: UserAt} }

// Arg is one argument of a tool call: a text field.
type Arg struct {
	Field int
	Text  string
}

// Call is a tool call.
type Call struct {
	Kind       int // the field of its kind
	Args       []Arg
	Result     string // the tool's result: written; only its case number is read
	ResultCase int    // result field; 0 is field 1, a success-shaped case
}

// Step is one step of an agent turn.
type Step struct {
	Text    string // an assistant message
	Thought string // reasoning
	Call    *Call
	Raw     []byte // a block stored as is
	Inline  bool   // the block sits in the turn itself instead of behind its id
	Missing bool   // the turn names a block that is not stored
}

func Say(text string) Step   { return Step{Text: text} }
func Think(text string) Step { return Step{Thought: text} }
func Tool(kind int, result string, args ...Arg) Step {
	return Step{Call: &Call{Kind: kind, Args: args, Result: result}}
}

// The tool calls of Cursor33225.
func ShellCall(description, command, output string) Step {
	args := []Arg{{1, command}, {2, "/work"}, {4, "call_1\nfc_1"}}
	if description != "" {
		args = append(args, Arg{15, description})
	}
	return Tool(1, output, args...)
}
func ReadCall(path, contents string) Step { return Tool(8, contents, Arg{1, path}) }
func EditCall(path, contents string) Step { return Tool(12, "ok", Arg{1, path}, Arg{6, contents}) }
func McpCall(tool, server, args string) Step {
	return Tool(15, "done", Arg{1, server + "-" + tool}, Arg{2, args}, Arg{5, tool}, Arg{9, server})
}

// Turn is one turn of a session.
type Turn struct {
	User    *Msg
	Steps   []Step
	Shell   string // set: a shell turn running this command
	Raw     []byte // set: the turn block as is
	Index   []byte // set: the index value as is, instead of the block's id
	Missing bool   // the index names a turn block that is not stored
}

// Session is a session directory to write.
type Session struct {
	ID         string
	Title      string
	Model      string // listing model id, when the store has one
	Workspace  string
	CreatedAt  int64
	UpdatedAt  int64 // 0 writes no such field
	Unread     *bool // nil writes no such field
	ListUnread *bool // the listing record's isUnread; nil writes none
	Archived   bool
	Parent     string
	SideChat   bool
	Imported   bool // a session the daemon imported from the old store
	Sparse     bool // meta.json carries none of the optional fields: update time, unread, archived
	Turns      []Turn
	FirstSeq   int64
	Head       any            // the manifest's turn count; nil writes the count of turns
	NoManifest bool           // no manifest record
	Manifest   map[string]any // merged into the manifest; a nil value removes the field
	Meta       map[string]any // merged into meta.json; a nil value removes the field
	RawMeta    []byte         // meta.json as is
	NoStore    bool           // no session.sqlite
}

func Bool(b bool) *bool { return &b }

// ID is the id of a block: its SHA-256.
func ID(block []byte) []byte {
	sum := sha256.Sum256(block)
	return sum[:]
}

// BlobKey is the key a block is stored under.
func BlobKey(l moltendb.Layout, block []byte) string {
	return l.BlobPrefix + hex.EncodeToString(ID(block))
}

// TurnKey is the index key of turn seq.
func TurnKey(l moltendb.Layout, seq int64) string {
	return fmt.Sprintf("%s%012d", l.TurnPrefix, seq)
}

// HeldKey is the block-table key of a turn the daemon is holding.
func HeldKey(l moltendb.Layout, turnID string) string {
	return l.HeldTurn.Prefix + turnID
}

// HeldBlob is the block-table value of a held turn whose user text is text.
// extra is another field of that user message; a preview does not return it.
func HeldBlob(l moltendb.Layout, text, extra string) []byte {
	h := l.HeldTurn
	user := appendBytes(nil, l.Turn.UserText, []byte(text))
	if extra != "" {
		user = appendBytes(user, 3, []byte(extra))
	}
	userAction := appendBytes(nil, h.UserMessage, user)
	action := appendBytes(nil, h.UserAction, userAction)
	return appendBytes(nil, h.Action, action)
}

// PutBlock inserts one block-table row into an existing session store.
func PutBlock(t testing.TB, root, id string, l moltendb.Layout, key string, value []byte) {
	t.Helper()
	path := filepath.Join(root, "sessions", id, "session.sqlite")
	pool, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err := pool.Exec(`INSERT INTO `+l.BlockTable+` (key, value) VALUES (?, ?)`, key, value); err != nil {
		t.Fatal(err)
	}
}

// AgentBlock encodes an agent turn naming user and steps (each a block id or
// a block). It carries unknown fields too, as a real turn block does.
func AgentBlock(f moltendb.TurnFields, user []byte, steps ...[]byte) []byte {
	var inner []byte
	if user != nil {
		inner = appendBytes(inner, f.AgentUser, user)
	}
	for _, s := range steps {
		inner = appendBytes(inner, f.AgentSteps, s)
	}
	inner = appendBytes(inner, 1003, []byte("req-1"))
	inner = protowire.AppendTag(inner, 1001, protowire.VarintType)
	inner = protowire.AppendVarint(inner, 16)
	var b []byte
	b = protowire.AppendTag(b, 1000, protowire.Fixed64Type)
	b = protowire.AppendFixed64(b, 42)
	return appendBytes(b, f.Agent, inner)
}

// ShellBlock encodes a shell turn naming cmd and out (block ids or blocks);
// out may be nil.
func ShellBlock(sp Spec, cmd, out []byte) []byte {
	inner := appendBytes(nil, sp.Turn.ShellCommand, cmd)
	if out != nil {
		inner = appendBytes(inner, sp.ShellOutput, out)
	}
	return appendBytes(nil, sp.Turn.Shell, inner)
}

// CommandBlock is the block of a shell turn's command.
func CommandBlock(f moltendb.TurnFields, cmd string) []byte {
	return appendBytes(nil, f.CommandText, []byte(cmd))
}

// UserBlock encodes a user message; state, when set, is the block id of its
// prompt.
func UserBlock(sp Spec, m Msg, state []byte) []byte {
	f := sp.Turn
	b := appendBytes(nil, f.UserText, []byte(m.Text))
	if m.ID != "" {
		b = appendBytes(b, f.UserID, []byte(m.ID))
	}
	b = appendBytes(b, sp.UserContext, appendBytes(nil, 1, []byte("SECRET-CONTEXT: an attached file's body")))
	if state != nil {
		b = appendBytes(b, sp.UserState, state)
	}
	if m.At != 0 {
		b = appendVarint(b, f.UserAt, uint64(m.At))
	}
	return b
}

// StepBlock encodes a step that is not Raw.
func StepBlock(sp Spec, st Step) []byte {
	f := sp.Turn
	switch {
	case st.Call != nil:
		var args []byte
		for _, a := range st.Call.Args {
			args = appendBytes(args, a.Field, []byte(a.Text))
		}
		tool := appendBytes(nil, f.ToolArgs, args)
		caseN := st.Call.ResultCase
		if caseN == 0 {
			caseN = 1
		}
		tool = appendBytes(tool, sp.ToolResult, appendBytes(nil, caseN, []byte(st.Call.Result)))
		call := appendBytes(nil, st.Call.Kind, tool)
		call = appendBytes(call, sp.ToolCallID, []byte("call_1\nfc_1"))
		call = appendVarint(call, f.ToolCallAt, AssistantAt)
		return appendBytes(nil, f.ToolCall, call)
	case st.Thought != "":
		th := appendBytes(nil, 1, []byte(st.Thought))
		th = appendVarint(th, 2, 1234)
		return appendBytes(nil, sp.Thinking, th)
	default:
		msg := appendBytes(nil, f.AssistantText, []byte(st.Text))
		msg = appendVarint(msg, f.AssistantAt, AssistantAt)
		return appendBytes(nil, f.Assistant, msg)
	}
}

func appendBytes(b []byte, num int, v []byte) []byte {
	b = protowire.AppendTag(b, protowire.Number(num), protowire.BytesType)
	return protowire.AppendBytes(b, v)
}

func appendVarint(b []byte, num int, v uint64) []byte {
	b = protowire.AppendTag(b, protowire.Number(num), protowire.VarintType)
	return protowire.AppendVarint(b, v)
}

// NewRoot is an empty daemon root (with its sessions directory) in a
// temporary directory.
func NewRoot(t testing.TB) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "daemon")
	if err := os.MkdirAll(filepath.Join(root, "sessions"), 0o700); err != nil {
		t.Fatal(err)
	}
	return root
}

// Write writes s under root laid out as Cursor33225 and returns its directory.
func Write(t testing.TB, root string, s Session) string {
	t.Helper()
	return WriteSpec(t, root, Cursor33225(), s)
}

// WriteSpec writes s under root laid out as sp and returns its directory.
func WriteSpec(t testing.TB, root string, sp Spec, s Session) string {
	t.Helper()
	dir := filepath.Join(root, "sessions", s.ID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	rootBlock := RootBlock(s)
	meta := s.RawMeta
	if meta == nil {
		meta = metaJSON(sp.Layout, s, rootBlock)
	}
	if err := os.WriteFile(filepath.Join(dir, "meta.json"), meta, 0o600); err != nil {
		t.Fatal(err)
	}
	if !s.NoStore {
		writeStore(t, filepath.Join(dir, "session.sqlite"), sp, s, rootBlock)
	}
	return dir
}

// RootBlock is a session's root block: 4 bytes of little-endian length and
// a JSON record of the session's structure. A lastTurn field in that JSON
// names a turn the index may not have copied yet; the reader appends it.
func RootBlock(s Session) []byte {
	doc, _ := json.Marshal(map[string]any{
		"version": 1, "promptPrefix": []string{}, "summarySlot": []string{}, "body": []any{len(s.Turns), 0},
		"turns": []any{len(s.Turns), 0}, "archives": []any{0, 0}, "structureId": hex.EncodeToString(ID([]byte(s.ID))),
	})
	b := binary.LittleEndian.AppendUint32(nil, uint32(len(doc)))
	return append(append(b, doc...), "\x00\x01tail"...)
}

func metaJSON(l moltendb.Layout, s Session, root []byte) []byte {
	m := l.Meta
	o := map[string]any{
		m.Schema: l.MetaSchema, m.ID: s.ID, m.Title: s.Title, m.CreatedMs: s.CreatedAt,
		"origin": "host-native", "latestRootBlobIdHex": hex.EncodeToString(ID(root)),
	}
	if s.Workspace != "" {
		o[m.Workspaces] = []string{s.Workspace, "/elsewhere"}
	} else {
		o[m.Workspaces] = []string{}
	}
	if m.UpdatedMs != "" && s.UpdatedAt != 0 && !s.Sparse {
		o[m.UpdatedMs] = s.UpdatedAt
	}
	if m.Unread != "" && s.Unread != nil && !s.Sparse {
		o[m.Unread] = *s.Unread
	}
	if m.Archived != "" && !s.Sparse {
		o[m.Archived] = s.Archived
	}
	if m.Parent != "" && s.Parent != "" {
		o[m.Parent] = s.Parent
	}
	if m.SideChat != "" && s.SideChat {
		o[m.SideChat] = true
	}
	if s.Imported {
		o["origin"] = "migrated-from-renderer-cas"
	}
	merge(o, s.Meta)
	b, err := json.Marshal(o)
	if err != nil {
		panic(err)
	}
	return b
}

func merge(o, with map[string]any) {
	for k, v := range with {
		if v == nil {
			delete(o, k)
		} else {
			o[k] = v
		}
	}
}

// setPath sets doc's value at path, making the objects on the way.
func setPath(doc map[string]any, path []string, v any) {
	for _, k := range path[:len(path)-1] {
		next, ok := doc[k].(map[string]any)
		if !ok {
			next = map[string]any{}
			doc[k] = next
		}
		doc = next
	}
	doc[path[len(path)-1]] = v
}

func writeStore(t testing.TB, path string, sp Spec, s Session, rootBlock []byte) {
	t.Helper()
	l := sp.Layout
	pool, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	for _, table := range []string{l.RecordTable, l.BlockTable} {
		if _, err := pool.Exec(`CREATE TABLE IF NOT EXISTS ` + table + ` (key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB)`); err != nil {
			t.Fatal(err)
		}
	}
	tx, err := pool.Begin()
	if err != nil {
		t.Fatal(err)
	}
	put := func(key string, val []byte) {
		if _, err := tx.Exec(`INSERT INTO `+l.BlockTable+` (key, value) VALUES (?, ?)`, key, val); err != nil {
			t.Fatal(err)
		}
	}
	record := func(key string, val any) {
		b, err := json.Marshal(val)
		if err != nil {
			t.Fatal(err)
		}
		// records are TEXT, as the daemon writes them
		if _, err := tx.Exec(`INSERT INTO `+l.RecordTable+` (key, value) VALUES (?, ?)`, key, string(b)); err != nil {
			t.Fatal(err)
		}
	}
	block := func(b []byte, store bool) []byte {
		if store {
			put(BlobKey(l, b), b)
		}
		return ID(b)
	}
	block(rootBlock, true)
	for i, turn := range s.Turns {
		seq := s.FirstSeq + int64(i)
		tb := turn.Raw
		if tb == nil && turn.Shell != "" {
			cmd := block(CommandBlock(l.Turn, turn.Shell), true)
			out := block(appendBytes(nil, 1, []byte("SECRET-SHELL-OUTPUT")), true)
			tb = ShellBlock(sp, cmd, out)
		}
		var prompt []byte
		if tb == nil {
			var user []byte
			if turn.User != nil {
				p, _ := json.Marshal(map[string]any{"role": "user", "content": turn.User.Text + "\n<attached_files>SECRET-PROMPT-BODY</attached_files>"})
				prompt = block(p, true)
				user = block(UserBlock(sp, *turn.User, prompt), true)
			}
			var steps [][]byte
			for _, st := range turn.Steps {
				b := st.Raw
				if b == nil {
					b = StepBlock(sp, st)
				}
				if st.Inline {
					steps = append(steps, b)
				} else {
					steps = append(steps, block(b, !st.Missing))
				}
			}
			tb = AgentBlock(l.Turn, user, steps...)
		}
		idx := block(tb, !turn.Missing)
		if turn.Index != nil {
			idx = turn.Index
		}
		put(TurnKey(l, seq), idx)
		if prompt != nil {
			put(fmt.Sprintf("%s%012d", sp.PromptPrefix, seq), prompt)
		}
	}
	if !s.NoManifest {
		n := s.FirstSeq + int64(len(s.Turns))
		doc := map[string]any{
			"sessionId": s.ID, "origin": "host-native", "createdAtMs": s.CreatedAt, "migratedBlobCount": 0,
			"latestRootBlobIdHex": hex.EncodeToString(ID(rootBlock)), "latestStructureIdHex": hex.EncodeToString(ID([]byte(s.ID))),
			"listHeads": map[string]any{"turns": n, "prompt": n, "archives": 0},
		}
		setPath(doc, l.ManifestVersionPath, l.ManifestVersion)
		var head any = n
		if s.Head != nil {
			head = s.Head
		}
		setPath(doc, l.ManifestTurns, head)
		merge(doc, s.Manifest)
		record(l.ManifestKey, doc)
	}
	if sp.OwnerKey != "" {
		record(sp.OwnerKey, "5f0c1d2e-0000-4000-8000-000000000001")
	}
	if sp.ListingKey != "" {
		listing := map[string]any{"title": s.Title}
		if s.Model != "" {
			listing["modelId"] = s.Model
		}
		if s.UpdatedAt != 0 {
			listing["updatedAtMs"] = s.UpdatedAt - 1
		}
		if s.ListUnread != nil {
			listing["isUnread"] = *s.ListUnread
		}
		record(sp.ListingKey, listing)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// WriteTranscript writes a daemon transcript of id under project, one line
// per {role, text} pair.
func WriteTranscript(t testing.TB, root, project, id string, lines ...[2]string) string {
	t.Helper()
	path := filepath.Join(root, "projects", project, "agent-transcripts", id, id+".jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, ln := range lines {
		row, _ := json.Marshal(map[string]any{
			"role":    ln[0],
			"message": map[string]any{"content": []map[string]string{{"type": "text", "text": ln[1]}}},
		})
		b.Write(row)
		b.WriteByte('\n')
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// The samples.

// Native is a session the daemon started: an agent turn and a shell turn.
func Native(id string) Session {
	return Session{
		ID: id, Title: "Native " + id, Workspace: "/work/alpha", CreatedAt: 1500, UpdatedAt: 2000, Unread: Bool(true),
		Turns: []Turn{
			{User: &Msg{ID: "a1", Text: "hello there", At: UserAt}, Steps: []Step{Say("hi, what next?")}},
			{Shell: "ls -la\necho done"},
		},
	}
}

// Imported is a session the daemon imported from the old store: no
// update time, no unread flag.
func Imported(id string) Session {
	return Session{
		ID: id, Title: "Imported " + id, Workspace: "/work/beta", CreatedAt: 1000, Imported: true,
		Turns: []Turn{{User: User("old question"), Steps: []Step{Say("old answer")}}},
	}
}

// Bare is a session whose meta.json carries none of the optional fields,
// as a session without a finished turn has it.
func Bare(id string) Session {
	return Session{
		ID: id, Title: "Bare " + id, Workspace: "/work/gamma", CreatedAt: 1400, UpdatedAt: 1450, Unread: Bool(false), Sparse: true,
		Turns: []Turn{{User: User("first"), Steps: []Step{Say("reply")}}},
	}
}

// Archived is an archived session.
func Archived(id string) Session {
	s := Native(id)
	s.Archived = true
	return s
}

// Child is a subagent's session (a layout that has the field marks it).
func Child(id, parent string) Session {
	s := Native(id)
	s.Parent = parent
	return s
}

// SideChat is a side chat (a layout that has the field marks it).
func SideChat(id string) Session {
	s := Native(id)
	s.SideChat = true
	return s
}

// Undecodable is a session whose turns cannot be decoded: junk blocks, an
// index value of the wrong length and an index naming a missing block.
func Undecodable(id string) Session {
	return Session{
		ID: id, Title: "Broken", CreatedAt: 1500,
		Turns: []Turn{
			{Raw: []byte{0xff, 0xff, 0xff, 0xff, 0x0f}},
			{Raw: []byte("not a turn at all")},
			{User: User("lost"), Index: []byte("short")},
			{User: User("gone"), Missing: true},
		},
	}
}

// OverBudget is a session of turns turns, each one step of size bytes of text.
func OverBudget(id string, turns, size int) Session {
	s := Session{ID: id, Title: "Big", CreatedAt: 1200}
	for i := range turns {
		text := fmt.Sprintf("turn %d ", i) + strings.Repeat("x", size)
		s.Turns = append(s.Turns, Turn{User: User(fmt.Sprintf("q%d", i)), Steps: []Step{Say(text)}})
	}
	return s
}

// HugeBlob is a session with one step block of size bytes of text, next to
// a small one.
func HugeBlob(id string, size int) Session {
	return Session{
		ID: id, Title: "Huge", CreatedAt: 1300,
		Turns: []Turn{{User: User("big one"), Steps: []Step{Say(strings.Repeat("y", size)), Say("small reply")}}},
	}
}

// OversizeMeta is a session whose meta.json is size bytes of valid JSON.
func OversizeMeta(id string, size int) Session {
	s := Native(id)
	l := Layout()
	pad := strings.Repeat("p", size)
	s.RawMeta = fmt.Appendf(nil, `{%q:%d,%q:%q,%q:%q,%q:1,"pad":%q}`, l.Meta.Schema, l.MetaSchema, l.Meta.ID, id, l.Meta.Title, "Too big", l.Meta.CreatedMs, pad)
	return s
}

// LinkSession writes Native(id) outside root and links root/sessions/id to it.
func LinkSession(t testing.TB, root, id string) {
	t.Helper()
	other := NewRoot(t)
	dir := Write(t, other, Native(id))
	if err := os.Symlink(dir, filepath.Join(root, "sessions", id)); err != nil {
		t.Skipf("symlink: %v", err)
	}
}

// LinkMeta writes Native(id) under root with its meta.json a link to a copy.
func LinkMeta(t testing.TB, root, id string) {
	t.Helper()
	dir := Write(t, root, Native(id))
	meta := filepath.Join(dir, "meta.json")
	copyPath := filepath.Join(t.TempDir(), "meta-copy.json")
	b, err := os.ReadFile(meta)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(copyPath, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(meta); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(copyPath, meta); err != nil {
		t.Skipf("symlink: %v", err)
	}
}
