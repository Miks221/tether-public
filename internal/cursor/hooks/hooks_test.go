package hooks

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/Miks221/tether-public/internal/protocol"
)

var now = time.UnixMilli(1_760_000_000_000)

func data(t *testing.T, ev protocol.Event) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(ev.Data, &m); err != nil {
		t.Fatalf("event data %s: %v", ev.Data, err)
	}
	return m
}

func mustParse(t *testing.T, event, payload string) Result {
	t.Helper()
	r, err := Parse(event, []byte(payload), now)
	if err != nil {
		t.Fatalf("parse %s: %v", event, err)
	}
	return r
}

func TestSessionStartAnnouncesTheConversation(t *testing.T) {
	r := mustParse(t, "sessionStart", `{"session_id":"c1","hook_event_name":"sessionStart","workspace_roots":["/c:/Users/me/proj"],"composer_mode":"agent"}`)
	if r.Conversation != "c1" || r.Turn != TurnNone || len(r.Events) != 1 {
		t.Fatalf("unexpected result %+v", r)
	}
	ev := r.Events[0]
	if ev.Type != protocol.EventConversationsChanged || ev.Conversation != "" || ev.TS != now.UnixMilli() {
		t.Fatalf("want a global conversations.changed, got %+v", ev)
	}
	if ids := data(t, ev)["ids"].([]any); len(ids) != 1 || ids[0] != "c1" {
		t.Fatalf("ids: %v", ids)
	}
	if r.Workspace == "" {
		t.Fatal("workspace root not carried")
	}
}

func TestProgressEventsMarkTheTurnBusy(t *testing.T) {
	cases := []struct {
		event, payload string
		check          func(map[string]any) bool
	}{
		{"afterAgentThought", `{"conversation_id":"c1","generation_id":"g1","text":"weighing options","duration_ms":1234}`,
			func(d map[string]any) bool {
				return d["type"] == "thought" && d["text"] == "weighing options" && d["duration_ms"] == 1234.0 && d["generation"] == "g1"
			}},
		{"afterAgentResponse", `{"conversation_id":"c1","generation_id":"g1","text":"done: 3 files"}`,
			func(d map[string]any) bool { return d["type"] == "response" && d["text"] == "done: 3 files" }},
		{"postToolUse", `{"conversation_id":"c1","generation_id":"g1","tool_name":"Shell","tool_input":{"command":"go   test\n ./..."},"tool_output":"{\"exit\":0}","duration":321}`,
			func(d map[string]any) bool {
				return d["type"] == "tool" && d["name"] == "Shell" && d["summary"] == "go test ./..." && d["duration_ms"] == 321.0
			}},
		{"postToolUse", `{"conversation_id":"c1","tool_name":"Read","tool_input":"{\"file_path\":\"/c:/w/main.go\"}"}`,
			func(d map[string]any) bool { return d["name"] == "Read" && d["summary"] == "/c:/w/main.go" }},
	}
	for _, c := range cases {
		r := mustParse(t, c.event, c.payload)
		if r.Turn != TurnBusy || len(r.Events) != 1 {
			t.Fatalf("%s: want one busy event, got %+v", c.event, r)
		}
		ev := r.Events[0]
		if ev.Type != protocol.EventConversation || ev.Conversation != "c1" {
			t.Fatalf("%s: wrong frame %+v", c.event, ev)
		}
		if d := data(t, ev); !c.check(d) {
			t.Fatalf("%s: data %v", c.event, d)
		}
		if strings.Contains(string(ev.Data), "exit") {
			t.Fatalf("%s: tool output must not be copied: %s", c.event, ev.Data)
		}
	}
}

