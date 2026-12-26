package kiro

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Miks221/tether-public/internal/cursor/db"
)

const (
	sessA = "sess_00000000-0000-4000-8000-00000000000a"
	sessB = "sess_00000000-0000-4000-8000-00000000000b"
	sessC = "sess_00000000-0000-4000-8000-00000000000c"
	sessD = "sess_00000000-0000-4000-8000-00000000000d"
	sessW = "sess_00000000-0000-4000-8000-0000000000ee"
)

func entry(id, title, ws, at string, meta map[string]any) map[string]any {
	e := map[string]any{"id": id, "title": title, "status": "idle", "workspacePaths": []string{ws}, "rootPaths": []string{ws},
		"createdAt": "2026-10-20T00:00:00.000Z", "lastModifiedAt": at}
	if meta != nil {
		e["_meta"] = map[string]any{"kiro": meta}
	}
	return e
}

// writeIndex writes sessions/<hash>/.index/index.json under home.
func writeIndex(t *testing.T, home, hash string, entries ...map[string]any) {
	t.Helper()
	dir := filepath.Join(home, "sessions", hash, ".index")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]any{"schemaVersion": 2, "entries": entries})
	if err := os.WriteFile(filepath.Join(dir, "index.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeMessages(t *testing.T, home, hash, id string, lines ...string) string {
	t.Helper()
	dir := filepath.Join(home, "sessions", hash, id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "messages.jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func rec(id, payload string) string {
	return `{"id":"` + id + `","timestamp":"2026-10-23T08:00:00.000Z","payload":` + payload + `}`
}

func TestSessionsKeepOwnConversationsNewestFirst(t *testing.T) {
	home := t.TempDir()
	wsA, wsB := t.TempDir(), t.TempDir()
	writeIndex(t, home, "d596dd5e455b1d69",
		entry(sessA, "first", wsA, "2026-10-23T01:00:00.000Z", nil),
		entry(sessB, "second\nline", wsA, "2026-10-23T03:00:00.000Z", nil),
		entry(sessW, "workflow step", wsA, "2026-10-23T05:00:00.000Z", map[string]any{
			"workflow": map[string]any{"workflowId": "wf"}, "serverSession": map[string]any{"ownerSessionId": sessA, "role": "workflow-step"}}),
		entry("not-an-id", "bad", wsA, "2026-10-23T06:00:00.000Z", nil),
	)
	child := entry(sessC, "child", wsA, "2026-10-23T07:00:00.000Z", nil)
	child["parentSessionId"] = sessA
	writeIndex(t, home, "5cdae4671691ff92", entry(sessD, "other", wsB, "2026-10-23T02:00:00.000Z", nil), child)
	writeIndex(t, home, "notes", entry(sessC, "not a hash folder", wsB, "2026-10-23T09:00:00.000Z", nil))

	r := NewReader(Paths{Home: home})
	all, err := r.Sessions(0, "")
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, s := range all {
		ids = append(ids, s.ID)
	}
	if strings.Join(ids, ",") != sessB+","+sessD+","+sessA {
		t.Fatalf("sessions %v", ids)
	}
	if all[0].Title != "second line" || all[0].Workspace != wsA || all[0].Status != "idle" || all[0].UpdatedAt == 0 {
		t.Fatalf("first session %+v", all[0])
	}
	in, _ := r.Sessions(0, wsB)
	if len(in) != 1 || in[0].ID != sessD {
		t.Fatalf("workspace filter: %+v", in)
	}
	one, _ := r.Sessions(1, "")
	if len(one) != 1 || one[0].ID != sessB {
		t.Fatalf("limit: %+v", one)
	}
	if _, err := r.Session(sessW); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a workflow step must not be found: %v", err)
	}
	if _, err := r.Session("../" + sessA); !errors.Is(err, ErrBadID) {
		t.Fatalf("bad id: %v", err)
	}
}

func TestReadKeepsTextAndToolNamesOnly(t *testing.T) {
	home := t.TempDir()
	ws := t.TempDir()
	hash := "d596dd5e455b1d69"
	writeIndex(t, home, hash, entry(sessA, "t", ws, "2026-10-23T01:00:00.000Z", nil))
	path := writeMessages(t, home, hash, sessA,
		rec("m0", `{"type":"session_start","content":"STEERING-DOC","steeringDocuments":[{"content":"STEERING-DOC"}]}`),
		rec("m1", `{"type":"steering_inclusion","documents":["STEERING-DOC"]}`),
		rec("m2", `{"type":"user","content":"hi there"}`),
		rec("m3", `{"type":"assistant","operationType":"Reasoning","content":"THINKING"}`),
		rec("m4", `{"type":"assistant","operationType":"Say","content":"hello"}`),
		rec("m5", `{"type":"ContextualHookInvoked","name":"HOOK-NAME","status":"completed"}`),
		rec("m6", `{"type":"tool_call","toolCallId":"tc1","toolName":"execute_pwsh","kind":"execute","status":"completed","title":"Command","args":{"command":"go test\n ./..."}}`),
		rec("m7", `{"type":"tool_result","toolCallId":"tc1","success":true,"content":"TOOL-OUTPUT"}`),
		rec("m8", `{"type":"tool_call","toolCallId":"tc2","toolName":"str_replace","kind":"edit","status":"approved","title":"Edit","filePath":"`+filepath.ToSlash(filepath.Join(ws, "main.go"))+`","args":{"oldStr":"OLD-CONTENT","newStr":"NEW-CONTENT"}}`),
		rec("m9", `{"type":"tool_result","toolCallId":"tc2","success":false,"content":"TOOL-OUTPUT"}`),
		rec("m10", `{"type":"pending_interaction","toolCallId":"tc3","question":"Q"}`),
		`{"truncated json`,
	)
	r := NewReader(Paths{Home: home})
	page, err := r.Read(sessA, db.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(page)
	for _, hidden := range []string{"STEERING-DOC", "THINKING", "HOOK-NAME", "TOOL-OUTPUT", "OLD-CONTENT", "NEW-CONTENT"} {
		if strings.Contains(string(raw), hidden) {
			t.Fatalf("read returned %s: %s", hidden, raw)
		}
	}
	if len(page.Bubbles) != 4 {
		t.Fatalf("bubbles %s", raw)
	}
	b := page.Bubbles
	if b[0].Role != "user" || b[0].Text != "hi there" || b[1].Role != "assistant" || b[1].Text != "hello" {
		t.Fatalf("text bubbles %s", raw)
	}
	if b[2].Tool == nil || b[2].Tool.Name != "execute_pwsh" || b[2].Tool.Summary != "go test ./..." || b[2].Tool.Status != "completed" {
		t.Fatalf("command bubble %+v", b[2].Tool)
	}
	if b[3].Tool == nil || b[3].Tool.Summary != "main.go" || b[3].Tool.Status != "failed" {
		t.Fatalf("edit bubble %+v", b[3].Tool)
	}
	if b[0].RowID != 3 || page.NextAfterRowID != b[3].RowID || b[0].CreatedAt == 0 {
		t.Fatalf("rowids %s", raw)
	}

	// a line still being written is read once it is complete
	fh, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	fh.WriteString(`{"id":"m11","timestamp":"2026-10-23T08:00:01.000Z","payload":{"type":"user","content":"more`)
	fh.Sync()
	next, _ := r.Read(sessA, db.ReadOptions{AfterRowID: page.NextAfterRowID})
	if len(next.Bubbles) != 0 {
		t.Fatalf("a partial line was read: %+v", next.Bubbles)
	}
	fh.WriteString(`"}}` + "\n")
	fh.Close()
	next, _ = r.Read(sessA, db.ReadOptions{AfterRowID: page.NextAfterRowID})
	if len(next.Bubbles) != 1 || next.Bubbles[0].Text != "more" {
		t.Fatalf("after the line completed: %+v", next.Bubbles)
	}
	back, _ := r.Read(sessA, db.ReadOptions{BeforeRowID: b[2].RowID, Limit: 1})
	if len(back.Bubbles) != 1 || back.Bubbles[0].Text != "hello" {
		t.Fatalf("paging back: %+v", back.Bubbles)
	}
}

func TestReadNewSessionWithoutMessages(t *testing.T) {
	home := t.TempDir()
	hash := "d596dd5e455b1d69"
	writeIndex(t, home, hash, entry(sessA, "t", t.TempDir(), "2026-10-23T01:00:00.000Z", nil))
	if err := os.MkdirAll(filepath.Join(home, "sessions", hash, sessA), 0o700); err != nil {
		t.Fatal(err)
	}
	page, err := NewReader(Paths{Home: home}).Read(sessA, db.ReadOptions{})
	if err != nil || len(page.Bubbles) != 0 {
		t.Fatalf("empty session: %+v %v", page, err)
	}
}

func TestReadRefusesAMessagesFolder(t *testing.T) {
	home := t.TempDir()
	hash := "d596dd5e455b1d69"
	writeIndex(t, home, hash, entry(sessA, "t", t.TempDir(), "2026-10-23T01:00:00.000Z", nil))
	if err := os.MkdirAll(filepath.Join(home, "sessions", hash, sessA, "messages.jsonl"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := NewReader(Paths{Home: home}).Read(sessA, db.ReadOptions{}); err == nil {
		t.Fatal("a folder named messages.jsonl was read")
	}
}

// What the agent does, from the end of its messages: the newest tool_call
// without a tool_result runs (a description before the command); a result,
// or a turn record, ends it; with none running it works.
func TestActivityFromTheEndOfTheMessages(t *testing.T) {
	home := t.TempDir()
	hash := "d596dd5e455b1d69"
	writeIndex(t, home, hash, entry(sessA, "t", t.TempDir(), "2026-10-23T01:00:00.000Z", nil))
	path := writeMessages(t, home, hash, sessA, rec("a", `{"type":"turn_start","turnId":"t1"}`))
	r := NewReader(Paths{Home: home})
	add := func(payload string) {
		t.Helper()
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.WriteString(rec("x", payload) + "\n")
		f.Close()
	}
	check := func(want string) {
		t.Helper()
		a, err := r.Activity(sessA)
		raw, _ := json.Marshal(a)
		if err != nil || string(raw) != want {
			t.Fatalf("activity %s %v, want %s", raw, err, want)
		}
	}
	check(`{"kind":"working"}`)
	add(`{"type":"tool_call","toolCallId":"c1","toolName":"executePwsh","kind":"execute","title":"t","args":{"command":"go   test ./...","description":"Run the tests"}}`)
	check(`{"kind":"tool","name":"executePwsh","summary":"Run the tests"}`)
	add(`{"type":"tool_call","toolCallId":"c2","kind":"read","title":"Read file","args":{"path":"C:/w/main.go"},"content":"FILE BODY"}`)
	check(`{"kind":"tool","name":"read","summary":"main.go"}`)
	add(`{"type":"tool_result","toolCallId":"c2","success":true,"content":"FILE BODY"}`)
	check(`{"kind":"tool","name":"executePwsh","summary":"Run the tests"}`)
	add(`{"type":"tool_result","toolCallId":"c1","success":false}`)
	check(`{"kind":"working"}`)
	add(`{"type":"tool_call","toolCallId":"c3","toolName":"executePwsh","kind":"execute","args":{"command":"sleep 60"}}`)
	check(`{"kind":"tool","name":"executePwsh","summary":"sleep 60"}`)
	add(`{"type":"turn_end","stopReason":"cancelled","turnId":"t1"}`)
	check(`{"kind":"working"}`)
}

func TestLastTurnKeepsTheErrorKiroShowed(t *testing.T) {
	home := t.TempDir()
	hash := "d596dd5e455b1d69"
	writeIndex(t, home, hash, entry(sessA, "t", t.TempDir(), "2026-10-23T01:00:00.000Z", nil))
	path := writeMessages(t, home, hash, sessA,
		rec("a", `{"type":"turn_start","turnId":"t1"}`),
		rec("b", `{"type":"session_metadata","key":"displayError","value":{"message":"ERROR-TEXT","errorType":"ERR_SSL_BAD_DECRYPT"}}`),
		rec("c", `{"type":"session_metadata","key":"other","value":"not an object"}`),
		rec("d", `{"type":"turn_end","stopReason":"error","turnId":"t1"}`),
	)
	r := NewReader(Paths{Home: home})
	last, open, err := r.LastTurn(sessA)
	if err != nil || open || last.ID != "t1" || last.Stop != "error" || last.Error.Type != "ERR_SSL_BAD_DECRYPT" || last.Error.Message != "ERROR-TEXT" {
		t.Fatalf("got %+v open=%v err=%v", last, open, err)
	}
	// a new turn starts: open, the error belongs to the last one only
	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString(rec("e", `{"type":"turn_start","turnId":"t2"}`) + "\n")
	f.Close()
	if last, open, _ = r.LastTurn(sessA); !open || last.ID != "t1" {
		t.Fatalf("after turn_start: %+v open=%v", last, open)
	}
	f, _ = os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString(rec("f", `{"type":"turn_end","stopReason":"end_turn","turnId":"t2"}`) + "\n")
	f.Close()
	if last, open, _ = r.LastTurn(sessA); open || last.ID != "t2" || last.Stop != "end_turn" || last.Error != (TurnError{}) {
		t.Fatalf("after a good turn: %+v open=%v", last, open)
	}
	// the file replaced by a shorter one: read again from the start
	writeMessages(t, home, hash, sessA, rec("g", `{"type":"turn_start","turnId":"t9"}`))
	if last, open, _ = r.LastTurn(sessA); !open || last.ID != "" {
		t.Fatalf("after truncation: %+v open=%v", last, open)
	}
}
