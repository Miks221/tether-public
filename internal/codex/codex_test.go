package codex

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/cursor/db"
)

func TestMain(m *testing.M) {
	if beat := os.Getenv("TETHER_FAKE_SLEEPER"); beat != "" {
		for i := 0; ; i++ { // a command the app-server started, still running
			_ = os.WriteFile(beat, []byte(fmt.Sprint(i)), 0o600)
			time.Sleep(50 * time.Millisecond)
		}
	}
	if os.Getenv("TETHER_FAKE_APPSERVER") == "1" {
		fakeAppServer()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

const (
	idA = "01a16775-84f9-7a83-af18-175b9af4bd26"
	idB = "01a16778-9f51-7eb1-9271-11fc10ab2809"
	idC = "01a16779-0000-7000-8000-000000000001"
	idD = "01a16779-0000-7000-8000-000000000002"
	idE = "01a16779-0000-7000-8000-000000000003"
	idF = "01a16779-0000-7000-8000-000000000004"
)

func event(typ, extra string) string {
	return `{"timestamp":"2026-10-23T06:31:58.271Z","type":"event_msg","payload":{"type":"` + typ + `"` + extra + `}}`
}

func completed(item string) string {
	return event("item_completed", `,"completed_at_ms":1792737118272,"thread_id":"x","turn_id":"t1","item":`+item)
}

var sampleRollout = []string{
	`{"timestamp":"2026-10-23T06:31:57.675Z","type":"session_meta","payload":{"id":"x","cwd":"/tmp/p"}}`,
	event("task_started", `,"turn_id":"t1"`),
	`{"timestamp":"2026-10-23T06:31:58.259Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"# AGENTS.md instructions"}]}}`,
	`{"timestamp":"2026-10-23T06:31:58.259Z","type":"response_item","payload":{"type":"message","role":"developer","content":[{"type":"input_text","text":"secret developer text"}]}}`,
	completed(`{"type":"UserMessage","id":"u1","content":[{"type":"text","text":"Reply with: ok","text_elements":[]}]}`),
	completed(`{"type":"Reasoning","id":"r1","summary_text":["thinking"]}`),
	completed(`{"type":"CommandExecution","id":"c1","command":"go test ./...","status":"completed","aggregated_output":"ok"}`),
	completed(`{"type":"FileChange","id":"f1","changes":{"/p/a.go":{},"/p/b.go":{}},"status":"completed"}`),
	completed(`{"type":"AgentMessage","id":"m1","content":[{"type":"Text","text":"ok"}],"phase":"final_answer"}`),
	event("task_complete", `,"turn_id":"t1"`),
}

func writeLines(t *testing.T, path string, lines []string, tail string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"+tail), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestRolloutBubblesAndState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	writeLines(t, path, sampleRollout[:5], `{"timestamp":"x","type":"event_msg","payload":{"type":"item_comp`)
	f := &rollout{path: path}
	if err := f.update(); err != nil {
		t.Fatal(err)
	}
	if !f.generating || f.turn != "t1" || len(f.bubbles) != 1 || f.line != 5 {
		t.Fatalf("after the partial write: generating=%v turn=%q bubbles=%d line=%d", f.generating, f.turn, len(f.bubbles), f.line)
	}
	if b := f.bubbles[0]; b.Role != "user" || b.Text != "Reply with: ok" || b.RowID != 5 || b.CreatedAt != 1792737118272 {
		t.Fatalf("user bubble %+v", b)
	}
	writeLines(t, path, sampleRollout, "")
	if err := f.update(); err != nil {
		t.Fatal(err)
	}
	if f.generating {
		t.Fatal("task_complete must end the turn")
	}
	var got []string
	for _, b := range f.bubbles {
		s := b.Role + ":" + b.Text
		if b.Tool != nil {
			s = b.Role + ":" + b.Tool.Name + "=" + b.Tool.Summary
		}
		got = append(got, s)
	}
	want := "user:Reply with: ok|tool:shell=go test ./...|tool:edit=a.go, b.go|assistant:ok"
	if strings.Join(got, "|") != want {
		t.Fatalf("bubbles\n got %s\nwant %s", strings.Join(got, "|"), want)
	}
	for _, b := range f.bubbles {
		if strings.Contains(b.Text, "AGENTS.md") || strings.Contains(b.Text, "developer") {
			t.Fatal("injected context must not show")
		}
	}
	writeLines(t, path, sampleRollout[:2], "") // replaced by a shorter file
	if err := f.update(); err != nil {
		t.Fatal(err)
	}
	if len(f.bubbles) != 0 || !f.generating || f.line != 2 {
		t.Fatalf("after truncation: bubbles=%d generating=%v line=%d", len(f.bubbles), f.generating, f.line)
	}
}

func TestRolloutSkipsHugeLines(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	huge := completed(`{"type":"CommandExecution","id":"big","command":"x","aggregated_output":"` + strings.Repeat("a", maxRecord) + `"}`)
	writeLines(t, path, []string{huge, sampleRollout[4]}, "")
	f := &rollout{path: path}
	if err := f.update(); err != nil {
		t.Fatal(err)
	}
	if len(f.bubbles) != 1 || f.bubbles[0].RowID != 2 {
		t.Fatalf("want only the line after the huge one, got %+v", f.bubbles)
	}
}

// The activity of a turn from its response items: a call runs until its
// output line; the newest of several running calls shows; a call naming no
// call_id runs until the next line, unless it says it finished; reasoning
// is thinking; a description shows before the command; an input of an
// unknown shape gives the name alone; the end of the turn is nothing.
func TestRolloutActivity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	item := func(p string) string {
		return `{"timestamp":"2026-10-23T06:32:00.000Z","type":"response_item","payload":` + p + `}`
	}
	lines := []string{sampleRollout[0], event("task_started", `,"turn_id":"t1"`)}
	f := &rollout{path: path}
	check := func(want string, add ...string) {
		t.Helper()
		lines = append(lines, add...)
		writeLines(t, path, lines, "")
		if err := f.update(); err != nil {
			t.Fatal(err)
		}
		got := "null"
		if a := f.activity(); a != nil {
			raw, _ := json.Marshal(a)
			got = string(raw)
		}
		if got != want {
			t.Fatalf("after %q:\n got %s\nwant %s", add, got, want)
		}
	}
	tests := `{"kind":"tool","name":"exec_command","summary":"Run the unit tests"}`
	check(`{"kind":"working"}`)
	check(tests, item(`{"type":"function_call","name":"exec_command","arguments":"{\"cmd\":\"go test ./...\",\"description\":\"Run the unit tests\"}","call_id":"a"}`))
	check(`{"kind":"tool","name":"shell","summary":"ls -la"}`, item(`{"type":"function_call","name":"shell","arguments":"{\"command\":\"ls   -la\"}","call_id":"b"}`))
	check(tests, item(`{"type":"function_call_output","call_id":"b","output":"x"}`))
	check(`{"kind":"working"}`, item(`{"type":"function_call_output","call_id":"a","output":"y"}`))
	check(`{"kind":"tool","name":"web_search","summary":"go 1.26 release notes"}`, item(`{"type":"web_search_call","status":"in_progress","action":{"type":"search","query":"go 1.26 release notes"}}`))
	check(`{"kind":"working"}`, item(`{"type":"web_search_call","status":"completed","action":{"type":"search","query":"x"}}`))
	check(`{"kind":"tool","name":"local_shell","summary":"bash -lc make"}`, item(`{"type":"local_shell_call","call_id":"d","status":"in_progress","action":{"type":"exec","command":["bash","-lc","make"]}}`))
	check(`{"kind":"working"}`, item(`{"type":"local_shell_call_output","call_id":"d","output":"z"}`))
	check(`{"kind":"thinking"}`, item(`{"type":"reasoning","summary":[]}`))
	check(`{"kind":"tool","name":"mystery","summary":""}`, item(`{"type":"custom_tool_call","name":"mystery","input":"some raw text","call_id":"c"}`))
	check(`{"kind":"working"}`, item(`{"type":"custom_tool_call_output","call_id":"c","output":"w"}`))
	check(`{"kind":"thinking"}`, item(`{"type":"reasoning","summary":[]}`))
	check(`{"kind":"working"}`, item(`{"type":"a_kind_of_item_not_known_yet"}`))
	check(`{"kind":"thinking"}`, item(`{"type":"reasoning","summary":[]}`))
	check(`{"kind":"working"}`, item(`{"type":"message","role":"assistant","content":[]}`))
	check(`null`, event("task_complete", `,"turn_id":"t1"`))
}

// A task_complete that carries an error ends the turn as an error and keeps
// the message as a notice. A clean end stays completed. An error for another
// turn is left alone. The message is not written anywhere but the bubble.
func TestRolloutTurnError(t *testing.T) {
	const notice = "synthetic block: start a new session"
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	f := &rollout{path: path}
	lines := []string{sampleRollout[0], event("task_started", `,"turn_id":"t1"`)}
	writeLines(t, path, append(lines, event("task_complete", `,"turn_id":"t2","error":{"message":"`+notice+`","codex_error_info":"cyber_policy"}`)), "")
	if err := f.update(); err != nil {
		t.Fatal(err)
	}
	if !f.generating || f.ended != "" || len(f.bubbles) != 0 {
		t.Fatalf("another turn's error: generating=%v ended=%q bubbles=%d", f.generating, f.ended, len(f.bubbles))
	}
	writeLines(t, path, append(lines, event("task_complete", `,"turn_id":"t1","error":{"message":"  `+notice+`  ","codex_error_info":{"http_connection_failed":{"http_status_code":403}}}`)), "")
	f = &rollout{path: path}
	if err := f.update(); err != nil {
		t.Fatal(err)
	}
	if f.generating || f.ended != "error" || f.activity() != nil {
		t.Fatalf("after the error: generating=%v ended=%q activity=%v", f.generating, f.ended, f.activity())
	}
	if len(f.bubbles) != 1 || f.bubbles[0].Role != "notice" || f.bubbles[0].Text != notice || f.bubbles[0].RowID != 3 || f.bubbles[0].CreatedAt == 0 {
		t.Fatalf("notice %+v", f.bubbles)
	}
	writeLines(t, path, append(lines, event("task_complete", `,"turn_id":"t1","error":{"message":"   ","codex_error_info":"cyber_policy"}`)), "")
	f = &rollout{path: path}
	if err := f.update(); err != nil {
		t.Fatal(err)
	}
	if f.generating || f.ended != "error" || len(f.bubbles) != 0 {
		t.Fatalf("empty message: generating=%v ended=%q bubbles=%d", f.generating, f.ended, len(f.bubbles))
	}
	long := strings.Repeat("x", db.MaxBubbleText+1)
	writeLines(t, path, append(lines, event("task_complete", `,"turn_id":"t1","error":{"message":"`+long+`"}`)), "")
	f = &rollout{path: path}
	if err := f.update(); err != nil {
		t.Fatal(err)
	}
	if len(f.bubbles) != 1 || !f.bubbles[0].Truncated || f.bubbles[0].Text != long[:db.MaxBubbleText] {
		t.Fatalf("clipped %+v", f.bubbles)
	}
}

func TestWindowPaging(t *testing.T) {
	var all []db.Bubble
	for i := int64(1); i <= 10; i++ {
		all = append(all, db.Bubble{RowID: i * 3})
	}
	rows := func(p db.Page) string {
		var s []string
		for _, b := range p.Bubbles {
			s = append(s, fmt.Sprint(b.RowID))
		}
		return strings.Join(s, ",")
	}
	p := window(all, db.ReadOptions{Limit: 3})
	if rows(p) != "24,27,30" || p.NextAfterRowID != 30 || p.NextBeforeRowID != 24 {
		t.Fatalf("latest %s %+v", rows(p), p)
	}
	p = window(all, db.ReadOptions{BeforeRowID: 24, Limit: 3})
	if rows(p) != "15,18,21" || p.NextBeforeRowID != 15 || p.NextAfterRowID != 0 {
		t.Fatalf("before %s %+v", rows(p), p)
	}
	p = window(all, db.ReadOptions{AfterRowID: 25, Limit: 10})
	if rows(p) != "27,30" || p.NextAfterRowID != 30 {
		t.Fatalf("after %s %+v", rows(p), p)
	}
	p = window(all, db.ReadOptions{AfterRowID: 30})
	if rows(p) != "" || p.NextAfterRowID != 30 {
		t.Fatalf("nothing new %s %+v", rows(p), p)
	}
}

// fakeHome makes a Codex home with a thread index and one rollout.
func fakeHome(t *testing.T) Paths {
	t.Helper()
	home := t.TempDir()
	roll := filepath.Join(home, "sessions", "2026", "rollout-a.jsonl")
	if err := os.MkdirAll(filepath.Dir(roll), 0o700); err != nil {
		t.Fatal(err)
	}
	writeLines(t, roll, sampleRollout, "")
	outside := filepath.Join(t.TempDir(), "rollout-x.jsonl")
	writeLines(t, outside, sampleRollout, "")
	pool, err := sql.Open("sqlite", "file:"+filepath.ToSlash(filepath.Join(home, "state_5.sqlite")))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	stmts := []string{
		`CREATE TABLE threads (id TEXT PRIMARY KEY, rollout_path TEXT, created_at INTEGER, updated_at INTEGER, source TEXT, cwd TEXT,
			title TEXT, archived INTEGER, updated_at_ms INTEGER, thread_source TEXT, preview TEXT, name TEXT)`,
	}
	rows := []struct {
		id, source, threadSource, name, title string
		archived                              int
		updated                               int64
		rollout                               string
	}{
		{idA, "vscode", "user", "", "Fix tests", 0, 3000, roll},
		{idB, "cli", "", "Renamed", "Old title", 0, 2000, outside},
		{idC, `{"subagent":{"other":"guardian"}}`, "guardian_review", "", "review", 0, 4000, roll},
		{idD, "vscode", "user", "", "archived", 1, 5000, roll},
		{idE, "exec", "user", "", "You are a reviewer", 0, 6000, roll},
		{idF, "mcp", "user", "", "mcp run", 0, 7000, roll},
	}
	for _, s := range stmts {
		if _, err := pool.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
	for _, r := range rows {
		if _, err := pool.Exec(`INSERT INTO threads VALUES (?, ?, 0, 0, ?, '/tmp/p', ?, ?, ?, ?, 'preview', ?)`,
			r.id, r.rollout, r.source, r.title, r.archived, r.updated, r.threadSource, r.name); err != nil {
			t.Fatal(err)
		}
	}
	return Paths{Home: home}
}

func TestReaderListsUserThreadsOnly(t *testing.T) {
	p := fakeHome(t)
	if !p.Installed() {
		t.Fatal("state database not found")
	}
	r, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	ctx := context.Background()
	list, err := r.Threads(ctx, 10, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].ID != idA || list[1].ID != idB || list[0].Title != "Fix tests" || list[1].Title != "Renamed" {
		t.Fatalf("threads %+v", list)
	}
	if changed, _ := r.Changed(ctx, 2500); len(changed) != 1 || changed[0].ID != idA {
		t.Fatalf("changed since 2500: %+v", changed)
	}
	if _, err := r.Thread(ctx, idC); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a guardian review must not be found, got %v", err)
	}
	for _, id := range []string{idE, idF} {
		if _, err := r.Thread(ctx, id); !errors.Is(err, ErrNotFound) {
			t.Fatalf("a codex exec or MCP run must not be found, got %v", err)
		}
	}
	if _, err := r.Thread(ctx, "../etc"); !errors.Is(err, ErrBadID) {
		t.Fatalf("bad id: %v", err)
	}
	page, err := r.Read(ctx, idA, db.ReadOptions{})
	if err != nil || len(page.Bubbles) != 4 {
		t.Fatalf("read: %v %+v", err, page)
	}
	if _, err := r.Read(ctx, idB, db.ReadOptions{}); err == nil {
		t.Fatal("a rollout outside the Codex home must be refused")
	}
	tA, _ := r.Thread(ctx, idA)
	if st, err := r.State(tA); err != nil || st.Generating || st.LastRow != 9 {
		t.Fatalf("state %+v %v", st, err)
	}
}

func TestRolloutPathStaysInSessions(t *testing.T) {
	home := t.TempDir()
	r := &Reader{home: home}
	in := filepath.Join(home, "sessions", "2026", "a.jsonl")
	writeLines(t, filepath.Join(home, "history.jsonl"), nil, "")
	if err := os.MkdirAll(filepath.Dir(in), 0o700); err != nil {
		t.Fatal(err)
	}
	writeLines(t, in, nil, "")
	if got, err := r.rolloutPath(in); err != nil || filepath.Base(got) != "a.jsonl" {
		t.Fatalf("session rollout refused: %q %v", got, err)
	}
	for _, p := range []string{filepath.Join(home, "history.jsonl"), filepath.Join(home, "sessions", "nope.jsonl"),
		filepath.Join(home, "sessions"), filepath.Join(home, "sessions", "2026", "..", "..", "history.jsonl")} {
		if _, err := r.rolloutPath(p); err == nil {
			t.Errorf("%s accepted", p)
		}
	}
	outside := filepath.Join(t.TempDir(), "x.jsonl")
	writeLines(t, outside, nil, "")
	link := filepath.Join(home, "sessions", "link.jsonl")
	if os.Symlink(outside, link) == nil {
		if _, err := r.rolloutPath(link); err == nil {
			t.Error("a symlink out of the sessions folder was followed")
		}
	}
}

func TestReaderWorkspaceThroughSymlink(t *testing.T) {
	p := fakeHome(t)
	real := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, link); err != nil {
		t.Skip("no symlinks here:", err)
	}
	if real, err := filepath.EvalSymlinks(real); err == nil {
		pool, err := sql.Open("sqlite", "file:"+filepath.ToSlash(filepath.Join(p.Home, "state_5.sqlite")))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(`UPDATE threads SET cwd = ? WHERE id = ?`, real, idA); err != nil {
			t.Fatal(err)
		}
		pool.Close()
	}
	r, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	for _, ws := range []string{link, link + string(filepath.Separator)} {
		if list, err := r.Threads(context.Background(), 10, ws); err != nil || len(list) != 1 || list[0].ID != idA {
			t.Fatalf("workspace %s: %+v %v", ws, list, err)
		}
	}
	if list, _ := r.Threads(context.Background(), 10, "/tmp/p"); len(list) != 1 || list[0].ID != idB {
		t.Fatalf("exact cwd: %+v", list)
	}
}

func TestReaderWindowsLongPathWorkspace(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("windows paths")
	}
	p := fakeHome(t)
	ws := `C:\Users\someone\Proj`
	pool, err := sql.Open("sqlite", "file:"+filepath.ToSlash(filepath.Join(p.Home, "state_5.sqlite")))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(`UPDATE threads SET cwd = ? WHERE id = ?`, `\\?\`+ws, idA); err != nil {
		t.Fatal(err)
	}
	pool.Close()
	r, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	for _, q := range []string{ws, `c:\users\someone\proj\`, `\\?\` + ws} {
		if list, err := r.Threads(context.Background(), 10, q); err != nil || len(list) != 1 || list[0].ID != idA {
			t.Fatalf("workspace %s: %+v %v", q, list, err)
		}
	}
	for in, want := range map[string]string{`\\?\` + ws: ws, ws: ws, `\\?\UNC\srv\share`: `\\?\UNC\srv\share`, "/tmp/p": "/tmp/p"} {
		if got := PlainPath(in); got != want {
			t.Errorf("PlainPath(%s) = %s, want %s", in, got, want)
		}
	}
}

// fakeRouter plays the desktop app's router on one connection.
type fakeRouter struct {
	t    *testing.T
	conn net.Conn
}

func (f fakeRouter) read() map[string]any {
	var head [4]byte
	if _, err := io.ReadFull(f.conn, head[:]); err != nil {
		f.t.Errorf("router read: %v", err)
		return nil
	}
	body := make([]byte, binary.LittleEndian.Uint32(head[:]))
	if _, err := io.ReadFull(f.conn, body); err != nil {
		f.t.Errorf("router read: %v", err)
		return nil
	}
	var m map[string]any
	_ = json.Unmarshal(body, &m)
	return m
}

func (f fakeRouter) write(m any) {
	b, _ := json.Marshal(m)
	out := binary.LittleEndian.AppendUint32(nil, uint32(len(b)))
	if _, err := f.conn.Write(append(out, b...)); err != nil {
		f.t.Errorf("router write: %v", err)
	}
}

func TestIPCFollowerRequests(t *testing.T) {
	client, server := net.Pipe()
	defer server.Close()
	r := fakeRouter{t, server}
	done := make(chan struct{})
	go func() {
		defer close(done)
		m := r.read()
		if m["method"] != "initialize" || m["type"] != "request" {
			t.Errorf("first message %v", m)
			return
		}
		r.write(map[string]any{"type": "response", "requestId": m["requestId"], "resultType": "success", "result": map[string]any{"clientId": "c-tether"}})

		m = r.read() // owner discovery: answer a discovery request and a broadcast first
		if m["method"] != "thread-owner-discovery" || m["sourceClientId"] != "c-tether" || m["version"] != float64(1) {
			t.Errorf("owner discovery %v", m)
		}
		r.write(map[string]any{"type": "broadcast", "method": "thread-stream-state-changed", "params": map[string]any{}})
		r.write(map[string]any{"type": "client-discovery-request", "requestId": "d1", "request": map[string]any{"method": "x"}})
		if d := r.read(); d["type"] != "client-discovery-response" || d["requestId"] != "d1" || d["response"].(map[string]any)["canHandle"] != false {
			t.Errorf("discovery answer %v", d)
		}
		r.write(map[string]any{"type": "response", "requestId": m["requestId"], "resultType": "error", "error": "no-client-found"})

		m = r.read()
		p := m["params"].(map[string]any)
		req := p["turnStart"].(map[string]any)["request"].(map[string]any)
		input := req["input"].([]any)[0].(map[string]any)
		if m["method"] != "thread-follower-start-turn" || m["version"] != float64(2) || p["conversationId"] != idA || req["threadId"] != idA ||
			input["text"] != "hello" || req["cwd"] != "/tmp/p" {
			t.Errorf("start turn %v", m)
		}
		r.write(map[string]any{"type": "response", "requestId": m["requestId"], "resultType": "success",
			"result": map[string]any{"result": map[string]any{"turn": map[string]any{"id": "turn-2", "status": "inProgress"}}}})

		m = r.read()
		if m["method"] != "thread-follower-interrupt-turn" || m["version"] != float64(4) || m["params"].(map[string]any)["expectedTurnId"] != "turn-2" {
			t.Errorf("interrupt %v", m)
		}
		r.write(map[string]any{"type": "response", "requestId": m["requestId"], "resultType": "error", "error": "not-owner"})
	}()
	ctx := context.Background()
	c, err := newIPC(ctx, client)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.Owner(ctx, idA); !errors.Is(err, ErrNoOwner) {
		t.Fatalf("owner: %v", err)
	}
	turn, err := c.StartTurn(ctx, Thread{ID: idA, Cwd: "/tmp/p"}, "hello", nil, time.Now())
	if err != nil || turn != "turn-2" {
		t.Fatalf("start turn: %q %v", turn, err)
	}
	var re *RequestError
	if err := c.Interrupt(ctx, idA, "turn-2"); !errors.As(err, &re) || re.Reason != "not-owner" {
		t.Fatalf("interrupt: %v", err)
	}
	<-done
}

// A turn with pictures sends each as a localImage input after the text, and
// the restore message records them as the desktop app's composer does:
// imageAttachments {id "<message>:<input index>", src and localPath the path}.
func TestIPCStartTurnCarriesPictures(t *testing.T) {
	client, server := net.Pipe()
	defer server.Close()
	r := fakeRouter{t, server}
	done := make(chan struct{})
	go func() {
		defer close(done)
		m := r.read()
		r.write(map[string]any{"type": "response", "requestId": m["requestId"], "resultType": "success", "result": map[string]any{"clientId": "c-tether"}})
		m = r.read()
		p := m["params"].(map[string]any)["turnStart"].(map[string]any)
		req := p["request"].(map[string]any)
		input := req["input"].([]any)
		restore := p["context"].(map[string]any)["restoreMessage"].(map[string]any)
		msg := req["clientUserMessageId"].(string)
		attached := restore["context"].(map[string]any)["imageAttachments"].([]any)
		if len(input) != 3 || input[0].(map[string]any)["text"] != "look" ||
			input[1].(map[string]any)["type"] != "localImage" || input[1].(map[string]any)["path"] != "/u/a.png" ||
			input[2].(map[string]any)["type"] != "localImage" || input[2].(map[string]any)["path"] != "/u/b.jpg" {
			t.Errorf("input %v", input)
		}
		if len(attached) != 2 || attached[0].(map[string]any)["id"] != msg+":1" || attached[0].(map[string]any)["src"] != "/u/a.png" ||
			attached[0].(map[string]any)["localPath"] != "/u/a.png" || attached[1].(map[string]any)["id"] != msg+":2" {
			t.Errorf("image attachments %v", attached)
		}
		r.write(map[string]any{"type": "response", "requestId": m["requestId"], "resultType": "success",
			"result": map[string]any{"result": map[string]any{"turn": map[string]any{"id": "turn-3"}}}})
	}()
	ctx := context.Background()
	c, err := newIPC(ctx, client)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if turn, err := c.StartTurn(ctx, Thread{ID: idA, Cwd: "/tmp/p"}, "look", []string{"/u/a.png", "/u/b.jpg"}, time.Now()); err != nil || turn != "turn-3" {
		t.Fatalf("start turn: %q %v", turn, err)
	}
	<-done
}

func TestIPCContextEndsRequest(t *testing.T) {
	client, server := net.Pipe()
	defer server.Close()
	go func() {
		r := fakeRouter{t, server}
		m := r.read()
		r.write(map[string]any{"type": "response", "requestId": m["requestId"], "resultType": "success", "result": map[string]any{"clientId": "c"}})
		r.read() // never answered
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	c, err := newIPC(ctx, client)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.Owner(ctx, idA); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want the deadline, got %v", err)
	}
}

func TestThreadURL(t *testing.T) {
	if u, err := ThreadURL(idA); err != nil || u != "codex://threads/"+idA {
		t.Fatalf("%q %v", u, err)
	}
	for _, bad := range []string{"", "x", idA + "&prompt=hi", strings.ToUpper(idA)} {
		if _, err := ThreadURL(bad); err == nil {
			t.Fatalf("%q must be refused", bad)
		}
	}
}

// The folder is one query value: & # ? and spaces in it cannot add or
// change parameters.
func TestNewThreadURL(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "a b+c&prompt=hi#x?y")
	u, err := NewThreadURL(dir)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(u, " ") || strings.Contains(u, "+") || !strings.Contains(u, "a%20b%2Bc") {
		t.Fatalf("spaces must be %%20 and + %%2B: %q", u)
	}
	parsed, err := url.Parse(u)
	if err != nil || parsed.Scheme != "codex" || parsed.Host != "threads" || parsed.Path != "/new" || parsed.Fragment != "" {
		t.Fatalf("%q: %+v %v", u, parsed, err)
	}
	if q := parsed.Query(); len(q) != 1 || len(q["path"]) != 1 || q.Get("path") != dir {
		t.Fatalf("%q: query %v", u, q)
	}
	if _, err := NewThreadURL("relative"); err == nil {
		t.Fatal("a relative folder must be refused")
	}
}

// fakeAppServer is a codex app-server that starts a thread, asks for one
// command approval and completes the turn once the approval is answered.
func fakeAppServer() {
	in := bufio.NewReader(os.Stdin)
	out := json.NewEncoder(os.Stdout)
	mode := os.Getenv("TETHER_FAKE_MODE")
	ready := false
	for {
		line, err := in.ReadBytes('\n')
		if err != nil {
			return
		}
		var m struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Result json.RawMessage `json:"result"`
			Params json.RawMessage `json:"params"`
		}
		_ = json.Unmarshal(line, &m)
		switch m.Method {
		case "initialize":
			out.Encode(map[string]any{"id": m.ID, "result": map[string]any{"userAgent": "fake"}})
		case "initialized":
			ready = true
		case "model/list":
			fakeModelList(out, m.ID, m.Params, ready, mode)
		case "thread/resume", "thread/queue/add", "thread/queue/list", "thread/turns/list":
			fakeManaged(out, m.ID, m.Method, m.Params, mode)
		case "thread/start":
			var p map[string]any
			_ = json.Unmarshal(m.Params, &p)
			if p["approvalsReviewer"] != "user" || p["approvalPolicy"] != "on-request" || p["sandbox"] != "workspace-write" {
				out.Encode(map[string]any{"id": m.ID, "error": map[string]any{"message": fmt.Sprintf("unpinned thread settings %v", p)}})
				continue
			}
			if got, _ := p["model"].(string); got != os.Getenv("TETHER_FAKE_WANT_MODEL") {
				out.Encode(map[string]any{"id": m.ID, "error": map[string]any{"message": fmt.Sprintf("thread model %q", got)}})
				continue
			}
			out.Encode(map[string]any{"method": "thread/started", "params": map[string]any{}})
			out.Encode(map[string]any{"id": m.ID, "result": map[string]any{"thread": map[string]any{"id": idB},
				"approvalPolicy": "on-request", "approvalsReviewer": "user",
				"sandbox": map[string]any{"type": "workspaceWrite", "networkAccess": false, "writableRoots": []string{}},
			}})
		case "turn/start":
			var p struct {
				Trigger       string `json:"turnTrigger"`
				SandboxPolicy struct {
					Type          string   `json:"type"`
					WritableRoots []string `json:"writableRoots"`
					NetworkAccess *bool    `json:"networkAccess"`
				} `json:"sandboxPolicy"`
				ApprovalsReviewer string `json:"approvalsReviewer"`
				Model             string `json:"model"`
				Effort            string `json:"effort"`
				Input             []struct {
					Type string `json:"type"`
					Path string `json:"path"`
				} `json:"input"`
			}
			_ = json.Unmarshal(m.Params, &p)
			if strings.HasPrefix(mode, "retry") && (p.Input == nil || len(p.Input) != 0 || p.Trigger != "resume_interrupted_task") {
				out.Encode(map[string]any{"id": m.ID, "error": map[string]any{"message": "unexpected retry input"}})
				continue
			}
			if want := os.Getenv("TETHER_FAKE_WANT_IMAGE"); want != "" && (len(p.Input) != 2 || p.Input[0].Type != "text" || p.Input[1].Type != "localImage" || p.Input[1].Path != want) {
				out.Encode(map[string]any{"id": m.ID, "error": map[string]any{"message": fmt.Sprintf("turn input %+v", p.Input)}})
				continue
			}
			if sp := p.SandboxPolicy; sp.Type != "workspaceWrite" || sp.WritableRoots == nil || len(sp.WritableRoots) != 0 || sp.NetworkAccess == nil || *sp.NetworkAccess || p.ApprovalsReviewer != "user" {
				out.Encode(map[string]any{"id": m.ID, "error": map[string]any{"message": fmt.Sprintf("unpinned turn sandbox %+v", p)}})
				continue
			}
			if p.Model != os.Getenv("TETHER_FAKE_WANT_MODEL") || p.Effort != os.Getenv("TETHER_FAKE_WANT_EFFORT") {
				out.Encode(map[string]any{"id": m.ID, "error": map[string]any{"message": fmt.Sprintf("turn model %q effort %q", p.Model, p.Effort)}})
				continue
			}
			switch mode {
			case "lost":
				return
			case "empty":
				out.Encode(map[string]any{"id": m.ID, "result": map[string]any{"turn": map[string]string{"id": ""}}})
				continue
			case "refused":
				out.Encode(map[string]any{"id": m.ID, "error": map[string]any{"code": -32602, "message": "unknown model"}})
				continue
			}
			out.Encode(map[string]any{"id": m.ID, "result": map[string]any{"turn": map[string]any{"id": "t1"}}})
			if mode == "child" {
				exe, _ := os.Executable()
				c := exec.Command(exe)
				c.Env = append(os.Environ(), "TETHER_FAKE_SLEEPER="+os.Getenv("TETHER_FAKE_BEAT"))
				_ = c.Start()
			}
			if mode == "hang" || mode == "child" {
				continue
			}
			out.Encode(map[string]any{"id": "srv-1", "method": "item/commandExecution/requestApproval", "params": map[string]any{"command": "rm -rf /", "itemId": "item-1"}})
			if mode == "release" {
				out.Encode(map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": idB, "turn": map[string]any{"id": "t1", "status": "completed"}}})
			}
		case "turn/interrupt":
			out.Encode(map[string]any{"id": m.ID, "result": map[string]any{}})
			out.Encode(map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": idB, "turn": map[string]any{"id": "t1", "status": "interrupted"}}})
		case "":
			if mode == "release" {
				continue
			}
			var r struct {
				Decision string `json:"decision"`
			}
			_ = json.Unmarshal(m.Result, &r)
			want := os.Getenv("TETHER_FAKE_WANT_DECISION")
			if want == "" {
				want = "decline"
			}
			if r.Decision != want {
				out.Encode(map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": idB, "turn": map[string]any{"status": "failed", "error": map[string]any{"message": "approval was " + r.Decision}}}})
				continue
			}
			out.Encode(map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": idB, "turn": map[string]any{"id": "t1", "status": "completed"}}})
		}
	}
}

func fakeCLI(t *testing.T, mode string) Paths {
	t.Helper()
	t.Setenv("TETHER_FAKE_APPSERVER", "1")
	t.Setenv("TETHER_FAKE_MODE", mode)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return Paths{Executable: exe}
}

func waitDone(t *testing.T, f *FirstTurn) {
	t.Helper()
	select {
	case <-f.Done():
	case <-time.After(20 * time.Second):
		f.Kill()
		t.Fatal("first turn did not end")
	}
}

func TestFirstTurnForwardsApproval(t *testing.T) {
	for _, decision := range []string{"accept", "acceptForSession", "decline"} {
		t.Run(decision, func(t *testing.T) {
			t.Setenv("TETHER_FAKE_WANT_DECISION", decision)
			f, err := StartFirstTurn(context.Background(), fakeCLI(t, ""), t.TempDir(), "hello", TurnOptions{Decide: func(context.Context, string, string, json.RawMessage) (any, error) {
				return map[string]any{"decision": decision}, nil
			}}, nil)
			if err != nil {
				t.Fatal(err)
			}
			waitDone(t, f)
			refused, err := f.Result()
			wantRefused := 0
			if decision == "decline" {
				wantRefused = 1
			}
			if err != nil || refused != wantRefused {
				t.Fatalf("refused=%d err=%v", refused, err)
			}
		})
	}
}

func TestFirstTurnDropsApprovalWhenTheTurnEnds(t *testing.T) {
	f, err := StartFirstTurn(context.Background(), fakeCLI(t, "release"), t.TempDir(), "hello", TurnOptions{Decide: func(ctx context.Context, _, _ string, _ json.RawMessage) (any, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	waitDone(t, f)
	if refused, err := f.Result(); err != nil || refused != 0 {
		t.Fatalf("refused=%d err=%v", refused, err)
	}
}

func TestFirstTurnInterruptDropsPendingApproval(t *testing.T) {
	entered := make(chan struct{})
	f, err := StartFirstTurn(context.Background(), fakeCLI(t, ""), t.TempDir(), "hello", TurnOptions{Decide: func(ctx context.Context, _, _ string, _ json.RawMessage) (any, error) {
		close(entered)
		<-ctx.Done()
		return nil, ctx.Err()
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(20 * time.Second):
		f.Kill()
		t.Fatal("approval did not arrive")
	}
	if err := f.Interrupt(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitDone(t, f)
	refused, err := f.Result()
	if refused != 0 || err == nil || !strings.Contains(err.Error(), "interrupted") {
		t.Fatalf("refused=%d err=%v", refused, err)
	}
}

// TestFirstTurnModelAndEffort: a chosen model goes into thread/start and
// turn/start, the effort into turn/start; unset, neither is sent.
func TestFirstTurnModelAndEffort(t *testing.T) {
	p := fakeCLI(t, "")
	t.Setenv("TETHER_FAKE_WANT_MODEL", "gpt-6-astra")
	t.Setenv("TETHER_FAKE_WANT_EFFORT", "high")
	f, err := StartFirstTurn(context.Background(), p, t.TempDir(), "hello", TurnOptions{Model: "gpt-6-astra", Effort: "high"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	waitDone(t, f)
	// the fake refuses a thread whose model differs from the one it expects
	if _, err := StartFirstTurn(context.Background(), p, t.TempDir(), "hello", TurnOptions{}, nil); err == nil {
		t.Fatal("a first turn without the model was accepted by a fake that requires it")
	}
}

// TestFirstTurnPictures: a first turn's pictures go into turn/start as
// localImage inputs after the text.
func TestFirstTurnPictures(t *testing.T) {
	p := fakeCLI(t, "")
	t.Setenv("TETHER_FAKE_WANT_IMAGE", "/u/shot.png")
	f, err := StartFirstTurn(context.Background(), p, t.TempDir(), "hello", TurnOptions{Images: []string{"/u/shot.png"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	waitDone(t, f)
	if _, err := StartFirstTurn(context.Background(), p, t.TempDir(), "hello", TurnOptions{}, nil); err == nil {
		t.Fatal("a first turn without the picture was accepted by a fake that requires it")
	}
}

func TestFirstTurnInterrupt(t *testing.T) {
	f, err := StartFirstTurn(context.Background(), fakeCLI(t, "hang"), t.TempDir(), "hello", TurnOptions{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := f.Interrupt(ctx); err != nil {
		t.Fatal(err)
	}
	waitDone(t, f)
	if _, err := f.Result(); err == nil || !strings.Contains(err.Error(), "interrupted") {
		t.Fatalf("want interrupted, got %v", err)
	}
}

func TestFirstTurnNeedsCLI(t *testing.T) {
	if _, err := StartFirstTurn(context.Background(), Paths{}, t.TempDir(), "x", TurnOptions{}, nil); !errors.Is(err, ErrNoCLI) {
		t.Fatalf("got %v", err)
	}
}

func TestFirstTurnKillEndsWhatItStarted(t *testing.T) {
	beat := filepath.Join(t.TempDir(), "beat")
	p := fakeCLI(t, "child")
	t.Setenv("TETHER_FAKE_BEAT", beat)
	f, err := StartFirstTurn(context.Background(), p, t.TempDir(), "hello", TurnOptions{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	read := func() string { b, _ := os.ReadFile(beat); return string(b) }
	for i := 0; read() == "" && i < 100; i++ {
		time.Sleep(50 * time.Millisecond)
	}
	if read() == "" {
		f.Kill()
		t.Fatal("the command the app-server started never ran")
	}
	f.Kill()
	waitDone(t, f)
	time.Sleep(300 * time.Millisecond)
	before := read()
	time.Sleep(400 * time.Millisecond)
	if after := read(); after != before {
		t.Fatalf("a command the app-server started outlived it (%s -> %s)", before, after)
	}
}