// preToolUse names the tool about to run, by the description a shell call
// carries before its command; it and postToolUseFailure mark the turn busy
// and push no event of their own.
func TestPreToolUseNamesTheToolAboutToRun(t *testing.T) {
	r := mustParse(t, "preToolUse", `{"conversation_id":"c1","hook_event_name":"preToolUse","tool_name":"Shell","tool_use_id":"t1","cwd":"/w",`+
		`"tool_input":{"command":"go build ./... && scp tether relay-demo:","description":"Build abc1234 for three platforms;\n check relay-demo"}}`)
	want := protocol.Activity{Kind: protocol.ActivityTool, Name: "Shell", Summary: "Build abc1234 for three platforms; check relay-demo"}
	if !r.Known || r.Turn != TurnBusy || len(r.Events) != 0 || r.Activity == nil || *r.Activity != want {
		t.Fatalf("preToolUse %+v %+v", r, r.Activity)
	}
	r = mustParse(t, "preToolUse", `{"conversation_id":"c1","tool_name":"Read","tool_input":{"file_path":"/w/main.go"}}`)
	if *r.Activity != (protocol.Activity{Kind: protocol.ActivityTool, Name: "Read", Summary: "/w/main.go"}) {
		t.Fatalf("read %+v", r.Activity)
	}
	r = mustParse(t, "preToolUse", `{"conversation_id":"c1","tool_name":"MCP:thing","tool_input":{"weird":1}}`)
	if *r.Activity != (protocol.Activity{Kind: protocol.ActivityTool, Name: "MCP:thing"}) {
		t.Fatalf("an input of no known shape %+v", r.Activity)
	}
	r = mustParse(t, "postToolUseFailure", `{"conversation_id":"c1","tool_name":"Shell","tool_input":{"command":"x"},"error_message":"boom","failure_type":"error"}`)
	if !r.Known || r.Turn != TurnBusy || len(r.Events) != 0 || r.Activity == nil || r.Activity.Kind != protocol.ActivityWorking {
		t.Fatalf("postToolUseFailure %+v", r)
	}
	r = mustParse(t, "postToolUse", `{"conversation_id":"c1","tool_name":"Shell","tool_input":{"command":"go build","description":"Build it"}}`)
	if d := data(t, r.Events[0]); d["summary"] != "Build it" || r.Activity.Kind != protocol.ActivityWorking {
		t.Fatalf("postToolUse %v %+v", d, r.Activity)
	}
	raw, _ := json.Marshal(protocol.Activity{Kind: protocol.ActivityTool, Name: "Read"})
	if string(raw) != `{"kind":"tool","name":"Read","summary":""}` {
		t.Fatalf("a tool always carries its summary: %s", raw)
	}
	if raw, _ = json.Marshal(protocol.Activity{Kind: protocol.ActivityWorking, Name: "x"}); string(raw) != `{"kind":"working"}` {
		t.Fatalf("working alone: %s", raw)
	}
}

func TestStopEndsTheTurnAndCarriesUsage(t *testing.T) {
	r := mustParse(t, "stop", `{"conversation_id":"c1","generation_id":"g9","status":"completed","loop_count":2,"model":"claude-opus-5-5-high","model_id":"x","input_tokens":1200,"output_tokens":340,"cache_read_tokens":800,"cache_write_tokens":12,"user_email":"someone@example.com","transcript_path":"/t.jsonl"}`)
	if r.Turn != TurnIdle || r.StopStatus != "completed" || r.LoopCount != 2 || len(r.Events) != 2 {
		t.Fatalf("unexpected %+v", r)
	}
	d := data(t, r.Events[0])
	if d["type"] != "stop" || d["status"] != "completed" || d["loop_count"] != 2.0 || d["model"] != "claude-opus-5-5-high" ||
		d["input_tokens"] != 1200.0 || d["output_tokens"] != 340.0 || d["cache_read_tokens"] != 800.0 || d["cache_write_tokens"] != 12.0 {
		t.Fatalf("stop data %v", d)
	}
	if strings.Contains(string(r.Events[0].Data), "example.com") {
		t.Fatal("account email must not be pushed to clients")
	}
	if r.Events[1].Type != protocol.EventConversationsChanged {
		t.Fatalf("stop must also announce conversations.changed, got %s", r.Events[1].Type)
	}
}

func TestEventNameFallsBackToPayloadAndUnknownIsIgnored(t *testing.T) {
	r := mustParse(t, "", `{"conversation_id":"c1","hook_event_name":"afterAgentResponse","text":"x"}`)
	if r.Hook != "afterAgentResponse" || len(r.Events) != 1 {
		t.Fatalf("payload event name not used: %+v", r)
	}
	r = mustParse(t, "beforeReadFile", `{"conversation_id":"c1"}`)
	if r.Known || len(r.Events) != 0 {
		t.Fatalf("unknown hooks produce nothing: %+v", r)
	}
}

func TestMissingConversationIsAnError(t *testing.T) {
	if _, err := Parse("stop", []byte(`{"status":"completed"}`), now); err == nil {
		t.Fatal("stop without conversation id accepted")
	}
	if _, err := Parse("stop", []byte(`not json`), now); err == nil {
		t.Fatal("malformed payload accepted")
	}
}

func TestLongTextIsTruncatedOnARuneBoundary(t *testing.T) {
	long := strings.Repeat("继续", MaxText) // 6 bytes per pair, far past the limit
	payload, _ := json.Marshal(map[string]any{"conversation_id": "c1", "text": long})
	r := mustParse(t, "afterAgentResponse", string(payload))
	d := data(t, r.Events[0])
	text := d["text"].(string)
	if len(text) > MaxText || !utf8.ValidString(text) || d["truncated"] != true {
		t.Fatalf("len %d valid %v truncated %v", len(text), utf8.ValidString(text), d["truncated"])
	}
}

func TestNormalizeRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		if got := NormalizeRoot("/c:/Users/me/proj"); got != `C:\Users\me\proj` {
			t.Fatalf("windows root: %q", got)
		}
		if got := NormalizeRoot("file:///c%3A/Users/me/proj"); got != `C:\Users\me\proj` {
			t.Fatalf("file uri root: %q", got)
		}
	} else if got := NormalizeRoot("/Users/me/proj/"); got != "/Users/me/proj" {
		t.Fatalf("unix root: %q", got)
	}
	if NormalizeRoot("") != "" {
		t.Fatal("empty stays empty")
	}
}

func utf16Bytes(s string, order binary.ByteOrder, bom bool) []byte {
	var b bytes.Buffer
	if bom {
		_ = binary.Write(&b, order, uint16(0xFEFF))
	}
	for _, u := range utf16.Encode([]rune(s)) {
		_ = binary.Write(&b, order, u)
	}
	return b.Bytes()
}

func TestDecodeInputHandlesBOMAndUTF16(t *testing.T) {
	const doc = `{"conversation_id":"c1","text":"继续 ok"}`
	inputs := map[string][]byte{
		"utf8":            []byte(doc),
		"utf8 bom":        append([]byte{0xEF, 0xBB, 0xBF}, doc...),
		"utf16le bom":     utf16Bytes(doc, binary.LittleEndian, true),
		"utf16be bom":     utf16Bytes(doc, binary.BigEndian, true),
		"utf16le no bom":  utf16Bytes(doc, binary.LittleEndian, false),
		"utf16be no bom":  utf16Bytes(doc, binary.BigEndian, false),
		"surrounding ws":  []byte("\r\n  " + doc + "\r\n"),
		"utf16le + crlf":  utf16Bytes(doc+"\r\n", binary.LittleEndian, true),
		"utf8 bom + crlf": append([]byte{0xEF, 0xBB, 0xBF}, doc+"\r\n"...),
	}
	for name, in := range inputs {
		out, ok := DecodeInput(in)
		if !ok {
			t.Fatalf("%s: rejected", name)
		}
		var m map[string]string
		if err := json.Unmarshal(out, &m); err != nil || m["text"] != "继续 ok" {
			t.Fatalf("%s: decoded %q (%v)", name, out, err)
		}
	}
	for name, in := range map[string][]byte{
		"empty":     nil,
		"garbage":   []byte("{nope"),
		"array":     []byte(`[1,2]`),
		"string":    []byte(`"x"`),
		"odd utf16": append(utf16Bytes(`{"a`, binary.LittleEndian, true), 0x00),
	} {
		if _, ok := DecodeInput(in); ok {
			t.Fatalf("%s: accepted", name)
		}
	}
}

func TestInstallSnippet(t *testing.T) {
	exe := `C:\Program Files\tether\tether.exe`
	raw, err := InstallSnippet(exe, "")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Version int                            `json:"version"`
		Hooks   map[string][]map[string]any    `json:"hooks"`
		Extra   map[string]map[string][]string `json:"-"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("snippet is not JSON: %v\n%s", err, raw)
	}
	if doc.Version != 1 || len(doc.Hooks) != len(Registered) {
		t.Fatalf("unexpected snippet: %s", raw)
	}
	for _, name := range Registered {
		entries := doc.Hooks[name]
		if len(entries) != 1 {
			t.Fatalf("%s: %d entries", name, len(entries))
		}
		cmd, _ := entries[0]["command"].(string)
		if cmd != `"`+exe+`" hook `+name {
			t.Fatalf("%s: command %q", name, cmd)
		}
		to, _ := entries[0]["timeout"].(float64)
		if ObserveOnly(name) && to != ObserveTimeout || !ObserveOnly(name) && (to < 3 || to > 10) {
			t.Fatalf("%s: timeout %v", name, entries[0]["timeout"])
		}
		if _, ok := entries[0]["failClosed"]; ok {
			t.Fatalf("%s: tether's entries never fail closed", name)
		}
	}
	for _, name := range []string{PreToolUse, PostToolUseFailure} {
		if !ObserveOnly(name) || doc.Hooks[name] == nil {
			t.Fatalf("%s is not registered as observe-only", name)
		}
	}
	withCfg, _ := InstallSnippet("/usr/local/bin/tether", "/home/me/alt/node.toml")
	if !strings.Contains(string(withCfg), `"/usr/local/bin/tether hook stop --config /home/me/alt/node.toml"`) {
		t.Fatalf("config path not passed: %s", withCfg)
	}
	spaced, _ := InstallSnippet("/opt/t/tether", "/home/me/my cfg/node.toml")
	if !strings.Contains(string(spaced), `--config \"/home/me/my cfg/node.toml\"`) {
		t.Fatalf("paths with spaces must be quoted: %s", spaced)
	}
}
